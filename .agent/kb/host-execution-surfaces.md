---
name: host-execution-surfaces
description: local execution classifications, fork protections and controller-authorized CI publication
subsystem: hostsurface
sources: [internal/hostsurface/hostsurface.go, internal/hostsurface/runs.go, internal/forkspace/hooksfolder.go, internal/loop/report.go, internal/loop/local_runs.go, internal/forkctl/merge.go, internal/forkctl/review.go, internal/forkctl/local_review.go, gui/src/model.rs, internal/forkctl/isolated_candidate.go, internal/cli/checksecrets.go, internal/sessionsvc/review_scan.go, internal/scaffold/stock.go]
updated: 2026-12-24
---

Shared-write boxes can plant metadata that native host tools execute even before a merge,
including new nested Git repositories. co:op hardens its own host Git, not arbitrary native tools.
Optional isolated forks add controlled publication ([[isolated-fork-publication]]). A tree can
carry host execution: a hook fires on the reviewer's next
`git commit`, `.envrc` on `cd`, `.claude/settings.json` hooks on the next Claude session, an MCP
config on the next editor start, `.agent/compose.yml` on the next box start, a CI workflow on push,
the Makefile on `make`. `internal/hostsurface` is the ONE classifier for those paths; every place
that reviews agent work reads it, so a new surface is added there and nowhere else.

Two tiers, decided by the `automatic` result of `Classify`:
- **automatic** — runs without a deliberate command (hooks, `.envrc`, `.gitattributes` filters,
  `.gitmodules`, pre-commit config, `.claude/`, `.codex/`, `.gemini/`, `.grok/` settings and hooks, MCP
  configs, `.agent/` skills, compose, Dockerfile, project/loop config, `.vscode`/`.zed`/`.idea`
  task and settings files, `.github/workflows/`). `PolicyScan` turns these into merge blockers
  (`coop fork merge` refuses without `--force`).
- **deliberate** — runs only when the human runs it (Makefile, justfile, Taskfile). Listed in the
  review brief's "runs on your machine" section, never a blocker, because every repo edits its
  Makefile constantly.

The [Copilot hook locations](https://code.visualstudio.com/docs/agent-customization/hooks)
include JSON directly in `.github/hooks` and the two settings files in `.github/copilot`
at the root. [Antigravity discovery](https://antigravity.google/docs/customization-discovery/)
recognizes `.agents`, `.agent`, `_agents` and `_agent` at each project level.
Its [workspace trust rules](https://antigravity.google/docs/workspace-trust/) cover hooks,
MCP configuration and bundled plugins. Match direct configuration names and files
inside plugin folders before checking for manual build files. Ordinary task and
KB files remain outside these rules. These checks govern review and publication.
A shared checkout needs separate filesystem enforcement.

Each finding's `Reason` is ONE sentence naming when the file runs — "Runs during Git operations.",
"Runs when you use make." — because it is printed under the path in `coop secrets find` and in the
fork review brief, where a clause like "runs on your machine on `git commit`" read as a fragment of
somebody else's sentence. Change the wording here and every consumer follows; the TIER
(`automatic`), not the wording, is what decides whether a merge blocks.

A third group is only TOLD, never a blocker and not in `Classify` at all: `Configured.Runs` (runs.go)
adds a `package.json` whose "scripts" differ (`ScriptsDiffer`; a dependency bump or a lock file is
never listed), `build.rs`, `setup.py`, `lefthook.yml`, `opencode.json`, direct [OpenCode plugins](https://opencode.ai/docs/plugins/), entry files and manifests in
immediate plugin packages, and new or changed shell blocks in [OpenCode commands](https://opencode.ai/docs/commands/),
Cursor hooks and worktree setup, dev container initialization, a Dockerfile or Compose file
in any folder, every file under `Configured.HooksFolder`, and the startup files of build and
package tools (cargo config, rust-toolchain, CMake, `.npmrc`, `.yarnrc.yml`, `.pnpmfile.cjs`,
`bunfig.toml`, `conftest.py`, tox, nox, `.Rprofile`, `Brewfile`, mise, `.tool-versions`, nix).
Three more files are compared like `package.json`: `deno.json` by its "tasks", `pyproject.toml` by
its `[build-system]` table, `go.mod`/`go.work` by their `go` and `toolchain` lines. A row goes in
only when the tool's own documentation says the file runs or names a program on the host. Left out
on that test: `.lfsconfig` (Git LFS reads only URL and fetch keys from it, no program), a
checkout's `sitecustomize.py` and `*.pth` (Python reads them from site directories, not the
project folder), Go's `go.env` (read from GOROOT and the user's config folder), `//go:generate`
and `#cgo` lines (inside ordinary `.go` sources, which every commit touches), and rule cards
(`tools/checkrules` checks that a `check:` command names a real target or test and never runs
it). Agents edit these in ordinary work,
so a row that made a merge wait would be forced through by habit. `TestRunsAddsNoMergeBlocker`
holds that line: a new row that should block goes in `classify`, one that should only be told goes
in `told`.

Every row also has a `When`: the short fixed name of what runs the file ("Git hook", "make", "npm
scripts", "CI workflow"). `Finding.Row` prints `path — When` under `hostsurface.RunsHeading`.
`Runs` reads a `package.json` only through the caller's `Content` reader (`Between` builds one
from two revisions and `forkspace.BlobAt`); with a nil reader it is never listed, and one that
cannot be read is listed. `forkspace.HooksFolder` is the effective `core.hooksPath` as a folder in
the repository: the repository's own config first, read as a copy of its bytes with no include
followed, then the person's global config. hostsurface cannot read it itself (it imports only
gitdiff), so each caller fills `Configured.HooksFolder`.

`package.json` is deliberately NOT a path surface in `Classify`: `PolicyScan` keeps the content check that flags
only a NEW lifecycle script (`postinstall` etc.), so a version bump does not block a merge.
A deletion (`D` status) never counts — removing a hook cannot run anything.

Isolated publication scans every incoming immutable tree, not only the final diff. It retains
these path/content risk checks, denies changed gitlinks/.gitmodules, and offers no force bypass.

Controller-authorized session publication uses `PublicationBlocker`, which permits CI-only
edits while preserving every local automatic surface. It still scans the workflow bytes for
credentials and checks hidden files and package lifecycle changes. A hook nested under workflows
is classified before CI and remains blocked. The controller's exact-candidate publication grant
is the authority; ordinary task CI edits need no separate human review. Local fork protections
keep using `Classify` unchanged.

The consumers:
- `coop fork review` prints all findings, the told-only ones included (`forkRuns`), and its JSON
  carries each with `when`; `coop fork merge` blocks on the automatic ones and lists every finding
  as a `path — When` row between its header and its question (`noteRuns`). The batch merge
  (`--all`) and an isolated fork's publication print no rows.
- `reviewLocalFiles` reads fork status once, through observation for isolated forks. Staged
  and working copies use `Runs` with the fork's hooks folder. The parent names project inputs.
  `attention.local` remains separate from committed findings, file counts and blockers.
  Ignored directories stay folded. A partial comparison sets `attention.local_truncated`
  independently of the dirty file display limit. `parse_review_json` keeps the two lists apart.
- `coop loop` prints the rows for one task's commits under its completion line (`printTaskRuns`)
  and for the run's whole range in the closing summary (`printRunsOnHost`). Both read a commit
  range the loop already has with one `git diff --name-status`. The closing report separately
  compares two bounded status snapshots, once per run. Git's porcelain v2 names the staged
  and HEAD blobs even when they differ from the working file. Only content-dependent rows
  need a batch blob reader. Ignored directories stay folded. Reaching a bound or losing a read
  adds an incomplete notice. This report never changes the protected gate audit.
  The closing summary is reached only by a
  run that gets to its final verdict, and no test drives `Run` that far: the per-task rows are the
  ones a run-level test covers (`TestLoopWarnsAboutBulkInACompletedTask`).
- `coop secrets find` reports the working tree's changed surfaces (staged, unstaged, untracked),
  including the Dockerfile and compose files HEAD's project.yaml names (`forkctl.ProjectInputs`,
  the reader fork review and merge use; never the working tree's copy, which is listed itself),
  under `Review files that run commands`, AFTER its verdict; it never changes the exit code, which
  stays the secret scan's. The default uses `Findings` to keep the configured-file list compact.
  `--include-ignored` uses `Runs` with the effective hook folder. Compare the index and the
  working copy separately against HEAD, using the scan size limit. A working file restored
  after staging cannot hide an install script. The scan adds the Git-ignored files the box can see
  (`boxWritableIgnored`: the full walk less commit candidates and shadowed files), which `git
  status` never reports, such as `.claude/settings.local.json`. A file whose bytes (or link
  target) are exactly what this co:op's init writes at that path (`scaffold.Stock`: templates, the hook and gate for every language choice,
  project/Compose files for every service choice, the Dockerfile for the current .tool-versions,
  init's links) is counted in one line instead of listed: a fresh project's sixteen setup files
  buried its secret result. One changed byte lists it again; fork review/merge keep listing all.
- Session review refuses local execution and content findings before retaining the exact
  candidate for controller-authorized publication.

## Changelog
- 2026-12-24 — Show plugin manifests and shell-bearing OpenCode commands in the run summary.
  Manual invocation and startup have separate labels. The informational rows leave
  publication and merge decisions unchanged.

- 2026-12-23 — Include repository Copilot hooks and Antigravity startup files in fork and controller checks.

- 2026-12-23 — include Cursor setup, dev container initialization and OpenCode plugins in
  `Runs`. These notices leave merge permissions and checkout behavior unchanged.
- 2026-12-23 — Shared local comparisons between fork review and the full scan. Checked both fork kinds, quiet dependency bumps and explicit partial results.

- 2026-12-23 — Full local scans also explain build and install changes. Default scans retain
  their previous list and neither list affects the secret scan result.

- 2026-12-23 — The closing summary lists uncommitted edits separately. The per-task list still reads commits alone.
- 2026-12-23: `told` got the startup files of cargo, rustup, CMake, npm, yarn, pnpm, bun, deno,
  pytest, pip (pyproject build backend), tox, nox, R, Homebrew, mise, asdf, nix and the Go
  toolchain lines, each checked against the tool's documentation; the card lists what was left out
  and why. `Classify` is unchanged, so no merge waits for any of them.
- 2026-12-23: every row got a `When` name; `Runs` adds the told-only files (package.json scripts,
  build.rs, setup.py, lefthook, opencode.json, any Dockerfile or Compose file, the
  `core.hooksPath` folder); fork merge and the loop print `path — When` rows, and the review JSON
  carries `when`. `Classify`, `PolicyScan`, `PublicationBlocker` and the isolated scan return what
  they did. `coop secrets find` keeps `Findings`, the `Classify` list alone:
  `TestCheckSecretsListsTheConfiguredBoxInputs` pins that a Dockerfile project.yaml does not name
  is not listed there, so the told-only files are not added to it. `coop status --json` and `coop fork ls
  --json` list no changed files and got no field: a diff per fork on each read is the cost
  [[status-watch-read-cost]] describes.
- 2026-11-29 — the command is `coop secrets find` now; `coop check-secrets` is gone (task
  2026-11-29-rename-coop-check-secrets-to-coop-secrets-find).
- 2026-11-19: check-secrets --include-ignored also classifies the Git-ignored files the box
  can see; the default list is still `git status` only.
- 2026-11-17: check-secrets lists the box.dockerfile, box.compose and review.compose files that
  HEAD's project.yaml names, through the reader forkctl uses. Launches read box settings only from
  the repository root's project.yaml, so a subproject's own file names no box input.
- 2026-11-16: `.grok/` is an automatic surface like the other three agents' folders. co:op
  scaffolds it and the Grok client loads its skills, MCP, LSP and hooks from it, but the classifier
  predated Grok and a fork's change there was neither listed nor a merge blocker (2026-11-10 audit,
  find FS-7).
- 2026-11-04: removed `Finding.Automatic`, which nothing read. `PolicyScan` and isolated publication
  read the tier from `Classify` directly; both still block as described above.
- 2026-11-04: dropped the paragraph on the removed task-flags feature. The 2026-09-11 entry below
  records the removal, and MIGRATING.md tells a user that an old `flags.json` is left in place.
- 2026-11-03: check-secrets counts co:op's unchanged setup files instead of listing them
  (`scaffold.Stock`, proven against every file init writes by TestStockMatchesEveryFileInitWrites).
- 2026-10-30: separated authorized remote CI publication from local fork execution policy;
  swept the classifier, session scanner, fork merge and isolated candidate consumers. Local
  protections are unchanged; publication and scanner regressions cover the distinction.
- 2026-10-08: qualified isolated history scanning and corrected the shared-write host-execution
  assumption; ordinary policy still allows explicit --force, isolated publication does not.
- 2026-09-11: task-flags consumer removed with the feature; card is the classifier + its two
  remaining consumers.
- 2026-09-11: reasons became one-sentence statements ("Runs during Git operations."); check-secrets
  prints them under `Review files that run commands` after its verdict. Verified against
  hostsurface.go's Classify table and internal/cli/checksecrets.go.
- 2026-09-06: created with the classifier, the two tiers, and the three consumers.
