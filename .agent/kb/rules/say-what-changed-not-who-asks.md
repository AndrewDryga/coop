---
name: say-what-changed-not-who-asks
description: a file or a project never "requests" or "asks for" anything; say what changed and whether it is approved
scope: cli-output
sources: [internal/networkstate/admission.go, internal/networkstate/ssh_approval.go, internal/networkstate/authority.go, internal/box/network_approval.go, internal/cli/net_cmd.go, internal/tasks/watch.go, gui/src/live.rs, gui/src/views/network.rs, gui/src/views/tasks.rs, docs/networking.md]
check: go test ./. -run 'TestAskerDetector|TestNoMessageSaysAFileAsks'
updated: 2026-12-28
---

# Say what changed and whether it is approved, never that a file asks

A message about settings that wait for approval states the fact: what changed, and whether the
person approved it. "Network rules changed since your last approval." "Unrestricted network
access is not approved yet." A file is where a setting lives, so it can appear as a location
("The network settings in .agent/project.yaml cannot be approved: …"), never as the one who
requests, asks or wants. The same goes for "this project asks for …".

Split the two cases the code knows apart: no approval yet ("… is not approved yet") and an
earlier approval that no longer matches ("… changed since your last approval").

**Why:** the owner, 2026-12-14, on ".agent/project.yaml requests changes to how its secrets may be
used." in the desktop app: "this text is stupid, file doesn't request anything, how you will say
it properly, simple and humanized?" They approved the wording above.

**How to apply:** write the sentence at its source (`networkstate` builds every pending reason), so
`coop net`, `coop approve`, launch refusals, `--json` and the desktop app say the same thing.
Something parses these clauses: `networkstate.AwaitsNetworkApproval` matches them, and
`internal/tasks/watch.go` names a fork's stop reason by its answer, so change both together. See [[cli-text-is-plain-english]].

## Changelog
- 2026-12-28 — the clauses are matched in `networkstate.AwaitsNetworkApproval`, not in watch.go.
- 2026-12-18 — the open mode's reason says "unrestricted network access" (task 2026-12-18-say-network-access-not-internet-access-in-the-cl).
- 2026-12-14 — created from the owner's correction. Swept Go and app string literals with the
  check, a test that scans `internal/` and `gui/src/`. It found 14: the pending reasons for
  network rules, open access, a mode change, secrets and SSH; the unapprovable reason; the
  envelope refusal; `coop net`'s "As .agent/project.yaml asks"; `coop help net`; two app
  fallbacks; the app's demo data. Swept the docs too: the launch-message table, three sample
  outputs and two integration notes. Left the docs' noun "request" (what a person reviews) as it
  is: it names the thing reviewed, not an actor.
- 2026-12-14 — the check caught a 15th on its first rebase: a demo hook for a waiting git
  worktree, added the same day, set ".agent/project.yaml requests changes to network access.".
  It now reads "Network rules are not approved yet.", what coop says for a checkout never approved.
