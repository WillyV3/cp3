package mcp

import (
	"context"
	"slices"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

// On a laptop wake the reconnect path and the heartbeat both find the name
// needs claiming; whichever comes second must not claim it again.
func TestTickSkipsALapseJustReasserted(t *testing.T) {
	s, _ := testServer(t, "waker")
	ctx := context.Background()
	up := func() bool {
		list, err := s.c.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(list, func(p peers.Peer) bool { return p.Agent == "waker" })
	}
	if err := s.c.Deregister(ctx, "waker"); err != nil {
		t.Fatal(err)
	}
	s.asserted.Store(time.Now().UnixNano())
	s.tick(ctx)
	if up() {
		t.Fatal("tick claimed again right after the reconnect path did")
	}
	s.asserted.Store(time.Now().Add(-11 * time.Second).UnixNano())
	s.tick(ctx)
	if !up() {
		t.Fatal("a lapse with no recent claim was not reclaimed")
	}
}
