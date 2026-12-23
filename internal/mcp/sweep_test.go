package mcp

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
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
