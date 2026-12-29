---
name: trusted-git-view
description: host git runs under a coop-owned GIT_DIR view with an allowlisted config, so a repository's filter/textconv/merge drivers never execute on the host; what the view carries, what must run on the real git dir, and the recovery consequences
subsystem: forkspace
sources: [internal/forkspace/lfs.go, internal/forkspace/lfs_status.go, internal/forkspace/lfs_storage.go, internal/forkspace/lfs_records.go, internal/forkspace/lfs_sources.go, internal/forkspace/lfs_withheld.go, internal/forkspace/lfs_fork_pointers.go, internal/forkspace/create.go, internal/forkspace/lfs_sizes.go, internal/forkctl/fork_files.go, internal/cli/acp_checkpoint.go, internal/forkspace/check_copy.go, internal/forkspace/maintenance.go, internal/box/gitenv.go, internal/box/gitsettings.go, internal/box/run.go, internal/forkspace/git_split_index_test.go, internal/box/local_publication.go, internal/box/session_publication.go, internal/box/source_edits.go, internal/box/hostfiles_test.go, internal/box/hostfiles.go, internal/forkspace/reviewed_index_test.go, internal/box/source_edits_test.go, internal/box/source_watch.go, internal/forkspace/gitfacts.go, internal/forkspace/execution.go, internal/forkspace/private_objects_test.go, internal/forkspace/private_objects.go, internal/forkctl/own_range.go, internal/forkctl/review.go, internal/forkspace/review_branch.go, internal/forkspace/git_split_index.go, gui/src/git.rs, gui/src/git/pull_request/publish.rs, gui/src/git/pull_request/sync.rs, internal/forkctl/desktop.go, gui/src/git/pull_request/evidence.rs, internal/forkspace/gitcommand.go, internal/forkspace/gitindex.go, internal/forkspace/reviewed_index.go, internal/forkspace/reviewed_recovery.go, internal/cli/init_recovery.go, internal/cli/init_commit.go, internal/forkspace/gitview_redirect_test.go, internal/forkspace/gitcommand_source_test.go, internal/forkspace/gitcommand_alias_test.go, tools/releasenotes/main.go, internal/forkctl/landed_cleanup_test.go, internal/sessionsvc/tracked_snapshot.go, internal/sessionsvc/storage.go, internal/forkspace/gitview.go, internal/forkspace/gitview_sweep.go, internal/box/authority_mounts.go, internal/cli/tempreap.go, internal/forkspace/gitview_config.go, internal/forkspace/sparse_checkout.go, internal/forkctl/sparse.go, internal/forkspace/gitfsck.go, internal/forkspace/git.go, internal/cli/util.go, internal/forkctl/git.go, internal/forkctl/merge.go, internal/forkctl/worktree_clean.go, internal/forkctl/rm.go, internal/cli/fork_cmd.go, internal/forkctl/land.go, internal/cli/sign.go, internal/sessionsvc/workspace.go, internal/sessionsvc/companion.go, internal/tasks/git.go, internal/tasks/audit.go, internal/tasks/pending_review_test.go, internal/loop/changes.go, internal/loop/review_packet.go, internal/loop/git_test.go, internal/loop/changes_submodule_test.go, internal/box/repo.go, internal/cli/net_cmd.go, internal/forkspace/exclude_unix.go, internal/forkspace/gitobserve.go, internal/forkspace/gitview_metadata_test.go, internal/shadowpath/shadowpath.go, internal/testutil/teststate/teststate.go, internal/forkspace/independent_tree.go, internal/forkspace/gitview_headwrite_test.go, internal/forkctl/candidate_drift.go, internal/forkctl/land_check.go, internal/loop/headcause.go, internal/applevm/kernel.sh, internal/box/filesystem_live_test.go]
updated: 2026-12-29
---

Every repository coop touches on the host is agent-writable (the box binds `.git` read-write), and
git executes whatever that repository's configuration names — filters, textconv, merge drivers —
as soon as an in-tree `.gitattributes` assigns one. `GitHardening` blanks the fixed-name knobs;
driver names are arbitrary, so no `-c` list can blank them, and enumerating them first would miss
includes/`config.worktree` and race the agent.

**The mechanism.** `forkspace.GitCommand(ctx, dir, args...)` runs git with `GIT_DIR` pointing at a
coop-owned view directory: `config` projected from the repository's local config through an
allowlist of operational data (`gitview_config.go`: core layout flags, `extensions.*`, remotes,
branch tracking, identity — never `filter.*`, `diff.*`, `merge.*.driver`, includes, aliases,
credential helpers, submodule settings, hook/pager/editor paths); `objects`, `refs`, `logs/refs`,
`packed-refs`, `shallow`, `info/exclude` as symlinks into the real (common) git dir; `HEAD` as a
copy; `GIT_INDEX_FILE` naming the real index; no `hooks`, `info/attributes`, `config.worktree`,
`modules`. Git reads exactly the bytes coop wrote, so there is no enumerate-then-execute race.
`GitOut`, `GitOutErr`, `GitOutput` (untrimmed) and `GitRun` are the one shared set of read/run
helpers over it.
A launch or CLI session checkout reads Git state several times. Each read still opens and
checks the current files. Only the result of parsing identical local config
bytes with includes disabled is reused, for the whole process. The limit is four
small inputs, and a new one replaces an old one. Each projection filters a fresh copy. No ref,
index, file identity or approval result is cached here.

Read-only verbs (`gitReadVerbs`: status, diff, rev-parse, ls-files, log and the like) run with
`GIT_OPTIONAL_LOCKS=0`, so `git status` never refreshes the real index under `index.lock` in a fork
that `coop fork rm` is deleting or a checkout an agent commits in; commands that write the index keep
their locks. Porcelain `git diff` refreshes the index whatever that variable says
(`refresh_index_quietly` in git's `builtin/diff.c`; only `git status` reads it), so a work-tree diff
that must not write also passes `-c diff.autoRefreshIndex=false`, as `WorkspaceChanges` and merge's
conflict listing (`forkctl.unmergedPaths`) do. That setting is no view default: it makes
`--name-only`, `--raw` and `--quiet` report a file whose index entry is only out of date
(`TestGitViewReadsOfAForkLeaveItsIndexAlone`); the conflict listing's `--diff-filter=U` keeps such a
file out (`TestUnmergedPathsLeavesTheForksIndexAlone`).
Every refresh reads the repository config again, but parses it (a `git config --file` process)
only when its bytes differ from the ones the view last projected (`gitView.configSource`): a
parse of the same bytes gives the same projection, and each parse is a git process of its own
(`TestGitViewProjectsAChangedConfigForTheNextCommand`).
`gc.auto`/`maintenance.auto`/`fetch.prune` are off under the view (a pack-refs rewrite would land
in the view). Views live under `<state>/coop/gitviews/<hash of git dir>`, where `<state>` is
`$XDG_STATE_HOME` or `~/.local/state`, beside the network records (`GitViewRoot`;
`COOP_GITVIEW_ROOT` overrides, and a test binary that leaves it unset is refused; see
[[test-state-isolation]]). `box.authorityProtection` fences that resolved root from every box
mount, since host git trusts the config a view holds. Temporary review and fsck snapshots
also live under this root. Each snapshot belongs to one invocation and is removed on return.
After interruption the sweep checks the named PID and kernel start token before reclaiming it.
An unverified owner keeps the snapshot. For persistent views the
daily temp sweep calls `SweepGitViews` (`gitview_sweep.go`), which removes a view only when its
`objects` link names a store that no longer exists: eval, session and temporary repositories left
theirs behind for good (on one Mac 3,589 were created in the first half of October 2026, and 13,849
of 13,990 were dangling on 2026-10-16). A view being laid out has no link yet and is kept; so is one
whose store cannot be checked, and one holding an unfinished rebase or merge (only the view holds
that state, and its repository may be on a disk that is not mounted). An entry that is not a plain
directory is never followed, a test binary sweeps only a root it was pointed at, and a process
whose cached view was swept lays it out again on its next command.

Separate host processes share that persistent view. Atomic publication therefore uses
invocation-private temporary files, closed before renaming and removed
only by their owner. Concurrent first population accepts an existing symlink only when its target
matches exactly. This supports ordinary concurrent reads of a stable repository; it does not make
concurrent rebases or branch mutations transactional. Pending-review branch reads retain actual
Git/view failures instead of reporting them as branch loss or drift.

**Reading box-writable metadata.** Every file a view reads by content (`.git` pointer files,
`commondir`, a linked worktree's `gitdir` backlink, `HEAD`, the config) goes through
`readGitMetadata` (`exclude_unix.go`; `readGitFile` is its 64 KiB form): it follows a link as git
does, opens with `O_NONBLOCK`, requires a regular file by `fstat`, and refuses one over its limit
before reading. `commondir`, the `gitdir` backlink and the config (`config`, and a submodule's
`config.worktree`) are the exception: Git writes them as plain files, so `readGitFileNoFollow`
opens them with `O_NOFOLLOW` and refuses a link before reading. Errors quote the pointers, and the
loop writes a stopped attempt's error into a task's log.md in the box's own checkout; the view
projects remote URLs and the user's identity from the config into what host git runs with, so a
config linked to a host Git config handed host git, and `git remote get-url`, that file's values.
Repository includes are never followed (`git config --file` reads one file; `include.*` is off the
allowlist). `info/exclude` is still reached through a view link, and git follows a link there, but
it only decides which paths are ignored and nothing co:op runs prints it. Limits: 64 KiB for pointers and HEAD, 4 MiB for the config (read on every refresh),
1 GiB for the `packed-refs`, `shallow` and index that only the fsck and observation snapshots copy
(`gitFileTooLargeError` names the file and both sizes; an oversize index also gets
`git update-index --index-version 4`, which git documents as 30-50% smaller). A plain
`os.ReadFile` there waits forever on a FIFO with no writer and reads `/dev/zero` without end.
For a [split index](https://git-scm.com/docs/gitformat-index#_split_index),
a review or fsck copies the active shared base from this worktree alongside the
index. The two copies share the size limit.
Setup, fork cleanup and tracked session patches read the logical entries
from this copy without opening unrelated ignore rules. The private
status index deliberately clears skip-worktree so a tracked edit still appears.
Host-file approvals compare the requested entries and the actual cached diff
with intent-to-add excluded. This distinguishes a pending addition from a
staged empty file, including before the first commit. Git can update the base timestamp on
read, so even a read-only inspection needs its own base. A stale base never joins
a review. Operational Git checks the active base before opening the live
index. Commands under the trusted view set `core.splitIndex=false` for that
invocation. Otherwise Git can write a new base inside the private view and leave
the real index referring to a file the next host command cannot find. A Coop
write may consolidate the physical index. Staged changes and user settings
survive, and native Git can [split it again](https://git-scm.com/docs/git-update-index#_split_index).
When testing v3, flag an entry in the delta after splitting. Depending on
the file timestamps Git can move all extended entries into the shared
base and legitimately write an empty v2 delta.

In-process, `gitViewsMu` guards only the view map and root; each view refreshes under its own `mu`,
so a stalled refresh holds up only that repository (`TestGitViewStalledRefreshNeverHoldsUpAnotherView`
stalls one view with a PATH shim). The environment (`GIT_WORK_TREE`) is built under that `mu`, and a
view whose first refresh fails is dropped from the cache, or a later command reaching its git dir by
another path would clear the operation state an earlier coop left in it.

**Git's own repository search.** Git searches for a repository from its working folder upward even
for `git config --file`, and may block opening a `HEAD`. Coop feeds bounded local config bytes
to `git config --file - --no-includes` through stdin. The parser runs from `/` with repository
discovery disabled, independently of the current directory, view root and `TMPDIR`
(`TestGitViewNeverSearchesTheFoldersAroundIt`). The checkout
settings query (`includeTrustedCheckoutConfig`) gets `GIT_DIR` = the resolved git dir instead of
`-C <worktree>`: `includeIf "gitdir:"` still matches the real repository, and git never climbs
into the folders above it when it refuses the worktree's `HEAD`. What git itself opens is not
covered: the commands under a view or snapshot open the real index, refs and objects with blocking
opens, and the checkout settings query opens the real `HEAD` and config. Such a stall hangs only
that command, which holds no co:op lock.

**Linked worktree backlinks.** A git dir with its own `commondir`, reached through a `.git` file or
link, is a linked worktree's: it must sit at `<common dir>/worktrees/<name>` and its `gitdir`
backlink must name this folder's `.git`. `checkLinkedWorktree` makes that check for views,
`GitRefCommand` (through `gitDirsOf`) and `coop approve` (`safeExcludeTarget`) alike. It compares the backlink's folder with the link-free
worktree folder by identity (`os.SameFile`), so case-insensitive disks and `/var` →
`/private/var` spellings agree; it never compares the `.git` files, because a box can replace its
`.git` with a symbolic or hard link to another worktree's, which is that very file. Views read the
backlink without following a link, as approve does. It suggests `git worktree repair`
only when the backlink is missing, empty or names a worktree that is gone. When the named worktree
still exists the pointer is a hijack, and repair run from the pointing folder would hand it the
other worktree's git dir. A planted `commondir` in a real `.git` folder is refused.

**Redirects into another repository are refused** (owner, 2026-11-08, reversing the 2026-10-17
acceptance). `gitDirsOf` admits only pointers git can prove from both ends: a linked worktree's
backlink (above), and a submodule git dir under the `modules/` folder of the repository right above
it (its git dir or common dir, since a superproject that is a linked worktree keeps modules per
worktree) whose `core.worktree` names the folder back (`checkSubmodule`; a box working in one
submodule cannot point at a sibling's). `checkStoreLinks` then refuses any link where git keeps the
store: `objects`, `objects/info`, `objects/pack`, the 256 loose-object folders, `packed-refs`,
`shallow`, `index`, a linked worktree's `index`, `logs` and `refs/`, anything inside
`objects/pack/`, `refs/`, `logs/` or `reftable/`, and a `HEAD` link not into `refs/` (one through `refs/..` climbs out and is refused too). A linked pack
folder needs no object names and linked refs or logs give them away, so no single top-level check
is enough. Still followed, since each yields an object only by its name: `objects/info/alternates`
(refusing them broke shared-clone companion sources,
`TestSessionServicePinsPersistsAndDiscardsCompanionRepositories`) and single loose-object files (too many to walk per command). A bare
repository gets the same store check: a box can lay out its workspace like one (`HEAD` and
`objects`, no `.git`) with linked `objects` or `refs`, and co:op's own bare snapshot and status
stores share objects through alternates, never links. `config.worktree` wins over
`config` for the backlink, since `git sparse-checkout init` moves `core.worktree` there. The
superproject a submodule check resolves skips the store check (`resolveGitDirs(…, false)`): no git
runs there, and repeating it per nesting level per command was the cost. Advice to move a git dir
back appears only for a folder nothing else can own (not a `.git`, not under `worktrees/` or
`modules/`): in the hijack case that folder is the victim's. This breaks `--separate-git-dir`,
Google `repo` checkouts and submodules of a home-folder dotfiles repository (the superproject climb
is refused); their messages say what to do.
Residual, in docs/box.md: the check runs before git opens anything, so a box still running can swap
a pointer in between; isolated forks fence writers and use `ValidateIndependentGit` instead.
Checked and out of scope: worker job sources init fresh repositories before any box exists.
`RepositoryRoot` uses `nearestGitDir`, not these checks.

Tests that deliberately invalidate repository configuration must restore the owned fixture's
original bytes without repository discovery. Git 2.55 rejects a format-0 repository containing
`extensions.refStorage=reftable`, including `git config --unset`; using that cleanup hides the
later detached/malformed-HEAD checks. The pending-review regression restores its saved config
directly while keeping the unsupported-store refusal assertions unchanged.

**What must NOT run under the view** — anything that replaces a top-level git-dir entry by rename
or edits the worktree list: `branch -D`/`tag -d` of packed refs, `pack-refs`, `update-ref`, a
writing `symbolic-ref`, `worktree add/remove/list`, `git config` reads/writes of the repository's own
config, `init`, and path queries (`rev-parse --git-dir/--git-common-dir/--git-path` would name the
view). Those use `forkspace.GitRefCommand` on the real git dir; none passes file content through a
driver. A branch switch is `GitSwitchBranch` (real `symbolic-ref`, then a view `reset --hard`) and
a detach is `GitDetach`; `checkout -b`/`-B`/`switch` under the view would rewrite only the view's
HEAD. The view reconciles HEAD with the real file by latest write before each command (a finished
or aborted rebase re-attaching HEAD wins over the stale real file; a real `symbolic-ref` wins over
the view), except while a rebase/merge/cherry-pick is in flight in the view. A real-dir write that
changes nothing does not count as the later write: `update-ref --no-deref HEAD <commit>` leaves a
HEAD file that already holds that commit unwritten, so right after a view rebase the view's
re-attached HEAD would win and the reset would move the branch to the commit. `GitDetach` and
`CheckoutIndependent` therefore open the view first (`settleGitViewHead`), which copies that HEAD to
the real file, so the `update-ref` is a real change
(forkspace TestGitDetachAfterAViewRebaseLeavesTheBranchWhereItWas). For explicit branch changes, `selectBranch` takes the view lock, refuses an
unfinished operation and checks the real symbolic ref before synchronizing the cached copy.
A clock adjustment can otherwise make the previous branch look newer than a successful write.
TestHeadWritersKeepTheirBranchesWhenTheWriteChangesNothing runs every forkspace HEAD writer in that
state; a new function that writes a commit into the real HEAD calls `settleGitViewHead` first and
joins that test. A caller outside forkspace that detaches HEAD and then checks out its own way uses
`GitDetachHead` (the settle and the `update-ref`, no reset): the companion checkout, the submodule
clone, the review scratch and the retained review candidate in sessionsvc do, and sessionsvc
TestHeadIsDetachedOnlyThroughForkspace fails on a direct `update-ref --no-deref HEAD` there.

**Consequences.** `rev-parse --show-toplevel` answers `GIT_WORK_TREE`; `rev-parse --git-path
rebase-merge` answers the VIEW, which is where coop's own interrupted rebases live and where
`coop fork merge` recovers them (`recoverInterruptedRebase`); rebase state in the repository's own
git dir is refused, never aborted (an abort checks files out with that config). `info/grafts` is
invisible to host git (a history rewrite the view does not carry); a real `shallow` file is
honored. A view cached in one process follows a worktree path reused by a new `worktree add` (the
re-sign scratch) and drops the previous life's operation state. The regression is
`TestGitViewNeverExecutesRepositoryDrivers` (clean + textconv, local/included/worktree config,
status/diff/checkout/rebase, with a raw positive control).

Choosing the project never asks git: `box.FindRepo`, behind `ResolveRepo` and the `coop net` verbs'
scope, walks up from the kernel's name for the working directory to the nearest `.git` by
`forkspace.RepositoryRoot`, the rule `gitDirsOf` follows (a `.git` file is read only when it is a
regular file of at most 64 KiB, never waiting on a FIFO). `rev-parse --show-toplevel` follows
`core.worktree` from a box-writable `.git/config`, so a planted value moved the next launch's
workspace mount anywhere, the home folder included. The walk also refuses a repository another
user owns (the folder or its `.git`), and never climbs to one at the home folder or above it.
Outside any repository the working directory is still the project. The nearest `.git` wins even
when a box planted it inside the real project; the `.coopignore` rules of the folders above still
apply there ([[secret-shadow-walk]]). `COOP_REPO` is retired; an override only co:op's own code sets
is followed through links to its folder (`EvalSymlinks`), so a linked override and a walk from
inside the folder give one path, and the secret walk looks inside it (see [[secret-shadow-walk]]);
an override that cannot be resolved is kept as given, and one typed in another case takes the
disk's spelling (`fsidentity.StoredPath`).

A view refuses the same climb (in `gitDirsOf`, so `RunGitFsck` and the
observation snapshots too): a box that deleted the `.git` of a folder co:op later runs host git for
(a loop's commit, sign or review step, a fork merge, a session clone) moved the view, and host
git's reads and writes, to a home folder kept in Git. Only a climb is refused. A folder holding the
`.git` itself keeps its repository, so an override at the home folder still has views; the task
audit reads history from the project folder its caller resolved (`auditHistory`: `coop tasks`'
project, the task tools' workspace), never from inside a queue, so every queue of a home-folder
project — its own, a subproject's `<member>/.agent/tasks`, a `--tasks`/COOP_TASKS queue — still
completes and unblocks the tasks the audit reopened
(`TestAuditReadsHistoryWhenTheHomeFolderIsTheProject`). The error is never `errNoRepository`, on which `GitRefCommand` runs plain git, and
plain git climbs there by itself. On `errNoRepository` `GitCommand` runs git with `GIT_DIR` at a
folder that cannot exist (`/dev/null/coop-no-repository`) and a ceiling at the folder's parent, so a
`.git` a box makes after the check, with a filter driver in its config, is never found
(`TestGitCommandOutsideARepositoryNeverFindsALaterGit`). `GitRefCommand` lets git search for the
repository, so `checkRefRepository` first makes sure the search stops at the one a view uses:
`gitDirsOf` refuses the climb in the same words, and the git dir it finds must pass git's own test
(`is_git_directory`: `objects` and `refs` in the common dir, a HEAD that names a ref or a commit),
because git passes over a `.git` folder that fails it, as one a box emptied or half deleted does,
and climbs on. A fork land's `update-ref` or a branch switch's `symbolic-ref`, which needs no
commit there, therefore never reaches the home repository
(`TestGitRefCommandNeverClimbsToTheHomeRepository`: a deleted, emptied, objectless or empty-HEAD
`.git` and a bare look-alike, each with plain git as the control). Only `git init` skips the
check, because it never searches above its folder; the task audit and the empty session source
create repositories that way in folders a home repository may hold. A box racing the check, which
runs before git searches, could get past it; that is the same swap-in-between residual the
redirect checks have (docs/box.md). FindRepo, the `.coopignore` walk above a repository
and views share `shadowpath.HomeOrAbove`, which compares folders, not spellings. A `.git` that
points at the home repository is refused by the redirect checks above (**Redirects into another
repository are refused**).

Ordinary fork creation uses `clone --no-hardlinks`. The fork gets its own loose
objects, pack files and indexes, with the local checkout still named as its origin.
Before the first writable launch of a managed older fork, separate hardlinked
objects under the lifecycle lock. A private record binds that one-time upgrade to
the generation and object directory. A controller, desktop writer or merge gate
that already holds the lock must use `EnsurePrivateObjectsLocked`. Run this before
admission records inodes or a gate rebases the fork. Keep shared-inode accounting
for forks that have yet to run and for other shared files.
Gated previews pin both source tips and transfer objects without hardlinks.
A review's copy must never turn a check's write into a write to the source.

Session workspace clones use the view itself as their local transport source. A non-local,
no-checkout clone plus an exact fetch of the validated commit avoids racing mutable loose-object
files without exposing the source repository's executable Git configuration. Companions and
session submodules need no refs or remote, so they copy one commit's history instead
(`GitCopyPinnedHistoryContext`): `pack-objects` runs in the new repository with its own fresh
config, reads the source's objects through `GIT_ALTERNATE_OBJECT_DIRECTORIES` for that one
command, and writes its temporary and final pack there, never into the source.

Session integrity checks use `RunGitFsck` instead: modern Git's reference verifier
refuses the operational view's symlinked refs root. A per-call private view copies
HEAD, refs, packed-refs and shallow through pinned no-symlink regular-file reads,
each bounded by `copyGitMetadataFile`'s limit (observation copies the index the same way);
config is safely copied then projected through the same allowlist. Objects remain
linked and the real index remains selected. These checks exclude reflogs. Temporary
metadata is removed on construction/command failures and success; cached mutable
views and real HEAD are never refreshed by an integrity check.

**Submodule commands need their own boundary.** A trusted parent view does not protect Git
subprocesses started inside a populated child. Even `diff.ignoreSubmodules=all` loses to
box-written `.gitmodules` ignore settings; inline submodule diffs also start child Git.
`TrustedGitCommand` therefore enforces one argv policy for operational views, observation views,
private session indexes, pinned transfers and worker-owned staging. Status/diff compare gitlink
HEADs with `--ignore-submodules=dirty`; explicit `all` is preserved. Diff/log/show pin short
submodule output and disable external diff/textconv. Explicit trusted difftools still work.
Worker publication pins push recursion off in both argv and config. Git LFS accepts fetch,
diagnostic env, and only push --object-id <remote> --stdin; identity diagnostics accept only
var GIT_COMMITTER_IDENT. Recursive options (including aliases/abbreviations), generic add/commit/submodule and unknown
verbs are refused. Rebase's internal cleanliness checks override submodule ignore settings;
recursive checkout/fetch and custom strategy/exec options are forbidden. A caller's leading `-c`
settings must be on a typed list (`callerGitSettings`): signing values and the difftool read from
the host's global config, `core.attributesFile=/dev/null`, identity, and the worker's transport
and LFS values. A `filter.*`, `diff.<driver>.*` or `merge.<driver>.driver` from a caller would
define a command a box-written `.gitattributes` selects, so it never launches
(`TestHostGitRefusesCallerDriverSettings`).

`forkctl.ForkWorktreeClean` checks populated children through their own views before parent
status. Landed cleanup, `fork rm` and `fork --fresh` share it; removal and recreation repeat it
under the lifecycle lock after confirmation. An unreadable child counts as dirty, and explicit
`--force` retains its existing override for removal/recreation. Ordinary
fork storage uses the same per-child principle while accepting `.git/modules` metadata; session
companion custody still requires independent child metadata. Private session staging uses
`update-index --add --remove -z --stdin` on literal changed paths instead of add's recursive diff
scan. It preserves staged changes, conversions and the agent's real index. Ref-only commands
have a separate runtime policy so they cannot bypass view isolation for content reads: it accepts
only the exact argument shapes host code passes (`refOnlyShape`), never a verb alone, since
`remote update` would fetch with the box-written config's credential helpers and `config --global`
would write the host's own configuration.

`TestHostGitCommandsUseSharedBoundary` parses production Go and pins each reviewed raw Git
constructor and low-level trusted constructor by exact call expression. New or changed calls
fail, including additional calls inside an existing wrapper. New ordinary callers use GitCommand;
private-metadata exceptions require explicit review and a reason. Dynamic executables require
review regardless of variable name. Constructor function values and forwarding wrappers are
forbidden independently of the allowlist: approving an assignment cannot approve its later calls.
A method value's receiver type is read from the source, including a call's declared result type
(`newLauncher().forward`), and every direct call that hands a literal git to a generic command
wrapper (one that forwards its caller's executable) is pinned for review like a raw constructor.
Only literal non-Git executable names are excluded. Release metadata queries use observation
views; remote tag lookup uses fresh private metadata and an explicit workflow-owned URL, with
no checkout config or origin resolution. Test-only Git setup is outside the source check. This source check is a guard
against accidental bypass, not a proof about arbitrary shell programs or mutations to exec.Cmd.

**Every host git command has an end.** Git opens a repository's index, refs and objects with
blocking opens, and a FIFO a box puts at one (`.git/packed-refs` held git 2.39's `update-ref`)
holds git forever, while many callers pass `context.Background()`. `boundedGitCommand`, the one
constructor behind `TrustedGitCommand` and `GlobalGitConfig`, stops a command whose context sets no
deadline at `gitStallLimit` (15 minutes); `GitStalled(cmd, err)` turns that into "git did not
finish in <dir> within ..." and the central helpers (forkctl, cli, tasks and loop `git.go`) pass
errors through it. A command a person sees (stdin or stdout the terminal: a pager, a signing
prompt) is left to run. Inheriting coop's stdin is not enough: the signing helpers pass it on every
rebase, and in an unattended loop it is a pipe or `/dev/null`, so that rebase is stopped too.
`GlobalGitConfig` reads `git config --global --includes` from `/` with a git dir that
cannot exist, so it never searches a box's repository from coop's working folder. Git follows the
global file's `[include]`s itself (identity, signing and the editor all come through it, as for the
person's own git), but `includeIf "gitdir:"`/`"onbranch:"` cannot match without a repository and no
repository config is ever read: trust still starts only at the global file.
Its answers are kept for the process while the global files and `HOME` hold the same bytes
(`globalGitConfigState`). A file that may include others is never cached, so git reads it each time.

**A commit of chosen paths, with no hook.** `coop init --commit` commits the setup files on the
person's yes, and it is no exception to the view: a hook is code in a folder a box can write
(`.githooks`, which setup itself points `core.hooksPath` at), so `git commit` is never run on the
host. `commitPaths` (`internal/cli/init_commit.go`) uses plumbing the view already allows:
`read-tree`, `hash-object`, `update-index --add -z --index-info` and `write-tree` in an index file of co:op's own,
`commit-tree` with `-c user.useConfigOnly=true` (the identity the view's config and the global
config name, refused when there is none), `update-ref HEAD <new> <old>` through
`GitRefCommand`, then `ReviewedIndexUpdate.Apply` merges the two trees on the live index with
`read-tree -i -m`. Coop verifies staging under the index lock and leaves working files alone.
`Check` first tests the same merge against a disposable index before signing, so no lock
spans a prompt or signer. `forkspace.GitCommandWithIndex` (`gitindex.go`) uses `GitCommand` with
`GIT_INDEX_FILE` naming the caller's own index, for `read-tree`, `update-index`, `write-tree` and
`ls-files` only. It adds no constructor: it sets one variable on the command `GitCommand` built.
Desktop setup requests `--sign`, which adds `TrustedSignArgs` and `commit-tree -S`.
The CLI default stays unsigned. Review signs its new tree with `-S` in the
sanitized Rust operation view. Only the separate Sign action rewrites history.
Keep signer arguments out of errors. The output says `Hooks:  not run` and `"hooks_run": false`, so nobody takes the project's checks
as having seen the commit. Git never reads the paths it commits. The digest is of one read of each
path (`readPaths`: an `Lstat`, then a link's target, or one `O_NOFOLLOW|O_NONBLOCK` open through
`os.Root` that refuses all but a regular file, so a FIFO is refused, never waited on). Those bytes
go in with `hash-object -w --no-filters --stdin` and `update-index --index-info` with the mode
read (100644, 100755 or 120000), so no `.gitattributes` conversion (eol, ident,
working-tree-encoding) and no file swapped after the read can change them. Before `commit-tree`
it reads the stored blobs back (`cat-file blob`) and refuses unless they have the digest
(`stillShown`). A setup file over 1 MiB is refused (`setupFileLimit`): every plan reads them.
The plan shows the person the setup files' names only, never their content or a link's target,
so the digest binds the bytes co:op digested, not bytes a person saw. With a `.gitattributes`
`text`, `eol` or `ident` attribute the raw bytes are committed, so `git status` can show such a
file modified right after the commit; that is deliberate, since the committed bytes must be the
digested ones. `coop init --commit <digest> --tool-versions` is the same commit of the one path
`.tool-versions` ("Add .tool-versions"), always as mode 100644, from the same single read (with a
64 KiB limit) whose text the plan shows. It also checks that the person's index has no other
version of the path (`ls-files --stage`), and again before step 4, which would replace a staged
version without a word.
`commitPaths` moves the branch `symbolic-ref -q HEAD` named at the start (`--no-deref HEAD` when
detached), so a branch switch during the commit cannot move another branch.

**Git a person is told to run in a fork.** No co:op command runs a person's interactive Git (a
conflict resolution, a go-back reset) through the view, so the advice cannot use it. Every such
command comes from `forkctl.ForkGitCommand`: `git -C <fork>` plus `GitHardening`
(`forkspace.PersonGitArgs`), and each block that prints one also prints `forkctl.ForkGitDrivers`,
the fact that filter and merge drivers the fork's config names still run. A fetch in a fork also
runs the transport programs its config names (`remote.<name>.uploadpack`, `core.gitProxy`,
`core.askPass`, `credential.helper`), which `GitHardening` does not blank, so co:op never prints a
fetch for a fork: a shallow fork's refusal (`forkctl.RefuseShallowFork`,
`loop.RefuseShallowHistory`) sends the person to `git fetch --unshallow` in their checkout and a
new fork. co:op cannot do that fetch itself either: `fetch --unshallow` under the view succeeds but
unlinks the view's `shallow` link, not the fork's file, so the fork stays shallow (measured
2026-12-14). Run inside a fork's own folder (`tasks.ForkFolder`, from
`forkspace.ResolveProjectBinding`), the loop's start and `auditShallowRefusal` name the project's
checkout by path (`git -C <checkout> fetch --unshallow`), never "this checkout". The desktop setup
page follows suit: `coop init --plan --json` names a fork folder's `fork` (name, checkout), and the
page then offers no fetch (`Plan::offers_fetch`) and opens the checkout instead.

**Implicit fetches.** A command that never asks to fetch still fetches when the repository is a
partial clone (`core.repositoryformatversion=1`, `extensions.partialClone=<remote>`,
`remote.<remote>.promisor=true`) and lacks an object it reads: `reset --hard`, `checkout` or a rebase
that needs it starts a child `git fetch` from the promisor remote, which runs that remote's
`uploadpack` (or proxy, askpass, credential helper). An agent writes all of that config and can
delete a loose object. `PersonGitArgs` therefore ends with `personNoTransport`:
`-c protocol.allow=never` plus `protocol.<name>.allow=never` for file, git, ssh, http, https, ftp
and ftps, because a repository's `protocol.<name>.allow` outranks `protocol.allow`. The child
inherits the `-c` values, and the policy is checked before any transport program starts
(`TestForkGitCommandStartsNoLazyFetchOfTheFork` reproduces the lazy fetch on Git 2.39 and shows
the unpinned command runs the planted upload-pack). A remote helper with another name
(`<name>::<url>`) needs a `git-remote-<name>` on the person's PATH; its protocol is refused only by
`protocol.allow=never` unless the repository allows it by name. The pins are not in
`GitHardening`: co:op's own fetches between its repositories use the file transport.

**Sparse checkout reaches one command.** The projected config leaves out the sparse keys, so reviews,
policy scans, checks and fork checkouts cover every file. Only the fast-forward of `coop fork merge`
honors them, and only the project's: `ReadSparseCheckout` (`sparse_checkout.go`) reads
`core.sparseCheckout`, `core.sparseCheckoutCone`, `index.sparse` and `info/sparse-checkout` as data,
and `SparseCheckout.MergeCommand` passes them with `-c` and a copy of the patterns in the view, which
stays there: without a pattern file Git writes everything. A box can write those files, so a review
records the selection's hash with the fork's generation (`<name>.sparse.json`), and `checkSparse` in
forkctl refuses a merge whose selection differs from it, or changed since the merge began. Only a
person replaces a different record: `coop fork review` at a terminal (`personReadsReview`) shows the selection and what it leaves out
(`SparseCheckout.LeftOut`, computed by Git in an empty scratch repository), and
`coop fork merge --sparse-checkout <digest>` takes the one the review JSON showed. `--json` and the loop
only add a first record; `--stat --json`, which the desktop app runs unattended, records nothing.
With sparse checkout on, Git's merge writes over untracked and ignored files that it otherwise refuses
to touch (seen on 2.39: unpack_trees turns the refusal into a warning), so `sparseOverwrites` refuses first.

**The desktop app's counterpart** (`gui/src/git.rs`). The Rust app cannot call forkspace, so it
lays out the same kind of view itself, in `app/` under the same root (`COOP_GITVIEW_ROOT` or
`<state>/coop/gitviews`), which the box fence already covers; `SweepGitViews` ignores `app/` (its
names are not 16 hex digits), so the app sweeps its own per-command `op-<pid>-<n>` views of
windows that have quit, and reader views whose repository is gone. The allowlist is forkspace's
less `core.bare` (the app always sets `GIT_WORK_TREE`) and less `remote.<name>.prune` (so the
pinned `fetch.prune=false` holds), plus what a person's checkout needs: `core.sparseCheckout`,
`core.sparseCheckoutCone`, `index.sparse` (with `info/sparse-checkout` linked),
`remote.pushDefault` and `url.<base>.insteadOf`/`pushInsteadOf` (`protocol.ext.allow` stays
pinned to never). Pins add `core.commitGraph=false` and `fetch.writeCommitGraph=false`, as Go's.
Readers (`git::read`/`reader`) share one view per git dir, refreshed by reading the config and HEAD
bytes, and run with `GIT_OPTIONAL_LOCKS=0` and `GIT_ALLOW_PROTOCOL=none` (git 2.39 has no
`GIT_NO_LAZY_FETCH`), so a partial clone's missing object is never fetched; the commit page says
so, from the `.promisor` packs (git 2.39 records `remote.<name>.promisor`, not
`extensions.partialClone`). `lfs` is linked into the view, never copied.

The person's commands (`git::op`) are fetch, pull and push only, plus `worktree remove`; `push
-u`, `worktree add` and anything else is refused, because config written in a throwaway view is
lost. They run with `GIT_ALLOW_PROTOCOL=https:http:ssh:git`: a local path, `file://` or a
`<name>::` helper runs git on the host in a folder the box can write, and a push there runs that
repository's hooks, because receive-pack drops `GIT_CONFIG_COUNT` and with it the hooks pin (Go
refuses the same with `protocol.allow=never`). A refused transport adds `git::LOCAL_REMOTE` to the
failure. The app's tests reach their folder remotes through a stand-in ssh named in the test
person's global config (`git::tests::person_over_ssh`). A repository with
`objects/info/alternates` naming anything outside its own git dir, or any `http-alternates`, is
refused for fetch, pull and push: a fetch would advertise the other repository's tips as `have`
lines and a push could send its objects. Readers still follow alternates. Each gets a view of its own plus `GIT_CONFIG_GLOBAL` = the person's global config flattened
by `git config --global --includes --list` with `GIT_DIR` = the real git dir, so an `includeIf
"gitdir:"` identity or credential helper still applies; system config is read as is. Repository
transport keys (`credential.*`, `http.*`, `core.sshCommand`, `core.askPass`, `core.gitProxy`,
`remote.*.uploadpack|receivepack|proxy`) are dropped, and a failed command names the ones the
repository set. A push of an LFS repository (an `lfs` folder, or `filter=lfs` in the top
`.gitattributes`) runs `git-lfs push <remote> HEAD` first under the same view, because the pre-push
hook that would upload the objects never runs; no git-lfs on PATH refuses the push. When the
`Run` drops, a stopped rebase or merge is aborted (its state lives only in the view), then HEAD,
ORIG_HEAD and FETCH_HEAD go to the real git dir under git's `.lock`, only if the git dir's dev/ino
is unchanged and (for HEAD) the real HEAD is still the bytes copied in; the stamps are compared
after the lock is taken (the `.lock` is created before that check, so a refused write leaves
nothing but the removed lock). `packed-refs` and a new `shallow` need no write-back: git's lockfile
follows the view's links. A `shallow` that `--unshallow` unlinked is deleted in the real git dir
over the same stamp. An op view has its own empty `logs/`: the store-link check runs once, before
git waits on the network, and an agent that turns `logs/HEAD` or a `logs/refs/…` file into a link
to a shell startup file meanwhile would get a reflog line of its own text (a branch name, a
configured name) appended there. So the app's Fetch, Pull and Push leave no reflog line; ORIG_HEAD
and FETCH_HEAD still allow an undo. Readers keep the reflog links, as they write none. The same
check-then-use window remains for `packed-refs` and `shallow`, which git's lockfile rewrites
through a link (shas and ref names; the app never deletes a ref, so a fetch does not rewrite
`packed-refs`). Go's views have the same window, but their writes follow no network wait. Hooks are pinned off for every command, the person's global ones
and git-lfs's pre-push too. Submodules are outside any view: `diff.ignoreSubmodules` loses to an
in-tree `.gitmodules` `submodule.<name>.ignore=none` (measured with a planted clean filter), so
`submodules_off` adds `--ignore-submodules=all` to status/diff and `--recurse-submodules=no` to
fetch/pull/push. `git worktree remove` edits the worktree list, so it runs on the real git dir
with `--force` after the app's own clean check under the worktree's view (git's check is a `git
status` child with the repository's config); the folder can change between the check and the
delete, the same race git's own check has and Go's removal has.

`locate` mirrors `resolveGitDirs`: `.git` is read with `symlink_metadata`; a `.git` folder with a
`commondir` is refused; a `.git` file or link is followed and must prove itself from the other end
(a linked worktree's git dir in `<common>/worktrees/` whose `gitdir` backlink, resolved against the
git dir when relative, names this folder's `.git`; or a submodule's git dir in the `modules/` of
the repository above whose `core.worktree` names this folder). A link to a plain `.git` dir, and a
`--separate-git-dir` pointer, are refused. `check_store_links` ports `checkStoreLinks`: no link at
objects, objects/info, objects/pack, objects/<xx>, refs, reftable, packed-refs, shallow, index,
lfs, logs, logs/HEAD, info/sparse-checkout (and a linked worktree's own index and logs), none
anywhere under refs/, logs/, reftable/ and objects/pack/, and a HEAD link only into refs/. Not
mirrored: the bounded reads of `packed-refs`/index (git opens those itself). Alternates are
followed, as in Go, so a fetch runs `git for-each-ref` in the repository an alternate names, with
that repository's config: a FIFO include there stalls the fetch until the app's 300 s limit.

A new piece of advice that writes `git …` or `cd <fork> && git` by hand reopens the hole that an
agent can force a conflict to get printed.

The desktop saves a PR link in private app state for each published fork.
GitHub comparisons start at the last shared commit so private local commits
stay local. Pull fetches the PR branch into a temporary Git directory using
the fork's object store. Only the checked fast-forward runs in the fork's
write view. Pull and checkout edits keep the companion CLI's stdin open
to hold the fork lifecycle lock for the duration of the write.

**The desktop app's view hides the state git's own refusals read.** A command under
`gui/src/git.rs`'s `OpView` sees a git dir with no `worktrees/`, no `MERGE_HEAD`, `rebase-merge`,
`rebase-apply`, `CHERRY_PICK_HEAD`, `sequencer` or `BISECT_LOG`, and with the repository's config
filtered. So git under the view does not refuse what plain git refuses: a switch during an
unfinished merge or rebase, a switch to or delete of a branch another worktree has checked out
or is rebasing. A new command that moves HEAD or refs must make those refusals itself from the
real files, as `branch_op` does (`checkout::ensure_no_operation`, `checked_out_elsewhere`). Two
more consequences seen with `git switch` and `git branch -d`: what git writes to the view's own
files is lost (the `branch.<name>.*` config removal, the reflog removal, the "moving from" line
of `logs/HEAD`), and on macOS a ref in `packed-refs` whose name differs from a loose ref only in
case names the same file, so a delete of `Main` removes `main` (`same_file_name` refuses such a
pair). `finish` carries HEAD back only when the real HEAD did not move, so a caller that needs
the switch to have happened reads HEAD afterwards.

The view ignores replacements when it reads objects. A host program can still use them.
`ObserveReviewBase` binds the sorted logical replacement names, IDs and symbolic
targets in the same snapshot. Packing refs and adding unrelated tags keep the review
valid. Omitting an empty set keeps existing approvals valid in an ordinary repository.
Signing compares the same mapping before planning and under the ref authority lock
just before moving the branch. A mismatch leaves the original commits in place.
The lock coordinates Coop controllers only. The branch update compares its old ID,
and does not lock an entire namespace against an external Git client.

### Recovering a published setup commit

The private setup receipt names the parent, branch, tip, tree delta and original
index generation. A retry verifies the commit and checks only the selected paths.
If they already match, no staging change is needed. On both first publication
and retry, prepare the two-tree merge in a snapshot. Only a snapshot with a
verified split input may override the normal split policy. Use the existing
base and reject a new base or an oversized pair. Under the live index lock,
recheck the checkout, original staging generation, operation markers, lock
identity and prepared bytes. Sync the directory before retiring the receipt. An absent index requires an explicit empty index
in the snapshot. Otherwise Git assumes a first checkout and stages unrelated paths.
Preserve another writer's lock. A process killed while holding its own lock can leave
an ordinary Git lock for the owner to inspect. See [[init-plan-runs-on-a-mirror]].

### Local command review

The session status stream and the local command lists in fork review, loop reports
and `coop secrets find` use `ReviewStatusCommand`. Run `ls-files -v -z` in the
fresh private index. Clear assume-unchanged for marked paths there and skip-worktree
for present files only. An absent sparse tree remains absent, including descendants
of a directory replaced by a file. The original flags, staged blobs, split base and
user index stay as they were. Preserve the index time both when copying it
and after clearing flags. Git can otherwise miss an equal-size edit made
in the same second as checkout. Local Git reads use the checkout’s bounded
`info/exclude`, including a link into the project. A linked worktree’s limit
is its common Git directory. A failed command review leaves the scan verdict
alone and prints a separate note in a Git checkout.

### Publication during a Git operation

`CheckGitPublication` inspects the worktree's own Git directory. A clean
index can belong to a paused merge. A sequencer can pause between commits.
The real operation markers, bisect start and index lock count even when a
private view omits them. A linked checkout does not block its siblings.
Setup checks again after signing and before applying its staged delta.
Signing checks before requesting a key and just before moving the branch.
An ordinary fork checks before starting work and again under ref authority
after its gate. A reviewed task that pauses there keeps its approved journal
for retry. When the branch already contains the commit, recovery can finish
bookkeeping without another fast-forward.
Check the real fork as well as the destination. Before beginning or
aborting a private rebase, a clean index cannot rule out a paused Git
operation. Refuse before writing a new task receipt. Recheck before and
after project checks. A failed gate records the need to restore the
reviewed commit. During recovery keep the original parent until that
restore succeeds. Compare the recorded tips, staged tree and working
files, then use a two-tree checkout and compare-and-swap the branch.
This handles interruptions on either side of the file update. Unrelated
commits or resolutions must survive. Automatic removal inspects every
populated submodule for paused operations and index locks too.

An ordinary merge pins its full branch ref (or detached HEAD) for the
command, including mixed batches. Each fork uses its own parent commit
and the commit sent to its checks. Both fast-forwards verify the fetched
ref and pass the exact object ID to Git. An older pending task journal
without a branch adopts the selected destination on its first retry.
These reads cannot reserve the checkout against a later external edit.

## Capturing staging and live saves

The desktop can pack reachable history in the background once the editor
is serving and idle, even if the user never sends a prompt. A holding box
cannot consume this opportunity. Only a completed turn can trigger a
publication scan or restart. Other editors first try after a turn.
A busy host lock defers packing to a later turn. A one-minute deadline
bounds the work.
Only standalone stores with at least 1,024 unpacked loose objects qualify.
The private Git view writes a new pack, then installs it without replacing
existing files, index last. It never prunes objects or changes refs. Later
private exports still select and copy their own authorized object sets.
They reuse packed deltas without a new delta search. Level 1 compression
trades extra space for faster exports of loose history on the first start.

`CapturePrivateIndex` uses the copied index that supplied the first generation
check for the stage list, intent-to-add comparison and sparse flags. Only the
candidate index receives the rebuilt entries. An independent final view checks
the live generation again, including a split base. Changing the live index
during the sparse callback must invalidate the result.

Ordinary edits can stream a digest up to the 128 MiB source limit.
Git comparisons charge each version to one shared 128 MiB budget.
A streamed state has no review bytes. Read startup paths and newly
named helpers with the 1 MiB reader before offering or applying a
proposal. Services keep their streaming baseline for larger bundles.

The live watcher checks the two independent Git views in parallel at each
barrier. Each view pins HEAD and refs before reading the tip and replacement
refs concurrently. An editor can reuse the parse of identical Git config
bytes. It still reads each file and checks both indexes for every transfer.
After a transfer the watcher updates the destination stamp only from a
fresh read matching the saved digest and mode. Keep the sender's stamp so a
concurrent save there schedules the next scan. A post-rename stat alone can
hide a second edit of the same size.

For ordinary ACP saves the watcher may compare the checkout identity at
the original commit after proving it is an ancestor in the same Git view.
Store identity, symbolic HEAD and replacements still have to match.
Recheck the actual tip and index on both sides at transfer time. Keep
this comparison out of Git publication and out of other worker types.

A formatter can save again between the exchange and the final name check.
Only live sync can accept the specific superseded result after a verified
replacement. It requires a pinned parent, no remaining link to the installed
inode and a new single-link ordinary file. Record the bytes just transferred
before the next path can interrupt the batch. Queue the newer version for
another comparison. Approvals, publication and recovery remain strict.
After the initial scan on open or resume, the watcher starts a 150 ms
timer. During editing, each successful ACP transfer waits only for the
duration of the directory walk, with a 25 ms minimum. Other workers get one
early scan for a formatter reply and wait the full elapsed time after a
second transfer. Idle and failed scans keep the 150 ms minimum.

The sharing fingerprint keeps the hidden folder and omits entries that
only inherit its Secret flag. Always look up the parent in the full set of
flags. The inventory still records every hidden object and its aliases.
On resume, match older fingerprints exactly and keep the saved identity
until the editor has finished any pending publication.

Apple Container can cache the old path for a second after an exchange,
even when the host editor saved in place. Keep the atomic exchange and
conflict checks. An in-place copy can truncate a competing formatter save.
The pinned guest kernel turns a failed read-only open of an existing
regular VirtioFS file (ENOENT or EACCES) into one full lookup with
permission checks. Do not retry writes or grant permission to the old
inode. Run the Apple subtest of TestFilesystemBoxRunRuntime after
changing this path. A final read alone misses the stale interval.

On a Docker Desktop bind mount, Git can stop the second pick of a
rebase with a local changes warning. In the generated hooks fixture,
`box.Run` mounts the disposable repository directly. There is no live
sync writer. A plain Docker control showed a different inode in the
index and on disk despite matching content, mode and mtime. Preserve the
paused checkout for inspection. Never assume the warning is spurious.

### Box author warning

The system settings belong to the image. The private launcher also applies saved settings and
resolves includes. Only the guest Git sees all three layers together. Keep this advisory check
after relay selection and before launching the workload, with diagnostics on stderr and no values.

## Changelog

- 2026-12-29 — Sessions wait for the look at the forks, and a box can make its fork slow or hang Git (a pipe in the
  place of an object). `recordForkPointers` takes the caller's context and `forkLookLimit` (10 seconds) for all
  forks together. What it does not read in time is unread. `unreadLooks` keeps a slow unread look in memory: the next
  brief look comes after 3 times its duration, or 30 times while the tips stay. `coop lfs`, and a rebase, land or
  removal of that fork, have 10 minutes, and what they read is on record for the sessions. A publication asks for
  the size stores and the commits' pointers (`WithholdAbsentLFS`, `SaveStaged`) only when `PublishChangedLFS` saw a
  pointer in one of the versions, whatever the attributes say. A task worker's commit still costs one `git log`:
  its versions are read after Git's checkout conversion, where `working-tree-encoding` can hide a pointer. A saved
  publication checks the sizes again (`checkSizes`), since the project can have got the payload meanwhile.
- 2026-12-29 — Git LFS deletes a stored payload when a checkout meets a pointer to its hash with another size, in
  any form it reads, size 0 too (`TestGitLFSRemovesAPayloadForAWrongSize`, with the real program). `lfsSizes.check`
  compares a pointer with the project's stores, also an `lfs.storage` from the project's own config, on each way
  from a box into the project: `WithheldLFS.Save`, `CopyLandedLFS`, `WithholdAbsentLFS`, `PublishChangedLFS`, and
  `CheckLFSSizes` before `review/<name>` moves. A new way in needs it too. An edit stays held
  (`sourceChanges.Refused`). A person's own pull of a pushed fork is not checked.
- 2026-12-29 — A fork's commits also reach the project by push, pull request and pull, squashed or not, so no
  land sees them and nothing in the pulled history tells them apart. `recordForkPointers` therefore reads the
  pointers of every existing fork of the project, in all its worktrees, whenever the withheld record is asked
  (`readWithheldLFS`, every write of the record, and an open `WithheldLFS` at most every 2 seconds).
  `RecordForkPointers` does it for one fork before a rebase and before the workspace is staged for removal,
  when its commits can go. `<name>.pointers.json` holds the project's commits that the clone came with (written
  before the first box and before any look at the forks), what was read, and a digest of `forkTips`, so an
  unchanged fork costs one `git show-ref`. A person can push any ref by its full name, or from a linked worktree,
  so `forkTips` takes every ref, and `worktreeTips` reads the linked worktrees' HEADs and own refs from the files,
  which the view leaves out. What the clone came with besides branches (`Clone`: tags, review branches) needs no
  look and proves nothing. What the fork fetched
  from the project (`fetchedCommits`: a remote-tracking branch named like a project branch, or a tag that both
  have, which a local branch of the project contains at the first look) is the project's work. It proves a payload
  for the fork commits that go back to it (`forkCommits`) and for later looks (`Fetched`). A look takes such forks
  last, and none while a fork is unread, since the fetched commits can be another fork's work, pulled. Otherwise
  proof comes only from the first commits and from `<name>.bases.json`: a newer commit of the
  project can be the fork's own, pulled. A project without a stored payload (`mayHoldLFS`) reads no fork. A box
  can break its own fork, so one that Git cannot read (`unreadFork`) must never fail a session, a new fork,
  another fork's rebase or a sync: `withheldPayloads.has` then says yes to every payload, copies get pointers, and
  the reason (`WithheldLFS.Waiting`, `WaitingLFS`) goes to a warning, the editor's held files and `coop lfs`. An
  open session keeps contents it has, and `sourceEdits.holdWaiting` compares the waiting files again at the end.
  The project's own files after a land do not wait (`landedPaths`). Meanwhile a new entry of the record takes proof only
  from before the unread forks (`provenBefore`). Only a rebase or land of that fork itself is an error. `coop fork rm`
  removes it unread, so what only its unread commits name is then given. Skip a fork only when its folder has no
  repository and it has no record. With a record, a missing `.git` or a repository without a commit is unread: a
  box can move the repository down. The view refuses links that plain Git follows, so its refusal does not mean that nobody can push. Not seen: a commit that no ref or
  checkout has at any look (pushed by its hash, or removed after the push), a second repository in a folder of the
  fork while the first one stays, and a fork's submodules. A fork's commit that the
  project pulled before any look counts as fetched once the fork shows it that way too: after a `git fetch` in the
  fork, or when its box wrote `origin/main` itself. A rebase onto a squash of the fork's work, also before any look,
  leaves nothing of that work to see. A project commit that no local branch has any more at the first look counts as
  the fork's. A fork from before this record has only its
  `origin/*` branches as the start, which its box could have moved, and they prove nothing. A hash that only a
  fork named is `unlanded`: its payload is missing, so an isolated fork still does not land without it, until
  the project's own commit names it.
- 2026-12-29 — Git LFS fills more pointer forms than it writes: CRLF, blank characters around, old version
  lines, `size +5` (`lfsrepo.OtherForms`, checked with the real program). `lfsPayloads` finds the hashes in all
  of them. Use it wherever a pointer decides what a box must not get, and `ParseLFSPointer` only for giving.
- 2026-12-29 — `coop lfs release` keeps the hash in the record's `released` list. No later pointer of a box puts
  it back, and only that command writes there.
- 2026-12-29 — Who may prove that a named payload is the project's. A pointer that a box saves as a plain file
  syncs at once, and `WithheldLFS.Save` puts its hash on record before the file is in the project, unless the
  box's own store has the payload. `SaveStaged` does the same for a session's index. The record then keeps
  the commits that already had the pointer as a Git LFS file: one of HEAD's history, else up to 8 of the other
  local branches. While HEAD contains one, the payload is not withheld (`withheldNow`), so a restored old
  picture works at once, and another branch's picture works after its merge. The proof is taken once, at the
  first record. Each way from a box into the project records first, so a commit that exists then is
  older than the box's pointer. A later commit proves nothing, since it can hold that pointer, and an entry is
  never looked up again. These prove nothing either: remote-tracking branches and `review/*` (a box's
  commits get there without a land), the commits of the land itself, a path outside Git LFS, a pointer form that
  co:op cannot parse, and a branch that is not merged. After a squash merge of another branch the hash stays on
  record. An entry leaves it when a box brings the payload, or a person runs `coop lfs release` at a terminal
  or presses Release in the desktop app (`--digest --yes`).
  A record that cannot be read holds back only the Git LFS files of a running sync. Every new copy refuses.
- 2026-12-29 — The project's own file can hold a withheld payload: the person's `git lfs checkout` or `git lfs
  pull` fills it. `WithheldLFS.Pointer` finds such a file by its content hash and by the pointer that HEAD or
  the index has at its path. A private copy starts with the pointer (`pointWithheldFile`). Its index came with
  the payload's size, which makes `git status` report a change, so `SettleIndex` drops the size. The live sync
  reads the project's file as that pointer (`sourceEdits.sharedView`), so filling it is no edit and an edit
  still travels, also over the size limit. Read a project's file for sync only through `readProject`, `readEdit`, `checkEdit` or
  `readReviewed`. The rule needs the path: a box can name the hash of any file it read. So a file
  that the person changed after filling it travels as it is, and so does an untracked copy of a filled file
  under another name. A file in a submodule is looked up in the submodule's own HEAD and index, on both
  records (`WithheldFiles`). An upload to a fleet
  worker refuses a withheld pointer.
- 2026-12-29 — After a killed merge, `UnhydratedLFSFiles` asks the withheld record: a pointer that landed as
  one is no leftover. Only `HydrateLFSFiles` still skips it, for the files `DehydrateLFSFiles` just emptied.
  `git lfs checkout <path>` takes a pattern that matches in every folder, so a printed one starts with `/`
  and escapes `*?[]` (`lfsCheckoutRow`). A new fork reads the record again after its clone and starts over
  when a land wrote it meanwhile.
- 2026-12-29 — `TestProjectLFSStoresAreReadInOnePlace` counts the reads of each function and sees `git lfs`
  itself. `TestGitWritesNoLFSFilesByItself` finds each Git command that writes files and wants
  `CheckoutEnv`, `IndependentGitEnv` or an environment without the person's config: Git LFS runs inside
  such a command and copies from the person's `lfs.storage`. Both read source text, so neither sees a
  command or path built from variables.
- 2026-12-29 — A text review without a terminal keeps a different sparse record and warns.
- 2026-12-28 — Sparse merges: the record is per fork generation, and only a person accepts a changed selection.
- 2026-12-28 — A merge honors the project's sparse checkout, as reviewed. It used to write every changed file.
- 2026-12-28 — A view never finds the repository's Git LFS store. A command that writes files under one
  runs with `CheckoutEnv`, then `HydrateLFSFiles` writes the payloads. `VisitStatus` and `HasChanges`
  compare a payload with its pointer in Go, since a filter named only by the project's config stays out;
  `DehydrateLFSFiles` puts pointers back first where Git itself must see such files as unchanged.
  A fork can commit a pointer to any hash, and the project's store, or a shared `lfs.storage`, holds
  other work too. So every payload that goes from the project toward a box comes through an `LFSSource`:
  `OwnLFS` reads only the box's own `.git` folder and follows no `gitdir:` or `commondir`; `ProjectLFS` gives
  only what a commit of the project names, one the host knows and never a merge base read in the fork
  (`<name>.bases.json` lists the commits co:op put a fork on). `TestProjectLFSStoresAreReadInOnePlace`
  fails when another function reads a store. The seed of a private checkout (`seedWorkingStore`) asks
  the record itself.
  A land, and the publication of a task's or session's commit, record the hashes that the commits name
  without the box having the payload (`.lfs-withheld.json`, one for all worktrees). No `ProjectLFS` gives
  those, and a copy leaves their pointers instead of failing, until a fork brings the payload. A pointer
  that only Git LFS can read (CRLF, no final newline, the hawser version line, an extension line) is refused at the land.
  Only a new fork and a fork's checkout read a shared `lfs.storage`; the other copies read `.git/lfs`.
- 2026-12-28 — One launch asked for the global config 8 times for 4 values. Unchanged files now answer from memory.
- 2026-12-28 — One parse per config and process: a `coop run` started nine config parses for two configs, now two. Editor checkouts share the same cache.
- 2026-12-28 — Git LFS stores under a view in the view's own `lfs` folder: every `git status` that must
  read an LFS file leaves a full copy there. A merge now empties the parent view's (`DropViewLFSPayloads`).
- 2026-12-28 — Measured both directions of ACP sync with a staged draft. Checked that the draft survives further saves before either side commits.

- 2026-12-28 — Reproduced a failed Zed reload after two test runs wrote hidden logs. Kept the same checkout across these writes.
- 2026-12-27 — Traced alternating Zed saves through the live watcher and removed the second delay after consecutive editor transfers.
- 2026-12-27 — Verified editor saves across staging and same-branch commits, including a mid-transfer index change.

- 2026-12-27 — Measured fresh and packed exports. Checked desktop startup
  without a prompt, staged objects and exclusion of unreachable objects.

- 2026-12-27 — Checked idle Git packing, repeat skips and independent private exports.
- 2026-12-27 — Skip known private host directories during live source scans.
  The draft still needs a full scan for nested Git stores. Both inventories
  for policy and file identity stay intact.

- 2026-12-26 — Compared the Docker rebase refusal with plain bind mounts and a tmpfs control.
- 2026-12-26 — Recorded the Apple read retry and the live regression test after rechecking both save modes.
- 2026-12-26 — All five explicit branch selection paths use the verified write. Checked
  staged, independent and ordinary resets with both timestamp orders. Pinned setup now
  propagates an incomplete checkout even when the requested branch name already matches.
- 2026-12-25 — verified the guest identity check against the private launcher and effective settings.

- 2026-12-25 — Documented how the split-index fixture maintains v3 coverage across timestamp changes.

- 2026-12-25 — Compared guest reads under both permission modes with
  direct mounts and recorded the limit for Apple file watchers.

- 2026-12-25 — Stream large ordinary edits and Git comparisons separately
  from the bounded startup file preview.

- 2026-12-25 — Separate the walk from the full transfer time for one
  follow-up, then restore the usual backoff even under continuous edits.

- 2026-12-25 — Verified command-local config parsing with changed, malformed,
  cancelled and oversized inputs. Each projection retains its own records.

- 2026-12-25 — Preserve atomic formatter replies through interruption and restart.

- 2026-12-25 — Reuse one verified stage snapshot and avoid rediscovering completed writes.

- 2026-12-24 — Ordinary fork rebases and session comparisons fetch the exact selected parent
  through a private source view. Resolve a recorded branch again before refreshing a rebase.
  A deleted branch must not reuse the previous commit. Preserve unrelated tags and FETCH_HEAD.

- 2026-12-24 — Protect unfinished Git operations in forks and submodules through merge recovery and removal.

- 2026-12-24 — Check the first setup install and recovery under the same lock. Retain the original split base.

- 2026-12-24 — Report local command edits behind Git index hints in the CLI,
  fork, session and loop readers. Checked split and cone sparse indexes, staged
  reversals, linked excludes and paths containing newlines.

- 2026-12-24 — verify setup publication against the original checkout, signed tree and index generation after an interruption. An absent index needs explicit empty initialization to preserve staged deletions.

- 2026-12-24 — signing rechecks logical replacements across a signing prompt.

- 2026-12-24 — Existing ordinary forks separate linked Git objects on writable use.
  The copy and its retry state stay under the private generation authority. Rechecks
  cover a replaced file, incomplete copy, active execution, pack files and staging.

- 2026-12-24 — Ordinary review imports an exact commit with no destination ref. It checks the
  full review branch, including linked worktrees and paused operations, before a
  `--no-deref` update against the expected old object. A tag named after either branch
  stays available without deciding what the gate checks or the person sees. Review cleanup
  leaves a branch alone if a checkout still uses it.

- 2026-12-24. A paused operation also binds its pending messages, merge mode,
  saved work and rebase instructions. Review streams up to 64 MiB across the
  operation. A leftover message alone never starts a merge or blocks publication.
  A changed message requires a fresh decision and stays on disk after approval.

- 2026-12-24. Ordinary fork setup and gated review now avoid local object hardlinks. Existing forks are unchanged.

- 2026-12-24. A merge keeps the chosen branch across checks and verifies the fetched commit. An earlier commit on the same branch no longer passes by ancestry alone.

- 2026-12-24. Signing and both ordinary fork fast-forwards wait for a paused parent operation even with an unchanged branch and index.

- 2026-12-24. Setup mirrors and the temporary index use the private Git snapshot root. Signed setup checks staged paths again after signing.

- 2026-12-24 — A project startup approval follows the current worktree's merge, rebase,
  cherry-pick, revert, sequencer and bisect markers. Only during an operation does it bind
  the exact parent commit too. A fresh decision can resolve a conflict. No Git operation
  file is changed by the review. These checks bind state, so repeating an identical
  operation with identical inputs may reproduce the same digest.

- 2026-12-24 — Keep transient snapshots under the reserved view root and parse local Git,
  submodule and hook configuration from stdin. A shared temporary folder receives no copies.
- 2026-12-24 — Bind replacement refs to a pending review. Reject special files in the
  existing store walk, including linked worktree logs. Git versions differ on whether
  a named pipe under refs is skipped or blocks the read.

- 2026-12-23 — Keep session index export private and distinguish intent-to-add in approvals.

- 2026-12-23 — Include the active split base in private observations and keep writes independent of the Git view.
- 2026-12-23 — Share the worktree operation check between setup and isolated publication.

- 2026-12-23 — Verified setup commit checks against concurrent staging, branch changes and index lock recovery.
- 2026-12-23 — Host-file approvals use one private Git snapshot per observation. The symbolic HEAD binds the branch while staged entries, flags and the cached diff bind the relevant paths. Unrelated staging and same-branch commits can proceed. A busy index holds publication. A change to the common sparse settings, worktree configuration switch, per-worktree file or sparse pattern list requires fresh review. The sparse settings come from the same bounded config parse used for the trusted projection, even for an in-tree linked config.
- 2026-12-19 — the desktop branch menu (`branch_op`): what the view hides from git's own
  refusals, found by its security review and covered in `gui/src/git/tests.rs`.
- 2026-12-17 — Checked setup and Review commit creation, host signing settings, failure handling and retry commands.
- 2026-12-16 — Traced PR tracking, isolated fetch and the host lock shared
  by Pull and fork checkout edits.
- 2026-12-16 — Fork PRs use a separate private Git directory. Only new
  pointer blobs in the reviewed range select Git LFS objects. Verify each
  object's size and SHA-256 in private storage before uploading by ID.
  Native PR attachments and the fallback image branch bypass LFS.
- 2026-12-15 — the desktop app's own view (`gui/src/git.rs`): readers, person commands with the
  flattened global config, write-back, submodule flags, worktree removal; after review, the
  store-link checks, `.git` links and submodule projects as Go reads them, LFS push, sparse
  checkout, push destinations, and the dropped transport keys named on failure; then network
  transports only for ops, op views with their own reflogs, alternates refused for ops (task
  2026-12-14-run-the-desktop-app-s-git-on-projects-without-a).
- 2026-12-15 — the init plan names a fork folder's checkout; the desktop setup page fetches only outside a fork.
- 2026-12-15 — the setup-files commit stores the bytes its digest read, each at most 1 MiB, with their modes, through
  `hash-object --no-filters --stdin` and `--index-info`, and rechecks the blobs; a FIFO is refused
  unread (task 2026-12-15-commit-setup-files-from-the-bytes-coop-showed-no).
- 2026-12-14 — shallow-fork refusals print no fetch into the fork, only the checkout fetch and a
  new fork, by the checkout's path when run in the fork's folder; `PersonGitArgs` refuses every
  transport, which closes the partial-clone lazy fetch; the planted-transport tests run the printed
  commands with a positive control (task
  2026-12-14-give-fork-fetch-advice-that-cannot-run-an-agent).
- 2026-12-14 — `--commit --tool-versions` commits the project's own `.tool-versions` alone through
  the same plumbing, refusing another staged version (task
  2026-12-14-preview-and-commit-only-tool-versions-from-the-d).
- 2026-12-14 — Git advice for a person in a fork goes through `forkctl.ForkGitCommand`
  (GitHardening); swept forkctl, cli and loop: host rebase, merge rebase failure and recovery,
  merge-commit refusal, go-back rows, older-format fork rows, shallow-fork fetch (task
  2026-12-14-stop-telling-a-person-to-run-plain-git-inside-an).
- 2026-12-14 — the four direct `update-ref --no-deref HEAD` calls in sessionsvc (companion,
  submodule, review scratch, review candidate) go through the new `forkspace.GitDetachHead`, which
  `GitDetach` now uses too. None was reachable in the weak state: each folder is made for the call
  (task 2026-12-14-check-the-four-direct-head-writes-in-sessionsvc). Not checked:
  `workerconnector/job_incremental_checkout.go` writes HEAD the same way on the real Git directory
  with `TrustedGitCommand`, outside the view.
- 2026-12-14 — checked every forkspace HEAD writer for the unchanged write `GitDetach` had:
  `CheckoutIndependent` without a branch moved the view's branch the same way and now opens the
  view first; the `symbolic-ref` writers were right (task
  2026-12-14-check-every-forkspace-head-write-for-the-unchang). Read the `update-ref --no-deref
  HEAD` calls in sessionsvc too (companion, submodule, review scratch, review candidate): each runs
  in a folder made for that call, before any rebase under its view.
- 2026-12-14 — `GitDetach` right after a view rebase moved the rebased branch to the commit instead
  of detaching, so a gated fork review whose rebase conflicted counted 0 files; it opens the view
  first (task 2026-12-14-show-the-real-file-counts-in-a-gated-fork-review).
- 2026-12-14 — `GitCommandWithIndex` added for `coop init --commit`, which commits with plumbing
  and runs no hook (task 2026-12-13-give-the-first-fork-the-setup-files-the-desktop).
- 2026-12-12 — `COOP_REPO` retired; the override is code-only and takes the disk's spelling (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-11 — merge's conflict listing turns `diff.autoRefreshIndex` off too (task
  2026-12-11-keep-the-remaining-fork-git-reads-and-listings-f); it was the last work-tree diff of a
  fork without it.
- 2026-12-11 — read-only verbs run with `GIT_OPTIONAL_LOCKS=0`, and `WorkspaceChanges` turns
  `diff.autoRefreshIndex` off, so `coop status`, `coop fork ls` and `coop tasks watch` never rewrite a
  stale index under `index.lock` (task keep-coop-s-read-only-git-reads-of-a-fork-from-w). Probed on
  git 2.39.5 and read in git's master `builtin/diff.c` and `builtin/commit.c`: only status honors
  the variable.
- 2026-11-21 — a repository or submodule config linked to a host file was read through the link,
  and the view projected its remote URLs and identity into host git's config; it is now read with
  `O_NOFOLLOW` and a link is refused. A `HEAD` link through `refs/..` is refused like any other
  link out of `refs/` (`TestHostGitNeverTakesValuesFromAFileOutsideTheRepository`).
- 2026-11-21 — a `commondir` or `gitdir` backlink linked to a host file had its contents quoted in
  the view's error, which a loop writes to the task's log.md in the box's checkout; both are now
  read with `O_NOFOLLOW` and a link is refused (`TestHostGitNeverQuotesAFileAPointerLinksTo`).
- 2026-11-17 — `GlobalGitConfig` follows the global config's includes (owner decision on audit find
  FS-3), and a launch whose global config names no author says so (`launchSections.gitIdentity`).
- 2026-11-17 — the climb paragraph still said redirects are accepted and pointed at a section of
  that name; it now matches the 2026-11-08 rule that refuses them. 2026-11-10 audit, find FS-12.
- 2026-11-17 — a folder with `HEAD` and `objects` and no `.git` passed for a bare repository and
  skipped `checkStoreLinks`, so a box could link its `objects` and `refs` to another repository.
  The bare branch now runs the store check (`TestHostGitRefusesPointersIntoAnotherRepository`,
  bare look-alike case; a real bare clone still works). 2026-11-10 audit, find FS-2.
- 2026-11-16 — the stall limit's exemption tested whether a command inherited coop's stdin or
  stdout, not whether a terminal was there, so an unattended loop's signing rebase had no limit.
  `inheritedTerminal` now asks the handle (the same ioctl `internal/runtime` uses, because
  forkspace may not import `internal/ui`). 2026-11-10 audit, find FS-6.
- 2026-11-06 — views follow `XDG_STATE_HOME` (`GitViewRoot`, also used by the sweep and the box
  mount fence), so a run with its own state folder no longer writes a view into the real one; QA
  found a scratch repository's view in the owner's state (task
  keep-coop-state-under-xdg-state-home-or-document).
- 2026-11-04 — dropped the retired `DriverNeutralizer` and the helpers' old per-package copies from
  the body, and named `gitDirsOf` where it said `repositoryOf` (not a function in the code).
  Verified against internal/forkspace/gitview.go and gitcommand.go.
- 2026-10-18 — caller `-c` settings are a typed list, ref-only commands accept exact shapes only,
  and the source guard resolves call-result receivers and pins git calls through generic wrappers
  (task 2026-10-17-tighten-the-host-git-guard-against-wrapper-calls).
- 2026-10-18 — the git read/run helpers live once in forkspace (GitOut, GitOutErr, GitOutput,
  GitRun); box's fileUntracked runs through the view (task
  2026-10-15-replace-copied-git-and-random-id-helpers-with-on).
- 2026-10-18 — a view parses the repository config only when its bytes changed: a session review
  ran 239 git processes, about 100 of them parses, and now runs 177, 44 of them parses (task
  2026-10-06-internal-sessionsvc-s-race-run-takes-15-to-20-mi).
- 2026-10-18 — the task audit reads history from the project its caller resolved, so member and
  --tasks queues of a home-folder project complete and unblock reopened tasks
  (task 2026-10-17-let-the-task-audit-read-history-for-every-queue).
- 2026-10-18 — host git commands without a deadline stop at gitStallLimit; global config reads go
  through GlobalGitConfig (task 2026-10-17-bound-stalls-in-the-git-commands-coop-runs-on-bo).
- 2026-10-17 — GitCommand's no-repository fallback runs git with a git dir that cannot exist, so git
  never searches (task 2026-10-17-stop-gitcommand-s-plain-git-fallback-from-findin).
- 2026-10-17 — `GitRefCommand` refuses the climb too (`checkRefRepository`): `gitDirsOf`'s
  refusal in the same words, plus git's own test of the git dir it found, since a review showed
  git climbing past an emptied, objectless or empty-HEAD `.git` to the home repository (task
  2026-10-17-refuse-a-gitrefcommand-whose-git-would-climb-to). Swept its 40 production calls: all
  but the two `git init` calls, which skip the check, name a folder holding its own `.git` (a
  project, a fork or session workspace, or a repository co:op just made); none relied on a climb.
- 2026-10-17 — restored worker publication and identity/LFS diagnostics with reviewed narrow
  policies; exact worker argv table covers staging, refresh, LFS status callbacks and publication.
- 2026-10-17 — removed the raw release-query exception: remote transport uses private metadata
  and RELEASE_REMOTE_URL from workflow context. Replaced production constructor aliases with
  direct calls and added an unconditional function-value guard plus copied-tree negative controls.
- 2026-10-17 — shared recursive cleanliness across landed cleanup, removal and recreation;
  tested dirty/untracked grandchildren before confirmation and after a locked mutation. Audited
  21 dynamic subprocess/constructor-value exceptions; the guard now rejects unknown executables
  and aliases instead of guessing from names, including mixed dot imports.
- 2026-10-17 — closed submodule child-config execution after landing and in shared host Git
  calls; swept status, worktree/commit diffs, add, rebase, recursive fetch/checkout and session
  publish/discard. Added the shared command policy, literal private-index staging, explicit
  nested storage checks and constructor guard (task 2026-10-15-stop-coop-fork-merge-from-running-a-fork-s-submo).
- 2026-10-17 — a view refuses a repository its walk climbed to at the home folder or above, with
  `shadowpath.HomeOrAbove` (task 2026-10-16-refuse-a-trusted-git-view-whose-nearest-git-is-t).
  Swept every caller: only the task audit's reopen, complete and unblock reads relied on a climb,
  and they now read from the project folder holding the queue (`auditProjectDir`), so COOP_REPO=~
  keeps working for its root queue (member and --tasks queues there are queued); `GitRefCommand`
  is not covered (queued).
- 2026-10-17 — redirects into another repository are an accepted, documented risk (owner decision
  C on task 2026-10-17-decide-how-trusted-git-views-treat-redirects-a-b); docs/box.md names them.
- 2026-10-17 — a planted nested `.git` keeps the `.coopignore` rules above it; the home-folder check
  moved to `shadowpath.HomeOrAbove`.
- 2026-10-17 — the config parse runs in its scratch folder under a ceiling; the checkout settings
  query names the git dir instead of searching; one backlink check for views and approve, by folder
  identity (comparing the .git files let a symlinked or hard-linked .git through), with repair
  advice only where repair cannot hijack; plain size refusals; a failed first refresh is not
  cached; the environment is built under the view lock. Corrected the earlier claim that every
  backlink refusal suggests repair.
- 2026-10-16 — view metadata reads are bounded, non-blocking and regular-file only; refreshes run
  under a per-view lock; linked worktree pointers need a matching backlink (task
  2026-10-16-read-trusted-git-view-metadata-without-waiting-o).
- 2026-10-16 — `ResolveRepo` follows a linked `COOP_REPO` to its folder (task
  2026-10-16-resolve-links-in-coop-repo-so-secret-decoys-stil).
- 2026-10-16 — choosing the project (`box.FindRepo`) walks to the nearest `.git` instead of asking git.
- 2026-10-16 — a test binary must name its view root; the per-process temporary root it used to
  get, and the removal of it in `CloseGitViews`, are gone.
- 2026-10-16 — the daily temp sweep removes views whose repository is gone (`SweepGitViews`).
- 2026-10-10 — reproduced the pending-review fixture cleanup failure on actual Git 2.55 and
  restored saved config bytes, retaining unsupported-store, detached and malformed-HEAD checks.
  Swept all three reftable fixtures: the view fixture ends with refusal, and the config-parser
  fixture uses a standalone file; neither has the same repository-discovery cleanup bug.
- 2026-10-10 — actual detached startup plus status polling exposed shared config.copy removal:
  seven of eight real concurrent readers failed config parsing. Added private parser/publisher
  scratch, exact-target link race handling and review error preservation; persistent operation
  recovery and config allowlist unchanged. Swept the two pending-review branch authority reads.
- 2026-09-30 — reproduced healthy fsck failure on Git 2.55 and added a scoped real-refs
  projection, retaining config isolation and full reference/object checks. Tested
  packed/loose refs, linked/shallow/SHA256 repositories and invalid/special metadata.
- 2026-09-22 — restored gitlink paths, routing, stats and patches in loop commit reviews while
  forcing short submodule output. A real initialized-submodule fixture plus a mutation control
  demonstrates host driver execution if only the short-format pin is removed. Swept the loop's
  immutable comparisons; all three now retain dependency updates without entering the child.
- 2026-09-21 — moved the loop's status, review snapshot and NUL-path reads onto the trusted view.
  Fixed flags alone still executed an agent-installed clean filter on the host; the loop regression
  checks all three paths and exact whitespace-bearing filenames against a working raw-Git control.
  Swept remaining raw production runners: metadata-only queries, fresh isolated eval setup and
  trusted fixtures do not expose another repository-content driver path.
- 2026-11-08 — redirects into another repository refused: submodule backlink, store-link and
  alternates checks in `gitDirsOf`; the stale `TestForkGenerationMigrationRefusesPoisonedCommonGitDirectory`
  reference dropped (no such test exists).
- 2026-09-13 — documented the trusted view as the source of session pinned clones.
- 2026-10-17 — companions and session submodules copy the pinned history in the new repository;
  `pack-objects` run in the source would write its temporary pack into the source.
- 2026-09-06 — created with the trusted view (task close-host-git-driver-execution-paths), after the release audit reproduced host driver execution through includes and the enumerate-then-execute race; design reviewed read-only against git 2.39.5 (HEAD copy, auto-gc, ref-store runner, linked worktrees).
