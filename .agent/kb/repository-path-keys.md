---
name: repository-path-keys
description: what co:op keys by the repository's path, which keys resolve links first and which take the spelling as given, what a spelling change moves (forks, images, serve ports, agent history), and why paths recorded in fork state match by folder
subsystem: box
sources: [internal/box/repo.go, internal/cli/build_cmd.go, internal/cli/cli.go, internal/cli/loop_cmd.go, internal/forkspace/forkspace.go, internal/box/image.go, internal/box/derived_image.go, internal/box/run.go, internal/box/history.go, internal/project/project.go, internal/tasks/lease.go, internal/tasks/identity.go, internal/tasks/queue.go, internal/tasks/proposal.go, internal/tasks/projection.go, internal/tasks/assignment.go, internal/tasks/assignment_registry.go, internal/tasks/dir.go, internal/tasks/snapshot.go, internal/loop/lock.go, internal/networkstate/authority.go, internal/cli/commands.go, internal/cli/context.go, internal/cli/doctor.go, internal/cli/fork_cmd.go, internal/cli/services_cmd.go, internal/forkspace/state.go, internal/config/config.go, internal/box/known_projects.go, internal/cli/modelscache.go, internal/cli/eval_loop.go, internal/cli/uses_start.go, internal/sessionsvc/acp.go]
updated: 2026-12-20
---

`box.ResolveRepo` names the project for nearly every command: the folder `FindRepo` walks to from
the kernel's working directory, which never names a link. Outside any repository it is the kernel's
working directory, never the home folder or a folder above it (`ErrHomeProject` ends both
refusals). Nothing reads `COOP_REPO`: one in the environment is ignored, and coop.conf refuses the
line as an unknown setting. Only co:op's own code sets
`Config.RepoOverride` (login's empty stage folder, tests) or passes `ResolveRepo` a path (`coop uses
set` targets, known projects); `ResolveRepo` follows such a path through links (`EvalSymlinks`) and
takes the disk's spelling, and one that cannot be resolved is kept as given. co:op's own child
processes get the project as their working folder (`cmd.Dir`), never through the environment. A box
launch (run, shell, acp, loop, an agent) resolves through `ResolveBoxRepo`, which refuses a project
that is or holds co:op's settings folder (`config.RootDir`), a settings file or folder kept elsewhere
(`ConfFile`, `ConfigDir`, `GlobalPresetsDir`, `ChosenMCPFile`) or a state folder (`config.LocalRoot`
and `forkspace.PrivateStateRoot`): `CheckCoopFolders`, called by `ResolveBoxRepo` (so also by the
model list probe), by `resolveLaunchImage`, by `forkCreate` before its preset and account checks
(a fork's box mounts a clone, but its work lands in the project), and by `dispatch` for `coop up`
before `loadProject`. `holdsPath` follows each path one link at a time from `/`, as the kernel does
(at most 40 links), and compares every folder it passes by inode, so a chain of links, a link to a
folder not made yet, a link inside the project or another letter case cannot hide a match. A folder
inside a co:op folder passes: login's workspace lives in its sign-in stage under `ConfigDir`. The
list of known projects uses `ResolveRepo` and `shadowpath.HomeOrAbove`, not `ResolveBoxRepo`, so it
still lists such a project.
`coop login` and `coop doctor` need no project: login's box works in an empty folder of its sign-in stage and mounts none, and doctor
(`doctorProject`) falls back to the shared image and skips the box survey, saying why.
`coop build --egress open` or `offline` needs none either: from there `cmdBuild` plans the shared
image with an empty repo, which reads no folder; a filtered build and a plain `coop build`, whose
mode is the project's, still refuse. `coop update`'s box step from the home folder rebuilds the
shared image the same way (`cmdUpdate`). That string feeds two kinds of key.

**Resolved before use**, so a different spelling of the same folder keeps them: Compose project and
network names and sidecar port scopes, filtered project image tags (`ComposeProject`, `canonicalWorkspace` in repo.go), native
agent homes and their history key (`HistoryKey`), task leases and queue identity
(`LeaseAuthorityKey`, `canonicalTaskRoot`), the loop checkout lock (loop/lock.go), network
approvals (networkstate/authority.go, matched by inode) and git views.

**Taken as spelled**, so a different spelling moves them: the fork home `<repo>-forks` and all fork
state in it (`forkspace.Home`); project image names, built from the folder's base name
(`ServicesProject`, used by `ImageForRepo`); `serve.ports` host ports
(`project.HostPort`); the box workdir, which is the agent's cwd and so the key of each agent's own
conversation history (`Workdir` in run.go), and the folder-trust entries written for it; and the
interactive session lock (`lockSessionProducer`).

**Recorded in fork state**, absolute paths keep the spelling they were written in: a task
assignment's projection and canonical queue root (the owner record and `ForkAssignmentIndex`).
co:op matches them to the paths it derives now by folder (`box.SameFolder`), never as strings.
`forkProjectionRel` and `ProjectionQueueRel` take the box-writable parts below the fork workspace
as text and match only the host-owned workspace; `sameForkAssignmentIndex` and the snapshot behind
`coop tasks watch` and `coop fork ls` (`ReadProjectSnapshot`, which keys its queues by folder)
match the queue root. The projection is opened under the workspace co:op derives. So a fork that
took its task while the retired `COOP_REPO` passed through a link above the project still resumes, merges,
lands, shows once in the snapshot and can be removed. Reads of the recorded queue root, and
`ForkTaskNotes`'s read of the projection, still go through the recorded spelling, so that link
has to stay.

Paths a person hands co:op keep their own spelling: the shell's working directory (`os.Getwd` is
`$PWD`) and an absolute `COOP_TASKS`. Place them with `box.RepoRelative`, which matches folders
rather than spellings, never `filepath.Rel` against the repository (`coop context` and
`TaskQueues` use it).

**The trap:** two spellings of one folder split the second group. Until 2026-10-16 a `COOP_REPO`
naming a link kept the link's spelling while a walk from inside the folder gave the real path.
Resolving the override moved a link user's agent history and serve ports to the folder's path, and
when the override itself was the link, its forks (left in `<link>-forks`) and images too. A new
check that compares a recorded fork path with a derived one as strings strands every fork that took
a task through a parent-folder link, so match folders. Tests that hand co:op a `t.TempDir()`
repository, as `RepoOverride` or as a child's working folder, must resolve it first on macOS, where
`/var` links to `/private/var`, or each expectation built from it spells the project differently
from co:op.

## Changelog
- 2026-12-20 — `COOP_REPO` in the environment is ignored, not refused; coop.conf gives it the unknown-setting answer (task 2026-12-20-legacy-cli-config-runtime-and-project-tombstones).
- 2026-12-12 — `COOP_REPO` retired: the project always comes from the working folder; the override
  is code-only, its link-to-home refusal and `ResolveBoxRepo`'s home check went with it (task
  2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-11 — a launch refuses a project that is or holds co:op's settings, a settings file or
  folder kept elsewhere, or its state folder, following links one at a time (`CheckCoopFolders`,
  `holdsPath`; task 2026-12-11-refuse-to-start-a-box-whose-project-folder-holds).
- 2026-11-17 — named the update command's box step among the home-folder exceptions (audit K4-6; checked cmdUpdate in internal/cli/build_cmd.go).
- 2026-11-06 — `LatestForkTaskLog` became `ForkTaskNotes`, which reads every reviewed task's log the
  same way (task 2026-11-06-say-why-a-loop-review-receipt-was-refused-and-sh).
- 2026-11-06 — a box launch refuses a `COOP_REPO` at the home folder or above before any Docker work;
  it had failed only while mounts were prepared, with an unrelated private-folder error (task
  2026-11-06-refuse-a-box-launch-on-the-home-folder-up-front).
- 2026-11-04 — an ordinary build from the home folder builds the shared image, so the installer
  finishes there (task 2026-11-04-let-the-installer-finish-when-it-runs-from-the-h).
- 2026-10-17 — the working-directory fallback refuses the home folder and above; login and doctor
  run without a project (task 2026-10-16-let-coop-login-and-coop-doctor-run-without-a-pro).
- 2026-10-16 — created from a survey of every `ResolveRepo` consumer (task
  2026-10-16-resolve-links-in-coop-repo-so-secret-decoys-stil).
- 2026-10-17 — added serve ports and `box.RepoRelative`, found by the macOS test run (same task).
- 2026-10-17 — recorded fork paths now match by folder, so a fork assigned through a link above
  the project keeps working; dropped the `coop fork rm` trap the string comparison caused.
- 2026-10-17 — `box.SameFolder` for recorded paths: projections are split as text with only the
  workspace matched, and `ReadProjectSnapshot` keys queues by folder (re-review of the same task).
- 2026-10-17 — an override a link takes to the home folder or above is refused (task
  2026-10-17-refuse-a-coop-repo-reached-through-a-link-that-r).
- 2026-12-12 — the known-projects list moved to internal/box/known_projects.go (box.KnownProjects, box.RememberProject) so uses: resolution can read it.
