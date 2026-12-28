# Contributing

To build co:op from source, clone the repo and run `make install`:

```bash
git clone https://github.com/AndrewDryga/coop
cd coop
make install
```

`make install` puts the binary at `~/.local/bin/coop`. `make check` is the gate. CI runs the same
checks from the Makefile on separate runners.

## Layout

co:op is a single static Go binary plus a config folder. The main packages:

```text
main.go               entrypoint
internal/agent/       one file per coding agent (antigravity/claude/codex/grok): commands, resume, MCP, defaults, packages
internal/box/         the engine: secret-shadowing mounts, git env, image selection, container run
internal/acpproxy/    the ACP session proxy: survives box restarts, replays the handshake, coop's editor hooks
internal/consult/     read-only peer consultation instructions + wrapper
internal/preset/      orchestration presets (.agent/presets/<name>/preset.yaml): roles, ladders, routing
internal/project/     .agent/project.yaml — subprojects, serve ports, box, review, services, gate
internal/mcp/         one mcp.json → Antigravity / Claude / Codex / Grok native configs
internal/session/     durable local remote sessions: idempotent operations, FIFO turns, events, recovery
internal/sessionsvc/  the remote-session service ON that store: immutable jobs, Unix API, isolated ACP, workspaces, review, publication
internal/scaffold/    `coop init` templates + the workflow skills (embedded in the binary)
internal/tasks/       the task queue: folder states, claims and leases, review and completion
internal/loop/        the unattended engine behind coop loop (loop.yaml is read by internal/loopcfg)
internal/forkctl/     a fork after launch: supervision, review, merge, rm (layout in internal/forkspace)
internal/acpctl/      the ACP control plane: account rotation, warm sessions, resume
internal/cli/         command dispatch, launching boxes and forks, doctor
internal/config·runtime·ui/   settings · runtime detection · terminal output
install.sh            the curl one-liner: download the prebuilt binary onto PATH
```

## Local checks and the broad gate

While you edit, run the smallest owner that covers your change:

```bash
make check-local SCOPE=rules     # KB cards and rules
make check-local SCOPE=docs      # docs, package assertions, site content and comment alignment
make check-local SCOPE=agent     # adapters and their reverse consumers
make check-local SCOPE=runtime   # runtime, network packages and their reverse consumers
make check-local SCOPE=sessions  # session store/service and their reverse consumers
make check-local SCOPE=tasks     # internal/tasks and its reverse consumers
make check-local SCOPE=connector # worker connector and its reverse consumers
make check-local SCOPE=cli       # CLI, entrypoint and docs generator
```

Pick the scope yourself. The Makefile doesn't infer it from your changes. For a quick boundary
check, use a focused `go test ./internal/<owner> -run <TestName>`.

A missing or unknown scope falls back to the full gate. Changes to modules, toolchains, build
tags, shared foundations, subprocess fixtures and workflows need the broad gate, so don't guess an
owner for them.

The tasks scope is `internal/tasks`, not every task-related package. Shared primitives such as
`taskstate`, `taskchannel`, `safefile`, `config`, `forkspace`, `egress` and process identity use the
broad gate.

Run `make check` once, when your code change is complete, not after every small edit. Review can
continue while it runs, but a check that's still pending isn't a pass.

`make check` runs the static owner first, then the test owners in parallel, each writing its own
log into that run's folder under `.agent/gate/`. A pass prints one line, and a failure prints the
log's tail and path.

Only two `make check` runs at once for the project and its forks: the gate holds a slot in
`~/.cache`, which is the project's shared cache volume in a co:op box. On the host it takes one of
the host's own two slots. A third gate says it is waiting for another gate and starts when one
finishes. Its timeouts start only then.

`make check` leaves out `check-unit`, because the race owners run the same packages and tests under
the race detector. CI runs these jobs on every push to main, pull request and release tag:

| CI job | Runs | Go cache |
|---|---|---|
| one per owner in the Makefile's `CI_OWNERS`, including `check-unit` | `make <owner>` on its own runner | downloaded modules and compiled Go objects. Only pushes to main save to it. |
| doctor | `make doctor` and `make box-runtime-e2e` | its own, saved the same way |
| network-runtime | `make live-qualification QUALIFY_SUITES=network-runtime-e2e OUT=<folder>` | its own, saved the same way |
| review-writes | `make review-writes-e2e` | its own, saved the same way |
| image-vuln | `make install-trivy` and `make image-vuln` | its own, saved the same way |

The doctor, network-runtime, review-writes and image-vuln jobs stay out of `make check` because they need Docker.
The required `check` status waits for every job, and a failed, cancelled, skipped or missing job
can't pass it. Behavioral tests always rerun. The release publisher starts fresh, without that
cache or imported artifacts.

Before GoReleaser publishes a tag, the release job runs two commands:

1. `go run ./tools/releasenotes notes <tag>` refuses a tag that isn't the checked-out commit or
   whose CHANGELOG.md section isn't finalized. Otherwise it prints the tag's section of
   `.github/release-notes.md`, the short summary the release commit carries, as the release notes.
2. `go run ./tools/releasenotes verify-remote <tag>` refuses if origin's tag changed since
   checkout.

To see the notes before a release, run `notes` on a freshly tagged commit.

The unit tests use these programs:

| Programs | When |
|---|---|
| Go, `git`, `git-lfs`, a POSIX `sh` and the standard utilities in the Makefile's `TEST_HOST_PROGRAMS`, which macOS and Linux ship | always: they're required |
| `jq`, `node`, `shellcheck`, `ssh-keygen`, `bash`, `zsh`, `expect`, `script`, `flock`, `cloc`, `sha256sum`, `shasum` | when they're installed. If one is missing, the test skips and reports which program. |

CI's `check-unit` runs the tests with only the required programs on PATH, so a test that needs
another program and doesn't skip fails there. The race owners can't repeat that locally, so run
`make test-minimal-path` yourself when a test starts using a program.

The gate needs these tools:

| Tool | Pinned by | Install it with |
|---|---|---|
| `staticcheck` | `tools/staticcheck.mod` | `make install-staticcheck` |
| `deadcode` | `tools/staticcheck.mod` | `make install-deadcode` |
| `govulncheck` | `GOVULNCHECK_VERSION` in the Makefile | `go install golang.org/x/vuln/cmd/govulncheck@$(make -s govulncheck-version)` |
| `shellcheck` | `SHELLCHECK_VERSION` in the Makefile | `make install-shellcheck`, which installs the release to `~/.local/bin` after checking its digest |
| npm | `NPM_VERSION` in the Makefile | `make install-npm` |
| `git-lfs` | no pin | `brew install git-lfs` (macOS) or `apt-get install -y git-lfs` (Debian) |

A missing or wrong-version tool fails the gate and prints the command that installs it. The gate
never skips a check silently. CI and this repository's own box (`.agent/Dockerfile`) install the
same pins. co:op's box images ship neither `staticcheck` nor `govulncheck`.

`make deadcode` fails on a production function that no program in the module calls, so only tests
do. Move a helper only its own package's tests call into a `_test.go` file. A function that other
packages' tests need goes in `tools/deadcode-allowlist.txt` with the reason.

`.tool-versions` pins the exact Go toolchain, so an asdf user and co:op's own box get the
repository's required `go` and `gofmt` version automatically. CI reads the version from `go.mod`.

[AGENTS.md](AGENTS.md) is the contract every agent in this repo follows. One implemented task is
one commit, and the commit message ends with a `Coop-Task: <id>` trailer, where the id is the
task's folder name.

### Bundled-client and image vulnerabilities

`make npm-audit` audits the committed client lockfile, including optional platform packages,
without installing dependencies, running lifecycle scripts or changing the lock. It is part of
`make check`. HIGH/CRITICAL findings, registry errors and a missing/wrong npm version fail it.
Existing filtered development boxes need the requested `registry.npmjs.org:443` egress approved
through the normal host approval flow before this check can reach the advisory service.

To scan the images, run these with Docker available:

```bash
make install-trivy
export PATH="$HOME/.local/bin:$PATH"
make image-vuln
```

`make install-trivy` installs the pinned scanner into `~/.local/bin` after checking its reviewed
release SHA-256. `make image-vuln` builds and scans the current ordinary base, locked-client,
network and filesystem images by immutable image ID. It does not change network approval or
qualification. Builds use only release-owned embedded sources. Reports and build logs go into a
fresh folder under `.agent/image-vuln/` (override with `OUT=<directory>`). CI retains these as
artifacts even on failure.

The image check fails on:

- HIGH/CRITICAL findings with a published fixed version, except the ones `tools/imagevuln/waivers.go`
  accepts until a set date
- build, scanner or database errors
- missing expected package inventories

Findings without a published fix remain in the full JSON reports and visible per-image counts.
They do not fail this policy. Passing the policy does not mean an image is vulnerability-free.
No vulnerability ignore file or ambient Trivy configuration is applied. The filesystem image
carries its runtime C library inventory. The check also requires Go binary inventories and the
installed direct npm packages at their pinned versions. The separate lock audit includes packages
for other platforms. Each image scan covers the Docker daemon's native architecture.

A clean scan covers the packages Trivy can identify. It does not prove the absence of flaws in
bundled native binaries, establish exploitability of advisory matches, or replace provider-client
qualification. Updating pins still follows the provider-client qualification procedure.

## Test layers

| Layer | Targets | What they prove |
|---|---|---|
| Local iteration | `make check-local SCOPE=<owner>` | the docs or rules checks, or an owner's checks and its reverse consumers |
| Blocking | `make check` | formatting, vet and Staticcheck (both with and without the test build tags), ShellCheck, `go build ./...`, govulncheck, the npm lockfile audit, unit tests under `-race` (CI also runs them plain, with only the required host programs on PATH), deterministic provider process E2E, tagged process-control races, generated docs, rules cards, maintenance tools, and comment alignment. Needs no runtime or credentials |
| Focused deterministic | `make provider-scripted-e2e` · `make acp-scripted-e2e` · `make live-process-control` | provider CLI, loop and fork policy, ACP switching and recovery, and live-harness contracts, all with fixtures |
| Runtime boundary | `make doctor` · `COOP_RUNTIME=docker make box-runtime-e2e` · `make review-writes-e2e` · `make network-runtime-e2e` · `make task-channel-e2e` · `make private-folders-e2e` · `make ssh-channel-e2e` · `make filesystem-runtime-e2e` | real box isolation, process reaping and signal forwarding, report-only review mounts, filtered networking, the in-box task channel (in the image `coop build` makes, and CI runs it daily), box.private volumes under both secret protections (in the image `coop build` makes, and CI does not run it), the SSH agent channel (builds the gateway image, and CI does not run it), and the filesystem guard (needs an APFS Docker runtime and `COOP_FILESYSTEM_CLIENT_IMAGE` set to a locally built client image, and CI doesn't run it). For the Apple Container suite, see below |
| Pinned clients, offline | `make native-roles-e2e` · `make skills-e2e` · `make mcp-e2e` | each pinned client's own role, skill and MCP handling, with no network, in the locked image `coop net setup` builds. No credentials or model calls |
| Upstream compatibility | provider live targets [below](#live-provider-suites) · `make acp-e2e` | installed CLIs plus isolated credentials. Opt-in, and they consume quota |

The deterministic provider suite, `make provider-scripted-e2e`, runs the real co:op CLI across its
box and runtime boundary, with strict fixtures that match the native commands and output of
Antigravity, Claude, Codex and Grok. It tests how the target, account, model and effort propagate,
all directed fallback pairs, and rate, auth and output failures. It also covers cancellation, loop
audit stages, the detached-fork lifecycle, and session lookup, telemetry and cleanup.

Its fake runtime checks how co:op assembles a run, not container enforcement, which `make doctor`
and `make review-writes-e2e` cover. If the suite fails, rerun the printed subtest with `-v` and
read its bounded, redacted trace.

The security-critical logic, which lists the secrets (`internal/box/mounts.go`) and assembles the
run arguments (`internal/box/run.go`), is pure code, and its unit tests need no runtime.
`coop doctor` proves the whole thing end to end against the real box.

`make network-runtime-e2e` is the evidence behind the [network support matrix](docs/networking.md).
It builds the locked client and gateway images, which is slow on a Docker daemon that lacks them,
then runs real filtered boxes to test allowed and refused traffic and the receipts that record it, a
lost guard, every transport the rule grammar accepts, and the cleanup of a run whose supervisor was
killed.

Docker CI runs this suite separately from `make check`. It keeps its records in a new folder that
only you can read and prints that folder's path. To choose the folder, set
`COOP_NETWORK_TRIAL_STATE` to an absolute path of a new folder, or of one only you can read. Never
point it at co:op's own network state. Its fixture container has a fixed name, so run one copy per
Docker daemon at a time.

The suites' own targets pass when a test skips because the host lacks something it needs.
`make live-qualification` runs the filesystem and network suites as a qualification of the host: it
fails when a test skips that `tools/livequal/allow-<GOOS>.txt` doesn't name, when a test fails, and
when no test runs. It writes `qualification.log` and `summary.md` into `OUT` (by default
`.agent/qualification`) for a task artifact to keep as they are. `QUALIFY_SUITES=network-runtime-e2e`
runs one suite.

### Apple Container checks

On an Apple silicon Mac with macOS 26 or later, install [Apple Container](docs/install.md#container-runtimes)
and start its service. Use a clean test machine. From the repository root, run

```sh
export COOP_RUNTIME=container
go build -o ./coop .
./coop net setup
./coop doctor
make live-qualification OUT="$(mktemp -d)"
```

This builds the kernel and images, then checks real VMs, project services, file access, SSH
and the bundled clients. The tests download images and check HTTPS. They need no provider account.

The [Apple Container workflow](.github/workflows/apple-container.yml) runs macOS tests and
compiles the live suites on relevant pushes and pull requests. The hosted job starts no VMs.
The live job runs only on main after the hosted checks pass. To enable it, restrict the
`coop-apple` runner group to this workflow on main and set the repository variable
`COOP_APPLE_VM_CI=true`. Use a disposable Apple silicon runner with `jq`, a running Apple
Container service, no containers and no credentials. Discard it after each job.

## Live provider suites

The live suites are opt-in, and they check compatibility with the provider CLIs currently installed
in the box:

```bash
make provider-live-e2e COOP_LIVE_TARGETS='codex,antigravity@work'
make provider-live-e2e COOP_LIVE_TARGETS='claude:opus/high@personal'
make provider-live-e2e-all
make provider-live-e2e-all COOP_LIVE_TARGETS='antigravity,claude@backup,codex,grok'
make provider-resume-live-e2e COOP_LIVE_TARGETS='codex,antigravity@work'
make provider-resume-live-e2e-all
make provider-loop-live-e2e COOP_LIVE_TARGETS='codex,antigravity@work'
make provider-loop-live-e2e-all
make provider-consult-live-e2e COOP_LIVE_TARGETS='antigravity,claude,codex,grok'
make provider-consult-live-e2e-all
make provider-delegate-live-e2e-all
make provider-network-live-e2e-all
make provider-accounts-live-e2e-all
```

An explicit list uses co:op's normal target syntax. `all` is strict mode: its list of providers
comes from the registry, every provider must be attempted and must pass, and a missing prerequisite
can't skip a provider. To select non-default accounts in strict mode, pass an explicit list of
every provider in registry order.

Once a provider request starts, auth errors, rate limits, timeouts, wrong output, repository or
source changes and incomplete cleanup all count as failures. Most probes make one attempt. Resume
and network have fixed stages, and account recovery permits exactly two work launches. No suite
deliberately exhausts quota.

| Live target | Model sessions / minimum calls | Stable summary prefix |
|---|---:|---|
| `provider-live-e2e` | 1 per provider that passes its prerequisites | `COOP_PROVIDER_LIVE_SUMMARY` |
| `provider-resume-live-e2e` | 2 per provider that passes its prerequisites | `COOP_PROVIDER_RESUME_LIVE_SUMMARY` |
| `provider-loop-live-e2e` | 1 writable task per provider that passes its prerequisites | `COOP_PROVIDER_LOOP_LIVE_SUMMARY` |
| `provider-consult-live-e2e` | 4 peer sessions for a complete ring, and no lead sessions. Tool use may add upstream turns | `COOP_CONSULT_LIVE_SUMMARY` |
| `provider-delegate-live-e2e-all` | 4 peer sessions. Each must create exactly its requested file, without staging or committing | `COOP_DELEGATE_LIVE_SUMMARY` |
| `provider-network-live-e2e-all` | 3 stages per provider: prompt, native resume and a controlled shared MCP tool call through filtered networking | `COOP_PROVIDER_NETWORK_LIVE_SUMMARY` |
| `provider-accounts-live-e2e-all` | at most 2 work launches per configured compatible pair: rejected first account, successful second account | `COOP_PROVIDER_ACCOUNTS_LIVE_SUMMARY` |
| `acp-e2e` | depends on the scenario, which can start the adapter several times | none (strict test output) |

Each run gets a disposable repository, disposable HOME and XDG roots, and access-only copies of the
credentials, and it inherits no instructions, MCP configuration or session history. It has a hard
deadline and bounded cleanup, and the harness fingerprints the source credentials before and after
the run.

A read-only suite must leave the repository unchanged, a delegate suite must produce the exact
output, and a task suite must leave committed work bound to its task. The suites never keep raw
provider output, paths, accounts, tokens or anything that can refresh a sign-in. These targets stay
outside `make check` because every provider that passes its prerequisites consumes real quota.

A suite's summary line starts with its stable prefix and reports one of these results:

| Summary result | Action |
|---|---|
| `missing_runtime`, `missing_image`, `missing_cli`, `missing_credential` | Install, build or sign in as needed, then rerun. No paid request started. |
| `credential_refresh_required` | Sign in to the selected account again. The access token copied for the run would expire before the deadline. |
| `credential_not_portable` | Select a portable provider credential, one that isn't tied to this host. |
| `not_configured` | Account recovery only: fewer than two accounts are configured for that provider. This result makes no claim about recovery. |
| `ring_prerequisite` | Fix the reported prerequisite. The consult ring started zero paid calls. |
| `failed` with `attempted=true` | Treat it as a compatibility failure in the upstream CLI or provider. Reproduce the syntax or policy problem with the deterministic fixture. |
| `repository_changed`, `source_changed`, `cleanup_failed`, `harness_failed` | Treat it as a local isolation or harness defect. These results override provider success. |

Account recovery, `make provider-accounts-live-e2e-all`, runs the real loop controller on one task,
with preflight, review and peers disabled and a hard cap of two work launches. The suite selects two
different configured accounts of the same credential family, in account-name order, and proves that
both copies are portable. Then it replaces only the first copy with invalid synthetic credentials.
It doesn't change or refresh the source accounts, and it doesn't test every account combination.

To succeed, the run needs a recorded authentication failure on the first account, successful task
completion on the second account, and exactly one commit bound to the task. `not_configured` isn't a
pass, and a configured pair that's unsafe, expired or incompatible fails. Provider tool use may
require multiple upstream turns.

`make acp-e2e` applies the same credential and runtime boundary to installed ACP adapters, and it
fails on every skip. Use `make acp-scripted-e2e` for injected limits, malformed responses,
switching, fallback and replay cases that shouldn't spend live quota.

## Checking the pinned clients

Run the offline client probes before any live suite. They call no model, so a failure there costs
nothing. Offline MCP (`make mcp-e2e`) covers Codex and Grok. Only the live network suite
proves Claude's shared MCP route, and it requires a shared MCP tool call from every provider.

After a client pin changes, run the smallest live suite it affects, once you know that suite's scope
and billing. Clear `COOP_IMAGE` and `COOP_BASE_IMAGE` (in the shell and in coop.conf) first. An
open-network suite runs whatever image they select, so it wouldn't test co:op's own pinned clients.

No report is saved. A live run proves that run only, and a missing run stays unverified, never
waived. Builds, CI and releases make no model calls and never wait for a live run.

The [pinned clients KB](.agent/kb/provider-client-qualification.md) covers the locked clients, the
conformance rows and the procedure for bumping a client.

## Adding a provider

1. Register its production `Agent`.
2. Implement `LiveCredentials`, which the compiler requires.
3. Add independent test expectations for its native argv and output.

Registry completeness tests fail until the scripted ACP and provider tables and the help fragments
include the new provider. Strict `all` includes it automatically.

The detailed rules for fixtures, credential copies, process ownership and session history are in
the [provider testing KB](.agent/kb/provider-scripted-e2e.md), the
[live testing KB](.agent/kb/provider-live-e2e.md) and the
[ACP testing KB](.agent/kb/acp-scripted-e2e.md).
