---
name: coop-setup
description: Configure and verify a repository inside a co:op box after onboarding. Use for the initial setup task, missing tools or services, or resuming setup after a host rebuild or approval.
---

# Verify the project in its box

co:op runs you in a Linux container with the checkout mounted. The host owns the
runtime, builds, credentials and approvals. Work in the current checkout or fork.
Use the `coop-tasks` tools here. The `coop` commands below are for the host.

## Start with the existing setup

Read the project instructions and `tasks_get` for the task, including prior results
and pending checks. In an interactive session claim the task with `tasks_claim`
before working. A loop assigns it to you. Check Git status and preserve unrelated
staged and unstaged work.

Read the README, CI jobs, version pins, manifests, lockfiles and existing co:op
settings. Identify the working directory, actual check command and deliverables of
each independent component. Use the project's install and test commands. Check
installed versions and try the existing setup before changing it. If it passes
the applicable checks and smoke tests below, go straight to recording evidence.

## Fix only demonstrated setup gaps

- **Tools.** Follow the project's pinned versions and lockfile installer. Put
  missing runtimes in the root `.tool-versions` when the image uses asdf. Match
  CI's native packages in `.agent/Dockerfile` or `box.dockerfile`. For a filtered
  build inherit `ARG COOP_BASE_IMAGE=coop-box` then `FROM ${COOP_BASE_IMAGE}`.
  Return to `USER node` after privileged install steps. Check the Dockerfile's
  `.dockerignore` for needed inputs. Keep secrets and unrelated files out of the
  build context. Project builds have ordinary network access.
- **Storage.** Downloads under `~/.cache` survive runs. Use `box.private` in
  `.agent/project.yaml` for checkout-relative Linux outputs like `node_modules`
  that must stay separate from host files. Each fork gets its own private volumes.
  Use named Compose volumes for service data. Development data can persist across
  runs. Loop and editor stacks have their own lifetimes. Never depend on seeded
  host data or reset a shared database. If a program starts slowly or times out
  because it commits to disk often, see
  https://coop.dryga.com/box.html#scratch-databases-and-devshm.
- **Layout.** List independently managed members under top-level `subprojects`
  when they have their own `.agent/tasks/` queues. They share the root box,
  configuration and skills. Keep cross-component work in the root queue.
  Set top-level `gate` to the project's verified in-box merge check. Use
  `gate_sources` for custom files that implement it. Preserve stronger checks.

### Services and access

Reuse compatible services in `.agent/compose.yml` or `box.compose`. Add only
dependencies the tests or app use. Match CI's image versions, extensions,
startup dependencies and a bounded `healthcheck` that probes readiness. Test a
real connection from the box. A running container alone proves little.

Use images, inline nonsecret `environment`, named volumes or necessary repo
binds relative to the Compose file. co:op rejects `build`, `env_file`, privileged
mode, host networking, Docker sockets and non-loopback publishing. A filtered
box reaches approved services by service name and internal port. For example,
even if the host uses port 15432, a Postgres service named `db` listens at
`db:5432`. Configure the application separately. Merge only needed settings
into the existing `.agent/project.yaml`. This example assumes filtered networking
and an application that uses the standard Postgres variables.

```yaml
box:
  env:
    PGHOST: db
    PGPORT: "5432"
  egress_rules:
    - to: {service: db}
      protocol: tcp
      ports: [5432]
```

For external HTTPS use the exact domain, `protocol: tls` and `ports: [443]`.
Explain the purpose of each destination. Keep the existing network policy.
Filtered runs start only services covered by approved rules. Offline runs start
none. Use `uses` for a dev server supplied by another co:op project.

Infer variable **names** from code, schemas, CI and docs. Keep nonsecret defaults
in `box.env`. Never read, log or commit credentials or copy host environment files.
Git ignores do not hide files from a box. Use `.coopignore` for extra hidden
paths. For a supported HTTPS header token, ask the host to use `coop secrets add`
and review narrowly scoped `box.secrets` rules. The box gets a placeholder.
Escalate raw credential requirements without requesting the value.

## Prove what this project delivers

Run the required install, build, tests and checks in the final box. Exercise each
applicable component with safe local data. Choose equivalent proof for other types.

| Component | Evidence to record |
| --- | --- |
| Web UI | Start the app, exercise a real page and save a screenshot under the task's `screenshots/<view>/v1.png`. Use the project's browser tooling. |
| API or worker | Exercise an endpoint or submit a test job. Verify the response or observable result. |
| CLI | Run a representative command against a fixture and check output and exit status. |
| Library | Run its tests and exercise the public interface through a test or example. |
| Infrastructure | Run local validation or a sandboxed test. Avoid deployments and changes to live resources. |

Only a browser UI needs a browser and screenshot. For a server the host should
reach, set top-level `serve.command` and `serve.ports`. Bind to `0.0.0.0` inside
the box. Test the internal port locally. The host can use `coop up --serve`.
Both `serve.command` and `gate` split into arguments. Use a script for shell logic.

## Pause, resume and finish

1. Log commands, working directories, results and evidence paths with
   `tasks_append_log`. Explain inapplicable checks. Keep `tasks_set_subtasks`
   current with the full checklist. A failing or skipped required check stays
   open. For unrelated application failures, record a reproducer and the next
   action in the task, report the blocker and leave the task open. Preserve
   product code and test expectations.
2. If a host action is needed, leave the candidate uncommitted. Identify the
   checkout or fork, changed inputs and exact action. Examples include reviewing
   a Dockerfile and running `coop build`, reviewing rules with `coop approve`,
   or starting a fresh box for changed mounts. Call `tasks_update_state` with
   `id`, `done_so_far`, `next_action` including pending commands, `traps` and a
   one-line `needs_host`. Stop. Use `tasks_block` for a decision only.
3. The host acts in the affected checkout and runs `coop tasks resume <id>`
   when ready. Resume in a fresh box for changed images, mounts or access.
   Reread the task and checkout changes. Verify the new tools,
   access and services, then rerun the required checks on the final setup.
4. If setup changed, document missing commands in the project instructions.
   Verify after final edits and refresh `tasks_update_state` before committing
   only your setup changes once with a `Coop-Task: <id>` trailer. If everything
   already worked, leave the checkout unchanged and record why with evidence.
   Save the final `done_so_far` and `traps` with `tasks_update_state`.
5. Call `tasks_complete` with `id` and `unrun_checks: []` only after all required
   checks pass and every subtask is checked. For a verified unchanged checkout
   in an **assigned loop**, also send `outcome: "already_satisfied"`, `reason`
   and `evidence` as strings. In **interactive chat**, log the reason and evidence and
   omit `outcome`. Never create an empty commit.
