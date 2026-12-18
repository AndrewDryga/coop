---
name: run-teammates-share-credential-boundary
description: protect credentials at the run boundary; teammates share selected routes, while mutually untrusted agents use separate boxes
scope: security
sources: [AGENTS.md, internal/box/credential_broker.go, internal/box/network_bundles.go]
check: go test ./internal/box -run 'TestCredentialBrokerServesEveryTeammateShape|TestCredentialBrokerRoutesEveryProviderKeyAndLeavesSignedInTeammates|TestCredentialBrokerBindsEachBoxToItsOwnAccount'
updated: 2026-12-18
---

# Protect credentials at the run boundary, not between teammates

Treat every model selected into one co:op run as a teammate inside one box-level trust boundary.
Use one run-scoped host broker with an exact provider/account route for each selected credential.
The real credential stays outside the workload. Native public selectors contain no capability;
the run-private namespace admits the workload to the selected provider routes. MCP routes retain
per-run stand-ins. Any teammate in that run may intentionally use its selected routes.

Do not add one broker per model, process-level credential isolation, or separate boxes to the normal
preset/helper workflow. When agents must be mutually untrusted, make that an explicit separate-box
use case with its own product contract.

Route sharing does not make the broker a general forward proxy. Admission remains bound to the
run, provider/account routes, allowed upstream request shapes and cleanup lifecycle.

**Why:** The user chose the pragmatic long-term design: “All selected teammates share a box-level
trust boundary, while actual credentials remain outside it.” They explicitly rejected elaborate
security boundaries between cooperating models and reserved separate boxes for mutually untrusted
agents.

**How to apply:**

- Resolve all selected provider/account routes before launch and start one broker for the run.
- Keep real reusable keys out of environment variables, mounts, generated provider configuration,
  argv, logs, and transcripts; use public native selectors plus private namespace admission, or
  temporary route capabilities for the separately brokered MCP boundary.
- Make direct, loop, preset, helper, consult/delegate, ACP/editor, remote, and restricted workflows
  consume the same route plan instead of refusing merely because more than one teammate exists.
- Keep provider request shapes behind their adapters and bind each capability to an exact upstream;
  do not expose arbitrary destinations.
- Apply the same run-boundary pattern to remote tool credentials where practical, while keeping a
  tool route distinct from a provider/account route.

## Changelog
- 2026-10-17 — the read-only and bare modes were removed, so the restricted-mode notes below are
  history; no rule change.
- 2026-10-09 — swept native broker, selected account plan and teammate fixtures. Updated native
  admission wording to namespace/public selectors; separate MCP stand-in semantics are unchanged.

- 2026-09-22 — rechecked the selected-route boundary and restricted composition: direct Claude
  readonly/filtered runs now share the broker plan and receive only a substitute. The older
  restricted-mode limitation below is historical; bare and restricted remote-session policies
  still refuse filtered. No rule change; the existing broker checks remain authoritative.
- 2026-09-19 — the violations are fixed: one plan of provider routes per run (lead, peers, roles),
  served to direct, loop, preset, consult/delegate, ACP and remote-session runs; the check runs the
  teammate-shape, mixed-provider and per-box-account tests. A box holds one account per provider
  (one `~/.<provider>` home), so "several accounts of one provider" means several boxes — loop
  rotation, ACP switches, sessions — each with its own broker. Restricted modes still refuse a key
  because they cannot use filtered networking yet (owned by
  `2026-09-15-qualify-read-only-and-bare-modes-across-provider`).
- 2026-09-15 — created from the explicit multi-account broker decision. Swept
  `internal/box/credential_broker.go` and `internal/box/network_bundles.go`: the current code selects
  one direct candidate and refuses presets, peers, ACP/remote, restricted and mixed-account runs.
  The violations are owned by queued task
  `2026-09-15-explain-protected-api-key-accounts-plainly-in-la`; remote MCP credential projection is
  separately owned by `2026-09-15-keep-remote-mcp-credentials-outside-agent-boxes`. No runtime code
  changed in this rule task.
