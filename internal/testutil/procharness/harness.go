// Package procharness provides isolated, bounded external-process helpers for Coop's
// scripted end-to-end tests. It is test infrastructure only; it does not emulate a
// container boundary.
package procharness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Layout is the complete host state owned by one scripted process test.
type Layout struct {
	Root      string
	Bin       string
	Home      string
	XDGConfig string
	XDGCache  string
	XDGState  string
	Tmp       string
	Config    string
	Conf      string
	MCPFile   string
	Repo      string
	Plans     string
	State     string
	Trace     string
	GitConfig string
}

// NewLayout creates an isolated state tree beneath root. Root must already exist.
func NewLayout(root string) (Layout, error) {
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve process-test root: %w", err)
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return Layout{}, fmt.Errorf("make process-test root absolute: %w", err)
	}
	home := filepath.Join(canonical, "home")
	cache := filepath.Join(canonical, "xdg", "cache")
	if runtime.GOOS == "darwin" {
		cache = filepath.Join(home, "Library", "Caches")
	}
	l := Layout{
		Root: canonical, Bin: filepath.Join(canonical, "bin"), Home: home,
		XDGConfig: filepath.Join(canonical, "xdg", "config"), XDGCache: cache,
		XDGState: filepath.Join(canonical, "xdg", "state"), Tmp: filepath.Join(canonical, "tmp"),
		Config: filepath.Join(canonical, "config"), Repo: filepath.Join(canonical, "repo"),
		Plans: filepath.Join(canonical, "plans"), State: filepath.Join(canonical, "state"),
	}
	l.Trace = filepath.Join(l.State, "trace.jsonl")
	l.GitConfig = filepath.Join(l.State, "gitconfig")
	// The explicit COOP_CONF must name an existing file, but it lives beside the other state files,
	// never inside Config: the live probes publish a credential vault AT Config by rename, which
	// needs that directory empty and gone first. COOP_MCP_FILE must name an existing file too, so the
	// harness's shared MCP file sits there as well, declaring no servers until a test adds one.
	l.Conf = filepath.Join(l.State, "coop.conf")
	l.MCPFile = filepath.Join(l.State, "mcp.json")
	for _, dir := range []string{l.Root, l.Bin, l.Home, l.XDGConfig, l.XDGCache, l.XDGState, l.Tmp, l.Config, l.Repo, l.Plans, l.State} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Layout{}, fmt.Errorf("create process-test state %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return Layout{}, fmt.Errorf("secure process-test state %s: %w", dir, err)
		}
	}
	// The children's global git config holds one setting: no automatic maintenance, which git
	// starts after every commit (in the background since git 2.47) and which keeps writing in a
	// repository a test is about to read, such as the live loop's walk of .git.
	for path, body := range map[string]string{l.Trace: "", l.GitConfig: "[maintenance]\n\tauto = false\n", l.Conf: "", l.MCPFile: "{\"mcpServers\":{}}\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			return Layout{}, fmt.Errorf("create process-test file %s: %w", path, err)
		}
	}
	// Stamp the daily temp-reap markers fresh (Apple's container tool has one of its own), exactly as COOP_NO_UPDATE_CHECK
	// suppresses the other piece of daily housekeeping. A fresh layout would
	// otherwise make the sweep due on every run, and its background goroutine
	// (cli.startTempReap) would race a nondeterministic runtime `ps` into the
	// process traces these tests pin. This uses the reaper's own once-a-day
	// marker contract rather than a new knob; the markers live in Coop's state folder.
	state := filepath.Join(l.XDGState, "coop")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return Layout{}, fmt.Errorf("create process-test state folder: %w", err)
	}
	for _, marker := range []string{"temp-reap", "temp-reap-apple"} {
		if err := os.WriteFile(filepath.Join(state, marker), nil, 0o600); err != nil {
			return Layout{}, fmt.Errorf("create process-test reap marker: %w", err)
		}
	}
	return l, nil
}

// Environment builds an allowlist-only child environment. It never reads the ambient
// process environment; callers add explicit test-owned values through extra.
func Environment(layout Layout, extra map[string]string) ([]string, error) {
	values := map[string]string{
		"HOME": layout.Home, "XDG_CONFIG_HOME": layout.XDGConfig, "XDG_CACHE_HOME": layout.XDGCache,
		"XDG_STATE_HOME": layout.XDGState, "TMPDIR": layout.Tmp,
		"GIT_CONFIG_GLOBAL": layout.GitConfig, "GIT_CONFIG_NOSYSTEM": "1",
		"LANG": "C", "LC_ALL": "C", "TERM": "dumb", "TZ": "UTC",
		"COOP_CONF": layout.Conf, "COOP_CONFIG_DIR": layout.Config, "COOP_MCP_FILE": layout.MCPFile,
		"COOP_HOMES": "0", "COOP_NETWORK": "0", "COOP_AUTO_UP": "0", "COOP_CACHE": "0",
		"COOP_CAFFEINATE": "0", "COOP_EGRESS": "offline", "COOP_NO_UPDATE_CHECK": "1",
		"COOP_RUN_ARGS": "", "COOP_MEMORY": "", "COOP_CPUS": "",
		// The runtime fixture is installed as docker, so a launch asks Docker's API whether kernel file
		// protection can run. No daemon answers here: the check fails without a runtime call and the
		// launch keeps mount protection, and nothing can reach the host's real Docker socket.
		"DOCKER_HOST": "unix://" + filepath.Join(layout.Root, "no-docker.sock"), "DOCKER_CONTEXT": "",
	}
	allowed := map[string]bool{
		"PATH": true, "TERM": true, "TZ": true,
		"COOP_RUNTIME": true, "COOP_IMAGE": true, "COOP_HOMES": true,
		"COOP_PROVIDER_FIXTURE_ROOT": true, "COOP_PROVIDER_FIXTURE_IMAGE": true,
		"COOP_PROVIDER_FIXTURE_TRACE": true, "COOP_PROVIDER_FIXTURE_SCENARIO": true,
	}
	for key, value := range extra {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("invalid environment entry %q", key)
		}
		if !allowed[key] {
			return nil, fmt.Errorf("environment key %s is not allowlisted for scripted process tests", key)
		}
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env, nil
}

// CanonicalUnderRoot verifies that an existing path is an absolute, non-symlinked
// descendant of root and returns its canonical spelling.
func CanonicalUnderRoot(root, path string) (string, error) {
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve root: %w", err)
	}
	canonicalRoot, err = filepath.Abs(canonicalRoot)
	if err != nil {
		return "", fmt.Errorf("make root absolute: %w", err)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q is not absolute", path)
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(canonicalRoot, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes fixture root %q", path, canonicalRoot)
	}
	current := canonicalRoot
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." || part == ".." {
				return "", fmt.Errorf("path %q has unsafe component %q", path, part)
			}
			current = filepath.Join(current, part)
			info, statErr := os.Lstat(current)
			if statErr != nil {
				return "", fmt.Errorf("inspect path %q: %w", current, statErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("path %q contains symlink %q", path, current)
			}
		}
	}
	return clean, nil
}

// OpenRegularFile opens an existing root-owned control file without following its
// final symlink and refuses hardlinks. It is for scenarios, env files, and traces;
// mount directories use CanonicalUnderRoot instead.
func OpenRegularFile(root, path string, flag int) (*os.File, error) {
	clean, err := CanonicalUnderRoot(root, path)
	if err != nil {
		return nil, err
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	rel, err := filepath.Rel(canonicalRoot, clean)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("control file %q is not beneath root %q", path, canonicalRoot)
	}
	r, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return nil, fmt.Errorf("open fixture root: %w", err)
	}
	defer r.Close()
	before, err := r.Lstat(rel)
	if err != nil {
		return nil, fmt.Errorf("inspect control file %q: %w", path, err)
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, fmt.Errorf("control file %q is not a regular non-symlink", path)
	}
	f, err := r.OpenFile(rel, flag|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open control file %q: %w", path, err)
	}
	after, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("inspect opened control file %q: %w", path, err)
	}
	if !os.SameFile(before, after) || !after.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("control file %q changed while opening", path)
	}
	stat, ok := after.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("control file %q must have exactly one hardlink", path)
	}
	return f, nil
}

// Command describes one managed external process.
type Command struct {
	Path      string
	Args      []string
	Dir       string
	Env       []string
	MaxOutput int
	KillGrace time.Duration
	// Terminal gives the command a pseudo-terminal as its input, as a person's shell does. Output
	// stays captured. Coop opens an agent's interactive session only on a terminal input.
	Terminal bool
}

// Result is the bounded output and terminal state of a managed process.
type Result struct {
	PID                              int
	ExitCode                         int
	Err                              error
	Stdout, Stderr                   string
	StdoutTruncated, StderrTruncated bool
}

// Process is one started command whose process group remains owned by the harness until Wait.
// Tests use the split lifecycle only when they must synchronize on an external ready event before
// delivering a signal; ordinary tests should use Run.
type Process struct {
	cmd            *exec.Cmd
	done           <-chan error
	stdout, stderr *boundedBuffer
	terminal       *os.File // the harness's side of a Terminal command's input, closed after Wait
	grace          time.Duration
	waitOnce       sync.Once
	result         Result
}

// Start launches a managed command in its own process group. The caller should immediately defer
// Cleanup, then call Wait when it wants the result. Both are idempotent and share one drain.
func Start(spec Command) (*Process, error) {
	max := spec.MaxOutput
	if max <= 0 {
		max = 1 << 20
	}
	grace := spec.KillGrace
	if grace <= 0 {
		grace = 500 * time.Millisecond
	}
	stdout := newBoundedBuffer(max)
	stderr := newBoundedBuffer(max)
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, append([]string{}, spec.Env...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = grace
	var terminal *os.File
	if spec.Terminal {
		master, tty, err := openTerminal()
		if err != nil {
			return nil, fmt.Errorf("open a terminal for %s: %w", spec.Path, err)
		}
		defer tty.Close() // the child holds its own copy
		cmd.Stdin, terminal = tty, master
	}
	if err := cmd.Start(); err != nil {
		if terminal != nil {
			terminal.Close()
		}
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return &Process{cmd: cmd, done: done, stdout: stdout, stderr: stderr, terminal: terminal, grace: grace}, nil
}

// PID returns the process-group leader's pid.
func (p *Process) PID() int { return p.cmd.Process.Pid }

// Output returns the bounded output captured so far. It is safe while the process is running and
// lets tests wait on a controller diagnostic without adding timing sleeps.
func (p *Process) Output() (stdout, stderr string) {
	return p.stdout.String(), p.stderr.String()
}

// SignalGroup delivers sig to the process's owned group. It does not wait or clean up; Wait owns
// both, so a test can signal a foreground-style cancellation and then collect its exact result.
func (p *Process) SignalGroup(sig syscall.Signal) error {
	err := syscall.Kill(-p.PID(), sig)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// Wait drains a started process. Context cancellation performs the same TERM/grace/KILL group
// cleanup as Run. A normal leader exit with surviving descendants is a test failure and is cleaned;
// a descendant that is only exiting gets a moment to be reaped first.
func (p *Process) Wait(ctx context.Context) Result {
	p.waitOnce.Do(func() {
		p.result = p.wait(ctx)
		if p.terminal != nil {
			p.terminal.Close()
		}
	})
	return p.result
}

func (p *Process) wait(ctx context.Context) Result {
	result := Result{PID: p.PID(), ExitCode: -1}
	select {
	case err := <-p.done:
		result.ExitCode, result.Err = processExit(err)
		// Did any DESCENDANT outlive the leader? Decided from one listing that excludes the leader
		// itself, because a leader is a member of its own group and sits there as a zombie between
		// its exit and its reaping, which makes it no survivor. A descendant that is itself only
		// exiting is waited for, a moment at most; a running one is reported at once.
		if survivors, listErr := groupSurvivors(result.PID, readProcesses, exitingGrace); listErr != nil || len(survivors) > 0 {
			var survivorErr error
			if listErr != nil {
				// Undecidable, and said so: cleaning up regardless is the safe side, but the run
				// must not be reported as a leak that was never observed.
				survivorErr = fmt.Errorf("could not tell whether process group %d outlived its leader: %w", result.PID, listErr)
			} else {
				survivorErr = fmt.Errorf("process group %d survived leader exit; survivors (pid ppid pgid stat elapsed command):\n  %s",
					result.PID, strings.Join(survivors, "\n  "))
			}
			signalGroup(result.PID, syscall.SIGKILL)
			cleanupErr := waitGroupGone(result.PID, 2*time.Second)
			result.Err = errors.Join(result.Err, survivorErr, cleanupErr)
		}
	case <-ctx.Done():
		// A deadline names what was still running when it struck, before anything the kill could
		// erase: a stalled run is some process waiting on something, and which one is the finding.
		// A deliberate cancellation has nothing to explain.
		stopped := ctx.Err()
		if errors.Is(stopped, context.DeadlineExceeded) {
			stopped = fmt.Errorf("%w%s", stopped, describeGroup(result.PID, "still running at the deadline"))
		}
		result.Err = errors.Join(stopped, cancelProcessGroup(result.PID, p.done, p.grace))
	}
	return finishResult(result, p.stdout, p.stderr)
}

// Cleanup immediately cancels and drains a process that has not already been waited. It is safe
// to defer immediately after Start; after a normal Wait it simply returns the cached result.
func (p *Process) Cleanup() Result {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return p.Wait(ctx)
}

// Run starts a command in its own process group and always drains Wait. Context
// cancellation terminates the whole group, then escalates to SIGKILL after KillGrace.
func Run(ctx context.Context, spec Command) Result {
	process, err := Start(spec)
	if err != nil {
		return Result{ExitCode: -1, Err: err}
	}
	return process.Wait(ctx)
}

func processExit(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return -1, err
}

func finishResult(result Result, stdout, stderr *boundedBuffer) Result {
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	result.StdoutTruncated, result.StderrTruncated = stdout.Truncated(), stderr.Truncated()
	return result
}

func signalGroup(pid int, sig syscall.Signal) {
	if syscall.Kill(-pid, sig) != nil {
		_ = syscall.Kill(pid, sig)
	}
}

func cancelProcessGroup(pid int, done <-chan error, grace time.Duration) error {
	signalGroup(pid, syscall.SIGTERM)
	leaderDone := false
	timer := time.NewTimer(grace)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if leaderDone && !processGroupAlive(pid) {
			return nil
		}
		select {
		case <-done:
			leaderDone = true
		case <-ticker.C:
		case <-timer.C:
			if processGroupAlive(pid) {
				signalGroup(pid, syscall.SIGKILL)
			}
			if !leaderDone {
				select {
				case <-done:
					leaderDone = true
				case <-time.After(2 * time.Second):
					return fmt.Errorf("process group leader %d did not reap", pid)
				}
			}
			if err := waitGroupGone(pid, 2*time.Second); err != nil {
				return err
			}
			return nil
		}
	}
}

// describeGroup names who is still in pid's group, before the kill that would erase the evidence.
// "The group survived" is a symptom nobody can act on: the survivor's identity, parent and state
// are the finding — a reparented process in a sleeping state is one whose owner exited without
// taking it along, which is a different bug from one that is merely slow to leave. It also names the
// run's descendants that left the group: a provider started under setsid has its own group and
// session, and can be exactly what a stalled step is waiting on (a pipe it still holds open).
//
// Bounded three ways: one `ps`, on a deadline so a wedged process table cannot hang the test
// instead of failing it; at most a handful of rows; and each row cut short, since a provider's
// argv can carry a whole prompt. A failure adds evidence rather than a page of process table.
func describeGroup(pid int, heading string) string {
	table, err := readProcesses()
	if err != nil {
		return fmt.Sprintf(" (the process table could not be read: %v)", err)
	}
	rows := boundedRows(append(table.group(pid, true), table.departed(pid)...))
	if len(rows) == 0 {
		return " (nothing was left in the group by the time it was listed)"
	}
	return "; " + heading + " (pid ppid pgid stat elapsed command):\n  " + strings.Join(rows, "\n  ")
}

// groupSurvivors returns the processes left in pid's group once its leader has exited, the leader
// itself left out, which is what makes the result mean "descendants survived": a leader is a member
// of its own group, and between its exit and its reaping it is still there as a zombie.
//
// The survivor check and the message it prints both come from one reading of the process table on
// purpose. With two observations — `kill(-pid, 0)` to decide, then `ps` to explain — a leader
// caught mid-exit satisfies the first and vanishes before the second, producing the
// self-contradiction "process group N survived leader exit (nothing was left in the group by the
// time it was listed)".
//
// A survivor that is only exiting (see processRow.exiting) is a process leaving, not a leak. A leader
// can exit before the rest of its group has finished, and a host under heavy load has shown this check
// the survivors in the middle of it. While every one of them is exiting, the table is read again, for
// at most grace. Anything else is reported on the first reading: the wait is for processes that are
// going, never a delay on one that is not.
func groupSurvivors(pid int, read func() (processTable, error), grace time.Duration) ([]string, error) {
	deadline := time.Now().Add(grace)
	for {
		table, err := read()
		if err != nil {
			return nil, err
		}
		rows := table.group(pid, false)
		if len(rows) == 0 || hasLive(rows) || !time.Now().Before(deadline) {
			return boundedRows(rows), nil
		}
		time.Sleep(exitingPoll)
	}
}

// processRow is one line of the process table, with the numbers the listings select by and the state
// the survivor check judges by.
type processRow struct {
	pid, ppid, pgid int
	stat            string
	line            string
}

// exiting reports whether the process is already on its way out: a zombie (state Z) waiting to be
// reaped, or one the macOS ps flags E, "trying to exit", which it printed as `?E` and `?NE` for the
// survivors of a failed gate. Either leaves without anyone's help, where a running or sleeping
// process leaves only if something makes it.
func (p processRow) exiting() bool {
	return strings.HasPrefix(p.stat, "Z") || strings.Contains(p.stat, "E")
}

// hasLive reports whether any of rows is not already exiting.
func hasLive(rows []processRow) bool {
	for _, row := range rows {
		if !row.exiting() {
			return true
		}
	}
	return false
}

type processTable []processRow

func readProcesses() (processTable, error) {
	ctx, cancel := context.WithTimeout(context.Background(), describeGroupTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,etime=,command=").Output()
	if err != nil {
		return nil, err
	}
	var table processTable
	for line := range strings.SplitSeq(string(out), "\n") {
		// pid, ppid, pgid, stat and etime never contain spaces and all precede the command, so the
		// numbers are the first three fields whatever the command's argv or the column padding.
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		pgid, pgidErr := strconv.Atoi(fields[2])
		if pidErr != nil || ppidErr != nil || pgidErr != nil {
			continue
		}
		table = append(table, processRow{pid: pid, ppid: ppid, pgid: pgid, stat: fields[3], line: strings.TrimSpace(line)})
	}
	return table, nil
}

// group is pid's process group, the leader left out unless includeLeader.
func (t processTable) group(pid int, includeLeader bool) []processRow {
	var rows []processRow
	for _, p := range t {
		if p.pgid == pid && (includeLeader || p.pid != pid) {
			rows = append(rows, p)
		}
	}
	return rows
}

// departed is every descendant of pid, by parent links, that is in some other group.
func (t processTable) departed(pid int) []processRow {
	children := map[int][]processRow{}
	for _, p := range t {
		children[p.ppid] = append(children[p.ppid], p)
	}
	var rows []processRow
	queue := []int{pid}
	seen := map[int]bool{pid: true}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range children[parent] {
			if seen[child.pid] {
				continue
			}
			seen[child.pid] = true
			queue = append(queue, child.pid)
			if child.pgid != pid {
				rows = append(rows, child)
			}
		}
	}
	return rows
}

// boundedRows keeps at most describeGroupLimit rows, each cut to describeGroupRowBytes.
func boundedRows(members []processRow) []string {
	var rows []string
	for _, member := range members {
		line := member.line
		if len(rows) == describeGroupLimit {
			return append(rows, "…")
		}
		if len(line) > describeGroupRowBytes {
			line = strings.ToValidUTF8(line[:describeGroupRowBytes], "") + "…"
		}
		rows = append(rows, line)
	}
	return rows
}

// describeGroupLimit keeps a failure's evidence bounded. One straggler is the usual case and the
// interesting one; a runaway group is proven by the first few rows just as well as by all of them.
const describeGroupLimit = 8

// describeGroupRowBytes keeps one row to what identifies the process: its command and the start of
// its arguments, not a prompt the provider was handed in argv.
const describeGroupRowBytes = 512

// describeGroupTimeout bounds the one `ps`. Collecting evidence must never become the reason a
// failing test hangs to its package deadline instead of reporting.
const describeGroupTimeout = 5 * time.Second

// exitingGrace is how long the survivor check waits for processes that are already exiting. They
// leave on their own, but a host under heavy load can be slow enough about it for the table to be
// read halfway through. A process that is not exiting gets no wait.
const exitingGrace = 2 * time.Second

// exitingPoll is the pause between readings of the process table while waiting for them.
const exitingPoll = 20 * time.Millisecond

func waitGroupGone(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for processGroupAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if processGroupAlive(pid) {
		return fmt.Errorf("process group %d survived cleanup", pid)
	}
	return nil
}

func processGroupAlive(pid int) bool {
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ProcessAlive reports whether pid still exists. Tests use it to prove fixture
// descendants recorded in the trace did not survive a managed run.
func ProcessAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newBoundedBuffer(limit int) *boundedBuffer { return &boundedBuffer{limit: limit} }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	original := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = b.truncated || original > 0
		return original, nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return original, nil
	}
	_, _ = b.buf.Write(p)
	return original, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *boundedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}
