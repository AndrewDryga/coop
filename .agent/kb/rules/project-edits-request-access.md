---
name: project-edits-request-access
description: project configuration requests access; one host approval grants it, checked before execution and enforced throughout agent and service runs
scope: security
sources: [internal/cli/net_approve.go, internal/cli/fork_cmd.go, internal/forkctl/merge.go, internal/box/run.go, internal/box/network_approval.go, internal/networkstate/approval_review.go, internal/networkstate/admission.go, internal/box/filtered_services.go, internal/box/serviceapproval.go, internal/box/serviceimages.go, internal/box/composecheck.go, internal/cli/acp_refresh.go, internal/sessionsvc/review_scan.go, internal/hostsurface/hostsurface.go]
check: none
updated: 2026-12-29
---

# Approve added access, not ordinary development

Project files request permissions; they never grant them. The approved public interface is one
host-side `coop approve`, for network permissions, service startup
and access to existing outside data. Store grants outside everything exposed to agents/services.
Check the effective permissions before starting affected code or mounting protected data. Use the
same captured configuration for checking and execution; save only what the operator reviewed.

Enforce grants with actual mounts/firewalls throughout agent and service lifetimes. A box's policy is
fixed for its lifetime: configuration edits and later approvals never widen a running box. New
permissions require approval and a new box: a new run, or a running `coop acp` supervisor replacing
its boxes with ones admitted again under its startup scope. A refused admission keeps the rules the
live box runs. An editor may connect while a request waits or the file does not load, on a child that
runs no turn, sees the project read-only and gets none of what the project's file asks for; see
[[acp-box-wait]]. A request field or process/API carrier cannot become authority; see
[[network-authority-is-proven-not-passed]].

**Why:** the user asked how unapproved edits could be kept from taking effect, then approved one
high-level command and this enforcement boundary. This is not a mandate to approve every risky file.

For controller-authorized repository publication, CI workflow edits are ordinary task work.
Do not ask the person to approve them merely because CI will run. Preserve the exact-candidate
grant, checks, credential scanning and local host protections; repository CI permissions still
bound what CI can do. The controller owns task scope, not this path scanner.

**How to apply:** review actual startup dependencies, volume identity and read/write access, not
just editable labels. Keep ordinary source/script/image changes, approved writes and project-owned
storage automatic, except that a service receiving approved secret files, folders co:op cannot
read or outside volumes
keeps the exact reviewed image ID; see [[filtered-services-share-network-restrictions]]. Unused
services stay stopped without triggering approval. Preserve the
explicit restricted project-build boundary in [[restricted-project-builds-are-explicit]]:
runtime source edits remain live, but a filtered/offline launch cannot automatically build files
a person has not approved. The linked rule's single host-terminal snapshot confirmation is an
explicit build decision for those bytes, not a reusable project permission. Offline and unattended paths still refuse.
Preserve prohibitions and destructive-command confirmations; do not convert them to reusable
permission grants.
Tests must prove refusal before execution/mounts, same-snapshot publication/startup, and real runtime
denial from agent-controlled services. A command rename or UI warning is not enforcement.

## Changelog

- 2026-12-29 — the image-ID exception also covers a service with an approved folder co:op cannot read.
- 2026-11-04 — the owner agreed `coop approve` may write the service rules a project is missing, since typing
  them decided nothing. It is still one reviewed host decision: terminal only, default no, and it refuses to approve
  anything but the rules and definitions it showed. Swept the other approval writers (`coop approve` itself,
  `--case-exposure`, `coop net forget`); none writes the project's files.

- 2026-11-04 — `coop acp` also connects on a file that does not load, reading it as one that asks for
  nothing: no rule from it applies, however much of it parses. Swept the same callers: still only the
  editor's connection holds, and admitting the fixed file again is an ordinary admission.
- 2026-11-03 — `coop acp` connects while a request waits, on the rule that nothing the project's
  file asks for applies until `coop approve`. Swept every `AdmitNetwork` caller: only the editor's
  connection sets `HoldPending`; its re-admission, fork ACP, loops and runs still refuse.
- 2026-10-30 — the user rejected a policy-owner handoff for an authorized task's CI replay
  setup: "I do not need to review such things, let agent just do it!" Swept session review,
  host classification and both fork import paths. Fixed the session publication veto; local
  protections remain unchanged. Regression: `TestPublicationRetainsIntentAndPublishesReviewedSHAAfterWorkspaceMoves`.

- 2026-10-15 — human-approved rewording: a box's policy stays immutable, but a running `coop acp`
  session may replace its boxes with freshly admitted ones (task
  2026-10-14-acp-sessions-adopt-new-network-approval-at-idle). Swept every admission call site
  (direct, fork and fork ACP, loop, fork gates, eval, project builds, model probes, controller
  sessions, ACP): each admits once per run or box; only the ACP refresh admits again mid-session, from
  its frozen startup spec, and it replaces boxes — no path changes a running box's gateway, and a
  refusal reverts to the rules the live box runs.
- 2026-10-11 — synchronized the owner-approved host-terminal snapshot build exception.
  Swept the direct, fork, ACP and controller launch callers with the linked build rule;
  no network or service permission grant is widened by this one build decision.

- 2026-09-23 — added the narrow human-approved image-ID exception for services granted
  protected host data; swept the startup/approval paths and kept ordinary updates automatic.

- 2026-09-22 — recorded the human-approved restricted project-build exception; ordinary runtime
  edits and service enforcement retain their existing permission contract. Swept automatic build
  callers with the linked rule and retained open-network automatic builds.

- 2026-09-14 — swept launch callers and closed missing shared admission in interactive forks, local
  fork ACP, and fork review/merge gates. The box boundary now also catches project-requested filtered
  mode after loading policy, before mounts or runtime execution.
- 2026-09-13 — moved the existing host approval writer to `coop approve`; the old network
  subcommand now gives migration guidance and cannot grant access.
- 2026-09-12 — recorded approved design. Swept the six source files and searched CLI/box/scaffold
  and generated docs for the old command. Existing network review captures requests for host-side
  publication; the command is still net approve, dependency-only approval and actual volume identity
  gaps remain in the audit, and service enforcement needs implementation. Queued as
  2026-09-12-unify-project-access-approval-under-coop-approve (audit S2/S3/S4). No whole-contract
  regression exists yet; check remains none rather than claiming current enforcement.
