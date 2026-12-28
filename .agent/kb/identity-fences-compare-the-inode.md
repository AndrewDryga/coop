---
name: identity-fences-compare-the-inode
description: inode and timestamp reuse is real; durable fork and network roots use private hardlink anchors, while tasks and destructive plans combine logical identity, semantic checks and live pins
subsystem: security
sources: [internal/fsidentity/ancestor.go, internal/fsidentity/anchor.go, internal/fsidentity/link_unix.go, internal/forkspace/generation.go, internal/networkstate/project_anchor.go, internal/networkstate/authority.go, internal/box/serviceanchor.go, internal/box/authority_mounts.go, internal/tasks/identity.go, internal/tasks/completion.go, internal/sessionsvc/workspace.go, internal/sessionsvc/service.go, internal/device_fence_test.go, internal/box/filesystem_snapshot.go, internal/box/filesystem_walk.go, internal/box/filesystem_probe.go, internal/box/hidden_files.go]
updated: 2026-12-28
---

co:op often needs to answer “is this still the object I authorized?” Linux overlayfs disproved the
old shortcut: in Cloud Shell, deleting and immediately recreating a directory reused its device,
inode, birth time, ctime, mtime, mount ID and link count. Neither another allocator field nor a
newer timestamp is durable identity.

Use the boundary's real authority instead of one universal tuple:

- **Fork generations, project network approvals, and service-file grants survive process restarts and authorize future
  sandbox access.** They use `fsidentity.Binding`: a `0600` marker inside the protected root is a
  hard link to a randomly named file in co:op's owner-private state. Validation opens both names
  without following links and requires the expected body, owner, mode, exactly two links and
  `os.SameFile`. The private link keeps that file inode allocated; copying the marker bytes cannot
  recreate the link. A missing, replaced or third-linked marker fails closed.
- **Canonical tasks use logical identity.** Random QueueID and TaskID values travel through owner,
  assignment, projection, candidate and land records. The folder inode remains a useful
  replacement signal, not standalone authority; ordinary recreation gets a new TaskID even if the
  allocator immediately reuses its inode. Mutations also hold the task authority lock and use
  rooted or pinned handles. Completion fingerprints add ctime, a complete tree digest and receipt
  state.
- **Remote-session discard plans are semantic snapshots.** They bind the session revision and
  anchored fork generation/reservation, then compare branch, HEAD, status, dirty/unmerged consent
  and a live pinned directory immediately before staging deletion. Their recorded inode is one
  stale-plan signal, not the proof by itself. Cleanup can replay either exact crash prefix after
  the workspace is gone: generation still present/reservation gone, or generation gone/reservation
  still present. A replacement of either record is still stale, never cleanup permission.
- **Live locks and scans may compare inode metadata.** A held file descriptor prevents that open
  inode from being recycled while a lock-name recheck runs. Storage hardlink accounting compares
  device+inode only during one live walk. The editor checks directory and child devices against
  its in-memory APFS inventory while the root stays open. Reopening starts with a full walk.

The hardlink marker creates one extra sandbox boundary. A box may mount the exact anchored project,
but not a source path below it: an existing writable box can swap that path after host validation
and before the runtime resolves the bind, even when the resulting mount is read-only. It may not
mount a writable ancestor that could rename the project and transplant the marker, and it may never
see any ancestor or descendant of the private anchor state—even read-only. Named volumes are
inspected for the same relationships; opaque inherited volumes and custom volume drivers are
refused. Prospective network, fork, execution-registry and launch-lock paths are protected before
they exist. Filtered launches repeat the mount proof under their launch lock immediately before
creating the agent. The generated run files and run-private task volume are the only explicit
allowlist.

A launch can have dozens of overlapping mount checks. Check binds against private
roots in one pass. Inspect daemon volumes independently. Compare writable
sources after those inspections with a fresh set of observations, then
recheck the original bind decisions. Keep raw parents separate from resolved names.
Resolve each source again and check every observed identity and missing path
before accepting the plan. An ordinary in-place edit keeps its identity.
Never carry observations across launches or share them between an allowlist
and the source it checks.

Marker and private anchor must be on one filesystem with hardlink support. Failure is actionable
and has no timestamp fallback. The markers are exact Git exclusions, but a manual `git clean -x`
can still remove them: network access then needs a fresh `coop approve`; a damaged fork remains
non-authoritative and may need deliberate removal. co:op's own checkpoint restore preserves the fork
marker.

Publication ordering is part of the identity contract. `fsidentity.Create` writes and syncs the
private anchor file before linking the public marker to it. No directory is synced: the owner
decided that directory fsyncs guard only power loss, outside coop's threat model (462c87be; see
fork-lifecycle-state-file). A fork generation record publishes with one no-replace link of a synced
temporary file. Once that link succeeds the record is visible, so a later failure (removing the
temporary name) still keeps the anchor and workspace for retry. Retirement removes the anchor
before unlinking its record; session rollback and discard likewise retire exact generation
authority before deleting the workspace, and accept only exact prefix-completed retries.

Each record is read at one version. A network approval of any other version is refused on every
read (`networkstate` `approval`); it never grants. A fork generation record that is not version 3 or
4 is refused on every read and left as it is: the fork is neither unbound nor free. Ordinary forks
require no reservation; a reservation of another version keeps its fork name blocked and is
refused. A network review reuses an intact binding
without interrupting boxes; creating, replacing, or moving one re-reads policy while holding the
exclusive cross-box launch lock. Commit reuses only the reviewed exact binding.

Device numbers remain diagnostic and are not compared across reboots. The one persisted record
that keys by device, the hidden-file record (`hidden_files.go`: what launches hid, by device and
inode, so a secret a box moved stays hidden), also stores the repository root's device when it is
written; a load re-anchors the files recorded on that device to the root's live one, so a reboot
cannot show a moved secret. A file recorded on another filesystem mounted inside keeps its own device:
matching by inode alone could hide an unrelated file there.
`TestIdentityFencesNeverCompareTheDevice` guards that rule. This design does not claim protection
from a malicious process already running as the host user: that actor can alter co:op's owner-private
records directly. The relevant attacker is repository/model code confined to the box.

## Changelog

- 2026-12-28 — Documented the lifetime of the editor's APFS mount checks.
- 2026-12-24 — Bound duplicate path lookups during the final writable source comparison.
- 2026-12-20 — records paragraph: generation records, reservations and network approvals are
  refused by version in plain words, with no older build named. Verified against
  internal/forkspace/generation.go, internal/forkspace/reservation.go and
  internal/networkstate/authority.go.
- 2026-11-17 — the hidden-file record stores the root's device and re-anchors entries recorded on it
  at load (task 2026-11-17-keep-a-moved-hidden-file-hidden-after-the-host-r); its one comparison is in
  the fence test's table. Verified against internal/box/hidden_files.go.
- 2026-11-17 — publication paragraph: no directory is synced, and a generation record linked
  before its temporary name's removal failed keeps its anchor (task
  2026-11-17-keep-a-fork-generation-s-anchor-when-its-record). Verified against
  internal/fsidentity/anchor.go and internal/forkspace/generation.go.
- 2026-11-17 — old network approvals are refused on read, not loaded for the UI (audit NS-9).
  Verified against internal/networkstate/authority.go.
- 2026-11-04 — the v1/v2 generation record migration is retired; they are refused by name (task
  2026-11-04-drop-the-old-fork-and-task-record-readers). Verified against internal/forkspace/generation.go.
- 2026-11-01 — moved the unchanged live-device boundary into the parallel inventory and updated
  its exact expression in the fence check; no persisted device comparison was added.
- 2026-11-01 — filesystem admission compares live devices to reject nested filesystems during
  one inventory. Probe recovery treats the recorded inode only as a replacement warning and
  validates bounded known inert contents through a pinned directory before nonrecursive cleanup;
  it never compares a persisted device number. Both boundaries are covered by the fence test.
- 2026-10-19 — forkspace's sameDisk (the one-disk check before a fork's hard-linked anchor) compares
  two live devices at once; listed in deviceComparisons as not an identity fence.
- 2026-09-27 — checked fork generation migration and session startup; removed reserved-session
  legacy generation adoption while retaining ordinary stopped-fork migration.
- 2026-09-23 — included service approval's third hardlink authority and the exact-reservation
  exception for stopped legacy remote-session migration. Moved empty-policy network checkouts
  keep a pending review barrier rather than silently resolving to the default posture.
- 2026-09-23 — reproduced complete allocator-metadata reuse on Linux overlayfs; replaced the
  rejected birth-time design with private hardlink anchors for durable fork/network roots, retained
  logical/semantic/live-pin authority for tasks and session plans, added the prospective/revalidated
  mount boundary, and made publication, transition and cleanup crash-replay ordering explicit.
- 2026-09-18 — created after removing reboot-unstable device comparisons from persisted fences.
