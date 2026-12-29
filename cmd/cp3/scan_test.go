package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

// The scan is read after an incident, so each line has to mean what it says:
// a message with no receipt is unshown, a late receipt is slow, only the first
// "shown" counts, and a register carries its reason.
func TestWriteScan(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	ev := func(typ peers.EventType, v any) peers.Envelope {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return peers.Envelope{Type: typ, TS: ms(-time.Hour), Data: data}
	}
	events := []peers.Envelope{
		ev(peers.EventRegister, peers.Peer{Agent: "cad-guy", Why: "lapse"}),
		ev(peers.EventRegister, peers.Peer{Agent: "cad-guy", Why: "lapse"}),
		ev(peers.EventRegister, peers.Peer{Agent: "keeper"}),
		ev(peers.EventMessage, peers.Message{ID: "fast", To: "keeper", TS: ms(-time.Hour)}),
		ev(peers.EventReceipt, peers.Receipt{ID: "fast", State: "shown", TS: ms(-time.Hour + 2*time.Second)}),
		ev(peers.EventReceipt, peers.Receipt{ID: "fast", State: "shown", TS: ms(-time.Minute)}), // shown again after a restart
		ev(peers.EventReceipt, peers.Receipt{ID: "fast", State: "replied", TS: ms(-time.Minute)}),
		ev(peers.EventMessage, peers.Message{ID: "late", To: "cad-guy", TS: ms(-time.Hour)}),
		ev(peers.EventReceipt, peers.Receipt{ID: "late", State: "shown", TS: ms(-20 * time.Minute)}),
		ev(peers.EventMessage, peers.Message{ID: "lost", To: "oauth", TS: ms(-time.Hour)}),
		ev(peers.EventDeregister, map[string]string{"agent": "keeper"}),
	}
	roster := []peers.Peer{{Agent: "keeper", Version: "0.8.0", State: "working"}, {Agent: "cad-guy", Version: "0.8.0"}}
	read := now.Add(-85 * time.Hour)
	inboxes := []peers.ConsumerStatus{{Name: "inbox-oauth", Pending: 2, LastDelivery: &read}, {Name: "inbox-keeper"}, {Name: "bRlLv4qp", Pending: 9}}

	var out bytes.Buffer
	writeScan(&out, events, roster, inboxes, now)
	for _, want := range []string{
		"messages   3 sent, 2 shown (median wait 40m0s), 1 answered",
		"unshown    1: oauth 1",
		"slow       1: cad-guy 1",
		"registers  3: cad-guy 2, keeper 1",
		"why      3: lapse 2, unstated 1",
		"ended      1 said goodbye",
		"roster     2 up; cp3 0.8.0 2; state unreported 1, working 1",
		"behind     none",
		"inboxes    2, stale with mail: oauth (2 unread)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("scan lacks %q:\n%s", want, out.String())
		}
	}
}

func TestBehind(t *testing.T) {
	roster := []peers.Peer{
		{Agent: "keeper", Machine: "omarchy", Version: "0.8.1"},
		{Agent: "kbgen", Machine: "macbook1", Version: "0.6.0"},
		{Agent: "old", Machine: "xps"},
		{Agent: "cad-guy", Machine: "macbook1", Version: "0.10.0"},
	}
	want := "3 on cp3 older than 0.10.0: kbgen (macbook1 0.6.0), keeper (omarchy 0.8.1), old (xps pre-0.6)"
	if got := behind(roster); got != want {
		t.Fatalf("behind:\n got %s\nwant %s", got, want)
	}

	prevVer := version
	version = "0.8.4"
	t.Cleanup(func() { version = prevVer })
	devAndOld := []peers.Peer{
		{Agent: "keeper", Machine: "omarchy", Version: "dev"},
		{Agent: "boss", Machine: "macbook1", Version: "0.8.0"},
		{Agent: "current", Machine: "omarchy", Version: "0.8.4"},
	}
	if got, want2 := behind(devAndOld), "1 on cp3 older than 0.8.4: boss (macbook1 0.8.0)"; got != want2 {
		t.Fatalf("behind with local 0.8.4:\n got %s\nwant %s", got, want2)
	}
}
