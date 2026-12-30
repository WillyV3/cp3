#!/usr/bin/env bash
# peer-roll.sh [--dry-run] [--to pi|claude] <peer-name>
#
# Without --to:
#   Rolls ONE named cp3 peer (a Claude Code session in a tmux pane) onto a newly
#   updated Claude plugin, keeping its conversation and cp3 name. Refuses if the
#   peer is busy, dirty, remote, non-claude, or has running helper processes.
#
# With --to pi|claude (or via the two-line wrapper `scripts/swap <peer> pi|claude`):
#   Replaces the coding agent running in that peer's tmux pane (Claude Code <-> pi)
#   while keeping the cp3 name, pane, waiting mail, and conversation continuity.
#   Uses a `cp3 register` placeholder to hold the name across the handoff, builds
#   a bounded handover delta via scripts/engine-handover.py, and persists seat
#   metadata in saved-peers.json via `cp3 seat` only after confirm succeeds.
#   A dirty git tree is not a reason to refuse and ROLL_UPDATE is not required.
#
# Why argument-building is replicated from cmd/cp3/restore.go instead of calling
# `cp3 save` / `cp3 restore`: `cmdSave` and `cmdRestore` have no single-peer or
# single-pane selector (restore only accepts `-n` and operates on every stopped
# entry in saved-peers.json, and both hardcode bare `tmux` without socket flags).
#
# Required env (when --to is omitted):
#   ROLL_UPDATE   Shell command to update the plugin (no default), e.g.:
#                 "claude plugin marketplace update pi-subagent && claude plugin update pi@pi-subagent"
# Optional env:
#   ROLL_TMUX     Extra tmux server flags (e.g. "-L rollscratch"); default empty.
#                 Start a scratch server with -f /dev/null (tmux -L rollscratch -f /dev/null
#                 new-session ...): a server that loads the owner's tmux.conf leaks a
#                 tmux-autoreload bash + entr pair when it dies.
#   ROLL_PLUGIN   Plugin name to display from `claude plugin list` in step 4
#                 (default: parsed from ROLL_UPDATE, else pi@pi-subagent).
#   ROLL_CP3      Path to cp3 binary (default: resolved from PATH).
#   CP3_PI_ARGS   Extra arguments passed to `pi` (overrides ~/.config/cp3/pi-args).
#   CP3_CLAUDE_TO_PI
#                 Path to the Claude-to-pi converter binary (default: `claude-to-pi` on PATH).
#
# Rolling a peer on another machine (manual):
#   This script only rolls peers on the local machine. For a peer on another
#   machine, run these steps on that machine:
#   1. Confirm the peer is idle with an empty prompt box and a clean git tree.
#   2. Run once:
#        claude plugin marketplace update pi-subagent && claude plugin update pi@pi-subagent
#   3. In the peer's pane, run /exit and note the conversation id from the
#      "Resume this session with" line Claude prints on exit, then relaunch:
#        cp3 run --as <name> --resume <conversation id> <its original flags>
#   4. Confirm with `cp3 peers --json` (name up, new pid) and `claude plugin list`.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
DRY_RUN=0
TO_ENGINE=""
PEER=""

usage() {
  cat <<'EOF'
usage: peer-roll.sh [--dry-run] [--to pi|claude] <peer-name>
       swap <peer-name> pi|claude [--dry-run]

Required environment (without --to):
  ROLL_UPDATE       Command to update the plugin (no default).
Optional environment:
  ROLL_TMUX         tmux server flags, e.g. "-L rollscratch" (default: default server).
  ROLL_PLUGIN       Plugin id for step 4 `claude plugin list` check (without --to).
  ROLL_CP3          Path to cp3 binary (default: resolved from PATH).
  CP3_PI_ARGS       Extra flags for pi (overrides ~/.config/cp3/pi-args).
  CP3_CLAUDE_TO_PI  Converter for first move to pi (default: `claude-to-pi` on PATH).
EOF
}

if [ "${PEER_ROLL_LIB:-0}" != "1" ]; then
  while [ $# -gt 0 ]; do
    case "$1" in
      --dry-run|-n)
        DRY_RUN=1
        shift
        ;;
      --to)
        if [ $# -lt 2 ]; then
          echo "peer-roll: --to requires an argument (pi or claude)" >&2
          usage >&2
          exit 2
        fi
        TO_ENGINE="$2"
        shift 2
        ;;
      --to=*)
        TO_ENGINE="${1#*=}"
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      -*)
        echo "peer-roll: unknown option: $1" >&2
        usage >&2
        exit 2
        ;;
      *)
        if [ -n "$PEER" ]; then
          echo "peer-roll: unexpected extra argument: $1" >&2
          usage >&2
          exit 2
        fi
        PEER="$1"
        shift
        ;;
    esac
  done

  if [ -z "$PEER" ]; then
    usage >&2
    exit 2
  fi

  if [ -n "$TO_ENGINE" ] && [ "$TO_ENGINE" != "pi" ] && [ "$TO_ENGINE" != "claude" ]; then
    echo "peer-roll: --to must be 'pi' or 'claude', got '$TO_ENGINE'" >&2
    usage >&2
    exit 2
  fi

  CP3_CMD="${ROLL_CP3:-$(command -v cp3 || true)}"
  if [ -z "$CP3_CMD" ] || [ ! -x "$CP3_CMD" ]; then
    echo "step 1 [preflight]: REFUSED — cp3 binary not found on PATH" >&2
    exit 1
  fi
  for dep in jq tmux ps awk /usr/bin/python3; do
    if ! command -v "$dep" >/dev/null 2>&1; then
      echo "step 1 [preflight]: REFUSED — required tool '$dep' not found on PATH" >&2
      exit 1
    fi
  done
fi

tmx() {
  if [ -n "${ROLL_TMUX:-}" ]; then
    local -a opts=()
    read -r -a opts <<< "$ROLL_TMUX"
    env -u TMUX -u TMUX_PANE tmux "${opts[@]}" "$@"
  else
    tmux "$@"
  fi
}

die_step() {
  local step=$1 tag=$2 msg=$3
  printf 'step %s [%s]: %s\n' "$step" "$tag" "$msg" >&2
  exit 1
}

# Walks up to 8 parent hops matching cmd/cp3/restore.go:descendsFrom.
descends_from() {
  local pid=$1 ancestor=$2
  local hop=0 ppid
  while [ "$hop" -lt 8 ]; do
    if [ "$pid" -le 1 ] || [ "$ancestor" -le 1 ]; then
      return 1
    fi
    if [ "$pid" -eq "$ancestor" ]; then
      return 0
    fi
    ppid=$(ps -o ppid= -p "$pid" 2>/dev/null | tr -d '[:space:]') || return 1
    [ -n "$ppid" ] || return 1
    pid=$ppid
    hop=$((hop + 1))
  done
  return 1
}

# Resolves a %N pane id against this tmux server and verifies it is an ancestor
# of pid. Sets: RES_PANE_ID, RES_PANE_SESS, RES_PANE_WIN, RES_PANE_IDX, RES_PANE_PID.
resolve_tmux_pane_id() {
  local pid=$1 candidate=$2
  RES_PANE_ID="" RES_PANE_SESS="" RES_PANE_WIN="" RES_PANE_IDX="" RES_PANE_PID=""
  if [[ ! "$candidate" =~ ^%[0-9]+$ ]]; then
    return 1
  fi
  local out
  out=$(tmx display-message -p -t "$candidate" '#{window_index}:#{pane_index}:#{pane_pid}:#{session_name}' 2>/dev/null) || return 1
  local win rest pane ppid sess
  win="${out%%:*}"; rest="${out#*:}"
  pane="${rest%%:*}"; rest="${rest#*:}"
  ppid="${rest%%:*}"; sess="${rest#*:}"
  if [ -z "$win" ] || [ -z "$pane" ] || [ -z "$ppid" ] || [ -z "$sess" ]; then
    return 1
  fi
  if ! descends_from "$pid" "$ppid"; then
    return 1
  fi
  RES_PANE_ID="$candidate"
  RES_PANE_SESS="$sess"
  RES_PANE_WIN="$win"
  RES_PANE_IDX="$pane"
  RES_PANE_PID="$ppid"
  return 0
}

# Resolves a session file's tmux field ("session:@W.%P") against this tmux server
# and verifies the pane is an ancestor of pid (mirrors restore.go:tmuxPosition).
resolve_tmux_pane() {
  local pid=$1 field=$2
  RES_PANE_ID="" RES_PANE_SESS="" RES_PANE_WIN="" RES_PANE_IDX="" RES_PANE_PID=""
  if [[ "$field" != *.* ]]; then
    return 1
  fi
  resolve_tmux_pane_id "$pid" "${field##*.}"
}

# Finds the live interactive Claude session claiming $peer under ~/.claude/sessions
# and ~/.local/share/cp3/by-claude-pid (mirrors restore.go:liveSessions + collectPeers).
# If $exclude_pid is non-empty, skips that pid. If $require_pane is non-empty,
# requires the session to live inside that pane id on this tmux server.
# Sets: FOUND_PID, FOUND_CONV, FOUND_CWD, FOUND_TMUX, FOUND_MCP_PID, FOUND_PARKED_JOB_ID.
find_live_session() {
  local target_peer=$1 exclude_pid=${2:-} require_pane=${3:-}
  FOUND_PID="" FOUND_CONV="" FOUND_CWD="" FOUND_TMUX="" FOUND_MCP_PID="" FOUND_PARKED_JOB_ID=""
  local sess_dir="$HOME/.claude/sessions"
  local state_dir="$HOME/.local/share/cp3/by-claude-pid"
  local -a matches=()
  local f pid conv cwd kind tmux_field parked_job_id claimed mcp_pid state_file

  shopt -s nullglob
  for f in "$sess_dir"/*.json; do
    IFS=$'\x1f' read -r pid conv cwd kind tmux_field parked_job_id < <(
      jq -r '[(.pid // "" | tostring), (.sessionId // ""), (.cwd // ""), (.kind // ""), (.tmux // ""), (.parkedJobId // "")] | join("\u001f")' "$f" 2>/dev/null || true
    )
    [[ "$pid" =~ ^[0-9]+$ ]] || continue
    [ -n "$exclude_pid" ] && [ "$pid" = "$exclude_pid" ] && continue
    kill -0 "$pid" 2>/dev/null || continue
    if [ -n "$kind" ] && [ "$kind" != "interactive" ]; then
      continue
    fi
    state_file="$state_dir/$pid"
    [ -f "$state_file" ] || continue
    IFS=$'\x1f' read -r claimed mcp_pid < <(
      jq -r '[(.claimed // ""), (.mcpPid // "" | tostring)] | join("\u001f")' "$state_file" 2>/dev/null || true
    )
    [ "$claimed" = "$target_peer" ] || continue
    if [ -n "$require_pane" ]; then
      if [ -n "$tmux_field" ]; then
        resolve_tmux_pane "$pid" "$tmux_field" || continue
        [ "$RES_PANE_ID" = "$require_pane" ] || continue
      else
        local pane_pid
        pane_pid=$(tmx display-message -p -t "$require_pane" '#{pane_pid}' 2>/dev/null || true)
        if [ -z "$pane_pid" ] || ! descends_from "$pid" "$pane_pid"; then
          continue
        fi
      fi
    fi
    matches+=("$pid")
    FOUND_PID="$pid"
    FOUND_CONV="$conv"
    FOUND_CWD="$cwd"
    FOUND_TMUX="$tmux_field"
    FOUND_MCP_PID="$mcp_pid"
    FOUND_PARKED_JOB_ID="$parked_job_id"
  done
  shopt -u nullglob

  if [ "${#matches[@]}" -eq 0 ]; then
    return 1
  fi
  if [ "${#matches[@]}" -gt 1 ]; then
    FOUND_PID="${matches[*]}"
    return 2
  fi
  return 0
}

# Finds the live pi session claiming $peer under ~/.local/share/cp3/by-pi-pid.
# Sets: FOUND_PID, FOUND_PI_SESS, FOUND_PI_ID, FOUND_CWD, FOUND_TMUX_PANE,
#       FOUND_BUSY, FOUND_DRAFT, FOUND_HAS_UI, FOUND_SUB_PID.
find_live_pi_session() {
  local target_peer=$1 exclude_pid=${2:-} require_pane=${3:-}
  FOUND_PID="" FOUND_PI_SESS="" FOUND_PI_ID="" FOUND_CWD="" FOUND_TMUX_PANE=""
  FOUND_BUSY="" FOUND_DRAFT="" FOUND_HAS_UI="" FOUND_SUB_PID=""
  local state_dir="$HOME/.local/share/cp3/by-pi-pid"
  local -a matches=()
  local f base pid claimed sess_file sess_id cwd tmux_pane busy draft has_ui sub_pid

  shopt -s nullglob
  for f in "$state_dir"/*; do
    [ -f "$f" ] || continue
    base=$(basename "$f")
    [[ "$base" =~ ^[0-9]+$ ]] || continue
    IFS=$'\x1f' read -r pid claimed sess_file sess_id cwd tmux_pane busy draft has_ui sub_pid < <(
      jq -r '[
        (.pid // "" | tostring),
        (.claimed // ""),
        (.session_file // ""),
        (.session_id // ""),
        (.cwd // ""),
        (.tmux_pane // ""),
        (if .busy == true then "true" elif .busy == false then "false" else "null" end),
        (if .draft == true then "true" elif .draft == false then "false" else "null" end),
        (if .has_ui == false then "false" else "true" end),
        (.sub_pid // "" | tostring)
      ] | join("\u001f")' "$f" 2>/dev/null || true
    )
    [[ "$pid" =~ ^[0-9]+$ ]] || pid="$base"
    [ "$pid" = "$base" ] || continue
    [ -n "$exclude_pid" ] && [ "$pid" = "$exclude_pid" ] && continue
    kill -0 "$pid" 2>/dev/null || continue
    [ "$claimed" = "$target_peer" ] || continue
    if [ -n "$require_pane" ]; then
      if [ -n "$tmux_pane" ]; then
        resolve_tmux_pane_id "$pid" "$tmux_pane" || continue
        [ "$RES_PANE_ID" = "$require_pane" ] || continue
      else
        local pane_pid
        pane_pid=$(tmx display-message -p -t "$require_pane" '#{pane_pid}' 2>/dev/null || true)
        if [ -z "$pane_pid" ] || ! descends_from "$pid" "$pane_pid"; then
          continue
        fi
      fi
    fi
    matches+=("$pid")
    FOUND_PID="$pid"
    FOUND_PI_SESS="$sess_file"
    FOUND_PI_ID="$sess_id"
    FOUND_CWD="$cwd"
    FOUND_TMUX_PANE="$tmux_pane"
    FOUND_BUSY="$busy"
    FOUND_DRAFT="$draft"
    FOUND_HAS_UI="$has_ui"
    FOUND_SUB_PID="$sub_pid"
  done
  shopt -u nullglob

  if [ "${#matches[@]}" -eq 0 ]; then
    return 1
  fi
  if [ "${#matches[@]}" -gt 1 ]; then
    FOUND_PID="${matches[*]}"
    return 2
  fi
  return 0
}

# Reads argv[1..] of pid (mirrors restore.go:argvOf). Populates ARGV array.
read_argv() {
  local pid=$1
  ARGV=()
  if [ -r "/proc/$pid/cmdline" ]; then
    local arg first=1
    while IFS= read -r -d '' arg || [ -n "$arg" ]; do
      if [ "$first" -eq 1 ]; then
        first=0
        continue
      fi
      ARGV+=("$arg")
    done < "/proc/$pid/cmdline"
  else
    local line
    line=$(ps -ww -o args= -p "$pid" 2>/dev/null) || return 1
    local -a parts=()
    read -r -a parts <<< "$line"
    if [ "${#parts[@]}" -gt 1 ]; then
      ARGV=("${parts[@]:1}")
    fi
  fi
}

is_bool_flag() {
  case "$1" in
    --dangerously-skip-permissions|--chrome|--no-chrome|--verbose|--ide) return 0 ;;
    *) return 1 ;;
  esac
}

# Exact port of cmd/cp3/restore.go:resumeFlags. Populates RESUME_FLAGS array.
filter_resume_flags() {
  RESUME_FLAGS=()
  local prev="" i=0 a next
  while [ "$i" -lt "${#ARGV[@]}" ]; do
    a="${ARGV[$i]}"
    case "$a" in
      --)
        break
        ;;
      --resume|-r|--session-id|--from-pr|--teleport)
        if [ $((i + 1)) -lt "${#ARGV[@]}" ]; then
          next="${ARGV[$((i + 1))]}"
          if [[ "$next" != -* ]]; then
            i=$((i + 1))
          fi
        fi
        prev=""
        ;;
      --continue|-c|--fork-session|--resume=*|-r=*|--session-id=*|--from-pr=*|--teleport=*|--fork-session=*)
        prev=""
        ;;
      -*)
        RESUME_FLAGS+=("$a")
        prev="$a"
        if [[ "$a" == *=* ]] || is_bool_flag "$a"; then
          prev=""
        fi
        ;;
      *)
        if [ -n "$prev" ]; then
          RESUME_FLAGS+=("$a")
          prev=""
        else
          break
        fi
        ;;
    esac
    i=$((i + 1))
  done
}

# Reads pi extra args from CP3_PI_ARGS env, else ~/.config/cp3/pi-args (one line).
# Populates PI_ARGS array.
load_pi_args() {
  PI_ARGS=()
  local raw="${CP3_PI_ARGS:-}"
  if [ -z "$raw" ] && [ -f "$HOME/.config/cp3/pi-args" ]; then
    raw=$(awk 'NF && $0 !~ /^[[:space:]]*#/ { print; exit }' "$HOME/.config/cp3/pi-args" 2>/dev/null || true)
  fi
  [ -n "$raw" ] || return 0
  local tok
  while IFS= read -r -d '' tok; do
    PI_ARGS+=("$tok")
  done < <(/usr/bin/python3 -I -c '
import shlex, sys
for tok in shlex.split(sys.argv[1]):
    sys.stdout.buffer.write(tok.encode("utf-8") + b"\0")
' "$raw")
}

# Collects configured MCP server command signatures (command + first arg) from
# Claude and pi MCP configs so custom MCP servers are recognized.
# Drops empty or generic-launcher-only signatures so unrelated processes are
# never whitelisted.
configured_mcp_sigs() {
  local cwd=$1
  local pi_agent_dir="${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}"
  {
    if [ -f "$HOME/.claude.json" ]; then
      jq -r --arg cwd "$cwd" '
        ((.mcpServers // {}) + (.projects[$cwd].mcpServers // {}))
        | to_entries[] | .value
        | select(.command != null)
        | [ .command, ((.args // [])[0] // "") ] | join(" ")
      ' "$HOME/.claude.json" 2>/dev/null || true
    fi
    local mf
    for mf in "$cwd/.mcp.json" "$pi_agent_dir/mcp.json" "$cwd/.pi/mcp.json"; do
      if [ -f "$mf" ]; then
        jq -r '
          (.mcpServers // {})
          | to_entries[] | .value
          | select(.command != null)
          | [ .command, ((.args // [])[0] // "") ] | join(" ")
        ' "$mf" 2>/dev/null || true
      fi
    done
  } | awk '
    {
      gsub(/^[[:space:]]+|[[:space:]]+$/, "")
      if ($0 == "") next
      n = split($0, a, /[[:space:]]+/)
      base = a[1]
      sub(/^.*\//, "", base)
      base = tolower(base)
      is_launcher = (base ~ /^(npx|npm|node|nodejs|uv|uvx|python[0-9.]*|bun|bunx|deno|env|sh|bash)$/)
      if (is_launcher) {
        if (n == 1) next
        if (a[2] ~ /^-/) next
        if ((base == "npm" && a[2] == "exec") || ((base == "uv" || base == "bun" || base == "deno") && (a[2] == "run" || a[2] == "tool"))) next
      }
      print
    }
  ' | sort -u
}

# Prints unexpected (non-MCP, non-zombie) descendant processes of engine_pid.
# For engine="pi", also allows pi's own `cp3 subscribe` child.
find_running_helpers() {
  local root_pid=$1 cwd=$2 engine=${3:-claude}
  local mcp_sigs
  mcp_sigs=$(configured_mcp_sigs "$cwd")
  ps -eww -o pid=,ppid=,stat=,args= | awk -v root="$root_pid" -v sigs="$mcp_sigs" -v eng="$engine" '
    BEGIN {
      nsigs = split(sigs, sig_arr, "\n")
    }
    function trim(s) {
      sub(/^[ \t]+/, "", s)
      sub(/[ \t]+$/, "", s)
      return s
    }
    function is_expected(cmd,    lc, i, s, tok, base) {
      lc = tolower(cmd)
      # cp3 mcp (claude) or cp3 subscribe (pi)
      if (lc ~ /(^|[ \/])cp3[ \t]+mcp([ \t]|$)/) return 1
      if (eng == "pi" && lc ~ /(^|[ \/])cp3[ \t]+subscribe([ \t]|$)/) return 1
      # binary basename contains mcp (e.g. chrome-devtools-mcp, gcloud-mcp, mcp-server-*)
      split(cmd, toks, /[ \t]+/)
      tok = toks[1]
      sub(/^.*\//, "", tok)
      base = tolower(tok)
      if (base ~ /(^|[-_])mcp($|[-_])/) return 1
      # node/npm/npx/uv/uvx/python/bun/deno running an MCP server
      if (lc ~ /(^|[ \/])(npm[ \t]+exec|npx|node|nodejs|uv|uvx|python[0-9.]*|bun|deno)[ \t]+.*(^|[^a-z0-9])(mcp|modelcontextprotocol)([^a-z0-9]|$)/) return 1
      # configured MCP server signatures
      for (i = 1; i <= nsigs; i++) {
        s = trim(sig_arr[i])
        if (s != "" && index(cmd, s) > 0) return 1
      }
      return 0
    }
    {
      pid = $1 + 0
      ppid = $2 + 0
      stat = $3
      $1 = $2 = $3 = ""
      cmd = trim($0)
      p_stat[pid] = stat
      p_cmd[pid] = cmd
      children[ppid] = children[ppid] " " pid
    }
    END {
      q[1] = root
      head = 1; tail = 1
      while (head <= tail) {
        cur = q[head++]
        n = split(children[cur], ch, " ")
        for (i = 1; i <= n; i++) {
          c = ch[i] + 0
          if (c <= 0) continue
          # Ignore zombies
          if (substr(p_stat[c], 1, 1) == "Z") continue
          # Known MCP / cp3 child: allow it and prune its internal child subtree
          if (is_expected(p_cmd[c])) continue
          short_cmd = p_cmd[c]
          if (length(short_cmd) > 120) short_cmd = substr(short_cmd, 1, 117) "..."
          printf "pid=%d %s\n", c, short_cmd
          q[++tail] = c
        }
      }
    }
  '
}

# Reads an env var from /proc/<pid>/environ if not already set in our env.
proc_env_val() {
  local pid=$1 key=$2
  [ -r "/proc/$pid/environ" ] || return 1
  local entry
  while IFS= read -r -d '' entry; do
    if [[ "$entry" == "${key}="* ]]; then
      printf '%s' "${entry#*=}"
      return 0
    fi
  done < "/proc/$pid/environ"
  return 1
}

# Inspects `tmux capture-pane -p -e` output for the Claude Code input box
# (between the last two horizontal rules, after the `❯` or `>` marker).
# Exits 0 iff the box is empty or contains only a dim/grey placeholder
# suggestion; otherwise prints up to 60 chars of the unsent text and exits 1.
check_prompt_box_empty() {
  /usr/bin/python3 -I -c '
import re, sys

raw = sys.stdin.buffer.read().decode("utf-8", "replace")
lines = raw.splitlines()

ansi_re = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
sgr_re = re.compile(r"\x1b\[([0-9;]*)m")
# A named session draws its name into the top rule: "────── name ─".
rule_re = re.compile(r"^[─━═\-]{10,}(?: \S.{0,120}? [─━═\-]{1,3})?$")

def strip_ansi(s):
    return ansi_re.sub("", s)

rules = [i for i, ln in enumerate(lines) if rule_re.match(strip_ansi(ln).strip())]
if len(rules) < 2:
    print("(could not locate prompt box rules)")
    sys.exit(1)

r1, r2 = rules[-2], rules[-1]
box_lines = lines[r1 + 1 : r2]
if not box_lines:
    print("(empty region between prompt box rules)")
    sys.exit(1)

def apply_sgr(params, dim, rev, grey):
    codes = [int(x) if x else 0 for x in params.split(";")] if params else [0]
    i = 0
    while i < len(codes):
        c = codes[i]
        if c == 0:
            dim = rev = grey = False
        elif c == 2:
            dim = True
        elif c == 22:
            dim = False
        elif c == 7:
            rev = True
        elif c == 27:
            rev = False
        elif c == 90:
            grey = True
        elif c == 39 or (30 <= c <= 37) or (91 <= c <= 97):
            grey = False
        elif c == 38:
            if i + 2 < len(codes) and codes[i + 1] == 5:
                n = codes[i + 2]
                grey = (232 <= n <= 250)
                i += 2
            elif i + 4 < len(codes) and codes[i + 1] == 2:
                r, g, b = codes[i + 2], codes[i + 3], codes[i + 4]
                avg = (r + g + b) / 3.0
                grey = (max(r, g, b) - min(r, g, b) <= 25) and (60 <= avg <= 185)
                i += 4
        i += 1
    return dim, rev, grey

# Track SGR state starting from the top rule line so carried attributes are accurate.
dim = rev = grey = False
for m in sgr_re.finditer(lines[r1]):
    dim, rev, grey = apply_sgr(m.group(1), dim, rev, grey)

marker_found = False
plain_chars = []
vis_styles = []

for idx, ln in enumerate(box_lines):
    pos = 0
    n = len(ln)
    while pos < n:
        if ln[pos] == "\x1b":
            m = sgr_re.match(ln, pos)
            if m:
                dim, rev, grey = apply_sgr(m.group(1), dim, rev, grey)
                pos = m.end()
                continue
            m2 = ansi_re.match(ln, pos)
            if m2:
                pos = m2.end()
                continue
        ch = ln[pos]
        pos += 1
        is_ws = ch.isspace() or ch == "\u00a0"
        if not marker_found:
            if is_ws:
                continue
            if ch in ("❯", ">"):
                marker_found = True
                continue
            preview = re.sub(r"\s+", " ", strip_ansi(" ".join(box_lines))).strip()[:60]
            print(preview or "(unexpected prompt box layout)")
            sys.exit(1)
        plain_chars.append(" " if is_ws else ch)
        if not is_ws:
            vis_styles.append((dim or grey, rev))
    if marker_found and idx + 1 < len(box_lines):
        plain_chars.append(" ")

if not marker_found:
    print("(prompt marker not found in input box)")
    sys.exit(1)

if not vis_styles:
    sys.exit(0)

# Empty only if every visible char is dim/grey, OR (Claude Code placeholder
# format) char 0 is the reverse-video cursor and all remaining visible chars
# (>= 1) are dim/grey. Anything uncertain fails closed.
all_dim = all(dg for dg, _ in vis_styles)
placeholder_with_cursor = (
    len(vis_styles) >= 2
    and vis_styles[0][1]
    and all(dg for dg, _ in vis_styles[1:])
)
if all_dim or placeholder_with_cursor:
    sys.exit(0)

preview = re.sub(r"\s+", " ", "".join(plain_chars)).strip()[:60]
print(preview)
sys.exit(1)
'
}

# Inspects `tmux capture-pane -p -e` output for pi's editor box (between the
# last two horizontal rules, without a `❯` marker, with a 2-6 line footer below).
# Also detects pi's working top-rule (`── ⠇ Working ────...`) and fails closed
# when the layout cannot be recognized.
check_pi_prompt_box_empty() {
  /usr/bin/python3 -I -c '
import re, sys

raw = sys.stdin.buffer.read().decode("utf-8", "replace")
lines = raw.splitlines()

ansi_re = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
sgr_re = re.compile(r"\x1b\[([0-9;]*)m")
# The top editor border may end in a label ("────── ~/project ─"); while pi works it
# starts with a short run and a status ("── ⠇ Working ──────"), label or not.
rule_re = re.compile(r"^[─━═\-]{10,}(?: \S.{0,200}? [─━═\-]{1,3})?$")
busy_rule_re = re.compile(r"^[─━═]{2,9}\s+\S.*\s[─━═]{5,}")

def strip_ansi(s):
    return ansi_re.sub("", s)

plain = [strip_ansi(ln).strip() for ln in lines]
non_empty = [i for i, s in enumerate(plain) if s]

# Busy check on the bottom region: pi replaces the top editor border with
# `── ⠇ Working ──────...` (or similar spinner/status text) while running.
for i in non_empty[-12:]:
    if busy_rule_re.match(plain[i]):
        print("busy: " + plain[i][:60])
        sys.exit(1)

rules = [i for i, s in enumerate(plain) if rule_re.match(s)]
if len(rules) < 2:
    print("(could not locate pi editor rules)")
    sys.exit(1)

r1, r2 = rules[-2], rules[-1]
trailing_non_empty = [i for i in non_empty if i > r2]
if len(trailing_non_empty) == 0 or len(trailing_non_empty) > 8:
    print("(unexpected pi footer layout)")
    sys.exit(1)

box_lines = lines[r1 + 1 : r2]
if not box_lines or len(box_lines) > 20:
    print("(unexpected pi editor height)")
    sys.exit(1)

def apply_sgr(params, dim, rev, grey):
    codes = [int(x) if x else 0 for x in params.split(";")] if params else [0]
    i = 0
    while i < len(codes):
        c = codes[i]
        if c == 0:
            dim = rev = grey = False
        elif c == 2:
            dim = True
        elif c == 22:
            dim = False
        elif c == 7:
            rev = True
        elif c == 27:
            rev = False
        elif c == 90:
            grey = True
        elif c == 39 or (30 <= c <= 37) or (91 <= c <= 97):
            grey = False
        elif c == 38:
            if i + 2 < len(codes) and codes[i + 1] == 5:
                n = codes[i + 2]
                grey = (232 <= n <= 250)
                i += 2
            elif i + 4 < len(codes) and codes[i + 1] == 2:
                r, g, b = codes[i + 2], codes[i + 3], codes[i + 4]
                avg = (r + g + b) / 3.0
                grey = (max(r, g, b) - min(r, g, b) <= 25) and (60 <= avg <= 185)
                i += 4
        i += 1
    return dim, rev, grey

dim = rev = grey = False
for m in sgr_re.finditer(lines[r1]):
    dim, rev, grey = apply_sgr(m.group(1), dim, rev, grey)

plain_chars = []
vis_styles = []
for idx, ln in enumerate(box_lines):
    pos = 0
    n = len(ln)
    while pos < n:
        if ln[pos] == "\x1b":
            m = sgr_re.match(ln, pos)
            if m:
                dim, rev, grey = apply_sgr(m.group(1), dim, rev, grey)
                pos = m.end()
                continue
            m2 = ansi_re.match(ln, pos)
            if m2:
                pos = m2.end()
                continue
        ch = ln[pos]
        pos += 1
        is_ws = ch.isspace() or ch == "\u00a0"
        plain_chars.append(" " if is_ws else ch)
        if not is_ws:
            vis_styles.append((dim or grey, rev))
    if idx + 1 < len(box_lines):
        plain_chars.append(" ")

if not vis_styles:
    sys.exit(0)

if all(dg for dg, _ in vis_styles):
    sys.exit(0)

preview = re.sub(r"\s+", " ", "".join(plain_chars)).strip()[:60]
print(preview)
sys.exit(1)
'
}

# Extracts the updated plugin spec (e.g. pi@pi-subagent) from ROLL_PLUGIN or ROLL_UPDATE.
resolve_plugin_name() {
  if [ -n "${ROLL_PLUGIN:-}" ]; then
    printf '%s' "$ROLL_PLUGIN"
    return 0
  fi
  local spec=""
  spec=$(printf '%s\n' "${ROLL_UPDATE:-}" | grep -oE '[A-Za-z0-9._-]+@[A-Za-z0-9._-]+' | tail -n 1 || true)
  if [ -n "$spec" ]; then
    printf '%s' "$spec"
  else
    printf '%s' "pi@pi-subagent"
  fi
}

# Formats the `claude plugin list` block for one plugin onto a single line.
plugin_list_line() {
  local spec=$1
  if ! command -v claude >/dev/null 2>&1; then
    printf '%s (claude not on PATH)' "$spec"
    return 0
  fi
  local out
  out=$(claude plugin list 2>/dev/null || true)
  local line
  line=$(printf '%s\n' "$out" | awk -v target="$spec" '
    $0 ~ ("❯[ \t]+" target "([ \t]*$)") {
      found = 1
      buf = target
      next
    }
    found {
      if ($0 ~ /^[ \t]*$/ || $0 ~ /❯/) exit
      gsub(/^[ \t]+|[ \t]+$/, "", $0)
      buf = buf " | " $0
    }
    END {
      if (found) print buf
    }
  ')
  if [ -n "$line" ]; then
    printf '%s' "$line"
  else
    printf '%s (not found in claude plugin list)' "$spec"
  fi
}

# Verifies the peer is still up and not 'working' on the cp3 roster.
check_peer_idle() {
  local step=$1 tag=$2
  local peers_json row up state
  peers_json=$("$CP3_CMD" peers --json 2>&1) || \
    die_step "$step" "$tag" "REFUSED — cp3 peers --json failed: $peers_json"
  row=$(jq -c --arg n "$PEER" 'map(select(.name == $n)) | .[0] // empty' <<< "$peers_json" 2>/dev/null || true)
  [ -n "$row" ] || die_step "$step" "$tag" "REFUSED — peer '$PEER' is no longer on the cp3 roster"
  IFS=$'\x1f' read -r up state < <(
    jq -r '[(.up | tostring), (.state // "")] | join("\u001f")' <<< "$row"
  )
  [ "$up" = "true" ] || die_step "$step" "$tag" "REFUSED — peer '$PEER' is not up"
  [ "$state" != "working" ] || die_step "$step" "$tag" "REFUSED — peer '$PEER' cp3 state is 'working'"
}

# Verifies a Claude pane is not in copy-mode, shows no busy markers, and has an empty prompt box.
check_pane_ready() {
  local step=$1 tag=$2
  local in_mode pane_capture pane_tail busy_match busy_trim pane_ansi unsent_text
  in_mode=$(tmx display-message -p -t "$PANE_ID" '#{pane_in_mode}' 2>/dev/null) || \
    die_step "$step" "$tag" "REFUSED — failed to query pane_in_mode for $PANE_ID ($PANE_LOC)"
  if [ "$in_mode" != "0" ]; then
    die_step "$step" "$tag" "REFUSED — pane $PANE_LOC is in copy-mode (pane_in_mode=${in_mode:-unknown})"
  fi

  pane_capture=$(tmx capture-pane -t "$PANE_ID" -p 2>/dev/null) || \
    die_step "$step" "$tag" "REFUSED — failed to capture tmux pane $PANE_ID ($PANE_LOC)"
  pane_tail=$(printf '%s\n' "$pane_capture" | awk '
    NF { lines[++n] = $0 }
    END {
      start = (n > 12 ? n - 11 : 1)
      for (i = start; i <= n; i++) print lines[i]
    }
  ')
  busy_match=$(printf '%s\n' "$pane_tail" | grep -iE 'esc to interrupt|ctrl[+-]c to interrupt|compacting conversation|thinking\.\.\.|thinking…|running…|running\.\.\.|waiting for .* to finish' | head -n 1 || true)
  if [ -n "$busy_match" ]; then
    busy_trim=$(printf '%s' "$busy_match" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
    die_step "$step" "$tag" "REFUSED — pane $PANE_LOC shows busy marker: $busy_trim"
  fi

  pane_ansi=$(tmx capture-pane -t "$PANE_ID" -p -e 2>/dev/null) || \
    die_step "$step" "$tag" "REFUSED — failed to capture ANSI tmux pane $PANE_ID ($PANE_LOC)"
  unsent_text=""
  if ! unsent_text=$(printf '%s\n' "$pane_ansi" | check_prompt_box_empty); then
    die_step "$step" "$tag" "REFUSED — $PEER has unsent text in its prompt box: $unsent_text"
  fi
}

# Verifies a pi pane is not in copy-mode, not busy (state + screen), and has an empty editor.
check_pi_pane_ready() {
  local step=$1 tag=$2
  local state_file="$HOME/.local/share/cp3/by-pi-pid/$OLD_PID"
  if [ ! -f "$state_file" ] || [ ! -r "$state_file" ]; then
    die_step "$step" "$tag" "REFUSED — pi state file '$state_file' is missing or unreadable"
  fi
  local state_fields busy draft has_ui
  state_fields=$(
    jq -r '[
      (if .busy == true then "true" elif .busy == false then "false" else "null" end),
      (if .draft == true then "true" elif .draft == false then "false" else "null" end),
      (if .has_ui == false then "false" else "true" end)
    ] | join("\u001f")' "$state_file" 2>/dev/null
  ) || die_step "$step" "$tag" "REFUSED — failed to parse pi state file '$state_file'"
  [ -n "$state_fields" ] || die_step "$step" "$tag" "REFUSED — pi state file '$state_file' is empty"
  IFS=$'\x1f' read -r busy draft has_ui <<< "$state_fields"
  if [ "$busy" = "true" ]; then
    die_step "$step" "$tag" "REFUSED — pi session pid $OLD_PID reports busy"
  fi
  if [ "$busy" != "false" ]; then
    die_step "$step" "$tag" "REFUSED — pi session pid $OLD_PID has unreadable busy state (${busy:-missing})"
  fi
  if [ "$has_ui" != "false" ]; then
    if [ "$draft" = "true" ]; then
      die_step "$step" "$tag" "REFUSED — $PEER has unsent text in its prompt box"
    fi
    if [ "$draft" != "false" ]; then
      die_step "$step" "$tag" "REFUSED — pi session pid $OLD_PID could not verify empty prompt box (draft=${draft:-missing})"
    fi
  fi

  local in_mode pane_ansi unsent_text
  in_mode=$(tmx display-message -p -t "$PANE_ID" '#{pane_in_mode}' 2>/dev/null) || \
    die_step "$step" "$tag" "REFUSED — failed to query pane_in_mode for $PANE_ID ($PANE_LOC)"
  if [ "$in_mode" != "0" ]; then
    die_step "$step" "$tag" "REFUSED — pane $PANE_LOC is in copy-mode (pane_in_mode=${in_mode:-unknown})"
  fi

  pane_ansi=$(tmx capture-pane -t "$PANE_ID" -p -e 2>/dev/null) || \
    die_step "$step" "$tag" "REFUSED — failed to capture ANSI tmux pane $PANE_ID ($PANE_LOC)"
  unsent_text=""
  if ! unsent_text=$(printf '%s\n' "$pane_ansi" | check_pi_prompt_box_empty); then
    if [[ "$unsent_text" == busy:* ]]; then
      die_step "$step" "$tag" "REFUSED — pane $PANE_LOC shows pi busy marker: ${unsent_text#busy: }"
    fi
    die_step "$step" "$tag" "REFUSED — $PEER has unsent text in its prompt box: $unsent_text"
  fi
}

check_active_pane_ready() {
  local step=$1 tag=$2
  if [ "$OLD_ENGINE" = "pi" ]; then
    check_pi_pane_ready "$step" "$tag"
  else
    check_pane_ready "$step" "$tag"
  fi
}

# Verifies OLD_PID is either the pane's own process or a direct child of a bash/zsh pane shell.
check_pane_parent_relation() {
  local step=$1 tag=$2
  if [ "$OLD_PID" = "$OLD_PANE_PID" ]; then
    return 0
  fi
  local old_ppid pane_comm
  old_ppid=$(ps -o ppid= -p "$OLD_PID" 2>/dev/null | tr -d '[:space:]') || true
  if [ "$old_ppid" != "$OLD_PANE_PID" ]; then
    die_step "$step" "$tag" "REFUSED — pid $OLD_PID parent (${old_ppid:-unknown}) is not pane shell pid $OLD_PANE_PID in $PANE_LOC"
  fi
  pane_comm=$(ps -o comm= -p "$OLD_PANE_PID" 2>/dev/null | tr -d '[:space:]') || true
  pane_comm="${pane_comm#-}"
  pane_comm="${pane_comm##*/}"
  if [ "$pane_comm" != "bash" ] && [ "$pane_comm" != "zsh" ]; then
    die_step "$step" "$tag" "REFUSED — pane $PANE_LOC shell pid $OLD_PANE_PID is '${pane_comm:-unknown}', expected bash or zsh"
  fi
}

if [ "${PEER_ROLL_LIB:-0}" = "1" ]; then
  return 0
fi

# ============================================================================
# CLEANUP TRAP (placeholder, handover file, temp logs)
# ============================================================================
UPDATE_LOG=""
PLACEHOLDER_LOG=""
PLACEHOLDER_PID=""
PLACEHOLDER_HANDED_OFF=0
HANDOVER_FILE=""
OLD_STOPPED=0

cleanup_all() {
  local rc=$?
  if [ -n "${UPDATE_LOG:-}" ]; then
    rm -f "$UPDATE_LOG"
  fi
  if [ -n "${PLACEHOLDER_LOG:-}" ]; then
    rm -f "$PLACEHOLDER_LOG"
  fi
  if [ -n "${PLACEHOLDER_PID:-}" ]; then
    if [ "$PLACEHOLDER_HANDED_OFF" -eq 1 ]; then
      kill -KILL "$PLACEHOLDER_PID" 2>/dev/null || true
    else
      kill -TERM "$PLACEHOLDER_PID" 2>/dev/null || true
      for _ in $(seq 1 25); do
        kill -0 "$PLACEHOLDER_PID" 2>/dev/null || break
        sleep 0.1
      done
      kill -KILL "$PLACEHOLDER_PID" 2>/dev/null || true
    fi
    wait "$PLACEHOLDER_PID" 2>/dev/null || true
    PLACEHOLDER_PID=""
  fi
  if [ -n "${HANDOVER_FILE:-}" ]; then
    rm -f "$HANDOVER_FILE"
  fi
  return "$rc"
}

on_signal() {
  local sig=$1 code=$2
  trap - EXIT INT TERM
  cleanup_all
  if [ "${OLD_STOPPED:-0}" -eq 1 ] && [ -n "${RECOVERY_LINE:-}" ]; then
    printf 'peer-roll: interrupted by %s after stopping %s; recover manually with: %s\n' \
      "$sig" "${OLD_ENGINE:-engine}" "$RECOVERY_LINE" >&2
  fi
  exit "$code"
}
trap cleanup_all EXIT
trap 'on_signal INT 130' INT
trap 'on_signal TERM 143' TERM

# ============================================================================
# STEP 1: PREFLIGHT
# ============================================================================

THIS_MACHINE=$("$CP3_CMD" whoami --json 2>/dev/null | jq -r '.machine // empty' || true)
if [ -z "$THIS_MACHINE" ]; then
  THIS_MACHINE=$(hostname)
fi

PEERS_JSON=$("$CP3_CMD" peers --json 2>&1) || die_step 1 preflight "REFUSED — cp3 peers --json failed: $PEERS_JSON"
PREFLIGHT_UP_NAMES=$(jq -c 'map(select(.up == true) | .name)' <<< "$PEERS_JSON" 2>/dev/null || echo '[]')
PEER_ROW=$(jq -c --arg n "$PEER" 'map(select(.name == $n)) | .[0] // empty' <<< "$PEERS_JSON" 2>/dev/null || true)
[ -n "$PEER_ROW" ] || die_step 1 preflight "REFUSED — peer '$PEER' is not on the cp3 roster"

IFS=$'\x1f' read -r PEER_UP PEER_MACHINE PEER_RUNTIME PEER_STATE PEER_CWD < <(
  jq -r '[(.up | tostring), (.machine // ""), (.runtime // ""), (.state // ""), (.cwd // "")] | join("\u001f")' <<< "$PEER_ROW"
)

[ "$PEER_UP" = "true" ] || die_step 1 preflight "REFUSED — peer '$PEER' is not up"
[ "$PEER_MACHINE" = "$THIS_MACHINE" ] || die_step 1 preflight "REFUSED — peer '$PEER' is on '$PEER_MACHINE', not this machine ('$THIS_MACHINE')"
[ "$PEER_STATE" != "working" ] || die_step 1 preflight "REFUSED — peer '$PEER' cp3 state is 'working'"

OLD_ENGINE=""
TARGET_ENGINE=""
if [ -z "$TO_ENGINE" ]; then
  [ "$PEER_RUNTIME" = "claude" ] || die_step 1 preflight "REFUSED — peer '$PEER' runtime is '${PEER_RUNTIME:-none}', expected 'claude'"
  OLD_ENGINE="claude"
  TARGET_ENGINE="claude"
else
  if [ "$PEER_RUNTIME" = "$TO_ENGINE" ]; then
    die_step 1 preflight "REFUSED — peer '$PEER' is already running '$TO_ENGINE'"
  fi
  if [ "$TO_ENGINE" = "pi" ]; then
    [ "$PEER_RUNTIME" = "claude" ] || die_step 1 preflight "REFUSED — peer '$PEER' runtime is '${PEER_RUNTIME:-none}', expected 'claude'"
    OLD_ENGINE="claude"
  else
    [ "$PEER_RUNTIME" = "pi" ] || die_step 1 preflight "REFUSED — peer '$PEER' runtime is '${PEER_RUNTIME:-none}', expected 'pi'"
    OLD_ENGINE="pi"
  fi
  TARGET_ENGINE="$TO_ENGINE"
fi

HANDOVER_PY="$SCRIPT_DIR/engine-handover.py"
if [ -n "$TO_ENGINE" ] && [ ! -f "$HANDOVER_PY" ]; then
  die_step 1 preflight "REFUSED — handover script not found at '$HANDOVER_PY'"
fi

SEAT_JSON=""
if [ -n "$TO_ENGINE" ]; then
  SEAT_JSON=$("$CP3_CMD" seat "$PEER" 2>/dev/null || true)
fi

OLD_PID=""
CONV_ID=""
SEAT_CWD=""
OLD_SUB_PID=""
OLD_PI_SESS=""
REC_PI_SESS=""
REC_CLAUDE_SEEN=""
REC_PI_SEEN=""
NEED_CONVERT=0
CONVERTER=""
CLAUDE_TRANSCRIPT=""
RESUME_FLAGS=()
PI_ARGS=()

if [ -n "$SEAT_JSON" ]; then
  IFS=$'\x1f' read -r REC_PI_SESS REC_CLAUDE_SEEN REC_PI_SEEN < <(
    jq -r '[(.pi_session // ""), (.claude_seen // ""), (.pi_seen // "")] | join("\u001f")' <<< "$SEAT_JSON" 2>/dev/null || true
  )
fi

if [ "$OLD_ENGINE" = "claude" ]; then
  rc=0
  find_live_session "$PEER" "" "" || rc=$?
  if [ "$rc" -eq 1 ]; then
    die_step 1 preflight "REFUSED — no live interactive Claude session file claiming '$PEER' under $HOME/.claude/sessions"
  elif [ "$rc" -eq 2 ]; then
    die_step 1 preflight "REFUSED — multiple live Claude sessions claim '$PEER' (pids: $FOUND_PID)"
  fi

  OLD_PID="$FOUND_PID"
  CONV_ID="$FOUND_CONV"
  SEAT_CWD="${FOUND_CWD:-$PEER_CWD}"
  CLAUDE_TMUX="$FOUND_TMUX"
  OLD_SUB_PID="$FOUND_MCP_PID"

  [ -z "$FOUND_PARKED_JOB_ID" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has parkedJobId '$FOUND_PARKED_JOB_ID'"
  [ -n "$CONV_ID" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has no conversation id"
  [ -d "$SEAT_CWD" ] || die_step 1 preflight "REFUSED — cwd '$SEAT_CWD' does not exist"
  [ -n "$CLAUDE_TMUX" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has no tmux pane recorded"

  resolve_tmux_pane "$OLD_PID" "$CLAUDE_TMUX" || \
    die_step 1 preflight "REFUSED — pane from '$CLAUDE_TMUX' does not hold pid $OLD_PID on tmux server (${ROLL_TMUX:-default})"
else
  rc=0
  find_live_pi_session "$PEER" "" "" || rc=$?
  if [ "$rc" -eq 1 ]; then
    die_step 1 preflight "REFUSED — no live pi session claiming '$PEER' under $HOME/.local/share/cp3/by-pi-pid"
  elif [ "$rc" -eq 2 ]; then
    die_step 1 preflight "REFUSED — multiple live pi sessions claim '$PEER' (pids: $FOUND_PID)"
  fi

  OLD_PID="$FOUND_PID"
  OLD_PI_SESS="$FOUND_PI_SESS"
  SEAT_CWD="${FOUND_CWD:-$PEER_CWD}"
  PI_TMUX_PANE="$FOUND_TMUX_PANE"
  OLD_SUB_PID="$FOUND_SUB_PID"

  [ "$FOUND_BUSY" != "true" ] || die_step 1 preflight "REFUSED — pi session pid $OLD_PID reports busy"
  [ "$FOUND_BUSY" = "false" ] || die_step 1 preflight "REFUSED — pi session pid $OLD_PID has unreadable busy state (${FOUND_BUSY:-missing})"
  if [ "$FOUND_HAS_UI" != "false" ]; then
    [ "$FOUND_DRAFT" != "true" ] || die_step 1 preflight "REFUSED — $PEER has unsent text in its prompt box"
    [ "$FOUND_DRAFT" = "false" ] || die_step 1 preflight "REFUSED — pi session pid $OLD_PID could not verify empty prompt box (draft=${FOUND_DRAFT:-missing})"
  fi
  [ -d "$SEAT_CWD" ] || die_step 1 preflight "REFUSED — cwd '$SEAT_CWD' does not exist"
  [ -n "$PI_TMUX_PANE" ] || die_step 1 preflight "REFUSED — pi session pid $OLD_PID has no tmux pane recorded"

  resolve_tmux_pane_id "$OLD_PID" "$PI_TMUX_PANE" || \
    die_step 1 preflight "REFUSED — pane '$PI_TMUX_PANE' does not hold pid $OLD_PID on tmux server (${ROLL_TMUX:-default})"

  [ -n "$SEAT_JSON" ] || die_step 1 preflight "REFUSED — no seat record for '$PEER' in saved-peers.json (need Claude conversation id)"
  CONV_ID=$(jq -r '.id // ""' <<< "$SEAT_JSON")
  [ -n "$CONV_ID" ] || die_step 1 preflight "REFUSED — seat '$PEER' has no Claude conversation id in saved-peers.json"
  ARGV=()
  while IFS= read -r -d '' fl; do
    ARGV+=("$fl")
  done < <(jq -j '(.flags // [])[] | . + "\u0000"' <<< "$SEAT_JSON" 2>/dev/null || true)
  filter_resume_flags
fi

PANE_ID="$RES_PANE_ID"
PANE_SESS="$RES_PANE_SESS"
PANE_WIN="$RES_PANE_WIN"
PANE_IDX="$RES_PANE_IDX"
PANE_PID="$RES_PANE_PID"
PANE_LOC="${PANE_SESS}:${PANE_WIN}.${PANE_IDX}"
OLD_PANE_PID="$PANE_PID"

check_pane_parent_relation 1 preflight
check_active_pane_ready 1 preflight

# Check git working tree only on plugin-roll (not --to swap).
if [ -z "$TO_ENGINE" ]; then
  if git -C "$SEAT_CWD" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    GIT_DIRTY=$(git -C "$SEAT_CWD" status --porcelain 2>/dev/null || true)
    if [ -n "$GIT_DIRTY" ]; then
      DIRTY_COUNT=$(printf '%s\n' "$GIT_DIRTY" | wc -l | tr -d '[:space:]')
      DIRTY_SAMPLE=$(awk 'NR <= 3 { out = (NR == 1 ? $0 : out "; " $0) } END { print out }' <<< "$GIT_DIRTY")
      die_step 1 preflight "REFUSED — git working tree in '$SEAT_CWD' is dirty ($DIRTY_COUNT change(s): $DIRTY_SAMPLE)"
    fi
  fi
fi

# Check descendant processes of engine pid: refuse unexpected helper processes.
HELPERS=$(find_running_helpers "$OLD_PID" "$SEAT_CWD" "$OLD_ENGINE")
if [ -n "$HELPERS" ]; then
  HELPERS_ONE_LINE=$(printf '%s\n' "$HELPERS" | paste -sd '; ' -)
  die_step 1 preflight "REFUSED — running helper process(es) under pid $OLD_PID: $HELPERS_ONE_LINE"
fi

# Capture Claude argv/flags when coming from Claude.
if [ "$OLD_ENGINE" = "claude" ]; then
  read_argv "$OLD_PID" || die_step 1 preflight "REFUSED — could not read argv of pid $OLD_PID"
  filter_resume_flags
fi

# Verify Claude transcript exists.
shopt -s nullglob
TRANSCRIPTS=("$HOME/.claude/projects"/*/"${CONV_ID}.jsonl")
shopt -u nullglob
if [ "${#TRANSCRIPTS[@]}" -eq 0 ]; then
  die_step 1 preflight "REFUSED — no transcript file found for conversation '$CONV_ID' under $HOME/.claude/projects/*/"
fi
CLAUDE_TRANSCRIPT="${TRANSCRIPTS[0]}"

if [ "$TARGET_ENGINE" = "pi" ]; then
  command -v pi >/dev/null 2>&1 || die_step 1 preflight "REFUSED — pi binary not found on PATH"
  load_pi_args
  if [ -z "$REC_PI_SESS" ] || [ ! -f "$REC_PI_SESS" ]; then
    NEED_CONVERT=1
    if [ -n "${CP3_CLAUDE_TO_PI:-}" ]; then
      if [ -x "$CP3_CLAUDE_TO_PI" ]; then
        CONVERTER="$CP3_CLAUDE_TO_PI"
      else
        CONVERTER=$(command -v "$CP3_CLAUDE_TO_PI" || true)
      fi
    else
      CONVERTER=$(command -v claude-to-pi || true)
    fi
    if [ -z "$CONVERTER" ] || [ ! -x "$CONVERTER" ]; then
      die_step 1 preflight "REFUSED — no Claude-to-pi converter found (set CP3_CLAUDE_TO_PI or put claude-to-pi on PATH)"
    fi
  fi
elif [ "$OLD_ENGINE" = "pi" ]; then
  command -v claude >/dev/null 2>&1 || die_step 1 preflight "REFUSED — claude binary not found on PATH"
  load_pi_args
fi

# Collect broker env overrides for the respawn-pane path.
ENV_FLAGS=()
for ev in NATS_URL NATS_TOKEN NATS_TOKEN_FILE NATS_CREDS; do
  val="${!ev:-}"
  if [ -z "$val" ]; then
    val=$(proc_env_val "$OLD_PID" "$ev" || true)
  fi
  if [ -n "$val" ]; then
    ENV_FLAGS+=(-e "${ev}=${val}")
  fi
done

RUN_ARGS=("run" "--as" "$PEER" "--resume" "$CONV_ID")
if [ "${#RESUME_FLAGS[@]}" -gt 0 ]; then
  RUN_ARGS+=("${RESUME_FLAGS[@]}")
fi

printf -v QUOTED_CWD '%q' "$SEAT_CWD"
printf -v QUOTED_PEER '%q' "$PEER"
printf -v QUOTED_CONV '%q' "$CONV_ID"

build_claude_cmd() {
  local ho_file=${1:-}
  local -a words=("$CP3_CMD" "${RUN_ARGS[@]}")
  local out
  printf -v out '%q ' "${words[@]}"
  out="${out% }"
  if [ -n "$ho_file" ]; then
    local qho
    printf -v qho '%q' "$ho_file"
    out="${out} -- \"\$(cat ${qho})\""
  fi
  if [ -n "$TO_ENGINE" ]; then
    printf 'cd %s && env -u CLAUDE_SESSION_ID -u CP3_RELOADED %s' "$QUOTED_CWD" "$out"
  else
    printf 'cd %s && %s' "$QUOTED_CWD" "$out"
  fi
}

build_pi_cmd() {
  local sess_file=$1 ho_file=${2:-}
  local -a words=("pi")
  if [ -n "$sess_file" ]; then
    words+=("--session" "$sess_file")
  fi
  if [ "${#PI_ARGS[@]}" -gt 0 ]; then
    words+=("${PI_ARGS[@]}")
  fi
  local out
  printf -v out '%q ' "${words[@]}"
  out="${out% }"
  if [ -n "$ho_file" ]; then
    local qho
    printf -v qho '%q' "$ho_file"
    out="${out} -- \"\$(cat ${qho})\""
  fi
  printf 'cd %s && CLAUDE_PEERS_AGENT=%s CP3_SESSION=%s %s' "$QUOTED_CWD" "$QUOTED_PEER" "$QUOTED_CONV" "$out"
}

if [ "$OLD_ENGINE" = "claude" ]; then
  RECOVERY_LINE=$(build_claude_cmd "")
else
  RECOVERY_LINE=$(build_pi_cmd "$OLD_PI_SESS" "")
fi

PLUGIN_SPEC=$(resolve_plugin_name)

printf 'step 1 [preflight]: ok — %s (engine=%s->%s, pid=%s, pane=%s [%s], conv=%s, cwd=%s)\n' \
  "$PEER" "$OLD_ENGINE" "$TARGET_ENGINE" "$OLD_PID" "$PANE_LOC" "$PANE_ID" "${CONV_ID:0:8}" "$SEAT_CWD"

# ============================================================================
# STEP 2: UPDATE (plugin roll) OR PREPARE HANDOVER (engine swap)
# ============================================================================

TARGET_PI_SESS="$REC_PI_SESS"
NEW_CLAUDE_SEEN="$REC_CLAUDE_SEEN"
NEW_PI_SEEN="$REC_PI_SEEN"
HAS_HANDOVER="false"
SRC_TRANSCRIPT=""
EXPECTED_SRC_MARK=""

if [ -z "$TO_ENGINE" ]; then
  if [ -z "${ROLL_UPDATE:-}" ]; then
    die_step 2 update "FAILED — ROLL_UPDATE env var is required (no default)"
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    printf 'step 2 [dry-run]: would run ROLL_UPDATE: %s\n' "$ROLL_UPDATE"
    printf 'step 3 [dry-run]: would stop pid %s and relaunch in pane %s (%s): %s %s\n' \
      "$OLD_PID" "$PANE_LOC" "$PANE_ID" "$CP3_CMD" "${RUN_ARGS[*]}"
    printf 'step 4 [dry-run]: would wait for %s (--timeout 60s), verify pid != %s, conv == %s, and check plugin %s\n' \
      "$PEER" "$OLD_PID" "$CONV_ID" "$PLUGIN_SPEC"
    exit 0
  fi
  UPDATE_LOG=$(mktemp /tmp/peer-roll-update.XXXXXX)
  if ! bash -c "$ROLL_UPDATE" >"$UPDATE_LOG" 2>&1; then
    UPDATE_ERR=$(tail -n 10 "$UPDATE_LOG" | paste -sd ' | ' -)
    die_step 2 update "FAILED — ROLL_UPDATE exited non-zero: ${UPDATE_ERR:-no output}"
  fi
  printf 'step 2 [update]: ok — ran ROLL_UPDATE (%s)\n' "$ROLL_UPDATE"
else
  if [ "$DRY_RUN" -eq 1 ]; then
    if [ "$TARGET_ENGINE" = "pi" ]; then
      if [ "$NEED_CONVERT" -eq 1 ]; then
        printf 'step 2 [dry-run]: would convert %s via %s for cwd %s\n' "$CLAUDE_TRANSCRIPT" "$CONVERTER" "$SEAT_CWD"
        dry_cmd=$(build_pi_cmd "<converted-pi-session>" "")
      else
        printf 'step 2 [dry-run]: would compute claude->pi handover from %s (seen=%s)\n' "$CLAUDE_TRANSCRIPT" "${REC_CLAUDE_SEEN:-none}"
        dry_cmd=$(build_pi_cmd "$REC_PI_SESS" "<handover-file>")
      fi
      printf 'step 3 [dry-run]: would stop pid %s, hold name with placeholder, and launch in pane %s (%s): %s\n' \
        "$OLD_PID" "$PANE_LOC" "$PANE_ID" "$dry_cmd"
      printf 'step 4 [dry-run]: would confirm %s up (runtime=pi, pid!=%s) and record seat in saved-peers.json\n' \
        "$PEER" "$OLD_PID"
    else
      local_seen="$REC_PI_SEEN"
      if [ "$OLD_PI_SESS" != "$REC_PI_SESS" ]; then
        local_seen="(full branch — pi session changed)"
      fi
      printf 'step 2 [dry-run]: would compute pi->claude handover from %s (seen=%s)\n' "${OLD_PI_SESS:-none}" "${local_seen:-none}"
      dry_cmd=$(build_claude_cmd "<handover-file>")
      printf 'step 3 [dry-run]: would stop pid %s, hold name with placeholder, and launch in pane %s (%s): %s\n' \
        "$OLD_PID" "$PANE_LOC" "$PANE_ID" "$dry_cmd"
      printf 'step 4 [dry-run]: would confirm %s up (runtime=claude, pid!=%s, conv=%s) and record seat in saved-peers.json\n' \
        "$PEER" "$OLD_PID" "$CONV_ID"
    fi
    exit 0
  fi

  if [ "$TARGET_ENGINE" = "pi" ] && [ "$NEED_CONVERT" -eq 1 ]; then
    TARGET_PI_SESS=$("$CONVERTER" "$CLAUDE_TRANSCRIPT" "$SEAT_CWD") || \
      die_step 2 prepare "FAILED — converter '$CONVERTER' exited non-zero"
    TARGET_PI_SESS=$(printf '%s' "$TARGET_PI_SESS" | tail -n 1 | tr -d '\r')
    if [ -z "$TARGET_PI_SESS" ] || [ ! -f "$TARGET_PI_SESS" ]; then
      die_step 2 prepare "FAILED — converter '$CONVERTER' did not produce a pi session file (got '${TARGET_PI_SESS:-empty}')"
    fi
    NEW_CLAUDE_SEEN=$(/usr/bin/python3 -I "$HANDOVER_PY" last-mark --from claude --transcript "$CLAUDE_TRANSCRIPT") || \
      die_step 2 prepare "FAILED — could not read last Claude mark from '$CLAUDE_TRANSCRIPT'"
    NEW_PI_SEEN=$(/usr/bin/python3 -I "$HANDOVER_PY" last-mark --from pi --transcript "$TARGET_PI_SESS") || \
      die_step 2 prepare "FAILED — could not read last pi mark from '$TARGET_PI_SESS'"
    SRC_TRANSCRIPT="$CLAUDE_TRANSCRIPT"
    EXPECTED_SRC_MARK="$NEW_CLAUDE_SEEN"
    printf 'step 2 [prepare]: ok — converted to %s (claude_seen=%s, pi_seen=%s)\n' \
      "$TARGET_PI_SESS" "${NEW_CLAUDE_SEEN:-none}" "${NEW_PI_SEEN:-none}"
  else
    mkdir -p -m 0700 "$HOME/.local/share/cp3/handover"
    HANDOVER_FILE="$HOME/.local/share/cp3/handover/${PEER}.$$.txt"
    if [ "$OLD_ENGINE" = "claude" ]; then
      SRC_TRANSCRIPT="$CLAUDE_TRANSCRIPT"
      SEEN_ARG="$REC_CLAUDE_SEEN"
    else
      TARGET_PI_SESS="$OLD_PI_SESS"
      SRC_TRANSCRIPT="$OLD_PI_SESS"
      if [ "$OLD_PI_SESS" != "$REC_PI_SESS" ]; then
        SEEN_ARG=""
      else
        SEEN_ARG="$REC_PI_SEEN"
      fi
    fi

    if [ -n "$SRC_TRANSCRIPT" ] && [ -f "$SRC_TRANSCRIPT" ]; then
      ho_meta=$(/usr/bin/python3 -I "$HANDOVER_PY" delta \
        --from "$OLD_ENGINE" --transcript "$SRC_TRANSCRIPT" --seen "$SEEN_ARG" --out "$HANDOVER_FILE") || \
        die_step 2 prepare "FAILED — engine-handover.py failed for '$SRC_TRANSCRIPT'"
      IFS=$'\x1f' read -r delta_mark HAS_HANDOVER ho_bytes ho_omitted < <(
        jq -r '[(.new_mark // ""), (.has_handover // false | tostring), (.bytes // 0 | tostring), (.omitted_turns // 0 | tostring)] | join("\u001f")' <<< "$ho_meta"
      )
      if [ "$OLD_ENGINE" = "claude" ]; then
        NEW_CLAUDE_SEEN="$delta_mark"
      else
        NEW_PI_SEEN="$delta_mark"
      fi
      EXPECTED_SRC_MARK="$delta_mark"
      if [ "$HAS_HANDOVER" != "true" ]; then
        rm -f "$HANDOVER_FILE"
        HANDOVER_FILE=""
      fi
      printf 'step 2 [prepare]: ok — handover=%s (bytes=%s, omitted=%s, mark=%s)\n' \
        "$HAS_HANDOVER" "${ho_bytes:-0}" "${ho_omitted:-0}" "${delta_mark:-none}"
    else
      SRC_TRANSCRIPT=""
      HANDOVER_FILE=""
      printf 'step 2 [prepare]: ok — handover=false (no source transcript)\n'
    fi
  fi
fi

if [ "$TARGET_ENGINE" = "pi" ]; then
  LAUNCH_LINE=$(build_pi_cmd "$TARGET_PI_SESS" "$HANDOVER_FILE")
else
  LAUNCH_LINE=$(build_claude_cmd "$HANDOVER_FILE")
fi

# ============================================================================
# STEP 3: STOP OLD ENGINE -> PLACEHOLDER (if --to) -> LAUNCH NEW ENGINE
# ============================================================================

kill -0 "$OLD_PID" 2>/dev/null || \
  die_step 3 restart "REFUSED — old $OLD_ENGINE pid $OLD_PID is no longer running before stop"
check_peer_idle 3 restart
check_active_pane_ready 3 restart
check_pane_parent_relation 3 restart
HELPERS_RECHECK=$(find_running_helpers "$OLD_PID" "$SEAT_CWD" "$OLD_ENGINE")
if [ -n "$HELPERS_RECHECK" ]; then
  HELPERS_ONE_LINE=$(printf '%s\n' "$HELPERS_RECHECK" | paste -sd '; ' -)
  die_step 3 restart "REFUSED — running helper process(es) under pid $OLD_PID: $HELPERS_ONE_LINE"
fi

if [ -n "$TO_ENGINE" ] && [ -n "${SRC_TRANSCRIPT:-}" ]; then
  [ -f "$SRC_TRANSCRIPT" ] || \
    die_step 3 restart "REFUSED — source transcript '$SRC_TRANSCRIPT' disappeared after building handover; nothing stopped"
  cur_src_mark=$(/usr/bin/python3 -I "$HANDOVER_PY" last-mark --from "$OLD_ENGINE" --transcript "$SRC_TRANSCRIPT") || \
    die_step 3 restart "REFUSED — could not re-read last mark from '$SRC_TRANSCRIPT' before stop"
  if [ "$cur_src_mark" != "$EXPECTED_SRC_MARK" ]; then
    die_step 3 restart "REFUSED — source transcript '$SRC_TRANSCRIPT' changed after building handover (mark ${EXPECTED_SRC_MARK:-none} -> ${cur_src_mark:-none}); nothing stopped"
  fi
fi

# Keep the pane alive on exit as a safety net so it cannot be destroyed if the
# pane process exits; a failed set-option is fatal before killing.
SET_REMAIN=0
PREV_REMAIN=$(tmx show-options -pv -t "$PANE_ID" remain-on-exit 2>/dev/null || true)
if [ "$PREV_REMAIN" != "on" ]; then
  tmx set-option -p -t "$PANE_ID" remain-on-exit on 2>/dev/null || \
    die_step 3 restart "REFUSED — failed to set remain-on-exit on pane $PANE_ID ($PANE_LOC)"
  SET_REMAIN=1
fi

printf 'step 3 [restart]: stopping %s pid %s (conv=%s); manual recovery: %s\n' \
  "$OLD_ENGINE" "$OLD_PID" "$CONV_ID" "$RECOVERY_LINE"

# End the old engine cleanly via SIGTERM only; fail loudly if it ignores it.
SIGTERM_WAIT_SECS=15
OLD_STOPPED=1
kill -TERM "$OLD_PID" 2>/dev/null || true
dead=0
for _ in $(seq 1 $((SIGTERM_WAIT_SECS * 5))); do
  if ! kill -0 "$OLD_PID" 2>/dev/null; then
    dead=1
    break
  fi
  sleep 0.2
done
if [ "$dead" -ne 1 ]; then
  OLD_STOPPED=0
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
  die_step 3 restart "FAILED — pid $OLD_PID did not exit on SIGTERM within ${SIGTERM_WAIT_SECS}s"
fi

# Wait briefly for old cp3 mcp / cp3 subscribe to exit and deregister.
if [[ "${OLD_SUB_PID:-}" =~ ^[0-9]+$ ]] && [ "$OLD_SUB_PID" -gt 0 ]; then
  sub_gone=0
  for _ in $(seq 1 25); do
    if ! kill -0 "$OLD_SUB_PID" 2>/dev/null; then
      sub_gone=1
      break
    fi
    sleep 0.2
  done
  if [ "$sub_gone" -ne 1 ]; then
    die_step 3 restart "FAILED — old cp3 child pid $OLD_SUB_PID did not exit after pid $OLD_PID died; recover manually with: $RECOVERY_LINE"
  fi
fi

presence_gone=0
for _ in $(seq 1 25); do
  still_up=$("$CP3_CMD" peers --json 2>/dev/null | jq -r --arg n "$PEER" 'map(select(.name == $n and .up == true)) | length' 2>/dev/null || echo 1)
  if [ "$still_up" = "0" ]; then
    presence_gone=1
    break
  fi
  sleep 0.2
done
if [ "$presence_gone" -ne 1 ]; then
  die_step 3 restart "FAILED — peer '$PEER' presence did not clear from cp3 peers after pid $OLD_PID died; recover manually with: $RECOVERY_LINE"
fi

# On engine swap, immediately hold the peer name with a placeholder sharing the
# Claude conversation id so no rival can claim it during the gap.
if [ -n "$TO_ENGINE" ]; then
  PLACEHOLDER_LOG=$(mktemp /tmp/peer-roll-placeholder.XXXXXX)
  "$CP3_CMD" register --agent "$PEER" --session "$CONV_ID" --cwd "$SEAT_CWD" >"$PLACEHOLDER_LOG" 2>&1 &
  PLACEHOLDER_PID=$!
  ph_ready=0
  for _ in $(seq 1 50); do
    if ! kill -0 "$PLACEHOLDER_PID" 2>/dev/null; then
      break
    fi
    if grep -q '^registered ' "$PLACEHOLDER_LOG" 2>/dev/null; then
      ph_ready=1
      break
    fi
    sleep 0.1
  done
  if [ "$ph_ready" -ne 1 ]; then
    ph_err=$(cat "$PLACEHOLDER_LOG" 2>/dev/null | paste -sd ' | ' -)
    die_step 3 restart "FAILED — placeholder could not hold '$PEER' (${ph_err:-no output}); recover manually with: $RECOVERY_LINE"
  fi
fi

# Inspect the pane: if alive with bash/zsh, relaunch via send-keys to preserve the
# pane's shell; use respawn-pane only when the pane is dead or had no shell.
PANE_DEAD="" PANE_CMD=""
for _ in $(seq 1 10); do
  pane_info=$(tmx display-message -p -t "$PANE_ID" '#{pane_dead}:#{pane_current_command}' 2>/dev/null || true)
  PANE_DEAD="${pane_info%%:*}"
  PANE_CMD="${pane_info#*:}"
  if [ "$PANE_DEAD" = "1" ]; then
    break
  fi
  case "${PANE_CMD#-}" in
    bash|zsh) break ;;
  esac
  sleep 0.2
done

LAUNCH_PATH=""
if [ "$PANE_DEAD" != "1" ] && [[ "${PANE_CMD#-}" =~ ^(bash|zsh)$ ]]; then
  LAUNCH_PATH="send-keys into ${PANE_CMD}"
  tmx send-keys -t "$PANE_ID" -R 2>/dev/null || true
  tmx clear-history -t "$PANE_ID" 2>/dev/null || true
  tmx send-keys -t "$PANE_ID" -l -- "$LAUNCH_LINE" || \
    die_step 3 restart "FAILED — tmux send-keys failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
  tmx send-keys -t "$PANE_ID" Enter || \
    die_step 3 restart "FAILED — tmux send-keys Enter failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
elif [ "$PANE_DEAD" = "1" ] || [ "$OLD_PID" = "$OLD_PANE_PID" ]; then
  LAUNCH_PATH="respawn-pane"
  SH_BIN="${SHELL:-/bin/sh}"
  SH_BASE=$(basename "$SH_BIN")
  RESPAWN_ENV=("${ENV_FLAGS[@]}")
  if [ "$TARGET_ENGINE" = "pi" ]; then
    RESPAWN_ENV+=(-e "CLAUDE_PEERS_AGENT=${PEER}" -e "CP3_SESSION=${CONV_ID}")
    LAUNCH_BIN="pi"
    LAUNCH_ARGS=()
    if [ -n "$TARGET_PI_SESS" ]; then
      LAUNCH_ARGS+=("--session" "$TARGET_PI_SESS")
    fi
    if [ "${#PI_ARGS[@]}" -gt 0 ]; then
      LAUNCH_ARGS+=("${PI_ARGS[@]}")
    fi
  else
    LAUNCH_BIN="$CP3_CMD"
    LAUNCH_ARGS=("${RUN_ARGS[@]}")
  fi

  if [ -n "$HANDOVER_FILE" ]; then
    if [ "$SH_BASE" = "bash" ] || [ "$SH_BASE" = "zsh" ]; then
      # shellcheck disable=SC2016
      tmx respawn-pane -k -t "$PANE_ID" -c "$SEAT_CWD" "${RESPAWN_ENV[@]}" \
        "$SH_BIN" -ic 'unset CLAUDE_SESSION_ID CP3_RELOADED; ho="$1"; shift; cmd="$1"; shift; "$cmd" "$@" -- "$(cat "$ho")"; exec "$SHELL" -i' \
        _ "$HANDOVER_FILE" "$LAUNCH_BIN" "${LAUNCH_ARGS[@]}" || \
        die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
    else
      # shellcheck disable=SC2016
      tmx respawn-pane -k -t "$PANE_ID" -c "$SEAT_CWD" "${RESPAWN_ENV[@]}" \
        /bin/sh -c 'unset CLAUDE_SESSION_ID CP3_RELOADED; ho="$1"; shift; cmd="$1"; shift; "$cmd" "$@" -- "$(cat "$ho")"; exec "${SHELL:-/bin/sh}"' \
        _ "$HANDOVER_FILE" "$LAUNCH_BIN" "${LAUNCH_ARGS[@]}" || \
        die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
    fi
  else
    if [ "$SH_BASE" = "bash" ] || [ "$SH_BASE" = "zsh" ]; then
      # shellcheck disable=SC2016
      tmx respawn-pane -k -t "$PANE_ID" -c "$SEAT_CWD" "${RESPAWN_ENV[@]}" \
        "$SH_BIN" -ic 'unset CLAUDE_SESSION_ID CP3_RELOADED; "$0" "$@"; exec "$SHELL" -i' \
        "$LAUNCH_BIN" "${LAUNCH_ARGS[@]}" || \
        die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
    else
      # shellcheck disable=SC2016
      tmx respawn-pane -k -t "$PANE_ID" -c "$SEAT_CWD" "${RESPAWN_ENV[@]}" \
        /bin/sh -c 'unset CLAUDE_SESSION_ID CP3_RELOADED; "$0" "$@"; exec "${SHELL:-/bin/sh}"' \
        "$LAUNCH_BIN" "${LAUNCH_ARGS[@]}" || \
        die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RECOVERY_LINE"
    fi
  fi
  tmx clear-history -t "$PANE_ID" 2>/dev/null || true
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
else
  die_step 3 restart "FAILED — pane $PANE_LOC is alive running '${PANE_CMD:-unknown}' (not bash/zsh) after pid $OLD_PID exited; recover manually with: $RECOVERY_LINE"
fi

# Auto-answer Claude's dev-channels / folder-trust prompt when launching Claude.
PROMPT_ANSWERED=0
if [ "$TARGET_ENGINE" = "claude" ]; then
  for _ in $(seq 1 40); do
    cur_cmd=$(tmx display-message -p -t "$PANE_ID" '#{pane_current_command}' 2>/dev/null || true)
    cur_cmd="${cur_cmd#-}"
    if [ -n "$cur_cmd" ] && [ "$cur_cmd" != "bash" ] && [ "$cur_cmd" != "zsh" ] && [ "$cur_cmd" != "sh" ]; then
      if tmx capture-pane -t "$PANE_ID" -p 2>/dev/null | grep -qiE 'local development|development channel|trust the files'; then
        tmx send-keys -t "$PANE_ID" 1 Enter
        sleep 0.3
        tmx send-keys -t "$PANE_ID" Enter
        PROMPT_ANSWERED=1
        break
      fi
    fi
    if find_live_session "$PEER" "$OLD_PID" "$PANE_ID" >/dev/null 2>&1; then
      break
    fi
    sleep 0.5
  done
fi

printf 'step 3 [restart]: ok — stopped %s pid %s and launched %s (%s) in %s via %s%s\n' \
  "$OLD_ENGINE" "$OLD_PID" "$PEER" "$TARGET_ENGINE" "$PANE_LOC" "$LAUNCH_PATH" \
  "$([ "$PROMPT_ANSWERED" -eq 1 ] && echo ' (answered prompt)' || true)"

# ============================================================================
# STEP 4: CONFIRM
# ============================================================================

if [ -z "$TO_ENGINE" ]; then
  "$CP3_CMD" peers --wait "$PEER" --timeout 60s >/dev/null 2>&1 || \
    die_step 4 confirm "FAILED — peer '$PEER' did not register within 60s (check pane $PANE_LOC); recover manually with: $RECOVERY_LINE"

  NEW_PID=""
  NEW_CONV=""
  deadline=$(( $(date +%s) + 60 ))
  while [ "$(date +%s)" -le "$deadline" ]; do
    if find_live_session "$PEER" "$OLD_PID" "$PANE_ID" 2>/dev/null; then
      NEW_PID="$FOUND_PID"
      NEW_CONV="$FOUND_CONV"
      break
    fi
    sleep 0.5
  done

  [ -n "$NEW_PID" ] || die_step 4 confirm "FAILED — no new Claude session claiming '$PEER' found in pane $PANE_LOC within 60s; recover manually with: $RECOVERY_LINE"
  [ "$NEW_PID" != "$OLD_PID" ] || die_step 4 confirm "FAILED — new pid ($NEW_PID) equals old pid ($OLD_PID)"
  [ "$NEW_CONV" = "$CONV_ID" ] || die_step 4 confirm "FAILED — resumed conversation '$NEW_CONV' does not match old '$CONV_ID'"

  NEW_ROW=$("$CP3_CMD" peers --json 2>/dev/null | jq -c --arg n "$PEER" 'map(select(.name == $n)) | .[0] // empty')
  [ -n "$NEW_ROW" ] || die_step 4 confirm "FAILED — peer '$PEER' disappeared from cp3 peers --json"
  IFS=$'\x1f' read -r NEW_NAME NEW_VERSION < <(
    jq -r '[(.name // ""), (.version // "-")] | join("\u001f")' <<< "$NEW_ROW"
  )

  PLUGIN_LINE=$(plugin_list_line "$PLUGIN_SPEC")

  OLD_STOPPED=0
  printf 'step 4 [confirm]: ok — name=%s version=%s pid=%s->%s conv=%s plugin="%s"\n' \
    "$NEW_NAME" "$NEW_VERSION" "$OLD_PID" "$NEW_PID" "$NEW_CONV" "$PLUGIN_LINE"
  exit 0
fi

# Engine swap confirm: wait for exact peer name with runtime == TARGET_ENGINE,
# no suffixed twin, and new pid in the same pane on the expected session.
NEW_PID=""
NEW_SESS_ACTUAL=""
start_ts=$(date +%s)
deadline=$(( start_ts + 60 ))

while [ "$(date +%s)" -le "$deadline" ]; do
  roster_now=$("$CP3_CMD" peers --json 2>/dev/null || echo '[]')
  twin=$(jq -r --arg p1 "${PEER}-pi" --arg p2 "${PEER}-claude" --argjson pre "$PREFLIGHT_UP_NAMES" \
    'map(select(.up == true and (.name == $p1 or .name == $p2) and (.name as $nm | ($pre | index($nm)) == null)) | .name) | .[0] // ""' \
    <<< "$roster_now" 2>/dev/null || true)
  if [ -n "$twin" ]; then
    die_step 4 confirm "FAILED — new engine registered under suffixed name '$twin' instead of '$PEER'; recover manually with: $RECOVERY_LINE"
  fi

  rt_ok=$(jq -r --arg n "$PEER" --arg rt "$TARGET_ENGINE" 'map(select(.name == $n and .up == true and .runtime == $rt)) | length' <<< "$roster_now" 2>/dev/null || echo 0)
  if [ "$rt_ok" = "1" ]; then
    if [ "$TARGET_ENGINE" = "pi" ]; then
      if find_live_pi_session "$PEER" "$OLD_PID" "$PANE_ID" 2>/dev/null; then
        NEW_PID="$FOUND_PID"
        NEW_SESS_ACTUAL="$FOUND_PI_SESS"
        break
      fi
    else
      if find_live_session "$PEER" "$OLD_PID" "$PANE_ID" 2>/dev/null; then
        NEW_PID="$FOUND_PID"
        NEW_SESS_ACTUAL="$FOUND_CONV"
        break
      fi
    fi
  fi

  # Fast-fail if the launched process already exited back to an idle shell.
  now_ts=$(date +%s)
  if [ $((now_ts - start_ts)) -ge 4 ]; then
    cur_pane_info=$(tmx display-message -p -t "$PANE_ID" '#{pane_dead}:#{pane_current_command}:#{pane_pid}' 2>/dev/null || true)
    cur_dead="${cur_pane_info%%:*}"; cur_rest="${cur_pane_info#*:}"
    cur_cmd="${cur_rest%%:*}"; cur_ppid="${cur_rest#*:}"
    if [ "$cur_dead" = "1" ]; then
      die_step 4 confirm "FAILED — new $TARGET_ENGINE process exited (pane dead) before confirming '$PEER'; recover manually with: $RECOVERY_LINE"
    fi
    if [[ "${cur_cmd#-}" =~ ^(bash|zsh)$ ]] && [[ "$cur_ppid" =~ ^[0-9]+$ ]]; then
      kids=$(ps -eo pid=,ppid= | awk -v p="$cur_ppid" '$2 == p { print $1 }' || true)
      if [ -z "$kids" ]; then
        die_step 4 confirm "FAILED — new $TARGET_ENGINE process exited before confirming '$PEER'; recover manually with: $RECOVERY_LINE"
      fi
    fi
  fi

  sleep 0.3
done

[ -n "$NEW_PID" ] || die_step 4 confirm "FAILED — $TARGET_ENGINE did not come up as '$PEER' in pane $PANE_LOC within 60s; recover manually with: $RECOVERY_LINE"
[ "$NEW_PID" != "$OLD_PID" ] || die_step 4 confirm "FAILED — new pid ($NEW_PID) equals old pid ($OLD_PID); recover manually with: $RECOVERY_LINE"

if [ "$TARGET_ENGINE" = "pi" ]; then
  if [ -n "$TARGET_PI_SESS" ] && [ -n "$NEW_SESS_ACTUAL" ]; then
    exp_real=$(realpath "$TARGET_PI_SESS" 2>/dev/null || printf '%s' "$TARGET_PI_SESS")
    got_real=$(realpath "$NEW_SESS_ACTUAL" 2>/dev/null || printf '%s' "$NEW_SESS_ACTUAL")
    [ "$got_real" = "$exp_real" ] || die_step 4 confirm "FAILED — pi opened '$NEW_SESS_ACTUAL', expected '$TARGET_PI_SESS'; recover manually with: $RECOVERY_LINE"
  fi
else
  [ "$NEW_SESS_ACTUAL" = "$CONV_ID" ] || die_step 4 confirm "FAILED — resumed Claude conversation '$NEW_SESS_ACTUAL' does not match '$CONV_ID'; recover manually with: $RECOVERY_LINE"
fi

# New engine holds the name under the same session id: kill placeholder with
# SIGKILL (clean exit would release the name) and remove the handover file.
if [ -n "$PLACEHOLDER_PID" ]; then
  PLACEHOLDER_HANDED_OFF=1
  kill -KILL "$PLACEHOLDER_PID" 2>/dev/null || true
  wait "$PLACEHOLDER_PID" 2>/dev/null || true
  PLACEHOLDER_PID=""
fi
if [ -n "$HANDOVER_FILE" ]; then
  rm -f "$HANDOVER_FILE"
  HANDOVER_FILE=""
fi

# Final roster verification: exact name up, matching runtime, no newly-appeared suffixed twin.
roster_final=$("$CP3_CMD" peers --json 2>/dev/null || echo '[]')
final_ok=$(jq -r --arg n "$PEER" --arg rt "$TARGET_ENGINE" 'map(select(.name == $n and .up == true and .runtime == $rt)) | length' <<< "$roster_final")
final_twin=$(jq -r --arg p1 "${PEER}-pi" --arg p2 "${PEER}-claude" --argjson pre "$PREFLIGHT_UP_NAMES" \
  'map(select(.up == true and (.name == $p1 or .name == $p2) and (.name as $nm | ($pre | index($nm)) == null)) | .name) | .[0] // ""' \
  <<< "$roster_final")
[ "$final_ok" = "1" ] && [ -z "$final_twin" ] || \
  die_step 4 confirm "FAILED — post-handoff roster check failed for '$PEER' (ok=$final_ok twin='$final_twin'); recover manually with: $RECOVERY_LINE"

# Persist seat metadata atomically via `cp3 seat --set`.
FLAGS_JSON="[]"
if [ "${#RESUME_FLAGS[@]}" -gt 0 ]; then
  FLAGS_JSON=$(printf '%s\0' "${RESUME_FLAGS[@]}" | jq -Rs 'split("\u0000") | .[:-1]')
fi

"$CP3_CMD" seat "$PEER" \
  --set "engine=$TARGET_ENGINE" \
  --set "id=$CONV_ID" \
  --set "cwd=$SEAT_CWD" \
  --set "flags_json=$FLAGS_JSON" \
  --set "pi_session=$TARGET_PI_SESS" \
  --set "claude_seen=$NEW_CLAUDE_SEEN" \
  --set "pi_seen=$NEW_PI_SEEN" \
  --set "session=$PANE_SESS" \
  --set "window=$PANE_WIN" \
  --set "pane=$PANE_IDX" >/dev/null || \
  die_step 4 confirm "FAILED — could not update saved-peers.json via cp3 seat"

OLD_STOPPED=0
printf 'step 4 [confirm]: ok — name=%s engine=%s pid=%s->%s conv=%s pi_session=%s\n' \
  "$PEER" "$TARGET_ENGINE" "$OLD_PID" "$NEW_PID" "$CONV_ID" "${TARGET_PI_SESS:-none}"
