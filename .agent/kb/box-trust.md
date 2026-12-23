---
name: box-trust
description: which grants carry over, which checks belong to the host and where a writable checkout still matters
subsystem: box
sources: [internal/box/run.go, internal/box/native_home_launch_test.go, internal/taskmcp/tools.go, internal/taskmcp/taskmcp.go, internal/tasks/decision_answers.go, internal/tasks/audit.go, internal/networkgateway/native_secret_broker.go, internal/loop/local_runs.go, docs/box.md, docs/agents.md]
updated: 2026-12-23
---

A run owns a task channel and broker. Its checkout, provider folder and caches can outlive it.

- `underLease` and `Server.Retire` constrain assigned task tools. Ordinary worker mounts still
  let the box edit queue files. Keep the host completion audit. `SourcedTaskDecisions` compares a
  decision with the host record. The text on disk alone cannot prove who answered it.
  See [[in-box-task-channel]].
- A fake token lets a process use an approved request. `secretBroker.serveSecret` makes the
  request with the real token. The effect is real, including writes. Destination access alone
  grants no token. See [[network-gateway]].
- `TestGeneratedInputsFollowTheCurrentLaunchInAReusedHome` checks generated inputs at launch.
  Other settings, history and helpers can persist. Editor sessions can reuse a provider folder
  after the selected account changes.
- `localRunFiles.report` compares selected files at loop start and final review. Tools on the
  host can read those files earlier. See [[host-execution-surfaces]] and [[trusted-git-view]].

Host processes running as the user, the runtime and its kernel are trusted. The Docker boxes
on one Linux engine share that kernel.

## Changelog
- 2026-12-23 — Checked the scope of task mutations, decision provenance, secret forwarding,
  provider startup and the loop summary against the owners above.
