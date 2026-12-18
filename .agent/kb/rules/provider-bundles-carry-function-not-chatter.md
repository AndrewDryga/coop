---
name: provider-bundles-carry-function-not-chatter
description: a provider bundle grants what the client needs to function; the client's own update/telemetry chatter is switched off in the box, never granted and never hidden
scope: security
sources: [internal/agent/network_bundle.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/codex_test.go, internal/agent/antigravity.go, internal/agent/grok.go, internal/agent/locked_clients_test.go, internal/mcp/mcp.go, internal/cli/provider_network_live_e2e_test.go]
check: "go test ./internal/agent -run 'TestProviderBundlesCarryFunctionNotChatter|TestManagedClientDefaultsAreBoxOnly|TestCodexManagedLayersKeepTheBackgroundServerOff|TestNetworkBundlesChangeOnlyWithANewVersion'"
updated: 2026-12-18
---

# A provider bundle carries function; a managed client's chatter is switched off, not granted or hidden

A core provider bundle holds exactly the endpoints the selected login needs to WORK: the model
API, the token endpoint, and a capability the login turns on by default (Claude's connector proxy
`mcp-proxy.anthropic.com`). It never holds the client's own release feed, package registry,
installer or telemetry intake (`raw.githubusercontent.com`, `registry.npmjs.org`, `api.github.com`,
Datadog, Sentry, `ab.chatgpt.com`). That traffic is stopped at its source with the client's
documented controls, projected box-only — never written to a host settings file — and a request
that still arrives is a real refusal: recorded, visible in `coop net inspect`, explainable, and
eligible for the ordinary `box.egress_rules` + `coop approve` path. co:op keeps no hostname
list that suppresses a denial.

**Why:** the first filtered `coop claude` hello-and-exit run (task
`2026-09-10-make-network-inspection-destination-first-and-ex`) retained DNS refusals for
`mcp-proxy.anthropic.com`, `raw.githubusercontent.com`, `registry.npmjs.org` and
`http-intake.logs.us5.datadoghq.com`, and the inspect view offered to add each to
`box.egress_rules`. The two easy fixes were both wrong: granting all four to silence the run would
have handed every session a host that delivers arbitrary repository content and arbitrary packages,
and filtering the four names out of the report would have hidden a later, deliberate `curl` to the
same hosts. The proxy was the one genuine provider capability; the other three were the client
talking to itself.

**How to apply:**
- Adding a host to a bundle needs an answer to "what does the login fail to DO without it?". A
  feature that is on by default for that login qualifies (the connector proxy); "the client asks
  for it" does not. Bump `NetworkBundleVersion` with the content, and the digests in
  `TestNetworkBundlesChangeOnlyWithANewVersion` with it: the same version with new content fails
  that test as integrity drift.
- Stop chatter with the client's own controls, read out of the LOCKED version (strings in the
  binary, then the vendor docs), and project them box-only: Claude through `BoxEnv`
  (`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, `DISABLE_UPDATES=1`), codex through the generated
  `config.toml` overlay (`check_for_update_on_startup`, `analytics.enabled`, the three `otel.*`
  exporters) and its managed layer's `features.daemon_auto_start = false` (a background server
  with its own updater), grok through `BoxEnv` (`GROK_TELEMETRY_ENABLED=false`). Antigravity has
  no such control outside ACP (`agy acp --disable-telemetry`): the read-only locked install stops
  its updater, its update host is never in a bundle, and its headless telemetry to
  `play.googleapis.com` is a real refusal in a filtered run.
  `EnsureDefaults` writes the host profile for first-run prompts only; a managed control there
  would be a host edit the user never asked for.
- Prove the control keeps the login functional on that exact version: inference, the OAuth
  refresh and the default-on capability (Claude's connector eligibility never consults the traffic
  mode). The live probe then pins the silence: no retained refusal of a chatter host after a
  hello-and-exit session (`verifyProviderNetworkLiveSilence`).
- Never add a denial filter keyed by hostname, and never present box defaults as qualification:
  prove the supported login on the exact pinned client with the live network probe.
- A default-on FEATURE whose traffic no control can switch off, and which a bundle must not carry,
  has a third answer: broker exactly what it fetches, credential-free. Codex's curated plugin store
  is the case — with an API key it looked up chatgpt.com, github.com and api.github.com on every
  start (16 refusals a run), and only `features.plugins = false` silenced it, which would have
  taken a working, vendor-documented feature away. co:op instead fetches those PUBLIC bytes for it
  through narrow native broker routes (`internal/agent/codex.go` `codexBrokerRoutes`): the featured list
  and one repository's git fetch, each an exact method and path, with no credential sent and any
  the box offers refused. The hosts stay OUT of the agent's policy, so a request the routes do not
  name is still a real, visible refusal. Reach for this only when the capture proves the native
  request can be mediated without broadening its destination authority. Match the QUERY too, not just
  the path: git's discovery path serves a fetch and a push by query alone. The tradeoff to state
  plainly: those routes are a narrow outbound channel to a host the box otherwise cannot reach, so
  keep the request lines exact and the request body small (1 MiB), and let every refusal on them be
  recorded like any other. The native broker now intercepts only its declared original TLS
  origins using a run-local CA; no base-URL override or Git rewrite is required. Unrelated
  destinations retain the ordinary network policy.

Background: [[restricted-networking]] (bundles are one of five layers),
[[mcp-authority-projection]] (the overlays are projections of the host profile, never edits).

## Changelog
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI. Recorded that agy has no update or headless
  telemetry switch (`antigravityAgent.UpdateControls`, `BoxEnv`): filtered runs refuse its telemetry.
- 2026-10-19 — the version-moves-with-content rule is now checked by
  TestNetworkBundlesChangeOnlyWithANewVersion (added to `check:`), not by the host store.
- 2026-10-16 — the overlay's update check never reached Codex 0.159.2's background server. Its
  interactive screen starts one by default (any `-c` or `--profile` skips it), and the server's
  updater, five minutes in, downloads `chatgpt.com/codex/install.sh`, runs it with `/bin/sh` and
  restarts the server on the newest Codex: a client co:op never qualified, running in the box.
  Where the native broker carries the Codex account, its proxy refuses that undeclared
  chatgpt.com path; in an open box without one, nothing stopped it. Switched off at the source
  with `features.daemon_auto_start = false` in the image's and the broker's managed layer;
  `TestCodexManagedLayersKeepTheBackgroundServerOff` joins the check. Swept the other three
  adapters' homes on one Mac for the same per-home client copy: none (Grok's largest extra is
  17 MB of bundled skills and a ripgrep, Claude's a 14 MB plugin clone).
- 2026-10-09 — swept native Codex routes and request validation after original-origin TLS
  mediation replaced base-URL/Git rewrites. Public downloads remain credential-free and exact;
  unrelated requests remain subject to the run's ordinary policy.
- 2026-10-01 — removed the obsolete Gemini filtered-run exclusion after the strict network
  suite passed all four pinned providers, including Gemini prompt, resume, MCP and silence checks.
  Swept the four adapter bundles and the shared network verifier; no denial suppression added.
- 2026-09-20 — a third answer beside grant-or-switch-off: broker the fetch credential-free, proved
  on Codex's curated plugin store (no warning, no denial, the store still syncs).
- 2026-09-19 — Grok's launch-time update check is off too: `GROK_DISABLE_AUTOUPDATER=1` in its
  BoxEnv and, with every adapter's update controls, in every co:op image.
- 2026-09-18 — the 2026-09-10 sweep missed grok: its pinned 1.0.25 client, telemetry on, looked up
  api.mixpanel.com, grok.com and api.x.ai up to 128 times a prompt, tripping the burst alert and
  dropping detail. `GROK_TELEMETRY_ENABLED=false` (read from the binary, proved in two filtered
  runs) silences all three; the unit check and the live probe now count `mixpanel.com` as chatter.
  Re-swept every adapter's BoxEnv/overlay: claude, codex and gemini switch update checks and
  telemetry off; grok switches telemetry off, and its launch-time update check
  (`GROK_DISABLE_AUTOUPDATER`, unset; the pinned client makes none in a filtered box) is left to
  task 2026-09-15-use-one-qualified-provider-client-set-in-every-b, which disables self-update.
- 2026-09-14 — observed Grok's device login request to `auth.x.ai` denied by the filtered gateway,
  added that required token endpoint under a new bundle version, and pinned Grok's exact core set.
- 2026-09-13 — updated the current approval path to the top-level `coop approve` command.
- 2026-09-10 — created with the fix. Swept every `NetworkBundle` (claude, codex; gemini/grok
  refuse) against the chatter list: 0 violations after adding the connector proxy under
  `2026-09-10.1`. The `check:` pins bundle membership, the four upstream control names and that the
  host files stay unwritten; the live silence probe rides `providerlivee2e`.
