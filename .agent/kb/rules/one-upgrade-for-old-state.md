---
name: one-upgrade-for-old-state
description: co:op reads one version of each on-disk format and refuses any other in plain words, the session store on workers included; coop sessions check answers for a worker before a swap
scope: architecture
sources: [internal/session/records.go, internal/session/schema.go, internal/session/check.go, internal/session/operation_result.go, internal/workerconnector/journal.go, internal/workerconnector/event_streams.go, internal/workerconnector/create_origins.go, internal/cli/session_cmd.go, docs/session-api.md, CHANGELOG.md, MIGRATING.md]
check: none
updated: 2026-12-20
---

# Read one version of each on-disk format; convert none

A record co:op keeps on disk has a `version`, and the code reads exactly the current one. Any other
version is refused with a message that names the file and the version found. The file is left as
it is: never ignored, reset, guessed at or rewritten.

Do not add a reader for an older version, a check that recognizes an older shape, or a message
that names the build that could convert it. When a format changes, bump its version and change the
one reader. A person with older state removes it or starts fresh; MIGRATING.md says so for the
release that changed it.

The session store on workers follows the same rule: `session.Open` reads `SchemaVersion` and
refuses any other schema, and the worker connector treats a record that does not fit its one
format as damaged. What remains for workers is the check before a swap: a worker's
`session.sqlite` and the records beside it outlive a build swap and cannot be started fresh, so
`coop sessions check` tells an operator whether the new build reads them before it replaces the
old one.

**Why:** on 2026-12-20, before the next major release, the owner chose to drop every reader and
by-name refusal of older state: no backwards compatibility is needed, and the refusals had grown
to about thirty messages and several hundred lines that only described builds nobody runs. The
same day he removed the session store's last conversion (schema 26 to 27), having confirmed that a
schema 27 build had opened every worker store. The check before a swap stays because on 2026-09-28
a worker upgrade converted a Ryker worker's store when it opened it, the old build refused the
newer schema, and the worker had no way back.

**How to apply:**
- Give every new durable format a `version` from its first write, and check it on every read.
- The refusal is one plain sentence: what the file is, where it is, the version found and the
  version this build reads. It names no older build and no release.
- A version check that also guards a current case stays. Remove only what serves state that no
  current build writes.
- Session store only: before you swap a worker's coop, run `coop sessions check` with the NEW
  build while the service is stopped. It writes nothing. Exit 0 means the build uses the data as it
  is, 4 means it refuses it, and 1 means the check could not finish. See docs/session-api.md.
- Session store only: a schema change bumps `SchemaVersion` and edits `currentSchema`, and the
  new build then refuses every existing worker store. Workers cannot start fresh, so ask the owner
  before such a change how the stores get to the new schema, and write the answer in CHANGELOG.md
  and MIGRATING.md in the same commit. Ryker deploys untagged builds that follow main.

## Changelog
- 2026-12-20 — the session exception is gone on the owner's decision: the schema 26 to 27
  conversion, `OldestSchemaVersion`, the `StoreConverts` status and exit 3 of `coop sessions check`
  are removed, and a store older than schema 27 gets the plain refusal. The by-name messages for
  stored sessions (no saved job, a removed mode, no fork ownership proof) became plain validity
  refusals that still quarantine the row. The worker connector reports an event stream with no
  create origin as damaged and no longer moves settled origins out of `create-origins/`. Swept:
  `git grep -n -i -E 'OldestSchema|StoreConverts|errLegacy|29133b0e' -- internal` leaves only
  `errNoPrimarySnapshotReceipt` (sessionsvc/primary_snapshot.go), which was not in this decision.
- 2026-12-20 — rewritten on the owner's decision before the major release: one version per format,
  plain refusals, no older build named. The waypoint table and `TestOneUpgradeWaypoints` are gone
  with the readers they tracked; `check:` is `none`, since no command can tell an old-format reader
  from a current one. The session store keeps its one conversion step (task
  2026-12-20-legacy-state-the-no-old-formats-policy-drop-the). Earlier history is in Git.
- 2026-10-15 — created from the owner's audit decision 3: read old state for one upgrade step,
  then refuse it by the state version that converts it.
