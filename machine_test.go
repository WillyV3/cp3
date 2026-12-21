package peers

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestMachine(t *testing.T) {
	m := Machine()
	if runtime.GOOS == "darwin" {
		if m == "" || strings.Contains(m, ".") {
			t.Fatalf("Machine() = %q, want the bare LocalHostName", m)
		}
		return
	}
	if h, _ := os.Hostname(); m != h {
		t.Fatalf("Machine() = %q, want os.Hostname %q", m, h)
	}
}

// A record written under any name this box has gone by is this box's.
func TestSameMachine(t *testing.T) {
	me := Machine()
	h, _ := os.Hostname()
	for recorded, want := range map[string]bool{
		me:            true,
		me + ".local": true,
		h:             true,
		"other-box":   false,
	} {
		if got := SameMachine(recorded, me); got != want {
			t.Errorf("SameMachine(%q, %q) = %v, want %v", recorded, me, got, want)
		}
	}
	if SameMachine(h, "some-other-claimant") && h != "some-other-claimant" {
		t.Error("a claimant naming another box got this box's aliases")
	}
}
