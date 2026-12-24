package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	idAlpha = "aaaaaaaa-1111-2222-3333-444444444444"
	idBeta  = "bbbbbbbb-1111-2222-3333-444444444444"
	idFresh = "fresh-0000-0000-0000-000000000000" // what the stand-in claims without --resume
)

// requirePrivate refuses to go on unless every tmux command from this process
// can only reach the throwaway server under tmuxRoot.
func requirePrivate(t *testing.T) {
	t.Helper()
	if os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" {
		t.Fatal("TMUX/TMUX_PANE is set: refusing to run tmux")
	}
	if tmuxRoot == "" || os.Getenv("TMUX_TMPDIR") != tmuxRoot {
		t.Fatalf("TMUX_TMPDIR=%q, want %q", os.Getenv("TMUX_TMPDIR"), tmuxRoot)
	}
	// With no server this fails, and a failing command cannot have touched
	// anyone's server. With one up, the socket must be ours.
	if out, err := exec.Command("tmux", "display-message", "-p", "#{socket_path}").Output(); err == nil {
		if sock := strings.TrimSpace(string(out)); !strings.HasPrefix(sock, tmuxRoot+"/") {
			t.Fatalf("tmux socket %q is outside %q: refusing to run tmux", sock, tmuxRoot)
		}
	}
}

func tmx(t *testing.T, args ...string) string {
	t.Helper()
	requirePrivate(t)
	out, err := exec.Command("tmux", args...).Output()
	if err != nil {
		t.Fatalf("tmux %v: %v", args, err)
	}
	return strings.TrimRight(string(out), "\n")
}

func tmuxUp() bool {
	return exec.Command("tmux", "list-sessions").Run() == nil
}

type testEnv struct {
	home string
	out  string // stand-in output dir
}

// newEnv gives the test its own HOME and stand-in output dir, and kills the
// private tmux server when it ends. Start any tmux server AFTER calling it:
// the server's environment is what the stand-in sees.
func newEnv(t *testing.T) testEnv {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not on PATH")
	}
	requirePrivate(t)
	e := testEnv{home: t.TempDir(), out: t.TempDir()}
	t.Setenv("HOME", e.home)
	t.Setenv("FAKE_OUT", e.out)
	old := launcherPath
	launcherPath = func() (string, error) { return cp3Bin, nil }
	t.Cleanup(func() {
		launcherPath = old
		requirePrivate(t)
		exec.Command("tmux", "kill-server").Run()
	})
	return e
}

func (e testEnv) transcript(t *testing.T, id string) {
	t.Helper()
	d := filepath.Join(e.home, ".claude", "projects", "-some-slug")
	os.MkdirAll(d, 0o755)
	if err := os.WriteFile(filepath.Join(d, id+".jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e testEnv) sessionFileRaw(t *testing.T, pid int, m map[string]any) {
	t.Helper()
	d := filepath.Join(e.home, ".claude", "sessions")
	os.MkdirAll(d, 0o755)
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(d, strconv.Itoa(pid)+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e testEnv) sessionFile(t *testing.T, pid int, id, cwd, tmuxField string) {
	t.Helper()
	m := map[string]any{"pid": pid, "sessionId": id, "cwd": cwd, "kind": "interactive"}
	if tmuxField != "" {
		m["tmux"] = tmuxField
	}
	e.sessionFileRaw(t, pid, m)
}

func (e testEnv) stateFileFull(t *testing.T, pid int, claimed, wanted string, mcpPID int) {
	t.Helper()
	d := filepath.Join(e.home, ".local", "share", "cp3", "by-claude-pid")
	os.MkdirAll(d, 0o755)
	m := map[string]any{"claimed": claimed, "wanted": wanted}
	if mcpPID != 0 {
		m["mcpPid"] = mcpPID
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(d, strconv.Itoa(pid)), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e testEnv) stateFile(t *testing.T, pid int, name string) {
	t.Helper()
	e.stateFileFull(t, pid, name, "", 0)
}

func startFakeClaude(t *testing.T, argv ...string) int {
	t.Helper()
	cmd := exec.Command(liveBin, argv...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

// startLive runs the sleeping fake claude with argv in a new window (or a new
// session when first is true) of the private server and writes the files a
// real claude session would have. Returns the pid.
func (e testEnv) startLive(t *testing.T, sess string, first bool, cwd, id, name string, argv ...string) int {
	t.Helper()
	var args []string
	if first {
		args = []string{"new-session", "-d", "-s", sess, "-c", cwd}
	} else {
		args = []string{"new-window", "-d", "-t", "=" + sess + ":", "-c", cwd}
	}
	args = append(args, "-P", "-F", "#{pane_pid} #{session_name}:#{window_id}.#{pane_id}", liveBin)
	f := strings.Fields(tmx(t, append(args, argv...)...))
	pid, _ := strconv.Atoi(f[0])
	e.sessionFile(t, pid, id, cwd, f[1])
	e.stateFile(t, pid, name)
	return pid
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (e testEnv) standinOut(id string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(e.out, id))
	return string(b), err == nil
}

// standinArgs returns the argv lines the stand-in recorded.
func standinArgs(rec string) []string {
	var out []string
	for _, l := range strings.Split(rec, "\n") {
		if v, ok := strings.CutPrefix(l, "arg="); ok {
			out = append(out, v)
		}
	}
	return out
}

func (e testEnv) waitLive(t *testing.T, ids ...string) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("live sessions %v", ids), func() bool {
		live, _, _ := liveSessions()
		have := []string{}
		for _, s := range live {
			have = append(have, s.ID)
		}
		for _, id := range ids {
			if !slices.Contains(have, id) {
				return false
			}
		}
		return true
	})
}

func readRecord(t *testing.T) savedRecord {
	t.Helper()
	rec, err := loadRecord()
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func writeTestRecord(t *testing.T, peers ...savedPeer) {
	t.Helper()
	if err := writeRecord(recordPath(), savedRecord{Saved: time.Now(), Peers: peers}); err != nil {
		t.Fatal(err)
	}
}

func restoreText(t *testing.T, dry bool) (string, []startedPeer) {
	t.Helper()
	var buf bytes.Buffer
	started, err := restorePeers(&buf, readRecord(t), dry)
	if err != nil {
		t.Fatal(err)
	}
	return buf.String(), started
}

func TestResumeFlags(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nothing", nil, nil},
		{"bare resume", []string{"--resume", "--dangerously-skip-permissions"}, []string{"--dangerously-skip-permissions"}},
		{"bare resume last", []string{"--chrome", "--resume"}, []string{"--chrome"}},
		{"resume id", []string{"--dangerously-skip-permissions", "--resume", "abc"}, []string{"--dangerously-skip-permissions"}},
		{"short r id", []string{"-r", "abc", "--chrome"}, []string{"--chrome"}},
		{"short r equals", []string{"-r=abc", "--chrome"}, []string{"--chrome"}},
		{"continue", []string{"-c", "--verbose"}, []string{"--verbose"}},
		{"long continue", []string{"--continue"}, nil},
		{"resume equals", []string{"--resume=abc", "--chrome"}, []string{"--chrome"}},
		{"fork session", []string{"--fork-session", "--chrome"}, []string{"--chrome"}},
		{"fork session prompt", []string{"--fork-session", "do it", "--chrome"}, nil},
		{"session id", []string{"--session-id", idAlpha, "--model", "opus"}, []string{"--model", "opus"}},
		{"session id equals", []string{"--session-id=" + idAlpha, "--chrome"}, []string{"--chrome"}},
		{"from pr", []string{"--from-pr", "12", "--chrome"}, []string{"--chrome"}},
		{"from pr equals", []string{"--from-pr=12", "--chrome"}, []string{"--chrome"}},
		{"from pr bare", []string{"--from-pr", "--chrome"}, []string{"--chrome"}},
		{"teleport", []string{"--teleport", "x", "--chrome"}, []string{"--chrome"}},
		{"teleport equals", []string{"--teleport=x", "--chrome"}, []string{"--chrome"}},
		{"all pickers", []string{"--fork-session", "--session-id", idAlpha, "--from-pr", "12", "--teleport", "x", "-r=old", "--model", "opus"}, []string{"--model", "opus"}},
		{"model value kept", []string{"--model", "opus", "--chrome"}, []string{"--model", "opus", "--chrome"}},
		{"flag equals value", []string{"--model=opus"}, []string{"--model=opus"}},
		{"prompt after bool dropped", []string{"--dangerously-skip-permissions", "fix the bug"}, []string{"--dangerously-skip-permissions"}},
		{"prompt ends scan", []string{"--chrome", "fix it", "--verbose"}, []string{"--chrome"}},
		{"prompt after resume id", []string{"--resume", "abc", "hello"}, nil},
		{"value after value-flag then prompt", []string{"--model", "opus", "do it", "--chrome"}, []string{"--model", "opus"}},
	}
	for _, c := range cases {
		if got := resumeFlags(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: resumeFlags(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestNeverBareResume(t *testing.T) {
	flagSets := [][]string{
		nil, {"--resume"}, {"--resume", "--chrome"}, {"-r"}, {"--chrome", "--resume"},
		{"--resume", "x"}, {"--resume=x"}, {"-c"}, {"--model", "opus"},
	}
	for _, flags := range flagSets {
		for _, transcript := range []bool{false, true} {
			for _, id := range []string{"", idAlpha} {
				argv := launchArgv("%1", "/tmp", "/bin/cp3", runArgs("n", claudeArgs(id, transcript, flags)))
				for i, a := range argv {
					if a != "--resume" {
						continue
					}
					if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "-") || !transcript || id == "" {
						t.Errorf("bare or unwanted --resume in %q (flags %q transcript %v id %q)", argv, flags, transcript, id)
					}
				}
			}
		}
	}
}

func TestSaveAndRestoreRoundTrip(t *testing.T) {
	e := newEnv(t)
	// Over ssh there is often no UTF-8 locale, and tmux then prints a tab in
	// its output as "_". The round trip has to work there too.
	t.Setenv("LC_ALL", "C")
	cwdA, cwdB := t.TempDir(), t.TempDir()
	e.transcript(t, idAlpha)
	e.transcript(t, idBeta)
	odd := `it's "quoted" here`
	e.startLive(t, "s1", true, cwdA, idAlpha, "alpha", "--dangerously-skip-permissions", "--resume", idAlpha, "--model", "opus")
	pidB := e.startLive(t, "s1", false, cwdB, idBeta, "beta", "--chrome", "--append-system-prompt", odd, "--resume="+idBeta, "write the thing")

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	t.Log("save output:\n" + out.String())
	if st, err := os.Stat(recordPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("record file: %v mode %v", err, st)
	}
	want := []savedPeer{
		{Name: "alpha", ID: idAlpha, Cwd: cwdA, Flags: []string{"--dangerously-skip-permissions", "--model", "opus"}, Session: "s1", Window: 0, Pane: 0},
		{Name: "beta", ID: idBeta, Cwd: cwdB, Flags: []string{"--chrome", "--append-system-prompt", odd}, Session: "s1", Window: 1, Pane: 0},
	}
	if got := readRecord(t).Peers; !reflect.DeepEqual(got, want) {
		t.Fatalf("record peers:\n got %+v\nwant %+v", got, want)
	}

	// The restart: everything dies, a different server comes up.
	tmx(t, "kill-server")
	waitUntil(t, "fake sessions to die", func() bool { return !pidAlive(pidB) })
	tmx(t, "new-session", "-d", "-s", "other")

	text, started := restoreText(t, false)
	t.Log("restore output:\n" + text)
	if len(started) != 2 {
		t.Fatalf("started %v", started)
	}
	e.waitLive(t, idAlpha, idBeta)
	for _, c := range []struct{ id, name, cwd string }{{idAlpha, "alpha", cwdA}, {idBeta, "beta", cwdB}} {
		rec, ok := e.standinOut(c.id)
		if !ok {
			t.Fatalf("stand-in for %s never ran", c.name)
		}
		if !strings.Contains(rec, "agent="+c.name+"\n") || !strings.Contains(rec, "pwd="+c.cwd+"\n") {
			t.Errorf("%s: wrong name or cwd:\n%s", c.name, rec)
		}
		args := standinArgs(rec)
		if len(args) < 3 || args[0] != "--resume" || args[1] != c.id {
			t.Errorf("%s: args %q should start with --resume %s", c.name, args, c.id)
		}
	}
	a, _ := e.standinOut(idAlpha)
	if got, w := standinArgs(a), []string{"--resume", idAlpha, "--dangerously-skip-permissions", "--model", "opus"}; !reflect.DeepEqual(got, w) {
		t.Errorf("alpha args %q, want %q", got, w)
	}
	b, _ := e.standinOut(idBeta)
	if got, w := standinArgs(b), []string{"--resume", idBeta, "--chrome", "--append-system-prompt", odd}; !reflect.DeepEqual(got, w) {
		t.Errorf("beta args %q, want %q", got, w)
	}

	// Second run: both are live, nothing may start.
	text2, started2 := restoreText(t, false)
	t.Log("second restore output:\n" + text2)
	if len(started2) != 0 || strings.Count(text2, "already running") != 2 || strings.Contains(text2, "started in") {
		t.Errorf("second restore should only skip:\n%s", text2)
	}
	live, _, _ := liveSessions()
	if len(live) != 2 {
		t.Errorf("%d live sessions after second restore, want 2", len(live))
	}
}

func TestRestoreBusyPaneSkipped(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	tmx(t, "new-session", "-d", "-s", "s1", "-c", cwd, "sleep", "300")
	waitUntil(t, "pane to run sleep", func() bool {
		return tmx(t, "display-message", "-p", "-t", "=s1:0.0", "#{pane_current_command}") == "sleep"
	})
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 0 || !strings.Contains(text, "pane is running sleep") {
		t.Errorf("want a busy-pane skip:\n%s", text)
	}
	time.Sleep(500 * time.Millisecond)
	if got := tmx(t, "display-message", "-p", "-t", "=s1:0.0", "#{pane_current_command}"); got != "sleep" {
		t.Errorf("pane now runs %q, want it untouched (sleep)", got)
	}
	if _, ok := e.standinOut(idAlpha); ok {
		t.Error("stand-in ran in a busy pane")
	}
}

func TestRestoreReusesIdleShellPane(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	pane := tmx(t, "new-session", "-d", "-s", "s1", "-P", "-F", "#{pane_id}")
	waitUntil(t, "shell", func() bool {
		return tmx(t, "display-message", "-p", "-t", pane, "#{pane_current_command}") == "bash"
	})
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 1 {
		t.Fatalf("want one start:\n%s", text)
	}
	e.waitLive(t, idAlpha)
	if got := tmx(t, "list-panes", "-a", "-F", "#{pane_id}"); got != pane {
		t.Errorf("panes %q, want only the original %s", got, pane)
	}
}

// A record older than the running session: the name is live under a newer
// conversation, so the old one must not start beside it.
func TestRestoreNameLiveUnderAnotherConversation(t *testing.T) {
	requirePrivate(t)
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	e.startLive(t, "s1", true, cwd, idBeta, "alpha")
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "old"})
	text, started := restoreText(t, false)
	if len(started) != 0 || !strings.Contains(text, "another conversation") || strings.Contains(tmx(t, "list-sessions", "-F", "#{session_name}"), "old") {
		t.Errorf("want a skip and no new session:\n%s", text)
	}
}

func TestRestoreCwdGone(t *testing.T) {
	e := newEnv(t)
	e.transcript(t, idAlpha)
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: filepath.Join(t.TempDir(), "gone"), Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 0 || !strings.Contains(text, "no longer exists") || tmuxUp() {
		t.Errorf("want a skip and no tmux server:\n%s", text)
	}
	_ = e
}

func TestRestoreNoTranscriptStartsFresh(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{"--chrome"}, Session: "s1"})
	text, _ := restoreText(t, false)
	if !strings.Contains(text, "started fresh: it had no conversation to resume") {
		t.Errorf("output:\n%s", text)
	}
	e.waitLive(t, idFresh)
	rec, _ := e.standinOut(idFresh)
	if got := standinArgs(rec); !reflect.DeepEqual(got, []string{"--chrome"}) {
		t.Errorf("args %q, want just the flags", got)
	}
}

func TestRestoreIgnoresBareResumeInRecord(t *testing.T) {
	e := newEnv(t)
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: t.TempDir(), Flags: []string{"--resume"}, Session: "s1"})
	restoreText(t, false)
	e.waitLive(t, idFresh)
	rec, _ := e.standinOut(idFresh)
	if got := standinArgs(rec); len(got) != 0 {
		t.Errorf("args %q, want none", got)
	}
}

func TestRestoreNoTmuxPositionPrintsCommand(t *testing.T) {
	e := newEnv(t)
	e.transcript(t, idAlpha)
	cwd := filepath.Join(t.TempDir(), "my dir")
	os.Mkdir(cwd, 0o755)
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{"--append-system-prompt", "it's"}})
	text, started := restoreText(t, false)
	want := "cd '" + cwd + "' && cp3 run --as alpha --resume " + idAlpha + " --append-system-prompt 'it'\\''s'"
	if len(started) != 0 || !strings.Contains(text, want) || tmuxUp() {
		t.Errorf("want %q and nothing started:\n%s", want, text)
	}
	if ents, _ := os.ReadDir(e.out); len(ents) != 0 {
		t.Error("stand-in ran")
	}
}

func TestRestoreDryRunChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.transcript(t, idAlpha)
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: t.TempDir(), Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, true)
	if len(started) != 0 || !strings.Contains(text, "would start") || tmuxUp() {
		t.Errorf("dry run output / tmux state wrong:\n%s", text)
	}
	if ents, _ := os.ReadDir(e.out); len(ents) != 0 {
		t.Error("stand-in ran")
	}
}

func TestSaveWithNoLiveSessionKeepsRecord(t *testing.T) {
	newEnv(t)
	writeTestRecord(t, savedPeer{Name: "old", ID: idAlpha, Cwd: "/x", Flags: []string{}})
	before, _ := os.ReadFile(recordPath())
	var out bytes.Buffer
	if err := runSave(&out); !errors.Is(err, errNoSessions) {
		t.Fatalf("err = %v, want errNoSessions", err)
	}
	after, _ := os.ReadFile(recordPath())
	if !bytes.Equal(before, after) {
		t.Error("record was overwritten")
	}
}

func TestSaveNoTmuxAndDeadSession(t *testing.T) {
	e := newEnv(t)
	cmd := exec.Command(liveBin, "--chrome", "hello world")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	e.sessionFile(t, cmd.Process.Pid, idAlpha, "/work", "")
	e.stateFile(t, cmd.Process.Pid, "alpha")
	// a pid that is gone, and a live one whose pane does not exist
	dead := exec.Command("true")
	dead.Run()
	e.sessionFile(t, dead.Process.Pid, idBeta, "/work", "")
	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	peers := readRecord(t).Peers
	want := []savedPeer{{Name: "alpha", ID: idAlpha, Cwd: "/work", Flags: []string{"--chrome"}}}
	if !reflect.DeepEqual(peers, want) {
		t.Errorf("peers %+v, want %+v", peers, want)
	}
	if !strings.Contains(out.String(), "not in tmux") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestAwaitRoster(t *testing.T) {
	calls := 0
	list := func(context.Context) ([]string, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("blip")
		}
		return []string{"alpha"}, nil
	}
	var out bytes.Buffer
	awaitRoster(&out, []startedPeer{{"alpha", "s1:0.0"}, {"beta", "s1:1.0"}}, list, 300*time.Millisecond, 10*time.Millisecond)
	s := out.String()
	if !strings.Contains(s, "alpha: back on the roster") || !strings.Contains(s, "beta: did not register in 300ms: look at pane s1:1.0") {
		t.Errorf("output:\n%s", s)
	}
}

// A pane id is only unique inside one tmux server. A session whose recorded
// pane id names some other pane here must be saved without a position, so
// that restore never respawns a pane the session was not in.
func TestSaveIgnoresAPaneThatDoesNotHoldTheSession(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	pid := e.startLive(t, "s1", true, cwd, idAlpha, "alpha")
	other := tmx(t, "new-window", "-d", "-t", "=s1:", "-P", "-F", "#{session_name}:#{window_id}.#{pane_id}")
	e.sessionFile(t, pid, idAlpha, cwd, other)

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t).Peers; len(got) != 1 || got[0].Session != "" {
		t.Fatalf("want alpha saved with no tmux position, got %+v", got)
	}
}

// A named session with no Claude session file (an agent-team teammate) cannot
// be saved. The save has to say so by name.
func TestSaveNamesWhatItCouldNotSave(t *testing.T) {
	e := newEnv(t)
	e.startLive(t, "s1", true, t.TempDir(), idAlpha, "alpha")
	d := filepath.Join(e.home, ".local", "share", "cp3", "by-claude-pid")
	state := fmt.Sprintf(`{"claimed":"teammate","mcpPid":%d}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(d, "999999"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "NOT saved") || !strings.Contains(out.String(), "teammate") || strings.Contains(out.String(), "NOT saved, no Claude session file (agent-team teammates have none): alpha") {
		t.Fatalf("save output:\n%s", out.String())
	}
}

func TestSaveParkedWithLiveJob(t *testing.T) {
	e := newEnv(t)
	frontPID := startFakeClaude(t, "--chrome")
	jobPID := os.Getpid()
	cwd := "/work/front"

	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": cwd, "parkedJobId": "job0c0de",
	})
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": cwd,
	})
	e.stateFileFull(t, frontPID, "", "caretaker", 0)
	e.stateFileFull(t, jobPID, "caretaker", "caretaker", jobPID)

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	want := []savedPeer{{Name: "caretaker", ID: idBeta, Cwd: cwd, Flags: []string{"--chrome"}}}
	if got := readRecord(t).Peers; !reflect.DeepEqual(got, want) {
		t.Fatalf("peers:\n got %+v\nwant %+v", got, want)
	}
	if strings.Contains(out.String(), "NOT saved") {
		t.Errorf("parked job name reported as unsaved:\n%s", out.String())
	}

	// Fallback order when job has not claimed: front Claimed, then front Wanted.
	e.stateFileFull(t, jobPID, "", "", 0)
	e.stateFileFull(t, frontPID, "front-claimed", "caretaker", 0)
	out.Reset()
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t).Peers[0].Name; got != "front-claimed" {
		t.Errorf("name with front claimed = %q, want front-claimed", got)
	}

	e.stateFileFull(t, frontPID, "", "caretaker", 0)
	out.Reset()
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t).Peers[0].Name; got != "caretaker" {
		t.Errorf("name falling back to front wanted = %q, want caretaker", got)
	}
}

func TestSaveParkedWithDeadJob(t *testing.T) {
	e := newEnv(t)
	frontPID := startFakeClaude(t, "--chrome")
	dead := exec.Command("true")
	dead.Run()
	deadPID := dead.Process.Pid

	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": "/work", "parkedJobId": "job0c0de",
	})
	e.sessionFileRaw(t, deadPID, map[string]any{
		"pid": deadPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": "/work",
	})
	e.stateFileFull(t, frontPID, "alpha", "alpha", 0)
	e.stateFileFull(t, deadPID, "stale-job", "", 0)

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	want := []savedPeer{{Name: "alpha", ID: idAlpha, Cwd: "/work", Flags: []string{"--chrome"}}}
	if got := readRecord(t).Peers; !reflect.DeepEqual(got, want) {
		t.Fatalf("peers:\n got %+v\nwant %+v", got, want)
	}
}

func TestSaveNoParkedJobUnchanged(t *testing.T) {
	e := newEnv(t)
	pidNamed := startFakeClaude(t, "--chrome")
	pidUnclaimed := startFakeClaude(t)
	jobPID := os.Getpid()

	e.sessionFile(t, pidNamed, idAlpha, "/work/a", "")
	e.stateFileFull(t, pidNamed, "alpha", "alpha", 0)
	e.sessionFile(t, pidUnclaimed, idFresh, "/work/b", "")
	e.stateFileFull(t, pidUnclaimed, "", "wanted-only", 0)
	// Unrelated live bg job must never be emitted on its own.
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "orphan-job", "cwd": "/work/bg",
	})

	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	got := readRecord(t).Peers
	if len(got) != 2 {
		t.Fatalf("got %d peers, want 2: %+v", len(got), got)
	}
	byID := map[string]savedPeer{}
	for _, p := range got {
		byID[p.ID] = p
	}
	if p := byID[idAlpha]; p.Name != "alpha" || p.Cwd != "/work/a" {
		t.Errorf("named peer = %+v", p)
	}
	if p := byID[idFresh]; p.Name != "" || p.Cwd != "/work/b" {
		t.Errorf("unclaimed unparked peer should keep empty name, got %+v", p)
	}
}

func TestRestoreSkipsRunningParkedConversation(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	e.transcript(t, idBeta)
	frontPID := startFakeClaude(t)
	jobPID := os.Getpid()

	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": cwd, "parkedJobId": "job0c0de",
	})
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": cwd,
	})
	e.stateFileFull(t, frontPID, "", "caretaker", 0)
	e.stateFileFull(t, jobPID, "caretaker", "caretaker", 0)

	// Record saved while parked: same conversation ID must be skipped as already running.
	writeTestRecord(t, savedPeer{Name: "caretaker", ID: idBeta, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 0 || !strings.Contains(text, "already running") || tmuxUp() {
		t.Fatalf("want already-running skip and nothing launched:\n%s", text)
	}
	if ents, _ := os.ReadDir(e.out); len(ents) != 0 {
		t.Fatalf("stand-in ran for already-running parked conversation: %v", ents)
	}

	// Older record with stale pre-park ID under the same name must also skip.
	writeTestRecord(t, savedPeer{Name: "caretaker", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text2, started2 := restoreText(t, false)
	if len(started2) != 0 || !strings.Contains(text2, "another conversation") || tmuxUp() {
		t.Fatalf("want another-conversation skip and nothing launched:\n%s", text2)
	}
	if ents, _ := os.ReadDir(e.out); len(ents) != 0 {
		t.Fatalf("stand-in ran for older record of parked peer: %v", ents)
	}
}

func TestSaveParkedJobProcStart(t *testing.T) {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("/proc/self/stat unreadable: %v", err)
	}
	s := string(b)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 {
		t.Fatalf("unexpected /proc/self/stat: %q", s)
	}
	fields := strings.Fields(s[idx+1:])
	if len(fields) <= 19 {
		t.Fatalf("too few fields in /proc/self/stat: %d", len(fields))
	}
	selfStart := fields[19]
	wrongStart := "1"
	if selfStart == wrongStart {
		wrongStart = "2"
	}

	e := newEnv(t)
	frontPID := startFakeClaude(t, "--chrome")
	jobPID := os.Getpid()

	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": "/work", "parkedJobId": "job0c0de",
	})
	e.stateFileFull(t, frontPID, "alpha", "alpha", 0)
	e.stateFileFull(t, jobPID, "caretaker", "caretaker", 0)

	// Reused pid (wrong procStart): job must be ignored, front saved as-is.
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": "/work", "procStart": wrongStart,
	})
	var out bytes.Buffer
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	wantFront := []savedPeer{{Name: "alpha", ID: idAlpha, Cwd: "/work", Flags: []string{"--chrome"}}}
	if got := readRecord(t).Peers; !reflect.DeepEqual(got, wantFront) {
		t.Fatalf("wrong procStart should ignore reused job pid:\n got %+v\nwant %+v", got, wantFront)
	}

	// Matching procStart: job's conversation and name are saved.
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": "/work", "procStart": selfStart,
	})
	out.Reset()
	if err := runSave(&out); err != nil {
		t.Fatal(err)
	}
	wantJob := []savedPeer{{Name: "caretaker", ID: idBeta, Cwd: "/work", Flags: []string{"--chrome"}}}
	if got := readRecord(t).Peers; !reflect.DeepEqual(got, wantJob) {
		t.Fatalf("matching procStart should save job:\n got %+v\nwant %+v", got, wantJob)
	}
}

func TestRestoreLoneJobHoldsNameAndSaveIgnoresIt(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	e.transcript(t, idBeta)
	jobPID := os.Getpid()
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg",
		"jobId": "job0c0de", "cwd": cwd,
	})
	e.stateFileFull(t, jobPID, "caretaker", "caretaker", jobPID)

	// Older record with pre-park conversation under the same name must skip.
	writeTestRecord(t, savedPeer{Name: "caretaker", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 0 || !strings.Contains(text, "another conversation") || tmuxUp() {
		t.Fatalf("want another-conversation skip for lone live job:\n%s", text)
	}

	// Save must still not record a lone job as its own peer.
	if err := runSave(&bytes.Buffer{}); !errors.Is(err, errNoSessions) {
		t.Fatalf("runSave with only a lone bg job: err = %v, want errNoSessions", err)
	}
}

func TestSaveFrontProcStart(t *testing.T) {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("/proc/self/stat unreadable: %v", err)
	}
	s := string(b)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 {
		t.Fatalf("unexpected /proc/self/stat: %q", s)
	}
	fields := strings.Fields(s[idx+1:])
	if len(fields) <= 19 {
		t.Fatalf("too few fields in /proc/self/stat: %d", len(fields))
	}
	selfStart := fields[19]
	wrongStart := "1"
	if selfStart == wrongStart {
		wrongStart = "2"
	}

	e := newEnv(t)
	frontPID := os.Getpid()
	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": "/work", "procStart": wrongStart,
	})
	if err := runSave(&bytes.Buffer{}); !errors.Is(err, errNoSessions) {
		t.Fatalf("reused front pid should not be saved: err = %v, want errNoSessions", err)
	}

	e.sessionFileRaw(t, frontPID, map[string]any{
		"pid": frontPID, "sessionId": idAlpha, "kind": "interactive",
		"cwd": "/work", "procStart": selfStart,
	})
	if err := runSave(&bytes.Buffer{}); err != nil {
		t.Fatalf("matching front procStart should save: %v", err)
	}
	if got := readRecord(t).Peers; len(got) != 1 || got[0].ID != idAlpha {
		t.Fatalf("got peers %+v, want 1 peer with id %s", got, idAlpha)
	}
}

func TestSaveTornSessionFileRetryRecoversAndIgnoresDead(t *testing.T) {
	e := newEnv(t)
	a := startFakeClaude(t)
	b := startFakeClaude(t)
	e.sessionFile(t, a, idAlpha, "/work/a", "")
	tornPath := filepath.Join(e.home, ".claude", "sessions", strconv.Itoa(b)+".json")
	if err := os.WriteFile(tornPath, []byte(`{"pid":`+strconv.Itoa(b)+`,"sessionId":"bbbb`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Dead pid with torn file must be ignored without failing save.
	dead := exec.Command("true")
	dead.Run()
	deadPath := filepath.Join(e.home, ".claude", "sessions", strconv.Itoa(dead.Process.Pid)+".json")
	if err := os.WriteFile(deadPath, []byte(`{"pid":`+strconv.Itoa(dead.Process.Pid)+`,"sessionId":"dead`), 0o644); err != nil {
		t.Fatal(err)
	}

	retries := 0
	origWait := retryWait
	t.Cleanup(func() { retryWait = origWait })
	retryWait = func() {
		retries++
		e.sessionFile(t, b, idBeta, "/work/b", "")
	}

	if err := runSave(&bytes.Buffer{}); err != nil {
		t.Fatalf("runSave should recover after retry: %v", err)
	}
	if retries != 1 {
		t.Fatalf("retries = %d, want 1", retries)
	}
	if n := len(readRecord(t).Peers); n != 2 {
		t.Fatalf("got %d peers after torn-read recovery, want 2", n)
	}
}
