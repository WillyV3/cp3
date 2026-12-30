package mcp

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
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

func TestResolveSessionID(t *testing.T) {
	const uuid = "11111111-2222-4333-8444-555555555555"
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	fallback := func() string { return "s-4242" }
	cases := []struct {
		name   string
		getenv func(string) string
		args   string
		want   string
	}{
		{"fresh without resume uses fallback", env(nil), "claude", "s-4242"},
		{"fresh with resume uuid uses uuid", env(nil), "claude --resume " + uuid, uuid},
		{"fresh with explicit env overrides resume uuid", env(map[string]string{sessionIDEnv: "explicit-1"}), "claude --resume " + uuid, "explicit-1"},
		{"reloaded from old binary without env keeps fallback despite parent uuid", env(map[string]string{reloadedEnv: "1"}), "claude --resume " + uuid, "s-4242"},
		{"reloaded with carried s-pid keeps s-pid despite parent uuid", env(map[string]string{reloadedEnv: "1", sessionIDEnv: "s-4242"}), "claude --resume " + uuid, "s-4242"},
		{"reloaded with carried uuid keeps uuid", env(map[string]string{reloadedEnv: "1", sessionIDEnv: uuid}), "claude --resume " + uuid, uuid},
		{"reloaded without resume uses fallback", env(map[string]string{reloadedEnv: "1"}), "claude", "s-4242"},
	}
	for _, c := range cases {
		if got := resolveSessionID(c.getenv, c.args, fallback); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestReloadEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "CLAUDE_SESSION_ID=old-id", "CP3_RELOADED=1", "HOME=/tmp/h"}
	got := reloadEnv(base, "s-99")
	var relCount, sessCount int
	var relVal, sessVal string
	for _, kv := range got {
		switch {
		case strings.HasPrefix(kv, reloadedEnv+"="):
			relCount++
			relVal = strings.TrimPrefix(kv, reloadedEnv+"=")
		case strings.HasPrefix(kv, sessionIDEnv+"="):
			sessCount++
			sessVal = strings.TrimPrefix(kv, sessionIDEnv+"=")
		}
	}
	if relCount != 1 || relVal != "1" {
		t.Errorf("CP3_RELOADED count=%d val=%q, want 1 and \"1\" (%v)", relCount, relVal, got)
	}
	if sessCount != 1 || sessVal != "s-99" {
		t.Errorf("CLAUDE_SESSION_ID count=%d val=%q, want 1 and \"s-99\" (%v)", sessCount, sessVal, got)
	}
}

func TestReloadUpgradePreservesName(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-binary reload e2e in -short mode")
	}
	repoRootOut, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	repoRoot := strings.TrimSpace(string(repoRootOut))

	buildDir := t.TempDir()
	// Extract old commit 10086b3 into a temp folder and build it with a distinct version.
	oldSrc := filepath.Join(buildDir, "old-src")
	if err := os.MkdirAll(oldSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	archCmd := exec.Command("git", "-C", repoRoot, "archive", "10086b3")
	tarCmd := exec.Command("tar", "-x", "-C", oldSrc)
	archOut, err := archCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	tarCmd.Stdin = archOut
	if err := tarCmd.Start(); err != nil {
		t.Fatalf("tar start: %v", err)
	}
	if err := archCmd.Run(); err != nil {
		t.Fatalf("git archive 10086b3: %v", err)
	}
	if err := tarCmd.Wait(); err != nil {
		t.Fatalf("tar extract: %v", err)
	}

	goBuildEnv := func() []string {
		var out []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOME=") {
				continue
			}
			out = append(out, kv)
		}
		if origHome != "" {
			out = append(out, "HOME="+origHome)
		}
		return out
	}()

	buildCP3 := func(srcDir, outPath, ver string) {
		t.Helper()
		cmd := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+ver, "-o", outPath, "./cmd/cp3")
		cmd.Dir = srcDir
		cmd.Env = goBuildEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s (%s): %v\n%s", ver, srcDir, err, out)
		}
	}

	oldBin := filepath.Join(buildDir, "cp3-old")
	new1Bin := filepath.Join(buildDir, "cp3-new1")
	new2Bin := filepath.Join(buildDir, "cp3-new2")
	buildCP3(oldSrc, oldBin, "0.1.0-old")
	_ = os.RemoveAll(oldSrc)
	buildCP3(repoRoot, new1Bin, "0.2.0-new1")
	buildCP3(repoRoot, new2Bin, "0.3.0-new2")

	// Tiny stand-in Claude parent whose argv carries --resume <uuid> and keeps
	// stdin open for its `cp3 mcp` child.
	fakeClaudeSrc := filepath.Join(buildDir, "fakeclaude.go")
	const fakeClaudeCode = `package main

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func main() {
	cmd := exec.Command(os.Getenv("CP3_TEST_BIN"), "mcp")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(2)
	}
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-ch
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}()
	if err := cmd.Wait(); err != nil {
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(fakeClaudeSrc, []byte(fakeClaudeCode), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeClaudeBin := filepath.Join(buildDir, "claude")
	fcCmd := exec.Command("go", "build", "-o", fakeClaudeBin, fakeClaudeSrc)
	fcCmd.Env = goBuildEnv
	if out, err := fcCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakeclaude: %v\n%s", err, out)
	}

	installBin := func(t *testing.T, dst, src string) {
		t.Helper()
		tmp := dst + ".tmp"
		_ = os.Remove(tmp)
		if err := os.Link(src, tmp); err != nil {
			in, err := os.Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				t.Fatal(err)
			}
			if err := out.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(tmp, dst); err != nil {
			t.Fatal(err)
		}
	}

	startInbox := func(t *testing.T, sockPath string) <-chan string {
		t.Helper()
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen inbox %s: %v", sockPath, err)
		}
		t.Cleanup(func() { ln.Close() })
		ch := make(chan string, 16)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					sc := bufio.NewScanner(c)
					for sc.Scan() {
						ch <- sc.Text()
					}
				}(conn)
			}
		}()
		return ch
	}

	waitMail := func(t *testing.T, ch <-chan string, needle string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case msg := <-ch:
				if strings.Contains(msg, needle) {
					return
				}
			case <-deadline:
				t.Fatalf("mail containing %q was not delivered to inbox socket within 10s", needle)
			}
		}
	}

	waitPeerVersion := func(t *testing.T, c *peers.Client, wantName, wantVer string, timeout time.Duration) peers.Peer {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			list, err := c.Peers(context.Background())
			if err == nil {
				if len(list) > 1 {
					var names []string
					for _, p := range list {
						names = append(names, p.Agent+"("+p.Version+"/"+p.Session+")")
					}
					t.Fatalf("expected single peer %q, got multiple peers on roster: %v", wantName, names)
				}
				if len(list) == 1 {
					p := list[0]
					if p.Agent != wantName {
						t.Fatalf("peer renamed to %q (version=%s session=%s), want %q", p.Agent, p.Version, p.Session, wantName)
					}
					if p.Version == wantVer {
						return p
					}
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		list, _ := c.Peers(context.Background())
		t.Fatalf("timed out waiting for %q at version %q; roster=%+v", wantName, wantVer, list)
		return peers.Peer{}
	}

	startSeat := func(t *testing.T, natsURL, homeDir, workDir, binPath, sockPath, resumeUUID string) {
		t.Helper()
		cmd := exec.Command(fakeClaudeBin, "--resume", resumeUUID)
		cmd.Dir = workDir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + homeDir,
			"NATS_URL=" + natsURL,
			"CLAUDE_PEERS_MACHINE=reloadbox",
			"CLAUDE_CODE_MESSAGING_SOCKET=" + sockPath,
			"CP3_TEST_BIN=" + binPath,
		}
		inPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stderrPath := filepath.Join(homeDir, "mcp-stderr.log")
		stderrFile, err := os.Create(stderrPath)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = stderrFile
		if err := cmd.Start(); err != nil {
			t.Fatalf("start fakeclaude: %v", err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = inPipe.Close()
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
			stderrFile.Close()
			if t.Failed() {
				if b, err := os.ReadFile(stderrPath); err == nil && len(b) > 0 {
					t.Logf("mcp stderr:\n%s", string(b))
				}
			}
		})
	}

	t.Run("old_to_new_to_new", func(t *testing.T) {
		t.Parallel()
		ns := runServer(t)
		c, err := peers.Connect(ns.ClientURL(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.Setup(context.Background()); err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()
		homeDir := filepath.Join(dir, "home")
		workDir := filepath.Join(dir, "seat-old")
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		binPath := filepath.Join(dir, "cp3")
		installBin(t, binPath, oldBin)
		sockPath := filepath.Join(dir, "inbox.sock")
		inboxCh := startInbox(t, sockPath)

		const uuid1 = "11111111-2222-4333-8444-555555555555"
		startSeat(t, ns.ClientURL(), homeDir, workDir, binPath, sockPath, uuid1)

		p0 := waitPeerVersion(t, c, "seat-old", "0.1.0-old", 15*time.Second)
		if !strings.HasPrefix(p0.Session, "s-") {
			t.Fatalf("old binary session = %q, want s-<pid>", p0.Session)
		}

		if _, err := c.Send(context.Background(), peers.Message{From: "tester", To: "seat-old", Content: "mail-before-reload"}); err != nil {
			t.Fatalf("send before reload: %v", err)
		}
		waitMail(t, inboxCh, "mail-before-reload")

		// Install new1 over the live binary and wait for hot-reload.
		installBin(t, binPath, new1Bin)
		p1 := waitPeerVersion(t, c, "seat-old", "0.2.0-new1", 40*time.Second)
		if p1.PID != p0.PID {
			t.Errorf("after reload 1: pid changed %d -> %d", p0.PID, p1.PID)
		}
		if p1.Session != p0.Session {
			t.Errorf("after reload 1: session changed %q -> %q", p0.Session, p1.Session)
		}
		if _, err := c.Send(context.Background(), peers.Message{From: "tester", To: "seat-old", Content: "mail-after-reload-1"}); err != nil {
			t.Fatalf("send after reload 1: %v", err)
		}
		waitMail(t, inboxCh, "mail-after-reload-1")

		// Install new2 over new1 and wait for second hot-reload.
		installBin(t, binPath, new2Bin)
		p2 := waitPeerVersion(t, c, "seat-old", "0.3.0-new2", 40*time.Second)
		if p2.PID != p0.PID {
			t.Errorf("after reload 2: pid changed %d -> %d", p0.PID, p2.PID)
		}
		if p2.Session != p0.Session {
			t.Errorf("after reload 2: session changed %q -> %q", p0.Session, p2.Session)
		}
		if _, err := c.Send(context.Background(), peers.Message{From: "tester", To: "seat-old", Content: "mail-after-reload-2"}); err != nil {
			t.Fatalf("send after reload 2: %v", err)
		}
		waitMail(t, inboxCh, "mail-after-reload-2")
	})

	t.Run("new_to_new", func(t *testing.T) {
		t.Parallel()
		ns := runServer(t)
		c, err := peers.Connect(ns.ClientURL(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.Setup(context.Background()); err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()
		homeDir := filepath.Join(dir, "home")
		workDir := filepath.Join(dir, "seat-new")
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		binPath := filepath.Join(dir, "cp3")
		installBin(t, binPath, new1Bin)
		sockPath := filepath.Join(dir, "inbox.sock")
		inboxCh := startInbox(t, sockPath)

		const uuid2 = "22222222-3333-4444-8555-666666666666"
		startSeat(t, ns.ClientURL(), homeDir, workDir, binPath, sockPath, uuid2)

		p0 := waitPeerVersion(t, c, "seat-new", "0.2.0-new1", 15*time.Second)
		if p0.Session != uuid2 {
			t.Fatalf("new binary fresh session = %q, want %q", p0.Session, uuid2)
		}

		// Install new2 over new1 and wait for hot-reload.
		installBin(t, binPath, new2Bin)
		p1 := waitPeerVersion(t, c, "seat-new", "0.3.0-new2", 40*time.Second)
		if p1.PID != p0.PID {
			t.Errorf("after reload: pid changed %d -> %d", p0.PID, p1.PID)
		}
		if p1.Session != uuid2 {
			t.Errorf("after reload: session changed %q -> %q", uuid2, p1.Session)
		}
		if _, err := c.Send(context.Background(), peers.Message{From: "tester", To: "seat-new", Content: "mail-after-new-reload"}); err != nil {
			t.Fatalf("send after new reload: %v", err)
		}
		waitMail(t, inboxCh, "mail-after-new-reload")
	})
}
