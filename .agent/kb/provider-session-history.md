---
name: provider-session-history
description: Native session layouts, lookup bounds, and the large-history regression contract; the pre-v11 import is gone
subsystem: testing
sources: [internal/box/native_home_live_test.go, internal/cli/modelscache_test.go, internal/agent/fork_history.go, internal/agent/fork_history_test.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_sessions.go, internal/agent/grok.go, internal/agent/session_history_large_test.go, internal/agent/session_watch.go, internal/box/native_home.go, internal/box/history.go, internal/cli/resume_note.go, internal/agent/agent.go, internal/box/usage.go, internal/box/home_sweep.go, internal/cli/tempreap.go, internal/forkspace/generation.go, internal/sessionsvc/acp.go, internal/box/run.go, internal/box/native_home_live_test.go, internal/box/native_home_launch_test.go, internal/box/codex_appserver_probe_test.go]
updated: 2026-12-23
---

Resume is exact by provider, account, cwd, and canonical UUID. Claude checks one
`projects/<cwd-key>/<id>.jsonl` path. Codex cannot preset an ID, so it scans bounded first-line
rollout metadata for an already persisted native ID. Antigravity cannot preset one either: it
lists the conversations agy's own index (`antigravity-cli/conversation_summaries.db`) places in the
exact `file://` workspace URI, read from a private, bounded copy of the SQLite file and its WAL so a
live writer is never locked, plus the folder's last conversation from
`cache/last_conversations.json`. Every level of the state folder refuses a link
(`openAntigravityRoot`), and a torn copy reads as no conversations.
Grok scans cwd buckets and accepts only a regular `summary.json` under the exact session directory.

Direct interactive launches compare session file metadata before starting and after shutdown.
When one native ID changed, the CLI prints a final co:op resume command. It keeps the target or
preset and pins the selected default account when it is addressable. Codex uses `resume <id>`,
Antigravity `--conversation <id>`, and Claude and Grok `--resume <id>`. Codex accepts changed
`source:cli` rollouts for the exact cwd. Antigravity compares its index before and after and adds
the folder's last conversation, because a continued conversation keeps its ID (`WatchSessions`).
Grok uses the summary's modification and accepts unmarked legacy and interactive kinds.
Claude checks the exact project directory. Native instructions still flow from the terminal
and can name the host CLI. The footer is best-effort for providers whose saved metadata does
not distinguish headless writes from interactive ones. Several changed IDs are ambiguous.

`TestSessionLookupLargeHistory` generates every native layout under disposable account roots. It
locks exact hit, full miss, wrong cwd and ID, malformed input, alternate-account isolation, and
descriptor closure for every registered provider. `BenchmarkSessionLookupLargeHistory` reports
time and allocations diagnostically; it has no machine-sensitive threshold. Do not add a secondary
index or cache unless this evidence first demonstrates a real bound the adapters cannot meet.

An isolated fork (generation record v4 or v5) has its own native homes per account, its own
ACP home per provider and its own editor bindings. All three use `resolveHistory`. The
workspace and generation determine a single key. The matching v2 home owner records both.
Reusing a name gives the new fork a different key. Ordinary forks (v3) keep their project homes. Only v4
imports conversations. The old home retains its ownership and its files. Take the private
home lock first, then the parent lock. Before publishing the new owner, copy only session
data identified by the adapter for a verified workspace spelling. Legacy filenames can
collide. Check transcript cwd for Claude and first-line metadata for Codex, including archives.
Use Grok's bucket cwd and Antigravity's single-workspace rows or recall plus a conversation DB.
Rebuild the summary index in a fresh database. Never attach a shared override to a generation.

A timestamp predating the generation excludes a record. For recovered v4 records the anchor's
birth time, where available, predates recovery. This filter cannot prove authorship. Treat
transcripts as data throughout. The importer bounds traversal and copied bytes. A failed
import keeps the original, leaves the unpublished copy for recovery and retries under lock.
The ACP import receipt stays beside the owner record, outside the writable home.

Codex declares `ShellSnapshotDir`. In `Run` the whole credential scope gets a fresh scratch
folder for each client declaring this capability, including peers and format correction.
Login uses its own staging area. `composedCopyDir` puts these writable folders in the same
private run files as synthesized skills. Cleanup owns that copy. Reused homes keep their
original snapshot files out of view under the nested mount.

The [pinned catalog writer](https://github.com/openai/codex/blob/rust-v0.178.0/codex-rs/models-manager/src/cache.rs)
updates files in place. `ModelCacheFiles` supplies a valid expired entry for each launch,
including every [catalog origin](https://github.com/openai/codex/blob/rust-v0.178.0/codex-rs/models-manager/src/originator.rs).
Recheck both the list and the write method on upgrades. A client that switches to rename
would need a different mount. The CLI menu uses a separate cache outside the box.
`TestFilesystemCodexOfflineModelsRuntime` asks the pinned app-server for its offline choices
and starts an ephemeral thread with a synthetic ID outside that list. The server accepts
an explicit ID without a previous native catalog. `TestCodexLastKnownChoiceSurvivesOfflineLaunch`
checks the host menu separately. No model turn or provider sign-in is involved.

Homes of gone projects: the daily housekeeping pass (`cli.reapTemp`) runs
`box.SweepGoneProjectHomes`, which removes a `native-homes/<account>/<key>` or `acp-homes/<key>`
folder, and `acp-threads/<key>` once no provider keeps an ACP home of that key. A home goes only
when its `owner.json` reads and matches its folder (provider, account, ACP, and the
key for the exact project and generation). A validated replacement generation also proves
an isolated home retired. Otherwise the project path must be absent and the nearest existing
folder must lie outside the detached volume check (`/Volumes`, `/media`, `/mnt`, `/run/media` or
a user folder right under one). In both cases `owner.json` and `home/` must be older than
30 days and no box the frozen runtime lists can mount the folder by its own or its real path. Every launch of a published home stamps `owner.json`'s time
(`prepareNativeHome`); the key folder's own time is useless, because taking its custody lock
creates `.authority.lock`. Removal holds `LockAccountHomesForRemoval` (native) and the home's custody
lock, judges again, then `os.RemoveAll`; at most 1000 homes per pass. Homes are per machine and never
synced (docs/configuration.md); a synced home would let one machine delete another's history.

## Changelog

- 2026-12-23 — verified explicit offline selection through the pinned Codex app server.

- 2026-12-23 — checked private v4 import, interrupted creation, adapter resume and editor account changes.

- 2026-12-23 — gave each native and ACP launch its own Codex model catalogs.

- 2026-12-23 — gave Codex a writable shell snapshot directory per launch.

- 2026-12-23 — added private homes for new isolated forks, including cleanup on name reuse.
- 2026-12-20 — removed `checkNativeHistorySettled` and its launch check: nothing current writes the
  `imports/` receipts it read (task 2026-12-20-legacy-box-leftovers-that-strand-no-data).
- 2026-12-14 — added the gone-project home sweep and the launch's use stamp on `owner.json` (task
  2026-12-14-remove-agent-homes-of-projects-that-have-been-go).
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: replaced the Gemini bucket scan with agy's
  conversation index copy and `last_conversations.json` (`antigravity_sessions.go`); dropped
  history_json.go from sources, which now has no production caller.
- 2026-11-23 — extended direct-launch resume guidance to Codex, Gemini, and Grok and tested
  replay of the printed command for all four providers.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K4-7; checked with grep).
- 2026-11-06 — added the post-run resume line for `coop claude` (task
  2026-11-06-hide-claude-s-own-resume-hint-behind-a-coop-term), read against the installed Claude
  2.1.312: its exit hint code (`printResumeHint`, gated on a TTY and the transcript file) and its
  transcripts' `entrypoint` field.
- 2026-11-04 — removed the pre-v11 history import with its planners (`NativeHistory`), receipts,
  completion stamps and ACP binding migration (owner decision). A home an older build left with an
  unfinished import was refused at launch (`checkNativeHistorySettled`); history never imported stays
  in the old folders, unread. `history_json.go` stays for Gemini's live resume lookup only.
- 2026-10-19 — fork records now live in `forkspace.StateDir` (co:op's private folder); a stamp
  taken before the move no longer matches, so the next launch plans the import once more.
- 2026-10-15 — added completion stamps so launches stop re-planning finished pre-v11 imports
  (task 2026-10-15-stop-rescanning-pre-v11-history-on-every-launch); reverified the planners and
  receipts against the sources above.
- 2026-10-09 — reverified four-provider adapters and pinned Gemini JSON/JSONL reader support.
  Ordinary complete homes are repository/provider/account scoped; ACP homes are account-independent,
  including remote private roots. Validated forks share their parent domain. Streaming imports keep
  original transcripts and require exact cwd ownership. Source/destination leases and writer checks
  fence publication. Receipts outside the writable home prevent resurrection of deleted transcripts
  and consumed index rows; before/after digests recover interrupted index publication without
  overwriting changed native state. Gemini rebuilds projects.json from .project_root markers, so
  no cross-project registry is merged. ACP binding tombstones preserve native deletions too.
- 2026-09-03 - removed absent whole-file JSON and markerless/hash-bucket fallbacks after verifying
  Gemini 0.50.0 state across every managed profile and the ACP session store; retained current
  marker, JSONL metadata, multi-bucket, bounds, symlink, account, and descriptor-leak coverage
- 2026-07-16 - created from the four-provider large-history investigation and Gemini bounded-scan fix
