package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// sessionState is what the statusline needs to render THIS session truthfully:
// the claimed name (may be a fallback twin or "" while ephemeral) and the name
// identity resolution wanted at session start. Keyed by the Claude process's
// pid — the one handle the MCP server (child of claude) and the statusline
// command (also spawned by claude) both share. Local-only by nature: the
// statusline always runs on the same machine as its session's MCP server.
type sessionState struct {
	Claimed string `json:"claimed"`
	Wanted  string `json:"wanted"`
	// MCPPID is the `cp3 mcp` process that wrote this. A newer server for the
	// same Claude pid uses it to stop its predecessor (see yieldOlderSibling).
	MCPPID    int    `json:"mcpPid,omitempty"`
	ProcStart string `json:"procStart,omitempty"`
}

func stateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "cp3", "by-claude-pid")
}

// StatePath returns the session-state file for a given claude pid.
func StatePath(pid int) string {
	d := stateDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, strconv.Itoa(pid))
}

// ReadState loads the state for a claude pid ("" fields if absent/corrupt, or
// if procStart is recorded and /proc/<pid>/stat reports a different start time).
func ReadState(pid int) sessionState {
	var st sessionState
	p := StatePath(pid)
	if p == "" {
		return st
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return st
	}
	if json.Unmarshal(b, &st) != nil {
		return sessionState{}
	}
	if st.ProcStart != "" {
		if got, ok := procStartTime(pid); ok && got != st.ProcStart {
			return sessionState{}
		}
	}
	return st
}

func (s *server) writeState() {
	p := StatePath(s.parentPID)
	if p == "" {
		return
	}
	os.MkdirAll(filepath.Dir(p), 0o700)
	procStart, _ := procStartTime(s.parentPID)
	b, _ := json.Marshal(sessionState{
		Claimed:   s.name(),
		Wanted:    s.wanted(),
		MCPPID:    os.Getpid(),
		ProcStart: procStart,
	})
	os.WriteFile(p, b, 0o600)
	pruneStale(filepath.Dir(p))
}

// pruneStale drops state files older than a week — files outlive their MCP
// process on purpose (reconnect continuity) but not forever (pid reuse).
var (
	timeNow  = time.Now
	timeHour = time.Hour
)

func pruneStale(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := timeNow().Add(-7 * 24 * timeHour)
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || !fi.ModTime().Before(cutoff) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if pid, err := strconv.Atoi(e.Name()); err == nil && pidAlive(pid) {
			var st sessionState
			if b, err := os.ReadFile(path); err == nil {
				_ = json.Unmarshal(b, &st)
			}
			if sameProcess(pid, st.ProcStart) {
				continue
			}
		}
		os.Remove(path)
	}
}
