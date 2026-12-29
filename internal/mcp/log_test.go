package mcp

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// What a session did and why has to be on disk: Claude Code keeps a server's
// stderr only from its first moments.
func TestLogfAlsoWritesTheLogFile(t *testing.T) {
	logf("presence for %q had lapsed", "coordinator")
	b, err := os.ReadFile(LogPath())
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("pid=%d [cp3-mcp] presence for \"coordinator\" had lapsed\n", os.Getpid())
	if !strings.HasSuffix(string(b), want) {
		t.Fatalf("log file ends %q, want it to end %q", b, want)
	}
}
