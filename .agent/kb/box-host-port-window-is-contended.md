---
name: box-host-port-window-is-contended
description: coop's deterministic serve host ports sit inside the OS ephemeral range, so any process can be holding one — publishing is best-effort, and a test must never claim one for real
subsystem: box
sources: [internal/project/project.go, internal/cli/acp_serve.go, internal/cli/acp_serve_watch.go, internal/box/run.go, internal/box/services_note.go, internal/box/filtered_services.go, internal/box/filtered_launch.go, internal/forkspace/execution.go, internal/runtime/docker_lifecycle.go, internal/box/publish_test.go]
updated: 2026-12-28
---

`project.HostPortFor` hashes repo+key into `[hostPortBase, hostPortBase+hostPortSpan)` = **[20000,
60000)** (the `hostPortBase` and `hostPortSpan` constants in internal/project/project.go). The
window dodges the common dev ports (3000/5173/8080) but OVERLAPS the OS ephemeral range — macOS
49152-65535 (`sysctl net.inet.ip.portrange`), Linux 32768-60999 — so roughly a quarter of it is also
what the kernel hands out to any process asking for an ephemeral port. A coop-assigned host port can
therefore be occupied at any moment by something unrelated: an `httptest` server in another test
binary, a browser socket, anything.

That is why publishing is best-effort. `servePublicationPlan` (internal/box/services_note.go) probes
each port once, and `appendPublish` (internal/box/run.go) applies that plan: when a port is taken it
still exports `COOP_SERVE_URL_<port>` — the assigned URL is stable workspace discovery — but drops
the `-p` mapping for that box. The stderr warning `Could not publish box port P` with
`Host port N is already in use.` is NORMAL output of that branch, not a failure. Under
`go test ./...` (packages run in parallel, one process each, stderr interleaved) it can appear next
to an unrelated test's `--- FAIL` and read like its cause. A filtered box decides the same way in
`filteredPublish` (internal/box/filtered_services.go), for its gateway controller's `-p` options;
`launchServePlan` hands the agent's note that plan, so a filtered launch never probes twice.
Run writes that note (`filteredServicesNote`) into every agent's instruction file, the consult
lead's included, before the filtered branch mounts them; the open path appends `servicesNote` later,
once its sidecars started.

A port probed free is not a port Docker bound. A filtered box probes while it plans and Docker binds
the port only when the gateway controller starts, after service preparation that can wait on another
command. Two `coop run` started together in one checkout both probed free, and Docker answered the
second controller's start with a 500 (`Bind for 127.0.0.1:N failed: port is already allocated`,
container still `created`), which coop printed as `Docker container mutation failed; outcome
unknown`. So the probe of a filtered box takes the workspace's publish claim first
(`claimedPortFree` over `forkspace.ClaimServePublish`, a lock that never waits) and the box keeps it
until its cleanup: while one box holds it, another box of that workspace publishes nothing and
starts anyway. Editor-session boxes and boxes beside a dev server (`ServeBinds`, up-serve card) claim nothing. An open box (`appendPublish`,
`docker run -p`) takes no claim; Docker's client prints its own refusal there. When Docker still
refuses a helper's start, `runtime.StartContainer` returns `ErrDockerStartRefused` (with
`ErrDockerPortTaken` when the reply said so) only after it observed the container never ran, and
`refusedHelperStart` words it with the ports from coop's plan; Docker's text is never printed. On
OrbStack a port held by a host process does NOT make the start fail (measured 2026-12-13: the
container starts and the forward is simply absent), so only another container's port produces the
refusal there.

**The trap:** never claim an assigned host port for real in a test. `servePublicationPlan` and
`appendPublish` take the probe as a parameter (`free func(int) bool`, `hostPortFree` in production)
exactly so the publish decision is testable without binding anything; `hostPortFree` itself is
covered on an OS-assigned `:0` port. A test that binds `project.HostPort(repo, …)` is a
cross-package flake waiting to happen — and its "port busy → skip" guard is worse than the flake,
because then the check quietly stops running.

An editor session does not race its own boxes for these ports. Its supervisor forwards each stable
port to the live box (`internal/cli/acp_serve.go`), and every box publishes on a private port the
supervisor picks (`RunSpec.ServeBinds`), so a warm box holds nothing a person could reach and a switch
keeps the same URL. The supervisor runs one watcher in the live box over `docker exec -i`, reading
`/proc/net/tcp` (`internal/cli/acp_serve_watch.go`), and listens on a stable port only between that
watcher's `up` and `down` for it (`served`); `follow` gives every port back when the thread moves to
another box. So an idle session never blocks a host server on the same port (emisar's `./run serve`
binds its portal URL there). Something else on the port when the box server starts is said in the
thread with no link, and the 5 s retry runs only while the box still serves. The watcher never connects
to the box port, because a dev server would log that.

## Changelog
- 2026-12-28 — a box beside the project's dev server publishes on private ports and claims nothing.
- 2026-12-13 — two filtered boxes started together no longer both publish: the probe takes a
  workspace claim held until cleanup, and a refused helper start names the helper and the port.
- 2026-11-27 — an editor session takes a stable port only while its live box serves it, so an idle
  session no longer blocks a host server on that port.
- 2026-11-17 — the filtered note is now actually written (it was only reached from tests), and the
  consult lead's file gets it too.
- 2026-11-03 — an editor session now owns its stable ports and forwards them to its live box.
- 2026-11-03 — added the filtered box's own decision, now the one its agent's note reads.
- 2026-10-17 — replaced line-number citations with `hostPortBase`/`hostPortSpan`,
  `servePublicationPlan` and `appendPublish`; corrected the quoted stderr line to the current
  `ui.Warning` ("Could not publish box port P" / "Host port N is already in use."), and noted that
  the probe now runs once in `servePublicationPlan` (internal/box/services_note.go, added to
  sources) before `appendPublish` applies the plan.
- 2026-08-10 — created while removing the real bind from `TestAppendPublish`, traced from a
  `host port 53231 (for :5173) is in use` line seen during a parallel `-race ./...` run. Verified
  the window against the constants in internal/project/project.go and the macOS range via
  `sysctl net.inet.ip.portrange`.
