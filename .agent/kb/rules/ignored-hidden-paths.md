---
name: ignored-hidden-paths
description: keep tracked editor settings writable for Git review and isolate ignored hidden paths without opening their siblings
scope: security
sources: [internal/box/filesystem_snapshot.go, internal/box/source_edits_test.go, internal/box/source_edits.go, internal/fsfilter/policy.go, internal/box/ignored_patterns.go, internal/box/ignore_budget_test.go, internal/box/ignored_hidden.go, internal/box/ignored_share.go, internal/box/tracked_share.go, internal/box/ignored_hidden_test.go, internal/box/filesystem_live_test.go, internal/fsfilter/assets/filter.c, internal/cli/net_approve.go]
check: "go test ./internal/box -run 'TestIgnoredHidden|TestIgnoreBudgetLocation'"
updated: 2026-12-28
---

# Keep tracked edits in Git review

Apply Git ignore rules at the individual path. A tracked editor file stays writable alongside
ignored local settings. Git, Claude, Codex, secret and `.coopignore` protections still apply.
Only a person on the host can share one ignored file with `coop approve`.

A tracked file that only a built-in secret name hides is approved by its exact content, never by
its name alone. The box gets a read-only copy of the approved bytes. Any other content is hidden
until a person approves it. The name rules stay as they are: never exempt a pattern such as `*.pem`.

The earlier prototype left the previous branch's tracked settings in place even though Git
returned success. The owner revised the task on December 24 to preserve tracked edits.
Check the file bytes and clean status after each switch in `TestFilesystemIgnoredHiddenRuntime`.
Include names that did not exist when the box started.

Test the combined rules of real projects, including nested ignore files and global excludes.
Keep the existing work and map limits. Compare new names against Git and verify the same
decisions in a live box. Never require a project to rewrite its rules to fit a new compiler.

Distinguish a private copy from a mounted root. Keep the link itself out of the copy,
check hidden aliases, and reserve missing destinations against publication and sync.
An ignored build directory must not prevent an independent checkout from opening.

## Changelog

- 2026-12-28 — The owner chose approval by content for a tracked public `.pem` file ("A changed file
  is hidden again until a person approves it"). Checked mounts, private checkouts, the live-save
  digest, image builds and fork copies. Services keep their own approval.

- 2026-12-27 — Traced editor, worker, service and review captures. Checked generated links,
  explicit secrets, direct mounts and retargeted files.

- 2026-12-27 — Checked 21 registered checkouts. Combined Phoenix and Terraform patterns
  stopped four from compiling. All now fit and the other 17 kept their transition tables.

- 2026-12-24 — Compared the kernel policy, mount planner, Compose bind covers, approval
  records and fork snapshots. Mount-only covers still depend on names present at launch.

Service launches must work with ignored tool caches present. Only under a fully
hidden ignored parent may a generated service link name an existing directory
or a missing absolute tool tree outside the workspace. Keep the link hidden and
reserve each in-tree directory component. Reject visible files and implicit
shares. Check real service startup and reuse as well as the approval preview.

- 2026-12-27 — Checked Docker creation, retained services, Apple guest capture,
  ordinary mounted boxes and private copies. Keep every refused example in the
  CLI's capped list, including through Compose errors.
