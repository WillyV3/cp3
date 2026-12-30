#!/usr/bin/env bash
# End-to-end proof for scripts/peer-roll.sh on a fully scratch setup:
# private HOME, private cp3 broker on 127.0.0.2:<free-port>, private tmux
# server (-L pre2e -f /dev/null), and a stand-in `claude` binary first on PATH.
# Never touches the real tmux server, real ~/.claude, real ~/.config/cp3,
# ~/.local/bin/cp3, or any live peer.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
PEER_ROLL="$REPO_ROOT/scripts/peer-roll.sh"

for dep in go jq tmux ss ps awk git /usr/bin/python3; do
  if ! command -v "$dep" >/dev/null 2>&1; then
    echo "peer-roll-e2e: missing required dependency: $dep" >&2
    exit 1
  fi
done

# Create one scratch directory for the entire run.
H=$(mktemp -d /tmp/peer-roll-e2e.XXXXXX)
if [[ "$H" != /tmp/peer-roll-e2e.* ]] || [ ! -d "$H" ]; then
  echo "peer-roll-e2e: unsafe scratch directory '$H'" >&2
  exit 1
fi
mkdir -p "$H/bin" "$H/home/.claude/sessions" "$H/home/.claude/projects/scratch" \
  "$H/home/.local/share/cp3/by-claude-pid" "$H/store" "$H/state" "$H/fifos" \
  "$H/logs" "$H/work"

BROKER_PID=""
BG_PIDS=()
DECOY_PID_FILES=()

cleanup() {
  local rc=$?
  local p f dpid
  for p in "${BG_PIDS[@]:-}"; do
    [ -n "$p" ] && kill -TERM "$p" 2>/dev/null || true
  done
  for f in "${DECOY_PID_FILES[@]:-}"; do
    if [ -n "$f" ] && [ -f "$f" ]; then
      dpid=$(cat "$f" 2>/dev/null || true)
      if [[ "$dpid" =~ ^[0-9]+$ ]]; then
        kill -TERM "$dpid" 2>/dev/null || true
      fi
    fi
  done
  if [ -n "${BROKER_PID:-}" ]; then
    kill -TERM "$BROKER_PID" 2>/dev/null || true
  fi
  tmux -L pre2e -f /dev/null kill-server 2>/dev/null || true

  # Kill any leftover child processes whose cmdline references $H (excluding us).
  local pids=""
  pids=$(pgrep -f "$H" 2>/dev/null || true)
  for p in $pids; do
    if [ "$p" = "$$" ] || [ "$p" = "$PPID" ]; then
      continue
    fi
    kill -TERM "$p" 2>/dev/null || true
  done
  sleep 0.3
  pids=$(pgrep -f "$H" 2>/dev/null || true)
  for p in $pids; do
    if [ "$p" = "$$" ] || [ "$p" = "$PPID" ]; then
      continue
    fi
    kill -KILL "$p" 2>/dev/null || true
  done
  if [ -n "${BROKER_PID:-}" ]; then
    wait "$BROKER_PID" 2>/dev/null || true
  fi
  if [[ "$H" == /tmp/peer-roll-e2e.* ]]; then
    rm -rf "$H"
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

# Build cp3 from this worktree before switching HOME so Go module/build caches
# resolve normally without downloading from the network.
(cd "$REPO_ROOT" && go build -o "$H/bin/cp3" ./cmd/cp3)

pick_free_port() {
  local p
  for _ in $(seq 1 50); do
    p=$((20000 + (RANDOM % 30000)))
    if ! ss -Htanl | awk '{print $4}' | grep -qE "(^|:)${p}$"; then
      printf '%s\n' "$p"
      return 0
    fi
  done
  echo "peer-roll-e2e: could not find a free high port" >&2
  return 1
}

PORT=$(pick_free_port)

# Switch strictly to the scratch environment.
unset TMUX TMUX_PANE PI_CODING_AGENT CLAUDE_CODE_ENTRYPOINT \
  CLAUDE_PEERS_EPHEMERAL CLAUDE_PEERS_AGENT \
  CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN \
  NATS_TOKEN NATS_TOKEN_FILE NATS_CREDS

export HOME="$H/home"
export XDG_CONFIG_HOME="$H/home/.config"
export XDG_DATA_HOME="$H/home/.local/share"
export ROLL_TMUX="-L pre2e -f /dev/null"
export NATS_URL="nats://127.0.0.2:${PORT}"
export ROLL_CP3="$H/bin/cp3"
export PATH="$H/bin:$PATH"
# The pre-fix script calls bare python3: a shim earlier on a Claude session's PATH
# would make it refuse at step 1 and hide the bug the negative control is for.
ln -sf /usr/bin/python3 "$H/bin/python3"
export CLAUDE_CODE_MESSAGING_SOCKET="$H/inbox.sock"

# Hard safety guard: refuse to touch peer-roll.sh or stand-ins unless fully isolated.
guard_scratch_env() {
  if [[ "$H" != /tmp/peer-roll-e2e.* ]]; then
    echo "SAFETY GUARD FAILED: H='$H'" >&2
    exit 99
  fi
  if [ "${HOME:-}" != "$H/home" ]; then
    echo "SAFETY GUARD FAILED: HOME='${HOME:-}' != '$H/home'" >&2
    exit 99
  fi
  if [ "${ROLL_TMUX:-}" != "-L pre2e -f /dev/null" ]; then
    echo "SAFETY GUARD FAILED: ROLL_TMUX='${ROLL_TMUX:-}'" >&2
    exit 99
  fi
  if [[ ! "${NATS_URL:-}" =~ ^nats://127\.0\.0\.2:[0-9]+$ ]]; then
    echo "SAFETY GUARD FAILED: NATS_URL='${NATS_URL:-}'" >&2
    exit 99
  fi
  if [ "${ROLL_CP3:-}" != "$H/bin/cp3" ]; then
    echo "SAFETY GUARD FAILED: ROLL_CP3='${ROLL_CP3:-}'" >&2
    exit 99
  fi
  if [ -n "${TMUX:-}" ] || [ -n "${TMUX_PANE:-}" ]; then
    echo "SAFETY GUARD FAILED: TMUX/TMUX_PANE must be unset" >&2
    exit 99
  fi
}

guard_scratch_env

# Register cp3 in scratch ~/.claude.json mcpServers so cp3 mcp is recognized.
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

# Write stand-in `claude` first on PATH.
cat > "$H/bin/claude" <<'STANDIN'
#!/bin/bash
set -euo pipefail

SCRATCH_H="__SCRATCH_H__"

# Subcommand used by step 4 of peer-roll.sh.
if [ "${1:-}" = "plugin" ] && [ "${2:-}" = "list" ]; then
  cat <<'EOF'
❯ pi@pi-subagent
  Version: 0.0.1-e2e
  Status: enabled
EOF
  exit 0
fi

# Re-exec with argv[0]="claude" so tmux reports pane_current_command=claude.
if [ "${STANDIN_EXEC:-0}" != "1" ]; then
  export STANDIN_EXEC=1
  exec -a claude /bin/bash "$0" "$@"
fi
unset STANDIN_EXEC

# Hard safety guard inside the stand-in itself.
if [ "${HOME:-}" != "$SCRATCH_H/home" ] || [[ ! "${NATS_URL:-}" =~ ^nats://127\.0\.0\.2:[0-9]+$ ]]; then
  echo "stand-in claude: refusing to run outside scratch env (HOME=${HOME:-}, NATS_URL=${NATS_URL:-})" >&2
  exit 99
fi

CONV_ID=""
IS_RESUME=0
args=("$@")
idx=0
while [ "$idx" -lt "${#args[@]}" ]; do
  a="${args[$idx]}"
  case "$a" in
    --resume|-r)
      if [ $((idx + 1)) -lt "${#args[@]}" ]; then
        CONV_ID="${args[$((idx + 1))]}"
        IS_RESUME=1
        idx=$((idx + 1))
      fi
      ;;
    --resume=*|-r=*)
      CONV_ID="${a#*=}"
      IS_RESUME=1
      ;;
  esac
  idx=$((idx + 1))
done
if [ -z "$CONV_ID" ]; then
  CONV_ID=$(/usr/bin/python3 -I -c 'import uuid; print(uuid.uuid4())')
fi

PEER="${CLAUDE_PEERS_AGENT:-}"
if [ -z "$PEER" ]; then
  echo "stand-in claude: CLAUDE_PEERS_AGENT is not set" >&2
  exit 1
fi

MCP_PID=""
FIFO="$SCRATCH_H/fifos/mcp-$$.in"
WAIT_FIFO="$SCRATCH_H/fifos/wait-$$.in"
SESS_FILE="$HOME/.claude/sessions/$$.json"

on_term() {
  if [ -n "${MCP_PID:-}" ]; then
    kill -TERM "$MCP_PID" 2>/dev/null || true
    wait "$MCP_PID" 2>/dev/null || true
  fi
  rm -f "$SESS_FILE" "$FIFO" "$WAIT_FIFO"
  exit 0
}
trap on_term TERM INT HUP

mkfifo "$WAIT_FIFO"

# Optional startup prompt on --resume to exercise Step 3 auto-answer.
if [ "$IS_RESUME" -eq 1 ] && [ -f "$SCRATCH_H/state/${PEER}.prompt-on-resume" ]; then
  if [ -f "$SCRATCH_H/state/${PEER}.prompt-delay" ]; then
    delay=$(cat "$SCRATCH_H/state/${PEER}.prompt-delay")
    # Builtin read -t avoids spawning any child sleep process.
    read -r -t "$delay" _ <>"$WAIT_FIFO" || true
  fi
  printf '\033[2J\033[H'
  printf 'Do you trust the files in this folder?\n\n'
  printf '❯ 1. Yes, proceed\n'
  printf '  2. No, exit\n'
  ans=""
  IFS= read -r ans || true
  # Drain optional follow-up Enter sent by peer-roll.sh.
  IFS= read -r -t 0.5 _ || true
  printf '%s\n' "$ans" > "$SCRATCH_H/state/${PEER}.prompt-answer"
  rm -f "$SCRATCH_H/state/${PEER}.prompt-on-resume"
fi

# Start real cp3 mcp as a direct child of $$ so os.Getppid() == $$ keys by-claude-pid/$$.
mkfifo "$FIFO"
unset PI_CODING_AGENT CLAUDE_CODE_ENTRYPOINT CLAUDE_PEERS_EPHEMERAL CLAUDE_CODE_MESSAGING_TOKEN
export CLAUDE_CODE_MESSAGING_SOCKET="$SCRATCH_H/inbox.sock"
export CLAUDE_PEERS_AGENT="$PEER"

"$SCRATCH_H/bin/cp3" mcp <>"$FIFO" >>"$SCRATCH_H/logs/mcp-$$.out" 2>>"$SCRATCH_H/logs/mcp-$$.err" &
MCP_PID=$!

# Wait for cp3 mcp to write its state file for our pid (using builtin read -t).
state_file="$HOME/.local/share/cp3/by-claude-pid/$$"
for _ in $(seq 1 100); do
  if [ -f "$state_file" ]; then
    break
  fi
  read -r -t 0.1 _ <>"$WAIT_FIFO" || true
done

# Ensure transcript exists so Step 1 transcript check passes.
mkdir -p "$HOME/.claude/projects/scratch"
printf '{"type":"summary","sessionId":"%s","pid":%d}\n' "$CONV_ID" "$$" \
  >> "$HOME/.claude/projects/scratch/${CONV_ID}.jsonl"

# Build tmux field from inside this pane (targeting our own TMUX_PANE).
TMUX_FIELD=""
if [ -n "${TMUX_PANE:-}" ]; then
  TMUX_FIELD=$(tmux display-message -p -t "$TMUX_PANE" '#{session_name}:#{window_id}.#{pane_id}' 2>/dev/null || true)
fi

# Write session file atomically.
tmp_sess="${SESS_FILE}.tmp.$$"
jq -nc \
  --argjson pid "$$" \
  --arg sid "$CONV_ID" \
  --arg cwd "$PWD" \
  --arg kind "interactive" \
  --arg tmux "$TMUX_FIELD" \
  '{pid: $pid, sessionId: $sid, cwd: $cwd, kind: $kind, tmux: $tmux}' > "$tmp_sess"
mv "$tmp_sess" "$SESS_FILE"

# Draw idle Claude-like screen with an empty (or configured) prompt box.
prompt_text=""
if [ -f "$SCRATCH_H/state/${PEER}.prompt-text" ]; then
  prompt_text=$(cat "$SCRATCH_H/state/${PEER}.prompt-text")
fi
printf '\033[2J\033[H'
printf 'Claude Code (stand-in) — peer=%s pid=%s conv=%s\n\n' "$PEER" "$$" "$CONV_ID"
printf '────────────────────────────────────────\n'
printf '❯ %s\n' "$prompt_text"
printf '────────────────────────────────────────\n'

# Block on MCP child using builtin wait (zero extra helper child processes).
wait "$MCP_PID"
STANDIN

sed -i "s|__SCRATCH_H__|$H|g" "$H/bin/claude"
chmod +x "$H/bin/claude"

# Start scratch broker on 127.0.0.2:<PORT>.
"$H/bin/cp3" serve -host 127.0.0.2 -port "$PORT" -data "$H/store" >"$H/logs/broker.log" 2>&1 &
BROKER_PID=$!

broker_ready=0
for _ in $(seq 1 50); do
  if "$H/bin/cp3" peers >/dev/null 2>&1; then
    broker_ready=1
    break
  fi
  sleep 0.2
done
if [ "$broker_ready" -ne 1 ]; then
  echo "peer-roll-e2e: scratch broker did not start (log: $H/logs/broker.log)" >&2
  cat "$H/logs/broker.log" >&2 || true
  exit 1
fi
printf 'scratch world ready: H=%s NATS_URL=%s ROLL_TMUX="%s"\n' "$H" "$NATS_URL" "$ROLL_TMUX"

tmx() {
  env -u TMUX -u TMUX_PANE tmux -L pre2e -f /dev/null "$@"
}

PASS=0
FAIL=0

pass_case() {
  PASS=$((PASS + 1))
  printf 'PASS: %s\n' "$1"
}

fail_case() {
  FAIL=$((FAIL + 1))
  printf 'FAIL: %s\n' "$1" >&2
}

# Resets the pre2e tmux server and local session files between independent cases.
reset_case_world() {
  tmx kill-server 2>/dev/null || true
  rm -f "$HOME/.claude/sessions"/*.json "$HOME/.local/share/cp3/by-claude-pid"/*
  tmx new-session -d -s work 'bash --norc --noprofile'
  local p0
  p0=$(tmx display-message -p -t work:0.0 '#{pane_id}')
  wait_pane_shell "$p0"
  printf '%s\n' "$p0"
}

wait_pane_shell() {
  local pane=$1
  for _ in $(seq 1 50); do
    if tmx capture-pane -t "$pane" -p 2>/dev/null | grep -q '\$'; then
      return 0
    fi
    sleep 0.1
  done
  echo "peer-roll-e2e: bash prompt did not appear in pane $pane" >&2
  return 1
}

# Launches a stand-in peer inside $pane and waits until it is up on the roster
# and has a live session file + state file. Outputs: "<pid> <conv> <pane>"
start_peer_in_pane() {
  local peer=$1 pane=$2
  local cwd="$H/work/$peer"
  mkdir -p "$cwd"
  local cmd
  printf -v cmd 'cd %q && %q run --as %q' "$cwd" "$H/bin/cp3" "$peer"
  tmx send-keys -t "$pane" -l -- "$cmd"
  tmx send-keys -t "$pane" Enter

  local f pid conv claimed up
  for _ in $(seq 1 80); do
    shopt -s nullglob
    for f in "$HOME/.claude/sessions"/*.json; do
      pid=$(jq -r '.pid // empty' "$f" 2>/dev/null || true)
      conv=$(jq -r '.sessionId // empty' "$f" 2>/dev/null || true)
      [[ "$pid" =~ ^[0-9]+$ ]] || continue
      kill -0 "$pid" 2>/dev/null || continue
      [ -f "$HOME/.local/share/cp3/by-claude-pid/$pid" ] || continue
      claimed=$(jq -r '.claimed // empty' "$HOME/.local/share/cp3/by-claude-pid/$pid" 2>/dev/null || true)
      [ "$claimed" = "$peer" ] || continue
      up=$("$H/bin/cp3" peers --json 2>/dev/null | jq -r --arg n "$peer" 'map(select(.name == $n and .up == true and .runtime == "claude")) | length' 2>/dev/null || echo 0)
      if [ "$up" = "1" ]; then
        shopt -u nullglob
        # Give the stand-in a beat to finish drawing its idle prompt box.
        for _ in $(seq 1 20); do
          if tmx capture-pane -t "$pane" -p 2>/dev/null | grep -q '❯'; then
            break
          fi
          sleep 0.1
        done
        printf '%s %s %s\n' "$pid" "$conv" "$pane"
        return 0
      fi
    done
    shopt -u nullglob
    sleep 0.2
  done
  echo "peer-roll-e2e: peer '$peer' failed to come up in pane $pane" >&2
  tmx capture-pane -t "$pane" -p >&2 || true
  return 1
}

# Finds live session pid/conv/pane for $peer (excluding $exclude_pid if given).
lookup_live_session() {
  local peer=$1 exclude=${2:-}
  local f pid conv tmux_field claimed pane_id
  shopt -s nullglob
  for f in "$HOME/.claude/sessions"/*.json; do
    pid=$(jq -r '.pid // empty' "$f" 2>/dev/null || true)
    conv=$(jq -r '.sessionId // empty' "$f" 2>/dev/null || true)
    tmux_field=$(jq -r '.tmux // empty' "$f" 2>/dev/null || true)
    [[ "$pid" =~ ^[0-9]+$ ]] || continue
    [ -n "$exclude" ] && [ "$pid" = "$exclude" ] && continue
    kill -0 "$pid" 2>/dev/null || continue
    [ -f "$HOME/.local/share/cp3/by-claude-pid/$pid" ] || continue
    claimed=$(jq -r '.claimed // empty' "$HOME/.local/share/cp3/by-claude-pid/$pid" 2>/dev/null || true)
    [ "$claimed" = "$peer" ] || continue
    pane_id="${tmux_field##*.}"
    shopt -u nullglob
    printf '%s %s %s\n' "$pid" "$conv" "$pane_id"
    return 0
  done
  shopt -u nullglob
  return 1
}

# Helper for Case 2 / 2b: starts a watcher that creates a decoy live session
# claiming $peer with an unresolvable tmux field immediately after $old_pid dies.
# Sets WATCHER_PID and writes the decoy pid to $decoy_pid_file.
WATCHER_PID=""
start_decoy_watcher() {
  local peer=$1 old_pid=$2 cwd=$3 decoy_pid_file=$4
  DECOY_PID_FILES+=("$decoy_pid_file")
  (
    while kill -0 "$old_pid" 2>/dev/null; do
      sleep 0.05
    done
    (exec -a "$H/decoy-dummy" sleep 300) &
    dpid=$!
    printf '%s\n' "$dpid" > "$decoy_pid_file"
    jq -nc --arg c "$peer" --argjson mp "$dpid" \
      '{claimed: $c, wanted: $c, mcpPid: $mp}' \
      > "$HOME/.local/share/cp3/by-claude-pid/$dpid"
    jq -nc \
      --argjson pid "$dpid" \
      --arg sid "00000000-0000-4000-8000-00000000deca" \
      --arg cwd "$cwd" \
      --arg kind "interactive" \
      --arg tmux "other:@99.%999" \
      '{pid: $pid, sessionId: $sid, cwd: $cwd, kind: $kind, tmux: $tmux}' \
      > "$HOME/.claude/sessions/$dpid.json"
  ) &
  WATCHER_PID=$!
  BG_PIDS+=("$WATCHER_PID")
}

cleanup_decoy() {
  local wpid=$1 decoy_pid_file=$2
  kill -TERM "$wpid" 2>/dev/null || true
  wait "$wpid" 2>/dev/null || true
  if [ -f "$decoy_pid_file" ]; then
    local dpid
    dpid=$(cat "$decoy_pid_file" 2>/dev/null || true)
    if [[ "$dpid" =~ ^[0-9]+$ ]]; then
      kill -TERM "$dpid" 2>/dev/null || true
      rm -f "$HOME/.claude/sessions/$dpid.json" "$HOME/.local/share/cp3/by-claude-pid/$dpid"
    fi
    rm -f "$decoy_pid_file"
  fi
}

# ============================================================================
# CASE 1: HAPPY PATH
# ============================================================================
printf '\n=== Case 1: Happy path ===\n'
guard_scratch_env
p0=$(reset_case_world)
read -r old_pid old_conv old_pane < <(start_peer_in_pane "e2e-happy" "$p0")
printf 'before: peer=e2e-happy pid=%s conv=%s pane=%s\n' "$old_pid" "$old_conv" "$old_pane"

out1=""
rc1=0
out1=$(ROLL_UPDATE='true' bash "$PEER_ROLL" e2e-happy 2>&1) || rc1=$?
printf '%s\n' "$out1"

if [ "$rc1" -eq 0 ]; then
  read -r new_pid new_conv new_pane < <(lookup_live_session "e2e-happy" "$old_pid" || echo "  ")
  up1=$("$H/bin/cp3" peers --json | jq -r 'map(select(.name == "e2e-happy" and .up == true)) | length')
  if [ "$up1" = "1" ] && [ -n "$new_pid" ] && [ "$new_pid" != "$old_pid" ] && [ "$new_conv" = "$old_conv" ] && [ "$new_pane" = "$old_pane" ]; then
    pass_case "Case 1 (happy path): pid=${old_pid}->${new_pid} conv=${new_conv} pane=${new_pane} up=${up1}"
  else
    fail_case "Case 1 (happy path): post-state mismatch (up=$up1 pid=$old_pid->$new_pid conv=$old_conv->$new_conv pane=$old_pane->$new_pane)"
  fi
else
  fail_case "Case 1 (happy path): peer-roll.sh exited $rc1"
fi

# ============================================================================
# CASE 2: WRONG-PANE CASE (fixed scripts/peer-roll.sh + startup prompt)
# ============================================================================
printf '\n=== Case 2: Wrong-pane + startup prompt (fixed peer-roll.sh) ===\n'
guard_scratch_env
p0=$(reset_case_world)
read -r old_pid old_conv old_pane < <(start_peer_in_pane "e2e-wrongpane" "$p0")

# Create a second pane and make it the ACTIVE pane of the pre2e server.
p1=$(tmx split-window -t "$p0" -P -F '#{pane_id}' 'bash --norc --noprofile')
wait_pane_shell "$p1"
tmx select-pane -t "$p1"
tmx send-keys -t "$p1" -l -- "clear; printf '%s\n' 'ACTIVE_PANE_MARKER (notes: trust the files)'"
tmx send-keys -t "$p1" Enter
for _ in $(seq 1 30); do
  if tmx capture-pane -t "$p1" -p | grep -q 'ACTIVE_PANE_MARKER'; then
    sleep 0.2
    break
  fi
  sleep 0.1
done
active_check=$(tmx display-message -p '#{pane_id}')
printf 'peer_pane=%s active_pane=%s (server active=%s)\n' "$p0" "$p1" "$active_check"

before_p1=$(tmx capture-pane -t "$p1" -p)

# Enable startup prompt on --resume with a 1.5s delay so Step 3's loop runs
# at least once while only the decoy session file exists.
touch "$H/state/e2e-wrongpane.prompt-on-resume"
printf '1.5\n' > "$H/state/e2e-wrongpane.prompt-delay"
rm -f "$H/state/e2e-wrongpane.prompt-answer"

decoy_file2="$H/state/decoy2.pid"
start_decoy_watcher "e2e-wrongpane" "$old_pid" "$H/work/e2e-wrongpane" "$decoy_file2"
wpid2="$WATCHER_PID"

out2=""
rc2=0
out2=$(ROLL_UPDATE='true' bash "$PEER_ROLL" e2e-wrongpane 2>&1) || rc2=$?
printf '%s\n' "$out2"

after_p1=$(tmx capture-pane -t "$p1" -p)
prompt_ans2=$(cat "$H/state/e2e-wrongpane.prompt-answer" 2>/dev/null || true)

# Remove decoy before inspecting live sessions for assertions.
decoy_pid2=$(cat "$decoy_file2" 2>/dev/null || true)
cleanup_decoy "$wpid2" "$decoy_file2"

if [ "$rc2" -eq 0 ] && [ "$before_p1" = "$after_p1" ] && [ "$prompt_ans2" = "1" ]; then
  read -r new_pid new_conv new_pane < <(lookup_live_session "e2e-wrongpane" "$old_pid" || echo "  ")
  up2=$("$H/bin/cp3" peers --json | jq -r 'map(select(.name == "e2e-wrongpane" and .up == true)) | length')
  if [ "$up2" = "1" ] && [ -n "$new_pid" ] && [ "$new_pid" != "$old_pid" ] && [ "$new_conv" = "$old_conv" ] && [ "$new_pane" = "$old_pane" ]; then
    pass_case "Case 2 (wrong-pane fixed): active pane $p1 unchanged, prompt answered on $p0 (ans='$prompt_ans2'), decoy pid=$decoy_pid2 ignored, pid=${old_pid}->${new_pid} conv=${new_conv}"
  else
    fail_case "Case 2 (wrong-pane fixed): post-state mismatch (up=$up2 pid=$old_pid->$new_pid conv=$old_conv->$new_conv pane=$old_pane->$new_pane)"
  fi
else
  fail_case "Case 2 (wrong-pane fixed): rc=$rc2 prompt_ans='$prompt_ans2' active_pane_unchanged=$([ "$before_p1" = "$after_p1" ] && echo yes || echo NO)"
  if [ "$before_p1" != "$after_p1" ]; then
    printf '--- active pane %s diff ---\n' "$p1" >&2
    diff -u <(printf '%s\n' "$before_p1") <(printf '%s\n' "$after_p1") >&2 || true
  fi
fi

# ============================================================================
# CASE 2b: NEGATIVE CONTROL AGAINST PRE-FIX COMMIT 20aa167
# ============================================================================
printf '\n=== Case 2b: Wrong-pane negative control (pre-fix 20aa167) ===\n'
guard_scratch_env
if git -C "$REPO_ROOT" rev-parse --verify '20aa167^{commit}' >/dev/null 2>&1; then
  git -C "$REPO_ROOT" show 20aa167:scripts/peer-roll.sh > "$H/old-peer-roll.sh"
  chmod +x "$H/old-peer-roll.sh"

  p0=$(reset_case_world)
  read -r old_pid old_conv old_pane < <(start_peer_in_pane "e2e-oldbug" "$p0")

  p1=$(tmx split-window -t "$p0" -P -F '#{pane_id}' 'bash --norc --noprofile')
  wait_pane_shell "$p1"
  tmx select-pane -t "$p1"
  tmx send-keys -t "$p1" -l -- "clear; printf '%s\n' 'ACTIVE_PANE_MARKER (notes: trust the files)'"
  tmx send-keys -t "$p1" Enter
  for _ in $(seq 1 30); do
    if tmx capture-pane -t "$p1" -p | grep -q 'ACTIVE_PANE_MARKER'; then
      sleep 0.2
      break
    fi
    sleep 0.1
  done
  before_old_p1=$(tmx capture-pane -t "$p1" -p)

  touch "$H/state/e2e-oldbug.prompt-on-resume"
  printf '1.5\n' > "$H/state/e2e-oldbug.prompt-delay"
  rm -f "$H/state/e2e-oldbug.prompt-answer"

  decoy_file2b="$H/state/decoy2b.pid"
  start_decoy_watcher "e2e-oldbug" "$old_pid" "$H/work/e2e-oldbug" "$decoy_file2b"
  wpid2b="$WATCHER_PID"

  out2b=""
  rc2b=0
  out2b=$(ROLL_UPDATE='true' bash "$H/old-peer-roll.sh" e2e-oldbug 2>&1) || rc2b=$?
  printf '%s\n' "$out2b"

  after_old_p1=$(tmx capture-pane -t "$p1" -p)
  cleanup_decoy "$wpid2b" "$decoy_file2b"

  wrong_pane_hit=0
  if [ "$before_old_p1" != "$after_old_p1" ]; then
    wrong_pane_hit=1
    printf 'old script dirtied active pane %s:\n' "$p1"
    diff -u <(printf '%s\n' "$before_old_p1") <(printf '%s\n' "$after_old_p1") || true
  fi

  if [ "$wrong_pane_hit" -eq 1 ]; then
    pass_case "Case 2b (20aa167 negative control): bug reproduced — wrong_pane_hit=${wrong_pane_hit} old_script_rc=${rc2b}"
  else
    fail_case "Case 2b (20aa167 negative control): old script unexpectedly succeeded without touching active pane"
  fi
else
  fail_case "Case 2b (20aa167 negative control): commit 20aa167 not found in git repo"
fi

# ============================================================================
# CASE 3a: REFUSAL — UNSENT TEXT IN PROMPT BOX (NO KILL)
# ============================================================================
printf '\n=== Case 3a: Refusal — unsent text in prompt box ===\n'
guard_scratch_env
p0=$(reset_case_world)
printf 'do not kill my unsent draft\n' > "$H/state/e2e-unsent.prompt-text"
read -r old_pid old_conv old_pane < <(start_peer_in_pane "e2e-unsent" "$p0")

out3a=""
rc3a=0
out3a=$(ROLL_UPDATE='true' bash "$PEER_ROLL" e2e-unsent 2>&1) || rc3a=$?
printf '%s\n' "$out3a"

alive3a=0
kill -0 "$old_pid" 2>/dev/null && alive3a=1
up3a=$("$H/bin/cp3" peers --json | jq -r 'map(select(.name == "e2e-unsent" and .up == true)) | length')

if [ "$rc3a" -ne 0 ] && grep -q 'REFUSED' <<< "$out3a" && grep -qi 'unsent text' <<< "$out3a" && [ "$alive3a" -eq 1 ] && [ "$up3a" = "1" ]; then
  pass_case "Case 3a (unsent text refusal): rc=$rc3a REFUSED, old pid=$old_pid still alive and up=$up3a"
else
  fail_case "Case 3a (unsent text refusal): rc=$rc3a alive=$alive3a up=$up3a"
fi

# ============================================================================
# CASE 3b: REFUSAL — PANE IN COPY-MODE (NO KILL)
# ============================================================================
printf '\n=== Case 3b: Refusal — pane in copy-mode ===\n'
guard_scratch_env
p0=$(reset_case_world)
read -r old_pid old_conv old_pane < <(start_peer_in_pane "e2e-copymode" "$p0")

tmx copy-mode -t "$p0"
in_mode=$(tmx display-message -p -t "$p0" '#{pane_in_mode}')
printf 'pane %s pane_in_mode=%s\n' "$p0" "$in_mode"

out3b=""
rc3b=0
out3b=$(ROLL_UPDATE='true' bash "$PEER_ROLL" e2e-copymode 2>&1) || rc3b=$?
printf '%s\n' "$out3b"

alive3b=0
kill -0 "$old_pid" 2>/dev/null && alive3b=1
up3b=$("$H/bin/cp3" peers --json | jq -r 'map(select(.name == "e2e-copymode" and .up == true)) | length')

if [ "$in_mode" = "1" ] && [ "$rc3b" -ne 0 ] && grep -q 'REFUSED' <<< "$out3b" && grep -qi 'copy-mode' <<< "$out3b" && [ "$alive3b" -eq 1 ] && [ "$up3b" = "1" ]; then
  pass_case "Case 3b (copy-mode refusal): rc=$rc3b REFUSED, old pid=$old_pid still alive and up=$up3b"
else
  fail_case "Case 3b (copy-mode refusal): in_mode=$in_mode rc=$rc3b alive=$alive3b up=$up3b"
fi

# ============================================================================
# SUMMARY
# ============================================================================
printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
