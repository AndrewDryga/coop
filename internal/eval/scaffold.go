package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Scaffold writes a working custom suite into dir: a runnable agent example plus a documented loop
// example, and the directories the manifest references. It is create-only — the CLI proves the
// manifest does not already exist — so it never overwrites a user's work. The result loads and
// RUNS as-is — the scaffolded verifier is a real, working grader for the scaffolded case, not a
// placeholder — so `coop eval init` followed by `coop eval run` produces an actual verdict, and a
// user edits something they have already seen work.
func Scaffold(dir string) error {
	// A string always marshals; written as YAML, a folder name like "true" or "a: b" stays a name.
	name, err := yaml.Marshal(suiteName(dir))
	if err != nil {
		return err
	}
	files := map[string]string{
		"suite.yaml":                   fmt.Sprintf(scaffoldManifest, strings.TrimSuffix(string(name), "\n")),
		"verifiers/greeting/README.md": scaffoldVerifierNote,
		"verifiers/greeting/verify.sh": scaffoldVerifier,
		"files/greeting/.keep":         "",
	}
	// A kept file must refuse before any other target is created. O_EXCL below still protects
	// against a concurrent writer between this preflight and creation.
	for rel := range files {
		if _, err := os.Lstat(filepath.Join(dir, rel)); err == nil {
			return fmt.Errorf("write %s: %w", rel, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect %s: %w", rel, err)
		}
	}
	for rel := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(rel), err)
		}
	}
	for rel, body := range files {
		full := filepath.Join(dir, rel)
		// Create-only per file: eval init never truncates an existing file, even one the user kept
		// after deleting suite.yaml. O_EXCL fails if it already exists.
		f, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
		_, werr := f.WriteString(body)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Errorf("write %s: %w", rel, werr)
		}
	}
	return nil
}

// suiteName is the name a scaffolded suite takes: its folder's, so coop eval runs tells custom
// suites apart. A folder with no name of its own (the filesystem root) keeps the generic one.
func suiteName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if name := filepath.Base(dir); strings.TrimSpace(name) != "" && name != "." && name != string(filepath.Separator) {
		return name
	}
	return "my-suite"
}

const scaffoldManifest = `# A custom co:op eval suite. Run it with:
#   coop eval run ./suite.yaml codex --timeout 12m --dry-run
#
# Remove --dry-run to launch a real, paid evaluation. Each target after the suite
# is a separate configuration: provider[:model][/effort][@account]. Presets need
# a loop suite (example below). Run the same suite before and after a change,
# then compare the two run IDs from ` + "`coop eval runs`" + `.
# Read the latest result and any errors with ` + "`coop eval inspect`" + `.

version: 1
name: %s
runner: agent            # "agent" (one headless attempt) or "loop" (the whole co:op loop)

cases:
  - id: greeting
    instruction: "Create greeting.txt containing exactly: hello"
    files: ./files/greeting        # optional initial workspace files
    verifier: ./verifiers/greeting # an INDEPENDENT grader, never mounted into the candidate
    timeout: 10m

# A loop suite instead looks like this (uncomment and set runner: loop):
#
# runner: loop
# loop_config: ./loop.yaml
# cases:
#   - id: repository-evolution
#     fixture: ./fixtures/app             # the initial repository the scenario starts from
#     tasks: ./queues/repository-evolution # an ordinary co:op task queue template
#     verifier: ./verifiers/repository-evolution
#     timeout: 50m
`

// scaffoldVerifier grades the scaffolded case for real. It is deliberately tiny and uses only the
// three exit codes, so it doubles as the worked example the README describes.
const scaffoldVerifier = `#!/bin/sh
# Grades the "greeting" case. Runs in a clean container whose working directory is the
# candidate's finished workspace (/workspace, or /app in a runtime profile case), with no
# model credentials and no network.
#
#   exit 0 = passed    exit 1 = did not pass    anything else = the GRADER broke

test -f greeting.txt || {
	echo "greeting.txt was not created"
	exit 1
}
if [ "$(cat greeting.txt)" != "hello" ]; then
	echo "greeting.txt does not contain exactly: hello"
	exit 1
fi
echo "greeting.txt is correct"
exit 0
`

const scaffoldVerifierNote = `# Independent verifier

This directory is the case's INDEPENDENT final grader. It is never mounted into the
evaluated model's workspace — it must not appear in the candidate's files, Git history,
images or tools. co:op runs it in a clean sandbox after the candidate has stopped.

## Write one

Edit the generated ` + "`verify.sh`" + ` (or replace it with an executable ` + "`verify`" + `). It runs with the graded
workspace as its working directory (/workspace, or /app in a runtime profile case) and
this directory at /coop-verifier, in a container with no model credentials and no network.

    #!/bin/sh
    # exit 0 = passed, exit 1 = did not pass, anything else = the grader itself broke
    test -f greeting.txt || exit 1
    test "$(cat greeting.txt)" = "hello" || exit 1

## The three exit codes matter

  0  the candidate met the case
  1  the candidate did not meet the case
  *  the GRADER broke (crash, missing dependency, killed) — recorded as a grading
     error, never as a model failure, so a broken verifier can never look like a
     regression

That last row is why a verifier should end in a check that exits 0 or 1, not in a
build tool with its own exit codes: ` + "`make test`" + ` exits 2 on a missing target and
` + "`cargo test`" + ` exits 101, both of which read as "the grader broke". Write
` + "`make test || exit 1`" + ` when you mean "this failing is a fail".

## What the grader sees

The workspace is a separate SNAPSHOT taken after the candidate exited, including
its ` + "`.git`" + ` — so you can check whether it committed, and what. Writing into
the workspace is fine: co:op measures the snapshot before grading and discards the
writable grading copy afterwards. Non-passing trials retain the candidate's original
workspace, not verifier build artifacts. Files the candidate left as symlinks pointing
outside the workspace are not carried into the grading snapshot.
`
