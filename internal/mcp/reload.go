package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// A cp3 release used to reach a session only when the session restarted,
// because Claude owns this process and its stdio. So the server replaces
// itself instead: when the binary it was started from has changed on disk,
// it execs the new one in place. Same pid, same stdin and stdout, same
// parent, so Claude sees nothing; and the roster session id is the pid, so
// the new image finds its own presence record and state file and carries on
// under the same name. CP3_NO_RELOAD=1 turns it off.

const (
	reloadCheckEvery = 10 * time.Second // how often the binary is looked at
	reloadedEnv      = "CP3_RELOADED"   // set for an image that was exec'd by a reload
)

// reloader watches the file this process was started from.
type reloader struct {
	exe     string
	born    os.FileInfo // the file this image came from
	seen    os.FileInfo // a different file, waiting to be seen unchanged once more
	refused os.FileInfo // a different file that failed its check or its exec
	checked time.Time
}

func newReloader() *reloader {
	if os.Getenv("CP3_NO_RELOAD") != "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	born, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	return &reloader{exe: exe, born: born}
}

func sameBinary(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// ready reports whether a new binary is in place: a file that differs from
// the one this image came from and has not changed between two looks, so a
// copy still being written is never run.
func (r *reloader) ready(now time.Time) bool {
	if now.Sub(r.checked) < reloadCheckEvery {
		return false
	}
	r.checked = now
	cur, err := os.Stat(r.exe)
	if err != nil || sameBinary(cur, r.born) || sameBinary(cur, r.refused) {
		r.seen = nil
		return false
	}
	if !sameBinary(cur, r.seen) {
		r.seen = cur
		return false
	}
	return true
}

// refuse gives up on the binary now in place, until it changes again.
func (r *reloader) refuse(why any) {
	r.refused, r.seen = r.seen, nil
	fmt.Fprintf(os.Stderr, "[cp3-mcp] not reloading into %s: %v\n", r.exe, why)
}

// maybeReload is the transport's idle hook, so it runs on the goroutine that
// owns stdin, at a moment when no request is being read or handled.
func (s *server) maybeReload() {
	r := s.reload
	if !r.ready(time.Now()) {
		return
	}
	// A reload while the link is down would trade a server that recovers by
	// itself for one that has to reconnect before it can do anything.
	if !s.c.NATS().IsConnected() {
		r.seen = nil
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	out, err := exec.CommandContext(ctx, r.exe, "version").Output()
	cancel()
	if err != nil || !strings.HasPrefix(string(out), "cp3 ") {
		r.refuse(fmt.Sprintf("`version` gave %q, %v", strings.TrimSpace(string(out)), err))
		return
	}
	if !s.busy.TryLock() {
		r.checked = time.Time{} // mid-delivery or mid-heartbeat: look again in a second
		return
	}
	// The ack for the last message shown may still be in the client's buffer.
	s.c.NATS().FlushTimeout(2 * time.Second)
	s.c.NATS().FlushTimeout(2 * time.Second)
	s.writeState()
	s.t.mu.Lock() // no half-written response
	fmt.Fprintf(os.Stderr, "[cp3-mcp] reloading into %s (%s)\n", r.exe, strings.TrimSpace(string(out)))
	env := append(os.Environ(), reloadedEnv+"=1")
	err = syscall.Exec(r.exe, append([]string{r.exe}, os.Args[1:]...), env)
	// Only reached when the exec did not happen: carry on as before. The name
	// is deliberately never released on the way out. A freed name goes to
	// whoever is waiting for it.
	s.t.mu.Unlock()
	s.busy.Unlock()
	r.refuse(err)
}

// patientIfReloaded runs f, and for an image that a reload started keeps
// trying for two minutes. A fresh start may fail fast, since Claude reports
// it; a reloaded one is already serving a session and has nobody to tell.
func patientIfReloaded(f func() error) error {
	err := f()
	for i := 0; err != nil && os.Getenv(reloadedEnv) != "" && i < 60; i++ {
		time.Sleep(2 * time.Second)
		err = f()
	}
	return err
}

// pollableStdin returns stdin as a file whose reads can time out, or nil
// when it cannot be made one. It switches fd 0 to non-blocking, which is
// only safe when stdin is its own object: on a shared one (a terminal) the
// flag would also apply to stdout.
func pollableStdin() *os.File {
	in, err := os.Stdin.Stat()
	if err != nil {
		return nil
	}
	if out, err := os.Stdout.Stat(); err != nil || os.SameFile(in, out) {
		return nil
	}
	// An image started by a reload inherits fd 0 already non-blocking, and the
	// runtime has it in the poller as os.Stdin. A second file on the same fd
	// cannot be registered again, so use the one that is there.
	if os.Stdin.SetReadDeadline(time.Time{}) == nil {
		return os.Stdin
	}
	if err := syscall.SetNonblock(0, true); err != nil {
		return nil
	}
	f := os.NewFile(0, "stdin")
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		syscall.SetNonblock(0, false)
		return nil
	}
	return f
}
