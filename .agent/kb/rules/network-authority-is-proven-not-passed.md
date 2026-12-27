---
name: network-authority-is-proven-not-passed
description: a filtered child proves its network authority against the owner-private store; controller grants are admitted once, never passed to the child
scope: security
sources: [internal/box/run.go, internal/box/network_session.go, internal/box/controller_models.go, internal/box/authority_mounts.go, internal/networkstate/authority.go, internal/networkstate/job.go, internal/networkstate/approval_review.go, internal/sessionsvc/network.go, internal/sessionsvc/review.go, internal/forkctl/merge.go, internal/cli/net_approve.go, internal/cli/net_approve_json.go, internal/networkstate/approval_generation.go]
check: "go test ./internal/box -run 'TestFilteredPublicLaunchRequiresCaptureAndRejectsExtraArgs|TestProjectFilteredLaunchRequiresCaptureBeforeRuntime|TestCapturedEgressFromEnvironmentAuthenticatesAgainstTheOwnerStore|TestControllerJobChildReprovesItsOwnSnapshot|TestFilteredController'"
updated: 2026-12-27
---

# Network authority is proven against the owner store, never accepted from its carrier

An authenticated controller may submit a job's network rules to the worker daemon, which validates
and captures them once in the owner-private store. From the daemon to an ACP child or box, what
crosses is only a REFERENCE — the owner-keyed snapshot fingerprint and its project or job identity.
The child reopens `~/.local/state/coop/network` and loads that exact snapshot; if it cannot, the
launch is refused, never downgraded to open. Repository content, task text and the box never
publish network authority.

**Why:** the pre-salvage networking WIP moved authority around instead: a launch catalog, one-use
handoff frames and FD bootstrap carried grants between processes, and the whole apparatus went in
the salvage. The read-only review of the replacement said the same thing from the other side — an
environment handoff is not enough on its own; bind it to the immutable session row and verify the
run on registration. Both corrections point one way: the carrier names a policy, the receiver
proves it.

**How to apply:**
- Fail CLOSED at the boundary. `box.Run` refuses a filtered posture that arrived without a host
  capture (`runWithCompositionArtifacts` in internal/box/run.go); it never launches open instead.
- A child re-authenticates: `OpenExisting` + `LoadSnapshot` for a legacy project capture, or
  `LoadJobSnapshot` for the exact job digest and session ID. `OpenExisting`, never `Open` — a child
  must not create an owner key as a side effect of starting. A project snapshot nothing used for
  90 days may have been removed by retention: the child is refused and told to start the session
  again, which admits anew. A job snapshot is never removed.
- Keep the carrier unforgeable by keeping it host-only. `COOP_NETWORK_CAPTURE` is set only by a
  host parent — the session daemon (`networkChildEnvironment` in internal/sessionsvc/network.go) or
  a `coop acp` supervisor for its own children (`acpChildCapture` in internal/cli/acp_cmd.go) — and
  only `box.sessionNetworkReference` reads its value. Both model selection and capture loading use
  this decoder. A filtered job that needs a controller relay must refuse a missing or mismatched
  relay before looking up a local profile. The daemon scrubs every `COOP_*` from the environment
  it builds, so no box can set it.
- Keep the capture off every wire shape. `RunSpec.CapturedEgress` is `json:"-"`; a DTO, a worker
  command or a session request that could carry one is the bug.
- Local approvals have ONE host writer. `Store.Approve` is reached through `coop approve`
  (`internal/cli/net_approve.go`): a yes at its terminal prompt, or a program's
  `coop approve --json` then `coop approve --digest <d> --yes` (`internal/cli/net_approve_json.go`),
  which saves only the review whose digest it names. Both run on the host; a box reaches neither.
  See [[project-edits-request-access]].
  Trusted fork creation may snapshot an existing grant to a fresh fork identity without changing
  its reviewed inputs; see [[forks-snapshot-parent-approvals]]. This approves no new access.
  `CaptureJob` is a separate authenticated-controller admission path: it never consumes a local
  approval or repository request, and cannot be called by a child.
- The approval generation (`networkstate/approval_generation.go`) is a cue, not a carrier: it names no
  project and grants nothing. A `coop acp` supervisor that sees it move admits again through the
  ordinary path; its children receive the new capture only as a reference they prove like any other.
- Verify after the fact too: the daemon checks every run's recorded fingerprint against the
  immutable session row and fails the turn on a mismatch.
- A controller-job review gate also uses the saved session mode and exact capture reference. Its
  disposable candidate is the only extra private-state mount; a fresh local admission is not a
  substitute for the job's original snapshot.

Background: [[restricted-networking]] (where authority lives), [[network-consumers]] (who carries a
reference).

## Changelog
- 2026-12-27 — Check the controller model relay against the same job and session capture before use.
- 2026-12-11 — `coop approve` gained a program path (`--json`, then `--digest <d> --yes`); the
  single-writer rule holds: it reaches `Store.Approve` through the same commit as the terminal yes.
  Swept the KB and docs for "requires a terminal" about approval: this card was the one left.
- 2026-11-05 — documented the creation-only copy of existing host grants; swept new/fresh and
  resume/worker callsites. Only creation invokes the snapshot helper; ordinary admission stays local.
- 2026-11-04 — removed the sentence about `coop net approve`, which no longer exists.
- 2026-10-17 — named `runWithCompositionArtifacts`, `networkChildEnvironment` and
  `CapturedEgressFromEnvironment` instead of line numbers, and added the second host-side setter of
  `COOP_NETWORK_CAPTURE`, a `coop acp` supervisor's `acpChildCapture` (verified in
  internal/cli/acp_cmd.go).
- 2026-10-16 — snapshot retention can remove a project snapshot an idle session's child later
  names; the child is refused, never launched open. Swept the child load paths
  (`CapturedEgressFromReference`, `prepareFilteredExecution`, `createExecution`): each fails closed.
- 2026-10-14 — recorded the approval generation as a cue, not authority. Swept its readers: only the
  `coop acp` refresh polls it, and every capture it adopts comes from `box.AdmitNetwork`.
- 2026-09-29 — swept the controller turn and review launch paths. Review had discarded the saved
  network binding and used ordinary admission; it now reopens the exact snapshot. Focused box,
  forkctl, CLI and service tests cover the review boundary; no second grant writer was added.
- 2026-09-26 — checked the four production snapshot loaders and added a separate job-scoped
  capture/re-proof path; local project approvals remain only on legacy/direct launches. The
  controller's grant-bearing admission is distinct from the daemon-to-child reference boundary.
- 2026-09-14 — moved the box's capture check after project-policy resolution and added a regression
  proving project-requested filtered mode cannot reach the runtime through an unadmitted caller.
- 2026-09-13 — moved the sole CLI writer to `coop approve`; the retired network subcommand now
  returns migration guidance before it can reach approval state.
- 2026-09-12 — reread the CLI review/commit path; net approve is still the writer. Recorded its
  approved replacement without claiming implementation. Unified permission/service/data work is
  queued as 2026-09-12-unify-project-access-approval-under-coop-approve; existing capture checks
  remain the scope of this card's test, not proof of the unimplemented wider contract.
- 2026-09-10 — created after the restricted-networking salvage. Swept the tree: `*CapturedEgress`
  appears on exactly one struct field (`RunSpec`, `json:"-"`) and otherwise only in function
  signatures; `COOP_NETWORK_CAPTURE` has one reader and one host-parent writer; `Store.Approve` has
  one production caller. 0 violations. The `check:` gates the two central ones — the fail-closed
  launch boundary and the child's re-authentication; the serialization and single-writer corollaries
  are still review-only.
