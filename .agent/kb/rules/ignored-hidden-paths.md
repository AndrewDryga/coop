---
name: ignored-hidden-paths
description: keep tracked editor settings writable for Git review and isolate ignored hidden paths without opening their siblings
scope: security
sources: [internal/box/ignored_hidden.go, internal/box/ignored_share.go, internal/box/ignored_hidden_test.go, internal/box/filesystem_live_test.go, internal/fsfilter/assets/filter.c, internal/cli/net_approve.go]
check: "go test ./internal/box -run 'TestIgnoredHiddenCheckout|TestIgnoredHiddenExactShares|TestIgnoredHiddenMatchesGit'"
updated: 2026-12-24
---

# Keep tracked edits in Git review

Apply Git ignore rules at the individual path. A tracked editor file stays writable alongside
ignored local settings. Git, Claude, Codex, secret and `.coopignore` protections still apply.
Only a person on the host can share one ignored file with `coop approve`.

The earlier prototype left the previous branch's tracked settings in place even though Git
returned success. The owner revised the task on December 24 to preserve tracked edits.
Check the file bytes and clean status after each switch in `TestFilesystemIgnoredHiddenRuntime`.
Include names that did not exist when the box started.

## Changelog

- 2026-12-24 — Compared the kernel policy, mount planner, Compose bind covers, approval
  records and fork snapshots. Mount-only covers still depend on names present at launch.
