package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The recordings in testdata are real `go test -json` output (go1.27.5) of a small suite: a test
// that passes, one that fails, one that skips as a child process's half, one that skips for want
// of Docker, a test whose subtest skips, and one that hangs past -timeout. timeout.json keeps only
// the stack frames that name the hung test, with the paths shortened.

// record feeds a recording through the recorder as the command's output and returns what it saw
// and the log it wrote.
func record(t *testing.T, name string) (results, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	rec := newRecorder(&log)
	// Short writes, as a pipe delivers them, so lines arrive split across writes.
	for len(data) > 0 {
		n := min(len(data), 97)
		if _, err := rec.Write(data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	rec.flush()
	return rec.results, log.String()
}

func allow(names ...string) map[string]bool {
	set := map[string]bool{}
	for _, name := range names {
		set[name] = true
	}
	return set
}

func names(tests []*test) []string {
	var out []string
	for _, t := range tests {
		out = append(out, t.name)
	}
	return out
}

func summary(v verdict) string {
	var b bytes.Buffer
	writeSummary(&b, header{version: "v1.2.3", platform: "linux/amd64", allow: "allow-linux.txt",
		command: "make -k suite", started: time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC), took: 3 * time.Second}, v)
	return b.String()
}

func TestAPassingRunWithAllowedSkipsQualifies(t *testing.T) {
	res, log := record(t, "passing.json")
	v := judge(res, allow("TestChildOnly", "TestTransports/protected"), "")
	if !v.ok() {
		t.Fatalf("a passing run whose skips are all allowed must qualify: %v", v.reasons())
	}
	if got := names(v.passed); !slices.Equal(got, []string{"TestPasses", "TestTransports", "TestTransports/granted"}) { // in the order they started
		t.Errorf("passed = %v", got)
	}
	if got := names(v.allowed); !slices.Equal(got, []string{"TestChildOnly", "TestTransports/protected"}) {
		t.Errorf("allowed skips = %v", got)
	}
	// The log reads as go test -v prints the run.
	for _, want := range []string{
		"=== RUN   TestPasses\n    suite_test.go:10: the guard refused the write\n--- PASS: TestPasses (0.00s)\n",
		"    suite_test.go:30: no protected address inside the bridge network on this runtime\n--- SKIP: TestTransports/protected (0.00s)\n",
		"ok  \texample.com/suite\t0.146s\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, `"Action"`) {
		t.Errorf("log holds raw events:\n%s", log)
	}
	text := summary(v)
	for _, want := range []string{
		"# Live qualification: PASS\n",
		"- Version: v1.2.3\n",
		"- Tests: 3 passed, 0 failed, 0 did not finish, 0 skipped outside the allow-list, 2 skipped in it\n",
		"## Package runs\n\n- ok example.com/suite: 5 tests\n",
		"## Passed\n\n- example.com/suite TestPasses (0.00s)\n- example.com/suite TestTransports (0.00s)\n- example.com/suite TestTransports/granted (0.00s)\n",
		"## Skipped, in the allow-list\n\n- example.com/suite TestChildOnly (0.00s): suite_test.go:19: run only by TestPasses\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Failed") {
		t.Errorf("a qualifying summary names no failure:\n%s", text)
	}
}

func TestAFailedTestFailsTheRun(t *testing.T) {
	res, _ := record(t, "mixed.json")
	v := judge(res, allow("TestChildOnly", "TestNeedsDocker", "TestTransports/protected"), "exit status 1")
	if v.ok() {
		t.Fatal("a failed test must fail the qualification")
	}
	if got := names(v.failed); !slices.Equal(got, []string{"TestFails"}) {
		t.Errorf("failed = %v", got)
	}
	if got := v.reasons(); !slices.Equal(got, []string{"1 test failed", "1 package run failed or did not finish", "the command ended with exit status 1"}) {
		t.Errorf("reasons = %v", got)
	}
	text := summary(v)
	for _, want := range []string{
		"# Live qualification: FAIL\n",
		"\nFailed: 1 test failed; 1 package run failed or did not finish; the command ended with exit status 1.\n",
		"- FAIL example.com/suite: 7 tests\n",
		"## Failed\n\n- example.com/suite TestFails (0.00s): suite_test.go:14: the box reached 169.254.169.254\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
}

func TestASkipOutsideTheAllowListFailsTheRun(t *testing.T) {
	res, _ := record(t, "passing.json")
	// The command exited 0, as go test does when tests skip: the skip alone fails the qualification.
	v := judge(res, allow("TestChildOnly"), "")
	if v.ok() {
		t.Fatal("a skip the allow-list does not name must fail the qualification")
	}
	if got := names(v.skipped); !slices.Equal(got, []string{"TestTransports/protected"}) {
		t.Errorf("skipped outside the allow-list = %v", got)
	}
	if got := v.reasons(); !slices.Equal(got, []string{"1 test skipped outside the allow-list"}) {
		t.Errorf("reasons = %v", got)
	}
	want := "## Skipped outside the allow-list\n\n- example.com/suite TestTransports/protected (0.00s): suite_test.go:30: no protected address inside the bridge network on this runtime\n"
	if text := summary(v); !strings.Contains(text, want) {
		t.Errorf("summary lacks %q:\n%s", want, text)
	}
	// A parent's name does not allow its subtest, nor a subtest's its parent.
	if judge(res, allow("TestChildOnly", "TestTransports"), "").ok() {
		t.Error("allowing TestTransports must not allow TestTransports/protected")
	}
}

func TestEveryDisallowedSkipIsNamed(t *testing.T) {
	res, _ := record(t, "mixed.json")
	v := judge(res, allow("TestChildOnly"), "exit status 1")
	if got := names(v.skipped); !slices.Equal(got, []string{"TestNeedsDocker", "TestTransports/protected"}) {
		t.Errorf("skipped outside the allow-list = %v", got)
	}
	if got := names(v.allowed); !slices.Equal(got, []string{"TestChildOnly"}) {
		t.Errorf("allowed skips = %v", got)
	}
}

func TestAllowListNamesThatDidNotSkipAreListed(t *testing.T) {
	res, _ := record(t, "passing.json")
	v := judge(res, allow("TestChildOnly", "TestTransports/protected", "TestPasses", "TestNeverRan"), "")
	if !v.ok() {
		t.Fatalf("an allowed test that runs, or never starts, must not fail the run: %v", v.reasons())
	}
	if !slices.Equal(v.unused, []string{"TestNeverRan", "TestPasses"}) {
		t.Errorf("unused = %v", v.unused)
	}
	if text := summary(v); !strings.Contains(text, "## In the allow-list, did not skip\n\n- TestNeverRan\n- TestPasses\n") {
		t.Errorf("summary does not list the allow-list names that did not skip:\n%s", text)
	}
}

func TestARunWithNoTestsFails(t *testing.T) {
	res, _ := record(t, "notests.json")
	v := judge(res, allow(), "")
	if v.ok() {
		t.Fatal("a package run that runs no test must fail the qualification")
	}
	if got := v.reasons(); !slices.Equal(got, []string{"1 package run ran no test"}) {
		t.Errorf("reasons = %v", got)
	}
	empty := judge(results{}, allow(), "")
	if got := empty.reasons(); !slices.Equal(got, []string{"no package ran"}) {
		t.Errorf("no output at all: reasons = %v", got)
	}
}

func TestATestThatNeverFinishesFailsTheRun(t *testing.T) {
	res, log := record(t, "timeout.json")
	v := judge(res, allow(), "exit status 1")
	if got := names(v.unfinished); !slices.Equal(got, []string{"TestHangs"}) {
		t.Errorf("unfinished = %v", got)
	}
	if got := v.reasons(); !slices.Equal(got, []string{"1 test did not finish", "1 package run failed or did not finish", "the command ended with exit status 1"}) {
		t.Errorf("reasons = %v", got)
	}
	if !strings.Contains(log, "panic: test timed out after 2s\n") {
		t.Errorf("log lacks the panic:\n%s", log)
	}
	if text := summary(v); !strings.Contains(text, "## Did not finish\n\n- example.com/suite TestHangs\n") {
		t.Errorf("summary does not name the hung test:\n%s", text)
	}
}

func TestABuildFailureFailsTheRun(t *testing.T) {
	res, log := record(t, "build.json")
	v := judge(res, allow(), "exit status 1")
	if got := v.reasons(); !slices.Equal(got, []string{"1 package run failed or did not finish", "1 package run ran no test", "the command ended with exit status 1"}) {
		t.Errorf("reasons = %v", got)
	}
	if !strings.Contains(log, "broken/broken.go:3:23: cannot use \"x\" (untyped string constant) as int value in return statement\n") {
		t.Errorf("log lacks the compiler's error:\n%s", log)
	}
}

func TestACommandFailureAloneFailsTheRun(t *testing.T) {
	res, _ := record(t, "passing.json")
	v := judge(res, allow("TestChildOnly", "TestTransports/protected"), "exit status 2")
	if got := v.reasons(); !slices.Equal(got, []string{"the command ended with exit status 2"}) {
		t.Errorf("reasons = %v", got)
	}
}

func TestOtherLinesGoToTheLogAsTheyAre(t *testing.T) {
	var log bytes.Buffer
	rec := newRecorder(&log)
	input := "network trial records: /tmp/x\n" +
		`{"Action":"start","Package":"p"}` + "\n" +
		"{not an event}\n" +
		`{"Action":"run","Package":"p","Test":"TestA"}` + "\n" +
		`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":1.5}` + "\n" +
		`{"Action":"pass","Package":"p"}` + "\n" +
		"make: *** [network-runtime-e2e] Error 1" // no newline: the command's last line
	if _, err := rec.Write([]byte(input)); err != nil {
		t.Fatal(err)
	}
	rec.flush()
	if want := "network trial records: /tmp/x\n{not an event}\nmake: *** [network-runtime-e2e] Error 1\n"; log.String() != want {
		t.Errorf("log = %q, want %q", log.String(), want)
	}
	v := judge(rec.results, allow(), "")
	if !v.ok() || !slices.Equal(names(v.passed), []string{"TestA"}) || v.passed[0].elapsed != 1.5 {
		t.Errorf("verdict = %+v", v)
	}
}

func TestReadAllowList(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allow.txt")
	if err := os.WriteFile(path, []byte("# why these may skip\nTestA\n\n  TestB/sub  # a subtest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readAllowList(path)
	if err != nil || len(got) != 2 || !got["TestA"] || !got["TestB/sub"] {
		t.Fatalf("readAllowList = %v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("TestA TestB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readAllowList(path); err == nil || !strings.Contains(err.Error(), "allow.txt:1: one test name per line") {
		t.Errorf("two names on a line: err = %v", err)
	}
	if _, err := readAllowList(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("a missing allow-list must be an error, not an empty list")
	}
}

// Each platform's allow-list names tests the live suites declare, so a rename cannot leave a name
// that allows nothing while the renamed test skips unnoticed under its new one.
func TestAllowListsNameLiveTests(t *testing.T) {
	sources, err := filepath.Glob(filepath.Join("..", "..", "internal", "box", "*_live_test.go"))
	if err != nil || len(sources) == 0 {
		t.Fatalf("no live test files: %v", err)
	}
	declared := map[string]bool{}
	for _, source := range sources {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			if name, ok := strings.CutPrefix(line, "func Test"); ok {
				name, _, _ = strings.Cut(name, "(")
				declared["Test"+name] = true
			}
		}
	}
	for _, platform := range []string{"darwin", "linux"} {
		allowed, err := readAllowList("allow-" + platform + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		for name := range allowed {
			if top, _, _ := strings.Cut(name, "/"); !declared[top] {
				t.Errorf("allow-%s.txt names %s, which no internal/box live test declares", platform, name)
			}
		}
	}
}

// qualify runs the command and keeps its whole output; the recordings stand in for go test here.
func TestQualifyWritesTheLogAndSummary(t *testing.T) {
	recording, err := filepath.Abs(filepath.Join("testdata", "passing.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	allowPath := filepath.Join(dir, "allow.txt")
	if err := os.WriteFile(allowPath, []byte("TestChildOnly\nTestTransports/protected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		script string
		ok     bool
		want   string
	}{
		{"passes", `echo starting; cat "$0"`, true, "# Live qualification: PASS\n"},
		{"fails on the exit status", `cat "$0"; echo the suite target failed >&2; exit 3`, false, "the command ended with exit status 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, tc.name)
			var stdout bytes.Buffer
			ok, err := qualify(allowPath, out, "v1.2.3", []string{"sh", "-c", tc.script, recording}, &stdout)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.ok {
				t.Errorf("qualify = %t, want %t; stdout:\n%s", ok, tc.ok, stdout.String())
			}
			log, err := os.ReadFile(filepath.Join(out, logName))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(log), "--- PASS: TestPasses (0.00s)\n") || !strings.Contains(stdout.String(), string(log)) {
				t.Errorf("the log must hold the run as printed:\n%s", log)
			}
			if !tc.ok && !strings.Contains(string(log), "the suite target failed\n") {
				t.Errorf("the log lacks the command's stderr:\n%s", log)
			}
			text, err := os.ReadFile(filepath.Join(out, summaryName))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(text), tc.want) || !strings.Contains(string(text), "- Allow-list: "+allowPath+"\n") {
				t.Errorf("summary lacks %q:\n%s", tc.want, text)
			}
			if !strings.Contains(stdout.String(), "Summary: "+filepath.Join(out, summaryName)+"\n") {
				t.Errorf("stdout does not name the summary:\n%s", stdout.String())
			}
		})
	}
}
