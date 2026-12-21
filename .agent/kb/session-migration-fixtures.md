---
name: session-migration-fixtures
description: the session store has no conversion and no historical fixtures; refusal tests set user_version on a current store, and test clocks and IDs are private store state
subsystem: session
sources: [internal/session/migration_test.go, internal/session/check_test.go, internal/session/schema.go, internal/session/store.go, internal/session/compact.go]
updated: 2026-12-20
---

`migrate` in schema.go does two things: it creates `currentSchema` in a database that has none,
and it refuses a database at any other `user_version` than `SchemaVersion`. There is no
conversion step, so there are no frozen historical DDL fixtures. Open, `CheckStore`, the
quiescence read and the usage read all decide by `user_version` alone, so the refusal tests build
an older or newer store with `stoppedStoreAtSchema`: a current store, closed cleanly, with its
`user_version` set. `TestOpenRefusesEveryOlderSchemaAndLeavesTheStoreAlone` proves Open changes no
byte of a refused store.

If a conversion step is ever added, do not build its old fixture through current `Open`,
`migrate` or `currentSchema`: that lets a broken conversion redefine the database it is supposed
to repair. Capture the previous shape as literal DDL owned by the test. The frozen schemas 1 to 26
are in Git history (`internal/session/legacy_schema_test.go` before 2026-12-20).

Production `Open(root)` has no public fixture options. Tests set the private clock and
ID generator only after a real open; compaction retains its private store options.
This does not replace SQLite, fsync, migration or lock behavior with test doubles.

## Changelog
- 2026-12-20 — the schema 26 to 27 conversion and the frozen fixtures are gone; a store at any
  other schema is refused. Earlier history is in Git.
