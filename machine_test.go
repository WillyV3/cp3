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
