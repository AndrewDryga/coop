---
name: init-plan-runs-on-a-mirror
description: coop init --plan runs the real setup on a mirror of the project and reports the difference; what the mirror holds, why a recording dry run was rejected, what the digest binds, and what --apply checks afterwards
subsystem: cli
sources: [internal/cli/init_plan.go, internal/cli/init_cmd.go, internal/scaffold/mirror.go, internal/scaffold/scaffold.go, internal/cli/init_plan_test.go]
updated: 2026-12-13
---

`coop init --plan --json` shows what setup would change, for a program that shows it to a person
first (the desktop app, a setup agent). `--apply <digest> --json` makes those changes.
`--check --json` reports Git, the container runtime and the image, and is unrelated to the mirror.

**Why a mirror.** Setup's later steps read what its earlier steps wrote: the skills source decides
the links, `Stock` reads the `AGENTS.md` just written, subproject registration re-reads
`project.yaml`. A dry run that only recorded writes would have to fake each of those reads and
would drift from the real code. So the plan copies what setup reads into a temporary folder
(`scaffold.Mirror`), runs the same `scaffoldProject` there, and compares the folder before and
after (`scaffold.Tree`). `TestInitPlanMatchesInit` holds the two together: for each fixture the
planned paths must equal what a plain `coop init` changed, and applying must leave the same tree.

**What the mirror holds.** The project folder's own files and links; the folders Coop and the
agents own (`.agent`, `.githooks`, and each agent's folders from its `Scaffold()` spec), whole,
except a task queue's task folders and `tmp`; and from every other folder only what a detector
reads (a member's `.agent`, and one level down the Dockerfiles, Compose files and `*.tf`). Links
are recreated and never followed, FIFOs and devices are left out, and a file over 1 MiB becomes an
empty file of the same size, so every reader refuses it as it would the real one. A new detector
that reads another file must add that file to `Mirror`, or the plan and `coop init` disagree and
the fixture test fails.

**What the mirror leaves out and adds.** The root's `.git` is never copied, whatever its kind:
in a worktree or a submodule it is a file that names the real repository, and a copy would send
the preview's Git commands there. A link at the root, or in an owned folder, is recreated, and
the file it names is copied too when it is inside the project, because setup's readers follow
such a link. An ordinary folder below the root is created only when something in it is copied.
The copy stops at 20,000 entries or 256 MiB; the walk stops at 2,000,000 entries looked at.

**Git.** The mirror gets `git init --template=` and the project's `core.hooksPath`, since that
value decides whether setup points Git at `.githooks`. A changed value is reported as an effect,
not a file change. The settings stub `mcp.json` is outside the project and is an effect too.

**The digest** covers the folder, the choices (stack, detected languages, agents, services,
`--git-init`), every change with the file's sum before and after, the effects and the open
questions. `--apply` works the plan out again and compares: a different digest writes nothing,
exits 1 and prints the new plan under `"stale": true`. The caller must pass the same options to
`--apply` as to `--plan`; the digest cannot rebuild them.

**After applying**, `initDifferences` checks that every planned path holds the planned kind,
permissions and sum, because the plan ran on a copy. `unplanned` compares what setup's folders
held before and after and adds every changed path the plan did not show. A difference exits 1
with the paths listed.
Every write is create-only, so an apply stopped halfway is finished by planning and applying again.

**Not a Git repository.** The plan returns `ready: false` with one question and no changes.
Only `--git-init` answers it, and then `git init` runs at apply time, never during the plan. `--apply` on a
plan that is not ready writes nothing and returns the plan with `stale: false`.

## Changelog
- 2026-12-13: written with the feature.
- 2026-12-13: after review: `.git` skipped, link targets copied, limits split, unplanned changes reported.
