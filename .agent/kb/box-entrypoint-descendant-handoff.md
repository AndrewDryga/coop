---
name: box-entrypoint-descendant-handoff
description: Supervised loop/review boxes authenticate forwarder exemptions and hand off live detached jobs
subsystem: box
sources: [internal/box/supervisor/main.go, internal/box/supervisor.go, internal/box/image.go, internal/box/run.go, internal/loop/loop.go, internal/loop/ratelimit.go, internal/loop/watchdog.go, internal/consult/wrapper.go, internal/box/runtime_init_e2e_test.go]
updated: 2026-12-15
---

`RunSpec.SuperviseDescendants` is set only for loop and review iterations. In that mode
the shell bootstrap launches sidecar forwarders in separate sessions and passes their identities
to the embedded Go `coop-supervise` helper. The helper launches the provider in its own session
and scans `/proc` after a successful provider exit. It treats all non-zombie processes as agent-owned except
PID 1, the entrypoint's transient direct children, a marked consult, and a forwarder session whose leader still has
the recorded PID plus Linux start token. PPID or session walks alone are insufficient because a
provider can double-`setsid` and reparent its work.

Classification revalidates identity and liveness after reading environment and descriptors.
Linux closes descriptors before zombie state: `/proc` can still report a running task with
`PF_EXITING` (stat field 9, bit 4). Ignore that exit transition only when stat reports one thread;
an exiting leader with other threads remains work. Missing descriptors on a live process do not
make it a daemon. Unexpected inventory errors or an identity replacement fail closed.

The supervisor performs one short quiescence rescan before accepting a clean exit, because a
detached leader can replace its short-lived launcher between `/proc` reads. A seen job that exits
before the deadline returns exit 190; a job still live at the deadline is sent TERM then KILL and
returns 191. A failed provider terminates any remaining agent-owned jobs before preserving its real
exit. The entrypoint remaps raw provider use of either reserved code to ordinary failure.

A daemon is not work that finishes (`procFS.daemon`): a job that left the provider's session with
stdin, stdout and stderr all on `/dev/null`, as a double-forked daemon such as `epmd -daemon`
leaves itself, or one named on a short list (`epmd`, `ssh-agent`, `gpg-agent`, `dbus-daemon`;
names only ever stop a job sooner). It never earns a handoff and never counts toward the drain. It
stays while other jobs run, since they may use it, and once only daemons are left they get 10
seconds, then TERM/KILL with a line naming them; with no other job seen the exit stays 0. Work in
the provider's session, or that still writes to a pipe or file (a `setsid setsid sh -c` job or a
client's detached background shell), keeps the full window.

A stranded consult is not work either (`procFS.owned`): a process whose `/proc/<pid>/environ` holds
`COOP_CONSULT_OWNED=1` is reaped at once, and with no other job seen the exit stays 0. That file is
the environment the process was started with, so a variable a shell exports for itself never shows
there. `coop-consult` therefore re-execs itself with the marker before anything else: the wrapper
waits on its peer in the provider's session, and while unmarked it counted as work, so every
stranded consult ended in exit 190. A process between fork and exec also shows its parent's or an
empty environment, so a fixture must let a marked process finish starting before the provider exits.

Host loop and review handling records the reserved codes separately as `background_drained` and
`background_timeout`. It restores a premature work completion or discards a review receipt, then
bounds such fresh attempts at three for the task (a provider timeout between them does not reset
the count) without charging ordinary process-failure or no-progress strikes. At the bound the loop
stops with exit 1, never the reserved code. Interactive boxes retain the normal entrypoint `exec`
path.

An orphaned consult with `COOP_CONSULT_OWNED=1` is reaped without a handoff. A launcher
that has yet to exec the marked process can still count as background work. Both the daemon
and consult fixtures wait for the detached child to confirm setup before the provider exits.
Otherwise the supervisor can see a live launcher first and return 190 even after it reaps
the consult. Never exempt a launcher by executable name.

## Changelog
- 2026-12-15 — documented the consult ownership marker: `coop-consult` re-execs with it so the waiting
  wrapper is reaped too, not drained into exit 190; the Docker fixture waits for its consult to start.
- 2026-12-14 — reproduced the consult launcher race in a real Apple VM. The fixture waits
  for the detached shell to report readiness before the provider exits.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K1-5; checked with grep).
- 2026-11-10 — revalidated classification snapshots and excluded single-thread kernel exit
  transitions after hosted daemon-only failures. Synthetic stale/exit/thread controls and the
  real lifecycle cases cover this boundary. The daemon fixture joins its launcher and publishes
  readiness through an extra descriptor before provider exit, preserving child turnover and all
  cleanup/handoff assertions. Kernel contract: [exit ordering](https://github.com/torvalds/linux/blob/master/kernel/exit.c),
  [PF_EXITING](https://github.com/torvalds/linux/blob/master/include/linux/sched.h), and
  [proc stat fields](https://github.com/torvalds/linux/blob/master/fs/proc/array.c).
- 2026-11-09 — moved the full supervisor into a stdlib-only Go helper. The small shell bootstrap
  retains config publication, forwarder setup, PATH and ordinary exec; the helper is statically
  compiled in the shared pinned Go build image and copied into both client images. Embedded source
  participates in image identity; neither a host compiler nor project source is used. Go preserves
  signal exit codes and treats ENOENT/ESRCH during process exit as normal disappearance. Fixture tests
  and real Docker lifecycle tests cover cleanup and signals during provider execution and drain.

- 2026-11-06 — daemons left behind are stopped after a 10s grace instead of drained for 900s, with no
  handoff (an emisar fork idled 15 minutes on a test's `epmd -daemon`, 2026-11-05).

- 2026-10-17 — the handoff bound is not reset by a timeout in between, and the loop stops at it with
  exit 1, not 190 or 191 (task 2026-10-17-exit-1-not-the-provider-s-own-code-when-coop-loo).
- 2026-07-26 — created after adding supervised descendant handoff; verified against the listed sources.

- 2026-08-10 — sources repointed: the loop engine moved out of `internal/cli` into `internal/loop` (`ratelimit.go` whole,
  `commands.go`'s handoff retry into `loop.go`/`review.go`); re-verified, both unchanged.
