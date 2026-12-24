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
