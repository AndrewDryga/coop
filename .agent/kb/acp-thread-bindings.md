---
name: acp-thread-bindings
description: an editor thread's native session moves with every provider/account switch; the binding is persisted per thread so a fresh coop acp reopens the transcript the conversation actually continued on
subsystem: acp
sources: [internal/acpproxy/thread_tail.go, internal/acpproxy/bindings.go, internal/acpproxy/proxy.go, internal/acpctl/bindings.go, internal/acpctl/control.go, internal/cli/acp_cmd.go, internal/cli/session_tasks.go, internal/box/history.go, internal/box/native_home.go, internal/agent/antigravity.go, internal/acpproxy/e2e_test.go, gui/src/acp.rs, gui/src/ui.rs]
updated: 2026-12-26
---

The editor knows a thread by one stable session id for its whole life. The box does not: every
provider or account switch re-creates the session on the new box under a fresh native id (a claude
transcript, a codex rollout, …), so a thread that switched N times is N+1 disjoint transcripts, and
only the newest one is where the conversation continues. In-process the proxy tracks that in
`proxy.sessions[editorID].adapterID` and remaps ids both ways (`internal/acpproxy/proxy.go`, `sess`).
The SIGHUP re-exec snapshot carries it across a binary swap — and nothing else did: a normal exit
forgot every binding, so the editor's next `session/load` carried the editor id to whatever provider
was active and replayed the stub written before the first switch (2026-09-12: a day of turns hidden
behind one "session limit" message).

`acpproxy.BindingStore` (`internal/acpproxy/bindings.go`) closes that gap. `bindSessionLocked` queues
a Save on every successful bind — session/new, session/load, a replay rebinding — and
`deleteSessionLocked` a Forget; `flushBindings` writes after `p.mu` is released. On an editor
`session/load|resume` the proxy resolves the id BEFORE the lock (`forwardClientControlled`). Bound to
the active provider: the load is forwarded under the native id and the reverse map is installed
provisionally, because the adapter streams the replayed history before the load result that commits
the binding; a failed load removes it. Bound to another provider: `Hooks.SelectProvider` selects it
like the Provider dropdown (`Control.SelectProvider`, `internal/acpctl/control.go`), the load is held
in `restartHeld`, and `releaseRestartHeld` re-forwards loads unconditionally once the new box is
published — the second pass resolves on the now-active provider. A store miss is byte-identical to
the pre-binding behaviour.

A binding can exist before the provider writes a transcript. On `session/load`, Codex reports an
unprompted thread as JSON-RPC -32603 with `data.details` naming the missing rollout's native ID.
That same code also covers storage and other internal failures. Antigravity answers
`Session not found: <id>` with the native ID (`antigravityAgent.ACPMissingTranscript`). The proxy
checks the provider-specific detail and the load binding. A match follows the existing resource-not-found recovery path.
The fresh session receives the current child's shared tools, including if that child is replaced
during recovery. The editor keeps its ID across the rebind.

For an unknown editor ID, standard resource-not-found (-32002) still recovers legacy threads.
Codex can now take this path too. The live test requires a fresh, distinct native ID stored for
that editor ID on the same provider. The load reply must set `_meta.coop.recreated` and omit
`sessionId`, so the editor can restore its history without switching threads.
An unbound internal error (-32603) must reach the editor with the original native ID.

The store is `acpctl.ThreadBindings` (`internal/acpctl/bindings.go`): one 0600 JSON file per thread
under `<ConfigDir>/acp-threads/<repository key>/bindings/` — inside the private config tree no box
mounts — named by a SHA-256 of the editor id (the adapter mints that id inside the box; it is never a
host path), written with `config.WriteFileAtomic`, validated on read (single-line tokens, size cap,
editor id must match), pruned after 90 days at open (past every adapter's own transcript retention).
Wired once in `cmdACPSupervise` (`internal/cli/acp_cmd.go`). `box.ACPThreadBindingsDir` creates the folder. Pre-v11 bindings stay flat in
`<ConfigDir>/acp-threads/`, unread: nothing imports them, so a thread from before v11 reopens by
editor id only.

A binding also names the supervisor that last saved it, in two optional fields (`supervisor_pid`,
`supervisor_start`). The store reads a Lookup followed by a Save of the same thread as that thread
reopened in this process, since the proxy looks a binding up only for an editor's
`session/load|resume` (`TestProxyLooksABindingUpOnlyToReopenAThread` pins that). If the binding named
another supervisor, the store reports it, and the session moves that supervisor's task claims to
itself when it is gone ([[task-authority-model]]). Save takes the remembered supervisor before it
rewrites the record: a second load of the same thread that looks the record up after the rewrite
finds this supervisor's name and drops what the first load remembered, which used to lose the
report. The same supervisor is reported once for each of its threads reopened here, so the receiver
keeps one waiter per supervisor. A new Lookup caller in the proxy would widen the trigger. A binding
without the fields loads as before and reports nothing. A `SIGHUP` reload keeps the PID and starts
a new store, so a thread saved before it names the reloaded process and reports nobody afterwards.

The load answer can name the native id (real Claude does), so nothing keyed by editor id may read a session id
from it: a reopened thread's start message once came twice this way ([[acp-carry-echo]]).

A replay after a restart loads a thread only if the thread is `turned`; otherwise it re-creates the
thread with `session/new` and rebinds it to the fresh native id. `turned` is set on a successful
prompt answer, on a successful load, and also when an in-flight prompt streams turn output that
reaches the editor (`markTurnStartedLocked`): an agent message or thought chunk, a tool call or its
update, or a plan, the same kinds `acpctl` treats as turn output. That last case matters because
first turns are often the long ones. On 2026-11-30 a box died nine minutes into a thread's first
turn. The replay re-created the thread, the binding moved to the empty session, and the editor
reopened a blank thread, although the Codex rollout was intact. Output that `ToEditor` holds back,
such as a rate-limit notice that `chunkGate` drops, does not count, and neither do settings or
metadata updates such as a command list. So a first turn that only hit a limit is still re-created
fresh on the next account before its prompt is resent, and a closed thread whose first prompt failed
silently still reopens on a fresh session.

Not covered: stitching the earlier transcripts into the reopened thread. co:op only guarantees the
NEWEST native session comes back; the older fragments stay on disk under their own ids.

For a v4 isolated fork, `LegacyACPThreads` prepares earlier editor homes before the first cold
load. `ImportFork` accepts a provider and adapter ID only from that generation's host receipt.
It checks the source filename, preserves newer mappings and writes a completion marker per
provider under binding custody. Forgetting a thread after that point survives restart. A
provider whose home cannot be copied can retry independently of those already complete.

The desktop keeps its own visible transcript alongside the provider binding.
The dispatch receipt records a message that may have gone out. The first visible
reply clears that uncertainty and starts a partial transcript. Later pieces share
a trailing save at most 750 ms apart under normal I/O. Quit flushes active replies
and waits up to five seconds for pending saves. Reopening a partial conversation
keeps the visible text and marks unfinished steps interrupted. No prompt is
replayed just because the app reopened.

The desktop resends saved history when a load result says the supervisor created a new session.
`reserveHostFields` strips `result._meta.coop.recreated` from incoming adapter lines before the proxy
stores or forwards them. Only `finishReload` can set it after binding the replacement session.
Normal adapter metadata, ordinary text and permission questions keep their existing paths.

## Changelog
- 2026-12-26 — Verified the recovery signal and binding for a missing Codex thread.
- 2026-12-25 — reserved the history recovery flag alongside host notice IDs.

- 2026-12-25 — Documented desktop transcript checkpoints and interrupted turns.

- 2026-12-23 — checked v4 provider receipts and binding replay across deletion and restart.
- 2026-12-21 — a load answered with a fresh session now carries `_meta.coop.recreated: true` in its
  result (`recreatedMeta` in `internal/acpproxy/proxy.go`). A fresh `coop acp` cannot tell an
  unprompted thread from one whose transcript was lost (Antigravity after an app restart), so the
  client decides: the desktop app (`recreated` in `gui/src/acp.rs`) then sends its own copy of the
  conversation with the next message. Zed ignores the field.
- 2026-12-14 — Check the persisted native ID after legacy thread recovery on live adapters.
- 2026-12-05 — Gemini CLI replaced by Antigravity CLI: its missing-session answer is
  `Session not found: <id>`.
- 2026-11-30 — a first turn that streamed turn output to the editor makes its thread reloadable, so a box that dies mid-turn no longer rebinds the thread to an empty session; `TestProxyReplayKeepsAFirstTurnThatStarted`.
- 2026-11-28 — Save takes the remembered supervisor before it rewrites the record, so a thread loaded twice at once cannot lose its report; the receiver keeps one waiter per supervisor.
- 2026-11-28 — a binding names the supervisor that saved it, and a reopened thread reports the one it moved from, so the session's task claims follow it.
- 2026-11-26 — traced an unprompted Claude-to-Codex switch across two Zed connections and verified cold and same-process reopen paths.
- 2026-11-04 — removed the pre-v11 binding import (`Migrate`, `LegacyThreadBindings`,
  `MigrateACPThreadBindings`) and the `.forgotten` tombstones that only guarded it; Forget now just
  removes the file.
- 2026-11-04 — a real reopen answered with a sessionId, which started a second start message.
- 2026-10-15 — corrected the store path to the v11 per-repository folder and recorded the stamped
  pre-v11 migration; checked against bindings.go, acp_cmd.go and box/native_history.go.
- 2026-09-23 — made the serialized size contract deterministic: the 8 KiB read cap admits long
  adapter-minted editor IDs plus JSON/timestamp overhead, while Save refuses any record over that
  exact cap instead of writing a file Lookup can never read.
- 2026-09-12 — created with the cold-load resolution, the provider hold, and the file store; verified
  against `TestProxyColdLoad*`, `TestProxyBindingsFollowNewAndDelete`, `TestThreadBindings*`

## Where Antigravity keeps a session (2026-12-21)

Measured with one real turn on a scratch project: agy writes a session into the ACP home on the host,
`<config>/agents/antigravity/acp-homes/<project key>/home/antigravity-cli/` (`conversations/<id>.db`,
`brain/<id>/.system_generated/logs/transcript.jsonl`, `annotations/<id>.pbtxt`,
`conversation_summaries.db`). A finished turn therefore survives a box stop and a new `coop acp`:
`session/load` answered with success and replayed the answer. A load that finds no session is not a
lost home. Unproven suspects for that case: the session was stopped during its first turn, before agy
wrote it, or its id came from a holding box.

