---
name: box-logins-device-code
description: "boxed agent logins use device-code/paste flows; browser OAuth hangs in a container"
scope: box
sources: [internal/box/apple_admission.go, internal/box/apple_test.go, internal/box/network_qualification_live_test.go, internal/agent/codex.go, internal/agent/claude.go, internal/agent/antigravity.go, internal/agent/grok.go, internal/box/run.go, internal/box/login_test.go, internal/box/filtered.go, internal/box/derived_image.go, internal/box/network_bundles.go, internal/box/network_bundles_test.go, internal/cli/commands.go, internal/cli/commands_test.go, internal/cli/launch_box.go]
check: "none"
updated: 2026-12-26
---

# Agent logins in the box use device-code flows, not browser OAuth

The box is a headless container: it has no browser, and an agent's default
localhost OAuth redirect can't reach the host browser — so browser-based login
hangs.

- **codex** — `coop login codex` runs `codex login --device-auth` (prints a URL +
  code to open on any device). Plain `codex login` (browser/localhost redirect)
  hangs in the box.
- **claude** — `coop login claude` runs `claude auth login`; Claude Code's sign-in is a
  paste-a-code flow, not a localhost redirect, so it works in the box — and unlike a bare
  `claude` it re-authenticates even when you're already logged in.
- **antigravity** — `coop login antigravity` runs `agy acp --login`: agy prints a Google link and
  takes the pasted code, so it works in the box. An API key comes from the coop env file
  (`GEMINI_API_KEY`); `coop login` has no key prompt.
- **grok** — `coop login grok` runs `grok login --device-auth`, same shape as codex.

**Why:** a container can't open a browser or receive a localhost OAuth redirect.

**How to apply:** for any new boxed agent login, prefer a device-code / paste-token
flow over browser OAuth. Not mechanically lint-checkable, so it lives here.

Sign-in must not depend on a project's database, MCP servers, instructions or preset. Do not mount
the project into the login cwd, build its image, publish its development ports or start its services. Preserve
a fresh private sign-in staging home and network admission. Publish only credential artifacts into
canonical host storage after success; never reuse a repository's coding home for account login.
`TestLoginOnlyMountsSelectedCredentialAndManagedSettings` pins the selected sign-in boundary.
Use a container-only scratch cwd, not HOME, so native project warnings do not misdescribe login.
A filtered capture with service grants cannot run without service bindings: refuse it before
runtime setup rather than starting services or silently changing the admitted policy. The operator
can sign in from a project with a service-free policy; never change network posture automatically.

On Apple Container a filtered sign-in needs the guest guard even with no repository mounts.
Use the same network-only admission as a draft. Keep the refusal if the guard is missing.
Testing a client with an existing account skips this startup path.

## Changelog
- 2026-12-26 — Checked all four providers. They share the same Apple guard selection.
  TestAppleGuardPlan covers open and filtered login. TestRestrictedNetworkRuntime exercises
  a fresh named sign-in home, client startup and allowed and denied traffic in a real Apple VM.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: `antigravityAgent.Login` is agy's paste-a-code
  Google sign-in; the API-key prompt is gone.
- 2026-10-17 — the 2026-08-09 sweep entry names each adapter's `Login()` without line numbers.
- 2026-10-09 — swept four adapters and host sign-in publication. Corrected Gemini host API-key
  guidance and canonical staging; coding homes contain public selectors, not login authority.
- 2026-09-14 — fixed the ordinary-network login path to select the shared client image instead of
  a project's toolchain image. Reproduced with Blitz Infra's image, which had Claude and Gemini
  but no Grok. Also stopped filtered admission from requiring Grok's old credential before its
  login can replace it. Focused CLI and network-bundle regressions cover both failures.
- 2026-09-13 — reproduced Gemini 0.59's failed-save/relaunch loop and rejected MCP field. Swept all
  four login adapters and the shared launch path: isolated login from project setup, retained
  managed defaults and native manual auth, and pinned the selected writable home without repo mounts.
  Board sweep also caught and pinned the ordinary stale-image rebuild and filtered project-image /
  service-grant paths; login skips builds and refuses service-bearing filtered captures before setup.
- 2026-06-14 — created
- 2026-06-17 — revised
- 2026-08-06 — card metadata added (format v1); body unchanged
- 2026-08-09 — validate-on-write backfill: read every agent's `Login()` in internal/agent/{claude,
  codex,gemini,grok}.go. 0 violations — claude (`claude auth login`), codex
  (`codex login --device-auth`), and gemini (bare `gemini`, first-use OAuth) match the card exactly.
  1 coverage gap (not a code violation): grok's `Login` (grok.go) also correctly implements
  `grok login --device-auth`, but grok isn't mentioned anywhere in the card's per-agent list — it
  was added after this card's last revision. Flagged for the lead as a card update (add the grok
  bullet), not fixed here.
- 2026-08-09 — drift repair from the backfill sweep's findings: grok bullet added (grok login --device-auth, grok.go); sources widened to all four adapters.
