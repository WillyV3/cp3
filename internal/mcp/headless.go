package mcp

import (
	"os/exec"
	"strconv"
	"strings"
)

// parentArgs is the launching Claude's command line, "" when it cannot be
// read. ps, not /proc, so it works on macOS too. A variable for tests.
var parentArgs = func(pid int) string {
	out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// argsBeforeDoubleDash returns the portion of a ps-joined command line before
// a standalone "--" separator, or the whole string when none is present.
func argsBeforeDoubleDash(args string) string {
	fields := strings.Fields(args)
	for i, f := range fields {
		if f == "--" {
			fields = fields[:i]
			break
		}
	}
	return strings.Join(fields, " ")
}

// headlessReason says why this Claude must stay ephemeral (send and list,
// but no name, no presence), or "" when it is a session a person sits in.
//
// A Claude that another program drives is not a peer anyone can talk to:
// pi-claude-bridge runs Claude Code as pi's model backend, and that child
// loaded the claude-peers MCP from ~/.claude.json and claimed the directory's
// name as a "claude" peer, racing the pi session that was the real peer
// (homelab, 2026-10-21: pi got "homelab-pi-test-pi", the bridge child held
// "homelab-pi-test", mail to the bare name went to a process that never
// read it). The same is true of claude -p from a cron or a daemon. Three
// signals, any one is enough: the Agent SDK marks its child's environment,
// pi marks every child it spawns, and a headless Claude's command line says
// so. CLAUDE_PEERS_EPHEMERAL stays as the explicit override.
func headlessReason(getenv func(string) string, args string) string {
	switch {
	case getenv("CLAUDE_PEERS_EPHEMERAL") != "":
		return "CLAUDE_PEERS_EPHEMERAL set"
	case strings.HasPrefix(getenv("CLAUDE_CODE_ENTRYPOINT"), "sdk-"):
		return "this Claude is driven by the Agent SDK (CLAUDE_CODE_ENTRYPOINT=" + getenv("CLAUDE_CODE_ENTRYPOINT") + ")"
	case getenv("PI_CODING_AGENT") != "":
		return "this Claude is pi's model backend (PI_CODING_AGENT set); the pi session is the peer"
	}
	a := " " + argsBeforeDoubleDash(args) + " "
	switch {
	case strings.Contains(a, " --output-format stream-json "), strings.Contains(a, " --input-format stream-json "):
		return "this Claude is headless (stream-json)"
	case strings.Contains(a, " -p "), strings.Contains(a, " --print "):
		return "this Claude is headless (-p)"
	}
	return ""
}

// isUUID reports whether s is a standard 8-4-4-4-12 hexadecimal UUID (any case).
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// resumeSessionID returns the UUID conversation id from a parent Claude command
// line carrying --resume/-r/--session-id, or "" when absent, not a UUID (Claude
// also accepts session names and search terms there), or combined with
// --fork-session. Lets a resumed Claude session claim its peer name under the
// same session id as a swap placeholder without leaking extra env vars.
func resumeSessionID(args string) string {
	fields := strings.Fields(argsBeforeDoubleDash(args))
	var id string
	for i := 0; i < len(fields); i++ {
		a := fields[i]
		if a == "--fork-session" || strings.HasPrefix(a, "--fork-session=") {
			return ""
		}
		switch {
		case a == "--resume" || a == "-r" || a == "--session-id":
			if i+1 < len(fields) && !strings.HasPrefix(fields[i+1], "-") {
				id = fields[i+1]
				i++
			}
		case strings.HasPrefix(a, "--resume="):
			id = strings.TrimPrefix(a, "--resume=")
		case strings.HasPrefix(a, "-r="):
			id = strings.TrimPrefix(a, "-r=")
		case strings.HasPrefix(a, "--session-id="):
			id = strings.TrimPrefix(a, "--session-id=")
		}
	}
	if !isUUID(id) {
		return ""
	}
	return id
}
