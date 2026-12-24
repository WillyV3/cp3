package mcp

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestPruneStaleKeepsLivePIDAndRemovesDeadPID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	deadCmd := exec.Command("true")
	if err := deadCmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := deadCmd.Process.Pid
	if pidAlive(deadPID) {
		t.Fatalf("expected pid %d to be dead", deadPID)
	}
	livePID := os.Getpid()

	writeStateFor(t, livePID, sessionState{Claimed: "live-peer", Wanted: "live-peer"})
	writeStateFor(t, deadPID, sessionState{Claimed: "dead-peer", Wanted: "dead-peer"})

	origNow, origHour := timeNow, timeHour
	t.Cleanup(func() {
		timeNow = origNow
		timeHour = origHour
	})
	base := time.Now()
	timeNow = func() time.Time { return base.Add(10 * 24 * timeHour) }

	pruneStale(stateDir())

	if _, err := os.Stat(StatePath(livePID)); err != nil {
		t.Errorf("10-day-old state file for live pid %d was removed: %v", livePID, err)
	}
	if _, err := os.Stat(StatePath(deadPID)); !os.IsNotExist(err) {
		t.Errorf("10-day-old state file for dead pid %d should be removed, stat err=%v", deadPID, err)
	}
}

func TestStateFileProcStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pid := os.Getpid()
	selfStart, ok := procStartTime(pid)
	if !ok {
		t.Skip("/proc/<pid>/stat unavailable")
	}
	wrongStart := "1"
	if selfStart == wrongStart {
		wrongStart = "2"
	}

	// writeState records parent's procStart and ReadState accepts it.
	s := &server{parentPID: pid, me: "alpha", configured: "alpha"}
	s.writeState()
	st := ReadState(pid)
	if st.ProcStart != selfStart || st.Claimed != "alpha" || st.Wanted != "alpha" {
		t.Fatalf("ReadState after writeState = %+v, want ProcStart=%q Claimed=alpha Wanted=alpha", st, selfStart)
	}

	// Fresh file with mismatched procStart: ReadState treats it as no state.
	writeStateFor(t, pid, sessionState{Claimed: "stale", Wanted: "stale", ProcStart: wrongStart})
	if got := ReadState(pid); got != (sessionState{}) {
		t.Fatalf("ReadState with mismatched procStart = %+v, want zero", got)
	}

	// Legacy file without procStart keeps existing behavior.
	writeStateFor(t, pid, sessionState{Claimed: "legacy", Wanted: "legacy"})
	if got := ReadState(pid); got.Claimed != "legacy" || got.Wanted != "legacy" {
		t.Fatalf("ReadState for legacy file without procStart = %+v, want legacy", got)
	}

	// pruneStale: keeps matching procStart past 7d, removes mismatched procStart past 7d.
	origNow, origHour := timeNow, timeHour
	t.Cleanup(func() {
		timeNow = origNow
		timeHour = origHour
	})
	base := time.Now()
	timeNow = func() time.Time { return base.Add(10 * 24 * timeHour) }

	writeStateFor(t, pid, sessionState{Claimed: "alpha", Wanted: "alpha", ProcStart: selfStart})
	pruneStale(stateDir())
	if _, err := os.Stat(StatePath(pid)); err != nil {
		t.Fatalf("10-day-old state file with matching procStart was removed: %v", err)
	}

	writeStateFor(t, pid, sessionState{Claimed: "stale", Wanted: "stale", ProcStart: wrongStart})
	pruneStale(stateDir())
	if _, err := os.Stat(StatePath(pid)); !os.IsNotExist(err) {
		t.Fatalf("10-day-old state file with mismatched procStart was not removed, stat err=%v", err)
	}
}
