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
assert_flags "stops at -- before handover prompt" "--allowedTools Bash --model opus" \
  --resume conv-1 --allowedTools Bash --model opus -- "<engine-handover>" --ignored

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

# pi draws the folder into the same border; the words above it are conversation, not a draft.
pi_screen() { printf 'chat text\n%s\nold notice\n%s\nmore chat text\n%s\n%s\n%s\n[model] seat\n10k/1000k\n' "$RULE" "$RULE" "$1" "$2" "$RULE"; }
if pi_screen "${RULE} /some/folder ─" "" | check_pi_prompt_box_empty >/dev/null; then
  ok "check_pi_prompt_box_empty: empty box under a border carrying the folder -> 0"
else
  fail "check_pi_prompt_box_empty: a labelled border's empty box should exit 0"
fi
if got=$(pi_screen "${RULE} /some/folder ─" "half a sentence" | check_pi_prompt_box_empty); then
  fail "check_pi_prompt_box_empty: a draft under a labelled border should exit 1"
elif [ "$got" = "half a sentence" ]; then
  ok "check_pi_prompt_box_empty: a draft under a labelled border is found, not the chat -> 1"
else
  fail "check_pi_prompt_box_empty: a draft under a labelled border was reported as '$got'"
fi
if got=$(pi_screen "── ⠇ Working ${RULE} /some/folder ─" "" | check_pi_prompt_box_empty); then
  fail "check_pi_prompt_box_empty: a working pi with a labelled border should exit 1"
elif [[ "$got" == busy:* ]]; then
  ok "check_pi_prompt_box_empty: a working pi with a labelled border is busy -> 1"
else
  fail "check_pi_prompt_box_empty: a working pi with a labelled border was reported as '$got'"
fi

TITLED="${RULE} my seat ─"
if printf '%s\n❯ \n%s\n' "$TITLED" "$RULE" | check_prompt_box_empty >/dev/null; then
  ok "check_prompt_box_empty: empty box under a rule carrying the session name -> 0"
else
  fail "check_prompt_box_empty: a named session's empty box should exit 0"
fi
if printf '%s\n❯ unsent words\n%s\n' "$TITLED" "$RULE" | check_prompt_box_empty >/dev/null; then
  fail "check_prompt_box_empty: a named session's unsent text should exit 1"
else
  ok "check_prompt_box_empty: unsent text under a rule carrying the session name -> 1"
fi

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

# ---------------------------------------------------------------------------
# (e) check_pi_prompt_box_empty against captured real pi screens
# ---------------------------------------------------------------------------
if check_pi_prompt_box_empty < "$SCRIPT_DIR/testdata/pi-screen-idle.ansi" >/dev/null; then
  ok "check_pi_prompt_box_empty: captured idle pi screen -> 0"
else
  fail "check_pi_prompt_box_empty: captured idle pi screen should exit 0"
fi

pi_draft=""
if pi_draft=$(check_pi_prompt_box_empty < "$SCRIPT_DIR/testdata/pi-screen-draft.ansi"); then
  fail "check_pi_prompt_box_empty: captured draft pi screen should exit 1"
else
  if [[ "$pi_draft" == *"unsent pi draft"* ]]; then
    ok "check_pi_prompt_box_empty: captured draft pi screen -> 1 ('$pi_draft')"
  else
    fail "check_pi_prompt_box_empty: captured draft pi screen returned unexpected '$pi_draft'"
  fi
fi

pi_busy=""
if pi_busy=$(check_pi_prompt_box_empty < "$SCRIPT_DIR/testdata/pi-screen-busy.ansi"); then
  fail "check_pi_prompt_box_empty: captured busy pi screen should exit 1"
else
  if [[ "$pi_busy" == busy:*Working* ]]; then
    ok "check_pi_prompt_box_empty: captured busy pi screen -> 1 ('$pi_busy')"
  else
    fail "check_pi_prompt_box_empty: captured busy pi screen returned unexpected '$pi_busy'"
  fi
fi

if printf 'not a pi screen at all\n' | check_pi_prompt_box_empty >/dev/null; then
  fail "check_pi_prompt_box_empty: unrecognized screen should fail closed"
else
  ok "check_pi_prompt_box_empty: unrecognized screen fails closed -> 1"
fi

# ---------------------------------------------------------------------------
# (f) engine-handover.py selftest
# ---------------------------------------------------------------------------
if /usr/bin/python3 -I "$SCRIPT_DIR/engine-handover.py" selftest >/dev/null; then
  ok "engine-handover.py: selftest"
else
  fail "engine-handover.py: selftest failed"
fi

# ---------------------------------------------------------------------------
# (g) check_pi_pane_ready fails closed on missing/unreadable/null state
# ---------------------------------------------------------------------------
PI_READY_HOME="$TMPDIR_TEST/pi-ready"
mkdir -p "$PI_READY_HOME/.local/share/cp3/by-pi-pid"

run_pi_ready() {
  (
    HOME="$PI_READY_HOME"
    OLD_PID="42424"
    PEER="seat1"
    PANE_ID="%0"
    PANE_LOC="work:0.0"
    tmx() {
      case "$1" in
        display-message) printf '0\n' ;;
        capture-pane) cat "$SCRIPT_DIR/testdata/pi-screen-idle.ansi" ;;
      esac
    }
    check_pi_pane_ready 1 preflight
  ) >/dev/null 2>&1
}

PI_STATE_FILE="$PI_READY_HOME/.local/share/cp3/by-pi-pid/42424"
rm -f "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: missing state file should refuse"
else
  ok "check_pi_pane_ready: missing state file refuses"
fi

printf '{not valid json\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: corrupt state file should refuse"
else
  ok "check_pi_pane_ready: corrupt state file refuses"
fi

printf '{"pid":42424,"claimed":"seat1","busy":null,"draft":false,"has_ui":true}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: busy=null should refuse"
else
  ok "check_pi_pane_ready: busy=null refuses"
fi

printf '{"pid":42424,"claimed":"seat1","busy":false,"draft":null,"has_ui":true}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: draft=null with has_ui=true should refuse"
else
  ok "check_pi_pane_ready: draft=null with has_ui=true refuses"
fi

printf '{"pid":42424,"claimed":"seat1","busy":false,"draft":null}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: draft=null with omitted has_ui should refuse"
else
  ok "check_pi_pane_ready: draft=null with omitted has_ui refuses"
fi

printf '{"pid":42424,"claimed":"seat1","busy":false,"draft":true,"has_ui":true}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  fail "check_pi_pane_ready: draft=true with has_ui=true should refuse"
else
  ok "check_pi_pane_ready: draft=true with has_ui=true refuses"
fi

printf '{"pid":42424,"claimed":"seat1","busy":false,"draft":null,"has_ui":false}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  ok "check_pi_pane_ready: draft=null with has_ui=false allowed"
else
  fail "check_pi_pane_ready: draft=null with has_ui=false should pass state check"
fi

printf '{"pid":42424,"claimed":"seat1","busy":false,"draft":false,"has_ui":true}\n' > "$PI_STATE_FILE"
if run_pi_ready; then
  ok "check_pi_pane_ready: busy=false draft=false has_ui=true -> 0"
else
  fail "check_pi_pane_ready: busy=false draft=false has_ui=true should pass"
fi

# ---------------------------------------------------------------------------
# (h) find_running_helpers ignores cp3 mcp even under narrow COLUMNS=40
# ---------------------------------------------------------------------------
LONG_MCP_DIR="$TMPDIR_TEST/very-long-directory-name-for-ps-truncation-check"
mkdir -p "$LONG_MCP_DIR"
cat > "$LONG_MCP_DIR/cp3" <<'EOF'
#!/usr/bin/python3 -I
import time
time.sleep(30)
EOF
chmod +x "$LONG_MCP_DIR/cp3"
bash -c '"$1" mcp; true' _ "$LONG_MCP_DIR/cp3" &
HELPER_PARENT=$!
for _ in $(seq 1 20); do
  ps -eww -o ppid=,args= | awk -v p="$HELPER_PARENT" '$1 == p { found=1 } END { exit !found }' && break
  sleep 0.1
done
helpers_narrow=$(COLUMNS=40 HOME="$TMPDIR_TEST" find_running_helpers "$HELPER_PARENT" "$TMPDIR_TEST" claude || true)
pkill -P "$HELPER_PARENT" 2>/dev/null || true
kill -TERM "$HELPER_PARENT" 2>/dev/null || true
wait "$HELPER_PARENT" 2>/dev/null || true
if [ -z "$helpers_narrow" ]; then
  ok "find_running_helpers: recognizes long-path cp3 mcp under COLUMNS=40"
else
  fail "find_running_helpers: truncated cp3 mcp under COLUMNS=40: $helpers_narrow"
fi

printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
