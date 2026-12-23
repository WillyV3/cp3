package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// pipeTransport is a transport on a pipe, which can time out like the socket
// Claude hands the server, with idle counting how often the hook ran.
func pipeTransport(t *testing.T) (tr *transport, w *os.File, idle *atomic.Int32) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	idle = new(atomic.Int32)
	return &transport{in: r, deadline: r.SetReadDeadline, idle: func() { idle.Add(1) }}, w, idle
}

// The idle hook is where the server replaces itself, so it must run only
// when nothing of a request is held: never once part of a line has arrived.
func TestTransportIsIdleOnlyWithNothingPending(t *testing.T) {
	tr, w, idle := pipeTransport(t)
	got := make(chan rpcReq, 4)
	go func() {
		for {
			r, err := tr.read()
			if err != nil {
				close(got)
				return
			}
			got <- r
		}
	}()

	time.Sleep(2*idleEvery + idleEvery/2)
	if n := idle.Load(); n < 2 {
		t.Fatalf("quiet for over two periods: the idle hook ran %d times, want at least 2", n)
	}

	w.WriteString(`{"jsonrpc":"2.0","id":1,"me`)
	time.Sleep(idleEvery / 2) // let the half line be read
	before := idle.Load()
	time.Sleep(2*idleEvery + idleEvery/2)
	if n := idle.Load(); n != before {
		t.Fatalf("half a request was pending and the idle hook ran %d more times", n-before)
	}

	// The rest of that line and a whole second request arrive in one write.
	w.WriteString(`thod":"tools/list"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n")
	for _, want := range []string{"tools/list", "ping"} {
		select {
		case r := <-got:
			if r.Method != want {
				t.Fatalf("got request %q, want %q", r.Method, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("request %q never came out", want)
		}
	}
	w.Close()
	select {
	case _, open := <-got:
		if open {
			t.Fatal("a request came out of a closed stdin")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not end when stdin closed")
	}
}

// A new binary is run only after it has been seen unchanged twice, and one
// that was refused is left alone until it changes again.
func TestReloaderWaitsForASettledNewBinary(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "cp3")
	write := func(body string) {
		t.Helper()
		tmp := exe + ".new"
		if err := os.WriteFile(tmp, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, exe); err != nil {
			t.Fatal(err)
		}
	}
	write("one")
	born, _ := os.Stat(exe)
	r := &reloader{exe: exe, born: born}
	now := time.Now()
	look := func() bool { now = now.Add(reloadCheckEvery); return r.ready(now) }

	if look() || look() {
		t.Fatal("ready with the binary it was started from")
	}
	if r.ready(now.Add(time.Second)) {
		t.Fatal("looked again before the check interval")
	}
	write("two")
	if look() {
		t.Fatal("ready on the first sight of a new binary")
	}
	write("two and a half") // still being replaced
	if look() {
		t.Fatal("ready on a binary that changed between two looks")
	}
	if !look() {
		t.Fatal("not ready for a new binary seen unchanged twice")
	}
	r.refuse("test")
	if look() || look() {
		t.Fatal("ready again for a binary that was refused")
	}
	write("three")
	if look() || !look() {
		t.Fatal("a binary that replaced a refused one should be ready on its second look")
	}
	os.Remove(exe)
	if look() {
		t.Fatal("ready with no binary on disk")
	}
}

// A new binary must start and read the roster before a session moves onto it.
func TestProbe(t *testing.T) {
	dir := t.TempDir()
	fake := func(name, script string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := fake("good", `case $1 in version) echo "cp3 9.9.9";; peers) echo '[]';; esac`)
	if v, err := probe(good); err != nil || v != "cp3 9.9.9" {
		t.Fatalf("good binary: %q, %v", v, err)
	}
	for name, script := range map[string]string{
		"noversion": `exit 0`,
		"noconnect": `case $1 in version) echo "cp3 9.9.9";; peers) echo "connect: refused" >&2; exit 1;; esac`,
		"garbage":   `case $1 in version) echo "cp3 9.9.9";; peers) echo "not json";; esac`,
	} {
		if _, err := probe(fake(name, script)); err == nil {
			t.Errorf("%s: probe passed a binary a session cannot use", name)
		}
	}
	leaker := fake("leaker", `case $1 in version) sleep 60 & echo "cp3 9.9.9";; peers) echo '[]';; esac`)
	start := time.Now()
	_, _ = probe(leaker)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("leaker: probe took %v, want <= 5s", d)
	}
}

func TestPollableStdinFailureDoesNotCloseFD0(t *testing.T) {
	if os.Getenv("WANT_CHILD") != "" {
		if f := pollableStdin(); f != nil {
			f.Close()
			t.Fatal("pollableStdin() unexpectedly succeeded on a regular file")
		}
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		var st syscall.Stat_t
		if err := syscall.Fstat(0, &st); err != nil {
			t.Fatalf("fd 0 was closed after pollableStdin failed: %v", err)
		}
		return
	}
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPollableStdinFailureDoesNotCloseFD0$")
	cmd.Env = append(os.Environ(), "WANT_CHILD=1")
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
}
