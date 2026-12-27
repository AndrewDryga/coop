---
name: delegate-routine-work
description: "Choose preset roles around the work and keep large inputs with the model doing it"
scope: agent-workflow
sources: [AGENTS.md, .agent/presets/frontier/preset.yaml, .agent/presets/frontier/roles/lead.md, .agent/presets/frontier/roles/fast.md, internal/preset/contract.go, internal/preset/template.go]
check: none
updated: 2026-12-27
---

# Choose preset roles around the work

**Why** — The owner wants DeepSeek to handle routine work and large inputs in
the personal cyber preset. A cheaper model saves little if the lead reads all
the logs, implements the change and delegates only test scaffolding.

**How to apply** — Start with who reads the large inputs, makes the change
and runs the checks. When one model should do all three, make it the lead
and sole writer so it can keep the evidence through revisions. Bring in
read-only advisers for decisions and independent review. Send a concise
question and precise references. Keep the bulk of the evidence with the lead.

If a separate coordinator earns its cost, delegate routine work unless the
edit is cheaper than the handoff. Keep final review, required checks and
commits with the lead. Respect project permissions and each role's scope.

## Changelog

- 2026-12-27 — The owner clarified that new presets need not resemble
  frontier. Rechecked all six sources. A delegate adds another session
  while the generated lead contract still requires final verification.
  The personal preset now keeps routine work in one session. Frontier
  and the starter template retain their distinct coordination roles.
- 2026-12-27 — Reviewed all six sources. The generated contract already gives
  the lead a small-edit exception. The frontier and starter presets have their
  own role choices. Updated the personal preset's routing hints and prompts.
  Choosing the cheaper handoff depends on the task and requires review.
