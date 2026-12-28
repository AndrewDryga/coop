package preset

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/testutil/wait"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/consult"
)

const (
	wrapperTestDeadlockTimeout = wait.Deadline // a fixture guard: a busy host only starts slowly
	wrapperTestProviderTimeout = 3 * time.Second
)

// TestDelegateWrapperShellcheck keeps the embedded coop-delegate script clean, like the
// coop-consult wrapper's check (skipped when shellcheck isn't installed).
func TestDelegateWrapperShellcheck(t *testing.T) {
	sc := shellcheckPath(t)
	f := filepath.Join(t.TempDir(), "coop-delegate")
	if err := os.WriteFile(f, []byte(DelegateWrapper()), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := shellcheckArgs(sc, f).CombinedOutput(); err != nil {
		t.Errorf("shellcheck flagged the delegate wrapper:\n%s", out)
	}
}

func TestDelegateWrapperUsageUsesMetavariables(t *testing.T) {
	const want = "usage: coop-delegate <role> [<prompt>]"
	if got := DelegateWrapper(); !strings.Contains(got, want) {
		t.Fatalf("delegate wrapper missing canonical usage %q", want)
	}
}

func shellcheckPath(t *testing.T) string {
	t.Helper()
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	if out, err := exec.Command(sc, "--version").CombinedOutput(); err != nil {
		t.Skipf("shellcheck not usable: %v\n%s", err, out)
	}
	return sc
}

// shellcheckArgs lints a wrapper file at warning severity. Info-level notes (SC2015 on the
// idiomatic `[ test ] && [ test ] || die` guards, SC2317 on the trap-invoked cleanup already
// disabled as SC2329) are version-specific noise — CI's older shellcheck emits them, local
// 0.11.0 does not — so gate on real warnings and errors, not on style that varies by version.
func shellcheckArgs(sc, f string) *exec.Cmd { return exec.Command(sc, "--severity=warning", f) }

// writeExecutable writes a script this test then runs. Holding the fork lock keeps a command that a
// parallel test starts at that moment from inheriting the open file: Linux refuses to run a file
// that any process has open for writing ("text file busy", golang/go#22315).
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(body), 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}

// delegateHarness lays out everything a wrapper run needs: the script, a stub agent
// binary that records its argv (and can run extra shell), a git repo to run in, and a
// contract file. It returns a runner bound to that environment.
type delegateHarness struct {
	t       *testing.T
	dir     string // PATH dir holding the script + stubs
	repo    string // cwd for runs (a real git repo)
	argsLog string // where stubs record their argv
	lock    string
	env     []string
	gitEnv  []string // the fixture's own git commands: no developer config, and no stub git
}

func newDelegateHarness(t *testing.T) *delegateHarness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// The wrapper reads replies with jq, which the box ships. Without it every delegate test skips,
	// the ones that never reach jq included; CI's race runners, which ship jq, run them.
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed; the delegate wrapper reads replies with it")
	}
	h := &delegateHarness{t: t, dir: t.TempDir(), repo: t.TempDir()}
	// Both config doors shut before the first git command, and in every command's environment: h.env
	// below is built from it, so the wrapper under test — which runs `git status`, `git rev-parse`,
	// and `git config` to decide whether the delegate committed — sees the same empty config as the
	// fixture repo (.agent/kb/rules/hermetic-git-tests.md). Never t.Setenv: it bars a parallel test.
	h.gitEnv = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(h.dir, "noglobal"), "GIT_CONFIG_SYSTEM="+filepath.Join(h.dir, "nosystem"))
	h.argsLog = filepath.Join(h.dir, "argv")
	h.lock = filepath.Join(h.dir, "lock")
	writeExecutable(t, filepath.Join(h.dir, "coop-delegate"), DelegateWrapper())
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	flock := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestDelegateFlockHelper$ -- \"$@\"\n", testBinary)
	writeExecutable(t, filepath.Join(h.dir, "flock"), flock)
	setsid := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestDelegateSetsidHelper$ -- \"$@\"\n", testBinary)
	writeExecutable(t, filepath.Join(h.dir, "setsid"), setsid)
	timeout := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestDelegateTimeoutHelper$ -- \"$@\"\n", testBinary)
	writeExecutable(t, filepath.Join(h.dir, "timeout"), timeout)
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@t"},
		{"config", "user.name", "t"},
		{"commit", "--allow-empty", "-qm", "init"},
	} {
		h.git(h.repo, args...)
	}
	contract := filepath.Join(h.dir, "contract.md")
	if err := os.WriteFile(contract, []byte("ROLE CONTRACT TEXT"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.env = make([]string, 0, len(h.gitEnv)+11)
	for _, entry := range h.gitEnv {
		if !strings.HasPrefix(entry, "COOP_") {
			h.env = append(h.env, entry)
		}
	}
	h.env = append(h.env,
		"PATH="+h.dir+":"+os.Getenv("PATH"),
		"TMPDIR="+h.dir,
		"COOP_DELEGATE_FAST_TARGETS=antigravity:gemini-3.5-flash",
		"COOP_DELEGATE_FAST_CONTRACT="+contract,
		"COOP_DELEGATE_LOCK="+h.lock,
		"COOP_PRIMARY=claude",
		"COOP_PEERS=codex antigravity grok",
		DelegateDepthEnv+"=0",
		"COOP_DELEGATE_FLOCK_HELPER=1",
		"COOP_DELEGATE_SETSID_HELPER=1",
		"COOP_DELEGATE_TIMEOUT_HELPER=1",
	)
	return h
}

func TestDelegateHarnessScrubsAmbientCoopEnvironment(t *testing.T) {
	t.Setenv("COOP_AMBIENT_ONLY", "must-not-survive")
	t.Setenv("COOP_DELEGATE_FAST_CONTRACT", "/nonexistent")
	t.Setenv("COOP_PEERS", "ambient-peer")

	h := newDelegateHarness(t)
	values := map[string][]string{}
	for _, entry := range h.env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(name, "COOP_") {
			values[name] = append(values[name], value)
		}
	}
	if len(values["COOP_AMBIENT_ONLY"]) != 0 {
		t.Fatalf("ambient-only co:op variable survived: %v", values["COOP_AMBIENT_ONLY"])
	}
	if got := values["COOP_DELEGATE_FAST_CONTRACT"]; len(got) != 1 || got[0] == "/nonexistent" {
		t.Fatalf("delegate contract env = %v, want one harness-owned path", got)
	}
	if got := values["COOP_PEERS"]; len(got) != 1 || got[0] != "codex antigravity grok" {
		t.Fatalf("delegate peers env = %v, want harness-owned scope", got)
	}
}

func TestDelegateFlockHelper(t *testing.T) {
	if os.Getenv("COOP_DELEGATE_FLOCK_HELPER") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) != 4 || args[0] != "--" || args[1] != "-w" {
		os.Exit(2)
	}
	seconds, err := strconv.Atoi(args[2])
	if err != nil || seconds < 0 {
		os.Exit(2)
	}
	fd, err := strconv.Atoi(args[3])
	if err != nil || fd < 0 {
		os.Exit(2)
	}
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			os.Exit(0)
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			os.Exit(1)
		}
		if marker := os.Getenv("COOP_DELEGATE_BLOCKED_MARKER"); marker != "" {
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				if err := os.WriteFile(marker+".tmp", []byte("blocked\n"), 0o600); err != nil {
					os.Exit(2)
				}
				if err := os.Rename(marker+".tmp", marker); err != nil {
					os.Exit(2)
				}
			}
		}
		if !time.Now().Before(deadline) {
			os.Exit(1)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDelegateSetsidHelper(t *testing.T) {
	if os.Getenv("COOP_DELEGATE_SETSID_HELPER") != "1" {
		return
	}
	args := helperArgs()
	if len(args) == 0 {
		os.Exit(2)
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		os.Exit(127)
	}
	if group, err := syscall.Getpgid(0); err != nil || group == os.Getpid() {
		os.Exit(1)
	}
	if _, err := syscall.Setsid(); err != nil {
		os.Exit(1)
	}
	if err := syscall.Exec(path, args, os.Environ()); err != nil {
		os.Exit(126)
	}
}

func TestDelegateTimeoutHelper(t *testing.T) {
	if os.Getenv("COOP_DELEGATE_TIMEOUT_HELPER") != "1" {
		return
	}
	args := helperArgs()
	if len(args) < 4 || args[0] != "-k" {
		os.Exit(2)
	}
	grace, err := strconv.Atoi(args[1])
	if err != nil || grace < 1 {
		os.Exit(2)
	}
	seconds, err := strconv.Atoi(args[2])
	if err != nil || seconds < 1 {
		os.Exit(2)
	}
	cmd := exec.Command(args[3], args[4:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(126)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		os.Exit(commandExitCode(err))
	case <-time.After(time.Duration(seconds) * time.Second):
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-done:
		os.Exit(124)
	case <-time.After(time.Duration(grace) * time.Second):
		_ = cmd.Process.Kill()
		<-done
		os.Exit(137)
	}
}

func helperArgs() []string {
	for index, arg := range os.Args {
		if arg == "--" {
			return os.Args[index+1:]
		}
	}
	return nil
}

func commandExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return 1
}

func TestDelegateCodexAccountSlot(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex:flash@abcd")
	h.stub("codex", "echo slot-$COOP_CODEX_SLOT")
	out, code := h.run("fast", "Make the change")
	if code != 0 || !strings.Contains(out, "slot-abcd") {
		t.Fatalf("delegate %d: %s", code, out)
	}
}

func TestDelegateWrapperFallsBackOnRateLimit(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex:gpt-5.6-sol/xhigh antigravity:gemini-3.5-flash")
	h.stub("codex", "echo codex:$COOP_DELEGATE_DEPTH >>"+calls+"; echo 'usage limit reached' >&2; exit 9")
	h.stub("antigravity", "echo antigravity:$COOP_DELEGATE_DEPTH >>"+calls+"; echo fallback-work")
	out, code := h.run("fast", "Implement the thing")
	if code != 0 {
		t.Fatalf("exit = %d, want fallback success:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex:1\nantigravity:1\n" {
		t.Fatalf("calls = %q, want rung 0 then rung 1", got)
	}
	for _, want := range []string{"codex:gpt-5.6-sol/xhigh rate limited", "finished on antigravity:gemini-3.5-flash"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// A delegate is its own client, so it runs on the box's PATH, not the lead's: a Codex lead prepends
// its vendored rg to every command it runs, which a role's client may refuse as untrusted (the
// consult side: TestConsultPeerRunsOnTheBoxPath).
func TestDelegateRunsOnTheBoxPath(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	lead := t.TempDir() // the lead client's own tool directory
	if err := os.WriteFile(filepath.Join(lead, "rg"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(h.dir, "delegate-path")
	h.stub("antigravity", `printf '%s' "$PATH" >"`+seen+`"; echo work`)
	boxPath := h.dir + ":" + os.Getenv("PATH")
	h.env = append(h.env, "PATH="+lead+":"+boxPath, "COOP_BOX_PATH="+boxPath)
	if out, code := h.run("fast", "Implement the thing"); code != 0 {
		t.Fatalf("exit = %d:\n%s", code, out)
	}
	if got, err := os.ReadFile(seen); err != nil || string(got) != boxPath {
		t.Fatalf("the delegate ran on PATH %q (%v), want the box's %q", got, err, boxPath)
	}
}

// refusedLogin is a stub body that answers as a pinned client did when its login was refused: the
// captured stdout and stderr (internal/agent/testdata/login-failures), and a failing exit.
func refusedLogin(t *testing.T, provider, capture, calls string) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "agent", "testdata", "login-failures"))
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("echo %s >>%s; cat %q", provider, calls, filepath.Join(dir, capture+".stdout"))
	if _, err := os.Stat(filepath.Join(dir, capture+".stderr")); err == nil {
		body += fmt.Sprintf("; cat %q >&2", filepath.Join(dir, capture+".stderr"))
	}
	return body + "; exit 1"
}

// A role hands its task to the next rung when its client refuses the login — every pinned client's
// refusal, as it really prints it — just as it does for a limit such as Grok's 402, "run out of
// credits". A server error in the same shape ends the role where it failed.
func TestDelegateWrapperHandsOverARefusedLoginOrAQuota(t *testing.T) {
	t.Parallel()
	grokStatus := func(status int, message string) string {
		return fmt.Sprintf(`printf '%%s\n' '{"type":"error","message":"Internal error: {\\n  \\"message\\": \\"%[1]s\\",\\n  \\"http_status\\": %[2]d\\n}"}'; printf '%%s\n' 'Error: Internal error: {' '  "message": "%[1]s",' '  "http_status": %[2]d' '}' >&2; exit 1`, message, status)
	}
	for _, tc := range []struct {
		name, provider, body, want string
		wantCode                   int
	}{
		{"claude refused", "claude", "", "claude-not-logged-in", 0},
		{"codex refused", "codex", "", "codex-rejected-key", 0},
		{"antigravity refused", "antigravity", "", "antigravity-rejected-key", 0},
		{"grok refused", "grok", "", "grok-rejected-login", 0},
		{"grok credits", "grok", grokStatus(402, "API error (status 402 Payment Required): insufficient_credits: You have run out of credits."), "grok rate limited — trying fallback", 0},
		{"grok server error", "grok", grokStatus(500, "API error (status 500 Internal Server Error): internal_error: boom."), "FAILED on grok (exit 1)", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newDelegateHarness(t)
			calls := filepath.Join(h.dir, "calls")
			fallback := "antigravity"
			if tc.provider == "antigravity" {
				fallback = "codex"
			}
			body, want := tc.body, tc.want
			if body == "" {
				body, want = refusedLogin(t, tc.provider, tc.want, calls), tc.provider+" failed permanently — trying fallback"
			} else {
				body = "echo " + tc.provider + " >>" + calls + "; " + body
			}
			h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS="+tc.provider+" "+fallback, "COOP_PEERS=claude codex antigravity grok")
			h.stub(tc.provider, body)
			h.stub(fallback, "echo "+fallback+" >>"+calls+"; echo fallback-work")
			out, code := h.run("fast", "Implement the thing")
			got, _ := os.ReadFile(calls)
			if code != tc.wantCode || strings.Contains(string(got), fallback) != (tc.wantCode == 0) || !strings.Contains(out, want) {
				t.Fatalf("exit = %d after calls %q, want exit %d and %q:\n%s", code, got, tc.wantCode, want, out)
			}
		})
	}
}

// A refused login is read from the client's own error, never from what the agent said: a reply
// that quotes the client's refusal words and then fails is an ordinary failure, not a reason to
// hand the task elsewhere.
func TestDelegateWrapperIgnoresLoginWordsInTheReply(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=antigravity codex")
	h.stub("antigravity", "echo antigravity >>"+calls+`; printf '%s\n' \
'{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"API key not valid is the error you saw"}}' \
'{"event":"result","result":{"status":"ERROR","error":"[API Error: 500 internal]"}}'; exit 7`)
	h.stub("codex", "echo codex >>"+calls)
	out, code := h.run("fast", "task")
	if got, _ := os.ReadFile(calls); code != 7 || string(got) != "antigravity\n" || !strings.Contains(out, "API key not valid is the error you saw") {
		t.Fatalf("reply prose = (exit %d, calls %q), want the reply shown, the original failure and no fallback:\n%s", code, got, out)
	}
}

// A target that could not start (126/127) fails the same way every time, so the role moves on —
// under the same checks as a rate limit: a refused login after the attempt edited the tree stops.
func TestDelegateWrapperPermanentFailureFallbackKeepsTheTreeChecks(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; exit 127")
	h.stub("antigravity", "echo antigravity >>"+calls+"; echo fallback-work")
	if out, code := h.run("fast", "task"); code != 0 || !strings.Contains(out, "codex failed permanently — trying fallback") {
		t.Fatalf("a target that could not start = exit %d, want the fallback:\n%s", code, out)
	}

	h = newDelegateHarness(t)
	calls = filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=grok antigravity")
	h.stub("grok", "echo partial > partial.txt; "+refusedLogin(t, "grok", "grok-rejected-login", calls))
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if got, _ := os.ReadFile(calls); code != 1 || string(got) != "grok\n" || !strings.Contains(out, "failed permanently after changing the worktree; fallback stopped") {
		t.Fatalf("a refused login after an edit = (exit %d, calls %q), want the fallback stopped:\n%s", code, got, out)
	}
}

// runLedgerHarness is a delegate harness inside a Coop run: the run's role ledger exists in the
// repository (.agent/runs, ignored by Git, as a loop prepares it) and COOP_RUN_ID names it.
func runLedgerHarness(t *testing.T) *delegateHarness {
	t.Helper()
	h := newDelegateHarness(t)
	for _, cmd := range [][]string{{"sh", "-c", "echo .agent/runs/ > .gitignore"}, {"git", "add", ".gitignore"}, {"git", "commit", "-qm", "ignore the ledger"}} {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir, c.Env = h.repo, h.env
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", cmd, err, out)
		}
	}
	ledger := filepath.Join(h.repo, ".agent", "runs", "run1.peers.jsonl")
	if err := os.MkdirAll(filepath.Dir(ledger), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledger, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "COOP_RUN_ID=run1")
	return h
}

// The wrapper appends to the run's ledger as it goes. That bookkeeping is not the delegate changing
// the tree: a limited target still hands over, and a target that failed permanently hands over and
// is skipped by the run's next call.
func TestDelegateWrapperFallsBackInsideARunLedger(t *testing.T) {
	t.Parallel()
	h := runLedgerHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo fallback-work")
	if out, code := h.run("fast", "task"); code != 0 || !strings.Contains(out, "codex rate limited — trying fallback") {
		t.Fatalf("a rate limit inside a run = exit %d, want the fallback:\n%s", code, out)
	}

	h = runLedgerHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=grok antigravity")
	h.stub("grok", refusedLogin(t, "grok", "grok-rejected-login", calls))
	h.stub("antigravity", "echo antigravity >>"+calls+"; echo fallback-work")
	if out, code := h.run("fast", "task"); code != 0 || !strings.Contains(out, "grok failed permanently — trying fallback") {
		t.Fatalf("first call in the run = exit %d, want the fallback:\n%s", code, out)
	}
	if out, code := h.run("fast", "task"); code != 0 || !strings.Contains(out, "skipping grok — this exact target already failed permanently in this run") {
		t.Fatalf("second call in the run = exit %d, want the refused target skipped:\n%s", code, out)
	}
	if got, _ := os.ReadFile(calls); string(got) != "grok\nantigravity\nantigravity\n" {
		t.Fatalf("calls = %q, want grok once and antigravity on both calls", got)
	}
}

// A call whose every target is skipped did no work, so it must not exit 0 as if it had.
func TestDelegateWrapperFailsWhenNoUsableTargetIsLeft(t *testing.T) {
	t.Parallel()
	h := runLedgerHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=grok")
	h.stub("grok", refusedLogin(t, "grok", "grok-rejected-login", calls))
	if out, code := h.run("fast", "task"); code == 0 {
		t.Fatalf("refused login on the only target = exit 0, want a failure:\n%s", out)
	}
	out, code := h.run("fast", "task")
	if code == 0 || !strings.Contains(out, "no usable target left") {
		t.Fatalf("second call with the only target quarantined = exit %d, want a failure naming no usable target:\n%s", code, out)
	}
	if strings.Contains(out, "finished on") {
		t.Fatalf("a call that ran nothing reported a finish:\n%s", out)
	}
	if got, _ := os.ReadFile(calls); string(got) != "grok\n" {
		t.Fatalf("calls = %q, want the quarantined target launched once", got)
	}

	h = runLedgerHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex grok")
	h.stub("codex", "echo 'rate limit exceeded' >&2; exit 8")
	h.stub("grok", refusedLogin(t, "grok", "grok-rejected-login", filepath.Join(h.dir, "calls")))
	if out, code := h.run("fast", "task"); code == 0 {
		t.Fatalf("rate limit then refused login = exit 0, want a failure:\n%s", out)
	}
	if out, code := h.run("fast", "task"); code == 0 || !strings.Contains(out, "no usable target left") {
		t.Fatalf("rate limit then a quarantined target = exit %d, want a failure naming no usable target:\n%s", code, out)
	}
}

func TestDelegateWrapperReportsAllUnmountedTargetsBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	for index, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_PRIMARY=") || strings.HasPrefix(entry, "COOP_PEERS=") {
			h.env[index] = strings.SplitN(entry, "=", 2)[0] + "="
		}
	}
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "no target with mounted credentials") {
		t.Fatalf("all-unmounted targets = exit %d, want explicit refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched without mounted credentials: %v", err)
	}
}

func TestDelegateWrapperStopsFallbackAfterEdit(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; echo partial > partial.txt; echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 8 || !strings.Contains(out, "after changing the worktree") {
		t.Fatalf("changed-tree limit = (exit %d), want safe refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after an edit", got)
	}
}

func TestDelegateWrapperStopsFallbackAfterIgnoredEdit(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	if err := os.WriteFile(filepath.Join(h.repo, ".gitignore"), []byte("ignored-state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".gitignore"}, {"commit", "-qm", "ignore fixture"}} {
		h.git(h.repo, args...)
	}
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; echo changed > ignored-state; echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 8 || !strings.Contains(out, "changing ignored files") {
		t.Fatalf("ignored edit = (exit %d), want safe refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after ignored edit", got)
	}
}

func TestDelegateWrapperStopsFallbackAfterCommitAndReset(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; git commit --allow-empty -qm transient; git reset --hard HEAD^ >/dev/null; echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 3 || !strings.Contains(out, "Git history") {
		t.Fatalf("commit-reset = (exit %d), want reflog refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after commit-reset", got)
	}
}

func TestDelegateWrapperDetectsSuccessfulCommitAndReset(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.stub("antigravity", "git commit --allow-empty -qm transient; git reset --hard HEAD^ >/dev/null")
	out, code := h.run("fast", "task")
	if code != 3 || !strings.Contains(out, "Git history") || strings.Contains(out, "finished on") {
		t.Fatalf("successful commit-reset = (exit %d), want loud commit:never refusal:\n%s", code, out)
	}
}

func TestDelegateWrapperStopsFallbackAfterRefMutation(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; git tag hidden-mutation; echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 3 || !strings.Contains(out, "Git history") {
		t.Fatalf("ref mutation = (exit %d), want fallback refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after ref mutation", got)
	}
}

// Linked worktrees of one repository share its refs and reflogs, so a commit made in another
// worktree while a delegate works lands in the history the wrapper compares. The wrapper used to
// refuse the delegate for it (exit 3) although the delegate had only edited a file. The wrapper
// cannot see who committed, so the stub makes the other worktree's commit itself: the history it
// leaves is the same as another session's.
func TestDelegateWrapperIgnoresAnotherWorktreesCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		add        []string // git worktree add options for the linked worktree
		fromLinked bool     // the delegate works in the linked worktree and the main one commits
	}{
		{name: "linked worktree on a branch", add: []string{"-b", "other"}},
		{name: "detached linked worktree", add: []string{"--detach"}},
		{name: "main worktree", add: []string{"-b", "other"}, fromLinked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newDelegateHarness(t)
			linked := filepath.Join(t.TempDir(), "linked")
			h.git(h.repo, append(append([]string{"worktree", "add", "-q"}, tc.add...), linked)...)
			committer := linked
			if tc.fromLinked {
				committer, h.repo = h.repo, linked
			}
			base := h.git(committer, "rev-parse", "HEAD")
			h.stub("antigravity", fmt.Sprintf("echo work >delegate.txt; git -C %q commit --allow-empty -qm concurrent", committer))
			out, code := h.run("fast", "task")
			if code != 0 || !strings.Contains(out, "finished on") {
				t.Fatalf("another worktree's commit = (exit %d), want the delegate's edit accepted:\n%s", code, out)
			}
			if h.git(committer, "rev-parse", "HEAD") == base {
				t.Fatal("the other worktree did not commit, so the test proved nothing")
			}
			if _, err := os.Stat(filepath.Join(h.repo, "delegate.txt")); err != nil {
				t.Fatalf("the delegate's edit is missing: %v", err)
			}
		})
	}
}

// Only another worktree's HEAD and branch are left out: a delegate in a linked worktree still
// answers for that worktree's own history and for every shared ref, also when its worktree is
// detached and has no branch of its own.
func TestDelegateWrapperDetectsHistoryChangesInALinkedWorktree(t *testing.T) {
	t.Parallel()
	for mode, add := range map[string][]string{"on a branch": {"-b", "linked"}, "detached": {"--detach"}} {
		for name, change := range map[string]string{
			"commit and reset": "git commit --allow-empty -qm transient; git reset --hard HEAD^ >/dev/null",
			"new branch":       "git branch spare",
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				t.Parallel()
				h := newDelegateHarness(t)
				linked := filepath.Join(t.TempDir(), "linked")
				h.git(h.repo, append(append([]string{"worktree", "add", "-q"}, add...), linked)...)
				h.repo = linked
				h.stub("antigravity", change)
				out, code := h.run("fast", "task")
				if code != 3 || !strings.Contains(out, "Git history") || strings.Contains(out, "finished on") {
					t.Fatalf("%s in a linked worktree %s = (exit %d), want the commit:never refusal:\n%s", name, mode, code, out)
				}
			})
		}
	}
}

func TestDelegateWrapperFailsClosedWhenGitHeadIsUnverifiable(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\nif [ \"$1\" = rev-parse ]; then exit 70; fi\nexec " + realGit + " \"$@\"\n"
	writeExecutable(t, filepath.Join(h.dir, "git"), shim)
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "cannot verify Git HEAD") {
		t.Fatalf("unverifiable Git HEAD = (exit %d), want fail-closed refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched without a verified Git HEAD: %v", err)
	}
}

func TestDelegateWrapperRejectsDisabledReflogsBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.git(h.repo, "config", "core.logAllRefUpdates", "false")
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "Git reflogs are disabled") {
		t.Fatalf("disabled reflogs = exit %d, want fail-closed refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched without reflog proof: %v", err)
	}
}

func TestDelegateWrapperBoundsIgnoredTreeSnapshot(t *testing.T) {
	h := newDelegateHarness(t)
	if err := os.WriteFile(filepath.Join(h.repo, ".gitignore"), []byte("large-ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".gitignore"}, {"commit", "-qm", "ignore fixture cache"}} {
		h.git(h.repo, args...)
	}
	large := filepath.Join(h.repo, "large-ignored")
	if err := os.WriteFile(large, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(large, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte{'x'}, 1<<20)
	remaining := int64(delegateSnapshotBlocks+1024) * 1024
	for remaining > 0 {
		write := int64(len(chunk))
		if remaining < write {
			write = remaining
		}
		if _, err := f.Write(chunk[:write]); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		remaining -= write
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; echo 'usage limit reached' >&2; exit 9")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 9 || !strings.Contains(out, "snapshot size/time bounds apply") {
		t.Fatalf("oversized ignored snapshot = exit %d, want bounded fail-closed fallback:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("oversized ignored snapshot calls = %q, want no fallback", got)
	}
}

func TestDelegateWrapperFailsClosedWhenGitStatusFails(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\nif [ \"$1\" = status ]; then exit 70; fi\nexec " + realGit + " \"$@\"\n"
	writeExecutable(t, filepath.Join(h.dir, "git"), shim)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; echo 'rate limit exceeded' >&2; exit 8")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 8 || !strings.Contains(out, "could not be verified") {
		t.Fatalf("git status failure = (exit %d), want fail-closed refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback when Git inspection fails", got)
	}
}

func TestDelegateWrapperReleasesLockWhenAttemptDirFails(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	notDir := filepath.Join(h.dir, "not-a-directory")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "TMPDIR="+notDir)
	h.stub("antigravity", "")
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "cannot create attempt directory") {
		t.Fatalf("attempt-dir failure = (exit %d):\n%s", code, out)
	}
	if _, err := os.Stat(h.lock); !os.IsNotExist(err) {
		t.Fatalf("delegate lock leaked after attempt-dir failure: %v", err)
	}
}

func TestDelegateWrapperStopsFallbackFromDirtyBaseline(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	if err := os.WriteFile(filepath.Join(h.repo, "existing.txt"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.stub("codex", "echo codex >>"+calls+"; echo 'rate limit exceeded' >&2; exit 6")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 6 || !strings.Contains(out, "worktree was already dirty") {
		t.Fatalf("dirty-tree limit = (exit %d), want safe refusal:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback from dirty baseline", got)
	}
}

// A box that hides a tracked file shows it as modified, and in some boxes the file cannot be read.
// The fallback checks leave out exactly the paths Coop names, and still stop on another dirty file,
// on a status that fails, and on a file the snapshot cannot read.
func TestDelegateWrapperFallbackLeavesOutOnlyTheHiddenTrackedPaths(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads a file with no permissions")
	}
	prepare := func(t *testing.T, names ...string) (*delegateHarness, string) {
		h := newDelegateHarness(t)
		calls := filepath.Join(h.dir, "calls")
		for _, name := range names {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(h.repo, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(h.repo, name), []byte("token=1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, cmd := range [][]string{{"git", "add", "-A"}, {"git", "commit", "-qm", "track the private files"}} {
			c := exec.Command(cmd[0], cmd[1:]...)
			c.Dir, c.Env = h.repo, h.env
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%v: %v\n%s", cmd, err, out)
			}
		}
		// As in a box that denies the hidden files: nothing can read them.
		for _, name := range names {
			file := filepath.Join(h.repo, name)
			if err := os.Chmod(file, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(file, 0o644) })
		}
		h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
		h.stub("codex", "echo codex >>"+calls+"; echo 'rate limit exceeded' >&2; exit 6")
		h.stub("antigravity", "echo antigravity >>"+calls)
		return h, calls
	}
	stopped := func(t *testing.T, what string, h *delegateHarness, calls string) {
		t.Helper()
		out, code := h.run("fast", "task")
		if got, _ := os.ReadFile(calls); code != 6 || string(got) != "codex\n" || strings.Contains(out, "trying fallback") {
			t.Fatalf("%s = (exit %d, calls %q), want the fallback stopped:\n%s", what, code, got, out)
		}
	}
	const hidden = "COOP_HIDDEN_TRACKED=.npmrc\nconfig/local.env"

	h, calls := prepare(t, ".npmrc", "config/local.env")
	stopped(t, "without the list", h, calls)

	h, calls = prepare(t, ".npmrc", "config/local.env")
	h.env = append(h.env, hidden)
	out, code := h.run("fast", "task")
	if got, _ := os.ReadFile(calls); code != 0 || string(got) != "codex\nantigravity\n" {
		t.Fatalf("with the hidden paths named = (exit %d, calls %q), want the fallback:\n%s", code, got, out)
	}

	h, calls = prepare(t, ".npmrc", "config/local.env")
	h.env = append(h.env, hidden)
	if err := os.WriteFile(filepath.Join(h.repo, "existing.txt"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	stopped(t, "another dirty file", h, calls)

	h, calls = prepare(t, ".npmrc", "config/local.env")
	h.env = append(h.env, "COOP_HIDDEN_TRACKED=.npmrc")
	stopped(t, "a path the list does not name", h, calls)

	// The delegate breaks the index, so the status after it fails.
	h, calls = prepare(t, ".npmrc", "config/local.env")
	h.env = append(h.env, hidden)
	h.stub("codex", "echo codex >>"+calls+"; printf broken > .git/index; echo 'rate limit exceeded' >&2; exit 6")
	stopped(t, "a failed status", h, calls)

	// tar would read this name as a pattern, so the snapshot keeps the file and cannot read it.
	h, calls = prepare(t, "config/[local].env")
	h.env = append(h.env, "COOP_HIDDEN_TRACKED=config/[local].env")
	stopped(t, "a hidden name that is a tar pattern", h, calls)
}

func TestDelegateWrapperFallbackDecisionMatrix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		codexBody string
		agyBody   string
		wantCode  int
		wantAgy   bool
		wantText  string
	}{
		{
			name:      "ordinary stderr failure",
			codexBody: `echo codex >>"$CALLS"; echo ordinary-failure >&2; exit 7`,
			agyBody:   `echo antigravity >>"$CALLS"`,
			wantCode:  7, wantText: "ordinary-failure",
		},
		{
			name:      "successful prose mentioning a limit",
			codexBody: `echo codex >>"$CALLS"; echo "rate limit handling documented"`,
			agyBody:   `echo antigravity >>"$CALLS"`,
			wantCode:  0,
		},
		{
			name:      "failed prose mentioning a limit",
			codexBody: `echo codex >>"$CALLS"; echo "failed while task text mentions rate limit handling"; exit 7`,
			agyBody:   `echo antigravity >>"$CALLS"`,
			wantCode:  7,
		},
		{
			name:      "all rungs limited once",
			codexBody: `echo codex >>"$CALLS"; echo "usage limit reached" >&2; exit 9`,
			agyBody:   `echo antigravity >>"$CALLS"; echo "RESOURCE_EXHAUSTED" >&2; exit 8`,
			wantCode:  8,
			wantAgy:   true,
			wantText:  "FAILED on antigravity:two",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newDelegateHarness(t)
			calls := filepath.Join(h.dir, "calls")
			h.env = append(h.env,
				"CALLS="+calls,
				"COOP_DELEGATE_FAST_TARGETS=codex:one antigravity:two",
			)
			h.stub("codex", tc.codexBody)
			h.stub("antigravity", tc.agyBody)
			out, code := h.run("fast", "task")
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d:\n%s", code, tc.wantCode, out)
			}
			gotCalls, _ := os.ReadFile(calls)
			hasAgy := strings.Contains(string(gotCalls), "antigravity")
			if hasAgy != tc.wantAgy {
				t.Errorf("Antigravity called = %v, want %v:\n%s", hasAgy, tc.wantAgy, gotCalls)
			}
			if strings.Count(string(gotCalls), "codex") != 1 || strings.Count(string(gotCalls), "antigravity") > 1 {
				t.Errorf("each rung must run at most once:\n%s", gotCalls)
			}
			if tc.wantText != "" && !strings.Contains(out, tc.wantText) {
				t.Errorf("output missing %q:\n%s", tc.wantText, out)
			}
		})
	}
}

func TestDelegateWrapperValidatesEveryRungBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex:one not-a-provider:two", "CALLS="+calls)
	h.stub("codex", `echo called >"$CALLS"`)
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "unknown agent") {
		t.Fatalf("invalid later rung = (exit %d), want validation failure:\n%s", code, out)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("first rung dispatched before the later rung was validated")
	}
}

func TestDelegateWrapperSkipsRungWithoutMountedCredentials(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	for i, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_DELEGATE_FAST_TARGETS=") {
			h.env[i] = "COOP_DELEGATE_FAST_TARGETS=claude:one codex:two"
		}
		if strings.HasPrefix(entry, "COOP_PEERS=") {
			h.env[i] = "COOP_PEERS=antigravity"
		}
	}
	h.stub("claude", "echo AVAILABLE_OK")
	out, code := h.run("fast", "task")
	if code != 0 || !strings.Contains(out, "skipping codex:two") || !strings.Contains(out, "AVAILABLE_OK") {
		t.Fatalf("unmounted fallback should be skipped while valid rung runs (exit %d):\n%s", code, out)
	}
}

// stub installs a fake agent binary that records its argv, then runs extra script. It answers under
// the executable the agent's delegate command runs (agy for antigravity), so the wrapper never
// reaches a real client on PATH.
func (h *delegateHarness) stub(agent, extra string) {
	h.t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\n%s\n", h.argsLog, extra)
	writeExecutable(h.t, filepath.Join(h.dir, clientBinary(agent)), script)
}

// clientBinary is a registered agent's CLI executable, and the name itself for a test-only agent.
func clientBinary(agent string) string {
	if a, ok := agents.Get(agent); ok {
		for _, client := range a.LockedClients(agents.ClientPlatform{OS: "linux", Architecture: "amd64", Libc: "glibc"}) {
			if client.Client == egress.ClientCLI {
				return client.Binary
			}
		}
	}
	return agent
}

func (h *delegateHarness) run(args ...string) (string, int) {
	h.t.Helper()
	return h.runContext(context.Background(), args...)
}

// git runs a fixture git command in dir under the harness's pinned config and returns its output.
func (h *delegateHarness) git(dir string, args ...string) string {
	h.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, h.gitEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (h *delegateHarness) runContext(ctx context.Context, args ...string) (string, int) {
	h.t.Helper()
	cmd := exec.CommandContext(ctx, filepath.Join(h.dir, "coop-delegate"), args...)
	cmd.Dir = h.repo
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		h.t.Fatalf("run coop-delegate: %v\n%s", err, out)
	}
	return string(out), code
}

func (h *delegateHarness) runGroupDeadline(deadline time.Duration, args ...string) (string, int, bool) {
	h.t.Helper()
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), args...)
	cmd.Dir, cmd.Env = h.repo, h.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return output.String(), commandExitCode(err), false
	case <-time.After(deadline):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return output.String(), -1, true
	}
}

func TestDelegateWrapperRunsRole(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.stub("antigravity", "echo depth=$COOP_DELEGATE_DEPTH; echo did-the-work")
	out, code := h.run("fast", "Implement the thing")
	if code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	// The completion line names the role and the agent that ACTUALLY ran, and claims nothing
	// else: no file counts, no test outcomes, no "now review and commit" (that duty lives in the
	// generated contract, not after every invocation).
	if !strings.Contains(out, "[coop-delegate fast: finished on antigravity:gemini-3.5-flash]") {
		t.Errorf("missing the completion line naming the role and its agent:\n%s", out)
	}
	for _, fabricated := range []string{"git diff", "run the gate", "commit yourself", "file(s) changed", "tests passed"} {
		if strings.Contains(out, fabricated) {
			t.Errorf("the completion line must not claim or instruct %q:\n%s", fabricated, out)
		}
	}
	if !strings.Contains(out, "did-the-work") {
		t.Errorf("the delegate's own bounded reply must be forwarded:\n%s", out)
	}
	if !strings.Contains(out, "depth=1") {
		t.Errorf("delegate child did not receive %s=1:\n%s", DelegateDepthEnv, out)
	}
	argv, _ := os.ReadFile(h.argsLog)
	got := string(argv)
	if !strings.HasPrefix(got, "--dangerously-skip-permissions\n--model\ngemini-3.5-flash\n--output-format\nstream-json\n-p\n") {
		t.Errorf("agy argv is not the write-capable stream-json run with the role's model:\n%s", got)
	}
	for _, want := range []string{"ROLE CONTRACT TEXT", "Implement the thing"} {
		if !strings.Contains(got, want) {
			t.Errorf("agy argv missing %q (contract/prompt wiring):\n%s", want, got)
		}
	}
}

// A role's effort reaches agy as its own --effort flag, next to the model.
func TestDelegateWrapperPassesAntigravityEffort(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=antigravity:gemini-3.8-flash/high")
	h.stub("antigravity", "echo did-the-work")
	if out, code := h.run("fast", "Implement the thing"); code != 0 || !strings.Contains(out, "finished on antigravity:gemini-3.8-flash/high") {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	argv, _ := os.ReadFile(h.argsLog)
	if !strings.HasPrefix(string(argv), "--dangerously-skip-permissions\n--model\ngemini-3.8-flash\n--effort\nhigh\n--output-format\nstream-json\n-p\n") {
		t.Fatalf("agy argv does not carry the role's effort:\n%s", argv)
	}
}

// agy's stream-json is decoded for the lead: the reply steps' text, never a tool's output or the raw
// events, and the result event's totals become one usage row (fresh plus cached input).
func TestDelegateWrapperDecodesTheAntigravityStream(t *testing.T) {
	t.Parallel()
	h := runLedgerHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=antigravity:gemini-3.8-flash")
	const id = "88342547-85d7-4461-8f6d-89890cf60034"
	h.stub("antigravity", `printf '%s\n' \
'{"event":"init","conversation_id":"`+id+`","init":{"model":"gemini-3.8-flash","permission_mode":"always-proceed"}}' \
'{"event":"step_update","step_update":{"conversation_id":"`+id+`","step_index":0,"state":"DONE","step_type":"user_input"}}' \
'{"event":"step_update","step_update":{"conversation_id":"`+id+`","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"Checking the folder.\n","usage":{"input_tokens":600,"output_tokens":30,"cache_read_tokens":400}}}' \
'{"event":"step_update","step_update":{"conversation_id":"`+id+`","step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"TOOL_OUTPUT_NOT_THE_REPLY"}}}' \
'{"event":"step_update","step_update":{"conversation_id":"`+id+`","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"All done.\n","usage":{"input_tokens":1200,"output_tokens":60,"cache_read_tokens":800}}}' \
'{"event":"result","result":{"conversation_id":"`+id+`","status":"SUCCESS","response":"Checking the folder.\nAll done.\n","duration_seconds":3.059647449,"num_turns":1,"usage":{"input_tokens":1800,"output_tokens":90,"thinking_tokens":30,"cache_read_tokens":1200,"total_tokens":1890}}}'`)
	out, code := h.run("fast", "task")
	if code != 0 || !strings.Contains(out, "Checking the folder.\nAll done.\n") || strings.Contains(out, "TOOL_OUTPUT_NOT_THE_REPLY") || strings.Contains(out, `"event":`) {
		t.Fatalf("decoded agy delegate output = exit %d:\n%s", code, out)
	}
	data, err := os.ReadFile(filepath.Join(h.repo, ".agent", "runs", "run1.peers.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" && !strings.Contains(line, `"kind":"role_health"`) {
			rows = append(rows, line)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("usage rows = %q, want one", rows)
	}
	for _, want := range []string{`"provider":"antigravity"`, `"role":"fast"`, `"mode":"delegate"`, `"target":"antigravity:gemini-3.8-flash"`,
		`"in":3000`, `"out":90`, `"fresh_in":1800`, `"cache_read":1200`, `"provider_ms":3059`} {
		if !strings.Contains(rows[0], want) {
			t.Errorf("agy usage row missing %s: %s", want, rows[0])
		}
	}
}

func TestDelegateWrapperKeepsRawTailAfterDecodeError(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	// The first line makes the native JSON decoder exit. Enough later output fills a pipe
	// even when the writer and decoder run at different speeds.
	h.stub("antigravity", "printf 'not-json\\n'; dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\\000' x; printf '\\ndid-the-work\\n'")
	out, code := h.run("fast", "Implement the thing")
	if code != 0 || !strings.Contains(out, "did-the-work") || !strings.Contains(out, "[coop-delegate fast: finished on antigravity:gemini-3.5-flash]") {
		t.Fatalf("malformed native stream must preserve the provider's later raw reply and exit status (exit %d, tail=%t, size=%d)",
			code, strings.Contains(out, "did-the-work"), len(out))
	}
}

// macOS can lose the EOF a capture's reader is owed: when the last write end closes just as the
// reader goes back to read() for more, the kernel's wakeup finds nobody asleep, and the reader then
// sleeps on a FIFO that has no writer left. The delegate waits for its captures without a bound, so
// a provider that answered and exited 0 could hang the delegate for good. That race cannot be scheduled
// from a test, so the drain here stands in for the reader it leaves behind: after the real EOF it
// finishes only once its FIFO is opened for writing again and closed. The wrapper must hand every
// capture that EOF.
func TestDelegateWrapperRedeliversALostCaptureEOF(t *testing.T) {
	const reply = "REPLY_PAST_A_LOST_EOF"
	h := newDelegateHarness(t)
	h.stub("antigravity", "echo "+reply+"; echo provider-diagnostics >&2")
	// A capture reads one dd block at a time and stops on an empty one. The drain finds its own
	// FIFO by inode: macOS reports an open FIFO on a different device than its path. Its stdin's
	// inode comes from stat on the descriptor itself, not through /dev/stdin, which macOS's /dev/fd
	// now and then answers with "Bad file descriptor" under concurrent lookups.
	dd := `#!/bin/sh
/bin/dd "$@" || exit
chunk=
for arg do case $arg in of=*) chunk=${arg#of=} ;; esac; done
[ -n "$chunk" ] && [ ! -s "$chunk" ] || exit 0
inode() { stat -L -c %i "$1" 2>/dev/null || stat -L -f %i "$1"; }
mine=$(stat -c %i - 2>/dev/null || stat -f %i)
for pipe in "$TMPDIR"/coop-delegate-*/provider-*-pipe-*; do
	[ -p "$pipe" ] && [ "$(inode "$pipe")" = "$mine" ] && exec /bin/cat <"$pipe" >/dev/null
done
exit 0
`
	writeExecutable(t, filepath.Join(h.dir, "dd"), dd)
	out, code, exceeded := h.runGroupDeadline(wrapperTestDeadlockTimeout, "fast", "task")
	if exceeded || code != 0 || !strings.Contains(out, reply) ||
		!strings.Contains(out, "[coop-delegate fast: finished on antigravity:gemini-3.5-flash]") {
		t.Fatalf("a reply whose capture lost its EOF was not delivered (exit %d, deadline hit: %t):\n%s", code, exceeded, out)
	}
}

// Handing a capture its EOF must not fake one while a real writer is still open. A process the
// provider left outside its group holds the diagnostics FIFO after the provider exits: the delegate
// keeps re-delivering EOF to that FIFO meanwhile, yet still waits for the process and keeps its output.
func TestDelegateWrapperWaitsForALateCaptureWriter(t *testing.T) {
	const late = "LATE_DIAGNOSTICS"
	h := newDelegateHarness(t)
	// The provider waits until the writer has its own session; otherwise it is reaped as a leftover.
	ready := filepath.Join(h.dir, "late-writer-ready")
	h.stub("antigravity", fmt.Sprintf(`setsid sh -c 'touch "$1"; sleep 1; echo %s >&2' sh %q >/dev/null &
while [ ! -e %q ]; do sleep 0.01; done
echo did-the-work`, late, ready, ready))
	out, code, exceeded := h.runGroupDeadline(wrapperTestDeadlockTimeout, "fast", "task")
	if exceeded || code != 0 || !strings.Contains(out, late) || !strings.Contains(out, "did-the-work") {
		t.Fatalf("output from a writer still open after the provider exited was cut off (exit %d, deadline hit: %t):\n%s", code, exceeded, out)
	}
}

func TestDelegateWrapperRecordsProviderUsageOnce(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	for index, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_DELEGATE_FAST_TARGETS=") {
			h.env[index] = "COOP_DELEGATE_FAST_TARGETS=codex:gpt-5.6-terra"
		}
	}
	runID := "delegate-usage"
	runs := filepath.Join(h.repo, ".agent", "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		t.Fatal(err)
	}
	peerFile := filepath.Join(runs, runID+".peers.jsonl")
	// A nested consult already reported its own model call. The delegate's structured stream
	// carries a JSON-looking tool result too; neither may be parsed as a second delegate usage row.
	nested := `{"run":"delegate-usage","role":"critic","provider":"claude","model":"opus","in":3,"out":2}` + "\n"
	if err := os.WriteFile(peerFile, []byte(nested), 0o600); err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "COOP_RUN_ID="+runID)
	h.stub("codex", `echo "provider warning" >&2; printf '%s\n' \
'{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":999,\"output_tokens\":999}}"}}' \
'{"type":"item.completed","item":{"type":"agent_message","text":"did-the-work"}}' \
'{"type":"turn.completed","usage":{"input_tokens":11,"cached_input_tokens":4,"output_tokens":5,"reasoning_output_tokens":2}}'`)

	out, code := h.run("fast", "Implement the thing")
	if code != 0 || !strings.Contains(out, "provider warning") || !strings.Contains(out, "did-the-work") || strings.Contains(out, `"type":"turn.completed"`) {
		t.Fatalf("structured delegate output = exit %d:\n%s", code, out)
	}
	if strings.Count(out, "[coop-delegate fast: finished on codex:gpt-5.6-terra]") != 1 {
		t.Fatalf("delegate completion report changed or repeated:\n%s", out)
	}
	data, err := os.ReadFile(peerFile)
	if err != nil {
		t.Fatal(err)
	}
	usageRows := make([]string, 0, 2)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" && !strings.Contains(line, `"kind":"role_health"`) {
			usageRows = append(usageRows, line)
		}
	}
	if len(usageRows) != 2 || usageRows[0] != strings.TrimSpace(nested) {
		t.Fatalf("nested consult plus delegate usage rows = %q, want two distinct calls", usageRows)
	}
	for _, want := range []string{`"role":"fast"`, `"mode":"delegate"`, `"target":"codex:gpt-5.6-terra"`, `"in":11`, `"out":7`} {
		if !strings.Contains(usageRows[1], want) {
			t.Errorf("delegate usage row missing %q: %s", want, usageRows[1])
		}
	}
}

func TestDelegateWrapperDoesNotRecordRejectedAttemptUsage(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	for index, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_DELEGATE_FAST_TARGETS=") {
			h.env[index] = "COOP_DELEGATE_FAST_TARGETS=codex:gpt-5.6-terra"
		}
	}
	runID := "delegate-failed-usage"
	runs := filepath.Join(h.repo, ".agent", "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		t.Fatal(err)
	}
	peerFile := filepath.Join(runs, runID+".peers.jsonl")
	if err := os.WriteFile(peerFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "COOP_RUN_ID="+runID)
	h.stub("codex", `printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":11,"output_tokens":5}}' '{"type":"turn.failed","error":{"message":"provider failed"}}'; exit 7`)

	out, code := h.run("fast", "Implement the thing")
	if code != 7 || !strings.Contains(out, "provider failed") {
		t.Fatalf("failed delegate = exit %d:\n%s", code, out)
	}
	data, err := os.ReadFile(peerFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" && !strings.Contains(line, `"kind":"role_health"`) {
			t.Fatalf("rejected delegate attempt recorded usage: %s", line)
		}
	}
}

func TestDelegateRoleDoesNotInheritAdHocPeerModel(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.env = append(h.env,
		"COOP_DELEGATE_FAST_TARGETS=codex",
		"COOP_PEER_MODEL_CODEX=raw-peer-model",
	)
	h.stub("codex", "echo did-the-work")
	if out, code := h.run("fast", "Implement the thing"); code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	argv, err := os.ReadFile(h.argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), "raw-peer-model") {
		t.Fatalf("blank delegate role inherited an ad-hoc peer model:\n%s", argv)
	}
}

func TestDelegateWrapperRejectsRecursiveInvocationBeforeLock(t *testing.T) {
	h := newDelegateHarness(t)
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	if err := os.Mkdir(h.lock, 0o755); err != nil {
		t.Fatal(err)
	}

	h.env = append(h.env, DelegateDepthEnv+"=1")
	out, code, exceeded := h.runGroupDeadline(wrapperTestDeadlockTimeout, "fast", "nested work")
	if exceeded {
		t.Fatal("recursive invocation waited on the delegate lock instead of failing first")
	}
	if code != 2 || !strings.Contains(out, "recursive delegation is not allowed") {
		t.Fatalf("recursive invocation = exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(launched); err == nil || !os.IsNotExist(err) {
		t.Fatal("recursive invocation launched the provider")
	}
}

func TestDelegateDepthDoesNotBlockReadOnlyConsult(t *testing.T) {
	script := filepath.Join(t.TempDir(), "coop-consult")
	if err := os.WriteFile(script, []byte(consult.ConsultWrapper()), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script)
	cmd.Env = append(os.Environ(), DelegateDepthEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "usage: coop-consult") || strings.Contains(string(out), "recursive") {
		t.Fatalf("read-only consult was affected by delegate depth (%v):\n%s", err, out)
	}
}

func TestDelegateWrapperRejects(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.stub("antigravity", "")
	// A role with no COOP_DELEGATE_<ROLE>_TARGETS export isn't a delegate role.
	if out, code := h.run("ghost", "x"); code != 2 || !strings.Contains(out, "unknown delegate role") {
		t.Errorf("unknown role: (code=%d)\n%s", code, out)
	}
	// Role names are validated before env expansion (they become env-var infixes).
	if out, code := h.run("Bad Role", "x"); code != 2 || !strings.Contains(out, "invalid role name") {
		t.Errorf("invalid role name: (code=%d)\n%s", code, out)
	}
	// No prompt anywhere is an error, not a silent empty delegate run.
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), "fast")
	cmd.Dir, cmd.Env, cmd.Stdin = h.repo, h.env, strings.NewReader("")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "empty prompt") {
		t.Errorf("empty prompt should error:\n%s", out)
	}
}

func TestDelegateWrapperRejectsOversizedInputBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), "fast")
	cmd.Dir, cmd.Env = h.repo, h.env
	cmd.Stdin = strings.NewReader(strings.Repeat("p", delegatePromptLimitBytes+1))
	out, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 2 || !strings.Contains(string(out), fmt.Sprintf("prompt exceeds %d bytes", delegatePromptLimitBytes)) {
		t.Fatalf("oversized input = (%v):\n%s", err, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("oversized input dispatched provider: %v", err)
	}
}

func TestDelegateWrapperAcceptsPromptAtExecutableBoundary(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	for index, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_DELEGATE_FAST_CONTRACT=") {
			h.env[index] = "COOP_DELEGATE_FAST_CONTRACT="
		}
	}
	h.stub("antigravity", "echo reached")
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), "fast")
	cmd.Dir, cmd.Env = h.repo, h.env
	cmd.Stdin = strings.NewReader(strings.Repeat("p", delegatePromptLimitBytes))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "reached") {
		t.Fatalf("exact-boundary prompt failed: %v\n%s", err, out)
	}
}

func TestDelegateWrapperRejectsOversizedConstructedPromptBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	for _, entry := range h.env {
		if strings.HasPrefix(entry, "COOP_DELEGATE_FAST_CONTRACT=") {
			contract := strings.TrimPrefix(entry, "COOP_DELEGATE_FAST_CONTRACT=")
			if err := os.WriteFile(contract, []byte(strings.Repeat("c", delegatePromptLimitBytes-32)), 0o600); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	out, code := h.run("fast", strings.Repeat("q", 64))
	if code != 2 || !strings.Contains(out, "constructed prompt exceeds") {
		t.Fatalf("oversized constructed prompt = exit %d, want refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("oversized constructed prompt dispatched provider: %v", err)
	}
}

func TestDelegateWrapperRejectsInvalidTimeoutBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"0", "not-a-number", "86401"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			h := newDelegateHarness(t)
			launched := filepath.Join(h.dir, "launched")
			h.stub("antigravity", "touch "+launched)
			h.env = append(h.env, "COOP_DELEGATE_TIMEOUT="+value)
			out, code := h.run("fast", "task")
			if code != 2 || !strings.Contains(out, "COOP_DELEGATE_TIMEOUT") {
				t.Fatalf("timeout %q = exit %d, want refusal:\n%s", value, code, out)
			}
			if _, err := os.Stat(launched); !os.IsNotExist(err) {
				t.Fatalf("timeout %q dispatched provider: %v", value, err)
			}
		})
	}
}

func TestDelegateWrapperStopsOutputOverflowWithoutFallback(t *testing.T) {
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex antigravity")
	h.stub("codex", "echo codex >>"+calls+"; dd if=/dev/zero bs=1048577 count=1 2>/dev/null | tr '\\000' X; echo 'usage limit reached' >&2; exit 9")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code := h.run("fast", "task")
	if code != 1 || !strings.Contains(out, "output exceeded 1048576 bytes") || len(out) > (1<<20)+(64<<10) {
		t.Fatalf("overflow = exit %d bytes %d, want bounded terminal failure:\n%s", code, len(out), out[max(0, len(out)-4096):])
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after overflow", got)
	}
}

// Codex puts the output of every command it runs into its JSON events. A delegate that printed a lot
// and finished has finished: only what the lead reads counts toward the output limit.
func TestDelegateWrapperAcceptsALongEventStream(t *testing.T) {
	h := newDelegateHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex")
	h.stub("codex", `i=0
while [ "$i" -lt 3 ]; do
	printf '{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"'
	dd if=/dev/zero bs=524288 count=1 2>/dev/null | tr '\000' X
	printf '"}}\n'
	i=$((i + 1))
done
echo '{"type":"item.completed","item":{"type":"agent_message","text":"tests pass now"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'`)
	out, code := h.run("fast", "task")
	if code != 0 || !strings.Contains(out, "tests pass now") || !strings.Contains(out, "finished on codex") || len(out) > 4096 {
		t.Fatalf("long task = exit %d, %d bytes of output, want its reply:\n%s", code, len(out), out[max(0, len(out)-4096):])
	}
}

// The same stream without a reply has nothing for the lead, who must not get the events instead.
func TestDelegateWrapperKeepsALongEventStreamWithoutAReply(t *testing.T) {
	h := newDelegateHarness(t)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=codex")
	h.stub("codex", `printf '{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"'
dd if=/dev/zero bs=1048577 count=1 2>/dev/null | tr '\000' X
printf '"}}\n'`)
	out, code := h.run("fast", "task")
	if code != 1 || !strings.Contains(out, "output exceeded 1048576 bytes") || len(out) > 4096 {
		t.Fatalf("long task without a reply = exit %d, %d bytes of output, want the failure alone:\n%s", code, len(out), out[max(0, len(out)-4096):])
	}
}

func TestDelegateWrapperTimesOutWithoutFallback(t *testing.T) {
	h := newDelegateHarness(t)
	calls := filepath.Join(h.dir, "calls")
	h.env = append(h.env,
		"COOP_DELEGATE_FAST_TARGETS=codex antigravity",
		fmt.Sprintf("COOP_DELEGATE_TIMEOUT=%d", int(wrapperTestProviderTimeout/time.Second)),
	)
	h.stub("codex", "echo codex >>"+calls+"; echo 'usage limit reached' >&2; exec sleep 60")
	h.stub("antigravity", "echo antigravity >>"+calls)
	out, code, exceeded := h.runGroupDeadline(wrapperTestDeadlockTimeout, "fast", "task")
	if exceeded || code != 124 || !strings.Contains(out, "bounded execution failed") {
		t.Fatalf("timeout = exit %d, want bounded terminal failure:\n%s", code, out)
	}
	got, _ := os.ReadFile(calls)
	if string(got) != "codex\n" {
		t.Fatalf("calls = %q, want no fallback after timeout", got)
	}
}

// commit: never — a delegate that commits is caught by the HEAD comparison and fails
// loud (exit 3), leaving the commit in place as evidence for the lead.
func TestDelegateWrapperDetectsCommit(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	h.stub("antigravity", "git commit --allow-empty -qm sneaky")
	out, code := h.run("fast", "task")
	if code != 3 {
		t.Fatalf("exit = %d, want 3 (commit despite commit: never):\n%s", code, out)
	}
	if !strings.Contains(out, "COMMITTED") || !strings.Contains(out, "commit: never") {
		t.Errorf("missing the loud commit warning:\n%s", out)
	}
}

// concurrent: never — with the lock held, the wrapper WAITS (not fails) until it frees.
func TestDelegateWrapperWaitsForLock(t *testing.T) {
	h := newDelegateHarness(t)
	h.stub("antigravity", "")
	lock, err := os.OpenFile(h.lock, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(h.dir, "blocked")
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), "fast", "task")
	cmd.Dir, cmd.Env = h.repo, append(h.env, "COOP_DELEGATE_BLOCKED_MARKER="+marker)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var runErr error
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("delegate cleanup did not finish")
		}
	})
	go func() { runErr = cmd.Wait(); close(done) }()
	wait.For(t, "delegate's actual conflicting flock", func() bool {
		select {
		case <-done:
			t.Fatalf("delegate returned before lock release: %v\n%s", runErr, output.String())
		default:
		}
		body, err := os.ReadFile(marker)
		return err == nil && string(body) == "blocked\n"
	})
	if _, err := os.Lstat(h.argsLog); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched while lock held: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if runErr != nil {
			t.Fatalf("delegate after lock release: %v\n%s", runErr, output.String())
		}
	case <-time.After(wait.Deadline):
		t.Fatal("delegate stayed blocked after release")
	}
}

func TestDelegateWrapperRejectsUnsafePrecreatedLock(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	if err := os.Mkdir(h.lock, 0o700); err != nil {
		t.Fatal(err)
	}
	out, code, exceeded := h.runGroupDeadline(wrapperTestDeadlockTimeout, "fast", "task")
	if exceeded {
		t.Fatal("unsafe precreated lock hung instead of failing closed")
	}
	if code != 2 || !strings.Contains(out, "unsafe delegate lock") {
		t.Fatalf("unsafe precreated lock = (exit %d), want explicit refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched through unsafe lock: %v", err)
	}
}

func TestDelegateWrapperRejectsHardlinkedLockBeforeDispatch(t *testing.T) {
	t.Parallel()
	h := newDelegateHarness(t)
	outside := filepath.Join(h.dir, "outside-lock")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, h.lock); err != nil {
		t.Fatal(err)
	}
	launched := filepath.Join(h.dir, "launched")
	h.stub("antigravity", "touch "+launched)
	out, code := h.run("fast", "task")
	if code != 2 || !strings.Contains(out, "delegate lock must have one hardlink") {
		t.Fatalf("hardlinked lock = (exit %d), want explicit refusal:\n%s", code, out)
	}
	if _, err := os.Stat(launched); !os.IsNotExist(err) {
		t.Fatalf("provider dispatched through hardlinked lock: %v", err)
	}
}

func TestDelegateWrapperKernelLockReleasesAfterUncleanGroupExit(t *testing.T) {
	h := newDelegateHarness(t)
	ready := filepath.Join(h.dir, "ready")
	h.stub("antigravity", "touch "+ready+"; while :; do sleep 1; done")
	cmd := exec.Command(filepath.Join(h.dir, "coop-delegate"), "fast", "task")
	cmd.Dir, cmd.Env = h.repo, h.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	providerGroup := 0
	wrapperWaited := false
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if providerGroup > 0 {
			_ = syscall.Kill(-providerGroup, syscall.SIGKILL)
		}
		if !wrapperWaited {
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	}()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		matches, err := filepath.Glob(filepath.Join(h.dir, "coop-delegate-FAST-*", "active-pid"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 1 {
			data, readErr := os.ReadFile(matches[0])
			if readErr == nil {
				providerGroup, readErr = strconv.Atoi(strings.TrimSpace(string(data)))
			}
			if readErr != nil {
				providerGroup = 0
			}
		}
		_, readyErr := os.Stat(ready)
		if readyErr != nil && !os.IsNotExist(readyErr) {
			t.Fatal(readyErr)
		}
		if readyErr == nil && providerGroup > 0 {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			t.Fatal("first delegate did not reach the provider")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-done
	wrapperWaited = true

	lock, err := os.OpenFile(h.lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		if err == nil {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		}
		t.Fatalf("detached provider did not retain the delegate lock: %v", err)
	}
	if err := syscall.Kill(-providerGroup, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	releaseDeadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			t.Fatal(err)
		}
		if time.Now().After(releaseDeadline) {
			_ = syscall.Kill(-providerGroup, syscall.SIGKILL)
			t.Fatal("delegate lock did not release after its provider group exited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	h.stub("antigravity", "echo recovered")
	if out, code := h.run("fast", "task"); code != 0 || !strings.Contains(out, "recovered") {
		t.Fatalf("next delegate after unclean exit = (exit %d):\n%s", code, out)
	}
}

// fakeDelegate is a minimal future agent for the drift test — enough for the delegate generator.
type fakeDelegate struct{}

func (fakeDelegate) Name() string { return "grokfake" }
func (fakeDelegate) DelegateExec() string {
	return `grokfake --write ${model:+--model "$model"} "$prompt"`
}
func (fakeDelegate) UsagePrelude() string { return "" }

// TestDelegateWrapperDispatchesNewAgent: a future agent's bounded write-capable arm is generated from the
// registry with no hand-edit, and the rendered script still shellchecks clean.
func TestDelegateWrapperDispatchesNewAgent(t *testing.T) {
	t.Parallel()
	w := renderDelegate(append(registeredDelegates(), fakeDelegate{}))
	h := newDelegateHarness(t)
	writeExecutable(t, filepath.Join(h.dir, "coop-delegate"), w)
	h.env = append(h.env, "COOP_DELEGATE_FAST_TARGETS=grokfake:future-model", "COOP_PEERS=grokfake")
	h.stub("grokfake", "")
	out, code := h.run("fast", "future provider task")
	if code != 0 {
		t.Fatalf("future provider dispatch exit=%d\n%s", code, out)
	}
	args, err := os.ReadFile(h.argsLog)
	if err != nil || !strings.HasPrefix(string(args), "--write\n--model\nfuture-model\n") || !strings.Contains(string(args), "ROLE CONTRACT TEXT") || !strings.Contains(string(args), "future provider task") {
		t.Fatalf("future provider arguments=%q %v", args, err)
	}
	sc := shellcheckPath(t)
	f := filepath.Join(t.TempDir(), "coop-delegate")
	if err := os.WriteFile(f, []byte(w), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := shellcheckArgs(sc, f).CombinedOutput(); err != nil {
		t.Errorf("shellcheck flagged the delegate wrapper with a future agent:\n%s", out)
	}
}
