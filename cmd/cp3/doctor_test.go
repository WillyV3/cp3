package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	peers "github.com/WillyV3/cp3"
	"github.com/WillyV3/cp3/internal/claudecode"
)

func TestIdentityVerdict(t *testing.T) {
	session := func(claimed, wanted string) claudecode.Session {
		return claudecode.Session{Name: claimed, Source: "mcp", Machine: "box", Cwd: "/w",
			MCP: &claudecode.MCPState{Claimed: claimed, Wanted: wanted}}
	}
	plain := func(name, src string) claudecode.Session { // no session above us
		return claudecode.Session{Name: name, Source: src, Machine: "box", Cwd: "/w"}
	}
	roster := func(names ...string) []peers.Peer {
		var out []peers.Peer
		for _, n := range names {
			out = append(out, peers.Peer{Agent: n, Machine: "box", Cwd: "/w"})
		}
		return out
	}
	const marker = "/w/.cp3-peer-name"
	cases := []struct {
		name            string
		who             claudecode.Session
		dirName, dirSrc string
		marker          string
		roster          []peers.Peer
		want            string // PASS, WARN, FAIL or "" for no line
		says            string
	}{
		{"renamed session, dir has only its default name", session("main", "main"), "w", "default", "", roster("main"), "PASS", `"main" (this session)`},
		{"renamed session, marker names someone else", session("main", "main"), "other", "file", marker, roster("main"), "WARN", marker},
		{"session whose name fell off the roster", session("main", "main"), "main", "file", marker, roster("else"), "FAIL", "NOT on the roster"},
		{"session holding a fallback name", session("x-box", "x"), "x", "file", marker, roster("x", "x-box"), "WARN", `wanted "x"`},
		{"plain shell, name is live", plain("x", "file"), "x", "file", marker, roster("x"), "PASS", "from " + marker},
		{"plain shell, another name runs here", plain("x", "file"), "x", "file", marker, roster("y"), "FAIL", `"y" is running in this dir`},
		{"plain shell, empty dir", plain("x", "default"), "x", "default", "", nil, "WARN", "no session in this dir"},
		{"no identity at all", plain("", "none"), "", "none", "", roster("y"), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, warn, detail := identityVerdict(tc.who, tc.dirName, tc.dirSrc, tc.marker, tc.roster)
			got := "FAIL"
			switch {
			case detail == "":
				got = ""
			case warn:
				got = "WARN"
			case ok:
				got = "PASS"
			}
			if got != tc.want || !strings.Contains(detail, tc.says) {
				t.Fatalf("got %s %q, want %s containing %q", got, detail, tc.want, tc.says)
			}
		})
	}
}

func TestClaudeDelivery(t *testing.T) {
	write := func(t *testing.T, home, rel, body string) {
		t.Helper()
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, claudeJSON string
		want             bool
	}{
		{"no claude.json", "", false},
		{"no entry", `{"mcpServers":{}}`, false},
		{"runnable entry", `{"mcpServers":{"claude-peers":{"command":"sh"}}}`, true},
		{"not executable", `{"mcpServers":{"claude-peers":{"command":"/nope/cp3"}}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.claudeJSON != "" {
				write(t, home, ".claude.json", tc.claudeJSON)
			}
			got, detail := claudeDelivery(home)
			if got != tc.want {
				t.Fatalf("ok = %v (%s), want %v", got, detail, tc.want)
			}
		})
	}
}
