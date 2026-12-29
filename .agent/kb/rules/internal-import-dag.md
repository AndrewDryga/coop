---
name: internal-import-dag
description: "a new internal import edge is an architecture decision — the allowlist test and this card move in the same commit"
scope: architecture
sources: [internal, internal/importdag_test.go]
check: "go test ./internal -run TestInternalImportDAG"
updated: 2026-12-29
---

# A new internal import edge is an architecture decision, not a convenience

The internal→internal import graph is frozen in the `allowedEdges` table in
`internal/importdag_test.go` — one line per package, listing every internal package it may import.
Adding an edge, dropping an edge, adding a package, or removing one means editing that table AND
this card in the SAME commit, with a changelog line here saying what moved and why.

Two invariants sit ABOVE the table and hold no matter how it is edited:

- **Nothing imports `internal/cli`.** cli is the top of the graph — it owns the flags, the wiring,
  and the terminal. An edge back into it inverts the architecture and makes every engine below
  depend on the CLI's shape.
- **`internal/ui` is imported only by the granted presentation owners** (`uiPresentationOwners`:
  box, cli, forkctl, loop, networkreport, tasks). Everything else returns data and lets its caller print it.

**Why:** the graph was already a clean DAG and nothing enforced it, so the next convenient import
would silently have become architecture — the way `internal/agent` had grown a `ui` dependency for
one badge color, and `internal/scaffold` an entire `box` dependency for one path. The 2026-08 review
plan pulls several engines out of `internal/cli` over the coming weeks; each extraction changes this
graph deliberately, and only a check that fails on the FIRST unplanned edge makes "deliberately"
mean anything. The repo's own rule is that a rule wants a `check:` that fails ([[gate-is-one-recipe]]);
this one has it.

**How to apply:**
- Need an edge that isn't in the table? Ask first whether the shared piece wants its own leaf
  package. If the edge is genuinely right, add it to `allowedEdges`, add a changelog line here, and
  keep the two in one commit. The test's failure message names both files.
- Deleting an edge is the same decision in reverse — the test fails when the table expects an edge
  the code no longer has, so a cleanup can't leave the table describing a graph that used to exist.
- Presentation stays at the edges: a library that wants `internal/ui` almost always wants to return
  data instead. Granting the edge costs two edits on purpose (the table AND
  `uiPresentationOwners`), and a grant that outlives its import fails too.
- The scan is stdlib-only (`go/parser`, ImportsOnly) and build-tag agnostic, so the frozen graph is
  the same under every GOOS and tag: an edge that exists only behind a build tag still counts.
  `_test.go` files are excluded (a test may import anything it
  needs — `internal/scaffold`'s tests drive `internal/box` on purpose), and so is `testdata`, whose
  fixture programs import internal packages to act as independent oracles ([[agents-are-one-file]]).

## Changelog

- 2026-12-29 — Added the leaf `shellword`, imported by agent, box, cli, forkspace, tasks and ui. Six packages
  quoted the arguments of printed commands by six rules; forkspace and agent may not import ui.
- 2026-12-28 — Added the test-only `testutil/lfsrepo`, which imports forkspace and `testutil/gitrepo`. The box,
  forkctl and sessionsvc tests share its project with a withheld Git LFS payload, and forkspace writes the record.
- 2026-12-26 — The live provider harness imports runfiles for the existing bounded macOS
  unmount wait when removing an isolated credential home after the supervisor stops.

- 2026-12-25 — `loop → forkctl` shares the exact rebase verification and approval hold.
  `forkctl → randid` gives each install its own request identity. `scaffold → forkspace`
  uses the same repository, worktree and Git environment checks during setup.
  `taskmcp → forkspace` reads the assigned private HEAD through the host projection.
  `forkspace → hostsurface` checks linked module settings against the same spelling
  rules as host-file review. All five dependencies point to existing owners.

- 2026-12-24. Added `runtime → boxlimit` so Docker creation checks the same memory and CPU units as the settings that requested them. Both helpers and workloads use this check.

- 2026-12-24. The native Docker fixture uses `boxlimit` to report the configured limits in Docker units, including fractional CPUs.
- 2026-12-23 — Added acpproxy → secretscan so optional traces use the same structured input redaction as session events and controller replay.

- 2026-12-23 — Added the runfiles leaf for recovery of personal drafts. Both box and networkstate
  call it after checking that their respective launches have no consumers.
- 2026-12-23 — Added the boxlimit leaf for config, project and box. Both settings sources now use the same CPU range and the memory parser used by the runtimes and gate scratch sizing.
- 2026-12-23 — +2 edges: `loop → hostsurface` and `loop → gitdiff`. The loop lists the files its commits changed that run on the host, with hostsurface's one table (`Configured.Runs`) over a `gitdiff.NameStatus` reading of the range. Both are leaves below loop (hostsurface imports only gitdiff), so no cycle.
- 2026-12-22 — Added `box → hostsurface`: the box protects and takes proposals for the files Claude Code runs on the host, and hostsurface is the one place that says which paths those are (`ClaudeHostFile`, `ReadClaudeCommands`). hostsurface imports only gitdiff, so no cycle.
- 2026-12-18 — +1 package and +9 edges: the `prose` leaf (`Start`, the one first-letter upper-caser that leaves the name co:op lower case) imports nothing; agent, cli, config, loop, networkstate, project, scaffold, secretscan and tasks import it where they turn an error or clause into a sentence, so an error that starts with co:op is not shown as "Co:op" (task 2026-12-18-write-co-op-instead-of-coop-in-the-coop-cli-s-ow).
- 2026-12-17 — Added `networkstate → forkspace` so admission uses the same bounded Git pointer reads and backlink proof as host Git operations.
- 2026-12-17 — Recorded the existing scaffold → egress dependency. Project
  settings use the same rule types, coverage and normalization as admission.
  The CLI still owns the host review and approval.
- 2026-12-14 — +1 edge: `tasks -> networkstate`. A fork's stop report tells a network approval wait apart from other launch refusals with `networkstate.AwaitsNetworkApproval`, which sits beside the reason clauses it matches, so a reworded reason cannot stop matching. tasks already reached networkstate through box.
- 2026-12-14 — Added `box -> applevm` and `applevm -> fsimage, runtime`. Apple launches reuse the trusted filesystem helper build and the selected runtime. The Linux `applevm/init` executable imports only the standard library so it can run before the guest enters the workload.
- 2026-12-14 — +2 edges: `project -> secretscan` and `project -> mcp`. `mcp:` in project.yaml refuses a value the scanner flags as a credential, and a name that is one of co:op's own servers (`mcp.TaskToolsServer`, `mcp.ControllerToolsServer`) as `mcp.ClientName` compares names, in `project.Parse`, so every reader of the file refuses it the same way. Both are leaves.
- 2026-12-11 — +1 edge: `box -> secretname`. A launch checks a secret-named symlink present at start with `secretLinkTarget`, the Go copy of `secret_target` in the kernel filter, which matches the target's last name against the built-in list alone; `secretname.Hidden` is that list.
- 2026-11-30 — +3 edges and +1 test-only package: `cli`, `runtime` and `sessionsvc` import the `processidentity` leaf for `GroupAlive`, the one process-group liveness check that ignores unreaped zombies on Linux (a co:op running as PID 1 without an init never reaps them), instead of three copies of a /proc scan. `testutil/zombiegroup` (imports only `testutil/wait`) makes such a group for each caller's Linux test.
- 2026-11-30 — +3 edges for box.ssh approval: `networkstate -> project` (an `Admission` carries the `box.ssh` entries and an approval checks fingerprints and user names with the project's own validators, so the file and the record cannot disagree on what is valid); `box -> sshagent` (the review lists the person's agent keys for the one-key rule, and converts approved grants to the proxy's); `cli -> sshagent` (`coop approve` reads the servers' host keys and compares them with known_hosts after the person's yes).
- 2026-11-30 — +1 package and +1 edge: `sshagent`, the host-side SSH agent proxy behind box.ssh, imports only `safetext`, so a box-chosen extension or user name is recorded under the same hidden-character rule the terminal uses. Its grants are its own plain type, so it needs no `networkstate` edge.
- 2026-11-26 — CLI wires the standalone fleet controller. It uses workerproto for worker requests and agent for canonical account selection.
- 2026-11-09 — added stdlib-only `box/supervisor`, the container descendant supervisor compiled from embedded source. No new internal import edge.
- 2026-11-07 — +1 leaf package and +1 edge: `systemdbus` (no internal imports) is the few D-Bus calls that start and stop co:op's systemd slices, used by the release-owned `cmd/coop-fs` helper; `box -> systemdbus` reads only its socket path to mount it and check it exists, for kernel filesystem protection under Docker's systemd cgroup driver.
- 2026-11-06 — +1 leaf package and +1 edge: `secretname` (no internal imports) holds the built-in secret name list, and `shadowpath -> secretname` reads it, so the host-side hiding rules and the kernel filter's compiled name table come from one list (commit d7e272e5, live protection of secret-named files created after a box starts).
- 2026-11-04 — +1 edge: `preset -> yamltext`, so a preset's unknown key is refused in the same plain words as `project.yaml` and `loop.yaml`.
- 2026-11-04 — box imports workerproto for the controller-frozen project runtime selector. The
  sandbox executor consumes the same small validated runtime grant as the worker API, avoiding a
  second authority schema or importing sessionsvc. workerproto imports no box package, so no cycle
  or presentation edge is added.
- 2026-11-03 — networkreport imports egress: `coop net inspect` and a box's network summary name a
  raw traffic row by its rule (`10.42.8.0/24:5432 · TCP`) instead of a keyed ID, so the one renderer
  of a rule as a destination row reads (`RuleText`, formerly cli's `netRuleText`) moved down to
  where both views can use it. egress imports only safetext, so no cycle forms; no presentation
  edge is added.
- 2026-11-03 — acpctl imports the safetext leaf: an editor thread's start message repeats names
  co:op did not write (accounts, presets, services, approved domains) and shows the characters that
  would hide or reorder them escaped, judged by the same `safetext.Hidden` the terminal uses,
  instead of a second copy of that security-sensitive list. It keeps rendering Markdown for the
  editor and does not import `ui`. safetext has no internal dependencies, so no cycle forms.
- 2026-11-03 — tasks imports scaffold: the first `coop tasks add` or `coop backlog add` in a project
  nobody ran coop init in sets the new queue up with `scaffold.InitQueue` (README.md, state folders,
  .gitignore lines) instead of a second copy of init's queue template and ignore rules. scaffold
  imports neither tasks nor box, so no cycle forms; it adds no presentation edge.
- 2026-11-03 — workerconnector imports the existing safefile leaf for bounded, no-follow reads
  of private source receipts before optional immutable-payload reuse. This shares descriptor-relative
  regular-file and size checks with other host-state readers instead of duplicating security-sensitive
  filesystem code. safefile has no internal dependencies, so no cycle or presentation edge is added.
- 2026-11-01 — added leaf `fsfilter`, release-source package `fsimage -> runtime`,
  and `box -> fsfilter, fsimage`. Filesystem policy has no host authority; the
  image package consumes the existing bound Docker builder. Both launch paths
  share the box admission controller. Checked with `TestInternalImportDAG`.
- 2026-10-28 — added stdlib-only `gitdiff` for exact NUL-delimited change records and line
  counts. forkctl uses its parsers, while hostsurface and cli exchange typed paths without
  reserializing filenames into ambiguous display text. This keeps Git execution in forkspace,
  classification in hostsurface, and display escaping in presentation owners.
- 2026-10-18 — tasks imports hostsurface for `hostsurface.Key`, so the gate-defining file check
  judges every spelling the way fork merge and session review do (task
  2026-10-18-make-coop-s-path-based-safety-checks-case-aware). hostsurface is a leaf, so no cycle.
- 2026-10-18 — eval, forkspace and workerconnector import config for `config.WriteFileAtomic`, the one
  path-based atomic writer: each carried its own temp-file-and-rename copy (eval's store, the trusted
  git view, the worker's identity, journal, cursors and activity records), as did cli and box (task
  2026-10-15-read-coop-s-host-only-records-with-one-plain-hel). config is a leaf, so no cycle; eval
  is no longer one.
- 2026-10-18 — new leaf `randid` (stdlib only): one random-ID helper for box, cli, forkspace, loop,
  networkgateway, networkstate, session and tasks, which each carried their own crypto/rand
  wrapper with an error branch that cannot run since Go 1.24 (task
  2026-10-15-replace-copied-git-and-random-id-helpers-with-on).
- 2026-10-17 — added the `safetext` leaf (`Hidden`: the characters that cannot be shown as they
  are), imported by ui, tasks and egress so `ui.SafeInline` (escapes them), the task views (drop
  them) and network provenance (refuses them) share one definition (task
  2026-10-17-escape-c1-bidi-invisible-and-line-separator-char). egress may not import ui, which is
  presentation, so the classification left ui instead; ui and egress are no longer leaves, and
  safetext imports nothing, so no cycle. egress is gateway source, so safetext is too.
- 2026-10-17 — added the test-only `testutil/starttoken` package, which imports the
  `processidentity` leaf: forkspace, forkctl, cli, sessionsvc, box and tasks tests need a start
  token of this platform's shape that no process has, and one of the other platform's, now that
  `processidentity.Inspect` reads the other platform's token as Foreign instead of dead (task
  2026-10-17-stop-judging-a-fork-pidfile-s-process-dead-becau).
- 2026-10-17 — forkspace imports shadowpath for `HomeOrAbove`: a trusted git view refuses a
  repository its walk climbed to at the home folder or above with the check box.FindRepo uses,
  not a second copy (task 2026-10-16-refuse-a-trusted-git-view-whose-nearest-git-is-t).
  shadowpath imports only the safefile leaf, so no cycle.
- 2026-10-17 — scaffold imports safefile so coop init's subproject walk opens each folder without
  following a link or waiting on a FIFO a box swapped in (task
  2026-10-17-read-coop-init-s-remaining-project-files-without). safefile is a leaf that scaffold
  already reached through shadowpath, so no new dependency or cycle.
- 2026-10-17 — acpproxy imports config, its first internal edge: its trace folder now comes from
  `config.RootDir`, so a test binary's refusal covers it instead of a second copy of the lookup.
  config is a leaf, so no cycle. `testutil/liveprovider` imports the `testutil/teststate` leaf for
  the mark it puts on every live child (`teststate.LiveEnv`).
- 2026-10-16 — scaffold imports shadowpath so coop init's in-place edits refuse a file hidden from
  the box with the same decider the box mounts use (task
  2026-10-16-coop-init-never-writes-a-temp-file-beside-a-path). shadowpath was already the shared
  package that box and preset import for this decision; nothing moved, and scaffold still has no
  box edge.
- 2026-10-16 — added the test-only `testutil/teststate` leaf: every TestMain that can reach co:op's
  per-user state calls it. It must stay a leaf, because forkspace, tasks and config call it from
  their own tests; it repeats their variable names instead of importing them.
- 2026-10-15 — internal/liveprocess and the cooplivetest process-control files in acpctl and
  runtime are deleted (task 2026-10-15-simplify-process-control-in-the-live-test-harnes): dropped
  the liveprocess node and its edges from acpctl, cli, runtime and testutil/liveprovider, and the
  processidentity edges acpctl and liveprovider no longer have.
- 2026-10-09 — acpctl imports safefile for confined, no-follow legacy binding migration reads;
  verified the edge against bindings.go and the import allowlist.
- 2026-10-09 — added test-only `nativeauth` (leaf) and `nativedocker` (gatewayimage, runtime,
  dockersock) fixtures shared by box and CLI tests. No production consumer edges are granted.
  The former supplies independent inert native file shapes; the latter inspects actual emitted
  Docker options and exact lifecycle identities, keeping online launch tests off real daemons.
- 2026-10-08 — added `networkgateway -> safefile` for strict nonblocking, no-follow reads of
  guard-only native access snapshots. The existing leaf avoids accepting links or hanging on
  a FIFO in the live renewal path; the full import scan checks the graph.
- 2026-10-08 — added `agent -> safefile` for adapter-owned native history migration inventories.
  The existing leaf supplies descriptor-relative no-follow reads; ownership decisions and byte
  witnesses now share a pinned file. No dependency cycle or higher-layer adapter import added.
- 2026-10-05 — added the `testutil/dockersock` leaf: test fakes serve the daemon identity request
  (GET /info) that `runtime` now sends over the bound socket itself.
- 2026-10-01 — added `cli -> session` for the read-only retained usage metadata snapshot.
  The usage command must not open/migrate the service store or invent a second schema in CLI.
  Session remains presentation-neutral; the full production import scan verifies the edge.
- 2026-09-30 — added `forkspace -> safefile` for the readonly fsck metadata snapshot.
  Reuse the leaf's no-symlink, nonblocking descriptor opens rather than implement a
  second reader; this adds no cycle. Full production import scan verifies this edge.
- 2026-09-29 — restored `workerconnector -> secretscan` for the controller-bound activity
  narration projection. It scans likely secrets before free-form tool output and model thoughts
  cross the transport boundary. Swept production imports and ran `TestInternalImportDAG`; this
  was the only undeclared edge, and the scanner remains a leaf with no cycle.
- 2026-09-28 — added `runtime -> config`: Docker Compose stages a filtered copy of registry
  credentials under co:op's protected configuration root. Reuse `config.RootDir` and
  `config.EnsurePrivateDir` rather than duplicate the XDG path and private-directory checks in
  runtime. Config is a leaf, so this adds no cycle; the import graph scan found no other new edge.
- 2026-09-27 — removed `scaffold -> ui` and its presentation-owner grant after deleting
  the uncalled Docker suggestion printer. Current scaffolding returns data to its CLI;
  the bidirectional graph test caught the stale grant. Swept all production imports.
- 2026-09-27 — added `sessionsvc -> hostsurface`: remote review owns its mandatory
  parent-to-candidate scan, sharing the path classifier instead of an optional CLI
  callback that compared the candidate to itself. Content scans stream large Git/LFS
  payloads. Swept with TestInternalImportDAG; no other edges changed.
- 2026-09-27 — added `workerconnector -> forkspace`: private source staging reuses the
  hardened Git tree reader and path checks to prove authorized submodule closure. It does
  not introduce a second Git configuration execution boundary.
- 2026-09-26 — removed `workerconnector -> secretscan`: checkpoint scanning belongs to the
  session service before export and restore, not the generic API transport. Added
  `workerproto -> session` so a job reuses the existing immutable source binding rather
  than introducing another representation. Neither session nor the scanner imports the wire package.
- 2026-09-23 — added `box -> fsidentity`: service approvals now bind their public marker to
  private host state, so a copied or replaced repository cannot inherit another checkout's
  secret-file or external-volume grants. This is service authority, not fork lifecycle.
- 2026-09-23 — added the low-level `safefile` and `shadowpath` leaves. `box`, `preset`, and
  `loopcfg` share raw descriptor-relative no-symlink reads because `os.Root.OpenFile` resolves
  links even with `O_NOFOLLOW`; `box` and `preset` share one deny policy for repository bytes
  re-exported outside the shadowed checkout. New edges: `box -> safefile, shadowpath`,
  `preset -> safefile, shadowpath`, `loopcfg -> safefile`, and `shadowpath -> safefile`.
- 2026-09-23 — added the leaf `fsidentity` package plus deliberate `forkspace` and `networkstate`
  edges for private hardlink anchors. Tasks and sessions keep their existing logical/semantic
  authority and add no edge.
- 2026-09-20 — **+1 package `eval` (a leaf, `nil`) and +1 edge: `cli` → `eval`.** Native evals v1:
  `internal/eval` loads/validates suite manifests, fingerprints inputs and plans a run — a pure data
  library that imports no internal package (the CLI resolves targets/presets and hands it strings),
  so it stays a leaf and `cli` is its only importer.
- 2026-09-20 — **+1 edge: `testutil/liveprovider` → `box`.** The live qualification harness must
  route a brokered API-key target through the filtered gateway, and whether an account brokers a key
  is co:op's own decision (`box.AccountBrokersKey`, the same call `cli` and `sessionsvc` make) — a
  harness that re-derived it would be a second copy of the sandbox's authority. `liveprovider` is a
  test-support package (no production importer), `box` never imports it, so the edge adds no cycle.
- 2026-09-15 — **+2 edges: `loop` → `contextc, project`.** The loop's compact review packet
  resolves only the changed files' configured context routes; importing the route model and its
  bounded file collector directly keeps review setup in the loop engine and adds no cycle.
- 2026-09-11 — **−1 edge: `tasks -> hostsurface`.** The task-flags feature was removed outright
  (see [[host-execution-surfaces]]), and it was that edge's only consumer in `tasks`. `hostsurface`
  keeps its other two importers, `forkctl` (fork policy scan) and `cli` (check-secrets report).
- 2026-09-11 — **+1 edge: `cli` → `secretscan`.** `coop check-secrets` applies the project's
  `.coopsecretsignore` exceptions AFTER pure detection and prints the copyable exception block for
  each finding, which needs the detector's stable fingerprints directly; `box.secretscan.go` keeps
  the box-side use (fork merge, uploads, redaction) that must never see exceptions. A leaf, pure
  package, so the edge adds no cycle risk.
- 2026-09-11 — **+1 edge: `internal/sessionsvc` → `internal/secretscan`.** The session evidence
  export publishes the agent-written `state.md` to a fleet controller, and a resume note is worth
  showing but not worth a leaked token, so the note is scanned and withheld whole when it scans as
  carrying one (`internal/sessionsvc/evidence.go`, `taskStateNote`). The scan belongs at the
  daemon, where the bytes are read: scanning at the connector instead would mean the note had
  already crossed the daemon's own disclosure boundary into a forwarded object.
  `internal/workerconnector` already holds the same edge for checkpoint bundles, and `secretscan`
  is a stdlib-only leaf with no internal imports of its own, so this adds no cycle risk.
- 2026-09-10 — **+1 package, +3 edges, +2 consumer edges, +1 `uiPresentationOwners` grant:
  `internal/networkreport`** (`{"networkstate", "networkview", "ui"}`), imported by `box` and `cli`.
  The human projection of a network run (`WriteRun`, formerly `cli/net_result.go`) is rendered by
  BOTH the standalone `coop net inspect` (stdout) and the interactive box after its receipt is
  sealed (stderr, under `coop:`), and nothing may import `cli`, so the shared piece got its own leaf.
  It could not live in `networkview` (the read model cannot import `networkstate`, whose
  `Inspection` is the projection's input, nor `ui`), and it is presentation and nothing else — it
  takes the stream's `ui.Palette` so one styling system serves both callers instead of a line-role
  abstraction each recolors — hence the grant, with the reason beside the list. Swept with
  `TestInternalImportDAG`; these were the only new edges.
- 2026-09-10 — **+2 packages, +3 edges** for the in-box task channel (task
  2026-09-08-give-an-in-box-agent-a-coop-owned-task-mcp-serve): new leaf `taskchannel` (the
  transport: helper-stdio multiplexer, no task/MCP knowledge, so `box` can import it), new
  `taskmcp -> mcp, tasks` (the eight task tools over the lifecycle), `box -> taskchannel` (the
  sandbox owner runs the helper), and `loop -> taskmcp`, `cli -> taskmcp` (the loop and doctor
  build the server from the queue they own). No reverse edge into `box`. Swept with
  `TestInternalImportDAG`; these were the only new edges.
- 2026-09-10 — S5 (d2401e1): `sessionsvc -> egress, networkstate, networkview` — a remote session
  freezes its posture at create and reads run evidence back; `session` storage stays transport
  neutral and the API gains no approval path. `sessionsvc -> box` already existed. The WIP's
  `sessionsvc -> acpctl, processidentity` and `cli -> processidentity` edges were REVERTED with the
  captured-launch design and never landed; their entries are gone with them.
- 2026-09-10 — S3 (4739bb1): `cli -> networkstate, networkview` for the read-only `coop net` verbs.
  They open the keyless `Evidence` handle; the CLI still cannot approve, capture or launch.
- 2026-09-10 — S2 (d9a3fc0): `cli -> egress` to parse `--egress`/`--allow-domain`/`--egress-rules`
  into typed input for `box.AdmitNetwork`. Parsing is not authority: the box decides whether a rules
  file grants or requests.
- 2026-09-10 — S1 (488182f): `box -> egress, gatewayimage, networkgateway, networkstate, networkview`
  (the one launch owner consumes frozen policy, the pinned helper image and private run custody) and
  `agent -> egress` (adapters declare their bundle and locked clients). No second sandbox path, and
  no reverse edge into `box`.
- 2026-09-10 — S0 (54be097): the restricted-networking leaves — `egress` (no edges),
  `gatewayimage -> runtime`, `networkgateway -> egress, networkview`,
  `networkstate -> egress, networkview, processidentity`, `networkview -> egress`, and
  `project -> egress` for the repository's request grammar. The policy compiler is not a grant
  source and enables no launch on its own. See [[restricted-networking]].
- 2026-09-06 — new leaf `hostsurface` (files that change what runs on the host), imported by `forkctl` (fork policy scan), `tasks` (completion flags) and `cli` (check-secrets report); see KB card host-execution-surfaces.
- 2026-09-06 — new leaf `testutil/wait` (no edges): the shared fixture-guard wait tests import; see KB card test-fixture-guards-vs-timing-bounds.
- 2026-09-06 — `DriverNeutralizer` retired: the trusted git view (`internal/forkspace/gitview.go`, KB card trusted-git-view) replaced name enumeration; no edge changed — every package still reaches git through `forkspace`, now via `GitCommand`/`GitRefCommand` instead of building argv atop `GitHardening`.
- 2026-09-06 — added stdlib-only `testutil/workertls` leaf for shared ephemeral worker
  certificate fixtures. Test-only callers add no production edges; no presentation grant.
  Swept the full import graph with `TestInternalImportDAG` (including three race runs):
  0 violations; no production import edges were added.
- 2026-09-06 — **+1 edge: `tasks -> processidentity`.** A claim made by an agent binds to the claiming
  process (pid + start token) and `coop tasks lease` holds the iteration lock on behalf of a bound
  process; the queue reads the same kernel identity primitive the fork lifecycle already trusts
  instead of growing a second notion of liveness.
- 2026-08-29 — **+1 edge: `sessionsvc -> workerproto`.** The private session service captures and
  restores the exact portable workspace-checkpoint descriptor and bundle that the outbound worker
  transports. Reusing the leaf wire contract keeps digest, bound, and task identity validation
  byte-identical on both sides of the worker boundary.
- 2026-08-29 — **+1 leaf package, +2 edges: `box -> secretscan`, `workerconnector -> secretscan`.**
  The existing pure high-signal scanner moved out of the sandbox owner so the outbound worker can
  reject a writable checkpoint before upload and before restore without importing the sandbox
  engine. `box.ScanSecrets` remains a compatibility wrapper; the scanner itself stays stdlib-only.
- 2026-08-29 — **+2 edges: `cli -> workerconnector`, `cli -> workerproto`.** The host-local
  `coop worker connect` command owns configuration, signals, and terminal errors while delegating
  every protocol, journal, mTLS, and Unix-API operation to the connector. The CLI imports the leaf
  protocol only to refresh the advertised clock without duplicating its wire type.
- 2026-08-29 — **+2 packages, +1 edge: `workerconnector -> workerproto`.** The versioned outbound
  worker wire types remain a leaf; the connector owns durable command receipt and private Unix API
  execution without importing CLI, session engines, credentials, or presentation. Swept the full
  production graph with `TestInternalImportDAG`; this was the only new internal edge.
- 2026-08-28 — **+2 lifecycle-authority edges: `box → forkspace`, `sessionsvc → tasks`.** Every
  sandbox now publishes its exact execution generation at the runtime boundary, so `box` reaches
  the leaf host-control records directly instead of relying on callers to remember publication.
  Remote-session discard must refuse a workspace that owns canonical task authority, so
  `sessionsvc` queries the task assignment registry while holding the same fork lifecycle lock.
  Both directions remain acyclic (`forkspace` is a leaf; `tasks` does not import `sessionsvc`).
  Swept the full production import graph with `TestInternalImportDAG`; these were the only two new
  edges and neither grants presentation authority.
- 2026-08-26 — **+1 edge: `sessionsvc → mcp`.** Remote-session credential projection now uses the
  same validated immutable MCP snapshot as ordinary boxes; the direct leaf edge prevents
  `sessionsvc` from reopening a mutable source or hiding validation behind an adapter.
- 2026-08-26 — **+1 edge: `box → mcp`.** Box assembly now captures and validates one immutable
  per-run MCP snapshot before runtime inspection, then points every adapter renderer and Claude's
  direct read-only mount at those same bytes. `mcp` remains a leaf; the direct edge keeps the
  shared authority boundary in its owning package instead of hiding it behind an `agent` forwarding
  wrapper.
- 2026-08-25 — **no graph change:** collapsed the task lease from host plus task-local mirrors to
  the existing host authority; production imports and the frozen allowlist remain unchanged
- 2026-08-25 — **no graph change:** removed Fleet's parser, lifecycle, status board, and launch
  wiring from `internal/forkctl`/`internal/cli`. `forkctl` still needs every frozen edge for direct
  fork supervision, listing, review, removal, and merge, including its presentation-owner grant;
  `TestInternalImportDAG` remains green unchanged. Corrected the allowlist comment so only `tasks`
  is described as owning a live board.
- 2026-08-25 — **package rename, edge rename, −1 cli edge:** `internal/fusion` became
  `internal/consult` after the mandatory Fusion command/state was removed. `box → fusion` became
  `box → consult`; the package keeps its single `consult → agent` edge; `cli → fusion` disappeared
  because the CLI now reaches consultation only through `box.RunSpec`. `acpctl → box` also
  disappeared with its council resolver. No new edge was introduced.
- 2026-08-10 — **+1 package, +1 edge, +1 `uiPresentationOwners` grant: `internal/loop`**
  (`{"agent", "box", "config", "forkspace", "ladder", "loopcfg", "preset", "runtime", "tasks", "ui"}`);
  `cli` GAINED `loop` and **dropped nothing** — every edge on cli's line survives, `loopcfg` and
  `ladder` specifically because the COMMAND stayed. The LOOP ENGINE, last and largest of the 2026-08
  extractions: ~7.1k non-test lines (47% of what `internal/cli` had), the engine body plus its organs
  (stream-JSON decoders, provider watchdog, rate-limit caps, telemetry, change detection, the live
  bar). Its shape was neither of the two the earlier extractions had: the loop is a **SINK** — 18
  outbound identifiers against 6 inbound, and only **7** production call sites reach into it — so
  nothing in cli is built ON it, which is the cleanest possible seam and made the whole question the
  outbound side. Three `app` fields (`runID`, `streamSeq`, `streamOff`) turned out to be loop-only
  and left with it, plus `forkOwner`, which became a `RunSpec` field the caller sets instead of a
  mutate-and-restore on the shared struct: **`app` went from 11 fields to 7.** The cut line is the
  same one `forkctl` drew, one level up — `parseLoopArgs`/`cmdLoop`/`resolveWorkAgent` stay as
  `cli/loop_cmd.go` (cli owns the COMMAND: argv → preset, target, peers, queues, rotation, image;
  loop owns the RUN), which is what keeps the Host at **three** fields (`SweepOrphanBoxes`,
  `SignUnpushed`, `BuildRotation`) instead of eleven, AND what keeps cli's `loopcfg`/`ladder` edges.
  The running coop's VERSION is `-ldflags`-pinned to `internal/cli`, so it is a `New` parameter, not
  a fourth Host field: Host carries behaviors, not immutable data. 6th member of
  `uiPresentationOwners` — 140 `ui.*` sites including `ui.Region`/`ui.SetLiveSink`; the loop's output
  IS a twelve-hour incremental render, which is the one shape "return data and let the caller print
  it" cannot express. Three things worth reusing: (1) a smaller slice was measured and REJECTED — the
  engine and its organs are welded by 103 unexported identifiers at 179 sites, so any sub-slice would
  export them and un-export them again next commit; "smallest provable" was the whole engine here;
  (2) `commands.go` was a 2,504-line hand split across two disjoint spans with `cmdPrompt`/`promptLine`
  marooned between them, so every intra-cli split landed GREEN as pure reorganization BEFORE any
  `git mv` (the forkctl discipline, now proven twice); (3) five tag-gated scripted-e2e files reach
  into moving symbols but CANNOT move — they are welded to the shared process harness that also
  serves the fork/consult/delegate/preset families — so the package exports exactly six extra names
  for them (`StageRecord`, `PeerRecord`, `ReadPeerRecords`, `IterationCommand`, `LoopWorkPrompt`,
  `LoopInterruptedExitCode`) and nothing more. `internal/cli/fork_loop.go` is retired: its loop locks
  went to `internal/loop`, `lockSessionProducer` beside its wrapper in `commands.go`, `runForkLoop`
  into `fork_cmd.go`.
- 2026-08-10 — **+1 package, +1 edge, +1 `uiPresentationOwners` grant: `internal/forkctl`**
  (`{"agent", "box", "config", "forkspace", "project", "runtime", "sessionsvc", "tasks", "ui"}`);
  `cli` GAINED `forkctl` and **dropped nothing** — every package on cli's line survives in files that
  stayed. The fork/fleet CONTROL PLANE (~8.7k lines with tests): supervision (claim/stop/reap/detach/
  logs), listing + status, the review dossier and gate, the ff-only land, the declarative fleet, and
  the live board. This seam pointed the OTHER WAY from the previous four extractions — 66 outbound
  identifiers against 33 inbound (19:1) — so the naive whole-family move would have needed a ~20-field
  `Host`. The fix was a cut line, not a veto: SIX launch-spine functions stay in `internal/cli`
  (`forkCreate`, `forkACP`, `forkLaunchCmd`, `parseForkCreate`, `runForkLoop`, `fleetUp`, plus the
  dispatchers `cmdFork`/`cmdFleet` beside them, as `fork_cmd.go`), which is what collapses the Host to
  **three** fields (`EnsureRuntime`, `RunWatchLoop`, `ForkCost`) — cli owns LAUNCH, forkctl owns
  LIFECYCLE. `forkctl` needed **zero new transitive dependencies**; the deliberate
  `forkctl → sessionsvc` edge (the review-identity pair) is acyclic and adds nothing cli didn't reach.
  It is the **5th member of `uiPresentationOwners`** — 135 `ui.*` call sites including a full
  alt-screen TUI (`coop fleet watch`), the same first-class-verb-family reasoning `tasks` used. Three
  files were HAND splits, not `git mv`s (`fork.go` 1,422 → 747 stay / 764 move across 47 interleaved
  declarations; `fork_loop.go` and `fork_fleet.go` likewise), so they landed GREEN as pure intra-cli
  reorganizations BEFORE any file moved — two verifiable states in one commit. Two risk shapes worth
  reusing: (1) inbound was NOT tag-invariant — `scripted_fork_process_e2e_test.go` and
  `scripted_detached_process_e2e_test.go` reach into mover symbols only under `providere2e`, so the
  census ran under all five tag sets and the gate adds `go vet -tags providere2e ./...`; (2) `gitOut`/
  `padRight`/`pathExists`-class helpers were local-redeclared (the `internal/tasks` precedent), which
  left `internal/cli` holding several now-dead copies — deleted in the same commit rather than left
  for staticcheck to find later.
- 2026-08-10 — **no graph change**, recorded because two package CONTRACTS widened under a frozen
  table. `forkspace` absorbed the signing-policy and driver-neutralizer helpers
  (`WantsSigning`/`TrustedSignArgs`/`DriverNeutralizer`) beside `GitHardening` — pure `os/exec` +
  `strings`, so the leaf is still `{"processidentity"}` — and `ui` absorbed the one shared
  destructive-confirmation gate (`DestroyGate`/`Confirm`), so `ui` now READS the terminal it
  detects, not just writes it. Neither added an edge: both are leaves and every consumer already
  held the edge. Consequence for the next extraction — a package that owns a destructive verb does
  NOT earn the `ui` grant for the gate alone; it injects the decision through `DestroyGate`'s `asks`
  callback ([[destructive-confirm-gate]]). Also corrected this card's stale invariant text, which
  still listed three `uiPresentationOwners` after `tasks` became the fourth below.
- 2026-08-10 — **+1 package, +1 edge, −1 edge, +1 `uiPresentationOwners` grant: `internal/tasks`**
  (`{"box", "config", "forkspace", "project", "taskstate", "ui"}`); `cli` GAINED `tasks` and
  **DROPPED `taskstate`**. The largest of the 2026-08 extractions (~20.5k lines): the folder-mode
  task/backlog queue (`taskcmd.go`, `tasks.go`, `taskwatch.go`, `backlog.go`, `taskdir.go`), the
  claim/lease/ref authority registry (`tasklease.go`), the completion-window journal
  (`completionwindow.go`), the trusted completion audit (`controller.go`, moved WHOLE — census found
  no internal loop-engine content in it at all, only audit/lease vocabulary), and the ref-authority
  window sliced out of `fork_loop.go` (`lockRefAuthority`/`enterRefAuthorityWindow`, NOT the whole
  file — `lockLoopCheckout`/`lockSessionProducer`/the fork-lifecycle bulk stay in `cli`). `cli`
  losing `taskstate` is the interesting half: `taskdir.go` was the only cli file importing it.
  `internal/tasks` needed **zero new transitive dependencies** (same shape acpctl found). It is the
  **4th member of `uiPresentationOwners`** (alongside `box`, `cli`, `scaffold`) — a deliberate,
  reviewed exception to the normally-3-member list: `taskcmd.go`/`tasks.go`/`taskwatch.go`/
  `backlog.go` are a complete first-class CLI verb family (a live TUI board included), not a handful
  of narration call sites the way sessionsvc/acpctl's injected `Warnf` sufficed for. Two genuinely
  new risk shapes this extraction had that sessionsvc/acpctl/ladder/forkspace didn't: (1) two
  `providere2e` tests (`scripted_process_e2e_test.go`, `scripted_loop_watchdog_process_e2e_test.go`)
  reached directly into unexported mover symbols to compute/assert a spawned binary's on-disk state
  — caught only by an all-tags-union census, not a default-tag scan, and fixed by exporting the
  handful of symbols they needed; a third file (`scripted_loop_review_process_e2e_test.go`) turned
  up the same way once `go test -tags providere2e -c` (not `go build`, which never compiles
  `_test.go` files regardless of tags) was run. (2) `internal/tasks` had no `TestMain` of its own —
  `internal/cli`'s `TestMain` gave every test in the merged package a hermetic
  `COOP_TEST_LEASE_AUTHORITY_ROOT`; without an equivalent in the new package's own test binary, its
  tests would have silently read/written the real `~/.local/state/coop/task-leases`. Identifier
  exports were MOSTLY mechanical caps (`TaskLease`, `TaskCounts`, `TaskAssignment`,
  `TaskLeaseOwner`) despite the Stage 1 ruling asking for de-stuttering — only `taskItem` → `Item`
  (the highest-traffic one) was actually de-stuttered; this inconsistency is flagged for the lead
  as a deviation, not silently resolved. Full report in the task's own `log.md`/`state.md`
  (`2026-08-09-extract-tasks-lease-and-completion-audit-into-a`).
- 2026-08-10 — **+1 package, +1 edge, −1 edge: `internal/acpctl`**
  (`{"acpproxy", "agent", "box", "config", "ladder", "liveprocess", "preset", "processidentity"}`);
  `cli` GAINED `acpctl` and **DROPPED `processidentity`**. The ACP CONTROL PLANE — editor selector
  injection, provider/account/preset live switching, box respawn with context carry, limit-wait
  policy — came out of `internal/cli/acpcontrol.go` + its `acp_process_*.go`/`acp_reload_*.go`
  siblings (~6,830 lines with tests). `cli` losing `processidentity` is the interesting half: only
  the moving `acp_process_live.go` touched it (the live-tag process-identity gate for the ACP
  supervisor's isolated binary), so nothing cli-resident needed the edge once that file moved.
  `acpctl` needed **zero new transitive dependencies** — the first extraction where this held: every
  package on its line was already imported by the moving files today (`ladder`/`forkspace` from the
  two immediately-preceding extractions had already paid for what would otherwise have been
  injected). What DID need injecting (rotation.go's `accountsFor`/`expandLadder`,
  fusion_council.go's `resolveACPFusionCouncil`, modelscache.go's `writeModelsCache`, and — until
  2026-08-10 — ratelimit.go's `waitUntilWall`) is POLICY that stays with cli, the same shape as the
  sessions extraction's three `Host` functions — a `Host` struct of 5 function values `acpctl.New`
  takes (FOUR since `waitUntilWall`/`sleepOrWake`/the tick cap were promoted into `internal/ladder`,
  where the loop and the ACP control now both call them directly), cli's `acpHost()` the one real
  implementation. `acpctl` refuses the `ui` edge (zero `ui.` references in
  any mover file — this control narrates nothing on its own); `uiPresentationOwners` is unchanged.
- 2026-08-09 — **+2 packages, +1 edge, −1 edge: `internal/sessionsvc`**
  (`{"agent", "box", "config", "forkspace", "ladder", "runtime", "session"}`) and
  `internal/testutil/gitrepo` (a leaf); `cli` GAINED `sessionsvc` and **DROPPED `session`**. The
  whole remote-sessions service — ~7.5k lines of `internal/cli/session_*.go` — moved out; only the
  `coop sessions` command wiring stayed. cli losing the store edge is the interesting half and was
  deliberate: `internal/session` was imported by the moving files and nothing else, so the remainder
  reaches the store's constants through `sessionsvc` (`MaxReviewErrorBytes`, `BoundedDetail`) rather
  than around it. `sessionsvc` refuses the `ui` edge — its four `ui.Warn` calls became an injected
  `Host.Warnf` that cli wires to `ui.Warn`, and the doctor command, the only thing that PRINTS a
  verdict, stayed in cli with `ui.Error`/`ui.OK`. `uiPresentationOwners` is unchanged. The two
  prerequisite leaves below are what kept the injected surface at three functions instead of the
  sixteen-method interface the seam map first priced: fork and rotation are IMPORTS now.
- 2026-08-09 — **+1 package, +2 edges: `internal/ladder`** (`{"agent"}`) and `cli → ladder`. The
  ROTATION LADDER's pure mechanics — the cursor over a run's rungs (live/cooling/advance/park on the
  soonest reset) and the limit CLASSIFICATION that decides whether provider output was a rate limit
  at all, prose regexes and ACP JSON-RPC signals alike — came out of `internal/cli/rotation.go`,
  `ratelimit.go`, and `acpcontrol.go`, so the sessions service can drive a rotation by IMPORT rather
  than by injected function (the second prerequisite of the sessions extraction, after `forkspace`).
  App-bound policy stayed in cli and is why the leaf takes no `config`, `box`, or `ui` edge:
  expanding a preset ladder against signed-in accounts, applying a rung to the config, the loop's
  caps and narrated sleeps, and the ACP protocol handling all print or read state. Its one dependency
  is `agent`, for `Target` (the rung) and the adapter-owned rate-limit signals.
- 2026-08-09 — **+1 package, +2 edges: `internal/forkspace`** (`{"processidentity"}`) and `cli →
  forkspace`. The fork ON-DISK CONTRACT — workspace paths and names, the `<repo>-forks/.coop` state
  dir, the lifecycle flock, the pidfile wire format and its identity doctrine, clone/destroy/pin —
  came out of `internal/cli/fork.go` + `fork_loop.go` so the sessions service can share it by
  IMPORT instead of a 12-method injected interface (the prerequisite Plan A of the sessions
  extraction). Worker supervision stayed in cli, which is why forkspace takes NO `ui` edge:
  everything that printed (the reclaim warning, `fork ls`, the service teardown) is supervision and
  did not move. `git`'s hardening list moved with the clone that needs it, so cli's `gitArgs` now
  reads `forkspace.GitHardening` — one list in the tree, not two.
- 2026-08-09 — created, with the sweep that froze it: 20 internal packages, **40 edges**, 0
  violations — the allowlist IS today's graph, taken straight off the tree the commit before it
  (`1702d68`, which cut the last two edges that didn't belong: agent→ui and scaffold→box). Both
  directions and both invariants were proven against the real tree by temporary probes, not just
  asserted: a table edge the code lacks, a production import of `ui` from `config`, one of `cli`
  from `project`, and a brand-new package — each failed with the offending edge and both files to
  update.

- 2026-11-02 — added `sessionsvc -> safefile`: closed companion GC reads its private
  staging receipt and payload through a pinned, non-symlink directory descriptor.
  Reusing the leaf keeps deletion authority anchored while a path can be replaced.

- 2026-11-03 — added the test-only `testutil/threadtext` leaf: three packages write thread messages, and
  one checker holds them to the same rule (`acp-thread-messages-are-structured`).

- 2026-11-03 — added `acpproxy -> safetext`: the ACP trace records text a box chose and shows its hidden
  characters as codes at the one place every trace line passes. `acpctl` reuses that function for thread
  text instead of its own copy, so its edge to `safetext` is gone.


- 2026-11-20 — A frozen job preset uses the same account and role checks during protocol
  admission and worker execution. `workerproto` imports `agent` for canonical target parsing and
  `preset` for the recipe and lead-role compatibility checks. Decoding a job uses only those
  in-memory functions. `sessionsvc` stores the validated `preset` on its execution policy.

- 2026-11-25 — Added `acpproxy -> mcp` and `cli -> mcp`. The editor proxy consumes the same
  typed inventory of native and forwarded servers that the CLI reads once from each child.

- 2026-11-27 — Added `sessionsvc -> shadowpath` so fleet source capture uses the same hidden-path policy and pinned file opens as local sandbox projections.

- 2026-12-11 — Added `cli -> shadowpath`. The list of known projects refuses the home folder with
  `shadowpath.HomeOrAbove` beside `box.ResolveRepo`, because `box.ResolveBoxRepo` now also refuses a
  project that holds co:op's own folders, and such a project is still listed.
- 2026-12-12 — Removed `cli -> shadowpath`. The list of known projects moved to `internal/box`
  (`box.KnownProjects`), because `uses:` resolution in box looks for a producer among them; box
  already imports shadowpath.

- 2026-12-23 — +1 package and +2 edges: the `skills` leaf (read and write a `SKILL.md`, fetch skills from a
  web address at an exact version) imports nothing internal; `box -> skills` keeps the person's library and
  copies it into launches, `cli -> skills` answers the desktop app.
