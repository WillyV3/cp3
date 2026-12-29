package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestStatusLine(t *testing.T) {
	t.Setenv("NO_COLOR", "1") // golden strings stay readable; paint() no-ops
	list := []peers.Peer{
		{Agent: "keeper", Cwd: "/w", Session: "s-keeper"},
		{Agent: "jim", Cwd: "/w", Session: "s-jim"},
		{Agent: "far", Cwd: "/elsewhere", Session: "s-far"},
		{Agent: "twin", Cwd: "/w", Machine: "macbook1", Session: "s-twin"},
	}
	cases := []struct {
		name          string
		conf, claimed string
		session       string
		cwd           string
		machine       string
		list          []peers.Peer
		pending       uint64
		err           error
		want          string
	}{
		{"no identity", "", "", "", "/w", "", list, 0, nil, ""},
		{"down", "keeper", "", "s-keeper", "/w", "", nil, 0, errors.New("boom"), "○ peers down"},
		{"not registered", "ghost", "", "s-ghost", "", "", list, 0, nil, "○ ghost · not registered"},
		{"co-location neutral", "keeper", "", "s-keeper", "/w", "", list, 0, nil, "● keeper · 4 peers · with jim, twin@macbook1"},
		{"solo", "keeper", "", "s-keeper", "/solo", "", list, 0, nil, "● keeper · 4 peers"},
		{"pending badge", "keeper", "", "s-keeper", "/solo", "", list, 4, nil, "● keeper · 4 peers · ✉4"},
		// jim's bug: configured "jim" but THIS session claimed "jim-omarchy"
		// (stale "jim" from the previous session still in presence). Must
		// show the claimed name, warn about the drift, and NOT list either
		// of our own names in "with".
		{"claimed-name drift", "jim", "jim-omarchy", "s-new", "/w", "",
			[]peers.Peer{
				{Agent: "jim", Cwd: "/w", Session: "s-old"},                             // dead session's TTL remnant
				{Agent: "jim-omarchy", Cwd: "/w", Machine: "omarchy", Session: "s-new"}, // me
				{Agent: "keeper", Cwd: "/w", Session: "s-keeper"},
			}, 0, nil,
			"● jim-omarchy · 3 peers · prefers jim · with jim, keeper"},
		// Willy's cd-flip bug: session is jim (state file says claimed=jim,
		// wanted=jim), but the session has WANDERED into the claude-daemon
		// repo whose .claude-peers-agent says "investigate" — and investigate
		// itself is live there. Identity must stay jim (session-bound), no
		// drift warning, and investigate shows only as a co-located neighbor.
		{"cd into another repo", "jim", "jim", "s-jim", "/daemon", "",
			[]peers.Peer{
				{Agent: "jim", Cwd: "/w", Session: "s-jim"},
				{Agent: "investigate", Cwd: "/daemon", Session: "s-inv"},
			}, 0, nil,
			"● jim · 2 peers · with investigate"},
	}
	for _, c := range cases {
		if got := statusLine(c.conf, c.claimed, c.session, c.cwd, c.machine, c.list, c.pending, c.err); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// Willy's finding: 6 coding-agent sessions (tmux teammates, or just several
// terminals) open in one project dir all fall back off the shared
// .claude-peers-agent name, and every one of them shows a divergence between
// configured and claimed. That divergence is tryReclaim actively working, not
// an incident, so the line must read as calm, unstyled information for EVERY
// fallback session in the group — never a warning glyph, regardless of how
// many siblings share the dir.
func TestStatusLineTeamMultiplicityIsNotAlarming(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	list := []peers.Peer{
		{Agent: "coordinator", Cwd: "/w", Session: "s-0"},
		{Agent: "coordinator-s1", Cwd: "/w", Session: "s-1"},
		{Agent: "coordinator-s2", Cwd: "/w", Session: "s-2"},
		{Agent: "coordinator-s3", Cwd: "/w", Session: "s-3"},
	}
	for i, claimed := range []string{"coordinator-s1", "coordinator-s2", "coordinator-s3"} {
		got := statusLine("coordinator", claimed, "s-"+claimed[len(claimed)-1:], "/w", "", list, 0, nil)
		if strings.Contains(got, "⚠") {
			t.Errorf("sibling %d (%s): warning glyph on expected multiplicity: %q", i, claimed, got)
		}
		if !strings.Contains(got, "prefers coordinator") {
			t.Errorf("sibling %d (%s): lost the wanted-name info entirely: %q", i, claimed, got)
		}
	}
}

func TestStatusLineMarksOutdatedSelfOnly(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	prevVer := version
	version = "0.8.4"
	t.Cleanup(func() { version = prevVer })

	list := []peers.Peer{
		{Agent: "keeper", Session: "s-keep", Version: "0.8.4"},
		{Agent: "boss", Session: "s-boss", Version: "0.8.0"},
		{Agent: "legacy", Session: "s-leg"},
		{Agent: "devbox", Session: "s-dev", Version: "dev"},
	}
	if got := statusLine("keeper", "keeper", "s-keep", "/a", "omarchy", list, 0, nil); got != "● keeper · 4 peers" {
		t.Errorf("up-to-date peer got noisy statusline: %q", got)
	}
	if got := statusLine("devbox", "devbox", "s-dev", "/d", "omarchy", list, 0, nil); got != "● devbox · 4 peers" {
		t.Errorf("dev build falsely marked behind: %q", got)
	}
	if got := statusLine("boss", "boss", "s-boss", "/b", "macbook1", list, 0, nil); got != "● boss · 4 peers · cp3 0.8.0 → 0.8.4" {
		t.Errorf("outdated peer statusline: got %q", got)
	}
	if got := statusLine("legacy", "legacy", "s-leg", "/c", "homelab", list, 0, nil); got != "● legacy · 4 peers · cp3 pre-0.6 → 0.8.4" {
		t.Errorf("pre-0.6 peer statusline: got %q", got)
	}
}

func TestStatusLineHasColor(t *testing.T) {
	// Without NO_COLOR the line must actually carry ANSI — the whole point.
	got := statusLine("keeper", "keeper", "s1", "/w", "box", []peers.Peer{{Agent: "keeper", Session: "s1"}}, 0, nil)
	if !containsANSI(got) {
		t.Errorf("expected ANSI codes in %q", got)
	}
}

func containsANSI(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '\x1b' && s[i+1] == '[' {
			return true
		}
	}
	return false
}

func TestConsumerVerdict(t *testing.T) {
	now := time.Now()
	recent := now.Add(-30 * time.Second)
	old := now.Add(-3 * time.Hour)
	cases := []struct {
		cs   peers.ConsumerStatus
		want string
	}{
		{peers.ConsumerStatus{LastDelivery: &recent, Pending: 5}, "active"},
		{peers.ConsumerStatus{LastDelivery: &old, Pending: 29000}, "STALE"},
		{peers.ConsumerStatus{Pending: 100}, "STALE"},
		{peers.ConsumerStatus{LastDelivery: &old, Pending: 0}, "idle"},
		{peers.ConsumerStatus{}, "idle"},
	}
	for i, c := range cases {
		if got := consumerVerdict(c.cs, now); got != c.want {
			t.Errorf("case %d: got %q want %q", i, got, c.want)
		}
	}
}

// waitFor is the anti-`sleep 10` primitive: it must return as soon as the
// agent shows up, and fail cleanly (not hang) when it never does.
func TestWaitFor(t *testing.T) {
	s := runTestServer(t)
	c := newTestClient(t, s)
	ctx := context.Background()

	// Already present -> returns immediately.
	if err := c.Register(ctx, peers.Peer{Agent: "early", Machine: "m1", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := waitFor(c, "early", 5*time.Second)
	if err != nil || got.Machine != "m1" {
		t.Fatalf("already-present: %v %+v", err, got)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("already-present took %s, should be instant", elapsed)
	}

	// Registers late -> returns once it lands, well before the timeout.
	go func() {
		time.Sleep(1200 * time.Millisecond)
		c.Register(ctx, peers.Peer{Agent: "late", Machine: "m2", Session: "s2"})
	}()
	start = time.Now()
	if got, err = waitFor(c, "late", 15*time.Second); err != nil || got.Machine != "m2" {
		t.Fatalf("late-arrival: %v %+v", err, got)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("late-arrival took %s — not returning promptly", elapsed)
	}

	// Never registers -> times out with an error, does not hang.
	start = time.Now()
	if _, err = waitFor(c, "ghost", 2*time.Second); err == nil {
		t.Fatal("expected timeout error for an agent that never registers")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timeout overran: %s", elapsed)
	}
}

// --- embedded JetStream helpers (main package copy; the root package's are
// unexported to it) ---

func runTestServer(t *testing.T) *natsserver.Server {
	t.Helper()
	s, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(s.Shutdown)
	return s
}

func newTestClient(t *testing.T, s *natsserver.Server) *peers.Client {
	t.Helper()
	c, err := peers.Connect(s.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

// Reaping must never destroy undelivered mail — inbox-webapp held a real
// message for 307h, and a naive "delete stale consumers" would have eaten it.
func TestReapable(t *testing.T) {
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	recent := now.Add(-1 * time.Minute)
	week := 7 * 24 * time.Hour
	cases := []struct {
		name string
		cs   peers.ConsumerStatus
		want bool
	}{
		{"attached session", peers.ConsumerStatus{Waiting: 1, LastDelivery: &old}, false},
		{"holds undelivered mail", peers.ConsumerStatus{Pending: 1, LastDelivery: &old}, false},
		{"delivered but unacked", peers.ConsumerStatus{AckPending: 1, LastDelivery: &old}, false},
		{"recently active", peers.ConsumerStatus{LastDelivery: &recent}, false},
		{"detached, empty, ancient", peers.ConsumerStatus{LastDelivery: &old}, true},
		{"created and never used", peers.ConsumerStatus{}, true},
	}
	for _, c := range cases {
		if got := reapable(c.cs, now, week); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// Willy's xps bug: a path is unique only WITHIN a machine. Every fleet box has
// /home/willy, so an unqualified cwd comparison made a session 200 miles away
// render as "⚠ also here". Same path here is a real warning; same path on
// another machine is fleet awareness.
func TestStatusLineCoLocationIsMachineScoped(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	// The exact repro: xps session at /home/willy, jim on omarchy at /home/willy.
	xpsView := []peers.Peer{
		{Agent: "jim", Cwd: "/home/willy", Machine: "omarchy", Session: "s-jim"},
	}
	got := statusLine("xps", "", "s-xps", "/home/willy", "xps", xpsView, 0, nil)
	if strings.Contains(got, "also here") || strings.Contains(got, "with") {
		t.Errorf("cross-machine session reported as co-located: %q", got)
	}
	// Operator ruling: a peer on ANOTHER box sharing a path name is not this
	// operator's problem. Silent — not dimmed, not abbreviated. That view
	// belongs in `cp3 peers`.
	if strings.Contains(got, "jim") || strings.Contains(got, "omarchy") {
		t.Errorf("cross-machine peer must not appear in the statusline at all, got %q", got)
	}
	if got != "○ xps · not registered" {
		t.Errorf("expected a clean line with nothing appended, got %q", got)
	}

	// Same machine, same path: still a real warning.
	same := []peers.Peer{
		{Agent: "keeper", Cwd: "/w", Machine: "omarchy", Session: "s-k"},
		{Agent: "other", Cwd: "/w", Machine: "omarchy", Session: "s-o"},
	}
	got = statusLine("keeper", "keeper", "s-k", "/w", "omarchy", same, 0, nil)
	if !strings.Contains(got, "with other") {
		t.Errorf("same-machine co-location must still warn, got %q", got)
	}

	// Mixed: one here, one elsewhere — both reported, differently.
	mixed := []peers.Peer{
		{Agent: "keeper", Cwd: "/w", Machine: "omarchy", Session: "s-k"},
		{Agent: "near", Cwd: "/w", Machine: "omarchy", Session: "s-n"},
		{Agent: "far", Cwd: "/w", Machine: "raspdeck", Session: "s-f"},
	}
	got = statusLine("keeper", "keeper", "s-k", "/w", "omarchy", mixed, 0, nil)
	if !strings.Contains(got, "with near") {
		t.Errorf("same-machine peer missing: %q", got)
	}
	if strings.Contains(got, "far") || strings.Contains(got, "raspdeck") {
		t.Errorf("cross-machine peer leaked into the line: %q", got)
	}
}
