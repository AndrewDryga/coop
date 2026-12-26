---
name: provider-live-e2e
description: Probe installed upstream CLIs with isolated read-only, native-resume, and task-completion workflows
subsystem: testing
sources: [Makefile, internal/agent/agent.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_usage.go, internal/agent/antigravity_credentials.go, internal/agent/grok.go, internal/box/image.go, internal/box/run.go, internal/testutil/liveprovider/credentials.go, internal/testutil/liveprovider/contract.go, internal/testutil/liveprovider/copytree.go, internal/testutil/liveprovider/orchestration.go, internal/testutil/liveprovider/cleanup.go, internal/cli/provider_live_e2e_test.go, internal/cli/provider_consult_live_e2e_test.go, internal/cli/provider_resume_live_e2e_test.go, internal/cli/provider_loop_live_e2e_test.go, internal/cli/provider_network_live_e2e_test.go, internal/loop/live_stream_probe.go, internal/loop/host.go, internal/loop/provider_accounts_live_contract_test.go, internal/loop/provider_accounts_live_e2e_test.go, internal/loop/provider_accounts_live_credentials_test.go, internal/cli/provider_loop_task_channel_live_test.go, internal/cli/provider_loop_task_observation_live_test.go, internal/acpproxy/e2e_test.go, internal/acpproxy/rpcclient_test.go, live_selection_test.go, internal/box/provider_network_live.go, internal/box/apple_acp_live.go, internal/applevm/seed.go]
updated: 2026-12-26
---

`make provider-live-e2e COOP_LIVE_TARGETS='...'` is the permissive prerequisite probe;
`make provider-live-e2e-all` is the strict registry acceptance gate. The former may skip only a
missing runtime, image, CLI, selected credential, a host-bound credential, or a projected access
token that cannot outlive the run. The latter expands `all` from `agents.Names()` by default; it
also accepts a complete registry-ordered explicit target list for account selection, and succeeds
only when every registered provider was attempted once and passed. Anything after the marker
command starts is a failure, including quota/auth errors; there are no retries.
Each live parent resolves the default managed base image after `config.Load()`, as production
`cli.Main` does, before looking for the image or handing runtime settings to its clean child.
The bare `coop-box` name is only the config default, not the built `coop-box:<definition>` tag;
forgetting that resolution skips all providers as `missing_image` after a successful build.
Explicit operator base/image overrides remain unchanged.

`make provider-loop-live-e2e COOP_LIVE_TARGETS='...'` and its strict `-all` form reuse that same
admission and evidence contract for one writable task-completion attempt. The deterministic suite
already owns the real external loop controller, lease, reconciliation, and telemetry path. The
live child therefore makes one direct adapter `Headless` call through `IterationCommand` with the production loop work prompt
against one pre-claimed mechanical task, avoiding the controller's ordinary paid retries. Success
requires the exact marker file and sole task-bound commit, unchanged task instructions apart from
checking the required subtask, clean Git state, final state/log, no scratch, no extra ignored files,
and the task in done. One explicitly requested, untouched TODO proposal is the only additional
queue entry allowed: its exact fields and all three files are verified. The child attaches the production task MCP server through the real helper
channel. Before doing the work, the provider must attempt completion while its required check is
unrun, receive the unfinished-checklist refusal with the task still in progress, then finish and
complete in that same session. A bounded observer correlates actual completion requests/replies;
provider narration or a manually moved folder cannot satisfy this proof. It also requires a real
state update on the assigned task and exactly one accepted proposal, counts missing-field refusals and matched repairs
separately from the intentional checklist refusal, and cancels the paid diagnostic after 32
task-tool calls across all connections. This is a test-only bound, not a product work limit.
A bounded typed observation file lives beside the child attempt marker, outside the mounted
repository; the parent validates it and logs numeric counts only. Usage is explicitly unavailable.
The same fixture includes 300 synthetic archived tasks that must remain unchanged. The agent must use
`tasks_list`'s literal title search for the single frostlight match; correlated tool
requests/replies prove the exact ID, result counts and serialized size. Listing the
archive or merely claiming a search does not satisfy it. The verifier checks every
archive file's exact content/mode and retains a fixed entry bound sized for this fixture.
It emits the same
path/account/token-free `COOP_PROVIDER_LOOP_LIVE_SUMMARY` and remains opt-in because each admitted
provider starts one headless session. Before any post-provider Git command, the verifier walks the
entire Git administrative tree without following links; it then requires the exact commit-message
file, raw reflog append, and an index structurally equal to a canonical index rebuilt from `HEAD`
apart from cross-mount stat fields, binding the visible changes and administrative state.
Git object integrity is checked separately; valid loose scratch/checkpoint objects are allowed.
This compatibility fixture is not a proof of zero retained data in Git objects. Hidden-eval
material isolation remains a separate staging/admission contract.
The disposable task specifies one UTC commit using the configured Git identity.
Even an amendment with the same message adds a second reflog entry.
Commit-message diagnostics distinguish a missing file, unsafe/unreadable file, and
contents differing from `HEAD`, without printing either message. A no-follow bounded
read precedes the administrative walk; both still precede any Git command. The content
comparison ignores outer whitespace only. A passing retry does not diagnose a prior failure.
A failed clean-tree commit can rewrite this scratch file without changing `HEAD` or
its reflog. The strict fixture still refuses that leftover text: accepting arbitrary
scratch content would also allow hidden output in otherwise ignored Git metadata.

Native output also passes through the production lifecycle decoder. `LiveStreamProbe` requires
paired tools, no open tools at completion and exactly one successful terminal event; task MCP
alone cannot satisfy it. All-provider native positive/denial controls run in `live-process-control`.

`provider-network-live-e2e-all` requires prompt, native resume and one controlled shared stdio MCP
tool call per provider. The cross-built Linux probe lives only in the isolated profile.
For clients with a disposable settings folder, put the probe and its log in the same
mapped conversation directory. A file at the root of the profile disappears behind
the fresh home. The MCP config stays outside agent mounts. Received/answered initialization, tool discovery and the exact
tool call must be ordered within one probe process. The concurrent probe reader detects pipelined
notifications; missing, wrong or repeated calls fail. The profile witness is cooperative
compatibility proof, not tamper-resistant grading. Each prompt has its own three-minute deadline;
version probes remain 45 seconds, and the parent permits all three stages plus cleanup.
Reset the profile witness inside the stage-three container, immediately before executing the
unchanged client argv. Host-side unlink reproduced failed recreation on a VirtioFS bind mount;
host truncation produced NUL-prefixed appends. The secure host reader and exact ordered witness
remain required; a reset failure prevents the client command from starting.

The isolated network probe requires four sealed executions, including the version check, and
a reached destination in each subsequent prompt, resume and MCP execution. Lost detail fails the probe. Broker TLS must match
the selected account's upstream or brokered download on port 443 and carry no rule ID.
Ordinary traffic must match both the granted port and the policy rule ID.

Apple ACP tests seed a disposable store from the verified kernel and stock image identity.
Every new state still qualifies its own network. The preset needs credentials for its roles
as well as every lead rung. The toolbar may hide a single model family. Verify that case
against the adapter's actual choices and check stored targets after a real prompt.

`provider-accounts-live-e2e-all` is separate real-controller proof, in the loop package's tagged
tests. The read-only version probe runs in the original test project before the worker switches
to its private checkout. Both runtimes check the captured network approval against that project.
The attempt hook bounds the calls without replacing the checkout lease or its launch checks.
The test chooses the first two compatible configured accounts in name order, prepares both and
checks portability before replacing only the first copy with closed invalid synthetic authority.
An opaque witness verifies the second copy was untouched by fault injection. The hook rejects
any third or unexpected work launch before dispatch. The controller still owns admission,
decoding and task MCP. Parent deadline, revocation and cleanup remain independent. Host-owned telemetry must
show authentication(first), success(second), one completed task and one exact task-bound commit.
Its Git contract fixes the subject and requires exactly one correct task trailer through the
production trailer reader; ordinary descriptive bodies and other trailers are allowed.
Fewer than two configured accounts is explicitly not_configured; bad configured pairs fail.
This is not a claim of exhaustive account coverage or live success from deterministic tests.

`make provider-resume-live-e2e COOP_LIVE_TARGETS='...'` spends two requests per admitted provider:
one clean helper creates a marker-bearing native session, and a second provider request receives
only its canonical ID and must return the prior assistant response without seeing the marker in its
process environment or prompt. The helper retains the marker only as verifier state. Both use the same
isolated history and read-only repository. Antigravity, Claude and Grok exercise their normal exact
adapter lookup; Codex discovers `thread.started.thread_id` from bounded JSON and uses native
`codex exec resume <id> --json`. The private ID handoff is bounded/no-follow and every stage gets
separate process/container cleanup. The strict `-all` form fails on any skip and there are no retries.
The cleanup supervisor label does not imply ACP behavior: `ShareACPSessions` is set only by the ACP
launch path, so supervised prompt/loop/consult/resume probes keep native history in their selected
profile instead of shadowing it with the credential-independent ACP store.

The parent reads resolved co:op config only to select credential inputs and the host-runtime
capability. `internal/testutil/liveprovider` writes one selected account's adapter-declared auth
artifacts into new `0600` single-link files. Canonical accounts take precedence over retired
profiles, even when revoked or incomplete. A pinned read-only authority snapshot never creates
source locks, recovers pending renewal, or refreshes credentials; both `authority.json` and
`renewal.json` (including their absence) enter the source fingerprint. Adapter-owned access-only
exports are imported into the isolated canonical authority, never a workload-mounted home.
Refresh-only or expired snapshots fail readiness without copying renewal authority. Claude retains only a scoped, unexpired inference
access token; Codex retains exactly one API-key or ChatGPT access-token branch and represents the
required refresh field as an empty string. Grok retains an access key, expiry, and the current CLI's
required auth-mode/OIDC/principal/user/team/create-time routing fields; it drops refresh authority
and user-facing profile metadata. A key/expiry-only Grok record parses but is treated as logged out.
Refresh authority never enters staging. Selected co:op-owned host-vault keys are copied into the
isolated host vault (never the mounted profile) and included in readiness and source fingerprints;
an explicit default env key wins without reading an unused vault. An Antigravity sign-in exports
its token file with the access token and expiry and no refresh token (`projectAntigravityToken`,
`LiveCredentials`); an Antigravity API-key selection grants only `GEMINI_API_KEY`. The helper
rejects unsafe modes, symlinks, hardlinks, special/oversized/replaced files, bare env imports, and
partial destinations.

The child starts from a fresh environment map, so ambient `COOP_*` and provider keys cannot alter
the command. Explicit Docker connection fields are retained directly; otherwise the parent resolves
the active Docker context to endpoint/TLS fields. A retired or unknown runtime name captures
nothing at all. `DOCKER_CONFIG`, `DOCKER_CONTEXT` and other behavior-bearing config are never
forwarded. The narrow values reach the host runtime process, not the container argv/env; isolated
`HOME` and XDG config roots still reach the provider. ACP's opt-in
live suite copies the marked default for bare targets and every account explicitly named by a direct
target or preset ladder.

The provider command is the adapter's real `Headless` form inside `box.Run`: batch, open egress
with the selected open/filtered egress policy and host-only brokered credentials,
isolated homes, no ambient MCP/instructions/services/cache, and the generated repo mounted
read-only except for the loop task fixture and its run-private task MCP channel. A
version probe makes no model request. The marker prompt makes exactly one. The parent accepts one
bounded, no-follow child result, compares Git status, HEAD, refs, reflogs, and a content/mode tree,
checks the source fingerprint, then follows an ordered process/container cleanup contract. The
probe runs in a process group of its own; on a deadline the harness signals the whole group (TERM,
then KILL) and waits for it to disappear. The parent then reaps fixed cidfiles and polls the unique
supervisor label across running/stopped state through a full quiet period, and only after that
deletes the projected credentials. That order limits writes into them but does not prove none
follow: each production `docker run` client has its own process group, so one still starting a
container after the quiet window is outside the group kill. Cleanup failure, source
mutation, and repository mutation override the child result in that order. The single
prefixed JSON summary is safe to retain: the CLI version is a provider-labelled semver token and
diagnostics are bounded structural codes, never account names, paths, tokens, raw output, or digests.

Live ACP uses the same shape without weakening normal provider/model switching: the editor going
away (stdin closed) stops the supervisor's generations, a supervisor that does not exit gets its
whole process group signalled, then the label sweep, then credential deletion.
`make check` runs the deterministic harness and contract tests through `make live-process-control`; real prompts
remain opt-in. A tagged test is one or the other by name: `make live-process-control` selects the
deterministic ones by prefix, and only a test that needs a real provider ends in …LiveCompatibility
(its subprocess …LiveChild). `live_selection_test.go` (repository root) fails on a tagged test that is neither,
or whose package the target does not list.

To extend the suite, register the production `Agent` and implement its compiler-required
`LiveCredentials` method. The registry-generic `TestMetadata` validates unique safe basenames,
exactly one primary, a projector for every artifact, portability, and safe auth signals; no
provider-specific metadata row is needed. A projector may deliberately return nil for host-bound
state. Unknown portability and invalid projection fail as `unsafe_credential`, not a skip. The
`all` selector and strict summary include the registered provider automatically, so the helper has
no provider switch.

A source fingerprint proves local immutability and includes device/inode identity. File credentials
carry no refresh authority. Before the prompt, the adapter must prove the projected access token
outlives the run; otherwise standard mode reports `credential_refresh_required` with
`attempted=false`, and strict mode fails. The no-quota version probe still runs for these
preflight skips.

Triage a `skipped` result as a prerequisite: `missing_runtime`, `missing_image`, `missing_cli`, or
`missing_credential` needs local setup; `credential_refresh_required` needs trusted-source renewal,
not necessarily re-login (see [[sign-in-again-is-actionable]]);
`credential_not_portable` needs an env-backed key; `ring_prerequisite` means the consult ring admitted
zero paid calls. A `failed` result after `attempted=true` is upstream compatibility or provider
behavior. `repository_changed`, `source_changed`, `cleanup_failed`, and `harness_failed` are local
isolation failures and take precedence over a provider result. Stable summaries intentionally omit
raw output; reproduce behavior in the deterministic fixture.

## Changelog

- 2026-12-26 - preserved the account probe's project identity and normal worker lease.
  Revoke uses the bounded macOS unmount wait for nested home directories on Docker Desktop.

- 2026-12-26 — Gave the live loop the exact commit command and checked that
  a matching message still fails when the history contains an amendment.
- 2026-12-25 — A real Claude session could resume but could not start the test
  server in its fresh home. Use the provider's mapped folder for both files.
- 2026-12-14 — Check broker receipts separately and seed isolated Apple editor tests.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: its live copy is the access-only token file
  (`projectAntigravityToken`) or `GEMINI_API_KEY`; dropped the Gemini keychain, Vertex and
  `credential_not_portable` cases (nothing emits that result now).
- 2026-11-17 — credential_refresh_required now reads as trusted-source renewal, matching provider-consult-e2e (audit K4-1).
- 2026-11-04 — dropped the sentence on the removed `cooplivetest` machinery from the live ACP
  teardown paragraph; the 2026-10-15 entry below records the removal. Teardown order, the label
  sweep and `make live-process-control` are unchanged.
- 2026-10-17 — live_selection_test.go parses the tagged files, so a test-shaped line inside a string
  no longer counts, shares its Makefile reader with runtime_selection_test.go, and counts a test as
  selected only when live-process-control's own -tags build its file.
- 2026-10-16 — live_selection_test.go moved to the repository root (one check with the release workflow
  test); it also fails when a live-process-control prefix selects a …LiveCompatibility/…LiveChild test,
  or when the target runs a second go test line it cannot read.
- 2026-10-15 — removed the cooplivetest process-control machinery (control descriptor, PGID
  registry, pre-signal credential revocation) and the tag; probes and live ACP now rely on a
  process group, a group kill, the label sweep and deleting the projected credentials.
- 2026-10-15 — five deterministic tests no target selected were renamed into live-process-control's
  prefixes, and internal/live_selection_test.go now pins the naming rule against the Makefile.
- 2026-10-09 — canonical accounts use read-only, nonrenewable snapshots with authority/renewal
  source witnesses; all-provider access-only and pending/missing/unsafe/revoked denial tests pass.
- 2026-10-01 — real Codex recovery passed all code/queue/history checks but failed an
  unstated whole-message equality requirement. Verify the requested subject and unique task
  binding instead, using the production trailer reader. Descriptive-body/coauthor control
  reproduces red; missing/wrong/duplicate bindings and wrong subjects remain denied.
- 2026-10-01 — a completed Grok loop retained only Git's empty blob, falsely rejected as
  repository damage. Verify object integrity without requiring garbage collection; exact
  commit/ref/reflog/index/admin/task checks remain unchanged. Snapshot scratch reproduces red
  before the correction; full contract race passes, including corrupt-object/hidden-commit
  denials. Narrowed this compatibility fixture's retained-data claim; eval isolation unchanged.
- 2026-09-30 — traced a real Codex MCP witness failure to host/guest reset incoherence. Native
  JSON proved tool completion; a model-free same-profile Docker A/B reproduced unlink failure.
  Host truncation still failed the native replay with NUL-prefixed ordered events. Reset in the
  writer's container, preserving exact client argv and stopping before it on reset failure.
- 2026-09-24 — reverified four live parent entrypoints and their clean-child runtime settings.
  A real VM qualification built a managed base but skipped every provider as `missing_image`
  before any paid call; parents now resolve the definition tag before admission.
- 2026-09-22 - selected host-vault isolation, mandatory shared MCP witness, production lifecycle
  decoding and bounded real-controller account recovery; deterministic controls do not claim live proof
- 2026-09-17 - Podman removed as a runtime; its connection capture is gone and a retired name yields no env
- 2026-09-13 - separated native loop commit-message failure categories without changing
  acceptance; generated-hook commit/amend tests check scratch-message equality.
- 2026-09-13 - added a verified unchanged 300-task archive and native search observation without
  changing the credential, completion, proposal, call-budget or cleanup contracts.
- 2026-09-12 - extended the native task fixture with exact proposal/state calls, cross-connection
  call limits, and content-free repair counts; deterministic cap/observation/entry checks retain
  strict repository verification. Native diagnostic remains distinct from full loop-controller proof.
- 2026-09-12 - live loop previously supplied a task-tools prompt without attaching TaskTools;
  corrected the harness and added native refusal-then-repair evidence plus checklist-aware
  repository verification. The direct live fixture is still not the external loop controller.
- 2026-08-10 - source path only: `internal/cli/acp_process_live.go` → `internal/acpctl/process_live.go`
  (the ACP control plane's move to `internal/acpctl`, mechanical rename, no behavior change)
- 2026-07-16 - preserved ACP editor stdin through the live process-control wrapper
- 2026-07-16 - added native-resume ownership and the shared live-result triage ledger
- 2026-07-16 - separated supervision from ACP transcript sharing after live resume exposed the shadow mount
- 2026-07-16 - added two-process exact native-session continuity with a private bounded ID handoff
- 2026-07-16 - added the single-attempt writable task-completion workflow and exact repository verifier
- 2026-07-16 - retained Grok's required non-refresh routing record after live access-only compatibility proved the two-field projection unauthenticated
- 2026-07-15 - made timeout credential revocation use a parent-known tombstone with retry and persistent-failure reporting
- 2026-07-15 - bound records to the harness cleanup identity, preserved process control across ACP self-reload, and made admission/quiescence proof bounded and fail-closed
- 2026-07-15 - gated tagged live processes behind authenticated control, stable PGID records, credential revocation, and process-first cleanup
- 2026-07-15 - resolved runtime contexts to narrow connection fields and denied behavior-bearing Docker/Podman config
- 2026-07-15 - made live metadata compiler-required; added exact projections, runtime capability isolation, bounded evidence, and deterministic cleanup/result precedence
- 2026-07-15 - preserved Codex's required refresh field as an empty, non-authoritative value
- 2026-07-15 - made live execution opt-in, projector-required, and fail-closed for unknown portability
- 2026-07-15 - removed refresh authority, distinguished host-bound credentials, and added cid/all-state cleanup plus redacted diagnostics
- 2026-07-15 - refused copied credentials that could remotely rotate an unchanged source refresh token
- 2026-07-15 - created with adapter-owned credential isolation and strict four-provider live verification
