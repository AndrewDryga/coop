---
name: restricted-networking
description: the layers between an --egress filtered flag and docker run, where network authority lives, the precedence ladder, and what a filtered run refuses
subsystem: networking
sources: [internal/applevm/build.go, internal/box/apple_admission.go, internal/runtime/docker_inspect.go, internal/boxlimit/limit.go, internal/networkstate/on_approval.go, internal/networkstate/worktree.go, internal/forkspace/linked_worktree.go, internal/cli/net_settings.go, internal/scaffold/network_settings.go, internal/cli/net_approve_json.go, internal/networkstate/approval_review.go, internal/cli/net_watch_all.go, internal/runtime/docker_build.go, internal/box/fork_approvals.go, internal/networkstate/fork_approvals.go, internal/box/build_context_ignore.go, internal/cli/fork_cmd.go, internal/cli/fork_cmd_test.go, internal/box/filtered_test.go, internal/runtime/docker_lifecycle.go, internal/runtime/docker_test.go, internal/egress/snapshot.go, internal/networkgateway/controller.go, internal/networkgateway/credential_broker.go, internal/networkgateway/events.go, internal/networkgateway/guard.go, internal/networkview/records.go, internal/networkreport/report.go, internal/networkstate/admission.go, internal/networkstate/authority.go, internal/networkstate/snapshot_retention.go, internal/networkstate/project_anchor.go, internal/networkstate/approval_forget.go, internal/networkstate/qualification.go, internal/networkstate/bundles.go, internal/box/network_admission.go, internal/box/network_bundles.go, internal/box/network_approval.go, internal/box/network_forget.go, internal/box/network_setup.go, internal/box/authority_mounts.go, internal/box/credential_broker.go, internal/box/filtered_mounts.go, internal/box/filtered_services.go, internal/box/composecheck.go, internal/box/derived_image.go, internal/box/project_build.go, internal/box/locked_image.go, internal/box/run.go, internal/networkstate/image_files.go, internal/networkstate/image_trees.go, internal/networkstate/project_builds.go, internal/agent/network_bundle.go, internal/agent/locked_clients.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_credentials.go, internal/agent/grok.go, internal/acpctl/network.go, internal/cli/acp_cmd.go, internal/cli/acp_network.go, internal/cli/net_cmd.go, internal/cli/modelscache.go, docs/networking.md, internal/sessionsvc/acp.go, internal/networkstate/approval_generation.go, internal/cli/acp_refresh.go, internal/acpproxy/restarter.go, internal/box/network_transports_live_test.go, Makefile, internal/egress/policy.go, internal/cli/network_flags.go, internal/sessionsvc/network.go, internal/config/config.go, internal/cli/doctor.go, internal/cli/eval_trial.go, internal/cli/eval_loop.go, internal/box/launch_sections.go, internal/networkstate/approval_withdrawal.go, internal/networkstate/execution.go, internal/box/native_open.go, internal/box/native_broker.go, internal/box/filtered.go, internal/networkgateway/service.go, internal/box/mcp_broker.go, internal/box/uses_network.go, internal/networkgateway/apple_direct.go, internal/box/apple_service_proxy.go, internal/applevm/init/main_linux.go, internal/box/apple_execution.go, internal/box/apple_services.go, internal/networkgateway/apple_meter.go, internal/box/apple.go, internal/box/apple_image.go, internal/box/apple_build.go, internal/networkgateway/apple.go, internal/runtime/apple.go, internal/networkgateway/collector.go]
updated: 2026-12-29
---

A broker chooses its own upstream. Both runtimes report these connections with source
`broker`, separate from workload rules even when a server also has a direct grant. The
operator's destination list and watch output label and count the two paths separately.

In a supervised Apple box, start the socket bridge before coop-entry launches the provider
supervisor. The persistent listener belongs to the supervisor. It must stay outside the
provider session or the descendant drain waits for the listener until timeout. Keep
`setpriv` as the first executable whenever the launch requires no new privileges.

Apple Container 1.7.1 uses a VM per launch. TLS, service and address rules require a NIC with a per-VM nftables policy installed before the entry point.
A filtered service has its own host-only network shared with the run's other VMs.
The VM redirects public TLS ports and sends DNS through a private socket. The Mac
checks SNI and the original port with the same policy as the ordinary proxy.
Service sockets have no broker authority. Bind the launch ID to the lifeline before
starting a migration and to the network record once the addresses are known.
Remove a filtered stack only after confirming that its owning agent has gone.
After a failed health probe, check the running VM name and instance label together.
An exited service cannot become healthy by waiting through its retry budget.
Service names and aliases are for lookup. Only the service name and live VM address bind
a firewall grant. Bind cgroup limits both before admission and in the OCI configuration,
since vmexec reapplies the VM memory allocation while starting the workload.
The guest listens on a socket published into a short, private directory on the host. The
host connects to that socket and dispatches only the per-run task and proxy capabilities.
Apple accepts individual read-only files with `-v` while `--mount` expects a directory.
The ordinary TLS proxy checks CONNECT and ClientHello together. A fresh setup must
prove the stock manifest and pass the real network smoke. Only the dedicated Apple
admission path consumes that record. A random launch tag pins the inspected manifest
until the VM holds the image open. A project approval also covers the input digest and added OCI layers.
Large image transfers can delay other store mutations. The guest waits for the
host to remove both temporary tags before admitting a workload. If removal fails,
confirm absence in a valid inventory and verify the image ID before retrying.
A stopped VM can still be retiring through `--rm`. Recheck its name, run label and
installation before forcing removal. Reserve time to verify absence and seal the receipt.
The Apple builder can close the stream on a long recipe before reporting a build step.
Keep the stock recipe under the budget checked by TestAppleBaseRecipeSize.
If a Docker ignore exception selects a file under an excluded parent, the Apple
builder can omit the parent and reject the transfer with “changes out of order”.
Use the verified, filtered snapshot. Give the builder a separate identical recipe
with rules that preserve file visibility and allow those parent directories.
Keep the original controls intact for COPY and for approval.

The host checks its boot image ID and a digest of each VM's controls. The wrapper pins the
same filesystem programs as Docker before admitting the workload. Keep the workspace share out
of the final service mount table. Each file or directory comes from a descriptor resolved
inside that one share. Keep the original workload cgroup empty until revalidation. Only a
post-workload packet sample, drained host proxy and confirmed VM absence allow a complete
receipt. A VM that disappears before sampling has only lower bounds.

On Docker a filtered box runs behind a per-run
gateway. Five boring layers stand between that mode and `docker run`:

1. **Policy** — `internal/egress`: rule grammar, normalization, exact/wildcard matching, provider
   bundles, `Compile` → an owner-keyed `Snapshot` with a fingerprint (egress/snapshot.go). It
   combines already-authorized inputs; it approves nothing.
2. **Authority** — `internal/networkstate`: an owner-private `Store` under
   `~/.local/state/coop/network` (`box.NetworkStatePath`). `Open` refuses when that root is
   reachable from any agent mount (`networkstate.Open`), so it is never a box mount.
   Each capture is published once as `snapshot-<fingerprint>.json`. One a project admission created
   carries an `admitted-` marker and goes once no run record names it and nothing admitted or
   loaded it for 90 days, serialized on `snapshot-lock`; a controller job's stays for good, and so
   does one from before markers ([[network-consumers]]). A setup record
   (`qualification-<id>.json`) gets the same treatment: every capture and box start that uses
   one marks it (`HoldQualification`, `qualification-held-<id>.json`), and `SetupNetwork` removes,
   under `qualification-lock`, a record a newer one with the same image pair and clients replaced
   once no unsealed run names it and nothing used it for 90 days (`RemoveSupersededQualifications`).
3. **Admission** — `box.AdmitNetwork` (box/network_admission.go) resolves the posture and, for
   filtered mode only, captures the frozen policy the gateway will enforce. Once the mode resolves
   to filtered, `checkFilteredRuntime` is the first gate: a runtime that cannot serve the gateway is
   refused before `networkstate.Open`, so asking for something this host cannot do leaves no
   authority state behind. `SetupNetwork` and `AdmitControllerJobNetwork` ask the same question first.
   The shared MCP file is handled in two halves: its SOURCE is proven on every launch (outside
   every mount, parseable — `networkMCPSnapshot`), but its destinations and the gateway's MCP
   qualification rules (literal only, HTTPS on 443, no `headersHelper`/`oauth`) are derived only
   once the posture is filtered (`networkMCPDependenciesOf`), because on an open box those rules
   refuse ordinary client features.
4. **Launch** — `box.Run` branches once, on `spec.CapturedEgress` (in
   `runWithCompositionArtifacts`): non-nil takes the `filtered*.go` family, nil takes the open path
   byte for byte.
5. **Per-host qualification** — `SetupNetwork` (`box/network_setup.go`), run by the first filtered
   launch that finds no current proof (`box/network_admission.go`, `ensureNetworkQualification`)
   and by `coop net setup` on demand.

Exact container stop and bounded retained-archive reads use the frozen Docker HTTP endpoint
directly. Stop keeps the requested grace period and requires a fresh inspection proving absence
or a terminal state, including after a lost reply. CopyArchive reads at most the caller's bound
(up to 4 MiB), rejects partial/error responses and verifies daemon identity before returning
bytes to the caller's tar validator. Neither operation launches a Docker CLI subprocess.

Authority never comes from the repository or the box. A repo's `box.egress`, its `box.egress_rules`,
and a rules file that lives inside an agent mount, are *requests*; a host process turns them into a
grant with `coop approve`, the only caller of `Store.Approve` (`box/network_approval.go`): a person
at its terminal prompt, or a program with `--json` then `--digest <d> --yes` (cli/net_approve_json.go).
That pair is not a person check: any program running as the user can call it, as it could drive the
prompt with a pty. `--json` reads through `box.PreviewProjectNetwork` (no store, lock or marker); its
digest is an unkeyed SHA-256 over what a yes saves (project, replaced and new approval content, file
access), never the store's keyed digest, which binds the random marker anchor a first review creates.
`--yes` checks the preview, reviews for real, checks again, then commits; it never runs the service
rules offer or the SSH follow-ups, and refuses a plan that would ask them. It also refuses a project
or file access path that is not valid UTF-8: encoding/json writes each bad byte as U+FFFD, so two such
paths would share a digest while a yes saves raw bytes. The approval is
the EXACT snapshot of the file — mode, normalized rules, and each named service's reviewed
definition — and ONE read-only check decides whether the file and the approval differ:
`Admission.pendingApproval` (`networkstate/admission.go`), surfaced as `AdmissionPreview.Pending` /
`*PendingApproval`. `coop init`, bare `coop net`, `coop approve` (which then has nothing to ask and
writes nothing) and every launch through `AdmitNetwork` read the same answer, so no two of them can
disagree. One pending request does not refuse a launch: with an approval on record, a request that
keeps everything approved and only asks for more is marked `PendingApproval.Additive`
(`Admission.addsOnly`, `networkstate/on_approval.go`: whole normalized rules, filtered to open only,
equal service digests, whole secrets with their optional mark, whole SSH requests). `admitNetwork`
then replaces the request with the approval (`Admission.OnApproval`), previews again and admits only
if nothing is pending under an approval of the checkout's own. `approvedRunSecrets` and `sshApproval`
accept a file that names more and attach only approved entries. The agent's note
(`awaitingAccess`, `network_summary.go`) is read from the file and the approval when each box
starts, not carried from admission, so an editor session's boxes get it and lose it after
`coop approve`. Withdrawal, drift, a missing or inherited-then-dropped approval and a broken file
are never additive. Without an approval only a widening is pending — `open`, or any rule; filtered/offline
with no rules is what coop grants on its own, which is why a fresh `coop init` project (explicitly
`filtered`) launches without a review. The file's mode counts only where it would decide anything:
without an approval, under `--egress` or `COOP_EGRESS` the file's `open` is moot and is not pending.
An approval outranks `COOP_EGRESS` open/filtered, so a `box.egress` that is not the approved mode is
pending with `COOP_EGRESS` set as without it, and only a one-off `--egress filtered` leaves it moot;
its refusal names the file's setting and the `COOP_EGRESS` (`changedProjectMode`), and a refused or
held launch prints no `ignoredHostEgress` notice. `approve` has no
`--mode`: to change access you edit the file. An approval binds three things beyond the rules: the
project directory's private two-link anchor (a replacement or copied marker is pending; allocator
metadata alone is never trusted), the reviewed Compose stanza of every `service:` grant as a digest
recomputed at launch (`composeServiceDigests` in box/composecheck.go, `requestedServiceDigests` in
box/network_approval.go), and the same capability gate a launch applies — an unenforceable rule is
refused at review, not remembered. `coop net forget` is the way back and the only caller of
`Store.Forget` (networkstate/approval_forget.go): it removes exactly one approval file under the
approval lock, proves the removal, and touches no evidence. It cannot sweep — a record is filed
under a plain SHA-256 of the canonical path (`Store.projectKey`) and stores no path, so the store
can answer "is this project approved?" and never "which projects are?" — and it derives that id
LEXICALLY (`Store.ApprovalAt`), which is the only way to name the record a deleted checkout left
behind. An approval made through a symlink is filed under its target, so once the link is gone its
path locates nothing, and forget says so instead of removing another project's. Approvals,
withdrawals, run records and setup records each have one version; a file of another version is
refused with its path and both versions, never skipped, so a withdrawal coop cannot read still bars
its project. Observed traffic is
evidence, never a grant. Admission marks the resolved posture explicit through `cfg.SetEgress` (in
`AdmitNetwork`), so the project overlay cannot decide the mode a second time. An open or offline
run writes NO host state — the preview creates no owner key (`networkstate.PreviewAdmission`);
only a filtered one, the default, opens the store.

Linked Git worktrees can use a live parent network approval. `Store.networkPolicy` checks the
local record, marker and withdrawal first. Only a clean first use can reach the main checkout
through `forkspace.WorktreeParent`. The parent still needs its private anchor. Admission compares
the approved policy with the worktree’s normalized rules and service digests before considering
one-run overrides. An omitted mode cannot inherit open. Policies with secrets or SSH grants
stay local. The snapshot ID belongs to the worktree. `coop net forget` there writes a local
withdrawal even when there is no local approval file. Use the stored spelling of the checkout
path for both lookup and withdrawal. The parent keeps its approval. Operator-only services
do not use the parent's service digests.

Trusted new-fork creation calls `box.SnapshotForkApprovals` before publishing the checkout. It
copies existing grants into fresh fork identities once; launch and resume never fetch a later
parent grant. Network rules and service digests stay unchanged, as do service secret paths, image
pins and volume identities. The build's reviewed-files digest copies, while the path-specific
image proof is rebuilt normally. Reusing a fork name retires its old image grants as well as its
build review. Parent and fork network records are locked separately: their IDs can share one
approval lock stripe. See [[forks-snapshot-parent-approvals]].

Removing a fork (`forkctl.DestroyFork`, and merge's `destroyLandedFork`) calls
`box.RetireForkApprovals` while the checkout still exists, because its markers are the only proof
of which records are its own: its service and case-exposure approvals, then its service anchor,
then its network approval, anchor, build review and image grants. A network withdrawal at the path
stays. A failure keeps the fork for a retry; `rm --force` deletes it anyway with a warning. A
marker whose private anchor is missing proves nothing and is skipped.

A fork's loop, interactive start and local ACP admit against the fork's own checkout (no
`PolicyRepo`), while fork merge gates set the parent and controller jobs their staged source.
`coop approve` reviews only the project it runs in (`netProject`: the working folder's checkout),
so the refusal's review line comes from `box.ApproveCommand`: plain `coop approve` when that is the
launch's policy folder, else `cd <folder> && coop approve` (`box.CommandIn`). `coop tasks watch`
names the same command for a fork task stopped on the refusal, and its restart of the fork's loop
goes back first: `cd <project> && coop fork <name> --loop -d`, since the person is then in the
fork's folder.

Approval review has a two-phase concurrency rule. An exact existing marker/private-anchor pair may
be reviewed read-only without pausing running boxes. Any missing, replaced, or moved binding is a
transition: `ReviewProjectNetwork` takes the project's exclusive service-launch lock, re-reads the
policy and pending state, then creates or re-enrolls the pair. `Store.Approve` never performs that
transition later at the prompt boundary; it reuses the reviewed pair exactly or returns
`ErrApprovalChanged`. This prevents marker deletion or checkout movement between an unlocked probe
and enrollment from crossing an active sandbox mount window.

A box's policy never changes after launch. What `coop approve` and `coop net forget` do to running
work is one host-wide counter, `approval-generation.json` (`networkstate/approval_generation.go`),
advanced under its own lock after the approval change is durable: it names no project, grants
nothing, and only tells a long-running supervisor to admit again. Readers compare for any
difference, so a missing or unreadable counter restarts at a random value; a change that cannot be
announced is still saved (`ErrSessionsNotTold`: ✓ plus a caution, never ✗). A filtered `coop acp`
supervisor (`cli/acp_refresh.go`) polls it every two seconds and at turn end and re-runs its startup
admission — the frozen spec, options and provider/account scope, `ExistingQualification` (no host
setup; `box.ErrNetworkSetupRequired`) — once every thread is idle, or at once when its factory
starts a box anyway (a respawn, a switch). A new capture drains the warm pool; the live box is then
REPLACED: a replacement starts parked for `Control.PeekSpawnTarget` (what the next spawn will run,
an in-place model change included), must keep running for `acpRefreshSettle` (about a filtered box's
start), and only then does the proxy restart the idle child (`Restarter.RestartIfIdle`) with the
factory handing it over. Any refusal reverts to the capture the live box runs and drops a prepared
replacement, so an announced withdrawal is never followed by a swap onto the withdrawn rules; while
the counter cannot be read nothing is switched (an approval change that could not be announced
reaches the session only when it reconnects). There is deliberately no way back after the switch:
returning to the old box's rules would widen a session whose new approval narrowed them, and an
agent can make its own box exit. Editor notices are fixed text; a withdrawal is notice-only. Fork
ACP, loops and direct runs keep the policy they started with.

ACP supervision carries this explicit mode through `spawnBox` to initial, replacement and warm
children, removing any conflicting ambient `COOP_EGRESS`. Each ACP-backed `coop models` probe
admits separately on a cloned configuration, for its exact selected provider/account only
(`cli/modelscache.go`, `admitModelProbe`). It follows the same project/remembered-policy ladder;
it never admits the editor toolbar's alternatives or exports a default `open` to bypass project
tightening. The child re-proves its capture and account binding normally. Host setup may run
before bounded adapter startup; completed native bootstrap starts a fresh 15-second catalog budget.
Startup has a separate 60-second limit and cancellation still owns exact setup cleanup. Host-command
catalogs do not launch a box. Exporting a mode alone grants no filtered authority.

A withdrawal marker (`networkstate/approval_withdrawal.go`, written before the grant is cleared)
outranks the ladder below for an ordinary launch: with no approval it makes every launch but an
offline one pending rather than letting the built-in default reopen it, and only `coop approve`
removes it.

The precedence ladder, one line: invocation `--egress` → remembered approval posture → explicit
`COOP_EGRESS` → project `box.egress` → filtered (`networkstate/admission.go`, `resolveMode`).
`box.egress` tightens only the default: a `COOP_EGRESS` that reaches more still decides, and the
launch and `coop net` say so (`widenedProjectEgress`); a one-off `--egress` says nothing more.
Rules only add to filtered access and never change a chosen mode. Under a one-off `--egress open` or
`offline` the project's request (rules, services) is set aside: `pendingApproval` returns nothing
for it, nothing is captured, and the launch's network section says `This project's network rules
do not apply to this run.` (`launchSections.projectRulesSetAside`). Under any other non-filtered
mode — a remembered open/offline posture, `COOP_EGRESS` — the rules stay a pending request, because
approving them still changes what later runs get (a remembered approval outranks `COOP_EGRESS`).
The person's own `--allow-domain`/`--egress-rules` on a run that is not filtered are refused by
name before the pending check (`checkRuleFlags` in box/network_admission.go); `egress.Compile`
still refuses rules outside filtered as the backstop. A rules file is one top-level `egress_rules`
list; any other shape gets that shape and an example (`egress.DecodeRules`). The built-in default was
open until 2026-11-03 (owner's call, task
2026-11-03-choose-the-default-network-for-boxes-outside-a-c); `config.Load`'s unset COOP_EGRESS
says filtered too. When nothing chose the mode, `AdmissionPreview.Default` marks the capture
(`CapturedEgress.Default`, display only) and the launch's network section opens with
`Filtered by default. Use --egress open for unrestricted access.` On a runtime without the gateway
that default is refused by `checkFilteredRuntime`, never downgraded to open. co:op's own boxes that
run the ordinary image keep open networking unless `COOP_EGRESS` chose a mode: `coop doctor`'s
probes and an ordinary `coop eval` trial skip admission (`doctorConfig`, `evalTrialConfig`), and a
loop trial's child is handed the same choice as `COOP_EGRESS` (`evalCandidateEgress`, all in
`internal/cli`). Sign-in goes through admission and gets the default like any launch. In
`box.Run`, a project file can only tighten a launch that skipped admission
(`applyProjectPolicy`): its `open` never replaces the filtered default. There is no hard ceiling:
nothing ever produced one, so the field and its clamp were deleted. Controller-authored jobs use `CaptureJob` instead of
this local approval ladder; they do not consult or clear local withdrawal markers, and ordinary
admission stays barred. A person spells no-network access `offline` everywhere — `--egress`,
`COOP_EGRESS` and `box.egress` — and `none` is refused, never an alias. `egress.ParseWord` (the
flags, `project.Load`) and config's `parseEgress` (a leaf that cannot import egress) turn it into
the internal `none`, which snapshots, approvals, execution records and the session API keep
(`egress.ParseMode`). Anything handing a mode to a child coop renders `Mode.Word()`: the fork
loop's re-rendered flags (`cli/network_flags.go`) and the three `COOP_EGRESS` writers
(`spawnBox` in `cli/acp_cmd.go`, `sessionACPChildEnvironment` in `sessionsvc/acp.go`,
`networkChildEnvironment` in `sessionsvc/network.go`); a child handed `none` would refuse to
start.

A capture can grant nothing at all: `AdmitNoDestinations` (box/network_admission.go) admits a
filtered launch of a project with an empty input (no project rule, provider bundle or MCP server),
refuses a spec with an agent, homes, sign-in, serve or services network, never sets the host up or
builds, and reads the captured policy back to refuse any grant. Its `CapturedEgress.NoDestinations`
makes `box.Run` turn off `box.network`, serve and the Compose file after project policy and skip
`box.ssh`, `box.secrets` and `uses:`; `prepareFilteredExecution` refuses a run that still asks for a
way out before Docker (`asksToReach`) and a gateway `LaunchConfig` that reaches anything
(`reachableFrom`). It still runs the project's filtered
image, so `coop init --check-tools` uses it to check a filtered project's tools
([[init-plan-runs-on-a-mirror]]). Unlike `AdmitHoldingNetwork`, it does not hold prompts: the box
runs a command, and a pending project request does not stop it, since nothing of the request is
granted.

Qualification has two halves. The release half is the `networkruntimee2e`-tagged suite —
enforcement and denial evidence, a lost guard, every transport the grammar accepts and a killed
run's recovery — and it is what the published support matrix rests on. `make network-runtime-e2e`
runs it on Docker against a fresh owner-only store (or the one `COOP_NETWORK_TRIAL_STATE` names); it
is never in `make check`; CI's `network-runtime` job runs it through `make live-qualification`,
which fails on a skip `tools/livequal/allow-linux.txt` does not name. Its fixture container has a fixed name, so
one run per daemon. Credentialed providers through the gateway are the live
`make provider-network-live-e2e-all`.
The per-host half is `SetupNetwork`: it builds the pinned gateway and locked client images for the
bound daemon, runs ONE smoke through the ordinary launch engine (allowed TLS with no proxy
variables; a denied name, a raw IP, metadata and the resolver all refused — `smokeScript`,
`setupChecks`), and once that run's own sealed receipt passes, writes a plain version 2 record: the
image pair and runtime binding it proved, the client builds, the contract and the smoke run's id,
under the hash of its content (`qualificationID`). It is machinery, not a decision, so an ordinary
filtered launch runs it itself when
`currentQualification` finds no record that covers the policy, was made on this daemon by this
coop's definitions AND still names an image pair that exists (`box/network_admission.go`); the
launch continues on the record setup left. Setups serialize on `Store.LockSetup` (`setup-lock`
under the root, 30 min bound), so two first launches never build the same images side by side.
That lock is per state root, and another root or OS user on the same daemon rebuilds the same
tags, so a cached build must reproduce the ID a record pinned. `dockerBuildEnvironment` turns off
BuildKit's default attestations for that: on the containerd image store (Docker 29's default for
new installs) the ID is the index digest, and the default provenance record gave every cached
rebuild a new one, so each root's setup invalidated every other root's record.
The session daemon passes no qualifier (`network_session.go`): an API request never builds images,
so a host must be prepared with `coop net setup` before a filtered session. The transcript is the
whole result — two sentences, one `✓`/`✗` line per proved property, one verdict; a check failure is
`ErrNetworkSetupFailed`, which `cmdNetSetup` maps to exit 1 without repeating the verdict. Nothing
else builds an image or installs tooling at launch.

The locked client closure has two supply-chain arms with the same identity rule. npm clients come
from the embedded exact package lock and registry SHA-512 integrity; a native artifact carries one
versioned HTTPS object URL and a co:op-owned SHA-256 digest. The image downloads that object without
following redirects, verifies the digest before decompression, and only then installs it. One
physical executable may record both CLI and ACP coverage only when provider, package/artifact,
launcher argv and environment controls are byte-for-byte identical. Codex and Claude use this
shared npm shape; Grok uses the direct checksummed GCS object, and Antigravity one named member of a
checksummed GCS `.tar.gz`. A floating installer, downloaded
checksum, mismatched platform URL, or two conflicting declarations is not a locked client.

Every mode uses the same base. `baseClientClosure` renders the install and read-only
permissions together. A filtered launch sets `COOP_FILTERED_PATH` for entry and login.
The launchers in `agents.LauncherDir` (`/opt/coop/bin`) come first so an asdf shim cannot shadow
a client. Each adapter's `UpdateControls` ride in the closure too (environment in `ENV`, files under
`/etc` via `COPY system/ /`), so the closure digest covers them: changing one re-qualifies every
host's filtered setup on its next launch. The base build asks the runtime for its platform
(`Runtime.BuildPlatform`) because the closure's native paths and Grok's artifact are per-arch.

Traps:

- Docker 27's `container stop` long flag is `--time`; Docker 29's is `--timeout`. Bound cleanup
  uses the stable `-t` spelling (`runtime/docker_lifecycle.go`) and still confirms the exact
  container's terminal state. A parser failure otherwise makes setup report unfinished cleanup,
  even after packet checks pass. A Debian DinD worker also needs the modern CLI and Buildx
  together, plus identical worker/daemon bind-source paths; installing Buildx beside CLI 20.10
  does not make `docker build --builder` work.
- A normal repository-read-only session has a writable, private `.coop-output` bind. Its trusted
  emitter uses `source:target`, Docker's default RW form, not redundant `:rw`: both complete-plan
  filtered parsers permit only that form or explicit `:ro`. The output's exact private-state
  allowlist and inspected RW equality remain mandatory; do not relax parsing or repository RO.
- A filtered run's box is the LOCKED client image, or that image plus the project's own layers.
  A project `.agent/Dockerfile` is explicitly built on the host with `COOP_BASE_IMAGE` set to the locked image,
  through the ordinary project build path, under its own tag `coop-<repo>-<path hash>-filtered:<hash of the
  client image>` (`box/derived_image.go:BuildFilteredProject`) — so an ordinary and a filtered build never collide and
  a new client image forces a rebuild. TWO proofs, both read from the BUILT image and never from the
  Dockerfile text, gate it (`box/derived_image.go:proveDerivedImage`): the locked image's `RootFS.Layers` must be a
  PREFIX of the built image's, and every pinned client entry point (launcher, each `Exec` element
  including `/usr/local/bin/node`, and every `RequiredExecutables` path) must be byte-identical in
  both images. The complete `/opt/coop/clients` directory archive is also hashed, so changing,
  adding or removing an imported JavaScript dependency is refused. The file and tree reads happen
  in a container that is CREATED AND NEVER STARTED (`runtime.Docker.FileDigest` and `TreeDigest`):
  asking a tampered image to describe itself is how the check would be defeated. Both reads are
  memoized per immutable image ID in the process and owner-private store
  (`networkstate/image_files.go`, `networkstate/image_trees.go`). Host setup records the locked
  image's pinned files while it has the daemon in hand; the first derived-image proof records the
  complete tree. A record that is missing, damaged or for another image/root is a MISS and the image
  is read; nothing there can make a changed image pass. `COOP_IMAGE` stays refused at
  admission (`checkFilteredSupport` in box/network_admission.go): nothing qualified it and no proof
  can.
- The explicit filtered-build CLI cancels its context on SIGINT/SIGTERM: the runtime build owns
  a separate process group, so terminal signals alone cannot clean it up. Cancellation stops the
  builder and its children, removes staged inputs, and never publishes an unfinished approval.
- `coop net setup` also needs a signal-bound context while it builds the locked client and gateway
  images. A bare `context.Background()` lets co:op exit on SIGTERM while Buildx continues in its
  separate process group; the build can fill a constrained host after the CLI is gone. Runtime
  process-group cleanup occurs only when the setup context is cancelled. A failed setup never
  publishes host qualification; leftover Docker cache may still need operator cleanup.
- Only a person approves new project build files under restricted networking: `coop build --egress
  filtered` prepares the filtered image; plain `coop build` follows the effective project posture.
  The build itself still has ordinary Docker networking, so review the Dockerfile and copied files
  first. It records a per-project review digest (`projectBuildReview`: staged tree, Dockerfile path,
  daemon, build settings; no client identity). `AdmitNetwork` rebuilds with no prompt only when that
  digest still matches, which covers a new client image and a lost image, and decides again on the
  snapshot's digest in `buildPreparedFilteredProject` under the project's build lock. A rebuild never
  writes the review, so it cannot add files. The review record also lists each staged path's own
  digest (`contextDigestFiles`, `ProjectBuildReviewedFiles`; dropped above 2 MiB), only so a refusal
  can name the changed files (`projectBuildChange`) or say that only settings or co:op's client image
  changed; it grants nothing. A person's build warns when 100+ staged files are never copied
  (`uncopiedContextFiles`), since each still voids the approval when it changes. `filteredProjectImage` consumes only a version-2
  approval, never building on a miss. Legacy version-1 automatic-build memos are not authority. An
  open editor connection may build a missing project image; ordinary launches do not rebuild changed
  project inputs. `BuildWith` refuses automatic project builds for filtered/offline modes.
- Approval binds the exact sanitized, Docker-filtered context (kind, path, mode/link target, bytes), daemon, locked
  image, client closure, tags, Dockerfile path and build environment. Only a build writes
  it, after both image proofs, for the digest produced WHILE staging and the ID from `--iidfile`.
  Publication failure fails the command. A launch requires matching inputs, a present immutable ID
  and both proofs. The old cache-purity Dockerfile parser is gone: external inputs are fetched only
  while building, explicitly or as a rebuild of approved files. Linked Dockerfiles/ignore files are refused BEFORE building, not just
  excluded from cache reuse. Staging and the digest use Git's model (`contextFileMode`: 0644 or 0755
  from the owner's execute bit; `withoutEmptyDirectories`), because a checkout's other bits are its
  umask's and Git carries no empty directory, so a fork of a commit must match its parent's approval.
  A 0600 file therefore reaches an image as 0644. Staging excludes shadowed secrets/Git.
  The configured Dockerfile's `.dockerignore` takes precedence over root `.dockerignore`, including
  an empty specific file. Both staging and readiness omit Docker-excluded source; the Dockerfile,
  active ignore file and required parent directories remain covered. Docker exceptions cannot
  restore sanitized paths. This repo's toolchain image allowlists its three copied tool files.
  `.agent/project.yaml` and the approval markers are in no context, so a rule edit or its approval
  revokes no build. Only `.git/info/exclude` hides a marker otherwise, which a project with no Git
  does not have. `refuseCopiedProjectFile` explains a by-name COPY or ADD before a build; the image
  stays clean without it.
- Direct, fork, loop and ACP launch checks defer ordinary-image availability until admission:
  filtered runs need only the prepared filtered image. Offline still requires an existing ordinary
  image, preventing an implicit runtime pull. Filtered ACP warming keys the actual approved image
  and current build inputs, not an unrelated ordinary tag.
- The host qualification keeps naming the LOCKED image, and so does the execution record's
  `ClientImage` — the derived image is recorded beside it as `ProjectImage`
  (`networkstate.Execution.ProjectImage`), evidence of what ran, never authority. The preflight
  smoke may never carry one; it qualifies the client image itself.
- Extra runtime arguments (`COOP_RUN_ARGS`, `coop … -- …`) are reduced to bind mounts,
  `-e KEY=VALUE` and `--label KEY=VALUE` (metadata: fleet accounting, a live test's reaping key — it
  changes neither what the box knows nor what it reaches, and `validateMountsContext` already admits it);
  the operator can also request one Docker layer size in `COOP_RUN_ARGS`. The parser normalizes it
  to bytes. Check the inspected storage setting before start, including on the kernel path, and
  count the normalized options only once when choosing the filesystem backend. Mounted storage
  has separate limits. Other flags are refused by name (`filteredExtraArgs` in box/filtered_mounts.go). co:op's ownership
  labels take precedence if an operator uses the same key. The gateway, not the environment, is the
  boundary — and a bind that IS or CONTAINS the runtime's control surface (`/var/run`, `/run`,
  `/proc`, `/sys`, `/dev`, `/`, the bound endpoint's socket) is refused too (`runtimeControlPaths`
  in box/filtered_mounts.go): one curl over a daemon socket starts a container no gateway sees.
- Mount validation distinguishes host authority from agent-writable roots. `BoxHome` is
  protected against exposure but is not mounted wholesale, so a normal selected profile
  beneath its default `agents/` tree is an independent bind. The selected profile itself
  is writable by the agent; a second bind beneath it is refused (`box/filtered.go`,
  `box/filtered_mounts.go`).
- Native homes and public broker helpers emit CSV `--mount` bind descriptors. Filtered
  validation reduces those descriptors to the existing mount grammar for checks, but
  retains `--mount` so a missing source is never created. Canonical CSV preserves quoted
  paths and readonly state; duplicate fields, non-bind types and ambiguous delimiters
  refuse. Generated helpers retain their exact inode binding like ordinary generated mounts.
- The gateway captures every TLS port the policy grants (`Snapshot.TLSPorts` in egress/snapshot.go)
  plus DNS on 53; the upstream port comes from the kernel's redirect record (SO_ORIGINAL_DST),
  never from the client, and a dial straight at the guard listener is refused. A raw `tcp` grant
  on a captured TLS port, a raw grant on 53, `tls` on 53, and a published `serve` port on a
  captured port are refused (`SupportedRule` in egress/snapshot.go).
- A `uses:` pair network (box/uses_network.go, the uses card) is the other user-defined network a
  filtered controller joins, with or without services. It joins only after `waitReady`, so its
  rules exist before the interface does; the pair subnet is created before the launch reads the
  protected set, so it is in `protected4`, and the gateway's `uses:` routes (network-gateway card)
  are the only accepts across it. Docker's resolver comes with it, refused as below. A join that
  fails, or that `verifyJoined` finds off the planned subnet, ends the launch before the agent
  exists: those accepts sit ahead of the protected drop, so an address the controller is not on
  would leave by `--network bridge`'s default route.
- Docker's own resolver is not a way out. A run with services joins a user-defined network, so
  Docker answers names at 127.0.0.11 in the namespace the box shares. Its port 53 reaches the guard,
  because the gateway's capture (nat output, priority -110) runs before Docker's own redirect
  (-100). Docker also listens on two high ports there and forwards a name it cannot answer to the
  engine's resolver. `ExtServers: [host(...)]` in the box's resolv.conf means it sends from the
  engine's own namespace (OrbStack, or a loopback host resolver such as systemd-resolved), where no
  gateway rule applies; otherwise it sends from this namespace as uid 0 and the output chain drops
  it. Live on 2026-10-16 (OrbStack, a sniffer in the engine's namespace): a lookup on a high port
  left on eth0 for 0.250.250.200, while dockerd's reply to the agent was dropped by
  `ip daddr @protected4 … denied_service drop` (127/8 is protected), a one-way channel for data. So
  the output chain rejects the agent's traffic to 127.0.0.11 before the loopback accepts, counted as
  `protected_agent` (`initialRules` in `controller.go`). `TestRestrictedNetworkTransports/
  compose-embedded-dns` fails if any port there but 53 can be reached, requires the protected count,
  and runs a sniffer that must see its own lookups leave before and after the case and reports
  kernel drops. Service containers sit only on the internal network, where Docker 26+ forwards
  nothing and answers SERVFAIL (checked live the same day). Engines without the CVE-2024-29018 fix
  (26.0.0, with backports in the 25.0 and 23.0 lines) forwarded internal-network lookups from the
  host namespace, and coop checks no engine version yet.
- IPv6 is refused everywhere on this runtime — address, CIDR or `icmpv6`
  (`SupportedRule` and `supportedPrefix` in egress/snapshot.go) — because the reference Docker
  bridge has none.
- A provider bundle is FUNCTION, not everything the client asks for. Claude's core is
  `api.anthropic.com`, `platform.claude.com` (OAuth refresh) and `mcp-proxy.anthropic.com` (the
  claude.ai connectors a login has on by default); codex's is `chatgpt.com` and `auth.openai.com`
  (`agent/claude.go`, `agent/codex.go`). The client's own release feed, package registry, update
  check and telemetry intake (`raw.githubusercontent.com`, `registry.npmjs.org`, `api.github.com`,
  Datadog, `ab.chatgpt.com`) are switched off box-only instead — Claude through `BoxEnv`, codex
  through the always-on `config.toml` overlay, grok through `BoxEnv` (`GROK_TELEMETRY_ENABLED=false`, which
  also stops its `grok.com` and `api.x.ai` lookups, and `GROK_DISABLE_AUTOUPDATER=1`) — every co:op
  image also carries each client's update controls, homes mounted or not — so a hello-and-exit
  session retains no refusal, and a later deliberate request to one of those hosts is a real refusal
  nothing suppresses. Antigravity is the exception: agy has no switch for its updater (the read-only
  install stops it) or for headless telemetry, so a filtered run refuses and records its
  `play.googleapis.com` requests. Bundle content is pinned per `NetworkBundleVersion` by a unit test of the
  release (`TestNetworkBundlesChangeOnlyWithANewVersion` in internal/agent): changing a bundle
  without bumping the version fails it, so the version moves with the content (`2026-09-10.1`
  added the proxy). The owner store only validates a selection (`Store.checkBundles`) and reads no
  `bundle-*.json` file. The rule is
  [[provider-bundles-carry-function-not-chatter]].
- Online coding runs broker the selected accounts, API-key and subscription alike. The canonical
  host authority owns grants and renewal; repository-local native homes receive only public
  selectors, never access/refresh tokens (`box/native_broker.go`, `planNativeAccounts`). Each
  adapter's `NativeCredentials().Broker` declares exact routes, including Grok's model catalog.
  The filtered guard reaches those protected origins through helper authority; the workload
  receives no direct grant to them (`box/network_bundles.go`, `nativeNetworkBundle`). An open run
  uses the same broker in a private inspected Docker namespace (`box/native_open.go`), so open
  networking does not mean unprotected credentials. Online provider runs require Docker.
  Offline and sign-in runs do not start this coding broker. Sign-in is a separate host workflow;
  never import an old access-only projection to repair a revoked canonical account.
- Grok's grantless external helper needs ACP `authenticate` before `session/new`. Its catalog
  adapter selects only advertised `grok.com` with `_meta.external_provider == true`, never a
  cached-token or device sign-in fallback. Initialization and helper bootstrap share one startup
  bound; generic discovery starts its catalog budget afterward (`agent/grok.go`, `cli/modelscache.go`).
- Bearer MCP servers ride the same broker, as `mcp`-kind routes after the provider routes (exact
  URL path, POST/GET/DELETE, no header timeout; 8 provider + 64 MCP routes, 15580–15651): the box
  gets `COOP_MCP_TOKEN_<i>` stand-ins and a rewritten snapshot, the operator's token variables never
  enter any filtered box, and each bearer server's host is withheld from the agent's own grants. A
  direct grant of such a host needs no refusal — the box never holds the token. Details and the
  session handoff: [[mcp-authority-projection]].
- Project secrets (`box.secrets`) ride the same native broker as a `secretBroker` in its CONNECT
  chain, with their own `LaunchConfig.SecretOrigins` leases; their lines are part of the network
  approval and pending in open runs too. See [[project-secrets]].
- Host renewal happens before and throughout brokered runs. Private broker snapshots expire
  closed when publication stops; remote children point to the same canonical host authority
  (`sessionsvc/acp.go`), not a second refresh store. Uncertain renewal is a recovery result,
  never a blind retry or permission to expose refresh authority. See
  [[renew-before-access-only-projection]]. The pre-v11 box-owned renewal captures in older
  changelog entries are historical evidence, not instructions for current launches.
- A selected Compose service and its dependency closure use fixed prepared addresses on an internal
  network. The guard maps accepted proxy peers back to those exact service names. Approved and
  denied external TLS therefore carry `service` through the existing event, receipt, human view,
  watch and JSON paths. Internal peer traffic stays direct and never enters that external record.
  This is observation only: `coop approve` remains the sole approval writer.
- Those addresses take two Compose passes (`box/filtered_services.go`): a seed creates the
  `<project>_filtered` network so Docker picks a subnet, then the final override pins that subnet and
  each service's address (fixed addresses need a declared subnet). Once the network exists, the seed
  must declare that same subnet: a network declared differently makes Compose recreate it, which
  first disconnects the services, and that disconnect fails for a service `coop up` moved to the
  plain network ("container ... is not connected to the network ..._filtered"). Never remove the
  service containers to get past it: a recreated container keeps its anonymous volumes, a removed
  one orphans them and its replacement starts empty.
- The network is `driver_opts: com.docker.network.bridge.gateway_mode_ipv4: isolated` (Docker 28+):
  on a plain internal network the host holds the gateway address and a service reaches every host
  listener on it (reproduced on OrbStack: plain reached a `--network host` listener, isolated refused).
  The box is unaffected (its nft protects every Docker gateway). Docker < 27.1 keeps the option without
  honoring it and 27.x knows only nat/routed, so `filteredServicesDocker` refuses below 28 by version; the final override's network must read
  back `IsolatedGateway`. A non-isolated network an earlier co:op made is removed before the seed
  (Docker refuses while anything is attached), because Compose's own recreate hits the trap above.

[[network-gateway]] is the runtime that enforces the capture; [[network-consumers]] is how the loop,
direct runs and remote sessions consume one.

The Network panel uses `coop net settings` to edit the project file. The edit
digest covers the checkout, both file versions and the selected settings. Host
approval uses its own fresh review. A service grant can still start its target
with `box.network: false`, so turning off services removes those rules. Removing
the last implicit filtered rule pins Filtered to avoid falling back to Open.
Only a validated empty services map skips the Compose rule prompt. An explicit
external services network still needs a decision.

`--add-rule` (`netAddRule`) takes one canonical single-port item only: TLS to the
host name, or raw TCP to one public IPv4 address (`PublicAnswer`) or one project
service. A raw rule can never name a domain (`canonicalRule`), so a non-TLS
destination is an address or a service. A service rule needs services on: it
starts its target even with `network: false`, so it is refused whenever the file
says `network: false`, whatever service rules it already holds. The preview still
runs `approvalRefusal` on the edited file, and a pending service-rules offer's
digest stops matching once the file gains a rule. A request a rule already in the
file covers (approved or not, possibly far wider) is not added: the preview has no
digest and lists every covering rule in `covered_by` (all of them, so the file cannot put a narrow
rule in front of a wide one), since the approval takes the file whole.

During an ordinary launch, `applevm.EnsureForLaunch` sends only preparation
messages to the launch sections. A fresh state directory can need several
minutes to build the kernel. Setup still receives the full build output.

## Changelog

- 2026-12-29 — Traced a first offline Apple launch on the M1 and separated launch progress from boot build output.
- 2026-12-29 — Checked the shared image, launch environment and qualified client ID against the Docker build path.

- 2026-12-24 — Admit and verify an explicit Docker writable layer size on the workload.
- 2026-12-20 — dropped the sentences about files older builds wrote; the store reads one name and
  version per record. Verified against internal/networkstate.
- 2026-12-20 — old_records.go is gone: no network operation scans for records older builds filed,
  and `coop net forget` removes only the current approval; each format's version check names the
  file and both versions (task 2026-12-20-legacy-networkstate-old-records).
- 2026-12-18 — `covered_by` names a planted covering rule; the service guard reads `network: false` itself.
- 2026-12-18 — `net settings --add-rule` takes raw TCP to a public address or a project service; mapped what the filter ties a raw rule to.
- 2026-12-17 — Traced worktree approval through preview, admission, service startup and withdrawal. Parent decisions stay live only for verified linked worktrees.
- 2026-12-16 — Traced the empty Compose check and the separate project edit and permission reviews.
- 2026-12-14 — `AdmitNoDestinations` and `CapturedEgress.NoDestinations`: a filtered launch that reaches nothing, for the tool check.
- 2026-12-15 — Account for queued Apple mutations during admission and cleanup.
- 2026-12-15 — Confirm the service instance before retrying failed probes.
- 2026-12-15 — Document the Apple builder workaround for nested ignore exceptions.
- 2026-12-14 — Keep broker provenance visible and the Apple socket bridge outside provider supervision.

- 2026-12-14 — Documented the Apple VM, socket, local image and setup boundaries.
- 2026-12-12 — a failed or unverified `uses:` join ends a filtered launch (fail closed).
- 2026-12-12 — a filtered controller joins `uses:` pair networks after its rules are ready; the
  pair subnet is protected and only the gateway's `uses:` routes cross it.
- 2026-12-12 — review lines for another checkout name `cd <folder> && coop approve`; the board's restart goes back with `cd <project> &&` (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-11 — `coop approve --json` and `--digest <d> --yes` let a host program review and answer
  without a terminal; `networkstate.ProposedApproval` is the one builder of approval content for the
  store review and the read-only preview, so both digest the same values. A path that is not valid
  UTF-8 refuses `--yes`, since JSON cannot carry it exactly.
- 2026-12-11 — `coop net watch --all-projects --json` (cli/net_watch_all.go) finds new runs each
  second with `Evidence.ExecutionIDs` (a directory listing, no record read) and inspects only the
  unfinished ones; open-connection bytes move because Envoy flushes `TcpPeriodic` every second.
- 2026-12-11 — the old-record scan behind every project lookup reads only each record's head (up
  to `version` and `project`, so keep those first in `Execution`), eight records at a time, and keeps
  heads for the whole process (`recordHeads`, revalidated by inode, size and mtime). `coop approve`
  does about eight lookups; with 5,000 runs it fell from ~2.4 s to ~0.3 s.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: its locked client is a `.tar.gz` member, and its
  headless telemetry is the one recorded refusal a hello-and-exit filtered run keeps.
- 2026-11-28 — project secrets ride the native broker with their own SecretOrigins leases; linked [[project-secrets]].
- 2026-11-17 — setup records are marked used by every capture and box start and pruned after a setup once superseded and unused for 90 days (task 2026-11-17-stop-host-setup-records-from-piling-up-until-no).
- 2026-11-17 — dropped stale client versions (Gemini 0.59.0, Grok 1.0.25; the pins are 0.67.0 and 1.0.77) and added the files the card's named symbols live in to sources (audit K5-4, K5-5; checked internal/agent/gemini.go, grok.go and each symbol with grep).
- 2026-11-17 — a pre-marker snapshot always stays: origin-based setup marking is gone (audit NS-9).
- 2026-11-17 — names the production mount check `validateMountsContext` (audit B2-20).
- 2026-11-08 — filtered services network uses isolated gateway mode (security review: services reached host listeners).
- 2026-11-07 — an `--egress-rules` file may be group-writable only in the owner's private group, with
  no access ACL and local accounts only (Ubuntu's umask 0002 refused every file a person wrote).
- 2026-11-07 — build digests and staging follow Git's model (Ubuntu's umask 0002 and `coop init`'s empty
  directories refused every fork of a project with a Dockerfile).
- 2026-11-07 — builds set `BUILDX_NO_DEFAULT_ATTESTATIONS=1`: on Docker 29's containerd image
  store a cached rebuild got a new ID from the provenance record, so five QA state roots on one Linux
  daemon kept invalidating each other's setup ("the images this host was set up with disappeared").
  Verified on the andrew-dev VM: two roots' setups now produce one ID pair and both launch.
- 2026-11-06 — a `box.egress` changed after an approval is pending under `COOP_EGRESS` open or
  filtered too: the `overridden` exemption had let such a run keep the approved filtered access while
  the file asked for offline, and `coop approve` already offered the change the launch never asked
  for (task 2026-11-06-ask-for-approval-when-box-egress-narrows-while-c). Verified against
  admission.go, network_admission.go and network_approval.go (`approvalMode`).
- 2026-11-06 — a `COOP_EGRESS` wider than `box.egress` keeps its documented precedence but is
  named at launch and in `coop net` (task 2026-11-06-stop-coop-egress-open-from-silently-opening-a-pr).
- 2026-11-06 — a refusal for another checkout's request names it with COOP_REPO; verified the fork
  loop, interactive fork and local fork ACP refusals and the board's fix line (task
  2026-11-05-make-fork-loop-network-approval-recovery-identif).
- 2026-11-06 — the build review lists each staged path's digest so a refusal names the changed files;
  `coop build` warns of a context whose files the Dockerfile mostly never copies (emisar, 2026-11-05).
- 2026-11-05 — removing a fork retires its own approvals and anchors before the checkout goes
  (task 2026-11-05-retire-a-fork-s-private-approval-records-when-it).
- 2026-11-05 — verified creation-only fork approval snapshots, fresh anchors, build-review reuse
  and separate approval locks against the new helpers and their happy/denial-path tests.
- 2026-11-04 — `Store.projectIdentity` now refuses a project that has an old-format approval,
  withdrawal or execution record (networkstate/old_records.go); no old record is read.
- 2026-11-04 — co:op's own project files left the build context, so a network rule edit keeps the
  project build (task 2026-11-03-keep-a-network-rule-edit-from-asking-for-another).
- 2026-11-03 — a one-off `--egress open` or `offline` sets the project's rules aside instead of
  refusing with `network_policy_conflict` (task
  2026-11-03-let-one-off-network-flags-work-on-projects-with); rule flags on a non-filtered run are
  refused by name, and a non-filtered mode from anywhere else leaves the rules pending. Swept every
  `AdmitNetwork` caller: only the person's flags reach `checkRuleFlags`; `coop approve` and bare
  `coop net` never set an invocation mode, so they still report the request.
- 2026-11-03 — the built-in default is filtered, not open (owner's call, task
  2026-11-03-choose-the-default-network-for-boxes-outside-a-c). Swept every caller that launched
  without admission or relied on the open default: `coop doctor` and `coop eval` candidates keep
  open unless COOP_EGRESS chose; sign-in, run, shell, agents, loop, fork, ACP, model probes and fork
  gates take the default through admission. Messages that said "run without --egress filtered" now
  say "run with --egress open".
- 2026-11-03 — the no-network mode is `offline` on the flag and in `COOP_EGRESS` too (owner's
  call, task 2026-11-03-use-one-word-for-the-no-network-mode); `none` is refused there as it
  already was in the project file. Swept every `COOP_EGRESS`/`--egress` writer for a child process
  (three env writers, the fork loop's flags): each renders `Mode.Word()`. Stored records and the
  session API keep `none`.
- 2026-11-02 — exact stops and bounded archive reads use the bound HTTP connection; custody, terminal-state reconciliation and retained-evidence validation remain mandatory.
- 2026-10-19 — record names are plain SHA-256 of their inputs, no longer keyed with `owner.key`,
  which now only keys snapshot fingerprints and review digests. An approval filed under the old
  keyed name (versions 1 to 3; new ones are 4) refuses its project, marker or not, until
  `coop net forget --project` removes it; as of 2026-11-04 nothing reads it (no review starts from
  it) and an old withdrawal or execution (version 1) refuses its project the same way
  (networkstate/old_records.go). The setup record is
  a plain version 2 with the smoke run's id; the evidence step is gone (task
  2026-10-15-simplify-network-record-keys-and-setup-records).
- 2026-10-19 — bundle content is pinned by `TestNetworkBundlesChangeOnlyWithANewVersion`, not by
  per-host copies on first admission (task 2026-10-15-simplify-network-record-keys-and-setup-records).
- 2026-10-17 — replaced every line-number citation with the function, type or field it
  meant (`box.NetworkStatePath`, `networkstate.Open`, `runWithCompositionArtifacts`,
  `composeServiceDigests`, `Store.ApprovalAt`, `PreviewAdmission`, `checkFilteredSupport`,
  `Execution.ProjectImage`, `filteredExtraArgs`, `runtimeControlPaths`, `SupportedRule`,
  `supportedPrefix`, `Store.checkBundles`), each re-verified at HEAD; the IPv6 refusal now names
  `supportedPrefix` too, which refuses the address and CIDR forms.
- 2026-10-16 — layer 2: a setup check's snapshot from before markers goes too, proved by its rule's
  origin; the mechanism is in [[network-consumers]].
- 2026-10-17 — the release suite has a runner, `make network-runtime-e2e`, and the qualification
  paragraph says what it covers: it never had a collector-fault or credentialed-provider case (those
  providers are the live network suite). Verified by full runs on Docker 29.8.2 (OrbStack, arm64).
- 2026-10-16 — Docker's embedded resolver: a box's lookup on its high port left the host, so the
  gateway now refuses the agent's 127.0.0.11 as a protected address; the live case fails on any
  reachable port there and sniffs the engine namespace; services rely on a CVE-2024-29018-fixed
  engine (task 2026-10-15-check-whether-docker-s-embedded-dns-bypasses-the).
- 2026-10-16 — layer 2 says which published snapshots retention removes and names `snapshot-lock`;
  the mechanism is in [[network-consumers]].
- 2026-10-16 — project staging/readiness share Docker-compatible exclusions, preserving Dockerfile
  controls and sanitized-path denials; source edits outside this repo's toolchain context no longer
  revoke its explicit build. Verified selection, snapshot and build-to-readiness regressions.
- 2026-10-15 — dropped the pointer to the retired transparent-HTTPS experiment: its tools/ files and
  card are deleted (task 2026-10-15-delete-the-retired-egress-proof-of-concept).
- 2026-10-15 — added the approval generation and the filtered `coop acp` refresh that replaces boxes
  between turns, with refusal revert and no way back after a switch (task
  2026-10-14-acp-sessions-adopt-new-network-approval-at-idle); verified against the new store, box,
  proxy, control and CLI tests.
- 2026-10-09 — actual Grok catalog returned auth-required despite a selected broker account.
  Verified the retained exact1.0.44 external-helper ACP fixture and added guarded adapter-owned
  bootstrap, with sequence, cache/canary and authentication deadline/cancellation tests.
- 2026-10-09 — measured healthy native startup beyond the old combined15-second probe bound;
  bounded initialize separately and retained the metadata budget after readiness, with hung-phase
  and caller-cancellation regressions. No grant or provider timeout reset on notifications.
- 2026-10-09 — traced actual native filtered launch refusal to emitted `--mount` syntax;
  reused custody, writable-parent and final-topology checks without accepting new runtime
  capabilities. Verified generated-helper replacement denial and quoted native-home emission.
- 2026-10-09 — repaired unadmitted ACP catalog probes; verified private per-provider config,
  exact selected-account scope, project tightening and pending-approval refusal in regression tests.
  Replaced stale pre-v11 credential guidance against native broker planning, open namespace,
  account renewal and remote authority handoff; historical captures remain historical.
- 2026-10-07 — traced Docker 27 DinD setup's unconfirmed stop to the newer long flag, added the
  portable cleanup spelling and strict success/rejected-stop regressions, and documented worker
  preparation separately from protocol support. No fallback widens a filtered job's authority.
- 2026-10-07 — the filtered services seed declares the existing network's subnet, so `coop up` then a
  filtered launch works and services keep their anonymous volumes; the container removal that
  7f80e02e used instead is gone (task 2026-10-07-filtered-launches-keep-services-anonymous-volume).
- 2026-09-28 — checked both open run and filtered create option assembly: co:op ownership labels
  now come after operator labels, so sweep and reap still see the box when keys collide.
- 2026-09-28 — narrowed the open automatic-build note to the missing-image editor path after
  checking `ensureACPImage`, `BuildWith` and ordinary launch behavior.
- 2026-09-27 — rechecked `Admission`, `CaptureJob` and the withdrawal marker: removed the
  retired named-policy branch while preserving the direct-launch ladder and separate job capture;
  corrected the retired `AdmitSessionNetwork` reference to `AdmitControllerJobNetwork`.
- 2026-09-24 — proved a real filtered Gemini API-key launch was refused because the
  host-only `BoxHome` was treated as writable; recorded the corrected mount distinction
  and the focused acceptance/denial regression.
- 2026-09-24 — Cloud Shell interruption exposed a missing SIGINT/SIGTERM context in `coop net setup`:
  Buildx continued after the command exited and consumed disk. Added the CLI cancellation boundary
  and process regression; swept sibling filtered-build and runtime cancellation paths, which already
  bind their contexts and reap process groups. Filtered Linux qualification remains unverified on
  this disk-limited host.
- 2026-09-23 — project identity moved from reusable inode metadata to a private hardlink anchor.
  Older approvals require explicit review; final box arguments now refuse writable project-parent
  mounts, every private-state exposure and opaque/custom volumes that could transplant the link.
- 2026-09-22 — ACP children carry their supervisor's explicit mode across re-exec; standalone
  catalog refresh remains host-side metadata, with existing project-overlay behavior preserved.
- 2026-09-22 — implemented the approved explicit restricted-project-build policy, preserving open
  automatic builds. Swept automatic callers, input/approval records, recovery and ACP warm identity.
- 2026-09-22 — corrected the API-key and OAuth statements for direct readonly composition against
  `restricted.go` and its composition tests; retained the bare and restricted remote-session limits.
- 2026-09-20 — COOP_RUN_ARGS now also admits `--label KEY=VALUE` under filtered (metadata only);
  a live-test supervisor reaps its filtered boxes by label the same as an open one.
- 2026-09-19 — bearer MCP servers ride the broker under filtered networking.
- 2026-09-19 — the broker serves every selected API-key account (one route and listener per
  provider, lead to ACP and remote sessions); the Codex hookup moved from lead-only `-c` argv to a
  per-run managed config; recorded the three live-found traps (the Claude query, the caller-owned
  filtered check, per-account classification).
- 2026-09-19 — the ordinary base installs the same locked closure (one shared client layer); the
  launchers moved to /opt/coop/bin, first on PATH; the closure carries every adapter's update
  controls; Grok's updater is switched off.
- 2026-09-19 — a filtered launch reuses the project image it built last when nothing it builds from
  changed (the digest, the owner-private record, the BuildKit-faithful Dockerfile scanner); staging
  keeps source modes. Re-pointed the derived_image.go line references.
- 2026-09-18 — the session gap above is closed: Grok renews on the host before projection, and a
  filtered session projects for the horizon.
- 2026-09-18 — grok's telemetry is switched off box-only (`GROK_TELEMETRY_ENABLED=false`): the
  pinned client's mixpanel, `grok.com` and `api.x.ai` lookups raised a burst alert on every run.
- 2026-09-18 — a filtered Grok login with a refresh token no longer has to outlive the one-hour
  horizon: the box renews it through `auth.x.ai`; access-only credentials still do.
- 2026-09-18 — approvals and a run's artifact directory compare the inode, not the device: a reboot
  renumbered every approved project into "replaced" and made post-reboot recovery refuse to clean
  up (`authority.go` `checkDirectory`, `artifact.go` `openPrivateDirectory`).
- 2026-09-18 — MCP admission split: source isolation and parse on every launch, destinations and the
  gateway's MCP rules only on the filtered path. Deriving them first had made every launch pay the
  filtered rules, so an open box refused a `${VARIABLE}` header.
- 2026-09-18 — the runtime question moved to the front of every filtered entry point
  (`checkFilteredRuntime`), so a non-Docker runtime is refused by name before the authority root or
  an owner key exists, instead of surfacing from `bindDocker` mid-qualification
- 2026-09-15 — extended the API-key boundary to the pinned Gemini and Codex clients, made every
  recognized but unqualified key and launch shape refuse before runtime, and retained Grok OAuth
  while refusing its unredirectable API key
- 2026-09-14 — external TLS from filtered Compose services now retains the exact prepared service
  name in the existing network evidence and views; internal service traffic remains direct and
  unreported as external traffic.
- 2026-09-13 — added a bounded, non-executing directory-archive digest for the complete locked
  JavaScript client installation; derived images may add tools elsewhere but may not change the
  npm dependency tree. Re-verified with real unchanged and transitive-mutation Docker builds.
- 2026-09-13 — added exact Gemini npm and Grok native-artifact closures, including shared CLI/ACP
  coverage, direct no-redirect download, embedded digest verification and platform mutation checks;
  added account/auth-family bundle binding for filtered ACP
- 2026-09-13 — added the locked Claude API-key credential-broker first slice: guard-only secret,
  helper-only route admission, Envoy-attributed upstream, session substitute, and fail-closed
  unsupported-mode boundary. Re-verified against the listed adapter, box, and gateway sources.
- 2026-09-10 — a filtered launch qualifies the host itself (`ensureNetworkQualification`, images
  must still exist, serialized on `LockSetup`); `coop net setup` keeps the same transcript: two
  sentences, one line per proved check, one verdict. Approval is an exact snapshot of the project
  file (mode + rules + service digests) decided by ONE `pendingApproval` check shared by init, bare
  `coop net`, `approve` (no `--mode`, no-op writes nothing) and every `AdmitNetwork` launch; a
  repository `open` is a request. New projects scaffold `box.egress: filtered`; the file spells
  `offline`. Re-verified against the sources above.
- 2026-09-10 — Claude's bundle gained `mcp-proxy.anthropic.com` under `2026-09-10.1`, and the
  managed clients' own update/telemetry traffic is switched off box-only (Claude env, codex and
  gemini overlays) instead of being granted or filtered out of the report. Re-verified live: a
  filtered `coop claude -p` hello reaches api + mcp-proxy only, zero refusals; codex likewise.
- 2026-09-10 — the pinned-client digests a Dockerfile launch compares are now recorded per image id
  in the owner store (and by `coop net setup` for the locked image), so the added cost of a
  Dockerfile project falls from ~6.4s to ~2.6s on the first launch after a build and to ~0.4s on a
  repeat. Measured on this host; every refusal message is unchanged and re-proved live.
- 2026-09-10 — `coop net forget` removes one project's remembered approval (lexical id derivation, so
  a deleted checkout's record can still be named; a gone symlink locates nothing rather than removing
  the wrong record), and `coop net` reports a replaced project directory as blocked instead of leaving
  the refusal to the next launch. Verified on a real terminal against scratch repos.
- 2026-09-10 — a project `.agent/Dockerfile` now runs under `--egress filtered`: built on the locked
  client image under its own tag, admitted only by a layer-prefix proof plus a byte-identical
  pinned-client proof, both read from the built image. Admission's Dockerfile refusal is gone;
  `COOP_IMAGE`'s remains. Verified end-to-end on a scratch repo (a package the base lacks, `coop
  claude`, a tampered launcher, a foreign base).
- 2026-09-10 — S7c: an approval now binds the project directory's inode and each `service:` grant's
  reviewed Compose digest, `approve` applies the launch capability gate, filtered mounts refuse the
  runtime's control surfaces, and the never-produced hard ceiling is gone. Re-verified.
- 2026-09-10 — created for the shipped feature (S0–S6, 54be097…f3e1d96), replacing eleven cards
  written for the abandoned custody design. Verified against the sources above.
- 2026-09-10 — TLS on any granted port: the capture set follows `TLSPorts`, ports come from
  SO_ORIGINAL_DST; refs refreshed (SupportedRule moved within snapshot.go).
- 2026-12-11 — CI runs the release suite in its `network-runtime` job, through `make live-qualification`.

- 2026-12-14 — Mapped Apple VM admission, service mounts, packet observation and cleanup.
- 2026-12-19 — a request that only adds to an approval runs on the approval (`Additive`,
  `OnApproval`); removals and changes still refuse (task
  2026-12-19-let-agents-run-on-the-last-approved-access-while).
