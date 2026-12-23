package peers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// identityMarkerFile is the current, self-documenting marker name: it names
// the peer identity a session in this directory should claim. Renamed from
// the legacy identityMarkerFileLegacy because "which peer does this dir
// claim" wasn't obvious from ".claude-peers-agent" to someone who'd never
// seen it before.
const identityMarkerFile = ".cp3-peer-name"

// identityMarkerFileLegacy is read forever, not for one deprecation window.
// The fleet has ~20 of these already (project dirs, several home dirs with a
// deliberately-chosen name unrelated to the dir's basename). A cutover that
// stops reading it would silently rename every one of those sessions back to
// its dir-basename default the next time cp3 restarts there — exactly the
// astrobot/sontara-mobile involuntary-rename class of incident this resolver
// exists to prevent. One extra os.ReadFile is cheaper than that risk forever.
const identityMarkerFileLegacy = ".claude-peers-agent"

// ResolveIdentity resolves this session's agent name, most explicit wins:
// explicit (--as flag) > CLAUDE_PEERS_AGENT > marker file in cwd > sanitized
// basename of cwd. The dir default makes the common case zero-config: the
// agent working in ~/projects/pith is "pith" — which is how people already
// think about their sessions. Source is "flag", "env", "file", or "default".
func ResolveIdentity(cwd, explicit string) (name, source string) {
	if explicit != "" {
		return SanitizeName(explicit), "flag"
	}
	if v := os.Getenv("CLAUDE_PEERS_AGENT"); v != "" {
		return SanitizeName(v), "env"
	}
	if p := MarkerPath(cwd); p != "" {
		b, _ := os.ReadFile(p)
		return SanitizeName(string(b)), "file"
	}
	if n := SanitizeName(filepath.Base(cwd)); n != "" && n != "/" {
		return n, "default"
	}
	return "", "none"
}

// MarkerPath is the marker file ResolveIdentity takes cwd's name from, or ""
// when there is none. Two file names are read, so "from file" alone does not
// say which one won: on inspiron a .cp3-peer-name nobody remembered shadowed
// the .claude-peers-agent everyone was looking at.
func MarkerPath(cwd string) string {
	for _, marker := range [...]string{identityMarkerFile, identityMarkerFileLegacy} {
		p := filepath.Join(cwd, marker)
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
			return p
		}
	}
	return ""
}

// SanitizeName makes a string safe as a NATS subject token (names ride in
// peers.msg.<name>): lowercase, [a-z0-9_-] only, everything else collapses to
// a single '-', trimmed, capped at 32 chars. Returns "" if nothing survives.
func SanitizeName(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = strings.Trim(out[:32], "-")
	}
	return out
}

// Machine is this box's fleet name. On macOS os.Hostname follows the network:
// one Mac reported "Mac" and "macbook1.local" in the same week and showed up
// as two machines. LocalHostName is the name its owner set, and needs no sudo.
func Machine() string {
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "scutil", "--get", "LocalHostName")
		cmd.WaitDelay = time.Second
		if b, err := cmd.Output(); err == nil {
			if n := strings.TrimSpace(string(b)); n != "" {
				return n
			}
		}
	}
	h, _ := os.Hostname()
	return h
}
