package mcp

import (
	"os/exec"
	"strings"
	"testing"
)

func TestHeadlessReason(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	none := env(nil)
	cases := []struct {
		name   string
		getenv func(string) string
		args   string
		want   string // substring of the reason, "" for a real session
	}{
		{"interactive claude", none, "claude", ""},
		{"plain claude", none, "claude", ""},
		{"interactive with a -p inside a word", none, "claude --plugin-dir /x/mod --mcp-config /x/no-p.json", ""},
		{"agent sdk child (pi-claude-bridge)", none, "claude --output-format stream-json --verbose --input-format stream-json --model claude-haiku-5-5 --strict-mcp-config", "stream-json"},
		{"claude -p from a cron", none, `claude -p "summarize the logs"`, "-p"},
		{"claude --print", none, "claude --print hi", "-p"},
		{"bare claude -p at the end", none, "claude -p", "-p"},
		{"sdk env marker", env(map[string]string{"CLAUDE_CODE_ENTRYPOINT": "sdk-ts"}), "claude", "Agent SDK"},
		{"cli env marker is a real session", env(map[string]string{"CLAUDE_CODE_ENTRYPOINT": "cli"}), "claude", ""},
		{"pi child marker", env(map[string]string{"PI_CODING_AGENT": "true"}), "claude", "pi"},
		{"explicit override", env(map[string]string{"CLAUDE_PEERS_EPHEMERAL": "1"}), "claude", "CLAUDE_PEERS_EPHEMERAL"},
		{"-p after --", none, "claude --resume abc -- claude -p hi", ""},
		{"--print after --", none, "claude --resume abc -- --print hi", ""},
		{"stream-json after --", none, "claude --resume abc -- --output-format stream-json --input-format stream-json", ""},
		{"all headless flags after --", none, "claude --resume real-id -- claude -p --output-format stream-json --resume abc --fork-session", ""},
		{"-p before -- still headless", none, "claude -p -- hi", "-p"},
		{"stream-json before -- still headless", none, "claude --output-format stream-json -- hi", "stream-json"},
	}
	for _, c := range cases {
		got := headlessReason(c.getenv, c.args)
		if c.want == "" && got != "" {
			t.Errorf("%s: want a real session, got ephemeral: %q", c.name, got)
		}
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: want ephemeral because %q, got %q", c.name, c.want, got)
		}
	}
}

func TestResumeSessionID(t *testing.T) {
	const (
		lower = "12345678-9abc-def0-1234-56789abcdef0"
		upper = "12345678-9ABC-DEF0-1234-56789ABCDEF0"
		mixed = "a1B2c3D4-e5F6-4789-aBcD-0123456789eF"
		other = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	)
	cases := []struct {
		args string
		want string
	}{
		{"claude", ""},
		{"claude --resume " + lower + " --model opus", lower},
		{"claude -r " + upper, upper},
		{"claude --resume=" + mixed + " --chrome", mixed},
		{"claude -r=" + lower, lower},
		{"claude --session-id " + upper, upper},
		{"claude --session-id=" + mixed, mixed},
		// Non-UUID session names, search terms, and malformed values must be rejected.
		{"claude --resume foo --model opus", ""},
		{"claude -r my-session-name", ""},
		{"claude --resume=conv-1798646209-1404193-e027ab", ""},
		{"claude -r=abc-123", ""},
		{"claude --session-id uuid-1", ""},
		{"claude --session-id=uuid-1", ""},
		{"claude --resume 12345678-9abc-def0-1234-56789abcdefg", ""},  // non-hex 'g'
		{"claude --resume 12345678-9abc-def0-1234-56789abcdef", ""},   // too short
		{"claude --resume 12345678-9abc-def0-1234-56789abcdef00", ""}, // too long
		{"claude --resume 123456789abc-def0-1234-56789abcdef0", ""},   // missing hyphen
		{"claude --resume 12345678-9abc-def01234-56789abcdef0", ""},   // wrong hyphen placement
		{"claude --resume --model opus", ""},
		{"claude --resume " + lower + " --fork-session", ""},
		{"claude --resume " + lower + " -- --resume " + other, lower},
		{"claude -- --resume " + other, ""},
		{"claude --resume " + lower + " -- --fork-session", lower},
		{"claude --resume " + lower + " -- claude -p --output-format stream-json --resume " + other + " --fork-session", lower},
		{"claude -- --resume " + other + " --fork-session", ""},
	}
	for _, c := range cases {
		if got := resumeSessionID(c.args); got != c.want {
			t.Errorf("resumeSessionID(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestParentArgsNotTruncatedByColumns(t *testing.T) {
	const wantUUID = "12345678-9abc-def0-1234-56789abcdef0"
	cmd := exec.Command("/bin/sh", "-c", "sleep 30; true", "claude", "--dangerously-skip-permissions", "--allowedTools", "Bash", "--resume", wantUUID)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	t.Setenv("COLUMNS", "40")
	got := parentArgs(cmd.Process.Pid)
	if id := resumeSessionID(got); id != wantUUID {
		t.Fatalf("under COLUMNS=40: parentArgs=%q -> resumeSessionID=%q, want %q", got, id, wantUUID)
	}
}
