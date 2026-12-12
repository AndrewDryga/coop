// Command livequal runs live test suites as a qualification. A live test skips when its host lacks
// something it needs, so a plain run of the suites can pass while it proved nothing. livequal runs a
// command that prints `go test -json` events, such as make running the suites' targets with -json,
// and fails the qualification when a test fails or does not finish, when a test skips that the
// allow-list does not name, when a package run fails or runs no test, or when the command fails.
//
// It writes two files into the -out folder, replacing earlier ones, for a task artifact to keep as
// they are: qualification.log, the command's whole output with the tests' output as go test -v
// prints it, and summary.md, which names every test with its result.
//
//	go run ./tools/livequal -allow FILE -out DIR [-version VERSION] -- COMMAND [ARG...]
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	logName     = "qualification.log"
	summaryName = "summary.md"
	// leftoverOutput bounds how long the log waits, once the command has exited, for output from a
	// process it started that still holds its stdout.
	leftoverOutput = time.Minute
)

func main() {
	allow := flag.String("allow", "", "the allow-list `FILE`: tests that may skip, one name per line")
	out := flag.String("out", "", "the `DIR` the log and summary are written to")
	version := flag.String("version", "", "the version of the code under test, for the summary")
	flag.Parse()
	if *allow == "" || *out == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: livequal -allow FILE -out DIR [-version VERSION] -- COMMAND [ARG...]")
		os.Exit(2)
	}
	ok, err := qualify(*allow, *out, *version, flag.Args(), os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "livequal:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

// qualify runs argv, writes its log and summary into out, and reports whether it qualified.
func qualify(allowPath, out, version string, argv []string, stdout io.Writer) (bool, error) {
	allowed, err := readAllowList(allowPath)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return false, err
	}
	logFile, err := os.Create(filepath.Join(out, logName))
	if err != nil {
		return false, err
	}
	defer logFile.Close()

	started := time.Now()
	rec := newRecorder(io.MultiWriter(logFile, stdout))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = rec, rec // one writer, so one pipe: the output keeps the order it was written in
	cmd.WaitDelay = leftoverOutput
	if err := cmd.Start(); err != nil {
		return false, err
	}
	// Ctrl-C reaches the command as well; this process stays to write the summary of what ran.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for s := range signals {
			_ = cmd.Process.Signal(s)
		}
	}()
	waitErr := cmd.Wait()
	signal.Stop(signals)
	close(signals)
	rec.flush()
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		fmt.Fprintf(rec.log, "livequal: %v\n", waitErr) // such as output still held open after WaitDelay
	}
	if err := logFile.Close(); err != nil {
		return false, err
	}

	exit := ""
	switch state := cmd.ProcessState; {
	case state == nil: // the wait for it failed
		exit = "no exit status"
	case !state.Success():
		exit = state.String()
	}
	v := judge(rec.results, allowed, exit)
	var summary bytes.Buffer
	writeSummary(&summary, header{
		version:  version,
		platform: goruntime.GOOS + "/" + goruntime.GOARCH,
		allow:    allowPath,
		command:  strings.Join(argv, " "),
		started:  started,
		took:     time.Since(started).Round(time.Second),
	}, v)
	if err := os.WriteFile(filepath.Join(out, summaryName), summary.Bytes(), 0o644); err != nil {
		return false, err
	}
	result := "PASS"
	if !v.ok() {
		result = "FAIL: " + strings.Join(v.reasons(), "; ")
	}
	fmt.Fprintf(stdout, "\nQualification %s\nLog: %s\nSummary: %s\n", result,
		filepath.Join(out, logName), filepath.Join(out, summaryName))
	return v.ok(), nil
}

// readAllowList reads the tests that may skip: one name per line, as go test names it (a subtest
// as Parent/sub), with # comments and blank lines ignored.
func readAllowList(path string) (map[string]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.ContainsAny(line, " \t") {
			return nil, fmt.Errorf("%s:%d: one test name per line: %q", path, i+1, line)
		}
		allowed[line] = true
	}
	return allowed, nil
}

// event is one line of `go test -json` output (go doc cmd/test2json).
type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

// test is one run of one test, in the order tests started.
type test struct {
	pkg, name string
	result    string // pass, fail or skip; empty when it never finished
	elapsed   float64
	said      string // the last line it logged, such as the reason it skipped
}

// packageRun is one test binary's run of a package, from its start event to its result.
type packageRun struct {
	pkg    string
	result string // pass, fail or skip (no test files); empty when it never finished
	tests  int
}

type results struct {
	tests []*test
	runs  []*packageRun
}

// recorder takes the command's output. Each go test event's text goes to log as go test -v prints
// it, and any other line, such as make's, goes there as it is.
type recorder struct {
	log     io.Writer
	partial []byte
	results results
	current map[string]*test       // package and test name to the test's latest run
	running map[string]*packageRun // package to its run in progress
}

func newRecorder(log io.Writer) *recorder {
	return &recorder{log: log, current: map[string]*test{}, running: map[string]*packageRun{}}
}

func (r *recorder) Write(p []byte) (int, error) {
	r.partial = append(r.partial, p...)
	for {
		i := bytes.IndexByte(r.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		r.line(r.partial[:i+1])
		r.partial = r.partial[i+1:]
	}
}

// flush takes a last line the command did not end.
func (r *recorder) flush() {
	if len(r.partial) > 0 {
		r.line(append(r.partial, '\n'))
		r.partial = nil
	}
}

func (r *recorder) line(raw []byte) {
	var e event
	if !bytes.HasPrefix(raw, []byte("{")) || json.Unmarshal(raw, &e) != nil || e.Action == "" {
		_, _ = r.log.Write(raw)
		return
	}
	_, _ = io.WriteString(r.log, e.Output)
	if e.Test == "" {
		switch e.Action {
		case "start":
			r.running[e.Package] = &packageRun{pkg: e.Package}
			r.results.runs = append(r.results.runs, r.running[e.Package])
		case "pass", "fail", "skip":
			r.packageRun(e.Package).result = e.Action
			delete(r.running, e.Package)
		}
		return
	}
	key := e.Package + " " + e.Test
	t := r.current[key]
	if e.Action == "run" || t == nil && (e.Action == "pass" || e.Action == "fail" || e.Action == "skip") {
		t = &test{pkg: e.Package, name: e.Test}
		r.current[key] = t
		r.results.tests = append(r.results.tests, t)
		r.packageRun(e.Package).tests++
	}
	switch e.Action {
	case "output":
		if text := strings.TrimSpace(e.Output); t != nil && text != "" && !isFrame(text) {
			t.said = text
		}
	case "pass", "fail", "skip":
		t.result, t.elapsed = e.Action, e.Elapsed
	}
}

// packageRun is the package's run in progress, begun here when go test sent no start event.
func (r *recorder) packageRun(pkg string) *packageRun {
	if run := r.running[pkg]; run != nil {
		return run
	}
	run := &packageRun{pkg: pkg}
	r.running[pkg] = run
	r.results.runs = append(r.results.runs, run)
	return run
}

// isFrame reports whether a test's output line is go test's own: === RUN, --- PASS and the like.
func isFrame(text string) bool {
	return strings.HasPrefix(text, "=== ") || strings.HasPrefix(text, "--- ")
}

// verdict sorts a run's tests by what they mean for the qualification.
type verdict struct {
	failed, unfinished, skipped []*test       // each fails the qualification
	brokenRuns, emptyRuns       []*packageRun // package runs that failed or never finished, and that ran no test
	exit                        string        // how the command ended when it did not exit 0
	runs                        []*packageRun
	passed, allowed             []*test
	unused                      []string // allow-list names that did not skip
}

// judge sorts res. exit is how the command ended, such as "exit status 2", or empty when it exited 0.
func judge(res results, allowed map[string]bool, exit string) verdict {
	v := verdict{runs: res.runs, exit: exit}
	skipped := map[string]bool{}
	for _, t := range res.tests {
		switch {
		case t.result == "pass":
			v.passed = append(v.passed, t)
		case t.result == "fail":
			v.failed = append(v.failed, t)
		case t.result == "skip" && allowed[t.name]:
			v.allowed = append(v.allowed, t)
			skipped[t.name] = true
		case t.result == "skip":
			v.skipped = append(v.skipped, t)
		default:
			v.unfinished = append(v.unfinished, t)
		}
	}
	for _, run := range res.runs {
		if run.result == "fail" || run.result == "" {
			v.brokenRuns = append(v.brokenRuns, run)
		}
		if run.tests == 0 {
			v.emptyRuns = append(v.emptyRuns, run)
		}
	}
	for name := range allowed {
		if !skipped[name] {
			v.unused = append(v.unused, name)
		}
	}
	slices.Sort(v.unused)
	return v
}

func (v verdict) ok() bool { return len(v.reasons()) == 0 }

// reasons names what fails the qualification, in the summary's order.
func (v verdict) reasons() []string {
	var out []string
	for _, n := range []struct {
		count     int
		one, many string
	}{
		{len(v.failed), "test failed", "tests failed"},
		{len(v.unfinished), "test did not finish", "tests did not finish"},
		{len(v.skipped), "test skipped outside the allow-list", "tests skipped outside the allow-list"},
		{len(v.brokenRuns), "package run failed or did not finish", "package runs failed or did not finish"},
		{len(v.emptyRuns), "package run ran no test", "package runs ran no test"},
	} {
		if n.count > 0 {
			out = append(out, count(n.count, n.one, n.many))
		}
	}
	if len(v.runs) == 0 {
		out = append(out, "no package ran")
	}
	if v.exit != "" {
		out = append(out, "the command ended with "+v.exit)
	}
	return out
}

// count is n with the noun's singular or plural: "1 test", "2 tests".
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

type header struct {
	version, platform, allow, command string
	started                           time.Time
	took                              time.Duration
}

func writeSummary(w io.Writer, h header, v verdict) {
	result := "PASS"
	if !v.ok() {
		result = "FAIL"
	}
	fmt.Fprintf(w, "# Live qualification: %s\n\n", result)
	if h.version != "" {
		fmt.Fprintf(w, "- Version: %s\n", h.version)
	}
	fmt.Fprintf(w, "- Platform: %s\n", h.platform)
	fmt.Fprintf(w, "- Allow-list: %s\n", h.allow)
	fmt.Fprintf(w, "- Command: `%s`\n", h.command)
	fmt.Fprintf(w, "- Started: %s, took %s\n", h.started.Format(time.RFC3339), h.took)
	fmt.Fprintf(w, "- Log: %s\n", logName)
	fmt.Fprintf(w, "- Tests: %d passed, %d failed, %d did not finish, %d skipped outside the allow-list, %d skipped in it\n",
		len(v.passed), len(v.failed), len(v.unfinished), len(v.skipped), len(v.allowed))
	if reasons := v.reasons(); len(reasons) > 0 {
		fmt.Fprintf(w, "\nFailed: %s.\n", strings.Join(reasons, "; "))
	}
	if len(v.runs) > 0 {
		fmt.Fprintf(w, "\n## Package runs\n\n")
		for _, run := range v.runs {
			result := map[string]string{"pass": "ok", "fail": "FAIL", "skip": "no test files", "": "did not finish"}[run.result]
			fmt.Fprintf(w, "- %s %s: %s\n", result, run.pkg, count(run.tests, "test", "tests"))
		}
	}
	section(w, "Failed", v.failed, true)
	section(w, "Did not finish", v.unfinished, false) // its last line is a stack frame; the log has the panic
	section(w, "Skipped outside the allow-list", v.skipped, true)
	section(w, "Passed", v.passed, false)
	section(w, "Skipped, in the allow-list", v.allowed, true)
	if len(v.unused) > 0 {
		fmt.Fprintf(w, "\n## In the allow-list, did not skip\n\n")
		for _, name := range v.unused {
			fmt.Fprintf(w, "- %s\n", name)
		}
	}
}

// section lists tests under a heading, each with its time and, when said is set, its last line.
func section(w io.Writer, heading string, tests []*test, said bool) {
	if len(tests) == 0 {
		return
	}
	fmt.Fprintf(w, "\n## %s\n\n", heading)
	for _, t := range tests {
		fmt.Fprintf(w, "- %s %s", t.pkg, t.name)
		if t.result != "" {
			fmt.Fprintf(w, " (%.2fs)", t.elapsed)
		}
		if said && t.said != "" {
			fmt.Fprintf(w, ": %s", t.said)
		}
		fmt.Fprintln(w)
	}
}
