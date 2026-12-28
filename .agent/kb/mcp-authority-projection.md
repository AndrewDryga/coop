---
name: mcp-authority-projection
description: one validated shared snapshot fans out to native configs, direct command args, nested wrappers, and ACP without widening credential scope
subsystem: box
sources: [internal/mcp/mcp.go, internal/mcp/broker.go, internal/config/config.go, internal/box/mcp_broker.go, internal/box/open_broker.go, internal/networkgateway/open_broker.go, internal/agent/agent.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/grok.go, internal/box/auth.go, internal/box/run.go, internal/box/mcp_env.go, internal/box/taskchannel.go, internal/consult/wrapper.go, internal/preset/wrapper.go, internal/sessionsvc/acp.go, internal/cli/acp_cmd.go, internal/cli/eval_loop.go, internal/acpproxy/mcp.go, internal/acpproxy/proxy.go, internal/box/launch_sections.go, internal/box/credential_broker.go, internal/networkgateway/service.go, internal/networkgateway/credential_broker.go, internal/runtime/runtime.go, internal/box/filtered.go, internal/box/project_mcp.go, internal/project/mcp.go, internal/cli/mcp_approve.go]
updated: 2026-12-28
---

`COOP_MCP_FILE` is one host authority, but a box has four different consumers. `box.Run` captures
and validates it once, then calls each credential-scoped adapter's `MCP` transform before mutating
any agent home. Generated native configs are immutable mounts; an outer ordinary CLI gets
`MCPConfig.CommandArgs`; a peer or runnable preset role gets adapter-owned
`NestedCommandEnv` consumed by its consult/delegate fragments; an ACP adapter receives servers
through `ACPMCPServers` on session setup when the adapter requires it. Codex ACP reads native
tools from the generated TOML. Its handoff carries their names so the proxy can omit overlapping
editor entries, including a disabled native entry. Shared names containing whitespace still travel through ACP because the adapter replaces
whitespace with underscores before native Codex starts them. Without a config mount the complete
shared list travels over ACP.

Editor ACP children request the same final handoff as daemon children. Each editor generation owns
a private path under the protected co:op runfiles root and MCPHandoffID, separate from runtime RunID
so service ownership does not change. Never use system TMPDIR for this handoff: an older box may
already have a broad bind of it.
The proxy applies its child's final inventory only to wire-bound new/load/resume and replay/recreate requests;
saved parameters remain the editor's originals. Replacement children therefore render new broker
endpoints/stand-ins. Distinct editor servers survive. A stdio command supplied by the editor executes inside the box. A macOS Homebrew path forwarded by Zed fails there with ENOENT. A shared server takes precedence over an editor server with the
same name, retaining the child's brokered endpoint and stand-ins; a server-name-only warning explains
the replacement. Identical definitions deduplicate. Conflicting duplicates within either source
still refuse setup. Missing/invalid/foreign handoffs fail visibly; catalog-only probes request
no tool handoff. An outer supervisor must never render the list from raw host credentials.

ACP SDK 1.5.1's v1 wire schema requires stdio `args`/`env` and remote `headers` arrays, including
empty ones. Its session parser silently skips definitions missing these fields before the native
adapter sees them. Testing the exported adapter directly bypasses this boundary; qualify the
serialized definitions and the real editor connection instead.

A Codex launch pins the accepted config.toml bytes before checking project names.
An empty selection suppresses the legacy file too. Both renderers and the ACP handoff
use that selection. The host validates the old file's shape on upgrade. A new home records
only a digest of the expected generated defaults, so an ordinary fork can set up the home
without prompting the parent. Settings review uses a summary of changed sections, the
exact path and the digest, keeping secret values out of CLI and desktop output.

Every file-based projection crosses the same host-file boundary before parsing. Shared and native config must
be regular files opened with nonblocking, no-follow semantics; co:op validates and reads the same
descriptor and retains at most 4 MiB. Only a path absent at the initial observation is inert, and
only for the default file: a `COOP_MCP_FILE` the operator named that is absent refuses the launch
by path, at admission and in `box.Run` (`loadedMCPSource`, `config.MCPFileChosen` — false once a
caller repoints or blanks `MCPFile`, as the doctor and `--no-mcp` do). A symlink, FIFO, directory,
open/read failure, replacement with a special file, or content over the limit fails before home
mutation or provider launch. `box.Run` proves the configured shared source
is outside all wholesale mounts before opening it, so a provider-writable repo file cannot block or
consume memory on the way to an overlap refusal. It checks both the configured spelling and the
resolved target plus every resolved path prefix, and rejects raw `..` components whose meaning
could change across a parent symlink; cleaning such a path before resolution is not a containment
proof. Snapshot capture uses the validated resolved path, so a later parent-symlink retarget cannot
change which file the run reads.

A controller session never reads this authority: every job withholds the operator's shared file.
Its private `mcp.json` holds only the controller-tools binding (`sessionMCPSnapshot`), rendered before
its private config tree changes, and a binding that cannot render fails the turn before the ACP child
starts. A session with no binding has no MCP file and an empty `session/new` list.

`mcp.BindTaskTools` is a second coop-owned binding beside `BindControllerTools`: for a box that
serves task tools — a loop work box, or an interactive agent session in a project with a task queue
— it merges the reserved `coop-tasks` STDIO server
(`{"command":"socat","args":["STDIO","UNIX-CONNECT:/coop/tasks/mcp.sock"]}`) into the same
validated snapshot before the per-run artifact is written, so every projection — claude
`--mcp-config`, codex TOML, agy's `mcp_config.json`, ACP `session/new` — carries it unchanged. Unlike
`controller-tools` it needs no bearer token: the socket is mounted only into this run's box, so the
mount is the authority. See [[in-box-task-channel]] for why the transport is a helper-container
socket and not HTTP.

A project's own servers (`mcp:` in project.yaml, `project.MCPServer`) join the same snapshot in
`box.Run`, right after `ReadValidatedSnapshot` and before `BindTaskTools` (`projectMCPForRun`), so
they reach every projection too. Only command servers: `project.Parse` refuses `url`/`headers`/a
non-stdio `type`, any `$`, and any value `secretscan` flags (also an option and its value read as
one assignment, `--api-key X` in one or two args), so there is nothing to broker or scrub, and the
stdio process runs in the box under its network mode. `mcp.AddProjectServers` skips a name the
person already has (theirs runs; a repo never replaces it), compared by `mcp.ClientName` (lower
case, anything outside a-z0-9_- as `_`): the shared file's names, and Codex's/Grok's `config.toml`
and agy's own `mcp_config.json` names (`box.PersonalMCPNames`, names only, lenient). In an editor
session the handoff carries `ProjectNames` and leaves them out of `NativeNames`, so
`projectSessionMCP` keeps the editor's same-named server instead (Claude forwards; Codex still
mounts the project server natively next to the forwarded editor one — which codex-acp prefers is
unverified). They start only when the digest of the whole `mcp:` map plus the names the shared file
skips matches the one `coop approve` recorded in the run's policy repo's uses state file
(`usesState.MCP`; a fork is its own policy repo, and `box.SnapshotForkApprovals` copies the record at
creation); otherwise a warning
and the run starts without them, as `uses:` does. `cfg.MCPFile == ""` (`--no-mcp`, loop.yaml
`mcp: false`), a controller job and a handshake leave them out. Side effect to know:
with only project servers, shared MCP is now "present", so Codex/Grok native `[mcp_servers]` and
agy's own `mcp_config.json` are replaced in that project's boxes, as with a shared file.

The generated native configs are also where the MANAGED-CLIENT defaults live, so codex's
`config.toml` overlay exists for every box that mounts that home,
shared MCP or not (`box.Run` asks each in-scope adapter's `MCP` even with `MCPFile` blanked). Codex's
opens with `mcp.CodexManagedDefaults` — `check_for_update_on_startup = false`, `analytics.enabled =
false`, the three `otel.*` exporters `"none"` — then the host profile's bytes verbatim minus the
keys the box owns (and minus native `[mcp_servers.*]` only when shared MCP is active; without it the
profile's own servers stay authoritative); the removal is proven by re-parse and a spelling the
textual strip cannot remove (quoted or array table) is refused by name, like the MCP forms.
Antigravity's `mcp_config.json` is mounted only with shared MCP (`antigravityAgent.MCP`) and has no
managed block: agy has no such settings. Grok uses its own
`mcp.GenerateGrokSnapshot` server writer and gets no managed block: its CLI does not know Codex's keys.
Grok accepts literal HTTP headers and expands `${VAR}` in header values, so the renderer translates
`bearer_token_env_var` to Authorization while returning the required name for the private
environment capture (`captureRequiredMCPEnv`). Grok and Antigravity return every `${VAR}` a header names too
(`headerEnvNames`), not only the bearer one, so all three clients follow one rule: an unset header
variable refuses the launch by name and its value is frozen, instead of the literal text going
upstream. A reference that is not a usable variable name is refused, as for Codex. Codex takes headers too, in two exclusive tables: a literal value
goes in `http_headers`, and a value that is exactly one `${VARIABLE}` goes in `env_http_headers` as
the variable's NAME, so the secret is resolved by the client and never written into the file
(qualified with `codex mcp get` against codex-cli 0.153.4, which lists both tables beside
`bearer_token_env_var` for one server). Its `RequiredEnv` therefore covers every referenced name,
not only the bearer one — the client drops an unset header variable SILENTLY, so nothing downstream
would report the miss. A value that mixes text with a reference is refused: `http_headers` is sent
verbatim, so it would travel upstream as the literal characters.

Transport is the other asymmetry. Grok speaks legacy SSE for real (`grok mcp add -t sse` writes
`type = "sse"`, which the renderer now carries through instead of dropping), and Claude's client
decides for itself. Antigravity speaks only streamable HTTP, so `mcp.GenerateAntigravity` refuses an
SSE declaration by name. Codex's client accepts an SSE declaration and then drives
the server as streamable HTTP with no warning, and `@agentclientprotocol/codex-acp` throws
`invalidRequest` on one — which fails `session/new` entirely, so a single legacy server takes down a
session carrying working ones. co:op therefore refuses SSE for Codex on BOTH paths, naming the
server; the ACP guard lives in `codexAgent.ACPMCPServers`, where provider-specific knowledge
belongs.
The mounts are read-only, so a client cannot persist a setting change from inside the box; the host
profile is never written by a projection (`EnsureDefaults` alone writes it, for first-run prompts).
Claude's controls are environment, not a file (`claudeAgent.BoxEnv`). Why the traffic is stopped at
the client rather than granted or hidden: [[provider-bundles-carry-function-not-chatter]].

Sign-in is deliberately not a coding session. `RunSpec.Login` selects `Agent.LoginConfig`, skips
the shared MCP snapshot and project mount, and mounts only the selected credential home plus its
managed login controls (Antigravity's `LoginConfig` is empty: `agy acp --login` loads no MCP).
Project services, ports, instructions and preset/peer tools do not belong in login. Network
admission still applies.

agy's `mcp_config.json` has no `bearer_token_env_var` and sends header values exactly as written:
it expands no `${VAR}`. `mcp.GenerateAntigravity` converts the field to
`headers.Authorization: "Bearer ${NAME}"` and returns the required variable names (with every other
header's `${VAR}`). Before a provider launch, `captureRequiredMCPEnv` resolves those names from the
assembled, credential-scoped runtime environment and freezes nonempty values in a private temporary
env file, removing their explicit argv overrides; missing or blank values stop the launch. Its mount
is marked `ResolveEnv`, so `box.Run` fills each reference with the value the box carries
(`mcp.ResolveHeaderReferences` over `mcpStandIns.lookup`: a broker stand-in, else the kept value)
into a per-run file that never enters the account's home. agy's ACP server reads the same mounted
file (`ACPMCPServers` is empty). This check happens after setup, before the provider; it does not
promise that no daemon or sidecar was started.

**Filtered runs broker bearer servers** (`box/mcp_broker.go`, `mcp/broker.go`). Every
secret-bearing server `mcp.SecretServers` finds becomes a route of the run's credential broker after
the provider routes (`planMCPRoutes`; listener i, route name `mcp-<i>`, kind `mcp`: exact URL path,
POST/GET/DELETE, no response-header timeout). A secret is a `bearer_token_env_var` or ONE header
that is literal text then one `${VAR}` (anything else is refused by server name); under filtered,
admission already refused `${`, so only bearer servers get here. `SecretServer.Bearer` tells a
`bearer_token_env_var` from an `Authorization: Bearer ${X}` header written out — they read the same
on the wire but are rewritten in different places. A header the gateway would reject
(`networkgateway.MCPSecretHeader`) is refused HERE, by server name; an ACP adapter takes inline
headers only, so `acpServer` resolves every `${VAR}` in a header from the same environment the
bearer token is read from and DROPS a server whose reference has no value (the handoff names it in
`Omitted`, and the editor's first thread says which variable is missing) — a stand-in left
unresolved would 401 that server for the whole session. The rewrite happens ONCE, before any projection:
`mcp.RouteThroughBroker` points each server at `http://127.0.0.1:<port><path>` and renames its
variable to `COOP_MCP_TOKEN_<i>` (renaming is required — two servers sharing one operator variable
need two stand-ins), so generated configs, claude's file and a session's ACP list all follow it. The
operator's variables — every name the CONFIGURED file references, every name the file
`COOP_MCP_FILE` chose references (`config.ChosenMCPFile`, which survives `--no-mcp`, loop.yaml
`mcp: false`, eval trials and fork-merge reviews blanking `MCPFile`), and every name the default
`agents/mcp.json` references, whichever file is active or with MCP off (the env file beside them
holds their tokens either way), read from the sources even for a box that loads no MCP
(`mcpScrubNames`; lenient content, strict location: a names-only read follows a final symlink, such
as a dotfiles link, but every path to its target is held to the mount rule; and fail closed: a file
that is there but cannot be read, over 4 MiB or not a regular file refuses the launch, since
`mcp.ReferencedCredentialNames` reports it instead of naming nothing) — are dropped from a filtered
box's env, and the
`COOP_MCP_TOKEN_` prefix is reserved in operator input (`ReadValidatedSnapshot`). The env-file
parsers (`filteredEnvContent`, `envFileValues`) drop a leading UTF-8 byte-order mark as Docker does,
so a token on the first line is still recognized and dropped. Eval loop trials pass `--no-mcp`
and keep the operator's `COOP_MCP_FILE`, never `COOP_MCP_FILE=`, so the child still knows the
chosen file. A missing token
refuses by server and names the env file (a shell export never reaches `effectiveMCPEnv`), one set
through `-e` by variable; SSE uses the wider route described below. The pinned claude IGNORES
`bearer_token_env_var` (captured 2026-09-19: no Authorization at all) and expands `${VAR}` in a
header, so claude's mount is `mcp.ClaudeView` — the snapshot with each bearer turned into
`Authorization: Bearer ${NAME}`. A filtered SESSION child writes its lead adapter's
final ACP list to the daemon-named `COOP_SESSION_MCP_HANDOFF` file before its container starts; the
daemon renders nothing pre-spawn for it, reads the file once after `initialize` (bound to the run
id), and refuses the turn without it. A session's private env holds only its job environment and the
controller's token, so the source's token names never enter it.

**A legacy SSE server takes the one wider route** (`CredentialBrokerMCPSSE`). The SSE transport
names its message endpoint at runtime (`event: endpoint`, usually with a per-connection query), so
no exact route can carry it: its route admits GET on the stream's own path (no query) and POST on
any clean path of the SAME host, with the same one secret header and the same redirect refusal.
Decided by the human on 2026-09-20 (option B of
2026-09-19-decide-how-coop-brokers-an-sse-mcp-server-s-secr): keep the secret outside the box, hold
the credential to one host, never weaken the exact routes modern MCP uses, and name those servers at
launch as removable compatibility support. `mcpRoute.sse` carries it from planning
(`server.Transport == "sse"`) to the gateway kind; `legacySSEServers` feeds the launch line.

**Open runs broker through a helper beside the box** (`box/open_broker.go`,
`networkgateway/open_broker.go`). An open box has no gateway on its path, so `planOpenBroker` starts
one container of the SAME gateway image running `coop-net broker` on the box's own network
(`openBrokerNetwork`: co:op's joined services net, else the runtime arguments' `--network`, else
`bridge` — which a `--network host` box reaches too), labelled `coop=broker` plus the box's
`ownerLabels`, and gives the box `--add-host=coop-broker:<its address>`. The address exists only
after it starts, which is after the snapshot is written — hence the NAME: every route is
`http://coop-broker:1558<i>` in the snapshot, and the helper's Host check compares that name, while
it listens on its one IPv4 (`oneIPv4`) and PRINTS that address once every listener accepts — the one
line the host waits for, so readiness costs no extra runtime call. It runs like the task channel
(`docker run --rm -i`, `StartHelper`): stdin EOF — this coop exiting, however it ends — stops it and
`--rm` removes it, with `stop` (label removal) and the box sweep only as backstops. Its config is `/run/coop-open-broker.json` (MCP routes only — a provider
key stays filtered-only) and its secrets the same `/run/coop-credential-broker.json`. The dial is
direct (`dialDirect`: the route's upstream on 443, TLS still verifying the name) — no lease, no
Envoy, no policy.
UNLIKE filtered, an open run never refuses a server it cannot broker: a secret in two places
(`mcp.SecretServers` returns it as `UnbrokerableServer`), a URL that is not plain https on
443, or any server when the box cannot reach a helper (not Docker, `--network none`,
`--network container:`) keeps TODAY's behaviour — its variable stays in the box env — and the launch
names it (`sections.openMCP`). Only brokered variables are scrubbed, and a variable a kept server
also reads stays. A session child hands its list over in open mode too (the daemon asks whenever the
session is not offline), and `mcpStandIns.kept` lets a kept server's real value still be inlined, as
the daemon used to. A session whose repository is read-only is an ordinary box and brokers the same
way.

**Offline runs drop every remote server** (`box.Run`). A box on
`--network none` cannot reach one, so `mcp.WithoutRemoteServers` removes each server with a `url`
before any projection, `mcpScrub`'s names leave the env (and a `-e` of one is refused, as under
filtered), and the network section names what was left out. An offline session gets no private copy,
not even the controller-tools binding, so its `session/new` list is empty and it needs no handoff.
Residual: only names the configured or default file references are
scrubbed — a leftover token under any other name in the env file still rides a filtered box's env.
Open runs scrub only what their helper brokers, so the default file's tokens still reach an open box.

Credential scope is not proof of command consumption. `credentialScope` answers whose login may be
mounted, while `nestedAgentCommand` answers whether an explicit peer or a consult/delegate role can
actually spawn that provider CLI (a native role runs in the lead's own session and spawns none).
Claude's snapshot mount exists only for an outer ordinary command or such a nested consumer. In particular, a plain Claude ACP run does not gain the
ordinary CLI's `--mcp-config` mount; `claude-agent-acp` uses the protocol projection instead.

The adapter owns both halves of nested wiring. Claude declares the trusted in-box snapshot path in
`MCPConfig.NestedCommandEnv` and its fresh consult, resumed consult, and delegate fragments all add
`--mcp-config` from that variable. `box.Run` appends this trusted environment after the user env
file, so ambient configuration cannot redirect the wrapper to another file. A future adapter that
adds ordinary `CommandArgs` must decide whether its nested commands need an equivalent environment;
mounting the raw snapshot for every scoped credential is not the fallback.

ACP header interpolation processes the original template once. Resolved secret bytes are opaque,
including `${...}` syntax; Codex does not run a second expansion after the shared renderer.
Native Codex TOML still owns its distinct exact-reference restriction.

## Changelog

- 2026-12-28 — a server left out of an editor session for an unset variable is named in the thread.
- 2026-12-23 — Antigravity personal server names come from its approved config group. The shared overlay and its resolved headers stay out of drafts.
- 2026-12-23 — pin Grok settings before matching names. A generated overlay never becomes a personal draft.
- 2026-12-23 — pin approved Codex settings for name checks, native launches and controller jobs.
- 2026-12-14 — a new fork takes the parent's `mcp:` digest at creation with its uses: record
  (2026-12-14-give-a-new-fork-the-parent-s-uses-and-mcp-approv).
- 2026-12-14 — project `mcp:` servers merge into the snapshot after approval; the person's server
  wins a name clash (`mcp.AddProjectServers`, `box.projectMCPForRun`, `cli.approveProjectMCP`),
  compared by `mcp.ClientName` against the shared file and the agents' own configs; an editor's
  server wins over a project one (`SessionServers.ProjectNames`); the digest covers the skipped names.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI. Rewrote the Gemini settings, login-control and
  header paragraphs for agy's `mcp_config.json`: SSE refused, headers filled at launch through
  `ResolveEnv` and `mcp.ResolveHeaderReferences`, no managed block, empty `LoginConfig`.

- 2026-11-25 — Codex ACP 2.11.0 reported every forwarded native name as a failed startup even
  when the tool worked. A local Responses and MCP fixture confirmed a native-only tool call and a
  genuine forwarded command failure in the same session.
- 2026-11-17 — Grok and Gemini now require every header `${VAR}`, as Codex does (owner decision on audit find AP-2); `headerEnvNames` in internal/mcp/mcp.go.
- 2026-11-17 — dated the client-version observations as captures and named the current pins (audit K3-5; checked the pins in internal/agent/codex.go, grok.go, claude.go); sources gain the files its named symbols live in (audit K3-7).
- 2026-11-06 — security review follow-up: the scrub also reads the file `COOP_MCP_FILE` chose when
  MCP is turned off (`config.ChosenMCPFile`), an unreadable names-only file refuses the launch
  instead of naming nothing, the env parsers drop a leading byte-order mark, and eval loop trials
  stop blanking `COOP_MCP_FILE` (they already pass `--no-mcp`).
- 2026-11-06 — the scrub also takes the default `agents/mcp.json`'s names when `COOP_MCP_FILE`
  points elsewhere or MCP is off (overnight QA saw the owner's default-file tokens in every filtered
  box); a names-only read follows a final symlink and survives a file that is not JSON; an absent
  chosen `COOP_MCP_FILE` refuses the launch; the missing-token refusal names the env file. The
  scripted harnesses pin an existing empty MCP file in `Layout.State` instead of an absent one.
- 2026-11-04 — removed the shared-file branch of session projection, which no job could reach:
  `sessionMCPSnapshot` replaced `captureSessionMCP`, and the daemon-side offline list went with it.
- 2026-11-03 — `coop acp` and `coop <agent>` sessions bind `coop-tasks` too (see [[in-box-task-channel]]); the projection itself is unchanged.
- 2026-11-03 — reproduced Zed Emisar startup refusal from editor stdio/shared HTTP name collision;
  shared authority now wins across sources, with same-source conflict refusal, safe warning, saved
  editor params and fresh replay projection preserved. Verified proxy regression and live handshake.
- 2026-10-28 — removed stale Codex ACP expansion and made generic substitutions simultaneous; outgoing headers preserve reference-like secret bytes.
- 2026-10-17 — the Responder binding was renamed: `BindResponderState`/`responder-state` are
  `BindControllerTools`/`controller-tools` since 0e7c5c45; verified against internal/mcp/mcp.go and
  `captureSessionMCP` in internal/sessionsvc/acp.go.
- 2026-10-17 — removed the read-only and bare modes: every session child hands its list over when
  online, and a read-only repository session brokers like any other box.
- 2026-10-10 — actual editor session had no shared MCP tools: only daemon children requested the
  final handoff. Reused it for editor/fork generations and child-bound proxy projection without
  changing remote custody, service ownership, credential rendering or network grants.
- 2026-09-30 — Gemini 0.62 ignored user-home system settings. Moved fixed login and effort
  settings into root-owned image files; offline actual-client login-layer probe blocks configured
  MCP, and low/high requests use their selected levels. Interactive authentication not repeated.
- 2026-09-22 — removed stale SSE refusal/fallback sentences that contradicted the implemented
  same-host route below. Rechecked MCP route planning and open readonly-session handoff tests.
- 2026-09-20 — a read-only session brokers its MCP secrets through the same sibling helper; its
  child owns the helper (the daemon owns neither the box nor the hosts entry it needs).
- 2026-09-20 — a legacy SSE server is brokered on a same-host route instead of refused.
- 2026-09-19 — open runs broker secret-bearing servers through a sibling helper; what no route can
  carry keeps today's behaviour and is named at launch.
- 2026-09-19 — planning reads `mcp.SecretServers` (bearer or one `prefix${VAR}` header); the rewrite
  turns a header secret into `prefix${COOP_MCP_TOKEN_<i>}` where it is written.
- 2026-09-19 — offline runs drop every remote server (`mcp.WithoutRemoteServers`, one rewrite before
  every projection), scrub their token names and name them at launch; an offline session's private
  copy is written without them, so its box and its session/new both follow.
- 2026-09-19 — filtered runs broker bearer MCP servers (one rewrite before every projection, stand-in
  variables, source-derived scrub, session handoff); claude's mount became `mcp.ClaudeView` because
  the pinned claude ignores `bearer_token_env_var`.
- 2026-09-19 — native preset roles are never demoted to consults any more; nestedAgentCommand line re-verified.
- 2026-09-18 — Codex's header support corrected: it takes `http_headers` and `env_http_headers`
  beside `bearer_token_env_var`, qualified against the pinned 0.153.4 binary, so the card's
  "refuses a shared server that declares headers" claim is retired. Added the SSE asymmetry: Grok's
  declaration is carried through, Codex's is refused on both the file and ACP paths because its
  client rewrites it silently and its ACP adapter fails the whole session.
- 2026-09-15 — split Grok's native HTTP authentication from Codex: verified Grok header and
  `${VAR}` support against the installed CLI documentation, then recorded Codex's upfront refusal
  and Grok's captured bearer projection.
- 2026-09-13 — isolated native login controls from coding projections; verified Gemini 0.59 schema,
  allowlist and save/relaunch persistence; documented bearer projection and runtime capture.
- 2026-09-10 — the codex and gemini overlays are always-on carriers of the managed-client defaults
  (no update check, no analytics/telemetry export); codex's keeps the profile's native MCP tables
  when shared MCP is inactive; grok moved to `GenerateGrok` so codex's keys never reach its file.
- 2026-09-10 — added the second coop-owned binding, `mcp.BindTaskTools`: the box's `coop-tasks` STDIO
  task server merges into the same snapshot before the artifact write, tokenless because the socket is
  run-private. See in-box-task-channel.
- 2026-08-26 — routed remote ACP session projection through the same canonical snapshot and made
  active-adapter errors fail before child launch
- 2026-08-26 — centralized shared/native host reads behind the bounded regular-file boundary and
  moved box source-isolation validation before snapshot capture
- 2026-08-26 — created after the v9 range review found that Claude's direct command received the
  shared snapshot while Claude peers and preset roles silently did not
- 2026-09-05 — ACP servers travel on session/new and session/load, not initialize; recorded the codex-acp 1.7 dual route (46a2500).
