---
name: delegate-routine-work
description: "In a cost-conscious preset, give routine work and large inputs to the designated worker model"
scope: agent-workflow
sources: [AGENTS.md, .agent/presets/frontier/preset.yaml, .agent/presets/frontier/roles/lead.md, .agent/presets/frontier/roles/fast.md, internal/preset/contract.go, internal/preset/template.go]
check: none
updated: 2026-12-27
---

# Give routine work to the designated worker model

**Why** — The owner wants DeepSeek to handle routine work and large inputs in
the personal cyber preset. A cheaper model saves little if the lead reads all
the logs, implements the change and delegates only test scaffolding.

**How to apply** — When a preset has this cost goal, route bulk reading and
diagnostics to a read-only role on the worker model. Give implementation,
focused tests and revisions to a single writer on that model. Ask for short
results with precise references so the other models can plan and review
without repeating the investigation.

The lead may make a tiny edit directly when handing it off costs more than
doing it. Keep final review, required checks and commits with the lead.
Respect the project's write permissions and each role's scope.

## Changelog

- 2026-12-27 — Reviewed all six sources. The generated contract already gives
  the lead a small-edit exception. The frontier and starter presets have their
  own role choices. Updated the personal preset's routing hints and prompts.
  Choosing the cheaper handoff depends on the task and requires review.
