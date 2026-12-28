#!/usr/bin/env bash
# Rehearse rotating the shared NATS auth token of the cp3 peer network on a
# completely isolated scratch broker, measure each phase, and prove zero-restart
# self-recovery and rollback.
#
# Usage: rotate-rehearsal.sh [high-port]
#
# Safety:
# - Never touches ~/.config/cp3/*, ~/.config/nats-server.conf, ~/.local/bin/cp3,
#   100.109.211.128, or 127.0.0.1:4222.
# - Binds on 127.0.0.2:<free-high-port> so internal/boot/boot.go's localhost
#   auto-serve check ("127.0.0.1" / "localhost") can never spawn `cp3 serve`
#   on :4222 during auth-error paths.
# - Never echoes a token value (logs only "T1"/"T2").
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
if [ -z "${NATS_BIN:-}" ]; then
	if [ -x /tmp/claude-1000/s/530112365483/scratchpad/rot/nats-server ]; then
		NATS_BIN=/tmp/claude-1000/s/530112365483/scratchpad/rot/nats-server
	else
		NATS_BIN=$(command -v nats-server 2>/dev/null || true)
	fi
fi

if [ -z "$NATS_BIN" ] || [ ! -x "$NATS_BIN" ]; then
	echo "ERROR: nats-server binary not found or not executable (set NATS_BIN)" >&2
	exit 1
fi

port_busy() {
	ss -tlnH | awk '{print $4}' | grep -qE "(^|:)$1$"
}

pick_port() {
	if [ "${1:-}" != "" ]; then
		local p=$1
		if ! [[ "$p" =~ ^[0-9]+$ ]] || [ "$p" -lt 20000 ] || [ "$p" -gt 60000 ] || [ "$p" -eq 4222 ]; then
			echo "ERROR: port must be a free high port in 20000..60000 (got $p)" >&2
			exit 1
		fi
		if port_busy "$p"; then
			echo "ERROR: port $p is already busy (refusing)" >&2
			exit 1
		fi
		echo "$p"
		return
	fi
	local p
	for p in $(seq 29422 29999); do
		if ! port_busy "$p"; then
			echo "$p"
			return
		fi
	done
	echo "ERROR: no free high port found in 29422..29999" >&2
	exit 1
}

PORT=$(pick_port "${1:-}")
HOST=127.0.0.2
URL="nats://${HOST}:${PORT}"

H=$(mktemp -d "${TMPDIR:-/tmp}/cp3-rotate-rehearsal.XXXX")
chmod 700 "$H"

# Tracked resources for guaranteed teardown.
SRV=""
PIDS=()
SOCKS=()

cleanup() {
	set +e
	local p
	for p in "${PIDS[@]:-}"; do
		[ -n "$p" ] && kill "$p" 2>/dev/null
	done
	[ -n "${SRV:-}" ] && kill "$SRV" 2>/dev/null
	# Catch any child process spawned from $H (mcp wrappers, sink.py, etc.).
	pkill -f "$H/" 2>/dev/null
	sleep 0.4
	for p in "${PIDS[@]:-}"; do
		[ -n "$p" ] && kill -9 "$p" 2>/dev/null
	done
	[ -n "${SRV:-}" ] && kill -9 "$SRV" 2>/dev/null
	pkill -9 -f "$H/" 2>/dev/null || true
	for s in "${SOCKS[@]:-}"; do
		[ -n "$s" ] && rm -f "$s"
	done
	rm -rf "$H"
	return 0
}
trap cleanup EXIT INT TERM

say() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }
now_ms() { date +%s%3N; }
fmt_sec() {
	/usr/bin/python3 -I -c 'import sys; print(f"{(int(sys.argv[2])-int(sys.argv[1]))/1000:.2f}")' "$1" "$2"
}
record() {
	printf '%s\t%s\t%s\n' "$1" "$2" "$3" >>"$H/timings.tsv"
}

# Generate scratch tokens; never echo them.
T1=$(head -c 24 /dev/urandom | base64)
T2=$(head -c 24 /dev/urandom | base64)

# Atomic secret file writer (0600, write tmp + mv).
write_secret_file() {
	local path=$1 val=$2
	mkdir -p "$(dirname "$path")"
	local tmp="${path}.tmp.$$"
	(umask 077; printf '%s\n' "$val" >"$tmp")
	mv "$tmp" "$path"
}

write_nats_conf() {
	local tok=$1
	local tmp="$H/nats.conf.new"
	(
		umask 077
		cat >"$tmp" <<EOF
host: $HOST
port: $PORT
jetstream {
  store_dir: "$H/js"
}
authorization {
  token: "$tok"
}
EOF
	)
	mv "$tmp" "$H/nats.conf"
}

# Isolated cp3 execution environment (never sees real $HOME).
cp3_as_home() {
	local home=$1; shift
	env -i PATH=/usr/bin:/bin HOME="$home" "$H/bin/cp3" "$@"
}

cp3_t1() { cp3_as_home "$H/tester-t1" "$@"; }
cp3_t2() { cp3_as_home "$H/tester-t2" "$@"; }

# Parse `cp3 peers --json` into sorted "name:up:pending" summary.
roster_summary() {
	local fn=$1
	local raw
	if ! raw=$($fn peers --json 2>/dev/null); then
		echo "UNREACHABLE"
		return
	fi
	/usr/bin/python3 -I -c '
import json, sys
rows = json.load(sys.stdin)
if not rows:
    print("(empty)")
else:
    print(" ".join("%s:up=%s:pending=%s" % (r["name"], r["up"], r["pending"]) for r in sorted(rows, key=lambda x: x["name"])))
' <<<"$raw"
}

peer_is_up() {
	local fn=$1 name=$2
	local raw
	raw=$($fn peers --json 2>/dev/null) || return 1
	/usr/bin/python3 -I -c '
import json, sys
rows = json.load(sys.stdin)
sys.exit(0 if any(r.get("name") == sys.argv[1] and r.get("up") is True for r in rows) else 1)
' "$name" <<<"$raw"
}

all_up() {
	local fn=$1; shift
	local n
	for n in "$@"; do
		peer_is_up "$fn" "$n" || return 1
	done
	return 0
}

install_bin() {
	cp "$H/cp3.build" "$H/bin/cp3.new"
	chmod 755 "$H/bin/cp3.new"
	mv "$H/bin/cp3.new" "$H/bin/cp3"
}

# Start one fake-machine `cp3 mcp` peer (reusing wring.sh's fifo + sink.py pattern).
# Sets global LAST_MCP_PID and LAST_WRAP_PID.
start_mcp_peer() {
	local machine=$1 name=$2
	local work="$H/$machine/work/$name"
	mkdir -p "$work"
	printf '%s\n' "$name" >"$work/.cp3-peer-name"

	local fifo; fifo=$(mktemp -u "$H/in.${name}.XXXX"); mkfifo "$fifo"
	local sock; sock=$(mktemp -u "${XDG_RUNTIME_DIR:-/run/user/$UID}/cpr.${name}.XXXXXX")
	SOCKS+=("$sock")

	/usr/bin/python3 -I "$HERE/sink.py" "$sock" "$H/${name}.shown" "$H" >/dev/null 2>&1 &
	local sink_pid=$!
	PIDS+=("$sink_pid")
	sleep 0.25

	local run='"$0" mcp <>"$2" >>"$3" 2>>"$1"; :'
	(
		cd "$work"
		exec env -i PATH=/usr/bin:/bin \
			HOME="$H/$machine/home" \
			CLAUDE_PEERS_MACHINE="$machine" \
			CLAUDE_CODE_MESSAGING_SOCKET="$sock" \
			bash -c "$run" "$H/bin/cp3" "$H/${name}.stderr.log" "$fifo" "$H/${name}.out"
	) >/dev/null 2>&1 &
	local wrap=$!
	PIDS+=("$wrap")
	ln -sf "$fifo" "$H/${name}.in"

	local pid=""
	for _ in $(seq 30); do
		pid=$(pgrep -P "$wrap" -x cp3 2>/dev/null | head -n1 || true)
		[ -n "$pid" ] && break
		sleep 0.1
	done
	if [ -z "$pid" ]; then
		echo "ERROR: cp3 mcp failed to start for $name" >&2
		tail -n 20 "$H/${name}.stderr.log" >&2 || true
		exit 1
	fi
	PIDS+=("$pid")
	LAST_MCP_PID=$pid
	LAST_WRAP_PID=$wrap
}

# Start one `cp3 subscribe` bridge (pi-side client).
# Sets global LAST_SUB_PID.
start_sub_bridge() {
	local machine=$1 name=$2
	local work="$H/$machine/work/$name"
	mkdir -p "$work"
	(
		cd "$work"
		exec env -i PATH=/usr/bin:/bin \
			HOME="$H/$machine/home" \
			CLAUDE_PEERS_MACHINE="$machine" \
			"$H/bin/cp3" subscribe \
			--agent "$name" \
			--machine "$machine" \
			--cwd "$work" \
			--runtime pi \
			>>"$H/${name}.out" 2>>"$H/${name}.stderr.log"
	) &
	LAST_SUB_PID=$!
	PIDS+=("$LAST_SUB_PID")
}

count_in_file() {
	local pat=$1 file=$2
	if [ -f "$file" ]; then
		grep -c "$pat" "$file" 2>/dev/null || true
	else
		echo 0
	fi
}

wait_for_file_pattern() {
	local pat=$1 file=$2 max_iters=${3:-60}
	for _ in $(seq "$max_iters"); do
		grep -q "$pat" "$file" 2>/dev/null && return 0
		sleep 0.25
	done
	return 1
}

assert_same_pids() {
	local phase=$1
	for p in "$ALPHA_PID" "$BETA_PID" "$SUB_PID"; do
		if ! kill -0 "$p" 2>/dev/null; then
			echo "ERROR: $phase: expected process pid=$p to stay alive without restart" >&2
			exit 1
		fi
	done
}

say "Rehearsal scratch dir: $H"
say "Scratch broker URL: $URL (checked free via ss)"

# Build cp3 from repo HEAD into $H/bin/cp3.
say "Building cp3 from $REPO ..."
mkdir -p "$H/bin"
(cd "$REPO" && go build -o "$H/cp3.build" ./cmd/cp3)
install_bin
say "Built: $("$H/bin/cp3" version)"

# Prepare tester homes (fixed T1 and T2) and fake machine homes (alpha, beta).
for m in tester-t1 tester-t2 alpha/home beta/home; do
	mkdir -p "$H/$m/.config/cp3"
	printf '%s\n' "$URL" >"$H/$m/.config/cp3/url"
done
write_secret_file "$H/tester-t1/.config/cp3/token" "$T1"
write_secret_file "$H/tester-t2/.config/cp3/token" "$T2"
write_secret_file "$H/alpha/home/.config/cp3/token" "$T1"
write_secret_file "$H/beta/home/.config/cp3/token" "$T1"

# ============================================================================
# Phase A: Start nats-server (T1) + 2 cp3 mcp peers + 1 cp3 subscribe bridge
# ============================================================================
say "--- PHASE A: Start scratch broker (T1) + 2 mcp peers + 1 subscribe bridge ---"
t_a0=$(now_ms)
write_nats_conf "$T1"
"$NATS_BIN" -c "$H/nats.conf" -l "$H/nats.log" &
SRV=$!

ready=0
for _ in $(seq 50); do
	if cp3_t1 peers >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 0.1
done
if [ "$ready" -ne 1 ]; then
	echo "ERROR: scratch nats-server did not become ready" >&2
	cat "$H/nats.log" >&2 || true
	exit 1
fi

start_mcp_peer alpha peer-alpha
ALPHA_PID=$LAST_MCP_PID
start_mcp_peer beta peer-beta
BETA_PID=$LAST_MCP_PID
start_sub_bridge alpha sub-alpha
SUB_PID=$LAST_SUB_PID

for _ in $(seq 60); do
	all_up cp3_t1 peer-alpha peer-beta sub-alpha && break
	sleep 0.2
done
if ! all_up cp3_t1 peer-alpha peer-beta sub-alpha; then
	echo "ERROR: not all 3 peers came up in Phase A: $(roster_summary cp3_t1)" >&2
	exit 1
fi
t_a1=$(now_ms)
dur_a=$(fmt_sec "$t_a0" "$t_a1")
record "A_startup_T1" "$dur_a" "all 3 peers up on T1 (pids mcp=$ALPHA_PID,$BETA_PID sub=$SUB_PID)"
say "Phase A done (${dur_a}s): $(roster_summary cp3_t1)"

# ============================================================================
# Phase B: Write T2 into fake machines' token files FIRST; confirm unaffected
# ============================================================================
say "--- PHASE B: Atomically write T2 to fake machines' token files FIRST ---"
t_b0=$(now_ms)
write_secret_file "$H/alpha/home/.config/cp3/token" "$T2"
write_secret_file "$H/beta/home/.config/cp3/token" "$T2"

# Wait 17s (> 15s heartbeat interval) to prove live T1 connections survive.
sleep 17
b_ok=1
all_up cp3_t1 peer-alpha peer-beta sub-alpha || b_ok=0
kill -0 "$ALPHA_PID" 2>/dev/null || b_ok=0
kill -0 "$BETA_PID" 2>/dev/null || b_ok=0
kill -0 "$SUB_PID" 2>/dev/null || b_ok=0
b_auth_errs=$(grep -c "authentication error" "$H/nats.log" 2>/dev/null || true)

# Also prove a brand-new CLI invocation on alpha fails fast against the T1 broker.
b_new_cli_err=$(cp3_as_home "$H/alpha/home" peers 2>&1 || true)
t_b1=$(now_ms)
dur_b=$(fmt_sec "$t_b0" "$t_b1")
if [ "$b_ok" -ne 1 ]; then
	echo "ERROR: Phase B failed — running peers were affected: $(roster_summary cp3_t1)" >&2
	exit 1
fi
record "B_write_T2_files" "$dur_b" "all 3 unaffected through 15s heartbeat (broker auth errs before new CLI=$b_auth_errs)"
say "Phase B done (${dur_b}s): running peers still up on T1: $(roster_summary cp3_t1)"
say "Phase B note: new CLI on alpha (reads T2 vs T1 broker) got: $(printf '%s' "$b_new_cli_err" | tr '\n' ' ')"

# ============================================================================
# Phase C: Rotate broker config to T2 and send SIGHUP (no restart)
# ============================================================================
say "--- PHASE C: Rotate broker config to T2 + SIGHUP (expect zero-restart self-reconnect) ---"
nats_lines_before=$(wc -l <"$H/nats.log")
t_c0=$(now_ms)
write_nats_conf "$T2"
kill -HUP "$SRV"

# Verify broker reloaded and all 3 peers self-reconnect on T2 with no restart.
# Send live probe mails on T2 to prove genuine T2 reconnection (not stale 30s presence TTL).
for _ in $(seq 40); do
	cp3_t2 peers >/dev/null 2>&1 && break
	sleep 0.2
done
cp3_t2 send -from tester -to peer-alpha "phase-C-reconnect-alpha" >/dev/null
cp3_t2 send -from tester -to peer-beta "phase-C-reconnect-beta" >/dev/null
cp3_t2 send -from tester -to sub-alpha "phase-C-reconnect-sub" >/dev/null

if ! wait_for_file_pattern "phase-C-reconnect-alpha" "$H/peer-alpha.shown" 60 || \
   ! wait_for_file_pattern "phase-C-reconnect-beta" "$H/peer-beta.shown" 60 || \
   ! wait_for_file_pattern "phase-C-reconnect-sub" "$H/sub-alpha.out" 60; then
	echo "ERROR: Phase C failed — not all 3 peers self-reconnected on T2" >&2
	tail -n 20 "$H/nats.log" >&2 || true
	exit 1
fi
assert_same_pids "Phase C"
t_c1=$(now_ms)
dur_c=$(fmt_sec "$t_c0" "$t_c1")
c_new_log=$(tail -n "+$((nats_lines_before + 1))" "$H/nats.log")
c_drop_errs=$(printf '%s\n' "$c_new_log" | grep -c "authentication error" || true)
c_roster=$(roster_summary cp3_t2)
record "C_broker_SIGHUP_T2" "$dur_c" "all 3 self-reconnected on T2, no restart (auth_errs=$c_drop_errs): $c_roster"
say "Phase C done (${dur_c}s): T2 roster = $c_roster (same pids: mcp=$ALPHA_PID,$BETA_PID sub=$SUB_PID)"
say "Broker log after SIGHUP:"
printf '%s\n' "$c_new_log" | sed 's/^/    /'

# ============================================================================
# Phase D: Send a mail to peer-alpha on T2 and verify receipt
# ============================================================================
say "--- PHASE D: Send mail to peer-alpha on T2 (post-rotation delivery + receipt) ---"
t_d0=$(now_ms)
d_out=$(cp3_t2 send -from tester -to peer-alpha "outage-mail-phase-D" 2>"$H/d.stderr")
d_err=$(cat "$H/d.stderr")
d_msg_id=$(printf '%s\n' "$d_out" | awk '{print $NF}')
if ! wait_for_file_pattern "outage-mail-phase-D" "$H/peer-alpha.shown" 40; then
	echo "ERROR: Phase D mail was not shown to peer-alpha" >&2
	exit 1
fi
t_d1=$(now_ms)
dur_d=$(fmt_sec "$t_d0" "$t_d1")
d_shown=$(count_in_file "outage-mail-phase-D" "$H/peer-alpha.shown")
d_status=$(cp3_t2 status "$d_msg_id" 2>&1 || true)
record "D_send_post_rotation" "$dur_d" "shown=$d_shown; status=$(printf '%s' "$d_status" | tr '\n' ' ' | cut -c1-60)"
say "Phase D done (${dur_d}s): stdout=[$d_out] shown=$d_shown status=[$d_status]"
[ -n "$d_err" ] && say "Phase D stderr: $d_err"

# ============================================================================
# Phase E: Trigger Claude-side hot-reload by reinstalling $H/bin/cp3
# ============================================================================
say "--- PHASE E: Reinstall $H/bin/cp3 to confirm Claude-side hot-reload works on T2 ---"
t_e0=$(now_ms)
install_bin

# Reload checks every 10s and requires 2 unchanged looks (~20-25s). Wait up to 35s.
e_reloaded=0
for _ in $(seq 35); do
	if grep -q "reloading into" "$H/alpha/home/.local/share/cp3/mcp.log" 2>/dev/null && \
	   grep -q "reloading into" "$H/beta/home/.local/share/cp3/mcp.log" 2>/dev/null && \
	   all_up cp3_t2 peer-alpha peer-beta; then
		e_reloaded=1
		break
	fi
	sleep 1
done
t_e1=$(now_ms)
dur_e=$(fmt_sec "$t_e0" "$t_e1")
if [ "$e_reloaded" -ne 1 ]; then
	echo "ERROR: Phase E hot-reload did not happen after ${dur_e}s: roster=$(roster_summary cp3_t2)" >&2
	tail -n 10 "$H/alpha/home/.local/share/cp3/mcp.log" >&2 || true
	tail -n 10 "$H/beta/home/.local/share/cp3/mcp.log" >&2 || true
	exit 1
fi
assert_same_pids "Phase E"
record "E_mcp_hot_reload" "$dur_e" "both mcp peers hot-reloaded on T2 (IsConnected=true, same pids)"
say "Phase E done (${dur_e}s): hot-reload succeeded for both mcp peers: $(roster_summary cp3_t2)"

# ============================================================================
# Phase F: Subscribe bridge (pi-side) — confirm zero-restart self-recovery
# ============================================================================
say "--- PHASE F: Subscribe bridge self-recovery check (no restart) ---"
t_f0=$(now_ms)
assert_same_pids "Phase F"
cp3_t2 send -from tester -to sub-alpha "phase-F-sub-verify" >/dev/null
if ! wait_for_file_pattern "phase-F-sub-verify" "$H/sub-alpha.out" 40 || ! peer_is_up cp3_t2 sub-alpha; then
	echo "ERROR: Phase F subscribe bridge did not deliver on T2 without restart" >&2
	tail -n 10 "$H/sub-alpha.stderr.log" >&2 || true
	exit 1
fi
t_f1=$(now_ms)
dur_f=$(fmt_sec "$t_f0" "$t_f1")
record "F_sub_self_recovered" "$dur_f" "sub-alpha self-recovered on T2 with no restart (pid=$SUB_PID)"
say "Phase F done (${dur_f}s): sub-alpha up on T2, same pid ($SUB_PID), live mail delivered"

# ============================================================================
# Phase G: Rollback to T1 (token files + broker config + SIGHUP, no restart)
# ============================================================================
say "--- PHASE G: Rollback to T1 (token files + broker SIGHUP, no restart) ---"
t_g0=$(now_ms)
write_secret_file "$H/alpha/home/.config/cp3/token" "$T1"
write_secret_file "$H/beta/home/.config/cp3/token" "$T1"
write_nats_conf "$T1"
kill -HUP "$SRV"

for _ in $(seq 40); do
	cp3_t1 peers >/dev/null 2>&1 && break
	sleep 0.2
done
cp3_t1 send -from tester -to peer-beta "rollback-verify-T1" >/dev/null
cp3_t1 send -from tester -to sub-alpha "rollback-verify-T1-sub" >/dev/null
if ! wait_for_file_pattern "rollback-verify-T1" "$H/peer-beta.shown" 60 || \
   ! wait_for_file_pattern "rollback-verify-T1-sub" "$H/sub-alpha.out" 60; then
	echo "ERROR: Phase G rollback self-recovery failed: $(roster_summary cp3_t1)" >&2
	exit 1
fi
assert_same_pids "Phase G"
t_g1=$(now_ms)
dur_g=$(fmt_sec "$t_g0" "$t_g1")
g_shown=$(count_in_file "rollback-verify-T1" "$H/peer-beta.shown")
record "G_rollback_self_T1" "$dur_g" "all 3 self-reconnected on T1, no restart; verify mail shown=$g_shown"
say "Phase G rollback complete (${dur_g}s): $(roster_summary cp3_t1), rollback mail shown=$g_shown (same pids)"

# ============================================================================
# Phase H: Broker-first order (broker SIGHUP to T2 BEFORE token files)
# Exercises IgnoreAuthErrorAbort (>2 auth errors) + queued outage mail drain
# ============================================================================
say "--- PHASE H: Broker-first order (broker SIGHUP to T2 BEFORE token files) ---"
t_h0=$(now_ms)
write_nats_conf "$T2"
kill -HUP "$SRV"

# Wait 6s (>2 ReconnectWait(2s) cycles) so clients hit multiple auth errors
# while files still hold T1. IgnoreAuthErrorAbort keeps them retrying.
sleep 6

# Confirm a brand-new CLI invocation on alpha still fails fast while file=T1.
h_err_before=$(cp3_as_home "$H/alpha/home" peers 2>&1 || true)
say "Phase H (broker=T2, file=T1) new CLI result: $(printf '%s' "$h_err_before" | tr '\n' ' ')"

# Send a real outage mail while peers are disconnected on T1.
h_send_out=$(cp3_t2 send -from tester -to peer-alpha "outage-mail-phase-H" 2>"$H/h.stderr")
h_msg_id=$(printf '%s\n' "$h_send_out" | awk '{print $NF}')
say "Phase H outage mail sent while disconnected: [$h_send_out]"

# Now update token files to T2 — NO restarts!
t_hf0=$(now_ms)
write_secret_file "$H/alpha/home/.config/cp3/token" "$T2"
write_secret_file "$H/beta/home/.config/cp3/token" "$T2"

if ! wait_for_file_pattern "outage-mail-phase-H" "$H/peer-alpha.shown" 60; then
	echo "ERROR: Phase H outage mail was not delivered after token file update" >&2
	tail -n 20 "$H/nats.log" >&2 || true
	exit 1
fi
cp3_t2 send -from tester -to sub-alpha "phase-H-sub-recovery" >/dev/null
if ! wait_for_file_pattern "phase-H-sub-recovery" "$H/sub-alpha.out" 60; then
	echo "ERROR: Phase H sub-alpha did not recover after token file update" >&2
	exit 1
fi
assert_same_pids "Phase H"
t_h1=$(now_ms)
dur_h=$(fmt_sec "$t_h0" "$t_h1")
dur_h_rec=$(fmt_sec "$t_hf0" "$t_h1")
h_shown=$(count_in_file "outage-mail-phase-H" "$H/peer-alpha.shown")
h_status=$(cp3_t2 status "$h_msg_id" 2>&1 || true)
record "H_broker_first_self_T2" "$dur_h" "recovered in ${dur_h_rec}s after file=T2 (no restart); outage mail shown=$h_shown"
say "Phase H done (total ${dur_h}s, recovery ${dur_h_rec}s): outage mail shown=$h_shown status=[$h_status]"

# ============================================================================
# Summary timing table
# ============================================================================
say "=== TIMING TABLE ==="
printf '%-28s %8s  %s\n' "PHASE" "SECONDS" "NOTES"
printf '%-28s %8s  %s\n' "----------------------------" "--------" "-----"
while IFS=$'\t' read -r ph sec note; do
	printf '%-28s %8s  %s\n' "$ph" "$sec" "$note"
done <"$H/timings.tsv"
say "REHEARSAL PASSED (scratch dir $H will now be cleaned up)"
