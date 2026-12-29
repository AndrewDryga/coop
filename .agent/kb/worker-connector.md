---
name: worker-connector
description: the outbound worker journals every controller command before it runs, resends results until acknowledged, streams large API bodies under the same command identity, and never falls back to local execution
subsystem: worker
sources: [internal/session/quiescence.go, internal/cli/session_connect.go, internal/cli/session_cmd.go, internal/workerconnector/connector.go, internal/workerconnector/dead_connection_test.go, internal/workerconnector/first_download_waits.go, internal/workerconnector/executor.go, internal/workerconnector/bodies.go, internal/workerconnector/journal.go, internal/workerconnector/receipt_page.go, internal/workerconnector/create_origins.go, internal/workerconnector/create_origin_retries.go, internal/workerconnector/acknowledged_results.go, internal/workerconnector/discarded_create.go, internal/workerconnector/http_transport.go, internal/workerconnector/identity.go, internal/workerconnector/redirect_test.go, internal/workerconnector/event_streams.go, internal/workerconnector/unixapi.go, internal/workerconnector/capabilities.go, internal/workerproto/protocol.go, internal/workerproto/job.go, internal/workerproto/checkpoint_manifest.go, internal/sessionsvc/checkpoint.go, internal/sessionsvc/checkpoint_repository.go, internal/sessionsvc/checkpoint_restore.go, internal/sessionsvc/checkpoint_storage.go, internal/workerconnector/temporary.go, internal/sessionsvc/http.go, internal/sessionsvc/review.go, internal/sessionsvc/worker_connector_test.go, docs/session-api.md, internal/workerconnector/storage.go, internal/workerproto/session_evidence.go, internal/sessionsvc/evidence.go, internal/sessionsvc/capacity.go, internal/sessionsvc/activity.go, internal/box/controller_runtime.go, .agent/kb/controller-project-runtime.md, internal/workerconnector/activity_narration.go, internal/workerconnector/job_sources.go]
updated: 2026-12-28
---

`coop sessions connect --controller <https-url> --token-file <path>` connects this machine to a fleet controller. Its
shape is a poll loop, not a server: the connector opens a single outbound mutual-TLS stream to the
controller and forwards protocol-v2 `api_request` envelopes to the owner-private Unix API.
Method, relative path, allowed headers and JSON or streamed body carry every API endpoint without
product-specific commands. The connector never listens on TCP or accepts a shell command (`internal/cli/session_connect.go`).
Two reads are the exception to "generic": a session's events and `/v1/storage` pass through
`tunnelProjection` (`bodies.go`) so the tunnel returns what the narration would, never the checkout
root or the per-fork inventory.


A version-2 job can additionally carry the optional version-1 project runtime selectors described in
`.agent/kb/controller-project-runtime.md`. `project-runtime:1` is advertised only when the local daemon proves
`project_runtime_versions: [1]`. The selectors and literal environment come from controller-owned
job authority, not a mutable workspace policy. Retained jobs without runtime keep their exact
canonical documents. Services use a workspace-private project; named data survives ordinary turns,
while label-owned final cleanup settles containers, networks and volumes before workspace removal.

The traps the code does not make obvious:

- **An accepted HTTP request is not finished native work.** Before a restart the controller
  drains new submissions, waits for transport commands, and runs `coop sessions quiescence`
  from the candidate image with only the session state volume mounted read-only. The inspector
  reads a consistent live-WAL snapshot across every turn, operation and session marker; it never
  migrates the old store. A cleanly stopped store has no WAL or index, and is read immutably as it
  is; a WAL without its index is refused. Stored uncertain creation and discard receipts cannot resume and remain
  retained; reserved/running cleanup and other uncertain operations block the restart. Zero counts concern durable work, not in-memory runtime
  cleanup: shutdown still joins the daemon normally. A separate-process test verifies that the
  inspector leaves database and WAL/index bytes unchanged while the writer stays open.

- **One connection owns one private service.** `startLocalSessionService` refuses a live socket,
  ready or unhealthy, rather than reusing another controller's service. Concurrent workers need
  distinct state roots. Shutdown stops only the service this invocation started. A reconnect
  retains its identity and journal but starts a new service after the previous connection stops.
- **Capacity follows live runtime custody.** The daemon's `/v1/capacity` measures four shared
  active/warm slots; creation's Git concurrency is separate. Admission reserves before leasing a
  turn or starting its timeout. Warm expiry holds the session lock through teardown, and failed
  process/box cleanup retains its slot. Unknown startup runtime custody advertises busy,
  including quarantine and record-only retirement; a separate exact-run-label/private-ACP proof
  can release capacity without granting workspace authority. Deleting a session record is not proof.
  Every session that survives a restart starts unproven and capacity stays zero until the last one
  is proven, so `Start` drains that backlog at once (`drainHistoricalRuntimes`: the janitor's
  bounded batches back-to-back until a pass proves nothing); the one-minute ticker only retries
  what failed. Two proofs a minute had left a restarted worker with 17 parked sessions busy for
  about nine minutes.
  The connector reads it for every poll within 2 s (`capacityReadLimit`): it cannot reuse an older
  answer, because receipts are sampled before capacity. A failed read offers no work, and
  `LiveReports.Capacity` says why on the worker.
- **Jobs are not worker advertisements.** Protocol v2 rejects the retired policy digests and
  repository catalog. Capabilities describe daemon features; each immutable job authorizes its
  own settings and exact source. `job-setup:2` is advertised only when the running daemon proves
  it can decode v2 complete setup. Source selection has no separate advertised capability.
- **Poll references are opaque correlation, not worker identity.** Identity validation, connector
  construction and polling share one formatter. IDs up to 230 bytes use the
  `poll:<ID>:<sequence>` shape, reserving all 20 uint64 digits. Longer IDs use
  `poll-sha256:<SHA256(ID)>:<sequence>`, a disjoint namespace so hash-like short IDs cannot collide.
  The full Worker.ID is still validated and advertised. Exact response echo remains mandatory
  before receipt deletion, scan advancement or command execution; persistence semantics are unchanged.
- **Redirects are not controller authority.** The shared production identity-client factory
  removes response Location before Go's client can parse or follow it, including malformed URLs
  that otherwise leak into errors before CheckRedirect. The original status and body remain for
  bounded handling; same-origin redirects are refused too. Enrollment, renewal, polls and every
  artifact/checkpoint transfer use that factory; a failed poll preserves receipt/cursor custody.
- **Enrollment is not restart.** Identity begins absent, is generated privately and consumes its
  bootstrap token only after publication. Every restart must retain both identity and the entire
  journal, not only command receipts. A malformed/expired identity never falls back to enrollment.
  Real TLS plus Unix-service integration rebuilds
  the transport/executor/connector before receipt and event ACKs, proving disk recovery rather
  than reuse of one in-memory identity manager. Test-only CA helpers never load production trust.
- **First-connection failures a person can fix get a plain block; the rest keep one line.** The enrollment
  route's 401/403 (`IdentityStatusError.TokenRefused`; a renewal sends no token, so its 401/403 is
  not a refused one) and a certificate from an unknown authority (`ControllerCertificateUntrusted`;
  a wrong host name or an expired certificate is not fixed by `--ca-file`; macOS's untyped "certificate is not trusted" refusal counts too) end `coop sessions
  connect` in the shared refusal block (`identityRefusal`), with the status kept. `--ca-file`
  replaces the system roots, so when it is given the block says that file lacks the authority.
  A 429, 502, 503 or 504 (`IdentityStatusError.Temporary`) is waited out like an unreachable controller: both
  controllers consume the token in the transaction that issues the certificate, so a failed try leaves
  it valid. After a 502, a 504 or a connection that ended mid-request (`AnswerLost`), a refused token
  can mean that try enrolled a worker, so the block then says to remove that worker first. Any other status stays `worker identity endpoint returned HTTP n`. A state folder with no saved
  identity and no `--token-file` is refused earlier still (`firstConnectionRefusal`), before the
  service starts or the controller is contacted, with the command to run; a saved identity needs
  no token. A saved identity that cannot be used (`SavedIdentityError` from `loadIdentity`) gets a
  block too: it was saved for another controller, it does not read as an identity, its certificate
  has ended, or the file is open to other users, which `chmod 600` fixes. It is never replaced or
  tightened, with a token or without, as the recovery rule in `docs/session-api.md` says. A
  certificate that is not valid yet means a clock that is behind and keeps its x509 error. The saved
  controller is compared with the asked one in a single spelling (`canonicalController`: lower-case
  host, no default port, no trailing slash) and saved that way, so a reconnect typed with a slash
  is the same controller; another host or port is not.
- **Journal before execute; the receipt is the authority.** `journal.begin` publishes a receipt
  before the executor touches the daemon: a redelivered command with the same digest replays the
  stored result, a changed payload under the same id is `ErrCommandConflict`. Receipts are published
  whole (temp file + exclusive link) because `pending()` decodes every receipt at the top of each
  poll — a torn one would stop the worker from polling at all.
- **Receipts page by count and actual wire bytes, never expiry.** ACK/result units rotate across
  restarts using a durable cursor advanced only after a matching validated response. Cursor write
  failure still permits that response's ACKs and commands. Deferred results precede activity;
  structurally readable but unsendable legacy results retain unchanged custody, report their
  command identity and yield to healthy siblings. Arbitrary journal corruption still fails closed.
  Custody and HTTP share non-HTML-escaping JSON encoding so bounded raw payloads do not expand;
  command digests and replay comparison keep their original encoder for compatibility.
  The poll starts with empty arrays for acknowledgements and results. The pager measures each
  receipt against that same empty poll, then adds one comma for each array that already has
  an item and receives another. Keep the exact-fit and one-byte-over tests when changing
  the poll format or wire encoder.
- **The poll clock belongs to send time, not capacity sampling.** Refresh only ClockAt after
  activity collection and fitting. UTC whole seconds keep it fresh within one second without
  expanding a fully budgeted receipt page. Never rebuild Hello at that boundary: receipts are
  sampled before capacity so a newly completed result cannot release a reservation using an
  older free-slot snapshot.
- **Results repeat until acknowledged.** Terminal results are resent on subsequent pages until the
  controller acknowledges them. A successful asynchronous create carries an operation, not a
  session: its metadata-only origin must be durable before receipt deletion. The fair activity scan
  resolves only that original key and operation ID, verifies a succeeded CreateRemoteSession/session
  resource, then writes the stream before marking its origin bound. Uncertain operations remain
  pending, and their lookups back off like an unresolved lookup below, without a warning; reserved
  and running ones are looked up every poll. An authenticated ACK that cannot retire local custody suppresses only that exact
  result in memory; its original receipt bytes remain on disk and restart requires a fresh ACK.
  Retained ACKs yield to activity, commands and event ACKs. At most one repair runs per poll,
  with a two-second deadline and backoff from five seconds to two minutes. A conflicting create
  can retire only after an original-key lookup proves its exact accepted operation failed with
  no resource. A succeeded create also qualifies when its exact frozen job identifies a discarded,
  parked session with no active or queued turns, and the original create is freshly proven failed
  without a resource. A missing session never qualifies. The existing same-generation origin
  stays failed and unchanged. No origin,
  stream or cursor is rewritten. Only exact event ACKs advance cursors; lookup/activity errors
  cannot block response commands.
  An unresolved origin lookup backs off from five seconds to two minutes, retaining periodic
  diagnostics and every original byte. The wait is keyed by the exact origin, clears on successful
  reconciliation or disappearance from the pending set, and resets on restart or a new identity.
  It does not reserve capacity and never treats an absent daemon operation as terminal proof.
- **Slow commands do not serialize fleet reads.** Run owns one FIFO mutation lane and four
  read slots for strictly decoded GET/HEAD requests. Every other valid method stays in the mutation
  lane; placement-fence exemptions are not a read classification.
  Either lane can bypass a full sibling lane within the shared bounded queue. Polling remains
  live during source downloads, request preparation and response uploads. Only
  identical command redelivery renews its in-memory lease. Expiry cancels preparation and both
  lease and placement are checked again before forwarding a mutation. Shutdown waits for execution
  and refuses new admission at the poll loop, queued start and executor entry. A successful poll
  still applies acknowledgements even if cancellation races its response; a ready completion or
  timer must not restart a command after that acknowledgement deletes its receipt. Run alone owns
  pending identities and lane counters; its completion buffer holds all five active jobs so waiting
  for executor shutdown cannot deadlock on undrained completions.
- **A create waiting on a first download is held, quietly.** A repository's first download (its
  whole history) runs in the background, and a create that needs it fails with
  `errJobSourceDownloading`, which has no result, so the controller redelivers it on every poll.
  `firstDownloadWaits` (first_download_waits.go) skips staging it for 5 s, doubling to 15 s; a create
  waiting for disk space (`errJobSourceStorage`) is held the same way, and so is one whose source
  grant the controller could not answer for now (`errJobSourceGrantUnavailable`: a 5xx, 408, 429
  or no answer, wrapped in `sourceGrant`; a 503 was asked again at every 1 s poll, 59 a minute);
  polling goes on meanwhile, so redelivery keeps renewing the controller's lease. Run reports the
  wait once, when it begins, not on every try. Tests that drive Run should use synctest and few
  polls, because every poll fsyncs the journal; a fake API needs `Forward` too, or a create is
  rejected before it reaches the stager.
- **A source missing on GitHub settles; a network failure does not.** Git exits 128 for both, so
  `sourceGitIO` keeps a bounded stderr tail (never logged or put in an error), forces `LC_ALL=C`,
  and returns `errSourceGitMissing` only for Git's own `not our ref`, `unadvertised object` or
  `couldn't find remote ref` line. `Stage` counts those per staging key and returns
  `errJobSourceMissing` (→ `ErrRequestRejected`, `invalid_command`) on the third in a row
  (`missingSourceTries`), since a just-pushed commit can lag on a GitHub replica. Every other
  failure stays a transfer retry, as before; each try costs a controller grant (a minted token).
  `stageCopy` returns a missing answer at once instead of falling back to a fetch from nothing:
  the answer is about the remote's refs, which no local seed changes (a seed that could not be
  started from is `errStagedSeedDamaged` and still falls back).
- **Response uploads resume from saved bytes.** Binary and large JSON bodies are spooled privately,
  hashed and journaled before upload. A lost upload acknowledgement resends that exact spool after
  restart, without rerunning the API. The controller's command-result acknowledgement releases it.
  An upload the controller refuses for good (a 4xx other than 408/429) settles the command as
  `response_upload_refused`: failed for a read, uncertain for a mutation, since the API call ran.
  Request bodies are verified before forwarding with their exact Content-Length.
- **HTTP outcomes stay HTTP outcomes.** A successfully transported 409 is a successful transport
  receipt containing status 409, not a succeeded session operation. Controllers must interpret the
  HTTP status and body. Review reconciliation reads the saved operation and dossier explicitly;
  the connector no longer makes hidden per-method follow-up calls.
- **Generation markers outlive activity.** Bound/failed origins prevent old receipts from resurrecting
  a discarded or superseded stream. A stream is authorized only by a bound origin of its own
  generation and session: one with no origin is reported as a damaged record and is neither
  narrated, published nor acknowledged. Short metadata transitions use a
  nonblocking journal file lock, taken in turn inside one process; network lookups happen outside it and recheck origin identity when binding.
  A corrupt origin suppresses its corresponding stream
  and reports an error while healthy siblings continue.
  Because they are watermarks, settled origins are never deleted. They move into
  `create-origins/settled/`, which no poll lists: the scan lists pending origins and event streams
  and looks up a stream's settled origin by name (stat, then memory while its inode, size and mtime
  are unchanged, `readSettledCreateOrigin`). Every guard reads through `loadCreateOrigin`, which
  checks both folders (higher generation governs; at the same generation the settled one). Settling
  writes the settled file, then removes the pending one; opening the journal removes a pending file
  a crash left beside the settled record that governs it (`removeSettledPendingOrigins`).
- **Checkpoints preserve complete custody.** V2 streams raw typed Git objects and LFS payloads,
  including intermediate new history, plus the final tracked tree, untracked files and task state.
  Git object selection explicitly subtracts both the authorized base commit and its tree closure:
  a positive final-tree root otherwise reintroduces unchanged baseline blobs. Restore fetches the
  verified base independently; newly introduced history and dirty objects still pass the credential scan.
  Quarantine proves all bytes and task authority before live replacement. Exact HEAD survives;
  the staged/unstaged split does not. GNU tar supports large members with bounded memory and
  metadata; physical headers, padding and terminators are checked without hidden tar extensions.
  V1 remains readable history, never a patch-only execution fallback. Changed historical gitlinks
  require separate child custody and are refused. Paths cannot cross `.git` or symlinked parents.
- **Restore holds a durable runtime fence.** The private body is fsynced before the Running intent.
  Turns and competing restores are refused until same-operation recovery completes; a new key
  cannot overwrite a bound session. Capture shares atomic turn admission exclusion. Operation-owned
  staging is reclaimed only while its operation lock is idle; final capture/restore artifacts
  carry private local session ownership for discard. Historical unmappable artifacts remain intact.
  Disk pressure cancels new checkpoint allocation while retaining an interrupted restore's body.
- **No local fallback.** Every command is a private-API call; nothing executes work directly or
  reads a shared filesystem when the daemon is unreachable — the error is reported and the
  controller redelivers.
- **Activity has two privacy boundaries.** The owner-private events API retains bounded tool
  evidence with absolute paths. Outbound `publicActivityPayload` narrates a tool's title, input
  and result, thoughts, progress and plan, each bounded, secret-scanned and with the checkout
  root replaced (`activity_narration.go`). Only the daemon knows that root: it writes
  `checkout_root` on every narrated event (`sessionsvc/activity.go` `narratedActivity`). It retains
  the host workspace for privacy independently of the finalized ACP child cwd used to classify
  paths. Every session runs at `/workspace`. Comparing in-box paths against the host workspace falsely
  classified reads as outside. The worker reads `checkout_root` and never copies it out. It once read the root from
  `path_context.root`, which the daemon never wrote, so every absolute path reached the
  controller; `sessionsvc/testdata/narrated_activity.json` now pins the daemon's real events and
  both packages' tests use it. Tool `path_context` crosses only after independent validation: up
  to 16 lexical project-relative paths, outside or unknown warnings without absolute paths. This
  is display metadata, not symlink containment authority. Late path evidence belongs to the
  completion, not a rewritten start event. The reconnect/ACK regression proves this metadata
  survives durable delivery.

- **A quiet network path is bounded on its own, not by the lease.** Every poll renews the lease, so
  it never ends dead work. The HTTP/2 connection is pinged after 15 s of silence and dropped after 15 s
  more (`identity.go`), because a timed-out request does not retire an HTTP/2 connection. A body
  transfer has no total limit, but the transport timeout (a minute unless configured) without a byte
  ends it (`watchStall`, `bodies.go`).
- **A mismatch names the side to update.** `workerproto` words version and unknown-field errors as
  `update co:op on the worker` or `update the controller`. A controller's 400 may carry
  `{"error":{"code","detail"}}`; the transport prints the detail, or the code when the detail is
  missing, too long or not plain ASCII (`controllerReason`), and `internal/fleet` sends it.
  `errClockAhead` names the worker's clock when a lease the controller calls live is already past.
  `internal/fleet` answers 503 for its own store; a worker keeps its receipts and tries again after any
  status but 200, so none is lost.
- **One conflicting report holds nothing else.** `internal/fleet` leaves a result or event batch that
  contradicts what it keeps (`reportConflict`) unacknowledged, records the others in the poll and still
  sends the next command. The reason crosses in the `X-Coop-Report-Conflict` response header, never in
  the body, because a worker refuses a response field it does not know. The worker sends that report
  again on every poll and prints the reason. A result offered once and not taken (`Connector.untaken`)
  no longer holds activity back (`settlementPending`); a result nobody has offered yet still does.
  Such untaken results share half a poll and take turns (`maximumUntakenBytes`), so large ones leave
  room for activity. Only a new result starts the next poll at once (`unoffered`), so a command sent
  again after an answer, taken or not (`Connector.taken`), keeps the poll interval.
  `fleet serve` prints the reason too, once per worker and reason
  (`Controller.ReportRefused`), because an older worker ignores the header. Later batches of a session
  whose batch was refused in the same poll are skipped, so no acknowledgement passes the conflict.
- **One command the worker does not know holds nothing else.** `Response.Validate` skips commands; the
  executor validates each and settles an unknown kind, another command version or a malformed payload
  as `failed` / `invalid_command`, journaled like any result, with the side to update in the detail. A
  command with no usable id, key or lease (`answerable`) is only reported. `Run` answers an invalid
  command in `dispatch`, outside both lanes, so the answer does not wait behind a long mutation. An
  unknown field anywhere still refuses the whole response: decoding stays strict.
- **Event acknowledgements settle per session.** One refused acknowledgement does not stop the others.
  An event whose payload `publicActivityPayload` refuses crosses in its place with no payload, first in
  its batch, because a controller may require that kind's payload and refuses a batch whole (Ryker does
  for tool, permission, elided and peer events); the poll error then names the event the session waits
  on. Only an event out of place in its stream still holds it. `UnixAPI.ListEvents` checks identity
  only, or one bad payload fails the whole page.

## Changelog

- 2026-12-28 — a result the controller refused no longer holds every session's activity.
- 2026-12-28 — a token refused after a lost answer names the worker that may be left on the controller.
- 2026-12-28 — an invalid command is answered outside the lanes.
- 2026-12-28 — a conflicting report stays unacknowledged on its own; its reason moved from a 409 body to a response header.
- 2026-12-28 — a command the worker cannot run is answered as failed on its own instead of refusing the whole response.
- 2026-12-28 — an activity event the worker cannot narrate crosses without its payload instead of holding its session (owner decision A).
- 2026-12-28 — connection pings, the body stall limit, mismatch and clock messages, per-session event acknowledgements.
- 2026-12-26. Documented how the receipt pager counts encoded bytes without re-encoding earlier results.

- 2026-12-24. Redact structured inputs after assembling progress and thought chunks and before clipping plan entries. Repeat on legacy model event replay. An isolated suffix from an already split legacy value has no field name to identify it.

- 2026-12-24. Session activity also masks structured runbook inputs after joining terminal deltas, including a value cut off by the output limit.
- 2026-12-24 — Apply the [[acp-trace-redaction]] input filter to quoted JSON. Withhold private previews even if the string ends during an escape.
- 2026-12-23 — Tool activity masks structured `input_values` before storing a preview. The connector repeats that projection for older events and the ACP trace masks the same fields in its private copy. This does not recognize values repeated in free text. Keep the trace private.
- 2026-11-17 — `Run` backs a poll the controller never answered off to 30 s and restores the interval on its first answer; a repeated identical poll error is reported once, then at a doubling interval up to 5 min, with a "worker poll recovered" line when it clears (connector.go `repeatReporter`, task 2026-11-17-warn-once-about-a-lasting-worker-poll-error-and).
- 2026-11-17 — a permanently refused response upload settles the command instead of retrying forever; the spool goes on acknowledgement (task 2026-11-17-settle-a-command-whose-saved-response-the-contro).
- 2026-11-19 — settled create origins move to `create-origins/settled/`, which polls never list; guards read both folders via `loadCreateOrigin`; the journal moves old flat records once on open (task 2026-11-17-keep-the-worker-poll-loop-fast-and-its-per-poll, owner decision 2026-11-18).
- 2026-11-19 — a job source commit or ref that GitHub answers as missing refuses the create after 3 tries instead of minting a grant every ~9 s forever (manual test D2, task 2026-11-19-settle-a-job-whose-source-commit-is-missing-on-g).
- 2026-11-19 — a create whose source grant the controller answers 503 (or 5xx, 408, 429, no answer) is held by `firstDownloadWaits` (5 s → 15 s) instead of asking at every poll (manual test R-1, task 2026-11-19-back-off-source-grant-requests-when-the-controll).
- 2026-11-19 — `coop sessions quiescence` reads a cleanly stopped store (no -wal/-shm) with immutable=1 instead of failing (task 2026-11-19-let-coop-sessions-quiescence-read-a-cleanly-stop).
- 2026-11-18 — uncertain create lookups back off quietly; a poll no longer reopens settled create origins it already read. Their retirement stays open: deleting a watermark needs an owner decision (task 2026-11-17-keep-the-worker-poll-loop-fast-and-its-per-poll).
- 2026-11-17 — the hello's storage and capabilities come from `LiveReports` (`storage.go`): storage is the last report, refreshed in the background one at a time, so a slow `/v1/storage` no longer stalls the single poll goroutine; capabilities are read once the daemon answers, then kept for the connection. The event scan cursor is written only when a scan stops early (audit WC-7/WC-8; settled-origin retirement and the uncertain-origin backoff are still open).
- 2026-11-17 — the api_request tunnel filters `GET /v1/sessions/{id}/events` through the narration projection and cuts `GET /v1/storage` to its `storage` object (audit WC-2, owner choice A).
- 2026-11-17 — a held create's retry caps at 15 s, not 2 min, and the disk-space wait holds the same way (audit K6-8; checked internal/workerconnector/first_download_waits.go).
- 2026-11-07 — a saved identity is bound to its controller in one spelling, and an expired one and a file open
  to other users end `coop sessions connect` in the shared block (task 2026-11-07-treat-a-controller-url-with-a-trailing-slash-as).
- 2026-11-07 — a saved identity for another controller, or a damaged one, ends `coop sessions connect` in the
  shared block (task 2026-11-07-say-plainly-when-coop-sessions-connect-finds-ano).
- 2026-11-07 — a first `coop sessions connect` with no saved identity and no `--token-file` is refused
  before anything starts, in the shared block (task 2026-11-07-say-what-to-pass-when-coop-sessions-connect-has).
- 2026-11-07 — a refused enrollment token and an untrusted controller certificate end `coop sessions connect`
  in the shared refusal block (task 2026-11-07-explain-refused-coop-sessions-connect-enrollment).
- 2026-11-04 — sessions no longer read a `.stable-workdir` marker: every session runs at `/workspace`.
- 2026-11-04 — `poll:` is the normal shape for any ID up to 230 bytes, not a legacy one.
- 2026-10-28 — bounded failed origin lookups without rewriting pending custody or starving new activity.
- 2026-10-27 — kept acknowledged create conflicts from starving activity; bounded exact-operation
  repair preserves original receipt bytes until retirement and leaves generation watermarks intact.
  Regressions cover restart, crossed identity, delayed repair, timeout and preserved stream custody.
- 2026-10-26 — activity classification uses the actual ACP cwd while host-root privacy stays
  separate; runner regressions cover fresh, resumed and legacy sessions without changing
  lexical containment semantics or the narrated event shape.
- 2026-10-24 — subtract immutable base trees from checkpoint object transfers; unchanged baseline
  fixtures restore through the verified base, while new dirty, staged, historical and LFS credentials remain refused.
- 2026-10-18 — the journal syncs its files before each rename and no folder (task 2026-10-15-drop-directory-fsyncs-and-sync-retry-ladders).
- 2026-10-17 — marked `sourceSelector` and `fenceExpectedPolicyDigests` in older entries as removed
  with session policies (0e7c5c45); `decodeAPIError` remains in internal/workerconnector/unixapi.go.
- 2026-10-10 — refreshed the outbound clock after activity/capacity collection; fake-clock
  regressions reproduce stale success/error reads without real waits and retain capacity ordering.
  An exactly full receipt-page test covers whole-second to fractional-clock expansion.
- 2026-10-10 — split validated fleet reads from ordered mutations after a slow command held
  other sessions' inspections behind it. Deterministic gated-API tests reproduce both slow-read
  and slow-mutation starvation and cover bounded admission, shutdown and receipt replay.
- 2026-10-10 — actual private TLS enrollment, duplicate refusal, owned shutdown and identity-only
  reconnect verified current service ownership; corrected public Connect guidance. The retired
  2026-09-11 reuse description below is historical, not the current contract.
- 2026-10-05 — the checkout root never reached the worker's narration; the daemon now writes
  `checkout_root` on narrated events (task 2026-10-05-check-whether-worker-activity-events-leak-the-ch).
- 2026-10-04 — documented the first-download hold (d019c807) and its once-per-wait report
  (task 2026-10-04-a-create-waiting-on-a-repository-s-first-downloa), verified against connector.go.
- 2026-10-01 — Go1.27's default JSONv2 leaves JavaScript escaping enabled when
  SetEscapeHTML(false) is used. The wire-only encoder now explicitly disables both HTML
  and JavaScript escaping with v1 semantic options; receipt bounds and canonical identity
  encoders remain unchanged. Unicode-separator custody/restart and maximum-wire controls
  reproduce the regression without models.
- 2026-09-30 — exact-tag/full-main race gates exposed receipt acknowledgement racing shutdown;
  deterministic cancellation-in-poll regression and repeated transfer/lease tests verify the
  admission guards without weakening the existing one-download/replay contract.
- 2026-09-30 — verified that the connector's job-setup advertisement follows live daemon
  `job_spec_versions:[2]` proof; an older daemon cannot silently accept incomplete v1 jobs.
- 2026-09-30 — separated quarantine execution denial from runtime-capacity uncertainty. Startup
  seeds quarantined and retired sessions into the immediate historical drain; exact run-label and
  private credential proof releases capacity while leaving their workspace and native history
  untouched. Retired active turns bypass ordinary workspace-dependent startup reaping.
- 2026-09-28 — Ryker's worker restarted with 17 parked sessions advertised busy for 5+ minutes
  (janitor: 2 proofs per 1-minute tick; capacity zero while any is pending). Start now drains the
  backlog immediately with the same per-session proofs; a pass that proves nothing stops it.
- 2026-09-27 — replaced patch-only checkpoint execution with streamed v2 Git/LFS custody,
  verified quarantine restore, durable admission fence, cancellation and exact-owned cleanup.
- 2026-09-27 — replaced hard-coded free capacity with daemon accounting. Focused admission,
  warm-expiry, failed-cleanup and cancellation tests passed, including race detection.
- 2026-09-27 — removed policy/repository advertisements and the retired source-selector capability;
  both protocol decoders reject old fields and mismatched worker versions. Focused wire tests passed.
- 2026-09-26 — replaced the semantic dispatcher and specialized binary transports with one generic
  API tunnel. Added streamed-body retry custody and continued polling during execution. Owning
  package gates passed; renewal, stale-placement and saved-response regressions passed under race detection.
- 2026-09-26 — removed worker JSON and local policy-file setup. Connect uses explicit controller,
  token, optional state and CA flags; identity.json binds the saved certificate to its controller.
  CLI startup and TLS/restart tests migrated. The generic API and publication cutover remains in progress.
- 2026-09-11 — `coop worker` is RETIRED; the workflow is `coop sessions connect --config <path>`
  (`internal/cli/session_connect.go`). It validates the configuration first, then reuses a ready
  local service or starts an owned one, proving readiness through the same `/readyz` probe
  `coop sessions doctor` uses. A service that is LISTENING but not ready is not absent: its socket
  is never unlinked and no second service starts. A race on the state root resolves through
  `internal/session`'s exclusive state lock — the loser re-probes and reuses the winner. Ctrl-C
  stops the connector and only a service this invocation created. Two optional strict-JSON fields,
  `session_state_dir` and `session_policy_path`, name which local service a configuration is about;
  `coop_socket` must resolve inside the state directory, and the state root is never inferred from
  the socket's parent. No policy file is ever generated. Docs folded into `docs/session-api.md`.
- 2026-09-11 — a controller can read one session's bounded inspection evidence through
  `get_session_evidence` (a plain owner-private GET the connector forwards verbatim) and the
  `network` session event now crosses `publicActivityPayload` as bounded grouped refusals. The
  `session-evidence:1` capability is advertised only on live daemon proof, so an older worker's
  silence never reads as an empty network. See [[session-evidence-export]].
- 2026-09-11 — hello carries an OPTIONAL `storage` object (`internal/workerproto/storage.go`), read from the daemon's owner-private `GET /v1/storage` by `LiveStorage` and forwarded verbatim. Any failure — old daemon, failed measurement, object that fails its own contract — publishes nothing rather than a wrong number, so an unmeasurable disk never stops a poll. See [[worker-storage-accounting]].
- 2026-09-11 — `create_session` carries a `source` selector; the connector keeps its OWN bounded
  copy of that union (`sourceSelector`, `internal/workerconnector/executor.go`; removed with the
  capability on 2026-09-27) because this
  package may import only `secretscan` and `workerproto`, refuses a malformed one with
  `invalid_command` before any daemon call, and advertises `repository-source-selector:1` only on
  live daemon proof, independently of `repository-freshness:2`. See [[session-source-selection]].
- 2026-09-10 — live Responder QA exposed a completed 54-second review stranded behind a
  30-second worker timeout. Added read-only result reconciliation and explicit empty evidence
  arrays; HTTP and worker regressions prove no repeated gate and preserved session identity.
- 2026-09-06 — review caught URI-looking names masquerading as relative paths and edit
  previews dropping path evidence. Reject schemes before and after normalization; retain
  bounded typed paths before diff truncation, independently of the owner-private preview.
- 2026-09-06 — traced missing project paths through both activity projections; added bounded
  path metadata and verified HTTP bytes plus outbound restart/ACK while retaining raw-field privacy.
- 2026-09-06 — create_session forwards policy_digest/authority_digest as expected_policy_digest/expected_authority_digest; the daemon fences them at intent capture (`fenceExpectedPolicyDigests`, `internal/sessionsvc/service.go`; removed with session policies on 2026-09-27) with `policy_digest_mismatch`. `decodeAPIError` now reads the daemon's wrapped `{"error":{...}}` shape; before, every daemon refusal surfaced as `http_error`.
- 2026-09-06 — target-side placement fence: `Execute` refuses a still-leased `submit_turn`/`ensure_workspace` whose generation is below the journal's create origin for the session ref with a definite `placement_superseded` failure (`internal/workerconnector/executor.go`); reads and cleanup for the old generation stay allowed.
- 2026-09-06 — reproduced a valid 244-byte ID failing at poll 1000000; bounded the shared formatter
  and covered the full protocol ID range, maximum sequence, disjoint identities and wrong-echo custody.
- 2026-09-06 — reproduced TLS enrollment redirecting a synthetic token to plaintext, then fenced
  the shared identity-client factory; exercised every transport operation and retained poll custody.
- 2026-09-06 — added operator enrollment/recovery guide and real TLS/Unix integration with
  identity persistence, command redelivery, ACK-before-completion and event replay/ACK checks.
- 2026-09-05 — restored async-create activity through real service/Unix API ACK-before-completion and
  restart tests; verified origin identity, generation/tombstone, directory-sync failure and fair-scan
  recovery without resetting cursors or changing receipt identity.
- 2026-09-05 — bounded receipt paging and wire encoding verified through real HTTP with count/byte
  pressure, restart, partial ACKs, expired custody, legacy results and publication/response failures.
- 2026-09-05 — verified checkpoint restore tracking and binding order against the real service;
  regression covers mixed committed/staged/binary/untracked work and rejected bundles.
- 2026-09-05 — created during the pre-release audit, against the sources listed.

- 2026-10-28 — a successful retry whose session was already discarded can retire its exact ACKed receipt after original-operation, frozen-job and terminal-session proof; origin and activity bytes remain unchanged.

- 2026-10-29 - distinguish dormant uncertain discard receipts from executing cleanup; the operation lock proves inactivity without claiming its result.

- 2026-11-21 - an untrusted controller certificate refused by macOS's verifier with an untyped error gets the `--ca-file` block too; a bundle whose own bytes break the checkpoint contract answers restore `400 invalid_request`.
- 2026-12-20 — a stream with no create origin is a damaged record, not a generation floor; opening the journal no longer moves settled origins out of `create-origins/`, it only removes a pending file its settled record governs.
