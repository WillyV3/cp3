package mcp

import (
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
	cases := []struct {
		args string
		want string
	}{
		{"claude", ""},
		{"claude --resume abc-123 --model opus", "abc-123"},
		{"claude -r abc-123", "abc-123"},
		{"claude --resume=abc-123 --chrome", "abc-123"},
		{"claude -r=abc-123", "abc-123"},
		{"claude --session-id uuid-1", "uuid-1"},
		{"claude --session-id=uuid-1", "uuid-1"},
		{"claude --resume --model opus", ""},
		{"claude --resume abc-123 --fork-session", ""},
		{"claude --resume abc-123 -- --resume fake", "abc-123"},
		{"claude -- --resume fake", ""},
		{"claude --resume abc-123 -- --fork-session", "abc-123"},
		{"claude --resume abc-123 -- claude -p --output-format stream-json --resume fake --fork-session", "abc-123"},
		{"claude -- --resume fake --fork-session", ""},
	}
	for _, c := range cases {
		if got := resumeSessionID(c.args); got != c.want {
			t.Errorf("resumeSessionID(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}
