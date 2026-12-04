package peers

import (
	"context"
	"errors"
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
			if err := owner.Heartbeat(ctx, holder.Agent, holder.Session, ""); err != nil {
				t.Fatalf("the holder lost its name: %v", err)
			}
		})
	}
}

// The name must still be claimable once it really is free: after its record
// expired, after its holder released it, and by its own holder again.
func TestClaimTakesAFreeName(t *testing.T) {
	s := runServer(t)
	c := newClient(t, s)
	ctx := context.Background()
	if _, err := c.js.UpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: presenceKV, TTL: time.Second}); err != nil {
		t.Fatal(err)
	}
	first := Peer{Agent: "astrobot", Machine: "omarchy", Session: "s-1"}
	second := Peer{Agent: "astrobot", Machine: "Mac", Session: "s-2"}

	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("the holder's own re-claim: %v", err)
	}
	if _, err := c.Claim(ctx, second); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a held name: want ErrNameTaken, got %v", err)
	}

	waitFor(t, "the record to expire", func() bool {
		_, err := c.kv.Get(ctx, "astrobot")
		return errors.Is(err, jetstream.ErrKeyNotFound)
	})
	if _, err := c.Claim(ctx, second); err != nil {
		t.Fatalf("after expiry: %v", err)
	}

	if err := c.Deregister(ctx, "astrobot"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Claim(ctx, first); err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if err := c.Heartbeat(ctx, "astrobot", first.Session, ""); err != nil {
		t.Fatalf("heartbeat after claiming a released name: %v", err)
	}
}
