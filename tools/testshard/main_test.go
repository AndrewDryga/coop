package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// fixtureModule writes a module whose packages are named by their folders, and makes it the
// working folder, as make check-local runs testshard from the repo root. Each test in a package
// made by recordingTests appends its name and process ID to the file in TESTSHARD_LOG.
func fixtureModule(t *testing.T, packages map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"go.mod": "module example.com/fixture\n\ngo 1.21\n"}
	for pkg, src := range packages {
		files[filepath.Join(pkg, "x_test.go")] = src
	}
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	log := filepath.Join(dir, "ran.log")
	t.Setenv("TESTSHARD_LOG", log)
	return log
}

const recordHelper = `
func record(name string) {
	f, err := os.OpenFile(os.Getenv("TESTSHARD_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(f, "%s %d\n", name, os.Getpid())
	f.Close()
}
`

// recordingTests is a test file with the named tests, each recording that it ran, and an example.
func recordingTests(pkg string, tests ...string) string {
	src := "package " + pkg + "\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"testing\"\n)\n" + recordHelper
	for _, name := range tests {
		src += fmt.Sprintf("\nfunc %s(t *testing.T) { record(%q); t.Run(\"sub\", func(t *testing.T) { record(%q) }) }\n", name, name, name+"/sub")
	}
	return src + fmt.Sprintf("\nfunc Example_%s() { record(\"Example_%s\"); fmt.Println(\"x\")\n\t// Output: x\n}\n", pkg, pkg)
}

// ranOnce reads the log and returns which process ran each test, failing if a test ran twice.
func ranOnce(t *testing.T, log string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		name, pid, _ := strings.Cut(line, " ")
		if _, twice := ran[name]; twice {
			t.Errorf("%s ran twice", name)
		}
		ran[name] = pid
	}
	return ran
}

// A split package runs every test, example and subtest once, its parts in processes of their own,
// beside a package that runs whole.
func TestEveryTestRunsOnceAndEachPartIsItsOwnProcess(t *testing.T) {
	tests := []string{"TestA", "TestB", "TestC", "TestD", "TestE", "TestF", "TestG"}
	log := fixtureModule(t, map[string]string{
		"split": recordingTests("split", tests...),
		"whole": recordingTests("whole", "TestWhole"),
	})
	var out bytes.Buffer
	if code := run(4, "./split=3", []string{"-count=1"}, []string{"./split", "./whole"}, os.Getppid(), &out); code != 0 {
		t.Fatalf("run = %d, want 0; output:\n%s", code, &out)
	}
	ran := ranOnce(t, log)
	want := []string{"Example_split", "Example_whole", "TestWhole", "TestWhole/sub"}
	for _, name := range tests {
		want = append(want, name, name+"/sub")
	}
	got := make([]string, 0, len(ran))
	for name := range ran {
		got = append(got, name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ran %v, want each of %v once", got, want)
	}
	processes := map[string]bool{}
	for _, name := range append(tests, "Example_split") {
		processes[ran[name]] = true
	}
	if len(processes) != 3 || processes[ran["TestWhole"]] {
		t.Errorf("the split package ran in processes %v and the whole one in %s; want three parts of their own", processes, ran["TestWhole"])
	}
	for _, line := range []string{"(part 1/3)", "(part 2/3)", "(part 3/3)", "ok  \texample.com/fixture/whole\t"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, &out)
		}
	}
}

// A package with fewer tests than parts runs as one process per test.
func TestASmallPackageRunsAsFewerParts(t *testing.T) {
	log := fixtureModule(t, map[string]string{"small": recordingTests("small", "TestOnly")})
	var out bytes.Buffer
	if code := run(4, "./small=5", []string{"-count=1"}, []string{"./small"}, os.Getppid(), &out); code != 0 {
		t.Fatalf("run = %d, want 0; output:\n%s", code, &out)
	}
	if ran := ranOnce(t, log); len(ran) != 3 || ran["TestOnly"] == ran["Example_small"] {
		t.Errorf("ran %v; want TestOnly, its subtest and the example, in two parts", ran)
	}
	if !strings.Contains(out.String(), "(part 2/2)") || strings.Contains(out.String(), "/5)") {
		t.Errorf("output names parts other than 2:\n%s", &out)
	}
}

// A split package with no tests still runs once, so go test reports it as it would alone.
func TestASplitPackageWithNoTestsRunsWhole(t *testing.T) {
	fixtureModule(t, map[string]string{"empty": "package empty\n"})
	if err := os.Rename("empty/x_test.go", "empty/x.go"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := run(2, "./empty=2", []string{"-count=1"}, []string{"./empty"}, os.Getppid(), &out); code != 0 {
		t.Fatalf("run = %d, want 0; output:\n%s", code, &out)
	}
	if !strings.Contains(out.String(), "example.com/fixture/empty\t[no test files]") {
		t.Errorf("output lacks go test's own line for the package:\n%s", &out)
	}
}

// One failing part fails the run, prints that part's output and names it, and the other parts
// and packages still run.
func TestAFailingPartFailsTheRunAndNamesIt(t *testing.T) {
	failing := recordingTests("split", "TestA", "TestB") + `
func TestBroken(t *testing.T) { record("TestBroken"); t.Fatal("the broken test's own message") }
`
	log := fixtureModule(t, map[string]string{"split": failing, "whole": recordingTests("whole", "TestWhole")})
	var out bytes.Buffer
	if code := run(2, "./split=2", []string{"-count=1"}, []string{"./split", "./whole"}, os.Getppid(), &out); code != 1 {
		t.Fatalf("run = %d, want 1; output:\n%s", code, &out)
	}
	if ran := ranOnce(t, log); len(ran) != 9 {
		t.Errorf("ran %v; want every test to run despite the failure", ran)
	}
	for _, line := range []string{"the broken test's own message", "FAIL\texample.com/fixture/split\t", "testshard: FAIL ./split part "} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, &out)
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if last := lines[len(lines)-1]; last != "testshard: FAIL ./split part 1/2" && last != "testshard: FAIL ./split part 2/2" {
		t.Errorf("last line %q; want it to name only the failing part", last)
	}
}

// A split package that does not build fails the run with the compiler's message.
func TestASplitPackageThatDoesNotBuildFailsTheRun(t *testing.T) {
	fixtureModule(t, map[string]string{"broken": "package broken\n\nfunc TestX(t *testing.T) { undefinedCall() }\n"})
	var out bytes.Buffer
	if code := run(2, "./broken=2", []string{"-count=1"}, []string{"./broken"}, os.Getppid(), &out); code != 1 {
		t.Fatalf("run = %d, want 1; output:\n%s", code, &out)
	}
	for _, line := range []string{"undefined", "testshard: FAIL ./broken (listing its tests)"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, &out)
		}
	}
}

// The last part runs every test the other parts were not given, so a test the listing missed, or
// one added after it, still runs once.
func TestTheLastPartRunsEveryTestTheOthersWereNotGiven(t *testing.T) {
	log := fixtureModule(t, map[string]string{"split": recordingTests("split", "TestA", "TestB", "TestC")})
	r := &runner{flags: []string{"-count=1"}, out: &bytes.Buffer{}, parent: os.Getppid(), running: map[*exec.Cmd]bool{}}
	r.do(job{pkg: "./split", part: 2, of: 2, names: []string{"TestA"}})
	ran := ranOnce(t, log)
	if _, ok := ran["TestA"]; ok || len(ran) != 5 {
		t.Errorf("the last part ran %v; want everything but TestA: TestB, TestC, their subtests and the example", ran)
	}
}

// A name in both a package and its _test package is listed twice and runs once for each, and a
// test whose name is not ASCII runs too.
func TestRepeatedAndUnicodeNamesRunOnce(t *testing.T) {
	log := fixtureModule(t, map[string]string{"split": recordingTests("split", "TestA", "TestB", "TestDup", "TestÜber")})
	external := "package split_test\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"testing\"\n)\n" +
		strings.Replace(recordHelper, "func record(", "func recordExternal(", 1) +
		"\nfunc TestDup(t *testing.T) { recordExternal(\"TestDup.split_test\") }\n"
	if err := os.WriteFile("split/external_test.go", []byte(external), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := run(1, "./split=3", []string{"-count=1"}, []string{"./split", "./split"}, os.Getppid(), &out); code != 0 {
		t.Fatalf("run = %d, want 0; output:\n%s", code, &out)
	}
	ran := ranOnce(t, log)
	for _, name := range []string{"TestDup", "TestDup.split_test", "TestÜber", "TestÜber/sub"} {
		if _, ok := ran[name]; !ok {
			t.Errorf("%s did not run; ran %v", name, ran)
		}
	}
	if len(ran) != 10 {
		t.Errorf("ran %v; want each of the 10 once, on one worker and with the package named twice", ran)
	}
}

// A whole package that fails fails the run and is named.
func TestAFailingWholePackageFailsTheRun(t *testing.T) {
	fixtureModule(t, map[string]string{"whole": "package whole\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"broken\") }\n"})
	var out bytes.Buffer
	if code := run(2, "", []string{"-count=1"}, []string{"./whole"}, os.Getppid(), &out); code != 1 || !strings.Contains(out.String(), "testshard: FAIL ./whole\n") {
		t.Errorf("run = %d, output:\n%s\nwant 1 and the package named", code, &out)
	}
}

// Once stopped, by a signal or because the process that started it is gone, testshard starts no
// more tests and reports nothing as failed.
func TestAStoppedRunStartsNothing(t *testing.T) {
	log := fixtureModule(t, map[string]string{"split": recordingTests("split", "TestA")})
	for name, r := range map[string]*runner{
		"a signal":      {parent: os.Getppid()},
		"a gone parent": {parent: -1},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			r.flags, r.out, r.running = []string{"-count=1"}, &out, map[*exec.Cmd]bool{}
			if r.parent != -1 {
				r.stop(syscall.SIGTERM)
			}
			if next := r.do(job{pkg: "./split", list: true, of: 2}); next != nil || out.Len() != 0 || len(r.failed) != 0 || !r.stopped {
				t.Errorf("a stopped run returned %v, printed %q, failed %v, stopped %t", next, &out, r.failed, r.stopped)
			}
			r.do(job{pkg: "./split"})
			if _, err := os.Stat(log); !os.IsNotExist(err) {
				t.Errorf("a stopped run still ran tests: %v", err)
			}
		})
	}
}

// A run whose starter is gone runs nothing and exits 1, so a stopped gate never reads as passed.
func TestARunWhoseStarterIsGoneFails(t *testing.T) {
	log := fixtureModule(t, map[string]string{"split": recordingTests("split", "TestA")})
	var out bytes.Buffer
	if code := run(2, "./split=2", []string{"-count=1"}, []string{"./split"}, -1, &out); code != 1 || out.String() != "testshard: stopped\n" {
		t.Errorf("run = %d, %q; want 1 and only the stop line", code, &out)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Errorf("a stopped run still ran tests: %v", err)
	}
}

func TestBadArgumentsAreRefused(t *testing.T) {
	fixtureModule(t, map[string]string{"split": recordingTests("split", "TestA")})
	for _, tc := range []struct {
		name, parts string
		flags, pkgs []string
		want        string
	}{
		{"one part", "./split=1", nil, []string{"./split"}, "N of 2 or more"},
		{"no count", "./split", nil, []string{"./split"}, "want PKG=N"},
		{"a moved package", "./gone=2", nil, []string{"./split"}, "no package folder ./gone"},
		{"a package named twice", "./split=2 split=3", nil, []string{"./split"}, "named twice"},
		{"a test selection", "", []string{"-count=1", "-run=TestA"}, []string{"./split"}, "cannot pass it on"},
		{"a binary's test selection", "", []string{"-test.skip", "TestA"}, []string{"./split"}, "cannot pass it on"},
		{"benchmarks", "", []string{"-bench=."}, []string{"./split"}, "cannot pass it on"},
		{"JSON output", "", []string{"-json"}, []string{"./split"}, "cannot pass it on"},
		{"a pattern", "", nil, []string{"./..."}, "does not expand patterns"},
		{"no packages", "", nil, nil, "usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(2, tc.parts, tc.flags, tc.pkgs, os.Getppid(), &out); code != 2 || !strings.Contains(out.String(), tc.want) {
				t.Errorf("run = %d, %q; want 2 and %q", code, &out, tc.want)
			}
		})
	}
	if err := checkFlags([]string{"-tags", "json", "-timeout", "20m"}); err != nil {
		t.Errorf("checkFlags refused a flag's value: %v", err)
	}
	var out bytes.Buffer
	if code := run(0, "", nil, []string{"./split"}, os.Getppid(), &out); code != 2 || !strings.Contains(out.String(), "-p must be 1 or more") {
		t.Errorf("run with -p 0 = %d, %q; want 2", code, &out)
	}
}
