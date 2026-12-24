package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/WillyV3/cp3/internal/boot"
	"github.com/WillyV3/cp3/internal/claudecode"
	"github.com/WillyV3/cp3/internal/mcp"
)

// savedPeer is one live session as `cp3 save` found it. The tmux position is
// the session NAME and the window/pane INDEXES: the @N and %N ids die with the
// tmux server, which is the event this exists to survive.
type savedPeer struct {
	Name    string   `json:"name"`
	ID      string   `json:"id"`
	Cwd     string   `json:"cwd"`
	Flags   []string `json:"flags"`
	Session string   `json:"session,omitempty"`
	Window  int      `json:"window,omitempty"`
	Pane    int      `json:"pane,omitempty"`
}

type savedRecord struct {
	Saved time.Time   `json:"saved"`
	Peers []savedPeer `json:"peers"`
}

func recordPath() string { return filepath.Join(boot.DataDir(), "saved-peers.json") }

// launcherPath is the cp3 binary the restored panes run. A var so tests can
// point it at a freshly built binary instead of the test executable.
var launcherPath = os.Executable

var errNoSessions = errors.New("no live Claude session found; the existing record (if any) is untouched")

// liveSession is one ~/.claude/sessions/<pid>.json whose process is alive.
// When an interactive session has parked its conversation into a live
// background job, ID is the job's sessionId and JobPID is the job's pid;
// PID, Cwd and Tmux remain the front end's.
// ponytail: that directory is an undocumented Claude Code internal. If a
// Claude release renames these keys, save finds nothing and says so.
type liveSession struct {
	PID    int
	JobPID int
	ID     string
	Cwd    string
	Tmux   string
}

func pidAlive(pid int) bool {
	return pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func sameProcess(pid int, procStart string) bool {
	if !pidAlive(pid) {
		return false
	}
	if procStart == "" {
		return true
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return true
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) <= 19 {
		return true
	}
	return fields[19] == procStart
}

var retryWait = func() { time.Sleep(50 * time.Millisecond) }

type rawSession struct {
	PID         int    `json:"pid"`
	SessionID   string `json:"sessionId"`
	Cwd         string `json:"cwd"`
	Kind        string `json:"kind"`
	Tmux        string `json:"tmux"`
	ParkedJobID string `json:"parkedJobId"`
	JobID       string `json:"jobId"`
	ProcStart   string `json:"procStart"`
}

// readSessionFile reads and parses one ~/.claude/sessions/<pid>.json file.
// Claude rewrites session files in place, so if a file fails to parse while
// the pid named by the file is alive, it retries once after a short pause; if
// it still fails for a live pid, it returns an error so save leaves the
// existing record untouched.
func readSessionFile(path string) (rawSession, bool, error) {
	stem := strings.TrimSuffix(filepath.Base(path), ".json")
	filePID, pidErr := strconv.Atoi(stem)

	for attempt := range 2 {
		b, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return rawSession{}, false, nil
			}
			if pidErr != nil || !pidAlive(filePID) {
				return rawSession{}, false, nil
			}
			if attempt == 0 {
				retryWait()
				continue
			}
			return rawSession{}, false, fmt.Errorf("read session file %s for live pid %d: %w", filepath.Base(path), filePID, err)
		}
		var s rawSession
		if err := json.Unmarshal(b, &s); err == nil {
			return s, true, nil
		} else {
			if pidErr != nil || !pidAlive(filePID) {
				return rawSession{}, false, nil
			}
			if attempt == 0 {
				retryWait()
				continue
			}
			return rawSession{}, false, fmt.Errorf("parse session file %s for live pid %d: %w", filepath.Base(path), filePID, err)
		}
	}
	return rawSession{}, false, nil
}

func liveSessions() (interactive, liveJobs []liveSession, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, err
	}
	files, _ := filepath.Glob(filepath.Join(home, ".claude", "sessions", "*.json"))
	var fronts []rawSession
	jobs := map[string]rawSession{}
	for _, f := range files {
		s, ok, err := readSessionFile(f)
		if err != nil {
			return nil, nil, err
		}
		if !ok || !sameProcess(s.PID, s.ProcStart) {
			continue
		}
		if s.JobID != "" {
			jobs[s.JobID] = s
		}
		if s.Kind == "" || s.Kind == "interactive" {
			fronts = append(fronts, s)
		}
	}
	for _, s := range fronts {
		ls := liveSession{PID: s.PID, ID: s.SessionID, Cwd: s.Cwd, Tmux: s.Tmux}
		if s.ParkedJobID != "" {
			if job, ok := jobs[s.ParkedJobID]; ok && job.PID != s.PID {
				if job.SessionID != "" {
					ls.ID = job.SessionID
				}
				ls.JobPID = job.PID
			}
		}
		interactive = append(interactive, ls)
	}
	for _, job := range jobs {
		liveJobs = append(liveJobs, liveSession{PID: job.PID, ID: job.SessionID, Cwd: job.Cwd})
	}
	return interactive, liveJobs, nil
}

func sessionName(s liveSession) string {
	if s.JobPID == 0 {
		return mcp.ReadState(s.PID).Claimed
	}
	if n := mcp.ReadState(s.JobPID).Claimed; n != "" {
		return n
	}
	st := mcp.ReadState(s.PID)
	if st.Claimed != "" {
		return st.Claimed
	}
	return st.Wanted
}

// argvOf returns a process's arguments minus argv[0].
func argvOf(pid int) ([]string, error) {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			return nil, err
		}
		parts := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
		return parts[1:], nil
	}
	// ponytail: ps joins argv with spaces, so on macOS an argument that
	// contains a space cannot be recovered. Accepted: claude flags rarely do.
	b, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return nil, fmt.Errorf("ps returned nothing for pid %d", pid)
	}
	return f[1:], nil
}

var boolFlags = map[string]bool{
	"--dangerously-skip-permissions": true, "--chrome": true, "--no-chrome": true,
	"--verbose": true, "--ide": true,
}

// resumeFlags keeps the flags worth replaying and drops everything that picks
// a conversation (the restore adds its own --resume <id>) or is a prompt.
// ponytail: deliberate small heuristic. A non-dash argument is kept only when
// it directly follows a kept flag that is not a known boolean (so it is that
// flag's value); any other one is a prompt and ends the scan. Variadic flags
// (--allowedTools a b) keep only their first value.
func resumeFlags(args []string) []string {
	var out []string
	prev := "" // the kept value-taking flag directly before this arg, else ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--resume" || a == "-r" || a == "--session-id" || a == "--from-pr" || a == "--teleport":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			prev = ""
		case a == "--continue" || a == "-c" || a == "--fork-session" ||
			strings.HasPrefix(a, "--resume=") || strings.HasPrefix(a, "-r=") ||
			strings.HasPrefix(a, "--session-id=") || strings.HasPrefix(a, "--from-pr=") ||
			strings.HasPrefix(a, "--teleport=") || strings.HasPrefix(a, "--fork-session="):
			prev = ""
		case strings.HasPrefix(a, "-"):
			out = append(out, a)
			prev = a
			if strings.Contains(a, "=") || boolFlags[a] {
				prev = ""
			}
		case prev != "":
			out = append(out, a)
			prev = ""
		default:
			return out
		}
	}
	return out
}

func tmux(args ...string) (string, error) {
	out, err := exec.Command("tmux", args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// tmuxPosition resolves a session file's tmux field ("keeper:@16.%38") to the
// session name and the window/pane indexes.
func descendsFrom(pid, ancestor int) bool {
	for range 8 {
		if pid <= 1 || ancestor <= 1 {
			return false
		}
		if pid == ancestor {
			return true
		}
		pid = claudecode.Tree.ParentOf(pid)
	}
	return false
}

func tmuxPosition(pid int, field string) (session string, window, pane int, err error) {
	i := strings.LastIndex(field, ".")
	if i < 0 {
		return "", 0, 0, fmt.Errorf("no pane id in %q", field)
	}
	out, err := tmux("display-message", "-p", "-t", field[i+1:], "#{window_index}:#{pane_index}:#{pane_pid}:#{session_name}")
	if err != nil {
		return "", 0, 0, err
	}
	// ":" between the fields, not a tab: without a UTF-8 locale (ssh) tmux
	// prints a tab as "_". The name goes last; tmux allows no ":" in it anyway.
	f := strings.SplitN(out, ":", 4)
	if len(f) != 4 {
		return "", 0, 0, fmt.Errorf("unexpected tmux answer %q", out)
	}
	// The pane id is only unique inside one tmux server. If this server's pane
	// of that id is not an ancestor of the session, it is somebody else's pane.
	if panePID, _ := strconv.Atoi(f[2]); !descendsFrom(pid, panePID) {
		return "", 0, 0, fmt.Errorf("pane %s of this tmux server does not hold pid %d", field[i+1:], pid)
	}
	if window, err = strconv.Atoi(f[0]); err != nil {
		return "", 0, 0, err
	}
	if pane, err = strconv.Atoi(f[1]); err != nil {
		return "", 0, 0, err
	}
	return f[3], window, pane, nil
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func labelOf(p savedPeer) string {
	if p.Name == "" {
		return "(no name)"
	}
	return p.Name
}

func collectPeers() ([]savedPeer, error) {
	live, _, err := liveSessions()
	if err != nil {
		return nil, err
	}
	var peers []savedPeer
	for _, s := range live {
		if s.ID == "" {
			continue
		}
		argv, err := argvOf(s.PID)
		if err != nil {
			continue // it ended while we were looking
		}
		p := savedPeer{Name: sessionName(s), ID: s.ID, Cwd: s.Cwd, Flags: resumeFlags(argv)}
		if p.Flags == nil {
			p.Flags = []string{}
		}
		if s.Tmux != "" {
			if sess, w, pn, err := tmuxPosition(s.PID, s.Tmux); err == nil {
				p.Session, p.Window, p.Pane = sess, w, pn
			}
		}
		peers = append(peers, p)
	}
	return peers, nil
}

func writeRecord(path string, rec savedRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".saved-peers-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func runSave(w io.Writer) error {
	peers, err := collectPeers()
	if err != nil {
		return err
	}
	if len(peers) == 0 {
		return errNoSessions
	}
	if err := writeRecord(recordPath(), savedRecord{Saved: time.Now(), Peers: peers}); err != nil {
		return err
	}
	for _, p := range peers {
		where := "not in tmux"
		if p.Session != "" {
			where = fmt.Sprintf("%s:%d.%d", p.Session, p.Window, p.Pane)
		}
		fmt.Fprintf(w, "saved %s  %s  %s\n", labelOf(p), shortID(p.ID), where)
	}
	fmt.Fprintf(w, "%d peer(s) saved to %s\n", len(peers), recordPath())
	if missed := unsavedNames(peers); len(missed) > 0 {
		fmt.Fprintf(w, "NOT saved, no Claude session file (agent-team teammates have none): %s\n", strings.Join(missed, ", "))
	}
	return nil
}

// unsavedNames lists the peer names held by a live cp3 MCP server on this
// machine that the save did not capture.
func unsavedNames(saved []savedPeer) []string {
	have := map[string]bool{}
	for _, p := range saved {
		have[p.Name] = true
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(mcp.StatePath(1)), "*"))
	var out []string
	for _, f := range files {
		pid, err := strconv.Atoi(filepath.Base(f))
		if err != nil {
			continue
		}
		if st := mcp.ReadState(pid); st.Claimed != "" && !have[st.Claimed] && pidAlive(st.MCPPID) {
			have[st.Claimed] = true
			out = append(out, st.Claimed)
		}
	}
	return out
}

func cmdSave(args []string) {
	fs := flag.NewFlagSet("save", flag.ExitOnError)
	fs.Parse(args)
	if err := runSave(os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "save:", err)
		os.Exit(1)
	}
}

func loadRecord() (savedRecord, error) {
	var rec savedRecord
	b, err := os.ReadFile(recordPath())
	if err != nil {
		return rec, err
	}
	return rec, json.Unmarshal(b, &rec)
}

func hasTranscript(id string) bool {
	home, err := os.UserHomeDir()
	if err != nil || id == "" {
		return false
	}
	m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+".jsonl"))
	return len(m) > 0
}

// claudeArgs is what follows `claude`: --resume only ever with an id, and only
// when that conversation exists. A bare --resume opens a picker and hangs, so
// the flags are filtered again here in case a record was edited by hand.
func claudeArgs(id string, transcript bool, flags []string) []string {
	var out []string
	if transcript && id != "" {
		out = append(out, "--resume", id)
	}
	return append(out, resumeFlags(flags)...)
}

func runArgs(name string, claude []string) []string {
	out := []string{"run"}
	if name != "" {
		out = append(out, "--as", name)
	}
	return append(out, claude...)
}

// launchArgv is the argument list of `tmux respawn-pane`; each element reaches
// the pane's process as-is, so nothing needs quoting.
func launchArgv(pane, cwd, cp3 string, run []string) []string {
	argv := []string{"respawn-pane", "-k", "-t", pane, "-c", cwd}
	sh := os.Getenv("SHELL")
	if b := filepath.Base(sh); b == "bash" || b == "zsh" {
		argv = append(argv, sh, "-ic", `"$0" "$@"; exec "$SHELL" -i`)
	} else {
		// ponytail: an unknown $SHELL (fish, nu) has its own -c/-i story, so
		// run the program under /bin/sh and land in $SHELL afterwards.
		argv = append(argv, "/bin/sh", "-c", `"$0" "$@"; exec "${SHELL:-/bin/sh}"`)
	}
	argv = append(argv, cp3)
	return append(argv, run...)
}

var shellWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shQuote(s string) string {
	if shellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func manualCommand(cwd string, run []string) string {
	parts := []string{"cp3"}
	for _, a := range run {
		parts = append(parts, shQuote(a))
	}
	return "cd " + shQuote(cwd) + " && " + strings.Join(parts, " ")
}

var idleShells = map[string]bool{"bash": true, "zsh": true, "sh": true, "fish": true, "dash": true, "ksh": true}

type placement struct {
	pane string // pane id; "" in a dry run that would create one
	desc string
	skip string
}

func place(p savedPeer, dry bool) (placement, error) {
	if _, err := tmux("has-session", "-t", "="+p.Session); err != nil {
		if dry {
			return placement{desc: "a new tmux session " + p.Session}, nil
		}
		pane, err := tmux("new-session", "-d", "-s", p.Session, "-c", p.Cwd, "-P", "-F", "#{pane_id}")
		return placement{pane: pane}, err
	}
	// List and compare in Go: tmux resolves a missing "=s:3.0" to some other
	// pane instead of failing, which would kill the wrong thing.
	out, err := tmux("list-panes", "-s", "-t", "="+p.Session, "-F", "#{window_index}:#{pane_index}:#{pane_id}:#{pane_current_command}")
	if err != nil {
		return placement{}, err
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, ":", 4)
		if len(f) != 4 || f[0] != strconv.Itoa(p.Window) || f[1] != strconv.Itoa(p.Pane) {
			continue
		}
		if !idleShells[f[3]] {
			return placement{skip: "pane is running " + f[3]}, nil
		}
		return placement{pane: f[2], desc: fmt.Sprintf("pane %s:%d.%d", p.Session, p.Window, p.Pane)}, nil
	}
	if dry {
		return placement{desc: "a new window in session " + p.Session}, nil
	}
	pane, err := tmux("new-window", "-d", "-t", "="+p.Session+":", "-c", p.Cwd, "-P", "-F", "#{pane_id}")
	return placement{pane: pane}, err
}

type startedPeer struct {
	Name  string
	Where string // session:window.pane, the pointer if it never registers
}

// restorePeers walks the record and starts what is not running. Each peer gets
// exactly one line in w. dry changes nothing.
func restorePeers(w io.Writer, rec savedRecord, dry bool) ([]startedPeer, error) {
	cp3, err := launcherPath()
	if err != nil {
		return nil, err
	}
	live, jobs, err := liveSessions()
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	named := map[string]string{} // name held by a live session here -> its conversation
	for _, s := range live {
		if s.ID != "" {
			running[s.ID] = true
		}
		if n := sessionName(s); n != "" {
			named[n] = s.ID
		}
	}
	for _, j := range jobs {
		if j.ID != "" {
			running[j.ID] = true
		}
		if n := mcp.ReadState(j.PID).Claimed; n != "" {
			if _, ok := named[n]; !ok || j.ID != "" {
				named[n] = j.ID
			}
		}
	}
	var started []startedPeer
	for _, p := range rec.Peers {
		head := fmt.Sprintf("%s (%s):", labelOf(p), shortID(p.ID))
		if running[p.ID] {
			fmt.Fprintln(w, head, "skip, already running")
			continue
		}
		if other, ok := named[p.Name]; ok && p.Name != "" {
			fmt.Fprintf(w, "%s skip, %s is running here as another conversation (%s); the record is older than it\n", head, p.Name, shortID(other))
			continue
		}
		if st, err := os.Stat(p.Cwd); err != nil || !st.IsDir() {
			fmt.Fprintln(w, head, "skip, directory no longer exists:", p.Cwd)
			continue
		}
		transcript := hasTranscript(p.ID)
		run := runArgs(p.Name, claudeArgs(p.ID, transcript, p.Flags))
		how := "resuming the conversation"
		if !transcript {
			how = "started fresh: it had no conversation to resume"
		}
		if p.Session == "" {
			fmt.Fprintln(w, head, "no tmux position recorded, not started; run:", manualCommand(p.Cwd, run))
			continue
		}
		pl, err := place(p, dry)
		if err != nil {
			fmt.Fprintln(w, head, "skip, tmux failed:", err)
			continue
		}
		if pl.skip != "" {
			fmt.Fprintln(w, head, "skip,", pl.skip)
			continue
		}
		if dry {
			fmt.Fprintf(w, "%s would start in %s, %s\n", head, pl.desc, how)
			continue
		}
		if _, err := tmux(launchArgv(pl.pane, p.Cwd, cp3, run)...); err != nil {
			fmt.Fprintln(w, head, "skip, could not start:", err)
			continue
		}
		where, err := tmux("display-message", "-p", "-t", pl.pane, "#{session_name}:#{window_index}.#{pane_index}")
		if err != nil {
			where = pl.pane
		}
		fmt.Fprintf(w, "%s started in %s, %s\n", head, where, how)
		if p.Name != "" {
			started = append(started, startedPeer{p.Name, where})
		}
	}
	return started, nil
}

// awaitRoster polls list until every started peer shows up or timeout passes,
// printing one line per peer. It only reads; nothing is typed into a pane.
func awaitRoster(w io.Writer, started []startedPeer, list func(context.Context) ([]string, error), timeout, every time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	pending := append([]startedPeer(nil), started...)
	for len(pending) > 0 {
		if names, err := list(ctx); err == nil {
			have := map[string]bool{}
			for _, n := range names {
				have[n] = true
			}
			var rest []startedPeer
			for _, s := range pending {
				if have[s.Name] {
					fmt.Fprintf(w, "%s: back on the roster\n", s.Name)
				} else {
					rest = append(rest, s)
				}
			}
			pending = rest
		}
		if len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			for _, s := range pending {
				fmt.Fprintf(w, "%s: did not register in %s: look at pane %s\n", s.Name, timeout, s.Where)
			}
			return
		case <-time.After(every):
		}
	}
}

func cmdRestore(args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	dry := fs.Bool("n", false, "print what would happen, change nothing")
	fs.Parse(args)
	rec, err := loadRecord()
	if err != nil {
		fmt.Fprintln(os.Stderr, "restore:", err, "(run `cp3 save` first)")
		os.Exit(1)
	}
	fmt.Printf("record saved %s, %d peer(s)\n", rec.Saved.Format(time.RFC3339), len(rec.Peers))
	started, err := restorePeers(os.Stdout, rec, *dry)
	if err != nil {
		fmt.Fprintln(os.Stderr, "restore:", err)
		os.Exit(1)
	}
	if *dry || len(started) == 0 {
		return
	}
	c, err := boot.Connect()
	if err != nil {
		fmt.Println("broker not reachable, not checking the roster:", err)
		return
	}
	defer c.Close()
	awaitRoster(os.Stdout, started, func(ctx context.Context) ([]string, error) {
		list, err := c.Peers(ctx)
		var names []string
		for _, p := range list {
			// The dead holder's entry lingers for 30 s; count only a live one.
			// (pid 0: a client too old to say.)
			if p.PID == 0 || pidAlive(p.PID) {
				names = append(names, p.Agent)
			}
		}
		return names, err
	}, 60*time.Second, 500*time.Millisecond)
}
