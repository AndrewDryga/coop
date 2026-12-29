---
name: provider-client-qualification
description: locked clients, conformance rows, on-demand live suites and the client bump procedure
subsystem: agent
sources: [internal/agent/locked_clients.go, internal/agent/model_catalog_test.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/grok.go, internal/networkgateway/native_client_requests_test.go, internal/agent/locked-clients/package.json, internal/agent/locked-clients/package-lock.json, internal/box/locked_image.go, internal/box/image.go, internal/box/gitenv.go, Makefile, internal/cli/provider_live_e2e_test.go, internal/cli/provider_loop_live_e2e_test.go, internal/cli/provider_resume_live_e2e_test.go, internal/cli/provider_network_live_e2e_test.go, internal/cli/provider_consult_live_e2e_test.go, internal/loop/provider_accounts_live_e2e_test.go, internal/acpproxy/e2e_test.go, internal/box/credential_broker_test.go, internal/box/locked_client_fixture_e2e_test.go, internal/box/skills_runtime_e2e_test.go, internal/box/native_roles_runtime_e2e_test.go, internal/box/mcp_runtime_e2e_test.go, internal/testutil/liveprovider/contract.go, internal/testutil/liveprovider/credentials.go, internal/acpctl/network.go, internal/acpctl/control.go, internal/acpctl/visible_selects.go, internal/box/mcp_broker_test.go, internal/ladder/limit_test.go, internal/cli/scripted_skills_process_e2e_test.go, internal/cli/scripted_mcp_process_e2e_test.go, internal/box/testdata/mcpprobe/main.go]
updated: 2026-12-29
---

**One manifest.** `locked-clients/package.json` + `package-lock.json` (embedded) and each adapter's
`LockedClients` (npm packages, or a native artifact with its SHA-256) are the only client
declaration. A native artifact is a plain `.gz` binary or one named `Member` of a `.tar.gz`; its
URL must equal the provider's entry in `nativeArtifactPath` for the platform, and the image
extracts only that member, after `sha256sum -c`. `lockedClientParts` renders the one client layer both images install — the base
(`baseImageDefinition`) and the filtered client image (`lockedImageDefinition`) — so ordinary,
filtered, login, loop, preset, consult/delegate and ACP boxes run the same bytes. Launchers live in
`agents.LauncherDir` (`/opt/coop/bin`), first on PATH, so an asdf shim cannot shadow a client; they
exec absolute paths on the image's own Node. Each adapter's `UpdateControls` switch its updater
off in every image; the environment ones (Claude, Grok) also ride BoxEnv, and the home overlay
covers Codex in images co:op did not build. Antigravity has no switch: its read-only install is what
stops agy's updater, and its `UpdateControls` carries only the launcher's family setup
(`/etc/coop/antigravity-family.sh`). A project image built on
`COOP_BASE_IMAGE` inherits all of it; one on another base brings its own, unqualified clients.

The base image stages its embedded files under a private temporary root. `COPY system/ /`
imports source directory and file modes, so the entries *inside* that root must be reset to
0755 directories and 0644 files after staging: under `umask 077`, inheriting 0700 for
`system/etc` makes `/etc` root-only in a non-root box. Keep the outer root 0700. The
filtered client image uses a separate tar context whose file modes are explicit. The
staging regression runs under a private umask. A rebuilt Ubuntu image confirmed
`/etc` is 0755 and Codex, Claude and Grok launch as a non-root user.

A live-suite child running a brokered API key must receive the host's
`NetworkStateHome`, so `ChildEnvironment` selects the filtered credential gateway.
This applies to both native-resume stages, not only the ordinary prompt suite;
signed-in accounts keep their open path. The selected credential kind is determined
from the real host config before the isolated child starts.

**Live runs.** The live suites are on-demand Make targets that call real models; run them last,
after other engineering. Included subscription access needs no additional spend permission;
unknown API-key billing or paid overage does. Credentials being present does not prove an
account's billing allowance. A strict `-all` run fails on any skip, and each passed row names the
CLI version the provider ran. Only second-account recovery reports `not_configured` (fewer than
two configured accounts), never a pass implied by a missing prerequisite; an unreadable account
catalog fails. A passing run proves that run on that host's platform, not the next client pin or
macOS/Linux-arm64 parity.

**Permanent policy.** Live-provider evidence is never build or release permission, and no report
of it is committed: the saved record went stale with the next pin and turned every release into a
waiver request. A missing live run is reported as unverified, not waived. Ordinary tests keep
locked-client integrity; there is no release-number allowlist. Local restricted-network, kernel,
approval identity and credential-lease admission checks remain mandatory.

Live harnesses route brokered API keys through the host's filtered gateway automatically, using
`BrokersKey`/`AnyBrokersKey` and `NetworkStateHome`; native sign-ins retain the open path except
the explicitly filtered network suite. One brokered key filters the entire consult/delegate ring.
Prepare projects selected host-vault keys outside mounted homes, honors default-env precedence,
and fingerprints only selected authority. `NetworkStateHome` lets the child select filtered mode, but each direct consult/delegate
`box.Run` (version probe and peer edge) must separately admit the actual launch with
`box.AdmitNetwork` and pass its `CapturedEgress`. The edge wrapper is an agent command for the
broker's credential boundary. Filtered launches cannot use `--cidfile`; supervisor-label cleanup
still owns them. Mark an attempt only after admission, so an admission failure is not reported as
a model run. Isolated ACP homes link Docker CLI plugins so their filtered setup can find Buildx;
filtered launches admit the supervisor's `--label`.

The filtered Grok live suite must renew a selected, renewable trusted source login *before*
the harness fingerprints and projects it. Its child receives only an access token, so Grok's
one-hour restricted admission needs that copy to remain valid through the bounded child run.
The network suite checks the admission horizon plus its child window; a login without refresh
authority retains a `credential_refresh_required` prerequisite skip. This is harness setup,
not a relaxation of the product's admission horizon or permission to copy refresh tokens.

A filtered singleton's toolbar has NO Preset dropdown when the repo's only preset needs another
provider: the supervisor freezes the scope to the one brokered provider (`LimitNetworkTargets`), so
`networkPresetAllowed` filters a codex-led preset out, its selector collapses to sole-"none", and
`visibleConfigOptions` hides it. Correct, and the ACP conformance test now expects it for a filtered
session (an OPEN singleton still shows every repo preset, unfiltered by lead capability).

**Conformance rows** (D = deterministic in `make check`; R = the real pinned client, run OFFLINE in
the locked image with `--network none` — free, but outside `make check` because it needs the image
`coop net setup` builds. Run the R suites before any paid one: a red there costs nothing.
L = a live assertion implemented in the harness, not a claim that it has run successfully; all
four providers except unavailable second accounts):

The three R probes bind-mount synthetic files from `t.TempDir()` into the locked client image,
which runs as `node`. Go keeps the enclosing test directory private; under host umask 077, the
returned bind-source leaf and nested fixture paths also become unreadable to `node` on direct
Linux Docker. Make the entire synthetic source tree traversable/readable only after writing it
(`readableLockedClientFixture`), while keeping the enclosing test directory private, the bind
read-only and the client unprivileged. A Mac pass at umask 022 does not prove Linux/umask 077.

- start — D `TestProviderScriptedDirectMatrix` (including headless runtime/cwd/exit/cleanup), ACP switch matrix;
  L `provider-live-e2e-all`, `acp-e2e`.
- resume — D `TestResume`, fork session process, ACP target replay, consult continuity;
  L `provider-resume-live-e2e-all`, `provider-network-live-e2e-all`.
- cancel — D DirectMatrix "cancellation", `TestScriptedACPCancelAndContinue`; L `acp-e2e`.
- model + effort — D DirectMatrix argv/env, loop lifecycle matrix; L `provider-live-e2e-all` given
  an explicit registry-ordered `provider:model/effort` list (each adapter's `ExampleModel` at `high`).
- skills — D `TestSynthSkillsMounts` (the mount plan) AND
  `TestProviderScriptedSharedSkillsReachEveryCapableClient` (process level, per provider): the repo's
  shared `.agent/skills` reaches each skills-capable client at its OWN home's `skills` folder
  (`$HOME/.gemini/skills` for Antigravity),
  writable, from a synthesized copy — and is absent for a client that does not discover skills. The
  provider fixture now pins that shape (`validateSkillsMount`), so the mount cannot change silently.
  R `skills-e2e` closes most of the other half — that each client reads that directory — by asking
  the client itself, offline: codex `skills/list` over its app-server stdio JSON-RPC and `grok
  inspect --json` NAME the skill, so those two are real discovery proofs. Antigravity has no offline
  row yet.
  Claude is weaker and labelled so: it has no offline command that reports loaded skills (`claude
  skills list` needs an account), so the row runs `plugin validate ~/.claude --json --strict`, which
  proves its tooling finds and parses `skills/` at the mounted layout, not that its runtime loads it.
  Two guards keep a row from passing for the wrong reason: the probe runs from a working directory
  that is NOT the home, because all of these clients also discover `<cwd>/.<agent>/skills` as a
  project skill and report the same absolute path (a probe run from `$HOME` would keep passing for a
  client that dropped the user-level root — the regression the test exists to catch); and a decoy at
  `~/.<agent>/notskills` must appear in NO report, written in the shape that client would report
  (frontmatter-less for claude, or the guard rules out nothing). Move the real skill off the mounted
  path and every row fails.
- MCP — D per-route unit tests (claude's `--strict-mcp-config` argv among them) AND
  `TestProviderScriptedSharedMCPReachesEveryClient` (process level, per provider): an operator's
  shared MCP file reaches every client, read-only, at a path that client reads. Asserted on the
  SERVER NAMES the generated config carries, which the provider fixture captures at launch time —
  coop deletes those files when the run ends, so a test that looked afterwards would find nothing.
  L `provider-loop-live-e2e-all` (co:op's task tools) and `provider-network-live-e2e-all` (mandatory
  controlled shared stdio tool call, all providers). R `mcp-e2e` proves the client then REACHES the
  server, for codex and grok (Antigravity has no offline row yet): a stdio server is a child
  process, not a network peer, so this
  runs offline. The witness is the server itself (`internal/box/testdata/mcpprobe` logs every
  JSON-RPC method it receives). What separates a real handshake from an announced one is ORDER, not
  presence: the probe sits on its initialize RESULT and logs `answered initialize` only after writing
  it; a concurrent reader timestamps receipt, so a pipelined `notifications/initialized` lands
  before that line and fails. This proves response ordering, not the client's private read state.
  Presence alone proves nothing — a client could write both back to back, which is
  what the codex driver here does deliberately. The configs come from co:op's own adapters
  (`agents.Agent.MCP`), not hand-written, and codex connects from NO `codex mcp` subcommand — `mcp
  list` prints config without launching anything; its app-server's `mcpServerStatus/list` launches
  them. The failure path is IN the suite: each row re-runs with an empty `mcpServers` and nothing may
  start.
  **Claude's connection is still LIVE-only and cannot be probed offline: co:op hands it servers with
  `--mcp-config` on the main invocation; `claude mcp list` rejects that flag outright, accepts and
  ignores it before the subcommand, and otherwise reads the `mcpServers` key of its own user config.
  co:op DOES write that file (onboarding, bypass and trust keys, under CLAUDE_CONFIG_DIR) but never
  writes servers into it.** Its actual shared-tool call is required by the live network suite.
  That witness sits in the isolated provider profile and is cooperative compatibility evidence,
  not model-resistant attestation. Missing, wrong-tool, duplicate and cross-process witnesses fail.
- tool lifecycle — D `loop/streamjson_activity_test.go` per provider; watchdog process test now
  covers a silent start (`TestProviderScriptedLoopWatchdogProcess`,
  "no first output from <provider> rotates and completes") plus grok's foreground-tool and tool-cap
  cases — a start timeout is read from each client's OWN first-output shape, so one provider going
  quiet proves nothing about another. L `provider-loop-live-e2e-all` now feeds native output
  through production `IterationCommand` and the production lifecycle decoder, requiring paired
  tool events and exactly one successful terminal event, independent of task-MCP completion.
- quota classification — D pinned ACP signals per provider (claude `errorKind=rate_limit`, codex
  `usageLimitExceeded`, antigravity `RESOURCE_EXHAUSTED`, grok `http_status=402`), ACP rate-limit recovery,
  AND `internal/ladder/limit_test.go` over REAL captured prose: claude's weekly subscription limit,
  codex's usage-limit and model-at-capacity notices, a Google model's output limit and max-tokens finish
  reason, plus negatives (a 429 inside a larger number, a `codexErrorInfo` field NAME alone).
  The loop fixtures printing generic text is CORRECT, not a gap: `ladder.DetectIterationLimit` is
  provider-agnostic prose matching, so the fixture proves the loop's REACTION (rotate account, then
  provider) while the ladder corpus proves DETECTION against what the clients really emit.
  **Open: no captured loop-path sample for grok's credits exhaustion — its 402 is pinned only on the
  ACP path, and its 429 reads as "Rate limited", which the broad keyword case covers. No live proof:
  a real limit cannot be triggered on demand.**
  **agy's ACP error report is ordinary message text.** A failed turn is an `agent_message_chunk`
  ("⚠ agent executor error: …") and then `end_turn`, and a model can write the same line. What tells
  them apart is the `usage_update` with `_meta.antigravity.turnUsage` that follows every model reply
  and never agy's own error (`ACPModelReplied`). `messageId`, stderr and the stop reason do not.
  Recorded updates: `internal/agent/testdata/antigravity-acp/`. Capture them again on an agy bump: if
  the token counts stop, an answer that ends with the line counts as a failure again; if they start to
  follow errors, a limit no longer rotates. A reply for which the API reports no usage gets no
  `turnUsage` either, so it still reads as a failure.
- helper discovery — D consult/delegate/preset/native-role matrices; R `native-roles-e2e`
  (Codex checks its user-level role directory through rejected parser canaries, and Grok reports
  the role by name; Antigravity has no offline row yet. These probes run outside the home so
  project scope cannot answer for it. Claude's `plugin validate` is handed its role directory
  explicitly: it proves syntax, not automatic user-level discovery.
  No paid call);
  L `provider-consult-live-e2e-all`
  (wrapper called directly), plus `provider-delegate-live-e2e-all`: the same four-edge ring in
  delegate mode, exactly one requested file, no extra/ignored/staged/committed mutations.
- account switching — D DirectMatrix account selection, ACP rotation, AND
  `TestProviderScriptedLoopRotatesAccountsBeforeProviders` (process level, every provider): a limit
  on one account rotates to the SAME provider's second account before any other provider, and each
  hop is recorded against the account that actually hit it. The order is the claim — reverse the
  ladder and it fails. Loop-path rotation was claude-only before, proven through its structured
  credit-limit stream, which left the ORDER untested for the other three.
  L `provider-accounts-live-e2e-all`: real controller, two distinct configured compatible accounts,
  invalid synthetic first copy then unchanged second copy, at most two work launches. Strict
  telemetry must show authentication then success on the expected accounts; one exact committed
  task must finish. Fewer than two is `not_configured`; expired/unsafe/incompatible pairs fail.
- clean completion — D loop lifecycle matrix; L `provider-loop-live-e2e-all`.

**Bumping a client.** Edit `package.json` and regenerate the lock (`npm install
--package-lock-only --ignore-scripts --registry=https://registry.npmjs.org` in `locked-clients/`);
move the adapter's `LockedClients` (versions, platform paths; Grok's and Antigravity's URLs and
digests) and any `NetworkBundle` source URLs; re-read what the pins encode (the captured
`login-failures` and `grok-*-tools.jsonl` fixtures), and run the affected deterministic
closure/request/adaptor tests. Offer the smallest affected live check with its scope and billing
clear; a missing live run is reported, not waived.
`validateClientClosure` also pins Playwright's version.
`internal/agent/testdata/acp-session-new/` holds each pinned adapter's `session/new` result,
captured offline with synthetic API keys; recapture it on a bump so
`TestPinnedClientCatalogsReachTheLaunch` reads the catalog the new client offers.
A bump also re-reads how each client runs its shell tool: a client that resets
`GIT_CONFIG_GLOBAL`, the system file or `core.hooksPath` for its commands hides the box identity or
skips co:op's `prepare-commit-msg` hook.

A brokered client's request shape is pinned too: `TestCredentialBrokerRoutesAdmitWhatThePinnedClientsSend`
holds the request line each client version really sends (a synthetic fixture once hid that Claude
posts `/v1/messages?beta=true`, so every brokered Claude request was refused). Re-capture on a bump,
offline: run the client in the locked image with `--network none`, a tiny local listener that
logs `method url` and answers 403, and the client's base URL pointed at it — Claude
`ANTHROPIC_BASE_URL` (and claude-agent-acp's bundled SDK `claude` directly), Antigravity
`GOOGLE_GEMINI_BASE_URL` with `GEMINI_API_KEY` and `"modelProvider": "gemini"` in
`antigravity-cli/settings.json`, Codex its managed config's `base_url`. Also re-verify that the
pinned codex still loads `/etc/codex/managed_config.toml` over `-c`, project and user config: the
broker's Codex provider rides that file, and so does `[features] daemon_auto_start = false`. Check
that key still exists (`codex-rs/features/src/lib.rs`): on 0.159.2 and 0.166.0 it defaults on, and the first
interactive start in a home without `-c` or `--profile` copies the whole client package (382 MB)
into it under `packages/app-server-daemon` and runs a self-updater beside it; later starts reuse
the copy. Any `-c` (co:op's effort flag, the API-key setup) or `--profile` already skips the server,
so a live check needs a plain ChatGPT-login start with no effort, or it passes for the wrong
reason. A sign-in client's native routes are captured the same way, through its own proxy: run
it in the locked image with `--network none`, its broker seed home (the adapter's
`NativeCredentials().Broker.Seed`), `HTTPS_PROXY` at a local listener that answers CONNECT and
terminates TLS with its own CA, and that CA in `SSL_CERT_FILE` and `NODE_EXTRA_CA_CERTS`, as the
box sets them. Answer the requests the client needs to go on (Codex: account discovery and one
Responses stream) and page the lists it pages: a listener that answers 403 to everything hides
every request that only follows a real answer. That is how Codex 0.159.2's second catalog page
(`pageToken` on `ps/plugins/list` and `installed`) and Grok 1.0.44's bare credential-free `GET /`
were found (`TestNativeBrokerAdmitsThePagesAndProbeThePinnedClientsSend`). MCP routes are pinned the same way
(`TestMCPRoutesAdmitWhatThePinnedClientsSend`): point each client (and claude-agent-acp's bundled SDK
`claude`) at a local endpoint that answers `initialize`/`tools/list` and logs `method url` plus the
Authorization shape — claude `--mcp-config` with `headers.Authorization: "Bearer ${VAR}"` (it ignores
`bearer_token_env_var`), codex `config.toml`, agy `config/mcp_config.json`, grok `config.toml` — and move
the pins. 2026-09-19: every client sends POST (initialize, notifications, tools) and GET (the stream)
to the exact path with the bearer. Header secrets are pinned beside them: servers with
`X-Api-Key: ${VAR}` and `X-Auth: Token ${VAR}` rendered by co:op's own renderers (Codex takes only the
first; co:op refuses text before a reference for it), and every client sends the header's text with
the value in place. Capture grok with a fake `XAI_API_KEY` and `-p`, not `grok mcp doctor`, which
probes OAuth discovery paths and GETs the endpoint without the configured headers.

Traps: the strict suites fail on any skip, so every provider needs a signed-in default account whose
access token outlives the run (a Claude or Grok token hours old is skipped as refresh-required —
one real prompt refreshes it); open-network suites run whatever image `COOP_IMAGE` (shell or
coop.conf) or a custom `COOP_BASE_IMAGE` names, while filtered suites refuse `COOP_IMAGE`, so
clear both to check co:op's own pinned clients; a changed client layer makes every
host re-run filtered setup once — a filtered launch does it itself, an editor session refuses until
`coop net setup`.

The live loop verifier snapshots Git administrative state before the box commits. A different
box umask can change permissions on Git's rewritten ref and index files; co:op's
`prepare-commit-msg` hook must preserve `COMMIT_EDITMSG`'s original private mode too. The
verifier tolerates safe permission-bit drift on allowlisted mutable Git files but rejects
executable or world-writable modes, retaining their paths/types and exact semantic commit,
reflog and index checks.

## Changelog
- 2026-12-29 — agy 1.6.5's ACP updates for a model reply and for its own 400, 403 and 429, captured
  offline with a scripted Gemini API and an API key; the Google sign-in route was not captured.
- 2026-12-26 — Claude Code 2.1.358, claude-agent-acp 0.119.2 (SDK 0.3.355, claude 2.1.355),
  Codex 0.180.0 with codex-acp 2.18.0 and agy 1.6.5. Replayed the offline kit on the old and
  new Linux arm64 images. Claude lists Opus and Sonnet 5.6. The adapter offers Fast by model,
  including on Fable, so select the model first. agy now defaults to Gemini 4 Neon high.
  Its prior default and Carbon still send their original generation paths when selected.
  Refreshed the catalogs and broker captures. Rejected keys, shell configuration and streaming
  still match. Native Codex also requested Statsig bootstrap in this recording. No new network
  permissions were added. Bundle 2026-12-26.1 records the changed versions.
- 2026-12-19 — Claude Code 2.1.353, claude-agent-acp 0.118.1 (SDK claude 2.1.347, package
  0.3.347), Codex 0.178.0 (not 0.179.0: codex-acp 2.16.1 requires ^0.178.0, and npm nests a second
  codex under the adapter otherwise), codex-acp 2.16.1, Grok 1.0.116, agy 1.6.1 (build
  5833254750781440, archives match the vendor manifest's SHA-512), Playwright 1.66.1, and new
  digests for node:26.15.1-trixie-slim and golang:1.27.5-bookworm. Same offline kit on the old and
  new client images, Linux arm64; the kit's copy lives in the 2026-12-12 bump task, and the image
  was built from `lockedImageDefinition`'s context with plain `docker build` under its own tag, so
  no co:op state was touched. Unchanged: every request class through capx (Codex's app-server also
  read `plugins/featured` and `installed?scope=GLOBAL`, both already admitted), API-key and MCP
  lines with header secrets, agy's per-model generation lines, rejected-key output, stream shapes,
  the Codex managed layer, the box git identity in each shell tool, and the Grok and agy
  `session/new` catalogs. Changed: codex-acp folds its two speed switches into the one `fast-mode`
  option with the values `off`, `fast` and `ultrafast`; `fast-mode=on` and `ultrafast-mode` are now
  Invalid params, so `ACPSessionSettings` sends `fast` or `ultrafast` and the control reads those
  values. Claude's `fast` option still takes `on`. The Claude and Codex `session/new` fixtures were
  recaptured (new model descriptions, the Speed option). NetworkBundleVersion is 2026-12-19.1
  because the bundle sources name the client versions.
- 2026-12-12 — Codex 0.177.3 and codex-acp 2.14.1 (which requires ^0.177.3), for GPT-6.3 Astra,
  whose minimal client is 0.177.0. Only Codex changed, so only its rows were rerun: the same offline
  kit on the old and new client images, Linux arm64. Unchanged: the request classes through capx
  for exec and the app-server's `plugin/list`, API-key and MCP lines with header secrets,
  rejected-key output, the managed layer over `-c` with `daemon_auto_start`, and the box git
  identity in the shell tool. Changed: the models query carries 0.177.3, and `plugin/list` no
  longer reads `plugins/featured`. codex-acp now lists gpt-6.3-astra first and makes it the default.
  It accepts that model over `session/set_config_option` (2.14.0 refused it), and the next prompt
  sends it. Its effort option adds `persistent`, which co:op passes through like the other levels.
  R `native-roles-e2e`, `skills-e2e` and `mcp-e2e` pass. The codex `session/new` fixture was
  recaptured.
- 2026-12-12 — the Node base moved to node:26-trixie-slim (Node 26.15.0, Debian 13.8, OpenSSH
  10.0) with the clients unchanged. Same offline kit on the old and new client images, Linux arm64:
  request classes, API-key and MCP lines with header secrets, ACP option sets, rejected-key output,
  stream shapes and the box git identity in each client's shell tool are unchanged; only retry and
  telemetry counts differ, as they do between two runs of one image. R `native-roles-e2e`,
  `skills-e2e` and `mcp-e2e` pass; Playwright 1.66's `install-deps chromium` knows Debian 13 and its
  Chromium launches; `ssh-access-e2e` passes with OpenSSH 10.0 on both ends.
- 2026-12-12 — Claude Code 2.1.346, claude-agent-acp 0.117.1 (SDK claude 2.1.341), Codex 0.176.1
  (not 0.177.3: codex-acp 2.14.0 requires ^0.176.0), codex-acp 2.14.0, Grok 1.0.106, agy 1.5.30,
  Playwright 1.66.0, Node 24.24.0. Same offline method, old and new images through capx and a local
  listener, Linux arm64. Changed: Codex's models query carries 0.176.1 and it no longer has
  `ps/plugins/tooling-state/turtle` (route removed); its `plugin/list` also reads the
  credential-free `plugins/featured`; agy also posts `v1internal:fetchAdminControls` (already
  admitted) and its MCP client no longer probes `/.well-known/oauth-protected-resource`. Unchanged:
  API-key and MCP lines and header secrets, the ACP option sets, rejected-key output, stream
  shapes, the managed layer over `-c` with `daemon_auto_start`, and the box git identity in every
  client's shell tool (agy's `run_command` refuses extra arguments such as `Cwd`). Added the
  `session/new` catalog fixtures.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI. Removed the Gemini overlay, folder-trust control,
  shell-tool gitconfig, thinking-pin and OAuth-history facts; named agy's update control, base-URL
  capture and MCP file; noted that the offline skills, MCP and role rows have no Antigravity probe yet
  (internal/box/*_runtime_e2e_test.go still lists gemini).
- 2026-12-05 — native artifacts may be a `.tar.gz` member (`LockedNativeArtifact.Member`) for the
  Antigravity CLI; URL validation moved into the per-provider `nativeArtifactPath`. Grok's install is
  unchanged. The rendered tar steps were run under GNU tar 1.34 in coop-box against the real archive.
- 2026-12-03 — recaptured broker and MCP requests offline from the updated Linux arm64 clients. Codex 0.172.0 serves both the CLI and codex-acp 2.13.0, which requires the 0.172 series. Its CLI also sends DELETE to close an MCP session. Claude ACP 0.114.0 runs SDK 0.3.333. Grok 1.0.100 retains the native turn and MCP request shapes.
- 2026-11-24 — Claude ACP 0.111.0 (SDK 0.3.331) and Codex ACP 2.11.0 keep the pinned
  ACP v1 startup and MCP request contracts in the locked image. A synthetic managed policy
  with `disableSideloadFlags` makes Claude ACP 0.110.1 reject `session/new`. The new adapter
  starts the same session without the refused MCP server and logs its name. The Codex adapter
  still uses native Codex 0.171.0.
- 2026-11-21 — Claude Code 2.1.330, claude-agent-acp 0.109.0 (SDK claude 2.1.328), Codex 0.170.0 (not
  0.171.0: codex-acp 2.8.0 requires ^0.170.0) and codex-acp 2.8.0, for Claude Fable 5.2. Same method,
  old and new coop-box images offline through capx with the broker seeds (the kit's `run.sh` is a copy
  of `apikey-mcp-run.sh`; the native capture was rewritten as the task's `native.sh`). Found: Claude's
  MCP directory read moved from `GET /mcp-registry/v0/servers?…` to `GET /api/directory/server-urls`
  (neither is a credentialed route, refused alike); Codex's models query carries 0.170.0 and it no
  longer reads `plugins/featured` or `ps/plugins/list` at start. API-key and MCP lines, header
  secrets and the ACP options are unchanged (the adapter lists `mode` last now). The new adapter
  accepts `claude-fable-5-2` (the old one refused it) and treats an unlisted id such as
  `claude-fable-5-1` as a lookup that needs the network. Codex still applies the managed layer over
  `-c` and has `daemon_auto_start`; DISABLE_UPDATES is still in both Claude binaries. Login captures
  re-taken: Claude's results read as before, Codex's errors carry the same 401 signals.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K4-7; checked with grep).
- 2026-11-08 — every client moved to its latest release: Claude Code 2.1.319, claude-agent-acp 0.101.0
  (SDK claude 2.1.318, ACP SDK 2.4.0), Codex 0.166.0 (not 0.167.0: codex-acp 2.6.0 requires ^0.166.0
  and both must run one native binary), codex-acp 2.6.0, Grok 1.0.77, Playwright 1.65.0; Gemini 0.67.0
  was current. Method that found the changes: run old and new image side by side through one
  TLS-terminating capture proxy with the broker seeds and diff the request classes (tool kit in the
  2026-11-08 client-bump task artifacts). Found: Codex's models query carries its version; Grok's
  `GET /v1/user` now always sends `include=coding_data_team` (route moved to that exact query); Codex
  0.166's interactive screen reads `wham/security-setup` (admitted; `accounts/switch-workspace-token`
  mints a token and stays refused); Claude 2.1.319's rejected-key result became "Invalid API key · Fix
  external API key" (new AuthSignal; login fixtures re-taken). claude-agent-acp 0.101.0 starts in
  mode `auto` and validates model values against its list (aliases and current full IDs pass,
  `claude-haiku-4-5` is refused); co:op's `bypassPermissions` and effort settings still apply. API-key
  request lines, MCP lines and header secrets, Grok's streaming-json tool events and the three offline
  R suites are unchanged/green. No live model call.
- 2026-11-08 — claude-agent-acp bumped 0.84.0 → 0.90.0 (SDK claude 2.1.296, ACP SDK 1.8.0) to drop
  zod <4.6.6 (GHSA-mrhx-c7xc-m3w5). Re-captured offline: the Messages line, `HEAD /api/hello` and the
  MCP POST/GET with header secrets are byte-identical to 2.1.284; the v1 mcpServers schemas are unchanged
  except stdio args/env becoming plain optional arrays; ACP initialize + session/new with both server
  shapes succeed. The lock refresh also moved transitive body-parser, qs, fast-uri and ip-address.
- 2026-11-07 — Gemini bumped to 0.67.0: thinking bases, ThinkingLevel, models, system-settings keys and
  ownership rule, the request line and the MCP transport re-read unchanged in the bundle; real filtered
  prompt (git diff, commit with the box identity) and ACP session/new on the Mac. Dropped the stale quota
  tripwire name from the checklist (no such test exists).
- 2026-11-07 — Gemini 0.67.0 fixes the empty diff.external and the hidden global config upstream;
  noted on the bump checklist (task 2026-11-07-make-a-plain-git-diff-work-in-gemini-s-shell-in).
- 2026-11-07 — Gemini's shell hides the box gitconfig: every commit failed with "unable to
  auto-detect email address" (found on the Linux VM guide run; the box is the same on macOS). Its
  launcher now carries the identity as `GIT_CONFIG_*`; verified with a real Gemini commit on the VM.
- 2026-11-06 — recorded the native sign-in capture recipe and its trap (a 403-everything listener
  hides follow-up requests) after it found Codex's catalog page and Grok's probe (task
  2026-11-06-find-and-fix-the-provider-request-codex-and-grok).
- 2026-10-16 — the Codex bump check now covers `features.daemon_auto_start`, which co:op's managed
  layer turns off: read in rust-v0.159.2 (`tui/src/startup_orchestration.rs`,
  `tui/src/daemon_startup.rs`, `app-server-daemon/src/prepare_install.rs`), it is why seven native
  homes on one Mac held a 382 MB client copy each, made once per home by a launch without `-c`.
- 2026-10-16 — retired the saved live-provider report on the owner's 2026-10-15 audit decision:
  deleted `locked-clients/qualification.json` (written 2026-09-26 on Linux/amd64; its lock digest
  and Claude 2.1.260 no longer matched the lock), its schema2 validator, `tools/qualify` and the
  `provider-status`, `provider-verify` and `provider-qualify` targets. The live suites stay as
  on-demand targets; the R probes and the model+effort run are invoked directly.
- 2026-10-15 — the bump checklist now names the Gemini quota module tripwire, which pins the exact
  locked gemini-cli tarball its content-hashed import was checked in.
- 2026-10-14 — stronger direct-matrix runtime/cwd/exit/cleanup keeper replaces redundant smoke
  coverage; qualification rows still distinguish deterministic, offline-client and live proof.
- 2026-10-14 — removed saved-record release admission and version-specific exceptions. Added
  free informational status and explicit strict verification; synthetic format/identity tests
  and historical evidence remain. Swept recorder, Make, release wiring and client-bump guidance.
- 2026-10-13 — added the explicitly approved v11.2.0-only exception. Both pinned hashes,
  client identities, validator and historical evidence stay unchanged. Finalized/reopened
  acceptance and future patch/minor/major, dependency, evidence, every native/adapter and
  platform denials cover the new approval. No fresh full client certification is claimed.
  The failed initial v11.2.0 attempt exposed the version-sensitive finalization boundary;
  an uncached finalized-heading check is required before retrying publication.
- 2026-10-12 — added the explicitly approved v11.1.0-only exception without changing either
  pinned hash, client identities, strict validator or historical evidence. Finalized/reopened
  acceptance and future patch/minor, dependency, evidence, every native/adapter and platform
  denial checks retain the exact boundary. This is still UNQUALIFIED, not fresh certification.
- 2026-10-11 — added the explicitly approved v11.0.2-only exception alongside the existing
  v11.0.1 approval so ordinary Unreleased checks retain their prior policy before finalization.
  Both exact hashes and historical evidence remain unchanged. Finalized/reopened approval and
  future-release, dependency, evidence, every native/adapter and platform denials cover both
  approved versions; no fresh full qualification or publication permission is implied.
- 2026-10-11 — replaced the expired policy with the explicitly approved v11.0.1-only exception;
  retained both exact hashes, historical evidence and truthful UNQUALIFIED reporting. Previous
  release, future patch/minor, dependency, native/adapter, platform and evidence denials remain.
  Finalized candidate checks must exercise this version-sensitive gate before tag publication.
- 2026-10-09 — renewed the explicitly approved exact-client policy for v11.0.0 only and bound
  the unchanged historical record too. Release, dependency, every native/adapter identity,
  platform and evidence denial tests preserve the boundary; no fresh qualification is claimed.
- 2026-10-01 — documented the v10.1.2-only exact-client gate policy; release copy remains
  product-focused and decision history stays in local task records.
  Focused positive/changed-client/changed-release checks pass; historical evidence and the
  strict evidence validator remain unchanged. Fresh accounts/ACP coverage is still incomplete.
- 2026-09-30 — pre-release refresh recaptured actual HTTP/MCP shapes on new clients, including
  managed Codex provider precedence and Gemini system-file ownership/effort behavior, offline
  with synthetic credentials. New full schema2 live qualification remains pending; retained the
  old record unchanged. Clarified account-billing permission rather than assuming every call is paid.
- 2026-09-29 — rechecked native-role and skill/MCP offline probes against their actual commands.
  Claude's explicit role-file validation is not automatic discovery; its skill validator proves
  layout/parsing only, and its shared MCP route remains live-only. Updated test/Make labels without
  changing the probe behavior or claiming new live proof.
- 2026-09-28 — narrowed the first brokered-live changelog claim to its actually proven prompt
  and singleton ACP paths; added the live-provider helpers to this card's source map.
- 2026-09-26 — recorded strict Linux/amd64 qualification from complete green suite logs;
  documented the ACP test-only replay and unverified second-account recovery
- 2026-09-26 — corrected the consult/delegate filtered-launch boundary after the clean Ubuntu
  qualifier passed direct, resume and loop suites but all four consult version boxes refused
  missing host-policy capture before model launch. Verified the per-launch repair with strict
  consult and delegate 4/4 replays on the same pinned clients; no record claimed yet.
- 2026-09-25 — a real Grok filtered-network qualifier failed before launch with a
  31-minute projected token: the harness preflight checked 30 minutes, but the
  child required one hour. Renewing the trusted source before the access-only
  snapshot and aligning the horizon passed a bounded Grok 1.0.25 live replay;
  no-refresh and renewal-denial controls protect the existing boundaries.
- 2026-09-25 — strict Ubuntu loop qualification exposed a shared Git-admin mismatch after all
  four providers completed their tasks. The real hook reproduced a `COMMIT_EDITMSG` mode change
  from 0600 to 0644 under differing umasks; preserve the mode in its temporary replacement.
  Plain Git changed a ref and index from 0600 to 0644 under the same umask transition on Mac,
  and the ref on Ubuntu; normalize safe mutable-file permission drift in the verifier. Review
  caught world-writable/executable permissions that the first normalization would accept;
  focused denials now reject both. Live loop replay and qualification remain pending.
- 2026-09-25 — real Ubuntu qualification passed four direct prompts but Gemini
  API-key native resume failed before grading because both resume children omitted
  the filtered host-state grant. Routed the selected brokered key through that
  gateway in fresh and continued stages; the pinned Gemini 0.59.0 live resume
  probe attempted and passed. Full multi-suite record remains pending.
- 2026-09-25 — strict VM qualification exposed a real root-only `/etc` in a base image built
  under umask 077: Codex's Node could not read OpenSSL config (exit 13), while Claude/Grok
  prompts exited. Traced `COPY system/ /` to the base embedded context's inherited modes;
  added explicit staged modes and a private-umask regression. Distinct from the earlier
  locked-client fixture bind-source issue below. The rebuilt non-root image and strict
  four-provider prompt suite passed; the full qualification record remains pending.
- 2026-09-24 — direct Ubuntu qualification under umask 077 exposed a private `t.TempDir` bind
  source unreadable by the locked image's `node` user; nested synthetic content stayed private too.
  the same VM source passed at umask 022. Made each generated fixture tree readable after writing,
  kept the enclosing test directory private and mounts read-only. Explicit campaign spending
  authorization superseded the earlier operator-only wording, not a general unattended paid policy.
- 2026-09-22 — closed harness gaps for host-vault keys, mandatory shared MCP, native lifecycle,
  delegate and real-controller account recovery; schema2 recorder and gate share requirements.
  Synthetic controls are not paid proof; record remains absent and operator qualification is last.
- 2026-09-21 — the consult ring routes a brokered key through the gateway; its "run the agent
  itself" deferral was a misreading, and the real gap was a missing NetworkStateHome on
  ConsultChildSpec. Live proof still owed by the paid run.
- 2026-09-21 — the recorder learned per-suite provider scope, so `skills-e2e`, `mcp-e2e` and
  `native-roles-e2e` now enter the record; `mcp-e2e` carries claude's omission as part of it.
- 2026-09-21 — `native-roles-e2e` probes from outside the home too; its control shows grok reads
  project scope as well as user scope, the other three only user scope.
- 2026-09-21 — the shared-MCP row's connection gap closed OFFLINE for codex, gemini and grok
  (`mcp-e2e`), asserted from the server's side; claude cannot be probed offline and is recorded as
  the remaining live gap with the evidence, so nobody re-derives it.
- 2026-09-21 — the skills row's live gap closed OFFLINE: `skills-e2e` asks each pinned client what it
  loaded from `~/.<agent>/skills`, no model call. Split the row legend (R) from the paid run, because
  `native-roles-e2e` was filed under L while making no paid call. Both offline suites now run FIRST
  in `provider-qualify`, so a red there cannot arrive after every provider has answered paid prompts. Two non-obvious findings: codex
  exposes its skill catalog only to the model (`skills.list`), but its app-server answers the same
  `skills/list` over stdio JSON-RPC, and claude's validator reports ONLY what it objects to — a valid
  skill leaves `contents: []`, identical to an empty directory, so a canary is the only usable signal.
- 2026-09-20 — prompt and singleton ACP live harnesses routed brokered API-key targets through the
  filtered gateway (BrokersKey/AnyBrokersKey); Gemini proven live on provider-live-e2e and ACP
  conformance. Recorded
  the filtered-singleton toolbar (no Preset when no in-scope preset), the --label admission and the
  Buildx plugin link an isolated ACP home needs.
- 2026-09-19 — pinned how each client sends a header secret; grok's `mcp doctor` is not a capture.
- 2026-09-19 — added the MCP request-line pins and their capture.
- 2026-09-19 — the broker serves consult peers, ACP and remote sessions on filtered networking;
  added the request-line capture to the bump procedure.
- 2026-09-19 — created with the one-manifest base image, update controls, the qualification tooling
  and the row map. The first run stopped on Gemini (a brokered API key cannot run the open, consult
  or ACP suites); the first record, its gate and the missing live proof are queued as one task.
