package mcp

import (
	"os"
	"testing"
)

// Tests run from inside a cp3 session inherit its CLAUDE_PEERS_AGENT, which
// outranks the directory identity every identity test expects.
//
// HOME is a scratch directory: the server under test appends to a log file and
// keeps a host id there, and neither belongs in the developer's own.
var origHome string

func TestMain(m *testing.M) {
	origHome = os.Getenv("HOME")
	os.Unsetenv("CLAUDE_PEERS_AGENT")
	home, err := os.MkdirTemp("", "cp3-mcp-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
