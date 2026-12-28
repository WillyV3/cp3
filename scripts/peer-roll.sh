#!/usr/bin/env bash
# peer-roll.sh [--dry-run] <peer-name>
#
# Rolls ONE named cp3 peer (a Claude Code session in a tmux pane) onto a newly
# updated Claude plugin, keeping its conversation and cp3 name. Refuses if the
# peer is busy, dirty, remote, non-claude, or has running helper processes.
#
# Why argument-building is replicated from cmd/cp3/restore.go instead of calling
# `cp3 save` / `cp3 restore`: `cmdSave` and `cmdRestore` have no single-peer or
# single-pane selector (restore only accepts `-n` and operates on every stopped
# entry in saved-peers.json, and both hardcode bare `tmux` without socket flags).
#
# Required env:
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
#
# Mac and Inspiron (manual):
#   This script only rolls peers on the local machine. For a peer on macbook1
#   or inspiron-omarchy, run these steps on that machine:
#   1. Confirm the peer is idle with an empty prompt box and a clean git tree.
#   2. Run once:
#        claude plugin marketplace update pi-subagent && claude plugin update pi@pi-subagent
#   3. In the peer's pane, run /exit and note the conversation id from the
#      "Resume this session with" line Claude prints on exit, then relaunch:
#        cp3 run --as <name> --resume <conversation id> <its original flags>
#   4. Confirm with `cp3 peers --json` (name up, new pid) and `claude plugin list`.

set -euo pipefail

DRY_RUN=0
PEER=""

usage() {
  cat <<'EOF'
usage: peer-roll.sh [--dry-run] <peer-name>

Required environment:
  ROLL_UPDATE   Command to update the plugin (no default).
Optional environment:
  ROLL_TMUX     tmux server flags, e.g. "-L rollscratch" (default: default server).
  ROLL_PLUGIN   Plugin id for step 4 `claude plugin list` check.
EOF
}

if [ "${PEER_ROLL_LIB:-0}" != "1" ]; then
  while [ $# -gt 0 ]; do
    case "$1" in
      --dry-run|-n)
        DRY_RUN=1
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

# Resolves a session file's tmux field ("session:@W.%P") against this tmux server
# and verifies the pane is an ancestor of pid (mirrors restore.go:tmuxPosition).
# Sets: RES_PANE_ID, RES_PANE_SESS, RES_PANE_WIN, RES_PANE_IDX, RES_PANE_PID.
resolve_tmux_pane() {
  local pid=$1 field=$2
  RES_PANE_ID="" RES_PANE_SESS="" RES_PANE_WIN="" RES_PANE_IDX="" RES_PANE_PID=""
  if [[ "$field" != *.* ]]; then
    return 1
  fi
  local candidate="${field##*.}"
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

# Collects configured MCP server command signatures (command + first arg) from
# ~/.claude.json and <cwd>/.mcp.json so custom MCP servers are recognized.
# Drops empty or generic-launcher-only signatures so unrelated processes are
# never whitelisted.
configured_mcp_sigs() {
  local cwd=$1
  {
    if [ -f "$HOME/.claude.json" ]; then
      jq -r --arg cwd "$cwd" '
        ((.mcpServers // {}) + (.projects[$cwd].mcpServers // {}))
        | to_entries[] | .value
        | select(.command != null)
        | [ .command, ((.args // [])[0] // "") ] | join(" ")
      ' "$HOME/.claude.json" 2>/dev/null || true
    fi
    if [ -f "$cwd/.mcp.json" ]; then
      jq -r '
        (.mcpServers // {})
        | to_entries[] | .value
        | select(.command != null)
        | [ .command, ((.args // [])[0] // "") ] | join(" ")
      ' "$cwd/.mcp.json" 2>/dev/null || true
    fi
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

# Prints unexpected (non-MCP, non-zombie) descendant processes of claude_pid.
find_running_helpers() {
  local root_pid=$1 cwd=$2
  local mcp_sigs
  mcp_sigs=$(configured_mcp_sigs "$cwd")
  ps -eo pid=,ppid=,stat=,args= | awk -v root="$root_pid" -v sigs="$mcp_sigs" '
    BEGIN {
      nsigs = split(sigs, sig_arr, "\n")
    }
    function trim(s) {
      sub(/^[ \t]+/, "", s)
      sub(/[ \t]+$/, "", s)
      return s
    }
    function is_mcp(cmd,    lc, i, s, tok, base) {
      lc = tolower(cmd)
      # cp3 mcp
      if (lc ~ /(^|[ \/])cp3[ \t]+mcp([ \t]|$)/) return 1
      # binary basename contains mcp (e.g. chrome-devtools-mcp, gcloud-mcp, mcp-server-*)
      split(cmd, toks, /[ \t]+/)
      tok = toks[1]
      sub(/^.*\//, "", tok)
      base = tolower(tok)
      if (base ~ /(^|[-_])mcp($|[-_])/) return 1
      # node/npm/npx/uv/uvx/python/bun/deno running an MCP server
      if (lc ~ /(^|[ \/])(npm[ \t]+exec|npx|node|nodejs|uv|uvx|python[0-9.]*|bun|deno)[ \t]+.*(^|[^a-z0-9])(mcp|modelcontextprotocol)([^a-z0-9]|$)/) return 1
      # configured MCP server signatures from ~/.claude.json or .mcp.json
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
          # Ignore zombies (e.g. [omarchy-agent-a] <defunct>)
          if (substr(p_stat[c], 1, 1) == "Z") continue
          # Known MCP server: allow it and prune its internal child subtree
          if (is_mcp(p_cmd[c])) continue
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
rule_re = re.compile(r"^[─━═\-]{10,}$")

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

# Verifies the pane is not in copy-mode, shows no busy markers, and has an empty prompt box.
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
# STEP 1: PREFLIGHT
# ============================================================================

THIS_MACHINE=$("$CP3_CMD" whoami --json 2>/dev/null | jq -r '.machine // empty' || true)
if [ -z "$THIS_MACHINE" ]; then
  THIS_MACHINE=$(hostname)
fi

PEERS_JSON=$("$CP3_CMD" peers --json 2>&1) || die_step 1 preflight "REFUSED — cp3 peers --json failed: $PEERS_JSON"
PEER_ROW=$(jq -c --arg n "$PEER" 'map(select(.name == $n)) | .[0] // empty' <<< "$PEERS_JSON" 2>/dev/null || true)
[ -n "$PEER_ROW" ] || die_step 1 preflight "REFUSED — peer '$PEER' is not on the cp3 roster"

IFS=$'\x1f' read -r PEER_UP PEER_MACHINE PEER_RUNTIME PEER_STATE PEER_CWD < <(
  jq -r '[(.up | tostring), (.machine // ""), (.runtime // ""), (.state // ""), (.cwd // "")] | join("\u001f")' <<< "$PEER_ROW"
)

[ "$PEER_UP" = "true" ] || die_step 1 preflight "REFUSED — peer '$PEER' is not up"
[ "$PEER_MACHINE" = "$THIS_MACHINE" ] || die_step 1 preflight "REFUSED — peer '$PEER' is on '$PEER_MACHINE', not this machine ('$THIS_MACHINE')"
[ "$PEER_RUNTIME" = "claude" ] || die_step 1 preflight "REFUSED — peer '$PEER' runtime is '${PEER_RUNTIME:-none}', expected 'claude'"
[ "$PEER_STATE" != "working" ] || die_step 1 preflight "REFUSED — peer '$PEER' cp3 state is 'working'"

rc=0
find_live_session "$PEER" "" "" || rc=$?
if [ "$rc" -eq 1 ]; then
  die_step 1 preflight "REFUSED — no live interactive Claude session file claiming '$PEER' under $HOME/.claude/sessions"
elif [ "$rc" -eq 2 ]; then
  die_step 1 preflight "REFUSED — multiple live Claude sessions claim '$PEER' (pids: $FOUND_PID)"
fi

OLD_PID="$FOUND_PID"
CONV_ID="$FOUND_CONV"
CLAUDE_CWD="${FOUND_CWD:-$PEER_CWD}"
CLAUDE_TMUX="$FOUND_TMUX"
OLD_MCP_PID="$FOUND_MCP_PID"

[ -z "$FOUND_PARKED_JOB_ID" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has parkedJobId '$FOUND_PARKED_JOB_ID'"
[ -n "$CONV_ID" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has no conversation id"
[ -d "$CLAUDE_CWD" ] || die_step 1 preflight "REFUSED — cwd '$CLAUDE_CWD' does not exist"
[ -n "$CLAUDE_TMUX" ] || die_step 1 preflight "REFUSED — Claude session pid $OLD_PID has no tmux pane recorded"

resolve_tmux_pane "$OLD_PID" "$CLAUDE_TMUX" || \
  die_step 1 preflight "REFUSED — pane from '$CLAUDE_TMUX' does not hold pid $OLD_PID on tmux server (${ROLL_TMUX:-default})"
PANE_ID="$RES_PANE_ID"
PANE_SESS="$RES_PANE_SESS"
PANE_WIN="$RES_PANE_WIN"
PANE_IDX="$RES_PANE_IDX"
PANE_PID="$RES_PANE_PID"
PANE_LOC="${PANE_SESS}:${PANE_WIN}.${PANE_IDX}"
OLD_PANE_PID="$PANE_PID"

check_pane_parent_relation 1 preflight
check_pane_ready 1 preflight

# Check git working tree if cwd is inside a git repo.
if git -C "$CLAUDE_CWD" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  GIT_DIRTY=$(git -C "$CLAUDE_CWD" status --porcelain 2>/dev/null || true)
  if [ -n "$GIT_DIRTY" ]; then
    DIRTY_COUNT=$(printf '%s\n' "$GIT_DIRTY" | wc -l | tr -d '[:space:]')
    DIRTY_SAMPLE=$(awk 'NR <= 3 { out = (NR == 1 ? $0 : out "; " $0) } END { print out }' <<< "$GIT_DIRTY")
    die_step 1 preflight "REFUSED — git working tree in '$CLAUDE_CWD' is dirty ($DIRTY_COUNT change(s): $DIRTY_SAMPLE)"
  fi
fi

# Check descendant processes of the Claude pid: refuse any non-MCP helpers.
HELPERS=$(find_running_helpers "$OLD_PID" "$CLAUDE_CWD")
if [ -n "$HELPERS" ]; then
  HELPERS_ONE_LINE=$(printf '%s\n' "$HELPERS" | paste -sd '; ' -)
  die_step 1 preflight "REFUSED — running helper process(es) under pid $OLD_PID: $HELPERS_ONE_LINE"
fi

# Capture argv and compute resume flags (mirrors restore.go:resumeFlags) before stopping.
read_argv "$OLD_PID" || die_step 1 preflight "REFUSED — could not read argv of pid $OLD_PID"
filter_resume_flags

# Verify transcript exists so --resume <conv_id> resumes the exact conversation.
shopt -s nullglob
TRANSCRIPTS=("$HOME/.claude/projects"/*/"${CONV_ID}.jsonl")
shopt -u nullglob
if [ "${#TRANSCRIPTS[@]}" -eq 0 ]; then
  die_step 1 preflight "REFUSED — no transcript file found for conversation '$CONV_ID' under $HOME/.claude/projects/*/"
fi

# Collect broker env overrides only for the respawn-pane path (-e sets the pane
# environment without typing secrets into a shell or shell history).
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
CMD_WORDS=("$CP3_CMD" "${RUN_ARGS[@]}")
printf -v RELAUNCH_CMD '%q ' "${CMD_WORDS[@]}"
RELAUNCH_CMD="${RELAUNCH_CMD% }"
printf -v QUOTED_CWD '%q' "$CLAUDE_CWD"
RELAUNCH_LINE="cd ${QUOTED_CWD} && ${RELAUNCH_CMD}"
PLUGIN_SPEC=$(resolve_plugin_name)

printf 'step 1 [preflight]: ok — %s (pid=%s, pane=%s [%s], conv=%s, cwd=%s)\n' \
  "$PEER" "$OLD_PID" "$PANE_LOC" "$PANE_ID" "${CONV_ID:0:8}" "$CLAUDE_CWD"

# ============================================================================
# STEP 2: UPDATE
# ============================================================================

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
trap 'rm -f "$UPDATE_LOG"' EXIT
if ! bash -c "$ROLL_UPDATE" >"$UPDATE_LOG" 2>&1; then
  UPDATE_ERR=$(tail -n 10 "$UPDATE_LOG" | paste -sd ' | ' -)
  die_step 2 update "FAILED — ROLL_UPDATE exited non-zero: ${UPDATE_ERR:-no output}"
fi
printf 'step 2 [update]: ok — ran ROLL_UPDATE (%s)\n' "$ROLL_UPDATE"

# ============================================================================
# STEP 3: RESTART ON THE SAME CONVERSATION
# ============================================================================

# Re-verify peer/pane idle state, copy-mode, prompt box, and parent relation
# immediately before killing (state may have changed during ROLL_UPDATE).
kill -0 "$OLD_PID" 2>/dev/null || \
  die_step 3 restart "REFUSED — old Claude pid $OLD_PID is no longer running before stop"
check_peer_idle 3 restart
check_pane_ready 3 restart
check_pane_parent_relation 3 restart

# Keep the pane alive on exit as a safety net so it cannot be destroyed if the
# pane process exits; a failed set-option is fatal before killing.
SET_REMAIN=0
PREV_REMAIN=$(tmx show-options -pv -t "$PANE_ID" remain-on-exit 2>/dev/null || true)
if [ "$PREV_REMAIN" != "on" ]; then
  tmx set-option -p -t "$PANE_ID" remain-on-exit on 2>/dev/null || \
    die_step 3 restart "REFUSED — failed to set remain-on-exit on pane $PANE_ID ($PANE_LOC)"
  SET_REMAIN=1
fi

printf 'step 3 [restart]: stopping pid %s (conv=%s); manual relaunch: %s\n' \
  "$OLD_PID" "$CONV_ID" "$RELAUNCH_LINE"

# End the old Claude process cleanly via SIGTERM only; fail loudly if it ignores it.
SIGTERM_WAIT_SECS=15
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
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
  die_step 3 restart "FAILED — pid $OLD_PID did not exit on SIGTERM within ${SIGTERM_WAIT_SECS}s"
fi

# Wait briefly for old cp3 mcp to exit and deregister so step 4 won't see stale presence.
if [[ "${OLD_MCP_PID:-}" =~ ^[0-9]+$ ]]; then
  mcp_gone=0
  for _ in $(seq 1 25); do
    if ! kill -0 "$OLD_MCP_PID" 2>/dev/null; then
      mcp_gone=1
      break
    fi
    sleep 0.2
  done
  if [ "$mcp_gone" -ne 1 ]; then
    die_step 3 restart "FAILED — old cp3 mcp pid $OLD_MCP_PID did not exit after pid $OLD_PID died; old Claude is stopped — recover manually with: $RELAUNCH_LINE"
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
  die_step 3 restart "FAILED — peer '$PEER' presence did not clear from cp3 peers after pid $OLD_PID died; old Claude is stopped — recover manually with: $RELAUNCH_LINE"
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
  tmx send-keys -t "$PANE_ID" -l -- "$RELAUNCH_LINE" || \
    die_step 3 restart "FAILED — tmux send-keys failed for $PANE_ID ($PANE_LOC); recover manually with: $RELAUNCH_LINE"
  tmx send-keys -t "$PANE_ID" Enter || \
    die_step 3 restart "FAILED — tmux send-keys Enter failed for $PANE_ID ($PANE_LOC); recover manually with: $RELAUNCH_LINE"
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
elif [ "$PANE_DEAD" = "1" ] || [ "$OLD_PID" = "$OLD_PANE_PID" ]; then
  LAUNCH_PATH="respawn-pane"
  SH_BIN="${SHELL:-/bin/sh}"
  SH_BASE=$(basename "$SH_BIN")
  if [ "$SH_BASE" = "bash" ] || [ "$SH_BASE" = "zsh" ]; then
    # shellcheck disable=SC2016
    tmx respawn-pane -k -t "$PANE_ID" -c "$CLAUDE_CWD" "${ENV_FLAGS[@]}" \
      "$SH_BIN" -ic '"$0" "$@"; exec "$SHELL" -i' \
      "$CP3_CMD" "${RUN_ARGS[@]}" || \
      die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RELAUNCH_LINE"
  else
    # shellcheck disable=SC2016
    tmx respawn-pane -k -t "$PANE_ID" -c "$CLAUDE_CWD" "${ENV_FLAGS[@]}" \
      /bin/sh -c '"$0" "$@"; exec "${SHELL:-/bin/sh}"' \
      "$CP3_CMD" "${RUN_ARGS[@]}" || \
      die_step 3 restart "FAILED — tmux respawn-pane failed for $PANE_ID ($PANE_LOC); recover manually with: $RELAUNCH_LINE"
  fi
  tmx clear-history -t "$PANE_ID" 2>/dev/null || true
  if [ "$SET_REMAIN" -eq 1 ]; then
    tmx set-option -p -u -t "$PANE_ID" remain-on-exit 2>/dev/null || true
  fi
else
  die_step 3 restart "FAILED — pane $PANE_LOC is alive running '${PANE_CMD:-unknown}' (not bash/zsh) after pid $OLD_PID exited; recover manually with: $RELAUNCH_LINE"
fi

# Auto-answer the dev-channels (or folder-trust) prompt like spawn-peer.
# The pane screen/history was cleared before relaunch, and we only match once
# the pane's foreground command is no longer the idle shell.
PROMPT_ANSWERED=0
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

printf 'step 3 [restart]: ok — stopped pid %s and relaunched %s in %s via %s (--resume %s%s%s)\n' \
  "$OLD_PID" "$PEER" "$PANE_LOC" "$LAUNCH_PATH" "${CONV_ID:0:8}" \
  "${RESUME_FLAGS[*]:+ ${RESUME_FLAGS[*]}}" \
  "$([ "$PROMPT_ANSWERED" -eq 1 ] && echo ', answered prompt' || true)"

# ============================================================================
# STEP 4: CONFIRM
# ============================================================================

"$CP3_CMD" peers --wait "$PEER" --timeout 60s >/dev/null 2>&1 || \
  die_step 4 confirm "FAILED — peer '$PEER' did not register within 60s (check pane $PANE_LOC)"

# Wait for the new live session in the same pane with pid != OLD_PID.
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

[ -n "$NEW_PID" ] || die_step 4 confirm "FAILED — no new Claude session claiming '$PEER' found in pane $PANE_LOC within 60s"
[ "$NEW_PID" != "$OLD_PID" ] || die_step 4 confirm "FAILED — new pid ($NEW_PID) equals old pid ($OLD_PID)"
[ "$NEW_CONV" = "$CONV_ID" ] || die_step 4 confirm "FAILED — resumed conversation '$NEW_CONV' does not match old '$CONV_ID'"

NEW_ROW=$("$CP3_CMD" peers --json 2>/dev/null | jq -c --arg n "$PEER" 'map(select(.name == $n)) | .[0] // empty')
[ -n "$NEW_ROW" ] || die_step 4 confirm "FAILED — peer '$PEER' disappeared from cp3 peers --json"
IFS=$'\x1f' read -r NEW_NAME NEW_VERSION < <(
  jq -r '[(.name // ""), (.version // "-")] | join("\u001f")' <<< "$NEW_ROW"
)

PLUGIN_LINE=$(plugin_list_line "$PLUGIN_SPEC")

printf 'step 4 [confirm]: ok — name=%s version=%s pid=%s->%s conv=%s plugin="%s"\n' \
  "$NEW_NAME" "$NEW_VERSION" "$OLD_PID" "$NEW_PID" "$NEW_CONV" "$PLUGIN_LINE"
