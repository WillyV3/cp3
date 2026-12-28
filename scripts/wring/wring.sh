#!/usr/bin/env bash
# Usage: wring.sh <scenario> <absolute path to cp3 binary> <port>
# Scenarios: link, flick, reload, sleep, kill, state, pipe, down, bounce
# Always runs a private broker on 127.0.0.1 with a temp HOME, never the fleet.
set -uo pipefail
SC=$1 BIN=$2 P=$3
BIN_REAL=$(readlink -f "$BIN" 2>/dev/null || printf '%s\n' "$BIN")
HERE=$(cd "$(dirname "$0")" && pwd)
H=$(mktemp -d "${TMPDIR:-/tmp}/wring.$SC.$(basename "$BIN").XXXX")
URL=nats://127.0.0.1:$P PURL=nats://127.0.0.1:$((P + 1))
E=(env -i PATH=/usr/bin:/bin HOME="$H")
say() { echo "[$(date +%H:%M:%S)] $SC $(basename "$BIN"): $*"; }
cp3() { "${E[@]}" NATS_URL=$URL "$BIN" "$@"; }
holder() { cp3 peers 2>/dev/null | awk '$1=="astrobot"{print $3}'; }
roster() { cp3 peers 2>/dev/null | awk '$1 ~ /^astrobot/ {print $1 "@" $3}' | LC_ALL=C sort | tr '\n' ' '; echo; } # sorted: the broker's order is not the point
serve() {
	"${E[@]}" "$BIN" serve -port "$P" -data "$H/store" >>"$H/serve.log" 2>&1 & SRV=$!
	for _ in $(seq 50); do
		if command -v ss >/dev/null 2>&1; then
			ss -ltnH "sport = :$P" 2>/dev/null | grep -q . || { sleep 0.2; continue; }
		fi
		cp3 peers >/dev/null 2>&1 && return
		sleep 0.2
	done
	say "broker did not start"; exit 1
}
# peer <machine> <url>: a cp3 mcp with its own parent process, as under Claude.
peer() {
	local d=$H/$1/astrobot; mkdir -p "$d"
	[ "$1" = omarchy ] && echo astrobot >"$d/.claude-peers-agent"
	local fifo; fifo=$(mktemp -u "$H/in.XXXX"); mkfifo "$fifo" # opened read-write: stdin that never ends
	local sock; sock=$(mktemp -u "${XDG_RUNTIME_DIR:-/run/user/$UID}/sxw.XXXXXX") # a unix socket path must be short
	printf '%s\n' "$sock" >>"$H/socks"
	/usr/bin/python3 -I "$HERE/sink.py" "$sock" "$H/$1.shown" "$H" >/dev/null 2>&1 &
	sleep 0.3
	mkdir -p "$H/$1/home/.config"; ln -sfn "$H/.config/cp3" "$H/$1/home/.config/cp3" # the broker's token; everything else is the machine's own
	local run='"$0" mcp <>"$2" >>"$3" 2>>"$1"; :'
	[ "${PEERERR:-}" = dead ] && run='"$0" mcp <>"$2" >>"$3" 2> >(:); :' # stderr is a pipe nobody reads
	( cd "$d" && exec "${E[@]}" HOME="$H/$1/home" NATS_URL="$2" CLAUDE_PEERS_MACHINE="$1" CLAUDE_CODE_MESSAGING_SOCKET="$sock" bash -c "$run" "${PEERBIN:-$BIN}" "$H/$1.log" "$fifo" "$H/$1.out" ) >/dev/null 2>&1 &
	local w=$!
	ln -sf "$fifo" "$H/$1.in"
	sleep 4
	pgrep -P "$w" -x "$(basename "${PEERBIN:-$BIN}")"
}
registers() { timeout 6 "${E[@]}" NATS_URL=$URL "$BIN" watch 2>/dev/null | awk '$2=="register" && $3=="astrobot"' | grep -o '"machine":"[a-z]*"\|"why":"[a-z]*"' | sort | uniq -c | tr -s ' \n' ' '; }
cleanup() {
	local p pid exe cwd home_env s alive
	local -a pids=()
	for pid in ${HP:-} ${TP:-} ${TMPP:-} ${SRV:-} ${PROXY:-}; do
		pids+=("$pid")
	done
	if command -v ss >/dev/null 2>&1; then
		while IFS= read -r pid; do
			[ -n "$pid" ] || continue
			exe=$(readlink "/proc/$pid/exe" 2>/dev/null) || continue
			exe=${exe% (deleted)}
			if [ "$exe" = "$BIN_REAL" ] || [ "$exe" = "$BIN" ]; then
				pids+=("$pid")
			fi
		done < <(ss -ltnp "sport = :$P" 2>/dev/null | awk -v addr="127.0.0.1:$P" '
			$4 == addr {
				while (match($0, /pid=[0-9]+/)) {
					print substr($0, RSTART + 4, RLENGTH - 4)
					$0 = substr($0, RSTART + RLENGTH)
				}
			}')
	fi
	for p in /proc/[0-9]*; do
		[ -O "$p" ] || continue
		pid=${p#/proc/}
		[ "$pid" = "$$" ] && continue
		exe=$(readlink "$p/exe" 2>/dev/null) || continue
		exe=${exe% (deleted)}
		case $exe in
			"$BIN_REAL"|"$BIN"|"$H"/*) ;;
			*) continue ;;
		esac
		cwd=$(readlink "$p/cwd" 2>/dev/null) || cwd=""
		case $cwd in
			"$H"|"$H"/*) pids+=("$pid"); continue ;;
		esac
		if [ -r "$p/environ" ]; then
			home_env=$(tr '\0' '\n' <"$p/environ" 2>/dev/null | grep -m1 '^HOME=' || true)
			case $home_env in
				"HOME=$H"|"HOME=$H"/*) pids+=("$pid") ;;
			esac
		fi
	done
	if [ "${#pids[@]}" -gt 0 ]; then
		kill -CONT "${pids[@]}" 2>/dev/null || true
		kill "${pids[@]}" 2>/dev/null || true
	fi
	pkill -f "$H" 2>/dev/null || true
	if [ -f "$H/socks" ]; then
		while IFS= read -r s; do
			[ -n "$s" ] || continue
			pkill -f "sink.py $s" 2>/dev/null || true
			rm -f "$s"
		done <"$H/socks"
	fi
	if [ "${#pids[@]}" -gt 0 ]; then
		for _ in $(seq 20); do
			alive=0
			for pid in "${pids[@]}"; do
				if kill -0 "$pid" 2>/dev/null; then alive=1; break; fi
			done
			[ "$alive" = 0 ] && break
			sleep 0.1
		done
		for pid in "${pids[@]}"; do
			kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null || true
		done
		for _ in $(seq 5); do
			alive=0
			for pid in "${pids[@]}"; do
				if kill -0 "$pid" 2>/dev/null; then alive=1; break; fi
			done
			[ "$alive" = 0 ] && break
			sleep 0.1
		done
	fi
}
# cleanup kills listeners on $P that run $BIN: never start on a port someone else holds (the proxy port too).
for port in "$P" "$((P + 1))"; do
	if command -v ss >/dev/null 2>&1 && ss -ltnH "sport = :$port" 2>/dev/null | grep -q .; then say "port $port is already in use: pick a free one"; rm -rf "$H"; exit 1; fi
done
trap cleanup EXIT

serve
case $SC in
link) # the incident: the twin's link freezes and thaws; the holder never sleeps
	/usr/bin/python3 -I "$HERE/proxy.py" $((P + 1)) "$P" "$H/freeze" & PROXY=$!
	sleep 1
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$PURL")
	say "start: $(roster)"
	thefts=0
	for i in $(seq "${CYCLES:-8}"); do
		f=$((31 + RANDOM % 20))
		touch "$H/freeze"; sleep "$f"; rm -f "$H/freeze"
		for _ in $(seq 35); do sleep 1; [ "$(holder)" = mac ] && break; done
		h=$(holder); [ "$h" = mac ] && thefts=$((thefts + 1))
		say "cycle $i: link frozen ${f}s, then astrobot is held by [${h:-nobody}]  ($(roster))"
		if [ "$h" != omarchy ]; then # put the name back so every cycle starts the same
			kill "$TP" 2>/dev/null; for _ in $(seq 60); do [ "$(holder)" = omarchy ] && break; sleep 1; done
			TP=$(peer mac "$PURL"); say "  reset: $(roster)"
		fi
	done
	say "RESULT thefts from a live holder: $thefts of ${CYCLES:-8} cycles; registers of astrobot: $(registers)"
	;;
flick) # a link that drops for just under ten seconds: one read times out, the next request gets through
	/usr/bin/python3 -I "$HERE/proxy.py" $((P + 1)) "$P" "$H/freeze" & PROXY=$!
	sleep 1
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$PURL")
	say "start: $(roster)"
	thefts=0
	for i in $(seq "${CYCLES:-20}"); do
		sleep $((RANDOM % 15)) # land anywhere in the twin's 15s tick
		touch "$H/freeze"; sleep 9.5; rm -f "$H/freeze"
		for _ in $(seq 16); do sleep 1; [ "$(holder)" = mac ] && break; done
		h=$(holder)
		if [ "$h" != omarchy ]; then
			thefts=$((thefts + 1)); say "cycle $i: STOLEN, astrobot is held by [${h:-nobody}]  ($(roster))"
			kill "$TP" 2>/dev/null; for _ in $(seq 60); do [ "$(holder)" = omarchy ] && break; sleep 1; done
			TP=$(peer mac "$PURL"); say "  reset: $(roster)"
		fi
	done
	say "RESULT thefts from a live holder: $thefts of ${CYCLES:-20} cycles; registers of astrobot: $(registers)"
	;;
reload) # the holder's binary is replaced under it, again and again, with a twin waiting for its name
	A=${RELOAD_A:?set RELOAD_A and RELOAD_B to two cp3 builds with different versions} B=${RELOAD_B:?set RELOAD_A and RELOAD_B}
	VA=$("$A" version 2>/dev/null | awk 'NR==1 {print $2}')
	VB=$("$B" version 2>/dev/null | awk 'NR==1 {print $2}')
	if [ -z "$VA" ] || [ -z "$VB" ] || [ "$VA" = "$VB" ]; then
		say "RELOAD_A ($A -> [${VA:-empty}]) and RELOAD_B ($B -> [${VB:-empty}]) must report non-empty distinct versions"
		exit 1
	fi
	mkdir -p "$H/bin"; cp "$A" "$H/bin/cp3"
	install_bin() { cp "$1" "$H/bin/cp3.new" && mv "$H/bin/cp3.new" "$H/bin/cp3"; }
	ver() { cp3 peers --json 2>/dev/null | /usr/bin/python3 -I -c 'import json,sys
for p in json.load(sys.stdin):
    if p["name"]=="astrobot": print(p.get("machine","")+" "+p.get("version",""))'; }
	ask() { printf '{"jsonrpc":"2.0","id":%s,"method":"tools/list"}\n' "$1" >"$H/omarchy.in"; }
	answers() { grep -c "\"id\":$1[,}]" "$H/omarchy.out"; }
	wait_ver() { for _ in $(seq "${2:-45}"); do [ "$(ver)" = "omarchy $1" ] && return 0; sleep 1; done; return 1; }
	HP=$(PEERBIN=$H/bin/cp3 peer omarchy "$URL"); TP=$(peer mac "$URL")
	say "start: $(roster) version [$(ver)] holder pid $HP"
	fail=0
	for i in $(seq "${CYCLES:-20}"); do
		if [ $((i % 2)) = 1 ]; then new=$B want=$VB; else new=$A want=$VA; fi
		ask "$i"                                   # a request just before the swap
		install_bin "$new"
		( sleep $((RANDOM % 22)); ask $((1000 + i)) ) & j1=$!   # a request somewhere inside the reload window
		( sleep $((RANDOM % 22)); cp3 send --from tester --to astrobot "mail-$i-end" >/dev/null 2>&1 ) & j2=$!
		if wait_ver "$want"; then :; else fail=$((fail + 1)); say "cycle $i: NO RELOAD, version [$(ver)]"; fi
		wait "$j1" "$j2"
		kill -0 "$HP" 2>/dev/null || { fail=$((fail + 1)); say "cycle $i: holder pid $HP is gone"; break; }
	done
	sleep 6
	lost=0; dup=0
	for i in $(seq "${CYCLES:-20}"); do
		for id in "$i" $((1000 + i)); do n=$(answers "$id"); [ "$n" = 1 ] || { say "request $id answered $n times"; [ "$n" = 0 ] && lost=$((lost + 1)) || dup=$((dup + 1)); }; done
		n=$(grep -c "mail-$i-end" "$H/omarchy.shown" 2>/dev/null); [ "$n" = 1 ] || { say "mail-$i shown $n times"; [ "${n:-0}" = 0 ] && lost=$((lost + 1)) || dup=$((dup + 1)); }
	done
	say "RESULT ${CYCLES:-20} swaps: failed reloads $fail, same pid $(kill -0 "$HP" 2>/dev/null && echo yes || echo NO), requests/mail lost $lost duplicated $dup, roster [$(roster)] version [$(ver)]"

	# half a request is in the server's hands: no reload until the line is complete
	cur=$(ver); [ "$cur" = "omarchy $VA" ] && { new=$B want=$VB; } || { new=$A want=$VA; }
	printf '{"jsonrpc":"2.0","id":7001,"me' >"$H/omarchy.in"; sleep 1
	install_bin "$new"; sleep 35
	say "RESULT half a request pending for 35s after a swap: version [$(ver)] (want unchanged [$cur]), answers so far $(answers 7001)"
	printf 'thod":"tools/list"}\n' >"$H/omarchy.in"
	wait_ver "$want" && say "RESULT line completed: answered $(answers 7001) time(s), then reloaded to [$(ver)]" || say "RESULT line completed but NO RELOAD: [$(ver)]"

	# a binary that cannot run is refused, and the server keeps serving
	cur=$(ver); head -c 4096 "$A" >"$H/bin/cp3.new"; chmod +x "$H/bin/cp3.new"; mv "$H/bin/cp3.new" "$H/bin/cp3"; sleep 35
	ask 7002; sleep 2
	say "RESULT truncated binary for 35s: version [$(ver)] (want [$cur]), pid alive $(kill -0 "$HP" 2>/dev/null && echo yes || echo NO), still answers: $(answers 7002), log: $(grep -c 'not reloading' "$H/omarchy.log")"

	# the broker is away when the new binary lands: nothing happens until it is back
	[ "$cur" = "omarchy $VA" ] && { new=$B want=$VB; } || { new=$A want=$VA; }
	kill "$SRV"; wait "$SRV" 2>/dev/null
	install_bin "$new"; sleep 35
	say "RESULT broker down 35s after a swap: holder is still the old image: $( [ -e /proc/$HP/exe ] && readlink /proc/$HP/exe | grep -c deleted || echo n/a-on-macos) (want 1)"
	serve
	wait_ver "$want" 60 && say "RESULT broker back: reloaded to [$(ver)], roster [$(roster)]" || say "RESULT broker back but NO RELOAD: [$(ver)] roster [$(roster)]"

	ev=$(timeout 6 "${E[@]}" NATS_URL=$URL "$BIN" watch 2>/dev/null)
	say "RESULT events for astrobot: registers by mac $(echo "$ev" | awk '$2=="register" && $3=="astrobot"' | grep -c '"machine":"mac"'), deregisters $(echo "$ev" | awk '$2=="deregister" && $3=="astrobot"' | wc -l), reload lines in the holder's log $(grep -c 'reloading into' "$H/omarchy.log")"
	;;
sleep) # a holder asleep past the presence TTL keeps its name; the twin waits
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$URL")
	say "start: $(roster)"
	kill -STOP "$HP"; sleep 75
	say "RESULT holder asleep 75s: $(roster) (want astrobot-mac@mac only: the name is on nobody's roster line, and not the twin's)"
	kill -CONT "$HP"; sleep 35
	say "RESULT holder awake 35s: $(roster) (want astrobot@omarchy astrobot-mac@mac)"
	say "RESULT registers of astrobot: $(registers) (want omarchy only)"
	grep -h "lapsed\|NAME LOST\|reclaimed" "$H"/omarchy/home/.local/share/cp3/mcp.log "$H"/mac/home/.local/share/cp3/mcp.log 2>/dev/null | cut -c1-150 | sed 's/^/    log: /'
	;;
kill) # a holder killed outright: its own machine replaces it at once, another machine waits
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$URL")
	say "start: $(roster)"
	kill -9 "$HP"; sleep 50
	say "RESULT holder killed 50s ago: $(roster) (want astrobot-mac@mac only: the twin cannot know)"
	t0=$(date +%s); HP=$(peer omarchy "$URL")
	say "RESULT new session on the holder's machine, $(( $(date +%s) - t0 ))s after launch: $(roster) (want astrobot@omarchy astrobot-mac@mac)"
	kill -9 "$HP"; HP=$(peer omarchy "$URL")
	say "RESULT killed and relaunched at once (old presence still live): $(roster) (want astrobot@omarchy astrobot-mac@mac)"
	say "RESULT registers of astrobot: $(registers) (want omarchy only)"
	;;
state) # queued mail: the holder is asleep, then gone
	HP=$(peer omarchy "$URL")
	kill -STOP "$HP"; sleep 3
	say "RESULT send to a sleeping holder:"; cp3 send -from tester -to astrobot hello 2>&1 | cut -c1-260 | sed 's/^/    /'
	kill -CONT "$HP"; sleep 2; kill "$HP"; sleep 3
	say "RESULT send after the holder exited:"; cp3 send -from tester -to astrobot hello 2>&1 | cut -c1-260 | sed 's/^/    /'
	tail -3 "$H/omarchy/home/.local/share/cp3/mcp.log" | cut -c1-200 | sed 's/^/    log: /'
	mkdir -p "$H/mac/home/.config"; ln -sfn "$H/.config/cp3" "$H/mac/home/.config/cp3"
	HP=$(peer omarchy "$URL"); kill -9 "$HP"; sleep 35
	say "RESULT holder killed, presence lapsed: [$(roster)]; a claim from another machine: $("${E[@]}" HOME="$H/mac/home" NATS_URL=$URL "$BIN" register -agent astrobot -session s-x 2>&1 | head -1 | cut -c1-90)"
	TMPP=$(peer omarchy "$URL"); say "RESULT release of a live name: $(cp3 release astrobot 2>&1 | cut -c1-90)"; kill -9 "$TMPP"; sleep 35
	cp3 release astrobot
	after=$(timeout 3 "${E[@]}" HOME="$H/mac/home" NATS_URL=$URL "$BIN" register -agent astrobot -session s-x 2>&1 | head -1 || true)
	case $after in
		"registered astrobot"|"registered astrobot "*) say "RESULT after release: $after" ;;
		*) say "RESULT after release: FAILED (want registered astrobot, got [${after:-empty}])"; exit 1 ;;
	esac
	;;
pipe) # stderr's reader is gone: a log line must not end the session, and its exit must free the name
	HP=$(PEERERR=dead peer omarchy "$URL")
	say "RESULT stderr closed, 4s after start: pid [${HP:-none}] roster [$(roster)] (want a pid and astrobot@omarchy)"
	[ -n "${HP:-}" ] && kill "$HP"; sleep 2
	mkdir -p "$H/mac/home/.config"; ln -sfn "$H/.config/cp3" "$H/mac/home/.config/cp3"
	say "RESULT after SIGTERM: roster [$(roster)]; a claim from another machine: $(timeout 3 "${E[@]}" HOME="$H/mac/home" NATS_URL=$URL "$BIN" register -agent astrobot -session s-x 2>&1 | head -1 | cut -c1-80) (want registered)"
	tail -2 "$H/omarchy/home/.local/share/cp3/mcp.log" | cut -c1-160 | sed 's/^/    log: /'
	;;
down) # a power cut: holder and broker die together, every session starts before the broker is back, nobody types /mcp
	HP=$(peer omarchy "$URL"); say "before the cut: $(roster)"
	kill -9 "$HP"; kill -9 "$SRV"; wait "$SRV" 2>/dev/null
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$URL")
	say "RESULT started with the broker down: pids [${HP:-none}] [${TP:-none}] (want two pids: nothing exited)"
	[ -n "${HP:-}" ] && [ -n "${TP:-}" ] || { say "RESULT a session exited while the broker was down"; exit 1; }
	ask() { printf '{"jsonrpc":"2.0","id":%s,"method":"%s"}\n' "$1" "$2" >"$H/omarchy.in"; }
	ask 1 initialize; ask 2 tools/list; sleep 2
	say "RESULT answers while down: $(grep -c '"id":[12][,}]' "$H/omarchy.out") of 2 (want 2)"
	sleep 20; serve; sleep 15
	say "RESULT broker up 15s: roster [$(roster)] (want astrobot@omarchy astrobot-mac@mac), same pids: $(kill -0 "$HP" 2>/dev/null && kill -0 "$TP" 2>/dev/null && echo yes || echo NO)"
	cp3 send --from tester --to astrobot down-mail >/dev/null 2>&1; sleep 3
	say "RESULT mail after joining: shown $(grep -c down-mail "$H/omarchy.shown" 2>/dev/null) time(s) (want 1)"
	;;
bounce) # the broker goes away and comes back with both sessions alive
	HP=$(peer omarchy "$URL"); TP=$(peer mac "$URL")
	say "start: $(roster)"
	bad=0
	for down in 8 8 8 45 45 45; do
		kill "$SRV"; wait "$SRV" 2>/dev/null; sleep "$down"; serve; sleep 45
		r=$(roster); [ "$r" = "astrobot-mac@mac astrobot@omarchy " ] || bad=$((bad + 1))
		say "broker down ${down}s, 45s later: $r"
	done
	say "RESULT rounds that did not end as astrobot@omarchy + astrobot-mac@mac: $bad of 6; registers: $(registers)"
	;;
esac
