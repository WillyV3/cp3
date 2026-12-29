package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	mu      sync.Mutex
	peers   []peers.Peer
	cons    []peers.ConsumerStatus
	sent    []peers.Message
	watchFn func(ctx context.Context, fromStart bool, fn func(peers.Envelope)) error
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

func (f *fakeBackend) Watch(ctx context.Context, fromStart bool, fn func(peers.Envelope)) error {
	if f.watchFn != nil {
		return f.watchFn(ctx, fromStart, fn)
	}
	<-ctx.Done()
	return nil
}

func (f *fakeBackend) Send(_ context.Context, m peers.Message) (peers.DeliveryStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return peers.DeliveredLive, nil
}

func TestBuildRowsOrdersByUrgencyAndMarksBehind(t *testing.T) {
	list := []peers.Peer{
		{Agent: "idle-peer", Machine: "box-a", Runtime: "claude", State: "done", Version: "0.8.3"},
		{Agent: "busy-peer", Machine: "box-a", Runtime: "claude", State: "working", Version: "0.8.3"},
		{Agent: "stuck-peer", Machine: "box-b", Runtime: "claude", State: "blocked", Version: "0.8.0"},
		{Agent: "dev-peer", Machine: "box-a", Runtime: "pi", Version: "dev"},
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

	m1 := peers.Message{ID: "msg-11112222", From: "bravo", To: "alpha", Content: "check branch", TS: 1000}
	store.Ingest(mkEnv("e1", peers.EventMessage, "bravo", 1000, m1))
	store.Ingest(mkEnv("e1", peers.EventMessage, "bravo", 1000, m1)) // duplicate envelope id
	store.Ingest(mkEnv("e2", peers.EventReceipt, "alpha", 3000, peers.Receipt{ID: m1.ID, State: "shown", By: "alpha", TS: 3000}))
	store.Ingest(mkEnv("e3", peers.EventReceipt, "alpha", 5000, peers.Receipt{ID: m1.ID, State: "replied", By: "alpha", ReplyID: "msg-reply", TS: 5000}))

	msgs, shown, replied := store.Counts()
	if msgs != 1 || shown != 1 || replied != 1 {
		t.Fatalf("Counts = (%d, %d, %d), want (1, 1, 1)", msgs, shown, replied)
	}
	th := store.ThreadFor("alpha")
	if len(th) != 1 || th[0].Receipt.ShownTS != 3000 || th[0].Receipt.ReplyID != "msg-reply" {
		t.Fatalf("ThreadFor(alpha) = %+v", th)
	}
}

func TestLogStoreEvictsOldestBeyondCap(t *testing.T) {
	var store LogStore
	total := maxMessages + 250
	for i := range total {
		id := fmt.Sprintf("msg-%05d", i)
		envID := fmt.Sprintf("env-msg-%05d", i)
		rcptEnvID := fmt.Sprintf("env-rcpt-%05d", i)
		mb, _ := json.Marshal(peers.Message{ID: id, From: "bravo", To: "alpha", Content: "ping", TS: int64(1000 + i)})
		store.Ingest(peers.Envelope{ID: envID, Type: peers.EventMessage, Actor: "bravo", TS: int64(1000 + i), Data: mb})
		rb, _ := json.Marshal(peers.Receipt{ID: id, State: "shown", By: "alpha", TS: int64(2000 + i)})
		store.Ingest(peers.Envelope{ID: rcptEnvID, Type: peers.EventReceipt, Actor: "alpha", TS: int64(2000 + i), Data: rb})
	}

	msgs, shown, _ := store.Counts()
	if msgs != maxMessages || shown != maxMessages {
		t.Fatalf("Counts = (%d, %d), want (%d, %d)", msgs, shown, maxMessages, maxMessages)
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if len(store.msgOrder) != maxMessages || len(store.messages) != maxMessages || len(store.receipts) != maxMessages {
		t.Fatalf("lens = msgOrder:%d messages:%d receipts:%d, want %d", len(store.msgOrder), len(store.messages), len(store.receipts), maxMessages)
	}
	for i := range 250 {
		id := fmt.Sprintf("msg-%05d", i)
		envID := fmt.Sprintf("env-msg-%05d", i)
		rcptEnvID := fmt.Sprintf("env-rcpt-%05d", i)
		if _, ok := store.messages[id]; ok {
			t.Fatalf("evicted message %s still in messages", id)
		}
		if _, ok := store.receipts[id]; ok {
			t.Fatalf("evicted receipt %s still in receipts", id)
		}
		if store.seenEnv[envID] || store.seenEnv[rcptEnvID] {
			t.Fatalf("evicted env ids for %s still in seenEnv", id)
		}
	}
	if store.msgOrder[0] != "msg-00250" || store.msgOrder[maxMessages-1] != fmt.Sprintf("msg-%05d", total-1) {
		t.Fatalf("retained bounds = [%s .. %s]", store.msgOrder[0], store.msgOrder[maxMessages-1])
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

func TestModelInteractiveComposeReplyAndFilter(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "alpha", Machine: "box-a", Runtime: "claude", State: "working", Version: "0.8.3"},
			{Agent: "charlie", Machine: "box-b", Runtime: "claude", State: "done", Version: "0.8.3"},
		},
		cons: []peers.ConsumerStatus{
			{Name: "inbox-sleeping", Pending: 2},
		},
	}
	var store LogStore
	msgBytes, _ := json.Marshal(peers.Message{ID: "inbound-99990000", From: "alpha", To: "operator", Content: "status ready", TS: 1000})
	store.Ingest(peers.Envelope{ID: "env1", Type: peers.EventMessage, Actor: "alpha", TS: 1000, Data: msgBytes})

	m := New(fb, &store, Options{Sender: "operator", LocalVersion: "0.8.3", Palette: PaletteDark, Width: 124, Height: 28})
	m.ApplySnapshot(fb.peers, fb.cons)

	// R and X are removed: pressing them must not open any confirm prompt.
	m, _ = pressRune(m, 'R')
	m, _ = pressRune(m, 'X')
	if m.prompt != promptNone {
		t.Fatalf("expected no prompt for removed R/X keys, got %v", m.prompt)
	}

	// Move down to alpha and press 'r' to reply to inbound-99990000, type "ack", press enter.
	m, _ = pressRune(m, 'j')
	m, _ = pressRune(m, 'r')
	for _, ch := range "ack" {
		m, _ = pressRune(m, ch)
	}
	var cmd tea.Cmd
	m, cmd = pressKey(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("expected send command")
	}
	_ = cmd()
	if len(fb.sent) != 1 || fb.sent[0].To != "alpha" || fb.sent[0].ReplyTo != "inbound-99990000" || fb.sent[0].Content != "ack" {
		t.Fatalf("sent = %+v", fb.sent)
	}

	// Filter with '/', type "char", press enter -> selects charlie.
	m, _ = pressRune(m, '/')
	for _, ch := range "char" {
		m, _ = pressRune(m, ch)
	}
	m, _ = pressKey(m, tea.KeyEnter)
	if sel, ok := m.Selected(); !ok || sel.Name != "charlie" {
		t.Fatalf("filtered selection = %+v", sel)
	}
}

func TestComposeTargetFixedAcrossRosterRefresh(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "alpha", Machine: "box-a", Runtime: "claude", State: "working", Version: "0.8.3"},
			{Agent: "bravo", Machine: "box-b", Runtime: "claude", State: "done", Version: "0.8.3"},
		},
	}
	var store LogStore
	msgBytes, _ := json.Marshal(peers.Message{ID: "inbound-12340000", From: "alpha", To: "operator", Content: "ping", TS: 1000})
	store.Ingest(peers.Envelope{ID: "e1", Type: peers.EventMessage, Actor: "alpha", TS: 1000, Data: msgBytes})

	m := New(fb, &store, Options{Sender: "operator", LocalVersion: "0.8.3", Palette: PaletteDark, Width: 124, Height: 28})
	m.ApplySnapshot(fb.peers, nil)

	// Open reply compose while alpha is selected.
	m, _ = pressRune(m, 'r')
	for _, ch := range "hi" {
		m, _ = pressRune(m, ch)
	}

	// Roster refreshes while user is typing: alpha drops off, charlie becomes selected.
	next, _ := m.Update(rosterLoadedMsg{
		peers: []peers.Peer{
			{Agent: "charlie", Machine: "box-b", Runtime: "claude", State: "blocked", Version: "0.8.3"},
			{Agent: "bravo", Machine: "box-b", Runtime: "claude", State: "done", Version: "0.8.3"},
		},
	})
	m = next.(Model)
	if sel, ok := m.Selected(); !ok || sel.Name != "charlie" {
		t.Fatalf("expected selection to shift to charlie, got %+v", sel)
	}
	// Prompt line must still show stored target alpha.
	if plain := ansi.Strip(m.View()); !strings.Contains(plain, "send → alpha (reply #inbound-)") {
		t.Fatalf("prompt line lost stored target:\n%s", plain)
	}

	var cmd tea.Cmd
	m, cmd = pressKey(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("expected send command")
	}
	_ = cmd()
	if len(fb.sent) != 1 || fb.sent[0].To != "alpha" || fb.sent[0].ReplyTo != "inbound-12340000" || fb.sent[0].Content != "hi" {
		t.Fatalf("sent = %+v, want To=alpha ReplyTo=inbound-12340000", fb.sent)
	}
}

func TestReplyNeverTargetsMessageToThirdPeer(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "alpha", Machine: "box-a", Runtime: "claude", State: "working", Version: "0.8.3"},
			{Agent: "bravo", Machine: "box-b", Runtime: "claude", State: "done", Version: "0.8.3"},
		},
	}
	var store LogStore
	mkMsg := func(envID, msgID, from, to, body string, ts int64) {
		b, _ := json.Marshal(peers.Message{ID: msgID, From: from, To: to, Content: body, TS: ts})
		store.Ingest(peers.Envelope{ID: envID, Type: peers.EventMessage, Actor: from, TS: ts, Data: b})
	}
	// Only messages between alpha and third peer bravo, plus an outbound message from operator.
	mkMsg("e1", "msg-op-to-alpha", "operator", "alpha", "hey", 1000)
	mkMsg("e2", "msg-alpha-to-bravo", "alpha", "bravo", "talk to bravo", 2000)
	mkMsg("e3", "msg-bravo-to-alpha", "bravo", "alpha", "back from bravo", 3000)

	m := New(fb, &store, Options{Sender: "operator", LocalVersion: "0.8.3", Palette: PaletteDark, Width: 124, Height: 28})
	m.ApplySnapshot(fb.peers, nil)

	m, _ = pressRune(m, 'r')
	if m.prompt != promptCompose || m.composeTarget != "alpha" || m.replyTo != "" {
		t.Fatalf("expected plain compose with empty replyTo, got prompt=%v target=%q replyTo=%q", m.prompt, m.composeTarget, m.replyTo)
	}
	for _, ch := range "note" {
		m, _ = pressRune(m, ch)
	}
	var cmd tea.Cmd
	m, cmd = pressKey(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("expected send command")
	}
	_ = cmd()
	if len(fb.sent) != 1 || fb.sent[0].To != "alpha" || fb.sent[0].ReplyTo != "" {
		t.Fatalf("sent = %+v, want To=alpha with empty ReplyTo", fb.sent)
	}

	// Now add a message from alpha -> operator, followed by a newer alpha -> bravo.
	mkMsg("e4", "msg-alpha-to-op", "alpha", "operator", "for you", 4000)
	mkMsg("e5", "msg-alpha-to-bravo-2", "alpha", "bravo", "for bravo", 5000)

	m, _ = pressRune(m, 'r')
	if m.replyTo != "msg-alpha-to-op" {
		t.Fatalf("replyTo = %q, want msg-alpha-to-op", m.replyTo)
	}
}

func TestDumpSurfacesWatchErrorAndEnforcesHardCap(t *testing.T) {
	// Watch error must be surfaced by Dump.
	errFB := &fakeBackend{
		watchFn: func(context.Context, bool, func(peers.Envelope)) error {
			return errors.New("stream offline")
		},
	}
	if _, err := Dump(context.Background(), errFB, Options{Palette: PaletteDark}); err == nil || !strings.Contains(err.Error(), "stream offline") {
		t.Fatalf("Dump watch error = %v, want stream offline", err)
	}

	// Continuous event stream must still exit at dumpWatchMax.
	prevMax := dumpWatchMax
	dumpWatchMax = 250 * time.Millisecond
	t.Cleanup(func() { dumpWatchMax = prevMax })

	busyFB := &fakeBackend{
		peers: []peers.Peer{{Agent: "alpha", Machine: "box-a", Runtime: "claude", Version: "0.8.3"}},
		watchFn: func(ctx context.Context, _ bool, fn func(peers.Envelope)) error {
			tk := time.NewTicker(20 * time.Millisecond)
			defer tk.Stop()
			for i := 0; ; i++ {
				select {
				case <-ctx.Done():
					return nil
				case <-tk.C:
					b, _ := json.Marshal(peers.Message{ID: fmt.Sprintf("m-%d", i), From: "bravo", To: "alpha", Content: "tick", TS: 1000})
					fn(peers.Envelope{ID: fmt.Sprintf("e-%d", i), Type: peers.EventMessage, Actor: "bravo", TS: 1000, Data: b})
				}
			}
		},
	}
	start := time.Now()
	if _, err := Dump(context.Background(), busyFB, Options{Palette: PaletteDark}); err != nil {
		t.Fatalf("Dump on busy stream failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Dump did not stop at hard cap: elapsed %v", elapsed)
	}
}

func TestWatchErrorShownInStatusLineAndThemeRefreshIsAsync(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{{Agent: "alpha", Machine: "box-a", Runtime: "claude", Version: "0.8.3"}},
	}
	m := New(fb, &LogStore{}, Options{Palette: PaletteAuto, Width: 124, Height: 28})
	next, _ := m.Update(watchErrMsg{err: errors.New("watch disconnected")})
	m = next.(Model)
	// Roster refresh must not wipe watch error.
	next, _ = m.Update(rosterLoadedMsg{peers: fb.peers})
	m = next.(Model)
	if plain := ansi.Strip(m.View()); !strings.Contains(plain, "watch error: watch disconnected") {
		t.Fatalf("watch error missing from status line:\n%s", plain)
	}

	// Theme tick must return a Cmd (running LoadPalette off the Update loop).
	next, cmd := m.Update(themeTickMsg(time.Now()))
	m = next.(Model)
	if cmd == nil {
		t.Fatal("expected async theme check cmd")
	}
	checked := themeCheckedMsg{stamp: "new-theme", palette: builtinPalettes[PaletteLight], changed: true}
	next, nextCmd := m.Update(checked)
	m = next.(Model)
	if m.themeName != "new-theme" || m.styles.Palette.Accent != builtinPalettes[PaletteLight].Accent {
		t.Fatalf("themeCheckedMsg did not apply new palette: stamp=%q accent=%q", m.themeName, m.styles.Palette.Accent)
	}
	if nextCmd == nil {
		t.Fatal("expected next theme tick cmd for PaletteAuto")
	}
}

func TestResizeSafetyNarrowAndWide(t *testing.T) {
	fb := &fakeBackend{
		peers: []peers.Peer{
			{Agent: "alpha", Machine: "box-a", Runtime: "claude", State: "working", Cwd: "/home/u/projects/cp3", Summary: "building tui", Version: "0.8.3"},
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
	if _, err := c.Claim(ctx, peers.Peer{Agent: "alpha", Machine: "box-a", Runtime: "claude", Cwd: "/home/u/projects/cp3", Session: "s-alpha", State: "working", Summary: "shipping cp3 tui"}); err != nil {
		t.Fatal(err)
	}
	peers.Version = "0.8.0"
	if _, err := c.Claim(ctx, peers.Peer{Agent: "delta", Machine: "box-b", Runtime: "pi", Cwd: "/Users/u/projects/delta", Session: "s-delta", State: "done"}); err != nil {
		t.Fatal(err)
	}
	peers.Version = "0.8.3"

	// Create an inbox for alpha so Send reports Delivered, then send + shown + reply.
	subCtx, cancelSub := context.WithCancel(ctx)
	var gotMsg peers.Message
	msgCh := make(chan peers.Message, 1)
	go func() {
		_ = c.Subscribe(subCtx, "alpha", func(m peers.Message, ack func()) {
			ack()
			_ = c.Shown(ctx, m, "alpha")
			select {
			case msgCh <- m:
			default:
			}
		})
	}()
	time.Sleep(150 * time.Millisecond)

	m1 := peers.Message{ID: peers.NewID(), From: "bravo", To: "alpha", Content: "are the four branches verified on 0.8.3?", DeliverAs: "steer"}
	if _, err := c.Send(ctx, m1); err != nil {
		t.Fatal(err)
	}
	select {
	case gotMsg = <-msgCh:
	case <-time.After(3 * time.Second):
		t.Fatal("alpha never received message")
	}
	cancelSub()

	reply := peers.Message{ID: peers.NewID(), From: "alpha", To: "bravo", ReplyTo: gotMsg.ID, Content: "yes, 18 commits clean on main", DeliverAs: "steer"}
	if _, err := c.Send(ctx, reply); err != nil {
		t.Fatal(err)
	}

	frame, err := Dump(ctx, c, Options{
		Sender:       "operator",
		LocalVersion: "0.8.3",
		Palette:      PaletteDark,
		Width:        128,
		Height:       26,
		Select:       "alpha",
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
		"alpha",
		"delta",
		"0.8.0!",
		"shipping cp3 tui",
		"bravo → alpha",
		"✓ shown",
		"↩ replied",
		"yes, 18 commits clean",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("Dump frame missing %q:\n%s", want, plain)
		}
	}
}
