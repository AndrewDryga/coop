---
name: acp-saves-follow-working-files
description: keep ordinary editor saves live while protecting the user's staged work
scope: box
sources: [internal/box/source_watch.go, internal/box/source_edits.go, internal/box/source_merge.go, internal/box/source_merge_test.go, internal/box/source_names.go, internal/box/source_held.go, internal/box/source_edits_test.go, internal/box/editor_checkout.go, internal/box/editor_checkout_test.go, internal/box/local_publication.go, internal/box/session_publication.go, internal/forkspace/gitobserve.go, internal/cli/acp_checkpoint.go, internal/taskmcp/tools.go]
check: go test ./internal/box -run 'TestEditorLiveSave|TestEditorMerge|TestEditorFollowsCommitBesideUnsavedEdit|TestSourceHiddenFolderAuthority|TestSourceEditsResumeJournal|TestEditorSessionFollowsTheProjectBranch'
updated: 2026-12-29
---

# Keep ordinary ACP saves visible in the project

Use the last shared file content and mode to decide which side changed.
Staging a draft or committing a save before the next scan must leave
later saves visible. Preserve both versions on overlapping edits and
keep Git publication separate from file sync. Leave each index untouched.
Unstaging loses the user's selected version when the working file differs.

Combine independent text edits only against the exact shared bytes.
Check each replacement again before it lands. A save racing the first
replacement may still be based on the original file. Keep both versions
when the base is unknown or Git cannot combine them cleanly.

A commit of a file that also holds the person's work lands when both
folders hold the same file (`sharedEdit`). An entry the person staged stays
as it is (`localPath.Owner`, `Selected`); any other entry moves with the
branch, or the index would show the old version as staged. A real conflict,
or a protected file, still holds.

Test saves in both directions through the editor's actual executable.
Check consecutive replies as well as the first save after an idle period.
Creating files inside an already hidden folder must leave the editor
connected. A new link outside that folder still needs a sharing check.

A rename that changes only letter case keeps the file's baseline on a disk
that opens either spelling. Compare it under the name `Common` records
(`sharedName`), and give the other side the new spelling. `Common` keeps
the first spelling because Git's index usually does. Never join two names
that open different files.

A folder's new spelling crosses only when sync carries every file in it
(`mirrorFolders`). The hiding rules read a path's exact spelling, so the
rename could otherwise show the box a hidden file.

A file whose versions stay different must reach the person: the watcher
records it in `heldFiles` with a reason, and the thread names it once. A
new way to skip a file needs a reason there. Leave out what the sharing
rules hide and what Git ignores.

Report a saved task completion as pending until the host closes the task.
A moved project branch does not hold it: see [[boxes-share-one-folder]].

**Why:** A staged README still matched the last shared draft. The editor
withheld the agent's next save because the index had changed.

## Changelog

- 2026-12-29 — Checked live exchanges, formatter replies and branch follow. Independent changes to one text file now travel together, including when a second save races either replacement.
- 2026-12-28 — A commit of a file the person had staged or edited was held for the whole session, and its task completion with it (owner report). It now lands. `EditorGitHeld` is gone.

- 2026-12-28 — `treeChanges` joins the two names for a loop task's commit (`prepareLocal`) and for a project commit that a session (`planFollow`) or a parked task (`incomingPaths`) follows. Every reader of a tree delta that looks up `Common` must use it.

- 2026-12-28 — A folder renamed by letter case only gets the new name on the other side too, in the watcher and in publication.

- 2026-12-28 — A committed case-only rename now publishes: `sessionFiles` joins Git's two names into the one file and `localPath.Git` keeps both for the index. Two names left in one tree still hold.

- 2026-12-28 — Conflicts and files sync never carries were known only at publication. Swept every `result.Private` and dropped pending name in the watcher: files held while Git's index or branch changes are still silent, since they cross later by themselves.

- 2026-12-28 — A case-only rename with an edit was a lasting conflict. Fixed for files; a renamed folder keeps syncing its files. Swept every `Common` lookup.

- 2026-12-28 — A moved branch no longer holds a completion. The session follows the project at its next checkpoint, so the held-task notice is gone.

- 2026-12-28 — Checked interactive task replies, loop prompts, idle publication and shutdown. A moved branch could silently hold completions after files reached the project. The loop already verifies its own completion receipts.

- 2026-12-28 — Checked host and sandbox staging, ordinary saves and publication. Added a round trip before the private commit and checked the host index immediately.

- 2026-12-28 — Checked reconnect, spare reuse and approval recovery. Hidden test logs changed the sharing fingerprint even though access stayed the same.
- 2026-12-27 — Checked the installed Zed command and the separate desktop bundle. Confirmed a local build alone leaves the old watcher running. Kept the longer backoff for non-editor workloads and idle scans.

- 2026-12-27 — Swept the editor, session, service and task watchers. Fixed the shared ACP supervisor path. Other workers retain their staging rules.
