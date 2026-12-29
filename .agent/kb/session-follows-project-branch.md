---
name: session-follows-project-branch
description: how an editor or shell session's private checkout moves to a new project commit before it publishes, and the traps in that move
subsystem: box
sources: [internal/box/session_follow.go, internal/forkspace/mergetrees.go, internal/box/session_checkout.go, internal/box/session_continuation.go, internal/box/session_sharing.go, internal/box/editor_checkout.go, internal/box/worker_draft.go, internal/box/local_forward.go, internal/box/local_replay.go, internal/box/session_saved.go, internal/cli/session_saved.go]
updated: 2026-12-29
---

# A session follows the project branch

A session publishes against the commit it was lent at (`sourceEdits.Host`,
`workerDraftRecord.Base`, `InitialIndex`). When the project branch has another
tip, `followSession` moves the stopped private checkout there first. Then
the ordinary publication runs unchanged. The rule is
[[boxes-share-one-folder]].

It runs in `PublishSession` (editor checkpoint, session end, `coop shell`
exit) and in `ContinueSession` (reopening a checkout). `CheckpointDue` is
true for a moved branch, so an idle editor session follows after its turn
even with nothing to publish. Otherwise its agent would see the project's
committed files as its own uncommitted changes.

## Reopening after a published update

An empty private Git fingerprint keeps a checkpoint due. For an editor,
`finishFollow` still records the checkout identity at the new project
commit. Live saves compare that identity and recheck both full fingerprints
before writing. The recovered writer sets `editor` only after continuing,
so recovery checks the recorded session kind.

`ContinueSession` used to require the project at the exact commit the
session had just published (or its signed copy). Any later commit made the
checkout impossible to reopen: "could not reopen the private checkout" in
the app. It now builds the next baseline at the session's own update and
follows from there. While that baseline is built, `following` on the old
one lets a protected file the project changed differ between the copies.

## The move

1. Fetch the project's tip into the private store.
2. Replay each private commit onto it (`replaySession`). The merge is
   `git merge-tree --write-tree` over three made-up commits, so the base is
   exactly the commit's own parent. A re-sign has the same tree and needs
   no merge. A commit already rebased onto the tip is kept as it is. One
   whose whole change is already in the project is left out.
3. Carry `InitialIndex` over the same way.
4. Save the journal `sourceEdits.Follow` in `common.json`.
5. Bring over files, update the private index with `ReviewedIndexUpdate`,
   move the private branch, then update `Common`, `Original`, `Outside`,
   `Host` and the draft record.

Every step in 5 first checks whether it already happened. `Follow` stays
until `common.json` and the draft record agree, and `worker_draft.go` lets
a session with a pending `Follow` open although its two bases differ.

## Files

Per path that changed between the old and the new project commit:

- The session's commits do not change it: copy the project's file in, but
  only when the session's copy is still the last shared version and the
  project's working file is the committed one.
- The session's commits change it: never copy the project's file over it.
  A copy still at the old private commit becomes the merged blob. `Common`
  is set to the project's version, so publication carries the session's
  file to the project.
- Anything else differs on both sides. The live watcher keeps both, as it
  does between commits.

`Original` moves to the new committed version when the file was clean at
the start, or when its earlier uncommitted edit is exactly what the person
committed. Without that, publication refuses the path as work that
preceded the session.

## When the project shares other files

A new hidden file, a hook that names another script, or a changed
`.coopignore` changes the sharing digest. The editor then retires the
checkout: it can hold files the host stopped sharing. First it publishes
once more (`ChangeSharing`, then `PublishSession`). After the follow,
`adoptSharing` takes the project's present rules, so a review is bound to
them, and rewrites the commits and staging without files that either set of
rules refuses. The session's own commits stay at
`refs/coop/withheld/<original tip>`, one ref for each change. A rewritten
commit keeps its `encoding` and loses its signature; a `mergetag` or an
unknown header stops the publication. A commit with nothing left is dropped,
and a task completed there stays open. A task whose commits lost only some
files completes. `SharingResult` tells the thread both, and the notice reads
the commits with `git fetch`: `git log` inside the checkout would obey Git
settings the box wrote.
`Retired` in the draft record keeps the checkout from opening for commands
while a review or an interrupted update still needs the new digest.
Afterward the old digest goes back and refuses it, as before.

When that publication fails, such as on a conflict with the project's new
commit, nobody can settle it in the closed checkout. `OfferCommits` then
writes the commits without the withheld files, still on the commit the
session was lent at, imports them into the project's store and keeps them at
`refs/coop/shareable/<tip>` there, since a box can write the private one. It
moves nothing else and saves no rules. The notice gives the commands that
read and apply them by commit id, and names the files that would have needed
a review. Git alone applies them, so `checkOffer` holds every commit to the
publication's checks: a link, a module, a second spelling of one file or an
oversized file refuses the whole offer, and the notice says why. Commits
that were offered or refused never publish later. The draft record lists the
offers (`Offers`), written before the ref, so `coop shell --list-checkouts`
still shows them when the notice was lost. `--discard-checkout` removes the
refs, which otherwise keep the commits from `git gc`. It decides which ones
under the checkout's lock, before it asks, and leaves a ref that no longer
points to the offered commit. Nothing else removes a record with offers:
`CloseIdleCommand` keeps such a checkout.

## Records

- `Outside` (the person's own edit) is dropped for a path only when the
  project's working file is the committed one, or exactly what the session
  committed, and it is not staged. When the session committed the file too,
  the person's commit must also hold the whole version it received (see
  Traps). A partly committed edit stays theirs.
  A security review found the first version dropped it for every path.
- `Unshared` holds the private copy of a file sync cannot read in the
  project, such as one with a second name, as it was made. The first record
  needs the copy to equal the project's file. `Common` has no
  entry for it, so without this record the copy would look like the
  session's own new file and hold back every publication.
- Pending completion requests name a private commit (`Head`). The journal
  maps each replaced commit to its replacement, and `retargetTasks`
  rewrites the requests. Without that `FinishSessionCompletion` refuses the
  request and the task stays open. A request at a commit the agent
  itself rewrote follows to the new tip.
- After the update is installed, its tasks close as long as the published
  tip or its signed copy is still in the branch (`landing`). The files and the
  index are the person's again and are not checked. Only the ref move needs
  the exact tip. A task that cannot close is kept with its reason in the
  journal, then in the checkpoint's `Unfinished`, and never locks the session.
  Each later publication of the session tries it again (`retryTasks`), at
  most 20 times, when the reason was a `PassingFailure`: another process
  holds the lease, or this computer failed. Any other reason is final.
- When the person amended or reset the published commit away, its open
  requests get that as their reason and the session goes on (`commitGone`).
  Nothing closes such a task. With another branch checked out nobody can
  tell, so everything waits. Git can also have removed the old commit from
  the project's store; `planFollow` puts it back to compare with it.
- A journal can never lock a checkout. While the private branch has not
  moved, `dropFollow` gives the plan up: a file that cannot be brought over
  or an index update that fails holds with rebase advice, and a project
  that moved again or a session that committed in between plans again
  (`errFollowAgain`). After the branch moved, file copies are best effort
  and the watcher brings the rest.

## After the session ended

`PublishSession` leaves why it failed, and the tasks its commits name, in
the draft record (`Held`). `box.SavedWorks` lists that without Git.
Retiring the writers sets an empty `Held`, so a process killed before it
published still leaves its commits listed. An attempt that was cancelled
keeps the earlier reason.
`retrySavedSessions` (cli) reopens each such checkout and publishes again
with every check: at an editor start, after an editor's publication, after a
terminal session and before a loop. It leaves alone a running session, one
that waits for approval, and for two minutes one that nobody tried yet,
because an editor reload parks its checkout for a moment. Fork sessions are
not retried.

Commits offered after a sharing change (`Held.Offer`) are the person's to
settle: no retry, and no row once the branch has them. The patch for the Mac
app's "Resolve with an agent" (`SavedSessionPatch`) comes from that offer. It
is refused when a commit changes a file that the project hides by now.

A reader takes the checkout's lock shared for a moment, so taking it for a
session waits up to three seconds (`lockSession`).

## Traps

- `merge-tree` chooses a merge driver from attributes. Git reads
  `.gitattributes` from the folder it runs in and from the work tree, and
  drivers from global config. A box writes the first, the person may have
  the second. `forkspace.MergeTrees` runs in an empty folder with an empty
  work tree and no global or system config. A probe showed `-C repo` with
  only `GIT_WORK_TREE` set still reads the repo's file.
- A link or a module the project changed holds with rebase advice: only
  the index entry would move, and the file would look like the session's
  own change.
- The index moves without the files. A private file with an edit the
  session has not committed would then show the project's change as its
  own removal, and `git commit -a` would undo it. `planFollow` holds with
  rebase advice unless the file is clean, already the merged version, the
  same as the project folder's, or the person's own edit as last received.
- A session commit that changes a `.gitattributes` holds when the project's
  files changed too. Newer Git reads merge rules from the merged trees, so
  a `merge=union` there would hide a conflict. Git 2.39 does not.
- A project commit can turn a folder into a file. The removals run first
  (`removalsFirst`), and `transfer` then removes the emptied folder. A file
  of the session's own in it holds the plan before anything moves.
- `Outside` records that a file's content came from the project folder.
  `Received` records which version, then the last 32 the session's own live
  saves made of it. A file both sides committed is released only when the
  person's commit is one of those (`ownersPart`): the agent may have
  committed lines the person left out. Without the later versions, a person
  who commits the file with the agent's edits in it would be held.
  The follow marks the file `LeftOut` otherwise, and only then does a commit
  of a file with the same content in both folders still hold (`sharedEdit`).
- `ContinueSession` follows only a project still on the session's branch.
  Another branch keeps the old refusal.
- `ReviewedIndexUpdate.Apply` holds `index.lock` while it calls its
  `sameCheckout` argument. `CheckGitPublication` fails there, so the
  callback compares only the branch.
- `merge-tree` picks its base from history. Passing the real commits gives
  the wrong base when the project branch was reset or re-signed.
- A hold (`SessionFollowHeld`) sets `EditorHold`, so the next checkpoints
  stay quiet until the session or the project changes. A dirty file hold
  fingerprints that file in both folders, so resolving it wakes the next
  checkpoint even without a commit. A transient error can retry. A hold sets
  `refs/coop/project` in the private checkout for the agent's rebase.
- The loop's workers do not use this yet, and the two never meet:
  `followSession` runs only for a checkout with a session, `advanceLocal`
  only for one without. `advanceLocal` takes the difference between the two
  project trees, so the new commit need not descend from the old one. It
  undoes the task's own commits and stages them for the agent to check and
  commit again (`Replayed`), since a loop never lands work checked only on
  the old base. It merges a file both sides changed by itself and leaves
  conflict markers for its agent, where a session holds. `replayLocal` goes
  only over receipted loop tasks. An update that waits for approval over any
  other commit is given up and follows instead (`errOutsideAdvance`).
- A stopped advance leaves `Incoming`, or `common.json` ahead of the draft
  record. The next open finishes it first, also when the project is back at
  the record's own base, and then follows.
- A journal that installed its commit cannot finish once someone commits on
  top. `RetireLandedUpdate` archives that checkout, and the task starts again
  at the project's commit, where its agent finds its own commit landed.
- Only `ErrReplayRefused` and `ErrUnacceptedAdvance` mean that the project's
  commits are in the way. Any other error there is this run's own failure:
  it must not drop a waiting update or be reported as a moved project.
- `advanceLocal` brings committed content only. A project file with a further
  edit (`localPath.Open`) comes from Git's objects and live saves carry the
  rest. When both folders already hold the same edit, it stays, and `Common`
  and `Outside` keep saying whose it is: the rest can be the task's own.
- A checkout made after a rewrite lacks the run's first commit, which the
  check of task bindings reads. The loop fetches it (`loopStartHead`).
- The sharing digest leaves out what Git itself adds and removes: `info/refs`,
  which `git gc` writes, and `.git/worktrees/` (`gitUpkeep`). Any other new
  rule there still refuses a resumed checkout with "the project or sharing
  rules changed".

## Changelog

- 2026-12-29 — Checked held checkpoints and replay. A session can follow a prefix already integrated by the project, retaining the message encoding of each unsigned commit left to replay.
- 2026-12-29 — Checked a reopened editor after an interrupted follow with a staged draft and saves in both directions.

- 2026-12-29 — corrected the name of the draft record.
- 2026-12-29 — A task close that failed for a passing reason is tried again, and a session goes on after its landed commit was amended away. A retry leaves work alone while anyone holds the task's lease.
- 2026-12-28 — The draft record names the offered commits, and discarding the checkout removes their refs.
- 2026-12-28 — Commits that a sharing change leaves behind are offered to the person.
- 2026-12-28 — Saved checkouts are published again without a person.
- 2026-12-28 — Task closes after an installed update no longer need the exact tip.
- 2026-12-28 — `git gc` and `git worktree` no longer change the sharing digest.
- 2026-12-28 — A landed update below other commits, a project reset during an advance, and typed replay errors.
- 2026-12-28 — `advanceLocal` follows a rewritten branch, an open edit and a waiting update.
- 2026-12-28 — A sharing change publishes the session's work before its checkout is retired.
- 2026-12-28 — `Received` keeps the version that came from the person, so a partly committed edit stays theirs in a file both committed.
- 2026-12-28 — A folder the project replaced with a file follows too.
- 2026-12-28 — `advanceLocal` now merges files that both sides changed.
- 2026-12-28 — The loop's `advanceLocal` now moves a draft with its own commits too.
- 2026-12-28 — Review fixes: uncommitted private edits hold, a plan is given up instead of locking, `.gitattributes` in session commits holds.
- 2026-12-28 — Reopening after a published update follows too (owner report: a message to a task's agent was not sent).
- 2026-12-28 — Written with the follow (task `2026-12-28-an-editor-session-s-commit-and-task-completion-a`).
