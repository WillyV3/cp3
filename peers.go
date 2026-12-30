// Package peers is a thin NATS JetStream client for the claude-peers v3 network.
// The durable event log (stream PEERS, subjects peers.>) is the source of truth;
// presence (KV PEERS_PRESENCE) is a projection. Every mutating op publishes an
// event, so any consumer subscribing peers.> sees the whole network. NATS does
// the queueing, durability and presence-TTL — this package only wires to it.
package peers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	streamName   = "PEERS"
	subjectAll   = "peers.>"
	presenceKV   = "PEERS_PRESENCE"
	presenceTTL  = 30 * time.Second
	leaseKV      = "PEERS_NAMES"
	leaseTTL     = 12 * time.Hour // how long a name stays its holder's after the holder was last heard from
	leaseRefresh = time.Hour
	maxMsgSize   = 64 * 1024
	retentionAge = 7 * 24 * time.Hour
	maxBytes     = 1 << 30            // 1GiB hard cap — drop oldest before disk fills
	dupWindow    = 2 * time.Minute    // server-side dedup: a re-published msg-id inside this window is ignored
	inboxIdle    = 7 * 24 * time.Hour // reap an inbox abandoned this long; 30d let a graveyard accumulate (40 consumers / 12 peers)
)

// EventType is the closed set of event kinds on the log.
type EventType string

const (
	EventRegister   EventType = "register"
	EventDeregister EventType = "deregister"
	EventPresence   EventType = "presence"
	EventMessage    EventType = "message"
	EventReceipt    EventType = "receipt"
)

// Version is the cp3 build this process runs, stamped into its presence
// record so a roster can show which sessions still run an old build. The
// binary sets it once at startup; it never travels with a message.
var Version string

// Envelope is the versioned wire contract every consumer builds against.
type Envelope struct {
	V     int             `json:"v"`
	ID    string          `json:"id"`
	Type  EventType       `json:"type"`
	TS    int64           `json:"ts"` // unix millis
	Actor string          `json:"actor"`
	Data  json.RawMessage `json:"data"`
}

// Peer is a network participant's presence record (KV value).
type Peer struct {
	Agent   string `json:"agent"`
	Machine string `json:"machine"`
	Cwd     string `json:"cwd"`
	Session string `json:"session"`
	// Runtime is the agent harness ("claude", "pi", "codex", "opencode"), or ""
	// when the client did not say. Shown in rosters, and used to name a twin
	// when two runtimes share a directory on one machine.
	Runtime string `json:"runtime,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Title is harvested from the agent's own terminal title, NOT set by the
	// agent. Kept separate from Summary on purpose: Summary means the agent
	// deliberately told its peers something, Title is a UI string scraped off
	// a pane and may lag the real work. Conflating "agent said" with
	// "terminal said" is the same class of error as ack-without-injection.
	Title string `json:"title,omitempty"`
	// Version is the cp3 build holding this name. Debugging only.
	Version string `json:"version,omitempty"`
	// Host and PID say which process holds the name, so a session on the same
	// machine can tell a dead holder from a sleeping one. Host is hostID, not
	// Machine: a Mac's hostname changes with the network it is on.
	// Boot names the boot the process started in: after a restart of the
	// machine nothing from before is alive, whatever now has its pid.
	Host string `json:"host,omitempty"`
	Boot string `json:"boot,omitempty"`
	PID  int    `json:"pid,omitempty"`
	// State is what the agent's terminal says it is doing ("working", "idle",
	// "done", "blocked", "error"), or "" where nothing reports it.
	State string `json:"state,omitempty"`
	// Why is the reason for this registration ("start", "reconnect", "lapse",
	// "reclaim"), for whoever reads the log after an incident.
	Why string `json:"why,omitempty"`
	TS  int64  `json:"ts"`
}

// Message is a peer-to-peer message payload.
type Message struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Content   string `json:"content"`
	DeliverAs string `json:"deliverAs"`
	TS        int64  `json:"ts"`
	// ReplyTo is the ID of the message this one answers. Quote is the first
	// line of that message, filled in by Send, so whoever reads the reply
	// sees what it is a reply to without keeping any state of their own.
	ReplyTo string `json:"replyTo,omitempty"`
	Quote   string `json:"quote,omitempty"`
}

// ReplyClause says what a message answers, for the header an adapter puts
// above it. Empty for a message that is not a reply.
func (m Message) ReplyClause() string {
	if m.ReplyTo == "" {
		return ""
	}
	if m.Quote == "" {
		return ", replying to your message " + m.ReplyTo
	}
	return fmt.Sprintf(", replying to your message %s (%q)", m.ReplyTo, m.Quote)
}

// Client wraps a NATS connection + JetStream + the presence KV.
type Client struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	kv     jetstream.KeyValue
	leases jetstream.KeyValue
}

// ConnectFromEnv dials using NATS_URL (default nats://127.0.0.1:4222), NATS_CREDS
// (a .creds file) and a token — the single place auth is resolved so every
// binary authenticates the same way. Token resolution: NATS_TOKEN env, then the
// file named by NATS_TOKEN_FILE, then ~/.config/cp3/token. The file paths keep
// the secret out of argv, JSON config, and dotfile-synced shell rc, and are
// re-read on every reconnect so a broker token rotation does not require
// restarting clients.
func ConnectFromEnv() (*Client, error) {
	url := URLFromEnv()
	creds := os.Getenv("NATS_CREDS")
	if token := os.Getenv("NATS_TOKEN"); token != "" {
		return Connect(url, creds, token)
	}
	path := os.Getenv("NATS_TOKEN_FILE")
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".config", "cp3", "token")
		}
	}
	if path != "" {
		if initial := readTokenFile(path); initial != "" {
			return connect(url, creds, "", tokenFileHandler(path, initial))
		}
	}
	return Connect(url, creds, "")
}

func readTokenFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// tokenFileHandler returns a TokenHandler that re-reads path on each connect
// or reconnect, falling back to the last good value if the file cannot be read
// or is temporarily empty.
func tokenFileHandler(path, initial string) nats.AuthTokenHandler {
	var mu sync.Mutex
	last := initial
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		if tok := readTokenFile(path); tok != "" {
			last = tok
		}
		return last
	}
}

// OnReconnect registers f to run each time the underlying NATS connection is
// re-established (laptop wake, server bounce). Presence holders use it to
// re-claim immediately instead of waiting for the next heartbeat tick.
func (c *Client) OnReconnect(f func()) {
	c.nc.SetReconnectHandler(func(*nats.Conn) { f() })
}

// URLFromEnv resolves the server url the same way ConnectFromEnv does:
// NATS_URL env, then ~/.config/cp3/url, then localhost.
func URLFromEnv() string {
	if url := os.Getenv("NATS_URL"); url != "" {
		return url
	}
	if url := strings.TrimSpace(readConfigFile("url")); url != "" {
		return url // hooks/statusline have no shell env
	}
	return "nats://127.0.0.1:4222"
}

// replicasFromEnv is how many servers of a NATS cluster keep a copy of the log
// and the roster: CP3_REPLICAS, then ~/.config/cp3/replicas. 0 means not set.
// Only a clustered server can honour more than 1; a single server refuses it.
func replicasFromEnv() (int, error) {
	v := os.Getenv("CP3_REPLICAS")
	if v == "" {
		v = strings.TrimSpace(readConfigFile("replicas"))
	}
	if v == "" {
		return 0, nil
	}
	// ponytail: no range check here; the server refuses a count it cannot keep.
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("replicas: %q is not a number", v)
	}
	return n, nil
}

// readConfigFile returns the contents of ~/.config/cp3/<name>, or "".
func readConfigFile(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(home, ".config", "cp3", name))
	if err != nil {
		return ""
	}
	return string(b)
}

// Connect dials NATS. creds is a path to a .creds file and token is a plain auth
// token; either may be "" (empty both = no auth). creds wins if both are set.
func Connect(url, creds, token string) (*Client, error) {
	return connect(url, creds, token, nil)
}

func connect(url, creds, token string, tokenHandler nats.AuthTokenHandler) (*Client, error) {
	// Reconnect forever with backoff so a NATS blip doesn't drop an agent off
	// the network (matches the v1 broker's resilience). IgnoreAuthErrorAbort
	// keeps reconnects retrying across a broker token rotation instead of
	// closing the connection after two auth errors. Deliberately NOT
	// RetryOnFailedConnect: the INITIAL connect must fail fast on a bad token/URL
	// so misconfig surfaces immediately instead of retrying silently.
	opts := []nats.Option{
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.IgnoreAuthErrorAbort(),
	}
	switch {
	case creds != "":
		opts = append(opts, nats.UserCredentials(creds))
	case tokenHandler != nil:
		opts = append(opts, nats.TokenHandler(tokenHandler))
	case token != "":
		opts = append(opts, nats.Token(token))
	}
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("nats connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	return &Client{nc: nc, js: js}, nil
}

// Close releases the connection.
func (c *Client) Close() { c.nc.Close() }

// NATS exposes the raw connection for advanced uses (e.g. the fleet-compat
// projector publishing legacy fleet.* events). Prefer the typed methods.
func (c *Client) NATS() *nats.Conn { return c.nc }

// Setup ensures the PEERS stream (the log) and PEERS_PRESENCE KV exist.
// Idempotent — safe to call on every start.
func (c *Client) Setup(ctx context.Context) error {
	replicas, err := replicasFromEnv()
	if err != nil {
		return err
	}
	if replicas == 0 {
		// Not configured here: keep what the server has. An update that names
		// no replica count means one, so a client without the setting would
		// otherwise scale a clustered log back down to a single copy.
		s, err := c.js.Stream(ctx, streamName)
		switch {
		case err == nil:
			replicas = s.CachedInfo().Config.Replicas
		case !errors.Is(err, jetstream.ErrStreamNotFound):
			return fmt.Errorf("read stream: %w", err)
		}
	}
	_, err = c.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       streamName,
		Replicas:   replicas,
		Subjects:   []string{subjectAll},
		Storage:    jetstream.FileStorage,
		MaxAge:     retentionAge,
		MaxBytes:   maxBytes,
		MaxMsgSize: maxMsgSize,
		Discard:    jetstream.DiscardOld, // when full, drop oldest — never reject a new event
		Duplicates: dupWindow,            // idempotent publish: same Nats-Msg-Id inside the window = one event
	})
	if err != nil {
		return fmt.Errorf("create stream: %w", err)
	}
	kv, err := c.js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:   presenceKV,
		TTL:      presenceTTL,
		Replicas: replicas,
	})
	if err != nil {
		return fmt.Errorf("create kv: %w", err)
	}
	c.kv = kv
	// A bucket of its own: every client resets the presence bucket's TTL on
	// start, so a longer one there would not survive an older client.
	if c.leases, err = c.js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:   leaseKV,
		TTL:      leaseTTL,
		Replicas: replicas,
	}); err != nil {
		return fmt.Errorf("create lease kv: %w", err)
	}
	return nil
}

// kvBucket lazily binds the KV so read-only callers (peers) don't need Setup.
func (c *Client) kvBucket(ctx context.Context) (jetstream.KeyValue, error) {
	if c.kv != nil {
		return c.kv, nil
	}
	kv, err := c.js.KeyValue(ctx, presenceKV)
	if err != nil {
		return nil, fmt.Errorf("bind kv: %w", err)
	}
	c.kv = kv
	return kv, nil
}

// NewID returns a fresh ID. A caller that needs to tell its user a message's
// ID sets it on the Message before Send; Send assigns one otherwise.
func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func nowMillis() int64 { return time.Now().UnixMilli() }

// publish marshals data into an envelope and appends it to the log.
func (c *Client) publish(ctx context.Context, subject string, t EventType, actor string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal %s data: %w", t, err)
	}
	env := Envelope{V: 1, ID: NewID(), Type: t, TS: nowMillis(), Actor: actor, Data: raw}
	body, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal envelope: %w", err)
	}
	// Msg-ID = envelope ID: if the client's internal retry re-sends after a lost
	// ack, JetStream dedups within dupWindow — at-least-once becomes exactly-once
	// on the log, so consumers never see the same event twice.
	if _, err := c.js.Publish(ctx, subject, body, jetstream.WithMsgID(env.ID)); err != nil {
		return fmt.Errorf("publish %s: %w", subject, err)
	}
	return nil
}

// ensureInbox creates (idempotently) the durable consumer that makes a name
// reachable. One definition, shared by Register and Subscribe, so presence and
// deliverability can never be created from two different shapes.
func (c *Client) ensureInbox(ctx context.Context, agent string) (jetstream.Consumer, error) {
	if err := validRecipient(agent); err != nil {
		return nil, err
	}
	// Durable so messages sent while offline drain on reconnect;
	// InactiveThreshold reaps a name abandoned for good.
	cons, err := c.js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
		Durable:           "inbox-" + agent,
		FilterSubject:     "peers.msg." + agent,
		AckPolicy:         jetstream.AckExplicitPolicy,
		InactiveThreshold: inboxIdle,
	})
	if err != nil {
		return nil, fmt.Errorf("create inbox consumer: %w", err)
	}
	return cons, nil
}

// Register records presence in the KV and emits a register event.
//
// INVARIANT: on the roster means reachable. The inbox is created with the
// presence record, never after it, because the alternative shipped: cp3
// register published presence with no consumer, so every message to that name
// landed in the log addressed to nobody while the sender was told "sent".
// Presence without a mailbox is not a peer, it is a decoy.
func (c *Client) Register(ctx context.Context, p Peer) error {
	if p.TS == 0 {
		p.TS = nowMillis()
	}
	if _, err := c.ensureInbox(ctx, p.Agent); err != nil {
		return err
	}
	if err := c.putPresence(ctx, p); err != nil {
		return err
	}
	return c.publish(ctx, "peers.lifecycle.register", EventRegister, p.Agent, p)
}

func (c *Client) putPresence(ctx context.Context, p Peer) error {
	return c.writePresence(ctx, p, func(kv jetstream.KeyValue, val []byte) error {
		_, err := kv.Put(ctx, p.Agent, val)
		return err
	})
}

// writePresence stores p's record through write, which decides whether the
// write is unconditional (Put) or only lands on the record its caller read.
func (c *Client) writePresence(ctx context.Context, p Peer, write func(kv jetstream.KeyValue, val []byte) error) error {
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return err
	}
	if p.Version == "" {
		p.Version = Version
	}
	val, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal peer: %w", err)
	}
	if err := write(kv, val); err != nil {
		return fmt.Errorf("kv put %s: %w", p.Agent, err)
	}
	return nil
}

// ErrNameTaken is returned by Claim when a live session already holds the name.
var ErrNameTaken = errors.New("agent name already held")

// lease takes or renews p's hold on its name; fresh says the name was not
// already p's. ErrNameTaken comes with the holder; jetstream.ErrKeyExists
// means another claim got there between the read and the write, and the
// caller should look again.
func (c *Client) lease(ctx context.Context, p Peer) (holder *Peer, fresh bool, err error) {
	kv, err := c.leaseBucket(ctx)
	if err != nil {
		return nil, false, err
	}
	val, err := json.Marshal(p)
	if err != nil {
		return nil, false, fmt.Errorf("marshal peer: %w", err)
	}
	entry, err := kv.Get(ctx, p.Agent)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		fresh = true
		_, err = kv.Create(ctx, p.Agent, val)
	case err != nil:
		return nil, false, fmt.Errorf("lease get %s: %w", p.Agent, err)
	default:
		var h Peer
		readable := json.Unmarshal(entry.Value(), &h) == nil
		// An empty session id is nobody in particular and matches no lease.
		mine := readable && h.Session == p.Session && p.Session != ""
		if readable && !mine && !h.deadFor(p) {
			return &h, false, ErrNameTaken
		}
		fresh = !mine
		_, err = kv.Update(ctx, p.Agent, val, entry.Revision())
	}
	if err != nil {
		return nil, fresh, fmt.Errorf("lease %s: %w", p.Agent, err)
	}
	return nil, fresh, nil
}

func (c *Client) leaseBucket(ctx context.Context) (jetstream.KeyValue, error) {
	if c.leases != nil {
		return c.leases, nil
	}
	kv, err := c.js.KeyValue(ctx, leaseKV)
	if err != nil {
		return nil, fmt.Errorf("bind lease kv: %w", err)
	}
	c.leases = kv
	return kv, nil
}

// deadFor reports whether p's process is known to be gone, which only a
// claimant on p's own machine can know: the machine has restarted since, or
// the process no longer exists. False whenever that cannot be known, which is
// every other machine.
// ponytail: a pid the OS has since given to another process reads as alive,
// and the name then waits out the lease (`cp3 release` frees it by hand).
//
// The machine's name has to agree as well as its id. The id alone is shared
// by a cloned disk or a home directory two Macs both mount, and there the
// holder's pid is missing only because it is another machine's.
// ponytail: a machine renamed after its session died cannot prove the death
// either, and that name waits out the lease or `cp3 release`.
func (p Peer) deadFor(claimant Peer) bool {
	if claimant.Host == "" || p.Host != claimant.Host || !SameMachine(p.Machine, claimant.Machine) || p.PID <= 0 {
		return false
	}
	if p.Boot != "" && claimant.Boot != "" && p.Boot != claimant.Boot {
		return true
	}
	return errors.Is(syscall.Kill(p.PID, 0), syscall.ESRCH)
}

// SameMachine reports whether a record's machine name is the claimant's. A
// box is known by every name it has gone by: cp3 0.8.1 and older took the
// hostname, which on a Mac says "macbook1.local" one hour and something else
// the next, and newer builds take its LocalHostName ("macbook1"). Without this
// a Mac session that died before an upgrade could never be proved dead by
// the session that replaced it.
// ponytail: aliases are read when asked; a name the box no longer answers to
// still waits out the lease or `cp3 release`.
func SameMachine(recorded, claimant string) bool {
	if recorded == claimant {
		return true
	}
	if recorded == "" || claimant == "" {
		return false
	}
	me := Machine()
	if me == "" || claimant != me {
		return false // a claimant naming another box (tests, CLAUDE_PEERS_MACHINE) gets no aliases
	}
	h, _ := os.Hostname()
	for _, alias := range []string{h, strings.TrimSuffix(h, ".local"), claimant + ".local"} {
		if alias != "" && recorded == alias {
			return true
		}
	}
	return false
}

// hostID names this machine for one question: is a name's holder a process
// here. Not the hostname, which changes. Three parts: a random id kept in the
// data directory; the OS's machine id, so Linux machines sharing a home
// directory over a network differ; and the pid namespace, so a container
// sharing it differs too. Its pids are not this machine's.
// ponytail: Macs that share a home directory over a network share the id.
var hostID = sync.OnceValue(func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, ".local", "share", "cp3", "host-id")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ""
	}
	// Create-if-absent, then read: two first runs at once must agree.
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.WriteString(NewID() + "\n")
		f.Close()
	}
	b, _ := os.ReadFile(path)
	id := strings.TrimSpace(string(b))
	if id == "" {
		return ""
	}
	machine, _ := os.ReadFile("/etc/machine-id")
	ns, _ := os.Readlink("/proc/self/ns/pid") // both Linux only; empty elsewhere
	return id + "/" + strings.TrimSpace(string(machine)) + "/" + ns
})

// bootID changes when the machine restarts. "" where it cannot be read, and
// then a restart is not evidence: only a missing process is.
// ponytail: Linux only. macOS has kern.boottime, but it is a wall-clock time
// that moves when the clock is set, and a false "restarted" would take a live
// session's name. A Mac that crashes and reuses the pid waits out the lease.
var bootID = sync.OnceValue(func() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
})

// Claim registers p only if the name is free (or already held by p's own
// session). Returns ErrNameTaken + the current holder otherwise.
//
// The name is free only when the read says so: a read that fails is not an
// answer, and the claim fails with it. The write is conditional too. A free
// name is created, and p's own record is updated at the revision that was
// read, so a claim can never land on top of a record it has not seen. Both
// used to be a blind Put, and a Mac waking from sleep took "coordinator" from
// the session that held it.
//
// Presence says who is awake; the name is held by a lease that outlives it.
// A holder that stops answering (a laptop asleep) keeps its name for
// leaseTTL. Only its own machine can call it dead sooner: a claimant there
// sees that the holder's process is gone and takes the name at once. From
// anywhere else, silence is not death. Clients older than 0.8.0 know nothing
// of the lease and can still take a name whose presence has lapsed.
func (c *Client) Claim(ctx context.Context, p Peer) (_ *Peer, err error) {
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return nil, err
	}
	if p.TS == 0 {
		p.TS = nowMillis()
	}
	if p.PID == 0 {
		p.PID = os.Getpid()
	}
	if p.Host == "" {
		p.Host, p.Boot = hostID(), bootID()
	}
	// A claim that fails must not leave the name leased or present for this
	// session: a write cancelled after reaching the server, or a failed
	// register publish, would leave a ghost on the roster or a 12h lease.
	tookLease, tookPresence := false, false
	defer func() {
		if err == nil || p.Session == "" || (!tookLease && !tookPresence) {
			return
		}
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if tookPresence {
			deleteOwned(rctx, kv, p.Agent, p.Session)
		}
		if tookLease {
			if leases, lerr := c.leaseBucket(rctx); lerr == nil {
				deleteOwned(rctx, leases, p.Agent, p.Session)
			}
		}
	}()
	// Each pass reads the name and writes against what it read. A write that
	// loses to someone else's reads again; three losses in a row is an error.
	for range 3 {
		var write func(jetstream.KeyValue, []byte) error
		freshPresence := false
		entry, err := kv.Get(ctx, p.Agent)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
			freshPresence = true
			write = func(kv jetstream.KeyValue, val []byte) error {
				_, err := kv.Create(ctx, p.Agent, val)
				return err
			}
		case err != nil:
			return nil, fmt.Errorf("kv get %s: %w", p.Agent, err)
		default:
			var holder Peer
			readable := json.Unmarshal(entry.Value(), &holder) == nil
			if readable && holder.Session != p.Session && !holder.deadFor(p) {
				return &holder, ErrNameTaken
			}
			freshPresence = !readable || holder.Session != p.Session
			write = func(kv jetstream.KeyValue, val []byte) error {
				_, err := kv.Update(ctx, p.Agent, val, entry.Revision())
				return err
			}
		}
		holder, fresh, err := c.lease(ctx, p)
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		tookLease = tookLease || fresh
		if err != nil {
			return holder, err
		}
		if _, err := c.ensureInbox(ctx, p.Agent); err != nil {
			return nil, err
		}
		if err := c.writePresence(ctx, p, write); errors.Is(err, jetstream.ErrKeyExists) {
			continue
		} else {
			tookPresence = tookPresence || freshPresence
			if err != nil {
				return nil, err
			}
		}
		return nil, c.publish(ctx, "peers.lifecycle.register", EventRegister, p.Agent, p)
	}
	return nil, fmt.Errorf("claim %s: the record kept changing under the claim", p.Agent)
}

// ClaimWithFallback claims p.Agent, falling back when another live session
// holds it. Same machine but a different runtime (claude next to pi in one
// dir) gets the runtime as the suffix: "coordinator" taken -> "coordinator-pi",
// because the runtime says WHAT the twin is. Otherwise the fallback is a
// machine-qualified name: "coordinator" taken -> "coordinator-macbook1". That is
// deterministic and says WHERE the twin lives (the usual cause: the same
// synced project dir open on two machines). If even that is taken (same dir
// twice on one machine), a session tag breaks the tie: first 4 chars, then 8,
// then the full sanitized session id (trimming the base if needed to stay
// within the 32-char name limit). Returns the Peer actually registered.
func (c *Client) ClaimWithFallback(ctx context.Context, p Peer) (Peer, error) {
	holder, err := c.Claim(ctx, p)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, ErrNameTaken) {
		return p, err
	}
	base := p.Agent
	// A runtime twin on this machine is self-describing, so it beats the
	// machine suffix. Cross-machine twins skip this and keep the machine suffix.
	if r := SanitizeName(p.Runtime); r != "" && holder != nil && SameMachine(holder.Machine, p.Machine) && holder.Runtime != p.Runtime {
		p.Agent = base + "-" + r
		if _, err := c.Claim(ctx, p); err == nil {
			return p, nil
		} else if !errors.Is(err, ErrNameTaken) {
			return p, err
		}
	}
	if m := SanitizeName(p.Machine); m != "" {
		p.Agent = base + "-" + m
		if _, err := c.Claim(ctx, p); err == nil {
			return p, nil
		} else if !errors.Is(err, ErrNameTaken) {
			return p, err
		}
	}
	if full := SanitizeName(p.Session); full != "" {
		var tried string
		for _, n := range [...]int{4, 8, len(full)} {
			tag := full
			if len(tag) > n {
				tag = strings.TrimRight(tag[:n], "-")
			}
			name := base + "-" + tag
			if len(name) > maxNameLen {
				if keep := maxNameLen - 1 - len(tag); keep > 0 {
					if prefix := strings.TrimRight(base[:min(len(base), keep)], "-"); prefix != "" {
						name = prefix + "-" + tag
					} else {
						name = tag
					}
				} else {
					name = tag
				}
			}
			if name == tried {
				continue
			}
			tried = name
			p.Agent = name
			if _, err = c.Claim(ctx, p); err == nil {
				return p, nil
			} else if !errors.Is(err, ErrNameTaken) {
				return p, err
			}
		}
	}
	return p, fmt.Errorf("all fallbacks for %q taken (holder: %s on %s): %w", base, holder.Session, holder.Machine, err)
}

// SetSummary updates an agent's presence summary (re-puts the KV record and
// emits a presence event so consumers see the change).
func (c *Client) SetSummary(ctx context.Context, agent, summary string) error {
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return err
	}
	entry, err := kv.Get(ctx, agent)
	if err != nil {
		return fmt.Errorf("kv get %s: %w", agent, err)
	}
	var p Peer
	if err := json.Unmarshal(entry.Value(), &p); err != nil {
		return fmt.Errorf("unmarshal peer: %w", err)
	}
	p.Summary = summary
	p.TS = nowMillis()
	if err := c.putPresence(ctx, p); err != nil {
		return err
	}
	return c.publish(ctx, "peers.presence", EventPresence, agent, p)
}

// ErrNameLost is returned by Heartbeat when the name is now held by a
// different session — e.g. this machine slept past the TTL and someone else
// claimed it. The caller must stop heartbeating this name: fighting over the
// key makes presence flap between machines and splits the durable inbox
// across two live sessions.
var ErrNameLost = errors.New("agent name now held by another session")

// Heartbeat refreshes presence ONLY while this session still owns the name:
// the record's session must match, and the write is a revision-CAS update so
// a racing claim can't be silently overwritten. session "" skips the
// ownership check (bare CLI use).
//
// title and state are written inside the same CAS update as TS — a separate
// write would race the revision check. "" clears them, so a title that goes
// stale or starts echoing the agent name self-heals within one interval.
func (c *Client) Heartbeat(ctx context.Context, agent, session, title, state string) error {
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return err
	}
	entry, err := kv.Get(ctx, agent)
	if err != nil {
		return fmt.Errorf("kv get %s: %w", agent, err)
	}
	var p Peer
	if err := json.Unmarshal(entry.Value(), &p); err != nil {
		return fmt.Errorf("unmarshal peer: %w", err)
	}
	if session != "" && p.Session != session {
		return fmt.Errorf("%s held by session %s on %s: %w", agent, p.Session, p.Machine, ErrNameLost)
	}
	p.Title = title
	p.State = state
	p.TS = nowMillis()
	val, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal peer: %w", err)
	}
	if _, err := kv.Update(ctx, agent, val, entry.Revision()); err != nil {
		return fmt.Errorf("kv update %s (lost race): %w", agent, err)
	}
	// The lease is looked at on every beat and written once an hour, so one
	// that went missing while presence stayed is back within a heartbeat. Its
	// age is measured between two of the broker's own timestamps: this
	// machine's clock may be hours off. A failed write is retried on the next
	// beat. A caller with no session id keeps no lease.
	if leases, err := c.leaseBucket(ctx); session != "" && err == nil {
		if e, err := leases.Get(ctx, agent); err != nil || entry.Created().Sub(e.Created()) > leaseRefresh {
			c.lease(ctx, p)
		}
	}
	return nil
}

// Deregister removes presence and emits a deregister event.
// Unconditional: reserved for operator commands (`cp3 release`) that force-free a name.
func (c *Client) Deregister(ctx context.Context, agent string) error {
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return err
	}
	// Both deletes are tried whatever the first does. A live session whose
	// records this removes finds its presence gone on its next heartbeat and
	// claims the name again, unless a waiting session got there first.
	leases, lerr := c.leaseBucket(ctx)
	if lerr == nil {
		lerr = leases.Delete(ctx, agent)
	}
	if err := errors.Join(lerr, kv.Delete(ctx, agent)); err != nil {
		return fmt.Errorf("deregister %s: %w", agent, err)
	}
	return c.publish(ctx, "peers.lifecycle.deregister", EventDeregister, agent, map[string]string{"agent": agent})
}

// Release gives up p's name only while p's session still holds each record:
// presence first, then the lease, each guarded by LastRevision so a concurrent
// claim wins. A deregister event is published only if something was deleted.
func (c *Client) Release(ctx context.Context, p Peer) error {
	if p.Agent == "" || p.Session == "" {
		return nil
	}
	kv, err := c.kvBucket(ctx)
	if err != nil {
		return err
	}
	pDel, perr := deleteOwned(ctx, kv, p.Agent, p.Session)
	var lDel bool
	leases, lerr := c.leaseBucket(ctx)
	if lerr == nil {
		lDel, lerr = deleteOwned(ctx, leases, p.Agent, p.Session)
	}
	if err := errors.Join(perr, lerr); err != nil {
		return fmt.Errorf("release %s: %w", p.Agent, err)
	}
	if pDel || lDel {
		return c.publish(ctx, "peers.lifecycle.deregister", EventDeregister, p.Agent, map[string]string{"agent": p.Agent})
	}
	return nil
}

func deleteOwned(ctx context.Context, kv jetstream.KeyValue, agent, session string) (bool, error) {
	e, err := kv.Get(ctx, agent)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var h Peer
	if json.Unmarshal(e.Value(), &h) != nil || h.Session != session {
		return false, nil
	}
	if err := kv.Delete(ctx, agent, jetstream.LastRevision(e.Revision())); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Peers returns everyone currently present (KV projection = live view).
// A missing bucket means the network has never been set up here — that is an
// empty network, not an error.
func (c *Client) Peers(ctx context.Context) ([]Peer, error) {
	kv, err := c.kvBucket(ctx)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// One watch delivers every live entry in a single round trip, then a nil
	// marker. The previous Keys()+Get-per-key loop cost N+1 round trips, and
	// at ~100ms RTT (macbook1 -> homelab over tailscale) 15 peers put every
	// roster read near 2s — past the statusline's 700ms wall, which then
	// read "peers down" on a healthy network. Measured 2026-10-10.
	w, err := kv.WatchAll(ctx, jetstream.IgnoreDeletes())
	if err != nil {
		return nil, fmt.Errorf("kv watch: %w", err)
	}
	defer w.Stop()
	var out []Peer
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case entry := <-w.Updates():
			if entry == nil {
				return out, nil // initial values delivered
			}
			var p Peer
			if json.Unmarshal(entry.Value(), &p) == nil {
				out = append(out, p)
			}
		}
	}
}

// ConsumerStatus is a liveness snapshot of one consumer on the log. Pending
// piling up with no recent delivery = an abandoned durable (the v1 graveyard).
type ConsumerStatus struct {
	Name         string
	Pending      uint64 // not yet delivered
	AckPending   int    // delivered, unacked
	Waiting      int    // outstanding pull requests: >0 means a session is attached right now
	LastDelivery *time.Time
}

// Consumers lists every consumer attached to the PEERS stream.
func (c *Client) Consumers(ctx context.Context) ([]ConsumerStatus, error) {
	s, err := c.js.Stream(ctx, streamName)
	if err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	var out []ConsumerStatus
	lister := s.ListConsumers(ctx)
	for info := range lister.Info() {
		cs := ConsumerStatus{Name: info.Name, Pending: info.NumPending, AckPending: info.NumAckPending, Waiting: info.NumWaiting}
		if info.Delivered.Last != nil {
			t := *info.Delivered.Last
			cs.LastDelivery = &t
		}
		out = append(out, cs)
	}
	if err := lister.Err(); err != nil {
		return nil, fmt.Errorf("list consumers: %w", err)
	}
	return out, nil
}

// DeliveryStatus is what actually happened to a sent message. Publishing
// always "succeeds" — the log accepts the write regardless — so reporting that
// as delivery is how a message can vanish while the sender is told it worked.
// These are three different facts and callers must see which one they got.
type DeliveryStatus string

const (
	// DeliveredLive: the recipient's inbox exists and a consumer is actively
	// waiting on it — the message goes to a running session now.
	DeliveredLive DeliveryStatus = "delivered"
	// Queued: the inbox exists but nothing is draining it. The message waits
	// durably and lands when that agent reconnects. This is the offline path
	// working as designed, not a failure.
	Queued DeliveryStatus = "queued"
	// NoInbox: NOTHING will ever receive this. No durable consumer exists for
	// the name, so the message sits in the log addressed to nobody. Presence
	// can still list the agent (see cmdRegister), which is exactly how this
	// stayed invisible.
	NoInbox DeliveryStatus = "no-inbox"
)

// Human returns a one-line description suitable for a CLI or a tool result.
func (d DeliveryStatus) Human(to string) string {
	switch d {
	case DeliveredLive:
		return fmt.Sprintf("delivered to %s (live session consuming now)", to)
	case Queued:
		return fmt.Sprintf("queued for %s (inbox exists; delivers when that agent reconnects)", to)
	default:
		return fmt.Sprintf("NOT DELIVERED: %s has no inbox — nothing is subscribed to that name, so this message will never be read. Check `cp3 peers` for the exact name, or ask them to restart their session", to)
	}
}

// QueuedNote says what the sender of queued mail needs to know and Queued alone
// does not: whether anything still holds the name, how long that inbox has
// gone unread, and when the log drops the message.
func (c *Client) QueuedNote(ctx context.Context, to string) string {
	note := "no session holds that name (or its holder runs a cp3 older than 0.8.0)"
	var h Peer
	if kv, err := c.kvBucket(ctx); err == nil {
		if e, err := kv.Get(ctx, to); err == nil && json.Unmarshal(e.Value(), &h) == nil {
			note = fmt.Sprintf("its session on %s is up (heartbeat %s ago) but was not taking mail at that moment", h.Machine, ago(time.UnixMilli(h.TS)))
		} else if leases, err := c.leaseBucket(ctx); err == nil {
			if e, err := leases.Get(ctx, to); err == nil && json.Unmarshal(e.Value(), &h) == nil {
				// The lease is renewed hourly, so its age is an upper bound on the silence.
				note = fmt.Sprintf("the name is held by a session on %s that is not answering (asleep or offline; heard from within the last %s)", h.Machine, ago(e.Created()))
			}
		}
	}
	if cons, err := c.js.Consumer(ctx, streamName, "inbox-"+to); err == nil {
		if last := cons.CachedInfo().Delivered.Last; last != nil {
			note += fmt.Sprintf("; mail there was last read %s ago", ago(*last))
		} else {
			note += "; mail there has never been read"
		}
	}
	return note + fmt.Sprintf("; unread mail is dropped after %d days", int(retentionAge.Hours()/24))
}

// ago is how long since t, to the precision a person wants: 40s, 12m, 5h, 3d.
func ago(t time.Time) string {
	switch d := time.Since(t); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// DeleteInbox removes a durable inbox consumer. Callers must check it holds
// no undelivered messages first — deleting a consumer discards its backlog.
func (c *Client) DeleteInbox(ctx context.Context, name string) error {
	return c.js.DeleteConsumer(ctx, streamName, name)
}

// ErrInvalidName is returned for a recipient that cannot be a real agent.
var ErrInvalidName = errors.New("invalid agent name")

// validRecipient rejects anything that is not already a sanitized name.
// The recipient becomes a NATS subject token, so an unchecked name is a
// subject-injection vector: ">" and "*" are wildcards, dots add subject
// levels, spaces and newlines make the publish invalid outright. Every real
// agent name is produced by SanitizeName, so a name that is not its own
// sanitized form cannot belong to any peer and must never be reported as
// queued. (Found by torture test, not by inspection.)
func validRecipient(to string) error {
	if to == "" {
		return fmt.Errorf("%w: empty", ErrInvalidName)
	}
	if SanitizeName(to) != to {
		return fmt.Errorf("%w: %q is not a valid agent name (expected %q)", ErrInvalidName, to, SanitizeName(to))
	}
	return nil
}

// Send appends a message event to peers.msg.<to> and reports what will
// actually happen to it.
func (c *Client) Send(ctx context.Context, m Message) (DeliveryStatus, error) {
	if err := validRecipient(m.To); err != nil {
		return NoInbox, err
	}
	if m.ID == "" {
		m.ID = NewID()
	}
	if m.TS == 0 {
		m.TS = nowMillis()
	}
	if m.ReplyTo != "" {
		quote, err := c.quoteOf(ctx, m.ReplyTo)
		if err != nil {
			return NoInbox, err
		}
		m.Quote = quote
	}
	// Probe BEFORE publishing: after the write the consumer may have already
	// picked it up, which would make a live agent look merely queued.
	status := c.deliveryStatus(ctx, m.To)
	if err := c.publish(ctx, "peers.msg."+m.To, EventMessage, m.From, m); err != nil {
		return status, err
	}
	if m.ReplyTo != "" && status != NoInbox {
		r := Receipt{ID: m.ReplyTo, State: receiptReplied, By: m.From, ReplyID: m.ID, TS: m.TS}
		if err := c.publishReceipt(ctx, r); err != nil {
			return status, fmt.Errorf("message %s was sent, but its reply link was not recorded: %w", m.ID, err)
		}
	}
	return status, nil
}

// ErrUnknownMessage is returned for a reply to a message ID nobody was shown.
var ErrUnknownMessage = errors.New("no such message")

// quoteOf returns the first line of the message a reply answers. The ID in a
// reply comes from a header that only a receiver which also records the shown
// receipt ever prints, so no receipt means a wrong ID.
func (c *Client) quoteOf(ctx context.Context, id string) (string, error) {
	shown, err := c.lastReceipt(ctx, id, receiptShown)
	if err != nil {
		return "", err
	}
	if shown == nil {
		return "", fmt.Errorf("%w: %q — copy the id from the message header, or send without a reply-to", ErrUnknownMessage, id)
	}
	return shown.Quote, nil
}

const (
	receiptShown   = "shown"
	receiptReplied = "replied"
)

// Receipt is what happened to a message after it was sent. The sender never
// waits on one: receipts sit on the log under peers.receipt.<id>.<state> and
// are read on demand by Status.
type Receipt struct {
	ID      string `json:"id"`                // the message this is about
	State   string `json:"state"`             // "shown" or "replied"
	By      string `json:"by"`                // whose session it reached, or who replied
	Quote   string `json:"quote,omitempty"`   // shown: first line of the original
	ReplyID string `json:"replyId,omitempty"` // replied: the reply's own ID
	TS      int64  `json:"ts"`
}

func validMessageID(id string) error {
	if id == "" || len(id) > 64 || strings.Trim(id, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-") != "" {
		return fmt.Errorf("%w: %q is not a message id", ErrUnknownMessage, id)
	}
	return nil
}

func (c *Client) publishReceipt(ctx context.Context, r Receipt) error {
	if err := validMessageID(r.ID); err != nil {
		return err
	}
	return c.publish(ctx, "peers.receipt."+r.ID+"."+r.State, EventReceipt, r.By, r)
}

// Shown records that m reached by's live session: the runtime accepted it.
// It does not mean the model read it; only a reply proves that.
func (c *Client) Shown(ctx context.Context, m Message, by string) error {
	return c.publishReceipt(ctx, Receipt{ID: m.ID, State: receiptShown, By: by, Quote: firstLine(m.Content), TS: nowMillis()})
}

// firstLine is the first non-blank line of s, cut to 80 characters.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if r := []rune(line); len(r) > 80 {
				return string(r[:79]) + "…"
			}
			return line
		}
	}
	return ""
}

// lastReceipt returns the newest receipt of one state for a message, or nil.
// ponytail: two round trips per call (stream handle, then the message); keep
// the handle on the Client if status lookups ever get hot.
func (c *Client) lastReceipt(ctx context.Context, id, state string) (*Receipt, error) {
	if err := validMessageID(id); err != nil {
		return nil, err
	}
	s, err := c.js.Stream(ctx, streamName)
	if err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}
	raw, err := s.GetLastMsgForSubject(ctx, "peers.receipt."+id+"."+state)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read receipt: %w", err)
	}
	var env Envelope
	var r Receipt
	if err := json.Unmarshal(raw.Data, &env); err != nil {
		return nil, fmt.Errorf("receipt envelope: %w", err)
	}
	if err := json.Unmarshal(env.Data, &r); err != nil {
		return nil, fmt.Errorf("receipt: %w", err)
	}
	return &r, nil
}

// MessageStatus is what the log knows about one sent message.
type MessageStatus struct {
	ID             string
	Shown, Replied *Receipt
}

// Status reports how far a sent message got. It reads the log and returns;
// nothing blocks on the recipient.
func (c *Client) Status(ctx context.Context, id string) (MessageStatus, error) {
	st := MessageStatus{ID: id}
	var err error
	if st.Shown, err = c.lastReceipt(ctx, id, receiptShown); err != nil {
		return st, err
	}
	st.Replied, err = c.lastReceipt(ctx, id, receiptReplied)
	return st, err
}

// Human is the one-line answer for a CLI or a tool result.
func (s MessageStatus) Human() string {
	at := func(ts int64) string { return time.UnixMilli(ts).Format("Jan 2 15:04:05") }
	switch {
	case s.Replied != nil:
		return fmt.Sprintf("replied: %s answered %s at %s (reply id %s)", s.Replied.By, s.ID, at(s.Replied.TS), s.Replied.ReplyID)
	case s.Shown != nil:
		return fmt.Sprintf("shown: %s reached %s's live session at %s; no reply yet", s.ID, s.Shown.By, at(s.Shown.TS))
	default:
		return fmt.Sprintf("no receipt for %s: still queued, or the recipient runs a cp3 older than 0.6.0, or the id is wrong", s.ID)
	}
}

// deliveryStatus inspects the recipient's durable inbox. Live means a pull is
// outstanding AND the name is present: a suspended laptop leaves its pull on
// the server, so a subscriber that never claimed its name reads as queued. An error reading the
// consumer is reported as Queued, not NoInbox — never claim a message is lost
// on the strength of a failed lookup.
func (c *Client) deliveryStatus(ctx context.Context, to string) DeliveryStatus {
	cons, err := c.js.Consumer(ctx, streamName, "inbox-"+to)
	if err != nil {
		if errors.Is(err, jetstream.ErrConsumerNotFound) {
			return NoInbox
		}
		return Queued
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return Queued
	}
	// NumWaiting counts outstanding pull requests: a session sitting on its
	// inbox waiting for work. Zero means the consumer exists but nobody is
	// draining it right now.
	if info.NumWaiting == 0 {
		return Queued
	}
	// A suspended laptop's pull request stays outstanding on the server long
	// after the machine stopped. Presence is the fresher signal: gone means
	// nothing has answered for 30 seconds, and the mail is waiting, not landing.
	if kv, err := c.kvBucket(ctx); err == nil {
		if _, err := kv.Get(ctx, to); errors.Is(err, jetstream.ErrKeyNotFound) {
			return Queued
		}
	}
	return DeliveredLive
}

// Subscribe delivers messages addressed to agent via a DURABLE consumer, so
// messages sent while offline drain on reconnect. Blocks until ctx is done;
// h is called for each message with an ack func it calls once handling is
// complete (poison messages are acked automatically).
func (c *Client) Subscribe(ctx context.Context, agent string, h func(m Message, ack func())) error {
	// Durable so messages sent while offline drain on reconnect; InactiveThreshold
	// reaps the consumer if the agent name is abandoned for good — no leaked
	// consumers piling up on the server (the ephemeral-session snag).
	cons, err := c.ensureInbox(ctx, agent)
	if err != nil {
		return err
	}
	cctx, err := cons.Consume(func(msg jetstream.Msg) {
		var env Envelope
		if err := json.Unmarshal(msg.Data(), &env); err != nil {
			msg.Ack() // poison message — drop, don't redeliver forever
			return
		}
		var m Message
		if err := json.Unmarshal(env.Data, &m); err != nil {
			msg.Ack()
			return
		}
		h(m, func() { msg.Ack() })
	})
	if err != nil {
		return fmt.Errorf("consume inbox: %w", err)
	}
	defer cctx.Stop()
	<-ctx.Done()
	return nil
}

// Watch delivers events on the log (the full-visibility firehose). If fromStart
// is true it replays all retained history first, else only events after now.
// Blocks until ctx is done; h is called for each envelope.
func (c *Client) Watch(ctx context.Context, fromStart bool, h func(Envelope)) error {
	policy := jetstream.DeliverNewPolicy
	if fromStart {
		policy = jetstream.DeliverAllPolicy
	}
	cons, err := c.js.OrderedConsumer(ctx, streamName, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{subjectAll},
		DeliverPolicy:  policy,
	})
	if err != nil {
		return fmt.Errorf("ordered consumer: %w", err)
	}
	cctx, err := cons.Consume(func(msg jetstream.Msg) {
		var env Envelope
		if err := json.Unmarshal(msg.Data(), &env); err != nil {
			return
		}
		h(env)
	})
	if err != nil {
		return fmt.Errorf("consume firehose: %w", err)
	}
	defer cctx.Stop()
	<-ctx.Done()
	return nil
}

// mutate4go-manifest-begin
// {"version":1,"tested_at":"2026-08-18T12:57:02-04:00","module_hash":"f65cabc9348f8da745c395e0e0279993ebd20b11a94468f98c90d17f3411f087","functions":[{"id":"func/ConnectFromEnv","name":"ConnectFromEnv","line":88,"end_line":101,"hash":"50f5f6837de4f494467ddc19beb11cfbb815c10d0005e27264321192912633a4"},{"id":"func/Client.OnReconnect","name":"Client.OnReconnect","line":106,"end_line":108,"hash":"3db0cde6a556177a99b1e63d895511acf174e29a5c007ce6faa9c0b73be7e7d1"},{"id":"func/URLFromEnv","name":"URLFromEnv","line":112,"end_line":120,"hash":"cd769827e87d02adf1fee0f7b7834b87c5f57076d1f4c65fda5f70b76ef03abb"},{"id":"func/readConfigFile","name":"readConfigFile","line":123,"end_line":133,"hash":"3767a534dafc37e88703bc13a1ed20ca23f57b97d7bf84cdfb0aa5f737003ffc"},{"id":"func/Connect","name":"Connect","line":137,"end_line":162,"hash":"9f6058ea00fdd8a5403963f523bc0ebc5530aff9b8105c2513eec5404b1b7c7d"},{"id":"func/Client.Close","name":"Client.Close","line":165,"end_line":165,"hash":"59c5791b6cdb697059690d60bfe5232f7666b0725801d52638d98539de7d43dd"},{"id":"func/Client.NATS","name":"Client.NATS","line":169,"end_line":169,"hash":"b64afca02d02fb11d3f0325a23a38dedf594c097ab7b70a98a695977a746fabc"},{"id":"func/Client.Setup","name":"Client.Setup","line":173,"end_line":196,"hash":"6e26bafe3bf968c03e2ed0c25497c87834577161053b24e0f1cff9176b289591"},{"id":"func/Client.kvBucket","name":"Client.kvBucket","line":199,"end_line":209,"hash":"b49e1a7c221d9d3a325ac713f6e7c6c373d3116d3017c195a635235d2c9fab70"},{"id":"func/newID","name":"newID","line":211,"end_line":215,"hash":"0cfba3191e5087e0a6062ff2101d18fd24136551ba191ed0ecef583b29c76bb4"},{"id":"func/nowMillis","name":"nowMillis","line":217,"end_line":217,"hash":"e6003c61d8dbaad97c3b93a8f9301b2e01f03e74f0dbc57ff0307a2b3084385f"},{"id":"func/Client.publish","name":"Client.publish","line":220,"end_line":237,"hash":"2b0f303c626c67a08b3598236a12c5017a2eed91fd7878e82e6367abc5561ded"},{"id":"func/Client.ensureInbox","name":"Client.ensureInbox","line":242,"end_line":258,"hash":"f04ea4a511ffa3f61f2d98240064011cb6b1aadd119e2411cf6fec9db7a63415"},{"id":"func/Client.Register","name":"Client.Register","line":267,"end_line":278,"hash":"a407830d6262f2b59c9799d3741589f7176437bc5498be024884b1c3b51eb0d3"},{"id":"func/Client.putPresence","name":"Client.putPresence","line":280,"end_line":293,"hash":"d90e9a0416e56bfb4e799f2e26ef6a6aa4ca4bf4c223ba830baeade53223f4c7"},{"id":"func/Client.Claim","name":"Client.Claim","line":303,"end_line":315,"hash":"8df5a323da8cb07e90a8d863427309db1ea9026f2ed8adc7c74d54cdef6f0e0b"},{"id":"func/Client.ClaimWithFallback","name":"Client.ClaimWithFallback","line":324,"end_line":350,"hash":"df19170f7fe5e87c602e047c35270ed11898524af3ee773032d08db180869750"},{"id":"func/Client.SetSummary","name":"Client.SetSummary","line":354,"end_line":373,"hash":"67f2c48f4a10f932bf5c8ea1c7ff9304bf528a2adf87059a8d06ee852bd01171"},{"id":"func/Client.Heartbeat","name":"Client.Heartbeat","line":386,"end_line":411,"hash":"70d630dc096530d968e5c333af0f358487589172d04da6d27106d823ccffff76"},{"id":"func/Client.Deregister","name":"Client.Deregister","line":414,"end_line":423,"hash":"9d164b078e5a88cfaba43feaf63d48608c5224a289a12687da2d8ec0794106c6"},{"id":"func/Client.Peers","name":"Client.Peers","line":428,"end_line":456,"hash":"1998e8b83eda0375ff625da714a34eef612ff87a880793dd43515dc1e943a7ec"},{"id":"func/Client.Consumers","name":"Client.Consumers","line":469,"end_line":488,"hash":"7888d2383b8c9955ac247529de905108eb37ad3cd7384de471d5fcdb47a0cb18"},{"id":"func/DeliveryStatus.Human","name":"DeliveryStatus.Human","line":512,"end_line":521,"hash":"d94f8d13106b32b8d13d295fa928932997cfbb2bfb7cf430f64f4833390b9208"},{"id":"func/Client.DeleteInbox","name":"Client.DeleteInbox","line":525,"end_line":527,"hash":"c871dff50cc63e5a51bedb61c51f08f2ac87a20c65fd5f38ebd86f5cb4245c86"},{"id":"func/validRecipient","name":"validRecipient","line":539,"end_line":547,"hash":"991a4016f3036154e7874b4002c02749cd6398838a07df0587bac7bb6f92b445"},{"id":"func/Client.Send","name":"Client.Send","line":551,"end_line":568,"hash":"cf10ad0932e24c4ee48d740bfe6f0ee7bfd4a6111a457a0724126739912d4b6b"},{"id":"func/Client.deliveryStatus","name":"Client.deliveryStatus","line":573,"end_line":592,"hash":"49e99643de092ac9bb61d31743671064a1120ae1a67dcd4812fb9c5a2a922ace"},{"id":"func/Client.Subscribe","name":"Client.Subscribe","line":597,"end_line":625,"hash":"29a80025c26e9980cbebf2cf58ad742404e0e715ab9b90d781ae93e07259d854"},{"id":"func/Client.Watch","name":"Client.Watch","line":630,"end_line":655,"hash":"d3b99319309db20c6dfe748503f772dd09755f55027a0e61d5aee52d90af6a7e"}]}
// mutate4go-manifest-end
