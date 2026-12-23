package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

func claimParams(name string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"name": "claim_agent_name", "arguments": map[string]string{"name": name}})
	return raw
}

// A reconnect that finds the name held by another session must stop draining
// the inbox now, not a heartbeat later: two consumers split the messages.
func TestReconnectToATakenNameStopsTheConsumer(t *testing.T) {
	s, _ := testServer(t, "")
	ctx := context.Background()
	if err := s.c.Register(ctx, peers.Peer{Agent: "contested", Machine: "elsewhere", Session: "s-other"}); err != nil {
		t.Fatal(err)
	}
	s.post = func(string) error { return nil }
	s.setName("contested")
	stopped := false
	s.setPushCancel(func() { stopped = true })

	s.reconnected(ctx)

	if !stopped {
		t.Error("the consumer for a name another session holds is still running")
	}
	if s.name() != "" {
		t.Errorf("session still claims %q", s.name())
	}
}

func heartbeats() int {
	buf := make([]byte, 8<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "mcp.(*server).heartbeat(")
}

// A session that started wanting a taken name already runs the heartbeat that
// waits for it. Claiming another name must not start a second one.
func TestClaimWhileWaitingKeepsOneHeartbeat(t *testing.T) {
	s, _ := testServer(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.setWanted("held-elsewhere")
	before := heartbeats()

	s.ensureHeartbeat(ctx) // what Run does for a session that wanted a taken name
	s.handleCall(ctx, 1, claimParams("mine"))
	time.Sleep(50 * time.Millisecond)

	if s.name() != "mine" {
		t.Fatalf("claim failed, name is %q", s.name())
	}
	if n := heartbeats() - before; n != 1 {
		t.Errorf("%d heartbeats running, want 1", n)
	}
}

// The ack lands while busy is held, so a reload cannot exec between a message
// being posted and its ack, which would deliver it again.
func TestDeliverAcksInsideBusy(t *testing.T) {
	s, _ := testServer(t, "reader")
	s.post = func(string) error { return nil }
	acked, shared := false, false
	s.deliver("reader", peers.Message{ID: peers.NewID(), From: "x", Content: "hi"}, func() {
		acked = true
		if shared = !s.busy.TryLock(); !shared {
			s.busy.Unlock()
		}
	})
	if !acked {
		t.Fatal("message never acked")
	}
	if !shared {
		t.Error("ack ran after busy was released: a reload could exec before it")
	}
}

// A session named "first" that claims "second" gives "first" up: otherwise its
// lease keeps everyone else off it for 12 hours and nothing heartbeats it.
func TestClaimAgentNameReleasesThePreviousName(t *testing.T) {
	s, _ := testServer(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.heartbeating = true // no ticks: this is about the claim alone
	s.handleCall(ctx, 1, claimParams("first"))
	s.handleCall(ctx, 1, claimParams("second"))
	if s.name() != "second" {
		t.Fatalf("name is %q", s.name())
	}
	if _, err := s.c.Claim(ctx, peers.Peer{Agent: "first", Machine: "elsewhere", Session: "s-other"}); err != nil {
		t.Errorf("another session cannot take the name this one left: %v", err)
	}
}

// A claim_agent_name that lands while tryReclaim is mid round trip: the session
// ends on the name the tool said it claimed, and holds no other.
func TestClaimDuringReclaimEndsOnTheClaimedName(t *testing.T) {
	s, _ := testServer(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.heartbeating = true // the test drives tryReclaim itself
	s.post = func(string) error { return nil }
	for i := range 20 {
		tmp, want, asked := fmt.Sprintf("tmp-%d", i), fmt.Sprintf("want-%d", i), fmt.Sprintf("asked-%d", i)
		p := s.peer("start")
		p.Agent = tmp
		if _, err := s.c.Claim(ctx, p); err != nil {
			t.Fatal(err)
		}
		s.setName(tmp)
		s.setWanted(want) // free, so tryReclaim takes it
		var wg sync.WaitGroup
		wg.Go(func() { s.tryReclaim(ctx) })
		wg.Go(func() { s.handleCall(ctx, 1, claimParams(asked)) })
		wg.Wait()

		if s.name() != asked || s.wanted() != asked {
			t.Fatalf("run %d: name %q, wanted %q; the tool said it claimed %q", i, s.name(), s.wanted(), asked)
		}
		list, err := s.c.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var held []string
		for _, p := range list {
			if p.Session == s.session {
				held = append(held, p.Agent)
			}
		}
		if len(held) != 1 || held[0] != asked {
			t.Fatalf("run %d: this session holds %v, want only %q", i, held, asked)
		}
		if err := s.c.Deregister(ctx, asked); err != nil {
			t.Fatal(err)
		}
	}
}

// A reconnect read the name, then tryReclaim switched to another before the
// reconnect's claim came back taken. The name the session holds now is not
// lost: its consumer keeps running and the session keeps the name.
func TestNameLostSparesANameTakenSince(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &server{me: "repaired", post: func(string) error { return nil }}
	stopped := false
	s.pushCancel = func() { stopped = true }

	s.nameLost("temporary", peers.ErrNameTaken)

	if stopped {
		t.Error("the consumer for the name this session now holds was stopped")
	}
	if s.name() != "repaired" {
		t.Errorf("session lost the name it holds now: %q", s.name())
	}
}

// The same race one step earlier: the reconnect's claim runs after the switch.
// It does nothing; the switch claimed the new name a moment ago.
func TestReassertSkipsANameTheSessionLeft(t *testing.T) {
	s, _ := testServer(t, "")
	ctx := context.Background()
	s.setName("repaired")
	if skipped, err := s.reassert(ctx, "temporary", "reconnect"); err != nil || !skipped {
		t.Fatalf("skipped=%v err=%v", skipped, err)
	}
	list, err := s.c.Peers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.Agent == "temporary" || p.Agent == "repaired" {
			t.Errorf("reassert for a name the session had left claimed %q", p.Agent)
		}
	}
}
