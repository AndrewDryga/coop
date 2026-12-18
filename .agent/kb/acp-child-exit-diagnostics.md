---
name: acp-child-exit-diagnostics
description: stdout EOF can precede stderr collection, and a fast-failing child can exit before its first frame is written; both wait briefly for the exit before rendering safe setup guidance
subsystem: acp
sources: [internal/sessionsvc/acp.go, internal/processidentity/group_linux.go, internal/sessionsvc/acp_test.go]
updated: 2026-12-18
---

An ACP child's stdout and stderr are read independently. At unexpected stdout EOF,
`cmd.Wait` may still be copying stderr into the bounded collector. Rendering the
turn failure immediately can lose an allowlisted setup diagnostic such as the
missing-image `coop build` guidance. `sessionACPChildClosedFailure` waits briefly
for the exit-completion signal before applying `safeSessionACPExitDetail`; a child
that closes stdout but remains alive still receives a generic, bounded failure.
Never expose arbitrary child stderr, which may contain credentials.

`startSessionACPProcess` gives stdout a session-owned `os.Pipe`, not `StdoutPipe`:
the concurrent `cmd.Wait` must not close the read end before buffered frames drain.
The parent closes its writer immediately after `Start`; shutdown owns the reader's
close, after the child's cleanup grace. Closing it when `readStop` interrupts frame
delivery would break a child's final stdout write before it finishes cleanup.
Waiting for frame delivery before calling `Wait` would instead stall on the bounded
frame channel when the caller stops consuming output.

The same child can exit before the session writes its first frame. The write then
fails with a broken pipe, or with "file already closed" once `cmd.Wait` has run:
after the child exits, Wait closes the parent's end of the stdin pipe.
`writeSessionACP` therefore reports every failed write through
`sessionACPChildClosedFailure`, so the diagnostic does not depend on whether the
read or the write noticed the exit first. During a turn nothing else closes the
child's stdin (a warm child in use is out of the pool, see `takeWarmExecution`; only
`Run`'s deferred `stopSessionChild` stops it, after the turn), so a failed write
always means the child's side is gone.

After the child exits, `stopProcess` proves its process group gone. A worker container started
without an init runs co:op as PID 1, which inherits every orphan and reaps only what it started,
so a member the child left behind stays a zombie for good, and `kill(-pgid, 0)` still finds it.
`processidentity.GroupAlive` therefore ignores zombies on Linux (`group_linux.go`, via `/proc`);
counting one failed the turn cleanup, every janitor retry and every close of that session.
The editor proxy's inner-child checks (`cli`) and runtime's `killGroup` use the same check.
The reshaped stdout pipe above did not cause this: the zombie regression fails the same way
with the old `StdoutPipe`.

## Changelog
- 2026-11-30 — moved the zombie-aware check to `processidentity.GroupAlive` and used it in the
  proxy and runtime too; `testutil/zombiegroup` builds the subreaper fixture for each caller.
- 2026-11-30 — a fleet soak logged `ACP process group survived cleanup`, then a 500 on close;
  `TestSessionACPStopIgnoresAnUnreapedZombieOfItsGroup` reproduces it under a subreaper.
- 2026-11-29 — made stdout reader-owned; a regression waits for child exit before
  consuming queued frames and requires all frames followed by EOF, never a closed-file error.
  A second regression keeps stdout open through graceful cleanup with backpressured frames.
- 2026-10-16 — a loaded gate reported "ACP frame could not be written" for a
  missing image; failed writes now share the closed-read diagnostic.
  `TestSessionACPChildExitBeforeFirstFrameKeepsLaunchDiagnostic` waits for the
  exit before the first write (no timing); it failed the old code 3/3.
- 2026-09-26 — recorded the reproduced 1-in-100 Ubuntu gate failure and the
  stdout-before-stderr scripted regression; verified against `acp.go` and `acp_test.go`.
