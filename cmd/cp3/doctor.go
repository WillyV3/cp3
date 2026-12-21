package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	peers "github.com/WillyV3/cp3"
	"github.com/WillyV3/cp3/internal/claudecode"
)

// cmdDoctor walks the setup chain in dependency order and says the one thing
// that's wrong. Every support question becomes "run cp3 doctor".
// readCfg returns ~/.config/cp3/<name> contents, or "".
func readCfg(home, name string) string {
	b, err := os.ReadFile(filepath.Join(home, ".config", "cp3", name))
	if err != nil {
		return ""
	}
	return string(b)
}

// identityVerdict is doctor's "my identity" line. who is the name a cp3
// command run here sends as; dirName is what a session STARTED in this
// directory would ask for (dirSrc is ResolveIdentity's source, marker the file
// it came from). The two differ once a session has renamed itself, and judging
// the directory's name then failed a healthy session (inspiron, 2026-11-23).
// An empty detail means there is no identity here and nothing to report.
func identityVerdict(who claudecode.Session, dirName, dirSrc, marker string, roster []peers.Peer) (ok, warn bool, detail string) {
	live := func(name string) bool {
		return slices.ContainsFunc(roster, func(p peers.Peer) bool { return p.Agent == name })
	}
	if who.Source == "mcp" { // run from inside a session: judge the name it holds
		switch want := who.MCP.Wanted; {
		case !live(who.Name):
			return false, false, fmt.Sprintf("this session is %q, which is NOT on the roster — messages to it go nowhere", who.Name)
		case want != "" && want != who.Name:
			return true, true, fmt.Sprintf("this session is %q: it wanted %q, which another session holds", who.Name, want)
		case marker != "" && dirName != who.Name:
			return true, true, fmt.Sprintf("this session is %q and on the roster, but the next one started here will ask for %q (from %s)", who.Name, dirName, marker)
		}
		return true, false, fmt.Sprintf("%q (this session) is on the roster", who.Name)
	}
	if dirName == "" {
		return true, false, ""
	}
	from := dirSrc
	if marker != "" {
		from = marker
	}
	if live(dirName) {
		return true, false, fmt.Sprintf("%q (from %s) is on the roster", dirName, from)
	}
	// A dir nobody is working in has no peer, and that is not a fault: FAIL
	// only when a session here is running under some other name.
	for _, p := range roster {
		if peers.SameMachine(p.Machine, who.Machine) && p.Cwd == who.Cwd {
			return false, false, fmt.Sprintf("%q (from %s) is NOT on the roster, but %q is running in this dir — messages to %q go nowhere", dirName, from, p.Agent, dirName)
		}
	}
	return true, true, fmt.Sprintf("%q (from %s) is NOT on the roster — no session in this dir", dirName, from)
}

func cmdDoctor(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	fs.Parse(args)
	tty := stdoutIsTTY()
	failed := false
	var firstFix string

	report := func(ok bool, warn bool, what, detail, fix string) {
		tag := paint(tty, cGreen, "PASS")
		if warn {
			tag = paint(tty, cYellow, "WARN")
		} else if !ok {
			tag = paint(tty, cRed, "FAIL")
			failed = true
			if firstFix == "" {
				firstFix = fix
			}
		}
		fmt.Printf("%s  %-18s %s\n", tag, what, detail)
	}

	// 0. version: "what is the fleet running" had no answer, and every
	// incident this month was a divergence problem. Fleet machines track
	// releases; only the development box runs an untagged build.
	build := version
	if build == "dev" {
		build = "dev (untagged build — expected only on the machine where cp3 is developed)"
	}
	report(true, version == "dev", "version", build, "")

	// 1. config: where do url + token come from?
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	urlSrc := "localhost default (auto-serves on demand)"
	if os.Getenv("NATS_URL") != "" {
		urlSrc = "env NATS_URL"
	} else if _, err := os.Stat(filepath.Join(home, ".config", "cp3", "url")); err == nil {
		urlSrc = "~/.config/cp3/url"
	}
	report(true, false, "config", peers.URLFromEnv()+" via "+urlSrc, "")

	// The xps outage: an MCP env var pinned localhost while the config file
	// pointed at the fleet, so sessions registered on an island of one and
	// every check passed. If the two disagree, say so — the env wins, and
	// that is exactly what nobody expects.
	if envURL := os.Getenv("NATS_URL"); envURL != "" {
		if fileURL := strings.TrimSpace(readCfg(home, "url")); fileURL != "" && fileURL != envURL {
			report(false, false, "network split",
				fmt.Sprintf("NATS_URL=%s overrides ~/.config/cp3/url=%s — this session is on a DIFFERENT network than the fleet", envURL, fileURL),
				"unset NATS_URL, or remove it from the claude-peers env block in ~/.claude.json")
		}
	}

	// 2. server reachable + authed (one dial answers both).
	c, err := peers.ConnectFromEnv()
	if err != nil {
		report(false, false, "server", err.Error(),
			"is the server up? check the url/token in ~/.config/cp3/")
	} else {
		defer c.Close()
		report(true, false, "server", "connected + authenticated", "")
	}

	// 3-5 need the connection.
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		list, perr := c.Peers(ctx)
		switch {
		case perr != nil:
			report(false, false, "presence", perr.Error(), "server reachable but JetStream unhealthy — check server logs")
		case len(list) == 0:
			report(true, true, "presence", "0 peers online (network idle or brand new)", "")
		default:
			report(true, false, "presence", fmt.Sprintf("%d peers online", len(list)), "")
		}

		// "8 peers online" says the NETWORK is healthy; it says nothing about
		// whether THIS session is reachable. doctor reported ALL PASS through
		// a total registration outage on xps because it never asked that.
		dirName, dirSrc := peers.ResolveIdentity(cwd, "")
		marker := ""
		if dirSrc == "file" {
			marker = peers.MarkerPath(cwd)
		}
		who := claudecode.Describe(os.Getppid(), cwd)
		if ok, warn, detail := identityVerdict(who, dirName, dirSrc, marker, list); detail != "" {
			report(ok, warn, "my identity", detail,
				"a session here holds another name; check `cp3 peers`, or for a stale ~/.local/share/cp3/by-claude-pid state file")
		}

		if cs, cerr := c.Consumers(ctx); cerr == nil {
			stale := 0
			now := time.Now()
			for _, s := range cs {
				if consumerVerdict(s, now) == "STALE" {
					stale++
				}
			}
			report(stale == 0, stale > 0, "consumers",
				fmt.Sprintf("%d total, %d stale", len(cs), stale),
				"")
		} else {
			report(true, true, "consumers", "stream not created yet (first agent creates it)", "")
		}
	}

	// 6. Claude Code gets mail through the claude-peers MCP server.
	ok, deliveryDetail := claudeDelivery(home)
	report(ok, false, "claude delivery", deliveryDetail, "cp3 setup")

	// 7. identity: what would THIS dir be called?
	name, source := peers.ResolveIdentity(cwd, "")
	report(name != "", false, "identity",
		fmt.Sprintf("%q (from %s)", name, source),
		"cd into a project dir, or set CLAUDE_PEERS_AGENT")

	fmt.Println()
	if failed {
		fmt.Printf("%s %s\n", paint(tty, cRed, "→ fix:"), firstFix)
		os.Exit(1)
	}
	fmt.Println(paint(tty, cGreen, "everything healthy") + paint(tty, cDim, " — start claude as usual"))
}

// claudeDelivery reports whether a runnable claude-peers MCP entry exists in
// ~/.claude.json: that server is how Claude Code receives cp3 mail.
func claudeDelivery(home string) (ok bool, detail string) {
	b, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return false, "no ~/.claude.json"
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	json.Unmarshal(b, &cfg)
	e, found := cfg.MCPServers["claude-peers"]
	if !found {
		return false, "no claude-peers entry in ~/.claude.json"
	}
	if _, err := exec.LookPath(e.Command); err != nil {
		return false, "mcp entry present but command not executable: " + e.Command
	}
	return true, "mcp claude-peers → " + e.Command
}
