---
name: secret-shadow-walk
description: every launch walks the whole checkout from a real-folder root (a linked root is refused, though a box that writes the root's parent can still swap it), gitignored task folders included, to hide secrets; its cost grows with local clutter, so the decider remembers directory verdicts, lstats for .coopignore and pre-filters its globs; the .coopignore files above the repository, short of home, apply too
subsystem: box
sources: [internal/box/rebase_checkout.go, internal/forkspace/check_copy.go, internal/safefile/safefile.go, internal/safefile/strict_darwin.go, internal/safefile/strict_linux.go, internal/box/ignored_hidden.go, internal/box/ignored_patterns.go, internal/box/ignored_share.go, internal/box/tracked_share.go, internal/box/filesystem_walk.go, internal/box/filesystem_snapshot.go, internal/box/mounts.go, internal/box/hidden_files.go, internal/box/hidden_files_linux.go, internal/box/fork_approvals.go, internal/box/gone_checkout_sweep.go, internal/shadowpath/shadowpath.go, internal/shadowpath/homepath_darwin.go, internal/shadowpath/homepath_linux.go, internal/shadowpath/shadowpath_test.go, internal/box/run.go, internal/box/repo.go, internal/box/sourcecopies.go, internal/forkctl/merge.go, internal/sessionsvc/review_scan.go, internal/cli/desktop_commit.go, tools/lifecyclebench]
updated: 2026-12-28
---

A private working checkout can prepare its Git store alongside regular-file
copies once the folders exist. Populated submodules and linked Git configs
keep the serial path. Links wait until Git and the file workers finish. The
checkout still revalidates the source tree before publication. Nested regular
files can use the kernel's single no-link lookup from the pinned directory,
falling back to the per-component walk whenever that lookup fails.
This shortcut belongs only to regular files from the admitted inventory.
A kernel path lookup needs search permission on intermediate directories.
History listing and ordinary reads must still open each parent for reading,
so a non-listable home yields the partial usage warning and retains its cache.

The mount backend uses `box.ComputeMounts`; qualified eBPF launches capture the same semantic
decisions before spelling expansion (see [[filesystem-enforcement]]). It walks the whole repository, skipping only
`.git` and directories it hides, and asks `shadowpath.NewDecider` about each path. The separate
`ignoredHidden` check also covers Git-ignored dotfiles and ignored children of dot folders.
Inside a fully hidden ignored folder (for example a virtual environment), an absolute
link to a tool outside the checkout can stay behind the cover. Both the written target
and its resolved path must be outside. Keep secret-name, moved-file and `.coopignore`
checks and recheck the target at admission even if the link inode is unchanged.
Task state has dedicated access rules, so `.agent/tasks`
(artifacts, `tmp/` worktrees and clones) is walked too and can't be skipped. A secret in a task's
scratch clone is still a secret. An ordinary fork ignores its whole `.coop/` folder. Only
the worker's assigned queue and proposal snapshots under `.coop/task-executions/` need
that same task policy, plus traversal to their mount points. Keep neighboring assignments
hidden. Explicit secret rules and `.coopignore` still apply within both snapshots.

**An approved tracked file is a copy, not an exception.** `coop approve --share-file` on a tracked
file records its path and SHA-256 in the host-only service state (`tracked_share.go`). The deciders
and the kernel policy keep hiding the path on every backend. The launch mounts a read-only copy of the
approved bytes over it and checks the digest again when it takes the copy. So a file that changes, or a
box that writes the path, can never show other bytes. A person is asked only about files in HEAD,
because a box can write the index. An approval shows nothing in a `box.private` folder. Services, fork review and secret scans still
treat the file as hidden.

**What a launch hid stays hidden after a box moves it.** Rules decide by path, and a box can
`mv config cfg` (out of a `config/*.yml` rule) or move a folder out of a nested `.coopignore`'s
scope. It cannot read what it moves, so it cannot copy it, and a move keeps the inode: each launch
(`RememberHiddenFiles`, inside the launch's one walk, `launchMounts`) records the device and inode of every decoyed file
and folder, with the path the rules hid it at, in the host-private service state root
(`hidden-files/<sha256 of the repo path>.json`). The walk, secret scanner, desktop commit drafts,
merge and review share `box.NewShadowDecider`. It hides a remembered identity at any other
path, including a moved folder's contents. Device and inode are not enough on Linux, where ext4 and XFS
hand a deleted file's inode number to the next new file: each entry also keeps a `proof` taken at
hide time (`hiddenFileProof`: the inode generation via FS_IOC_GETVERSION, else size plus mtime; a
folder without a generation has none, so identity alone decides), and an entry matches only while
the object under its identity gives the same proof (`rememberedHidden.originAt`, both backends).
At its remembered path the rules decide again, so removing a
rule still shows the file, which is then forgotten. A launch fails if it cannot write the record.
A launch that hides nothing writes no record and unlinks the lock it holds (on 2026-12-14, 1,971
of 2,000 sampled records were empty); `lockHiddenFiles` re-checks after each flock that the name is
still the file it locked. Removing a fork deletes its record and lock (`RetireForkApprovals`), so a
later checkout at the same path does not inherit its identities. Since record version 2 names its
checkout (`repo`), the daily pass (`SweepGoneHiddenFiles`, from `reapTemp`) removes the record of a
checkout `forkspace.ProjectGone` calls gone once no launch wrote it for 30 days, and any empty
record; a version 1 record that remembers files stays until a launch rewrites it.
The first mount plan uses one walk. It notes each visible entry’s identity,
records what it hid before spelling expansion can refuse the launch, then covers any visible entry
the new record names at another path (a hard link to a file this walk hid), at its walk position.
Allocate spelling covers after merging those aliases so they use the same budget on the next pass.
`TestALaunchWalksTheRepositoryOnceAndHidesHardLinks` counts planning walks.
After service setup, both launch paths validate a fresh plan inside the authority mount window.
Compare the checkout identity, compiled Git ignore rules, exact grants, mount and spelling lists,
and the private copies of policy files. Re-read grants under the hidden-file lock. A refused
recheck leaves the first record intact. A changed ordinary source file requires no new approval.
The extra scan applies only to mount fallback. This closes the preparation interval up to
the check. A path created after its last check remains outside a static mount plan.

**The root must be a real folder.** `filepath.WalkDir` lstats its root and never follows a link,
so a repository path that is itself a link was walked as one entry and bound whole: no decoy, no
`.coopignore`, every secret readable in the box. A `COOP_REPO` (retired since) naming a link did
exactly that until 2026-10-16. `box.ResolveRepo` follows a linked override, which only co:op's own
code sets now, to its folder (an unresolvable one is kept as given), and `ComputeMounts` refuses a
root that is still a link or a file. For the walk,
a link in a parent folder (macOS `/var` → `/private/var`) is harmless: only the last component
decides. `TestRunHidesTheSecretsOfALinkedRepository` launches through a linked override and checks
both.

**The home folder or above it.** `FindRepo` never climbs to a repository there, and the
working-directory fallback refuses one (`ErrHomeProject`). "Above" counts every path to the home
folder, not only its real one: `HomeOrAbove` also walks up
the paths a second mount gives. On macOS that is the mount point of each volume holding home's
real path or a folder above it, followed by that path, through real folders, so the data volume
counts (`/System/Volumes/Data`, `/System/Volumes` and `/System`) for a home under `/Users` and for
one on a volume mounted under `/Volumes` or inside home; no other volume is touched, so a stalled
disk image elsewhere cannot hang a launch. On Linux it is every other mount of home's filesystem
in /proc/self/mountinfo, a bind mount's source included (with `/data/home` bound at `/home`,
`/data` counts). Those paths come from the mount table, never from the folder asked about, so
nothing a box plants below that folder can add one. Known limits: a copy of home served by another
filesystem (bindfs or sshfs, an NFS export with its own cache, an overlay layer) never counts, and
NFS reports `/` as every mount's root, so a second mount of the same NFS export that holds home is
not seen either; a box can make none of these. The walk for the `.coopignore` files above a project
(`enclosingPolicies`) stops on home's real path only (`homeOnRealPath`): there, counting more
folders would read fewer `.coopignore` files. `TestHomeOrAboveCountsTheMacOSDataVolume`,
`TestMountedPathsFollowsHomesFilesystemToItsOtherMounts` and `TestParseMountinfoReadsDevicesRootsAndEscapedPoints`
pin it.

**The limit: the root guard does not protect a root whose parent a box can write.** The guards
check the root by path, and the runtime binds that path later: co:op hands `docker run -v` a path,
never a folder it holds open, so nothing binds what was checked. A box that can write the folder
above the root, as one working in a project can for a repository nested in it, a
`.claude/worktrees/*` checkout or a task's `tmp/` clone, can swap the root for a link just after
the walk, and the runtime binds whatever the path names then. co:op no longer reads `COOP_REPO`, a
path it looked up again on every run, which a box could swap for a link to any other folder,
`~/.config` say, before the next launch (task
2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent). A shell that enters such a swapped
folder has the folder the link leads to as its kernel working directory: with no `.git` at or
above it the working-directory fallback uses that folder, unless it is the home folder or above
(`ErrHomeProject`), and a launch still refuses one that is or holds co:op's settings or state
(`CheckCoopFolders`).

**Cost follows local clutter, not the repo.** On 2026-10-04 this checkout held 44k files in 12k
directories, 41k of them under `.agent/tasks`. The walk took 4.1 s, while a clean clone of the same
commit took 0.05 s, and a filtered warm start took 8.1 s against the clone's 3.1 s. Two costs
multiplied:

- `shadowed` re-decided every ancestor of every path: 64 secret globs plus the `.coopignore`
  chain at each level.
- `loadDir` opened the repository root and every component, looking for a `.coopignore` that
  almost no directory has.

`NewDecider` now remembers each directory's verdict (a path costs its own check plus one lookup)
and lstats before the safe read (only "not there" skips it). `shadowed` stays the plain definition
that the `Snapshot` uses, and `TestDeciderMatchesShadowed` pins the two together, including links
the safe read refuses.

The BPF admission already has a complete fresh name inventory. `NewInventoryDecider` uses that
inventory to omit absent-policy lookups, including directories with no policy anywhere below
them. Case variants still cause the canonical safe read; links, directories and unreadable files
retain the ordinary decider's behavior. This is a per-inventory optimization, never a listing
cache across launches. Built-in basename decisions are memoized within each decider because they
do not depend on the containing directory; project policy remains path-dependent. Clean paths
from `ReadDir` are joined and split directly during BPF inventory/classification; general decider
queries still normalize their input. Compiled literal globs use exact byte lookup, while any
pattern containing a wildcard, bracket or escape retains the existing matcher. Unicode literals
are not normalized by this optimization.

**The rest was CPU, not disk** (measured 2026-10-06, 40k paths in 6k directories, warm). The walk's
own directory reads took 0.12 s; deciding took 0.47 s, of which `filepath.Match` against the 64
secret globs was 0.31 s (7.8 µs a name) and re-walking every ancestor's `.coopignore` level was
most of the rest. The decider now matches through a `globSet` (a pattern's literal start and end
rule out almost every name before `filepath.Match`, which still decides the rest;
`TestGlobSetMatchesFilepathMatch` pins it) and consults only the ancestors whose `.coopignore` has
rules. A pass over the 40k paths went from 518 ms to 67 ms, alternated under the same load, with
the same answer for every path. Don't cache directory listings between launches to win the last
0.1 s: the cache would be a stored file the box must never reach, guarding the code that hides
secrets. Profile this walk with direct timing; the macOS CPU profiler pins most of it on syscalls.

**Rules from above the repository.** A box can make any folder it writes a repository by planting
a `.git` there (a folder or a gitfile), and a command run from inside takes that folder for the
project (`box.FindRepo` takes the nearest `.git`, as git does). So `NewDecider` and `OpenTree` also
carry the `.coopignore` of every folder above the repository, stopping at the home folder or a
folder above it (`HomeOrAbove`, shared with FindRepo). Base patterns carry unchanged. Path patterns
are matched against the repository's path from their folder plus the path (`enclosingPolicies`).
The walk never looks for the enclosing repository's `.git`, which a box can move away; it keys on
the `.coopignore` files, which every box mounts read-only. The folder's owner decides whether its
`.coopignore` counts, never the file's: one in a folder another user owns is passed over, since
anyone can create `/tmp/.coopignore` or hard-link one of your files there so it looks like yours,
while one saved with sudo in your own folder applies. Root's `/tmp`, `/private` and `/Volumes`
therefore drop out. Only root can give a file away, so `TestRulesAboveFollowTheFolderOwner` stands in owners
through the `ownerOf` variable. Nothing else carries: neither the built-in secret names of the
folders above (a project under `~/work/secrets/` must not vanish) nor a rule that hides the project
folder itself (the root is never hidden). A box cannot plant a `.git` in a folder it sees only as a
read-only decoy. `TestNestedRepositoryKeepsTheRulesAboveIt` (box) covers a planted `.git` folder,
a gitfile and a real submodule through the mount plan and a source copy.

**An unreadable `.coopignore`.** One that is there but is not a regular file of at most 1 MiB coop
can read (a link, a folder, a FIFO, no read permission, too large), above the repository or inside
it, is `shadowpath.UnreadableCoopignore`. A snapshot (`OpenTree`) refuses it outright. The decider
(`NewDecider`, `(bool, error)`) still decides what the rest decides. Rules only ever hide: there is
no negation syntax, and the allow lists rescue built-in names only. So a path that a readable rule
hides (above the unreadable file, below it, or in a folder above the repository), or that a secret
name hides (its own or a folder's above it), is plainly hidden, and every other path the file
covers comes back hidden with that error: the nearest unreadable file above the repository,
else the top-most inside it. For that,
`enclosingPolicies` and the decider's chains read on past an unreadable file, carrying the first
error, and the directory memo keeps only "hidden by what coop can read": a folder left undecided
does not decide what it holds. `TestReadableRulesStillHideBelowAnUnreadableCoopignore` and the
`linked/` subtree of `TestDeciderMatchesShadowed` pin it. Launches, service binds, the build
context and `coop secrets find` refuse at the first path whose answer carries the error, and none of
what that file could hide stays visible without one, since its rules reach only its own folder's
subtree (`TestAnUnreadableCoopignoreStopsTheBoxPastWhatTheRulesHide`: the mounts bind a regular
oversized one without asking about it). Every command draws it the same way (`asUsage`,
`reportUnreadableCoopignore`, and through it `buildFailure`, `updateBoxFailure` and `coop up`'s
`composeRefusal`): "Could not read <file>", escaped, with "Remove it if you did not create it"
first in the fix. The loop stops at the first launch that meets one (`stopsTheRun`) rather than
retry it into "Stopped after 5 failed attempts", which would hide the file's name. `coop fork
merge` warns once per unreadable file that covers a file the readable rules leave visible (needs
--force), and session review scans report it once;
both name every changed file the readable rules or a secret name hide as secret-like. The isolated
publication refuses; a preset file under it fails naming the .coopignore, not the preset, escaped
in `coop presets` too.

The prefix keeps the spelling of the repository path it was given. FindRepo uses the disk's own
spelling, and since 2026-10-19 ResolveRepo gives an override typed in another case the disk's
spelling too (`fsidentity.StoredPath`), so a wildcard path rule from a folder above
(`app/config/*.yml`) matches either way. A caller that builds a repository path itself in another
case still gets its prefix in that case; base patterns, and the final name of a literal path rule,
match regardless.

Tests reach this walk from every repository they create under the machine's temp folder, so a
stray `.coopignore` above it changes their answers: one holding `*` in TMPDIR failed 50 box tests
and hung another. Every test binary now runs with HOME inside its teststate folder, which keeps the
walk below TMPDIR (see [[test-state-isolation]]); box tests that also need a fresh home of their own
pin one (`pinHome`). To check a package, run it with TMPDIR pointing at a scratch folder whose
`.coopignore` holds `*`.

**Measuring start time:** `make lifecycle-bench` on a clean clone gives the product's number. A
cluttered checkout measures its clutter. After the globSet change (2026-10-06, before and after
builds alternated, load 8 to 10), a filtered start in this checkout took 2.62 s against 3.18 s,
and a clean clone 2.30 s; on 2026-10-04 the same checkout took 8.1 s.

## Changelog

- 2026-12-28 — Added approvals of tracked files by content. Checked mounts.go, run.go,
  filesystem_snapshot.go and image.go.

- 2026-12-25 — Recorded checkout ordering and strict path lookup.

- 2026-12-25 — The ignore compiler numbers visits within one compilation.
  Each transition still pays for each instruction it reaches once. Only the
  saved states own their slices. Reusing transition buffers for saved states
  would change the policy as the compiler builds later transitions.

- 2026-12-24 — Compare the planned mount covers again before starting a workload. Keep
  the first record intact on refusal and use the same spelling order on both checks.

- 2026-12-24 — Bound fork projection visibility to the worker's task server. Both mount
  planning and filesystem revalidation use the same assigned roots. A blanket Git ignore
  on the fork's private state otherwise hid the worker's own output slots.
- 2026-12-24 — Checked ignored virtual environments with and without private volumes.
- 2026-12-24 — Checked the decider and both launch paths. Git ignores are a separate
  admission layer. Existing hidden names still participate in identity and link checks.
  Host scans can include more files than a running box can open.
- 2026-12-17 — desktop commit drafts now check remembered moves as well as path rules.
- 2026-12-14 — a launch that hides nothing keeps no record or lock; record version 2 names its
  checkout and the daily pass removes gone checkouts' records (task
  2026-12-14-stop-writing-empty-hidden-files-records-and-reti).
- 2026-12-12 — `COOP_REPO` retired, so no saved path is looked up again on every run; the override
  is code-only and its link-to-home refusal went with it (task
  2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-11-29 — the command is `coop secrets find` now; `coop check-secrets` is gone (task
  2026-11-29-rename-coop-check-secrets-to-coop-secrets-find).
- 2026-11-17 — remembered entries carry a proof (inode generation, else size and mtime) so a reused inode number no longer hides an ordinary file (audit B1-2/B2-2, owner decision A with B fallback).
- 2026-11-17 — the working-directory fallback refuses the home folder or above (ErrHomeProject); the parent-writable gap stays for other folders (audit K5-3; checked ResolveRepo in internal/box/repo.go).
- 2026-11-17 — the mount fallback walks once (task 2026-11-17-the-mount-fallback-path-walks-the-repository-onc);
  checked against internal/box/mounts.go and run.go.
- 2026-11-02 — avoid repeated cleaning of inventory paths and linear literal-glob scans; checked
  walker and classification sources plus the differential glob corpus. Historical measurements
  and unrelated mount-backend sections were not reverified.
- 2026-11-01 — documented complete-inventory policy discovery and per-decider basename memoization;
  fresh BPF final validation and bounded parallel metadata traversal live in filesystem-enforcement.
- 2026-11-01 — distinguished mount discovery from integrated BPF admission and linked its
  complete alias inventory and shared identity persistence.
- 2026-10-19 — ResolveRepo spells a COOP_REPO override as the disk stores it, so the prefix of a
  case-mismatched override matches folder rules from above (task
  2026-10-19-key-the-task-lease-registry-by-the-project-s-sto).
- 2026-10-18 — a launch remembers what it hid by identity, so a file or folder a box moves stays
  hidden (task 2026-10-16-keep-wildcard-and-nested-coopignore-rules-on-a-f).
- 2026-10-17 — every test binary's HOME is inside its teststate folder, so the stray-file run passes
  without per-test pins (task 2026-10-17-pin-home-and-tmpdir-in-tests-that-build-a-secret).
- 2026-10-17 — below an unreadable `.coopignore` the readable rules still decide: the decider
  answers plain "hidden" for what they or a secret name hide and carries the error only for the
  rest, reading on past the unreadable file; the scans name every file the readable rules hide, and
  `BuiltinSecret` and its box wrapper are gone (task
  2026-10-17-name-the-files-readable-coopignore-rules-hide-wh). Checked against shadowpath.go,
  box/mounts.go, forkctl/merge.go and sessionsvc/review_scan.go.
- 2026-10-17 — `HomeOrAbove` also walks up the other paths the mount table gives to home: every
  local macOS volume's mount point plus home's real path (the data volume) and Linux mounts of
  home's filesystem from /proc/self/mountinfo; the `.coopignore` walk keeps the real-path check
  (task 2026-10-17-count-a-folder-that-holds-home-through-another-m).
- 2026-10-17 — an unreadable `.coopignore` no longer drops its rules: the decider returns
  `UnreadableCoopignore` for the paths it covers and every caller refuses, warns or reports it
  (task 2026-10-17-refuse-a-coopignore-the-secret-decider-cannot-re). Checked against
  shadowpath.go, box/mounts.go, box/serviceshadow.go, cli/checksecrets.go. Second review round: the
  loop stops at the first refusal, `coop up` and `coop presets` draw it escaped, and `BuiltinSecret`
  checks folder names too.
- 2026-10-04 — created with the decider memo and lstat precheck (task 2026-10-04-find-why-a-warm-start-takes-8-s-in-a-checkout-wi).
- 2026-10-06 — the remaining cost was glob matching, not directory reads: globSet and policy chains (same task).
- 2026-10-16 — `make lifecycle-bench` runs the Go port, tools/lifecyclebench (task
  2026-10-15-port-the-lifecycle-and-services-benchmarks-to-go); nothing else was rechecked.
- 2026-10-17 — the `.coopignore` files above the repository, short of home, now apply too, in the
  decider and in snapshots (task 2026-10-16-keep-a-box-planted-nested-git-from-dropping-the).
  Checked against shadowpath.go, box/repo.go and box/sourcecopies.go. After review: the folder's
  owner decides, not the file's; the COOP_REPO case limit is noted; box tests that depend on what
  is hidden pin HOME, found by running the package under a temp folder holding a stray `*` rule.
- 2026-10-16 — a linked repository root: ResolveRepo follows a linked `COOP_REPO`, ComputeMounts
  refuses a root still a link or a file (task 2026-10-16-resolve-links-in-coop-repo-so-secret-decoys-stil).
- 2026-10-17 — the read-only and bare launches are gone; run.go is the only caller of ComputeMounts.
- 2026-10-17 — ResolveRepo refuses an override a link takes to the home folder or above; the
  parent-writable limit, bind-by-path included, is stated (task
  2026-10-17-refuse-a-coop-repo-reached-through-a-link-that-r). Checked against box/repo.go,
  box/mounts.go and shadowpath.go.
- 2026-11-17 — fork removal retires the fork's hidden-file record and lock (audit B2-13). Checked
  against box/hidden_files.go and box/fork_approvals.go.
