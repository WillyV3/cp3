#!/usr/bin/env bash
# Unit checks for pure functions in scripts/peer-roll.sh.
# Uses a private tmux server (-L prtest -f /dev/null) and never touches the
# real tmux server or cp3 broker.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
PEER_ROLL_LIB=1 source "$SCRIPT_DIR/peer-roll.sh"

TMPDIR_TEST=$(mktemp -d /tmp/peer-roll-test.XXXXXX)
cleanup() {
  tmux -L prtest -f /dev/null kill-server 2>/dev/null || true
  if [[ "$TMPDIR_TEST" == /tmp/peer-roll-test.* ]]; then
    rm -rf "$TMPDIR_TEST"
  fi
}
trap cleanup EXIT

PASS=0
FAIL=0

ok() {
  PASS=$((PASS + 1))
  printf 'PASS: %s\n' "$1"
}

fail() {
  FAIL=$((FAIL + 1))
  printf 'FAIL: %s\n' "$1" >&2
}

assert_flags() {
  local label=$1 expected=$2
  shift 2
  # shellcheck disable=SC2034
  ARGV=("$@")
  filter_resume_flags
  local got="${RESUME_FLAGS[*]:-}"
  if [ "$got" = "$expected" ]; then
    ok "filter_resume_flags: $label"
  else
    fail "filter_resume_flags: $label (expected '$expected', got '$got')"
  fi
}

# ---------------------------------------------------------------------------
# (a) filter_resume_flags mirrors cmd/cp3/restore.go:resumeFlags
# ---------------------------------------------------------------------------
assert_flags "drops --resume <id>" "--model opus" \
  --resume conv-123 --model opus
assert_flags "drops -r <id>" "--dangerously-skip-permissions" \
  -r conv-123 --dangerously-skip-permissions
assert_flags "drops --resume=<id>" "--verbose" \
  --resume=conv-123 --verbose
assert_flags "drops -r=<id>" "--chrome" \
  -r=conv-123 --chrome
assert_flags "drops --continue and -c" "--ide" \
  --continue -c --ide
assert_flags "drops --session-id <id>" "--model sonnet" \
  --session-id uuid-1 --model sonnet
assert_flags "drops --session-id=<id>" "--model sonnet" \
  --session-id=uuid-1 --model sonnet
assert_flags "drops --fork-session" "--model opus" \
  --fork-session --model opus
assert_flags "drops --fork-session=true" "--model opus" \
  --fork-session=true --model opus
assert_flags "drops --from-pr <n>" "--no-chrome" \
  --from-pr 42 --no-chrome
assert_flags "drops --from-pr=<n>" "--no-chrome" \
  --from-pr=42 --no-chrome
assert_flags "drops --teleport <id>" "--model haiku" \
  --teleport sess-9 --model haiku
assert_flags "drops --teleport=<id>" "--model haiku" \
  --teleport=sess-9 --model haiku
assert_flags "bare --resume before next flag keeps next flag" "--model opus" \
  --resume --model opus
assert_flags "stops at positional prompt" "--dangerously-skip-permissions --model opus" \
  --dangerously-skip-permissions --model opus "hello world" --after-prompt
assert_flags "mixed dropped and kept flags" "--channels plugin:foo --permission-mode=acceptEdits" \
  --session-id s1 -r=old --fork-session --from-pr 7 --teleport t1 \
  --channels plugin:foo --permission-mode=acceptEdits

# ---------------------------------------------------------------------------
# (b) resolve_tmux_pane on private server (-L prtest -f /dev/null)
# ---------------------------------------------------------------------------
tmux -L prtest -f /dev/null kill-server 2>/dev/null || true
tmux -L prtest -f /dev/null new-session -d -s s 'bash --norc --noprofile -c "sleep 30"'
pane1=$(tmux -L prtest -f /dev/null display-message -p -t s:0.0 '#{pane_id}')
pane1_pid=$(tmux -L prtest -f /dev/null display-message -p -t "$pane1" '#{pane_pid}')
pane2=$(tmux -L prtest -f /dev/null split-window -d -t "$pane1" -P -F '#{pane_id}' 'sleep 30')

# Wait briefly for the child sleep process under pane1 to appear.
child_pid=""
for _ in $(seq 1 20); do
  child_pid=$(ps -eo pid=,ppid= | awk -v p="$pane1_pid" '$2 == p { print $1; exit }')
  [ -n "$child_pid" ] && break
  sleep 0.1
done
if [ -z "$child_pid" ]; then
  child_pid="$pane1_pid"
fi

export ROLL_TMUX="-L prtest -f /dev/null"
PANE_ID="%sentinel"
PANE_SESS="keep_sess"
PANE_WIN="99"
PANE_IDX="99"
PANE_PID="999999"

if resolve_tmux_pane "$child_pid" "s:@0.${pane1}"; then
  if [ "$RES_PANE_ID" = "$pane1" ] && [ "$RES_PANE_SESS" = "s" ]; then
    ok "resolve_tmux_pane: accepts real ancestor %N pane"
  else
    fail "resolve_tmux_pane: wrong RES_PANE_* (id=$RES_PANE_ID sess=$RES_PANE_SESS)"
  fi
else
  fail "resolve_tmux_pane: unexpectedly rejected real ancestor pane $pane1 for pid $child_pid"
fi

if [ "$PANE_ID" = "%sentinel" ] && [ "$PANE_SESS" = "keep_sess" ] && [ "$PANE_WIN" = "99" ] && [ "$PANE_IDX" = "99" ] && [ "$PANE_PID" = "999999" ]; then
  ok "resolve_tmux_pane: does not overwrite PANE_* on success"
else
  fail "resolve_tmux_pane: overwrote PANE_* (PANE_ID=$PANE_ID PANE_SESS=$PANE_SESS PANE_WIN=$PANE_WIN PANE_IDX=$PANE_IDX PANE_PID=$PANE_PID)"
fi

if resolve_tmux_pane "$child_pid" "sess:0.1"; then
  fail "resolve_tmux_pane: accepted non-%N field 'sess:0.1'"
else
  ok "resolve_tmux_pane: rejects 'sess:0.1'"
fi

if resolve_tmux_pane "$child_pid" "foo."; then
  fail "resolve_tmux_pane: accepted empty pane id 'foo.'"
else
  ok "resolve_tmux_pane: rejects 'foo.'"
fi

if resolve_tmux_pane "$child_pid" "s:@0.${pane2}"; then
  fail "resolve_tmux_pane: accepted non-ancestor pane $pane2"
else
  ok "resolve_tmux_pane: rejects non-ancestor pane $pane2"
fi

if [ "$PANE_ID" = "%sentinel" ] && [ "$PANE_SESS" = "keep_sess" ] && [ "$PANE_WIN" = "99" ] && [ "$PANE_IDX" = "99" ] && [ "$PANE_PID" = "999999" ]; then
  ok "resolve_tmux_pane: does not overwrite PANE_* after rejections"
else
  fail "resolve_tmux_pane: overwrote PANE_* after rejections (PANE_ID=$PANE_ID PANE_WIN=$PANE_WIN PANE_IDX=$PANE_IDX)"
fi

# ---------------------------------------------------------------------------
# (c) check_prompt_box_empty synthetic cases
# ---------------------------------------------------------------------------
RULE="────────────────────────────────────────"

if printf '%s\n❯ \n%s\n' "$RULE" "$RULE" | check_prompt_box_empty >/dev/null; then
  ok "check_prompt_box_empty: empty box -> 0"
else
  fail "check_prompt_box_empty: empty box should exit 0"
fi

if printf '%s\n❯ \033[2mTry "fix typecheck errors"\033[0m\n%s\n' "$RULE" "$RULE" | check_prompt_box_empty >/dev/null; then
  ok "check_prompt_box_empty: dim placeholder -> 0"
else
  fail "check_prompt_box_empty: dim placeholder should exit 0"
fi

if printf '%s\n❯ \033[7mT\033[27m\033[90mry "fix typecheck errors"\033[0m\n%s\n' "$RULE" "$RULE" | check_prompt_box_empty >/dev/null; then
  ok "check_prompt_box_empty: cursor + grey placeholder -> 0"
else
  fail "check_prompt_box_empty: cursor + grey placeholder should exit 0"
fi

unsent=""
if unsent=$(printf '%s\n❯ please deploy this\n%s\n' "$RULE" "$RULE" | check_prompt_box_empty); then
  fail "check_prompt_box_empty: real text should exit 1"
else
  if [ "$unsent" = "please deploy this" ]; then
    ok "check_prompt_box_empty: real text -> 1 ('$unsent')"
  else
    fail "check_prompt_box_empty: real text returned unexpected preview '$unsent'"
  fi
fi

# ---------------------------------------------------------------------------
# (d) configured_mcp_sigs drops generic launchers
# ---------------------------------------------------------------------------
mkdir -p "$TMPDIR_TEST/proj"
cat > "$TMPDIR_TEST/.claude.json" <<'JSON'
{
  "mcpServers": {
    "g1": { "command": "npx", "args": ["-y", "@acme/foo"] },
    "g2": { "command": "python3", "args": ["-m", "foo"] },
    "g3": { "command": "node", "args": [] },
    "g4": { "command": "uvx" },
    "g5": { "command": "" },
    "ok1": { "command": "node", "args": ["/srv/my-server.js"] },
    "ok2": { "command": "/usr/local/bin/custom-srv" }
  }
}
JSON
sigs=$(HOME="$TMPDIR_TEST" configured_mcp_sigs "$TMPDIR_TEST/proj" | LC_ALL=C sort)
expected_sigs=$(printf '/usr/local/bin/custom-srv\nnode /srv/my-server.js')
if [ "$sigs" = "$expected_sigs" ]; then
  ok "configured_mcp_sigs: drops generic launchers and keeps specific servers"
else
  fail "configured_mcp_sigs: unexpected output: [$sigs]"
fi

printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
