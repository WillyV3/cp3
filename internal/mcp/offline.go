package mcp

import (
	"errors"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
)

// A session can start before the network is up: after a power cut every
// session on the machine starts at once, and Claude waits 30 seconds for this
// server. Exiting then took the session off the network until someone typed
// /mcp. So when the server cannot be reached, this answers Claude itself and
// keeps dialling; once a dial succeeds it execs the real server in place, the
// same way a reload does. A bad token still fails fast: that is not going to
// fix itself.

const offlineRetry = 5 * time.Second

// unreachable reports whether err means the network or server is not there
// yet, as opposed to a misconfiguration.
func unreachable(err error) bool {
	var ne net.Error
	return errors.Is(err, nats.ErrNoServers) || errors.As(err, &ne)
}

// serveOffline answers Claude until dial succeeds, then calls ready. It
// returns when Claude closes stdin. ready runs only between requests.
func serveOffline(t *transport, why error, dial func() error, ready func()) {
	last := time.Now()
	t.idle = func() {
		if time.Since(last) < offlineRetry {
			return
		}
		last = time.Now()
		if err := dial(); err != nil {
			why = err
			return
		}
		ready()
	}
	note := "cp3 is not connected to the peer network yet (" + why.Error() + "). It retries every 5 seconds and joins by itself; no /mcp needed."
	for {
		req, err := t.read()
		if err != nil {
			return
		}
		switch req.Method {
		case "initialize":
			t.respond(req.ID, map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "claude-peers", "version": "3.0.0"},
				"instructions":    instructions + "\n\n" + note,
			})
		case "notifications/initialized":
		case "tools/list":
			t.respond(req.ID, map[string]any{"tools": toolSchemas})
		case "tools/call":
			toolErr(t, req.ID, "cp3 is not connected to the peer network yet (%v). It retries every 5 seconds and joins by itself; try again shortly.", why)
		default:
			if req.ID != nil {
				t.respondErr(req.ID, -32601, "method not found: "+req.Method)
			}
		}
	}
}

// execServer replaces this process with a fresh image of itself, marked as a
// reload so it keeps the stdin Claude already initialized.
func execServer() {
	exe, err := os.Executable()
	if err != nil {
		logf("network is back, but cannot find own binary: %v", err)
		return
	}
	logf("network is back: starting the server in place")
	err = syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), append(os.Environ(), reloadedEnv+"=1"))
	logf("exec %s: %v", exe, err)
}
