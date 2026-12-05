---
name: provider-session-history
description: Native session layouts, lookup bounds, and the large-history regression contract; the pre-v11 import is gone
subsystem: testing
sources: [internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_sessions.go, internal/agent/grok.go, internal/agent/session_history_large_test.go, internal/agent/session_watch.go, internal/box/native_home.go, internal/box/history.go, internal/cli/resume_note.go, internal/agent/agent.go, internal/box/usage.go]
updated: 2026-12-05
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
When one native ID changed, the CLI prints a final Coop resume command. It keeps the target or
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

## Changelog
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
  unfinished import is refused at launch (`checkNativeHistorySettled`); history never imported stays
  in the old folders, unread. `history_json.go` stays for Gemini's live resume lookup only.
- 2026-10-19 — fork records now live in `forkspace.StateDir` (Coop's private folder); a stamp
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
