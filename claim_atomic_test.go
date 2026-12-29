package peers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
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

// The coordinator swap of 2026-12-04: omarchy held "coordinator" and was
// heartbeating; the Mac woke from sleep, its read of the name failed, and its
// claim wrote over omarchy's record. A claim may only take a name it has seen
// to be free, and the write itself must refuse a name that is held.
func TestClaimNeverOverwritesALiveHolder(t *testing.T) {
	s := runServer(t)
	ctx := context.Background()
	holder := Peer{Agent: "coordinator", Machine: "omarchy", Session: "s-omarchy"}
	twin := Peer{Agent: "coordinator", Machine: "Mac", Session: "s-mac"}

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
	first := Peer{Agent: "coordinator", Machine: "omarchy", Session: "s-1", Host: "h-omarchy"}
	second := Peer{Agent: "coordinator", Machine: "Mac", Session: "s-2", Host: "h-mac"}
	lapse := func() { // what the presence TTL does to a holder that stopped heartbeating
		t.Helper()
		if err := c.kv.Delete(ctx, "coordinator"); err != nil {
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
		_, err := c.leases.Get(ctx, "coordinator")
		return errors.Is(err, jetstream.ErrKeyNotFound)
	})
	if _, err := c.Claim(ctx, second); err != nil {
		t.Fatalf("after the lease ran out: %v", err)
	}

	if err := c.Deregister(ctx, "coordinator"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if err := c.Heartbeat(ctx, "coordinator", first.Session, "", ""); err != nil {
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
	killed := Peer{Agent: "coordinator", Session: "s-old", Host: "h-omarchy", PID: noSuchPID}
	if _, err := c.Claim(ctx, killed); err != nil {
		t.Fatal(err)
	}

	elsewhere := Peer{Agent: "coordinator", Session: "s-far", Host: "h-mac"}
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

	restarted := Peer{Agent: "coordinator", Session: "s-new", Host: "h-omarchy"}
	if _, err := c.Claim(ctx, restarted); err != nil {
		t.Fatalf("from the dead holder's machine: %v", err)
	}
	if err := c.Heartbeat(ctx, "coordinator", killed.Session, "", ""); !errors.Is(err, ErrNameLost) {
		t.Fatalf("the replaced session's heartbeat: want ErrNameLost, got %v", err)
	}
	if err := c.Heartbeat(ctx, "coordinator", restarted.Session, "", "working"); err != nil {
		t.Fatal(err)
	}
	list, err := c.Peers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(p Peer) bool { return p.Agent == "coordinator" })
	if i < 0 || list[i].Session != restarted.Session || list[i].State != "working" {
		t.Fatalf("roster has %+v, want coordinator held by s-new, working", list)
	}
}

// noSuchPID is above any pid a kernel hands out, so nothing can be running as it.
const noSuchPID = 1 << 30

// Proof of death, case by case. A holder still heartbeating is displaced only
// by a session on a machine of the same name; a restart of the machine kills
// everything from before it, whatever now has the pid.
func TestWhatCountsAsADeadHolder(t *testing.T) {
	me := Peer{Host: "h-1", Boot: "boot-2", Machine: "omarchy"}
	for name, tc := range map[string]struct {
		holder Peer
		want   bool
	}{
		"its process is gone":                     {Peer{Host: "h-1", Boot: "boot-2", Machine: "omarchy", PID: noSuchPID}, true},
		"its process is running":                  {Peer{Host: "h-1", Boot: "boot-2", Machine: "omarchy", PID: os.Getpid()}, false},
		"the machine restarted, pid since reused": {Peer{Host: "h-1", Boot: "boot-1", Machine: "omarchy", PID: os.Getpid()}, true},
		"another machine":                         {Peer{Host: "h-2", Boot: "boot-2", Machine: "omarchy", PID: noSuchPID}, false},
		"a clone of this machine's disk":          {Peer{Host: "h-1", Boot: "boot-2", Machine: "Mac", PID: noSuchPID}, false},
		"a record from before pids were kept":     {Peer{}, false},
	} {
		if got := tc.holder.deadFor(me); got != tc.want {
			t.Errorf("%s: dead = %v, want %v", name, got, tc.want)
		}
	}
	if (Peer{Host: "h-1", PID: noSuchPID}).deadFor(Peer{}) {
		t.Error("a claimant that does not know its own machine can prove nothing")
	}
}

// A claim that fails must not leave its lease behind. A client older than the
// lease wins the presence write while this claim holds a fresh lease: the
// claim reports the name taken, and the name must not stay leased to the loser
// for twelve hours after the winner is gone.
func TestAFailedClaimLeavesNoLease(t *testing.T) {
	s := runServer(t)
	old, c := newClient(t, s), newClient(t, s)
	ctx := context.Background()
	if err := old.Register(ctx, Peer{Agent: "coordinator", Machine: "Mac", Session: "s-old"}); err != nil { // presence only, as 0.7.0 writes it
		t.Fatal(err)
	}
	c.kv = &blindKV{KeyValue: c.kv, err: jetstream.ErrKeyNotFound, blind: 1} // the read that raced the old client's write
	if _, err := c.Claim(ctx, Peer{Agent: "coordinator", Machine: "omarchy", Session: "s-new"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("want ErrNameTaken, got %v", err)
	}
	if e, err := c.leases.Get(ctx, "coordinator"); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("the failed claim left a lease behind: %s (err %v)", e.Value(), err)
	}
}

// Two bare `cp3 register`s on different machines have no session id to tell
// them apart. The second must not read the first's lease as its own.
func TestASessionWithNoIDMatchesNoLease(t *testing.T) {
	c := newClient(t, runServer(t))
	ctx := context.Background()
	if _, err := c.Claim(ctx, Peer{Agent: "rover", Host: "h-1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.kv.Delete(ctx, "rover"); err != nil { // its presence lapses
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, Peer{Agent: "rover", Host: "h-2"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a second sessionless claim from another machine: want ErrNameTaken, got %v", err)
	}
}

// A lease can go missing while presence stays: a goodbye whose second delete
// failed, a renewal that never landed. The holder must not go on for an hour
// believing it has one; a laptop that slept in that hour would lose its name.
func TestAHeartbeatRestoresALostLease(t *testing.T) {
	c := newClient(t, runServer(t))
	ctx := context.Background()
	if _, err := c.Claim(ctx, Peer{Agent: "coordinator", Machine: "Mac", Session: "s-1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.leases.Delete(ctx, "coordinator"); err != nil {
		t.Fatal(err)
	}
	if err := c.Heartbeat(ctx, "coordinator", "s-1", "", ""); err != nil {
		t.Fatal(err)
	}
	var h Peer
	if e, err := c.leases.Get(ctx, "coordinator"); err != nil || json.Unmarshal(e.Value(), &h) != nil || h.Session != "s-1" {
		t.Fatalf("after a heartbeat the lease is not s-1's again: %+v (err %v)", h, err)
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
				_, errs[i] = c.Claim(ctx, Peer{Agent: "coordinator", Machine: "m", Session: "s-" + string(rune('a'+i))})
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
		if err := clients[0].Deregister(ctx, "coordinator"); err != nil {
			t.Fatal(err)
		}
	}
}
