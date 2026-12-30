package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func (e testEnv) piStateFile(t *testing.T, st piSeatState) {
	t.Helper()
	d := filepath.Join(e.home, ".local", "share", "cp3", "by-pi-pid")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, strconv.Itoa(st.PID)), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResumeFlagsStopsAtDoubleDash(t *testing.T) {
	got := resumeFlags([]string{"--resume", idAlpha, "--allowedTools", "Bash", "--", "<engine-handover>", "--extra"})
	want := []string{"--allowedTools", "Bash"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resumeFlags = %v, want %v", got, want)
	}
}

func TestSeatGetAndSet(t *testing.T) {
	_ = newEnv(t)

	if _, ok, err := getSeat("alpha"); err != nil || ok {
		t.Fatalf("getSeat missing: ok=%v err=%v", ok, err)
	}

	got, err := setSeat("alpha", []string{
		"id=" + idAlpha,
		"cwd=/work/a",
		"engine=pi",
		"pi_session=/tmp/p.jsonl",
		"claude_seen=u-1",
		"pi_seen=p-1",
		"session=work",
		"window=1",
		"pane=2",
		`flags_json=["--chrome","--model","opus"]`,
	})
	if err != nil {
		t.Fatalf("setSeat create: %v", err)
	}
	want := savedPeer{
		Name:       "alpha",
		ID:         idAlpha,
		Cwd:        "/work/a",
		Flags:      []string{"--chrome", "--model", "opus"},
		Session:    "work",
		Window:     1,
		Pane:       2,
		Engine:     "pi",
		PiSession:  "/tmp/p.jsonl",
		ClaudeSeen: "u-1",
		PiSeen:     "p-1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("setSeat got %+v, want %+v", got, want)
	}

	loaded, ok, err := getSeat("alpha")
	if err != nil || !ok || !reflect.DeepEqual(loaded, want) {
		t.Fatalf("getSeat: ok=%v err=%v got=%+v", ok, err, loaded)
	}

	// Switching engine back to claude normalizes Engine to "" while keeping marks.
	updated, err := setSeat("alpha", []string{"engine=claude", "pi_seen=p-2"})
	if err != nil {
		t.Fatalf("setSeat update: %v", err)
	}
	if updated.Engine != "" || updated.PiSeen != "p-2" || updated.ClaudeSeen != "u-1" || updated.ID != idAlpha {
		t.Fatalf("unexpected update: %+v", updated)
	}

	if _, err := setSeat("alpha", []string{"unknown=1"}); err == nil {
		t.Fatal("expected error for unknown key")
	}
	if _, err := setSeat("alpha", []string{"engine=bogus"}); err == nil {
		t.Fatal("expected error for invalid engine")
	}
}

func TestSaveCarriesSwapMarksAndSavesSwappedPiSeats(t *testing.T) {
	e := newEnv(t)
	cwdA := t.TempDir()
	cwdB := t.TempDir()
	cwdC := t.TempDir()

	// Pre-populate saved-peers.json with swapped metadata for alpha (now claude) and beta (now pi).
	writeTestRecord(t,
		savedPeer{
			Name: "alpha", ID: idAlpha, Cwd: cwdA, Flags: []string{"--chrome"},
			PiSession: "/sessions/alpha.jsonl", ClaudeSeen: "c-10", PiSeen: "p-10",
		},
		savedPeer{
			Name: "beta", ID: idBeta, Cwd: cwdB, Flags: []string{"--model", "opus"},
			Engine: "pi", PiSession: "/sessions/beta-old.jsonl", ClaudeSeen: "c-20", PiSeen: "p-20",
		},
	)

	// Start live Claude for alpha in tmux.
	_ = e.startLive(t, "work", true, cwdA, idAlpha, "alpha", "--chrome")

	// Start live fake pi for beta in a second window of the same tmux session.
	out := tmx(t, "new-window", "-d", "-t", "=work:", "-c", cwdB, "-P", "-F", "#{pane_pid} #{pane_id}", liveBin)
	f := strings.Fields(out)
	betaPID, _ := strconv.Atoi(f[0])
	betaPane := f[1]
	e.piStateFile(t, piSeatState{
		PID: betaPID, Claimed: "beta", SessionFile: "/sessions/beta-new.jsonl",
		SessionID: "pi-sess-beta", Cwd: cwdB, TmuxPane: betaPane,
	})

	// Start an UNSWAPPED pi session (gamma has no previous entry in saved-peers.json): must be left out.
	gammaPID := startFakeClaude(t)
	e.piStateFile(t, piSeatState{
		PID: gammaPID, Claimed: "gamma", SessionFile: "/sessions/gamma.jsonl",
		SessionID: "pi-sess-gamma", Cwd: cwdC,
	})

	// Dead pid in by-pi-pid must be ignored.
	e.piStateFile(t, piSeatState{
		PID: 999999, Claimed: "beta", SessionFile: "/sessions/dead.jsonl",
		SessionID: "dead", Cwd: cwdB,
	})

	var buf bytes.Buffer
	if err := runSave(&buf); err != nil {
		t.Fatalf("runSave: %v", err)
	}

	got := readRecord(t).Peers
	if len(got) != 2 {
		t.Fatalf("got %d peers (%+v), want 2 (alpha claude + beta pi, excluding gamma)", len(got), got)
	}
	byName := map[string]savedPeer{}
	for _, p := range got {
		byName[p.Name] = p
	}
	a := byName["alpha"]
	if a.Engine != "" || a.ID != idAlpha || a.PiSession != "/sessions/alpha.jsonl" || a.ClaudeSeen != "c-10" || a.PiSeen != "p-10" {
		t.Fatalf("alpha marks not preserved: %+v", a)
	}
	b := byName["beta"]
	if b.Engine != "pi" || b.ID != idBeta || !reflect.DeepEqual(b.Flags, []string{"--model", "opus"}) ||
		b.PiSession != "/sessions/beta-new.jsonl" || b.ClaudeSeen != "c-20" || b.PiSeen != "p-20" ||
		b.Session != "work" || b.Window != 1 {
		t.Fatalf("beta pi seat mismatch: %+v", b)
	}
}

func TestSaveAndSeatConcurrentNoLostMarks(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	pid := startFakeClaude(t, "--chrome")
	e.sessionFile(t, pid, idAlpha, cwd, "")
	e.stateFile(t, pid, "alpha")

	// Seed initial record.
	if _, err := setSeat("alpha", []string{
		"id=" + idAlpha, "cwd=" + cwd, "pi_session=/s/p.jsonl", "claude_seen=c-0", "pi_seen=p-0",
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 100)

	// Writer 1: repeated cp3 save.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 25 {
			if err := runSave(&bytes.Buffer{}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Writer 2: repeated seat mark updates (simulating swaps updating marks).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 25; i++ {
			if _, err := setSeat("alpha", []string{
				"claude_seen=c-" + strconv.Itoa(i),
				"pi_seen=p-" + strconv.Itoa(i),
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent save/seat error: %v", err)
	}

	// Final record must parse cleanly and retain the final marks (c-25, p-25).
	got, ok, err := getSeat("alpha")
	if err != nil || !ok {
		t.Fatalf("getSeat after race: ok=%v err=%v", ok, err)
	}
	if got.ClaudeSeen != "c-25" || got.PiSeen != "p-25" || got.PiSession != "/s/p.jsonl" {
		t.Fatalf("marks lost during concurrent save/seat: %+v", got)
	}
}

func TestRestorePiEngine(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	piSess := filepath.Join(e.home, "pi-session.jsonl")
	if err := os.WriteFile(piSess, []byte(`{"type":"session","version":3,"id":"s1","cwd":"`+cwd+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write a stand-in pi script that records env + argv into $FAKE_OUT/pi-restore.
	fakePi := filepath.Join(e.home, "fake-pi")
	script := `#!/bin/bash
{
  printf 'agent=%s\n' "$CLAUDE_PEERS_AGENT"
  printf 'session=%s\n' "$CP3_SESSION"
  printf 'pwd=%s\n' "$PWD"
  for a in "$@"; do printf 'arg=%s\n' "$a"; done
} > "$FAKE_OUT/pi-restore"
exec sleep 300
`
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origPi := piLauncherPath
	piLauncherPath = func() (string, error) { return fakePi, nil }
	t.Cleanup(func() { piLauncherPath = origPi })

	// Put pi-args in ~/.config/cp3/pi-args and verify CP3_PI_ARGS overrides it.
	cfgDir := filepath.Join(e.home, ".config", "cp3")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "pi-args"), []byte("--model from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CP3_PI_ARGS", "--model from-env --no-skills")

	writeTestRecord(t, savedPeer{
		Name: "piseat", ID: idAlpha, Cwd: cwd, Flags: []string{"--chrome"},
		Session: "work", Window: 0, Pane: 0,
		Engine: "pi", PiSession: piSess, ClaudeSeen: "u1", PiSeen: "p1",
	})

	// Dry run changes nothing.
	dryOut, dryStarted := restoreText(t, true)
	if len(dryStarted) != 0 || !strings.Contains(dryOut, "resuming pi session") || tmuxUp() {
		t.Fatalf("dry-run mismatch: started=%v tmuxUp=%v out=%s", dryStarted, tmuxUp(), dryOut)
	}

	// Real restore starts fake-pi in tmux with expected env and args.
	text, started := restoreText(t, false)
	if len(started) != 1 || started[0].Name != "piseat" {
		t.Fatalf("restore started=%+v out=%s", started, text)
	}
	waitUntil(t, "fake-pi output", func() bool {
		_, ok := e.standinOut("pi-restore")
		return ok
	})
	rec, _ := e.standinOut("pi-restore")
	if !strings.Contains(rec, "agent=piseat\n") || !strings.Contains(rec, "session="+idAlpha+"\n") {
		t.Fatalf("missing env in restored pi:\n%s", rec)
	}
	wantArgs := []string{"--session", piSess, "--model", "from-env", "--no-skills"}
	if gotArgs := standinArgs(rec); !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("restored pi args = %v, want %v", gotArgs, wantArgs)
	}

	// If a live pi seat already holds piseat, restore skips it.
	livePi := startFakeClaude(t)
	e.piStateFile(t, piSeatState{PID: livePi, Claimed: "piseat", SessionFile: piSess, SessionID: "s1", Cwd: cwd})
	skipOut, skipStarted := restoreText(t, false)
	if len(skipStarted) != 0 || !strings.Contains(skipOut, "skip, already running") {
		t.Fatalf("expected skip when pi seat is live: started=%v out=%s", skipStarted, skipOut)
	}
}
