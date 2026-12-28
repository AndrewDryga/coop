---
name: project-secrets
description: box.secrets — the owner's store locks a secret to hosts, the network approval records its request lines, the box holds a decoy, and a secret broker in the native proxy chain swaps it in headers only on approved lines
subsystem: networking
sources: [internal/box/secret_review.go, internal/cli/secrets_desktop.go, gui/src/views/secrets.rs, internal/egress/secret_lines.go, internal/box/gitenv.go, internal/box/controller_secrets.go, internal/sessionsvc/session_secrets.go, internal/workerproto/job.go, internal/workerconnector/capabilities.go, internal/fleet/jobs.go, internal/networkgateway/native_secret_dns.go, internal/box/image.go, internal/box/open_broker.go, internal/networkgateway/native_secret_usage.go, internal/box/secret_usage.go, internal/cli/acp_refresh.go, internal/box/launch_sections.go, internal/project/project.go, internal/box/secret_store.go, internal/box/native_secrets.go, internal/box/native_broker.go, internal/box/run.go, internal/box/filtered.go, internal/box/network_admission.go, internal/box/network_approval.go, internal/networkstate/admission.go, internal/networkstate/approval_review.go, internal/networkstate/authority.go, internal/networkgateway/native_secret_broker.go, internal/networkgateway/native_secret_broker_test.go, internal/networkgateway/native_runtime.go, internal/networkgateway/service.go, internal/networkgateway/controller.go, internal/cli/secrets_cmd.go, internal/cli/net_approve.go, internal/cli/net_approve_json.go, gui/src/approve.rs, internal/cli/net_diagnostic.go]
updated: 2026-12-28
---

Three authorities, one per question, so no single file can widen a secret:

1. **Which hosts** — `coop secrets add NAME HOST...` writes `<BoxHome>/secrets.json` (0600,
   `config.WithLock`, terminal-only value via `ui.ReadSecret`). BoxHome is one of
   `ConfigExposureRoots`, which `protectRunPrivateState` fences from every runtime mount, so the
   store has the same protection as account `authority.json`. Do NOT run
   `networkstate.CheckPathExposure` on it: that helper treats every config root as exposed and would
   always refuse. `attachProjectSecrets` instead refuses an exact-allowed mount that holds the file.
   The store is version 2: `secrets[NAME]` is a list of values, each with `hosts` and the sorted
   canonical `projects` folders that use it. A folder is in one value of a name at most
   (`validate`), and a launch reads `store.valueOf(name, canonicalProjectDir)`: a project with no
   value of its own gets none, however many other projects saved the name. `SaveSecret` writes for
   one project (`own` splits it off a shared value), `UseSecret` attaches a project to an existing
   value, `DetachSecret` takes it off and deletes a value with no project left. A value with
   no project, or a file in the single-value shape of older versions, is refused. The store key is
   `secretProject`: the stored spelling of the folder, and for a managed fork its project. The
   desktop `hosts` and `drop` commands refuse a terminal and check every digest under the store
   lock (`--also`, `--leave`); they prove freshness, not authority: any host process can still run
   `coop`. The review entry carries `shares`, inside its digest.
2. **Which requests** — `box.secrets` lines (`egress.ParseRequestLine`, canonical text) are a
   request, recorded by `coop approve` in the project's network `Approval.Secrets` (sorted per name,
   `networkstate.CanonicalSecrets`). `pendingApproval` compares them in EVERY online mode —
   including a one-off `--egress open`, which skips the rules — and only offline skips them.
   `secretScopeNotes` derives the terminal and desktop notes from the requested lines only.
   The JSON field `secret_scope` is for display. The digest covers the request lines. The broker
   requires a matching ANY grant for a `_method` query parameter.
   `holdingAdmission` strips them so an editor's holding child never carries secrets.
3. **What the box holds** — a decoy, `coop_decoy_<NAME>_<hmac>`, keyed by the store's `decoy_key`
   over the canonical project path: stable per project per machine, so app data that saved it keeps
   working. `box.Run` calls `attachProjectSecrets` right after `planNativeRun`; a run with no agent account
   (`coop run`, `coop shell`) gets a secrets-only `nativeRun`, which the gateway accepts as a config
   with no accounts. It re-reads the
   approval (an edit after admission must not ride along) and refuses a missing secret, a line host
   outside the saved hosts, `-e NAME`, a provider host, or a name a sign-in seed sets. The value is
   dropped from the env file with the seed keys and the box gets `-e NAME=<decoy>`.

The values ride the existing native broker: `nativeRun.prepareSecrets` mints one leaf per secret
origin pattern (a `*.x.y` pattern gets a wildcard leaf) from the run CA and writes the values to
`secrets.json` beside `config.json` (the config holds only names, decoys and lines). In the gateway
`nativeRunRuntime.serve` puts `secretBroker` innermost in the CONNECT chain, before the ordinary
proxy. Filtered runs dial upstream through `credentialBroker.dial` with one resolver per pattern,
and the controller admits those leases from `LaunchConfig.SecretOrigins` (patterns, matched with
`egress.MatchesDomain`), never from the agent policy. Open runs dial directly. Every connection to a
secret host passes the broker, so its slots are `MaxGuardFlows` and it caps no body.

The broker swaps the decoy as text in every header, but decodes base64 only in `Authorization`: a
re-encoded token there is added to the request's scrub pairs, so an echo returns the token the box
sent. Never decode other headers — the broker would base64-encode the value on demand for an echoing
endpoint (security review, 2026-11-28). A carried decoy is refused when no line of THAT secret
matches, on a path `egress.CleanRequestPath` rejects (decoded `..` prefixes, `;`, slashes, invalid
UTF-8), on an `Upgrade`, and with a `_method` query unless an `ANY` line covers it; method/URL
override headers are dropped. Each refusal records its own reason (`secret_request_refused` only for
"no line", then `secret_path_refused`, `secret_upgrade_refused`, `secret_method_override_refused`):
`coop net blocked` turns only the first into a line to add (`netSecretLines`, from the recorded
request class, whose withheld parts stay `*`). A request without the decoy passes when any line matches it or
`ordinary(host, 443)` allows it (open runs have no `ordinary`; a filtered gateway sets it in
`GuardRuntime.attachNative`, which `TestGuardRuntimeGivesTheSecretBrokerItsRunPolicy` pins). Otherwise it records
`secret_host_request_refused`, which `coop net blocked` answers with the host's TLS 443 rule
(`netSecretHostRules`), never a line: the record cannot prove the path was plain. Responses: `Accept-Encoding`,
`Range` and `If-Range` are dropped so the transport takes gzip and decodes it; any other
`Content-Encoding` on a carried request is refused (`secret_broker_encoding_refused`).
`scrubbingWriter` scrubs every header block (1xx included) and the trailers after `ServeHTTP`;
`scrubReader` scrubs bodies, holding back only a possible needle prefix (SSE stays live).

Elsewhere: `CapturedEgress.Secrets` (`networkstate.SecretsDigest`) lets a filtered `coop acp`
session move to a new box when only the secrets changed — the policy fingerprint does not cover
them. `approvalMode` keeps `COOP_EGRESS` as the posture of a first, secrets-only approval, and
`pendingSecrets` skips a project that resolves offline. Remote sessions: the controller is the authority. `workerproto.JobSpec.Secrets` (lines, bound by
the job digest) and `CreateRemoteSessionRequest.Secrets` (values) meet in
`<state>/acp/<session>/controller-secrets.json` (0600), written by `writeSessionSecrets` in
`beginCreateOperation` BEFORE the intent is stored (the intent keeps only `SecretsDigest`; never put
values in an operation result, which outlives failed creates), checked by `verifySessionSecrets`
before `CompleteCreateSessionOperation`, removed on a failed or rejected create; decoys derive from
the session ID so a retried write is byte-identical; `sessionSecretsEnv` names it
in `COOP_CONTROLLER_SECRETS` for each child, and `attachProjectSecrets` reads it with
`controllerRunSecrets` (job digest must match `COOP_CONTROLLER_JOB`) instead of the store and
approval. Workers advertise `project-secrets:1`; `coop sessions fleet` refuses jobs with secrets
(it keeps command bodies). The repository's `box.secrets` never applies to a controller job, and a
controller job counts no usage on the worker (`nativeRun.countUsage`).

Every client: `secretPins` (exact hosts only; none for an open box serving 443) go as `--add-host
host:127.0.0.1` on the namespace OWNER (open `coop-native-*` via `pinArgs` in run.go, filtered
controller in `helperOptions`) — Docker refuses `--add-host` on a `container:` box, which shares the
owner's /etc/hosts. The broker also listens on `NativeSecretAddress` (127.0.0.1:443, `serveDirect`,
SNI picks the origin cert). In open runs the broker shares that hosts file, so its upstream dial
resolves by a direct DNS query (`dialSkippingHosts`, resolv.conf name servers, loopback answers
dropped); the filtered guard resolves through DoH and is unaffected. Trust: with secrets,
`nativeCACommand` appends the run CA to /etc/ssl/certs/ca-certificates.crt (the base image chowns it
to node) and exports REQUESTS_CA_BUNDLE.

Usage: the broker counts per secret (`native_secret_usage.go`) and writes `usage.json` to
`NativeUsageDirectory`, a writable folder (`brokerUsageFolder`, 0777 inside the owner-only native
parent) mounted only into the guard or the open helper. `brokerUsage.follow` and `merge` fold the
growing per-run counts into `<state>/coop/secret-usage.json` every 3 s and at close (a desktop status watch stamps that file, so the app sees a use within seconds);
`coop secrets` prints them (`box.SecretUsage`). Removing a secret drops its usage.

Provider overlap is per run and per KIND of host: `checkRunSecrets` and the gateway's
`validateNativeRunConfig` compare secret hosts with sign-in route hosts only
(`nativeRun.accountOrigins`), never download upstreams such as Codex's `github.com` plugin
download, which a box reaches through a rewritten `http://127.0.0.1:15445` URL and never by
CONNECT. Do not refuse provider hosts at `coop approve`: a project may run other agents, and an
app's own OpenAI key on `api.openai.com` is fine in a Claude run.

git over HTTPS: `nativeRun.gitHubCredential` picks the ONE secret with a line on exactly
`github.com` whose path ends in `/info/refs`, `/git-upload-pack` or `/git-receive-pack`; two owners
get no helper and a launch caution. `gitConfigForBox` then writes `[credential
"https://github.com"]` with an empty `helper =` (drops an image's helper) and a shell helper that
echoes `x-access-token` and `$NAME`, the box's decoy, so no value or file is involved. git applies
`insteadOf` before asking, so a download rewrite (Codex's `openai/plugins.git`) never gets the decoy;
a secret line covering a rewritten repo gets a launch note instead. The broker swaps the decoy inside
Basic auth; `TestSecretBrokerCarriesAGitPushToGitHubWithTheRealToken` drives a real `git push`
through it to `git http-backend`, and its helper text is a copy of the box's (no import across).

## The desktop app and the agent's request (internal/box/secret_review.go)

The app adds no fourth authority. It is a second way to write authority 1 (the store), for a
program with a trusted form and no terminal:

- `ReviewSecrets(cfg, repo)` is the picture a person saves against: per name the canonical lines,
  the hosts they need, what is saved, `covered`, `approved`, and **every other approval that holds
  the name** (`other_projects` for `KnownProjectPaths`, `other_approvals` for folders coop no longer
  knows, read with `Store.ApprovalsWithSecrets`). That list exists because an approval can hold an
  optional name before any value is saved: saving the value through project A completes the grant
  for project B with no further step in B. Each entry has a `digest` over all of it.
- `SaveReviewedSecret` checks the digest and that every host is one the review showed (asked or
  already saved), under the store lock. A stale form saves nothing. `coop __desktop-secrets
  review|save|decline` (hidden) is its command; `save` reads the value from stdin and refuses any
  process with a terminal, so `echo value | coop …` in a shell never works. `coop secrets add` still
  refuses a pipe.
- `coop status --json` carries the review as `secrets` only for the desktop watch
  (`__desktop-status`), and that watch stamps `SecretReviewFiles` so a save or a request shows at once.
- `RequestSecret` (the `secrets_request` tool, `Authority.RequestSecret` in taskmcp) writes a note to
  `<state>/coop/secret-requests.json`. **It must stay an oracle of nothing:** it answers "waiting"
  whatever the store holds, "saved" only for a request the person answered and only while the
  project still lists the lines it was answered for, and "ready" only when the box gets the secret
  anyway. Errors about the store or the approval records become one fixed sentence; only the
  project file's own faults are shown. A fork's request is filed under, and checked against, its
  project (`forkspace.ResolveProjectBinding`).
- In the app, `gui/src/brief.rs` `told()` keeps every `NeedKind::Secret` row out of the files
  agents read: the project file chooses the names and hosts, so a brief that said which have a
  value would list the store. `views/secrets.rs` `SecretValue` is not a `TextInput`: fixed
  buffer, wiped on pop, clear and drop, no copy, cut, undo, draft or dictation.

## Changelog

- 2026-12-28 — the usage counting moved to `internal/box/secret_usage.go`: `brokerUsageFolder`, `brokerUsage.follow` and `merge`.
- 2026-12-23 — `TestFilteredBrokerChecksEveryDownloadRedirect` follows same-host and
  cross-host downloads through the filtered proxy. The client follows each hop, so
  each request has its own policy check. `TestSecretBrokerRegistryReadAndPublishPermissions`
  checks that general network access and approved secret use stay separate.
- 2026-12-23 — Both approval views explain the active request patterns and filtered behavior.
- 2026-12-23 — the filtered gateway's policy wiring moved into `GuardRuntime.attachNative` so a test pins it; broker tests for the query, a foreign `Host`, another secret's line and a 3xx.
- 2026-12-21 — a file that only drops approved secrets needs no new approval: `pendingSecrets` passes on `Approval.CoversSecrets`, and `attachProjectSecrets` gives the box only the names the file still lists. A changed line or optional mark still waits. Usage is folded in every 3 s and kept by the hour for 7 days (`SecretUse.Hours`).
- 2026-12-21 — the desktop app's secret form, the review and its digest, and `secrets_request`
  (task 2026-12-17-add-and-manage-a-project-s-secrets-in-the-app). Two security reviews; the
  second found the brief leak and the lines oracle, both fixed with tests.
- 2026-11-30 — github.com credential helper for git over HTTPS (spec slice 8 of the box.ssh task).
- 2026-11-30 — refusal reasons split so `coop net blocked` can name the missing line, and the network rule for a refusal that carried no secret.
- 2026-11-28 — overlap compares sign-in hosts only; download upstreams may be secret hosts.
- 2026-11-28 — remote sessions take secrets from their controller.
- 2026-11-28 — exact secret hosts pinned to the broker for clients that ignore HTTPS_PROXY.
- 2026-11-28 — usage counts per secret in `coop secrets`.
- 2026-11-28 — created with the feature (task 2026-11-28-keep-project-secrets-like-gh-token-outside-the-b).
