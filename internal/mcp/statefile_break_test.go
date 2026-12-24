package mcp

import (
	"os"
	"testing"
	"time"
)

// A claude pid P dies leaving its state file (nothing removes it on exit).
// An unrelated long-lived process takes P. Before ccf5e65 the file went after a
// week; now it is kept as long as P is alive, and a later claude that lands on
// P resumes the dead session's name in newServer (ReadState(parentPID).Claimed).
func TestBreakPruneKeepsStateOfReusedPID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	reused := os.Getpid() // stands in for the unrelated process now holding P
	wrongStart := "1"
	if got, ok := procStartTime(reused); ok && got == wrongStart {
		wrongStart = "2"
	}
	writeStateFor(t, reused, sessionState{Claimed: "keeper", Wanted: "keeper", ProcStart: wrongStart})
	origNow := timeNow
	t.Cleanup(func() { timeNow = origNow })
	base := time.Now()
	timeNow = func() time.Time { return base.Add(30 * 24 * time.Hour) }
	pruneStale(stateDir())
	if st := ReadState(reused); st.Claimed != "" {
		t.Fatalf("30-day-old state of a dead claude survives under a reused pid; a new claude at that pid resumes %q", st.Claimed)
	}
	if _, ok := procStartTime(reused); ok {
		if _, err := os.Stat(StatePath(reused)); !os.IsNotExist(err) {
			t.Fatalf("30-day-old state file for reused pid %d was not pruned, stat err=%v", reused, err)
		}
	}
}
