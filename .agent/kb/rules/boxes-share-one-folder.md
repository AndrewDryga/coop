---
name: boxes-share-one-folder
description: a box's private checkout follows the project by itself; finished work is never left waiting for a person
scope: box
sources: [internal/box/session_follow.go, internal/box/session_checkout.go, internal/box/session_tasks.go, internal/box/session_continuation.go, internal/box/editor_checkout.go, internal/box/local_publication.go, internal/cli/acp_checkpoint.go]
check: go test ./internal/box -run 'TestEditorSessionFollowsTheProjectBranch'
updated: 2026-12-28
---

# Several agents in one project work as if in one folder

A box works in a private checkout because it must not write the
project's Git files. That is an implementation detail. To the person,
agents and their own commits share one folder and one branch.

A commit by another agent, by the person, or a re-sign by co:op is
ordinary. Carry the box's commits onto the new tip, bring the project's
committed files into the private checkout, then publish and complete the
task. Do it without a person and without a message.

Hold only when both sides changed the same lines. Then keep both
checkouts untouched, tell the open thread what to ask its agent, and
leave the project's commit where that agent can rebase onto it.

Never add a check that parks finished work and offers only a terminal
command. A new hold needs an automatic way out, or an action in the app.

**Why:** On 2026-12-28 a setup task in another project finished 7 of 7
steps and committed. co:op had re-signed the branch 77 seconds after the
session started, and a commit landed later. Publication required the
exact starting commit, so the commit and the completion stayed private.
The session ended and the app offered only "Free this task". The owner:
"the work of multiple agents should look and feel for end user like work
of the same agents on the host in the same folder, NO FAILURES".

## Changelog

- 2026-12-28 — Saved checkouts publish again by themselves (`internal/cli/session_saved.go`), and a queue read frees the claims of ended sessions.
- 2026-12-28 — Fixed three more of the audited paths: a commit of a file the person staged or edited, open tasks after an installed commit, and a completion dropped without a word.
- 2026-12-28 — Second owner report the same day: a message to a task's agent was not sent because the checkout could not reopen after a commit. Same exact-commit rule in `ContinueSession`, fixed with the follow. Swept `internal/box` for other `installed(` and base equality checks: the task-close loop after an installed update is queued as `2026-12-28-a-session-whose-commit-is-installed-but-whose-ta`.
- 2026-12-28 — Written with the session follow. Audited every path that keeps work private: 9 more found and queued under the label `stranded-work` (commit to a file the host also touched, saved checkouts never retried, stale completion dropped, installed commit with open tasks, file-sharing change, loop sets a task aside, dead claim, no way to drop a checkout, the Tasks view dead end).
