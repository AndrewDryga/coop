---
name: acp-empty-thread-reopen
description: Start a fresh native session when reopening a known empty editor thread whose transcript is missing
scope: architecture
sources: [internal/acpproxy/proxy.go, internal/acpproxy/bindings_test.go, internal/agent/codex.go, internal/agent/antigravity.go]
check: go test ./internal/acpproxy -run 'TestProxyReopenUnpromptedThread|TestProxyLoadRefusesUnrelatedFailures|TestProxyLoadWithNoTranscript'
updated: 2026-12-21
---

# Let an empty editor thread accept its first prompt after reopening

Try loading the saved native session first. When the provider confirms its transcript is missing,
start a fresh session with the same editor thread ID and the current child's shared tools.

**Why:** Zed failed to open a thread created before Codex had written its first rollout.
The user expected to be able to start typing in that thread.

**How to apply:** For Codex and Antigravity, check the missing-session detail against the bound
native ID (Antigravity answers `Session not found: <id>`, `ACPMissingTranscript`).
Generic internal errors, an unknown thread, and errors naming another ID go back to the editor.

## Changelog
- 2026-12-21 — the success answer of a recreated load is marked `_meta.coop.recreated: true`; the
  reopen still succeeds, and a client that keeps the conversation can send it again.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: its missing-session detail names the bound ID
  (`antigravityAgent.ACPMissingTranscript`); dropped the Gemini no-saved-sessions case.
- 2026-11-26 — checked cold loads, closed sessions in a running proxy, and replacement-child replay.
  Restart replay already recreates unprompted sessions. Added wire checks for both editor reopen paths.
