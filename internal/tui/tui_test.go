package tui

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	natsserver "github.com/nats-io/nats-server/v2/server"

	peers "github.com/WillyV3/cp3"
)

type fakeBackend struct {
	mu          sync.Mutex
	peers       []peers.Peer
	cons        []peers.ConsumerStatus
	sent        []peers.Message
	deregister  []string
	deletedCons []string
}

func (f *fakeBackend) Peers(context.Context) ([]peers.Peer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]peers.Peer, len(f.peers))
	copy(out, f.peers)
	return out, nil
}

func (f *fakeBackend) Consumers(context.Context) ([]peers.ConsumerStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]peers.ConsumerStatus, len(f.cons))
	copy(out, f.cons)
	return out, nil
}

func (f *fakeBackend) Watch(ctx context.Context, _ bool, _ func(peers.Envelope)) error {
	<-ctx.Done()
	return nil
}

func (f *fakeBackend) Send(_ context.Context, m peers.Message) (peers.DeliveryStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return peers.DeliveredLive, nil
}

func (f *fakeBackend) Deregister(_ context.Context, agent string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deregister = append(f.deregister, agent)
	return nil
}

func (f *fakeBackend) DeleteInbox(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedCons = append(f.deletedCons, name)
	return nil
}

func TestBuildRowsOrdersByUrgencyAndMarksBehind(t *testing.T) {
	list := []peers.Peer{
		{Agent: "idle-peer", Machine: "omarchy", Runtime: "claude", State: "done", Version: "0.8.3"},
		{Agent: "busy-peer", Machine: "omarchy", Runtime: "claude", State: "working", Version: "0.8.3"},
		{Agent: "stuck-peer", Machine: "macbook1", Runtime: "claude", State: "blocked", Version: "0.8.0"},
		{Agent: "dev-peer", Machine: "omarchy", Runtime: "pi", Version: "dev"},
	}
	cons := []peers.ConsumerStatus{
		{Name: "inbox-down-with-mail", Pending: 3},
		{Name: "inbox-graveyard", Pending: 0},
		{Name: "inbox-idle-peer", Pending: 1},
	}

	rows := BuildRows(list, cons, "0.8.3")
	var gotOrder []string
	for _, r := range rows {
		gotOrder = append(gotOrder, r.Name)
	}
	wantOrder := []string{"stuck-peer", "down-with-mail", "idle-peer", "busy-peer", "dev-peer"}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("urgency order = %v, want %v", gotOrder, wantOrder)
	}
	if !rows[0].Behind {
		t.Error("stuck-peer on 0.8.0 should be marked Behind against 0.8.3")
	}
	if rows[4].Behind {
		t.Error("dev-peer on 'dev' must not be marked Behind")
	}
}

func TestLogStoreCorrelatesReceiptsAndDedupesEnvelopes(t *testing.T) {
	var store LogStore
	mkEnv := func(id string, typ peers.EventType, actor string, ts int64, v any) peers.Envelope {
		b, _ := json.Marshal(v)
		return peers.Envelope{ID: id, Type: typ, Actor: actor, TS: ts, Data: b}
	}

	m1 := peers.Message{ID: "msg-11112222", From: "jim", To: "keeper", Content: "check branch", TS: 1000}
	store.Ingest(mkEnv("e1", peers.EventMessage, "jim", 1000, m1))
	store.Ingest(mkEnv("e1", peers.EventMessage, "jim", 1000, m1)) // duplicate envelope id
	store.Ingest(mkEnv("e2", peers.EventReceipt, "keeper", 3000, peers.Receipt{ID: m1.ID, State: "shown", By: "keeper", TS: 3000}))
	store.Ingest(mkEnv("e3", peers.EventReceipt, "keeper", 5000, peers.Receipt{ID: m1.ID, State: "replied", By: "keeper", ReplyID: "msg-reply", TS: 5000}))

	msgs, shown, replied := store.Counts()
	if msgs != 1 || shown != 1 || replied != 1 {
		t.Fatalf("Counts = (%d, %d, %d), want (1, 1, 1)", msgs, shown, replied)
	}
	th := store.ThreadFor("keeper")
	if len(th) != 1 || th[0].Receipt.ShownTS != 3000 || th[0].Receipt.ReplyID != "msg-reply" {
		t.Fatalf("ThreadFor(keeper) = %+v", th)
	}
}

func pressRune(m Model, r rune) (Model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	return next.(Model), cmd
}

func pressKey(m Model, kt tea.KeyType) (Model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyMsg{Type: kt})
	return next.(Model), cmd
}

func TestModelInteractiveComposeReplyFilterReleaseAndReap(t *testing.T) {
	old := time.Now().Add(-10 * 24 * time.Hour)
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "keeper", Machine: "omarchy", Runtime: "claude", State: "working", Version: "0.8.3"},
			{Agent: "cad-guy", Machine: "macbook1", Runtime: "claude", State: "done", Version: "0.8.3"},
		},
		cons: []peers.ConsumerStatus{
			{Name: "inbox-sleeping", Pending: 2},
			{Name: "inbox-abandoned", Pending: 0, LastDelivery: &old},
		},
	}
	var store LogStore
	msgBytes, _ := json.Marshal(peers.Message{ID: "inbound-99990000", From: "keeper", To: "operator", Content: "status ready", TS: 1000})
	store.Ingest(peers.Envelope{ID: "env1", Type: peers.EventMessage, Actor: "keeper", TS: 1000, Data: msgBytes})

	m := New(fb, &store, Options{Sender: "operator", LocalVersion: "0.8.3", Palette: PaletteDark, Width: 124, Height: 28})
	m.ApplySnapshot(fb.peers, fb.cons)

	// Row 0 is sleeping (down with pending=2); R + y releases its dead lease.
	m, _ = pressRune(m, 'R')
	if m.prompt != promptConfirmRelease {
		t.Fatalf("expected confirm release prompt on down peer, got %v", m.prompt)
	}
	var cmd tea.Cmd
	m, cmd = pressRune(m, 'y')
	if cmd == nil {
		t.Fatal("expected release command")
	}
	res := cmd()
	next, _ := m.Update(res)
	m = next.(Model)
	if len(fb.deregister) != 1 || fb.deregister[0] != "sleeping" {
		t.Fatalf("deregister = %v, want [sleeping]", fb.deregister)
	}

	// Move down to keeper (live): R must refuse without prompting.
	m, _ = pressRune(m, 'j')
	m, _ = pressRune(m, 'R')
	if m.prompt != promptNone || !strings.Contains(m.errMsg, "held by a live session") {
		t.Fatalf("live peer release not refused: prompt=%v err=%q", m.prompt, m.errMsg)
	}

	// Press 'r' on keeper to reply to inbound-99990000, type "ack", press enter.
	m, _ = pressRune(m, 'r')
	for _, ch := range "ack" {
		m, _ = pressRune(m, ch)
	}
	m, cmd = pressKey(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("expected send command")
	}
	_ = cmd()
	if len(fb.sent) != 1 || fb.sent[0].To != "keeper" || fb.sent[0].ReplyTo != "inbound-99990000" || fb.sent[0].Content != "ack" {
		t.Fatalf("sent = %+v", fb.sent)
	}

	// Filter with '/', type "cad", press enter -> selects cad-guy.
	m, _ = pressRune(m, '/')
	for _, ch := range "cad" {
		m, _ = pressRune(m, ch)
	}
	m, _ = pressKey(m, tea.KeyEnter)
	if sel, ok := m.Selected(); !ok || sel.Name != "cad-guy" {
		t.Fatalf("filtered selection = %+v", sel)
	}

	// Reap stale empty inbox with 'X' + 'y'.
	m, _ = pressRune(m, 'X')
	if m.prompt != promptConfirmReap || len(m.reapTargets) != 1 {
		t.Fatalf("expected reap prompt for 1 target, got %v %v", m.prompt, m.reapTargets)
	}
	m, cmd = pressRune(m, 'y')
	_ = cmd()
	if len(fb.deletedCons) != 1 || fb.deletedCons[0] != "inbox-abandoned" {
		t.Fatalf("deletedCons = %v, want [inbox-abandoned]", fb.deletedCons)
	}
}

func TestResizeSafetyNarrowAndWide(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "keeper", Machine: "omarchy", Runtime: "claude", State: "working", Cwd: "/home/u/projects/cp3", Summary: "building tui", Version: "0.8.3"},
		},
	}
	m := New(fb, &LogStore{}, Options{Palette: PaletteDark})
	m.ApplySnapshot(fb.peers, nil)
	for _, sz := range [][2]int{{40, 10}, {72, 20}, {124, 30}, {160, 45}} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		m = next.(Model)
		out := m.View()
		for i, line := range strings.Split(out, "\n") {
			if w := ansi.StringWidth(line); w > sz[0] {
				t.Errorf("size %dx%d line %d width %d > %d", sz[0], sz[1], i, w, sz[0])
			}
		}
	}
}

func TestDumpAgainstLiveEmbeddedNATS(t *testing.T) {
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
		NoLog:     true,
		NoSigs:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(ns.Shutdown)

	c, err := peers.Connect(ns.ClientURL(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}

	peers.Version = "0.8.3"
	if _, err := c.Claim(ctx, peers.Peer{Agent: "keeper", Machine: "omarchy", Runtime: "claude", Cwd: "/home/u/projects/cp3", Session: "s-keep", State: "working", Summary: "shipping cp3 tui"}); err != nil {
		t.Fatal(err)
	}
	peers.Version = "0.8.0"
	if _, err := c.Claim(ctx, peers.Peer{Agent: "boss", Machine: "macbook1", Runtime: "pi", Cwd: "/Users/u/projects/boss", Session: "s-boss", State: "done"}); err != nil {
		t.Fatal(err)
	}
	peers.Version = "0.8.3"

	// Create an inbox for keeper so Send reports Delivered, then send + shown + reply.
	subCtx, cancelSub := context.WithCancel(ctx)
	var gotMsg peers.Message
	msgCh := make(chan peers.Message, 1)
	go func() {
		_ = c.Subscribe(subCtx, "keeper", func(m peers.Message, ack func()) {
			ack()
			_ = c.Shown(ctx, m, "keeper")
			select {
			case msgCh <- m:
			default:
			}
		})
	}()
	time.Sleep(150 * time.Millisecond)

	m1 := peers.Message{ID: peers.NewID(), From: "jim", To: "keeper", Content: "are the four branches verified on 0.8.3?", DeliverAs: "steer"}
	if _, err := c.Send(ctx, m1); err != nil {
		t.Fatal(err)
	}
	select {
	case gotMsg = <-msgCh:
	case <-time.After(3 * time.Second):
		t.Fatal("keeper never received message")
	}
	cancelSub()

	reply := peers.Message{ID: peers.NewID(), From: "keeper", To: "jim", ReplyTo: gotMsg.ID, Content: "yes, 18 commits clean on night/v0.8.4-rc", DeliverAs: "steer"}
	if _, err := c.Send(ctx, reply); err != nil {
		t.Fatal(err)
	}

	frame, err := Dump(ctx, c, Options{
		Sender:       "operator",
		LocalVersion: "0.8.3",
		Palette:      PaletteDark,
		Width:        128,
		Height:       26,
		Select:       "keeper",
		Color:        true,
	})
	if err != nil {
		t.Fatalf("Dump: %v", err)
	}
	plain := ansi.Strip(frame)
	for _, want := range []string{
		"cp3 · operator",
		"2 up",
		"1 behind",
		"keeper",
		"boss",
		"0.8.0!",
		"shipping cp3 tui",
		"jim → keeper",
		"✓ shown",
		"↩ replied",
		"yes, 18 commits clean",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("Dump frame missing %q:\n%s", want, plain)
		}
	}
}
