---
name: provider-consult-e2e
description: Verify generated coop-consult behavior through all provider arms, fallback pairs, and a four-edge live ring
subsystem: testing
sources: [Makefile, internal/box/image.go, internal/consult/wrapper.go, internal/consult/instructions.go, internal/preset/contract.go, internal/agent/claude.go, internal/agent/codex.go, internal/agent/antigravity.go, internal/agent/antigravity_usage.go, internal/agent/grok.go, internal/agent/consult_shell.go, internal/consult/capture_ownership_test.go, internal/consult/long_prompt_test.go, internal/agent/role_health.go, internal/agent/testdata/login-failures/README.md, internal/preset/wrapper.go, internal/preset/wrapper_test.go, internal/loop/telemetry.go, internal/loop/peer_draft.go, internal/loop/peer_draft_test.go, internal/loop/iteration.go, internal/loop/streamjson_providers.go, internal/cli/scripted_consult_process_e2e_test.go, internal/cli/provider_consult_live_e2e_test.go, internal/cli/testdata/providerfixture/main.go, internal/testutil/liveprovider/contract.go, internal/testutil/liveprovider/cleanup.go, docs/agents.md, internal/loop/host.go]
updated: 2026-12-29
---

`make provider-scripted-e2e` is the blocking consult contract. A strict external co:op binary mounts
the production-generated wrapper into the fixture box, which validates its exact bytes and invokes
only fixed semantic provider aliases. The registry-derived suite covers all four fresh/resume arms
and all 12 ordered distinct fallback pairs. Independent whole-argv expectations cover every
started fresh/resumed attempt, including model, effort and read-only policy; source-token tests
are not the oracle. It owns rate limits, failed resume, missing ids,
timeouts, empty/malformed/stderr-only/ordinary failure, bounds, scope denial, Codex telemetry,
repository integrity, and process cleanup without real credentials or quota.

Continuation state is one versioned record replaced atomically under the box `TMPDIR`. Candidate
native ids are published only after a usable stdout reply. Stderr is diagnostic only. A
failed resume
clears its uncertain id but retains the last complete transcript; the next `--continue` starts that
same successful rung fresh. Only a proven nonzero rate limit advances a ladder. Reply and diagnostic
streams are unlimited by default; an explicit COOP_CONSULT_STREAM_LIMIT caps each independently.
Prompt and transcript state cap independently at 512 KiB.

All built-in consult arms capture native JSON and deliver only decoded answer text. Shared
capture and guarded best-effort append live in `internal/agent/consult_shell.go`; adapters own
the JSON filters. A row is published only after the complete attempt (reply and diagnostics)
is accepted. Claude and Grok may report invocation-local dollars; Antigravity and Codex report
tokens without invented prices. Claude input adds cache writes/reads, Antigravity input adds its
cached reads to fresh input (`antigravityConsultUsage`), and current Grok output includes reasoning. Missing or invalid usage
never invalidates an otherwise usable reply. Delegate diff-report output is unchanged and
delegate calls use the same adapter-owned parser to append one usage row after a successful
attempt. Failed or malformed attempts keep usage unknown, and a nested consult retains its own
separate row rather than being folded into the delegate total.
Unlike consult, delegate decodes while capturing through a live `tee` pipeline. A native parser
that exits on malformed output must leave a reader draining to EOF; otherwise `tee` can lose
later provider bytes before the bounded raw fallback has them. The delegate wrapper drains after
decode failure and then shows the complete raw capture, including when decoding emitted a partial
reply. Valid native JSON still streams decoded text normally.
All-provider parser and generated-wrapper unit tests cover the added usage/cost paths;
the scripted process suite's explicit telemetry scenario currently covers Codex only.

Every capture drains a FIFO and finishes on EOF, which macOS can lose. XNU's `soreceive` calls
`uipc_rcvd` before it sleeps, which can drop the read socket's lock, and afterwards re-checks only
for data. A FIFO's last-writer close (`fifo_close_internal` → `socantrcvmore`) skips the
`UNP_DONTDISCONNECT` wait a socket disconnect honors, so a close landing in that window wakes
nobody and the reader sleeps with no writer left. Reproduced shell-free (`cat` on a FIFO, one
writer: 1 in 24,000 under load) and in the wrapper (3 hangs in 9,600 calls; unreleased, each is a
60 s "failed to capture provider output safely" for a peer that exited 0). `await_capture` re-delivers EOF on every
poll by opening the FIFO read-write and closing it: that open never blocks, and it cannot fake EOF
while a real writer is open. Linux pipes have no such race. The delegate wrapper's FIFO captures
(`internal/preset/wrapper.go`) re-deliver EOF the same way; there the race could hang a macOS
delegate for good. Their wait stays unbounded, so output from a writer outside the provider's process
group still arrives (`TestDelegateWrapperRedeliversALostCaptureEOF`,
`TestDelegateWrapperWaitsForALateCaptureWriter`).

Native fresh/resume feasibility captures on 2026-09-13 qualified Claude 2.1.267 JSON and Grok
1.0.25 streaming-json session flags and field shapes. Antigravity's consult arm reads agy 1.5.24
stream-json (`antigravityConsultText`): the one `result` event's `response`, and the conversation ID
from `init`, kept only after a usable reply.
These narrow captures do not replace the final installed wrapper-in-loop qualification.
Grok lead and consult decoding also retain older separate-reasoning streams: a positive native
total equal to input plus output identifies inclusive output; otherwise its legacy
reasoning addition remains. Optional malformed cost is ignored without losing a terminal
event or valid token usage. No version guessed from the selected model name.
Same-target calls serialize on a private lock. The co:op image uses `flock`, so the kernel releases
ownership after an unclean exit. A custom image without `flock` uses a fail-closed `mkdir` fallback;
after confirming no consult is active, remove its private `.lock.d` directory.

Both wrappers run their arms on `COOP_BOX_PATH`, the PATH `coop-entry` recorded when the box
started, never on the lead's. A lead client prepends its own tool directories to every command it
runs — Codex 0.153 its vendored `codex-path` (holding its own `rg`) and an arg0 helper directory —
and a client that takes the FIRST `rg` on PATH, accepts it only under a trusted system prefix
(`/usr/bin`, `/bin`, `/usr/local/bin`, …) and never looks further loses ripgrep in every consult
and delegate behind a Codex lead. Unset — an
image whose entrypoint is not coop-entry, the scripted fixture — the caller's PATH stands. A test
that runs a wrapper must pin the variable, since a coop box sets it for everything inside:
`internal/consult/main_test.go` unsets it, the delegate harness scrubs `COOP_*`.

Preset role health and usage share a host-created private `<run>.peers.jsonl` ledger.
The loop keeps its descriptor open. A private worker sees only a per-attempt draft in
its own Git store (`COOP_PEER_DRAFT`), seeded with permanent failures for that run.
After the attempt the host checks the seed, run, size and ledger identity before
appending new rows. The worker never needs access to the host runs directory.
Wrappers resolve the Git top level even when launched from a subproject. Quarantine is exact-target and run-scoped, and only a
recorded permanent failure activates it. The empty ledger must therefore decode to an explicit
false: jq 1.6 can exit zero for `jq -e select(...)` over an empty stream, which otherwise makes
every advisor look already quarantined before its first call. `coop_role_quarantined` slurps the
bounded ledger and tests the explicit boolean returned by `any(...)` instead.

The loop names that ledger in `COOP_RUN_ID` only for a box that can consult (peers or a preset) and
only after it created the file. Plain runs and remote sessions get no variable, so its absence means
nothing to record. With it set, a ledger or draft the box cannot use (missing folder, wrong mode, a swapped
path) is reported once per box on stderr, `[codex: usage not recorded: …]`, using a marker in
`TMPDIR`. Usage the provider did not report stays quiet. Before 2026-11-06 only preset boxes got the
variable, so a `--peer` loop recorded no consult at all and no test noticed.

A failed command is read through `coop_client_errors <provider> <stderr> [<stdout>]`: the client's own
error text as the loop's decoders see it — plain stderr lines, bare stdout lines, and the terminal
errors of its well-formed stdout events decoded by the adapter's `<provider>_errors` (jq mirrors of the
Go decoders; input normalized with `jq -cR 'fromjson? | objects'`, since one stray line aborts jq).
A JSON event is never read as text: claude reports a refused login ONLY in its JSON result, and on
failure the consult's diagnostics also hold the raw stream, the agent's reply included.
`coop_login_rejected` applies each adapter's `AuthSignals` to it with `AuthenticationFailure`'s
anchoring; `TestRoleWrappersJudgeRefusedLoginsLikeTheLoop` holds it to the loop's verdict (a malformed
`{` event is the exception: the loop calls that stream malformed first). Permanence then differs by
wrapper: the consult's `coop_failure_permanent` adds the generic broken-invocation phrases over the same
text; the delegate records only exit 126/127 and the refused login. Both hand a permanent failure on. The ledger sits in the worktree, so
the delegate's "nothing changed" snapshot excludes `.agent/runs`: its own failure row, appended before
the comparison, otherwise stopped every in-run fallback as "changed ignored files". Its history
snapshot likewise leaves out another linked worktree's HEAD reflog and checked-out branch: linked
worktrees share refs and reflogs, so another session's commit there used to fail the delegate with
exit 3 (`TestDelegateWrapperIgnoresAnotherWorktreesCommit`).

`make provider-consult-live-e2e COOP_LIVE_TARGETS='antigravity,claude,codex,grok'` is the permissive
upstream ring; `make provider-consult-live-e2e-all` is strict. The clean child directly invokes each
mounted peer role once, so a complete ring starts four peer CLI sessions and zero lead sessions.
Provider tool round-trips may add upstream turns. Each registry-derived edge proves real lead-plus-peer
credential scope and wrapper wiring; the deterministic 12-pair matrix owns every ordering and fallback policy.
All credentials and version probes must pass before admission. Every edge mounts exactly its lead and peer credentials and gets
one hard-deadline session in a writable disposable repo, no retry and a unique marker.
Claude and Codex receive explicit tracked, untracked and ignored write requests. Grok and
Antigravity must retrieve their marker from README.md with the native reader. Grok lacks
write tools and agy plan mode can terminate the whole turn on a denied command.
For every peer, source credentials, complete repository bytes/modes, Git semantic axes,
revocation, CIDs, labels, and per-edge process quiescence are verified. Evidence is one redacted
`COOP_CONSULT_LIVE_SUMMARY` line.

`make provider-delegate-live-e2e-all` reuses that isolated ring in delegate mode. Each wrapper
must create its one exact nonce file, without staging or committing. The verifier checks the full
tree (ignored files and Git metadata included) before semantic Git checks, then removes only the
verified fixture output and proves the original repository is restored. Failures preserve the
output for the enclosing disposable test's lifetime. `COOP_DELEGATE_LIVE_SUMMARY` is separate
evidence from the consult summary; deterministic controls alone are not live proof.

Triage `skipped` as a prerequisite first: `credential_refresh_required` needs trusted-source
renewal before an access-only projection, not necessarily re-login (see
[[sign-in-again-is-actionable]]);
`credential_not_portable` needs an env-backed key; `ring_prerequisite` means another edge was not
ready and no paid call ran. `failed` after `attempted=true` is upstream compatibility or provider
behavior. `repository_changed`, `source_changed`, `cleanup_failed`, and `harness_failed` are local
isolation failures and take precedence. Raw output is intentionally absent; reproduce adapter
syntax and faults in the deterministic fixture instead of retaining a live response.

Successful transport is not completed source review: a peer can return useful advice while
reporting denied source reads or unrun checks. Normal and preset lead guidance requires full
reply/material-diagnostic reading in bounded chunks and preserving unresolved qualifications
in final/state/log. Wrapper fixtures preserve a partial reply at exit0; they do not prove a
native lead carries its caveats through synthesis. No prose-to-verdict parser is involved.

## How a peer gets its prompt

A prompt under 131072 bytes is the CLI's prompt argument, the form proven with real models and
accounts. Linux refuses a longer argument, and the wrapper takes prompts up to 512 KB, so only for
those `run_attempt` writes `$prompt_file` in the attempt's private folder (0700, removed on exit) and
the adapter hands it over (`consultPromptShell`). The scripted fixture refuses a prompt that comes the
other way.

The long forms ran only against a mock: on 2026-12-29 the generated wrapper ran in the clients image
with no network and a mock API inside the container, fresh and resumed. No real model has answered one.

| CLI | Long form | Source of the form | What reaches the model |
| --- | --- | --- | --- |
| claude 2.1.358 | `-p` without a prompt, stdin | probed; its help does not say so | 512 KB whole |
| codex 0.180.0 | `-- -`, stdin | help | 512 KB whole |
| grok 1.0.116 | `--prompt-file` | help | from about 100 KB, only an excerpt: the start, the end, and a note with the path of the whole prompt and the lines to read with `read_file`. `-p` does the same |
| agy 1.6.5 | `--input-format stream-json`, one `{"event":"user","message":{"role":"user","content":…}}` line | the flag is in its help; the message shape was probed from its decoder's errors | the turn is cut at 192000 bytes with no error, and about 4.3 KB of it is agy's own text |

When the claude or agy pin moves, check its probed form again; also check again where grok starts its
excerpt and where agy cuts. `antigravity_prompt_limit` is 180 KB because of that cut. The wrapper checks
it before it starts the peer: a ladder moves on, and a resume is refused with its session kept.

## Changelog

- 2026-12-29 — a prompt Linux refuses as an argument goes over stdin or in a file, with what each CLI
  does with it (task
  2026-12-29-coop-consult-accepts-prompts-its-peers-cannot-be).
- 2026-12-25 — Track private worker drafts and the host ledger across attempts.
- 2026-12-14 — Prove file reads in headless peers with a nonce withheld from their prompts.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: consult usage, stream shape and the live ring
  name antigravity (`antigravityConsultText`, `antigravityConsultUsage`); the rg trap is stated
  without the removed client.
- 2026-11-28 — the delegate's history snapshot leaves out another linked worktree's HEAD reflog and
  checked-out branch (task 2026-11-28-investigate-a-delegate-history-refusal-during-an).
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K4-7; checked with grep).
- 2026-11-06 — the loop, not the preset wiring, passes `COOP_RUN_ID` to every consult box with a
  ledger; an unusable ledger is reported once per box instead of skipped silently.
- 2026-10-17 — link follows the credentials card's rename to sign-in-again-is-actionable.
- 2026-10-16 — the saved-report recorder that read each ring's summary line is gone; each suite
  still emits its own.
- 2026-10-16 — the delegate wrapper's two FIFO captures re-deliver a lost EOF too (its own
  `await_capture`, polling the capture process, still unbounded); before, the race could hang it for
  good.
- 2026-10-15 — explained the intermittent capture failures (gate 2026-10-11, owner batch 2026-10-14):
  macOS can lose a FIFO reader's EOF. Reproduced in the wrapper, the race test and shell-free;
  `await_capture` re-delivers it (`TestConsultWrapperRedeliversALostCaptureEOF`).
- 2026-10-14 — fresh/resume argv checked across scripted consumers; expanded Grok resumed tools
  and dropped Codex resumed model fail the keepers. Source-only wrapper clones retired.
- 2026-09-24 — reverified the shared delegate pipeline against `internal/preset/wrapper.go` and
  all four adapter decoders. A malformed Gemini stream with a later tail reproduced raw reply
  loss; the wrapper now drains after parse failure and uses the full bounded raw fallback.
- 2026-09-22 — strict four-edge delegate mode and exact mutation/denial controls alongside consult;
  schema2 qualification requires both independent summary prefixes
- 2026-09-19 — both wrappers run their arms on `COOP_BOX_PATH` (recorded by coop-entry): a Codex
  lead's vendored `rg` on PATH made every Gemini consult fall back to GrepTool.
- 2026-09-19 — `coop_login_rejected` rendered from AuthSignals over stderr + `<provider>_errors`; parity test
- 2026-09-19 — the delegate hands a permanent failure (126/127, a refused login on stderr) to its next
  rung and quarantines it; its tree snapshot now excludes the run ledger, which had stopped every
  in-loop fallback.
- 2026-09-15 — reused the four adapter-owned structured-output parsers for delegate usage;
  success, failure, diagnostics, and nested-consult tests preserve the existing reply/report
  contract without adding pricing guesses or a separate telemetry layer.
- 2026-09-14 — documented the shared role-health ledger, repository-root resolution, and the
  jq 1.6 empty-stream trap found during a real Frontier run.
- 2026-09-13 — Grok native captures also reproduced a lead-decoder accounting bug:
  preserved older separate-reasoning streams while honoring current inclusive totals
  and provider-reported cost; focused lead/consult fixtures cover both formats.
- 2026-09-13 — extended consult usage to all built-in adapters and optional reported cost;
  documented captured token semantics, best-effort publication and deferred native proof.
  Rechecked credential preflight advice: a refreshable token is not a lost login.
- 2026-09-13 — documented review-evidence carry-through and partial-versus-complete wrapper
  fixtures; rechecked configured output bounds and corrected stale fixed1MiB default prose.
- 2026-08-25 - source path moved from `internal/fusion` to `internal/consult`; wrapper contract unchanged
- 2026-07-15 - created with the complete deterministic matrix and isolated four-edge live ring
- 2026-10-05 — the README's detail moved to docs/agents.md (task 2026-10-05-rewrite-the-readme-and-markdown-docs-in-the-webs); sources follow it.
