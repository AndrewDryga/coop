---
name: one-upgrade-for-old-state
description: co:op reads one version of each on-disk format and refuses any other in plain words; only the session store on workers converts the version before it, checked with coop sessions check before a swap
scope: architecture
sources: [internal/session/records.go, internal/session/schema.go, internal/session/check.go, internal/session/operation_result.go, internal/workerconnector/journal.go, internal/workerconnector/event_streams.go, internal/workerconnector/create_origins.go, internal/cli/session_cmd.go, docs/session-api.md, CHANGELOG.md, MIGRATING.md]
check: none
updated: 2026-12-20
---

# Read one version of each on-disk format; convert only the session store

A record co:op keeps on disk has a `version`, and the code reads exactly the current one. Any other
version is refused with a message that names the file and the version found. The file is left as
it is: never ignored, reset, guessed at or rewritten.

Do not add a reader for an older version, a check that recognizes an older shape, or a message
that names the build that could convert it. When a format changes, bump its version and change the
one reader. A person with older state removes it or starts fresh; MIGRATING.md says so for the
release that changed it.

The session store on workers is the one exception. A worker's `session.sqlite` and the records
beside it outlive a build swap and cannot be started fresh, so the build that changes the schema
converts the version before it, and refuses anything older by its schema number.

**Why:** on 2026-12-20, before the next major release, the owner chose to drop every reader and
by-name refusal of older state: no backwards compatibility is needed, and the refusals had grown
to about thirty messages and several hundred lines that only described builds nobody runs. The
session exception stands because on 2026-09-28 a worker upgrade converted a Ryker worker's store
when it opened it, the old build refused the newer schema, and the worker had no way back.

**How to apply:**
- Give every new durable format a `version` from its first write, and check it on every read.
- The refusal is one plain sentence: what the file is, where it is, the version found and the
  version this build reads. It names no older build and no release.
- A version check that also guards a current case stays. Remove only what serves state that no
  current build writes.
- Session store only: before you swap a worker's coop, run `coop sessions check` with the NEW
  build while the service is stopped. It writes nothing. Exit 0 means the build uses the data as it
  is, 3 means it will convert it (back up the stopped state root to keep a way back), 4 means it
  refuses it, and 1 means the check could not finish. See docs/session-api.md.
- Session store only: a schema change bumps `SchemaVersion`, converts the version before it,
  raises `OldestSchemaVersion` to that version, and updates `coop sessions check`, CHANGELOG.md and
  MIGRATING.md in the same commit. Name the waypoint by schema number, not by release: Ryker
  deploys untagged builds that follow main.
- Do not remove a session or worker-connector reader without the owner's word that every known
  store is past it. Ryker's inventory names the stores.

## Changelog
- 2026-12-20 — rewritten on the owner's decision before the major release: one version per format,
  plain refusals, no older build named. The waypoint table and `TestOneUpgradeWaypoints` are gone
  with the readers they tracked; `check:` is `none`, since no command can tell an old-format reader
  from a current one. The session store keeps its one conversion step (task
  2026-12-20-legacy-state-the-no-old-formats-policy-drop-the). Earlier history is in Git.
- 2026-10-15 — created from the owner's audit decision 3: read old state for one upgrade step,
  then refuse it by the state version that converts it.
