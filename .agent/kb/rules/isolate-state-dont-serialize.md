---
name: isolate-state-dont-serialize
description: "when shared state breaks concurrency, isolate the state; never lock the users of it"
scope: box
sources: [internal/box/profiles.go, internal/box/run.go, internal/box/repo.go, internal/box/services.go, internal/forkspace/execution.go, internal/agent/codex.go]
check: "none"
updated: 2026-12-18
---

# Isolate the state, don't serialize the users of it

**The rule:** when shared mutable state breaks concurrency (codex ≥0.144's single-writer
sqlite in `~/.codex` crashing the second box on an account), the fix is to STOP SHARING the
state — give each consumer its own copy and share only what must be common (the credential,
durable user content) — never to serialize the consumers with a lock. Parallel sessions are
the product; a lock that "protects" state nobody wanted shared is a capability regression
wearing a safety vest.

**Why:** the first fix for the codex sqlite collision was a per-account flock that made the
second box fail fast. The user rejected it flat ("lock is a stupid idea — I want multiple
sessions working in parallel"), and it also compounded failures: a respawn racing its own
half-dead predecessor burned the ACP proxy's rapid-fail cap and killed the whole server. The
real fix — first a per-box private home, ultimately the surgical `CODEX_SQLITE_HOME`
redirect described below — kept every session and removed the collision entirely; nothing
left to lock.

**How to apply:**
- Contention on a mounted dir/file → first ask "does anyone WANT this shared?" Split the
  answer: isolate the per-consumer state, keep sharing the genuinely-common pieces.
- **Check whether the tool already has a knob before building a mount dance.** The codex
  collision's real fix was one env var — codex exposes `CODEX_SQLITE_HOME` to relocate exactly
  the single-writer sqlite off the native home, so co:op keeps that state container-local
  (`$HOME/.codex-state`, removed with the box). No native or ACP home holds a Codex `.sqlite`,
  so a host-side edit to that state has nothing to reach. Repository privacy now requires
  complete repository/provider/account homes, with a separate account-independent ACP home.
  Never split native indexes/history into file-bind overlays.
- Share one canonical host-only credential authority, not refresh-token copies per home. Short
  renewal/publication locks protect that authority; shared home-use leases permit concurrent native
  sessions. Exclusive migration leases only defer unsafe import, never serialize normal users.
- Repository settings intentionally stay local after first seed; no implicit account-wide merge.
- A guard that can fire on a respawn/retry path multiplies: fail-fast checks at spawn time
  interact with supervisor respawn loops (rapid-fail caps). If a guard is ever needed, it
  must be idempotent across generations of the same logical session.
- Apply the same split to project services: development and each logical loop own distinct
  Compose state, ports, and data while intentionally sharing live source edits. A lock may protect
  the short host-daemon mount boundary; it must not become ownership of the running stack.

## Changelog
- 2026-10-17 — the 2026-08-09 entry names codex's `BoxEnv`, `renewCodexCredential` and
  `assembleArgs` instead of line numbers.
- 2026-10-15 — reverified the redirect: all 13 Codex native and ACP homes (active to 2026-10-14)
  hold no `.sqlite`; the pinned Codex 0.159.2 reads `CODEX_SQLITE_HOME` and prunes its own `logs`
  table. Deleted the host `sqlite3` feedback-log trigger in `EnsureDefaults`, which since 5.0
  reached only a stale profile copy (198,113 rows ever inserted, 0 left).
- 2026-10-09 — reverified native homes, account renewal and shared-use/exclusive-import leases.
  Superseded whole shared-home guidance with the approved repository-privacy boundary; native
  SQLite stays container-local and normal sessions remain concurrent.
- 2026-09-15 — applied the rule to sibling services: isolated Compose ownership replaced the
  workspace-wide start refusal; only the unsafe daemon mount boundary is coordinated.
- 2026-09-03 — re-verified after credential-root permission hardening: owner-only ancestors protect
  shared credentials and transcripts without adding a per-account or per-session serialization lock
- 2026-07-12 — created
- 2026-08-06 — card metadata added (format v1); body unchanged
- 2026-08-09 — validate-on-write backfill: confirmed `CODEX_SQLITE_HOME` still wired exactly as
  described (codex's `BoxEnv` in internal/agent/codex.go). Checked the `syscall.Flock` in
  `renewCodexCredential`: it serializes concurrent WRITES to one credential's own `.refresh.lock` in
  trusted host storage (renewCodexCredential) — not the rejected per-account session lock; matches
  the rule's own exception ("share only what must be common — the credential"), not a violation. 2
  findings on the card itself (not the code): (1) `sources: internal/box/mounts.go` is stale/wrong —
  mounts.go handles repo-content `.coopignore` shadowing; the per-profile isolation this rule
  describes lives in internal/box/profiles.go (`EffectiveProfiles`/`ProfileAuthed`) and the mount
  wiring in internal/box/run.go's `assembleArgs` (`cfg.AgentDir(agent)`, one active-profile dir per
  box — `make rules-check` only verifies the path exists, not its relevance, so it can't catch
  this). (2) The "Why" section's `Agent.SharedHomePaths` no longer exists anywhere in the tree (0
  hits) — it named the FIRST fix's mechanism (a private per-box home), which the card's own "How to
  apply" section already says was superseded by the simpler `CODEX_SQLITE_HOME` env var. Both
  flagged for the lead as a card correction (re-point sources, refresh the Why); the rule's actual
  guidance still holds in the current code.
- 2026-08-09 — drift repair from the backfill sweep's findings: sources repointed (mounts.go was unrelated; profiles.go + run.go are the real logic) and the dead Agent.SharedHomePaths reference replaced with the fix's actual history.
