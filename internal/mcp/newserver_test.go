package mcp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	peers "github.com/WillyV3/cp3"
)

// newTestClient gives a real NATS-backed client on an isolated embedded server.
func newTestClient(t *testing.T) *peers.Client {
	t.Helper()
	ns := runServer(t)
	c, err := peers.Connect(ns.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func envFor(dir string, pid int) sessionEnv {
	return sessionEnv{cwd: dir, machine: "testbox", session: "sess-1", parentPID: pid}
}

// Startup identity is where every incident of the last two weeks lived.
func TestNewServerIdentity(t *testing.T) {
	t.Run("dir basename is the zero-config default", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		c := newTestClient(t)
		dir := t.TempDir() + "/my-project"
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
		s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 4242))
		if s.me != "my-project" {
			t.Errorf("got %q, want dir basename my-project", s.me)
		}
	})

	t.Run("ephemeral claims nothing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		c := newTestClient(t)
		e := envFor(t.TempDir(), 4243)
		e.ephemeral = true
		s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, e)
		if s.me != "" || s.configured != "" {
			t.Errorf("headless one-shot became addressable: me=%q configured=%q", s.me, s.configured)
		}
		list, _ := c.Peers(context.Background())
		if len(list) != 0 {
			t.Errorf("ephemeral session registered presence: %+v", list)
		}
	})

	t.Run("session state beats the directory (the coordinator rename bug)", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		c := newTestClient(t)
		// A previous process for THIS claude pid claimed "coordinator"...
		prev := &server{parentPID: 777, me: "coordinator", configured: "coordinator"}
		prev.writeState()
		// ...while the (syncthing-shared) directory now says something else.
		dir := t.TempDir() + "/mobile-app"
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
		s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 777))
		if s.me != "coordinator" {
			t.Errorf("continuity lost: got %q, want coordinator — the directory must not rename a live session", s.me)
		}
	})

	t.Run("collision falls back to a machine-qualified twin", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		c := newTestClient(t)
		ctx := context.Background()
		if err := c.Register(ctx, peers.Peer{Agent: "shared", Machine: "other", Session: "someone-else"}); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir() + "/shared"
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
		s, _ := newServer(ctx, c, &transport{out: &bytes.Buffer{}}, envFor(dir, 4244))
		if s.me == "shared" {
			t.Error("stole a live agent's name")
		}
		if s.me != "shared-testbox" {
			t.Errorf("got %q, want the deterministic twin shared-testbox", s.me)
		}
		if s.configured != "shared" {
			t.Errorf("configured should record the wanted name for drift repair, got %q", s.configured)
		}
	})
}

// The coordinator fossil record, reproduced and fixed: N tmux teammates spawned
// into the SAME project dir all inherit the same .claude-peers-agent marker.
// Without team-name resolution this collides N ways and leaves fallback
// suffixes (coordinator-s-14, -18, -20... 11 of them, still in the graveyard on
// the live fleet). A detected teammate must claim its OWN team-assigned name
// instead of ever touching the shared marker.
func TestNewServerPrefersTeammateNameOverSharedDirMarker(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	dir := t.TempDir() + "/coordinator"
	if err := mkdir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/.claude-peers-agent", []byte("coordinator\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The lead already claimed the shared marker name, exactly as it would
	// have by the time a teammate spawns.
	if err := c.Register(context.Background(), peers.Peer{Agent: "coordinator", Machine: "testbox", Cwd: dir, Session: "lead-session"}); err != nil {
		t.Fatal(err)
	}
	writeTeamConfig(t, "pipeline-overhaul", [2]string{"graph-agent", "%134"})
	t.Setenv("TMUX_PANE", "%134")

	s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 9001))

	if s.me != "graph-agent" {
		t.Errorf("got %q, want the team-assigned name graph-agent (not a marker collision suffix)", s.me)
	}
	if s.configured != s.me {
		t.Errorf("claimed its own name directly, should have no drift: configured=%q me=%q", s.configured, s.me)
	}
}

// Spool replay: the rover fix. A message received by a dead process must be
// returned for replay, and cleared once its replay post succeeds so it cannot
// double-deliver.
func TestNewServerSpoolReplay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	dir := t.TempDir() + "/rover"
	if err := mkdir(dir); err != nil {
		t.Fatal(err)
	}
	spoolAppend("rover", peers.Message{ID: "m1", From: "caretaker", Content: "the briefing"})

	e := envFor(dir, 4245)
	e.post = func(string) error { return nil }
	s, missed := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, e)
	if s.me != "rover" {
		t.Fatalf("identity: got %q", s.me)
	}
	if len(missed) != 1 || missed[0].msg.Content != "the briefing" {
		t.Fatalf("spool not returned for replay: %+v", missed)
	}
	s.replay(missed)
	// Cleared after post succeeds: a second startup must not replay it again.
	_, again := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, e)
	if len(again) != 0 {
		t.Errorf("spool replayed twice: %+v", again)
	}
}

// Spool entries must stay on disk until their replay post succeeds: dying
// before replay runs or hitting a post failure must not lose them.
func TestNewServerSpoolReplaySurvivesFailedPost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	dir := t.TempDir() + "/rover"
	if err := mkdir(dir); err != nil {
		t.Fatal(err)
	}
	spoolAppend("rover", peers.Message{ID: "m1", From: "caretaker", Content: "first"})
	spoolAppend("rover", peers.Message{ID: "m2", From: "caretaker", Content: "second"})

	e := envFor(dir, 4247)
	e.post = func(string) error { return errors.New("socket gone") }
	s, missed := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, e)
	if len(missed) != 2 {
		t.Fatalf("got %d missed messages, want 2", len(missed))
	}
	s.replay(missed)
	if got := spoolRead("rover"); len(got) != 2 || got[0].ID != "m1" || got[1].ID != "m2" {
		t.Fatalf("failed replay lost spool entries: %+v", got)
	}

	var posted []string
	e.post = func(text string) error { posted = append(posted, text); return nil }
	s2, missed2 := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, e)
	if len(missed2) != 2 {
		t.Fatalf("rerun got %d missed messages, want 2", len(missed2))
	}
	s2.replay(missed2)
	if len(posted) != 2 {
		t.Fatalf("rerun posted %d messages, want 2", len(posted))
	}
	if got := spoolRead("rover"); len(got) != 0 {
		t.Errorf("spool not empty after successful replay: %+v", got)
	}
}

// A reconnect landing on a suffixed twin must still find mail addressed to the
// name the sender actually used.
func TestNewServerSpoolFollowsConfiguredName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	ctx := context.Background()
	if err := c.Register(ctx, peers.Peer{Agent: "twin", Machine: "other", Session: "held"}); err != nil {
		t.Fatal(err)
	}
	spoolAppend("twin", peers.Message{ID: "m2", From: "someone", Content: "addressed to the real name"})
	dir := t.TempDir() + "/twin"
	if err := mkdir(dir); err != nil {
		t.Fatal(err)
	}
	s, missed := newServer(ctx, c, &transport{out: &bytes.Buffer{}}, envFor(dir, 4246))
	if s.me == "twin" {
		t.Fatal("should have fallen back; the name was held")
	}
	if len(missed) != 1 {
		t.Fatalf("orphaned the spool under the configured name: got %d messages, want 1", len(missed))
	}
}

func mkdir(p string) error { return os.MkdirAll(p, 0o755) }

// Mutation survivors exposed this gap: every prior test wrote BOTH Claimed and
// Wanted, so the "||" and the prev=="" fallback were never actually exercised.
// The real case is a session that ran EPHEMERAL (claimed nothing) while still
// wanting a name — its state has Wanted set and Claimed empty. If startup
// ignored that, the session would silently fall back to directory identity and
// lose the name it has been waiting to reclaim.
func TestNewServerResumesWantedNameAfterEphemeral(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	prev := &server{parentPID: 909, me: "", configured: "rover"} // ephemeral, still wanted "rover"
	prev.writeState()
	if st := ReadState(909); st.Claimed != "" || st.Wanted != "rover" {
		t.Fatalf("precondition: state should be claimed=\"\" wanted=rover, got %+v", st)
	}
	dir := t.TempDir() + "/some-other-dir"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 909))
	if s.configured != "rover" {
		t.Errorf("lost the wanted name: configured=%q, want rover", s.configured)
	}
	if s.me != "rover" {
		t.Errorf("did not reclaim the free wanted name: me=%q, want rover (directory identity would be some-other-dir)", s.me)
	}
}

// The no-drift path: configured == claimed. Spool must be drained exactly
// once, never appended twice for the same name.
func TestNewServerNoDriftDrainsSpoolOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	dir := t.TempDir() + "/solo"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	spoolAppend("solo", peers.Message{ID: "x", From: "a", Content: "once"})
	s, missed := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 910))
	if s.me != s.configured {
		t.Fatalf("expected no drift, got me=%q configured=%q", s.me, s.configured)
	}
	if len(missed) != 1 {
		t.Errorf("no-drift spool drained %d times, want exactly 1: %+v", len(missed), missed)
	}
}

// jim's xps finding, generalized: state written while connected to ANOTHER
// broker (a stray local server) is not authority on the broker we are on now.
// A remembered name that cannot be claimed here must fall through to a fresh
// claim — sitting nameless makes the session unreachable and indistinguishable
// from a broken network, which is how the island hid for two hours.
func TestNewServerFallsThroughWhenRememberedNameUnavailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestClient(t)
	ctx := context.Background()

	// State remembers "ghost-identity" (claimed on a broker we no longer use)...
	prev := &server{parentPID: 5150, me: "ghost-identity", configured: "ghost-identity"}
	prev.writeState()
	// ...and on THIS broker that name is held by a different live session.
	if err := c.Register(ctx, peers.Peer{Agent: "ghost-identity", Machine: "elsewhere", Session: "not-us"}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir() + "/real-project"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(ctx, c, &transport{out: &bytes.Buffer{}}, envFor(dir, 5150))

	if s.me == "" {
		t.Fatal("session left nameless: unreachable, and looks identical to a network fault")
	}
	if s.me == "ghost-identity" {
		t.Fatal("stole a name held by a live session on this broker")
	}
	if s.me != "real-project" {
		t.Errorf("expected fresh directory identity, got %q", s.me)
	}
}
