#!/usr/bin/env bash
# End-to-end proof for engine swaps (`peer-roll.sh --to pi|claude` and `scripts/swap`).
# Uses the REAL `pi` binary with this worktree's adapters/pi/peer.ts and a local
# scripted model, a stand-in `claude` binary, a private HOME, private TMUX_TMPDIR,
# private tmux server (-L swap2e -f /dev/null), and private cp3 broker on 127.0.0.2.
# Never touches any live tmux server, live broker, ~/.claude, ~/.pi, or ~/.config.

set -euo pipefail

# Re-exec inside a clean environment (env -i with an explicit allowlist) so
# caller shell variables (CLAUDE_SESSION_ID, CLAUDE_PROJECT_DIR, CLAUDECODE,
# CP3_RELOADED, COLUMNS, PYTHON*, etc.) cannot leak into the scratch world.
if [ "${SWAP_E2E_CLEAN_ENV:-0}" != "1" ]; then
  _clean_env=(
    "SWAP_E2E_CLEAN_ENV=1"
    "PATH=${PATH:-/usr/local/bin:/usr/bin:/bin}"
    "HOME=${HOME:-}"
    "USER=${USER:-$(id -un)}"
    "LOGNAME=${LOGNAME:-$(id -un)}"
    "TERM=${TERM:-xterm-256color}"
    "LANG=${LANG:-C.UTF-8}"
  )
  for _k in LC_ALL TMPDIR GOCACHE GOMODCACHE GOPATH GOROOT XDG_CACHE_HOME; do
    if [ -n "${!_k:-}" ]; then
      _clean_env+=("${_k}=${!_k}")
    fi
  done
  exec env -i "${_clean_env[@]}" bash "$0" "$@"
fi
unset SWAP_E2E_CLEAN_ENV

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
PEER_ROLL="$REPO_ROOT/scripts/peer-roll.sh"
SWAP_BIN="$REPO_ROOT/scripts/swap"
PEER_EXT="$REPO_ROOT/adapters/pi/peer.ts"
STUB_MODEL="$SCRIPT_DIR/testdata/stub-model.py"
STUB_PROVIDER="$SCRIPT_DIR/testdata/stub-provider.ts"

for dep in go jq tmux ss ps awk git pi /usr/bin/python3 sha256sum; do
  if ! command -v "$dep" >/dev/null 2>&1; then
    echo "swap-e2e: missing required dependency: $dep" >&2
    exit 1
  fi
done

H=$(mktemp -d /tmp/swap-e2e.XXXXXX)
if [[ "$H" != /tmp/swap-e2e.* ]] || [ ! -d "$H" ]; then
  echo "swap-e2e: unsafe scratch directory '$H'" >&2
  exit 1
fi
mkdir -p "$H/bin" "$H/badbin" "$H/termbin" "$H/tmux" "$H/home/.claude/sessions" \
  "$H/home/.claude/projects/scratch" "$H/home/.local/share/cp3/by-claude-pid" \
  "$H/home/.local/share/cp3/by-pi-pid" "$H/home/.config/cp3" \
  "$H/agent/sessions" "$H/store" "$H/state" "$H/fifos" "$H/logs" "$H/work/seat1" "$H/work/keepalive"

REAL_TMUX=$(command -v tmux)
REAL_PI=$(command -v pi)

BROKER_PID=""
STUB_PID=""
INBOX_PID=""
BG_PIDS=()

stop_scratch_world() {
  local p
  for p in "${BG_PIDS[@]:-}"; do
    [ -n "$p" ] && kill -TERM "$p" 2>/dev/null || true
  done
  [ -n "${STUB_PID:-}" ] && kill -TERM "$STUB_PID" 2>/dev/null || true
  [ -n "${INBOX_PID:-}" ] && kill -TERM "$INBOX_PID" 2>/dev/null || true
  [ -n "${BROKER_PID:-}" ] && kill -TERM "$BROKER_PID" 2>/dev/null || true

  env -u TMUX -u TMUX_PANE TMUX_TMPDIR="$H/tmux" tmux -L swap2e -f /dev/null kill-server 2>/dev/null || true
  env -u TMUX -u TMUX_PANE TMUX_TMPDIR="$H/tmux" tmux kill-server 2>/dev/null || true

  local pids=""
  pids=$(pgrep -f "$H" 2>/dev/null || true)
  for p in $pids; do
    [ "$p" = "$$" ] || [ "$p" = "$PPID" ] && continue
    kill -TERM "$p" 2>/dev/null || true
  done
  sleep 0.3
  pids=$(pgrep -f "$H" 2>/dev/null || true)
  for p in $pids; do
    [ "$p" = "$$" ] || [ "$p" = "$PPID" ] && continue
    kill -KILL "$p" 2>/dev/null || true
  done
  [ -n "${BROKER_PID:-}" ] && wait "$BROKER_PID" 2>/dev/null || true
  [ -n "${STUB_PID:-}" ] && wait "$STUB_PID" 2>/dev/null || true
  [ -n "${INBOX_PID:-}" ] && wait "$INBOX_PID" 2>/dev/null || true
  BROKER_PID="" STUB_PID="" INBOX_PID="" BG_PIDS=()
}

cleanup() {
  local rc=$?
  stop_scratch_world
  if [[ "$H" == /tmp/swap-e2e.* ]]; then
    rm -rf "$H"
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

# Build cp3 and the stand-in claude binary from this worktree before switching HOME.
(cd "$REPO_ROOT" && go build -o "$H/bin/cp3" ./cmd/cp3)
cat > "$H/standin_claude.go" <<'GOEOF'
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func randUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func main() {
	scratchH := os.Getenv("SWAP_SCRATCH_H")
	home := os.Getenv("HOME")
	natsURL := os.Getenv("NATS_URL")
	if scratchH == "" || home != filepath.Join(scratchH, "home") || !strings.HasPrefix(natsURL, "nats://127.0.0.2:") {
		fmt.Fprintln(os.Stderr, "stand-in claude: refusing to run outside scratch env")
		os.Exit(99)
	}

	var convID, prompt string
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if i+1 < len(args) {
				prompt = args[i+1]
			}
			i = len(args)
		case a == "--resume" || a == "-r":
			if i+1 < len(args) {
				convID = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--resume="):
			convID = strings.TrimPrefix(a, "--resume=")
		case strings.HasPrefix(a, "-r="):
			convID = strings.TrimPrefix(a, "-r=")
		case a == "--allowedTools" || a == "--allowed-tools" || a == "--disallowedTools" || a == "--add-dir" || a == "--channels":
			// Simulate variadic flag: consumes non-flag values until next flag or `--`.
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case strings.HasPrefix(a, "-"):
		default:
			if prompt == "" {
				prompt = a
			}
		}
	}
	if convID == "" {
		convID = randUUID()
	}

	peer := os.Getenv("CLAUDE_PEERS_AGENT")
	if peer == "" {
		fmt.Fprintln(os.Stderr, "stand-in claude: CLAUDE_PEERS_AGENT unset")
		os.Exit(1)
	}

	mcpCmd := exec.Command(filepath.Join(scratchH, "bin", "cp3"), "mcp")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PI_CODING_AGENT=") || strings.HasPrefix(kv, "CLAUDE_CODE_ENTRYPOINT=") ||
			strings.HasPrefix(kv, "CLAUDE_PEERS_EPHEMERAL=") || strings.HasPrefix(kv, "CLAUDE_CODE_MESSAGING_TOKEN=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CLAUDE_CODE_MESSAGING_SOCKET="+filepath.Join(scratchH, "inbox.sock"))
	mcpCmd.Env = env
	mcpIn, _ := mcpCmd.StdinPipe()
	mcpOut, _ := os.OpenFile(filepath.Join(scratchH, "logs", fmt.Sprintf("mcp-%d.out", os.Getpid())), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	mcpErr, _ := os.OpenFile(filepath.Join(scratchH, "logs", fmt.Sprintf("mcp-%d.err", os.Getpid())), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	mcpCmd.Stdout = mcpOut
	mcpCmd.Stderr = mcpErr
	if err := mcpCmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start cp3 mcp:", err)
		os.Exit(1)
	}

	stateFile := filepath.Join(home, ".local", "share", "cp3", "by-claude-pid", fmt.Sprintf("%d", os.Getpid()))
	for range 100 {
		if _, err := os.Stat(stateFile); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	projDir := filepath.Join(home, ".claude", "projects", "scratch")
	os.MkdirAll(projDir, 0o700)
	transcript := filepath.Join(projDir, convID+".jsonl")
	if _, err := os.Stat(transcript); os.IsNotExist(err) {
		os.WriteFile(transcript, []byte(fmt.Sprintf(`{"type":"summary","sessionId":%q,"pid":%d}`+"\n", convID, os.Getpid())), 0o600)
	}

	var tmu sync.Mutex
	appendTurn := func(userText, asstText string) {
		tmu.Lock()
		defer tmu.Unlock()
		var parent any
		if b, err := os.ReadFile(transcript); err == nil {
			for _, ln := range strings.Split(string(b), "\n") {
				ln = strings.TrimSpace(ln)
				if ln == "" {
					continue
				}
				var obj map[string]any
				if json.Unmarshal([]byte(ln), &obj) == nil {
					if u, ok := obj["uuid"].(string); ok && u != "" {
						parent = u
					}
				}
			}
		}
		uid := "u-" + randHex(4)
		aid := "a-" + randHex(4)
		uRec, _ := json.Marshal(map[string]any{
			"type": "user", "uuid": uid, "parentUuid": parent,
			"message": map[string]any{"role": "user", "content": userText},
		})
		aRec, _ := json.Marshal(map[string]any{
			"type": "assistant", "uuid": aid, "parentUuid": uid,
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": asstText}}},
		})
		f, err := os.OpenFile(transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			f.Write(uRec)
			f.WriteString("\n")
			f.Write(aRec)
			f.WriteString("\n")
			f.Close()
		}
	}

	if prompt != "" {
		hoRec, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "prompt": prompt})
		if f, err := os.OpenFile(filepath.Join(scratchH, "logs", "claude-handovers.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			f.Write(hoRec)
			f.WriteString("\n")
			f.Close()
		}
		appendTurn(prompt, "ready")
	}

	tmuxField := ""
	if tp := os.Getenv("TMUX_PANE"); tp != "" {
		if out, err := exec.Command("tmux", "display-message", "-p", "-t", tp, "#{session_name}:#{window_id}.#{pane_id}").Output(); err == nil {
			tmuxField = strings.TrimSpace(string(out))
		}
	}

	sessDir := filepath.Join(home, ".claude", "sessions")
	os.MkdirAll(sessDir, 0o700)
	sessFile := filepath.Join(sessDir, fmt.Sprintf("%d.json", os.Getpid()))
	cwd, _ := os.Getwd()
	sessBytes, _ := json.Marshal(map[string]any{
		"pid": os.Getpid(), "sessionId": convID, "cwd": cwd, "kind": "interactive", "tmux": tmuxField,
	})
	tmpSess := sessFile + ".tmp"
	os.WriteFile(tmpSess, sessBytes, 0o600)
	os.Rename(tmpSess, sessFile)

	draw := func() {
		fmt.Printf("\033[2J\033[HClaude Code (stand-in) — peer=%s pid=%d conv=%s\n\n────────────────────────────────────────\n❯ \n────────────────────────────────────────\n",
			peer, os.Getpid(), convID)
	}
	draw()

	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			ln := strings.TrimSpace(sc.Text())
			if ln != "" {
				appendTurn(ln, "claude-ack")
				draw()
			}
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	mcpDone := make(chan error, 1)
	go func() { mcpDone <- mcpCmd.Wait() }()

	select {
	case <-sigCh:
		mcpIn.Close()
		mcpCmd.Process.Signal(syscall.SIGTERM)
		<-mcpDone
	case <-mcpDone:
	}
	os.Remove(sessFile)
}
GOEOF
(cd "$REPO_ROOT" && go build -o "$H/bin/claude" "$H/standin_claude.go")

pick_free_port() {
  local host=$1
  /usr/bin/python3 -I -c '
import socket, sys
s = socket.socket()
s.bind((sys.argv[1], 0))
print(s.getsockname()[1])
s.close()
' "$host"
}

NATS_PORT=$(pick_free_port 127.0.0.2)
STUB_PORT=$(pick_free_port 127.0.0.1)

# Unset all live session/broker/tmux env vars before switching to scratch world.
for v in $(env | grep -oE '^(CLAUDE_PEERS|CP3|NATS|TMUX|PI_CODING_AGENT|CLAUDE_CODE)[A-Z0-9_]*' | sort -u); do
  unset "$v"
done

export HOME="$H/home"
export XDG_CONFIG_HOME="$H/home/.config"
export XDG_DATA_HOME="$H/home/.local/share"
export PI_CODING_AGENT_DIR="$H/agent"
export TMUX_TMPDIR="$H/tmux"
export ROLL_TMUX="-L swap2e -f /dev/null"
export NATS_URL="nats://127.0.0.2:${NATS_PORT}"
export ROLL_CP3="$H/bin/cp3"
export CP3_BIN="$H/bin/cp3"
export STUB_PORT="$STUB_PORT"
export CLAUDE_CODE_MESSAGING_SOCKET="$H/inbox.sock"
export PATH="$H/bin:$PATH"

# Safety guard.
if [[ "$H" != /tmp/swap-e2e.* ]] || [ "$HOME" != "$H/home" ] || [[ ! "$NATS_URL" =~ ^nats://127\.0\.0\.2:[0-9]+$ ]]; then
  echo "SAFETY GUARD FAILED" >&2
  exit 99
fi

# Register cp3 in scratch ~/.claude.json.
cat > "$HOME/.claude.json" <<JSON
{
  "mcpServers": {
    "cp3": {
      "command": "$H/bin/cp3",
      "args": ["mcp"]
    }
  }
}
JSON

# Helper pi extension ONLY for test (f) live-child & unreadable-draft refusals.
cat > "$H/helper-ext.ts" <<'EXT'
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { spawn, type ChildProcess } from "node:child_process";

export default function (pi: ExtensionAPI) {
  let child: ChildProcess | undefined;
  let savedGetEditor: (() => string) | undefined;
  pi.registerCommand("spawn-helper", {
    description: "spawn idle test child process",
    handler: async () => {
      if (!child || child.killed) {
        child = spawn("sleep", ["60"], { stdio: "ignore" });
      }
    },
  });
  pi.registerCommand("kill-helper", {
    description: "kill idle test child process",
    handler: async () => {
      child?.kill("SIGTERM");
      child = undefined;
    },
  });
  pi.registerCommand("break-editor", {
    description: "make getEditorText throw for test",
    handler: async (_args, ctx) => {
      if (!savedGetEditor) {
        savedGetEditor = ctx.ui.getEditorText.bind(ctx.ui);
        ctx.ui.getEditorText = () => {
          throw new Error("editor unavailable");
        };
      }
    },
  });
  pi.registerCommand("fix-editor", {
    description: "restore getEditorText",
    handler: async (_args, ctx) => {
      if (savedGetEditor) {
        ctx.ui.getEditorText = savedGetEditor;
        savedGetEditor = undefined;
      }
    },
  });
  const stop = () => { child?.kill("SIGTERM"); child = undefined; };
  pi.on("session_shutdown", async () => stop());
  process.on("exit", stop);
}
EXT

export CP3_PI_ARGS="--no-extensions -e $PEER_EXT -e $STUB_PROVIDER -e $H/helper-ext.ts --model stub/scripted --no-skills --no-prompt-templates --no-themes"

# Minimal self-contained claude-to-pi converter for the scratch environment.
cat > "$H/bin/claude-to-pi" <<'CONV'
#!/usr/bin/python3 -I
import json, os, sys, time, uuid

c_path, cwd = sys.argv[1], sys.argv[2]
agent_dir = os.environ["PI_CODING_AGENT_DIR"]
sess_dir = os.path.join(agent_dir, "sessions")
os.makedirs(sess_dir, exist_ok=True)
sid = str(uuid.uuid4())
out_path = os.path.join(sess_dir, f"conv_{int(time.time() * 1000)}_{sid[:8]}.jsonl")

entries = []
with open(c_path, encoding="utf-8") as f:
    for line in f:
        if line.strip():
            entries.append(json.loads(line))

now_iso = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
now_ms = int(time.time() * 1000)
rows = [{"type": "session", "version": 3, "id": sid, "timestamp": now_iso, "cwd": cwd}]
parent = None
seq = 0
for e in entries:
    if e.get("type") not in ("user", "assistant"):
        continue
    msg = e.get("message") or {}
    role = msg.get("role")
    if role not in ("user", "assistant"):
        continue
    content = msg.get("content")
    if isinstance(content, str):
        blocks = [{"type": "text", "text": content}]
    else:
        blocks = content or []
    seq += 1
    eid = f"c{seq:07x}"
    m = {"role": role, "content": blocks, "timestamp": now_ms + seq}
    if role == "assistant":
        m.update(api="openai-completions", provider="stub", model="scripted", stopReason="stop",
                 usage={"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 0,
                        "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0}})
    rows.append({"type": "message", "id": eid, "parentId": parent, "timestamp": now_iso, "message": m})
    parent = eid

with open(out_path, "w", encoding="utf-8") as f:
    for r in rows:
        f.write(json.dumps(r, ensure_ascii=False) + "\n")
print(out_path)
CONV
chmod +x "$H/bin/claude-to-pi"

export SWAP_SCRATCH_H="$H"

# Failing stand-in claude & pi for failed-launch / down-save tests.
cat > "$H/badbin/claude" <<'BAD'
#!/bin/bash
echo "simulated claude startup failure" >&2
exit 1
BAD
chmod +x "$H/badbin/claude"

cat > "$H/bin/pi" <<PIWRAP
#!/usr/bin/env bash
if [ -f "$H/state/fail-pi" ]; then
  echo "simulated pi startup failure" >&2
  exit 1
fi
exec "$REAL_PI" "\$@"
PIWRAP
chmod +x "$H/bin/pi"

# Scratch Unix socket listener for Claude's inbox socket (logs delivered mail).
# Inbox.Post writes a JSON line and closes without reading, so survive EOF/broken pipes.
/usr/bin/python3 -I -c '
import os, socket, sys
sock_path, log_path = sys.argv[1], sys.argv[2]
if os.path.exists(sock_path): os.unlink(sock_path)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sock_path)
s.listen(16)
while True:
    conn, _ = s.accept()
    try:
        chunks = []
        while True:
            chunk = conn.recv(65536)
            if not chunk:
                break
            chunks.append(chunk)
        data = b"".join(chunks)
        with open(log_path, "ab") as f:
            f.write(data + b"\n---MSG---\n")
    except OSError:
        pass
    finally:
        try:
            conn.close()
        except OSError:
            pass
' "$H/inbox.sock" "$H/logs/claude-inbox.log" &
INBOX_PID=$!

# Start scripted local model and private broker.
/usr/bin/python3 -I "$STUB_MODEL" "$STUB_PORT" >"$H/logs/stub.log" 2>&1 &
STUB_PID=$!

"$H/bin/cp3" serve -host 127.0.0.2 -port "$NATS_PORT" -data "$H/store" >"$H/logs/broker.log" 2>&1 &
BROKER_PID=$!

broker_ready=0
for _ in $(seq 1 50); do
  if "$H/bin/cp3" peers >/dev/null 2>&1; then
    broker_ready=1
    break
  fi
  sleep 0.2
done
[ "$broker_ready" -eq 1 ] || { echo "swap-e2e: broker did not start" >&2; cat "$H/logs/broker.log" >&2; exit 1; }

tmx() {
  env -u TMUX -u TMUX_PANE tmux -L swap2e -f /dev/null "$@"
}

PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); printf 'ok: %s\n' "$1"; }
fail() { FAIL=$((FAIL + 1)); printf 'FAIL: %s\n' "$1" >&2; }

dump_failure_diag() {
  local label=$1
  {
    printf '=== failure diag (%s) ===\n' "$label"
    printf -- '--- pane %s screen ---\n' "${P0:-?}"
    tmx capture-pane -t "$P0" -p 2>/dev/null || true
    printf -- '--- cp3 peers --json ---\n'
    "$H/bin/cp3" peers --json 2>/dev/null || true
    printf -- '--- cp3 mcp logs ---\n'
    local f
    shopt -s nullglob
    for f in "$H/logs"/mcp-*.err "$H/logs"/mcp-*.out; do
      if [ -s "$f" ]; then
        printf '[%s]\n' "$(basename "$f")"
        tail -n 40 "$f" 2>/dev/null || true
      fi
    done
    shopt -u nullglob
    printf '=== end failure diag (%s) ===\n' "$label"
  } >&2
}

# Prepare a dirty git workdir (proves dirty git tree does NOT refuse --to).
WORK="$H/work/seat1"
git -C "$WORK" init -q
git -C "$WORK" config user.email "test@example.com"
git -C "$WORK" config user.name "Test"
printf 'base\n' > "$WORK/f.txt"
git -C "$WORK" add f.txt
git -C "$WORK" commit -q -m init
printf 'dirty\n' >> "$WORK/f.txt"

# Start scratch tmux server and expose symlink so `cp3 save` (bare tmux with TMUX_TMPDIR)
# sees the exact same private scratch server.
tmx new-session -d -x 100 -y 30 -s work -c "$WORK" 'bash --norc --noprofile'
tmx set-environment -g STUB_PORT "$STUB_PORT"
SOCK_DIR="$H/tmux/tmux-$(id -u)"
ln -sf swap2e "$SOCK_DIR/default"
P0=$(tmx display-message -p -t work:0.0 '#{pane_id}')

for _ in $(seq 1 50); do
  tmx capture-pane -t "$P0" -p 2>/dev/null | grep -q '\$' && break
  sleep 0.1
done

wait_claude_up() {
  local peer=$1 exclude=${2:-} pane=${3:-$P0}
  local f pid conv claimed up
  for _ in $(seq 1 80); do
    shopt -s nullglob
    for f in "$HOME/.claude/sessions"/*.json; do
      pid=$(jq -r '.pid // empty' "$f" 2>/dev/null || true)
      conv=$(jq -r '.sessionId // empty' "$f" 2>/dev/null || true)
      [[ "$pid" =~ ^[0-9]+$ ]] || continue
      [ -n "$exclude" ] && [ "$pid" = "$exclude" ] && continue
      kill -0 "$pid" 2>/dev/null || continue
      [ -f "$HOME/.local/share/cp3/by-claude-pid/$pid" ] || continue
      claimed=$(jq -r '.claimed // empty' "$HOME/.local/share/cp3/by-claude-pid/$pid" 2>/dev/null || true)
      [ "$claimed" = "$peer" ] || continue
      up=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r --arg n "$peer" 'map(select(.name == $n and .up == true and .runtime == "claude")) | length' 2>/dev/null || echo 0)
      if [ "$up" = "1" ]; then
        shopt -u nullglob
        for _ in $(seq 1 20); do
          tmx capture-pane -t "$pane" -p 2>/dev/null | grep -q '❯' && break
          sleep 0.1
        done
        printf '%s %s\n' "$pid" "$conv"
        return 0
      fi
    done
    shopt -u nullglob
    sleep 0.2
  done
  return 1
}

wait_pi_up() {
  local peer=$1 exclude=${2:-}
  local f base pid claimed sess up
  for _ in $(seq 1 100); do
    shopt -s nullglob
    for f in "$HOME/.local/share/cp3/by-pi-pid"/*; do
      [ -f "$f" ] || continue
      base=$(basename "$f")
      [[ "$base" =~ ^[0-9]+$ ]] || continue
      pid=$(jq -r '.pid // empty' "$f" 2>/dev/null || true)
      claimed=$(jq -r '.claimed // empty' "$f" 2>/dev/null || true)
      sess=$(jq -r '.session_file // empty' "$f" 2>/dev/null || true)
      [[ "$pid" =~ ^[0-9]+$ ]] || continue
      [ -n "$exclude" ] && [ "$pid" = "$exclude" ] && continue
      kill -0 "$pid" 2>/dev/null || continue
      [ "$claimed" = "$peer" ] || continue
      up=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r --arg n "$peer" 'map(select(.name == $n and .up == true and .runtime == "pi")) | length' 2>/dev/null || echo 0)
      if [ "$up" = "1" ]; then
        shopt -u nullglob
        printf '%s %s\n' "$pid" "$sess"
        return 0
      fi
    done
    shopt -u nullglob
    sleep 0.2
  done
  return 1
}

wait_pi_idle() {
  local pid=$1
  local st="$HOME/.local/share/cp3/by-pi-pid/$pid"
  for _ in $(seq 1 100); do
    if [ -f "$st" ]; then
      local busy
      busy=$(jq -r '.busy // false' "$st" 2>/dev/null || echo true)
      if [ "$busy" = "false" ] && tmx capture-pane -t "$P0" -p -e 2>/dev/null | \
         bash -c 'PEER_ROLL_LIB=1 source "$1"; check_pi_prompt_box_empty >/dev/null' _ "$PEER_ROLL"; then
        return 0
      fi
    fi
    sleep 0.2
  done
  return 1
}

# Start background roster auditor: records any time a suffixed/extra seat1-* name appears.
ROSTER_BAD="$H/logs/roster-bad.log"
: > "$ROSTER_BAD"
(
  while true; do
    bad=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.up == true and .name != "seat1") | .name) | .[]' 2>/dev/null || true)
    if [ -n "$bad" ]; then
      printf '%s\n' "$bad" >> "$ROSTER_BAD"
    fi
    sleep 0.1
  done
) &
AUDITOR_PID=$!
BG_PIDS+=("$AUDITOR_PID")

# ============================================================================
# Launch Claude stint 1 with a variadic flag (`--allowedTools Bash`)
# ============================================================================
printf -v start_cmd 'cd %q && %q run --as seat1 --allowedTools Bash' "$WORK" "$H/bin/cp3"
tmx send-keys -t "$P0" -l -- "$start_cmd"
tmx send-keys -t "$P0" Enter
read -r C1_PID CONV_ID < <(wait_claude_up seat1)
CLAUDE_TRANSCRIPT="$HOME/.claude/projects/scratch/${CONV_ID}.jsonl"

# Type sentence in Claude stint 1.
SENT_C1="STINT_C1_ALPHA_UNIQUE"
tmx send-keys -t "$P0" -l -- "$SENT_C1"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 50); do
  grep -q "$SENT_C1" "$CLAUDE_TRANSCRIPT" 2>/dev/null && break
  sleep 0.1
done

# Dry-run check (claude -> pi): changes nothing.
dry1_rc=0
bash "$PEER_ROLL" --dry-run --to pi seat1 >"$H/logs/dry1.log" 2>&1 || dry1_rc=$?
if [ "$dry1_rc" -eq 0 ] && kill -0 "$C1_PID" 2>/dev/null && [ ! -f "$HOME/.local/share/cp3/saved-peers.json" ]; then
  ok "dry-run (claude->pi): exited 0 and changed nothing"
else
  fail "dry-run (claude->pi): rc=$dry1_rc alive=$(kill -0 "$C1_PID" 2>/dev/null && echo 1 || echo 0)"
fi

# ============================================================================
# Swap 1: claude -> pi (also tests b: gap mail and c: rival blocked in gap)
# ============================================================================
GAP_MAIL="MAIL_IN_GAP_ONCE_42"
RIVAL_OUT="$H/logs/rival.log"
GAP_DONE="$H/state/gap-done"

(
  # Wait until old Claude dies and placeholder holds seat1 (runtime == "").
  for _ in $(seq 1 150); do
    if ! kill -0 "$C1_PID" 2>/dev/null; then
      ph=$( "$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1" and .up == true and ((.runtime // "") == ""))) | length' 2>/dev/null || echo 0 )
      if [ "$ph" = "1" ]; then
        # (b) Send mail while neither engine is up (placeholder holds name, no subscriber).
        "$H/bin/cp3" send --from tester --to seat1 "$GAP_MAIL" >"$H/logs/gap-send.log" 2>&1 || true
        # (c) Rival tries to claim seat1 in the gap — must fail with ErrNameTaken!
        r_rc=0
        "$H/bin/cp3" register --agent seat1 --session rival-intruder --cwd "$WORK" >"$RIVAL_OUT" 2>&1 || r_rc=$?
        printf '%s\n' "$r_rc" > "$H/state/rival-rc"
        touch "$GAP_DONE"
        break
      fi
    fi
    sleep 0.05
  done
) &
GAP_WATCHER=$!
BG_PIDS+=("$GAP_WATCHER")

swap1_rc=0
bash "$PEER_ROLL" --to pi seat1 >"$H/logs/swap1.log" 2>&1 || swap1_rc=$?
wait "$GAP_WATCHER" 2>/dev/null || true

if [ "$swap1_rc" -ne 0 ]; then
  cat "$H/logs/swap1.log" >&2
  dump_failure_diag "swap1 claude->pi"
fi

read -r P1_PID PI_SESS < <(wait_pi_up seat1 || echo " ")

# Wait for gap mail to arrive and pi to finish handling it.
mail_hits=0
if [ -n "${PI_SESS:-}" ] && [ -f "$PI_SESS" ]; then
  for _ in $(seq 1 80); do
    mail_hits=$(grep -c "$GAP_MAIL" "$PI_SESS" 2>/dev/null || true)
    if [ "$mail_hits" -ge 1 ]; then
      break
    fi
    sleep 0.2
  done
  sleep 0.6
  wait_pi_idle "$P1_PID" || true
  mail_hits=$(grep -c "$GAP_MAIL" "$PI_SESS" 2>/dev/null || true)
fi

if [ -f "$GAP_DONE" ] && [ "$mail_hits" = "1" ]; then
  ok "b. mail sent while neither engine is up arrived at pi exactly once"
else
  fail "b. gap mail check failed (gap_done=$([ -f "$GAP_DONE" ] && echo 1 || echo 0) hits=$mail_hits)"
fi

rival_rc=$(cat "$H/state/rival-rc" 2>/dev/null || echo "")
if [ -f "$GAP_DONE" ] && [ -n "$rival_rc" ] && [ "$rival_rc" -ne 0 ] && grep -qi 'held by session' "$RIVAL_OUT"; then
  ok "c. rival trying to claim name in the gap was rejected (rc=$rival_rc)"
else
  fail "c. rival was not rejected in gap (gap_done=$([ -f "$GAP_DONE" ] && echo 1 || echo 0) rc=$rival_rc out=$(cat "$RIVAL_OUT" 2>/dev/null || true))"
fi

# Record Claude transcript hash BEFORE pi stint (for test e).
CLAUDE_HASH_BEFORE=$(sha256sum "$CLAUDE_TRANSCRIPT" | awk '{print $1}')

# ============================================================================
# Test (i): process started from pi seat's shell does not see CP3_SESSION
# ============================================================================
ENV_DUMP="$H/state/pi-shell-env.txt"
tmx send-keys -t "$P0" -l -- "bash: env > $ENV_DUMP"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 80); do
  [ -s "$ENV_DUMP" ] && break
  sleep 0.2
done
wait_pi_idle "$P1_PID" || true
if [ -s "$ENV_DUMP" ] && ! grep -q '^CP3_SESSION=' "$ENV_DUMP"; then
  ok "i. process started from pi seat shell does not see CP3_SESSION"
else
  fail "i. CP3_SESSION leaked or shell env dump missing (exists=$([ -s "$ENV_DUMP" ] && echo 1 || echo 0))"
fi

# ============================================================================
# Stint 2 (pi): type a sentence containing headless Claude flags and verify recorded
# ============================================================================
SENT_P1="STINT_P1_BRAVO_UNIQUE claude -p --output-format stream-json --resume 00000000-0000-4000-8000-000000000abc"
tmx send-keys -t "$P0" -l -- "$SENT_P1"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 80); do
  grep -q "$SENT_P1" "$PI_SESS" 2>/dev/null && break
  sleep 0.2
done
wait_pi_idle "$P1_PID" || true

# Run `cp3 save` DURING the pi stint (part 1 of test h).
SAVE_DURING_RC=0
"$H/bin/cp3" save >"$H/logs/save-during.log" 2>&1 || SAVE_DURING_RC=$?
SAVE_DURING_SEAT=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')

# ============================================================================
# Test (f): refusals while in pi — busy, unsent draft, copy-mode, live child, wrong engine
# ============================================================================
f_ok=1
f_notes=""

# f1: wrong engine (--to pi while already pi)
rc=0; out=$(bash "$PEER_ROLL" --to pi seat1 2>&1) || rc=$?
if [ "$rc" -eq 0 ] || ! grep -qi 'already running' <<< "$out" || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" wrong-engine(rc=$rc)"
fi

# f2: copy-mode
tmx copy-mode -t "$P0"
rc=0; out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || rc=$?
tmx send-keys -t "$P0" -X cancel 2>/dev/null || true
if [ "$rc" -eq 0 ] || ! grep -qi 'copy-mode' <<< "$out" || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" copy-mode(rc=$rc)"
fi

# f3: unsent text in pi's prompt box
tmx send-keys -t "$P0" -l -- "unsent pi draft text"
sleep 0.4
rc=0; out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || rc=$?
tmx send-keys -t "$P0" C-u
sleep 0.4
if [ "$rc" -eq 0 ] || ! grep -qi 'unsent text' <<< "$out" || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" draft(rc=$rc)"
fi

# f4: busy pi
tmx send-keys -t "$P0" -l -- "slow: 3"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 40); do
  b=$(jq -r '.busy // false' "$HOME/.local/share/cp3/by-pi-pid/$P1_PID" 2>/dev/null || echo false)
  [ "$b" = "true" ] && break
  sleep 0.1
done
rc=0; out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || rc=$?
wait_pi_idle "$P1_PID" || true
if [ "$rc" -eq 0 ] || ! grep -qi 'busy' <<< "$out" || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" busy(rc=$rc)"
fi

# f5: live non-MCP child process under idle pi
tmx send-keys -t "$P0" -l -- "/spawn-helper"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 40); do
  if ps -eww -o ppid=,args= | awk -v p="$P1_PID" '$1 == p && $0 ~ /sleep 60/ { found=1 } END { exit !found }'; then
    break
  fi
  sleep 0.1
done
sleep 0.2
rc=0; out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || rc=$?
tmx send-keys -t "$P0" -l -- "/kill-helper"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 40); do
  if ! ps -eww -o ppid=,args= | awk -v p="$P1_PID" '$1 == p && $0 ~ /sleep 60/ { found=1 } END { exit !found }'; then
    break
  fi
  sleep 0.1
done
if [ "$rc" -eq 0 ] || ! grep -qi 'helper process' <<< "$out" || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" child(rc=$rc out=$out)"
fi

# f6: unreadable editor draft in peer.ts -> draft: null -> refused
tmx send-keys -t "$P0" -l -- "/break-editor"
tmx send-keys -t "$P0" Enter
sleep 0.3
tmx send-keys -t "$P0" Space
sleep 0.1
tmx send-keys -t "$P0" BSpace
draft_null_ok=0
for _ in $(seq 1 40); do
  if jq -e '.draft == null and .has_ui == true' "$HOME/.local/share/cp3/by-pi-pid/$P1_PID" >/dev/null 2>&1; then
    draft_null_ok=1
    break
  fi
  sleep 0.1
done
rc=0; out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || rc=$?
tmx send-keys -t "$P0" -l -- "/fix-editor"
tmx send-keys -t "$P0" Enter
sleep 0.3
tmx send-keys -t "$P0" Space
sleep 0.1
tmx send-keys -t "$P0" BSpace
for _ in $(seq 1 40); do
  if jq -e '.draft == false and .has_ui == true' "$HOME/.local/share/cp3/by-pi-pid/$P1_PID" >/dev/null 2>&1; then
    break
  fi
  sleep 0.1
done
if [ "$draft_null_ok" -ne 1 ] || [ "$rc" -eq 0 ] || ! kill -0 "$P1_PID" 2>/dev/null; then
  f_ok=0; f_notes+=" draft-null(null=$draft_null_ok rc=$rc out=$out)"
fi

if [ "$f_ok" -eq 1 ] && kill -0 "$P1_PID" 2>/dev/null; then
  ok "f. refusals (wrong engine, copy-mode, unsent draft, busy pi, live child, draft=null): all refused and pi pid $P1_PID kept running"
else
  fail "f. refusals failed:$f_notes"
fi

# ============================================================================
# Test (e): Claude's transcript file is byte-identical before and after pi stint
# ============================================================================
CLAUDE_HASH_AFTER=$(sha256sum "$CLAUDE_TRANSCRIPT" | awk '{print $1}')
if [ "$CLAUDE_HASH_BEFORE" = "$CLAUDE_HASH_AFTER" ]; then
  ok "e. Claude transcript byte-identical across pi stint ($CLAUDE_HASH_BEFORE)"
else
  fail "e. Claude transcript modified during pi stint ($CLAUDE_HASH_BEFORE != $CLAUDE_HASH_AFTER)"
fi

# Dry-run check (pi -> claude): changes nothing.
dry2_rc=0
bash "$SWAP_BIN" seat1 claude --dry-run >"$H/logs/dry2.log" 2>&1 || dry2_rc=$?
if [ "$dry2_rc" -eq 0 ] && kill -0 "$P1_PID" 2>/dev/null; then
  ok "dry-run (pi->claude via swap): exited 0 and changed nothing"
else
  fail "dry-run (pi->claude via swap): rc=$dry2_rc"
fi

# ============================================================================
# Swap 2: pi -> claude (via `scripts/swap`) — also proves handover with
# `claude -p --output-format stream-json --resume <uuid>` keeps seat1's name
# ============================================================================
swap2_rc=0
bash "$SWAP_BIN" seat1 claude >"$H/logs/swap2.log" 2>&1 || swap2_rc=$?
if [ "$swap2_rc" -ne 0 ]; then
  cat "$H/logs/swap2.log" >&2
  dump_failure_diag "swap2 pi->claude"
fi
read -r C2_PID C2_CONV < <(wait_claude_up seat1 "$C1_PID" || echo " ")
if [ "$swap2_rc" -eq 0 ] && [ -n "$C2_PID" ] && [ "$C2_CONV" = "$CONV_ID" ] && \
   grep -q 'claude -p --output-format stream-json --resume 00000000-0000-4000-8000-000000000abc' "$H/logs/claude-handovers.jsonl" 2>/dev/null; then
  ok "handover with headless/resume flags after -- kept seat1 name (conv=$C2_CONV)"
else
  fail "handover with headless/resume flags failed (rc=$swap2_rc pid=$C2_PID conv=$C2_CONV)"
fi

# Type sentence in Claude stint 2.
SENT_C2="STINT_C2_CHARLIE_UNIQUE"
tmx send-keys -t "$P0" -l -- "$SENT_C2"
tmx send-keys -t "$P0" Enter
for _ in $(seq 1 50); do
  grep -q "$SENT_C2" "$CLAUDE_TRANSCRIPT" 2>/dev/null && break
  sleep 0.1
done

# ============================================================================
# Swap 3: claude -> pi (via `scripts/swap`, same pi_session, handover 2)
# ============================================================================
swap3_rc=0
bash "$SWAP_BIN" seat1 pi >"$H/logs/swap3.log" 2>&1 || swap3_rc=$?
if [ "$swap3_rc" -ne 0 ]; then
  cat "$H/logs/swap3.log" >&2
  dump_failure_diag "swap3 claude->pi"
fi
read -r P2_PID PI_SESS2 < <(wait_pi_up seat1 "$P1_PID" || echo " ")
wait_pi_idle "$P2_PID" || true

# Stop the seat1-only roster auditor before multi-peer tests.
kill -TERM "$AUDITOR_PID" 2>/dev/null || true
wait "$AUDITOR_PID" 2>/dev/null || true

# Check (a): claude -> pi -> claude -> pi in one pane, same name, zero extra names.
bad_roster=$(cat "$ROSTER_BAD" 2>/dev/null || true)
if [ "$swap1_rc" -eq 0 ] && [ "$swap2_rc" -eq 0 ] && [ "$swap3_rc" -eq 0 ] && \
   [ "$C2_CONV" = "$CONV_ID" ] && [ "$PI_SESS2" = "$PI_SESS" ] && \
   [ "$P2_PID" != "$P1_PID" ] && [ "$C2_PID" != "$C1_PID" ] && [ -z "$bad_roster" ]; then
  ok "a. claude->pi->claude->pi in pane $P0, same name seat1, zero extra roster names"
else
  fail "a. round-trip mismatch (rc=$swap1_rc/$swap2_rc/$swap3_rc conv=$CONV_ID/$C2_CONV pi=$PI_SESS/$PI_SESS2 bad_roster='$bad_roster')"
fi

# Check (d): each stint's sentence appears exactly once, second handover does not repeat first.
d_check=$(/usr/bin/python3 -I -c '
import json, sys
c_path, p_path, ho_log, s_c1, s_p1, s_c2 = sys.argv[1:7]

def count_user_text(path, needle, is_pi=False):
    n = 0
    with open(path, encoding="utf-8") as f:
        for ln in f:
            if not ln.strip(): continue
            o = json.loads(ln)
            if is_pi and o.get("type") != "message": continue
            m = o.get("message") or {}
            if m.get("role") != "user": continue
            c = m.get("content")
            txt = c if isinstance(c, str) else "\n".join(b.get("text", "") for b in (c or []) if b.get("type") == "text")
            n += txt.count(needle)
    return n

c_c1 = count_user_text(c_path, s_c1, False)
c_p1 = count_user_text(c_path, s_p1, False)
c_c2 = count_user_text(c_path, s_c2, False)

p_c1 = count_user_text(p_path, s_c1, True)
p_p1 = count_user_text(p_path, s_p1, True)
p_c2 = count_user_text(p_path, s_c2, True)

# Handover 2 is the last user entry in pi starting with <engine-handover
ho2_text = ""
with open(p_path, encoding="utf-8") as f:
    for ln in f:
        if not ln.strip(): continue
        o = json.loads(ln)
        if o.get("type") != "message": continue
        m = o.get("message") or {}
        if m.get("role") != "user": continue
        c = m.get("content")
        txt = c if isinstance(c, str) else "\n".join(b.get("text", "") for b in (c or []) if b.get("type") == "text")
        if txt.startswith("<engine-handover"):
            ho2_text = txt

# Claude handover 1 log proves variadic flag did not swallow handover prompt.
ho1_count = 0
with open(ho_log, encoding="utf-8") as f:
    for ln in f:
        if s_p1 in ln:
            ho1_count += 1

ok = (
    c_c1 == 1 and c_p1 == 1 and c_c2 == 1 and
    p_c1 == 1 and p_p1 == 1 and p_c2 == 1 and
    s_c2 in ho2_text and s_p1 not in ho2_text and s_c1 not in ho2_text and
    ho1_count == 1
)
print(json.dumps({"ok": ok, "c": [c_c1, c_p1, c_c2], "p": [p_c1, p_p1, p_c2], "ho1": ho1_count,
                  "ho2_has_c2": s_c2 in ho2_text, "ho2_repeats_p1": s_p1 in ho2_text, "ho2_repeats_c1": s_c1 in ho2_text}))
' "$CLAUDE_TRANSCRIPT" "$PI_SESS" "$H/logs/claude-handovers.jsonl" "$SENT_C1" "$SENT_P1" "$SENT_C2")

if [ "$(jq -r '.ok' <<< "$d_check")" = "true" ]; then
  ok "d. each sentence appears once per engine/handover; handover 2 does not repeat handover 1 ($d_check)"
else
  fail "d. handover content mismatch: $d_check"
fi

# ============================================================================
# Test (k): source transcript mutated between handover build and stop -> refuses
# ============================================================================
cat > "$H/bin/cp3-mutate-between" <<'WRAP'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = "peers" ] && [ "${2:-}" = "--json" ]; then
  cnt_file="$MUTATE_COUNT_FILE"
  n=$(cat "$cnt_file" 2>/dev/null || echo 0)
  n=$((n + 1))
  printf '%s\n' "$n" > "$cnt_file"
  if [ "$n" -eq 2 ]; then
    /usr/bin/python3 -I -c '
import json, sys, time
p = sys.argv[1]
parent = None
with open(p, encoding="utf-8") as f:
    for ln in f:
        if not ln.strip(): continue
        o = json.loads(ln)
        if o.get("type") != "session" and "id" in o:
            parent = o["id"]
now = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())
rec = {
    "type": "message",
    "id": "raceturn01",
    "parentId": parent,
    "timestamp": now,
    "message": {"role": "user", "content": [{"type": "text", "text": "LATE_TURN_BETWEEN_BUILD_AND_STOP"}]},
}
with open(p, "a", encoding="utf-8") as f:
    f.write(json.dumps(rec) + "\n")
' "$MUTATE_TARGET_TRANSCRIPT"
  fi
fi
exec "$REAL_CP3_BIN" "$@"
WRAP
chmod +x "$H/bin/cp3-mutate-between"

rm -f "$H/state/mutate-count"
race_rc=0
race_out=$(MUTATE_COUNT_FILE="$H/state/mutate-count" MUTATE_TARGET_TRANSCRIPT="$PI_SESS" REAL_CP3_BIN="$H/bin/cp3" \
  ROLL_CP3="$H/bin/cp3-mutate-between" bash "$PEER_ROLL" --to claude seat1 2>&1) || race_rc=$?
if [ "$race_rc" -ne 0 ] && kill -0 "$P2_PID" 2>/dev/null && grep -qi 'changed after building handover' <<< "$race_out"; then
  ok "k. transcript turn appended between handover build and stop was refused (pi pid $P2_PID still alive)"
else
  fail "k. transcript race was not refused (rc=$race_rc alive=$(kill -0 "$P2_PID" 2>/dev/null && echo 1 || echo 0) out=$race_out)"
fi

# ============================================================================
# Test (l): SIGTERM sent between stop and launch -> cleans up, prints recovery, exits 143
# ============================================================================
cat > "$H/termbin/tmux" <<'TWRAP'
#!/usr/bin/env bash
if [[ "$*" == *'#{pane_dead}:#{pane_current_command}'* ]] && ! kill -0 "$TERM_WATCH_OLD_PID" 2>/dev/null; then
  touch "$TERM_WINDOW_FILE"
  for _ in $(seq 1 100); do
    [ -f "$TERM_SENT_FILE" ] && break
    sleep 0.05
  done
fi
exec "$REAL_TMUX_BIN" "$@"
TWRAP
chmod +x "$H/termbin/tmux"

rm -f "$H/state/term-window" "$H/state/term-sent"
TERM_WATCH_OLD_PID="$P2_PID" TERM_WINDOW_FILE="$H/state/term-window" TERM_SENT_FILE="$H/state/term-sent" \
  REAL_TMUX_BIN="$REAL_TMUX" PATH="$H/termbin:$PATH" \
  bash "$PEER_ROLL" --to claude seat1 >"$H/logs/term-swap.log" 2>&1 &
TERM_ROLL_PID=$!

term_window_seen=0
for _ in $(seq 1 200); do
  if [ -f "$H/state/term-window" ]; then
    term_window_seen=1
    break
  fi
  kill -0 "$TERM_ROLL_PID" 2>/dev/null || break
  sleep 0.1
done
if [ "$term_window_seen" -eq 1 ]; then
  kill -TERM "$TERM_ROLL_PID" 2>/dev/null || true
  touch "$H/state/term-sent"
fi
term_rc=0
wait "$TERM_ROLL_PID" 2>/dev/null || term_rc=$?
term_out=$(cat "$H/logs/term-swap.log" 2>/dev/null || true)
term_ph_left=$(pgrep -f "$H/bin/cp3 register --agent seat1" 2>/dev/null || true)
term_up=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1" and .up == true)) | length' 2>/dev/null || echo 1)
term_recovery=$(printf '%s\n' "$term_out" | grep -oE 'recover manually with: .*' | tail -n 1 | sed 's/^recover manually with: //' || true)

P2B_PID=""
term_recovered=0
if [ -n "$term_recovery" ]; then
  tmx send-keys -t "$P0" -l -- "$term_recovery"
  tmx send-keys -t "$P0" Enter
  if read -r P2B_PID P2B_SESS < <(wait_pi_up seat1 "$P2_PID" || true); then
    if [ -n "$P2B_PID" ] && [ "$P2B_SESS" = "$PI_SESS" ]; then
      term_recovered=1
    fi
  fi
fi

if [ "$term_window_seen" -eq 1 ] && [ "$term_rc" -eq 143 ] && [ -z "$term_ph_left" ] && \
   [ "$term_up" = "0" ] && [ -n "$term_recovery" ] && [ "$term_recovered" -eq 1 ]; then
  ok "l. SIGTERM between stop and launch exited 143, cleaned placeholder, printed recovery line that revived pi pid $P2B_PID"
else
  fail "l. SIGTERM between stop and launch failed (seen=$term_window_seen rc=$term_rc ph_left='$term_ph_left' up=$term_up rec=$term_recovered)"
  printf '%s\n' "$term_out" >&2
fi
[ -n "$P2B_PID" ] && wait_pi_idle "$P2B_PID" || true

# ============================================================================
# Test (g) + down-save in BOTH directions:
# Start a second live peer (keepalive) so `cp3 save` rewrites saved-peers.json
# while seat1 is down, then recover and swap back to Claude with right id & marks.
# ============================================================================
P_KEEP=$(tmx new-window -d -t '=work:' -c "$H/work/keepalive" -P -F '#{pane_id}' 'bash --norc --noprofile')
for _ in $(seq 1 50); do
  tmx capture-pane -t "$P_KEEP" -p 2>/dev/null | grep -q '\$' && break
  sleep 0.1
done
printf -v keep_cmd 'cd %q && %q run --as keepalive' "$H/work/keepalive" "$H/bin/cp3"
tmx send-keys -t "$P_KEEP" -l -- "$keep_cmd"
tmx send-keys -t "$P_KEEP" Enter
read -r KEEP_PID _ < <(wait_claude_up keepalive "" "$P_KEEP")

# Direction 1: pi -> claude fails, seat1 is down while last engine was pi.
BEFORE_FAIL_RECORD=$(cat "$HOME/.local/share/cp3/saved-peers.json")
BEFORE_FAIL_SEAT=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')
EXP_C_SEEN=$(jq -r '.claude_seen // ""' <<< "$BEFORE_FAIL_SEAT")
EXP_P_SEEN=$(jq -r '.pi_seen // ""' <<< "$BEFORE_FAIL_SEAT")

mv "$H/bin/claude" "$H/bin/claude.good"
cp "$H/badbin/claude" "$H/bin/claude"
fail_rc=0
fail_out=$(bash "$PEER_ROLL" --to claude seat1 2>&1) || fail_rc=$?
mv "$H/bin/claude.good" "$H/bin/claude"
AFTER_FAIL_RECORD=$(cat "$HOME/.local/share/cp3/saved-peers.json")
ph_left=$(pgrep -f "$H/bin/cp3 register --agent seat1" 2>/dev/null || true)
up_after_fail=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1" and .up == true)) | length')
recovery_line=$(printf '%s\n' "$fail_out" | grep -oE 'recover manually with: .*' | tail -n 1 | sed 's/^recover manually with: //' || true)

# Run `cp3 save` while seat1 is DOWN (pi direction); marks & id must survive with down:true.
down_save1_rc=0
"$H/bin/cp3" save >"$H/logs/down-save-pi.log" 2>&1 || down_save1_rc=$?
down_seat1=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')
down_seat1_ok=$(jq -r --arg id "$CONV_ID" --arg ps "$PI_SESS" --arg cs "$EXP_C_SEEN" --arg pseen "$EXP_P_SEEN" \
  '(.down == true) and (.engine == "pi") and (.id == $id) and (.pi_session == $ps) and (.claude_seen == $cs) and (.pi_seen == $pseen) and (.flags == ["--allowedTools", "Bash"])' \
  <<< "$down_seat1" 2>/dev/null || echo false)
restore_dry_down=$("$H/bin/cp3" restore -n 2>&1 || true)
restore_skips_down=0
grep -qi 'seat1.*down' <<< "$restore_dry_down" && restore_skips_down=1

recovered_ok=0
P3_PID=""
if [ -n "$recovery_line" ]; then
  tmx send-keys -t "$P0" -l -- "$recovery_line"
  tmx send-keys -t "$P0" Enter
  if read -r P3_PID P3_SESS < <(wait_pi_up seat1 "${P2B_PID:-$P2_PID}" || true); then
    if [ -n "$P3_PID" ] && [ "$P3_SESS" = "$PI_SESS" ]; then
      recovered_ok=1
    fi
  fi
fi

if [ "$fail_rc" -ne 0 ] && [ "$BEFORE_FAIL_RECORD" = "$AFTER_FAIL_RECORD" ] && \
   [ -z "$ph_left" ] && [ "$up_after_fail" = "0" ] && [ "$recovered_ok" -eq 1 ]; then
  ok "g. failed launch kept marks unchanged, left no placeholder, recovery line restored pi pid $P3_PID"
else
  fail "g. failed-launch recovery check failed (rc=$fail_rc marks_same=$([ "$BEFORE_FAIL_RECORD" = "$AFTER_FAIL_RECORD" ] && echo 1 || echo 0) ph_left='$ph_left' up_after_fail=$up_after_fail recovered=$recovered_ok)"
  printf '%s\n' "$fail_out" >&2
fi

# Normal swap back to Claude after pi down-save + recovery must succeed with right id & marks.
wait_pi_idle "$P3_PID" || true
back_to_claude_rc=0
bash "$SWAP_BIN" seat1 claude >"$H/logs/back-to-claude.log" 2>&1 || back_to_claude_rc=$?
if [ "$back_to_claude_rc" -ne 0 ]; then
  cat "$H/logs/back-to-claude.log" >&2
  dump_failure_diag "down-save back-to-claude"
fi
read -r C3_PID C3_CONV < <(wait_claude_up seat1 "$C2_PID" || echo " ")
seat_after_c3=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')
c3_seat_ok=$(jq -r --arg id "$CONV_ID" --arg ps "$PI_SESS" --arg cs "$EXP_C_SEEN" \
  '((.down // false) == false) and ((.engine // "") == "") and (.id == $id) and (.pi_session == $ps) and (.claude_seen == $cs) and ((.pi_seen // "") != "") and (.flags == ["--allowedTools", "Bash"])' \
  <<< "$seat_after_c3" 2>/dev/null || echo false)

# Direction 2: claude -> pi fails, seat1 is down while last engine was claude (with pi_session).
EXP2_C_SEEN=$(jq -r '.claude_seen // ""' <<< "$seat_after_c3")
EXP2_P_SEEN=$(jq -r '.pi_seen // ""' <<< "$seat_after_c3")
touch "$H/state/fail-pi"
fail2_rc=0
fail2_out=$(bash "$PEER_ROLL" --to pi seat1 2>&1) || fail2_rc=$?
rm -f "$H/state/fail-pi"
recovery_line2=$(printf '%s\n' "$fail2_out" | grep -oE 'recover manually with: .*' | tail -n 1 | sed 's/^recover manually with: //' || true)

down_save2_rc=0
"$H/bin/cp3" save >"$H/logs/down-save-claude.log" 2>&1 || down_save2_rc=$?
down_seat2=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')
down_seat2_ok=$(jq -r --arg id "$CONV_ID" --arg ps "$PI_SESS" --arg cs "$EXP2_C_SEEN" --arg pseen "$EXP2_P_SEEN" \
  '(.down == true) and ((.engine // "") == "") and (.id == $id) and (.pi_session == $ps) and (.claude_seen == $cs) and (.pi_seen == $pseen) and (.flags == ["--allowedTools", "Bash"])' \
  <<< "$down_seat2" 2>/dev/null || echo false)

C4_PID=""
C4_CONV=""
if [ -n "$recovery_line2" ]; then
  tmx send-keys -t "$P0" -l -- "$recovery_line2"
  tmx send-keys -t "$P0" Enter
  read -r C4_PID C4_CONV < <(wait_claude_up seat1 "$C3_PID" || echo " ")
fi
"$H/bin/cp3" save >"$H/logs/save-after-c4.log" 2>&1 || true
seat_after_c4=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')
c4_cleared=$(jq -r '(.down // false) == false' <<< "$seat_after_c4" 2>/dev/null || echo false)

# Stop keepalive helper peer cleanly.
kill -TERM "$KEEP_PID" 2>/dev/null || true
tmx kill-pane -t "$P_KEEP" 2>/dev/null || true
for _ in $(seq 1 40); do
  kill -0 "$KEEP_PID" 2>/dev/null || break
  sleep 0.1
done

if [ "$down_save1_rc" -eq 0 ] && [ "$down_seat1_ok" = "true" ] && [ "$restore_skips_down" -eq 1 ] && \
   [ "$back_to_claude_rc" -eq 0 ] && [ "$C3_CONV" = "$CONV_ID" ] && [ "$c3_seat_ok" = "true" ] && \
   [ "$fail2_rc" -ne 0 ] && [ "$down_save2_rc" -eq 0 ] && [ "$down_seat2_ok" = "true" ] && \
   [ -n "$C4_PID" ] && [ "$C4_CONV" = "$CONV_ID" ] && [ "$c4_cleared" = "true" ]; then
  ok "down-save: cp3 save kept down seat in both directions, restore skipped down, recovery + swap back to Claude kept id & marks"
else
  fail "down-save check failed (d1=$down_save1_rc/$down_seat1_ok/skip=$restore_skips_down back=$back_to_claude_rc/$C3_CONV/$c3_seat_ok d2=$fail2_rc/$down_save2_rc/$down_seat2_ok c4=$C4_PID/$C4_CONV/$c4_cleared)"
fi

# ============================================================================
# Test (m): separate live peer `seat1-pi` exists during claude -> pi -> claude swap
# ============================================================================
"$H/bin/cp3" register --agent seat1-pi --session sep-peer-01 --cwd "$WORK" >"$H/logs/seat1-pi.log" 2>&1 &
TWIN_PEER_PID=$!
BG_PIDS+=("$TWIN_PEER_PID")
for _ in $(seq 1 50); do
  up_tp=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1-pi" and .up == true)) | length' 2>/dev/null || echo 0)
  [ "$up_tp" = "1" ] && break
  sleep 0.1
done

twin_to_pi_rc=0
bash "$PEER_ROLL" --to pi seat1 >"$H/logs/twin-to-pi.log" 2>&1 || twin_to_pi_rc=$?
read -r P4_PRE P4_PRE_SESS < <(wait_pi_up seat1 "$P3_PID" || echo " ")
[ -n "$P4_PRE" ] && wait_pi_idle "$P4_PRE" || true

twin_to_claude_rc=0
if [ "$twin_to_pi_rc" -eq 0 ] && [ -n "$P4_PRE" ]; then
  bash "$PEER_ROLL" --to claude seat1 >"$H/logs/twin-to-claude.log" 2>&1 || twin_to_claude_rc=$?
fi
read -r C5_PID C5_CONV < <(wait_claude_up seat1 "$C4_PID" || echo " ")
twin_still_alive=0
kill -0 "$TWIN_PEER_PID" 2>/dev/null && twin_still_alive=1
twin_still_up=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1-pi" and .up == true)) | length' 2>/dev/null || echo 0)

kill -TERM "$TWIN_PEER_PID" 2>/dev/null || true
wait "$TWIN_PEER_PID" 2>/dev/null || true

if [ "$twin_to_pi_rc" -eq 0 ] && [ "$twin_to_claude_rc" -eq 0 ] && \
   [ "$P4_PRE_SESS" = "$PI_SESS" ] && [ "$C5_CONV" = "$CONV_ID" ] && \
   [ "$twin_still_alive" -eq 1 ] && [ "$twin_still_up" = "1" ]; then
  ok "m. pre-existing live peer seat1-pi did not break claude->pi->claude swap and stayed untouched"
else
  fail "m. pre-existing seat1-pi broke swap (to_pi=$twin_to_pi_rc to_claude=$twin_to_claude_rc alive=$twin_still_alive up=$twin_still_up)"
  cat "$H/logs/twin-to-pi.log" >&2 || true
  cat "$H/logs/twin-to-claude.log" >&2 || true
  dump_failure_diag "m twin swap"
fi

# ============================================================================
# Test (h): cp3 save during/after pi stint keeps marks & engine=pi;
#           cp3 restore after pane death brings pi back on same session
#           (with STUB_PORT supplied by scratch tmux server env, not piRestoreEnv)
# ============================================================================
bash "$SWAP_BIN" seat1 pi >"$H/logs/swap-for-h.log" 2>&1 || true
read -r P5_PID _ < <(wait_pi_up seat1 "${P4_PRE:-$P3_PID}" || echo " ")
wait_pi_idle "$P5_PID" || true
SAVE_AFTER_RC=0
"$H/bin/cp3" save >"$H/logs/save-after.log" 2>&1 || SAVE_AFTER_RC=$?
SAVE_AFTER_SEAT=$("$H/bin/cp3" seat seat1 2>/dev/null || echo '{}')

# Kill the pane/tmux server completely so pi dies and the pane is gone.
tmx kill-pane -t "$P0" 2>/dev/null || true
tmx kill-server 2>/dev/null || true
rm -f "$SOCK_DIR/default"
for _ in $(seq 1 50); do
  kill -0 "$P5_PID" 2>/dev/null || break
  sleep 0.1
done
for _ in $(seq 1 50); do
  up_dead=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r 'map(select(.name == "seat1" and .up == true)) | length' 2>/dev/null || echo 1)
  [ "$up_dead" = "0" ] && break
  sleep 0.1
done

# Start an empty scratch default tmux server carrying STUB_PORT in its own env,
# then run cp3 restore with STUB_PORT unset so piRestoreEnv cannot supply it.
env -u TMUX -u TMUX_PANE tmux -f /dev/null new-session -d -s scratch-bg 'sleep 300'
env -u TMUX -u TMUX_PANE tmux set-environment -g STUB_PORT "$STUB_PORT"

RESTORE_RC=0
env -u STUB_PORT "$H/bin/cp3" restore >"$H/logs/restore.log" 2>&1 || RESTORE_RC=$?
read -r P4_PID P4_SESS < <(wait_pi_up seat1 "$P5_PID" || echo " ")

h_during_ok=$(jq -r --arg id "$CONV_ID" --arg ps "$PI_SESS" \
  '(.engine == "pi") and (.id == $id) and (.pi_session == $ps) and ((.claude_seen // "") != "") and ((.pi_seen // "") != "") and (.flags == ["--allowedTools", "Bash"])' \
  <<< "$SAVE_DURING_SEAT" 2>/dev/null || echo false)
h_after_ok=$(jq -r --arg id "$CONV_ID" --arg ps "$PI_SESS" \
  '(.engine == "pi") and (.id == $id) and (.pi_session == $ps) and ((.claude_seen // "") != "") and ((.pi_seen // "") != "") and (.flags == ["--allowedTools", "Bash"])' \
  <<< "$SAVE_AFTER_SEAT" 2>/dev/null || echo false)

if [ "$SAVE_DURING_RC" -eq 0 ] && [ "$SAVE_AFTER_RC" -eq 0 ] && [ "$h_during_ok" = "true" ] && \
   [ "$h_after_ok" = "true" ] && [ "$RESTORE_RC" -eq 0 ] && [ -n "$P4_PID" ] && [ "$P4_SESS" = "$PI_SESS" ]; then
  ok "h. cp3 save kept marks & engine=pi; cp3 restore revived pi pid $P4_PID on same session"
else
  fail "h. save/restore failed (save_during=$SAVE_DURING_RC/$h_during_ok save_after=$SAVE_AFTER_RC/$h_after_ok restore=$RESTORE_RC pid=$P4_PID sess=$P4_SESS)"
  cat "$H/logs/restore.log" >&2 || true
fi

# ============================================================================
# Test (j): clean teardown leaves zero processes or scratch tmux servers
# ============================================================================
stop_scratch_world
sleep 0.2
left_procs=$(pgrep -f "$H" 2>/dev/null | awk -v me="$$" -v pp="$PPID" '$1 != me && $1 != pp { print }' || true)
tmx_left=0
env -u TMUX -u TMUX_PANE TMUX_TMPDIR="$H/tmux" tmux -L swap2e -f /dev/null list-sessions >/dev/null 2>&1 && tmx_left=1
env -u TMUX -u TMUX_PANE TMUX_TMPDIR="$H/tmux" tmux list-sessions >/dev/null 2>&1 && tmx_left=1

if [ -z "$left_procs" ] && [ "$tmx_left" -eq 0 ]; then
  ok "j. zero leftover scratch processes or tmux servers (temp dir $H removed on exit)"
else
  fail "j. leftovers found: procs='$left_procs' tmx_left=$tmx_left"
fi

printf '\nSummary: %d ok, %d FAIL\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
