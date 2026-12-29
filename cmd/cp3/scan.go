package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	peers "github.com/WillyV3/cp3"
)

// cmdScan prints what the retained log says about the network's health: one
// read of the log, the roster and the inboxes, no changes. It answers "is
// mail arriving, and is anything churning" without a tour of five commands.
func cmdScan() {
	c := connect()
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// ponytail: the replay is over when the log goes quiet for two seconds. A
	// network that never goes that quiet needs a stop at the last sequence.
	quiet := time.AfterFunc(10*time.Second, cancel)
	var mu sync.Mutex // Watch can return while its handler is still running
	var events []peers.Envelope
	if err := c.Watch(ctx, true, func(e peers.Envelope) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		quiet.Reset(2 * time.Second)
	}); err != nil {
		fmt.Fprintln(os.Stderr, "scan:", err)
		os.Exit(1)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	roster, err := c.Peers(rctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scan: roster not read:", err)
	}
	inboxes, err := c.Consumers(rctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scan: inboxes not read:", err)
	}
	mu.Lock()
	defer mu.Unlock()
	writeScan(os.Stdout, events, roster, inboxes, time.Now())
}

func writeScan(w io.Writer, events []peers.Envelope, roster []peers.Peer, inboxes []peers.ConsumerStatus, now time.Time) {
	if len(events) == 0 {
		fmt.Fprintln(w, "the log holds no events")
		return
	}
	at := func(ms int64) string { return time.UnixMilli(ms).Format("Jan 2 15:04") }
	sent := map[string]peers.Message{}
	shown := map[string]int64{}
	var replied, ended int
	registers, reasons := map[string]int{}, map[string]int{}
	for _, e := range events {
		switch e.Type {
		case peers.EventMessage:
			var m peers.Message
			if json.Unmarshal(e.Data, &m) == nil {
				sent[m.ID] = m
			}
		case peers.EventReceipt:
			var r peers.Receipt
			if json.Unmarshal(e.Data, &r) != nil {
				continue
			}
			if r.State == "replied" {
				replied++
			} else if _, seen := shown[r.ID]; !seen {
				shown[r.ID] = r.TS
			}
		case peers.EventRegister:
			var p peers.Peer
			if json.Unmarshal(e.Data, &p) == nil {
				registers[p.Agent]++
				reasons[cmp.Or(p.Why, "unstated")]++
			}
		case peers.EventDeregister:
			ended++
		}
	}
	unshown, slow := map[string]int{}, map[string]int{}
	var waits []int64
	for id, m := range sent {
		ts, ok := shown[id]
		switch {
		case !ok:
			unshown[m.To]++
		case ts-m.TS > (10 * time.Minute).Milliseconds():
			slow[m.To]++
		}
		if ok {
			waits = append(waits, ts-m.TS)
		}
	}
	slices.Sort(waits)
	median := "-"
	if len(waits) > 0 {
		median = (time.Duration(waits[len(waits)/2]) * time.Millisecond).Round(time.Second).String()
	}
	versions, states := map[string]int{}, map[string]int{}
	for _, p := range roster {
		versions[cmp.Or(p.Version, "pre-0.6")]++
		states[cmp.Or(p.State, "unreported")]++
	}
	var stale []string
	boxes := 0
	for _, cs := range inboxes {
		name, ok := strings.CutPrefix(cs.Name, "inbox-")
		if !ok {
			continue // a watcher's consumer, this scan's own included
		}
		boxes++
		if consumerVerdict(cs, now) == "STALE" {
			stale = append(stale, fmt.Sprintf("%s (%d unread)", name, cs.Pending))
		}
	}

	fmt.Fprintf(w, "log        %s to %s, %d events\n", at(events[0].TS), at(events[len(events)-1].TS), len(events))
	fmt.Fprintf(w, "messages   %d sent, %d shown (median wait %s), %d answered\n", len(sent), len(waits), median, replied)
	fmt.Fprintf(w, "unshown    %s\n", tally(unshown))
	fmt.Fprintf(w, "slow       %s  (shown more than 10m after sending)\n", tally(slow))
	fmt.Fprintf(w, "registers  %s\n", tally(registers))
	fmt.Fprintf(w, "  why      %s\n", tally(reasons))
	fmt.Fprintf(w, "ended      %d said goodbye; every other name that went away lapsed\n", ended)
	fmt.Fprintf(w, "roster     %d up; cp3 %s; state %s\n", len(roster), names(versions), names(states))
	fmt.Fprintf(w, "behind     %s\n", behind(roster))
	fmt.Fprintf(w, "inboxes    %d, stale with mail: %s\n", boxes, cmp.Or(strings.Join(stale, ", "), "none"))
}

// tally is the total, then names.
func tally(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	total := 0
	for _, n := range m {
		total += n
	}
	return fmt.Sprintf("%d: %s", total, names(m))
}

// names renders counts largest first, the top five named and the rest counted.
func names(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(m[b], m[a]), cmp.Compare(a, b)) })
	parts := []string{}
	for i, k := range keys {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("%d more", len(keys)-5))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// isReleaseVersion reports whether v starts with an ASCII digit ("0.8.3"),
// excluding local developer builds ("dev") and unreported ("") rows.
func isReleaseVersion(v string) bool {
	return len(v) > 0 && v[0] >= '0' && v[0] <= '9'
}

// targetVersion is the newest release version across localVersion and the
// roster. "" when only dev or unreported versions exist.
func targetVersion(localVersion string, roster []peers.Peer) string {
	best := ""
	if isReleaseVersion(localVersion) {
		best = localVersion
	}
	for _, p := range roster {
		if isReleaseVersion(p.Version) && versionLess(best, p.Version) {
			best = p.Version
		}
	}
	return best
}

// peerBehind reports whether peerVersion is older than target. Local "dev"
// builds are intentional and are not marked behind.
func peerBehind(peerVersion, target string) bool {
	if target == "" || peerVersion == "dev" {
		return false
	}
	return versionLess(peerVersion, target)
}

// behind names every live session on an older cp3 than targetVersion(version, roster):
// those are the sessions a /mcp (or a restart) would bring up to date.
func behind(roster []peers.Peer) string {
	return behindTarget(roster, targetVersion(version, roster))
}

func behindTarget(roster []peers.Peer, target string) string {
	var old []string
	for _, p := range roster {
		if peerBehind(p.Version, target) {
			old = append(old, fmt.Sprintf("%s (%s %s)", p.Agent, p.Machine, cmp.Or(p.Version, "pre-0.6")))
		}
	}
	if len(old) == 0 {
		return "none"
	}
	slices.Sort(old)
	return fmt.Sprintf("%d on cp3 older than %s: %s", len(old), target, strings.Join(old, ", "))
}

// versionLess compares dotted release numbers; "" (a build too old to say) is
// older than any, and a non-number part counts as 0.
func versionLess(a, b string) bool {
	if a == b || b == "" {
		return false
	}
	if a == "" {
		return true
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}
