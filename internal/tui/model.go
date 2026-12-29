package tui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	peers "github.com/WillyV3/cp3"
)

type rightTab int

const (
	tabThread rightTab = iota
	tabFirehose
)

type promptMode int

const (
	promptNone promptMode = iota
	promptFilter
	promptCompose
	promptConfirmRelease
	promptConfirmReap
)

// Options configures a live TUI session or a single-frame Dump.
type Options struct {
	Sender       string
	LocalVersion string
	Palette      PaletteSource
	ASCII        bool
	Width        int
	Height       int
	Select       string
	Color        bool
	StaleCutoff  time.Duration
}

func (o Options) withDefaults() Options {
	if o.Sender == "" {
		o.Sender = "operator"
	}
	if o.Palette == "" {
		o.Palette = PaletteAuto
	}
	if o.Width <= 0 {
		o.Width = 124
	}
	if o.Height <= 0 {
		o.Height = 30
	}
	if o.StaleCutoff <= 0 {
		o.StaleCutoff = 7 * 24 * time.Hour
	}
	return o
}

type rosterLoadedMsg struct {
	peers []peers.Peer
	cons  []peers.ConsumerStatus
	err   error
}

type watchBatchMsg struct{}
type pollTickMsg time.Time
type themeTickMsg time.Time
type actionDoneMsg struct {
	status string
	err    error
	reload bool
}

// Model is the Bubble Tea model for cp3 tui. All network I/O happens in tea.Cmds.
type Model struct {
	backend   Backend
	opts      Options
	store     *LogStore
	watchCh   chan struct{}
	cancelBg  context.CancelFunc
	styles    Styles
	themeName string

	allRows       []Row
	visible       []Row
	cons          []peers.ConsumerStatus
	machines      []string
	machineIdx    int // 0 = all, 1..len(machines)
	filter        string
	cursor        int
	scrollRight   int
	tab           rightTab
	prompt        promptMode
	input         string
	replyTo       string
	confirmTarget string
	reapTargets   []string

	statusMsg string
	errMsg    string
	loaded    bool
	home      string
	width     int
	height    int
}

// New creates a Model backed by b and store.
func New(b Backend, store *LogStore, opts Options) Model {
	opts = opts.withDefaults()
	if store == nil {
		store = &LogStore{}
	}
	home, _ := os.UserHomeDir()
	pal := LoadPalette(opts.Palette)
	return Model{
		backend:   b,
		opts:      opts,
		store:     store,
		watchCh:   make(chan struct{}, 1),
		styles:    NewStyles(pal),
		themeName: ThemeStamp(),
		home:      home,
		width:     opts.Width,
		height:    opts.Height,
	}
}

// ApplySnapshot loads peers and consumers directly (used by Dump and tests).
func (m *Model) ApplySnapshot(list []peers.Peer, cons []peers.ConsumerStatus) {
	m.cons = cons
	m.allRows = BuildRows(list, cons, m.opts.LocalVersion)
	m.rebuildMachines()
	m.loaded = true
	m.refilter(m.opts.Select)
	m.opts.Select = ""
}

func (m *Model) rebuildMachines() {
	seen := map[string]bool{}
	var ms []string
	for _, r := range m.allRows {
		if r.Machine != "" && !seen[r.Machine] {
			seen[r.Machine] = true
			ms = append(ms, r.Machine)
		}
	}
	slices.Sort(ms)
	cur := m.activeMachine()
	m.machines = ms
	m.machineIdx = 0
	if cur != "" {
		if i := slices.Index(ms, cur); i >= 0 {
			m.machineIdx = i + 1
		}
	}
}

func (m Model) activeMachine() string {
	if m.machineIdx <= 0 || m.machineIdx > len(m.machines) {
		return ""
	}
	return m.machines[m.machineIdx-1]
}

func (m *Model) refilter(preferName string) {
	if preferName == "" {
		if sel, ok := m.Selected(); ok {
			preferName = sel.Name
		}
	}
	q := strings.ToLower(strings.TrimSpace(m.filter))
	mach := m.activeMachine()
	out := make([]Row, 0, len(m.allRows))
	for _, r := range m.allRows {
		if mach != "" && r.Machine != mach {
			continue
		}
		if q != "" {
			hay := strings.ToLower(r.Name + " " + r.Machine + " " + r.Runtime + " " + r.State + " " + r.EffectiveSummary())
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, r)
	}
	m.visible = out
	if len(out) == 0 {
		m.cursor = 0
		return
	}
	if preferName != "" {
		if i := slices.IndexFunc(out, func(r Row) bool { return r.Name == preferName }); i >= 0 {
			m.cursor = i
			return
		}
	}
	if m.cursor >= len(out) {
		m.cursor = len(out) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}

// Selected returns the currently highlighted Row, if any.
func (m Model) Selected() (Row, bool) {
	if m.cursor < 0 || m.cursor >= len(m.visible) {
		return Row{}, false
	}
	return m.visible[m.cursor], true
}

func (m Model) fetchRosterCmd() tea.Cmd {
	b := m.backend
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		type consRes struct {
			c   []peers.ConsumerStatus
			err error
		}
		ch := make(chan consRes, 1)
		go func() {
			c, err := b.Consumers(ctx)
			ch <- consRes{c, err}
		}()
		list, err := b.Peers(ctx)
		cr := <-ch
		if err == nil && cr.err != nil {
			err = cr.err
		}
		return rosterLoadedMsg{peers: list, cons: cr.c, err: err}
	}
}

func waitWatchCmd(ch <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		_, ok := <-ch
		if !ok {
			return nil
		}
		return watchBatchMsg{}
	}
}

func pollTickCmd() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return pollTickMsg(t) })
}

func themeTickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return themeTickMsg(t) })
}

// Init starts roster polling, theme polling, and event-stream notifications.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.fetchRosterCmd(), pollTickCmd(), themeTickCmd(), waitWatchCmd(m.watchCh))
}

// Update handles messages and keyboard input.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case rosterLoadedMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.ApplySnapshot(msg.peers, msg.cons)
		return m, nil

	case watchBatchMsg:
		return m, waitWatchCmd(m.watchCh)

	case pollTickMsg:
		return m, tea.Batch(m.fetchRosterCmd(), pollTickCmd())

	case themeTickMsg:
		if m.opts.Palette == PaletteAuto {
			if now := ThemeStamp(); now != m.themeName {
				m.themeName = now
				m.styles = NewStyles(LoadPalette(m.opts.Palette))
			}
		}
		return m, themeTickCmd()

	case actionDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.statusMsg = ""
		} else {
			m.errMsg = ""
			m.statusMsg = msg.status
		}
		if msg.reload {
			return m, m.fetchRosterCmd()
		}
		return m, nil

	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			if m.cancelBg != nil {
				m.cancelBg()
			}
			return m, tea.Quit
		}
		if m.prompt != promptNone {
			return m.handlePromptKey(msg)
		}
		return m.handleMainKey(msg)
	}
	return m, nil
}

func (m Model) handlePromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.prompt {
	case promptFilter:
		switch msg.Type {
		case tea.KeyEsc:
			m.filter = ""
			m.prompt = promptNone
			m.refilter("")
		case tea.KeyEnter:
			m.prompt = promptNone
		case tea.KeyUp:
			m.moveCursor(-1)
		case tea.KeyDown:
			m.moveCursor(1)
		case tea.KeyBackspace, tea.KeyCtrlH:
			m.filter = dropLastRune(m.filter)
			m.refilter("")
		case tea.KeyCtrlU:
			m.filter = ""
			m.refilter("")
		case tea.KeySpace:
			m.filter += " "
			m.refilter("")
		case tea.KeyRunes:
			m.filter += string(msg.Runes)
			m.refilter("")
		}
		return m, nil

	case promptCompose:
		switch msg.Type {
		case tea.KeyEsc:
			m.prompt = promptNone
			m.input = ""
			m.replyTo = ""
		case tea.KeyEnter:
			text := strings.TrimSpace(m.input)
			sel, ok := m.Selected()
			m.prompt = promptNone
			m.input = ""
			replyTo := m.replyTo
			m.replyTo = ""
			if !ok || text == "" {
				return m, nil
			}
			return m, m.sendMessageCmd(sel.Name, text, replyTo)
		case tea.KeyBackspace, tea.KeyCtrlH:
			m.input = dropLastRune(m.input)
		case tea.KeyCtrlU:
			m.input = ""
		case tea.KeySpace:
			m.input += " "
		case tea.KeyRunes:
			m.input += string(msg.Runes)
		}
		return m, nil

	case promptConfirmRelease:
		target := m.confirmTarget
		m.prompt = promptNone
		m.confirmTarget = ""
		if msg.String() == "y" || msg.String() == "Y" {
			return m, m.releaseNameCmd(target)
		}
		m.statusMsg = "cancelled"
		return m, nil

	case promptConfirmReap:
		targets := m.reapTargets
		m.prompt = promptNone
		m.reapTargets = nil
		if msg.String() == "y" || msg.String() == "Y" {
			return m, m.reapInboxesCmd(targets)
		}
		m.statusMsg = "cancelled"
		return m, nil
	}
	return m, nil
}

func (m Model) handleMainKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.errMsg = ""
	switch msg.String() {
	case "q", "esc":
		if m.filter != "" && msg.String() == "esc" {
			m.filter = ""
			m.refilter("")
			return m, nil
		}
		if m.cancelBg != nil {
			m.cancelBg()
		}
		return m, tea.Quit
	case "up", "k":
		m.moveCursor(-1)
	case "down", "j":
		m.moveCursor(1)
	case "pgup":
		m.moveCursor(-8)
	case "pgdown":
		m.moveCursor(8)
	case "[":
		m.scrollRight = max(0, m.scrollRight-4)
	case "]":
		m.scrollRight += 4
	case "tab":
		if m.tab == tabThread {
			m.tab = tabFirehose
		} else {
			m.tab = tabThread
		}
		m.scrollRight = 0
	case "/":
		m.prompt = promptFilter
	case "g":
		if len(m.machines) > 0 {
			m.machineIdx = (m.machineIdx + 1) % (len(m.machines) + 1)
			m.refilter("")
		}
	case "m", "enter":
		if _, ok := m.Selected(); ok {
			m.prompt = promptCompose
			m.input = ""
			m.replyTo = ""
		}
	case "r":
		if sel, ok := m.Selected(); ok {
			thread := m.store.ThreadFor(sel.Name)
			for i := len(thread) - 1; i >= 0; i-- {
				if thread[i].Message.From == sel.Name {
					m.replyTo = thread[i].Message.ID
					break
				}
			}
			if m.replyTo == "" && len(thread) > 0 {
				m.replyTo = thread[len(thread)-1].Message.ID
			}
			m.prompt = promptCompose
			m.input = ""
		}
	case "R":
		sel, ok := m.Selected()
		if !ok {
			return m, nil
		}
		if sel.Up {
			m.errMsg = fmt.Sprintf("release refused: %s is held by a live session on %s", sel.Name, cmp.Or(sel.Machine, "network"))
			return m, nil
		}
		m.prompt = promptConfirmRelease
		m.confirmTarget = sel.Name
	case "X":
		targets := StaleEmptyInboxes(m.cons, time.Now(), m.opts.StaleCutoff)
		if len(targets) == 0 {
			m.statusMsg = "0 detached empty stale inboxes to reap"
			return m, nil
		}
		m.prompt = promptConfirmReap
		m.reapTargets = targets
	}
	return m, nil
}

func (m *Model) moveCursor(delta int) {
	if len(m.visible) == 0 {
		m.cursor = 0
		return
	}
	prev := m.cursor
	m.cursor = min(max(m.cursor+delta, 0), len(m.visible)-1)
	if m.cursor != prev {
		m.scrollRight = 0
	}
}

func (m Model) sendMessageCmd(to, content, replyTo string) tea.Cmd {
	b := m.backend
	from := m.opts.Sender
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		msg := peers.Message{
			ID:        peers.NewID(),
			From:      from,
			To:        to,
			Content:   content,
			DeliverAs: "steer",
			ReplyTo:   replyTo,
		}
		st, err := b.Send(ctx, msg)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{
			status: fmt.Sprintf("%s · id %s", st.Human(to), shortID(msg.ID)),
			reload: true,
		}
	}
}

func (m Model) releaseNameCmd(agent string) tea.Cmd {
	b := m.backend
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		list, err := b.Peers(ctx)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		for _, p := range list {
			if p.Agent == agent {
				return actionDoneMsg{err: fmt.Errorf("release: %s is held by a live session on %s", agent, p.Machine)}
			}
		}
		if err := b.Deregister(ctx, agent); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{status: "released " + agent, reload: true}
	}
}

func (m Model) reapInboxesCmd(names []string) tea.Cmd {
	b := m.backend
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		reaped := 0
		for _, n := range names {
			if err := b.DeleteInbox(ctx, n); err != nil {
				return actionDoneMsg{err: fmt.Errorf("reap %s: %w", n, err), reload: reaped > 0}
			}
			reaped++
		}
		return actionDoneMsg{status: fmt.Sprintf("reaped %d stale empty inbox(es)", reaped), reload: true}
	}
}

// View renders the cockpit.
func (m Model) View() string {
	w := max(m.width, 40)
	h := max(m.height, 10)
	innerW := max(w-2, 36)
	bodyH := max(h-3, 5) // top bar + blank/sep + footer

	top := m.renderTopBar(innerW)
	var mid string
	if innerW >= 92 {
		leftW := min(max(innerW*48/100, 44), 66)
		rightW := max(innerW-leftW-3, 28)
		left := m.renderRoster(leftW, bodyH)
		right := m.renderInspector(rightW, bodyH)
		sepLines := make([]string, bodyH)
		sepGlyph := m.styles.Border.Render(" │ ")
		for i := range bodyH {
			sepLines[i] = sepGlyph
		}
		mid = lipgloss.JoinHorizontal(lipgloss.Top, left, strings.Join(sepLines, "\n"), right)
	} else {
		topH := max(bodyH/2, 3)
		botH := max(bodyH-topH-1, 2)
		rule := m.styles.Border.Render(strings.Repeat("─", innerW))
		mid = m.renderRoster(innerW, topH) + "\n" + rule + "\n" + m.renderInspector(innerW, botH)
	}
	foot := m.renderFooter(innerW)
	page := top + "\n" + m.styles.Border.Render(strings.Repeat("─", innerW)) + "\n" + mid + "\n" + foot
	return lipgloss.NewStyle().Padding(0, 1).Render(page)
}

func (m Model) renderTopBar(width int) string {
	up, behindCount, unread := 0, 0, uint64(0)
	for _, r := range m.allRows {
		if r.Up {
			up++
		}
		if r.Behind {
			behindCount++
		}
		unread += r.Pending
	}
	msgs, _, replied := m.store.Counts()

	brand := m.styles.Brand.Render("cp3") + m.styles.Muted.Render(" · "+m.opts.Sender)
	var stats []string
	if !m.loaded {
		stats = append(stats, m.styles.Muted.Render("connecting…"))
	} else {
		stats = append(stats, m.styles.Up.Render(fmt.Sprintf("● %d up", up)))
		if behindCount > 0 {
			stats = append(stats, m.styles.Warn.Render(fmt.Sprintf("%d behind", behindCount)))
		}
		if unread > 0 {
			stats = append(stats, m.styles.Warn.Render(fmt.Sprintf("✉ %d queued", unread)))
		}
		stats = append(stats, m.styles.Muted.Render(fmt.Sprintf("%d msgs (%d replied)", msgs, replied)))
	}
	if mach := m.activeMachine(); mach != "" {
		stats = append(stats, m.styles.TabActive.Render("machine:"+mach))
	}
	if m.filter != "" && m.prompt != promptFilter {
		stats = append(stats, m.styles.Warn.Render("filter:"+m.filter))
	}
	right := strings.Join(stats, m.styles.Muted.Render(" · "))
	gap := max(width-ansi.StringWidth(brand)-ansi.StringWidth(right), 1)
	line := brand + strings.Repeat(" ", gap) + right
	return fitCell(width, line)
}

func (m Model) renderRoster(width, height int) string {
	if height <= 0 {
		return ""
	}
	runW, machW, stateW := 6, 10, 11
	nameW := max(width-2-2-runW-machW-stateW-4, 10)

	hdr := "  " +
		fitCell(2, "") + " " +
		fitCell(nameW, m.styles.Header.Render("PEER")) + " " +
		fitCell(runW, m.styles.Header.Render("RUN")) + " " +
		fitCell(machW, m.styles.Header.Render("MACHINE")) + " " +
		fitCell(stateW, m.styles.Header.Render("STATE"))

	rowsAvail := max(height-1, 0)
	lines := make([]string, 0, height)
	lines = append(lines, fitCell(width, hdr))
	if len(m.visible) == 0 {
		msg := "no peers match"
		if !m.loaded {
			msg = "loading roster…"
		} else if len(m.allRows) == 0 {
			msg = "no active peers"
		}
		lines = append(lines, fitCell(width, "  "+m.styles.Muted.Render(msg)))
		for len(lines) < height {
			lines = append(lines, strings.Repeat(" ", width))
		}
		return strings.Join(lines[:height], "\n")
	}

	start := 0
	if m.cursor >= rowsAvail && rowsAvail > 0 {
		start = m.cursor - rowsAvail + 1
	}
	end := min(start+rowsAvail, len(m.visible))

	for i := start; i < end; i++ {
		r := m.visible[i]
		sel := i == m.cursor
		cur := "  "
		if sel {
			cur = m.styles.Cursor.Render("> ")
		}
		dot := m.styles.Down.Render("○")
		if r.Up {
			dot = m.styles.Up.Render("●")
		}
		if m.opts.ASCII {
			if r.Up {
				dot = m.styles.Up.Render("*")
			} else {
				dot = m.styles.Down.Render("o")
			}
		}
		nameCell := m.styles.Name.Render(truncatePlain(r.Name, nameW))
		runCell := m.renderRuntime(r.Runtime, runW)
		machCell := m.styles.Muted.Render(truncatePlain(cmp.Or(r.Machine, "-"), machW))
		stateCell := m.renderRowState(r, stateW)

		row := cur + fitCell(2, dot) + " " +
			fitCell(nameW, nameCell) + " " +
			fitCell(runW, runCell) + " " +
			fitCell(machW, machCell) + " " +
			fitCell(stateW, stateCell)
		row = fitCell(width, row)
		if sel {
			row = m.styles.SelectRow(row)
		}
		lines = append(lines, row)
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	return strings.Join(lines[:height], "\n")
}

func (m Model) renderRuntime(rt string, width int) string {
	label := cmp.Or(rt, "-")
	label = truncatePlain(label, width)
	switch rt {
	case "claude":
		return m.styles.Claude.Render(label)
	case "pi":
		return m.styles.Pi.Render(label)
	case "", "-":
		return m.styles.Muted.Render("-")
	default:
		return m.styles.OtherRun.Render(label)
	}
}

func (m Model) renderRowState(r Row, width int) string {
	var parts []string
	if r.Pending > 0 {
		mail := "✉"
		if m.opts.ASCII {
			mail = "M"
		}
		parts = append(parts, m.styles.Warn.Render(fmt.Sprintf("%s%d", mail, r.Pending)))
	}
	switch r.State {
	case "blocked", "error":
		parts = append(parts, m.styles.Blocked.Render(r.State))
	case "working":
		parts = append(parts, m.styles.Working.Render("working"))
	case "done", "idle":
		parts = append(parts, m.styles.Muted.Render(r.State))
	default:
		if !r.Up {
			parts = append(parts, m.styles.Warn.Render("down"))
		}
	}
	if r.Behind {
		v := cmp.Or(r.Version, "<0.6")
		parts = append(parts, m.styles.Warn.Render(v+"!"))
	}
	if len(parts) == 0 {
		return m.styles.Muted.Render("-")
	}
	return fitCell(width, strings.Join(parts, " "))
}

func (m Model) renderInspector(width, height int) string {
	if height <= 0 {
		return ""
	}
	tLabel, fLabel := "thread", "firehose"
	var tabs string
	if m.tab == tabThread {
		tabs = m.styles.TabActive.Render("▸ "+tLabel) + "  " + m.styles.TabIdle.Render(fLabel)
	} else {
		tabs = m.styles.TabIdle.Render(tLabel) + "  " + m.styles.TabActive.Render("▸ "+fLabel)
	}
	tabs += m.styles.Muted.Render("  (tab)")

	lines := make([]string, 0, height)
	lines = append(lines, fitCell(width, tabs))

	if m.tab == tabFirehose {
		events := m.store.Firehose(200)
		avail := max(height-1, 0)
		if len(events) == 0 {
			lines = append(lines, fitCell(width, m.styles.Muted.Render("log has no events yet")))
		} else {
			end := max(len(events)-m.scrollRight, 0)
			start := max(end-avail, 0)
			for _, ev := range events[start:end] {
				ts := time.UnixMilli(ev.TS).Format("15:04:05")
				kind := m.renderEventKind(ev.Kind)
				line := m.styles.Muted.Render(ts) + " " + kind + " " + ev.Detail
				lines = append(lines, fitCell(width, line))
			}
		}
		for len(lines) < height {
			lines = append(lines, strings.Repeat(" ", width))
		}
		return strings.Join(lines[:height], "\n")
	}

	sel, ok := m.Selected()
	if !ok {
		lines = append(lines, fitCell(width, m.styles.Muted.Render("select a peer to inspect its mail thread")))
		for len(lines) < height {
			lines = append(lines, strings.Repeat(" ", width))
		}
		return strings.Join(lines[:height], "\n")
	}

	// Peer metadata card (2 compact lines).
	statusDot := m.styles.Down.Render("○ down")
	if sel.Up {
		statusDot = m.styles.Up.Render("● up")
	}
	verInfo := "cp3 " + cmp.Or(sel.Version, "pre-0.6")
	if sel.Behind && sel.TargetVer != "" {
		verInfo = m.styles.Warn.Render(fmt.Sprintf("cp3 %s → %s", cmp.Or(sel.Version, "pre-0.6"), sel.TargetVer))
	} else {
		verInfo = m.styles.Muted.Render(verInfo)
	}
	meta1 := statusDot + "  " + m.styles.Name.Render(sel.Name) +
		m.styles.Muted.Render(fmt.Sprintf("  %s@%s  ", cmp.Or(sel.Runtime, "-"), cmp.Or(sel.Machine, "-"))) + verInfo
	lines = append(lines, fitCell(width, meta1))

	cwdText := abbreviatePath(sel.Cwd, m.home)
	sumText := sel.EffectiveSummary()
	meta2 := m.styles.Muted.Render(cmp.Or(cwdText, "-"))
	if sumText != "" {
		meta2 += m.styles.Muted.Render("  ·  ") + m.styles.Working.Render(sumText)
	}
	lines = append(lines, fitCell(width, meta2))
	if height > 3 {
		lines = append(lines, m.styles.Border.Render(strings.Repeat("┄", width)))
	}

	avail := max(height-len(lines), 0)
	thread := m.store.ThreadFor(sel.Name)
	if len(thread) == 0 {
		lines = append(lines, fitCell(width, m.styles.Muted.Render("no messages recorded for "+sel.Name+" in retained stream")))
		for len(lines) < height {
			lines = append(lines, strings.Repeat(" ", width))
		}
		return strings.Join(lines[:height], "\n")
	}

	var rendered []string
	for _, te := range thread {
		rendered = append(rendered, m.renderThreadEntry(te, width)...)
	}
	end := max(len(rendered)-m.scrollRight, 0)
	start := max(end-avail, 0)
	for _, rl := range rendered[start:end] {
		lines = append(lines, fitCell(width, rl))
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	return strings.Join(lines[:height], "\n")
}

func (m Model) renderEventKind(k peers.EventType) string {
	label := fmt.Sprintf("%-10s", string(k))
	switch k {
	case peers.EventMessage:
		return m.styles.Brand.Render(label)
	case peers.EventReceipt:
		return m.styles.Up.Render(label)
	case peers.EventRegister:
		return m.styles.Working.Render(label)
	case peers.EventDeregister:
		return m.styles.Warn.Render(label)
	default:
		return m.styles.Muted.Render(label)
	}
}

func (m Model) renderThreadEntry(te ThreadEntry, width int) []string {
	msg := te.Message
	rc := te.Receipt
	ts := time.UnixMilli(msg.TS).Format("15:04:05")
	dir := m.styles.Name.Render(msg.From) + m.styles.Muted.Render(" → ") + m.styles.Name.Render(msg.To)
	badge := m.renderReceiptBadge(msg.TS, rc)
	head := m.styles.Muted.Render(ts) + " " + dir + " " + m.styles.Muted.Render("#"+shortID(msg.ID)) + "  " + badge
	out := []string{head}
	if msg.ReplyTo != "" {
		q := "↳ reply #" + shortID(msg.ReplyTo)
		if msg.Quote != "" {
			q += " \"" + truncatePlain(msg.Quote, max(width-18, 12)) + "\""
		}
		out = append(out, "  "+m.styles.Muted.Render(q))
	}
	bodyLines := strings.Split(strings.TrimRight(msg.Content, "\n"), "\n")
	if len(bodyLines) > 4 {
		bodyLines = append(bodyLines[:4], fmt.Sprintf("… (+%d lines)", len(bodyLines)-4))
	}
	for _, bl := range bodyLines {
		for _, wrapped := range wrapPlain(bl, max(width-2, 16)) {
			out = append(out, "  "+wrapped)
		}
	}
	return out
}

func (m Model) renderReceiptBadge(sentTS int64, rc ReceiptState) string {
	check, reply, wait := "✓", "↩", "◌"
	if m.opts.ASCII {
		check, reply, wait = "ok", "re", ".."
	}
	if rc.RepliedTS > 0 {
		waitStr := ""
		if rc.ShownTS >= sentTS && sentTS > 0 {
			d := (time.Duration(rc.ShownTS-sentTS) * time.Millisecond).Round(time.Second)
			waitStr = fmt.Sprintf(" (%s)", d)
		}
		return m.styles.Up.Render(check+" shown"+waitStr) + " " + m.styles.Working.Render(reply+" replied")
	}
	if rc.ShownTS > 0 {
		waitStr := ""
		if rc.ShownTS >= sentTS && sentTS > 0 {
			d := (time.Duration(rc.ShownTS-sentTS) * time.Millisecond).Round(time.Second)
			waitStr = fmt.Sprintf(" +%s", d)
		}
		return m.styles.Up.Render(check + " shown" + waitStr)
	}
	return m.styles.Warn.Render(wait + " queued")
}

func (m Model) renderFooter(width int) string {
	switch m.prompt {
	case promptFilter:
		line := m.styles.TabActive.Render("/") + " " + m.filter + m.styles.Cursor.Render("█") +
			m.styles.Muted.Render("   (enter keep · esc clear)")
		return fitCell(width, line)
	case promptCompose:
		sel, _ := m.Selected()
		prefix := fmt.Sprintf("send → %s", sel.Name)
		if m.replyTo != "" {
			prefix += fmt.Sprintf(" (reply #%s)", shortID(m.replyTo))
		}
		line := m.styles.TabActive.Render(prefix+": ") + m.input + m.styles.Cursor.Render("█") +
			m.styles.Muted.Render("   (enter send · esc cancel)")
		return fitCell(width, line)
	case promptConfirmRelease:
		return fitCell(width, m.styles.Warn.Render(fmt.Sprintf("release 12h name lease for down peer %q? (y/n)", m.confirmTarget)))
	case promptConfirmReap:
		return fitCell(width, m.styles.Warn.Render(fmt.Sprintf("reap %d detached empty stale inbox(es) (>7d)? (y/n)", len(m.reapTargets))))
	}
	if m.errMsg != "" {
		return fitCell(width, m.styles.Blocked.Render("error: "+m.errMsg))
	}
	hints := "↑↓/jk select · tab firehose · / filter · g machine · m send · r reply · R release · X reap · q quit"
	if m.statusMsg != "" {
		return fitCell(width, m.styles.Up.Render(m.statusMsg)+m.styles.Muted.Render("  ·  "+hints))
	}
	return fitCell(width, m.styles.Muted.Render(hints))
}

func fitCell(width int, s string) string {
	if width <= 0 {
		return ""
	}
	sw := ansi.StringWidth(s)
	if sw > width {
		s = ansi.Cut(s, 0, width)
		sw = ansi.StringWidth(s)
	}
	if sw < width {
		s += strings.Repeat(" ", width-sw)
	}
	return s
}

func wrapPlain(s string, width int) []string {
	if width <= 0 || s == "" {
		return []string{s}
	}
	r := []rune(s)
	var out []string
	for len(r) > width {
		out = append(out, string(r[:width]))
		r = r[width:]
	}
	out = append(out, string(r))
	return out
}

func dropLastRune(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return ""
	}
	return string(r[:len(r)-1])
}

func abbreviatePath(path, home string) string {
	if path == "" || path == "/" {
		return path
	}
	prefix, rest := "/", strings.TrimPrefix(path, "/")
	if home != "" && home != "/" {
		if path == home {
			return "~"
		}
		if strings.HasPrefix(path, home+"/") {
			prefix, rest = "~/", strings.TrimPrefix(path, home+"/")
		}
	}
	parts := strings.Split(rest, "/")
	for i := range len(parts) - 1 {
		if parts[i] != "" {
			r := []rune(parts[i])
			parts[i] = string(r[0])
		}
	}
	return prefix + strings.Join(parts, "/")
}

// Run launches the interactive full-screen TUI until quit or ctx cancellation.
func Run(ctx context.Context, b Backend, opts Options) error {
	opts = opts.withDefaults()
	store := &LogStore{}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	m := New(b, store, opts)
	m.cancelBg = cancel

	go func() {
		_ = b.Watch(wctx, true, func(e peers.Envelope) {
			store.Ingest(e)
			select {
			case m.watchCh <- struct{}{}:
			default:
			}
		})
		close(m.watchCh)
	}()

	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	cancel()
	return err
}

// Dump replays the current log and roster and returns one rendered frame
// without requiring a TTY.
func Dump(ctx context.Context, b Backend, opts Options) (string, error) {
	opts = opts.withDefaults()
	if opts.Color {
		prev := lipgloss.ColorProfile()
		lipgloss.SetColorProfile(termenv.TrueColor)
		defer lipgloss.SetColorProfile(prev)
	}
	store := &LogStore{}
	wctx, wcancel := context.WithCancel(ctx)
	quiet := time.AfterFunc(400*time.Millisecond, wcancel)
	_ = b.Watch(wctx, true, func(e peers.Envelope) {
		store.Ingest(e)
		quiet.Reset(150 * time.Millisecond)
	})
	quiet.Stop()
	wcancel()

	rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
	defer rcancel()
	list, err := b.Peers(rctx)
	if err != nil {
		return "", err
	}
	cons, err := b.Consumers(rctx)
	if err != nil {
		return "", err
	}
	m := New(b, store, opts)
	m.ApplySnapshot(list, cons)
	return m.View(), nil
}
