// Command testshard runs go test on packages as `go test PKG...` does, except that a package named
// in -parts runs as several go test processes, each running its share of the package's tests.
//
// go test -p overlaps packages, not the tests of one, and a package whose tests set environment
// variables with t.Setenv cannot run them in parallel. Some of coop's packages mostly wait on child
// processes and timers, so the slowest of them alone set check-local's time: in a loop box's image,
// with temp files in memory, internal/sessionsvc took 173 s and internal/acpproxy 162 s while the
// rest of the tasks scope finished in about a minute. Each test process isolates its own state
// (internal/testutil/teststate), and the two packages in three parts each took under half as long.
//
// A split package's tests come from go test -list when it runs, and its last part runs every test
// the other parts were not given, so a test the listing misses, or one added since, still runs
// exactly once. Parts are queued ahead of whole packages, since they are the long ones.
//
//	go run ./tools/testshard [-p N] [-parts 'PKG=N ...'] [-flags 'GO TEST FLAGS'] PKG...
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

func main() {
	p := flag.Int("p", 4, "how many go test processes run at once")
	parts := flag.String("parts", "", "space-separated PKG=N: run PKG's tests as N processes")
	flags := flag.String("flags", "", "flags for every go test run, such as -count=1 -timeout 20m")
	flag.Parse()
	os.Exit(run(*p, *parts, strings.Fields(*flags), flag.Args(), os.Getppid(), os.Stdout))
}

// job is one go test run: a whole package, its test listing, or part `part` of `of` of its tests.
// The last part skips the names every other part runs; the others run their names.
type job struct {
	pkg      string
	list     bool
	part, of int // of is 0 for a whole package
	names    []string
}

func (j job) String() string {
	switch {
	case j.list:
		return j.pkg + " (listing its tests)"
	case j.of == 0:
		return j.pkg
	}
	return fmt.Sprintf("%s part %d/%d", j.pkg, j.part, j.of)
}

// run tests pkgs with go test and returns the exit status: 0 when every run passed, 1 when one
// failed or could not start or the run stopped, 2 for bad arguments. parent is the process that
// started testshard.
func run(p int, parts string, flags, pkgs []string, parent int, out io.Writer) int {
	split, err := parseParts(parts)
	if err == nil {
		err = checkFlags(flags)
	}
	if err == nil {
		err = checkPackages(pkgs)
	}
	if err == nil && p < 1 {
		err = errors.New("-p must be 1 or more")
	}
	if err != nil {
		fmt.Fprintf(out, "testshard: %v\n", err)
		return 2
	}

	var listings, whole []job
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		key := filepath.Clean(pkg)
		if seen[key] {
			continue // go test runs a package named twice once
		}
		seen[key] = true
		if n := split[key]; n > 0 {
			listings = append(listings, job{pkg: pkg, list: true, of: n})
		} else {
			whole = append(whole, job{pkg: pkg})
		}
	}

	r := &runner{flags: flags, out: out, parent: parent, running: map[*exec.Cmd]bool{}}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		for s := range signals {
			r.stop(s)
		}
	}()
	schedule(p, append(listings, whole...), r.do)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		fmt.Fprintln(out, "testshard: stopped")
		return 1
	}
	if len(r.failed) > 0 {
		fmt.Fprintf(out, "testshard: FAIL %s\n", strings.Join(r.failed, ", "))
		return 1
	}
	return 0
}

// parseParts reads "PKG=N ..." into how many parts each package runs as, keyed by its clean path.
// A package that no longer exists is an error, so a moved package cannot quietly fall back to one
// process.
func parseParts(spec string) (map[string]int, error) {
	parts := map[string]int{}
	for _, field := range strings.Fields(spec) {
		pkg, count, ok := strings.Cut(field, "=")
		n, err := strconv.Atoi(count)
		if !ok || err != nil || n < 2 {
			return nil, fmt.Errorf("-parts %q: want PKG=N with N of 2 or more", field)
		}
		if info, err := os.Stat(pkg); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("-parts %q: no package folder %s", field, pkg)
		}
		if _, twice := parts[filepath.Clean(pkg)]; twice {
			return nil, fmt.Errorf("-parts %q: %s is named twice", field, pkg)
		}
		parts[filepath.Clean(pkg)] = n
	}
	return parts, nil
}

// checkFlags refuses the flags that choose tests, which testshard does itself, and those that
// change go test's output from the lines it reads.
func checkFlags(flags []string) error {
	for _, f := range flags {
		if !strings.HasPrefix(f, "-") {
			continue // a flag's value, such as -tags json
		}
		name, _, _ := strings.Cut(strings.TrimLeft(f, "-"), "=")
		switch strings.TrimPrefix(name, "test.") {
		case "run", "skip", "list", "bench", "json", "args":
			return fmt.Errorf("-flags %q: testshard cannot pass it on", f)
		}
	}
	return nil
}

// checkPackages wants package folders: a pattern such as ./... would run in one process with no
// part of it split.
func checkPackages(pkgs []string) error {
	if len(pkgs) == 0 {
		return errors.New("usage: testshard [-p N] [-parts 'PKG=N ...'] [-flags 'GO TEST FLAGS'] PKG [PKG ...]")
	}
	for _, pkg := range pkgs {
		if strings.Contains(pkg, "...") {
			return fmt.Errorf("%s: name each package; testshard does not expand patterns", pkg)
		}
	}
	return nil
}

// schedule runs jobs on p workers. do returns the jobs a finished job leads to (a listing's
// parts); they run before the jobs still waiting.
func schedule(p int, jobs []job, do func(job) []job) {
	var mu sync.Mutex
	more := sync.NewCond(&mu)
	open := len(jobs)
	var wg sync.WaitGroup
	for range p {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			defer mu.Unlock()
			for {
				for len(jobs) == 0 && open > 0 {
					more.Wait()
				}
				if len(jobs) == 0 {
					return
				}
				j := jobs[0]
				jobs = jobs[1:]
				mu.Unlock()
				next := do(j)
				mu.Lock()
				jobs = append(next, jobs...)
				open += len(next) - 1
				more.Broadcast()
			}
		}()
	}
	wg.Wait()
}

type runner struct {
	flags  []string
	out    io.Writer
	parent int // the process that started testshard

	mu      sync.Mutex
	running map[*exec.Cmd]bool
	stopped bool
	failed  []string
}

// testName is a line of go test -list output that names a test, example, fuzz test or benchmark.
var testName = regexp.MustCompile(`^(Test|Example|Fuzz|Benchmark)\S*$`)

func (r *runner) do(j job) []job {
	args := append([]string{"test"}, r.flags...)
	switch {
	case j.list:
		args = append(args, "-list", ".")
	case j.of > 0 && j.part < j.of:
		args = append(args, "-run", anyOf(j.names))
	case j.of > 0:
		args = append(args, "-skip", anyOf(j.names))
	}
	output, skipped, ok := r.goTest(append(args, j.pkg))
	if skipped {
		return nil
	}
	if !ok || !j.list {
		r.report(j, output, ok)
		return nil
	}

	var names []string
	for _, line := range strings.Split(string(output), "\n") {
		// A name in both the package and its _test package is listed twice; -run runs both.
		if testName.MatchString(line) && !slices.Contains(names, line) {
			names = append(names, line)
		}
	}
	n := min(j.of, len(names))
	if n < 2 {
		return []job{{pkg: j.pkg}} // nothing to split: go test says why
	}
	// Dealt round-robin in source order, so a file's run of slow tests spreads over the parts. The
	// last part gets the names of all the others, to skip.
	parts := make([]job, n)
	for i := range parts {
		parts[i] = job{pkg: j.pkg, part: i + 1, of: n}
	}
	for i, name := range names {
		if p := i % n; p < n-1 {
			parts[p].names = append(parts[p].names, name)
			parts[n-1].names = append(parts[n-1].names, name)
		}
	}
	return parts
}

// anyOf is the pattern for exactly these top-level names; their subtests follow them.
func anyOf(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// goTest runs go with args and returns its combined output, whether it was skipped because the run
// stopped, and whether it exited 0. Nothing new starts once a signal stopped the run, or once the
// process that started testshard is gone: `go run` exits on SIGTERM without passing it on. Tests
// already running finish, as they did under go test alone.
func (r *runner) goTest(args []string) (output []byte, skipped, ok bool) {
	var buf bytes.Buffer
	cmd := exec.Command("go", args...)
	cmd.Stdout, cmd.Stderr = &buf, &buf
	r.mu.Lock()
	if os.Getppid() != r.parent {
		r.stopped = true
	}
	if r.stopped {
		r.mu.Unlock()
		return nil, true, false
	}
	err := cmd.Start()
	if err == nil {
		r.running[cmd] = true
	}
	r.mu.Unlock()
	if err == nil {
		err = cmd.Wait()
		r.mu.Lock()
		delete(r.running, cmd)
		r.mu.Unlock()
	}
	if err != nil && !bytes.Contains(buf.Bytes(), []byte("FAIL")) {
		fmt.Fprintf(&buf, "go test %s: %v\n", args[len(args)-1], err) // go test said nothing, so say why
	}
	return buf.Bytes(), false, err == nil
}

// stop passes a signal on to every running go test, which stops it starting more, and starts no
// more itself.
func (r *runner) stop(s os.Signal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	for cmd := range r.running {
		_ = cmd.Process.Signal(s)
	}
}

// report prints a finished run's output whole, as go test prints a package, and names the part
// on its ok and FAIL lines.
func (r *runner) report(j job, output []byte, passed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	text := strings.TrimRight(string(output), "\n")
	if j.of > 0 && !j.list {
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "ok  \t") || strings.HasPrefix(line, "FAIL\t") {
				lines[i] = fmt.Sprintf("%s (part %d/%d)", line, j.part, j.of)
			}
		}
		text = strings.Join(lines, "\n")
	}
	if text != "" {
		fmt.Fprintln(r.out, text)
	}
	if !passed {
		r.failed = append(r.failed, j.String())
	}
}
