---
name: filesystem-enforcement
description: APFS (Mac) and ext4/xfs (Linux) Docker admissions enforce secret objects and Unicode path rules with packaged BPF hooks, guarded execution and durable cleanup custody; systemd slices under Docker's systemd cgroup driver
subsystem: box
sources: [internal/shadowpath/shadowpath.go, internal/box/source_inventory.go, internal/box/source_inventory_darwin.go, internal/box/source_inventory_linux.go, internal/box/source_watch.go, internal/box/source_events_darwin.go, internal/box/source_events_linux.go, internal/runtime/mounts.go, internal/runtime/docker_volume.go, internal/box/service_workspace_volume_test.go, internal/box/service_bind_sources.go, internal/forkspace/module_snapshot.go, internal/box/session_module_test.go, internal/box/session_boundaries_live_test.go, internal/box/session_publication.go, internal/forkspace/gitfsck.go, internal/box/build-module-git.sh, internal/box/docker_gate_live_test.go, internal/box/private_folders_live_test.go, internal/box/isolated_cache_live_test.go, internal/box/serviceimages.go, internal/box/serviceapproval.go, internal/box/serviceshadow.go, internal/box/filtered_services.go, internal/box/services.go, internal/box/ignored_hidden.go, internal/box/ignored_patterns.go, internal/box/ignored_share.go, internal/fsfilter/ignored.go, internal/box/hostfiles_recovery.go, internal/box/hostfiles_parents.go, internal/box/hostfiles_helpers.go, internal/box/hostfiles_writers.go, internal/box/desktop_brief.go, gui/src/brief.rs, gui/src/acp.rs, internal/hostsurface/codex.go, internal/box/testdata/filesystem_codex_host_files.py, internal/box/apple_services.go, internal/box/apple_admission.go, internal/box/service_observation.go, internal/cli/tempreap.go, internal/cli/net_approve.go, internal/box/caseapproval.go, internal/box/run.go, internal/box/filesystem.go, internal/box/filesystem_controller.go, internal/fsfilter/controller.go, internal/fsfilter/assets/shared.h, cmd/coop-fs/controller_linux.go, internal/box/filesystem_controller_live_test.go, internal/box/filesystem_cleanup_live_test.go, internal/box/filesystem_cleanup_live.go, internal/box/filesystem_provider_live.go, internal/box/filesystem_diagnostics.go, internal/box/filesystem_snapshot.go, internal/box/testdata/filesystem_git_metadata.py, internal/box/gitenv.go, internal/box/mounts.go, internal/box/launch_sections.go, internal/box/filesystem_walk.go, internal/box/filesystem_execution.go, internal/box/filesystem_services.go, internal/box/filesystem_recover.go, internal/box/filesystem_probe.go, internal/box/hidden_files.go, internal/fsfilter/policy.go, internal/fsfilter/unicode.go, internal/fsfilter/protocol.go, internal/fsfilter/assets/filter.c, internal/fsfilter/assets/loader.c, internal/fsimage/image.go, internal/fsimage/Dockerfile, cmd/coop-fs/main_linux.go, cmd/coop-fs/admit_linux.go, internal/cli/doctor.go, internal/box/filesystem_live_test.go, internal/box/filesystem_partial_live_test.go, internal/box/filesystem_preload_live_test.go, internal/box/filesystem_normalizer_live_test.go, internal/box/testdata/filesystem_normalizer_fixture.c, internal/box/testdata/filesystem_late_modes.py, internal/box/testdata/filesystem_late_links.py, internal/runtime/docker_image.go, internal/runtime/docker_lifecycle.go, internal/runtime/docker_execution.go, internal/box/filesystem_cgroups.go, internal/box/filesystem_profile_linux.go, internal/systemdbus/systemdbus.go, cmd/coop-fs/slices_linux.go, internal/runtime/selinux.go, internal/box/filesystem_apparmor.go, internal/fsfilter/apparmor.go, cmd/coop-fs/apparmor_linux.go, internal/cli/setup_cmd.go, internal/box/hostfiles_policy.go, internal/box/hostfiles.go, internal/box/hostfiles_displaced.go, internal/hostsurface/claude.go, internal/cli/host_files_approve.go, internal/box/testdata/filesystem_claude_host_files.py, internal/box/hostfiles_git.go, internal/hostsurface/git.go, internal/box/testdata/filesystem_git_host_files.py, internal/box/testdata/filesystem_git_settings.py, internal/box/gitsettings.go, internal/box/gitmount.go, internal/box/service_git_mount.go, internal/box/service_git_store.go, internal/box/service_git_recovery.go, internal/box/service_git_reuse.go, internal/forkspace/service_git.go, internal/forkspace/gitcommand.go, internal/forkspace/gitfacts.go, internal/box/gitchanges.go, internal/box/hookfolder.go, internal/forkspace/hooksfolder.go, internal/box/testdata/filesystem_hook_folder.py, internal/box/worker_draft.go, internal/box/gate_checkout.go, internal/box/rebase_checkout.go, internal/forkspace/state.go, internal/forkspace/state_root.go, internal/forkspace/worker_policies.go, internal/runfiles/cleanup.go]
updated: 2026-12-29
---

## Selection and policy

Agent and final service launch share the filesystem admission. Automatic selection requires host
APFS (Mac) or ext4/xfs (native Linux; `filesystemProfileCandidate`), Docker cgroup v2 with the
cgroupfs or systemd driver and no rootless/userns (`filesystemCgroups`), the BPF LSM in the host's
`/sys/kernel/security/lsm` on Linux (`filesystemKernelReady`), and the expected BTF hook signatures.
A Linux volume that supports ext4 casefolding (probed by setting FS_CASEFOLD_FL on a scratch
folder) is profiled as folding and normalizing, since an agent could casefold a folder it makes.

**systemd slices (2026-11-07, owner decision: create the slices through systemd).** Docker's
systemd driver accepts only a slice as `--cgroup-parent`, and systemd owns every slice. The
controller record then carries `CgroupDriver: "systemd"`; the controller is the top-level slice
`coop_fs_controller_<hex>.slice` and each admission `coop_fs_controller_<hex>-coop_fs_<hex>.slice`
inside it (dashes nest, so names use underscores; `fsfilter.ControllerSlice`/`AdmissionSlice`). The
helper (`COOP_FS_CGROUPS=systemd`, the system bus socket mounted, `apparmor=unconfined` because
Docker's default AppArmor profile refuses every system-bus message) starts each transient slice
with `StartTransientUnit` before the loader attaches, and waits for its cgroup. Retirement runs the
loader as a child: its `rmdir` proves the cgroup empty (EBUSY otherwise), and only then
`StopUnit` removes the unit, because stopping a slice stops every unit inside it. Descendant
checks treat `A-B-x.slice` as inside `A-B.slice`. systemd hosts keep the hierarchy root 0555, and
projects can hold private folders, so the helper also has DAC_OVERRIDE. Kernel 7.0's verifier
refuses a context pointer used as a map key or moved before a store; `release_owner` copies its
key to the stack and `hierarchy_root` is fully unrolled. AppArmor (2026-11-08, owner: opt-in, suggested by doctor, keep unconfined without it):
`coop setup apparmor` writes `fsfilter.AppArmorPolicy()` (Docker's default template plus D-Bus Hello,
StartTransientUnit and StopUnit; one member per rule, the parser refuses lists) to
`/etc/apparmor.d/coop-filesystem-helper-v<N>` and loads it with the host's apparmor_parser, from a
one-shot helper (MAC_ADMIN, SYS_CHROOT, host root read-only, chroot). The versioned name is how a
host tells the current policy is loaded (the kernel lists `<name>.<n>` folders any user may read);
Docker refuses a container whose profile is not loaded, so the helper uses it only when listed.
Controller records keep `AppArmor`, and a warm controller is reused only under the same profile.
D-Bus rules cannot filter arguments: StartTransientUnit can start any root service, so the profile
does not limit what the helper can do through systemd; it adds Docker's default denials (mounts,
/proc and /sys writes) and blocks other bus calls. Every helper takes the profile from its
controller's record (Docker refuses if it was unloaded, rather than run unconfined). Retiring an
older profile version with `.remove` leaves helpers running under it unconfined until they end.
The profile is used only when the daemon reports name=apparmor (the check reads this kernel).
On SELinux hosts (2026-11-08) every container co:op creates runs with `label=disable`
(`runtime.withSELinuxLabel` at the run/create choke points, and kernel-guarded Compose services via
`security_opt`), detected from the host's `/sys/fs/selinux` so no extra Docker call is made; without
it a box could not read the project at all. The host also checks the kernel BTF for every filter hook
(`filesystemKernelReady`). Prefer both `inode_file_setattr` and `inode_file_getattr`.
Linux 6.12 on x86-64 and arm64 can use `file_ioctl` plus `file_ioctl_compat` if BTF
shows the ioctl system call and neither new attribute system call nor either native
hook. The helper repeats that check on its own kernel, checks the signatures and
matches each program name and section in the selected object. Require all 29
guards in either case. Keep the full program names in the receipt because the
kernel truncates both ioctl names to the same prefix. The two guards handle
native and compat flags and fsxattr before the kernel translates a compat call.
Setters need read and write access. In `name_step` keep the column check explicit.
Clang can prove the mapping fits even where the 6.12 verifier cannot.
Keep the ignore component length in the task scratch buffer after normalization.
Tracking it on the loop callback stack exceeded the 6.12 branch limit. The
ownership check reads both the untyped value pointer and its counted bytes
with the kernel read helper. Either failed read requires full write access.
Doctor's throwaway projects live in `<state>/coop-doctor`, beside co:op's state (never inside,
which no box may mount), because `/tmp` is tmpfs on Fedora. On native Linux the image layers share
the project's disk, so a dead owner denies the box's own programs too (fail closed). ext4 and xfs
reuse inode numbers (APFS does not), which the (ino, dev) object keys could confuse; the owner keeps
every labelled object open (`pins` in loader.c), so no labelled number is freed while the policy
lives, and a dead owner denies everything. Since
2026-11-03 (owner decision) launches no longer prove the actual share: a per-launch probe folder
in the project showed up in editors and cost a container start. `coop doctor` runs the
kernel-only checks instead (below). Unsupported runtimes keep spelling mounts and existing case-exposure
approval. A failed cleanup is never permission to fall back: unresolved custody stops the launch.
Docker creation checks each requested resource limit on the existing
inspection, including native brokers and filesystem helpers. A mismatch
returns the container ID for cleanup. New filesystem helpers have a 16 MiB
temporary mount. A running controller keeps its original mount until it
retires. This does not change the agent's own /tmp.
A kernel-protected Docker box checks requested memory, process, CPU and shared memory
limits and gate tmpfs on the created container before attaching, including offline
launches. A controller job checks its own service memory, CPU and process limits on
creation and reuse. Ordinary services retain the project's Compose settings.
Filtered and host-preflighted Docker launches enter filesystem admission with a verified workload ID.
`filesystemLaunchImage` reads startup settings by that ID and retries a 404 once on the same
daemon. A second miss stops the launch. Treating it as a pullable tag used to send long secret
names to mount protection, which cannot cover every spelling on a case-insensitive disk.
An ordinary launch confirms a missing tag on the same daemon before selecting mounts for
a pull. A successful retry pins the local image ID before inspecting its startup settings.

Only `coop approve --case-exposure` reviews and remembers mount-fallback exposure. Ordinary
`coop approve` handles network access without calculating or granting file exposure; it cannot
predict the images and options of future launches. Qualified BPF admissions ignore this waiver.
If mount preparation also fails, `FilesystemFallbackError` retains the bounded backend-selection
reason beside that refusal. The CLI preserves the mount remedy; joined cleanup failures use the
complete generic error instead. Successful fallback stays quiet, and `FilesystemReport` still
reports the selected backend to diagnostics.
The helper image builds solely from sources embedded in the co:op binary; its compiler/libraries
stay inside Docker. `make filesystem-sources-check` detects stale embedded sources.
A failed helper build reports the failed step's own lines from its private log before cleanup
deletes that log (`filesystemBuildDetail`). The log's end cannot be used: BuildKit's footer repeats
the command, excerpts the Dockerfile, and keeps only the step's last ten lines, which lost the
first compiler error in the November 2 failure.

One host walk applies the shared shadow-policy decider and remembered identities. Policy discovery
prunes hidden descendants and .git as the mount backend does, while identity inventory visits both
to close existing hardlink aliases. It persists
semantic origins under the shared hidden-file record lock before policy publication. A rejected
admission therefore cannot forget old identities after a host atomic save. Legacy mount
persistence preserves prior omitted identities at surviving aliases instead of erasing them.

Don't judge a path by the guest kernel's link count. On OrbStack `i_nlink` can stay stale after the
host adds a hard link to a warmed path (host count 2, kernel count 1, read allowed), and only in some
runs, so one passing run proves nothing. Admission uses object identities for this reason.
Removing a rule declassifies its original object only when no remembered alias survives.

Host device/inode values group aliases only. The loader opens the actual guest objects with
O_PATH and retains those descriptors; guest device/inode keys are never translated from host
metadata. Unicode matching uses full case folding and canonical decomposition with combining
class ordering, without inserting normalization stream-safety characters. Hashed path matches
can only add denial, never grant access. Explicit service-file grants are identity-only read
access applied after protected entries; policy files and directories cannot be granted.

The helper image generates its immutable Unicode table at build time. The loader checks
and freezes that table when loading the guards. The private `COOPFS04` stream carries
only the four counts (roots, paths, pins, grants) and the per-run policy. On Apple,
seal the policy after configuring the guest. A protected guest signals `booted` so the
host can release image tags while the guards load. Admission still requires `ready`
after guest pinning, successful release and final host revalidation.

Admissions compile
unique exact path/ancestor rows (never normalized hashes as allow authority), followed by all
grants. Fresh-owner creation and controller acquisition overlap the host inventory.
Only this branch writes custody, and both branches settle before publication or failure/panic
cleanup. Sparse path/object maps
retain the accepted upper bounds without preallocating every element. Host capture and remembering
finish before atomic policy publication. Go supervises the C loader and pipes the encoded policy;
C alone pins descriptors and retains its exact task reference. Exact EOF, map freeze and durable
run birth precede publication into the controller tables and READY. Child failure is observed during publication; its timeout
never limits the admitted owner lifetime. Each real guest identity stays pinned until enforcement
is revoked. The helper descriptor limit covers the accepted 100,000 pinned objects plus
map/program/root descriptors; Docker defaults must not silently lower that policy limit.
Final pre-execution revalidation remains fresh.

Inventory uses at most five directory workers on macOS and eight on Linux.
More concurrent opens slowed down scans of many small directories on APFS.
Read batches stay bounded and the inventory limit is one million entries.
Each opened directory must match its discovered identity. No symlink is followed, no hidden or
`.git` subtree is omitted, and cross-device directories fail. The coordinator owns the resulting
map and restores WalkDir ordering before policy classification. A complete fresh inventory lets
the decider skip searches for absent `.coopignore` files; policies that exist still use the safe
reader. Built-in basename verdicts are memoized only within that decider.

A box's admission refuses a tree that moves while it is read. The walk
behind each live editor save (`inventorySource`) instead reads the changed
folder and its parent again after the workers finish, for at most 20
rounds. It never skips an entry: each folder in the result comes from one
complete listing, as if the walk had reached it later. Anything else, such
as a mount, still fails.

A folder the owner may not read, such as a database container's data
folder, fails a strict walk. A launch goes without it when Git ignores it
and tracks nothing in it, in any letter case (`inventoryCheckout`,
`inventorySource`, the watcher's census, then `skippedFolders`). A visible file with more hard links than the walk found
names is then withheld from the copy, because the missing name may be a
hidden file (`unaccountedLinks`). co:op's own identity markers have their
second name in its private state, so one that proves this is no such file
(`ownMarker`). Both lists stay out of the sharing digest.
The editor thread names them once (`syncNotices.without`), with the ignored
folders that hold most of the files (`linkHolders`). Ignore rules never
share such a file; pnpm users list `node_modules` in `box.private` (owner
decision, 2026-12-28).

A box or service on the project itself gets an empty read-only folder over
the unreadable one and an empty file over each such link. Kernel rules deny
both (`filesystemSnapshot.apart`), with `LocalFolder` so the runtime may
mount there. Mount protection walks first as always, and only a permission
error starts the second walk around a full listing (`folderGap`). No launch
remembers these paths as hidden, but while such a folder exists it keeps
every identity it cannot find: a box can `chmod` a folder for one launch
and back for the next. A service whose own volume line names the folder exactly (`serviceDecoy.named`)
gets the real one after the secret-file approval of that Compose file
(owner decision, 2026-12-29). The approval records the folder's inode and
creation time (`folderIdentity`), not the device, which a reboot
renumbers. So another folder under that name
keeps the cover and is asked about again. `checkOpened` compares it once
more, with no link followed, right before the containers start and again
after. Docker resolves a mount by path, so a swap that is undone between the
two checks is not seen, and a restart by Docker alone has no check. Without
kernel rules the start holds the workspace barrier, so no box can swap then.
With them, the service's rules still deny the project's hidden files. An
Apple guest pins the folder without following links before `checkFolders`
runs, and a restart in the VM keeps that mount. `shadowPlans.opened` is the one answer for the
source copy, the Compose snapshot, the kernel rules (`snapshotScope.opened`)
and Apple. The mount comes from the project, never from the private view.
In a service's private view a folder that the
project's Git ignores stays as it is, with no cover and no rule: only a
service can have closed it, and it holds the service's own data. The relay
moves nothing in or out of it (`sourceEdits.kept`). Any other closed folder
there still stops the start and the relay. More than 1,000 folders
and links refuse a mount plan (`folderGap.covered`), because each needs a
mount. `coop approve --share-file` and the review of a session's own update
in the project follow the same rule (`inventoryAround`, `reviewGitUpdate`).
A fork's review refuses every unreadable folder: its box can close the
folder that holds the settings which make a changed program need approval.
An unreadable folder with agent settings refuses every launch, session and
service (`closedSettings`): the host opens them by name, and they name the
programs to protect.
A folder can refuse a listing and still open what is in it by name
(mode 0311), so a service bind below one is refused by the folder's identity
(`folderGap.below`). The kernel rules deny below it by themselves.

When undoing a folder rename fails, a wildcard hide rule may no longer
match a file at its new path. `strand` then holds the whole folder until
the rename back works or no hidden file is left in it. The hold is
in the saved file list (`saveRecord.Stranded`), written as it starts, and
goes on in a reopened session and in the next baseline.

Only the exchange of a running session (`snapshotScope.live`) walks this
way. It checks each file again before it moves, and the next exchange finds
what its listing missed. The first copy, a baseline and a publication are
each decided by one listing, so they keep the strict walk.

On qualified APFS, final validation lists every name/type and stats every directory plus every
protected object, grant and ancestor. It reclassifies current names and refuses new protection
or changed protected identities. Public leaf identities need not be fetched again: the loader
still holds every initially protected object, so a new public alias inherits its denial. A change
to remembered identity authority falls back to full inventory. Other filesystems keep full
revalidation, including Linux leaf mount device checks.

Nothing is written into a root. The case/Unicode profile (`fsfilter.Profile`) is measured in the
admission's private state folder when it shares the root's device: APFS case sensitivity and
normalization belong to the whole volume. A root on another device gets both equivalences, so the
policy may deny spellings that volume would not resolve but never misses one it would.

Live source sync uses directory events only to schedule its usual scan. Quiet
trees still get a full scan after 450 ms on macOS (in-place writes can be
silent) or 2 s on Linux. If registration fails or exhausts its budget, the
regular 150 ms schedule takes over. First and final scans, pending edits and
service refreshes never wait for a filesystem notification. After a single
editor transfer, probe that file on both sides every 20 ms for up to one
second to catch quick in-place replies. A mismatch only wakes the normal
scan. Its stamps and file contents still decide what can travel.

On APFS, a new editor starts with the directory listings from its private
copy. Before accepting that copy, it rechecks the listings under the hidden
file lock and compares the new policy and identities with the original
snapshot. Atomic replacements update a separate map so this comparison
still has both versions. Each save verifies every directory, including hidden trees,
by device, inode, change time, permissions and nonzero data generation.
An atomic replacement rechecks the entire changed directory and refreshes
the file identity. Changes to the layout or to a directory with over 256
entries trigger a new tree walk. Only directories whose stamps still match
can supply their previous direct children. An uncertain stamp or ACL forces
a fresh listing there and prevents retaining the new inventory. Retention
ends with the editor and is capped at 150,000 objects and 16 MiB of path text.
Only fixed built-in basename matches carry over with the same list of names.
Every scan rebuilds the sharing rules, hidden aliases and startup inputs
under the usual lock. Transfers check both files and both Git views.
Linux keeps the full walk because a leaf mount can change independently.

FSEvents is not authoritative evidence that a retained inventory is current. Its flush can
return before completed filesystem changes are reported, even after draining the callback
queue. [Watchman documents the same unsupported synchronization guarantee](https://github.com/facebook/watchman/blob/main/website/docs/cookies.md#limitation-macos-fsevents).
The November 2026 prototype reproduced this on 100 fsynced creates. A live index would still
need fresh authority; a settling delay or watcher restart fallback does not close that gap.

## Private and shared Git stores

Direct sessions, including editor and fork sessions, run against a private
working folder. Host Git observations strip executable settings. A linked
configuration supplies structural settings only until the exporter has
verified the route and visibility. Check every component of a linked local
exclude file before copying its bytes. The private config can name a relative
include visible in the copy. The host never follows that directive for review.

A changed sparse selection changes the transfer fingerprint. Use the staged
and skipped names on both sides to continue ordinary saves inside the cone.
A Git tree alone cannot identify a sparse omission. Capture the flags under
the same index generation check and repeat the check on resumed sessions.
See `TestSessionSparseExit` and `TestFilesystemSessionWorkspaceRuntime`.

The shared mount rules below apply where the host owns the mounted store.
The relay evaluates startup paths against the host inventory independently.

## Git metadata on shared mounts (2026-12-22)

Host Git runs commands that a repository's own Git folder names, and none of that shows in
`git diff`: config keys (`core.fsmonitor`, `core.pager`, `core.sshCommand`, `core.editor`,
`core.hooksPath`, `credential.helper`, `alias.*` with `!`, `filter.*`, `merge.*.driver`,
`diff.*.textconv`, `uploadpack`, `receivepack`, and `include.path`, which brings any of them back),
every file in `hooks/`, and `info/attributes`, which names the filters that run. A box planted
`core.fsmonitor` and a `post-index-change` hook on 2026-12-22 and the hook ran on the owner's Mac.
The trusted Git view (trusted-git-view.md) protects co:op's own commands; this protects plain Git.

`gitMetadata` (filesystem_snapshot.go) classifies the project's `.git` and each Git folder in it.
In a main folder (`.git`, and each folder under `.git/modules/` that holds `objects` and `refs`
folders): `config`, `config.worktree` and `commondir` are `ReadOnly`; `hooks`, `info`, `remotes`
and `branches` are `Frozen`. In a linked worktree's folder (`.git/worktrees/*`): `commondir` and
`config.worktree`. For a registration outside this project, freeze the backlink, index, HEAD
and operation names including absent names. Require matching pointers in both directions to
recognize a local checkout. Freezing the entire registration prevents even main-checkout
`git gc` from creating `HEAD.lock` during reflog expiry. A root `.git` that is
not a folder (the project is a linked worktree or submodule) is `ReadOnly`. Facts that are easy to
get wrong:

- **`Frozen` (flag 32) is the only write-deny that covers a subtree.** `ReadOnly` applies to the
  leaf alone (`restricted()` in filter.c), so `ReadOnly` on `hooks/` would still let the box add a
  file inside it. `Frozen` denies WRITE and MOVE at any depth and leaves reads alone. `ReadOnly` on
  a folder is still useful: the folder cannot be renamed or removed while its contents stay
  writable (used on a submodule's `objects` and `refs`, below).
- **Every existing path in a frozen folder is an entry too.** The folder's rule is found by
  walking up from the file, so a hard link to `hooks/pre-commit` that already exists elsewhere in
  the project would not pass it. With its own label the file is denied under either name. The box
  cannot make such a link itself (`inode_link` asks MOVE on the old name).
- **A path that does not exist is `Policy.Reserved`, not an entry.** The loader opens every entry
  (`pin_path`), so an absent path fails admission. A reserved path goes into the paths table only;
  its folders are pinned. The create, rename, link and symlink hooks all hash the new name, so the
  box cannot create it. Both `revalidate` paths compare `Reserved`.
- **`commondir` must be reserved in the MAIN Git folder.** Git honors `commondir` in any Git folder:
  a box that created `.git/commondir` pointing at its own copy got its config read by host Git
  (confirmed with Git 2.39). `config.worktree` is inert until `extensions.worktreeConfig` is set,
  which needs a config write, and is reserved anyway.
- **Custody on `.git` is what makes this hold.** An entry puts `Custody` on each ancestor, so the
  box cannot rename `.git` away and build another. The same idea with read-only bind mounts fails
  for this reason: `mv .git .git2` succeeds and the binds move with the folder.
- **What marks a submodule's folder must not be the box's to remove.** The first version asked for
  a `HEAD` file: the box could replace `HEAD` with a link and the next launch skipped the folder
  (and `logs/` and `refs/remotes/origin/` hold a `HEAD` too, so they were taken for Git folders).
  `objects` and `refs` are `ReadOnly` folders there, so the box cannot rename or remove them.
- **The host is not governed.** co:op appends to `info/exclude` and the owner's `git config`
  replaces `config` by rename. The path rule covers the new inode; the object label stays on the
  old one.
- **Git metadata counts in `digest()` by path and flags, not by file identity** (version 2,
  2026-12-23). The digest decides whether a kept service is replaced. Host Git replaces `config`
  whenever it saves a setting, so with that identity in it a database restarted after
  `git push -u` on the host. Scratch worktrees under the project stay out of the digest.
  A new outside worktree changes it. A Docker session with a Git bind includes those
  registrations on fast joins too. Editing a pending message or starting a rebase in
  an existing outside checkout leaves its rules intact. A new submodule Git folder (`.git/modules/*`) does count:
  it is rare and has a `config` and hooks of its own.
- **On their own the rules break only commands that save a setting** (`git config`, `git remote
  add`, `git branch -u`, `git submodule init`, `git sparse-checkout set`; `push -u` succeeds and
  prints an error; Git 2.39 exits 1 on `checkout -b x origin/y` when it cannot save the upstream,
  2.47 prints an error and exits 0). The private Git folder below gives all of them back
  except `sparse-checkout set`, which writes the reserved `config.worktree` and the frozen
  `info/sparse-checkout`. A program that runs the real Git by its full path, or a box without the
  folder, still sees this. `git gc` prints that it
  cannot update `info/refs` and succeeds. co:op's own in-box code writes none of these paths.
- For mount protection, copy a registered external worktree's root pointer as a readable,
  read-only policy after processing existing secret covers. Verify the registration in both
  directions, the single link, identity and contents before reusing a parked launch. The
  snapshot never binds the external store. The service copy is keyed by content and read
  permissions. A direct service bind also checks case variants. Use a bounded, rooted
  read on Apple and Docker. A root pointer is stationary. Mounting a child pointer
  instead would block Git when it deinitializes or moves that child.
- On mount fallback, an ordinary writable launch that prepared the Git launcher
  uses a read-only snapshot of its existing single-link `.git/config`. Freeze
  the original bytes separately from the launcher’s private settings. Verify
  identity and content before launch and reuse. Reinitializing the same checkout
  uses its private config. Initializing another repository must remain native.
  Copy an existing real `.git/hooks` directory for the launch as well. Git LFS
  can otherwise write hooks on the host. Budget both path components on folding
  disks. Recheck the visible hook bytes, modes and link targets and missing
  paths before lending a spare. Hidden config and hooks enter the alias
  inventory even for read-only launches. The launcher parses 1 MiB at most.
  A raw copy can hold up to 16 MiB. Disposable checks keep native Git. Services
  have no launcher and their durable policy cache must never hold the raw config.
- OrbStack can leave a nested file bind listed as read-only while an atomic host
  save makes the new file writable at the same path. Foreground mounts still have
  that limitation. For writable Docker service mounts of the checkout or its Git
  directory, cover the entire store. Keep temporary Git data under a private
  project and daemon lock. Final creation gets a fresh directory per service.
  Keep mounts for stopped containers. A failed inventory retains all copies.
  Check a separate label for private mounts so kernel sessions can use live Git
  without a snapshot. Session joins include refs, logical index entries, module
  stores, settings and hook content. An exact healthy stack can skip another up
  without giving its writable sources to Compose. At teardown compare private
  refs, index and operation files to a baseline outside all mounts. Detach the
  store for manual recovery on change or uncertainty. Keep disposable checks on their own native store. A direct
  config bind gets a separate immutable copy. A direct hooks mount gets its
  own folder. Never resolve a subpath of an earlier writable store at startup.
- **Not covered** (docs/box.md lists these for users): other Git metadata under mount protection (the mount validator
  refuses a bind nested in the writable project, and binds alone do not hold, see above); a NEW
  repository nested in the project, which runs on host `git status` once the box adds a gitlink
  for it to the index (confirmed), and the `.git` file of an existing submodule's working folder;
  a tracked folder `core.hooksPath` names (left writable on purpose; an untracked one gets a copy: see the section on hooks folders); a Git folder the host
  creates while the box runs; and rebase state with `exec`
  steps, which runs only on `git rebase --continue`. Only Git folders under `.git` are marked: a
  nested repository elsewhere is the box's own scratch work, and marking one would stop the box
  removing a worktree it made in a task's `tmp/`.
- [Git object stores](https://git-scm.com/docs/gitrepository-layout) can borrow objects via
  `objects/info/alternates`. The HTTP fetcher also uses `http-alternates`. Protect both names,
  including absent files, existing aliases and resolved in-project destinations. Keep these
  rules in the private map so they add no approval targets. The folders remain writable for
  commit graphs, pack lists and maintenance. Existing [shared clones](https://git-scm.com/docs/git-clone)
  can still read their borrowed objects. Initialized modules under a linked worktree have
  separate lists and must count in the service digest even though the worktree itself does not.
- Index extensions, `HEAD`, refs, `MERGE_*`, `shallow` and
  `sequencer/todo` run nothing (reviewed 2026-12-22).
- **What stays writable is reported, not protected** (2026-12-23). Refs, the stash, submodule
  `.git` files and rebase state must stay writable for live commits and staging.
  `forkspace.CaptureGitFacts` records them before a box starts and `GitFacts.Changes` lists what
  differs after it ended (internal/forkspace/gitfacts.go): `box.Run` beside `prepareGitSettings`
  with the same condition, the loop around each work attempt (`RunSpec.GitChangesByCaller`, set
  only on work-mode boxes, keeps `box.Run` from printing a second list; review, rebase and
  preflight boxes print their own). Approval and reporting share the repository's
  operation markers. A sequencer's pending commands and options contribute to a
  digest. A stopped cherry-pick or revert owns its sequencer row. An unchanged
  operation produces no warning. Bisect state is independent. The host still owns
  the decision to continue or abort. Reporting alone cannot isolate operations.

  The trusted view rejects special files in refs and logs. If a file changes during
  the read, Git can still wait for a writer. All Git calls during capture or comparison
  share one 3 s context (`gitFactsLimit`). A stopped comparison prints nothing.
  The command is printed on its own line and `·` and Unicode spaces are escaped in box-written
  fields, or a ref or exec line could forge the command field; a branch that moved forward is
  never listed (its restore command would discard commits); remote-tracking refs are only
  counted; an unreadable or empty stash log while `refs/stash` exists is skipped (`git log -g`
  exits 0 with no output for a log that is a folder); refs are read with one
  `for-each-ref` through the trusted view, and `%(HEAD)` marks the checked-out branch, so no
  `symbolic-ref` call is needed; a symbolic ref (`origin/HEAD`) is compared by the ref it names,
  or every fetch would list it. Replacements also report new names and changes to the resolved
  object ID because a host tool can interpret the same commit differently. `refs/stash` is compared by its reflog entries, because a new
  stash moves it; the restore command quotes a ref name a shell would read (`refs/tags/$(id)` is
  a valid name); files in `.git` are read through `os.Root` with `O_NONBLOCK` and a size limit,
  since the box can make any of them a link or a FIFO; the index is listed for gitlinks only when
  `.gitmodules` or `.git/modules` exists, to save a Git process per launch. Measured on this
  repository (3,000 files, 93 refs): 12 ms at start and 13 ms at end, and about 30 ms each with
  500 refs and a stash. Tests: `TestGitFacts*`, `TestRunListsGitStateChangedWhileTheBoxRan`,
  `TestTaskAttemptListsGitStateItsBoxChanged`.

Tests: `TestFilesystemSnapshotProtectsGitMetadata`, `TestFilesystemSnapshotProtectsGitFile`,
`TestKernelPolicyReservesPathsWithoutPinningThem`, and live `TestFilesystemGitMetadataRuntime`
(testdata/filesystem_git_metadata.py), which fails when the classifier's result is dropped.

### Private Git folder

On a case-insensitive disk the mount fallback can expand one `.coopignore`
to 1,024 read-only mounts. Docker Desktop processes the full source path for
each spelling. Repeating a long assignment path can delay the next launch
by minutes. Keep each new file with aliases under a short private directory
keyed by the host assignment and checkout. Only mount the verified file.
All spellings use one inode so Git can abort a rebase. Reuse a matching old
pin when reopening a draft. Never write a pin list to the shared editor record.

A parked worker keeps its files. Retire and sync the assignment record before
deleting the pins. Fork removal also collects parked copies by generation.
After a worker with aliases stops, Docker Desktop can still deny deletion.
Only a permission error on macOS triggers the bounded retry. Recheck the
directory on every attempt and never replay publication or change permissions.

Private checkouts keep their own Git settings. On Apple, a fresh VM can assign
a different inode number to the same file. The first lookup can report the
owner as root before the guest user mapping takes effect. The guest Git
launcher refreshes the index before sparse checkout changes and twice before
`git rebase --abort`. Without the second pass Git tried to replace a protected
`.coopignore` during an abort. Conflicted stages, genuine edits and sparse
flags stay under Git's control. The refresh runs only in the guest. It takes
the original global options and leaves standard input for the requested command.

Docker Desktop can change a guest inode *during* a rebase, between the
checkout of the parent and the first pick. The file, index and parent can
all have the same blob and Git still refuses to overwrite it. In a disposable
rebase attempt, the launcher recognizes the exact pinned command at the
checkout root. It checks the original head and detached target, and that
the only pick in `done` is first in the todo list again. A clean `git status`
refreshes the index. Only then does it continue once. Ordinary Git commands
and real conflicts keep Git's own behavior.

gitsettings.go gives every box that can write a checkout with a real `.git` folder a place where
Git can save settings, under every protection backend. Each launch builds a new folder on the host
(`~/.local/state/coop/git-settings/<sha256 of the real path>/boxes/<id>`, mode 0700) and mounts it
writable at `/coop/git`. Its `.git` is a common Git folder: a `config` that is a full copy of the
project's, and a link to every other entry of the project's `.git` by its path in the box. Its
`exec` holds Git's programs for the launcher (below). A `git` launcher, mounted first on PATH
(`/opt/coop/bin/git`), sets `GIT_COMMON_DIR` to that folder for the project's repository. It is
convenience only: the kernel rules above are the boundary, with or without it. A sign-in box, a
read-only checkout, a grading box and a project whose `.git` is a file or a link get none of it
(such a project's Git folder is outside the mount, so Git does not work in that box at all). A fork
is a clone with a `.git` folder of its own, so its boxes get it like any checkout's. Facts that are
easy to get wrong:

The folder and what is saved:

- **The config is a copy, not an include of the project's.** With an include, Git edits only the
  including file: `remote set-url` added a second URL, `remote rename` died half-way,
  `config --local --get` of a project key found nothing and `--unset` of one exited 5. Git also
  does not read the repository format through an include. A relative `include.path` or
  `includeIf.*.path` in the copy is rewritten to the project's `.git` in the box
  (`anchorGitIncludes`), because Git reads a relative one from the including file's folder. It is
  replaced where it stands (`--fixed-value --replace-all`): removing and adding it again moved it
  to the end of its section and changed which value wins.
- **Nothing a box wrote is given to another box as it is.** The folder is removed when the launch
  ends (`gitSettings.close`). A launch holds a lock on `boxes/<id>.lock` for its whole life, so the
  next launch can tell a dead launch's folder from a running launch's, saves from it and removes
  it (`reapGitSettings`). A killed launch can leave its container running, so the folder goes only
  when the runtime's list of bound folders was read and does not hold it (`gitSettingsMounted`);
  when the runtime cannot say, it stays. Removal first gives each folder its owner's permissions
  back, since a box can leave one with mode 000, and follows no link. A real folder a box put where a link was, a planted `config.lock` or a huge
  config dies with the folder.
- **Saved settings live on the host only**, in `saved.json` beside `boxes/`, never mounted. When a
  box ends, the host compares the config the box left with the one it was given
  (`boxes/<id>.initial`, out of the box's reach). The record pairs the starting config with
  the original host values for keys changed by a saved setting. Recovery reads older plain
  config records conservatively. A malformed JSON record contributes no settings.
- **A host edit takes precedence.** Under `saved.lock`, compare each changed key with its
  launch-time host values. Skip a key if the host changed it, including additions or removals.
  Otherwise a value matching the host clears the override. A removal is an empty list.
  Boxes starting from the same host value retain the last finisher's choice. On the next launch,
  discard saved values whose recorded host values have changed since the last check.
- **The record is bounded**: 256 keys and 64 KiB of keys, values and bases (`savedGitSettingsFit`).
  A box that would take it past either saves nothing and the record stays as it was; a record over
  the bounds on disk loads as empty. Without the bounds a box could write 50,000 keys and every
  later launch paid for them.
- **Applying does not start Git per saved key.** Git lists the project's config once and the
  result once; new values are appended in one write as text co:op quotes itself
  (`writeGitSetting`), and the box gets the plain copy when that last listing is not exactly what
  was meant. Only a saved key the project's config also has costs one `--unset-all` (254 of them
  measured 1.7 s on a Mac; a full record of new keys took 3 starts and 21 ms).
- **The list holds data-only keys**: `remote.<n>.url|pushurl|fetch|push|tagopt`,
  `branch.<n>.remote|merge|rebase`, `submodule.<n>.url|active`, `user.name`, `user.email`. Beside
  them are keys that name a program and must stay out: `remote.<n>.uploadpack`, `receivepack`,
  `vcs`, `proxy`, and `submodule.<n>.update` (takes `!command`). A value with a control byte is not
  saved. An address (`url`, `pushurl`, and `branch.<n>.remote`, which may be a URL) that starts with
  `ext::` or `-` is not saved; `tagopt` is not an address, its real values start with `--`. The
  check runs again when the record is applied, so a changed `saved.json` gives no more than a box
  has.
- **`core.sparseCheckout` and `core.sparseCheckoutCone` are not in the list.** `git sparse-checkout
  set` cannot work under the kernel rules: it writes `config.worktree` (reserved) and
  `info/sparse-checkout` (frozen). The keys alone would turn sparse mode on with no patterns.
- **The host reads a box's config as bytes, never as a path.** `readBoxGitConfig` opens it inside
  the folder (`os.OpenRoot`) with `O_NOFOLLOW|O_NONBLOCK`, and takes a regular file of at most
  1 MiB. A link out, a pipe, a folder or a large file saves nothing and costs nothing. Git then
  lists a copy in co:op's state (`forkspace.ConfigFile`: `config --file F --no-includes`, with no
  repository and no user or system config). Saved settings are applied with Git too
  (`--unset-all`, then `--add` per value), never by joining text.
- **`gc.pid` and `lost-found` are not linked into the project**: Git replaces such a file by
  rename, so a link would not hold. They die with the box.
- **A launch writes nothing in the project's `.git`.** The scripted suites compare the whole
  repository, `.git` included, around a read-only command (`liveprovider.VerifyRepository`).
- **No sweep drops the state of a checkout that is gone.** What stays is `saved.json`. A launch
  removes its own temporary files there (`read-*.config`, `saved-*.json`) once they are an hour old.

The launcher:

- **The variable is set per command, never box-wide.** With it in the box's environment, an
  unrelated repository in `/tmp` took the private folder as its common folder.
- **The common case starts no other program.** For a command run inside the project the launcher
  finds the repository with the shell's own tests: it walks up from `$PWD` (or the `-C` folder) to
  the nearest `.git`, follows a `gitdir:` file and a `commondir` file, and compares with `-ef`.
  `GIT_DIR`, `--git-dir` and `--bare` go through the same test. It asks the real Git
  (`rev-parse --git-common-dir`) only when it cannot tell: `GIT_CEILING_DIRECTORIES` is set, a
  folder on the way up is reached through a link, `$PWD` is stale, or a `.git` is not a repository.
  Measured in the box image, 200 runs of `git status`: 0.56 ms each with the real Git, 0.94 ms
  through the launcher, 1.78 ms through the first launcher, which always asked.
- **A child of Git inherits `GIT_COMMON_DIR` and, by default, does not pass the launcher.** Git
  puts its exec folder first on PATH for hooks, `!` aliases, `rebase -x` and `bisect run`, so
  their `git` is the real one and a `git init` or a commit in another repository used the
  project's refs and config. Two things fix it. The launcher sets `GIT_EXEC_PATH` to
  `/coop/git/exec`, which it fills once per box with links to the real exec folder's programs
  around itself as `git`. And a `GIT_COMMON_DIR` equal to the box's own private folder is never
  trusted: the launcher drops it and decides again from the repository this call addresses. Another
  value is the caller's and is left alone.
- **Still not covered**: a child that runs Git by its full path (`/usr/bin/git`), or a dashed
  program (`git-upload-pack`) directly, keeps the inherited variable.
- **A box that outlives its folder keeps a working Git.** When `$COOP_GIT_COMMON/config` is not a
  regular file the launcher runs the real Git without the variable: the project as it is, and
  only saving a setting fails.
- **`git rev-parse --git-common-dir` and `git worktree list` would print the private folder**
  (`/coop/git/.git`, and `/coop/git` as the main worktree), and tools find the main checkout that
  way. For those two the launcher pipes Git's output through a filter that replaces a line that
  is exactly the private path (or, for the list, starts with it) with the project's. Git's exit
  status comes back on descriptor 4, since a pipe gives the last command's; errors are not
  piped; `-z` output is left alone. The printed path still works as `--git-dir`: the launcher
  sees the project and sets the variable.
- **Git gives a linked worktree's hook that worktree's `GIT_DIR`**, in a box or not. Every Git
  command in such a hook is for that repository unless the hook clears the variable.
- **Commands that make or serve another repository never get the variable**: `clone`, `init`,
  `upload-pack`, `receive-pack`, `upload-archive` and the like. Run from inside the project they
  would build or serve on the private folder: Git 2.39 fails a `clone` there with
  `refs/heads: No such file or directory`.
- **The command word is looked up as an alias only when it is not one of Git's own commands**
  (`coop_git_builtin`), since Git ignores an alias with a built-in's name. One `git config --get`
  per level, four levels at most. An alias for `clone` or `init` is passed along as `-c alias.x=…`,
  because the config it may be saved in is the private one, which that command does not read. A
  `!` alias is left alone: the Git it starts comes back to the launcher.
- **`git worktree add` needs two things.** It cannot create `worktrees/` through a dangling link, so
  the launcher makes `.git/worktrees` in the project first. And it records the private folder's
  path in the new worktree's `.git` file, which the host and the next box do not have, so the
  launcher does not `exec` for `git worktree`: after Git returns it rewrites each such file to the
  project's `.git/worktrees/<name>`. A submodule's `.git` file and `core.worktree` need no fix.
- **Git LFS cannot create `lfs/` through a dangling link** and would otherwise keep its objects in
  the private folder, where they die with the box. The launcher makes `.git/lfs` in the project when
  the command is `git lfs`, or when the checkout's root `.gitattributes` names `filter=lfs` and
  `git-lfs` is on PATH. Both tests are shell built-ins and run only while the folder is missing.
  `rr-cache`, `modules`, `logs`, `packed-refs` and `shallow` need nothing: Git creates those through
  the link itself (Git 2.39 and 2.47).
- **The common folder needs a `HEAD` link**, or `git worktree list` shows the main worktree as
  detached. It prints the folder's parent as the main worktree's path, which is why the common
  folder is named `.git`.
- **What a box creates in the common folder that the project lacks dies with the box**:
  `description`, `gc.log`, `gc.pid`.
- **The mount passes the validators as an exact source.** The folder is inside co:op's state
  folder, which `authorityProtection` fences, so `protectRunPrivateState` allows
  `spec.gitSettingsDir` alone. Prepare it after private volumes and task mounts are known. Update
  `filtered.authoritySpec` with just this box's folder. The launcher is a generated run file like
  `coop-gate-slot`.
- **Linked configs use the same private copy.** Resolve each component in disk order. Check the
  route against hidden names and mounts and read the regular destination through a pinned root.
  The source key covers the link chain and final name. Plain files have an empty source key.
  A change of route invalidates saved keys and unfinished edits. A replacement at the same
  path still uses the host comparison per key. Relative includes keep their `.git` anchor.
- **Save only after confirmed retirement.** An uncertain cancellation releases the lock. A
  new launch checks runtime mounts before recovering a draft. Never harvest a live copy.

Tests: gitsettings_test.go (the list, the save, the bounded read, dead boxes, the launcher against
a fake Git that counts how often it is started, and the launcher with the real Git across two
launches), live `TestFilesystemGitSettingsRuntime` (testdata/filesystem_git_settings.py, two boxes
on one repository), and the live test above, which shows the real Git is still denied.

## Files Git's settings include from the checkout are read-only in the box (2026-12-23)

Host Git reads every key of a file `include.path` names, and takes filters and hidden files from
`core.attributesFile` and `core.excludesFile`. With such a file inside the checkout (the usual
`include.path = ../.gitconfig`) a box that could write it set `core.fsmonitor` or an alias and ran
a command at the owner's next Git command, as with `.git/config`. `readGitTargets`
(hostfiles_git.go) reads the names at each launch and `readHostFileRules` (hostfiles_policy.go)
applies them with the closures the Claude rules use, for a checkout that is not a fork:

- each `include.path` and `includeIf.<any>.path` target in the checkout: `ReadOnly` or reserved
  (kind `settings`), `.git/extra.config` included; `core.attributesFile` and `core.excludesFile`
  targets: the same (kind `attributes`);
- a `.git/hooks`, `.git/info` or `.git/config` that is a link: what it leads to in the checkout is
  `Frozen` with its subtree (kinds `hooks`, `info`) or `ReadOnly` (`settings`); a link inside
  such a folder also protects its target (kind `hook`). The link keeps `gitMetadata`'s rule.

**A tracked folder `core.hooksPath` names is deliberately NOT protected** (owner's decision,
2026-12-23: option 2, the next section). A full version froze every hooks folder (`.githooks` from `coop init`; Husky's `.husky/_` plus the 28
hook names in `.husky`, since `_/h` runs the file of the same name in the parent) and was measured
in a live box with Git 2.47.3 before it was cut:

| In the box, across a commit that changes a tracked hook | Exit | Result |
|---|---|---|
| `git checkout <branch>` | 0 | prints `unable to unlink old '.githooks/pre-commit': Permission denied`; HEAD and every other file move; the hook keeps its bytes and reads as modified, so `git commit -a` there would record the old hook |
| `git stash` in that state | 1 | saves an entry, then `Could not reset index file` |
| `git checkout -f <first branch>` | 1 | same line; the tree is clean after |
| `git merge <branch>` | 2 | `Merge with strategy ort failed`; nothing changed, no `MERGE_HEAD` |
| `git rebase <branch>` | 1 | `could not detach HEAD`; HEAD unmoved, the other branch's files written; `git reset --hard` restores |

Husky's install failed too: husky 9.1.7 `index.js` (read from the npm tarball) runs
`git config core.hooksPath`, then `rmSync('.husky/_/husky.sh', {force: true})`, `mkdirSync` and a
write per hook with no `try`; the first unlink got `EACCES`, so the `prepare` script and with it
`npm install` exit 1. `HUSKY=0` skips the install, and set for the whole box it would also turn
the hooks off in `_/h`. Against that cost, the hooks usually call code the box can write anyway
(`make check`, `npx lint-staged`). The full patch is kept outside the repository as
`~/.cache/coop-gitro-probe/g7-full-with-hook-folders.patch` (base 0bf0d863a).

Facts that are easy to get wrong:

- **What is read.** `.git/config` and `.git/config.worktree` (whether or not
  `extensions.worktreeConfig` is set; a linked `config.worktree` is followed like a linked
  `config`) through `hostFileTree.resolve` and `readSmallFile` (no link in the path, at most
  1 MiB), then each include that is in the checkout, at most `maxGitIncludeDepth` (4) deep and
  `maxGitIncludeFiles` (16) files, every condition taken. A target past either bound is protected
  and not read. Nothing outside the checkout is opened: no global, XDG or system config is read,
  so a checkout file that `~/.gitconfig` includes (absolute or `~/`) is not protected. The
  `config.worktree` of a linked worktree (`.git/worktrees/*`) is not walked either: Git reads it
  from another working folder, and `gitMetadata` already keeps the box from writing it.
- **An include path is walked as the disk walks it.** `gitPathInside` joins the value to the
  folder of the including file's name without cleaning, and `resolve` no longer cleans either:
  `..` pops the folder the names before it led to. With `link -> deep/dir`, `../link/a.cfg`
  including `../evil.cfg` is `deep/evil.cfg`; a lexical clean protected `evil.cfg` instead. A
  path that is outside by its name alone is skipped silently, one that leaves through a link is
  a `gitUnread` row.
- **A settings file is read once per name it is reached by** (`read` is keyed by naming path and
  resolved file): a relative include starts from the folder of the name, so `one/s.cfg` and a
  link `two/s.cfg` to it name `one/rel.cfg` and `two/rel.cfg`. Each reading counts toward the 16.
- **What stands in an include's place stays there.** An include that names a folder, or whose
  path has a regular file where it needs a folder (`resolved.blocked`), reads nothing today; the
  folder or that file is `ReadOnly`, so the box cannot move it aside and put its own file under
  the name. Such a name is not in the manifest's `git` and takes no proposal.
- **A proposal is spelled as the host spells it** (`gitPathSpelledAsHost`). `gitPathNamed`
  compares folded names; on a disk that tells `Tools` from `tools`, a proposal under
  `Tools/Hooks` would publish as an ordinary new file. The part of the proposal's path that
  stands for the named path must be that path, or a spelling the host's disk opens as the same
  file (same device and inode); else it is `Refused` with the host's spelling. The static Claude
  paths have no such check. Git itself lists each file (`listGitConfigBytes`: a copy in
  the temp folder, `config --file F --no-includes`, no repository, no user or system config), so
  no parser of ours decides what a key is.
- **Before starting Git**, `mayNameGitInputs` looks for an include section or one of
  `hooksPath`, `attributesFile` and `excludesFile`, ignoring case. A path containing
  `includes` alone doesn't consume one of the 16 parser slots for ordinary modules.
  `claudeHostFiles` keeps its answer on the census (`filesystemInventory.hostRules`), which a
  launch asks three times.
- **Linked Git inputs.** `linkedGitInputs` checks [Git’s hook names](https://git-scm.com/docs/githooks)
  and selected `info` files inside ordinary folders. It follows initialized module groups
  and worktrees, including their `config.worktree` links. Both inventory and review use the
  same sorted, bounded folder lookup. `fsfilter.MaxPaths` is independent of the 512 proposal
  limit. A linked `commondir` is a private pointer. Both `config.worktree` and module
  `config` can link to settings files. Track their include graphs with distinct origins
  so losing just one consumer invalidates a review. Scan ordinary module settings last
  with a separate 16 MiB read limit. Keep hooks in other worktrees out of the parent index.
- [Git 2.47.3](https://github.com/git/git/blob/v2.47.3/builtin/submodule--helper.c#L2362-L2391)
  rewrites `core.worktree` during an initialized module's no-fetch update. The managed
  image builds a helper from the matching Debian source. The Git launcher selects it
  only for the matching distro Git's `submodule--helper update` in this project and
  its modules. A single unchanged value skips the write. Preserve real Git errors,
  including checkout conflicts. Recursive updates pass `GIT_DIR=.git` and rely on
  the common directory returned by Git's probe. This launcher is a compatibility aid.
  Filesystem rules still enforce the write restrictions for every program.
- **Private session modules.** Validate the parent registration and the
  reciprocal worktree setting from the same rooted, visible bytes. A module
  gets its own HEAD and index. Also pack an available detached commit requested
  by the parent so recursive updates work offline. Rebase visible includes from
  the original store. Host actions still read the data-only projection.
  A reviewed edit of the linked target refreshes only an unchanged private
  projection during continuation. Check each approved deletion against the
  predicted remaining Git inputs. Keep the child's source out of parent saves
  and validate changes to the parent gitlink separately.
- **Relative child attributes and excludes.** Use the worktree registration or
  module's `core.worktree` and require a matching return pointer. The common config
  applies to registered worktrees too. A previous, shorter `config.worktree` route
  to the same include must not suppress the common one. Bound registrations and
  history probes independently to 16 each. Use the owning checkout's trusted index
  and local history for each link and destination. A parent that used to be a file
  must also remain editable. Exclude descendants when looking for that case.
  Git can exit zero leaving stale bytes on a refused switch. A registration outside
  the checkout has no local base. A history failure, including a module config link
  the trusted Git view refuses, leaves these additional paths shared. Absolute
  targets, config includes and the original top-level protections stay separate.
- **Where a relative path starts.** `core.attributesFile` and `core.excludesFile` from the
  checkout's top folder; an include from the folder of the file that names it, by that file's
  name and not where a link leads (`../.gitconfig` in `.git/config` is `.gitconfig`). `~/x` is
  expanded, and `~user` and `%(prefix)` are outside.
- **Unreadable never fails the launch.** A config Git cannot list, a special file, a link out of
  the checkout or a bound passed keeps what was read and adds a row to `gitUnread`; run.go prints
  `Git settings not read, what they name stays writable: …`.
- **The digest needs nothing new.** The paths are in `claudeRules.flags`, so `hostFiles` holds
  their objects and `digest()` counts them by path and flags: a host save of the included file
  or a file made under a reserved name restarts nothing, a branch switch that removes and
  restores the included file restarts nothing, and a first include does
  (`TestGitNamedFilesCountInTheServiceDigestByName`). Each ancestor of an included file or
  named command has the same `Folder` path rule whether present or absent. An existing
  directory is pinned with `Custody`. An absent one has no inode pin. The directory is
  excluded from proposals, and a change to the configured target still restarts the service.
- **Proposals are per project and per launch.** The manifest records the resolved paths with
  their kinds in `git` (`hostGitPath`; optional, version unchanged). `gitPathKind` accepts a file
  of that list or any file below a folder of it, so a new hook in a linked hooks target is a
  `create`. Above `hostFilesNamed`, `scanHostFileBox` reads the host's settings again
  (`currentGitPaths`, a `hostFileTree` with no inventory that asks the disk) once per box, and
  only when such a path has a change: a path they no longer lead to is `Refused`
  (`hostFileUnnamed`). Admission compares the resolved list under the proposal lock. A review
  and each individual write require the same resolved name, Git purpose and originating
  administrative directories. Replacing a link
  with another spelling of the same destination still works. A switch from hooks to info
  requires a fresh proposal. The change is judged first, because `key()` holds the conflict and must be
  the same for the status scan, which reads no settings. `Publish` reviews again under the lock,
  so settings changed after the person read the review give another digest and nothing is written.
- **Staging is still `.claude/.coop-publish`.** It is reserved `Frozen` in every checkout that is
  not a fork, with or without a `.claude`, and on the checkout's filesystem. The publication makes
  `.claude` for the rename and removes it again.
- **A tracked included file has the checkout cost above** in the box: `git checkout` across a
  commit that changes `.gitconfig` exits 0 with `unable to unlink old`, leaves it as modified, and
  `git checkout -f` back restores the tree (measured in the live test).
- A project hook path may resolve into a registered child. Check the child index
  and history before covering it. Verify both pointers and a usable store. A
  reciprocal pair of text files alone cannot opt a generated folder out. Sparse
  modules can move `core.worktree` to `config.worktree`. A copy above a linked
  worktree would divert the entire checkout, so check up to 16 registrations.
- Limits include forks, mount protection, paths configured only as child hook
  folders, files named by global, XDG or system config, and files first included
  after the box started.

Proof: `TestReadGitTargets*`, `TestFilesystemSnapshotProtectsWhatGitSettingsName`,
`TestFilesystemSnapshotWithGitSettingsThatCannotBeRead`,
`TestReadGitTargetsWalksIncludePathsAsTheDiskDoes`,
`TestFilesystemSnapshotKeepsWhatStandsInAnIncludesPlace`,
`TestHostFilesRefuseAGitProposalUnderAnotherSpelling`,
`TestGitNamedFilesCountInTheServiceDigestByName`, `TestHostFilesProposeGitSettingsAndLinkedHooks`,
`TestHostFilesRefuseAGitPathTheSettingsNoLongerName`,
`TestHostFilesPublishOfGitFilesIsAllOrNothing`, live `TestFilesystemGitHostFilesRuntime`
(testdata/filesystem_git_host_files.py: an included tracked `.gitconfig`, and a `.git/hooks` linked
to `tools/hooks`).

## A hooks folder Git tracks nothing in is a private copy in the box (2026-12-23)

Owner's decision on the table above: tracked hooks stay ordinary source, and a hooks folder with
no tracked file (Husky's `.husky/_`, generated and ignored) gets a private writable copy in the
box. hookfolder.go:

- **Which folders** (`generatedHookFolders`): the one `forkspace.HooksFolder` returns (the
  repository's own `core.hooksPath`, else the global one), `.husky/_` and up to 16 candidates
  from local, worktree and included settings (including conditional branches), each resolved with
  `hostFileTree.resolve` to a real folder inside the project with no link in the result, not
  under `.git`, and with no index entry or reachable history below it. A linked checkout
  qualifies too. A fork does not. A failed Git observation leaves the folder shared with a note.
- **`.husky/_` counts before any setting names it.** In a fresh clone `core.hooksPath` is unset
  until Husky runs. A box that ran `npm install` then wrote the host's `.husky/_`, and Husky on
  the host later rewrites only its 14 hook names, so a `post-index-change` a box left there
  would run. `makeHuskyHooksFolder` makes an empty `.husky/_` before the census when `.husky`
  is a real folder, so the box's install lands in the copy.
- **No other missing folder is made.** A configured folder that is absent on this branch may be
  tracked on another (`.githooks` on a branch from before `coop init`). A copy over it would
  take the files a checkout in the box writes, and the host would see them deleted.
- **The copy** (`copyHookFolders`) is a folder in the launch's run files (`coop-git-hooks-*`
  under `artifacts.parent`), seeded through `os.Root` with regular files and their modes,
  folders, and links as links; pipes and sockets are skipped, a path the snapshot hides is left
  out, and past 4096 entries or 64 MiB the box gets an empty folder and a warning. It is in
  `tmpDirs`, which both mount validators take as generated sources, and is removed with
  `removeBoxFolder` when the launch ends. A killed launch leaves it to the daily sweep of run
  files. It is mounted with `-v <copy>:<workdir>/<folder>` after the project's bind.
- **The kernel rule** (`claudeRules.privateFlags`): the host's folder and each path in it are
  `Frozen`, which gives every folder above it `Custody`. They are kept apart from
  `claudeRules.flags` so `prepareHostFiles` seeds none of them for proposals, and they are in
  `hostFiles` so the digest counts them by name: Husky's install on the host restarts nothing.
  A project gains the entry once, which restarts its kept services once.
- **The rule and the copy come from one answer.** Under kernel protection the launch mounts a
  copy for exactly `snapshot.hookFolders`. A frozen folder with no copy fails `npm install` in
  the box (live mutation). Mount protection has no snapshot and asks the disk
  (`mountHookFolders`).
- **Services have the rule and no copy.** Read from husky's `index.js`, not run: in a service
  Husky already stops at its first step, `git config core.hooksPath`, which cannot write
  `.git/config`, or skips when the image has no Git.
- **Cost per candidate**. The trusted Git observation reads the index, then checks reachable
  history only for untracked folders. The two calls share a three-second deadline.

Measured in a real box (OrbStack, kernel protection and mount protection, Git 2.47, husky 9.1.7
from its npm tarball and a fixture that does the same steps): `npm install`, `git commit` (the
generated hook runs the tracked one), a commit after the box rewrote a generated hook (the box's
hook runs), `git checkout`, `merge` and `rebase` across a commit that changes the tracked hook,
a branch that removes `.husky`, `git stash -u`, `rm -rf node_modules`: all exit 0. The host's
folder has the same names, modes and bytes after, `.git/config` is unchanged, and a host commit
runs the host's hook only. What changed for the box:

| In the box | Result |
|---|---|
| `rm -rf .husky/_` | exit 1, `Device or resource busy`; the copy is emptied |
| `git clean -fdx` | exit 1, `failed to remove .husky/_/`; everything else and the copy's files are removed. The same already happens for a hidden ignored `.env`, which has a cover mount |
| `mv .husky x`, `git mv .husky x` | `Permission denied` under kernel protection (`Custody`); allowed under mounts |
| a write under `.HUSKY/_/` on OrbStack | lands in the copy: the mount answers for the other spelling too |

Not covered: mount protection (the box renames `.husky` and makes another; no rule holds the
folder above); a missing folder other than `.husky/_`; a branch fetched after launch that starts
tracking a copied folder; a link in the generated folder, whose target stays writable; what a generated hook runs
in turn; `core.hooksPath` set in an included file (`HooksFolder` reads no include); forks; a
box started before the host's first `npm install`. The Apple backend shares the code and was not
run.

Tests: hookfolder_test.go (`TestGeneratedHookFolders`,
`TestFilesystemSnapshotFreezesAGeneratedHooksFolder`, `TestCopyHookFolders`,
`TestFilteredLaunchAcceptsTheHooksFolderCopy`) and live
`TestFilesystemGeneratedHooksFolderRuntime` (testdata/filesystem_hook_folder.py; set
`COOP_FILESYSTEM_HUSKY_TARBALL` to run it with the real package).

## Claude host files are read-only in the box (2026-12-22)

Claude Code on the host runs the hooks a project's `.claude/settings.json` and
`.claude/settings.local.json` name as soon as a session opens in the checkout, and starts the
servers in `.mcp.json`. A box that wrote a hook there, or edited a script an existing hook calls,
ran code on the owner's Mac (confirmed live 2026-12-22). `claudeHostFiles` (hostfiles_policy.go)
adds to the snapshot, for a checkout that is not a fork (`forkspace.ResolveProjectBinding` has no
identity):

- the two settings files and the top folder's `.mcp.json`: `ReadOnly`, or reserved when absent.
  Nothing in co:op writes a project `.mcp.json` (`MCPInBox` is the box home's);
- `.claude/hooks`: `Frozen` with every descendant, or reserved when absent;
- `.claude/.coop-publish`, the publication's staging folder: `Frozen`, or reserved when absent;
- each path a settings command names (`hostsurface.FileCommandsIn`): `ReadOnly`, or reserved
  when absent. With an absent parent, the missing folders are reserved as `Folder` and the script
  below them as `ReadOnly`;
- `.claude` itself: `Custody` as an ancestor when it exists; when absent, a reserved `Folder`.

`.claude` is not frozen as a whole: `.claude/worktrees` holds full checkouts and `.claude/skills`
is a link to `.agent/skills` in this repository.

**Names and links** (`hostFileTree`). Each name is looked up through `fsfilter.NormalizeName`, so
`.Claude/Settings.json` on a Mac disk is the protected file. `resolve` follows a link one name at a
time, only to a place inside the project, at most `maxHostLinkHops` (8) links: each link passed is
`ReadOnly`, and the final target gets the rule the name would (a hooks folder target is `Frozen`
with its subtree; a link inside the hooks folder also protects its target). A link that leaves the
project, leads nowhere or loops protects the link alone. A `.claude` that is a link gets no
staging folder, so a proposal below it cannot be published (it is a conflict).

**The command parser** (hostsurface/claude.go) reads `command`, `apiKeyHelper`, `awsAuthRefresh`,
`awsCredentialExport` and `otelHeadersHelper`. `splitCommands` cuts a line at `&&`, `||`, `;`, `|`
and line breaks; each simple command drops `VAR=value` words and wrapper words (`.`, `source`,
`exec`, `command`, `time`, `nohup`, `env`), follows `cd <literal dir>`, and takes the first word,
the script after an interpreter and its value options, a module an option loads (`node -r`), the
script of a runner (`npx tsx x.ts`, `uv run x.py`) and the text of `sh -c '…'` up to three deep.
A command it cannot read to the end (`eval`, `xargs`, `find -exec`, `sudo`, a variable or `$(…)`
in a path, a here-document, an unclosed quote, over 4096 bytes, past 64 targets) keeps what was
read and goes to `Unread` (16 rows): the launch prints each as a note, and the review shows them
as `unread` on proposed settings. One level only: what a protected script runs is not read.

**`Folder` (64), `NOTDIR` (16) and `EMPTY` (32)**. Path rules are hashed by name from the root, so
a reserved `.claude/settings.json` holds under a `.claude` the box makes later. A reserved
`Folder` path can be made only by `mkdir`: `inode_create`, `inode_symlink` and `inode_mknod` pass
`NOTDIR`, and `restricted()` refuses `NOTDIR` and `MOVE` on a `Folder` leaf. `inode_rmdir` alone
passes `EMPTY`, which lifts both that rule and the folder's `Custody`: the kernel removes only an
empty folder, and the name is then absent as at the launch. `Compile` accepts a reserved entry
whose flags are exactly `Folder`; encoding does not pin a reserved ancestor and refuses a present
folder below a reserved one.

**Service digest** (`digest()`, `protectionDigestVersion` 2). Git metadata entries and these
entries count by path and flags in `Host`, not by file identity: a save of `.git/config` or
`settings.json` replaces the file and restarts nothing, and a name a kept service has no rule for
restarts it. Entries below a `Frozen` folder are left out, so a new hook file changes nothing.
Names under `.git/worktrees/` are left out too (see the Git metadata section for the cost). All of
it is in `revalidate`.

**The way to change them** (hostfiles.go). `prepareHostFiles` gives each box a folder under
`<state>/coop/host-files/<sha256 of the real project path>/`:

```
lock                    held for a review, an answer or a launch's sweep; never across a prompt
dismissed.json          keys of the changes a person declined or was shown and cannot apply (512)
boxes/<id>/files/       mounted writable at /coop/host-files, seeded with each protected file
boxes/<id>/manifest.json  host-only: project path and its inode, each base's sha256, mode, size, mtime
boxes/<id>/live         flock held while the box runs
kept/<id>-<time>/       an ended box's proposal after a no or a conflict; removed after 30 days
review-*/               candidate copies and each target's previous version during one publication
```

`live` is locked before anything is seeded, so a launch killed half-way leaves a folder with no
manifest and no holder, which the next launch's sweep removes. A manifest of a newer version is
skipped, never fatal. A `Secret`-flagged path is never seeded (`Hidden` in the manifest) and a
proposal for it is `Refused`. `validateAuthorityMounts` treats the whole `host-files` root as
private, and `protectRunPrivateState` allows this box's `files/` as one exact source.

`ReviewHostFiles` refreshes a copy from the host only if its contents and permissions
still match the recorded base. It checks the copy again after staging a replacement.
Publication records only the approved hash and permissions. An edit saved during
approval stays pending even if it has the same size and mtime. Only status may skip
reading a seeded copy whose inode, permissions, size, mtime and ctime still match.
Review and cleanup compare the files with the manifest. It reads at most 512 entries a folder; past that the folder is one `Refused` row and no
seeded file reads as deleted. A manifest whose project identity is not this checkout's is not
shown. Each change is judged alone:

- `Refused`: a link, a special file, over 1 MiB, not text, over 1000 lines a side, a changed line
  over 4096 bytes, a hidden path. `hostFileDiff` returns the whole change (three lines of
  context, `gap` rows between places) or a refusal; a change is never applied with part of it
  unseen.
- `Conflict`: the host file is neither the base nor the candidate, or another box proposes a
  different version of the path.

`key()` hashes one change (box, path, operation, both versions, modes, conflict); the refusal
reason is not in it, so the status scan, which builds no diff (`hostFilesNamed`), gets the same
keys as the review (`hostFilesShown`). `Digest()` covers
the keys of the applicable changes and the local programs their commands name. The host
binds each program's name, link chain, target, absence or content hash and permissions.
`orderHostHelpers` propagates holds in both directions before ordering publication. A
helper must reach its reviewed version before settings that invoke it. A held group stays
pending when unrelated changes land. A conflict or an unreadable program stops further
hashing for those settings. Continue resolving all their target paths for grouping.
A personal review can still proceed.

`registerWriter` records a Docker admission under the same project lock before reading
the settings. `filesystemWriters` reads captured policies including retained services.
Mount workers hold a shared lock. Box manifests cover registered proposal writers.
The reservation check uses the admitted filesystem profile and frozen ancestors.
An unknown writer policy cannot authorize activation. New settings wait until every
known writer protects the program. A stale launch retries with a fresh inventory.

A positive review binds the project root and the existing folders leading to each
destination, helper, link and staging area by device and inode. Only directories
created by this publication can fill missing components. File identity can change
on an editor save when the reviewed bytes and mode still match. Publication checks
the open destination against the current path before and after replacement. If a
folder moves, rollback keeps the backup instead of writing into the new folder.
Install into an empty slot with exclusive rename or a link from the regular
staged file. This includes restoration after a failed write. Never replace an
editor's intervening creation. Check the open file's contents and permissions
before removing a failed write. A project skill that cannot be restored keeps
its previous text under the host files state directory and reports the path.
Exchange an occupied entry with the approved file and verify the displaced
bytes and permissions in the pinned staging directory. Move deletions there
exclusively before validation. Restore only to an empty name. A second save
can leave the first in staging. Report its path and never clear a prior
publication's slots on retry. Without exchange support use two exclusive
moves. A box copy refresh uses a host-only refresh directory with the box
ID and original path recorded before mutation. These checks cannot lock a writer that still
holds an open descriptor after validation.

`Dismiss` and `Publish` run under `lock`, re-read, and
require the same digest. `Publish` copies each candidate to `review-*` and hashes the copy,
re-checks each host file, then `replaceFileAt` writes a temporary file in `.claude/.coop-publish`
(no box can write there), requires one name before the rename, renames it into place, and requires
one name and the target's dev/ino to be the descriptor's after; else the
publication fails (`errHostFileAliased`). Before its first write the host saves the previous
bytes in `review-*/previous-<i>` and the reviewed copies in `review-*/<i>`. The private
`manifest.json` maps both to their paths, modes, hashes, helpers, checkout, review and staging prefix.
The record grants no authority. A process exit can leave part of the group in place.
A fresh approval rechecks live inputs and skips writes that already match. A completed
retry leaves prior recovery copies intact. Before recording success the host rechecks the
whole group, including already applied paths, helper targets, Git uses and checkout.
On a failed write or final check it tries to put back
every file already written through the same staged rename (a file that did not exist is removed),
records no manifest, and returns `Restored`, `Unchanged` and `NotRestored` (with the saved file's
path). Rollback preserves later saves and removals. A missing replacement may be restored
only when the publisher unlinked its own file. A failed rollback keeps `review-*`. When
`.claude` is a link on the host, every create or modify is a `Conflict` that says so, because the
staging folder cannot be made below a link. The staging folder is removed after. Changes that cannot
be applied are dismissed with the publication. `keepEndedHostFiles` moves an ended box's folder
with nothing left to ask into `kept/`.

`coop approve --json` carries them as the optional object `host_files` (`digest`, `changes`),
outside `pending`, `needs_terminal` and the main digest; `--host-files-digest <d> --yes|--no`
answers it. The terminal asks its own question, and the desktop app draws the section "Files that
run on this computer" in its approval panel with its own two buttons (`gui/src/approve.rs`
`answer_host_files`, `gui/src/views/network.rs` `host_files_section`); Needs you gets a row from
`host_files` in `coop status --json`. `coop status --json` lists the paths through
`PendingHostFilePaths`, which stats and skips untouched copies and builds no diff. With nothing
proposed the document and digest are byte for byte what they were
(`TestApproveReviewWithoutHostFilesIsUnchanged`).

Traps:

- `os.link(src, existing)` returns `EEXIST` before the LSM hook, so it proves nothing about the rule.
- In the box, `git checkout` across a commit that changes a protected tracked file prints
  `unable to unlink old`, exits 0, moves HEAD and leaves the file; `git checkout -f` back exits 1
  with the same line and leaves a clean tree.
- A path rule's ancestor has `Custody` as well as its own flags: a reserved `Folder` that holds
  reserved paths is refused `rmdir` by `Custody` unless `EMPTY` lifts it.
- A descriptor's `Name()` after `openat` is not a path; the publish test seam passes the open folder.
- When a write fails in the middle of a publication, the files already written stay written and
  recorded; the review then shows the rest.
- Not covered: forks, mount protection, nested `.claude` folders, files a protected script runs in
  turn, and retained services outside the Docker admission records. The Apple backend shares
  the proposal code and has no live test.

Proof: `TestFilesystemClaudeHostFilesRuntime` (live, both a present and an absent `.claude`),
`TestFilesystemSnapshot*Claude*` and `TestClaudeHostFilesCountInTheServiceDigestByName`,
`TestReadClaudeCommands`, `TestHostFiles*` in box, `TestApprove*HostFiles*` in cli,
`TestReservedFolderIsMadeOnlyByMkdir`.

## Codex host files are read-only in the box (2026-12-23)

Codex on the host loads a project's `.codex` folder as a settings layer once the person trusted
the project (one prompt, stored in `~/.codex/config.toml` as `trust_level = "trusted"`). Names
confirmed in the openai/codex source on 2026-12-23 and in the strings of codex-cli 0.177.3:
`config.toml` (`[hooks]`, `[mcp_servers]`, `notify`), `hooks.json` beside it
(`hooks/src/engine/discovery.rs`: `config_folder.join("hooks.json")`), and `rules/*.rules`
(`core/src/exec_policy.rs`: `RULES_DIR_NAME`, `RULE_EXTENSION`). `.codex/hooks` is only where
projects keep hook scripts; Codex names it in its migration of other agents' settings and runs
nothing from it by itself.

`readHostFileRules` adds, through the same closures as the Claude rules (`settingsFolder` is the
shared part for `.claude` and `.codex`):

- `.codex/config.toml` and `.codex/hooks.json`: `ReadOnly`, or reserved when absent;
- `.codex/hooks` and `.codex/rules`: `Frozen` with every descendant, or reserved when absent;
- each path a command names: `ReadOnly` or reserved. `hostsurface.FileCommandsIn` parses the
  TOML (go-toml, already a dependency) and reads hook commands, `mcp_servers.*.command` + `args`
  in the server's `cwd`, and `notify`; `hooks.json` goes through `readClaudeCommands`;
- `.codex` itself: `Custody` as an ancestor, or a reserved `Folder` when absent, so the box can
  still make `.codex/skills` and `.codex/agents`.

Proposals, review and publication are the Claude ones: `hostsurface.HostFile` and `FileCommands`
join the two static classifiers, and the staging folder stays `.claude/.coop-publish`. Unread
commands have their own list (`codexUnread`) and launch note. co:op's own Codex setup in a box
writes the box home's `~/.codex/config.toml` (`internal/agent/codex.go`), never the project's.

Traps:

- The census (`filesystemInventory.paths`) is in walk order, not text order: a folder's files
  come before a sibling such as `hooks.json` or `hooks-old`. `hostFileTree.child` and `subtree`
  searched it as sorted text, so such a sibling (`.claude-old` beside `.claude` is enough) made
  the protected files read as absent and left them unflagged. They now search a sorted copy
  (`hostFileTree.paths`) shared with the source rules for that inventory alone.
  `TestFilesystemSnapshotFindsProtectedFilesBesideSimilarNames` pins it.
- Codex keeps a trust hash per hook (`hook_hash` over the event, matcher and command), so a
  changed hook command reads as untrusted to a Codex that does not bypass hook trust. The script
  a trusted command names, an MCP server's command and the rules have no such check.
- Shared mounts cover root settings. Private sessions check settings at every depth.
  See the next section for the limits on tracing a server's environment.
- The new reserved names change every project's service digest once.

Live: `TestFilesystemCodexHostFilesRuntime` (testdata/filesystem_codex_host_files.py), with the
folder present and absent. No Codex runs in it.

## Codex program keys, launch notes, and what was verified about subfolders (2026-12-23)

Verified in the openai/codex source at tag `rust-v0.177.3` (the installed codex-cli) and the
Claude Code docs. The first two determine which folders need review. The rest decide what
`readCodexCommands` reads.

- Codex loads `.codex/config.toml`, `hooks.json` and `rules/` from every folder between the
  project root and its working folder (`codex-rs/config/src/loader/mod.rs`
  `discover_project_layers` walks `cwd.ancestors()` up to `project_root`; trust is
  `decision_for_dir`, which falls back to the root's saved decision; `hooks/src/engine/discovery.rs`
  and `core/src/exec_policy.rs` read each layer's folder).
- Claude Code reads `.claude/settings.json` from the folder a session starts in or moves to with
  `/cd` (code.claude.com/docs/en/settings). `settings.local.json` is kept at the repository root
  since v2.1.211, and one an earlier version left in the starting folder is still read.
- `.codex/agents/**/*.toml` and `agents.<role>.config_file` parse as a whole `ConfigToml`
  (`agent-roles/src/agent_role_config.rs`), but `apply_role_to_config_inner`
  (`core/src/agent/role.rs`) applies only instructions, model, reasoning, verbosity, personality,
  service tier, and the features and skills it turns off. A role file runs nothing.
- A project's `config.toml` loses `model_provider(s)`, `profile(s)`, `notify`, `otel` and the base
  URL keys before it is merged (`PROJECT_LOCAL_CONFIG_DENYLIST`), so
  `model_providers.<id>.auth.command` and `profiles.<name>.*` run nothing from a project. `notify`
  is still read here, for an older Codex. `zsh_path` is not in the 0.177.3 schema or binary.
- Read since this date: `mcp_servers.<name>.http_headers_helper` (a shell command, also on a
  server reached by URL, `config/src/mcp_types.rs`) and `js_repl_node_path` (relative to the
  `.codex` folder: `resolve_relative_paths_in_config_toml`).

Private sessions protect the host copy through `sourceRules` and `activationRules`.
Keep settings changes in the private tree until `sessionPreview` and `coop approve`.
Check each suffix of a new path, even inside skills. A new role or skill can
introduce an empty settings scope. Its absent defaults do not change permission
to resume. Existing named helpers remain subject to review, including a helper
under an otherwise writable skills folder. See `TestSessionNested` and
`TestFilesystemSessionNestedRuntime`.

Two rejected approaches explain these boundaries.

- Freezing every existing `.claude` or `.codex` on a shared mount. A path rule gives every folder
  above it `Custody`, so in a box `git mv`, `rm -rf dist`, `cargo clean` and a checkout across a
  commit that deletes the folder fail for any tree that holds one, while a settings folder the
  box makes after the launch stays writable anyway. Closing that needs a rule by name in
  filter.c: the kernel side has whole-path hashes (`paths`) and the secret names of `name_key`
  only, and `.git` has no rule at any depth either (`gitMetadata` leaves a nested repository
  alone). A name rule would in turn refuse `git worktree add` in a project that tracks
  `.claude/settings.json`. Reserving the names per folder exceeds `MaxPaths`: the main checkout had
  20,452 folders. The scan itself is cheap: 7 to 12 ms over 126,874 census paths.
- Reading a server's `env`. `PATH = "node_modules/.bin"` with a bare command would make that
  tool's file read-only and break `npm ci` in a box.

Launch notes. A `config.toml` go-toml cannot parse sets `ClaudeCommands.Unparsed`, and
`readHostFileRules` adds one unread row for it. A command that is unread only because a package
runner runs a tool or package script by name is also listed in `ClaudeCommands.Runners` with the
words that may be files; `Notes(exists)` drops it unless one is a file of the project, also with
a script suffix (`bun run index` runs `index.ts`). `commandReader.tool` refuses the quiet path
for a word spelled like a file, an absolute path, a variable, `-m`, or an unknown folder, so those
commands are unread exactly as before. `Unread` itself is unchanged; the launch and the review use
`Notes`.

Proof: `TestReadClaudeCommands` (the Runners table), `TestReadCodexCommands`,
`TestFilesystemSnapshotIsQuietAboutPackageRunners`,
`TestFilesystemSnapshotCodexSettingsThatCannotBeRead`, `TestHostFilesProposedMCPListNamesWhatItRuns`.

## Ignored hidden paths

`ignoredHidden` snapshots the inert index and ignore rules at admission. Match the bytes
of the normalized name. An excluded ordinary build tree such as `node_modules` stays
usable. The task queue and runtime inputs keep their own policy. A person's exact host
exceptions are stored under the service identity and copied only when creating a fork.
An exception only removes this layer. Keep other restrictions and identity checks.

Unanchored patterns restart on each slash. A subtree exception with an unconditional
loop covers every continuation. A final component star can supersede earlier matches
only until the next slash. Keep exceptions, later overrides and slash-capable positions.
The compiler charges the match before trimming positions. A long fixed-width wildcard
between literals in a component like Phoenix’s digested filenames uses a byte distance
on the closing literal. Both evaluators look back in the same normalized component.
Older loaders reject this encoding. Budget errors name the input line or an active
contributor when several patterns together exhaust the limit. The table is part of
session identity. When a single table exceeds the budget, one retry uses
consecutive groups of up to 12 rules from the same file. All groups share one
20-million-operation and 200,000-instruction allowance for that retry. The
combined map still holds at most 100,000 entries. State 1's default with bit 23
set declares the group count. In each byte step the last matching line wins
separately for files and directories, including explicit negations. The kernel
uses the normalization scratch array after normalization has finished.
Drafts from earlier development builds can require the original build to finish.

On the host a private copy checks every inventory entry with `ValidateSource`.
The source inventory has its own bound of one million objects. All hidden names
and hard links keep their identity. The projected checkout must pass `Compile`
with the combined path and ignore limit before mounting. Applying that limit
to the original inventory rejected omitted build trees with over 100,000 files.

For a Git-only hidden link the private source walker can omit a directory link,
a chain to an already hidden file, or a missing tool. Reserve resolved directory
and missing names against file synchronization and review. Bind these names to the
draft digest and recapture the policy before copying changes. A readable file,
a moved hidden identity, a built-in secret or a `.coopignore` match still goes
through the strict link check. Mounted roots use that check directly. A Docker service with no project binds,
private view or grants uses an empty guard root under its admission directory.
Check the original and resolved declarations, then verify the actual workload
mounts before start and reuse. Outside the guard control path only tmpfs and
inspected plain local volumes qualify. The record still names the project.

An active
build can replace protected objects between the initial walk and final comparison.
A fresh editor can retry that comparison failure once, starting the copy from
scratch. Saved drafts, failed cleanup and refused links never qualify.

`Policy.Ignored` carries the transitions in a separate key space of the frozen path map.
Both host checks and the kernel evaluate the same table. Check it again before launch and
include it in service reuse decisions even if no path matches yet. Controller receipts from version 2
include the spelling map. Keep both per-task allocations below 8 KiB. A 39 KiB
single allocation loaded on OrbStack but failed at the first protected stat. Read versions 1 and 2
for cleanup with the original image. A launch or service reuse needs version 3.

## Trusted-host snapshot contract

The host and external editor are trusted. Public edits/hardlinks/moves work normally. Existing
protected destinations remain hidden across in-place writes, atomic replacement and replaced
ancestors. Restart/re-admit after changing policy, classifying an already-public object as secret,
or adding an unprotected host alias to secret bytes. Existing readable mappings are not revoked.
Prepare secret atomic-save temporary files outside the share or inside a hidden directory.
Service read grants admit the object, not frozen bytes: in-place edits remain readable; replacement
requires new admission. See docs/box.md for the user contract.

## Enforcement and lifecycle

The loader validates every LSM hook signature before loading. For a Unix socket, the
`unix_stream_connect` and `unix_may_send` hooks check the peer's bound path using
`bpf_skc_to_unix_sock`. An abstract or unbound peer has no path. Docker Desktop can
give the server a different path. Version 3 also checks the socket inode resolved on
the client share at `inode_permission` for writes. Other permission calls skip the
policy lookup. Keep the loader's final two file attribute hooks together and last.
Linux 6.12 substitutes its two ioctl hooks there. Add new hooks to `hookNames` and
the BLIND tests, then version the controller receipt so earlier controllers can be
identified and retired with their original program and link sets.

Docker Desktop reports Mac bind sources with the VM prefix `/host_mnt/`. Use
`DockerHostPath` before comparing host paths or grouping stopped and live holders.
The container API can also mix both spellings in a single response, including
the known-hosts bind. Only a bound Docker Desktop daemon on a Mac gets that
translation at inspection. The planned source still has to match exactly.
Cleanup counts both spellings as occupied. After services stop, Docker Desktop can
still deny deletion of a mounted directory such as `.agent/tasks` inside a private
rebase checkout. Retry only removal. Recheck the pinned checkout directory every
time, since the first partial deletion can already have removed `.git`. Global attachments apply
only to the frozen cgroup parent and its descendants. Every deny is EACCES (`DENIED` in filter.c), not
EPERM: a PATH search (glibc/musl execvp, libuv's spawn in Node) moves past a folder that answers
EACCES or a "not found" error but stops at EPERM, which ended `pnpm exec` and `env tool`. A
"not found" answer was rejected: stat and readdir still show hidden names, and Git would read a
tracked file under a hidden folder as deleted. Secret reads, xattr/ACL/`fileattr` metadata
and endpoint mutations are denied; .coopignore is readable but cannot be changed, including through
aliases. A file the launch did not capture but whose name is on the built-in list (reason 6) can be
created, written, truncated, removed or narrowed (BLIND), never read, linked or renamed to: `inode_rename`
passes no BLIND, since a box could map a file, rename it onto `.env` and read the host's later
in-place writes through the mapping (no hook runs on a page fault; owner decision, audit FT-1).
`inode_setattr` passes BLIND only when `grants_nothing` finds the change adds no permission bit
(`ia_mode & ~i_mode & 07777`, from the `struct iattr` in ctx[2]) and keeps the inode's uid and gid
(owner decision 2026-12-11): a box `chmod 644` turned a late 0600 host key 0644 on the Mac host
(reproduced live). Sizes, times and the suid clearing on write (notify_change turns ATTR_KILL_SUID
into a narrower ATTR_MODE before the hook; a guard that refused every ATTR_MODE failed that write
live) still pass. The comparison assumes no idmapped mount; co:op refuses userns daemons and Docker
binds are not idmapped. The loader refuses a kernel whose third `inode_setattr` argument is not a
`struct iattr`. Measured (`TestFilesystemLateSecretModesRuntime`, rsync in a test image that adds it
to coop-box): `install -m 644`, `cp -p` and `rsync --inplace` create 0600, then widen with chmod,
and now fail; `tar -xp` clears its umask and creates the archived mode at once; npm extracts with
`noChmod`; `unzip` already failed (its only fopen mode is "w+b", O_RDWR) and plain `rsync` already
failed at its rename. Docker on a Mac shows every shared file as owned by the caller while the inode
keeps another uid, so there even a no-op `chown` is refused; the Mac never applies an owner change
anyway. Docker Desktop writes virtual ids to `com.docker.grpcfuse.ownership`.
For late secret names only, the filter permits its mode-only record with both ids
unset. It requires full write access for explicit ids or an unknown encoding.
The separate `inode_setattr` check still refuses permission increases. Recheck
normal chmod, npm, pip and key generation when the share format changes.
`inode_set_acl` stays BLIND, an accepted gap: on ext4/xfs a minimal access ACL rewrites
`i_mode` without notify_change, so `setfacl` and coreutils `cp -p` (which sets the ACL before any
chmod, measured by the earlier ptrace trace) can still widen a late secret there. The box can also
remove a late key and create the name again at 0644, or create it before the host does; a host
write in place then keeps that mode, `ssh-keygen` overwriting included (measured). Accepted by the
owner on 2026-12-11 (task 2026-12-11-decide-whether-a-box-may-make-a-secret-named-fil): no filter
change; docs/secrets.md tells the person to `chmod 600` after saving into such a file.
`inode_symlink` passes BLIND only when `secret_target` finds the link's target is `.`/`..` folders
and then an ASCII name on the list (`.env.production`, `../../.env`): the host follows a box-made
link when it writes a late secret by name, so `ln -s notes.txt .env` before the host wrote `.env`
put the secret in a readable notes.txt (reproduced live). Any other folder in the target is refused
because the box can swap a folder for a link (rename it, then `ln -s`) to a host path it reads that
is no root: every `Kind: Bind` mount is a root, but the agent's native home, MCP, skill and Git
config mounts are passed as plain `-v`/`--mount` and the name check never runs there (`walk_step`
reaches the top with no ROOT label and allows). An absolute target is refused for the same reason.
`..` stays inside the project or reaches its ancestors, which no mount covers; a file co:op or the
user mounts from an ancestor folder under a secret name is one gap, the open gaps below are the
others. `secret_target` reads ctx[2]
(a kernel string; `pointer_to` in loader.c accepts the `char` base type) into `s->name`, moves the
last name to the front and calls `name_key` with no normalizing or folding, so a non-ASCII target
never counts: the table reads U+0130 as i, but APFS folds it to i plus U+0307, and a mutation that
trusted it let the box read the host's write (live). Targets of 255 bytes or more never count.
Clang merges two `< 256` index checks into one `(a|b) > 0xff` that the verifier cannot use; bound
each index with `& 255`. A Git checkout of a tracked `.env -> notes.txt` link fails (`git clone`
exits 128) and still makes the other links. Every hidden symlink that exists at launch (a list
name, a `.coopignore` match, or anything in a hidden folder) is judged at capture
(`hiddenLinksStayHidden` in filesystem_snapshot.go): it passes when `secretLinkTarget`, the Go
copy of `secret_target`, holds, or when its relative target walks real folders of the snapshot to
a hidden object or to a missing name in a hidden folder (`hiddenLinkTarget`, so
`secrets/alias -> ../.ssh/id_rsa` passes). Otherwise the launch fails with a `ui.CommandFailed`
naming up to 20 links (`refuseExposedLinks`, shared with mount protection: `walkMounts` with
`remember` set, that is a launch, judges the hidden links and the links inside pruned hidden folders
(`linksInside`) on the disk through `mountedLinkObject`, where a path is hidden when the decider or a
remembered alias hides it or a folder above it; mount launches cannot reuse `filesystemObjects`,
which refuses crossing a mount and has an object bound; services under mounts are not checked, and
what a Decoy cover over a symlink does in Docker was not measured), which `launchSections.failed` leaves to the CLI to draw once when it is the
whole error (`onlyUsage`); joined with a cleanup failure, the section prints both, since the CLI's
block (`asUsage`) would drop the other cause. An absolute
target, even one inside the project, and a worktree's `.env -> ../main/.env` are refused: the
check cannot tell a folder the box reads from one it doesn't. Links under `.git` carry no hidden
flag and are not checked; no host save goes there. The decider lowercases, but APFS also folds
`ſ` to `s`, `ß` to `ss` and ligatures, so the host's save of `x.tfvars` follows an existing
`x.tfvarſ` link (a second review reproduced it on the owner's Mac). `filesystemNamedFlags` now also
flags a non-ASCII name that `secretname.Hidden(fsfilter.NormalizeName(name, profile))` matches
(`foldedSecretName`), as `name_key` does in the kernel; that hides such files and folders from the
start, has links under them judged, and lets the APFS fast `revalidate` refuse one made in the
window before the workload starts. Before 2026-12-11 such a link (made by an
earlier box under mount-only protection, or by an older co:op) was never checked, and
`.env -> notes.txt` sent the host's later `.env` into a readable notes.txt (reproduced live).

Open gaps (task 2026-12-11-stop-a-box-from-swapping-a-project-folder-for-a). The owner accepted
the folder swap on 2026-12-12 as a documented gap: no filter change and no partial fix, since only
a deliberate attacker uses it, a partial rule leaves the two-step form open, and a hostile box can
already change code that runs outside the box. docs/secrets.md says where to save a new secret.
(1) Folder swap: CUSTODY marks only ancestors of protected entries, so the box can
rename any other folder and put a symlink at its name that leads outside the roots. The box learns
host paths from `/proc/self/mountinfo` (every bind, the admission's control folder included), and
on OrbStack `~/OrbStack/docker/volumes/<name>/` is a writable Mac view of a volume the box mounts
(a 0644 host write there is readable in the box; the `-agent` container's view under
`~/OrbStack/docker/containers/` gave ENOENT). A later host write to `config/master.key` lands there.
Reproduced live at 67110114 for an absolute link to an extra bind, `keys -> ../002`, a named
volume, and a relative link re-aimed by a folder move: `x/settings/release -> ../../002/release`
pointed inside the project when made, and `mv x/settings settings` sent it to the sibling folder.
Making every bind a root does not close it (volumes are no binds; Codex `auth.json` and other
agent credentials are on the list and would be hidden from the agent). Rules that judge a link only
when it is made do not close it either, since a later upward move re-aims a relative link. (2)
`..` above the root: in `~/app`, `.env -> ../.netrc` makes a host save of `.env` replace
`~/.netrc`, and `.ssh -> ../.ssh` sends a host tool's write of `.ssh/authorized_keys` to
`~/.ssh/authorized_keys`; the box still can't read either. (3) Service grants: the box can point
`.env.production -> .env.development` while a Compose service holds an identity-only read grant
for `.env.development`; a host save that follows the link writes the production values into the
file that service reads, and the service can expose them to the box over the network.

`inode_getattr` alone lets a hidden non-directory leaf through (operation `STAT`), because
tools stat every listed name and Terraform refuses a module folder otherwise. An LSM hook can only
allow or deny, so it cannot report the mount backend's empty-file size: stat shows the real size,
times, mode, owner and link count. Hidden ancestors, hidden directories, a dead owner and a missing
normalizer still deny stat. `inode_file_getattr` (lsattr) keeps the read rule; stat never calls it.
Terraform v1.17 stats `terraform.tfvars` and then opens it, and LSM can only allow or deny. Since
2026-11-04 (owner decision) an eBPF launch also binds an empty read-only file over each hidden regular
file from its snapshot, one mount per real name, capped at 1,000 and at `maxCoverBytes`
(`withHiddenFileCovers`). The cover is a separate object, on a source the policy does not guard, so it
opens as empty. In a repository only Git-ignored files get one, because `git add -A` would commit a
tracked or new file as empty (seen for real). eBPF stays the boundary: other spellings, aliases, later files and anything past the cap
are denied. A hidden directory beside the `.tf` still fails. Measured: 1,000 covers add about 0.2 s.
GNU `ls -l` also asks for xattrs/ACLs of each name, so on a hidden non-directory `inode_getxattr` and
`inode_get_acl` answer ENODATA and `inode_listxattr` answers EOPNOTSUPP (a list call has no "no such
attribute"; gnulib treats ENODATA there as a real error) via `xattr_read` and the QUIET_* verdicts. Hidden
directories, anything below them and a dead owner stay denied, and set/remove stay denied. `inode_readlink`
keeps the read rule, so a hidden symlink shows no target (`ls -l` on one still errors). `find` stays clean.
Private writable mappings of read-only policy are allowed because they cannot change host bytes.

Each path guard includes the filename normalizer. The socket permission guard
receives only an inode and a mask. The loader verifies the whole program before
attaching any hook. Linux 7.3.8 rejected a separate replacement on an LSM program, so both
Docker and Apple use the same linked code. Only Apple builds the single-use VM owner command.
Keep the normalization loop setup inline and reuse the first walk frame after saving root and
depth. Separate frames exceeded the kernel stack limit. Both observations still have to agree.
The read-only name table lives as long as the programs using it. The controller inventories
and pins its named maps separately, so recovery never needs to reopen compiler-generated data.
The final depth bound stays adjacent to the indexed store after `bpf_loop`.

The Unicode table builder verifies that decomposition is complete and that each
changed scalar after decomposition folds to decomposed starters. Folding can
split a run of combining marks without reordering its members. A table that
breaks this invariant fails generation. This lets every path guard omit a
second decomposition. Keep device selection separate from both path walks so
the verifier can merge the inode and parent cases first.

Apple VMs and Docker on Linux 7.2 or later load the shared maps and control
programs once. Up to four workers load disjoint sets of hooks using the same
map descriptors. All workers must succeed before serial attachment. Single-CPU
guests and Docker on older or unidentified kernels load one object serially.
Both paths require the complete hook inventory.

Check the controller cgroup's memory.peak during a cold start. The steady-state
footprint misses verifier allocations. On Ubuntu 7.0 concurrent verification
hit Docker's 512 MiB limit. Testing the file type after the ignore loop let
the verifier share that work and cut the serial peak from 486 to 282 MiB.

An exact task reference to each inode owner and the controller detects their deaths. Pinned links survive it and deny
all access on admitted share devices until retirement. The unprivileged workload gets no BPF
capability or cgroup control. Its fixed read-only guard checks the VM boot identity before
executing the image entrypoint/command; service healthchecks use the same guard. An agent box whose
image defines a healthcheck starts with `--no-healthcheck` and keeps kernel protection: Docker's
health command would invoke an image-owned shell outside the guard, nothing reads a box's health,
and the box can write the Dockerfile that adds one (it used to select the fallback backend). An
image volume over the control path refuses the agent launch. Compose command/healthcheck extraction undoes `$$` once;
image defaults remain literal.

One release-owned controller stays warm per immutable helper image and Docker daemon. Its frozen
scope map names the exact root; a separately frozen depth comes from the real cgroup-mount ancestry
(the VM mount need not be the global hierarchy root). Four outer maps select fresh frozen inner
maps by admission cgroup ID, including deeper descendants. Missing or partial policy denies.
No workload receives controller state or BPF descriptors.

The owner HASH has an ordinary publication state and a fresh token beside its task kptr. Recycled
kernel hash slots may retain kptr fields even after deletion; userspace map updates skip those
fields. A non-null kptr is therefore not readiness. Enrollment atomically claims unpublished
state, exchanges/releases the recycled reference, then publishes ready. Readers acquire that
state before task liveness checks. Retirement explicitly clears publication and releases the kptr
before deleting the entry; it never relies on deferred allocator destruction. Duplicate or
wrong-token publication and live-owner revocation are refused.

Registry then generation is the only controller lock order. Enrollment holds a shared generation
lease; retirement needs its exclusive lease plus no durable admission references and no stopped
or running descendant containers. A dead controller is never restarted: fresh launches and
retained-service replacements use a new root, while old admissions stay denied. Only unused dead
or obsolete generations retire; the current live generation stays warm. Controller birth precedes
pins; run birth precedes shared-table insertion. Recovery checks exact object kinds, IDs, schemas
and known pin names before mutation. Missing birth after READY retains custody.

A controller whose state folder is gone has no record, so recovery never sees it, and its pinned
links keep the guard programs attached after its container goes (38 programs fit on one LSM hook).
The daily pass retires it (`sweepOrphanControllers`, `retireOrphanController`). The container is the
only proof of whose the pins are, so it stays until they are gone. Every judgement reads the state
root the container binds, never the one the process runs under, so a pass under a test root cannot
pick a controller whose folder exists. One is retired only when all of these hold: its container
binds a `filesystem-controllers/coop-fs-controller-<id>-…` folder that no longer exists and nothing
else binds under that state root (`orphanControllers`); the folder is still gone under the registry
lock beside it (taken when its parent exists; the generation lease went with the folder); no
admission record under that root names the controller; Docker's `<id>-controller` name is that same
container; it started more than `unfinishedCreateSettle` ago; `CgroupParentUnused` passes for both
spellings of its cgroup (plain and slice, because the record that named the driver is gone). Then
the current helper image runs `abandon-pins <controller>` with no state mount, and the container is
removed after it: the container runs until the helper finished, so a refusal changes nothing, and
its process holds the links open, so the guards detach when it goes.

`abandon_pins` (shared.h) works in this order. It first checks that every pin has a name and object
kind this release pins; a pin of an older release with another name keeps them all (ESTALE), so
such an orphan waits for a restart. It then removes the admission cgroups a killed box left under
the controller's cgroup, one level, each by `rmdir`, which refuses one with a task or a child. One
made in the last ten minutes (by the VM's clock) keeps everything: a launch releases the registry
lock before it writes its admission record, so its `admit` helper may hold a cgroup that no record
names yet, and Docker would make a removed one again by name for the box. It then removes the
controller's cgroup, and only after that `rmdir` succeeded does it unpin, links first. The `rmdir`
is the kernel's proof that the cgroup has no task and no child, and an admission that raced cannot
make its cgroup afterwards: `own_admission` opens the parent by its recorded inode and uses
`mkdirat` on that descriptor, never a path that would be made again, so that launch fails. Under
systemd slices the helper does the same on the slice cgroups and stops the controller's slice
afterwards; a slice systemd made again has another inode and `own_admission` refuses it (reasoned,
not run on a systemd host). Any failure keeps the container and the pins for the next pass; the
helper image is never built by the pass. Not covered: a pin folder whose container is already gone
(removed by hand or by a pass of an earlier release). Nothing says which state root made it, so it
stays until the Docker VM or the host restarts.

The private record stores frozen endpoint/daemon identity, immutable images and consumers,
creation intent, supervisor identity, READY/birth receipts, probe custody and a held lease.
Birth is synced before the first LSM attachment. Recovery accepts only the recorded pin directory,
program IDs and link types; unexpected pins retain custody. Removal order is consumers, proof
that the parent has no remaining Docker references (stopped containers count), owner, kernel
release, exact inert probes and finally private state. Unknown outcomes retain records.
Consumer inspection uses bounded batches. If a batch fails and a fresh same-daemon inventory
proves one of its IDs disappeared, retirement restarts the entire inventory under one deadline.
Stable failures, malformed observations and newly discovered stopped consumers retain custody.
An inventory that meets that deadline is `runtime.ErrConsumerInventoryUnfinished`, reported once.
At the end of a run (`keptFileProtection`, in the filtered cleanup and the unfiltered finish) it
keeps custody like any failure, prints one warning line and leaves the run's status to its command:
the next run's `RecoverFilesystemAdmissions` in that workspace retires the record.

Filtered launches prepare the trusted filesystem owner and network helpers concurrently. Both
branches finish before cleanup or workload creation; errors never abandon an in-flight branch.
After creating the stopped workload, final filesystem validation overlaps final network checks.
Both must pass before authorization and attach. Native credentials are revoked before filesystem
retirement. Filtered cleanup confirms the shared agent is gone, then overlaps filesystem
retirement with the remaining network cleanup. Both branches settle before the network receipt
is sealed or the run returns; composition artifacts survive the join. Early preparation failures
and panics retain the same local-admission cleanup fallback. Container inspection uses the frozen Docker socket with daemon checks on both sides;
an HTTP failure or malformed response is unknown, never absence. Exact noninteractive container starts and force removal also use this bound socket, preserving
never-started checks and fresh postconditions; ambiguous removal succeeds only after proven absence.
Image identity, layer chains
and execution defaults also use fresh bounded socket observations, with no mutable-tag cache.
Full image metadata has a separate wire bound; each selected projection retains its 64KiB bound.

Service admissions outlive the starting process. Unchanged readonly/no-repo-bind services reuse
the same helper/consumer; changed service config or protected identities obtain a new admission.
The existing writable-service launch barrier is preserved. A failed start must not stop a reused
sibling. Resolve private state-root aliases before comparing control mounts (`/var` versus
`/private/var` on macOS). Recovery racing reuse can legitimately remove a candidate between the
scan and lease acquisition; absence means continue, other errors remain errors.

Recovery is per workspace (`RecoverFilesystemAdmissions`, from a service start or stop), so custody
of a workspace nobody launches in again was out of reach: a host setup check's scratch folder, a
deleted worktree, a project last used before a Docker restart (26 stopped helpers, service and
controller containers of three workspaces on 2026-12-14). The daily sweep (`cli.reapTemp`) asks
with no workspace, which selects every record and judges each by its own proof: this host's
supervisor and a free lease always; a run's supervisor provably gone (`supervisorProvablyDead`),
whether its workspace exists or not. A service record's supervisor is the `coop up` that returned,
so it proves nothing alone (`serviceCustodyUnused`): the record retires when every consumer is
absent, or when every consumer left is stopped (created, exited, dead), its helper is absent or
stopped, and its supervisor is provably gone or its `Workspace` reports "no such file"
(`filesystemWorkspaceGone`; a path it cannot check counts as there). Closing then removes those
stopped consumers, then the helper, then the record, and the controllers follow. A stopped
service whose helper still runs stays: `coop up` reuses it (`reuseLockedServiceFilesystem` needs
the same running helper). A running consumer keeps everything, and so does a live supervisor of a
workspace that exists. A `Pending` create proves nothing while Docker may still finish it, so
removal keeps reporting it, with the time it settles, until `unfinishedCreateSettle` after
`PendingSince` (`pendingCreateSettled`), then treats the absence as a create that never landed.
`PendingSince` is written with `Pending` and omitted once it clears, so older builds still read a
record without a pending create. A record from before it is dated by its last write, which every
retried cleanup moved: that kept `coop down` refusing for as long as someone retried it. A create Docker
refused (`runtime.DockerCreateLeftNothing`) clears `Pending` at once, so the failed launch removes
its helper and state folder itself. A release in `coop down` (`DownServicesFile`) runs on its own
`filesystemCloseTimeout`, the budget `close` has, not on what network and volume removal left of
`serviceTeardownTimeout`: about a dozen slow Docker calls on a loaded host outlasted that remainder,
and the custody stayed with "context deadline exceeded". A record's scope
check allows a gone workspace, since a path spelled through a link no longer resolves to its scope;
an unreadable record would also block every controller recovery (`controllerReferenced`).

A workspace's pass tries every controller's recovery but reports a failure only for a controller
that an admission bound when the pass began (`referencedControllers`). Recovery binds only the
recorded endpoint and daemon, so a controller whose endpoint is gone (a test's proxy socket, or
Docker Desktop no longer running after a move to OrbStack) keeps its custody. Only the host-wide pass
(no workspace) returns it, and the daily sweep that runs that pass keeps quiet. Before 2026-11-07, every
session's service stop warned about it, and a service start with filesystem admissions
(`startServicesFileContext`, `preparedFilteredServices.start`) failed over it.

A custody record of a shape this build never writes does not read: a field it does not know (the
decoder disallows them) or a helper image with no controller (`errFilesystemRecordNoController`).
Recovery and service reuse leave such a record and its folder as they are, and controller recovery
keeps every controller while any admission record cannot be read, so its protection keeps holding.

**No guard process stays in the box.** The box's entry point (`cmd/coop-fs`, guard mode) checks its
read-only control mount, manifest and boot id, then replaces itself with the workload
(`syscall.Exec`). After that the box holds only the runtime's init and the workload: there is no
trusted process for the workload to signal, trace or read, and the rules are in the kernel, where
`bpf(2)` is refused to the box. `TestFilesystemGuardLeavesNoProcessRuntime` lists every process in a
real box and checks all of this. A report that "the guard runs as the agent's user" saw the
workload itself.

## Docker session service reuse

A new box joins an existing session stack only if the checkout, Compose bytes,
service names and file access agree. For repository binds, the definition hashes
the compiled ignore rules, selected covers, approved images for elevated
consumers and immutable policy snapshots. Read the full approval once for
the label, image pins and mounts. Ordinary content
saves leave the label alone. Services without repository binds keep their
existing definition.

The gateway releases the launch lock during setup. A filtered join rechecks
the IDs and definition. A fresh start rebuilds the mounts under the final
lock and updates the label if needed. A new box never changes a running
service's mounts in place. A static bind still cannot cover an absent name.

## Apple service reuse

Apple service VMs share one guarded workspace root across their live subpaths. The launch label
covers the admitted snapshot, effective grant and pinned image. Exact decoys can be the only
binds. Their label covers the target, kind and any policy-copy bytes. Both a shared session
join and an exclusive start recheck these inputs. The former can decline a join. Only the
latter replaces a stale VM. A plain public save leaves the admission valid. A protected object
replacement, changed policy or revoked grant invalidates it.

A checkout tracks each service definition and its static peer addresses. A marked session also
requires the full session definition. Failed starts remove only VMs created by that launch.
Run `make apple-filesystem-e2e` on a prepared Apple machine for service access, restart, grant,
policy-copy, join and mixed-service failure cases. It also exercises independent gate
checkouts, existing sparse selections, linked module settings and ignored-file sharing.
The Docker suite forces mount-only coverage for existing ignored editor files. The separate
kernel case also covers names created after admission. Docker helper and cgroup probes belong to
`make filesystem-runtime-e2e`.

## Verification

Live provider children and the real ACP process use the same service state inside each
disposable harness home. The parent retires only that registry's controllers after supervisor
cleanup, before the home disappears. This also covers a killed child and both halves of resume.
Test binaries use the isolated registry regardless of executable name. Provider cleanup
also checks the selected path against its disposable home before retiring controllers.

Docker tests that run a real box under the `boxruntimee2e` tag call
`PrepareTaskFilesystemState(t)` before launching it. This includes standalone
runs without Compose tests or filesystem test environment flags. Register
this cleanup first so the workers, caches and service are gone before it
retires their controller. Removing the controller container alone leaves
links pinned in the VM. The low-memory test in `make private-folders-e2e`
checks a build and review running together, offline cache reuse, a sibling service and
scratch removal after both success and exit 17.

A killed network test leaves a filesystem owner outside the gateway inventory. Recover its
workspace after the gateway, then check the private registry before stopping controllers.
If cleanup fails, TestMain preserves the isolated directory and prints its path. Removing
the directory loses the receipts needed to retire kernel state.

The opt-in `filesystemruntimee2e` box suite exercises actual Docker admission, normal commands,
Compose/healthchecks, service stop/restart/reuse, mixed replacement and failed startup, host
SIGKILL, owner death, partial attachment, unexpected-pin refusal, stale VM boot guards, Unicode,
metadata/mutation, COW mappings and public hardlinks. Enable `COOP_FILESYSTEM_RUNTIME_TEST=1`
and name a local `COOP_FILESYSTEM_CLIENT_IMAGE`; these are test inputs, not product settings.
A test-only compiled loader pause reproduces partial attachment without a production fault knob.
The normalizer fixture checks the exact guard set, loaded filename functions and
unique attachments, including the socket guard without a filename function.
It checks independent multi-root admissions and Unicode matching, interrupts load
and partial attachment and kills C while Go remains alive. Kernel ID lookups prove retirement after cleanup; each observation FD closes immediately.
The ACP live conformance test accepts the same qualification switch to inspect the actual guard
and prove .env/.ENV denial before prompts and after replay. Live provider calls remain opt-in.

`coop doctor` is the user-run proof on a real machine. When its sandbox run reports kernel
protection, it starts a second box on its own throwaway project (a public name hardlinked to
`.env`, and `clé.pem` made with a precomposed é) and requires that `notes-hardlink`, `.ENV` and
`cle\u0301.pem` cannot be read. A spelling the disk does not resolve finds nothing, which also
passes, so the box must first read the project's public file and list `notes-hardlink`: an empty
or wrong mount fails the probe instead of passing it. The separate project keeps those files away
from the ordinary checks on mount hosts, where an unhidden hardlink would reveal the test secret.

An open or offline run on this backend leaves `box.Run` through `finish` and `retireFilesystem`, not
the plain-runner branch, and narrates its own end there: `Stopping X` when the main process
returns, the stop line once `close` confirms the box gone. A test with a shim runtime never reaches
that branch (`rt.Name != "docker"` skips admission), so `TestFilesystemBoxRunNamesItsStopRuntime`
is its proof; a missing stop line on an offline or open run points here first.

The Docker preload fixture adds its failure cases to a private build of `shared.h`.
`load_policy` reads the policy. `own_admission` publishes the maps after it returns.
Each function needs its own fault setting or the test loader fails to compile.

## Rebase approval

Ordinary fork attempts can edit their own startup inputs. At installation
`ReviewForkUpdate` applies the project activation rules even for a fork. Keep
nested commands and their helper identities in the digest. Companion paths
show object IDs and modes without reading their contents into the review.
The host answer belongs to one generation, nonce and resolution. It never
publishes individual files into the parent checkout.

## Compose workspace subdirectories

A rendered Compose file can show the right subdirectory while the actual service sees the
whole root. [Compose 2.26.1](https://github.com/docker/compose/blob/v2.26.1/pkg/compose/create.go#L1036-L1048)
turns an exact `o: bind` local volume into a short bind and drops the subpath. Use
`bind,rw` for the driver's ordinary writable default. Keep read-only access on each
service mount. Versioned logical volume names replace old containers on plain
Compose starts. Reusable stacks include the driver choice in the service definition.
Keep both workspace names reserved and recognize each at teardown. To retain an
existing relay, including any private edits and its running writer, preserve the
physical name and use an external reference in the generated snapshot only after
verifying the exact legacy volume on the bound daemon. Compose then has no local
driver options to rewrite and no changed volume definition to prompt about.
Check the exact target inside a real service, including a second session.

## Changelog

- 2026-12-29 — Reproduced a renamed test leaving controllers behind and traced it to the registry selection.

- 2026-12-29 — Traced a requeued first pick to a changed inode on M1 Docker
  Desktop. Checked the recovery and its refusal cases in `TestRebaseGitLauncher`
  and repeated the real conflict, abort and continue sequence in both engines.

- 2026-12-28 — A build that replaced folders failed the inventory behind
  each live save. That walk now reads the changed folders again. Admission
  keeps the strict walk (`TestSourceInventoryDuringChurn`).

- 2026-12-28 — Reused the editor copy inventory for its first checks. Verified
  policy withdrawal, hidden hardlink replacement and renames at the same file count.

- 2026-12-28 — Added short editor reply checks and per-directory reuse
  across tree changes. Checked enclosing policies against fresh decisions.

- 2026-12-28 — Compared incremental editor saves with full scans across
  file replacements, hidden aliases, policy edits and permission changes.

- 2026-12-28 — Measured live saves on a project with 100,000 entries. Skipped
  repeated Git-ignore matching under the queue's existing exception. Verified
  secret names, explicit rules, hardlinks and neighboring folders.

- 2026-12-27 — Verified the grouped ignore walk and ownership hook load on
  Debian 6.12.117 and the native attribute hooks on newer guests.

- 2026-12-27 — Reproduced the Ubuntu controller OOM and compared verification
  on Linux 7.0 through 7.3. Kept the Docker memory limit and all hooks.

- 2026-12-27 — Check the actual mounts of unbound Docker services. Their
  guard no longer has to index unrelated files from the host project.

- 2026-12-27 — Checked larger nested ignore files and the shared parallel guard
  loader. Docker records and pins the loaded program instances in hook order.

- 2026-12-27 — Separated private source validation from mounted admission. Checked
  independent checkouts with generated links and large hidden inventories.

- 2026-12-27 — Matched mixed ignore rules within the existing kernel and compiler budgets.

- 2026-12-27 — Measured individual Apple guard costs and checked VM admission after parallel loading.
- 2026-12-27 — Removed the per-run Unicode copy and overlapped Apple tag release with guard loading.

- 2026-12-26 — Bound provider test cleanup to the disposable home across child exits.

- 2026-12-26 — Separated the socket inode check from path normalization in the lifetime test.

- 2026-12-25 — Documented event wakeups and periodic live reconciliation.

- 2026-12-25 — Stop carrying unrelated rules beyond a permanent exception.
  Keep the full work and map limits. Checked LZ4 and exact-file boundaries.

- 2026-12-25 — Keep policy files stable across restarts and shorten the
  paths repeated for case aliases. Cover concurrent starts and fork cleanup.

- 2026-12-25 — Verified socket path checks, virtual ownership and bind
  spellings on Docker Desktop. Version 3 requires the client socket guard.

- 2026-12-25 — Checked the same private checkout across fresh Apple VMs.
  A sparse change now removes clean files and keeps edits. Aborting a rebase
  leaves the protected policy and private settings in place.

- 2026-12-25 — Preserve service subdirectories with Compose 2.26 and newer clients.

- 2026-12-25 — Recorded linked module settings, nested detached updates and
  approval across private session resume. Verified both Docker backends.

- 2026-12-25 — Checked command discovery and fork review against the current production entry points.

- 2026-12-25 — Cover nested startup files and helper-only changes through private session review.

- 2026-12-25 — Separate private session admission, linked Git inputs and sparse saves from shared mount rules.

- 2026-12-24 — retain displaced editor saves across approval, rollback and interrupted retries.

- 2026-12-24. Documented startup review of private rebase results.

- 2026-12-24 — Preserve intervening creations and in-place saves on approval failure.

- 2026-12-24 — Verify whole-store Docker service copies across live host config saves, restarts and new containers.

- 2026-12-24 — Qualify the paired Linux 6.12 file-attribute guards and check the complete program set before loading.

- 2026-12-24 — Mount fallback protects the plain root config and copies existing default hooks in writable boxes.

- 2026-12-24 — Protect registered root worktree pointers under mounts, including service binds and reuse.

- 2026-12-24 — Keep child-owned tracked hooks live, including sparse modules and worktrees below a hooks folder.

- 2026-12-24 — Bind relative exclude and attribute paths to their own registered checkout and check its history.

- 2026-12-24 — Cover linked common settings and preserve recursive updates in initialized modules.

- 2026-12-24 — Protect pending operations in outside worktrees and recheck registrations
  on service reuse. Leave reflog maintenance available to the main checkout.

- 2026-12-24 — Keep the shared controller cleanup active when running
  private folder, isolated cache and Docker gate tests individually.

- 2026-12-24 — Check Docker session file access again on joins and label
  newly created services with the mounts selected after gateway preparation.

- 2026-12-24 — Raw Docker fixture commands running as root select system Python.
  A project image can put asdf first without a Python selection for root. The socket
  server then exits before writing its ready file. The workload still uses its own Python.

- 2026-12-24 — Added an explicit mount-only sharing check and expanded Apple qualification.

- 2026-12-24 — Follow worktree settings includes through shared and missing files, with
  stale-origin refusal and a live module test.

- 2026-12-24 — Recheck a local image miss before choosing mounts and retain the host's image binding.
- 2026-12-24 — Link the name check into every guard. Preserve the controller pin inventory
  and verify linked functions and retirement in the lifetime fixture.
- 2026-12-24 — Record the module and worktree using each linked Git input. A new consumer
  of an existing hook needs a fresh review even if the destination stays the same.
  Version 1 manifests have no store identity. Retain their drafts, request a new proposal
  for those Git targets and allow unrelated changes to proceed.

- 2026-12-24. Report changed bisect, sequencer and paused rebase progress with the same markers that guard publication.
- 2026-12-24 — Added ignored hidden names and exact sharing. Verified the kernel guard
  with a mixed editor folder, two real branch switches and a share and revoke cycle.

- 2026-12-24. Check requested gate scratch and controller service limits, including the CPU representation observed with Compose 5.5.0.

- 2026-12-24. Check resource limits at Docker creation for helpers and consumers and bound filesystem helper scratch.
- 2026-12-24. Check kernel workload limits in the existing inspection before starting the agent.

- 2026-12-24. Keep proposed helpers with conflicted settings, including aliases after an unreadable program.

- 2026-12-24. `TestHostFilesRetainTheNextEdit` covers saves during approval, timestamp-preserving saves and changed or removed host files.
- 2026-12-24 — Follow worktree settings links and individual hooks in initialized Git stores, including linked worktree modules.
- 2026-12-24 — Report new Git replacements and reject special files before reading refs or logs.
- 2026-12-24 — Reserve both Git object source lists, including existing module stores in linked worktrees.
- 2026-12-24 — Retain a map of interrupted file publications, recheck the group and preserve outside deletions.
- 2026-12-23 — Allow visible linked configs and retain Git settings on uncertain cancellation.
- 2026-12-23 — Check reviewed folders before and after host file publication and on rollback.
- 2026-12-23 — Bind linked Git proposals to their resolved names and use through publication.
- 2026-12-23 — Bind direct project helpers to settings reviews, including writer coverage, file versions and the order of publication.

- 2026-12-23 — Check generated hooks from included settings under both backends. The index and
  history queries share a private Git view. For an in-project linked config only this check
  can supply the bounded settings bytes for the view's usual allowlist.

- 2026-12-23 — preserve concurrent Git settings on normal exit and interrupted launch recovery.

- 2026-12-23 — Keep the folder rule for existing ancestors of host files across branch changes.

- 2026-12-23 — the kernel policy freezes the app's live `.agent/tmp/app` brief, including
  conversation copies, for both projects and forks. The box can still write other scratch
  files. The brief stays out of host file proposals. Under mount protection the desktop
  project agent uses a host-owned copy per run. The launcher locks the run directory and
  binds its app subdirectory read-only. The GUI refreshes only locked runs from saved
  state, including after a cold launch. The source stays separate from filtered runfiles.
  Explicit hidden or private destinations retain their existing covers. Other clients
  under mount protection still see a writable checkout copy.

- 2026-12-23 — a box's end lists the Git state that changed while it ran and that is left
  writable: refs gone or moved, dropped stash entries, changed submodule `.git` files, new Git
  folders under `.git/modules`, and an unfinished operation with its `exec` line count
  (internal/forkspace/gitfacts.go). It blocks nothing.
- 2026-12-23 — a box uses writable copies for generated hook folders. Tracked hooks
  stay shared so checkout, merge and rebase can update them.
- 2026-12-23 — Codex `http_headers_helper` and `js_repl_node_path` are read for scripts; an
  unparsable `config.toml` prints one note; a package runner's tool by name prints none unless a
  word of the command is a file of the project. Verified and written down, not protected:
  subfolder `.codex` and `.claude` settings are read by the tools. Verified to run nothing from
  a project: `.codex/agents/*.toml`, `model_providers`, `profiles`. Sibling sweep: `.mcp.json`
  in a subfolder is not verified.
- 2026-12-23 — a box image's HEALTHCHECK no longer selects mount protection. The box writes
  `.agent/Dockerfile`, so the old fallback let a box pick the weaker backend for every later box of
  its project and then write `.git/config`, hooks and the agent settings. `filesystemWorkloadOptions`
  adds `--no-healthcheck` to the agent box (both launch paths go through `guarded`), and `verify`
  already refuses a box whose healthcheck is still set. Nothing reads an agent box's health (grep of
  box, runtime, cli, loop: only services and the network controller's own snapshot). An image VOLUME
  over the control path is refused in `selectFilesystemAdmission` with the path and the Dockerfile,
  never reported as a fallback. Services are unchanged: their healthcheck runs through the guard.
  The other fallback reasons were read for a box-written cause and none was found: `COOP_RUN_ARGS`
  and `COOP_NO_NEW_PRIVILEGES` come from the environment and `coop.conf`, which `CheckCoopFolders`
  keeps outside any project, and the rest describe the host, the daemon or the kind of launch. Pinned by `TestFilesystemSelectionKeepsHealthcheckImagesAndRefusesControlVolumes`,
  `TestFilesystemAgentImageHealthcheckKeepsKernelProtection` and the live
  `TestFilesystemHealthcheckImageRuntime` (six mutations, two of them live).
- 2026-12-23 — live tests leaked warm controllers: a test with its own state root
  (`t.Setenv(ServiceStateRootEnv, t.TempDir())`) removed the folder with the controller still warm,
  so the container and `/sys/fs/bpf/coop-fs-controller-<id>` stayed with no record (3 per run of
  seven tests; about 12 full runs filled the 38 programs of one LSM hook, then every new controller
  failed with E2BIG). Removing the container frees nothing: the pinned links keep the programs
  attached. Live tests now take the root from `liveServiceState`, which retires before the folder
  goes: recover admissions, remove the controller container, then `recoverFilesystemControllers`
  (a live current-image generation is kept by design, so the test makes it a dead one; the cgroup
  proof, `release-controller` and the folder removal are the product's). The same cleanup fails on
  a container or pin folder left for a controller it recorded, and the test binary fails at exit on
  a controller that appeared during the run and whose state folder is gone. Checked: counts 2 and 2
  before and after three runs; a test without the helper, a failing test and a container-only
  retirement each gave the expected result. Product gap, not built: `sweepOrphanControllers`
  removes such a container and leaves its pin folder, and nothing sweeps a pin folder with no record.
- 2026-12-23 — the daily pass retires an orphan controller's pins before its container. The plan was
  to list pin folders and run `abandon <controller>`; that command only removes an empty pin folder
  (`rmdir`), and a folder alone does not say which state root made it, so a pass under a test root
  would have judged the owner's pin folders by the wrong records. The container that binds the
  removed folder is the anchor instead, and the helper gained `abandon-pins` (shared.h,
  cmd/coop-fs), which changes the helper image for everyone once. Behavior changes for the
  container: an orphan younger than ten minutes, one with a container under its cgroup, and one on
  a daemon without the current helper image now stay for a later pass. After the security review
  the helper removes the cgroup before any pin (it checked the cgroup, then unpinned, and an
  admission could make its cgroup in between), removes old leftover admission cgroups (a killed
  box's kept the orphan forever) and the pass no longer stops the container first. Checked: 16
  mutations of the unit tests in filesystem_orphan_pins_test.go; the live
  `TestFilesystemOrphanControllerPinsRuntime` (orphan kept while young, kept with a new admission
  cgroup, kept with an old one that holds another, then container, pin folder and cgroup gone, the
  recorded controller untouched and reused) and three live mutations (no helper step: the pin
  folder stays; unpin before the cgroup goes: pins gone with the cgroup kept; no age floor: a new
  admission cgroup is removed). Not checked live: a foreign pin name, a task in the cgroup, a
  systemd-slice host, the race itself, a container-less pin folder (not swept, see above).
- 2026-12-23 — Codex host files: `.codex/config.toml`, `hooks.json`, `hooks/`, `rules/` and the
  scripts their commands name are protected and proposed like the Claude files
  (hostsurface/codex.go, `settingsFolder`). Sibling sweep found the census-order fault in
  `hostFileTree.child`/`subtree`, which also unprotected `.claude` files beside a name such as
  `.claude-old`; fixed with a sorted copy. Looked at and left: `gateGuardGlobs`
  (internal/tasks/audit.go) does not list `.codex`; `hostsurface.Classify` already names it for a
  fork's merge review.
- 2026-12-23 — Files Git's settings include from the checkout are protected like `.git/config`:
  include targets, `core.attributesFile`, `core.excludesFile` and the targets of a linked
  `.git/hooks`, `.git/info` or `.git/config` (hostfiles_git.go). They reuse the Claude rules'
  closures, digest rule, proposal folder and review; the manifest gained `git`, and a review
  refuses a path the host's settings no longer lead to. The `core.hooksPath` folder was built,
  measured and left out: the section records what freezing it broke. Siblings looked for and
  left: a submodule's own settings, and what the global config names. After review the same
  day: `config.worktree` is walked, include paths are walked as the disk walks them, a file is
  read once per name, what stands in an include's place is kept, and a proposal must be spelled
  as the host spells the path.
- 2026-12-23 — Fourth pass, after the security review: `.mcp.json` server commands are read like
  hook commands (`ReadClaudeMCPCommands`, chosen by `FileCommands`), so their scripts are
  protected and a proposed list gets `names`/`unread`; `npx`, `bunx`, `pnpx`, and a package script
  through `bun run`/`uv run` are always unread (the tool comes from a box-writable folder);
  `projectRelative` follows a project path spelled through a link; a proposed file with a
  character `ui.SafeInline` would escape is `Refused` (`hiddenCharacter`; box may not import
  safetext), and every display string in `host_files` is escaped by coop with tabs kept
  (`hostFileLineShown`) and again by the app (`drawn` in gui/src/approve.rs); the terminal review
  hard-wraps box-chosen rows with their mark or label on every piece; competing proposals and the
  one-write rule compare `hostsurface.Key` (`markCompetingHostFiles`, `sameHostFile`); `Dismiss`
  and `Publish` dismiss only the keys the review showed (`shown`), and an ended box's folder stays
  until every change of it was shown; the app holds Apply after an access answer swapped in other
  files (`files_moved`).
- 2026-12-23 — Third pass: names under `.git/worktrees/` left the service digest; a publication
  is all or nothing with saved previous versions; a linked `.claude` is a plain-worded conflict;
  the status scan builds no diff; the desktop panel answers `host_files`.
- 2026-12-23 — Claude host files, second pass: `.mcp.json`, links followed inside the project,
  absent scripts reserved, the whole-command parser with `Unread`, `EMPTY` for `rmdir`, the
  staging folder for publication, digest version 2 by path and flags (Git metadata too), per-change
  keys, `kept/`, and `host_files` as its own object answered by `--host-files-digest`.
- 2026-12-22 — Claude host files are read-only in the box and change through `/coop/host-files`
  and `coop approve`: the `Folder` flag and `NOTDIR` operation, `claudeHostFiles`, the proposal
  folders and `host_files` in the review. Forks and mount protection are not covered.
- 2026-12-23 — recorded that the guard becomes the workload and leaves no process in the box
  (`TestFilesystemGuardLeavesNoProcessRuntime`).
- 2026-12-22 — Private Git folder: each box gets its own common Git folder and a `git` launcher,
  the host keeps a short list of data-only settings between boxes, and
  `branch.autoSetupMerge = false` left the box's Git config.
- 2026-12-22 — Git metadata is read-only in the box: the `Frozen` subtree flag, `Policy.Reserved`
  for paths that do not exist, and the `.git` classifier (task
  2026-12-22-box-can-write-the-repo-s-git-config-giving-host). Mount protection and nested
  repositories are not covered.
- 2026-12-20 — removed the `Probes` list and its probe folder cleanup, the 13.0.0 hook generation
  (`hookGenerations`) and the refusal that named the builds before the shared controller (owner
  decision: no older state is read). A record of either shape is refused plainly and left as it is
  (task 2026-12-20-legacy-box-leftovers-that-strand-no-data).

- 2026-12-15 — Checked filtered image selection and mount fallback against
  `TestFilesystemFirstLaunchAfterFilteredBuild` and a first-launch 404 on case-insensitive APFS.

- 2026-12-14 — `coop down` releases filesystem custody on its own 60-second budget instead of the
  rest of the 15 seconds it shared with network and volume removal
  (TestDownServicesReleasesFilesystemCustodyOnASlowDocker).

- 2026-12-14 — a pending create is dated by `PendingSince`, not by `record.json`'s modification
  time, and the refusal names when it settles.
- 2026-12-14 — Documented Apple service admission, join checks and replacement tests,
  and retained Docker crash test receipts on cleanup failure.
- 2026-12-14 — separated preload and publication fault settings in the live fixture.

- 2026-12-14 — the daily pass judges every workspace's custody, and a service record whose
  consumers are all stopped retires with them once its helper is stopped and its supervisor or
  workspace is gone (task 2026-12-14-clear-filesystem-helpers-stuck-behind-stopped-se); checked
  filesystem_recover.go, filesystem_services.go reuse, tempreap.go.
- 2026-12-12 — The folder swap is an accepted, documented gap, and the launch rule that refuses a
  secret-named link leading outside the project stays (owner decision; task
  2026-12-11-stop-a-box-from-swapping-a-project-folder-for-a).
- 2026-12-12 — A secret-named file the box creates first, or deletes and creates again, keeps the
  box's permissions after a host write: an accepted gap (owner chose A; task
  2026-12-11-decide-whether-a-box-may-make-a-secret-named-fil).
- 2026-12-12 — mount-protected launches judge hidden links too (`refuseExposedLinks` from
  `walkMounts`; task 2026-12-12-check-hidden-links-at-launch-under-mount-protect).
  `TestFilesystemSnapshotRefusesAHiddenLinkToAReadableFile` runs every case under both backends;
  not measured live.
- 2026-12-11 — a launch refuses a secret-named symlink whose target the box could read
  (`hiddenLinksStayHidden`; task 2026-12-11-stop-a-box-from-swapping-a-project-folder-for-a).
  Reproduced first on OrbStack at 67110114 with `.env -> notes.txt` and `id_rsa -> docs/notes.txt`
  made before launch. `TestFilesystemHiddenLinksAtLaunchRuntime` fails with the check removed and
  with a hidden-target rule that always passes; unit mutations fail the snapshot tests. The
  refusal printed twice (the "Could not start" line, then the CLI's block), so `launchSections.failed`
  now leaves a usage error that is the whole failure to the CLI (`TestUsageRefusalHasOneRenderer`,
  with a joined cleanup failure that must still print). A second review found folded link names
  (`x.tfvarſ`, `.htpaßwd`) unchecked; `foldedSecretName` closes it at capture and in the fast
  revalidation (`TestFilesystemFinalInventoryRefusesAFoldedSecretLink`). Recorded the folder-swap,
  `..` climb and service-grant gaps above; the folder swap waits on the owner.
- 2026-12-11 — `inode_symlink` keeps BLIND only for a link whose target is `.`/`..` folders and
  an ASCII secret name (task 2026-12-11-stop-a-box-from-capturing-a-late-secret-through).
  Reproduced first on OrbStack: a box-made `.env -> notes.txt` sent the host's late `.env` into a
  readable notes.txt. The reviewer found that a last-name-only check still let a target leave the
  roots (an absolute path, or a folder later swapped for a link), hence the folder rule.
  `TestFilesystemLateSecretLinksRuntime` fails against the old filter and against five mutations
  (target always secret, non-ASCII trusted, last name not split off, BLIND always, any folder
  allowed); the whole `^TestFilesystem` live suite passes on OrbStack. Hardlinks and renames onto
  secret names were already refused (checked live in the same test). The pre-created 0644 file
  case is measured and waits on the owner.
- 2026-12-11 — `inode_setattr` refuses a chmod that adds a permission bit and a chown/chgrp to
  another uid/gid on late secrets (owner decision, task 2026-12-10-decide-whether-the-box-may-chmod-a-late-secret-n).
  Reproduced first on OrbStack: a box `chmod 644` made the host's late 0600 key 0644.
  `TestFilesystemLateSecretModesRuntime` fails against the old filter and against each of the three
  clauses removed; the whole `^TestFilesystem` live suite passes on OrbStack (kernel 7.2) with the
  change (the benchmark and the crash test's child skip, as always).
- 2026-12-10 — denies return EACCES instead of EPERM so PATH searches pass over hidden folders;
  `TestFilesystemPolicyOperationsRuntime` pins `env` and Node's spawn plus Git's no-deletion view.
- 2026-11-27 — after review of the entry below: the listener's stop is deferred before the
  admission's own deferred close, so the signals keep waking coop until the owner is retired on
  every return path; a retirement that fails now counts as a failed teardown, so a signalled run
  no longer ends as "stopped" with its box still there; a launch leaves an ignored SIGHUP ignored
  (`nohup coop run …` outlives its terminal again); and `coop doctor`, which starts several
  boxes, stops them all on the first signal (`box.UntilInterrupted`) instead of going on to the
  next check.
- 2026-11-27 — a signal sent to coop itself (`kill`, or the terminal closing) killed it before
  teardown on an ordinary run, since only filtered launches listened (`listenForInterrupt`), and
  the box's `-owner` container kept running until the next launch swept it. `Run` now listens
  from before the admission that starts the owner, keeps listening when the box is a
  filesystem-protected one, and hands the signals back for a plain `--rm` box, which has no
  teardown of co:op's own (measured: that box goes by itself within a second). Proof:
  `TestFilesystemBoxRunStopsOnAHostSignalRuntime` on real Docker, and the probe in task
  2026-11-27-stopping-a-terminal-box-with-sigterm-can-leave-i.
- 2026-11-17 — `inode_rename` never passes BLIND: a rename onto a late secret name is refused, closing the map-then-rename read (audit FT-1). Not yet proven on a live kernel; `TestFilesystemLateSecretsRuntime` carries the check.
- 2026-11-08 — Unix socket peers get the file rules (a security review reached a socket under a hidden folder from an offline box); `TestFilesystemHiddenSocketsRuntime` fails against the old filter and passes with the hooks.
- 2026-11-08 — `coop setup apparmor`: helper profile, record-matched controller reuse; 21 live tests under the profile and a reboot check on Ubuntu 24.04.
- 2026-11-08 — SELinux hosts (label=disable on co:op's containers), kernel hook precheck, doctor fixtures on the home disk; live tests pass on Fedora CoreOS 44 (SELinux enforcing, xfs, kernel 7.2): non-service tests in one run, the five service tests in a rerun after the compose label fix.
- 2026-11-07 — native Linux: ext4/xfs candidates, casefold probe, BPF LSM check, systemd-slice cgroups through D-Bus, kernel 7.0 verifier fixes, slice-aware descendant checks; live suite adapted to non-folding volumes and owner-death whole-disk denial; all 20 live tests and the late-secret acceptance pass on Ubuntu 24.04 (kernel 7.0, Docker 29, systemd driver).
- 2026-11-07 — every `coop acp` close warned "could not remove this editor session's services ...
  filesystem controller custody retained at ...: Docker daemon observation failed". The cause was a
  controller record bound to a QA proxy socket that no longer existed. `RecoverFilesystemAdmissions`
  with a workspace now reports only controllers an admission bound when it began (others are still
  tried; only the host-wide pass returns them). The same error also failed service starts. There is
  no endpoint fallback and custody is kept. Pinned by `TestWorkspaceRecoveryReportsOnlyControllersInUse`
  and `TestReferencedControllersNamesWhatAdmissionsBind`, whose controller-bound admission fixture copies
  fsfilter's hook list. A helper exported from internal/fsfilter would change `fsimage.Fingerprint()` and
  replace live controllers on upgrade (task 2026-11-07-keep-another-controller-s-stale-custody-record-o).
- 2026-11-06 — an offline or open run on this backend printed no stop line, because its branch of
  `box.Run` never narrated one (`coop run --egress offline -- true` ended at `Starting true` on the
  owner's Mac); `retireFilesystem` now says it once `close` confirms the box gone. Checked with the
  real binary before and after, and with the new live test (task
  2026-11-06-hide-claude-s-own-resume-hint-in-coop-and-say-th).
- 2026-11-06 — a teardown inventory that ran out of time on a host with about 58 containers turned a
  successful run into exit 1, with the deadline printed twice (task
  2026-11-06-keep-busy-host-docker-inventories-from-failing-r). Verified with
  `TestATeardownInventoryThatRunsOutOfTimeKeepsTheRunsStatus` and the churn case of
  `TestDockerCgroupInventoryReconcilesOnlyProvenDisappearance`.
- 2026-11-06 — the live name check (reason 6) exempts no folder name any more: `walk_step` cleared
  `named` under any folder called `.git`, and a box can rename any folder into one (`mv sub
  .git/sub`), so only root-level late secrets were safe; Git writes no name on the list, so nothing
  needed the exemption. `inode_symlink` passes BLIND like the other create hooks, so `ln -s x .env`
  works while follow_link/readlink still deny. `TestGuardsPassBlindOnlyWhereNothingIsRevealed` and
  `TestGuardWalkExemptsNoFolderName` pin both at the source; proved on a real box on the owner's Mac.
- 2026-11-06 — a refused create no longer stays `Pending`: QA's refused agent creates left
  `coop-fs-…-owner` helpers running until a later launch reaped them.
- 2026-11-04 — a custody record with a helper image and no controller (written 2026-11-01 and
  2026-11-02, before the shared controller) is refused by name (`errFilesystemRecordBeforeController`,
  from `record.validate`) and left as it is; its protection keeps holding, and until a v12.1.0 build
  retires it, controller recovery fails closed on it too. `matchesController` matches nothing
  without a controller. The `Probes` field and its cleanup stay: four live records on the owner's Mac
  still carry it (task 2026-11-04-drop-the-old-host-state-readers).
- 2026-11-04 — retired tools/fsprobe and its card; its one lasting trap, the stale link count, is above.
- 2026-11-04 — xattr/ACL reads on a hidden non-directory answer ENODATA/EOPNOTSUPP so `ls -l` exits 0; live suite asserts it.
- 2026-11-04 — ran `ls -l`, `readlink`, `stat`, `find` and `cat` beside a hidden file and symlink in a real box
  on virtiofs and corrected `docs/box.md`: `ls -l` exits 1 there.
- 2026-11-04 — stat of a hidden file succeeds under eBPF (blitz-infra Terraform refused module folders
  holding `terraform.tfvars`); reverified the hook list and `access()` against `filter.c`.
- 2026-11-03 — a failed helper build shows the failed step's output instead of the BuildKit footer
  (fixture: the real November 2 log). Checked the card's build paragraph against `filesystem.go`
  and `fsimage`; other sections were not reverified.
- 2026-11-03 — the daily sweep retires custody whose workspace is gone (a timed-out setup check left
  coop-fs-65dafdb1…-owner on the owner's Mac), and an unfinished create settles after ten minutes.
- 2026-11-03 — review: the doctor probe got a positive control, retiring an old probe whose
  project folder is gone no longer retains custody, and folding is measured on ASCII letters too.
- 2026-11-03 — removed the per-launch share probe (folder, stopped probe container, `coop-fs
  probe`, walk exclusion and other-admission probe handling) on the owner's decision; the volume
  profile is now measured privately; `coop doctor` gained the hardlink, letter-case and Unicode
  checks under kernel protection. Swept code, tests, docs and both filesystem cards for the probe.
- 2026-11-03 — checked approval dispatch and agent/service mount fallback. Made exposure review
  explicit; existing saved permissions and runtime backend selection remain unchanged.
- 2026-11-03 — walks leave out other live admissions' recorded probes and defer read errors under
  probe-named root entries; reproduced the `lstat` failure with two recorded probes and pinned it
  in `TestFilesystemSnapshotLeavesOutAnotherAdmissionsProbe` and three mutations.
- 2026-11-02 — recorded the failed FSEvents freshness experiment and Watchman limitation;
  rechecked inventory and final-validation ownership in the snapshot/walk sources. No scan
  was replaced with persistent observer state. Other enforcement sections were not reverified.
- 2026-11-02 — split reusable controller infrastructure from fresh per-run policies; documented
  exact generation custody, nested mount depth, recycled-kptr publication and explicit revocation.
- 2026-11-02 — removed CLI processes from exact start/removal and overlapped filtered retirement
  after consumer absence, preserving credential/artifact ordering and joining before receipt seal.
- 2026-11-02 — shared fresh normalization across all guards through exclusively C-owned unpinned
  replacements; documented the scalar ABI, reused maps and lifecycle tests against packaged sources.
- 2026-11-02 — synchronized denied probe opens with bounded host-rename visibility, requiring
  actual permission denial and retaining missing-observation counts. Verified the probe and
  warmed-alias test against plain-Docker controls; other enforcement sections were not reverified.
- 2026-11-02 — retained the bounded selection reason when mount fallback also refuses, without
  hiding joined cleanup failures or adding warnings to a successful fallback.
- 2026-11-02 — overlapped owner/probe creation with capture, including joined panic cleanup;
  image observations now use the frozen socket with fresh identity fences and separate bounds.
- 2026-11-02 — fresh-helper program loading overlaps the host census; complete policy and EOF
  still precede LSM attachment, with one C descriptor owner supervised by Go.
- 2026-11-01 — bounded parallel inventory, fresh selective APFS final validation, warmed alias
  qualification, inventory-aware policy lookup and overlapped trusted startup checks. Removed
  repeated pre-workload inventories while preserving the final stopped-container barrier.
- 2026-11-01 — consolidated snapshot traversal, build-time Unicode data, unique ancestor pins
  and policy-sized maps. Selection transfers its owned Docker binding; service bindings retain
  independent lifetimes. Readiness shares a fresh ownership observation with logs, and retirement
  batches complete exact-ID cgroup inventories while retaining final daemon verification.
- 2026-11-01 — documented integrated APFS Docker backend, its explicit snapshot contract,
  identity persistence, service reuse and reviewed crash/partial-attachment cleanup. Earlier
  cached-link-count diagnostic results are in Git history, at tools/fsprobe/RESULTS.md.
