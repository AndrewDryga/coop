---
name: gemini-effort-thinking-settings
description: Gemini has no effort flag; coop's low/high become per-call system-settings files overriding the client's two thinking family bases — why bases not model names, why only low/high, and the traps
subsystem: agent
sources: [internal/agent/gemini.go, internal/agent/agent.go, internal/agent/target.go, internal/box/run.go, internal/acpctl/control.go, internal/cli/testdata/providerfixture/timeout.go, internal/agent/locked-clients/package.json]
updated: 2026-12-03
---

The pinned Gemini CLI (0.72.0) takes thinking from its settings. Coop maps an effort to it
in `internal/agent/gemini.go`. Fresh offline Linux/arm64 captures on 2026-09-30 prove LOW/HIGH
on the remapped `gemini-3.8-flash` request and budgets of 1,024/24,576 on `gemini-2.5-pro`.
Artifacts `capture-root-gemini-*.log` in dependency task
`2026-09-30-patch-claude-acp-transitive-advisories-with-fres` retain the refusing-listener evidence;
the installed bundle's enum, model aliases and inheritance were re-read. These are not live
provider/model-quality proofs or request-level coverage of every accepted alias.

- **Override the family bases, never a model name.** Every chat model's config chain runs through
  `chat-base-3` (Gemini 3 and Gemma: `thinkingLevel`) or `chat-base-2.5` (`thinkingBudget`). The
  client remaps what it calls: `gemini-3-pro-preview` is sent as `gemini-3.1-pro-preview`, and on an
  API key flash aliases can be sent as the current GA flash (`gemini-3.8-flash`). A setting keyed on
  the typed name is silently a no-op; `customAliases` for the two bases reach whatever is called.
- **Only low and high.** The pinned SDK's `ThinkingLevel` has LOW and HIGH only, and any target can
  land on a Gemini 3 model (remap, auto routing, the 2.5 quota fallback chain), so `medium` and the
  rest are refused by `EffortSpec.Validate` rather than rounded. An effort on a model no base
  reaches is refused too — it would change nothing.
- **Per call, through `GEMINI_CLI_SYSTEM_SETTINGS_PATH`.** One file per level is baked at
  `/etc/gemini-cli/thinking/<level>.json`. The client ignores a system file or ancestor owned by
  a nonroot user or writable by group/others; user-home runtime mounts no longer work.
  Both image builders carry these root-owned `0644` files with root-owned `0755` ancestors. The box's own Gemini
  gets the variable from `MCP` for `cfg.EffortFor`; consult/delegate arms re-choose by `$effort`
  with an `env` prefix, so a lead and a role can think at different levels in one box. A brokered
  run reads its own copies instead: `/etc/gemini-cli/native-broker/<selection>/<level>.json`
  (`geminiBrokerEnv`, `geminiBrokerSettings`), which also pin the auth selection and the update switch.
- **System settings merge objects, replace arrays.** `customAliases` deep-merges over the user's and
  the project's settings, so theirs survive; a `customOverrides`/`overrides` array written at the
  system layer would REPLACE theirs. Hence aliases. The one precedence gap: a `thinkingConfig` a
  user or project pins on a single model is more specific than a base and still wins.
- **Checked before launch.** `ParseTarget` validates what it can see; `box.checkEfforts` validates
  each scoped agent's and role rung's materialized model+effort (a `COOP_GEMINI_MODEL=x/low` default
  never went through the parser); the ACP controller refuses a `set_model` the session's effort
  cannot carry.
- **Test oracle.** The provider fixture reads a gemini call's effort from
  `GEMINI_CLI_SYSTEM_SETTINGS_PATH`, and its `timeout` stub accepts exactly that `env` prefix.
- **Pinned facts, pinned boxes.** Base names, the model list and the LOW/HIGH enum are readings
  of 0.62.0, re-checked in 0.72.0, the version Coop's images run.
  `TestGeminiThinkingIsQualifiedOnTheLockedClient` fails when the locked version moves; re-read the
  new bundle before moving its pin. The `gemini-3-flash` alias has no request-level proof: on an API
  key the client can remap that name to the current GA flash.
- **Probe trap.** `gemini --acp` from the host's Homebrew Node 26 sits silent on stdio; run ACP
  probes in the `coop-clients` image (Node 24), where it answers.

## Changelog
- 2026-12-03 — verified the family bases, request aliases, LOW/HIGH levels and Git shell overrides in the published 0.72.0 bundle.
- 2026-11-24 — refreshed the pin to 0.71.1 after checking the installed bundle and an offline startup.
- 2026-11-17 — pinned facts now name 0.67.0, the locked version, and the brokered settings folder is described (audit K2-3; checked internal/agent/gemini.go and locked-clients/package.json).
- 2026-09-30 — root/ancestor security check reproduced LOW silently becoming HIGH with old
  user-home settings. Moved fixed settings into the image, removed runtime mounts, then captured
  both levels and budgets from the actual nonroot client. Added the new 3.8-flash/3.5-flash-lite aliases.
- 2026-09-19 — every box runs the locked 0.59.0 now; ordinary boxes no longer install `@latest`.
- 2026-09-18 — created with the Gemini effort mapping; the claims above were re-run against the
  pinned client in `coop-clients` (headless, per-call arm, resume, ACP set_model, user/project
  settings), except the `gemini-3-flash` alias noted above.
