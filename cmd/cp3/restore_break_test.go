package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The tmux server dies: the front claude in the pane dies with it, but the
// background job (daemon-owned: its parent is `claude bg-pty-host`, its own
// session id) keeps running the conversation. Restore must not resume that
// conversation a second time in the front's old pane.
func TestBreakRestoreDuplicatesLiveJobWhenFrontDied(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idBeta)
	jobPID := os.Getpid()
	e.sessionFileRaw(t, jobPID, map[string]any{
		"pid": jobPID, "sessionId": idBeta, "kind": "bg", "jobId": "job0c0de", "cwd": cwd,
	})
	e.stateFileFull(t, jobPID, "caretaker", "caretaker", jobPID)
	// tmux-resurrect brought the layout back: an idle shell where the front was.
	pane := tmx(t, "new-session", "-d", "-s", "s1", "-c", cwd, "-P", "-F", "#{pane_id}")
	waitUntil(t, "shell", func() bool {
		c := tmx(t, "display-message", "-p", "-t", pane, "#{pane_current_command}")
		return c == "bash" || c == "zsh"
	})
	writeTestRecord(t, savedPeer{Name: "caretaker", ID: idBeta, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 0 {
		t.Fatalf("restore resumed %s while its background job still runs it:\n%s", shortID(idBeta), text)
	}
}

// A front whose pid was reused by an unrelated process (its session file has a
// procStart that no longer matches) is counted as live, so its conversation is
// "already running" and is never restored. The fix only applied procStart to jobs.
func TestBreakRestoreTrustsReusedFrontPID(t *testing.T) {
	e := newEnv(t)
	cwd := t.TempDir()
	e.transcript(t, idAlpha)
	e.sessionFileRaw(t, os.Getpid(), map[string]any{
		"pid": os.Getpid(), "sessionId": idAlpha, "kind": "interactive", "cwd": cwd, "procStart": "1",
	})
	pane := tmx(t, "new-session", "-d", "-s", "s1", "-c", cwd, "-P", "-F", "#{pane_id}")
	waitUntil(t, "shell", func() bool {
		c := tmx(t, "display-message", "-p", "-t", pane, "#{pane_current_command}")
		return c == "bash" || c == "zsh"
	})
	writeTestRecord(t, savedPeer{Name: "alpha", ID: idAlpha, Cwd: cwd, Flags: []string{}, Session: "s1"})
	text, started := restoreText(t, false)
	if len(started) != 1 {
		t.Fatalf("dead conversation treated as running because its pid was reused:\n%s", text)
	}
}

// Claude rewrites its session file in place. A torn read of ONE file drops that
// peer, and save overwrites a good two-peer record with a one-peer record.
func TestBreakSaveTornSessionFileShrinksRecord(t *testing.T) {
	e := newEnv(t)
	a := startFakeClaude(t)
	b := startFakeClaude(t)
	e.sessionFile(t, a, idAlpha, "/work/a", "")
	e.sessionFile(t, b, idBeta, "/work/b", "")
	if err := runSave(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if n := len(readRecord(t).Peers); n != 2 {
		t.Fatalf("setup: %d peers", n)
	}
	torn := `{"pid":` + strconv.Itoa(b) + `,"sessionId":"bbbb`
	if err := os.WriteFile(filepath.Join(e.home, ".claude", "sessions", strconv.Itoa(b)+".json"), []byte(torn), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSave(&bytes.Buffer{}); err == nil {
		t.Fatal("expected runSave to fail on torn session file of a live peer")
	}
	if n := len(readRecord(t).Peers); n != 2 {
		t.Fatalf("a torn session file of a live peer replaced a 2-peer record with %d peer(s)", n)
	}
}

// resumeFlags promises to drop everything that picks a conversation.
func TestBreakResumeFlagsKeepsConversationPickers(t *testing.T) {
	got := resumeFlags([]string{"--fork-session", "--session-id", "cccccccc-0000-0000-0000-000000000000", "--from-pr", "12", "--teleport", "x", "-r=old"})
	for _, bad := range []string{"--fork-session", "--session-id", "--from-pr", "--teleport", "-r=old"} {
		if slices.Contains(got, bad) || slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, bad+"=") }) {
			t.Errorf("resumeFlags kept %s: %v", bad, got)
		}
	}
}
