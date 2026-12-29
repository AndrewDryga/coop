---
name: coop-repo-box-go
description: coop's own boxes are filtered, so Go and the gate tools come from .agent/Dockerfile and the requested Go/npm domains, the module proxy's storage.googleapis.com redirect included; module downloads and the gate slots sit in this project's own cache volume, shared with its forks
subsystem: box
sources: [internal/box/project_limits.go, .agent/Dockerfile, .agent/project.yaml, internal/box/run.go, internal/box/gateslot.go, internal/box/apple.go, internal/box/apple_gate.js, internal/box/project_gate.go, internal/box/docker_gate_live_test.go, internal/taskchannel/mux.go, tools/staticcheck.mod, tools/installshellcheck/checksums.txt, tools/gateslot/main.go, Makefile, .tool-versions, agent_config_test.go, internal/box/filtered_mounts.go]
updated: 2026-12-29
---

A filtered box runs the locked client image, which carries the asdf binary but installs nothing on
start and keeps its shims off `PATH`, so a repo's `.tool-versions` never reaches it: only the
project's `.agent/Dockerfile` can put a toolchain there (`boxEnvNote` in `internal/box/run.go`). Until 2026-10-07 coop had none, and a loop agent working on coop
blocked with `go: not found` before it could run `make check`.

`.agent/Dockerfile` (from `coop init --stack asdf`) installs `.tool-versions` (Go) at build time and
checks the inherited npm version and adds the other gate tools at the Makefile's pins (staticcheck, deadcode, govulncheck and ShellCheck from its
release archive with the digests in `tools/installshellcheck/checksums.txt`), plus git-lfs and make. Changing it, or anything it copies, makes launches refuse until `coop build` runs. It is the
only source of the Go analyzers in coop's box: since 2026-10-16 co:op's own box images carry none, so
an analyzer bump moves no user's box tag or network setup, only this project's image.

Staticcheck's alternate module (`tools/staticcheck.mod` and `.sum`) pins its importer as
well as the analyzer: Go1.27.2 emits V5 export data that Staticcheck0.8.1's published dependency
could not read (0.8.2 requires the fixed `golang.org/x/tools` itself, but the pin stays). The same
module pins deadcode, which is that `golang.org/x/tools`. `make install-staticcheck` and `make
install-deadcode` use that graph, and this project's Dockerfile installs both from the
same files as `go.mod`/`go.sum`. Never install with `@version` here: that would bypass the importer
pin. The gate checks both versions, and `TestOwnDockerfileInstallsTheGatePins` holds the
Dockerfile's module path and analyzer/npm versions to the Makefile's.

The build needs the network, so `.agent/project.yaml` asks for `proxy.golang.org`, `sum.golang.org`
and `vuln.go.dev` (TLS 443), approved by the owner with `coop approve`. `proxy.golang.org` hands
large module zips (modernc.org/sqlite) to `storage.googleapis.com`, and since 21e0fb08 (2026-10-14)
the project allows that host too, so a box downloads them itself. The npm lockfile audit also
requests `registry.npmjs.org:443`; existing host approvals must explicitly admit the new domain. That rule grants the whole host:
any public bucket on it, not only Go's. `GOMODCACHE` sits in `~/.cache`, this project's own cache volume
(`box.projectCacheVolume`, shared with its forks); the host command in the Dockerfile's comment fills that cache when a module still
fails to download in a box. On Apple Container a second box
of the project has an empty module cache instead (`lockedDownloads`). Editing the Dockerfile, even a comment, marks this repo's box image
stale, so filtered launches here wait for `coop build --egress filtered`, which only the owner runs.

`make check` runs under `tools/gateslot`, which holds one of two flock slots in
`~/.cache/coop-gate/slots` for the whole gate. Since 2026-11-08 each project has its own cache
volume, so the slots hold for a project and its ordinary forks. Isolated forks and checks
share two separate slots per project through a read-only bind at `/coop/gate-slots`
on Docker or host leases on Apple. On Docker, one helper locks the directory until
either slot becomes available. It releases the directory before the command starts, so a
second gate can still run concurrently. The two files still count gates from older clients,
which can skip this admission step. The kernel releases locks after helper exit. A shared slot volume nested in `~/.cache` was rejected in review, because an image
without the folder made Docker create it root-owned. Flock on a shared
Docker volume is seen across containers (checked on OrbStack 2026-11-05); a host gate has its own
`~/.cache`, so host gates and box gates count separately. Across Apple VMs neither guest flock nor
open-file-description locks on VirtioFS serialized concurrent commands. For managed
images with a shared cache, the mounted `coop-gate-slot` asks for a lease through the
Apple bridge. The Mac locks a file beside the selected cache, outside mounted folders.
Each bridge gets a host-generated launch ID and at most one waiting ticket per pool.
Either slot can be borrowed. On release the oldest waiting launch without an active gate
goes first. The client stays connected on W, runs on G and retries on B when another
request from the same launch is queued. EOF releases the ticket and any slot. Another
controller reclaims abandoned tickets by checking their file locks. The queue lives
beside the cache, outside the VM. On managed Docker launches the same host queue runs over
`/coop/tasks/gate.sock`. Its leases live in the private runfiles root, outside mounts.
Docker still takes the previous two locks after admission for compatibility with older
boxes. The wait shares a single 90-minute budget. The Docker client owns a process group
so cancellation reaches the check and the shell that holds the locks. The Makefile uses this helper
for both gates when the socket exists in a box. Other boxes mount the shell helper
on the same `slot-0`/`slot-1` files, so the project's other opted-in gates and the `coop fork merge`
gate share the limit; keep its slot count equal to `tools/gateslot`'s. Both set
`COOP_GATE_SLOT_HELD` for the gate they run, and a gate that finds it set runs at once: the merge
gate's `coop-gate-slot make check` takes one slot, not two. Without that, two merges at once held
both slots and each make check inside waited forever. `make check-local` runs its `go test` step
under the same slots (`LOCAL_SLOT` in the Makefile); its vet steps run without one.

Docker boxes set `--shm-size` explicitly. On OrbStack a 256 MiB box otherwise reported half
the VM's RAM in `/dev/shm`. This private mount and the gate folder are separate. Neither reserves
RAM and both charge writes to the same memory limit. Filtered launches check the daemon's
reported byte count before starting the agent.

On Docker, a box with that helper also mounts a tmpfs at `/tmp/coop-gate` (a quarter of `--memory`,
rounded down to whole MiB with a 1 MiB minimum, up to 4g with no limit).
With no explicit limit and a bound Docker daemon, the two automatic mounts
share at most three quarters of the reported VM memory. Reserve up to 1 GiB
for `/dev/shm` and leave at least 1 MiB per mount. A native session with
open egress can first bind Docker when the broker starts. Before starting
the workload, use that client's capacity for both mounts and replace the
relay's size and daemon together. Without a bound daemon,
use the existing defaults and check capacity when the gate asks for a lease.
The shell helper waits for a slot, then uses a private
`run.XXXXXX` there when 4 GiB is free. Both helpers also check the box's remaining
memory on cgroup v1 or v2 and the Linux VM's MemAvailable when reported.
Only the cgroup usage needs the inactive file cache discount. For managed
Docker gates the host charges the full mount against three quarters of the daemon's
reported memory only when it can fit a check. A direct fork check needs 4 GiB.
An agent can also run a 2 GiB local check. This is a scheduling allowance.
The kernel only charges actual writes. Project gates with the same private
runfiles root and daemon share a pool. A nonblocking guard serializes grants.
When a launch binds a different Docker daemon, fit each known dimension from
the original project request. An unknown CPU count or memory size keeps the
previous limit. Explicit operator and controller values always win.

A locked file per ticket reserves space until EOF. A controller crash releases
the lock and the next grant reaps the file. No guest path or claim sets the
budget. The Docker helper recognizes both `G` (use the guest checks) and `D`
(choose disk immediately). Both take the ordinary project slot. The host has
no knowledge of a command's explicit temporary paths, so those can leave a
reservation unused. The allowance covers neither ordinary box writes nor
legacy helpers outside the host queue.

With less space, or on Apple, a gate with no `TMPDIR`
gets a private `/tmp/coop-gate-run.*` on disk. Both helpers keep a supplied `GOTMPDIR`.
After a failed gate using that fallback, the helpers report how much space remains
when less than the gate budget is free on the guest disk. The original exit status
is preserved. The owner removes its folder on ordinary exit. Only the box teardown reclaims abandoned
disk directories. No helper sweeps the shared system temporary directory. A box's `/tmp` is on OrbStack's VM disk, where an fsync takes several times what
it takes on the host, and Go's race tests sync many small files. A gate that already has a `TMPDIR`
keeps it, and Go's folder with it. The exit trap does not run when dash is killed by a signal, and a
trap on TERM would hold a helper-only SIGTERM until the gate ends, so a killed gate leaves its folder
and the next gate checks `run.*` folders more than four hours old. Both helpers hold a lock on
the run directory while it is in use. Cleanup takes that same lock without waiting, so even a
long-running gate that never modifies its top directory keeps its files. A filtered launch accepts
exactly that tmpfs: `validateMountsContext` recomputes it from the `--memory` in the same options.
coop's own `make check-local` tests do the same through `tools/gateslot -tmp /tmp/coop-gate
-tmp-min 2048` (`LOCAL_SLOT` in the Makefile, held to `box.GateTmpPath` by
`TestReleaseLocalChecksTakeAGateSlot`): in the box image internal/tasks took 163 s with its temp
files on the VM disk and 54 s in memory, and `check-local SCOPE=tasks` 543 s and 322 s. A loop
worker's check-local used up to 686 MiB, so the folder is used only when 2 GiB of it is free as
the gate starts (statfs; stale `run.*` folders are swept first): a box with a memory limit under 8g
has a smaller folder and runs on disk. coop's own `make check` uses the folder when 4 GiB is free
(`GATE_SLOT`, `-tmp-min 4096`), so only in a box with no limit, or a limit of 16g or more, and only
with no other gate's files in it (a leftover or a second full gate would not fit). Measured on a
12-core host, its five test owners peaked at 2.62 GiB with both
`TMPDIR` and `GOTMPDIR` there, and filled the old 2g folder ("no space left on device"). Both must
stay together: with `GOTMPDIR` on disk the sessionsvc tests' `t.TempDir` folders landed there while
teststate's root stayed in memory, and the fork code refused the two disks ("forks need the fork's
folder ... on one disk"). A fork merge now uses the same 4 GiB threshold as the full gate.
The free-space check chooses a location for a build. It does not reserve space or enforce
a quota for other work done in the box.

`coop init` in this repo also installs its generic `.githooks/` gate and sets `core.hooksPath`; coop
doesn't use them, so they were removed after running it.

## Changelog

- 2026-12-29. On Apple Container one box at a time has the shared Go module cache.
- 2026-12-25. Keep the base image's patched tar when checking the npm gate pin.

- 2026-12-24. Restore supported project ceilings when Docker binds a larger owner.

- 2026-12-24. Rebind automatic memory mounts and the gate reservation when the native namespace owner selects Docker.
- 2026-12-24. Size both automatic memory mounts from the bound daemon before launch. Keep explicit tuning and disk fallback.
- 2026-12-24. Reserve scratch for direct fork gates only at the shell helper’s 4 GiB minimum.

- 2026-12-24. A memory mount below the local check minimum now takes a disk grant.
  The project slot is still held and the VM allowance stays available to other projects.

- 2026-12-24. Share the Docker memory allowance across project gates. Queue order and local checks' smaller scratch threshold stay the same.

- 2026-12-24. Match cgroup v1 and v2 in both gate helpers. Check shared VM headroom even when this box has no memory limit.

- 2026-12-24. Count remaining cgroup memory when choosing memory or private disk for gate scratch. An empty tmpfs alone can overstate the space available.
- 2026-12-24. Check free guest disk space after a failed gate using disk scratch. Successful gates and custom temporary folders stay quiet.

- 2026-12-24 — Bound gate scratch on boxes smaller than 2 GiB. Full gates still get a private disk folder when the memory mount is too small.

- 2026-12-23 — Use private disk scratch in small boxes and Apple boxes. Preserve explicit temporary folders.

- 2026-12-23 — record Docker shared memory sizing and verification.

- 2026-12-23 — share host gate scheduling with managed Docker launches. Retain the Go tool's
  scratch thresholds and the Docker locks used by older clients.

- 2026-12-23 — protect active gate scratch with a directory lock in both helpers.
- 2026-12-23 — Tested shell and Go gate ordering across ordinary Docker volumes and read-only slot binds on OrbStack.

- 2026-12-23 — Managed Apple gates now queue by launch across host processes. Keep both slots available to one idle project and serve a waiting sibling on release.

- 2026-12-23 — tools/gateslot, the shell helper and the Apple lease client stop waiting
  after 90 minutes. A command that acquired a slot keeps its own timeouts. A waiting
  command never runs without a slot on timeout. This does not impose a per-box quota.

- 2026-12-23 — isolated caches use the canonical checkout and generation. Isolated checks
  reuse a separate cache for the same generation and candidate tree. Ordinary forks still share downloads with the parent.
- 2026-12-14 — Coordinate two gate slots across Apple VMs using host locks.
- 2026-12-11 — the Dockerfile installs deadcode from the Staticcheck module for `make deadcode`
  (task 2026-10-15-add-a-dead-code-check-and-a-tagged-staticcheck-p).
- 2026-11-29 — the no-limit folder is 4g and coop's `make check` uses it when it holds 4 GiB (task 2026-11-29-make-coop-s-full-gate-fit-the-box-s-gate-memory).
- 2026-11-29 — check-local uses the memory folder only when it holds 2 GiB (`-tmp-min`); the full gate peaked at 2.62 GiB (task 2026-11-29-use-the-box-memory-folder-for-check-local-only-w).
- 2026-11-29 — coop's own check-local tests keep their temp files in `/tmp/coop-gate` through
  `tools/gateslot -tmp`; the full gate does not fit the 2g folder and stays on disk (task
  2026-11-29-keep-coop-s-own-gate-temp-files-in-the-box-s-mem).
- 2026-11-17 — ShellCheck is pinned too: the Dockerfile installs the Makefile's SHELLCHECK_VERSION from its release archive by digest instead of Debian's copy; TestShellCheckPinMatchesEverywhere holds Makefile, CI and Dockerfile equal.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K2-6; checked with grep).
- 2026-11-10 — added the pinned npm audit tool and its requested registry domain; verified the
  Dockerfile, Make target and project egress request, without changing host approval.
- 2026-11-06 — each gate gets its own `run.*` folder in the memory folder, removed on exit and swept
  when hours old; a TMPDIR the gate has is kept; a filtered launch takes only the planned tmpfs, once
  (follow-up to task 2026-11-05-find-why-go-race-tests-run-several-times-slower).
- 2026-11-06 — Docker boxes mount a tmpfs at `/tmp/coop-gate`, and `coop-gate-slot` points `TMPDIR`
  and `GOTMPDIR` at it (task 2026-11-05-find-why-go-race-tests-run-several-times-slower).
- 2026-11-06 — a gate inside a gate runs in the outer gate's slot, and check-local's tests take a
  slot (task 2026-11-06-make-gate-slots-re-entrant-and-cover-check-local).
- 2026-11-06 — every box mounts `coop-gate-slot` on the same slot files, and the fork merge gate runs
  under it (task 2026-11-05-limit-concurrent-full-gates-for-every-project-s).
- 2026-11-05 — `make check` takes a host-wide gate slot from the shared cache volume (task
  2026-11-05-run-only-a-few-full-gates-at-once-across-a-host).
- 2026-10-18 — the Dockerfile comment now says storage.googleapis.com is allowed and the host fill is
  the fallback; the owner chose to fix it now and rebuild once.
- 2026-10-17 — storage.googleapis.com is allowed, not blocked: `.agent/project.yaml` has granted it
  since 21e0fb08, so a box fetches the large zips itself and the host fill is only the fallback.
  Rewrote that paragraph, the description and the index line against `.agent/project.yaml` and
  21e0fb08; the matching .agent/Dockerfile comment waits for the Dockerfile's next real change.
- 2026-10-16 — the analyzer module moved to `tools/staticcheck.mod` when co:op's box images dropped
  their Go tools stage; a root test now holds this Dockerfile's pins to the Makefile's. The
  storage.googleapis.com paragraph is left to the queued stale-cards task: `.agent/project.yaml`
  allows that host since 21e0fb08.
- 2026-10-15 — the locked client image does carry the asdf binary (only its shims are off `PATH`);
  the code reference names `boxEnvNote` instead of a line range.
- 2026-11-08 — caches are per project, so gate slots now hold per project and its forks.
- 2026-10-09 — documented the shared analyzer graph and V5 importer compatibility; Go1.27.2 keeps
  current security fixes without retaining an older compiler just for lint.
- 2026-10-07 — created with the Dockerfile and the Go egress rules (task 2026-10-07-give-this-repo-s-filtered-boxes-go-and-the-gate).
