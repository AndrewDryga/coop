---
name: acp-saves-follow-working-files
description: keep ordinary editor saves live while protecting the user's staged work
scope: box
sources: [internal/box/source_watch.go, internal/box/source_edits.go, internal/box/source_edits_test.go, internal/box/editor_checkout.go, internal/box/editor_checkout_test.go, internal/box/session_publication.go, internal/forkspace/gitobserve.go, internal/cli/acp_checkpoint.go]
check: go test ./internal/box -run 'TestEditorLiveSave|TestSourceHiddenFolderAuthority|TestSourceEditsResumeJournal'
updated: 2026-12-28
---

# Keep ordinary ACP saves visible in the project

Use the last shared file content and mode to decide which side changed.
Staging a draft or committing a save before the next scan must leave
later saves visible. Preserve both versions on overlapping edits and
keep Git publication separate from file sync. Leave each index untouched.
Unstaging loses the user's selected version when the working file differs.

Test saves in both directions through the editor's actual executable.
Check consecutive replies as well as the first save after an idle period.
Creating files inside an already hidden folder must leave the editor
connected. A new link outside that folder still needs a sharing check.

**Why:** A staged README still matched the last shared draft. The editor
withheld the agent's next save because the index had changed.

## Changelog

- 2026-12-28 — Checked host and sandbox staging, ordinary saves and publication. Added a round trip before the private commit and checked the host index immediately.

- 2026-12-28 — Checked reconnect, spare reuse and approval recovery. Hidden test logs changed the sharing fingerprint even though access stayed the same.
- 2026-12-27 — Checked the installed Zed command and the separate desktop bundle. Confirmed a local build alone leaves the old watcher running. Kept the longer backoff for non-editor workloads and idle scans.

- 2026-12-27 — Swept the editor, session, service and task watchers. Fixed the shared ACP supervisor path. Other workers retain their staging rules.
