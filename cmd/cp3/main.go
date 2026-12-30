// cp3 — CLI for the claude-peers v3 NATS-native network.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	peers "github.com/WillyV3/cp3"
	"github.com/WillyV3/cp3/internal/boot"
	"github.com/WillyV3/cp3/internal/bridge"
	"github.com/WillyV3/cp3/internal/claudecode"
	"github.com/WillyV3/cp3/internal/codex"
	"github.com/WillyV3/cp3/internal/mcp"
	"github.com/WillyV3/cp3/internal/opencode"
)

func connect() *peers.Client {
	c, err := boot.Connect() // auto-serves a local network if none is up
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	return c
}

func mustMachine() string {
	m, err := peers.ResolveMachine()
	if err != nil {
		fmt.Fprintln(os.Stderr, "machine:", err)
		os.Exit(1)
	}
	return m
}

// resolveSubscribeMachine picks subscribe's machine name. An older pi adapter
// passes --machine os.hostname() ("macbook1.local" on macOS); when that alias
// refers to this box, normalize to the canonical name so every runtime on one
// laptop registers under one machine name.
func resolveSubscribeMachine(flagVal, envVal string) (string, error) {
	local, localErr := peers.ResolveMachine()
	chosen := cmp.Or(flagVal, envVal)
	if chosen == "" {
		return local, localErr
	}
	if localErr == nil && local != "" && peers.SameMachine(chosen, local) {
		return local, nil
	}
	return chosen, nil
}

var version = "dev" // set by goreleaser ldflags

func main() {
	peers.Version = version
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "send":
		cmdSend(os.Args[2:])
	case "status":
		cmdStatus(os.Args[2:])
	case "peers":
		cmdPeers(os.Args[2:])
	case "watch":
		cmdWatch(os.Args[2:])
	case "register":
		cmdRegister(os.Args[2:])
	case "subscribe":
		cmdSubscribe(os.Args[2:])
	case "setup":
		cmdSetup(os.Args[2:])
	case "run":
		cmdRun(os.Args[2:])
	case "consumers":
		cmdConsumers(os.Args[2:])
	case "whoami":
		cmdWhoami(os.Args[2:])
	case "statusline":
		cmdStatusLine(os.Args[2:])
	case "version":
		fmt.Println("cp3", version)
	case "prompt":
		cmdPrompt(os.Args[2:])
	case "doctor":
		cmdDoctor(os.Args[2:])
	case "scan":
		cmdScan()
	case "tui":
		cmdTUI(os.Args[2:])
	case "release":
		cmdRelease(os.Args[2:])
	case "serve":
		cmdServe(os.Args[2:])
	case "save":
		cmdSave(os.Args[2:])
	case "restore":
		cmdRestore(os.Args[2:])
	case "seat":
		cmdSeat(os.Args[2:])
	case "mcp":
		mcp.Run()
	case "opencode":
		opencode.Run(os.Args[2:])
	case "codex":
		codex.Run(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: cp3 <serve|send|status|version|prompt|peers|whoami|watch|tui|register|subscribe|consumers|statusline|doctor|scan|release|setup|run|save|restore|seat|mcp|opencode|codex> [flags]")
}

// cmdRelease frees a name by hand: its 12-hour hold. For a name left held by
// a session that is gone for good, on a machine that cannot be asked. A name
// whose holder is still heartbeating is refused: freeing it would hand it to
// whichever session is waiting for it.
func cmdRelease(args []string) {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: cp3 release <name>")
		os.Exit(2)
	}
	c := connect()
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	roster, err := c.Peers(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
	if i := slices.IndexFunc(roster, func(p peers.Peer) bool { return p.Agent == args[0] }); i >= 0 {
		fmt.Fprintf(os.Stderr, "release: %s is held by a live session on %s; end that session instead\n", args[0], roster[i].Machine)
		os.Exit(1)
	}
	if err := c.Deregister(ctx, args[0]); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
	fmt.Println("released", args[0])
}

// consumerVerdict classifies a consumer's liveness — the check that would have
// caught the five dead v1 durables.
func consumerVerdict(cs peers.ConsumerStatus, now time.Time) string {
	switch {
	case cs.LastDelivery != nil && now.Sub(*cs.LastDelivery) < 2*time.Minute:
		return "active"
	case cs.Pending > 0:
		return "STALE" // backlog piling up, nobody draining
	default:
		return "idle"
	}
}

// heartbeatOrDie keeps presence fresh for a CLI holder (watch --as /
// register). Losing the name to another session is fatal-loud: a silent
// zombie holder is exactly the flapping bug this exists to prevent.
func heartbeatOrDie(ctx context.Context, c *peers.Client, agent, session string) {
	err := c.Heartbeat(ctx, agent, session, "", "")
	if err == nil {
		return
	}
	if errors.Is(err, peers.ErrNameLost) {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
	// expired/transient: best effort re-claim; loss stays fatal
	if _, cerr := c.Claim(ctx, peers.Peer{Agent: agent, Session: session}); cerr != nil && errors.Is(cerr, peers.ErrNameTaken) {
		fmt.Fprintln(os.Stderr, "fatal: name reclaimed by another session:", cerr)
		os.Exit(1)
	}
}

// reapable reports whether an inbox can be deleted without losing anything.
// Three conditions, all required: nobody attached (Waiting==0), nothing
// undelivered (Pending==0 — deleting a consumer discards its backlog, and
// inbox-webapp sat on a real message for 307h), and quiet longer than
// the age cutoff. Teardown is TTL-shaped on purpose: a durable inbox
// outliving its session IS the offline-delivery feature, so exit-time
// cleanup would delete the product.
func reapable(cs peers.ConsumerStatus, now time.Time, olderThan time.Duration) bool {
	if cs.Waiting > 0 || cs.Pending > 0 || cs.AckPending > 0 {
		return false
	}
	if cs.LastDelivery == nil {
		return true // created, never used
	}
	return now.Sub(*cs.LastDelivery) > olderThan
}

func cmdConsumers(args []string) {
	fs := flag.NewFlagSet("consumers", flag.ExitOnError)
	reap := fs.Bool("reap", false, "delete inboxes that are detached, empty, and idle past --older-than")
	olderThan := fs.Duration("older-than", 7*24*time.Hour, "idle cutoff for --reap")
	fs.Parse(args)
	c := connect()
	defer c.Close()
	list, err := c.Consumers(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "consumers:", err)
		os.Exit(1)
	}
	now := time.Now()
	if *reap {
		var gone, kept int
		for _, cs := range list {
			if !reapable(cs, now, *olderThan) {
				kept++
				continue
			}
			if err := c.DeleteInbox(context.Background(), cs.Name); err != nil {
				fmt.Fprintf(os.Stderr, "reap %s: %v\n", cs.Name, err)
				continue
			}
			fmt.Println("reaped", cs.Name)
			gone++
		}
		fmt.Printf("%d reaped, %d kept (attached, holding mail, or newer than %s)\n", gone, kept, *olderThan)
		return
	}
	tty := stdoutIsTTY()
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "CONSUMER\tPENDING\tACK-PENDING\tLAST-DELIVERY\tVERDICT")
	for _, cs := range list {
		last := "never"
		if cs.LastDelivery != nil {
			last = now.Sub(*cs.LastDelivery).Round(time.Second).String() + " ago"
		}
		verdict := consumerVerdict(cs, now)
		switch verdict { // last column only: ANSI would break tabwriter widths elsewhere
		case "active":
			verdict = paint(tty, cGreen, verdict)
		case "STALE":
			verdict = paint(tty, cRed, verdict)
		default:
			verdict = paint(tty, cDim, verdict)
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n", cs.Name, cs.Pending, cs.AckPending, last, verdict)
	}
	w.Flush()
}

// cmdSubscribe registers an agent and streams each inbound message to stdout as
// one JSON line — the sidecar interface for foreign-runtime adapters (e.g. the
// pi extension) that can't embed a NATS client but can read a subprocess.
func cmdSubscribe(args []string) {
	fs := flag.NewFlagSet("subscribe", flag.ExitOnError)
	agent := fs.String("agent", "", "agent name (default: this session's identity, as cp3 whoami resolves it)")
	machine := fs.String("machine", "", "machine")
	cwd := fs.String("cwd", "", "working directory")
	session := fs.String("session", "", "session id (default: sub-<pid>)")
	runtime := fs.String("runtime", "", "agent harness this subscriber speaks for: claude, pi, codex, opencode")
	fs.Parse(args)
	if *agent == "" {
		*agent = callerIdentity()
	}
	if *agent == "" {
		fmt.Fprintln(os.Stderr, "subscribe: no identity — pass --agent, set CLAUDE_PEERS_AGENT, or run from a dir with a .cp3-peer-name file")
		os.Exit(2)
	}
	resolvedMachine, err := resolveSubscribeMachine(*machine, os.Getenv("CLAUDE_PEERS_MACHINE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "subscribe:", err)
		os.Exit(1)
	}
	*machine = resolvedMachine
	if *cwd == "" {
		*cwd, _ = os.Getwd()
	}
	if *session == "" {
		*session = fmt.Sprintf("sub-%d", os.Getpid())
	}
	out := claudecode.NewStream(os.Stdout)
	inject := func(_ string, m peers.Message) error { return out.Message(m) }
	// An adapter starts this with its agent, which can be before the network
	// is up (a power cut starts every session at once). Wait for it rather
	// than leave the agent deaf. Said once: adapters may never read stderr.
	c, err := boot.Connect()
	if err != nil && boot.Unreachable(err) {
		fmt.Fprintf(os.Stderr, "subscribe: %v; retrying every 5s\n", err)
		for err != nil && boot.Unreachable(err) {
			time.Sleep(5 * time.Second)
			c, err = boot.Connect()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p := peers.Peer{Agent: *agent, Machine: *machine, Cwd: *cwd, Session: *session, Runtime: *runtime}
	hello := func(actual peers.Peer) { out.Hello(actual, os.Getpid()) }
	err = bridge.RunWithClaim(ctx, c, p, hello, inject)
	if err != nil {
		fmt.Fprintln(os.Stderr, "subscribe:", err)
		os.Exit(1)
	}
}

// cmdWhoami prints the identity a cp3 command run from this spot would send
// as: the MCP-claimed name of the enclosing Claude session when there is one,
// else the directory identity. --json for programs.
func cmdWhoami(args []string) {
	fs := flag.NewFlagSet("whoami", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine-readable: name, source, machine, cwd, mcp{claimed,wanted}")
	fs.Parse(args)
	cwd, _ := os.Getwd()
	s := claudecode.Describe(os.Getppid(), cwd)
	if *asJSON {
		json.NewEncoder(os.Stdout).Encode(s)
		return
	}
	if s.Name == "" {
		fmt.Fprintln(os.Stderr, "no identity here: set CLAUDE_PEERS_AGENT or add a .cp3-peer-name file")
		os.Exit(1)
	}
	fmt.Println(s.Name)
}

func cmdSend(args []string) {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	from := fs.String("from", "", "sender agent (defaults to this dir's identity)")
	to := fs.String("to", "", "recipient agent")
	mode := fs.String("mode", "steer", "delivery mode: steer|queue")
	replyTo := fs.String("reply-to", "", "id of the peer message this answers (from its header)")
	fs.Parse(args)
	content, err := messageText(fs.Args(), os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(2)
	}
	if *from == "" {
		*from = callerIdentity()
	}
	if *from == "" || *to == "" || content == "" {
		fmt.Fprintln(os.Stderr, "send: --to and a message are required: as arguments, or on stdin with no arguments or -")
		os.Exit(2)
	}
	c := connect()
	defer c.Close()
	ctx := context.Background()
	if err := c.Setup(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
	m := peers.Message{ID: peers.NewID(), From: *from, To: *to, Content: content, DeliverAs: *mode, ReplyTo: *replyTo}
	status, err := c.Send(ctx, m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(1)
	}
	fmt.Printf("%s · id %s\n", status.Human(*to), m.ID)
	if status == peers.Queued {
		fmt.Fprintln(os.Stderr, c.QueuedNote(ctx, *to)) // stderr: scripts read the id off stdout
	}
	if status == peers.NoInbox {
		os.Exit(3) // scripts must be able to detect a message that went nowhere
	}
}

// cmdStatus reports how far a sent message got: no receipt, shown, or
// replied. It reads the log and returns; it never waits on the recipient.
func cmdStatus(args []string) {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "status: usage: cp3 status <message-id>   (the id cp3 send printed)")
		os.Exit(2)
	}
	c := connect()
	defer c.Close()
	st, err := c.Status(context.Background(), args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "status:", err)
		os.Exit(1)
	}
	fmt.Println(st.Human())
}

// messageText is the message from argv, or from stdin when there are no
// arguments or just "-". Stdin is how a shell-driven agent sends quotes,
// backticks, $(...) and newlines without escaping them: a quoted heredoc
// passes them through verbatim. The heredoc's final newline is dropped.
func messageText(args []string, stdin io.Reader) (string, error) {
	if len(args) > 0 && !(len(args) == 1 && args[0] == "-") {
		return strings.Join(args, " "), nil
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("reading stdin: %w", err)
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// callerIdentity resolves who is sending. A `cp3 send` run from inside a
// Claude session should be attributed to that SESSION, not to whatever
// directory the shell happens to sit in — jim sent from a shell in another
// project and the message arrived attributed to "wedding-tracker", a name no
// agent has ever held. Walk up the process tree (cp3 <- bash <- claude)
// looking for a session state file; fall back to directory identity for
// genuine non-session use like crons.
func callerIdentity() string {
	cwd, _ := os.Getwd()
	return claudecode.Describe(os.Getppid(), cwd).Name
}

// parentOf returns a process's parent pid, or 0.

// waitFor blocks until agent appears in presence. Spawning a peer is
// asynchronous — tmux returns long before the session's MCP server finishes
// its handshake and claims a name — so scripts otherwise guess with `sleep N`
// and a guess that's too short reads as broken software. Polls the presence
// KV (a tiny read) rather than watching: no extra machinery, and a poll can't
// miss an agent that registered before we started looking.
func waitFor(c *peers.Client, agent string, timeout time.Duration) (peers.Peer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		list, err := c.Peers(ctx)
		if err == nil {
			for _, p := range list {
				if p.Agent == agent {
					return p, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return peers.Peer{}, fmt.Errorf("%s did not register within %s", agent, timeout)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// rosterRow is one line of `cp3 peers --json`.
//
// LastMailSecs is when this inbox last RECEIVED mail — it is NOT "last active".
// Named for what it measures so no caller renders it as activity. State is the
// activity signal, and only where the peer's terminal reports one (tmux 3.9):
// empty means unknown, never idle.
type rosterRow struct {
	Name         string `json:"name"`
	Up           bool   `json:"up"`
	Pending      uint64 `json:"pending"`
	Machine      string `json:"machine,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
	Runtime      string `json:"runtime,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Title        string `json:"title,omitempty"`
	State        string `json:"state,omitempty"`
	Version      string `json:"version,omitempty"`
	Behind       bool   `json:"behind,omitempty"`
	LastMailSecs *int64 `json:"last_mail_secs,omitempty"`
}

// rosterJSON joins presence with inboxes as a UNION, not an intersection.
// Presence alone cannot describe a peer that is DOWN, and a down peer holding
// unread mail is the row a session switcher most needs. Pending is ~always 0
// for a live peer (an attached session drains immediately), so presence-only
// output would report pending=0 for every row that has one and no row at all
// for the peers that matter.
func rosterJSON(list []peers.Peer, cons []peers.ConsumerStatus, now time.Time) []rosterRow {
	target := targetVersion(version, list)
	rows := map[string]*rosterRow{}
	for _, p := range list {
		rows[p.Agent] = &rosterRow{
			Name: p.Agent, Up: true, Machine: p.Machine, Cwd: p.Cwd, Runtime: p.Runtime, Summary: p.Summary, Title: p.Title, State: p.State, Version: p.Version,
			Behind: peerBehind(p.Version, target),
		}
	}
	for _, cs := range cons {
		name, ok := strings.CutPrefix(cs.Name, "inbox-")
		if !ok {
			continue
		}
		r := rows[name]
		if r == nil {
			r = &rosterRow{Name: name}
			rows[name] = r
		}
		r.Pending = cs.Pending
		if cs.LastDelivery != nil {
			secs := int64(now.Sub(*cs.LastDelivery).Seconds())
			r.LastMailSecs = &secs
		}
	}
	// A down inbox with no mail carries nothing a caller can act on — the name
	// is already known from wherever the caller got it, and "absent from the
	// roster" says down just as well. Emitting them means 43 dead rows against
	// 9 live ones on this fleet, growing with the consumer graveyard. Keep the
	// two rows that mean something: up, or down and holding mail.
	out := make([]rosterRow, 0, len(rows))
	for _, r := range rows {
		if r.Up || r.Pending > 0 {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func cmdPeers(args []string) {
	fs := flag.NewFlagSet("peers", flag.ExitOnError)
	wait := fs.String("wait", "", "block until this agent registers; exit 0 when it does, non-zero on timeout")
	timeout := fs.Duration("timeout", 30*time.Second, "how long --wait waits")
	asJSON := fs.Bool("json", false, "one-shot machine-readable roster: presence UNION inboxes, so down peers holding mail still appear")
	verbose := fs.Bool("verbose", false, "debugging: add each peer's cp3 version (- for a build older than 0.6.0)")
	fs.Parse(args)
	c := connect()
	defer c.Close()
	if *wait != "" {
		p, err := waitFor(c, *wait, *timeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, "peers --wait:", err)
			os.Exit(1)
		}
		fmt.Printf("%s registered on %s (%s)\n", p.Agent, p.Machine, p.Cwd)
		return
	}
	list, err := c.Peers(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "peers:", err)
		os.Exit(1)
	}
	if *asJSON {
		cons, err := c.Consumers(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, "peers --json:", err)
			os.Exit(1)
		}
		// rosterRow is a plain internal struct (strings/bool/uint64/*int64,
		// no cycles) — Marshal cannot fail on it. Checking anyway would be
		// error handling for an error that can't exist; internal/mcp's
		// sessionState marshal (statefile.go) makes the same call.
		out, _ := json.Marshal(rosterJSON(list, cons, time.Now()))
		fmt.Println(string(out))
		return
	}
	target := targetVersion(version, list)
	writePeersTarget(os.Stdout, list, *verbose, target, stdoutIsTTY())
	if b := behindTarget(list, target); b != "none" {
		fmt.Fprintf(os.Stderr, "behind: %s\n", b)
	}
}

// writePeers prints the roster table. verbose adds the cp3 build each peer
// runs; a peer on a build too old to report one shows "-".
func writePeers(out io.Writer, list []peers.Peer, verbose bool) {
	writePeersTarget(out, list, verbose, targetVersion(version, list), false)
}

func writePeersTarget(out io.Writer, list []peers.Peer, verbose bool, target string, color bool) {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	defer w.Flush()
	row := func(p peers.Peer, header bool) {
		// State goes after the columns scripts already read by position.
		cols := []string{p.Agent, cmp.Or(p.Runtime, "-"), p.Machine, p.Cwd, cmp.Or(p.State, "-")}
		if verbose {
			v := cmp.Or(p.Version, "-")
			if !header && peerBehind(p.Version, target) {
				v = paint(color, cYellow, v)
			}
			cols = append(cols, v)
		}
		fmt.Fprintln(w, strings.Join(cols, "\t"))
	}
	row(peers.Peer{Agent: "AGENT", Runtime: "RUNTIME", Machine: "MACHINE", Cwd: "CWD", State: "STATE", Version: "CP3"}, true)
	for _, p := range list {
		row(p, false)
	}
}

func cmdWatch(args []string) {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	as := fs.String("as", "", "register this watcher in presence (visible in cp3 peers, dies visibly)")
	fromStart := fs.Bool("from-start", true, "replay retained history before live events")
	fs.Parse(args)
	c := connect()
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := c.Setup(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
	if *as != "" {
		// A long-lived consumer that registers presence is a consumer whose
		// death is visible within one TTL — the anti-graveyard rule.
		host := mustMachine()
		cwd, _ := os.Getwd()
		p := peers.Peer{Agent: *as, Machine: host, Cwd: cwd, Session: fmt.Sprintf("watch-%d", os.Getpid())}
		claimOrExit(ctx, c, p, "watch")
		defer c.Release(context.Background(), p)
		go func() {
			tk := time.NewTicker(15 * time.Second)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					heartbeatOrDie(ctx, c, *as, p.Session)
				}
			}
		}()
	}
	err := c.Watch(ctx, *fromStart, func(e peers.Envelope) {
		fmt.Printf("%s  %-11s  %s  %s\n", time.UnixMilli(e.TS).Format("15:04:05"), e.Type, e.Actor, string(e.Data))
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "watch:", err)
		os.Exit(1)
	}
}

// claimOrExit takes p's name for a command a person started, or says who
// holds it and exits. These two commands used to register blind, which wrote
// over a live session's record like any other unconditional write.
func claimOrExit(ctx context.Context, c *peers.Client, p peers.Peer, cmd string) {
	holder, err := c.Claim(ctx, p)
	if errors.Is(err, peers.ErrNameTaken) {
		fmt.Fprintf(os.Stderr, "%s: name %q is held by session %s on %s\n", cmd, p.Agent, holder.Session, holder.Machine)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmd, err)
		os.Exit(1)
	}
}

func cmdRegister(args []string) {
	fs := flag.NewFlagSet("register", flag.ExitOnError)
	agent := fs.String("agent", "", "agent name")
	machine := fs.String("machine", "", "machine")
	cwd := fs.String("cwd", "", "working directory")
	session := fs.String("session", "", "session id")
	fs.Parse(args)
	if *agent == "" {
		fmt.Fprintln(os.Stderr, "register: --agent required")
		os.Exit(2)
	}
	c := connect()
	defer c.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := c.Setup(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
	if *machine == "" {
		*machine = mustMachine()
	}
	if *session == "" {
		*session = fmt.Sprintf("reg-%d", os.Getpid()) // a name is kept by a session; this process is one
	}
	p := peers.Peer{Agent: *agent, Machine: *machine, Cwd: *cwd, Session: *session}
	claimOrExit(ctx, c, p, "register")
	fmt.Printf("registered %s — heartbeating every 15s (ctrl-c to leave)\n", *agent)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = c.Release(context.Background(), p)
			fmt.Printf("deregistered %s\n", *agent)
			return
		case <-ticker.C:
			heartbeatOrDie(ctx, c, *agent, p.Session)
		}
	}
}
