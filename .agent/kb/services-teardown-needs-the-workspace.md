---
name: services-teardown-needs-the-workspace
description: sibling-service teardown is driven by the workspace's own compose file, so stopping services after deleting the workspace is a silent no-op
subsystem: box/services
sources: [internal/box/session_services.go, internal/box/run.go, internal/sessionsvc/workspace.go, internal/sessionsvc/service.go, internal/box/services.go, internal/box/repo.go, internal/box/controller_runtime.go, internal/forkctl/rm.go, internal/forkctl/merge.go, internal/cli/fork_cmd.go, internal/forkspace/create.go, internal/cli/services_cmd.go]
updated: 2026-12-24
---
Sibling services are brought up per box (`box.Run` → `startServicesFileContext`) and are deliberately
**not** brought down when a box exits: the stack is idempotent and reused across iterations, so a
loop doesn't pay Keycloak's startup on every task. Persistence across boxes is correct.

Local shells and commands can use a private checkout. When both Compose
files match and no service mounts project files, use the original project for
service admission, network and cleanup. The stack started by `coop up` owns
its named volumes. Keep its frozen definition through filtered URL generation.
A stack with project binds still belongs to the private checkout. Host port
allocation and the cache stay with the visible workspace in either case.

What is NOT correct is persistence past the WORKSPACE. Teardown is driven by the workspace's own
compose file:

```go
DownServices(rt, workspace, policyRepo, …) → project.Load(policyRepo) → ComposeFileAt(workspace, p.ComposeRel())
// ComposeFileAt returns "" when the file is missing/empty  →  DownServices returns nil, doing NOTHING
```

So teardown after `os.RemoveAll(workspace)` doesn't fail — it **silently succeeds having done
nothing**. Observed 2026-08-03: a fork's `keycloak` + `postgres` were still running five days after
`coop fork rm`, holding disk and a published port the whole time.

**The rule: stop services BEFORE the workspace is deleted.** `stopForkServices`
(`internal/forkctl/rm.go`) is the shared teardown, with `volumes: true` — a fork is disposable by
definition, and leaked volumes were a real share of the disk growth. Two paths run it before the
removal:
- `forkctl.DestroyFork`, for `fork rm` and `fork --fresh` (`internal/cli/fork_cmd.go`). Without
  `--force` a failed teardown KEEPS the fork: a service with a writable bind can still write to it.
  Do not "fix" this into best-effort; `--force` is the operator's way past it.
- `destroyLandedFork` (`internal/forkctl/merge.go`), for `fork merge` and `merge --all`. Its
  teardown is best-effort, since the work already landed, and it re-checks the landing approval
  after the services stop.

The ORDER is why the halves are split: the removal itself is `forkspace.Destroy`
(`internal/forkspace/create.go`, a leaf with no container runtime). Its sanctioned direct callers are
`destroyLandedFork` and the session discard below, each after its own teardown. Anything else that
reaches for `forkspace.Destroy` skips the teardown and re-opens this bug.

Two related seams behave correctly already and are worth copying rather than duplicating:
- A session's discard doesn't go through that wrapper. A controller job with no project runtime has
  no Work services to stop: its boxes never start the repository's services (`ControllerJob`), its project
  file must not decide or fail worker cleanup, and Compose refuses a non-local Docker endpoint such as
  a dind worker's `tcp://`. A job with a project runtime stops its labeled services first
  (`StopControllerServices` in `executeDiscard`). Either way `discardSessionWorkspace`
  (`internal/sessionsvc/workspace.go`) calls the leaf `forkspace.Destroy` directly on purpose,
  because teardown is already settled. A controller REVIEW may still start the candidate's
  `review.compose` stack; `box.Run` removes it itself when the box
  ends, by label (`StopControllerServices`), because the gate under review may have deleted or broken
  the file.
- `StopSessionServices` removes by immutable compose LABELS instead of the file, so an agent's
  interrupted edit to `compose.yml` cannot block cleanup. Prefer that shape when the file's
  trustworthiness — not its existence — is the risk.

`runtime.Runtime` is a struct, not an interface: guard with `rt.Name != ""`, never `rt != nil`.

`coop down` itself prefers the file but no longer depends on it: when the file is gone with
containers or volumes still labelled for the project, or when `DownServicesFile` returns
`ComposeRefused` (validation, an exposed temp dir), it removes the development stack with
`StopDevelopmentServices` — by the derived `com.docker.compose.project` label alone, the set
`compose down -p` removes — then exactly the reviewed `--delete-volumes` targets. No Compose command
runs on that path. A configured `box.compose` path that is missing with nothing left stays an error.
`stopForkServices` falls back the same way on `ComposeRefused` (`stopForkServicesByLabel`), with every
volume `ServiceVolumes` lists, since a fork's volumes go with it. A fork whose file is gone still gets
the silent no-op above.

Ordinary `coop down` also removes empty Compose-owned networks by exact project label after
successful Compose teardown. The original file does not declare the generated filtered-service
network, so Compose alone leaves it behind and repeated workspaces consume subnet allocations.
`DownServicesFile` freezes the daemon for both phases; network inventory, all-container attachment
inspection and non-forced removal honor that same endpoint/daemon. In-use networks and ordinary
data volumes remain; inspection/removal failures stay errors rather than false stop success.

## Changelog

- 2026-12-24. Checked session service lifetime under two sequential shell launches.
- 2026-11-27 — `stopForkServices` stops a fork's services by label when its Compose file is refused;
  `fork rm` used to keep such a fork without `--force`, and `fork merge` left its services running.
- 2026-11-27 — every teardown also removes the project's `coop-workspace` volume (the bind-backed volume
  service binds are subpaths of; removing it leaves the checkout alone), and `coop down
  --delete-volumes` does not list it as data.
- 2026-11-19 — `coop down` stops the development stack by its project label when the Compose file is missing or refused; it used to ask for the file back while the containers kept running.
- 2026-11-17 — corrected the destroy paths: `DestroyFork` serves `fork rm` and `fork --fresh` and
  keeps the fork when teardown fails without `--force`; merge's `destroyLandedFork` runs
  `stopForkServices` and calls `forkspace.Destroy` itself. The code block follows `DownServices`'
  `project.Load` + `ComposeFileAt`. Sources added.
- 2026-11-17 — a controller review's stack is now removed by label when its box ends; `compose down` refused once the gate had deleted the review file, and nothing removed the stack later.
- 2026-11-04 — the session service no longer downs services for a job-less session, which could never reach discard; the seam now says what each kind of job does.
- 2026-11-03 — `coop down` with no default Compose file says "No services to stop" and exits 0
  only when `box.DevelopmentServicesRunning` (a label query, not the file) finds nothing running,
  and with --delete-volumes no stored volume; otherwise it still asks for the file back, the one
  thing that can stop them. A missing `box.compose` path stays an error (29c, 29l).
- 2026-10-10 — actual ordinary down left an empty filtered override network. Reused project-scoped
  unused-network cleanup and pinned its runtime operations to the frozen teardown daemon; verified
  failed-before cleanup/context regressions, running/stopped attachment preservation and failure paths.
- 2026-09-28 — Ryker's dind worker (`tcp://` Docker) left six job sessions in discard_pending:
  discard ran the job repository's Compose teardown, which Compose's local-endpoint binding refused.
  Discard now downs services only for historical sessions; `StopSessionServices` (labels, plain
  runtime, best-effort compose path) was already safe there.
- 2026-09-27 — re-verified the start/teardown paths; removed the obsolete test-only
  EnsureServices wrappers from production, while box.Run still calls startServicesFileContext.
- 2026-08-25 — removed the retired Fleet prune path from the current destroy-path inventory;
  direct fork removal, merge, merge-all, and create rollback still share the same teardown-first
  choke point.
- 2026-08-10 — `destroyFork` moved out of `internal/cli` with the rest of the fork lifecycle and is
  now exported as `forkctl.DestroyFork` (`internal/forkctl/rm.go`); the ordering, the `volumes: true`,
  and the best-effort logging are byte-identical. Every destroy path still funnels through it —
  `fork rm`/`fork merge`/`merge --all`/fleet prune were all inside `internal/forkctl`, and
  `internal/cli`'s `--fresh` rollback calls the exported one.
- 2026-08-09 — re-verified after the sessions extraction: the discard path is now `internal/sessionsvc/workspace.go` calling `forkspace.Destroy` DIRECTLY (its `destroyFork` call always passed a zero runtime, so the wrapper was doing nothing for it), which makes the ordering rule above explicit — the service downs the services itself, first.
- 2026-08-09 — re-verified after the `internal/forkspace` extraction: the workspace removal moved to
  the leaf (`forkspace.Destroy`), the service teardown deliberately did NOT, so cli's `destroyFork`
  is now the wrapper that keeps the order. `TestDestroyForkStopsServicesBeforeRemovingTheWorktree`
  stays in `internal/cli` because it is the ORDER it proves.
- 2026-08-03 — created: removed forks were leaving their compose stacks running because teardown ran after the worktree was deleted, where the missing compose file made it a silent no-op.
- 2026-09-05 — the session discard calls `forkspace.Destroy` directly (not `forkctl.DestroyFork` with a zero runtime); re-verified against workspace.go.
