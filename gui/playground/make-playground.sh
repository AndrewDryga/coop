#!/bin/bash
# make-playground.sh: a throwaway coop project for trying the window.
#
#   make-playground.sh [<dir>]            build it anew
#   make-playground.sh --save [<dir>]     save it and its origin to <dir>.zip
#   make-playground.sh --restore [<dir>]  replace it and its origin with the copy in <dir>.zip
#
# The project ("tally", named counters in counters.json) has tasks in every state, two presets
# with roles of every mode, a loop with every stage on, a local origin with pushed and unpushed
# commits, and a ./check gate. Each task is a small, real change, so a loop finishes in minutes.
#
# Building or restoring over <dir> deletes it first, but only when <dir> holds the marker file this
# script writes, and only while the project has no forks and nothing running.
set -euo pipefail

mode=build
case ${1:-} in --save | --restore)
	mode=${1#--}
	shift
	;;
esac
dir=${1:-$HOME/Projects/os/coop-playground}
mkdir -p "$(dirname "$dir")"
parent=$(cd "$(dirname "$dir")" && pwd)
dir="${parent%/}/$(basename "$dir")"
origin="$HOME/.cache/coop-gui/$(basename "$dir")-origin.git"
zip="$dir.zip"
marker=.coop-playground
export NO_COLOR=1

die() { echo "make-playground: $*" >&2; exit 1; }
command -v coop >/dev/null || die "coop is not on PATH"

cleanup() {
	[ -z "${shim:-}" ] || rm -rf "$shim"
	[ -z "${unpacked:-}" ] || rm -rf "$unpacked"
}
trap cleanup EXIT

# asdf's python3 shim fails in a folder whose .tool-versions sets no python, so this script and
# the ./check it runs use the system python3 when there is one.
if [ -x /usr/bin/python3 ]; then
	shim=$(mktemp -d)
	ln -s /usr/bin/python3 "$shim/python3"
	PATH="$shim:$PATH"
fi
python3 -c '' 2>/dev/null || die "python3 does not run"

# idle: refuse unless this script made $dir and nothing runs in it; print its claimed task ids.
idle() {
	[ -f "$dir/$marker" ] || die "$dir was not made by this script; choose another folder"
	local status
	status=$(cd "$dir" && command coop status --json 2>/dev/null) || status='{}'
	echo "$status" | python3 -c '
import json, sys
s = json.load(sys.stdin)
if (s.get("loop") or {}).get("running") or s.get("runs"):
    sys.exit("make-playground: a loop or box is running in the playground; stop it first")
if [f for f in s.get("forks") or [] if f.get("path") != s.get("project")]:
    sys.exit("make-playground: the playground has forks; merge or remove them first (coop fork ls)")
for t in s.get("tasks") or []:
    if t.get("state") == "in_progress":
        print(t["id"])
'
}

# wipe: delete the playground and its origin. coop keeps each claim outside the folder, tied to
# the task folder itself, and a claim whose folder was deleted refuses every later claim of that
# task id. So each claimed task is returned first.
wipe() {
	[ -e "$dir" ] || return 0
	local claimed id
	claimed=$(idle) || exit 1
	for id in $claimed; do
		(cd "$dir" && command coop tasks release "$id" >/dev/null 2>&1) ||
			die "could not release $id; run: cd $dir && coop tasks release $id"
	done
	rm -rf "$dir" "$origin"
}

# summary: print the playground's task counts and unpushed commits.
summary() {
	(cd "$dir" && command coop status --json 2>/dev/null) | python3 -c '
import json, sys
s = json.load(sys.stdin)
c = dict(s["queues"][0]["counts"], backlog=len(s["backlog"]), ahead=len(s["branch"]["ahead"]))
print(sys.argv[1] + s["project"])
print("  tasks:   {todo} todo · {in_progress} in progress · {blocked} blocked · {done} done · {backlog} in the backlog".format(**c))
print("  commits: {ahead} not pushed to ".format(**c) + sys.argv[2])
' "$1" "$origin"
}

case $mode in
save)
	[ -e "$dir" ] || die "$dir does not exist"
	idle >/dev/null || exit 1
	rm -f "$dir.part.zip"
	(cd "$(dirname "$dir")" && zip -qry "$dir.part.zip" "$(basename "$dir")" -x '*/__pycache__/*')
	(cd "$(dirname "$origin")" && zip -qry "$dir.part.zip" "$(basename "$origin")")
	mv "$dir.part.zip" "$zip"
	summary "Saved $zip from "
	exit 0
	;;
restore)
	[ -f "$zip" ] || die "no saved copy at $zip; save one with: $0 --save"
	unpacked=$(mktemp -d)
	unzip -q "$zip" -d "$unpacked"
	[ -f "$unpacked/$(basename "$dir")/$marker" ] && [ -d "$unpacked/$(basename "$origin")" ] ||
		die "$zip does not hold this playground and its origin"
	wipe
	mkdir -p "$(dirname "$origin")"
	mv "$unpacked/$(basename "$dir")" "$dir"
	mv "$unpacked/$(basename "$origin")" "$origin"
	summary "Restored "
	exit 0
	;;
esac

wipe
now=$(date +%s)
mkdir -p "$dir" "$(dirname "$origin")"
cd "$dir"
git init -q -b main

# ---- helpers -------------------------------------------------------------------------------

# coop reports each step on stderr; show that only when a command fails.
coop() {
	local err rc=0
	err=$(mktemp)
	command coop "$@" 2>"$err" || rc=$?
	[ "$rc" -eq 0 ] || cat "$err" >&2
	rm -f "$err"
	return "$rc"
}

# commit <hours ago> <message> [<task id>]: commit everything with a fixed date, unsigned, so
# the window has unsigned commits to sign. The trailer binds the commit to its task.
commit() {
	local when=$((now - $1 * 3600)) msg=$2
	if [ -n "${3:-}" ]; then msg="$msg

Coop-Task: $3"; fi
	git add -A
	GIT_AUTHOR_DATE="@$when +0000" GIT_COMMITTER_DATE="@$when +0000" \
		git -c commit.gpgsign=false commit -q -m "$msg"
}

# add <title> <context> <acceptance> <approach> [coop tasks add options...]: prints the task id.
add() {
	local title=$1 context=$2 acceptance=$3 approach=$4
	shift 4
	coop tasks add "$title" --context "$context" --acceptance "$acceptance" --approach "$approach" "$@" --json |
		python3 -c 'import json, sys; print(json.load(sys.stdin)["id"])'
}

path() { coop tasks path "$1"; }

# tick <task id> <count|all>: check the first <count> open subtasks.
tick() {
	python3 - "$(path "$1")/task.md" "$2" <<'PY'
import sys
path, want = sys.argv[1], sys.argv[2]
left = None if want == "all" else int(want)
lines = open(path).read().split("\n")
for i, line in enumerate(lines):
    if line.startswith("- [ ] ") and (left is None or left > 0):
        lines[i] = "- [x] " + line[6:]
        left = None if left is None else left - 1
open(path, "w").write("\n".join(lines))
PY
}

# state <task id> <title> <status> <done so far> <next action> <traps>
state() {
	printf '# State — %s\n\n**Status:** %s\n**Done so far:** %s\n**Next action:** %s\n**Traps:** %s\n' \
		"$2" "$3" "$4" "$5" "$6" >"$(path "$1")/state.md"
}

# note <task id> <heading> <lines...>: append a dated entry to the task's log.md.
note() {
	local file
	file="$(path "$1")/log.md"
	printf '\n## %s — %s\n' "$(date +%Y-%m-%d)" "$2" >>"$file"
	shift 2
	printf -- '- %s\n' "$@" >>"$file"
}

# frontmatter <task id> <line>: add a line to task.md's frontmatter, after the title.
frontmatter() {
	python3 - "$(path "$1")/task.md" "$2" <<'PY'
import sys
path, extra = sys.argv[1], sys.argv[2]
lines = open(path).read().split("\n")
at = next(i for i, line in enumerate(lines) if line.startswith("title:"))
lines.insert(at + 1, extra)
open(path, "w").write("\n".join(lines))
PY
}

# ---- coop setup (commit 1) -----------------------------------------------------------------

cat >"$marker" <<'EOF'
This folder was made by coop's gui/playground/make-playground.sh. Running that script again
deletes this folder and builds it anew.
EOF

cat >README.md <<'EOF'
# tally

Named counters in `counters.json`, with a small command line. Run `python3 -m tally` to see its
commands, and `./check` to run everything a commit must pass.

This repository is a playground for coop. Its tasks are small on purpose: a loop finishes each
one in minutes, and each leaves a change you can see.
EOF

coop init --agents all </dev/null >/dev/null

printf '\n# Python bytecode from ./check\n__pycache__/\n' >>.gitignore

python3 - <<'PY'
from pathlib import Path

agents = Path("AGENTS.md")
text = agents.read_text()
text = text.replace("## How we build (the creed)", """## This project
A playground for coop's loop, roles and window. The code is a toy: named counters in
`counters.json` and a small command line, `python3 -m tally`. Keep every change small; a task
should take minutes. Use the Python standard library only.

## How we build (the creed)""", 1)
text = text.replace("## The gate (fill this in for this repo)\n`<format-check> && <the strictest build/typecheck this stack has> && <tests>`",
                    "## The gate\n`./check`: compile, validate counters.json, unit tests (about five seconds).", 1)
agents.write_text(text)

project = Path(".agent/project.yaml")
text = project.read_text()
text = text.replace("# gate: <this project's check command>", "gate: ./check", 1)
text = text.replace("# gate_sources: [run, tools/internal/devtool/gates.go]", "gate_sources: [check]", 1)
project.write_text(text)
PY

cat >.agent/loop.yaml <<'EOF'
# coop loop for the playground: every stage on, small models and short prompts, so a run is
# cheap and the window shows each stage. Run: coop loop · coop loop crew · coop loop relay

preflight:
  # Return answered decisions to todo before work starts.
  enabled: true

work:
  # The crew preset first; a usage limit moves the run to the relay preset.
  agent: [crew, relay]

between:
  enabled: true
  agent: [claude:haiku, codex:gpt-6-luna/low]
  prompt: |
    Audit only the task named above, briefly. Reopen it only when ./check fails on the committed
    tree, its commit is missing, or an acceptance criterion is plainly unmet.

signoff:
  rounds: 2
  agent: [claude:sonnet, codex:gpt-6-luna/medium]
  prompt: |
    - This is a toy project: keep the review short and reopen a task only for a real failure.
    - ./check passes on the final commit.

verify:
  enabled: true
  agent: [codex:gpt-6-luna/low, claude:haiku]
  prompt: |
    Run ./check and python3 -m tally list, then try each command the finished tasks added.
    Report a failure with the task ID it affects.

    {loop.changes}
EOF

mkdir -p .agent/presets/crew/roles .agent/presets/relay/roles

cat >.agent/presets/crew/preset.yaml <<'EOF'
# crew: a Claude lead with one role of each mode, all on small models.
# Run: coop crew · coop loop crew · coop presets crew
lead:
  agent: [claude:sonnet]
  prompt: roles/lead.md

roles:
  scout:
    mode: native
    agent: claude:haiku
    when: [reading-code, listing-files]
    prompt: roles/scout.md

  skeptic:
    mode: consult
    agent: codex:gpt-6-luna/low
    when: [plan-review, test-review]
    prompt: roles/skeptic.md

  typist:
    mode: delegate
    agent: codex:gpt-6-luna/low
    when: [writing-code, writing-tests]
    commit: never
    concurrent: never
    prompt: roles/typist.md
EOF

cat >.agent/presets/crew/roles/lead.md <<'EOF'
## This project is a playground

It exists to watch coop's loop and roles at work. The code is a toy; keep each change small.

## Use each role once per task

Work every task this way, so each kind of role shows up:

1. Ask `scout` to read the files the task touches and summarize them in three lines.
2. Ask `skeptic` one short question about your plan, such as whether the tests cover the
   failure case.
3. Hand the code and test edits to `typist` with an exact description, then read its diff.
4. Run `./check`, commit with the `Coop-Task:` trailer, and complete the task.

If a role fails or reaches a usage limit, write one line about it in the task's log.md and do
that step yourself. When a task's Approach names a role for a step, follow the task.
EOF

cat >.agent/presets/crew/roles/scout.md <<'EOF'
Read what you are asked to read and answer in at most five lines. Never edit files.
EOF

cat >.agent/presets/crew/roles/skeptic.md <<'EOF'
Give your verdict first, then the strongest objection, in at most three sentences.
EOF

cat >.agent/presets/crew/roles/typist.md <<'EOF'
Change only the files you are given, use the Python standard library only, and run ./check
before you hand the work back.
EOF

cat >.agent/presets/relay/preset.yaml <<'EOF'
# relay: a Codex lead whose roles come from two other providers.
# Run: coop relay · coop loop relay · coop presets relay
lead:
  agent: [codex:gpt-6-luna/medium]
  prompt: roles/lead.md

roles:
  second-look:
    mode: consult
    agent: grok:grok-4.7-build-fast
    when: [plan-review, test-review]
    prompt: roles/second-look.md

  hands:
    mode: delegate
    agent: claude:haiku
    when: [writing-code, writing-tests]
    commit: never
    concurrent: never
    prompt: roles/hands.md
EOF

cat >.agent/presets/relay/roles/lead.md <<'EOF'
## This project is a playground

It exists to watch coop's loop and roles at work. The code is a toy; keep each change small.

## Use each role once per task

1. Ask `second-look` one short question about your plan, such as whether the tests cover the
   failure case.
2. Hand the code and test edits to `hands` with an exact description, then read its diff.
3. Run `./check`, commit with the `Coop-Task:` trailer, and complete the task.

If a role fails or reaches a usage limit, write one line about it in the task's log.md and do
that step yourself. When a task's Approach names a role for a step, follow the task.
EOF

cp .agent/presets/crew/roles/skeptic.md .agent/presets/relay/roles/second-look.md
cp .agent/presets/crew/roles/typist.md .agent/presets/relay/roles/hands.md

commit 30 "Set up coop for the tally playground

Two presets (crew, relay) cover every role mode, and the loop runs every stage, all on small
models so a run stays cheap."

# ---- done: Create the counter store --------------------------------------------------------

store=$(add "Create the counter store" \
	'The project needs somewhere to keep named counters. Nothing stores them yet.' \
	'counters.json holds the counters; tally/counters.py loads, saves and validates them; ./check passes and includes a test for a bad value.' \
	'A JSON object of name to whole number, written sorted so a diff shows only what changed. validate() returns a list of problems instead of raising, so the check can print them all.' \
	--subtask 'Write tally/counters.py with load, save and validate' \
	--subtask 'Add counters.json with the first counters' \
	--subtask 'Add ./check and a test for a negative value' \
	--label counters)
coop tasks claim "$store" >/dev/null

mkdir -p tally tests
printf '"""tally: named counters kept in counters.json."""\n' >tally/__init__.py
cat >tally/counters.py <<'EOF'
"""Named counters, kept in counters.json at the project root."""

import json
from pathlib import Path

STORE = Path(__file__).resolve().parent.parent / "counters.json"


def load(path=STORE):
    """Read every counter as a dict of name to value."""
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def save(counters, path=STORE):
    """Write the counters back, sorted, so a diff shows only what changed."""
    Path(path).write_text(json.dumps(counters, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def validate(counters):
    """Return the problems in a counters dict: each value must be a whole number, zero or more."""
    if not isinstance(counters, dict):
        return ["the file must hold one JSON object"]
    problems = []
    for name, value in sorted(counters.items()):
        if isinstance(value, bool) or not isinstance(value, int):
            problems.append(f"{name}: {value!r} is not a whole number")
        elif value < 0:
            problems.append(f"{name}: {value} is below zero")
    return problems
EOF
cat >tally/__main__.py <<'EOF'
"""Usage: python3 -m tally check"""

import sys

from tally import counters


def main(argv):
    if argv == ["check"]:
        problems = counters.validate(counters.load())
        for problem in problems:
            print(f"counters.json: {problem}", file=sys.stderr)
        return 1 if problems else 0
    print(__doc__.strip(), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
EOF
cat >tests/test_store.py <<'EOF'
import tempfile
import unittest
from pathlib import Path

from tally import counters


class StoreTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.path = Path(self.dir.name) / "counters.json"
        counters.save({"visits": 2}, self.path)

    def tearDown(self):
        self.dir.cleanup()

    def test_round_trip(self):
        self.assertEqual(counters.load(self.path), {"visits": 2})


class ValidateTest(unittest.TestCase):
    def test_good_counters(self):
        self.assertEqual(counters.validate({"a": 0, "b": 12}), [])

    def test_bad_values(self):
        self.assertEqual(
            counters.validate({"a": -1, "b": "x", "c": True}),
            ["a: -1 is below zero", "b: 'x' is not a whole number", "c: True is not a whole number"],
        )

    def test_not_an_object(self):
        self.assertEqual(counters.validate([1]), ["the file must hold one JSON object"])
EOF
printf '{\n  "coffees": 4,\n  "visits": 12\n}\n' >counters.json
cat >check <<'EOF'
#!/bin/bash
# The project's one check. Agents run it before each commit, and coop fork merge runs it in the
# box. Each step pauses for a second on purpose, so a window watching the check sees it move.
set -euo pipefail
cd "$(dirname "$0")"

step() { echo "==> $1"; sleep 1; }

step "Compile"
python3 -m compileall -q tally tests
step "Counters file"
python3 -m tally check
step "Unit tests"
python3 -m unittest discover -s tests 2>&1
echo "✓ All checks passed"
EOF
chmod +x check
./check >/dev/null
commit 28 "Store named counters in counters.json

One JSON object keeps the counters readable in a diff. validate() lists every bad value, so
./check reports them all at once." "$store"
tick "$store" all
state "$store" "Create the counter store" complete \
	'counters.json, tally/counters.py and ./check landed, with tests for a bad value and a non-object file.' \
	none 'save() sorts the keys, so never hand-order counters.json.'
note "$store" "JSON, not SQLite" 'One small file stays readable in a diff; nothing writes concurrently yet.'
coop tasks "done" "$store" >/dev/null

# ---- done: Add the bump command ------------------------------------------------------------

bump=$(add "Add the bump command" \
	'Counters can only change by editing counters.json by hand.' \
	'python3 -m tally bump <name> [by] adds to a counter and creates a missing one at zero; a step below 1 is refused without changing the file; tests cover both.' \
	'Add bump() to tally/counters.py and the bump command to tally/__main__.py.' \
	--subtask 'Add bump() with a refusal below 1' \
	--subtask 'Add the bump command to python3 -m tally' \
	--subtask 'Test a bump, a new counter, and a refused step' \
	--label counters)
coop tasks claim "$bump" >/dev/null

cat >>tally/counters.py <<'EOF'


def bump(name, by=1, path=STORE):
    """Add `by` to one counter, creating it at zero, and return the new value."""
    if by < 1:
        raise ValueError("a bump adds at least 1")
    counters = load(path)
    counters[name] = counters.get(name, 0) + by
    save(counters, path)
    return counters[name]
EOF
cat >tally/__main__.py <<'EOF'
"""Usage: python3 -m tally <bump <name> [by] | check>"""

import sys

from tally import counters


def main(argv):
    try:
        if argv[:1] == ["bump"] and len(argv) in (2, 3):
            by = int(argv[2]) if len(argv) == 3 else 1
            print(f"{argv[1]} = {counters.bump(argv[1], by)}")
            return 0
    except ValueError as err:
        print(f"tally: {err}", file=sys.stderr)
        return 1
    if argv == ["check"]:
        problems = counters.validate(counters.load())
        for problem in problems:
            print(f"counters.json: {problem}", file=sys.stderr)
        return 1 if problems else 0
    print(__doc__.strip(), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
EOF
python3 - <<'PY'
from pathlib import Path

test = Path("tests/test_store.py")
test.write_text(test.read_text().replace('''        self.assertEqual(counters.load(self.path), {"visits": 2})
''', '''        self.assertEqual(counters.load(self.path), {"visits": 2})

    def test_bump_adds_and_creates(self):
        self.assertEqual(counters.bump("visits", 3, self.path), 5)
        self.assertEqual(counters.bump("naps", path=self.path), 1)

    def test_bump_refuses_zero(self):
        with self.assertRaises(ValueError):
            counters.bump("visits", 0, self.path)
        self.assertEqual(counters.load(self.path), {"visits": 2})
''', 1))
PY
python3 -m tally bump visits >/dev/null
./check >/dev/null
commit 27 "Add python3 -m tally bump

Plain argument matching instead of argparse: two commands do not need a parser. A refused step
leaves counters.json untouched." "$bump"
tick "$bump" all
state "$bump" "Add the bump command" complete \
	'bump() and the bump command landed; visits bumped once to prove it.' \
	none 'A refused step must raise before save(), or the file changes anyway.'
note "$bump" "No argparse" 'Two commands match argv directly; switch to argparse if a command grows options.'
coop tasks "done" "$bump" >/dev/null

git init -q --bare "$origin"
git remote add origin "$origin"
git push -q -u origin main

# ---- done: Write the first haiku -----------------------------------------------------------

haiku=$(add "Write the first haiku" \
	'The poems folder is empty; a later task counts the words in it.' \
	'poems/first-coffee.md holds one haiku with 5-7-5 syllables.' \
	'One file per poem: a heading, then three lines.' \
	--subtask 'Write poems/first-coffee.md' \
	--subtask 'Count the syllables of each line' \
	--label poems)
coop tasks claim "$haiku" >/dev/null
mkdir -p poems
cat >poems/first-coffee.md <<'EOF'
# First coffee

steam curls from the cup
the counter ticks up by one
morning has begun
EOF
commit 6 "Add a first haiku about coffee" "$haiku"
tick "$haiku" all
state "$haiku" "Write the first haiku" complete 'poems/first-coffee.md written; 5-7-5 checked.' none —
note "$haiku" "Syllables" 'steam curls from the cup: 5' 'the counter ticks up by one: 7' 'morning has begun: 5'
coop tasks "done" "$haiku" >/dev/null

# ---- done: Add the list command ------------------------------------------------------------

list=$(add "Add the list command" \
	'There is no way to see all counters without opening counters.json.' \
	'python3 -m tally list prints one counter per line, sorted by name, numbers aligned; an empty file prints "no counters yet"; tests cover both.' \
	'format_rows() in tally/__main__.py returns the lines, so tests need no captured output.' \
	--subtask 'Add format_rows() and the list command' \
	--subtask 'Test the aligned and the empty case' \
	--label counters)
coop tasks claim "$list" >/dev/null
cat >tally/__main__.py <<'EOF'
"""Usage: python3 -m tally <list | bump <name> [by] | check>"""

import sys

from tally import counters


def format_rows(values):
    """One line per counter, names padded so the numbers line up."""
    if not values:
        return ["no counters yet"]
    width = max(len(name) for name in values)
    return [f"{name.ljust(width)}  {values[name]}" for name in sorted(values)]


def main(argv):
    if argv == ["list"]:
        print("\n".join(format_rows(counters.load())))
        return 0
    try:
        if argv[:1] == ["bump"] and len(argv) in (2, 3):
            by = int(argv[2]) if len(argv) == 3 else 1
            print(f"{argv[1]} = {counters.bump(argv[1], by)}")
            return 0
    except ValueError as err:
        print(f"tally: {err}", file=sys.stderr)
        return 1
    if argv == ["check"]:
        problems = counters.validate(counters.load())
        for problem in problems:
            print(f"counters.json: {problem}", file=sys.stderr)
        return 1 if problems else 0
    print(__doc__.strip(), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
EOF
cat >tests/test_cli.py <<'EOF'
import unittest

from tally.__main__ import format_rows


class FormatRowsTest(unittest.TestCase):
    def test_aligned_and_sorted(self):
        self.assertEqual(format_rows({"visits": 13, "coffees": 4}), ["coffees  4", "visits   13"])

    def test_empty(self):
        self.assertEqual(format_rows({}), ["no counters yet"])
EOF
commit 5 "Add python3 -m tally list" "$list"
mkdir -p "$(path "$list")/artifacts"
./check >"$(path "$list")/artifacts/check.log" 2>&1
tick "$list" all
state "$list" "Add the list command" complete \
	'format_rows() and the list command landed; ./check output saved in artifacts/check.log.' none —
note "$list" "Rows" 'format_rows() returns lines instead of printing, so the tests need no captured stdout.'
coop tasks "done" "$list" >/dev/null

# ---- in progress ---------------------------------------------------------------------------

drop=$(add "Add a drop command" \
	'Counters only go up. Undoing a mistaken bump means editing counters.json by hand.' \
	'python3 -m tally drop <name> [by] subtracts from a counter. It refuses to go below zero or to drop a counter that does not exist, and leaves the file unchanged when it refuses. Tests cover each refusal.' \
	'Mirror bump(): add drop() to tally/counters.py, raising ValueError on a refusal, and a drop command in tally/__main__.py that prints the reason and exits 1.' \
	--subtask 'Settle the command name and its refusals' \
	--subtask 'Add drop() to tally/counters.py' \
	--subtask 'Add the drop command to python3 -m tally' \
	--subtask 'Test a drop, a drop below zero, and an unknown counter' \
	--label counters)
coop tasks claim "$drop" >/dev/null
tick "$drop" 1
state "$drop" "Add a drop command" 'in progress — the API is settled, no code yet' \
	'Named the command drop and chose its two refusals; see log.md.' \
	'Add drop() to tally/counters.py beside bump().' \
	'save() rewrites the whole file: check both refusals before calling it.'
note "$drop" "API" 'Named it drop: the command words stay short (list, bump, drop).' \
	'A drop below zero is refused, not clamped: a silent clamp hides a mistake.'

history=$(add "Record every bump in a history file" \
	'Nobody can tell when a counter changed or by how much.' \
	'Each bump appends one line to history.jsonl (time, name, step, new value); python3 -m tally history <name> prints that counter'"'"'s changes, oldest first; tests cover an empty and a missing history file.' \
	'See spec.md.' \
	--subtask 'Write spec.md' \
	--subtask 'Pick the file format' \
	--subtask 'Append one line per bump in bump()' \
	--subtask 'Add python3 -m tally history <name>' \
	--subtask 'Test an empty and a missing history file' \
	--label counters)
coop tasks claim "$history" >/dev/null
cat >"$(path "$history")/spec.md" <<'EOF'
# Spec — Record every bump in a history file

## Format

`history.jsonl` at the project root, one JSON object per line, appended and never rewritten:

    {"at": "2026-12-11T14:02:09Z", "name": "visits", "by": 1, "value": 14}

JSON lines, not one JSON array: an append never has to read or rewrite the file, so a crash
mid-write can lose at most the last line.

## Changes

1. `tally/counters.py`: `bump()` appends its line after `save()` succeeds. A refused bump writes
   nothing. The history path defaults beside `STORE` and is a parameter, so tests use a temp dir.
2. `tally/__main__.py`: `history <name>` prints `at  by  value` rows for that counter, oldest
   first; a missing file or a counter with no lines prints "no history for <name>".

## Not doing

- Rotating or trimming the file: it grows by one short line per bump.
- Recording `drop` (another task); it should append the same shape with a negative `by`.
EOF
tick "$history" 2
state "$history" "Record every bump in a history file" 'in progress — design done, no code yet' \
	'spec.md written; format chosen: JSON lines in history.jsonl.' \
	'Append one line per bump in bump() in tally/counters.py.' \
	'Tests must point the history file at a temp dir, as the store tests do.'
note "$history" "Format" 'JSON lines over a JSON array: appending never rewrites the file.'

# ---- blocked -------------------------------------------------------------------------------

storage=$(add "Choose how counters are stored" \
	'counters.json is one file that every command rewrites. Two commands at the same moment could lose a bump.' \
	'The storage choice is recorded in decision.md and tally/counters.py matches it; ./check passes.' \
	'Wait for the decision, then change tally/counters.py only.' \
	--subtask 'Get a decision on the storage format' \
	--subtask 'Change tally/counters.py to match' \
	--subtask 'Test two bumps in a row' \
	--label counters)
coop tasks claim "$storage" >/dev/null
coop tasks block "$storage" \
	--question 'Should counters stay in one JSON file?' \
	--why 'Every command rewrites counters.json whole, so two bumps at the same moment can lose one. Fixing that changes the file layout, which is hard to undo once other tools read it.' \
	--option 'A — Keep one JSON file and lock it: no format change; a lock file appears beside it.' \
	--option 'B — SQLite: safe under concurrent writes; the counters are no longer readable in a diff.' \
	--option 'C — One file per counter: no lock needed; counters.json goes away.' \
	--recommendation 'A — the counters stay readable and nothing else has to change.' >/dev/null
# Two more questions in the same decision.md, each its own "# Decision:" section; the second gets
# its answer now, so the task waits on two of three.
cat >>"$(path "$storage")/decision.md" <<'EOF'

# Decision: Should a bump that loses the race retry?

**Why it is blocked:** With a lock, a second bump either waits or fails, and scripts that call tally see the difference.

**Options:**

- A — Wait up to a second for the lock, then fail.
- B — Fail at once with a clear message.

**Recommendation:** A — a script that bumps twice in a row keeps working.

---

**Resolution:** <!-- Human: write your answer here, or use coop tasks unblock. -->

# Decision: Keep counters.json sorted by name?

**Why it is blocked:** Sorting makes diffs stable, but reorders the file once for anyone who reads it by line.

**Options:**

- A — Sort by name on every save.
- B — Keep the order counters were added in.

**Recommendation:** A — diffs stay small after the one reorder.

---

**Resolution:** <!-- Human: write your answer here, or use coop tasks unblock. -->
EOF
coop tasks unblock "$storage" --question 2 'A — wait up to a second, then fail.' >/dev/null

mascot=$(add "Pick a mascot for the README" \
	'The README has no picture. A small ASCII mascot would make it friendlier.' \
	'The README opens with the chosen mascot as ASCII art, at most 8 lines tall.' \
	'Draw the mascot a person picks; never choose one yourself.' \
	--subtask 'Get the mascot choice' \
	--subtask 'Draw it at the top of README.md' \
	--label docs)
coop tasks block "$mascot" \
	--question 'Which mascot should the README show?' \
	--why 'A mascot is a matter of taste, so an agent should not pick it.' \
	--option 'A — An owl: watchful, counts at night.' \
	--option 'B — An abacus: plainly about counting.' \
	--option 'C — A cat: no reason, people like cats.' \
	--recommendation 'B — it says what the project does.' >/dev/null

# ---- todo ----------------------------------------------------------------------------------

add "Bump the coffee counter by 3" \
	'Three more coffees were had and nobody counted them.' \
	'counters.json shows coffees raised by exactly 3 from its value before the task, and ./check passes.' \
	'Run python3 -m tally bump coffees 3. Do not edit counters.json by hand.' \
	--subtask 'Bump coffees by 3 with the command' \
	--subtask 'Run ./check' \
	--priority high --label counters >/dev/null

add "Add a fizzbuzz module" \
	'A classic exercise, here to give the delegate role a small, fully specified job.' \
	'tally/fizzbuzz.py has fizzbuzz(n), which returns n strings for 1..n: "Fizz" for multiples of 3, "Buzz" for multiples of 5, "FizzBuzz" for both, otherwise the number. fizzbuzz(0) is []; a negative n raises ValueError; tests cover all of these.' \
	'Hand the module and its tests to the delegate role with the exact rules above, review its diff, then run ./check.' \
	--subtask 'Write tally/fizzbuzz.py' \
	--subtask 'Test the first 15 values, 0, and a negative n' \
	--subtask 'Run ./check' \
	--label code >/dev/null

rain=$(add "Write a haiku about rain" \
	'poems/ holds one haiku. The word-count task needs a second.' \
	'poems/rain.md holds one haiku with 5-7-5 syllables, in the same shape as poems/first-coffee.md.' \
	'Write it, then ask the consult role to check the syllable count before committing.' \
	--subtask 'Write poems/rain.md' \
	--subtask 'Have the consult role check the syllables' \
	--subtask 'Run ./check' \
	--label poems)

words=$(add "Count the words in all poems" \
	'Nobody knows how many words the poems hold.' \
	'python3 -m tally words counts the words in every poems/*.md file, skipping each # heading line, stores the total in the poem_words counter and prints it; a test covers a temp folder with two poems.' \
	'Add tally/words.py with count_words(folder) and the words command. This task waits for the rain haiku, so the count includes it.' \
	--subtask 'Add count_words() in tally/words.py' \
	--subtask 'Add the words command' \
	--subtask 'Test a temp folder with two poems' \
	--subtask 'Run the command once so poem_words is stored' \
	--label poems)
frontmatter "$words" "waits_on: $rain"

add "Add five tiny text helpers" \
	'A task with many small steps, so a window can show the checklist filling in one item at a time.' \
	'tally/text.py has shout, whisper, reverse, count_vowels and title_case, each with a test; ./check passes.' \
	'Add one helper and its test per subtask, and tick that subtask in task.md as soon as its test passes, before starting the next. Commit once at the end.' \
	--subtask 'shout(s): upper case with "!" added' \
	--subtask 'whisper(s): lower case with "..." added' \
	--subtask 'reverse(s): the characters in reverse order' \
	--subtask 'count_vowels(s): how many of a, e, i, o, u, in either case' \
	--subtask 'title_case(s): each word capitalized' \
	--subtask 'Run ./check' \
	--label code >/dev/null

add "Add a ticking counter" \
	'A slow task on purpose: it keeps a box busy for about half a minute, so a person can watch a running box and its counter change.' \
	'python3 -m tally tick <name> <seconds> bumps the counter once per second for that many seconds, printing each value. It was run once as python3 -m tally tick ticks 30, and counters.json shows ticks at 30 or more.' \
	'Loop over bump() with time.sleep(1). Test it with the sleep replaced, so the tests stay fast.' \
	--subtask 'Add the tick command' \
	--subtask 'Test it without sleeping' \
	--subtask 'Run python3 -m tally tick ticks 30' \
	--subtask 'Run ./check' \
	--label counters >/dev/null

add "Ask a person to name the next counter" \
	'This task exists to show a decision appearing while a loop runs.' \
	'The task was blocked with three counter names to choose from; after a person answered, the chosen counter exists at 0 in counters.json.' \
	'On the first attempt do not choose: block the task with three options (A — steps, B — books, C — plants) and a recommendation. Once it returns with an answer, add the chosen counter at 0 with tally.counters.load and save, then run ./check.' \
	--subtask 'Block with three names and a recommendation' \
	--subtask 'Add the chosen counter at 0' \
	--subtask 'Run ./check' \
	--label docs >/dev/null

add "Draw a bar for each counter" \
	'Numbers alone make counters hard to compare at a glance.' \
	'python3 -m tally bars prints each counter with a bar of # characters, scaled so the largest counter has 20; a counter at 0 shows an empty bar; tests cover the scaling and the all-zero case.' \
	'Hand bars() and the bars command in tally/__main__.py to the delegate role, then review its diff.' \
	--subtask 'Add bars() and the bars command' \
	--subtask 'Test the scaling and the all-zero case' \
	--subtask 'Run ./check' \
	--priority low --label code >/dev/null

later=$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc) + d.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:00Z"))')
add "Roll the daily counter over" \
	'A task that cannot start yet, to show a waiting task. It becomes ready an hour after the playground was made.' \
	'python3 -m tally rollover moves today into yesterday and sets today to 0, creating either one when it is missing; a test covers both.' \
	'Add rollover() to tally/counters.py and the rollover command.' \
	--subtask 'Add rollover()' \
	--subtask 'Add the command and a test' \
	--subtask 'Run ./check' \
	--not-before "$later" --label counters >/dev/null

# ---- backlog -------------------------------------------------------------------------------

coop backlog add "Show the counters on a web page" \
	--context 'A page that lists the counters and refreshes itself would make the playground easier to watch.' \
	--acceptance 'Needs a decision on the server and its port first; coop must publish the port (serve.ports in .agent/project.yaml).' \
	--approach 'Python http.server on port 8000, reading counters.json on each request.' \
	--label web >/dev/null

coop backlog add "Sync counters between two machines" \
	--context 'Counters live in one checkout only.' \
	--acceptance 'Needs a design first: how to merge two counters.json files that both changed.' \
	--approach 'Undecided. One idea: replay history.jsonl lines instead of copying the file.' \
	--label counters >/dev/null

coop tasks lint >/dev/null
summary "Playground ready: "
