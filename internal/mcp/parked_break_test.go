package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

// pair is a front (F, parent parked) and a bg job's server (B) on one broker
// and one HOME, both wanting name. F holds it via a real Claim (so a lease
// exists, as in production); B starts unnamed, as the real job server does
// when CLAUDE_PEERS_AGENT is inherited and F still holds the name.
func pair(t *testing.T, name string) (f, b *server, fPosts, bPosts *postLog) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ns := runServer(t)
	mk := func(session string, parent int) (*server, *postLog) {
		c, err := peers.Connect(ns.ClientURL(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if err := c.Setup(context.Background()); err != nil {
			t.Fatal(err)
		}
		pl := &postLog{}
		s := &server{
			t: &transport{out: &bytes.Buffer{}}, c: c, machine: "testbox", cwd: "/test",
			session: session, parentPID: parent, configured: name, post: pl.post,
		}
		return s, pl
	}
	f, fPosts = mk("sess-front", 4300)
	b, bPosts = mk("sess-job", os.Getpid()) // the job process is "alive": it is this test binary
	p := f.peer("start")
	p.Agent = name
	if _, err := f.c.Claim(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.setName(name)
	return
}

type postLog struct {
	mu    sync.Mutex
	texts []string
}

func (p *postLog) post(s string) error {
	p.mu.Lock()
	p.texts = append(p.texts, s)
	p.mu.Unlock()
	return nil
}

func (p *postLog) has(sub string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.texts {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func parkFront(t *testing.T, frontPID int, jobPID int, procStart string) {
	t.Helper()
	writeClaudeSession(t, frontPID, fmt.Sprintf(`{"pid":%d,"kind":"interactive","parkedJobId":"a8607d75"}`, frontPID))
	body := fmt.Sprintf(`{"pid":%d,"kind":"bg","jobId":"a8607d75"`, jobPID)
	if procStart != "" {
		body += fmt.Sprintf(`,"procStart":%q`, procStart)
	}
	writeClaudeSession(t, jobPID, body+"}")
}

// FINDING 1 (real bug). park sets the name to "" before knowing Release
// worked, and the next tick returns early because cur == "". One failed
// Release (broker blip, laptop wake, 2s timeout) leaves the 12h lease owned
// by F's still-alive process: B can never claim, F never retries, nobody
// holds the name. Proven with a cancelled ctx standing in for the timeout and
// a 31s wait so the presence TTL (30s) is out of the picture.
func TestBreakParkReleaseFailureStrandsName(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the 30s presence TTL")
	}
	f, b, _, _ := pair(t, "rover")
	parkFront(t, f.parentPID, os.Getpid(), "")

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	f.tick(dead) // Release fails: "release \"rover\": context canceled"
	if f.name() != "rover" {
		t.Fatalf("after failed Release, F should keep name to retry, name=%q", f.name())
	}
	f.tick(context.Background()) // a healthy tick retries the release
	if f.name() != "" {
		t.Fatalf("after healthy retry, F should have parked, name=%q", f.name())
	}

	time.Sleep(31 * time.Second) // presence TTL gone; only the lease remains
	b.tick(context.Background())
	if b.name() != "rover" {
		p := b.peer("probe")
		p.Agent = "rover"
		holder, err := b.c.Claim(context.Background(), p)
		t.Fatalf("job server could not take the name F gave up: name=%q, claim err=%v holder=%+v (lease lasts 12h)", b.name(), err, holder)
	}
}

// FINDING 2 (real bug, needs a crash + pid reuse). The job's file survives a
// crash; its pid, reused by an unrelated process, reads alive, so F stays
// parked (unnamed, no collision notice) while the name sits free. procStart
// in the file equals /proc/<pid>/stat field 22 on real files, so a mismatch
// proves reuse.
func TestBreakParkedJobPidReused(t *testing.T) {
	f, _, _, _ := pair(t, "rover")
	parkFront(t, f.parentPID, os.Getpid(), "1") // live pid, wrong start time
	if got := parkedJob(f.parentPID); got != "" {
		t.Errorf("parkedJob trusted a reused pid (procStart mismatch): got %q, want \"\"", got)
	}
	f.tick(context.Background()) // parks and releases
	f.tick(context.Background()) // name is free; should reclaim
	if f.name() != "rover" {
		t.Errorf("front stayed parked behind a reused job pid: name=%q", f.name())
	}
}

// Hand-over (expected to pass): a message F acks while parked but before its
// tick parks reaches B through the shared spool when B reclaims.
func TestBreakHandOverViaSpool(t *testing.T) {
	f, b, fPosts, bPosts := pair(t, "rover")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { f.setPushCancel(nil); b.setPushCancel(nil); cancel() })
	pctx, pcancel := context.WithCancel(ctx)
	f.setPushCancel(pcancel)
	go f.pushLoop(pctx, "rover")

	parkFront(t, f.parentPID, os.Getpid(), "")
	m := peers.Message{ID: peers.NewID(), From: "asker", To: "rover", Content: "handover-ping"}
	if _, err := f.c.Send(ctx, m); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(spoolRead("rover")) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	f.tick(ctx) // park
	b.tick(ctx) // reclaim + spool replay
	deadline = time.Now().Add(3 * time.Second)
	for !bPosts.has("handover-ping") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !bPosts.has("handover-ping") {
		t.Fatalf("message acked by parked F never reached B; spool=%+v", spoolRead("rover"))
	}
	if fPosts.has("handover-ping") {
		t.Error("parked F posted the message")
	}
	st, err := b.c.Status(ctx, m.ID)
	if err != nil || st.Shown == nil {
		t.Errorf("no shown receipt after hand-over: %+v %v", st, err)
	}
}

// Flapping: torn reads of the job file (Claude Code rewrites session files in
// place; inode stays the same across updates) inside the window before B
// reclaims make F take the name back once per glitch. Bounded, not a
// sustained ping-pong: once B holds the name F's claim just fails.
func TestBreakTornJobFileBeforeJobReclaims(t *testing.T) {
	f, b, fPosts, _ := pair(t, "rover")
	ctx := context.Background()
	t.Cleanup(func() { f.setPushCancel(nil); b.setPushCancel(nil) })
	parkFront(t, f.parentPID, os.Getpid(), "")
	f.tick(ctx) // parks
	writeClaudeSession(t, os.Getpid(), "")
	f.tick(ctx) // torn read => not parked => reclaims
	bounced := f.name() == "rover"
	writeBgJob(t, os.Getpid(), "a8607d75")
	f.tick(ctx) // parks again
	b.tick(ctx) // B takes it
	writeClaudeSession(t, os.Getpid(), "")
	f.tick(ctx) // torn read with B holding: claim must fail
	if f.name() != "" || b.name() != "rover" {
		t.Errorf("torn read after B holds the name moved it: f=%q b=%q", f.name(), b.name())
	}
	t.Logf("bounced back to F on torn read before B reclaimed: %v; F notices: %v", bounced, fPosts.has("Identity repaired"))
}

// Locking: park/tick racing deliver, reconnected, claim_agent_name and state
// flips, under -race. Fails on a data race or a deadlock (test timeout).
func TestBreakParkRaces(t *testing.T) {
	f, b, _, _ := pair(t, "rover")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(func() { f.setPushCancel(nil); b.setPushCancel(nil) })
	var stop atomic.Bool
	var wg sync.WaitGroup
	run := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				fn(i)
			}
		}()
	}
	run(func(i int) {
		if i%2 == 0 {
			parkFront(t, f.parentPID, os.Getpid(), "")
		} else {
			writeClaudeSession(t, f.parentPID, `{"kind":"interactive"}`)
		}
		time.Sleep(time.Millisecond)
	})
	run(func(int) { f.busy.RLock(); f.tick(ctx); f.busy.RUnlock() })
	run(func(int) { b.busy.RLock(); b.tick(ctx); b.busy.RUnlock() })
	run(func(int) { f.reconnected(ctx) })
	run(func(i int) {
		m := peers.Message{ID: peers.NewID(), From: "x", To: "rover", Content: "r"}
		f.deliver("rover", m, func() {})
	})
	time.Sleep(2 * time.Second)
	stop.Store(true)
	wg.Wait()
	if f.name() == "rover" && b.name() == "rover" {
		t.Errorf("both servers believe they hold rover")
	}
	_ = errors.New
}
