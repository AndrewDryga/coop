---
name: worker-storage-accounting
description: the worker measures allocated blocks and charges a hardlinked baseline once, stages a discard by renaming before deleting, and closes allocation on used-byte watermarks with a free-byte reserve underneath
subsystem: worker
sources: [internal/forkspace/usage.go, internal/forkspace/quota_linux.go, internal/forkspace/state_root.go, internal/forkspace/immutable_primary.go, internal/sessionsvc/primary_snapshot.go, internal/forkspace/discard_stage.go, internal/sessionsvc/storage.go, internal/sessionsvc/companion_snapshot_gc.go, internal/sessionsvc/companion_gc.go, internal/workerconnector/job_source_reuse.go, internal/workerconnector/job_incremental_checkout.go, internal/sessionsvc/checkpoint_storage.go, internal/sessionsvc/workspace.go, internal/workerproto/storage.go, internal/workerconnector/storage.go, docs/session-api.md]
updated: 2026-12-01
---

A worker accounts for its own disk so a control plane can bound workspace growth. Several details are not obvious from the code.

**Reclaimable bytes exclude unverified file extents.** The worker charges multiply-linked
inodes once in `baseline_shared_bytes`. Writable jobs can clone verified pinned payloads
using APFS file clones or Linux FICLONE. These files have separate inodes, and edits allocate
private blocks. A metadata scan cannot identify their exclusive extents. The local inventory
puts the regular-file charge for those workspaces in `unverified_extent_bytes` and marks
the measurement unknown. Protected budgets and concurrent-fork estimates use the conservative
allocated charge. Advertised disposable bytes omit unverified extents, including during staged
removal. Admission checks the volume's actual free space, and a fresh measurement after removal
shows the space available. Storage accounting reads file metadata only.

**A discard renames before it deletes.** `forkspace.StageWorkspaceDiscardLocked` moves the proven
inode into `<repo>-forks/.discarding/<name>.<16 hex>` — one atomic same-filesystem rename — before
anything is removed. Deleting in place was not resumable: a crash partway through left a directory
that still occupied the fork's name but had no `.git`, so every later plan refused it and its bytes
were stranded for good. After the rename the fork name is free and the remains are unambiguously
coop's garbage that `PurgeStagedDiscards` finishes without rebuilding the original Git cleanliness
proof. A surviving primary receipt must still have a supported format and the same directory;
unknown newer data is retained and reported. The staging
directory is a SIBLING of the fork workspaces rather than a child of `.coop` so the accounting can
measure control state and mid-removal garbage as two separate trees. No discard reports success
until `confirmSessionWorkspaceRemoved` sees the bytes gone.

**The watermarks and the reserve measure different things.** `high_watermark_bytes` and
`low_watermark_bytes` are USED-byte levels; `reserve_bytes` is a FREE-byte floor. Allocation closes
at or above the high one and reopens only at or below the low one, so reclaiming a single workspace
cannot flap the gate. The defaults track the reserve (close under one reserve free, reopen at two)
rather than a "percent full" line on purpose: a worker does not own the whole volume, and refusing
every session because unrelated host data fills the disk is not this policy's job. An unreadable
statfs fails OPEN — turning a monitoring failure into a fleet outage is worse than missing one
refusal — and publishes no storage object at all. Checkpoint capture and restore are stricter:
their separate pressure guard requires readable free-space measurements for both state and
workspace volumes, reserves the known incoming copies, and cancels growing work at the reserve.
This is not a filesystem quota. Restore recovery allocates new custody too, so it waits for space
while retaining its exact body and execution fence; cleanup remains possible inside the reserve.

**A Btrfs subvolume quota can be smaller than statfs reports.** Linux identifies the containing
subvolume with read-only `FS_INFO` and `INO_LOOKUP` ioctls, then reads its direct qgroup's sysfs
counters. `MeasureFilesystem` constrains capacity and free bytes by each enabled referenced or
exclusive limit, including pending data/metadata reservations, without losing physical disk
pressure. The syscall and sysfs interfaces work without privileges; no privileged tree search or
provider-specific snapshot is required. An absent direct qgroup adds no limit; malformed or
unreadable constrained counters return an error rather than the backing disk's larger free count.
It does not infer ancestor qgroup relationships: a deployment relying on this measurement sets a
direct quota on the worker's containing subvolume. On OrbStack, use Docker's overlay2 driver:
Docker's Btrfs driver creates separate child subvolumes whose writable layers escape that direct
machine quota. The live migration proof exercised both layer and named-volume ENOSPC paths.

**Unknown is never zero.** An unreadable subtree, an unattributable directory, or a scan past its
bounds sets `Usage.Unknown`, which becomes `totals.unknown` and publishes
`storage.unattributed_bytes` as `null`. An unbound generation is protected even when old and clean:
the session row may be in another store, or `ensureSessionWorkspaceForJobContext` may have written the
workspace before its create transaction. Maintenance only purges workspaces already staged by an
authorized discard; it does not infer ownership from absence in this store.

**Closed sessions release clean companion copies independently of the primary.** A retained dirty
or unmerged primary no longer pins every reproducible companion history. Maintenance examines a
bounded, rotating number of companions under the session runtime lock, requiring the exact closed
owner, pinned job binding, original directory identity, independent Git metadata and clean pinned
contents. Open, running, queued, quarantined and incompletely cleaned runtimes keep their copies. They are excluded before
spending the companion budget, with eligibility checked again under the runtime lock: a
protected historical session must not starve eligible copies or generate a refusal every pass.
It writes a versioned store-bound receipt, atomically renames into private `companion-discards`,
and durably marks that rename before removal. Recovery pins that staging directory and inode;
it never readopts the original path after deletion began. Unknown or replaced stages stay protected
and their bytes are conservatively counted as companion storage. Session history and bindings stay.

The same bounded maintenance pass runs before a new allocation at the low watermark or within
twice the reserve, outside allocation locks. It invalidates measured totals after any successful
reclamation, including when a later inventory fails. Git checks honor a 30-second context; removing
one already-proven tree uses filesystem removal and cannot itself be interrupted mid-call.

**Source staging has its own early gate.** Connector staging precedes session admission, so a
new source checks free bytes before grants, downloads and checkout materialization. It waits at
twice the default emergency reserve; an unreadable measurement also waits. Already-verified
staged hits still work. The journal keeps the original command pending with the bounded source
retry schedule and no terminal failure receipt. It resumes automatically after capacity returns.
Fresh receipts have private refs, index and remote authorization. On a warm checkout the connector
links unchanged ordinary files from the previous verified stage before Git writes missing paths.
A link requires the pinned blob bytes and executable mode. Changes to checkout attributes use
Git's full checkout. Transformed and LFS bytes go through the existing verification; matching
complete stages can still share those bytes after verification.

Measure staging writes with `python3 tools/staging-writes.py` on macOS or Linux. The opt-in
1 GiB fixture stages a cold source, resolves the same revision again, advances one small file,
and creates a writable workspace. It reports elapsed time and kernel-accounted bytes written for
each phase. On macOS the counter belongs to an isolated APFS disk image. On Linux it belongs
to the test process and its waited-for children. Use the same host and checkout size on both
revisions. The job reads its own temporary Git remote and needs no provider credentials.

Snapshot reclamation reads bounded rotating ownership records and immediately attempts eligible
entries; it does not recursively measure every cache before deleting the first one. Sealing records
allocated bytes as a warm-cache budget hint. A sweep carries that hint across bounded passes;
it is not a recovered-byte claim. Actual telemetry still deduplicates current inode allocations.
The cursor advances before a slow/held entry, so one entry cannot starve all following cleanup.

Frozen readonly primary payloads use the same cache budget and durable hardlink references as
companions. Their distinct private generation anchors also have link count two; numeric totals
count each anchor once alongside the shared payload, rather than subtracting them as duplicate
repository bytes. Unknown primary markers prevent destructive cleanup even when Git is clean.

Concurrent first creation of private lock files exposed a Darwin openat(O_CREAT) race: a stable
directory returned ENOENT without deletion. `openFileAt` exclusively creates, then opens an existing
file only after EEXIST, preserving no-follow flags and real disappearance errors. State locks,
legacy-record migration locks and local Git excludes share this operation; no retry masks I/O loss.

## Changelog
- 2026-12-01 — verified warm staging and private writable clones with kernel write counters.
- 2026-11-03 — documented quota-aware Linux Btrfs space measurement and the tested overlay2
  requirement for keeping all container writes inside an OrbStack machine quota.
- 2026-11-03 — documented immutable readonly primary payload sharing, private generation-anchor
  accounting and unknown-receipt custody; named the current workspace creation owner and the
  exclusive-create lock operation that avoids Darwin first-creation races.
- 2026-09-27 — removed age-based orphan deletion after checking the create-before-row window;
  unbound generations remain protected for manual recovery.
- 2026-09-27 — distinguished checkpoint allocation/recovery pressure protection from ordinary
  admission monitoring; verified against checkpoint_storage.go and the interrupted-restore tests.
- 2026-09-23 — corrected link-count accounting: directories commonly have `Nlink > 1` because of
  child directories but are still exclusively reclaimable; only multiply-linked non-directories
  enter the shared-inode set.
- 2026-09-11 — `docs/worker.md` folded into `docs/session-api.md` with the `coop sessions connect`
  consolidation; the workspace-storage section lives there now.
- 2026-09-11 — created with the worker-side byte accounting, pressure check and owned-orphan scan.
