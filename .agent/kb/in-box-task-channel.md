---
name: in-box-task-channel
description: a loop work box or an interactive agent box reaches its task queue through a coop-owned MCP server over a helper-container unix socket, never a host-created one and never HTTP
subsystem: box
sources: [internal/box/session_tasks.go, internal/tasks/session_completion.go, internal/cli/session_checkout.go, internal/box/session_workspace.go, internal/tasks/session_outputs.go, internal/taskmcp/session_outputs.go, internal/box/task_workspace.go, internal/tasks/outputs.go, internal/box/ssh_channel.go, internal/box/ssh_access.go, internal/box/authority_mounts.go, internal/box/composecheck.go, internal/networkgateway/ssh_agent_relay.go, .github/workflows/task-channel.yml, internal/taskmcp/taskmcp.go, internal/taskmcp/tools.go, internal/taskchannel/mux.go, internal/taskchannel/mux.js, internal/runtime/runtime.go, internal/runtime/docker.go, internal/box/taskchannel.go, internal/box/open_broker.go, internal/box/run.go, internal/box/filtered_mounts.go, internal/mcp/mcp.go, internal/loop/prompts.go, internal/cli/doctor.go, internal/tasks/lease.go, internal/tasks/channel.go, internal/tasks/decisions.go, internal/tasks/decision_answers.go, internal/tasks/completion_record.go, internal/tasks/pin.go, internal/tasks/dir.go, internal/tasks/clutter.go, internal/tasks/cmd.go, internal/tasks/template.go, internal/tasks/proposal.go, internal/tasks/projection.go, internal/loop/loop.go, internal/loop/review.go, internal/box/taskchannel_live_test.go, Makefile, internal/tasks/audit.go, internal/tasks/wait.go, internal/tasks/session_claim.go, internal/cli/session_tasks.go, internal/cli/commands.go, internal/cli/acp_cmd.go, internal/cli/boxsweep.go, internal/box/sweep.go, internal/loop/iteration.go, internal/box/supervisor/main.go]
updated: 2026-12-28
---

A loop work box is told to change task state through the `coop-tasks` MCP server (eleven tools:
`tasks_list/get/update_state/append_log/set_subtasks/complete/block/wait/set_waits_on/propose` and
`secrets_request`, which only notes for the person that the work needs a listed secret; see
`project-secrets.md`), not by moving folders
or writing outbox JSON — its prompt says so (internal/loop/prompts.go).
Built-in loop workers get a filtered, read-only copy of each queue. The host
refreshes live notes after channel calls. `tasks_get` remains authoritative.
When an assigned task moves, the host publishes the terminal copy, then
removes the old notes. Keep the private output mountpoints at their original
paths until teardown. Docker Desktop can otherwise leave a deletion restriction
on the moved folders. A directory without `task.md` is not a queue entry.
A guest can briefly cache the old name even after the host has replied.
Never infer ownership from a visible directory. The live test checks both
sides of the move and read-only notes while the view catches up.
Apple Container can also cache a missing output link just after a claim.
Wait for the claimed task's own three writable output folders while checking
that its note stays read-only. A refresh warning means the host could not
install the view. Waiting on that warning is unsafe. Read the task again.
The three writable mounts are private to one launch and one leased folder.
An interactive terminal or editor uses the same filtered view. Its single
writable bind at `/coop/task-outputs` receives one folder per claim, including
claims the supervisor adopts. The host creates links in the read-only view.
Each save takes the lease and owner locks briefly and checks the exact claim,
task and draft. Keep the draft through temporary contention. Publish evidence
before a host handoff. A release and reclaim must never reuse the old slot.
Custom commands and outside writers still require the host's post-exit checks. An unowned move
to done goes back to `10_in_progress/` (`rejectUnownedCompletions`).

The loop keeps open handles to its queue and task until it releases its lease.
The task tools check the live name and the pin for the current call against
those handles, including the second lookup after checking a commit. Moving
the same folder to another state works. Replacing it requires a new assignment.
The host checks again after the box exits and when recording completion.

The worker closes writers before the channel publishes its output changes
on complete, block or wait. On ordinary exit the host saves after teardown.
A moved assignment seals import. Changed files are checked against their
launch versions and the lease, including after staging. Conflicts keep the
private draft. A crash leaves recovery to `runfiles.RescueDrafts`.
Scratch that exceeds projection limits can be discarded on completion.
`TestTaskChannelPrivateHandoff` uses production mounts and successive
owners on a disposable queue. A retired worker keeps its open writes privately.
If an editor replaces the same artifact before publication, the next worker
reads the host version. The conflicting draft stays available for recovery.
Replacement exchanges the staged file with the host entry and validates the
version actually displaced. Deletion parks it first. The channel rechecks the
assignment and the displaced file's identity and times before cleanup. A second
host edit during recovery keeps the previous entry under its staging name.
Keep completion audits and departure tracking for other writers.

**Interactive sessions get the same server, with nothing assigned.** An editor's `coop acp` inner
child and a `coop <agent>` box in a plain checkout whose project has a task queue set `TaskTools`
from `sessionTaskTools` (internal/cli/session_tasks.go). `Authority.Session` names the host process
the session's claims bind to: the ACP supervisor (the inner child's parent under
`COOP_ACP_SUPERVISOR`; its start token survives the exec a reload does, so claims outlive provider
switches, refreshes and child restarts) or the `coop <agent>` process. Fork sessions, controller
jobs, sign-in, `coop run -- <cmd>` and `coop shell` get nothing. A session server adds `tasks_claim`,
`tasks_unblock` and `tasks_release` and drops the loop-only `tasks_wait` — a loop box lists exactly the ten,
doctor's contract — and its initialize instructions say the coop CLI is absent and these tools are
how task state changes; the box briefing gains a `# Tasks` note whenever a box serves task tools.

- One rule for every box, loop or session (`boxClaimRefusal` in internal/tasks/session_claim.go): a
  box changes, claims or releases only a task that is unclaimed, its own session's, or claimed by a
  process that provably stopped. A fork assignment, a person's claim and any other live claim
  refuse it, so `coop tasks claim --force` at a terminal stops a session at once; the session it
  displaced is told who holds the task now, in the CLI's words (`takenOver`). A loop box owns no
  claim, so every live claim keeps it off. `underLease` checks before the per-call lease and
  again once it holds it, and complete and block judge the claim under the locks they take
  (`CompleteBoxTask`, `BlockBoxTask`): a session claim needs that same lease authority, so a claim
  that lands after the first check still wins. Host `coop tasks claim` takes no flock, so a host
  claim racing a box write is the one window left.
- `tasks.ClaimSessionTask` holds the lease-authority flock and the owner lock, moves todo → in
  progress FIRST and writes the human-claim record second: a crash leaves an unclaimed in-progress
  task the loop resumes, never a todo task held by a claim nothing releases. It also refuses
  blocked and done tasks, a leased task, a todo task before its `not_before` time (the refusal
  names the time, and `tasks_list` carries it as `not_before`), and a task halfway through a
  person's unblock (an `UnblockPending` audit record, on which no lease could start).
  `tasks_list`/`tasks_get` show a session who holds each live task (`claim`: `yours` or the
  owner's label).
- The host passes the leased queue and ID together. Every lookup of the assignment,
  including the second lookup during completion, checks both. The host retires the server
  under the tool mutex after the last correction and before auditing or releasing the lease.
- A loop box changes only its assigned task (`assignedOnlyRefusal` in internal/taskmcp/tools.go):
  `tasks_update_state` (needs_host included), `tasks_append_log`, `tasks_set_subtasks`,
  `tasks_complete` and `tasks_block` refuse every other task before any lease or claim is read, in
  one line naming the assigned task. Before this a worker could close or park an unclaimed task it
  was never given, with the host's receipt and no commit. `tasks_list/get/propose/set_waits_on` and
  `secrets_request` are unchanged, and so is a session, which has no assignment. In a loop box the
  write lease on another task is now reached only through `tasks_set_waits_on`, which is what the
  doctor probe and the live test use to see the "held by another live process" refusal.
- Who answered a decision is a host record, not the file (internal/tasks/decision_answers.go): a box
  can write a `**Resolution:**` line. `recordAnswer` notes each answer co:op saves in
  `<key>.answers.json` in the lease registry, as a digest of the question's section without its
  Resolution line or block plus a digest of the answer, with the source `host` (coop tasks unblock,
  decisions -i) or `session` (`tasks_unblock`, with the session's label). `SourcedTaskDecisions`
  compares the file with it; an answer, question or context changed since reads as the file's own.
  `decisionResumePrompt` (internal/loop/prompts.go) says "The human" only for `host`, "relayed" for
  `session`, and quotes a file-only answer between `UNTRUSTED DECISION ANSWER` markers. Preflight
  still unblocks a file-only answer (a hand edit must keep working) and prints one line for it.
  `syncForkDecision` copies the record to the fork's projection queue, where the fork's loop reads.
  The record belongs to one stay in `50_blocked/`: `noteTaskMove` drops it on a move into blocked and
  marks it `Returned` on a move out, and a record already `Returned` when the task leaves blocked is
  dropped, which covers a folder a box moved back by hand. `coop tasks unblock <id>` with no answer
  is the person's confirmation (`confirmFileAnswers`): it records the file's answers as `host` and
  prints each, for a blocked, todo or in-progress task; preflight records nothing. The digests are
  of the file as written and re-parsed. An unreadable or other-version record reads as none, and
  preflight prints one line. Quoted answers get a per-prompt random marker suffix and lose control,
  separator and format characters (`quotedDecisionText`).
- `tasks_unblock` records the user's one-line answer to one question of decision.md (the optional
  `question` number, else the first open one) and returns the task to Todo once every question is
  answered; until then the result lists the open ones. A retry naming the question that already holds
  the answer changes nothing. Without a number, an answer some question already holds is refused
  while a question is open (`repeatedAnswer`, shared with `coop tasks unblock`), so it never lands
  on the next open question; with none open it is a retry.
  It shares the ordinary unblock operation with preflight, holding the lease authority and owner
  lock while it checks the task and moves it. Fork decisions, audit reopenings and committed
  blocks require the host CLI, which can resume the fork or authorize closing over a prior commit.
- The loop re-reads a candidate's claim once it holds the lease (`releaseClaimedLease` in
  internal/tasks/audit.go; `beforeCandidateLease` is the test seam into that window), so a claim
  that lands while the loop is choosing wins. An owner record the loop cannot read is skipped with
  a warning instead of stopping every loop start — a box could otherwise break the loop by
  damaging the identity of a task it claimed.
- In a private interactive checkout, `tasks_complete` saves the task identity, claim
  and current commit outside the mount. The session's
  `tasks_get` and `tasks_list` show `completion_pending: true` for saved
  requests on live tasks, even across a provider switch. The task stays open
  until publication, including any required `coop approve` decision. The publisher
  checks the installed history, the same claim and the checklist before closing.
  Later notes and screenshots do not matter. A decline discards the request.
  A request that cannot apply is kept with its reason (`UnfinishedTask`).
  Retry after interruption uses each task's receipt, including when the original
  process has exited. Reopening the checkout keeps submitted output slots sealed.
- A session claim ends with its process: the queue shows the owner stopped and
  `coop loop --preflight` releases it. There is no per-session claim limit — a box can already
  hand-move the whole queue.

A write to a done task that is not the iteration's assigned one is refused (`underLease`): its
per-call lease would clear the completion receipt, and the loop's completion audit would then read
the task as an unowned completion and reopen it.

**A killed run's channel volume is removed by name or swept.** A run closes its channel on the way
out, but a killed one leaves the volume, while its helper exits with its client on stdin EOF. A
replaced ACP child can be killed even after the grace period for Apple and filtered children.
The editor supervisor names each child's volume (`COOP_ACP_TASK_CHANNEL`, checked by `box.ValidTaskChannelVolume`,
`RunSpec.TaskChannelVolume`) and removes it by that name once the child is gone, off the switch
path and retrying while the helper still mounts it (`removeACPTaskChannel`) — on any runtime,
Apple's included. The supervisor waits for those removals before its final reap and before a
reload's exec, either of which would otherwise end one mid-retry. For the rest — a closed terminal, a SIGKILLed loop — the volume is labeled
`coop.host` with the run's supervisor label, the box's own, and `box.ReapOrphanChannels`
removes this workspace's volumes (task and SSH channels alike) whose supervisor is provably dead: in the orphan sweep (loop,
fork, build) and in the ACP supervisor's start and exit reaps. A volume still mounted is refused
and left for a later sweep, and an unlabeled one is never touched; Apple's runtime has no label
inspection, so there the sweep does nothing. A channel that cannot start fails the launch, in an
editor as any child startup failure does (the proxy's respawn limit, the cause in the agent log); a
session whose tools cannot be set up (a bad `COOP_TASKS`, an unreadable claimant) starts without
them and warns.

**The helper names its box with `coop.serves=<execution id>`.** The helper container
(`coop-tasks-<id>`, `coop=task-channel`) starts right after `box.Run` records the box's execution,
so it carries the ID the box carries as `coop.execution` (`LabelServes`; absent for a box with no
execution record). It is a key of its own on purpose: `RemoveByLabel` and `AgentContainerByLabel`
act on `coop.execution` and `coop.network.run`, and would then match the helper as the box. No
cleanup reads `coop.serves`.

Filtered local ACP and loop boxes with task tools, a stock client image and no SSH channel
register the execution before starting the task socket alongside the filesystem and gateway
helpers. Handshake-only sessions skip early startup.
The socket uses the bound Docker endpoint. The host rejects task connections until setup
reaches the ordinary channel start and checks that the helper and serving loop are alive.
Project images, forks and other launches keep the later start.

Helper stdout is a caller-owned os.Pipe, not Cmd.StdoutPipe: background Cmd.Wait may reap before
the caller reads the final frames and must not close that reader. The parent closes its write
duplicate immediately after Start so the child's exit produces real EOF. Task-channel teardown
closes the reader after its bounded serving join; abnormal transport errors still fail cleanup.
The open MCP broker owns only one readiness line and closes/joins that reader on every outcome.

**Transport is a helper-container unix socket, decided by a spike (`internal/box/run.go` comments,
the task's decision.md).** A socket created ON THE HOST and bind-mounted into the box does NOT work
on OrbStack: the inode crosses the VM boundary (it `ls` as `srwxrwxrwx`) but `connect()` is refused —
the endpoint doesn't cross. HTTP is out too: a box runs `--network none` unless `egress: open`, and
there is no `host.docker.internal`. So the listener runs where the box's kernel is:

- `internal/box/taskchannel.go` creates a run-private NAMED VOLUME and starts a HELPER container from
  the box's own image (`--network none`, `--user root` inside its own namespace, `--cap-drop ALL`),
  running Node with the embedded script as one argument (`internal/taskchannel/mux.js`). It listens on `/coop/tasks/mcp.sock`
  on the volume. The Docker relay has a read-only root, 16 MiB for /tmp, a 512 MiB memory
  ceiling and a 64 PID limit. Docker logging and the image health check are off. The attached
  stream carries private messages and the host still collects the bounded diagnostic tail.
  A socket created by a LIVE container on a shared named volume IS connectable from
  another container mounting that volume — the transport rests on that fact.
- The box mounts the same volume READ-ONLY at `/coop/tasks` and its MCP clients connect with
  `socat STDIO UNIX-CONNECT:/coop/tasks/mcp.sock` (socat ships in the image). Read-only is fine:
  `connect()` needs write permission on the socket inode (the helper `chmod 0666`s it), not on the mount.
- The helper is a MULTIPLEXER, not a raw `socat` listener: the MCP snapshot fans out to EVERY agent
  in the box (lead + consult peers + preset roles), so several clients connect at once. `mux.js`
  tags each connection and carries them all over the helper's single stdio; `internal/taskchannel`
  (`ServeWithGate`) demultiplexes on the host and hands each connection to `taskmcp.Server.Serve`. It runs
  `net.createServer({allowHalfOpen:true})` so a client that half-closes its write side still receives
  its reply.
- The helper lives in its OWN pid namespace, so the box supervisor's descendant drain
  (`procFS.drain` in `internal/box/supervisor/main.go`) never counts it as agent background work — the reason a `docker exec`
  helper INTO the box was rejected.

Under `egress: filtered` the box's volume mount is validated by `filtered_mounts.go`. The
run-private channel volume is exempt from that host-path exposure check (`filteredExecution.taskVolume`):
it is coop-created this run, holds only its sockets, is mounted read-only, and its backing mountpoint
lives inside the daemon VM — not a host path an agent could redirect — so it is trusted like the
run's generated files. Any OTHER named volume still goes through daemon exposure inspection.

`mcp.BindTaskTools` (beside `BindControllerTools`) merges the `coop-tasks` stdio server into the
validated snapshot BEFORE the per-run artifact is written (in `runWithCompositionArtifacts`,
internal/box/run.go), so all four provider projections carry it unchanged (see
[[mcp-authority-projection]]). No bearer token: the socket is mounted only into this run's box, so
the mount is the authority, not a secret.

`tasks_get` labels `files_source` separately from the files. Worker prompts and MCP initialization
explain that checkout text cannot authorize publication or expand the assignment. This is a
provenance label. Host lease checks and approval records still determine what a call can do.

**Authority is explicit, never ambient.** The host constructs `taskmcp.Authority`. In a loop
the lease in `internal/loop/loop.go` binds `AssignedRoot` and `Assigned`. The server permits reads
across the named queues. Only the assigned task can receive state, log, checklist, completion
or block updates. Ordering another task with `tasks_set_waits_on` needs a separate lease. An
interactive session follows its own claim rules. A competing lease returns "held by another live
process". The live test in `internal/box/taskchannel_live_test.go` checks both refusals, worker
progress and host cleanup. The assigned task runs under the iteration's existing lease.
`tasks_complete` refuses a blocked task,
the box's own included, as `coop tasks claim` does. The user's answer returns it to work through
the host CLI or the interactive session's `tasks_unblock`. `tasks_block` writes through
`tasks.AddDecision`, as `coop tasks block` does: on a task with an open question it appends its
question as another `# Decision:` section without changing the bytes before it (the same question
again is a no-op); a decision the human answered in full goes into log.md first and the new
question replaces it, and the result tells the agent it had been answered. Every reader parses
decision.md through `parseDecisions` (internal/tasks/decisions.go). In a fork, `tasks_propose` writes the
validated proposal into `Authority.ProposalOutbox` (the same file `tasks.ImportForkProposals` reads at
merge). The assigned worker sees a separate read-only view of this sibling folder.
After a successful write the server refreshes only that JSON file. A failed refresh reports
the saved proposal so the worker does not submit it twice. In a plain loop it creates the `00_todo/`/`xx_backlog/` folder directly. An optional
`not_before` (kind task only, a time still ahead) becomes the task.md line `coop tasks add
--not-before` writes, on both paths; the import takes a time that passed meanwhile. Forks reach this same
`box.Run` plumbing — `internal/loop/iteration.go` builds one RunSpec for plain and fork iterations.

**Every queue is walked to from the workspace the box mounts.** The box can replace any folder
inside its mount while the tools run, and a queue found by name follows a folder swapped for a link
(`.agent`, a subproject, a fork's assignment folder or one above it, a state folder) into another
project. `Authority.Workspace` names that mount (the repository, or the fork workspace), the one
folder the box cannot replace, and `New` refuses a queue root or outbox outside it. The walk is
`tasks.openRootBelow`: `os.OpenRoot(workspace)`, then `openRealSubroot` opens each folder from its
parent and refuses one that is a link. Two kinds of use follow:

- Through the walk's handle: `tasks_get` (`ReadTaskFiles`), the fork outbox (`WriteForkProposal`)
  and plain proposals. `CreateDraftTask` walks with `ensureRealSubroot`, which also makes a missing
  queue, then `createTaskFolderIn` refuses a linked state folder or a README.md that is a symbolic
  link, writes the new files `O_EXCL` through the handle, and removes what it wrote if a write
  fails. A hard-linked README.md is read: the template is only read, and a box can hard-link only
  files in its own mount. `coop tasks add` shares that creator; the fork proposal import shares the
  README reader (`readTaskTemplate`) and publishes through handles too (`publishProposalTask`): it
  stages the files in a fresh real folder under `.coop-proposal-staging` and moves it into its state
  folder with `renameFolderBetween`, a `renameat` between the two folders' own handles.
- Through the call's pin: every tool call first pins the workspace and each queue root in it
  (`tasks.PinQueues`, from `Server.call`), opened from the workspace through real folders only; a
  call that starts while one of them is a link is refused. Until the call ends, every task read and
  write in the process that names a path inside a pin opens it through that handle (`openPinned`):
  the tree reader (`readTaskTreeOnce` lists state folders from one queue handle), every metadata
  writer (`OpenTaskMetadataRoot`), moves (`MoveTaskDir`, a `renameat` between the state folders'
  own handles), deletions, completion receipts and fingerprints (`lstatTaskPath`, the walk through
  the task folder's handle), and the lease key and queue identity (`pinnedCanonical`, the
  workspace's real path plus the link-free rest). A folder the box swaps after the pin therefore
  redirects nothing; `TestToolsStayInThePinnedQueueWhileFoldersAreSwapped` swaps `.agent`, the
  queue root and a state folder in a loop during 900 calls. A queue missing at the pin is reached
  through the workspace pin, so it reads as empty and a task created in it is still found. Host
  commands use the same helpers without a pin: they open the queue root by name, a real folder and
  not a link (`openRealRoot`), and everything below it through handles, and `coop tasks block`
  creates its decision.md template `O_EXCL|O_NOFOLLOW`. Every walk opens a folder
  `O_DIRECTORY|O_NONBLOCK` first and makes the root from that descriptor (`openSubrootNoWait`), since
  `os.Root.OpenRoot` waits on a FIFO a box swaps in after the folder was checked.

The loop runs the same `ReadTaskTreeBelow` at startup, so a linked subproject stops it there.
A tool that names one task finds it with `tasks.FindTaskByID`: the same folder check, then
`exactTask`, which opens only `<root>/<state>/<id>` in each state and lists the names in the task's
state folder, still refuses an id in two states, and refuses an id that the state folder does not
list as typed (another letter case, or another Unicode form of the name). macOS
opens a folder by any case of its name, and the lease, claim and receipt records are keyed by the
ID as typed, so before that check a box that named `THEIRS` wrote past another process's lease on
`theirs`, and its `tasks_block` renamed the folder to `THEIRS`. `locate` refuses an id found in two
queues. The
completion bulk note measures from the workspace with its own `openat(O_NOFOLLOW|O_NONBLOCK)` walk.

Assigned completion also gets early host feedback: the loop supplies an immutable callback tied
to that iteration's base and audit authority. `tasks_complete` invokes it before the done move;
a refused binding leaves the task untouched and the agent can repair it in the same session.
The complete post-exit ref/lease/raw-history audit remains authoritative. Standalone diagnostic
servers have no iteration to bind and omit the callback. This does not expose a new tool or let
provider input choose a validation policy.

Every official completion path also requires a nonempty, fully checked current checklist.
Assigned MCP rereads it after binding validation; the host finalizer checks again after exit.
An empty/open checklist refuses without clearing existing completion authority or scratch;
the refusal names up to five open items (`tasks.IncompleteChecklistError`).
No task tool can force completion. The host's `coop tasks done --force` needs a terminal, and
it leaves a log.md note.
Fork identity validation still permits an unfinished done projection so crash recovery can
reopen it; captured completion acceptance, publication, and landing enforce the prerequisite.
This checks task structure, not whether the agent actually ran a claimed verification.
`tasks_complete` also requires `unrun_checks`, the worker's own list of required checks that did
not run after its final edits: `[]` completes, and any entry refuses after the checklist check and
before binding validation, pointing at `tasks_block`. An omitted list is a missing field and null is
refused, so neither reads as "every check ran". It is a report, not proof.
Completion also refuses co:op's scaffold in the record: state.md's Done so far or Traps still
holding the template's `<…>` text (`tasks.StateTemplateFields`), or a log.md with no entry past
the template and co:op's own notes (`tasks.LogHasEntry`; a new host note's opening words go in
`coopLogNotes`). A no-change outcome needs no entry first, since its closure writes one.
`tasks_update_state` refuses a complete status with such a field, and `coop tasks lint` names done
tasks whose state.md does. Lint skips empty logs: the archive held 170 from before the refusal,
which would bury findings someone can act on. The host's `coop tasks done` refuses the same
state.md fields, through the same check and words (`tasks.StateTemplateText`), so a task a person
or an outside agent completes cannot reach the archive that way either; `--from-fork` is exempt,
since a fork keeps its notes in its own copy of the task. It does not demand a log.md entry.

Tool input omissions are classified centrally from the same ordered required fields
advertised by tools/list. Every missing top-level field is reported together, with its static
description; submitted prose is never included in this repair. State updates replace
all four fields on every call, including literal "none"/"—" when appropriate.
Present null, empty, unsafe or overlong values still reach strict field validation.
Text bounds and descriptions share the tasks package's UTF-8 byte limits: JSON Schema
maxLength would count characters, so it cannot express those limits. The MCP decoder
rejects invalid raw UTF-8 before encoding/json can replace it and hide it from validation.
Optional fields default only when omitted: explicit null is refused, including checklist
done booleans. A fork proposal also checks its serialized JSON size before publication so
a successful write fits the importer's file bound, even when JSON escaping expands text.

`tasks_list` accepts an optional literal, case-insensitive `query` over ID/title,
combined with `state`, using only QueueRoots and their existing ordering. Query
input is validated before trimming (nonempty, control-free UTF-8, at most 256 bytes).
Searched calls return a complete prefix of at most 20 summaries and 64 KiB of serialized
MCP result, with matched/returned counts and explicit truncation/narrow-query guidance.
If any matching summary cannot fit on its own, the tool refuses with its ID for `tasks_get`;
titles are never silently shortened. Without a query, `state: done` returns the tasks finished
last, newest first across the queues, within the same two bounds and with the same counts; a summary
too big for any answer is left out and counted there, not refused. The other lists are unbounded.
Without a state the list holds the open tasks, and the finished ones only as a count (`done`) with a
`hint`, because an archive of thousands filled an agent's context. A search with no state still
covers finished tasks. A queue that cannot be read is left out and named in `unreadable_queues`, so
one damaged member of a monorepo hides only its own tasks; with no readable queue the call is
refused. The fork proposal outbox and backlog are never searched.

`tasks_get` returns a `log.md` over 32 KiB as its newest part, from the start of a line, and says in
`log_omitted` how many bytes it left out and the file that holds them (`newestLog`). The part never
begins inside a `BEGIN/END UNTRUSTED REVIEW EVIDENCE` block: without its first marker, review text
would read as a note.

The loop prompt uses that bounded lookup before proposing related work, reads plausible
matches with `tasks_get`, and records an existing owner's ID/new evidence in the assigned
log without modifying the other task. Proposal context/acceptance descriptions distinguish
observations from suspected causes and preserve failing behavior/denial assertions. The
server validates structure and authority, not diagnostic truth or semantic duplication;
an accepted proposal is not evidence that its diagnosis is correct.

Two checks reach the channel from a real box, and both need a built image: `coop doctor`'s task
section, skipped when doctor falls back to its alpine stand-in (CI's doctor job has no `coop build`),
and `make task-channel-e2e` (`TestTaskChannelLiveInARealBox`: completes its own task, is refused a
held one, finds no coop binary and checks that a late write through an open file cannot change
the archive), which fails, never skips, without a runtime or this checkout's
`coop-box:<definition>` image ([[box-base-image-tags]]). CI runs it once a day on main
(`.github/workflows/task-channel.yml`, also by hand): it builds co:op, builds the shared image from
an empty folder so the repository's own Dockerfile is not picked, then runs the target. The owner
chose daily over every push, since the image takes minutes and many downloads to build.

A cached managed Docker launch shares its helper with a second listener at
`/coop/tasks/gate.sock`. Without task tools only the gate socket is created. A gate
connection has no request body. The host chooses the pool and launch ID, a close
releases the lease and a task connection cannot choose its frame type. For a combined
channel the helper pauses one task socket at a time after sending its line. A `read`
receipt permits the next line, so a slow task handler cannot hold up gate releases.
The host checks the exact run volume and its read-only mount. Compose refuses the
reserved names. The filtered helper uses the qualified client image.

The three live queue tests log the backend selected on each launch. Docker runs the
default configuration and a deliberate mount fallback. A default run that reports
mounts proves only the fallback. Each test retires its own controller before deleting
the state root. The interactive case resumes two claims with a fresh box and channel,
then follows a member task through a block and a relayed answer. The handoff and
restart checks compare saved outputs on the host after the private copies close.
A move made by another host process has no prior flush from the active worker.
The worker must retain its changed files in a recovery draft, including writes
through files opened before the move. The archived folder keeps its prior bytes.

## Changelog

- 2026-12-28 — A session completion no longer binds the task folder's fingerprint, and a refused one is kept with its reason.
- 2026-12-28 — `tasks_list` with `state: done` returns the newest 20 and the total (task
  2026-12-28-tasks-list-with-state-done-has-no-bound).
- 2026-12-28 — `tasks_get` returns the newest 32 KiB of a long log.md (task
  2026-12-28-tasks-get-returns-the-whole-log-md).
- 2026-12-28 — `tasks_list` without a state lists open tasks and counts finished ones (task
  2026-12-28-in-box-tasks-list-with-no-state-returns-every-do).
- 2026-12-28 — `tasks_list` names a queue it cannot read instead of refusing every queue (task
  2026-12-28-tasks-list-refuses-everything-when-one-queue-can).

- 2026-12-28 — Documented how agents distinguish pending requests from tasks the host has closed.

- 2026-12-26 — Local loop workers and reviewers can prepare the socket early. Dispatch still waits for admission.

- 2026-12-26. Clarified which editor children stop immediately and which get a grace period.

- 2026-12-25 — Pass the static script directly to Node. Only the socket volume needs mounting. The stream carries every request and reply.

- 2026-12-25 — Kept mounted output paths stable when retiring an assigned task. Checked the three directory identities and the archived notes.

- 2026-12-25 — verified guest visibility after completion, claim and reclaim on Apple Container 1.8.0 and OrbStack.

- 2026-12-24 — Bound session completion to the installed history and host task evidence.
- 2026-12-24 — exercise editor replacement and subsequent reassignment on the real channel.

- 2026-12-24 — Retire a task view atomically. Verify individual claim replies by ID and check the resulting paths instead of waiting for a persistent transport to close.
- 2026-12-24 — Record engine and kernel versions with the actual protection selected. The completion fixture times the batch launch through checking the archive and counts retained output bytes.

- 2026-12-24 — exercise an independent host move with unsaved evidence in a live box.

- 2026-12-24 — Bound the Docker relay separately from the job and keep its socket volume writable.

- 2026-12-24. Check protection selection, session restart and member queue moves in the live suite.

- 2026-12-24. The live completion test checks the archive in the box and again after host finalization with an old output file still open at the move.

- 2026-12-24. Tasks and gate sessions share `ServeWithGate`. Tests read the same answer provenance as the CLI and loop.
- 2026-12-23 — Give assigned fork workers a read-only outbox with live host proposal updates.
- 2026-12-23 — Publish interactive evidence under session claim locks. Recheck active folders only. Verify two concurrent claims and a late writer across a release and reclaim.
- 2026-12-23 — Mount filtered task notes and per-launch outputs for assigned loop workers.
- 2026-12-23 — Bound loop tool calls to the assigned directories. Added a two-box handoff test to the live task target.

- 2026-12-23 — multiplex gate leases independently of MCP and reserve channel volumes.
- 2026-12-23 — A multiline host answer uses a closed block of quoted lines. The whole block
  participates in the answer digest. Recording compares the question and context again under
  the owner lock. In a blocked task snapshot only a matching host record earns the desktop
  label "Your answer". Older answers without records stay unconfirmed.

- 2026-12-23 — Identify checkout text in task reads, session instructions and ordinary and rework prompts.

- 2026-12-23 — Corrected the authority overview and checked host finalization in a real box.
- 2026-12-23 — Bind the assignment to its queue and drain tool calls before the host audit.
- 2026-12-23 — a loop box's writing tools take only the assigned task (`assignedOnlyRefusal`), and
  an answer's source lives in a host record (decision_answers.go) that the resume prompt and the
  preflight line read. Checked the loop's own flows first: the final review, reopen and the
  completion audit all run on the host, the terminal-correction pass reuses the assigned task's
  server, a fork's projection holds one task, and proposals that wait use `tasks_propose` and
  `tasks_set_waits_on`; none writes another task from a worker box. Verified against tools.go,
  session_claim.go, decisions.go, loop.go and prompts.go.
- 2026-12-18 — `tasks_set_waits_on` (loop boxes and sessions) sets or removes another todo task's
  `waits_on` through `tasks.SetWaitsOn`, under the write lease; it judges the wait with the loop's own
  `queueIndex.waitOnTask` and writes with `setTaskWaitsOn`, and log.md names the actor
  (`tasks.JournalActor` for a session, "the loop agent working <id>" in a loop). `tasks_propose` takes a
  `waits_on` for kind task, checked by `tasks.CheckNewWaitsOn`; a fork refuses both. The host's form is
  `coop tasks edit --waits-on/--no-waits-on`. The circle check and the write are not atomic across
  tasks: two writers can set A→B and B→A at once, and SettleTaskWaits then blocks both with a
  decision, which is the accepted outcome. By the owner's decision of 2026-12-18 an agent may make
  many tasks wait: that shows in `coop tasks`, and a person undoes it per task with `--no-waits-on`.
  The tool refuses the task its own loop run works, which waits only through `tasks_wait`.
- 2026-12-15 — overlap the stock ACP task socket with protection setup. Preserve the
  execution label, task admission point and cleanup order on setup failure.
- 2026-12-14 — `tasks_propose` takes an optional `not_before` for kind task: `tasks.CheckNotBefore`
  (shared with `coop tasks add --not-before`) refuses a time that has passed or does not parse, and
  the fork proposal's validation refuses it with kind backlog. The value travels as written in
  `TaskDraft.NotBefore` and `ForkTaskProposal.NotBefore` (`not_before` in the outbox JSON) and is
  written through `taskHeader`, the CLI's own line. The fork import does not check the time
  again, so a time that passed while the fork ran still imports. No timer, wake-up or waiting
  loop comes with it: the owner declined those (task 2026-12-14-let-tasks-propose-set-a-not-before-time).
- 2026-12-11 — `FindTaskByID` checks the letter case against the state folder's listing
  (`exactTask`); a box tool given another case of a task ID is refused (task
  2026-12-11-check-that-a-box-s-task-lookup-on-macos-cannot-r). Checked tools.go, dir.go, cmd.go,
  session_claim.go and wait.go: `locate` is the only lookup of a box-given ID.
- 2026-12-11 — a blocked task can carry several questions: `tasks_block` appends through
  `AddDecision`, and `tasks_unblock` takes an optional `question` number and returns the task to
  Todo only with its last answer. A `# Decision:` line in a decision's text is refused, like a
  Resolution line. After review: decision text with a Markdown heading line or an HTML comment
  marker is refused too (`CheckDecision`; co:op's own writers quote untrusted text through
  `EscapeDecisionMarkup`), and a repeated answer without a number is refused while a question is open.
- 2026-12-11 — the task channel now starts after the box's execution record (and so after the SSH
  channel), and its helper carries `coop.serves=<execution id>`.
- 2026-11-30 — launches with approved box.ssh (or --ssh) start the SSH channel after the task
  channel and mount it read-only (`sshAccess.boxArgs`, ssh_access.go). Unlike the task volume, a
  run's `coop-ssh-` volume is the ONLY one its mounts may name: `validateAuthorityMounts` refuses
  every other `coop-ssh-` volume and a writable mount of its own, and Compose files may not name the
  prefix, because a box can read its volume name in /proc/mounts.
- 2026-11-30 — the SSH agent channel (internal/box/ssh_channel.go) reuses this helper-on-a-volume
  shape: `helperChannel`/`startHelperChannel` now carry both, and `ReapOrphanTaskChannels`
  became `ReapOrphanChannels`, sweeping `coop=ssh-channel` volumes too. Its helper runs coop-net's
  binary-safe `ssh-agent-relay` from the gateway image, not node (task
  2026-11-30-build-safe-approved-ssh-access-for-boxes-box-ssh).
- 2026-11-28 — `tasks_claim` refuses a todo task before its `not_before` time, as `coop tasks claim`
  does, and `tasks_list` shows the time. `tasks_propose` does not take one: a fork proposal's file
  would need the field too (task 2026-11-28-let-a-task-say-not-before-so-nothing-starts-it-e).
- 2026-11-25 — interactive sessions can apply a user's answer to an ordinary blocked task.
- 2026-11-17 — tools that name a task look it up by id (`tasks.FindTaskByID`) instead of reading every queue whole on each call (audit FC-17).
- 2026-11-17 — the descendant drain is the Go supervisor's procFS.drain, not image.go's removed live_jobs(); added loop/iteration.go and supervisor/main.go to sources (audit K2-4, K2-6; checked internal/box/supervisor/main.go).
- 2026-11-17 — the tool count says nine (ten in a session) everywhere; it said eight in two places.
- 2026-11-06 — a session a forced claim displaced gets the CLI's takeover message from every box task
  tool (`takenOver` in `boxClaimRefusal`) (task 2026-11-06-stop-a-displaced-process-from-blocking-or-releas).
- 2026-11-06 — the host's `coop tasks done` refuses template text in Done so far/Traps with the check
  and words `tasks_complete` uses (task 2026-11-06-make-coop-tasks-done-and-lint-catch-the-same-unf).
- 2026-11-05 — `tasks_wait` (loop boxes only) returns the assigned task to `00_todo/` with a
  `waits_on:` frontmatter line naming the task it must not start before; the loop's host-side
  `SettleTaskWaits` drops a met wait and blocks one nothing will meet, and the picker skips the rest
  (internal/tasks/wait.go). Refused in forks and once the task has its commit.
- 2026-11-05 — completion refuses template text in Done so far/Traps and a log.md without an entry;
  lint names done tasks with template text, not old empty logs (task 2026-11-05-keep-template-placeholders-out-of-a-completed-ta).
- 2026-11-05 — `tasks_complete` takes a required `unrun_checks` list and refuses a nonempty one
  (task 2026-11-05-refuse-completion-when-the-worker-reports-a-requ).
- 2026-11-03 — interactive agent sessions (`coop acp`, `coop <agent>`) get the task tools plus
  `tasks_claim`/`tasks_release`, claims bound to the session's host process; session writes respect
  other live claims; done tasks refuse non-assigned writes; the loop re-checks a claim after it
  leases; channel volumes carry `coop.host` and dead runs' volumes are swept. A design critic found
  the volume leak, the receipt-clearing late write, the adoption race and the record-before-move
  phantom claim before landing. An independent review then found that loop boxes and person claims
  still let a box close another's task, that the check ran before the lock, that Apple runs leaked
  every volume, the pending-unblock claim and the unreadable-record loop stop. All are fixed: one
  `boxClaimRefusal` rule for every box, checked under the lock, a supervisor-named volume
  (task 2026-11-03-let-coop-acp-and-coop-run-agents-change-task-sta).
- 2026-11-03 — `tasks_complete` refuses a blocked task (it had moved one to done past its open
  decision); `coop tasks claim` refuses blocked and done tasks the same way.
- 2026-11-03 — `coop tasks done --force` is host-only; `tasks_complete` stays strict (task
  2026-11-03-let-a-person-force-close-a-task-with-open-checkl).
- 2026-11-03 — checklist refusals name the open items; the labels travel with `tasks.Item` (task
  2026-11-03-name-the-open-checklist-items-when-coop-tasks-do).
- 2026-10-18 — a daily CI job runs `make task-channel-e2e` in a freshly built box image (task
  2026-10-17-exercise-the-task-channel-in-a-real-box-in-ci).
- 2026-10-18 — each tool call pins its workspace and queues and every read and write goes through
  the pin; folder walks no longer wait on a swapped-in FIFO (task
  2026-10-17-run-the-in-box-task-tools-through-one-pinned-que).
- 2026-10-18 — host movers, metadata writers, tmp cleanup and the two task deletions go through
  handles below the queue root; the block template is created no-follow (task
  2026-10-17-write-task-metadata-and-moves-through-the-state).
- 2026-10-17 — the fork proposal import stages and publishes through folder handles
  (`publishProposalTask`, internal/tasks/proposal.go), not by path.
- 2026-10-17 — corrected the MCP-only claim: a work box mounts `.agent/tasks` writable (only review
  stages get `RepoReadOnlyPaths`), so the tools are what its prompt allows, not the only thing that
  can move a folder; the host's `rejectUnownedCompletions` undoes an unleased move. Renamed
  `BindResponderState` to its successor `BindControllerTools` (0e7c5c45) and replaced the
  approximate run.go line citation with `runWithCompositionArtifacts`. Verified against
  internal/loop/review.go, internal/loop/iteration.go, internal/box/run.go,
  internal/tasks/audit.go, internal/mcp/mcp.go and internal/loop/prompts.go (added
  internal/loop/review.go to sources).
- 2026-10-17 — `make task-channel-e2e` runs the real-box test, which no target had run since it was
  written; verified doctor's skip on the alpine stand-in against internal/cli/doctor.go. The test
  had rotted: it looked for an untagged `coop-box` (now resolved like a launch) and completed an
  unchecked checklist, which completion refuses; it now fails instead of skipping.
- 2026-10-17 — the tools now walk to every queue from the workspace the box mounts
  (`Authority.Workspace`): before, a fork box that swapped its assignment folder or a folder above
  it, or any box that swapped `.agent`, a subproject or a todo/backlog folder, for a link had the
  tools list, read, change and add to another project's tasks. Reads check the walk, then go by
  name; creation, `tasks_get` and the outbox go through its handle. Regressed through real JSON-RPC
  calls for each swap; the residual check-then-use race is recorded above.
- 2026-10-13 — hosted release CI caught a helper-output ownership race during normal shutdown.
  Reaping previously closed the reader early, losing buffered output or yielding ErrClosed.
  Caller-owned stdout and explicit consumer cleanup preserve final data and EOF without
  suppressing transport errors; deterministic delayed-read and readiness cleanup regressions
  cover the source contract. No credential or network authority changed.
- 2026-09-19 — `tasks_block` keeps an answered decision in log.md before replacing it.
- 2026-09-13 — shared loop discovery now checks existing owners; proposal descriptions/example
  preserve uncertainty and abnormal behavior. Scripted lookup/reuse and separate-new-proposal
  tests do not claim native model compliance or semantic deduplication.
- 2026-09-13 — added bounded literal ID/title search; real JSON-RPC regressions cover
  authority, unchanged unfiltered calls, invalid-query recovery and escaped-size limits.
- 2026-09-12 — verified omission repair and byte-limit descriptions against real JSON-RPC
  plain/fork calls; raw malformed UTF-8 previously reached a task log as replacement text.
- 2026-09-12 — traced checklist feedback and freshness through MCP, host finalization and fork
  acceptance; documented the deliberate separation from recovery and independent test proof.
- 2026-09-12 — traced assigned completion from loop authority through tasks_complete and its
  post-exit audit; added pre-move feedback without changing the transport or trusted final audit.
- 2026-09-10 — created with the feature (task 2026-09-08-give-an-in-box-agent-a-coop-owned-task-mcp-serve).
  Records the transport spike outcome (host-mounted socket refused on OrbStack; helper-container named
  volume works), the multiplexer + allowHalfOpen, the lease-only refusal, and the fork path.
