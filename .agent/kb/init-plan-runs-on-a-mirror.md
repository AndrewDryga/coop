---
name: init-plan-runs-on-a-mirror
description: coop init --plan runs the real setup on a mirror of the project and reports the difference; what the mirror holds, why a recording dry run was rejected, what the digest binds, and what --apply checks afterwards
subsystem: cli
sources: [internal/scaffold/projectdocs.go, internal/scaffold/hooks.go, internal/scaffold/gate_settings.go, internal/box/setup_review.go, internal/box/setup_review_test.go, internal/forkspace/hook_worktrees.go, internal/cli/init_hooks_test.go, internal/cli/init_hooks.go, internal/cli/init_recovery.go, internal/cli/init_recovery_test.go, gui/src/model.rs, internal/scaffold/stock.go, internal/scaffold/templates/skills/coop-setup/SKILL.md, internal/cli/build_cmd.go, internal/box/project_preparation.go, skills/coop/SKILL.md, skills/coop/references/setup.md, gui/src/onboard.rs, gui/src/views/setup.rs, gui/src/setup.rs, internal/cli/init_plan.go, internal/cli/init_commit.go, internal/forkspace/gitindex.go, internal/forkspace/reviewed_index.go, internal/cli/init_cmd.go, internal/scaffold/mirror.go, internal/scaffold/scaffold.go, internal/scaffold/instructions.go, internal/cli/init_plan_test.go, internal/cli/init_instructions_test.go, internal/cli/init_tools.go, internal/scaffold/toolprobe.go, internal/scaffold/gates.go, internal/box/network_admission.go, internal/box/derived_image.go, internal/box/filtered.go, internal/box/run.go]
updated: 2026-12-28
---

`coop init --plan --json` shows what setup would change, for a program that shows it to a person
first (the desktop app, a setup agent). `--apply <digest> --json` makes those changes.
`--check --json` reports Git, the container runtime and the image, and is unrelated to the mirror.

**Desktop handoff.** The public skill points to `skills/coop/references/setup.md`.
The app embeds the same guide at compile time so an external agent needs no skill install.
Keep both `coop init` commands on their own lines in the guide. `setup_prompt` substitutes
the executable and appends `Choices::args()` to each. Its test checks the preview and apply
commands together, and they must stay the guide's only `sh` blocks. The agent obtains a
fresh digest in the selected folder. The guide stops once, at a proposal that also covers the
follow-up work (box image, gate, dev server, loop reviews, context routes, commits), then
finishes all of it. On 2026-12-28 the earlier guide ended after `--apply`, and the owner needed
six more messages on one project to get those parts.

**After onboarding.** The first desktop task reads the in-box `coop-setup` skill.
A project keeping its own Claude skills gets the same text at `.agent/kb/coop-setup.md`.
The setup commit discovers paths by running init on a stripped mirror. Keep real skill
source directories empty there so init selects the same guide path without copying
custom skills. The normal preview still mirrors existing files for no-clobber checks.
Keep every mirror and the private index in `forkspace.GitScratchDir`. A project-local
`TMPDIR` can be shared with a box or copied into the very tree being compared.

**The desktop review.** The optional AGENTS.md change belongs inside the review because the
page scrolls past the checklist. Only the review button sends `--commit-changes` with
`--apply`. The commit compares pre-write files to the original Git tree, excludes staged
paths and records the exact reviewed bytes with a private index. An index merge keeps
other staging. The broader `--commit` remains a separate, explicit action.
Both desktop paths add `--sign`. Recheck index compatibility after signing and
before moving the branch. Unrelated staging can still merge. If signing fails, the files stay written and
the retry command keeps `--sign`.

For a new generated toolchain, `setup_build` binds the mirror's three build inputs,
checkout and settings. The button also captures `runtime.target` from the readiness check.
`coop build --setup-digest` compares the private snapshot and runtime before building.
The poller ignores responses from before the write. It probes tools once the current
sandbox is ready. A changed image invalidates the result. Failures wait for a retry.

**Why a mirror.** Setup's later steps read what its earlier steps wrote: the skills source decides
the links, `Stock` reads the `AGENTS.md` just written, subproject registration re-reads
`project.yaml`. A dry run that only recorded writes would have to fake each of those reads and
would drift from the real code. So the plan copies what setup reads into a temporary folder
(`scaffold.Mirror`), runs the same `scaffoldProject` there, and compares the folder before and
after (`scaffold.Tree`). `TestInitPlanMatchesInit` holds the two together: for each fixture the
planned paths must equal what a plain `coop init` changed, and applying must leave the same tree.

**What the mirror holds.** The project folder's own files and links; the folders co:op and the
agents own (`.agent`, `.githooks`, and each agent's folders from its `Scaffold()` spec), whole,
except a task queue's task folders and `tmp`; and from every other folder only what a detector
reads (a member's `.agent`, and one level down the Dockerfiles, Compose files and `*.tf`). Links
are recreated and never followed, FIFOs and devices are left out, and a file over 1 MiB becomes an
empty file of the same size, so every reader refuses it as it would the real one. A new detector
that reads another file must add that file to `Mirror`, or the plan and `coop init` disagree and
the fixture test fails. `detected.guidance` and `detected.ci` (`ProjectDocs`, projectdocs.go) are
paths alone, so the mirror holds those files empty; setup never acts on them.

**What the mirror leaves out and adds.** The root's `.git` is never copied, whatever its kind:
in a worktree or a submodule it is a file that names the real repository, and a copy would send
the preview's Git commands there. A link at the root, or in an owned folder, is recreated, and
the file it names is copied too when it is inside the project, because setup's readers follow
such a link. An ordinary folder below the root is created only when something in it is copied.
The copy stops at 20,000 entries or 256 MiB; the walk stops at 2,000,000 entries looked at.

**Git.** The mirror gets `git init --template=` and the project's `core.hooksPath`, since that
value decides whether setup points Git at `.githooks`. A changed value is reported as an effect,
not a file change. The settings stub `mcp.json` is outside the project and is an effect too.

Ordinary setup and reviewed apply both use `InitFiles` for real writes. Only the
mirror can simulate activation without checking host approvals. `FinishSetup`
checks the generated gate before creating its settings. It queues retained
programs under the host file lock for `coop approve`. A matching decline applies
only to that checkout and version. Pending settings are created exclusively.
If Git configuration fails, remove only the newly installed settings version.

When setup would set `core.hooksPath`, the plan binds the expected hook
tree in each registered checkout. The hook inventory uses rooted reads from the
real worktrees, including retained executables, link chains and final bytes.
The mirror alone cannot certify an unchanged large file. The `git_hook` effect
names an existing executable separately from the generated checks.
On apply, `scaffold.InitFiles` leaves Git configuration alone. Check the written
files, the complete inventory and the effective setting before enabling hooks
or committing. An unverifiable tree keeps the old path and shows a notice.
An existing setting, including an explicitly empty one, stays as it is.
This verifies initial activation. It cannot serialize later edits by another
writer against Git's config update.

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

**A project's own AGENTS.md.** Setup never edits it unless `--add-instructions` is passed.
`scaffold.ProposeInstructions` reads the project's file (never the mirror's) and returns the
delimited section, cut from the template's BOOT, contract, working-state and skills sections.
The plan puts it in `choices.instructions` (`available`, `selected`, `option`, `reason`, `text`)
whenever the file lacks the section, on a set-up project too. With the option,
`scaffoldProject` appends the section first (`scaffold.AddInstructions`), so the mirror run shows
`AGENTS.md` as a `change` with its text before and after, and `Init` sees the section and gives
no "kept" notice. The addition holds the bytes it was proposed from and refuses any other file
(`ErrInstructionsChanged`): the digest catches an edit made after the plan, and this catches one
made between the apply's own plan and its write, which `--apply` reports as stale. A linked
`AGENTS.md` is kept like a regular one: `scaffold.Init` skips the template when `Lstat` finds a
link there, so the plan succeeds and the link is never followed, written through or replaced
(before, the create-only write refused it and the whole plan failed). A link, a
file hidden from the box, one over 1 MiB, one that is not UTF-8, one that already has one of the
section's headings, or one whose delimited section was edited gets
`available: false` with the reason, and is never written.

The desktop accepts an instructions edit only when it can show both versions and the complete
change. The mirror omits text above 64 KiB. If either side is omitted or the row limit is hit,
the person can copy the section. Long lines scroll horizontally. The comparison skips matching
ends before allocating the table, since even 64 KiB can contain thousands of short lines.

**A section from another co:op version.** The section's first line is
`<!-- coop:instructions:start sha256:<hex> -->`, the hash of the lines between the two delimiter
lines. `uneditedSection` accepts exactly one section whose delimiters are whole lines and whose
lines give that hash. Equal to this co:op's text, there is nothing to do. Different, the proposal
has `Add` with `Replaces` (the old section, without its last line end), `After()` puts the new
text in its place, and the plan's choice carries `replaces`. The write is the same
`AddInstructions`, with the same consent and the same `ErrInstructionsChanged` check. An edited
line, a first line without a hash (what builds between 2f4a7f8e2 and this change wrote; no
release did), a delimiter that shares its line, or CRLF line ends all read as edited. `Init`
returns a notice naming `--add-instructions` on every run while the section is replaceable.
A plain `coop init --add-instructions` prints the old section against the new one with
`lineDiff` (`-` and `+` lines) and asks `[y/N]`. A plain `coop init --add-instructions`
prints the section and asks `[y/N]` at a terminal; without a terminal it exits 2, and a file it
will not edit exits 1 before any write with the section to add by hand.

**Not a Git repository.** The plan returns `ready: false` with one question and no changes.
Only `--git-init` answers it, and then `git init` runs at apply time, never during the plan. `--apply` on a
plan that is not ready writes nothing and returns the plan with `stale: false`.

**`tool_check` is outside the digest.** `coop init --check-tools` (`init_tools.go`) is a command of
its own: `cmdInit` hands it the arguments before its option loop, and it takes only `--json`. It
runs each detected language's version command (the `probe` column of the detection tables in
`scaffold/gates.go`) in one box with no network, and builds nothing: it does not go through
`checkCoopBox`, which rebuilds a stale base. Which box follows the mode a launch would resolve
(`toolNetwork`, through `box.ProjectNetworkAccess`), so a project that is not set up gets the
filtered default; an access that cannot be read leaves every row unchecked. Open or offline: an
offline box through `runBox`, like `coop run --egress offline`. Filtered: the image a filtered
launch picks (the locked client image, or the approved project build), started by the filtered
launcher itself. `box.AdmitNoDestinations` captures a policy with no rule, no provider bundle and
no MCP server, reads it back and refuses one with any grant, never sets the host up
(`ErrNetworkSetupRequired` → `coop net setup`) and never builds (`ProjectBuildRequired` or
`FilteredImageNotBuilt` → `coop build`); `box.FilteredImage` gives the image's name and ID from the
capture's qualification, and the run pins the ID as `ExpectedImageID`. The capture carries
`NoDestinations`: after project policy `box.Run` turns off `box.network`, serve and the Compose
file, and skips `box.ssh`, `box.secrets` and `uses:` resolution; `prepareFilteredExecution` refuses
a run that still asks for a way out (`asksToReach`, before Docker) and a gateway configuration that
reaches anything (`reachableFrom`). Any failure leaves every row unchecked; there is no fallback to
the offline image. After the probe, co:op verifies the image name, image ID and requirements again.
If they changed, the immediate result is unchecked and no result is saved. Otherwise co:op saves
the result in the project's private state
(`forkspace.OpenStateRoot(repo, "tool-check")`) with the image name, the image ID and
`scaffold.ToolRequirements`. The plan reads a filtered image's name with `box.FilteredImageName`
(the locked definition's tag, or the project build's tag), without starting anything. The plan shows
the result as `tool_check` only while all three still match, which costs one image inspection
and only when a result is saved. `digest()` builds its own struct, so the field never changes a
digest. The desktop's **Fix missing tools** acts only on rows with `option: --pin-tools`: it shows
the `--plan --pin-tools` changes, applies them by digest after a yes, runs the build `--check`
names, and counts a tool as added only when the next `--check-tools` finds it.

**Setup files that are not committed.** A fork starts from the last commit. For a plain
apply or any files left over, `git.uncommitted` lists the setup files the last commit lacks, with
`git.uncommitted_digest` over their paths and content; `--apply` prints both again with the
`commit` command. Neither is part of the plan's digest. "Setup files" has no list of its own
(`setupFiles` in `init_commit.go`): it is every path `scaffoldProject` writes in two runs in one
scratch repository. The first is on `scaffold.MirrorInputs` (the mirror without what co:op's
folders hold) with no agent chosen, for the box Dockerfile, members' queues and the files an
agent gets when it is not chosen. The second is in an empty folder with every agent and service,
for the files a choice decides and the ones at the top of a project (`AGENTS.md`, `CLAUDE.md`,
`.gitignore`), which the copy already has. So the list does not depend on the run's choices.
`TestInitPlanListsEveryFileSetupWrote` fails when a run stops finding a file setup writes. A
listed path must exist as a file or link, and `git status` under the trusted view must report it,
which leaves out ignored paths and does not refresh the index. A project setup has not written
to, and a folder that is not the top of its repository, list none.

**Cost.** The desktop app asks for the plan often. The plan makes the list from its own mirror
(a few files) instead of walking the project again, and every setup run in a scratch copy goes
through `scaffold.Scratch`, which skips the flush to disk after each file. On a project of 2,000
files the plan took 80 to 120 ms longer than before the list existed (best of 30: 139 ms to
215 ms; median: 164 ms to 279 ms, on a busy Mac). Before those two changes it took 126 to 350 ms
longer.

**`coop init --commit [<digest>]`** commits exactly those paths and runs no hook: see
"A commit of chosen paths" in `trusted-git-view.md`. The digest is of one read of each path, and
the commit stores those bytes (each file at most 1 MiB), so a file changed after the read is
committed as it was digested
(`TestInitCommitStoresTheSetupBytesShown` swaps one through the `beforeSetupStore` hook). It refuses outside a repository, in a folder
that is not the repository's top, during a rebase, merge, cherry-pick or revert, with nothing to
commit, with a digest that no longer matches, and when Git has no `user.name` and `user.email`.
Capture the checkout before the prompt. Recheck before signing and moving the branch.
A staged-only change with working bytes back at HEAD stays staged. The reported paths and
recovery advice cover only the actual tree delta. With a busy `index.lock` and a compatible
index the ordinary setup commit can suggest `git reset -- <the committed paths>`. With an
overlapping edit it asks the person to inspect the staged diff instead.

**Interrupted commits.** Before moving the branch, store the request and commit
identities under the private state root. Both explicit commit paths look up their
request before listing files or recomputing a plan. A repeated plan never consumes
the record. A matching published commit allows a checked index repair with no new
signature. A different checkout, ref or staging generation stops recovery. If the
ref update itself was uncertain, a fresh terminal confirmation can supersede the
prior intent. Never offer to commit the whole pending list as an index repair.

**A pinned `.tool-versions`.** The file is the project's own, so it is not a setup file, except
while it holds pins the last commit lacks. `uncommittedAmong` adds it to the list when
`scaffold.SetupPinnedTools` says so: the file is a regular file, its last lines are exactly the
lines `PinTools` adds for the lines before them (worked out again from the project with
`toolchainsLacking`), and, when the last commit has the file, the lines before them are that
committed file. No run records that it pinned: the answer comes from the file and the last commit
(`ls-tree`, `cat-file blob`), so the plan, `--apply` and a later `--commit` agree, and once the
commit is made the file is the project's own again. Three limits. A person who typed the same
lines setup would add is not told apart from setup. A file the last commit lacks is committed
whole, the person's earlier lines included. A linked `.tool-versions` is never listed, because
`PinTools` refuses a link and Git holds the link, never the file it names.

**A `.tool-versions` the last commit lacks.** The box Dockerfile setup writes copies the file, so
a fork's box cannot be built without it, and a file the person wrote is not committed by
`--commit`. The plan adds a notice (`toolVersionsNeverCommitted` in `init_commit.go`) when all of
these hold: the box Dockerfile in the mirror after setup ran has a `COPY` or `ADD` line with
`.tool-versions` as a source (`scaffold.BoxCopiesToolVersions`, so a Dockerfile the plan would
create counts), the folder is the top of a repository, the file exists, the last commit has no
such path, and `git.uncommitted` does not list it. The action is a command for the person:
`git add .tool-versions && git commit -m "Add .tool-versions" -- .tool-versions`, with
`git add -f` when Git ignores the file. Naming the path in `git commit` leaves other staged
changes staged. A committed file that was edited gets no notice: the fork's box still builds.
Only the plan carries the notice. `--apply` and a plain `coop init` do not. With the notice the
plan carries `git.tool_versions` (`path`, `text`, `digest`, outside the plan's digest) when the
file is one co:op commits: a regular UTF-8 file the last commit lacks, of at most 64 KiB and 500
lines, with no control character but tab and line feed and no bidirectional or zero-width one, so
a preview shows every byte of it. It is committed as mode 100644 whatever its mode.
`coop init --commit <digest> --tool-versions --json` commits that path alone as "Add
.tool-versions" (`toolVersionsCommit`, `commitPaths`); a changed file prints `"stale": true` with
the file as it is now under `tool_versions` (`uncommitted` stays empty), and a link, a file the last commit has, or another staged version is refused.
The desktop setup page shows the text and commits it on a second press. Once confirmed, the
operation runs to completion. After moving the ref, a two-tree `read-tree -i -m` merges the
addition in a private snapshot. Coop takes Git's index lock and verifies both
the original staging and the prepared index before installing the result. A different version staged during the commit
survives and the error names the commit that landed. The working tree stays untouched.

**A linked `.tool-versions`.** `PinTools` refuses it (`ErrNotRegular`, "is a link, and co:op edits
only a regular file") and checks again after the open, since `os.Root` follows a link that stays
inside the project. The plan does not get that far: `planToolchains` sees the link
(`scaffold.ToolVersionsLinked`), asks no `tools` question, pins nothing even with `--pin-tools`,
and returns a notice with the lines to add to the link's target.

## Changelog

- 2026-12-24: Shared the Git hook manifest with ordinary setup and checked retained Claude helpers before activation.

- 2026-12-24. Verify retained and generated hooks across registered worktrees before changing the Git hooks path.

- 2026-12-24 — use the same staging checks on first publication and retry, including split indexes.
- 2026-12-24 — retain the signed setup commit and recover the index on an exact retry after publication.

- 2026-12-24. Setup mirrors and the temporary index use the private Git snapshot root. Signed setup checks staged paths again after signing.

- 2026-12-23 — Verified setup commit checks against concurrent staging, branch changes and index lock recovery.
- 2026-12-17 — Desktop setup requests signatures for apply, explicit setup and tool version commits. Checked retry after signing fails.
- 2026-12-16 — Preserved skill source selection for the in-box setup guide and its setup commit.
- 2026-12-16 — documented scoped commits, reviewed builds and automatic probes from initial setup.
- 2026-12-16 — traced the desktop clipboard and public skill to one shared setup guide.
- 2026-12-15 — recheck the sandbox and requirements before reporting probe results.
- 2026-12-15 — documented how the one-file commit preserves concurrent staging.
- 2026-12-15 — documented the instructions preview limits and manual fallback.
- 2026-12-15: the setup-files commit stores the bytes the digest read (task
  2026-12-15-commit-setup-files-from-the-bytes-coop-showed-no).
- 2026-12-14: the desktop's Fix missing tools uses `--pin-tools`, the named build and `--check-tools`
  (task 2026-12-14-fix-missing-sandbox-tools-from-desktop-setup-and).
- 2026-12-14: `git.tool_versions` and `coop init --commit --tool-versions` (task
  2026-12-14-preview-and-commit-only-tool-versions-from-the-d).
- 2026-12-14: a notice for a `.tool-versions` the last commit lacks, and no write through a linked
  one (task 2026-12-14-give-a-first-fork-the-tool-versions-a-person-wro).
- 2026-12-14: a `.tool-versions` setup pinned is listed and committed, and the index advice names
  the committed paths (task 2026-12-14-fix-two-small-gaps-in-coop-init-commit-a-pinned).
- 2026-12-14: the section's first line records its hash, and an unedited section from another
  version is offered for replacement (task
  2026-12-14-offer-the-new-text-when-a-project-s-added-coop-i). This supersedes the note below
  that a changed template heading makes an added section read as edited.
- 2026-12-14: a linked `AGENTS.md` is kept and reported in `choices.instructions` instead of
  failing the plan (task 2026-12-14-report-a-linked-agents-md-in-the-setup-plan-inst).
- 2026-12-14: a filtered project's tools are checked in its filtered image through
  `box.AdmitNoDestinations` (task 2026-12-14-check-the-tools-of-a-restricted-network-project).
- 2026-12-28: `detected.guidance` and `detected.ci`.
- 2026-12-28: the setup guide stops once and finishes the whole setup (task
  `2026-12-28-make-the-copied-setup-prompt-finish-the-whole-se`).
- 2026-12-14: `--check-tools` and `tool_check` (task
  2026-12-13-check-project-tools-inside-the-sandbox-after-def).
- 2026-12-14: `git.uncommitted` and `coop init --commit` (task
  2026-12-13-give-the-first-fork-the-setup-files-the-desktop).
- 2026-12-14: `--add-instructions` and `choices.instructions` (task
  2026-12-13-preview-adding-coop-instructions-to-an-existing). Changing a heading in
  `templates/AGENTS.md` changes the section, so a project that added the earlier text is then
  reported as edited; `TestInstructionsTextHoldsEverySection` fails if a section's heading is renamed.
- 2026-12-13: written with the feature.
- 2026-12-13: after review: `.git` skipped, link targets copied, limits split, unplanned changes reported.
