package peers

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// blindKV is the presence bucket as a claimant sees it when its read of the
// name does not come back with the holder's record: the next blind Gets
// return err, everything else reaches the real bucket.
type blindKV struct {
	jetstream.KeyValue
	err   error
	blind int
}

func (k *blindKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if k.blind > 0 {
		k.blind--
		return nil, k.err
	}
	return k.KeyValue.Get(ctx, key)
}

// The astrobot swap of 2026-12-04: omarchy held "astrobot" and was
// heartbeating; the Mac woke from sleep, its read of the name failed, and its
// claim wrote over omarchy's record. A claim may only take a name it has seen
// to be free, and the write itself must refuse a name that is held.
func TestClaimNeverOverwritesALiveHolder(t *testing.T) {
	s := runServer(t)
	ctx := context.Background()
	holder := Peer{Agent: "astrobot", Machine: "omarchy", Session: "s-omarchy"}
	twin := Peer{Agent: "astrobot", Machine: "Mac", Session: "s-mac"}

	for name, tc := range map[string]struct {
		err       error
		wantTaken bool
	}{
		"the read fails":            {err: errors.New("nats: timeout")},
		"the read says nobody here": {err: jetstream.ErrKeyNotFound, wantTaken: true},
	} {
		t.Run(name, func(t *testing.T) {
			owner, claimant := newClient(t, s), newClient(t, s)
			if _, err := owner.Claim(ctx, holder); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { owner.Deregister(ctx, holder.Agent) })
			claimant.kv = &blindKV{KeyValue: claimant.kv, err: tc.err, blind: 1}

			got, err := claimant.Claim(ctx, twin)
			if err == nil {
				t.Fatal("the twin claimed a name that is held")
			}
			if taken := errors.Is(err, ErrNameTaken); taken != tc.wantTaken {
				t.Fatalf("ErrNameTaken = %v, want %v (err: %v)", taken, tc.wantTaken, err)
			}
			if tc.wantTaken && (got == nil || got.Session != holder.Session) {
				t.Fatalf("the holder reported is %+v, want omarchy's session", got)
			}
			if err := owner.Heartbeat(ctx, holder.Agent, holder.Session, "", ""); err != nil {
				t.Fatalf("the holder lost its name: %v", err)
			}
		})
	}
}

// The name must still be claimable once it really is free: by its own holder
// again, after its holder released it, and after its lease ran out. Until
// then a holder that has gone quiet (a laptop asleep past the presence TTL)
// keeps it: from another machine, silence is not death.
func TestClaimTakesAFreeName(t *testing.T) {
	s := runServer(t)
	c := newClient(t, s)
	ctx := context.Background()
	if _, err := c.js.UpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: leaseKV, TTL: time.Second}); err != nil {
		t.Fatal(err)
	}
	first := Peer{Agent: "astrobot", Machine: "omarchy", Session: "s-1", Host: "h-omarchy"}
	second := Peer{Agent: "astrobot", Machine: "Mac", Session: "s-2", Host: "h-mac"}
	lapse := func() { // what the presence TTL does to a holder that stopped heartbeating
		t.Helper()
		if err := c.kv.Delete(ctx, "astrobot"); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("the holder's own re-claim: %v", err)
	}
	if _, err := c.Claim(ctx, second); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a held name: want ErrNameTaken, got %v", err)
	}

	lapse()
	if holder, err := c.Claim(ctx, second); !errors.Is(err, ErrNameTaken) || holder == nil || holder.Session != first.Session {
		t.Fatalf("a sleeping holder's name: want ErrNameTaken naming s-1, got %+v, %v", holder, err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("the holder waking up: %v", err)
	}

	lapse()
	waitFor(t, "the lease to run out", func() bool {
		_, err := c.leases.Get(ctx, "astrobot")
		return errors.Is(err, jetstream.ErrKeyNotFound)
	})
	if _, err := c.Claim(ctx, second); err != nil {
		t.Fatalf("after the lease ran out: %v", err)
	}

	if err := c.Deregister(ctx, "astrobot"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if err := c.Heartbeat(ctx, "astrobot", first.Session, "", ""); err != nil {
		t.Fatalf("heartbeat after claiming a released name: %v", err)
	}
}

// A session that was killed leaves its name held. A new session on the same
// machine can see that the process is gone and takes the name at once, even
// while the dead one's presence is still on the roster. A session anywhere
// else cannot know, and waits.
func TestADeadHolderIsReplacedOnlyFromItsOwnMachine(t *testing.T) {
	s := runServer(t)
	c := newClient(t, s)
	ctx := context.Background()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Skip("no `true` to make a dead pid from:", err)
	}
	killed := Peer{Agent: "astrobot", Session: "s-old", Host: "h-omarchy", PID: gone.Process.Pid}
	if _, err := c.Claim(ctx, killed); err != nil {
		t.Fatal(err)
	}

	elsewhere := Peer{Agent: "astrobot", Session: "s-far", Host: "h-mac"}
	if _, err := c.Claim(ctx, elsewhere); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("from another machine: want ErrNameTaken, got %v", err)
	}
	alive := Peer{Agent: "keeper", Session: "s-up", Host: "h-omarchy"} // PID defaults to this process
	if _, err := c.Claim(ctx, alive); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, Peer{Agent: "keeper", Session: "s-twin", Host: "h-omarchy"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a live holder on this machine: want ErrNameTaken, got %v", err)
	}

	restarted := Peer{Agent: "astrobot", Session: "s-new", Host: "h-omarchy"}
	if _, err := c.Claim(ctx, restarted); err != nil {
		t.Fatalf("from the dead holder's machine: %v", err)
	}
	if err := c.Heartbeat(ctx, "astrobot", killed.Session, "", ""); !errors.Is(err, ErrNameLost) {
		t.Fatalf("the replaced session's heartbeat: want ErrNameLost, got %v", err)
	}
	if err := c.Heartbeat(ctx, "astrobot", restarted.Session, "", "working"); err != nil {
		t.Fatal(err)
	}
	list, err := c.Peers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.Agent == "astrobot" && (p.Session != restarted.Session || p.State != "working") {
			t.Fatalf("roster has %+v, want s-new working", p)
		}
	}
}

// A name that just came free (its holder died, or the broker was away past
// the TTL) is claimed by everyone who wants it at the same instant. One wins.
func TestClaimOfAFreeNameHasOneWinner(t *testing.T) {
	s := runServer(t)
	ctx := context.Background()
	const claimants = 24
	clients := make([]*Client, claimants)
	for i := range clients {
		clients[i] = newClient(t, s)
	}
	for round := range 5 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, claimants)
		for i, c := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = c.Claim(ctx, Peer{Agent: "astrobot", Machine: "m", Session: "s-" + string(rune('a'+i))})
			}()
		}
		close(start)
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, ErrNameTaken):
				t.Errorf("round %d: a loser got %v, want ErrNameTaken", round, err)
			}
		}
		if won != 1 {
			t.Fatalf("round %d: %d sessions claimed the same free name", round, won)
		}
		if err := clients[0].Deregister(ctx, "astrobot"); err != nil {
			t.Fatal(err)
		}
	}
}
