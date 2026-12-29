package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

// The row that justifies the union: webapp sat DOWN holding one real
// message. Presence alone cannot see it, and an intersection would drop it.
func TestRosterJSONKeepsDownPeerHoldingMail(t *testing.T) {
	now := time.Now()
	last := now.Add(-90 * time.Second)
	got := rosterJSON(
		[]peers.Peer{{Agent: "keeper", Machine: "omarchy", Cwd: "/p/cp3", Summary: "s", Runtime: "pi"}},
		[]peers.ConsumerStatus{
			{Name: "inbox-keeper", Pending: 0, LastDelivery: &last},
			{Name: "inbox-webapp", Pending: 1},
			{Name: "inbox-dead", Pending: 0}, // graveyard: no mail, must not appear
			{Name: "not-an-inbox", Pending: 9},
		},
		now,
	)
	if len(got) != 2 {
		t.Fatalf("want 2 rows (up + down-with-mail), got %d: %+v", len(got), got)
	}
	if got[0].Name != "keeper" || !got[0].Up || got[0].Cwd != "/p/cp3" || got[0].Summary != "s" || got[0].Runtime != "pi" {
		t.Errorf("presence fields lost: %+v", got[0])
	}
	if got[0].LastMailSecs == nil || *got[0].LastMailSecs != 90 {
		t.Errorf("last_mail_secs: want 90, got %v", got[0].LastMailSecs)
	}
	if got[1].Name != "webapp" || got[1].Up || got[1].Pending != 1 {
		t.Errorf("down-with-mail row wrong: %+v", got[1])
	}
}

// ClaimWithFallback makes `<name>-<machine>` a real live name, so a caller
// matching on the marker name alone gets a false DOWN. Both must be present.
func TestRosterJSONKeepsFallbackClaimNames(t *testing.T) {
	got := rosterJSON(
		[]peers.Peer{
			{Agent: "coordinator", Cwd: "/a"},
			{Agent: "coordinator-omarchy", Cwd: "/a"},
		},
		nil, time.Now(),
	)
	if len(got) != 2 || got[0].Name != "coordinator" || got[1].Name != "coordinator-omarchy" {
		t.Fatalf("both claim names must survive: %+v", got)
	}
}

func TestWritePeersMarksBehindWithoutShiftingDefaultColumns(t *testing.T) {
	list := []peers.Peer{
		{Agent: "keeper", Runtime: "claude", Machine: "omarchy", Cwd: "/p/cp3", State: "working", Version: "0.8.3"},
		{Agent: "boss", Runtime: "pi", Machine: "macbook1", Cwd: "/p/boss", State: "-", Version: "0.8.0"},
	}
	var plain bytes.Buffer
	writePeersTarget(&plain, list, false, "0.8.3", false)
	for _, line := range strings.Split(strings.TrimSpace(plain.String()), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) != 5 {
			t.Fatalf("default cp3 peers shifted columns (got %d fields): %q", len(f), line)
		}
	}
	var verb bytes.Buffer
	writePeersTarget(&verb, list, true, "0.8.3", true)
	if !containsANSI(verb.String()) || strings.Contains(verb.String(), "\x1b[33m0.8.3") {
		t.Fatalf("verbose TTY table must highlight only behind version in yellow:\n%q", verb.String())
	}
	rows := rosterJSON(list, nil, time.Now())
	if !rows[0].Behind || rows[1].Behind {
		t.Fatalf("rosterJSON Behind wrong (sorted boss, keeper): %+v", rows)
	}
}

func TestResolveSubscribeMachineNormalizesLocalAliases(t *testing.T) {
	local := peers.Machine()
	if local == "" {
		t.Fatal("peers.Machine() empty")
	}
	if got, err := resolveSubscribeMachine(local+".local", ""); err != nil || got != local {
		t.Fatalf("local .local alias: got (%q, %v), want (%q, nil)", got, err, local)
	}
	if got, err := resolveSubscribeMachine("", ""); err != nil || got != local {
		t.Fatalf("empty flags: got (%q, %v), want (%q, nil)", got, err, local)
	}
	if got, err := resolveSubscribeMachine("foreign-host", ""); err != nil || got != "foreign-host" {
		t.Fatalf("foreign host: got (%q, %v), want (foreign-host, nil)", got, err)
	}
}
