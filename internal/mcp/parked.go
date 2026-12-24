package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func pidAlive(pid int) bool {
	return pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// parkedJob returns the background job id when the parent Claude process has
// parked its conversation into a bg-spare child AND that job's process is
// still alive, or "" otherwise.
// ponytail: ~/.claude/sessions/<pid>.json is an undocumented Claude Code
// internal (same reader convention as cmd/cp3/restore.go liveSessions); any
// missing, unreadable, or unexpected file degrades silently to "".
func parkedJob(parentPID int) string {
	if parentPID <= 0 {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".claude", "sessions")
	parentPath := filepath.Join(dir, strconv.Itoa(parentPID)+".json")
	b, err := os.ReadFile(parentPath)
	if err != nil {
		return ""
	}
	var parent struct {
		ParkedJobID string `json:"parkedJobId"`
	}
	if json.Unmarshal(b, &parent) != nil || parent.ParkedJobID == "" {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		if f == parentPath {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var job struct {
			PID   int    `json:"pid"`
			JobID string `json:"jobId"`
		}
		if json.Unmarshal(b, &job) != nil {
			continue
		}
		if job.JobID == parent.ParkedJobID && pidAlive(job.PID) {
			return parent.ParkedJobID
		}
	}
	return ""
}

// park gives up the held name while the parent Claude front end has moved its
// conversation into a background job, leaving configured intact so tryReclaim
// takes the name back once the job ends.
func (s *server) park(ctx context.Context, jobID string) {
	s.claimMu.Lock()
	cur := s.name()
	if cur == "" {
		s.claimMu.Unlock()
		return
	}
	s.setPushCancel(nil)
	s.setName("")
	p := s.peer("parked")
	p.Agent = cur
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	if err := s.c.Release(rctx, p); err != nil {
		logf("release %q: %v", cur, err)
	}
	rcancel()
	s.writeState()
	s.claimMu.Unlock()
	logf("parent claude parked its conversation into background job %s: gave up %q so the job's session can take it", jobID, cur)
}
