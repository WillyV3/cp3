package bridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func runServer(t *testing.T) *natsserver.Server {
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

// End-to-end name-loss: a bridge adapter holds a name, another session takes
// it (TTL-lapse simulation), and the bridge must EXIT with ErrNameLost —
// never keep consuming the split inbox.
func TestBridgeStopsOnNameLoss(t *testing.T) {
	srv := runServer(t)
	c, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	old := HeartbeatEvery
	HeartbeatEvery = 100 * time.Millisecond
	t.Cleanup(func() { HeartbeatEvery = old })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	runErr := make(chan error, 1)
	go func() {
		runErr <- Run(ctx, c, peers.Peer{Agent: "pi-agent", Machine: "omarchy", Session: "sess-a"}, func(string, peers.Message) error { return nil })
	}()

	// Let it claim + start heartbeating, then steal the name.
	time.Sleep(400 * time.Millisecond)
	thief, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(thief.Close)
	if err := thief.Register(context.Background(), peers.Peer{Agent: "pi-agent", Machine: "macbook1", Session: "sess-b"}); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-runErr:
		if !errors.Is(err, peers.ErrNameLost) {
			t.Fatalf("bridge exit: want ErrNameLost, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bridge kept running after losing its name")
	}
}

// Real incident (2026-09-08, inspiron-omarchy): cp3-opencode's injected
// reply-hint told the target runtime to run `cp3 send --to X` with no
// --from. OpenCode's model ran that via its own bash tool from
// opencode-serve's process tree — which never had CLAUDE_PEERS_AGENT set —
// so the reply went out under the machine's home-session identity instead of
// the bridge's. ReplyHint must always name the sender explicitly so the
// target runtime's own environment can never substitute a different one.
func TestReplyHintNamesBothSidesExplicitly(t *testing.T) {
	got := ReplyHint("inspiron-opencode", peers.Message{ID: "abc123", From: "deepseek-gpu"})
	if !strings.Contains(got, "--reply-to abc123") {
		t.Errorf("reply hint does not carry the message id back: %s", got)
	}
	if !strings.Contains(got, "--from inspiron-opencode") {
		t.Errorf("reply hint does not pin --from: %s", got)
	}
	if !strings.Contains(got, "--to deepseek-gpu") {
		t.Errorf("reply hint does not pin --to: %s", got)
	}
}

// The other half of the fix: inject must receive the name ACTUALLY claimed
// (post-fallback), not the name the adapter asked for — a collision that
// silently fell back to a suffix must not have every reply hint tell the
// runtime to claim a name it doesn't hold.
func TestBridgePassesActualClaimedNameToInject(t *testing.T) {
	srv := runServer(t)
	c, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx := context.Background()
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	// "twin" is already held by a live session on another machine, forcing
	// ClaimWithFallback to suffix.
	if err := c.Register(ctx, peers.Peer{Agent: "twin", Machine: "other", Session: "held"}); err != nil {
		t.Fatal(err)
	}

	got := make(chan string, 1)
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Run gets a client of its own: its Setup writes the client's handles
	// while this goroutine reads them through c.
	rc, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rc.Close)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(runCtx, rc, peers.Peer{Agent: "twin", Machine: "here", Session: "sess-c"}, func(actual string, m peers.Message) error {
			got <- actual
			return nil
		})
	}()
	defer func() { cancel(); <-done }()

	// The claim (and its fallback) happens in that goroutine; poll rather
	// than sleep-and-hope for it to land before sending.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if list, _ := c.Peers(ctx); slices.ContainsFunc(list, func(p peers.Peer) bool { return p.Agent == "twin-here" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("twin-here never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if _, err := c.Send(ctx, peers.Message{From: "sender", To: "twin-here", Content: "hi"}); err != nil {
		t.Fatal(err)
	}

	select {
	case actual := <-got:
		if actual != "twin-here" {
			t.Errorf("inject got %q, want the fallback name twin-here (not the requested twin)", actual)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("inject never called")
	}
}

// Real incident (2026-09-18): Run returned while the heartbeat goroutine was
// still deregistering; the caller then closed the connection and exited, the
// Deregister died mid-flight, and the name stayed "up" for the full TTL
// (30s ghost on SIGINT+SIGTERM to `cp3 subscribe`). The contract: by the time
// Run returns the name is already released, so closing immediately is safe.
func TestRunReleasesNameBeforeReturning(t *testing.T) {
	srv := runServer(t)
	observer, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(observer.Close)
	held := func() bool {
		list, _ := observer.Peers(context.Background())
		return slices.ContainsFunc(list, func(p peers.Peer) bool { return p.Agent == "leaver" })
	}
	for range 25 { // a race: one pass proves little
		c, err := peers.Connect(srv.ClientURL(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, c, peers.Peer{Agent: "leaver", Machine: "m", Session: "s"}, func(string, peers.Message) error { return nil })
		}()
		for deadline := time.Now().Add(3 * time.Second); !held(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("leaver never registered")
			}
		}
		cancel()
		<-done
		c.Close() // exactly what cmdSubscribe's deferred Close does on the way out
		if held() {
			t.Fatal("name still held after Run returned and the connection closed")
		}
	}
}

// A message the runtime took is recorded as shown; one it refused is not, so
// `cp3 status` never claims a delivery that did not happen.
func TestBridgeRecordsShownOnlyWhenInjectSucceeds(t *testing.T) {
	srv := runServer(t)
	c, err := peers.Connect(srv.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	rc, err := peers.Connect(srv.ClientURL(), "", "") // Run's own: its Setup writes the client c is read through
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rc.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, rc, peers.Peer{Agent: "taker", Machine: "m", Session: "s"}, func(_ string, m peers.Message) error {
			if m.Content == "refuse" {
				return errors.New("runtime down")
			}
			return nil
		})
	}()
	defer func() { cancel(); <-done }()
	shownBy := func(id string) string {
		st, err := c.Status(context.Background(), id)
		if err != nil || st.Shown == nil {
			return ""
		}
		return st.Shown.By
	}
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for %s", what)
			}
		}
	}
	wait("the bridge to claim its name", func() bool {
		list, _ := c.Peers(context.Background())
		return len(list) == 1
	})
	// Refused first: the inbox is ordered, so once the accepted one is shown
	// the refused one has already been through inject.
	bad := peers.Message{ID: peers.NewID(), From: "x", To: "taker", Content: "refuse"}
	ok := peers.Message{ID: peers.NewID(), From: "x", To: "taker", Content: "take"}
	c.Send(context.Background(), bad)
	c.Send(context.Background(), ok)
	wait("the accepted message's receipt", func() bool { return shownBy(ok.ID) != "" })
	if got := shownBy(ok.ID); got != "taker" {
		t.Fatalf("accepted message: shown by %q, want taker", got)
	}
	if got := shownBy(bad.ID); got != "" {
		t.Fatalf("refused message recorded as shown by %q", got)
	}
}
