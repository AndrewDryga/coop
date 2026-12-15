# Evaluate a coding agent on a bug from your project

Pick a bug you've already fixed. Give the agent the broken code and the original bug report. Keep
the regression test in a separate folder as the verifier, where the agent can't read or change it.
`coop eval` runs the verifier on the agent's finished work. The
[overview](https://coop.dryga.com/docs.html#evals) shows each command's output.

## Catch a regression the project tests miss

Our example CSV importer stores amounts in cents. Its `summary` command prints `2 130` for two
entries totaling $1.30. A script that reads that output expects an integer in the second column.

We changed one line of the reference implementation to print dollars, and the output became
`2 1.30`. All four project tests still passed, because they check only the stored entries. The
verifier also runs the CLI, and it rejected the change with `ledger: summary regressed`.
[Importer and tests](../examples/evals/maintenance/verifiers/ledger/oracle/) ·
[Verifier](../examples/evals/maintenance/verifiers/ledger/verify.py)

Write your verifier the same way. Start with the behavior someone relies on: the output a script
parses, the rows left after a failed import, or the result of retrying a request. Before you spend
any model credits, check that the broken version fails and the known fix passes.

## Try a bug from your own project

Create a starter suite:

```bash
coop eval init ./evals/my-suite
```

The new `suite.yaml` has one case. Without its comments:

```yaml
version: 1
name: my-suite
runner: agent

cases:
  - id: greeting
    instruction: "Create greeting.txt containing exactly: hello"
    files: ./files/greeting
    verifier: ./verifiers/greeting
    timeout: 10m
```

Copy the broken code and sample input into `files/greeting/`, and replace the `instruction` with
the bug report. Put the regression check in `verifiers/greeting/verify.sh`. A verifier exits `0`
when the work passes and `1` when it doesn't. For the sample case:

```bash
#!/bin/sh
test -f greeting.txt || exit 1
test "$(cat greeting.txt)" = "hello" || exit 1
```

The agent receives the files and the instruction, and never the verifier.

To compare Claude Code and Codex, start with a dry run of the same case for both:

```bash
coop eval run ./evals/my-suite/suite.yaml \
  claude codex --repeat 3 --timeout 1h --dry-run
```

For one case, that's six trials. The dry run prints the plan and starts nothing. For the real run,
sign in to both providers, add a model to each target and remove `--dry-run`:

```bash
coop login claude
coop login codex
coop eval run ./evals/my-suite/suite.yaml \
  claude:opus codex:gpt-6.1-sol --repeat 3 --timeout 1h
coop eval inspect
```

If both agents fix the bug every time, try the next bug your team has fixed before you switch
agents.

## Try it

1. Start with a dry run of the built-in `core` suite. It starts no container, calls no provider
   and spends nothing:

   ```bash
   coop eval run core codex --timeout 35m --dry-run
   ```

   A dry run checks the plan, not whether your credentials, runtime or image are ready.

2. A real run uses your provider account and may spend credits. Sign in with `coop login codex`.
   You also need a working container runtime and the box image for your co:op version. If the
   image is missing, run `coop build --egress open` from a folder without a project Dockerfile.
   The build may download dependencies. Then run:

   ```bash
   coop eval run core codex --timeout 35m
   coop eval inspect
   ```

3. Change one thing, such as the model, preset, loop recipe or co:op version, and run the same
   suite again. Find the run IDs, then compare them:

   ```bash
   coop eval runs        # the 10 newest runs
   coop eval runs --all  # every run
   coop eval compare <before-id> <after-id>
   ```

   The first ID is the baseline, even if that run is the newer one. `inspect` and `compare` print
   a short configuration fingerprint with each target or preset. That fingerprint changes when the
   preset, the loop recipe or the co:op build changes.

`coop help eval run` lists every option, including these:

| Flag | What it does |
|---|---|
| `--timeout 35m` | Required for a real run. Limits the whole command from the moment it starts. At the limit, preparation, trials and grading stop, though cleanup and saving the final record may finish afterward. It limits time, not spending. |
| `--repeat 3` | Runs each case three times. |
| `--jobs 2` | Runs up to two trials at once. |

Each case also has its own timeout in `suite.yaml`. A larger `--timeout` doesn't raise it, and
co:op refuses a `--timeout` shorter than the longest case timeout. More configurations or repeats
mean more paid work.

To see the net change in lines of code, install `cloc`. Without it, grading still works and
`Net code` reads `not measured`.

## Choose what to evaluate

- `core` has three small coding tasks for one agent. Each verifier rejects a plausible wrong
  answer, such as deleting a failing check. Choose a target such as `codex:gpt-6.1-sol/xhigh`.
- `queue` runs the real `coop loop` over ten queued tasks, final review included. Use it to
  compare presets or loop recipes. Each trial works through its tasks in order and can take
  hours. For example, `coop eval run queue frontier --timeout 2h` uses your `frontier` preset.
  Add `--loop-config .agent/loop.yaml` to test your project's loop recipe.
- For a [custom suite](#try-a-bug-from-your-own-project), the generated
  `verifiers/greeting/README.md` explains grading, and `suite.yaml` includes a loop example.
- [`examples/evals/maintenance/`](../examples/evals/maintenance/) is an example custom suite with
  three loop cases, for shell, Python and Node. It isn't an official benchmark, and
  `coop eval ls` doesn't list it as a starter.

Each target or preset after the suite is a separate configuration, not a fallback. Presets need
a loop suite such as `queue`. `core` and other single-agent suites accept targets only. This dry
run plans two configurations:

```bash
coop eval run core codex:gpt-6.1-sol codex:gpt-6.1-sol/xhigh \
  --timeout 70m --dry-run
```

## Runtime profiles for custom agent cases

For an agent case that needs its own tools, use a runtime profile: a folder with a project
Dockerfile that you review and build into an image for that case. Add these four fields to the
case:

```yaml
runtime:
  profile: /absolute/path/to/clean-profile
  workdir: /app
  agent_timeout: 15m
  verifier_timeout: 15m
```

The case's `timeout` must cover `agent_timeout` plus `verifier_timeout`, with time left for
preparation. The verifier runs in `/app` too, so it reads the agent's work from its working
directory, not `/workspace`. Loop suites don't support runtime profiles.

Keep the profile outside the suite and outside co:op's evaluation records
(`~/.local/state/coop/eval` by default). The profile:

- must contain no `.git`, symlinks or special files
- has a project Dockerfile, `.agent/Dockerfile` by default, that must be based on co:op's client
  image
- can't add project environment variables, services, published ports or extra network access

Review the files used to build the profile, then build it before you start the evaluation:

```bash
cd /absolute/path/to/clean-profile
coop build --egress filtered
```

An evaluation never builds a profile. The build uses ordinary Docker networking, not the filtered
network the agent gets.

Profile cases always use the `coop-adapted-offline-profile-v1` protocol, which fixes these
settings:

| Setting | Value |
|---|---|
| Working directory | `/app` |
| CPU | 1 |
| Memory | 2 GiB |
| PIDs | 128 |
| Storage | declared as 10 GiB, but co:op doesn't enforce the quota or measure usage |
| Agent network | filtered, with only the core endpoints co:op maintains for the agent's provider |
| Verifier | the same image ID, with no network or credentials |

These settings are co:op's own and don't reproduce the conditions of an official benchmark. Leave
out cases that depend on a disk quota or on running out of disk space.

Before any trial starts, co:op saves a private copy of the profile and records its digest, image
and platform. Saving the copy doesn't approve a build. The original profile must stay available
and unchanged while the agent and the verifier run. If you rebuild a different image after
preparation, co:op refuses to start the agent.

The saved profile counts toward the suite's 2 GiB and 200,000-entry limit. A dry run doesn't look
up the image, so the `Workload` fingerprint it prints isn't final.

## Understand a result

`coop eval inspect` shows the latest run, or an older one if you add its run ID. `Passed` and
`Graded` are out of every trial the run requested. `Trials needing attention` shows why each
trial didn't pass, and the last lines say where the saved JSON records and work are.
`coop help eval inspect` explains every status.

| Result | Meaning |
|---|---|
| `failed` | The verifier rejected the work. |
| `error` | Execution or grading produced no verdict, for example when the account is over its quota or the verifier exits with a code other than 0 or 1. An `error` doesn't mean the model failed the case. |
| `timed_out` or `pending` | The case or run timeout expired, or the trial never started. Grading is incomplete here too. |

A loop trial starts when its loop launches its first box. If the loop stops before that, for
example because the image is missing or the account isn't signed in, the trial is an `error`, not
a `failed`.

If a provider refuses a sign-in or reports a quota limit, check `coop credentials <agent>` before
you start another paid run. For a timeout, check both the case's timeout in `suite.yaml` and the
run's `--timeout`.

co:op keeps the agent's workspace only when a trial doesn't pass, under `work/` in the run's
records. The verifier grades a separate copy, which co:op deletes afterward. That copy leaves out
symlinks that point outside the workspace and special files. The trial's detail counts them and
lists the first three.

A real run exits 0 when every trial has a grade, even if some failed. If grading is incomplete,
the command exits 1 and still saves the results. A dry run exits 0 after printing the plan.

A run with no final summary is still running or was interrupted. You can inspect it, but you
can't compare or resume it, so trying again is a new paid run. Recorded details may contain
private provider output. Review them before you share them.

### Compare two runs

`coop eval compare` reports a change between two runs only when all of these are true:

- They are two different runs.
- Both have the same workload fingerprint. The plan prints it as `Workload`, and it changes when a
  case's inputs, verifier or timeout change.
- Both ran the same number of repeats.
- Each tested one configuration.

Otherwise `compare` prints each run's results separately and says why. `compare` also checks each
run's trials against its saved plan. A trial with no record counts as pending. If a trial is
recorded twice or isn't in the plan, `compare` refuses the run.

For three cases with three repeats, the `Pass rate, after − before` block reads:

```text
Pass rate, after − before
  Change         +22.2 percentage points
  95% range      -41.8 to +86.2 percentage points
  Pairs graded   9/9 (3 cases × 3 repeats)
```

`Change` is the second run's pass rate minus the first's, in percentage points. `compare` reports
`Change` and its `95% range` only when every trial in both runs passed or failed. `Pairs graded`
shows how many did, with the number of cases and repeats. The `Per case` table has a figure for a
case only when every repeat of that case has a grade in both runs.

The 95% range applies only to the cases you ran and assumes that trials are independent. The
range is the change plus or minus `sqrt(log(40)/(cases*repeats))`, a conservative figure from
Hoeffding's inequality, kept between −100 and +100 percentage points. With three cases and three
repeats, that is ±64 points. A range that includes zero doesn't show that the change helped.

To decide from a comparison, run each case at least three times. With fewer, `compare` prints
`A decision needs at least three repeats per case.` Before the runs, write down how much
improvement would matter and how you'll decide. co:op doesn't store that rule or pick a winner.

A result describes the cases you ran, not a provider in general, and it isn't a public benchmark
ranking. `Net code` helps you review a change, but it isn't a quality score.

### What a trial can reach

Each trial works in a private copy of the case's files, without the source repository's Git
history. The verifier stays hidden from the model and runs afterward in its own container, with no
credentials or network.

Trials run without your MCP servers and `COOP_RUN_ARGS`, because both could change a trial without
co:op recording the change. Sign in with `coop login <agent>` instead of passing credentials in
`COOP_RUN_ARGS`.

co:op also turns off the agent's own web search and fetch tools in every trial, including in
consultations and delegated work that co:op manages. Terminal, file and editing tools stay
available. This is a setting the client follows, not a network block, so it won't stop a model
from making its own authenticated provider requests. Antigravity has no such setting, so its
provider broker refuses the web search request instead. Regular co:op runs keep their web tools.

Before any trial starts, co:op saves private copies of the inputs and verifiers that `suite.yaml`
lists. The run uses those copies, so later edits to the suite can't change its cases or its
workload fingerprint. The copies must fit within 2 GiB and 200,000 entries, or co:op refuses the
run before it calls a provider.
