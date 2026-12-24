---
name: box-trust
description: which grants carry over, which checks belong to the host and where a writable checkout still matters
subsystem: box
sources: [internal/box/task_workspace.go, internal/box/native_editable.go, internal/box/native_roles.go, internal/forkspace/gitobserve.go, internal/box/run.go, internal/box/native_home_launch_test.go, internal/taskmcp/tools.go, internal/taskmcp/taskmcp.go, internal/tasks/decision_answers.go, internal/tasks/audit.go, internal/networkgateway/native_secret_broker.go, internal/loop/local_runs.go, docs/box.md, docs/agents.md]
updated: 2026-12-24
---

A run owns a task channel and broker. Its checkout, provider folder and caches can outlive it.

- `prepareWorkerTaskFiles` gives built-in workers and interactive task sessions a filtered,
  read-only queue. Only assigned outputs are writable. `underLease` and `Server.Retire`
  constrain the task tools. Keep the host completion audit for custom commands, outside
  writers and recovery after interruption. `SourcedTaskDecisions` compares a
  decision with the host record. The text on disk alone cannot prove who answered it.
  See [[in-box-task-channel]].
- A fake token lets a process use an approved request. `secretBroker.serveSecret` makes the
  request with the real token. The effect is real, including writes. Destination access alone
  grants no token. See [[network-gateway]].
- `TestGeneratedInputsFollowTheCurrentLaunchInAReusedHome` checks generated inputs at launch.
  Conversation history can persist. The personal settings, roles and skills covered by
  review start from the accepted version. Editor sessions can reuse a provider folder
  after the selected account changes. Isolated forks keep separate generations.
- `localRunFiles.report` compares selected files at loop start and final review. Tools on the
  host can read those files earlier. `ObserveReviewBase` binds startup decisions to current
  Git state but leaves shared staging and unfinished operations in place.
  See [[host-execution-surfaces]] and [[trusted-git-view]].

Host processes running as the user, the runtime and its kernel are trusted. The Docker boxes
on one Linux engine share that kernel.

## Changelog
- 2026-12-24 — Checked task copies, personal review, operation drift and the limits of shared Git against the current code.
- 2026-12-23 — Checked the scope of task mutations, decision provenance, secret forwarding,
  provider startup and the loop summary against the owners above.
