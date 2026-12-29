---
name: box-private-folders
description: box.private volumes are per checkout, chowned by a root helper, mounted after secret protection plans its mounts, and refused on hidden folders under both backends
subsystem: box
sources: [internal/box/reap.go, internal/box/launch_sections.go, internal/box/apple_folder_sweep.go, internal/box/rebase_checkout.go, internal/box/session_list.go, internal/box/worker_draft.go, internal/applevm/init/main_linux.go, internal/box/apple.go, internal/box/private_folders.go, internal/box/private_folder_review.go, internal/cli/private_folders_approve.go, internal/box/fork_approvals.go, internal/box/gone_checkouts.go, internal/cli/doctor.go, internal/box/run.go, internal/box/mounts.go, internal/box/authority_mounts.go, internal/project/project.go, internal/scaffold/privatefolders.go, internal/forkctl/rm.go, internal/box/private_folders_live_test.go]
updated: 2026-12-29
---

`box.private` (normalized by `NormalizePrivate` in project.go) names checkout folders that each box
of a lasting checkout mounts from a named volume, `coop-private-<project>-<hash of the checkout>-<folder>`
plus the uid suffix of `boxAgentIdentity().volume`. `privateVolume` names it; the volume carries the
labels `coop=private-folder`, `coop.private.checkout=<canonical checkout>` and
`coop.private.folder=<folder>`, so `RemovePrivateVolumes` finds a fork's set by label. Fork
teardown (`destroyForkWorkspace`, shared by `coop fork rm`, `--fresh` and a landed merge) calls it after successful
removal when the parent or fork lists `box.private` or a fork record still exists. A main checkout's volumes, and its
cache volume (`ensureCacheVolume` creates it labelled `coop=cache`, `coop.cache.checkout=<canonical
checkout>`; a volume from before that has no label and stays), go in the daily pass once the
checkout has been missing for 30 days (`ReapGoneCheckouts`, gone_checkouts.go). The pass records the
first day it saw the checkout missing in `$XDG_STATE_HOME/coop/gone-checkouts/`; doctor reads those
records to list the checkout's Compose data volumes, which only a person removes.

The host remembers the private folders of each lasting checkout alongside service approvals.
A new fork copies the covers and gets its own volumes. A removal or a narrower replacement
waits for `coop approve`. Keep the old covers in effect, including after removing the whole
list. The review digest binds the previous and requested lists. The desktop passes
`--share-folders` after displaying this section so an older client cannot accept it unseen.
Check the previous list under the hidden-files lock before saving. An approved empty list
keeps the volume cleanup signal. Old volume labels alone cannot tell which folders the last
box kept private, so the first upgraded launch establishes the baseline.

A fresh Git editor checkout also leaves wholly ignored build trees on the host.
Keep this list in the draft record for copy, live saves and resume. It grants no mounts and
does not depend on the cache setting. Existing drafts retain their original files. When
retiring a stopped checkout, check its edit stage for pending publication and task requests.
A live save may also have left a displaced host file in an earlier turn's stage.

Traps behind the shape:

- **Who gets them.** `lastingCheckout` gives volumes only to the project checkout or one of its
  forks, and only with `spec.Cache` on. Merge-gate scratch clones, eval trials (`COOP_CACHE=0`),
  sign-in, controller jobs, grading and format correction get none; otherwise each scratch tree
  would leave a volume behind. `COOP_CACHE=0` therefore also turns private folders off.
- **Ownership.** A fresh volume mounted at a path the image lacks is root 0755. `ensurePrivateVolumes`
  creates missing volumes, then runs one `--user root --cap-add CHOWN --network none` helper from
  the box image to chown them to the box user. Serialize setup by checkout through chown.
  Use the bound engine and admitted image ID when available. A failed setup can only remove
  volumes carrying that attempt's random `coop.private.setup` label. A coop killed
  between the two leaves a root-owned volume: removing it is the fix the docs give.
- **Mount order.** Docker sorts mounts by target depth, so the volume lands over the repo bind. Any
  co:op mount at or under a private target (decoys, hidden-file covers, policy files, read-only task
  snapshots) must be dropped by `withPrivateFolders`, or Docker makes root-owned mountpoints inside
  the volume or reports a duplicate mount point. The walks themselves are unchanged.
- **Hidden folders are refused under both backends.** With eBPF protection runc cannot `fstatat` a
  hidden folder to mount over it (Permission denied at container create); with mount protection a
  hidden ancestor's read-only decoy leaves no mountpoint. `preparePrivateFolder` asks
  `NewShadowDecider` and refuses, so a project must drop `node_modules/` from `.coopignore` before
  listing it. It also refuses links and files and creates a missing folder on the host before
  secret protection reads the checkout.
- **Isolated forks.** The volume names go in `spec.privateVolumes` before filtered admission
  captures the authority spec, and `protectRunPrivateState` adds them to `trustedSharedVolumes`, the
  cache volume's exception for opaque plain-local daemon storage.
- **Read-only boxes** mount the volumes `:ro`, so a read-only box can't plant code that writable
  boxes later run.
- **Compose services** don't get the volumes: their mount rewrite is approval-bound, and their images
  differ from the box's. A service that binds the checkout sees the host's folder.

A new project.yaml lists the build folders its languages need private (`buildFolders`,
internal/scaffold/privatefolders.go): Cargo hard-links what it builds, and the sync refuses a file
with a second link, and a box cannot create Python's `.venv` when Git ignores it. A language with no
manifest at the root is looked for below it (`languageRoots`): only the topmost folder that has one, never
one in `testdata` or `fixtures`, and only the ones at the root when the list would pass
`project.MaxPrivateFolders`. For Rust, Cargo's own rule decides instead (`cargoRoots`): a crate with a
`[workspace]` table, one the workspace above it excludes, and one with no workspace above it each build
in their own folder, and a plain `[package]` manifest above changes nothing. When those are too many,
only the topmost crates are listed. Of two names that differ only by letter case the first is listed
(`overlap`): `NormalizePrivate` refuses both together. Setup never edits an
existing file for this, so `coop init` and `coop doctor` show the line to add. A folder
`preparePrivateFolder` would refuse is never listed, nor one Git tracks files in: the box would see them
as deleted. The setup preview runs on a copy with an empty Git index, so `MirrorTracked` carries that
fact over.

The live check is `make private-folders-e2e` (kernel and mount protection, two runs each).

Resolve the named workspace binding before any canonical alias. The fork generation is
part of each private volume name, including the directory used on Apple. For downloads
an ordinary fork still reuses its parent, but an isolated fork keeps its generation even
when the policy directory differs. A checked candidate keeps its explicit tree scope.
Cleanup by checkout label still finds prior generations after an interrupted removal.

On Apple Container, each checkout has a private directory per folder under
the local Apple cache. The final approved destinations travel in the launch
policy. After the guest pins the real host inodes with BPF, it places empty
read-only directories from its own temporary filesystem over those locations.
The recursive workspace bind carries these into the workload. Apple's runtime
can then resolve the nested mount without opening an ignored host directory.
It must still mount the original private share with the requested permissions.
Keep the other children of an ignored parent hidden, including when one
private folder is shared again.

**The shared cache on Apple.** `flock` does not cross Apple Container's VMs (tested on an M1, CLI 1.8.0),
while Docker's boxes share one kernel and it works. So on Apple alone one box at a time has the project's
`~/.cache/cargo` and `~/.cache/go-mod` (`lockedDownloads`). `leaseAppleDownloads` holds a host `flock`
beside the cache folder for the whole run. A run that cannot get it mounts empty folders of its own there
(`cachePrivate`). The lock ends with co:op, but a killed co:op can leave its VM writing, so the holder's
box carries `coop.apple.downloads=<cache>` and a running box with that label counts as the holder.
One run has one box that mounts the cache: services, brokers and the host bridge do not. A parked
editor box is a run of its own, so it takes or misses the lease when it starts, not when it is used.
Go makes module folders read-only: `removeReadOnlyTree` removes them. A lease that cannot be judged (no lock, no listing) gives the run its
own folders instead of stopping it. The launch names only tools whose folder in the shared cache holds
something (`usedDownloads`): that needs no knowledge of the image. Before
adding a tool's downloads to the shared cache, check how the tool keeps two writers apart. An `flock`
one belongs in `lockedDownloads`.

On Apple those folders are not volumes, so nothing lists them by label. co:op writes the checkout beside
each one (`.<folder>.checkout`, `recordAppleOwner`), where no box can reach it, and
`ReapGoneAppleCaches` removes a folder on the same 30 days. It trusts a record only when the path gives
the folder's own name, and keeps a folder a listed box has (`coop.apple.cache`, `coop.private.checkout`).

A killed Apple run's own folder (`coop-run-*`) goes in the daily pass too (`ReapAppleRunFolders`).
Apple cannot list mounts, so a listed box with the same owner process stands in for them. Docker runs share the
runfiles root, so an Apple run names its installation in the folder's `daemon` file, and a folder that
names anything else stays. Personal drafts are rescued first, by the same `reapOrphanEntries`.

## Changelog
- 2026-12-29 — the daily pass removes the run folders of killed Apple runs.
- 2026-12-29 — the daily pass removes Apple caches and private folders of gone checkouts.
- 2026-12-29 — on Apple Container one box at a time has the shared Cargo and Go downloads.
- 2026-12-28 — crates that are workspaces of their own, or in none, are listed.
- 2026-12-28 — crates a workspace excludes are listed; names that differ only by letter case are not.
- 2026-12-28 — `coop init` and `coop doctor` look below the root for a Cargo or Python project.
- 2026-12-28 — `coop init` lists Cargo's `target` and Python's `.venv` in the project.yaml it writes.
- 2026-12-27 — verified ignored output and stopped editor checkout recovery separately from mounts.

- 2026-12-25 — recorded Apple private folder setup and the ignored directory mount order.
- 2026-12-24 — Pin helper setup to the admitted Docker engine and image. Fence first use
  and rollback so a second launch cannot inherit an in-flight volume or remove a reused one.
- 2026-12-23 — Bound private folders to the fork generation and aligned alias handling with provider history.
- 2026-12-23 — keep previous covers until a person approves sharing them. Test removal,
  restart and re-adding a folder under both Docker backends.
- 2026-12-14 — a gone checkout's cache and private volumes go in the daily pass after 30 days
  (task 2026-12-14-remove-docker-volumes-images-and-per-run-service).
- 2026-12-12 — created with the feature; the hidden-folder refusal came from a live eBPF run that
  failed at container create.
