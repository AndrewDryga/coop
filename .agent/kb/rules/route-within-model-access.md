---
name: route-within-model-access
description: "Keep preset work within the account's confirmed access, including helpers and fallbacks"
scope: agent-workflow
sources: [AGENTS.md, .agent/loop.yaml, .agent/presets/frontier/preset.yaml, .agent/presets/frontier/roles/lead.md, .agent/presets/frontier/roles/thinker.md, .agent/presets/frontier/roles/critic.md, .agent/presets/frontier/roles/fast.md, internal/preset/template.go]
check: none
updated: 2026-12-27
---

# Route work within the account's confirmed access

**Why** — A model catalog lists available targets. It cannot establish access to
special programs. The owner clarified that ordinary Astra access covers only
work allowed on the standard model.

**How to apply** — Check the scope before sending work to a lead, helper or
fallback. When a role has standard access, describe its allowed work in both
the lead's routing guidance and the role's own instructions. For example, a
standard reviewer can assess an ordinary defensive fix and its regression
tests. Leave any part requiring special access out of that review and report
the gap. Routing hints alone cannot enforce an account's permissions.

## Changelog

- 2026-12-27 — Reviewed all eight sources. The repository's frontier preset
  and starter template use Astra for ordinary tasks and assume no special
  access. The personal preset needed clearer scope for the lead and its
  Astra reviewer. Determining a task's required access needs review.
