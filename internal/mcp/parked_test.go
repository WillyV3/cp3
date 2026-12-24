package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	peers "github.com/WillyV3/cp3"
)

func claudeSessionPath(t *testing.T, pid int) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json")
}

func writeClaudeSession(t *testing.T, pid int, body string) {
	t.Helper()
	p := claudeSessionPath(t, pid)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeBgJob(t *testing.T, pid int, jobID string) {
	t.Helper()
	writeClaudeSession(t, pid, fmt.Sprintf(`{"pid":%d,"kind":"bg","jobId":%q}`, pid, jobID))
}

func removeClaudeSession(t *testing.T, pid int) {
	t.Helper()
	if err := os.Remove(claudeSessionPath(t, pid)); err != nil {
		t.Fatal(err)
	}
}

// a. A server holding name X whose parent session file has parkedJobId gives
// up X on the next tick, frees it on the broker for another client to Claim,
// stops consuming its inbox, and does not mark a message to X as shown.
func TestParkedTickReleasesNameAndStopsShowing(t *testing.T) {
	s, _ := testServer(t, "rover")
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		s.setPushCancel(nil)
		cancel()
	})
	s.parentPID = 4242
	s.setWanted("rover")
	var posted atomic.Int32
	s.post = func(string) error { posted.Add(1); return nil }

	pushCtx, pushCancel := context.WithCancel(ctx)
	s.setPushCancel(pushCancel)
	go s.pushLoop(pushCtx, "rover")

	writeClaudeSession(t, 4242, `{"pid":4242,"sessionId":"s-1","kind":"interactive","parkedJobId":"job0c0de"}`)
	writeClaudeSession(t, 9999, "{garbage sibling json")
	writeBgJob(t, os.Getpid(), "job0c0de")

	s.tick(ctx)

	if got := s.name(); got != "" {
		t.Fatalf("after parked tick: name=%q, want empty", got)
	}
	if got := s.wanted(); got != "rover" {
		t.Errorf("configured lost on park: got %q, want rover", got)
	}
	if st := ReadState(4242); st.Claimed != "" || st.Wanted != "rover" {
		t.Errorf("state after park: got %+v, want claimed=\"\" wanted=rover", st)
	}
	if pushCtx.Err() == nil {
		t.Error("inbox consumer was not stopped when parent parked")
	}

	// The name is free on the broker: another client (the bg job) can Claim it.
	bg := peers.Peer{Agent: "rover", Machine: "testbox", Session: "s-bg-job"}
	if _, err := s.c.Claim(ctx, bg); err != nil {
		t.Fatalf("another client could not claim released name: %v", err)
	}

	// A message sent to X must not be posted or marked shown by this server.
	m := peers.Message{ID: peers.NewID(), From: "asker", To: "rover", Content: "ping"}
	if _, err := s.c.Send(ctx, m); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	if posted.Load() != 0 {
		t.Errorf("parked server posted %d time(s) to the dead front-end socket", posted.Load())
	}
	st, err := s.c.Status(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Shown != nil {
		t.Errorf("parked server recorded a shown receipt: %+v", st.Shown)
	}

	// While still parked, a subsequent tick must not reclaim the name even if free.
	if err := s.c.Release(ctx, bg); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx)
	if got := s.name(); got != "" {
		t.Errorf("reclaimed %q while parent is still parked", got)
	}
}

// b. Once the background job ends — either parkedJobId is cleared, or
// parkedJobId stays stale in the parent file while the job pid is dead or its
// session file is gone — and the other holder releases X, the next tick
// reclaims X.
func TestParkedJobEndsReclaimsName(t *testing.T) {
	cases := []struct {
		name   string
		endJob func(t *testing.T, parentPID int)
	}{
		{
			name: "parkedJobId cleared",
			endJob: func(t *testing.T, parentPID int) {
				writeClaudeSession(t, parentPID, fmt.Sprintf(`{"pid":%d,"sessionId":"s-1","kind":"interactive"}`, parentPID))
			},
		},
		{
			name: "stale parkedJobId with dead job pid",
			endJob: func(t *testing.T, _ int) {
				removeClaudeSession(t, os.Getpid())
				writeBgJob(t, 2147480000, "job0c0de")
			},
		},
		{
			name: "stale parkedJobId with job file removed",
			endJob: func(t *testing.T, _ int) {
				removeClaudeSession(t, os.Getpid())
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testServer(t, "rover")
			t.Setenv("HOME", t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				s.setPushCancel(nil)
				cancel()
			})
			parentPID := 4250 + i
			s.parentPID = parentPID
			s.setWanted("rover")
			s.post = func(string) error { return nil }

			writeClaudeSession(t, parentPID, fmt.Sprintf(`{"pid":%d,"sessionId":"s-1","kind":"interactive","parkedJobId":"job0c0de"}`, parentPID))
			writeBgJob(t, os.Getpid(), "job0c0de")
			s.tick(ctx)
			if got := s.name(); got != "" {
				t.Fatalf("precondition: expected unnamed while parked, got %q", got)
			}

			bg := peers.Peer{Agent: "rover", Machine: "testbox", Session: "s-bg-job"}
			if _, err := s.c.Claim(ctx, bg); err != nil {
				t.Fatalf("bg job claim failed: %v", err)
			}

			tc.endJob(t, parentPID)
			if err := s.c.Release(ctx, bg); err != nil {
				t.Fatal(err)
			}

			s.tick(ctx)

			if got := s.name(); got != "rover" {
				t.Fatalf("after job ended and name freed: name=%q, want rover", got)
			}
			list, err := s.c.Peers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range list {
				if p.Agent == "rover" && p.Session == s.session {
					found = true
				}
			}
			if !found {
				t.Errorf("broker presence does not show this session holding rover: %+v", list)
			}
		})
	}
}

// c. Missing or garbage session files degrade to not-parked: tick keeps the
// name and heartbeats normally.
func TestParkedMissingAndGarbageSessionFiles(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		s, _ := testServer(t, "rover")
		t.Setenv("HOME", t.TempDir())
		s.parentPID = 4244
		s.setWanted("rover")
		ctx := context.Background()

		if got := parkedJob(4244); got != "" {
			t.Fatalf("parkedJob on missing file = %q, want empty", got)
		}
		s.tick(ctx)
		if got := s.name(); got != "rover" {
			t.Errorf("lost name on missing session file: got %q", got)
		}
		list, err := s.c.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Agent != "rover" || list[0].Session != s.session {
			t.Errorf("presence broken after tick: %+v", list)
		}
	})

	t.Run("garbage file", func(t *testing.T) {
		s, _ := testServer(t, "rover")
		t.Setenv("HOME", t.TempDir())
		s.parentPID = 4245
		s.setWanted("rover")
		ctx := context.Background()

		writeClaudeSession(t, 4245, "{not valid json!!!")
		if got := parkedJob(4245); got != "" {
			t.Fatalf("parkedJob on garbage file = %q, want empty", got)
		}
		s.tick(ctx)
		if got := s.name(); got != "rover" {
			t.Errorf("lost name on garbage session file: got %q", got)
		}
		list, err := s.c.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Agent != "rover" || list[0].Session != s.session {
			t.Errorf("presence broken after tick: %+v", list)
		}
	})
}

// d. notifyMessage while parked neither posts nor records a shown receipt,
// leaving the message in the spool and s.unread for check_messages.
func TestNotifyMessageWhileParkedKeepsSpoolAndSkipsShown(t *testing.T) {
	s, buf := testServer(t, "rover")
	t.Setenv("HOME", t.TempDir())
	s.parentPID = 4246
	s.setWanted("rover")
	posted := false
	s.post = func(string) error { posted = true; return nil }

	writeClaudeSession(t, 4246, `{"pid":4246,"sessionId":"s-1","kind":"interactive","parkedJobId":"job0c0de"}`)
	writeBgJob(t, os.Getpid(), "job0c0de")

	m := peers.Message{ID: peers.NewID(), From: "asker", To: "rover", Content: "hold for later"}
	spoolAppend("rover", m)
	s.notifyMessage("rover", m, false)

	if posted {
		t.Error("notifyMessage posted to socket while parent was parked")
	}
	if out := call(t, s, buf, "message_status", map[string]string{"id": m.ID}); !strings.Contains(out, "no receipt") {
		t.Errorf("notifyMessage while parked recorded a receipt: %s", out)
	}
	if got := spoolPeek(t, "rover"); len(got) != 1 || got[0].ID != m.ID {
		t.Errorf("spooled message did not survive parked notifyMessage: %+v", got)
	}
	if out := call(t, s, buf, "check_messages", map[string]string{}); !strings.Contains(out, "hold for later") || !strings.Contains(out, m.ID) {
		t.Errorf("check_messages did not return the held message: %s", out)
	}
}

// Startup under a parked parent starts unnamed while keeping configured so
// a restarted MCP server does not steal the name from the bg job for 15s.
func TestNewServerStartsUnnamedWhileParked(t *testing.T) {
	t.Run("fresh start", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		c := newTestClient(t)
		dir := t.TempDir() + "/rover"
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
		writeClaudeSession(t, 4247, `{"pid":4247,"sessionId":"s-1","kind":"interactive","parkedJobId":"job0c0de"}`)
		writeBgJob(t, os.Getpid(), "job0c0de")

		s, missed := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 4247))
		if s.me != "" {
			t.Errorf("parked startup claimed %q, want empty", s.me)
		}
		if s.configured != "rover" {
			t.Errorf("configured = %q, want rover", s.configured)
		}
		if len(missed) != 0 {
			t.Errorf("parked startup should not return spool for replay: %+v", missed)
		}
		if _, err := c.Claim(context.Background(), peers.Peer{Agent: "rover", Machine: "testbox", Session: "s-bg"}); err != nil {
			t.Errorf("name should remain free for the bg job: %v", err)
		}
	})

	t.Run("resumed state", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		c := newTestClient(t)
		prev := &server{parentPID: 4248, me: "astrobot", configured: "astrobot"}
		prev.writeState()
		dir := t.TempDir() + "/other-dir"
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
		writeClaudeSession(t, 4248, `{"pid":4248,"sessionId":"s-1","kind":"interactive","parkedJobId":"job0c0de"}`)
		writeBgJob(t, os.Getpid(), "job0c0de")

		s, _ := newServer(context.Background(), c, &transport{out: &bytes.Buffer{}}, envFor(dir, 4248))
		if s.me != "" {
			t.Errorf("parked restart claimed %q, want empty", s.me)
		}
		if s.configured != "astrobot" {
			t.Errorf("configured = %q, want astrobot", s.configured)
		}
		list, err := c.Peers(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 0 {
			t.Errorf("parked restart registered presence: %+v", list)
		}
	})
}

func selfStartTime(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("/proc/self/stat unreadable: %v", err)
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		t.Fatalf("unexpected /proc/self/stat: %q", s)
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) <= 19 {
		t.Fatalf("too few fields in /proc/self/stat: %d", len(fields))
	}
	return fields[19]
}

func TestParkedJobProcStart(t *testing.T) {
	const parentPID = 4249
	const jobID = "job0c0de"

	t.Run("live pid wrong procStart is not parked", func(t *testing.T) {
		selfStart := selfStartTime(t)
		wrong := "1"
		if selfStart == wrong {
			wrong = "2"
		}
		t.Setenv("HOME", t.TempDir())
		writeClaudeSession(t, parentPID, fmt.Sprintf(`{"pid":%d,"kind":"interactive","parkedJobId":%q}`, parentPID, jobID))
		writeClaudeSession(t, os.Getpid(), fmt.Sprintf(`{"pid":%d,"kind":"bg","jobId":%q,"procStart":%q}`, os.Getpid(), jobID, wrong))
		if got := parkedJob(parentPID); got != "" {
			t.Errorf("parkedJob = %q, want empty on procStart mismatch", got)
		}
	})

	t.Run("live pid matching procStart is parked", func(t *testing.T) {
		selfStart := selfStartTime(t)
		t.Setenv("HOME", t.TempDir())
		writeClaudeSession(t, parentPID, fmt.Sprintf(`{"pid":%d,"kind":"interactive","parkedJobId":%q}`, parentPID, jobID))
		writeClaudeSession(t, os.Getpid(), fmt.Sprintf(`{"pid":%d,"kind":"bg","jobId":%q,"procStart":%q}`, os.Getpid(), jobID, selfStart))
		if got := parkedJob(parentPID); got != jobID {
			t.Errorf("parkedJob = %q, want %q on matching procStart", got, jobID)
		}
	})

	t.Run("missing procStart falls back to pidAlive", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeClaudeSession(t, parentPID, fmt.Sprintf(`{"pid":%d,"kind":"interactive","parkedJobId":%q}`, parentPID, jobID))
		writeBgJob(t, os.Getpid(), jobID)
		if got := parkedJob(parentPID); got != jobID {
			t.Errorf("parkedJob with live pid and missing procStart = %q, want %q", got, jobID)
		}
		removeClaudeSession(t, os.Getpid())
		dead := exec.Command("true")
		if err := dead.Run(); err != nil {
			t.Fatal(err)
		}
		writeBgJob(t, dead.Process.Pid, jobID)
		if got := parkedJob(parentPID); got != "" {
			t.Errorf("parkedJob with dead pid and missing procStart = %q, want empty", got)
		}
	})
}

func TestParkedReleaseErrorKeepsNameAndStateUntilRetry(t *testing.T) {
	s, _ := testServer(t, "rover")
	t.Setenv("HOME", t.TempDir())
	s.parentPID = 4260
	s.setWanted("rover")
	s.writeState()

	pushCtx, pushCancel := context.WithCancel(context.Background())
	t.Cleanup(func() { s.setPushCancel(nil) })
	s.setPushCancel(pushCancel)

	writeClaudeSession(t, s.parentPID, fmt.Sprintf(`{"pid":%d,"kind":"interactive","parkedJobId":"job0c0de"}`, s.parentPID))
	writeBgJob(t, os.Getpid(), "job0c0de")

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	s.tick(dead)

	if pushCtx.Err() == nil {
		t.Error("expected push consumption to stop even when Release fails")
	}
	if got := s.name(); got != "rover" {
		t.Fatalf("after failed Release: name=%q, want rover", got)
	}
	if st := ReadState(s.parentPID); st.Claimed != "rover" {
		t.Fatalf("after failed Release: state=%+v, want Claimed=rover", st)
	}

	s.tick(context.Background())
	if got := s.name(); got != "" {
		t.Fatalf("after healthy retry: name=%q, want empty", got)
	}
	if st := ReadState(s.parentPID); st.Claimed != "" || st.Wanted != "rover" {
		t.Fatalf("after healthy retry: state=%+v, want Claimed=\"\" Wanted=rover", st)
	}
}
