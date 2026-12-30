package peers

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
// coordinator/mobile-app involuntary-rename class of incident this resolver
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

const maxNameLen = 32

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
	if len(out) > maxNameLen {
		out = strings.Trim(out[:maxNameLen], "-")
	}
	return out
}

var (
	darwinLocalHostName = queryScutilLocalHostName
	darwinMachineMu     sync.Mutex
	darwinMachineVal    string
	darwinMachineWarned bool
)

func scutilBinary() string {
	const abs = "/usr/sbin/scutil"
	if fi, err := os.Stat(abs); err == nil && !fi.IsDir() {
		return abs
	}
	return "scutil"
}

func queryScutilLocalHostName() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, scutilBinary(), "--get", "LocalHostName")
	cmd.WaitDelay = time.Second
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("scutil --get LocalHostName: %w", err)
	}
	n := strings.TrimSpace(string(b))
	if n == "" {
		return "", fmt.Errorf("scutil --get LocalHostName returned an empty name")
	}
	return n, nil
}

func resolveDarwinMachine() (string, error) {
	darwinMachineMu.Lock()
	defer darwinMachineMu.Unlock()
	if darwinMachineVal != "" {
		return darwinMachineVal, nil
	}
	n, err := darwinLocalHostName()
	if err != nil {
		if !darwinMachineWarned {
			darwinMachineWarned = true
			fmt.Fprintf(os.Stderr, "cp3: %v\n", err)
		}
		return "", err
	}
	darwinMachineVal = n
	return n, nil
}

// ResolveMachine returns this box's canonical fleet name, or an error when it
// cannot be read. On macOS os.Hostname follows DHCP/mDNS ("Mac" one hour,
// "macbook1.local" the next) and split one laptop into two roster machines;
// LocalHostName is pinned in process memory once read and never falls back to
// os.Hostname on a timeout or failure.
func ResolveMachine() (string, error) {
	if runtime.GOOS == "darwin" {
		return resolveDarwinMachine()
	}
	h, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("hostname: %w", err)
	}
	if strings.TrimSpace(h) == "" {
		return "", fmt.Errorf("hostname returned an empty name")
	}
	return h, nil
}

// Machine is ResolveMachine for read-only callers (statusline, doctor) that
// degrade cleanly on "" rather than exiting. Registering callers use
// ResolveMachine so a failed lookup fails fast instead of inventing a name.
func Machine() string {
	m, _ := ResolveMachine()
	return m
}
