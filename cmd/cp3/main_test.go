package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Directories the restore tests share. tmuxRoot is the ONLY place a tmux
// socket may live during tests; the owner's real tmux server must never be
// reachable from here.
var (
	testRoot   string
	tmuxRoot   string
	cp3Bin     string
	liveBin    string // a real process that ignores its argv and sleeps
	standinDir string // holds the stand-in `claude` script
)

const standinScript = `#!/bin/bash
id=fresh-0000-0000-0000-000000000000
prev=
for a in "$@"; do
  [ "$prev" = --resume ] && id=$a
  prev=$a
done
{ printf 'agent=%s\npwd=%s\n' "$CLAUDE_PEERS_AGENT" "$PWD"; for a in "$@"; do printf 'arg=%s\n' "$a"; done; } > "$FAKE_OUT/$id"
mkdir -p "$HOME/.claude/sessions"
printf '{"pid":%d,"kind":"interactive","cwd":"%s","sessionId":"%s"}\n' $$ "$PWD" "$id" > "$HOME/.claude/sessions/$$.json"
exec sleep 300
`

func TestMain(m *testing.M) {
	os.Exit(testMain(m))
}

func testMain(m *testing.M) int {
	root, err := os.MkdirTemp("", "cp3t")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(root)
	testRoot = root
	// Build first: the go build cache lives under the real HOME.
	cp3Bin = filepath.Join(root, "bin", "cp3")
	liveBin = filepath.Join(root, "live", "claude")
	for out, pkg := range map[string]string{cp3Bin: "github.com/WillyV3/cp3/cmd/cp3", liveBin: "./testdata/fakeclaude"} {
		if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", pkg, err, b)
			return 1
		}
	}
	standinDir = filepath.Join(root, "standin")
	tmuxRoot = filepath.Join(root, "tmux")
	for _, d := range []string{standinDir, tmuxRoot, filepath.Join(root, "home")} {
		os.MkdirAll(d, 0o700)
	}
	if err := os.WriteFile(filepath.Join(standinDir, "claude"), []byte(standinScript), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	os.Setenv("TMUX_TMPDIR", tmuxRoot)
	// tmux reads $XDG_CONFIG_HOME/tmux/tmux.conf: keep the owner's config out.
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("SHELL", "/bin/bash")
	os.Setenv("PATH", standinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	before := countEntr()
	code := m.Run()
	if after := countEntr(); after > before {
		fmt.Fprintf(os.Stderr, "tmux test servers leaked %d entr processes (a test server loaded a tmux config)\n", after-before)
		return 1
	}
	return code
}

func countEntr() int {
	out, _ := exec.Command("pgrep", "-x", "entr").Output()
	return bytes.Count(out, []byte{'\n'})
}
