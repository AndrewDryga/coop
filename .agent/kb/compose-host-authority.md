---
name: compose-host-authority
description: sibling Compose execution uses a validated private snapshot and explicit values rather than ambient host imports
subsystem: box/services
sources: [internal/box/apple_plan.go, internal/box/apple_services.go, internal/box/fork_service_files.go, internal/box/service_bind_sources.go, internal/cli/fork_cmd.go, internal/box/composecheck.go, internal/box/services.go, internal/box/serviceports.go, internal/box/service_observation.go, internal/box/filtered_services.go, internal/runtime/service_observation.go, internal/runtime/mounts.go, internal/runtime/compose.go, internal/runtime/runtime.go, internal/box/run.go, internal/box/serviceshadow.go, internal/box/serviceapproval.go, internal/box/service_launch_wait.go, internal/box/service_start_locks.go, internal/box/serviceimages.go, internal/box/serviceanchor.go, internal/box/gone_checkout_sweep.go, internal/box/sweep.go, internal/forkspace/execution.go, internal/forkspace/service_lock_sweep.go, internal/box/spellings.go, internal/cli/services_cmd.go]
updated: 2026-12-29
---

Session services carry the checkout root's device and inode in the definition digest.
A replacement at the same path must go through startup again, even with identical Compose bytes.
Filtered preparation retains that identity when it releases the lock for gateway setup and
checks it again at startup and when joining. Use the inode generation where available.
Match the exact container IDs found by label before accepting a filtered session join. The check covers the root. Files beneath it still
use the existing bind and shadow checks. Project names, ports and named volumes keep their owners.

Sibling service definitions are agent-writable but execute on the host daemon. `readValidatedCompose`
reads one bounded regular file through the workspace root, rejects unknown directives and host
environment imports, and requires every published port to name loopback. `ports: [5432]` publishes
a randomly assigned host port; only `expose` leaves publication to co:op's loopback override.

YAML scalar decoding precedes the import check, including `!!binary`; mapping keys are literal, but
aliases used as values are checked. Escaped `$$` container variables and literal environment values
remain supported. Bind and port strings retain their stricter no-dollar rule.

`snapshotComposeArgs` writes a snapshot, its binds turned into workspace-volume subpaths (below), into a
private directory whose canonical path must be outside the workspace, even when `TMPDIR` points inside it. Discovery and launch share that file,
the original `--project-directory`, and an empty `--env-file`; the generated port override has the
same placement requirement. Callers also exclude credential configuration and ACP transcript mount
roots, with inode-aware ancestry so case aliases cannot place an artifact back in the workspace.
`Run` reuses the startup port list for forwarding instead of reading
the mutable source again. If `compose up --wait` fails, or startup is deliberately skipped, co:op
advertises only ports backed by a bounded read-only observation of one exact project/workdir/service
container: running and unpaused, healthy when an effective healthcheck exists, and carrying the
expected `127.0.0.1` binding on the network the box will join. The skipped-start config query is
also bounded, cancellable and strict; malformed or unavailable config cannot become an empty-success
claim. Unknown, duplicate, unhealthy or mismatched observations stay absent; the original startup
error remains the diagnostic. Before the deferred filesystem abort removes a protected service's
`coop-fs-<hex>-service` container, a failed start reads `runtime.FailedServices` (exited nonzero or
unhealthy, by Compose service label, with its log tail) into `ServicesNotStarted.Failed`, so
`coop up` names the Compose service and shows its output, made terminal-safe. Teardown and
independent port inspection also validate a snapshot.

Compose invokes a frozen local Docker endpoint with a private client config that copies only
registry authentication settings; validated `DOCKER_AUTH_CONFIG` remains available to the trusted
Compose client, while host proxy injection rules never reach a sidecar. This freezes
configuration bytes, not bind-source filesystem identity.

Docker pins bind sources. For direct shares, `composeSourceSnapshot` generates a
`v2_coop-workspace` local volume with driver options `type: none`, `o: bind,rw` and
the canonical workspace as its device. Compose names it `<project>_v2_coop-workspace`.
Writable private sources use `private_v2_coop-workspace` and retain the relay's
physical volume name. Both use `nocopy` and a subpath below the root. An approved
folder co:op cannot read is always mounted from the workspace volume, never the private one. New logical names
replace old containers without asking to recreate project data volumes. See
[upgrade behavior](filesystem-enforcement.md#compose-workspace-subdirectories). The subpath is the declared source's place in the
workspace by spelling alone (relative to the compose file's folder, against the workspace as spelled or
resolved), never by following a link: a link read at snapshot time was swappable since validation and
would be read by nobody again. Docker resolves the subpath under the volume root on every container
start, restarts included, and refuses a link out of it ("path concatenation escapes the base
directory"); a plain bind re-resolved whatever path was there. A source spelled outside the workspace
is refused, never left a plain bind, and co:op's own mounts (decoys, guard control) live in its override
files. Validation (`checkBindSource`) asks only where a source resolves, so one that reaches the
workspace through a link to it (`/Users/a/link-to-repo/data`) validates and has no subpath.
`checkServiceBindSpellings`, the first step of `checkServiceBindSources`, refuses it before review and at
every pinned start, for any service of the file since the snapshot rewrites them all, and names the
spelling to use (`repoBindSpelling`: relative to the compose file's folder). It is not mapped: that
needs a read of the link, which may sit where a box can write. Another letter case of the workspace's
own path fails validation's string containment and gets the same message there. The inspect snapshot
(`snapshotComposeArgsForInspect`: port discovery and `DownServicesFile`) starts nothing, so it leaves
such a bind out instead of refusing the file; `stackRunning` uses the strict one. A link that stays inside is followed, so a
box could still point a checked folder at a file it sees as a decoy: only kernel filesystem protection
denies that read. On a start that fell back to mount-based protection the barrier covers only that start: a `restart:` service reopens its subpath later with no barrier, so an in-repo link swapped onto a hidden file passes the decoy then, as it always could before. `$` in the workspace path is escaped. The project's file may not declare, name or
mount the volume (`checkReservedVolumes`), and it is not an outside volume for review. Engine 26 is the
first with subpaths: `checkVolumeSubpaths` refuses a start on an older daemon, with no fallback to
binds. Teardown removes the volume with the project's containers (`removeWorkspaceVolume`; removing it
never touches the folder), `coop down --delete-volumes` does not list it, and
`runtime.BindMountsByLabels` reads a mount of any bind-backed local volume as `<device>/<subpath>`
(from `HostConfig.Mounts`, read with `index`, since a container without mounts has no key and
`{{.HostConfig.Mounts}}` fails the whole inspect). Measured on OrbStack, Engine 29.8.2: dir and file
subpaths, read-only, nocopy, escape refused at `up`, after a swap between validation and snapshot
(`beforeComposeSnapshot` seam) and at a forced restart (`TestRuntimeComposeSubpath*`).

Accepted, not fixed (owner, 2026-11-28): the volume's `device` is the canonical workspace root as a
path string, and Docker resolves that string when it first mounts the volume, after co:op's check.
A box that can write a folder above the services workspace could swap that folder for a link in
between, and the whole volume would be another host folder. The layout is a monorepo: a box open
at the root, and services started for a member project that has its own Compose file. This comes
from reading the code (review, 2026-11-27); nobody has reproduced it, and proving it means building
the swap on real Docker. Plain binds had the same window before 768639dd, and the old wait for
other boxes did not cover it. Two fixes were weighed and not built: compare what Docker mounted
with what co:op checked before any service starts (one helper container per start, and the
comparison must hold across the VM on macOS), or refuse a member's services while a box is open on
a folder above it (stops working at the monorepo root). Task
2026-11-27-check-the-workspace-volume-mounted-the-workspace has the decision.

Locks (`service_start_locks.go`). Every start of a Compose project takes that project's start lock
(`forkspace.LockServiceStart`), on every host, so two starts of one stack never overlap whatever each
decided; a join takes its shared side (`lockServiceJoin`). A start decides once, when it begins
(`beginServiceStart`, `serviceStartsNeedBarrier`: not Docker, not APFS/ext4/xfs, no BPF LSM, or a daemon
whose cgroups fail `filesystemCgroups`), whether it also needs the workspace barrier, and carries that
decision and its holds in its context (`serviceStartLocks`); nothing later asks the host again. With the
barrier it takes the workspace's `LockServiceLaunch` exclusively first (filesystem identity, so moves
keep it; the wait for running boxes and its narration as before), from validation through Docker
opening mounts. When `prepareServiceFilesystemStart` falls back to mount-based protection in a start
without the barrier (cgroups, a volume profile or the controller fail), it returns
`errServiceStartNeedsBarrier` before any mount is opened, and `runServiceStart` escalates: it lets go
of the start lock, waits for the workspace lock with the box's narration (an editor session hears of
it and drains its own parked boxes), takes the start lock again and runs the start from the beginning,
validation and the writer inventory included. Lock order is workspace lock, then start lock, then
project lock; nobody waits for the workspace lock while holding a start lock, and a box takes its
lifetime shared hold only after its services started. `coop up` (`ComposeStart`) holds the barrier, when
it needs one, from before its review; it takes the start lock only in `Up`, and an approval it saves
knows whether this start holds the workspace lock. Every box still holds the shared side of its
workspace's lock and of the project lock (`LockProjectLaunch`, a file of its own) for its life,
whichever the host: approval changes (`lockApprovalTransition`, the main checkout's first anchor under
the project lock, and a fork's first anchor, which takes the fork's workspace lock itself unless this
start holds it) still wait for every box they affect. Start locks are per project, so the sweep removes
one nobody holds after a day.

Already-running Compose sidecars, where the barrier holds: before every new start, `RunningWritableBindSourcesByLabels` inspects all live Compose containers
on the same frozen daemon as the eventual `compose up`, even if the operator changes Docker context,
and refuses any writable bind overlapping this repository. It inspects every Compose container on the
host, any project's, since a container started from another checkout or by hand can bind this one. A
container removed between its listing and its inspect (Docker then fails the inspect, and the batch
lacks its record) counts as gone only when the same listing, run again, no longer shows it, as
`MountSourcesByLabel` proves a box gone; a re-listing that fails or still shows it fails closed. `coop down` or stopping the container
is the operator's recovery step; co:op does not kill it during a start. Live source contents remain
live; neither the snapshot nor barrier freezes ordinary file edits. A source nested beneath a
writable service bind is refused even if the nested bind is read-only, because a restart reopens it.
Repository binds reject SELinux relabel and propagation options, including on otherwise read-only
mounts. Every start requires selected services' bind sources and their dependencies to exist;
`services.require_real_files` must be regular files. `checkServiceBindSources` runs before review
and at the shared pinned-start boundary, including both filtered preparation and final start. It
returns every missing source at once as `*ServiceFilesMissing`, by service and repository path, from a
stat alone. A filtered launch asks it earlier too (`checkServiceFilesExist`), before image selection
and any published port, and an editor session asks it in `EditorBoxReadiness`. A read-only session's
validation still refuses a missing read-only source first, in its own words (`checkVolume`).
Default starts skip inactive profiles. Explicit service selection still checks dependencies.
The launch plan can omit an inactive optional dependency. Approval still walks the complete
graph. On Apple a started dependency can have a health probe in flight while a sibling
starts. Only healthy edges wait for that result before launch. Final readiness still checks
all selected services. Probe cancellation must leave the service proxies alive for the box.
A restart edge tracks the dependency's VM identity even if a replacement reuses its IP.
Inspection and teardown still tolerate missing sources, and a source spelled where a start cannot
mount it; a subpath mount never creates its source.
Without the barrier,
`refuseRunningServiceWriters` asks nothing: a writable sidecar is no worse than a box, and refusing
there refused every second session of a project with a writable bind. Explicit long-form `type: bind` sources are host
paths even when spelled as bare relative names; validation, nested-bind checks, and secret
shadowing all use that classification.

## Sidecars get the box's secret shadowing

`CopyForkServiceFiles` runs only at the CLI's new-clone boundaries, before generation publication.
It copies present requested regular files and their directly bound regular siblings; existing
clone files win. Raw no-follow rooted opens reject symlink traversal, exclusive destination
creation avoids replacement, and local Git excludes keep new copies out of commits. New directories
retain the parent's group/other permissions through pinned handles after all sibling files are
copied, with owner write retained so fork removal works. File permissions are copied unchanged.
Invalid Compose skips sibling discovery so a fork can repair it; explicit requested files still
copy. Missing parent files are skipped; launch names missing binds. This copies no approval and changes no
shadowing decision. Session/controller snapshot construction does not use this copy path.

A validated bind may still hand a sidecar the raw repo: Compose resolves `../:/repo` on the host,
so every `.env`, key, and `.coopignore`'d path the box only sees as a decoy arrives in the sidecar
verbatim. `serviceShadowOverride` (`internal/box/serviceshadow.go`) runs the primary decision
(`NewShadowDecider`) over each bind's resolved source and writes a second override beside the
frozen snapshot: a read-only decoy (empty file, or empty dir for a secret directory, pruned whole)
at `<target>/<rel>` for every shadowed descendant of a directory bind, and a decoy at the bind's
own target when the resolved source is itself a secret — symlink aliases (`./alias -> .env`) are
resolved first. Compose merges `volumes` by container target, so the override wins over the base
entry. `snapshotComposeArgs` appends it to EVERY compose invocation (start, port discovery,
teardown), so the project definition never differs between them. Sources that do not exist yet,
named volumes, tmpfs, and public files are untouched.

On a disk that ignores letter case (a Mac's), a hidden file or `.coopignore` inside a folder bind
also gets a copy of its decoy at every other spelling of its name (`.ENV`, `.COOPIGNORE`), as the
box's mounts do: Linux keeps one entry per folder but one per file name, so a service opening
`.ENV` would otherwise reach the real file through the bind. A folder needs no copies, and a bind
whose own target is the secret needs none (no other spelling reaches the host through it). Covers
stop at `serviceCoverLimit` per service; a name past it, or too long (`otherSpellings`), comes back
as `uncovered`. A box launch has already refused those for the same repository; `coop up` refuses
them too unless `COOP_ALLOW_CASE_EXPOSED_SECRETS` is set. A
`.coopignore`'s copies share one policy snapshot. Measured on OrbStack 2026-10-19: without the
copies a service read the real `.env` as `.ENV` and appended to `.coopignore` as `.COOPIGNORE`;
with them both read the decoy or failed read-only.

The shared decision checks ancestor prefixes as well as the leaf. A direct bind
of `private/notes.txt` or a directory below `private/` remains hidden when that
parent matches a rule, even though the leaf name is ordinary or allowed. This
matches primary mount/build pruning; resolved service symlink sources use the
same rule. `TestRuntimeComposeHiddenAncestors` verifies real direct-file,
directory and alias decoys plus public sibling writeback using synthetic files.

Sidecar binds get the box's secret shadowing (`serviceShadowPlan` → decoys over every hidden
source). Secret-file exemptions are a human approval of individual read-only files in the exact Compose bytes, relative file
path, and repository identity (`serviceapproval.go`/`serviceanchor.go`). The same approval covers a Git-ignored folder
co:op cannot read that a service's own volume names, read-only or writable, while the name leads to the folder the
person saw (`folderIdentity`). A public
`.coop-service-approval` marker is validated against a private hard link in host state, so copying
the marker or Compose file to another checkout does not copy authority. Old content-only approvals
fail closed. `coop up` at a TTY asks; box auto-up never asks, it warns through `ui.Warn` and keeps
the decoys (NOT through the writer it hands compose — a box start points that at a buffer read
only on failure, so a notice written there is discarded). Decoy SOURCES live in `<state>/decoys` (`serviceDecoyPaths`), never in the per-start
snapshot dir: `up -d` outlives the command, and a bind whose source coop deleted resolves to
whatever the runtime invents on the next restart. The primary box's decoy is a temp file on
purpose — that container dies inside the same `box.Run`. `.coopignore` policy mounts also use
durable content-addressed files under `<state>/policies`, not the mutable checkout paths. Any
Compose edit voids approval. The approval also lists the exact repo-relative PATHS it
covered (`keepDecoysOutside`): a secret appearing later under an approved read-only directory bind keeps its
decoy, because the human never saw it. A secret-named directory stays hidden as a whole, and any
secret reachable through a writable bind cannot be approved. `project.Services.RequireRealFiles` is a REQUEST, never a
grant — it is committed and agent-writable, so it only labels the prompt (`ReviewFile.Requested`),
and unrequested/new files sort to the top where a human cannot miss them. `lastApprovalFor` scans
the same repository anchor and Compose path so "new since your last yes" survives a Compose edit.
It reads version 5 approvals only; a version 4 approval labels nothing and grants nothing.
That same scan is why an approval of an older Compose digest stays while its workspace exists. Fork
rm and merge retire a fork's approvals (`retireForkServiceApprovals`); the daily pass
(`SweepGoneServiceApprovals`, from `reapTemp`) removes any other approval whose `workspace`
`forkspace.ProjectGone` calls gone, once nobody approved it for 30 days. The private anchor and
case-exposure records of such a workspace stay.

External or custom-named volumes are a separate, mandatory capability in the same scoped record:
the terminal review names actual Docker volume names, aggregate RO/RW access, consumers, selected
daemon, and existing backing location. The grant binds endpoint, daemon ID, and plain-local volume
object identity. Unsupported driver/options refuse; an absent custom-named volume is created as
default local storage only after Yes and reinspection. A No
stops before Compose; secret-file No keeps decoys instead. Even a saved volume approval cannot be
used by automatic, filtered, or nonterminal starts. Ordinary project-prefixed named volumes need
no grant. `ReviewServiceStart` and `ComposeStart.Up` keep review and launch on the same bytes;
filtered service digests are checked against their frozen launch snapshot too.

An approved host-data consumer also runs by its local Docker `sha256:` image ID, not the mutable
tag in Compose. The v5 host approval stores pins only for services actually receiving real secret
files, outside volumes or an approved folder co:op cannot read. Terminal review inspects the selected frozen daemon and may pull an
uncached image through the private registry-auth client; an unattended start never pulls to renew that
approval. It does pull the missing image of a protected service (`pullServiceImage`), and a failed
pull is services that did not start, not a refusal. A private
`image`/`pull_policy: never` override is applied at ordinary and both filtered start stages, after
checking the ID still exists on that daemon. Missing IDs refuse before container creation. A moved
local tag asks for fresh consent; renewing one capability cannot carry the other to new code.
Older unpinned approvals fail closed, while ordinary services keep the Compose tag's normal updates.

Networks: the development Compose project keeps its canonical-workspace identity. A logical loop
adds a hashed run owner to its project and port scope, so its network, volumes, and loopback ports
are private but stable across that run's iterations. `StopSessionServices` removes containers by
ownership label AND the project's unused networks (`RemoveProjectNetworks`); `ReapOrphanNetworks`
(hooked into the orphan box sweep, once per process) removes unused networks of any project named
like coop's (`^coop-…-<8hex>$`) — never a human's compose project. "Unused" counts stopped
containers as users (`ps -a --filter network=`), because they reconnect on the next start, and
created ones that never started (`compose up --no-start`, as a filtered or protected start
prepares): Docker gives a container its network's id only when it starts, so
`ContainerIDsOnNetwork` filters by the network's name as well (two filters on one key match either).
By id alone, one fork's start removed a sibling's just-prepared network (measured on Docker 29.8 /
Compose 5.5, 2026-11-05; `TestRuntimeComposeTwoWorkspacesStartTheirServicesTogether`).

## Changelog

- 2026-12-29 — an approved folder co:op cannot read goes to a service like an outside volume: named in the approval, image pinned, mounted from the workspace volume.
- 2026-12-28 — a box launch's `up -d --wait` stops at `serviceReadyLimit` (15 minutes, `upAndWait`); `coop up`
  has no limit. Trap: Compose 5.5.0 sometimes exits 0 when `--wait-timeout` ends the wait of a start
  that names services, so a start that took that long also checks that every one got ready. A service whose
  dependency held it back for the whole limit stays `created`, which counts as not ready.
- 2026-12-28 — a start of a protected service pulls its missing image (`pullServiceImage`), which the card denied.
- 2026-12-25 — Docker subpath tests use a disposable labelled volume for the canary. An absolute macOS temporary path can be absent inside the daemon VM, hiding the reason for refusal.

- 2026-12-25 — Keep subdirectories and existing private shares during Compose upgrades.

- 2026-12-25 — Checked bind projection against composeSourceSnapshot.

- 2026-12-24 — Bind session joins and prepared starts to the checkout directory.
- 2026-12-14 — verified optional profiles, health ordering and restart edges on both engines.
- 2026-12-14 — the daily pass removes service approvals of workspaces gone for 30 days (task
  2026-12-14-stop-writing-empty-hidden-files-records-and-reti).
- 2026-12-13 — a missing bind source is a typed refusal listing every file, asked before a filtered
  launch touches Docker (task 2026-12-13-surface-missing-service-files-before-the-first-f).
- 2026-12-11 — names `ComposeStart.Up`, the start `coop up` runs; `UpServicesReviewed`, which only
  tests called, moved into a test file (task 2026-10-15-add-a-dead-code-check-and-a-tagged-staticcheck-p).
- 2026-11-28 — wrote down the unchecked moment between co:op's look at the workspace root and
  Docker's first mount of the `coop-workspace` volume; the owner chose to leave it (task
  2026-11-27-check-the-workspace-volume-mounted-the-workspace).
- 2026-11-27 — a bind that reaches the workspace through a link to it validated, then was refused when
  the snapshot was built: by `coop up` after its review, and by `DownServicesFile`, which `coop down`
  survived only through its stop by label (task 2026-11-27-service-binds-spelled-through-another-alias-of-t).
  A start now refuses it first and names the spelling, and the inspect snapshot leaves it out. The
  refusal is not in `validateComposeData`: its callers spell the root their own way
  (`CopyForkServiceFiles` resolves the parent first), and fork copying reads such a bind
  (`TestForkServiceFilesAbsoluteSiblingThroughParentAlias`). Swept the snapshot's callers: starts and
  `stackRunning` strict, `SessionServicePorts`, `discoverObservedServicePorts` and `DownServicesFile`
  tolerant. A missing source was already named before Compose ran; its tests had been dropped and
  `TestAMissingBindSourceIsNamedBeforeComposeRuns` pins it again. The first paragraph no longer says
  the snapshot disables bind directory creation, which stopped with the subpaths. Unit tests only,
  nothing run against a real Docker.
- 2026-11-27 — a daemon that does not answer the protection question (`dockerProtections`) is
  remembered as without protection for ten seconds, then asked again; before, every two-second
  readiness check waited up to ten seconds on it. A daemon's own answer is still kept for the
  life of the process.
- 2026-11-27 — repository binds became subpaths of a per-project `coop-workspace` volume, and a start
  waits only for another start of its Compose project where kernel filesystem protection can run
  (task 2026-11-27-boxes-in-one-checkout-never-wait-for-each-other). Swept the readers of `type:
  bind`: the writer inventory reads volume subpaths, teardown removes the volume, `coop down`'s volume
  list skips it, shadow overrides still win by target (checked with real `compose config`), the
  filesystem admission's control mount stays a bind. Box-lifetime locks stay for approvals.
  A start that falls back from kernel protection escalates to the workspace barrier and starts again
  (`TestAStartThatFallsBackFromKernelProtectionWaitsForTheBoxes`, mutation-checked). After review:
  subpaths are lexical (no link read at snapshot time), outside sources refused, the barrier decision
  is made once per start and carried in its context, every start takes its start lock, escalation
  releases the start lock while it waits.
- 2026-11-19 — a failed start keeps the failed services' names and last output (`FailedServices`) before cleanup removes protected containers.
- 2026-11-06 — a container removed mid-inventory failed every start with "container mount inventory
  is incomplete" on a busy host (task 2026-11-06-keep-busy-host-docker-inventories-from-failing-r);
  `BindMountsByLabels` now proves it gone by listing again, in both its inspect paths. Verified with
  `TestBindInventorySkipsAContainerRemovedBeforeItsInspect`.
- 2026-11-05: network sweeps count created, never-started containers as users, by network name;
  the id alone missed them and a fork's start removed the network a sibling had just prepared.
- 2026-11-05: the project lock is its own file (`.project-launch.lock`), so the main checkout's
  workspace lock no longer doubles as it and the main checkout's `coop up` stops waiting for fork
  loops. Swept every lock caller: approval transitions take both locks, the first service anchor
  takes the project lock, fork approval snapshots keep the main checkout's shared side.
- 2026-11-05: added creation-only required-file copying and start-only bind existence checks;
  verified all three pinned-start callers, review, teardown and private Compose snapshot handling.
- 2026-11-04: `lastApprovalFor` no longer reads version 4 service approvals (task 2026-11-04-drop-the-old-host-state-readers).
- 2026-11-04: removed `ServiceStartReview.CaseExposed`, which nothing called; `coop up` refuses
  these names through `serviceShadowPlan`'s callers.
- 2026-10-19: services get covers for every letter-case spelling of hidden files and `.coopignore`
  on a case-insensitive disk; `coop up` refuses names it cannot cover (task
  2026-10-18-cover-every-letter-case-spelling-of-hidden-files).
- 2026-09-23: verified exact-image approval and private start override against service review,
  automatic and filtered start paths; only elevated consumers are pinned, and v4 grants fail closed.
- 2026-11-05: service starts and session joins are keyed by the starting workspace, not the parent
  project; a fork box also holds its workspace's lock. Four emisar forks had starved each other for
  hours, each start waiting for every sibling's box. Swept every lock caller: starts, joins, editor
  readiness and the mount window moved to the workspace key; approval transitions stay project-wide.
- 2026-09-23: repository-anchored secret and external-volume approvals, terminal-only volume
  authority, immutable review/start bytes, live writable-sidecar quiescence, nested bind denial,
  durable policy sources, and inode-keyed service launch locks. Swept the service start paths and
  import DAG; focused regressions cover copied markers, scope, denial, and replacement.
- 2026-09-23: swept Compose start/config paths, saved grants, secret shadows, and terminal review;
  bound Compose to a proxy-free client/daemon, inspected volume objects, denied writable/directory
  secret grants and case-aliased writer paths, and revalidated filtered final starts. No remaining
  sibling path was found in the scoped start surface.
- 2026-09-15: added logical-run Compose/port ownership and the shared/exclusive mount-launch
  barrier; development keeps its historical project and live source mounts.
- 2026-09-13: partial and skipped starts now expose only exact-owned observed running service
  bindings on the selected network while retaining the original Compose failure; skipped discovery
  is bounded and strict.
- 2026-09-13: fixed direct descendant queries that missed hidden ancestor directories;
  native Compose fixtures reproduced the exposure before and mutation denial after.
- 2026-09-07: repo-side `services.require_real_files` request labels the approval prompt.
- 2026-09-06: session teardown removes unused project networks; orphan coop networks swept.
- 2026-09-07: hidden-file notice moved off the compose writer onto ui.Warn.
- 2026-09-07: sidecar decoy sources moved to `<state>/decoys` so they outlive `compose up -d`.
- 2026-09-06: content-keyed service secret approval (`coop up` prompt) added as the exemption to sidecar shadowing; scoped to the exact approved paths.
- 2026-09-06 — sidecars start only when no other box is running in the project (`LiveBoxes`, `internal/box/services.go`; `box.Run` skips the start, `coop up` refuses): closes the bind-source replacement race without changing live binds (human decision, task resolve-sidecar-bind-identity-without-losing-liv).
- 2026-09-06 — sidecar secret shadowing: the generated shadow override projects the primary decoys into repo binds (release-audit follow-up; real-Compose merge verified by `TestRuntimeComposeShadowsRepoSecretsIntoSidecars`).

- 2026-09-05 — release-audit regressions established interpolation, encoded-scalar, implicit-port,
  source-replacement and in-workspace temporary-directory failures; added the validated snapshot
  boundary and runtime Compose configuration proof.
