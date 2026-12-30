// cp3-mcp — the Claude Code injection adapter for claude-peers v3.
//
// It is an MCP server (stdio JSON-RPC) that is ALSO a thin NATS client: peer
// messages arrive on the durable inbox and are posted into the live Claude
// session through its cross-session inbox socket (no launch flag), while
// the five tools (list_peers/send_message/set_summary/check_messages/
// claim_agent_name) are backed by the NATS event log + presence KV.
//
// The wall: this binary knows only the peers.Client API. Swapping NATS_URL /
// NATS_CREDS from localhost to a managed endpoint (e.g. Synadia Cloud) makes it
// multiplayer with zero code change — hosting is a config choice, not a rebuild.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	peers "github.com/WillyV3/cp3"
	"github.com/WillyV3/cp3/internal/boot"
)

// ---- JSON-RPC transport (stdio) ----

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type transport struct {
	// in is stdin. Lines are split here, not by a bufio.Scanner, because a
	// reload must know that no byte of a request is held in this process:
	// pending is everything read and not yet returned.
	in      io.Reader
	pending []byte
	// deadline bounds one read of in, and idle runs each time a read times
	// out with nothing pending. Both nil where stdin cannot time out.
	deadline func(time.Time) error
	idle     func()
	// out is where JSON-RPC goes. Injectable because hardcoding os.Stdout
	// made every tool handler untestable — which is how the delivery bugs
	// (ack-without-injection, success-into-the-void) shipped from a function
	// with 0% coverage. The untestability was the defect; CC was the symptom.
	out io.Writer
	mu  sync.Mutex
}

func newTransport() *transport {
	t := &transport{in: os.Stdin, out: os.Stdout}
	if in := pollableStdin(); in != nil {
		t.in, t.deadline = in, in.SetReadDeadline
	}
	return t
}

const (
	maxRequest = 1 << 20     // one JSON-RPC line
	idleEvery  = time.Second // how long a read waits before the idle hook runs
)

// read returns the next request line. While stdin is quiet it wakes every
// idleEvery and, if no part of a request has arrived, runs the idle hook.
func (t *transport) read() (rpcReq, error) {
	buf := make([]byte, 64<<10)
	for {
		if i := bytes.IndexByte(t.pending, '\n'); i >= 0 {
			var r rpcReq
			err := json.Unmarshal(t.pending[:i], &r)
			t.pending = t.pending[i+1:]
			return r, err
		}
		if len(t.pending) > maxRequest {
			return rpcReq{}, errors.New("request line too long")
		}
		if t.deadline != nil {
			t.deadline(time.Now().Add(idleEvery))
		}
		n, err := t.in.Read(buf)
		t.pending = append(t.pending, buf[:n]...)
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			if len(t.pending) == 0 && t.idle != nil {
				t.idle()
			}
		case err != nil:
			return rpcReq{}, err
		}
	}
}

func (t *transport) write(v any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	data, _ := json.Marshal(v)
	w := t.out
	if w == nil {
		w = os.Stdout
	}
	fmt.Fprintf(w, "%s\n", data)
}

func (t *transport) respond(id, result any) {
	t.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (t *transport) respondErr(id any, code int, msg string) {
	t.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

// ---- identity ----

func asFlag() string {
	for _, i := range os.Args[1:] {
		if strings.HasPrefix(i, "--as=") {
			return strings.TrimPrefix(i, "--as=")
		}
	}
	return ""
}

// claimIdentity resolves and claims this session's name. Collision policy by
// how deliberate the name was: a dir-derived default quietly takes a -2/-3
// suffix (zero-config must never error), an explicit name falls back to
// ephemeral with a loud stderr line (silently renaming a chosen identity
// would misroute messages).
func claimIdentity(ctx context.Context, c *peers.Client, p peers.Peer, source string) string {
	if p.Agent == "" {
		return ""
	}
	// Explicit names (--as flag / env, human-typed at launch) are strict: a
	// collision means ephemeral + loud, never a silent rename — messages
	// addressed to that exact name must not route to an impostor.
	if source == "flag" || source == "env" {
		holder, err := c.Claim(ctx, p)
		if err == nil {
			return p.Agent
		}
		if errors.Is(err, peers.ErrNameTaken) {
			logf("name %q held by session %s on %s; running ephemeral (pick another with --as or CLAUDE_PEERS_AGENT)",
				p.Agent, holder.Session, holder.Machine)
		} else {
			logf("claim: %v", err)
		}
		return ""
	}
	// Brief retry before falling back: with release-on-close + CAS
	// heartbeats, a held name during startup is usually a dying predecessor
	// (reconnect race), gone within a couple seconds. A live legit holder
	// costs us ~2s once, then we suffix.
	for range 2 {
		if _, err := c.Claim(ctx, p); err == nil {
			return p.Agent
		} else if !errors.Is(err, peers.ErrNameTaken) {
			break
		}
		time.Sleep(time.Second)
	}
	// File/dir-derived names fall back to a machine-qualified twin — the
	// common cause is the same synced project dir open on two machines.
	actual, err := c.ClaimWithFallback(ctx, p)
	if err != nil {
		logf("claim: %v", err)
		return ""
	}
	if actual.Agent != p.Agent {
		logf("name %q taken; running as %q", p.Agent, actual.Agent)
	}
	return actual.Agent
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ---- server state ----

type server struct {
	t          *transport
	c          *peers.Client
	me         string // claimed name; access via name()/setName()
	configured string // what identity resolution wanted (drift target); access via wanted()/setWanted()
	machine    string
	cwd        string
	session    string

	parentPID    int                     // the claude process; keys the statusline state file
	post         func(text string) error // puts text in front of the session (Inbox.Post)
	pushCancel   context.CancelFunc      // stops inbox consumption if the name is lost; guarded by mu
	heartbeating bool                    // true once heartbeat goroutine has started; guarded by mu

	// busy is held shared by anything a reload must not cut in half: a
	// message between its arrival and its ack, a heartbeat tick, a replay.
	// The reload takes it exclusively, or waits for the next quiet second.
	busy   sync.RWMutex
	reload *reloader // nil: this server never reloads itself

	// asserted is when the reconnect or lapse path last claimed the name, as
	// time since procStart (monotonic, so a clock step cannot stretch it). On a laptop wake both fire within seconds of each other;
	// the second one skips, so one wake is one register on the log.
	asserted atomic.Int64
	claimMu  sync.Mutex // one claim at a time (reassert, tryReclaim, claim_agent_name), so the second sees the first

	mu     sync.Mutex
	unread []peers.Message // received but not posted; check_messages hands them over
}

// sessionEnv is everything Run reads from the process world. Extracting it
// is what makes session startup testable at all: identity continuity, claim
// fallback, and spool replay are the highest-risk logic in cp3 (every
// identity incident so far lived here) and they were welded to boot.Connect,
// os.Stdin, and os.Exit — the last of which would kill a test binary outright.
type sessionEnv struct {
	cwd       string
	machine   string
	session   string
	asName    string // --as flag
	parentPID int
	ephemeral bool // CLAUDE_PEERS_EPHEMERAL: send-only, no presence
	post      func(text string) error
}

// newServer resolves this session's identity and returns the server plus any
// messages a previous process received but never surfaced. Pure policy: no
// dialing, no stdio, no exits, no goroutines — the caller owns those.
func newServer(ctx context.Context, c *peers.Client, t *transport, e sessionEnv) (*server, []spooled) {
	s := &server{
		t:         t,
		c:         c,
		machine:   e.machine,
		cwd:       e.cwd,
		session:   e.session,
		parentPID: e.parentPID,
		post:      e.post,
	}
	// Headless one-shots (claude -p from daemons/crons) must not become
	// addressable residents: no claim, no presence, no register event — they
	// can still send and list.
	if !e.ephemeral {
		if job := parkedJob(e.parentPID); job != "" {
			if st := ReadState(e.parentPID); st.Wanted != "" {
				s.configured = st.Wanted
			} else if st.Claimed != "" {
				s.configured = st.Claimed
			} else {
				name, source := peers.ResolveIdentity(e.cwd, e.asName)
				name, _ = preferTeammateName(name, source)
				s.configured = name
			}
			logf("parent claude parked in background job %s; starting unnamed (want %q)", job, s.configured)
		} else if st := ReadState(e.parentPID); st.Claimed != "" || st.Wanted != "" {
			// Session continuity beats directory discovery: if THIS Claude
			// session already had an identity (state file survives MCP
			// reconnects — same claude pid), take it back. Without this, an
			// MCP restart re-reads the dir file, and in syncthing-shared dirs
			// that file may name a DIFFERENT machine's agent — the root of the
			// coordinator/mobile-app involuntary-rename incident.
			s.configured = st.Wanted
			prev := st.Claimed
			if prev == "" {
				prev = st.Wanted
			}
			p := s.peer("resume")
			p.Agent = prev
			if _, err := c.Claim(ctx, p); err == nil {
				s.me = prev
				logf("resumed session identity %q", prev)
			} else {
				// The remembered name is unavailable ON THIS BROKER. State
				// written while connected elsewhere (a stray local server, a
				// different fleet) is not authority here, and neither is a
				// name a live session already holds. Falling through to a
				// fresh claim beats sitting nameless: an agent nobody can
				// address is indistinguishable from a broken network, which
				// is precisely how the xps island hid for two hours.
				logf("remembered identity %q unavailable here (%v); claiming fresh", prev, err)
				name, source := peers.ResolveIdentity(e.cwd, e.asName)
				name, source = preferTeammateName(name, source)
				if name != "" {
					s.configured = name
					s.me = claimIdentity(ctx, c, peers.Peer{Agent: name, Machine: s.machine, Cwd: s.cwd, Session: s.session, Runtime: "claude"}, source)
				}
			}
		} else {
			name, source := peers.ResolveIdentity(e.cwd, e.asName)
			name, source = preferTeammateName(name, source)
			s.configured = name
			s.me = name
			s.me = claimIdentity(ctx, c, s.peer("start"), source)
		}
	} else {
		logf("ephemeral: send-only, no presence")
	}
	s.writeState() // statusline reads identity by claude-pid, not by cwd

	// Anything a previous process received but never got in front of a human:
	// rover's exact case — acked by a process that died, so a reconnect had
	// nothing to replay from the stream. The spool has it. Read without
	// deleting so entries survive a crash during replayDelay or a failed post;
	// replay removes each entry only once s.post succeeds. Check the claimed
	// name AND the configured one: a reconnect may land on a suffixed twin
	// (rovertest -> rovertest-omarchy) while the spool sits under the name the
	// sender actually addressed. Missing that orphans the message.
	var missed []spooled
	if n := s.me; n != "" {
		for _, m := range spoolRead(n) {
			missed = append(missed, spooled{name: n, msg: m})
		}
		if s.configured != "" && s.configured != n {
			for _, m := range spoolRead(s.configured) {
				missed = append(missed, spooled{name: s.configured, msg: m})
			}
		}
	}
	return s, missed
}

// replay posts spooled messages into the session, removing each entry from its
// spool only once s.post succeeds. Entries stay on disk until shown.
func (s *server) replay(ms []spooled) {
	s.busy.RLock()
	defer s.busy.RUnlock()
	for _, e := range ms {
		s.notifyMessage(e.name, e.msg, true)
	}
}

// replayDelay lets the session finish initializing before late messages land.
var replayDelay = 2 * time.Second

// Run serves MCP over stdio until stdin closes. Thin shell: dial, read the
// world, hand policy to newServer, own the goroutines and exit codes.
func Run() {
	// Claude can close stdout or stderr before this process is finished. A
	// write to a closed pipe on either would end it by SIGPIPE with its name
	// still held; asking for the signal turns that into a failed write.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	var c *peers.Client
	err := patientIfReloaded(func() (err error) { c, err = boot.Connect(); return })
	if err != nil {
		logf("connect: %v", err)
		if t := newTransport(); boot.Unreachable(err) && t.deadline != nil {
			logf("answering Claude and retrying every %v", offlineRetry)
			serveOffline(t, err, func() error {
				c, err := boot.Connect()
				if err == nil {
					c.Close()
				}
				return err
			}, execServer)
			os.Exit(0)
		}
		os.Exit(1)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := patientIfReloaded(func() error { return c.Setup(ctx) }); err != nil {
		logf("setup: %v", err)
		os.Exit(1)
	}

	cwd, _ := os.Getwd()
	parentPID := os.Getppid()
	if old := yieldOlderSibling(parentPID); old != 0 {
		logf("stopped stale server pid %d left by this Claude session's earlier connection", old)
	}
	pArgs := parentArgs(parentPID)
	ephemeralWhy := headlessReason(os.Getenv, pArgs)
	inbox, hasInbox := InboxFromEnv()
	if ephemeralWhy == "" && !hasInbox {
		// A Claude Code without the inbox socket cannot be shown a message.
		// Joining as a named peer would take mail it never displays.
		ephemeralWhy = "no CLAUDE_CODE_MESSAGING_SOCKET (Claude Code too old to receive peer mail)"
	}
	if ephemeralWhy != "" {
		logf("ephemeral: %s — send and list only, no name, no presence", ephemeralWhy)
	}
	machine := os.Getenv("CLAUDE_PEERS_MACHINE")
	if machine == "" {
		m, err := peers.ResolveMachine()
		if err != nil && ephemeralWhy == "" {
			logf("machine: %v", err)
			os.Exit(1)
		}
		machine = m
	}
	sessID := resolveSessionID(os.Getenv, pArgs, newSession)
	s, missed := newServer(ctx, c, newTransport(), sessionEnv{
		cwd:       cwd,
		machine:   machine,
		session:   sessID,
		asName:    asFlag(),
		parentPID: parentPID,
		ephemeral: ephemeralWhy != "",
		post:      inbox.Post,
	})

	if len(missed) > 0 {
		go func(ms []spooled) {
			time.Sleep(replayDelay)
			s.replay(ms)
		}(missed)
	}
	if s.reload = newReloader(); s.reload != nil {
		s.t.idle = s.maybeReload
	}

	if n := s.name(); n != "" {
		pushCtx, pushCancel := context.WithCancel(ctx)
		s.setPushCancel(pushCancel)
		go s.pushLoop(pushCtx, n) // inject inbound peer messages into the live session
	}
	if s.name() != "" || s.wanted() != "" {
		// Runs even when ephemeral: a session that WANTED a name keeps
		// trying to pick it up as soon as it frees (zero-touch repair).
		s.ensureHeartbeat(ctx)
	}
	if want := s.wanted(); s.name() == "" && want != "" && parkedJob(s.parentPID) == "" {
		// Ephemeral from birth: claimIdentity already logged this to
		// stderr, which nobody watches in a live TUI session. A session
		// that's silently off the roster is worse than one that fails to
		// start — the same principle nameLost already applies to a
		// mid-session loss, this is its startup-collision counterpart.
		// Delayed like the spool replay above, so the notice lands after
		// the session's own startup output.
		go func(name string) {
			time.Sleep(replayDelay)
			s.notifyStartupCollision(name)
		}(want)
	}

	// Laptop wake / server bounce: re-assert presence the moment the
	// connection returns.
	c.OnReconnect(func() { s.reconnected(ctx) })

	// Names release the moment the session ends — the TTL is only the crash
	// backstop. Claude closing the MCP channel lands on the stdin-EOF path;
	// a kill lands on the signal path.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		logf("exiting on %v", <-sigCh)
		s.release()
		os.Exit(0)
	}()
	logf("serving as %q: session %s, cp3 %s", s.name(), s.session, peers.Version)
	s.serve(ctx)
	logf("exiting: Claude closed the connection")
	s.release()
}

// release deregisters this session's name (bounded; best effort). The state
// file deliberately SURVIVES: /mcp reconnect SIGTERMs this process while the
// claude session lives on, and the successor MCP resumes identity from it.
func (s *server) release() {
	p := s.peer("exit")
	if p.Agent == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.c.Release(ctx, p); err != nil {
		logf("release: %v", err)
	}
}

func (s *server) name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.me
}

func (s *server) setName(n string) {
	s.mu.Lock()
	s.me = n
	s.mu.Unlock()
}

func (s *server) wanted() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}

func (s *server) setWanted(n string) {
	s.mu.Lock()
	s.configured = n
	s.mu.Unlock()
}

func (s *server) setPushCancel(cancel context.CancelFunc) {
	s.mu.Lock()
	old := s.pushCancel
	s.pushCancel = cancel
	s.mu.Unlock()
	if old != nil {
		old()
	}
}

func (s *server) ensureHeartbeat(ctx context.Context) {
	s.mu.Lock()
	if s.heartbeating {
		s.mu.Unlock()
		return
	}
	s.heartbeating = true
	s.mu.Unlock()
	go s.heartbeat(ctx)
}

// tryReclaim is the zero-touch identity repair: while claimed ≠ configured,
// each heartbeat tick tries the configured name; the moment it frees (old
// holder released or expired) we take it, move the inbox, drop the suffix,
// and tell the session. Claim is only-if-free + CAS heartbeats, so there is
// no fight risk — just a quiet upgrade.
func (s *server) tryReclaim(ctx context.Context) {
	// claimMu spans the claim and the switch: a claim_agent_name landing in
	// between would otherwise be overwritten, leaving the name it took
	// unconsumed and this one leased with nothing heartbeating it.
	s.claimMu.Lock()
	want := s.wanted()
	old := s.name()
	if want == "" || old == want {
		s.claimMu.Unlock()
		return
	}
	p := s.peer("reclaim")
	p.Agent = want
	if _, err := s.c.Claim(ctx, p); err != nil {
		s.claimMu.Unlock()
		return // still held; try again next tick
	}
	s.switchTo(ctx, want, old)
	s.claimMu.Unlock()
	was := fmt.Sprintf("you were temporarily %q", old)
	if old == "" {
		was = "you had been running unnamed"
	}
	if raw := spoolRead(want); len(raw) > 0 {
		missed := make([]spooled, len(raw))
		for i, m := range raw {
			missed[i] = spooled{name: want, msg: m}
		}
		go s.replay(missed)
	}
	logf("reclaimed %q (was %q)", want, old)
	s.notice(fmt.Sprintf("Identity repaired: you are now %q (the name freed up; %s). No action needed.", want, was))
}

// switchTo makes name, just claimed, this session's: its inbox replaces the
// old one, and old is released so it neither sits leased to a session that no
// longer heartbeats it nor reads as queued to its senders.
func (s *server) switchTo(ctx context.Context, name, old string) {
	s.setName(name)
	pushCtx, cancel := context.WithCancel(ctx)
	s.setPushCancel(cancel) // stop draining the old name's inbox
	go s.pushLoop(pushCtx, name)
	if old != "" && old != name {
		dctx, dcancel := context.WithTimeout(ctx, 2*time.Second)
		p := s.peer("switch")
		p.Agent = old
		if err := s.c.Release(dctx, p); err != nil {
			logf("release %q: %v", old, err)
		}
		dcancel()
	}
	s.writeState()
}

// peer is this session's record for a claim; why says what prompted it.
func (s *server) peer(why string) peers.Peer {
	return peers.Peer{Agent: s.name(), Machine: s.machine, Cwd: s.cwd, Session: s.session, Runtime: "claude", Why: why}
}

func (s *server) heartbeat(ctx context.Context) {
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			s.busy.RLock()
			s.tick(ctx)
			s.busy.RUnlock()
		}
	}
}

// tick is one heartbeat: try for the wanted name, then keep the held one alive.
func (s *server) tick(ctx context.Context) {
	if job := parkedJob(s.parentPID); job != "" {
		s.park(ctx, job)
		return
	}
	s.tryReclaim(ctx)
	cur := s.name()
	if cur == "" {
		return // ephemeral: nothing to keep alive yet
	}
	title, state := s.pane()
	err := s.c.Heartbeat(ctx, cur, s.session, title, state)
	if err == nil {
		return
	}
	if errors.Is(err, peers.ErrNameLost) {
		s.nameLost(cur, err)
		return // tryReclaim keeps working the repair on the next tick
	}
	// Expired (machine slept past the TTL) or transient: reclaim.
	skipped, cerr := s.reassert(ctx, cur, "lapse")
	if skipped {
		return // the reconnect path re-asserted it a moment ago; heartbeat again next tick
	}
	if cerr != nil {
		if errors.Is(cerr, peers.ErrNameTaken) {
			s.nameLost(cur, cerr)
			return
		}
		logf("heartbeat %s: %v (reclaim: %v)", cur, err, cerr)
		return
	}
	logf("presence for %q had lapsed (%v); claimed it again", cur, err)
}

var procStart = time.Now()

// reassert claims name again after a lapse or a reconnect, unless the other
// path did so in the last ten seconds or the session has moved to another
// name since the caller read it: the switch just claimed that one, and an
// error here must be about the name the caller will hand to nameLost.
func (s *server) reassert(ctx context.Context, name, why string) (skipped bool, err error) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if s.name() != name || s.justAsserted() {
		return true, nil
	}
	if _, err := s.c.Claim(ctx, s.peer(why)); err != nil {
		return false, err
	}
	s.markAsserted()
	return false, nil
}

// reconnected claims the name again the moment the connection returns, and
// stops consuming at once if another session took it meanwhile.
func (s *server) reconnected(ctx context.Context) {
	n := s.name()
	if n == "" {
		return
	}
	rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
	defer rcancel()
	skipped, err := s.reassert(rctx, n, "reconnect")
	if errors.Is(err, peers.ErrNameTaken) {
		s.nameLost(n, err)
	} else if err == nil && !skipped {
		s.writeState()
		logf("reconnected, presence re-asserted for %q", n)
	}
}

func (s *server) markAsserted() { s.asserted.Store(int64(time.Since(procStart))) }

func (s *server) justAsserted() bool {
	n := s.asserted.Load()
	return n != 0 && time.Since(procStart)-time.Duration(n) < 10*time.Second
}

// nameLost stops inbox consumption (two sessions draining one durable inbox
// split the messages) and tells the live session in plain language. lost is
// the name the caller found taken; if the session has switched names since,
// the one it holds now is not lost and nothing happens. (Quoting lost, not a
// read after setName(""), is also what keeps the notice from saying `""`.)
func (s *server) nameLost(lost string, cause error) {
	s.claimMu.Lock()
	if s.name() != lost {
		s.claimMu.Unlock()
		logf("%q was taken (%v), but this session has moved to %q since", lost, cause, s.name())
		return
	}
	s.setPushCancel(nil)
	s.setName("") // ephemeral until tryReclaim wins the name back
	s.writeState()
	s.claimMu.Unlock()
	logf("NAME LOST: %v — inbox consumption stopped", cause)
	s.notice(fmt.Sprintf("Your peer name %q is now held by another session (%v). You have stopped receiving peer messages to avoid splitting the inbox. You can still send. No action needed: this session keeps watching and will re-claim the name automatically the moment it frees.", lost, cause))
}

// notifyStartupCollision is nameLost's counterpart for the case where this
// session never held a name at all: claimIdentity lost the race at boot.
// Kept as a separate message rather than reusing nameLost's — the two
// describe different transitions (a name taken away vs. one that was never
// available) and folding them into one generic string would make one of the
// two lie about what happened.
func (s *server) notifyStartupCollision(name string) {
	s.notice(fmt.Sprintf("Your peer name %q is currently held by another session. You are running unnamed for now — messages sent to you will not arrive until this claims the name. You can still send. No action needed: this session keeps watching and will claim it automatically the moment it frees.", name))
}

// pushLoop subscribes the durable inbox and posts each message into the live
// Claude session.
func (s *server) pushLoop(ctx context.Context, name string) {
	s.c.Subscribe(ctx, name, func(m peers.Message, ack func()) { s.deliver(name, m, ack) })
}

// deliver handles one inbox message. The ack is inside busy: a reload that
// exec'd between the post and the ack would see the message again.
func (s *server) deliver(name string, m peers.Message, ack func()) {
	s.busy.RLock()
	defer s.busy.RUnlock()
	// Durable FIRST: a message must survive this process dying before
	// the post lands. The post's own success is the receipt that clears it.
	spoolAppend(name, m)
	s.notifyMessage(name, m, false)
	ack()
}

// notice tells the session something about its own cp3 state.
func (s *server) notice(text string) {
	if err := s.post("[cp3] " + text); err != nil {
		logf("notice not delivered: %v", err)
	}
}

// notifyMessage posts one peer message into the live session and drops it from
// the spool once the socket took it; a failed post leaves it for check_messages
// and the next start. replay marks a message a previous process received but
// never surfaced, so the agent knows why it is arriving late.
func (s *server) notifyMessage(spoolName string, m peers.Message, replay bool) {
	if job := parkedJob(s.parentPID); job != "" {
		logf("message %s from %s not delivered: parent claude parked in job %s", m.ID, m.From, job)
		s.mu.Lock()
		s.unread = append(s.unread, m)
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var from peers.Peer
	for _, p := range s.peersList(ctx) {
		if p.Agent == m.From {
			from = p
			break
		}
	}
	if err := s.post(peerMessageText(m, from, replay)); err != nil {
		logf("message %s from %s not delivered: %v", m.ID, m.From, err)
		s.mu.Lock()
		s.unread = append(s.unread, m)
		s.mu.Unlock()
		return
	}
	spoolRemove(spoolName, []string{m.ID})
	s.shown(ctx, m)
}

// shown records the receipt a sender can look up with message_status.
func (s *server) shown(ctx context.Context, m peers.Message) {
	if err := s.c.Shown(ctx, m, s.name()); err != nil {
		logf("receipt for %s not recorded: %v", m.ID, err)
	}
}

// peerMessageText is a peer message as the session reads it. Claude Code
// frames socket mail as coming from another Claude session and suggests its
// own SendMessage tool, which cannot reach a cp3 peer — so the header names
// the tool that can.
func peerMessageText(m peers.Message, from peers.Peer, replay bool) string {
	where := from.Machine
	if from.Cwd != "" {
		where += " " + from.Cwd
	}
	h := fmt.Sprintf("[cp3 message %s from %s", m.ID, m.From)
	if where != "" {
		h += " (" + strings.TrimSpace(where) + ")"
	}
	h += m.ReplyClause()
	h += fmt.Sprintf(" — reply with the claude-peers send_message tool, to=%q, reply_to=%q, not SendMessage]", m.From, m.ID)
	if replay {
		h += "\n[delivered late — received while this session was restarting]"
	}
	return h + "\n" + m.Content
}

func (s *server) peersList(ctx context.Context) []peers.Peer {
	list, _ := s.c.Peers(ctx)
	return list
}

// ---- MCP loop ----

const protocolVersion = "2025-03-26"

func (s *server) serve(ctx context.Context) {
	for {
		req, err := s.t.read()
		if err != nil {
			return
		}
		switch req.Method {
		case "initialize":
			s.handleInit(req.ID)
		case "notifications/initialized":
			// ack, no-op
		case "tools/list":
			s.t.respond(req.ID, map[string]any{"tools": toolSchemas})
		case "tools/call":
			s.handleCall(ctx, req.ID, req.Params)
		default:
			if req.ID != nil {
				s.t.respondErr(req.ID, -32601, "method not found: "+req.Method)
			}
		}
	}
}

func (s *server) handleInit(id any) {
	s.t.respond(id, map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo":   map[string]any{"name": "claude-peers", "version": "3.0.0"},
		"instructions": instructions + s.fleetContext(context.Background()),
	})
}

func (s *server) fleetContext(ctx context.Context) string {
	list := s.peersList(ctx)
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n--- FLEET CONTEXT (injected at session start) ---\n%d peer(s) on the network:", len(list))
	for _, p := range list {
		label := p.Agent
		if label == "" {
			label = "session " + p.Session + " (ephemeral)"
		}
		fmt.Fprintf(&b, "\n- %s on %s", label, p.Machine)
		if p.Summary != "" {
			fmt.Fprintf(&b, " — %s", p.Summary)
		}
	}
	return b.String()
}

func toolText(t *transport, id any, format string, args ...any) {
	t.respond(id, map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprintf(format, args...)}}})
}

func toolErr(t *transport, id any, format string, args ...any) {
	t.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
		"content": []map[string]any{{"type": "text", "text": fmt.Sprintf(format, args...)}},
		"isError": true,
	}})
}

func (s *server) handleCall(ctx context.Context, id any, params json.RawMessage) {
	var call struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	}
	json.Unmarshal(params, &call)

	switch call.Name {
	case "list_peers":
		list := s.peersList(ctx)
		var b strings.Builder
		fmt.Fprintf(&b, "%d peer(s) on the network:\n", len(list))
		for _, p := range list {
			label := p.Agent
			if label == "" {
				label = "session " + p.Session + " (ephemeral — not addressable by name)"
			}
			self := ""
			if p.Session == s.session {
				self = "  ← this session"
			}
			fmt.Fprintf(&b, "\n%s on %s%s\n  CWD: %s\n", label, p.Machine, self, p.Cwd)
			if p.Summary != "" {
				fmt.Fprintf(&b, "  Summary: %s\n", p.Summary)
			}
			// Labelled distinctly from Summary: this is scraped off that
			// agent's terminal, not something it chose to tell you, and it can
			// lag the work. Shown anyway — it is the only signal at all for the
			// ~89% of peers that never call set_summary.
			if p.Title != "" {
				fmt.Fprintf(&b, "  Terminal: %s\n", p.Title)
			}
			if p.State != "" {
				fmt.Fprintf(&b, "  State: %s\n", p.State)
			}
		}
		toolText(s.t, id, "%s", b.String())

	case "send_message":
		var a struct {
			To, Message string
			ReplyTo     string `json:"reply_to"`
		}
		json.Unmarshal(call.Args, &a)
		if a.To == "" || a.Message == "" {
			toolErr(s.t, id, "send_message requires 'to' and 'message'")
			return
		}
		m := peers.Message{ID: peers.NewID(), From: s.name(), To: a.To, Content: a.Message, DeliverAs: "steer", ReplyTo: a.ReplyTo}
		status, serr := s.c.Send(ctx, m)
		if err := serr; err != nil {
			toolErr(s.t, id, "send failed: %v", err)
			return
		}
		// This string is what every agent on the fleet reads to decide whether
		// its message landed. It said "queues if offline" unconditionally,
		// which is the lie that hid the rover bug for two days.
		if status == peers.Queued {
			toolText(s.t, id, "%s · id %s\n%s", status.Human(a.To), m.ID, s.c.QueuedNote(ctx, a.To))
			return
		}
		toolText(s.t, id, "%s · id %s", status.Human(a.To), m.ID)

	case "message_status":
		var a struct{ ID string }
		json.Unmarshal(call.Args, &a)
		st, err := s.c.Status(ctx, a.ID)
		if err != nil {
			toolErr(s.t, id, "message_status failed: %v", err)
			return
		}
		toolText(s.t, id, "%s", st.Human())

	case "set_summary":
		var a struct{ Summary string }
		json.Unmarshal(call.Args, &a)
		if s.name() == "" {
			toolErr(s.t, id, "ephemeral session has no presence to summarize; start with --as=<name>")
			return
		}
		if err := s.c.SetSummary(ctx, s.name(), a.Summary); err != nil {
			toolErr(s.t, id, "set_summary failed: %v", err)
			return
		}
		toolText(s.t, id, "Summary updated.")

	case "check_messages":
		// The spool is the durable record; the memory buffer only covers
		// messages this process saw. Merge, dedup by id, clear both.
		msgs := spoolDrain(s.name())
		s.mu.Lock()
		seen := map[string]bool{}
		for _, m := range msgs {
			seen[m.ID] = true
		}
		for _, m := range s.unread {
			if !seen[m.ID] {
				msgs = append(msgs, m)
			}
		}
		s.unread = nil
		s.mu.Unlock()
		if len(msgs) == 0 {
			toolText(s.t, id, "No new messages.")
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%d message(s):\n", len(msgs))
		for _, m := range msgs {
			fmt.Fprintf(&b, "\n[message %s from %s%s] %s\n", m.ID, m.From, m.ReplyClause(), m.Content)
			s.shown(ctx, m)
		}
		toolText(s.t, id, "%s", b.String())

	case "claim_agent_name":
		var a struct{ Name string }
		json.Unmarshal(call.Args, &a)
		if a.Name == "" {
			toolErr(s.t, id, "claim_agent_name requires 'name'")
			return
		}
		// Sanitize: the name becomes a NATS subject token, and an unsanitized
		// claim would create an inbox nobody can address.
		a.Name = peers.SanitizeName(a.Name)
		if a.Name == "" {
			toolErr(s.t, id, "invalid agent name")
			return
		}
		s.claimMu.Lock() // one claim-and-switch at a time; see tryReclaim
		old := s.name()
		p := s.peer("asked")
		p.Agent = a.Name
		holder, err := s.c.Claim(ctx, p)
		if err == nil {
			s.setWanted(a.Name)
			s.switchTo(ctx, a.Name, old)
		}
		s.claimMu.Unlock()
		if err == peers.ErrNameTaken {
			toolErr(s.t, id, "name %q already held by session %s on %s", a.Name, holder.Session, holder.Machine)
			return
		} else if err != nil {
			toolErr(s.t, id, "claim failed: %v", err)
			return
		}
		s.ensureHeartbeat(ctx) // start presence upkeep if none is running yet
		toolText(s.t, id, "Claimed agent name %q for this session.", a.Name)

	default:
		s.t.respondErr(id, -32602, "unknown tool: "+call.Name)
	}
}

// ---- helpers ----

func hostname() string { return peers.Machine() }

func newSession() string {
	// ponytail: pid is unique enough for a session handle; no uuid dep.
	return fmt.Sprintf("s-%d", os.Getpid())
}

// resolveSessionID picks this server's session handle. An explicit
// CLAUDE_SESSION_ID (including one carried across a reload) wins. A reload
// from an older binary that did not export CLAUDE_SESSION_ID keeps the
// pid-based fallback ("s-<pid>") rather than switching to the parent's
// --resume UUID and colliding with its own live presence/lease.
func resolveSessionID(getenv func(string) string, pArgs string, fallback func() string) string {
	if id := getenv(sessionIDEnv); id != "" {
		return id
	}
	if getenv(reloadedEnv) != "" {
		return fallback()
	}
	if id := resumeSessionID(pArgs); id != "" {
		return id
	}
	return fallback()
}

// mutate4go-manifest-begin
// {"version":1,"tested_at":"2026-08-18T13:02:16-04:00","module_hash":"b226870edf65c1ff1df59ec5cfb3dd1b313b779e190e20255911ac2bc15106ea","functions":[{"id":"func/newTransport","name":"newTransport","line":53,"end_line":57,"hash":"e0161ccb4339cf38c21f6d5987c769fb45a5da0aaad75c959603c1af64bce4b8"},{"id":"func/transport.read","name":"transport.read","line":59,"end_line":68,"hash":"fb40d242352229dbcb9025da67e0d867d64da0676b11e16b9f8b3011951cdfa1"},{"id":"func/transport.write","name":"transport.write","line":70,"end_line":79,"hash":"cc4e739beb63e333627992bc46d778ff6b3decc186d01fb9e8dc6e1e55ff2c3b"},{"id":"func/transport.respond","name":"transport.respond","line":81,"end_line":83,"hash":"2a2edbd65ddd12f73c91cb3c7b6568e2fa59851637fb92a073aa752069d073f9"},{"id":"func/transport.respondErr","name":"transport.respondErr","line":85,"end_line":87,"hash":"344ea7d4f031a8f001065bcc0cdde707d5d0decbf33c189a36187117c609c833"},{"id":"func/transport.notify","name":"transport.notify","line":89,"end_line":91,"hash":"8132d3f479e57e9c648e3e7e0f1181dbffc3ffa3ea05208dc388213af0ba74e2"},{"id":"func/asFlag","name":"asFlag","line":95,"end_line":102,"hash":"e69fedf5e963944f0e5d0c354af478358d52cab331680f9fabb0c38c4810b93e"},{"id":"func/claimIdentity","name":"claimIdentity","line":109,"end_line":152,"hash":"9896437b1a73af43027472ffcb4879f856d7bc8bd8f68e3480a2aa53c96b7861"},{"id":"func/parentHasChannelFlag","name":"parentHasChannelFlag","line":156,"end_line":162,"hash":"9d5fd4120e9bfca28b76b629e40799be7cbc1a0a966054e110790bcd5fccfb73"},{"id":"func/env","name":"env","line":164,"end_line":169,"hash":"d627d6d31f4af41051f59ef3993d05f8109737be419ec76b8719f4f9dda93424"},{"id":"func/newServer","name":"newServer","line":208,"end_line":267,"hash":"1c96f608dd5cf67d70b506943dec1c94ca9da1e8c0c0e3ded3df0423f10a7d92"},{"id":"func/Run","name":"Run","line":274,"end_line":353,"hash":"dd95d5173545cc013bc5d41ffc8612e337d82b7f9dc06abea3164554006e481a"},{"id":"func/server.release","name":"server.release","line":358,"end_line":367,"hash":"8f62fdd0c8b8b62cab0339b265d8c471c8c144d7fe10391b5b20d0d72d043991"},{"id":"func/server.name","name":"server.name","line":369,"end_line":373,"hash":"10578a2ed047cd88ef2c2986211bb7ba6998a2fa723f4200cd6deb66489d60fe"},{"id":"func/server.setName","name":"server.setName","line":375,"end_line":379,"hash":"6c0267825659af6901c5f114f537dffc127638c884cc6e04a08e7584895a846f"},{"id":"func/server.tryReclaim","name":"server.tryReclaim","line":386,"end_line":425,"hash":"1956899da156cd665c8e394b846bd71aa2bc2422ab91d51adbb2d4466c002f1c"},{"id":"func/server.peer","name":"server.peer","line":427,"end_line":429,"hash":"88f7d220300f3826fcebf00a89786c6998f323c91f5a0dd8d39aa5d1407deb9b"},{"id":"func/server.heartbeat","name":"server.heartbeat","line":431,"end_line":462,"hash":"084905d9f9b89c0b6c5fa018405a9ab34bd7f747a77e44c47be42fbde00d2562"},{"id":"func/server.nameLost","name":"server.nameLost","line":466,"end_line":480,"hash":"941f1beaf2b30827c7a79a11f944f5fc01d56fc2af2f3d64f20579dde6af1a7f"},{"id":"func/server.pushLoop","name":"server.pushLoop","line":485,"end_line":496,"hash":"2d9550fd60ad358c4eda7f2ed612b153d237733042c6add102f783cb6e98d4f9"},{"id":"func/server.notifyMessage","name":"server.notifyMessage","line":501,"end_line":529,"hash":"42f2b6d19617c16fa84221ea5bf79c10798d0e3fc77084dcad9a7f4ccc514eaf"},{"id":"func/server.peersList","name":"server.peersList","line":531,"end_line":534,"hash":"553b2ef919fd32d72ad52a26624dd8f3dfbe42c91d5e2190f346c06349bd49e1"},{"id":"func/server.serve","name":"server.serve","line":540,"end_line":561,"hash":"e1b1c25a40f2cc777eb56d4541def865a0755328f7d6c1f5b5ed582b2c0a9a9f"},{"id":"func/server.handleInit","name":"server.handleInit","line":563,"end_line":573,"hash":"367c23564429f50127cefa4acaa9393015c40dd08bc00acb3ba056c7c30e12b5"},{"id":"func/server.fleetContext","name":"server.fleetContext","line":575,"end_line":593,"hash":"fb9bd92a8d2a9d2c542301b3189ae870789ac1da1a7ec73b18860a4b1b173db3"},{"id":"func/toolText","name":"toolText","line":595,"end_line":597,"hash":"382773c52a6a03dc1a423d16db1c3584a70e361a4f77f9b349f4a8b3501cbba4"},{"id":"func/toolErr","name":"toolErr","line":599,"end_line":604,"hash":"98a94c26311ec12fa55b661c0143164cb193a9f732f6c44e5a85b90e452df5d2"},{"id":"func/server.handleCall","name":"server.handleCall","line":606,"end_line":731,"hash":"0a6053252649ed6d59cc14324d6b973d5d596b201ea23a79f6db15503ec5162c"},{"id":"func/hostname","name":"hostname","line":735,"end_line":738,"hash":"9818d312243f8ceb0f204bb80cb4a9c42f7a04bba87ebed368fbcebf9cbdb2b0"},{"id":"func/newSession","name":"newSession","line":740,"end_line":743,"hash":"4c4b84ea32012efb794d57b62502618474ad6f5a823cc891517f6eadf7758bfb"}]}
// mutate4go-manifest-end
