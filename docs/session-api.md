# co:op worker API

A trusted controller supplies the code, context and execution settings, and co:op runs models in
isolation and keeps their workspaces. The worker can share a VM with its controller or run on a
separate VM. Ryker uses this protocol, but it can serve other products and has no Ryker-specific
terms.

## Connect

### Run your own controller

`coop sessions fleet` queues individual jobs on a private controller. Choose a hostname or VPN
address that every worker can reach. Supply its TLS certificate and private key. On the controller:

```bash
umask 077
state="$HOME/.local/state/coop/fleet"
coop sessions fleet serve "$state" :9443 \
  controller.crt controller.key
```

In another terminal, create one invitation for each worker. Transfer the resulting files over
your existing private connection to their respective VMs. A worker consumes its file on enrollment.

```bash
coop sessions fleet invite "$state" vm-a build > vm-a.token
coop sessions fleet invite "$state" vm-b build > vm-b.token
```

On each VM, start the worker using its own token and the CA for the controller's HTTPS certificate:

```bash
coop sessions connect --controller https://controller.example:9443 \
  --token-file /run/secrets/worker.token \
  --ca-file /etc/coop/controller-ca.crt
```

Use the controller's state directory to submit a v2 job document and a UTF-8 prompt file.
The command prints the job reference. The pool name selects eligible workers. Each target must
select its account explicitly, for example `claude:sonnet@work`. A GitHub App can supply source
access. The standalone controller waits for a worker reporting all selected model accounts as
signed in. You can copy a signed-in account between co:op installations with the offline transfer
described in `coop help credentials transfer`. For controller-managed credentials, enroll the
workers in Ryker and use its local `scripts/compose.sh fleet-submit` command. Ryker authorizes
model requests on the controller.

```bash
coop sessions fleet workers "$state"
coop sessions fleet submit "$state" build job.json prompt.txt
coop sessions fleet status "$state" job-1
coop sessions fleet events "$state" job-1
coop sessions fleet cancel "$state" job-1
```

For queued jobs, `status` reports when the pool is offline or draining, a model account is
missing, or account permits are occupied. Otherwise the job waits for an eligible worker with
enough free capacity to poll.

#### Account limits and worker capacity

By default one job at a time may use a given `provider@account` across the fleet. Give the same
provider account the same name on all workers. To allow three concurrent jobs on `claude@work`:

```bash
coop sessions fleet limit-account "$state" claude@work 3
```

A limit of zero pauses new placements. Fresh exhausted usage windows can defer placements until
their reset. Each fallback and preset account holds a permit for the job's lifetime.

Docker workers measure the daemon's CPU and memory. The worker holds back one quarter for the host.
For Compose jobs set `runtime.max_services` to the number of services the job may start. The
controller reserves the box limits once and charges every allowed service. With a worker
that advertises `project-service-memory:1`, set `runtime.service_memory_bytes` to grant each
service a separate memory cap from 6 MiB through the box limit. The charge is the box cap
plus the service count times that cap. Omitting the field charges the box limit for every
container. The CPU and PID caps are the same for each container. A normal
invitation waits for a machine report before offering jobs. An operator can explicitly admit a
slot-only worker with `--slots-only`. That mode uses the worker's slot report for placement and
accepts jobs without a Compose stack:

```bash
coop sessions fleet invite "$state" vm-c build --slots-only \
  > vm-c.token
```

#### Private GitHub repositories

For private GitHub sources, pass a GitHub App file to `serve` as its last argument. `app_id` and
`installation_id` are numbers, and `private_key_file` is the path of a private PEM file on the
controller:

```json
{
  "app_id": 1048576,
  "installation_id": 52314789,
  "private_key_file": "/etc/coop/github-app.pem"
}
```

```bash
coop sessions fleet serve "$state" :9443 \
  controller.crt controller.key github-app.json
```

The App needs read access to repository contents. Each source grant identifies a repository from the
assigned job and carries a single-repository installation token. Without an App, source access
uses anonymous GitHub reads.

#### Manage workers

| Command | What it does |
| --- | --- |
| `coop sessions fleet drain <state-dir> <worker>` | Stops new placements on the worker while it finishes assigned jobs. |
| `coop sessions fleet resume <state-dir> <worker>` | Enables placement again. |
| `coop sessions fleet revoke <state-dir> <worker>` | Denies future controller requests by the worker. |

To replace a lost invitation for a worker that has never received work, revoke the identity and
invite it again.

If the controller is offline, new work waits. Running turns may continue on the worker, which
journals receipts for reconnection. Restart `serve` with the same state directory. Loss of a
worker may still require manual recovery of its workspace.

### Recover a Ryker job locally

On the Ryker controller, run:

```bash
scripts/compose.sh fleet-checkout <job-uuid> <source-repo> \
  <output-parent>
```

For unpublished local work, submit the managed repository reference and its approved
commit along with the path to your clone. Any additional names are untracked files
relative to that clone. For example:

```bash
scripts/compose.sh fleet-submit-local "$job" local project \
  ./my-clone "$base" fixtures/sample.bin < prompt.txt
```

The controller authenticates the archive and holds it encrypted. The first assigned
worker verifies it against the job and managed commit before it can start a turn.
co:op includes tracked working changes and unpublished commits, and rejects hidden
files, unresolved conflicts, dirty submodules, and changes to the approved project setup.
Subsequent recovery uses the worker's last saved checkpoint.

Use an existing output directory and a clone that contains the job's base commit, any upstream
commit the worker rebased onto, and the pinned objects for initialized submodules. The wrapper
streams the saved workspace to `coop sessions fleet checkout`. co:op validates the checkpoint
and its task identity, reconstructs the Git objects, and prints the path of a fresh checkout.
You can inspect the recovered commits and any tracked or untracked edits there. The source
clone keeps its working tree and index, including edits made while the worker was running.

For generated reports and binaries, have the worker write files inside the active
task's `artifacts/` directory. Ryker retains them in the authenticated checkpoint.
List the saved names, media types, sizes and SHA-256 digests from the controller host:

```bash
scripts/compose.sh fleet-artifacts "$job" /path/to/results
scripts/compose.sh fleet-artifacts "$job" /path/to/results \
  tests/junit.xml dist/output.bin
```

The second command retrieves the selected files into a fresh private directory under
the existing results directory. It works after worker loss and requires no source clone.

### Connect to a controller

```bash
coop sessions connect --controller https://controller.example \
  --token-file /run/secrets/coop-token
```

This is the only command that starts a worker. It starts a private local service, the daemon, and a
connector that sends requests to your controller, so you don't need to open an inbound TCP port.
The worker has no JSON file or local policy YAML.

| Option | What it does |
| --- | --- |
| `--controller <https-url>` | The controller to trust and connect to. |
| `--token-file <path>` | The enrollment token. |
| `--state <path>` | Where the worker stores its private data. The default is `~/.local/state/coop/sessions`. |
| `--ca-file <path>` | Trusts a private TLS CA. Public HTTPS uses the system trust store. |

The single-use token identifies the worker to the controller. co:op saves a renewable identity in
the state directory, then removes the token file. To reconnect, use the same controller and state
directory without `--token-file`. The saved identity works only with the original controller.

The default state directory is the same whatever `XDG_STATE_HOME` says, so every co:op process on
the machine finds the same worker. The daemon listens on the internal Unix socket at
`<state>/control.sock`. Each connector starts its own daemon and refuses to reuse a running one, so
stop the existing connection before reconnecting. To run several workers at once,
give each a separate `--state` directory. Use a process supervisor to keep the worker running.
Ctrl-C stops both the connector and the daemon it started.

A worker needs Git, Git LFS and a supported container runtime. The bundled worker image includes
Git LFS. On a native worker, install `git-lfs` with your package manager.

Jobs use the worker's base image (`COOP_BASE_IMAGE`) unless the controller grants a project
runtime. That grant can select a project Dockerfile and an isolated Compose test stack. The worker
builds the toolchain from its private frozen source and gives Work and review the same image.
Work reads its Compose definition from that same source. Relative mounts still point into the
job workspace. A review can select its own candidate test stack. Filtered jobs use co:op's client
image and refuse custom controller toolchains. An open-network job without a project runtime runs
in an image with the tools the repository lists in `.tool-versions`, built once on the worker and
reused.

Before the worker accepts filtered jobs, run
[`coop net setup`](networking.md#fleet-workers-and-docker-in-docker) as the worker's OS user, using
the same Docker endpoint and network state directory. This prepares and checks the networking setup.
The session API requires those checks to stay valid but doesn't build the networking images itself.
Installing Docker or accepting JobSpec version 2 isn't enough to show that the worker can enforce
filtered networking.

To check the local session service:

```bash
coop sessions doctor
coop sessions doctor --json \
  --socket /var/lib/coop-sessions/control.sock
```

The local socket and state are private to the worker's OS account. Never mount the socket into a
model's box or expose it through an unauthenticated proxy. Connecting out to a controller doesn't
prove that the controller can be trusted, so co:op verifies the TLS connection before it
sends an enrollment token or accepts work.

### Worker diagnostics

Use `coop sessions inspect` to check the worker that hosts a Ryker or other controller
session. Run it as the worker's OS user with the same `--state` directory as the connector.
Each call prints one JSON object. These checks help explain a missed heartbeat.

```bash
state=/var/lib/coop/sessions
coop sessions inspect --state "$state" --section health
coop sessions inspect --state "$state" --section capacity
coop sessions inspect --state "$state" --section storage
coop sessions inspect --state "$state" --section sessions
```

A ready local service can lose contact with its controller. Compare `last_poll_completed_at`
and `last_poll_accepted_at` in `health` with the current time. Both are UTC. A missing time means
that event hasn't happened since this worker started. Check the reported protocol and capabilities
against the job. Free runtime slots do not guarantee space for a workspace. In `storage`, read
`measurement.allocation`, the refusal reason, free bytes, reserve and measurement time. A null
measurement means the worker couldn't report the volume. The report also counts protected
workspaces by reason.

The `sessions` page lists up to 16 sessions, oldest first. Pass `--after` with its `next_cursor`
until a page has no cursor. To investigate a particular job, use the session's `id` from the list
or controller with `--session` and the section you need.

- `session` shows turn progress, the event cursor, quarantine, task binding, completed local
  checkpoint receipts and any pending restore. A receipt alone cannot establish that a controller
  retained the bundle.
- `services` reports the state, health when available and exposed port count for each service.
  Match a service using the first 12 hexadecimal characters of the SHA-256 of its exact name.
- `network` shows policy mode, observation time, enforcement health, counters for the latest run
  and totals from the session receipt. A null counter was unmeasured. Destination names and
  packet contents stay private.

Before maintenance, `quiescence` checks for unfinished work. For a stopped worker, `compatibility`
checks whether **the build running the command** can read the stored data. Both report the result
as data. Check `idle` or `compatible` even when the command succeeds. See
[Restart and recovery](#restart-and-recovery) for the steps that make those checks useful.

#### Restrict an inspection client

Keep the private control socket and worker state accessible only to the worker account.
A supervisor can instead run `coop sessions inspect --stdio --state /var/lib/coop/sessions`
under that account for each authorized connection. Pin the executable and state path in the
service configuration. Restrict its separate Unix socket to trusted local operators, limit
concurrent requests and set a 30-second process timeout including the wait for input.
The client can see diagnostics for **all** sessions in this state directory.

The command reads one JSON object of up to 1,024 bytes followed by a newline, writes one line
shorter than 8 KiB and exits. The only fields are `section`, `session` and `after`, with the
same rules as their flags. It accepts no path or command from the client.

```bash
echo '{"section":"health"}' | coop sessions inspect --stdio --state "$state"
```

A valid answer includes `section` and exits 0. A bad request returns
`{"error":"invalid_request"}` and exits 2. Other failures exit 1 with `error` set to `busy`
(the worker is running during a compatibility check), `not_found`, `unavailable`,
`invalid_response` or `timeout`. Use matching builds of the service and inspector for live reads.

## Session authority

Your controller supplies one job, which sets the session's source, model targets, repository access,
network access and resource limits. co:op checks and saves it before creating a workspace. Retries
must use that same configuration, and restarts use the saved copy. Repository instructions and
model output can't grant more access. co:op doesn't resume model work for a session whose
authorization it can't verify.

co:op saves a stable ID for each session store in `session.sqlite`. When it reserves a fork, it
records which store and session own that specific instance of the fork, and moving the database
with `--state` preserves the store ID and ownership. Only the session service that owns the fork can
discard it, after checking its journal, the session's link to the fork and the workspace safety
conditions. `coop fork rm --force` can't bypass these checks.

Old fork reservations without a store ID remain visible, but ordinary fork removal can't delete
them, and a matching session ID in another store isn't enough to prove who owns them. You can read
these sessions, but recovering them requires an explicit procedure with the service stopped. co:op
doesn't assign them to a new owner automatically or delete them because they're old.

The worker fetches repository data directly from GitHub using short-lived credentials that your
controller grants for that repository. The model receives the complete working tree, with verified
LFS files and every explicitly authorized submodule, including nested ones. Tokens never enter the
model's mounts, repository configuration or exported results. If objects are missing, a submodule
is unauthorized or an LFS pointer format is unsupported, creation fails instead of leaving an
incomplete tree.

### Job network rules

A job's `egress.mode` is `open`, `none` or `filtered`. Only a filtered job may list `egress.rules`,
and only a filtered job may set `export_destinations`. The rules are the ones
[`coop net`](networking.md#supported-today) enforces, written as JSON. Each rule's `to` holds
exactly one `domain` or `cidr`:

```json
{"mode": "filtered", "export_destinations": false, "rules": [
  {"to": {"cidr": "203.0.113.7/32"},
   "protocol": "icmp", "types": ["8"]},
  {"to": {"cidr": "203.0.113.7/32"},
   "protocol": "tcp", "ports": [5432]},
  {"to": {"domain": "example.com"},
   "protocol": "tls", "ports": [443]}
]}
```

| `to` | `protocol` | Also takes |
| --- | --- | --- |
| `domain` | `tls` | `ports` |
| `cidr` | `tcp` or `udp` | `ports` |
| `cidr` | `icmp` | `types`, as JSON strings. `"8"`, an echo request, is the one a filtered box supports. |

Don't list a `provider` selector: this release has no optional provider features, and each job
target's own provider endpoints are allowed without a rule. A job that lists one is refused when it
is created.

co:op accepts the rules only in canonical form, so one job digest always means one set of rules:

- Write domains in lowercase.
- Write an address as a `cidr`. One IPv4 address is `/32`, and `ip` is never canonical.
- Sort ports and ICMP types, without repeats.
- List each rule once, ordered by the bytes of its compact JSON encoding, with keys in the order
  shown.

A wrong rule is refused with `400 invalid_request`. The detail gives the rule's position and says
what is wrong with it. For a rule out of canonical form it gives the rule's canonical spelling, the
earlier rule it repeats, or the rule it belongs before.

### Workspace storage

Each hello message can carry a `storage` object that reports disk space on the volume holding the
worker's fork workspaces. The connector reads it from the daemon's
[`GET /v1/storage`](#health) endpoint and forwards it unchanged. The read runs in the background, so
a slow measurement never delays a poll: each hello carries the last report, and the first hello
after the worker connects may have none. Use `measured_at` to see how old it is.

```json
{
  "version": 1,
  "measured_at": "2026-09-11T04:05:06Z",
  "capacity_bytes": 536870912000,
  "free_bytes": 107374182400,
  "reserve_bytes": 26843545600,
  "high_watermark_bytes": 510027366400,
  "low_watermark_bytes": 483183820800,
  "disposable_bytes": 8589934592,
  "protected_bytes": 21474836480,
  "unattributed_bytes": null,
  "allocation": "open",
  "refusal_reason": null
}
```

- `disposable_bytes` is the disk space a discard could still free.
- `protected_bytes` is the disk space the worker must keep, including the repository data shared
  by forks through hard links.
- A `null` `unattributed_bytes` means the worker couldn't identify what uses some of the space,
  or couldn't finish measuring. Treat it as unknown, never as zero.
- `allocation` is `refused` when the worker won't accept a new workspace, and `refusal_reason` says
  whether the cause is `reserve_exhausted` or `protected_storage_exceeds_budget`. The worker can
  still handle existing workspaces and clean them up.

The high and low watermarks limit used disk space, and the reserve is the space that must stay
free. By default, co:op calculates all three from the volume's measured capacity:

- It reserves 5% of the volume.
- It stops accepting new workspaces when free space falls to that reserve or below.
- It accepts new workspaces again only when twice that reserve is free.

If the worker can't measure its volume, it leaves out the storage object and keeps polling.

A workspace with no recorded session binding or no uncommitted changes can look unused, but another
session store or an unfinished create operation may own it. co:op marks such a workspace as
protected in `/v1/storage` and leaves it for manual inspection.

Automatic cleanup only finishes removals that an authorized discard has already started. Before
deleting a workspace, co:op moves it into a private staging directory belonging to its owner, so
cleanup can resume an interrupted removal. Discard reports success only after the data has been
removed.

### Account usage

Each hello message can also carry an `account_usage` object: the allowance each account the worker
holds has left, as `coop usage` shows it. The connector reads it from the daemon's
[`GET /v1/usage`](#health) endpoint and forwards it unchanged, in the background like storage. The
daemon reads the providers with the worker's own sign-ins at most every five minutes, so no
credential leaves the worker. An account that isn't signed in is listed but never read. The hello
is decoded strictly: a controller must accept `account_usage` before a worker that sends it
connects.

```json
{
  "version": 1,
  "accounts": [
    {
      "account": "codex@personal",
      "sign_in": "signed_in",
      "checked_at": "2026-11-21T01:00:00Z",
      "attempted_at": "2026-11-21T01:05:00Z",
      "error": "unavailable",
      "plan": "pro", "auth": null, "note": null,
      "limits": [
        {"name": "5-hour", "used_percent": 82, "remaining": null,
         "resets_at": "2026-11-21T03:00:00Z", "available": false,
         "note": null},
        {"name": "Credits", "used_percent": null,
         "remaining": "unlimited", "resets_at": null,
         "available": null, "note": null}
      ],
      "reset_credits": {
        "available": 2,
        "expires_at": ["2026-12-21T03:00:00Z"]
      }
    }
  ]
}
```

- Every key is present, and `null` means unknown, never zero.
- `sign_in` is `signed_in`, `not_signed_in` or `sign_in_again`.
- `checked_at` is when the provider last answered, and `plan`, `auth`, `note`, `limits` and
  `reset_credits` come from that answer. All are empty until a read succeeds. `attempted_at` is the
  latest read. When it failed, `error` is `sign_in_refused` or `unavailable` and the last answer
  stays, so compare `checked_at` with `attempted_at` to tell figures going stale.
- `used_percent` is the share of the window used, as the provider reports it. It can pass 100.
  `remaining` is the provider's own amount, such as a credit balance. `available` is the provider's
  word on whether the window can be spent now. A window's `name` is the provider's own, such as
  `5-hour`, `Weekly` or a model's name.
- `auth` describes a sign-in with no provider limits to report, such as `API key`.

### Restart and recovery

Stop the connector with `SIGINT` or `SIGTERM`. Across restarts, keep the identity file, the entire
journal directory and the same worker and workspace configuration. A restart loads the existing
identity and doesn't enroll again. Certificate renewal is automatic over mutual TLS.

At startup, co:op locks the state directory and removes unpublished source staging data, temporary
transfer files and host-only Git credential files. It keeps published sources and response bodies
saved in the journal.

Configure the service manager to stop the worker's whole process group or cgroup. Killing only
the parent can leave a Git or LFS child running. That child may keep deleted files open, so their
disk space isn't freed until it exits.

co:op records each command in the journal before running it. After a restart, it resends finished
results that the controller hasn't acknowledged. If the controller sends a completed command
again, co:op returns the saved result without running it again. It refuses to reuse a command ID
with a different payload.

The controller can acknowledge an asynchronous create request while the session is still being
created, and the journal keeps the original operation ID until co:op can link the resulting
session's activity to it. An event cursor advances only when the controller acknowledges the exact
events, so co:op resends unacknowledged events and doesn't resend acknowledged ones. When you move
or back up a worker, keep the entire journal. The `commands` directory alone isn't enough.

A review may continue after its request loses the connection, and the saved delivery result stays
uncertain even if the review later finishes. Look up the operation with
`GET /v1/operations?key=<original-key>`. Once it succeeds, fetch the saved review report. Neither
request runs the check again.

If the daemon or controller is unavailable, the connector reports the problem and retries. It
doesn't run work locally or delete saved results to get past the failure. If the saved identity
is malformed or expired, the worker stops connecting and doesn't enroll again automatically, even
when an enrollment token is available. Check file ownership, trusted certificates, the clock and
the controller's renewal status, then follow the controller operator's identity-recovery
procedure. Don't delete the identity or journal as a routine reconnect fix.

Before you restart or replace a worker, stop new submissions at the controller, then run
`coop sessions quiescence` to see whether queued or running work remains:

- It reads every committed turn and operation, including the running service's write-ahead log
  and its index. A cleanly stopped service leaves neither, and the command reads its database as
  it is, so it also tells you whether a stopped worker still has queued turns.
- It never migrates session data. When you inspect the data from a new container image, mount the
  data read-only. That also stops SQLite from creating `-wal` and `-shm` files if the service stops
  during the inspection.
- Zero counts mean no queued or running work remains. Still shut the service down gracefully so it
  can finish its runtime cleanup.
- Create and discard operations in the uncertain state stay unresolved and don't count as running
  work. An uncertain candidate acceptance also stops counting when its intact saved request matches
  a cancelled candidate in a discarded, parked session with no active or queued turns. Its receipt
  stays unresolved. Missing or conflicting evidence keeps it counted.

| Exit | Meaning |
| --- | --- |
| `0` | No queued or running work remains in the session store |
| `1` | The store is unavailable, damaged or uses an unsupported schema |
| `2` | The arguments are invalid |
| `3` | Work remains |

### Upgrading a worker

A co:op build reads one version of the worker's session data and converts no other. If the data
has an older or a newer session schema, the build refuses it, names the database and both schema
versions, and leaves the data unchanged. Before replacing the worker, check its data with the new
build:

1. Wait for the commands the worker is carrying out, then stop the worker.
2. Run the check with the new build or image, against the worker's state directory:

   ```bash
   coop sessions check --state /var/lib/coop/sessions
   ```

   In a container, run it from the new image with the worker's volumes mounted, as the worker's
   own user.
3. Act on its exit status:

| Exit | Meaning | Next step |
| --- | --- | --- |
| `0` | The new build can use the data unchanged, or the service has initialized its storage without saving any sessions yet | Start the new build |
| `4` | The data was written by an older or a newer build that used another format | Restart the old build. If the data is older, first run a build that writes the session schema this build reads (see [Upgrading](../MIGRATING.md)), or start fresh with a new `--state` directory. |
| `1` | The check couldn't finish: the service is still running, the path has no session data, or some data can't be read | Fix the reported problem and check again. A directory that no service has used can't pass, even if it's empty. Check for a mistyped `--state` or a new volume. A worker that has never run has no data to check. |
| `2` | The arguments are invalid | Fix the command |

The command checks both the session database and the connector's command journal. It doesn't write
to the state directory or create SQLite's `-wal` and `-shm` files. While checking, it holds a
shared state lock to prevent a service from starting and writing to the data. If a service is
already running against that directory, the check refuses to read it, so stop the service first.

You need this extra cleanup only if the worker ran a development build from co:op's `main` branch
between 2026-09-15 and 2026-09-23. Those builds left a `.service-launch.lock` file in each
execution-registry folder, and current builds refuse to launch in the affected repositories and
report the file as an unsupported registry entry. Stop the worker, then run these commands as its
OS user to delete the files and any folders left empty:

```bash
find ~/.local/state/coop/executions/v1 -mindepth 2 -maxdepth 2 \
  -type f -name .service-launch.lock -delete
find ~/.local/state/coop/executions/v1 -mindepth 1 -maxdepth 1 \
  -type d -empty -delete
```

### Session inspection evidence

Your controller can request a versioned, size-limited report about a session hosted by the worker.
Send an `api_request` command with the payload
`{"method":"GET","path":"/v1/sessions/<id>/evidence"}` (see the
[`session evidence`](#session-evidence) endpoint below). The connector forwards the daemon's
answer unchanged. It doesn't choose fields, calculate extra values or reveal additional data.

The report includes the network settings saved for the session, the activity observed during its
runs and the approved task assigned to its workspace. Credentials, host paths and packet bodies are
excluded. Destination names appear only if the session job set `egress.export_destinations: true`.

The worker reports support for `session-evidence` version `1` only when its running daemon lists
`session_evidence_versions` in `GET /v1/capabilities`. It checks this independently of the other
capabilities, and configuration can't override the result. If the daemon doesn't list it, the worker
doesn't report support, and your controller can show that evidence export is unavailable instead of
an empty network report.

The controller also receives blocked requests and alerts from filtered runs through the `network`
session event. The daemon uses the same grouping, limits and destination-disclosure rules as
`coop net`.

## Request rules

The examples below use curl's Unix-socket support:

```bash
SOCKET="$HOME/.local/state/coop/sessions/control.sock"
curl --unix-socket "$SOCKET" http://localhost/healthz
```

Every mutation is a `POST` with these headers:

```text
Content-Type: application/json
Idempotency-Key: <globally unique caller-owned key>
```

- `Idempotency-Key` and `Content-Type` must each occur exactly once.
- Mutation URLs accept no query parameters.
- Ordinary mutation bodies are limited to 128 KiB.
- Turn-submission bodies are limited to 12 MiB, so they can carry input artifacts.
- A turn takes at most 5 input `artifacts`, 8 MiB in total. More artifacts, or more bytes, return
  `invalid_request` ("turn has too many artifacts" or "turn artifact content exceeds its bound").
- Text input artifacts are preserved as complete files in the session mount. The model receives
  bounded manifests with their names, digests, byte counts and local paths, and can read or search
  them in portions across turns. Their contents are never appended wholesale to the model prompt.
- co:op decodes every body as exactly one JSON value and rejects unknown fields.
- Prompts are limited to 256 KiB of valid UTF-8 without NUL.

Through the connector, your controller sends the same requests as `api_request` commands. This one,
from the [protocol fixture](../testdata/protocol/coop-worker-v2.json), submits a turn:

```json
{
  "command_id": "command:turn:2",
  "worker_id": "worker-a",
  "session_ref": "session-1",
  "placement_generation": 1,
  "lease_ref": "placement-lease:session-1:g1",
  "lease_expires_at": "2026-08-29T12:01:01Z",
  "kind": "api_request",
  "command_version": 2,
  "payload": {
    "method": "POST",
    "path": "/v1/sessions/coop-session-1/turns",
    "body": {
      "expected_revision": 2,
      "prompt": "Continue the selected episode."
    }
  },
  "idempotency_key": "responder:work:turn:turn-2:g1"
}
```

The request takes its `Idempotency-Key` from the command's `idempotency_key`, and the connector
adds `Content-Type: application/json` and, to every mutation without a `Prefer` header,
`Prefer: respond-async`. A create sent that way returns `202` with the operation alone.

| `payload` field | What it holds |
| --- | --- |
| `method`, `path` | The request's method and its `/v1/` path. |
| `headers` | At most 16, with lowercase names from `content-type`, `accept`, `prefer`, `if-match`, `x-coop-expected-revision` and `x-coop-workspace-checkpoint`. |
| `body` | An inline JSON body of at most 256 KiB. |
| `body_ref` | A larger body, which travels separately, identified by its `sha256` and `byte_size`. |

Two reads come back filtered, so host paths stay on the worker:

| Read | What the controller gets |
| --- | --- |
| `GET /v1/sessions/{id}/events` | Each event as the connector narrates it. Activity events carry the filtered payload described under [Activity events](#activity-events), and lifecycle events other than `network` carry none. |
| `GET /v1/storage` | Only its `storage` object, the one the hello carries. The per-fork inventory stays on the worker. |

### Idempotency keys

Choose one key for each action and keep using that key when you retry it. If the method, key and
normalized request body match, co:op returns the saved result without running the action again.
Reusing a key with a different method or body returns `idempotency_conflict`.

After a lost response, retry the same request with the same key. If an earlier response supplied
an operation ID, `GET /v1/operations/{operation_id}` reports its state, error code and resource
ID.

| `state` | Meaning |
| --- | --- |
| `reserved` | co:op saved the key but hasn't accepted the request. |
| `running` | The action is in progress. |
| `succeeded` | The action finished. `resource_type` and `resource_id` identify its resource. |
| `failed` | The action failed with `error_code` and `error_detail`. |
| `uncertain` | co:op can't tell whether the action took effect. See [Errors](#errors). |

If the worker may have accepted a request but you didn't receive its response, look it up with
`GET /v1/operations?key=<idempotency-key>`. Supply the exact idempotency key, within its size limit.
The query accepts only one `key`. The response has the same shape. It leaves out the key, request
hash, saved execution instructions, result body, stored request, private result, prompts, native
provider IDs and host paths.

### Compacting old turn receipts

When a turn request succeeds, co:op saves a small public result to return if you retry, without the
prompt or private execution settings. The daemon can still read older results that stored the full
turn, and you can compact those during a planned maintenance window:

```bash
coop sessions compact --state /var/lib/coop/sessions \
  --backup /var/backups/coop/session-backup.sqlite
```

The command locks the state directory so the daemon can't use it during maintenance. The backup
path must not exist yet and must not be inside the state root. After verifying the backup, the
command rewrites the old results in one transaction, checks database integrity and vacuums the
database to reclaim space. It doesn't change the turn records themselves, and it never runs
automatically at startup.

The backup still contains the old prompt copies, so only its owner can access it. Keep it until
you've verified both the compacted database and its normal backups.

To restore:

1. Stop the daemon.
2. Move `session.sqlite` and both possible `-wal` and `-shm` files aside together.
3. Install the backup as an owner-only `session.sqlite`.
4. Restart.
5. Verify with `coop sessions doctor` before deleting the files you moved aside.

### Fencing an uncertain mutation

Your controller may withdraw permission for a session create or turn submission after saving the
request, without knowing whether the worker received it. Don't resend the request to find out
what to stop, because that could start work you no longer want. Fence it instead. A fence blocks
the request unless the worker has already accepted it.

Call `POST /v1/operations/fence` with the original request's idempotency key and an envelope
containing its exact method and request:

```json
{
  "method": "SubmitTurn",
  "request": {
    "session_id": "remote_...",
    "expected_revision": 3,
    "prompt": "the exact frozen prompt"
  }
}
```

Only `CreateRemoteSession` and `SubmitTurn` can be fenced.

- If the worker hasn't accepted the operation, including when it has only reserved it, co:op
  records a failure with `operation_fenced`. Sending that same request later can't run it.
- If the worker already accepted the operation, the fence returns it and its resource. Inspect
  that result and use the normal close or cancel request to stop the work.

The enclosed request can be as large as a turn submission, with a separate size limit for the
envelope. A lookup that finds nothing, or a client timeout, doesn't prove that the request never
reached the worker.

### Asynchronous session create

To create a session without keeping the HTTP request open, send `Prefer: respond-async` on
`POST /v1/sessions`. co:op saves the request and returns `202 Accepted` with an `operation`
that is still `running` or has already finished.

Poll `GET /v1/operations/{operation_id}` until it succeeds with `resource_type: session`, then
fetch the session that its `resource_id` identifies.

Creation continues in the daemon if the client disconnects. Retrying the identical request with
the same key returns the same operation. Without the preference header, the request waits for
creation to finish and returns the operation and session together.

### Revision checks

Session lifecycle, budget and cancellation requests include `expected_revision`. Read the session
before acting. If you get `revision_conflict`, read it again and decide whether your action is
still appropriate. Don't guess a new revision or action. Validation decisions don't include
`expected_revision`. They check `candidate_sha256` instead: they approve or reject one exact
unpublished answer, regardless of other changes to the session.

## Lifecycle

```text
create -> open/parked
          -> queued -> starting -> running -> awaiting_validation -> completed
                                      |                 -> queued (rejected candidate)
                                      -> failed|cancelled|interrupted
          -> parked
          -> exhausted when the turn budget is consumed
          -> closed
          -> discard plan -> discarded
```

Each session belongs to one worker. The worker saves turns in a queue with a size limit and runs
them one at a time, in the order received. The queue survives restarts.

With `limits.warm_idle_timeout_ms: 0`, co:op starts a new `coop fork <name> acp <target>` process
for each turn, which resumes the provider session saved for this co:op session. co:op publishes
only the final assistant message, then stops the process and removes its box before marking the
session as parked.

A job with `repository_read_only: true` uses the same kind of process. The fork is mounted
read-only, and files generated by a turn go into a writable output directory in the worker's
private state.

With `limits.warm_idle_timeout_ms` above 0, you get a warm session: co:op can authenticate the ACP
connection before the first turn and keep the same process and provider session for later turns.
Turns still run one at a time. The daemon keeps at most four sessions warm, and each one occupies
one of the shared runtime slots while idle.

co:op stops the process and removes its box, services and temporary credential files when any of
these happens:

- The idle timeout expires.
- A turn is cancelled or fails.
- The session closes or is discarded.
- The daemon shuts down.

The provider's saved conversation history remains, so a new process can resume the same session.

Stopping a turn's runtime also removes the workspace's Compose service containers, but a successful
warm turn keeps its runtime and services until warm-session cleanup. The service volumes remain
after cleanup, so later turns can restart services with the same development data. Only an explicit
session discard removes the workspace's volumes and network.

The daemon repeats cleanup at startup after a crash or upgrade, and a background check retries
idle-runtime cleanup every minute without interfering with an active turn. A turn that completed
successfully stays successful if cleanup fails, and the background cleaner retries and logs the
error. A turn that failed only at cleanup fails with `session_cleanup_error`. If the turn had
already failed, its `error_code` and `error_detail` describe that first failure, and the cleanup
failure appears only in the daemon log, with the first failure.

A clean stop (SIGTERM) ends a running turn's process and box the same way, but leaves the turn
itself for the next start to settle, as after a crash. On restart:

- Queued turns that were never sent to the provider remain in the queue.
- A turn waiting for your validation keeps its unpublished candidate, and you can still accept or
  reject it by digest. Startup and the periodic cleaner remove its provider process, box, temporary
  credential files and services without deciding or changing the candidate.
- If co:op had recorded its intent to send a turn before the interruption, that turn is marked
  interrupted and isn't sent again automatically.

Closing a session keeps its fork, conversation state, events and reviews. To delete the
workspace, use the separate two-step discard process: make a plan, then apply it only if the
session still matches that plan. Only a closed, idle session can be discarded.

The API can publish an explicitly authorized, reviewed candidate as a draft pull request. It
can't merge, sign, change the local parent ref, run an arbitrary host command or return a host
workspace path.

### Structured output

Use the optional `output_contract` to require an answer that follows a JSON schema. It contains
the exact schema bytes and their digest:

```json
{
  "json_schema": {"type":"object","required":["answer"]},
  "sha256": "<SHA-256 of the exact json_schema bytes>",
  "require_semantic_validation": true
}
```

When `output_contract` is present:

- `json_schema` and `sha256` are required.
- The schema is capped at 256 KiB.
- co:op checks that the schema matches the digest before compiling it to validate responses.

co:op saves the contract, gives it to the model and checks the final answer against it. If the
answer isn't valid JSON or doesn't match the schema, co:op asks the model to fix it in the same
provider session. Without semantic validation, three invalid responses fail the turn with
`output_contract_failed`, and no assistant message is published.

Set `require_semantic_validation: true` when your controller must also check the answer against
external data fixed for this request. After the answer passes schema validation, co:op returns
its exact unpublished bytes and SHA-256 digest as `turn.candidate`, and sets the turn to
`awaiting_validation`. The saved `validation_candidate_sha256` remains visible after your
decision, so you can check what happened if the HTTP response is lost. Send one decision with an
idempotency key to:

```text
POST /v1/sessions/<session>/turns/<turn>/validation
{"candidate_sha256":"<digest>","verdict":"accept"}
```

To reject the candidate instead, send `verdict: "reject"` with 1 to 20 `violations`. Each
violation is capped at 4 KiB, and so is the combined list.

An acceptance must not include violations. co:op copies the stored candidate into
`assistant_message` and returns a saved `validation_receipt`. A rejection asks the model to try
again in the same provider session, as part of the same turn. If a rate limit moves the repair to
a different provider, co:op sends the original task, the prior answer when available, and the
caller’s corrections with the schema.

If the response is lost, send the same decision again. Once a decision has taken effect, repeating
the same verdict for the same digest returns the settled turn, with the same idempotency key or a
new one, even if co:op lost its own record of the operation. A different verdict or digest for a
settled turn is refused.

Your controller can review up to three candidates that pass the schema check, and the model has up
to three responses to produce valid output for each one. Responses that fail the schema check don't
use up one of those review attempts.

## Endpoints

### Health

| Method | Path | Result |
| --- | --- | --- |
| `GET` | `/healthz` | `{"healthy":true}` |
| `GET` | `/readyz` | `{"ready":true}` after daemon startup |
| `GET` | `/v1/capabilities` | The protocol versions this daemon supports, shown below. Check them before choosing which protocol features to use. |
| `GET` | `/v1/capacity` | Current shared active and warm runtime slots. The connector forwards this measurement in the hello it sends with every poll. |
| `GET` | `/v1/storage` | Disk use measured by this daemon: `storage` (the summary for a fleet controller), `budget`, `totals`, `roots`, `forks` and `problems` |
| `GET` | `/v1/usage` | `{"usage": …}`: the allowance each account's provider last reported, read at most every five minutes (see [Account usage](#account-usage)) |

`GET /v1/capabilities` returns:

```json
{
  "project_service_budget_versions": [1],
  "project_service_memory_versions": [1],
  "job_spec_versions": [2],
  "project_runtime_versions": [1],
  "job_preset_versions": [1],
  "controller_tools_versions": [1],
  "repository_freshness_receipt_versions": [2],
  "project_secrets_versions": [1],
  "session_evidence_versions": [1],
  "review_commit_message_versions": [1],
  "existing_pr_publication_versions": [1],
  "existing_pr_check_override_versions": [1],
  "checkpoint_upstream_versions": [1],
  "fast_target_versions": [1]
}
```

`service_relay_versions`, `fleet_workspace_input_versions` and `model_proxy_versions` appear only
when this daemon supports them.

#### Runtime slots

On Docker workers, co:op reserves one quarter of the daemon CPU and RAM for other work and
calculates the shared slot count from the remaining CPU budget (one slot per 250 millicores,
with at least one slot). Each active or warm session reserves its requested CPU and memory,
including approved services. Workers without a machine report use four shared slots. The
session, turn and workspace counts all describe the same pool. Time
spent waiting in the queue doesn't count toward a turn's model timeout. If cleanup fails, the
process keeps its slot until cleanup succeeds. At startup, the worker reports busy with zero free
slots until it has checked which runtimes it owns.

For a quarantined or retired session, cleanup frees a slot only after co:op confirms that no
runtime remains with that session's exact labels. This doesn't make the workspace safe to run
again. If co:op can't read capacity, it reports busy. The worker still polls for requests that
read data or clean up existing work.

After a worker restart, an unused prepared read-only session may retain a warm-process receipt
whose owner cannot be checked here. co:op quarantines that session before admitting new work,
preserves its files and receipt, and checks its exact runtime labels separately. Create a fresh
session for new work. Quarantine retirement preserves the old workspace and history.

#### Disk use

`/v1/storage` measures the disk blocks allocated to files, not the file sizes that applications
report. It reads file metadata without opening file contents, so it can count private session data
without reading the credentials in it.

Storage totals count hard-linked Git objects once in `totals.baseline_shared_bytes`.
Writable jobs with a frozen source use independent file clones on filesystems that
support copy-on-write. The worker verifies each clone against its pinned Git blob.
Git writes the other files, including files that need checkout conversion. Each
session owns its Git history, branch, configuration and writable files.

The worker charges retained writable workspaces at their allocated-block upper
bound. Until it can verify which extents a staged writable fork owns, the local
inventory reports its regular-file charge in `unverified_extent_bytes`, marks the
measurement unknown, and excludes that charge from disposable bytes. The worker
checks free space on the actual volume before admitting another fork.

Read-only primary and companion repositories reuse verified snapshots that never change. Sessions
with the same authorized repository and pinned revisions share unchanged source files, Git objects
and LFS payloads, and storage totals count each payload once. Each session keeps its own Git
configuration, index and outputs, and a primary fork also keeps its own branch and the default and
base history its job approved. Private caches stay separate for each controller and workspace and
for each repository binding.

Only read-only jobs with a frozen source use immutable snapshots. Checkpoint and restore keep
independent payloads.

After a Docker-volume copy, a complete current snapshot receipt may record old inodes.
A new session preserves that cache under `.cache-held-*` and rebuilds from its authorized
frozen source. It never rewrites the old receipt or changes existing session projections.
Held bytes remain counted as protected storage. The upgrade check reports copied caches
as rebuildable and held copies as preserved. Malformed or unsupported receipts still refuse.

Existing read-only primary workspaces whose current receipt records a copied inode are
quarantined at startup. Their files and completed-turn history stay intact. Explicit quarantine
retirement removes only session custody. It neither repairs ownership nor proves runtime cleanup.

A missing, damaged or newer ownership receipt stops co:op from reusing the shared data, and an
unsupported receipt also prevents destructive cleanup. Local fork commands and other writable mounts
can't take over a read-only primary whose creation was interrupted. The normal authorized discard
releases a primary's references to the shared data.

Cleanup can remove an unused repository snapshot after an hour, or sooner when disk space is low or
use is above the disposable-byte budget. A snapshot that a session references stays, so closing one
session can't invalidate another session's files.

Each cleanup pass has a 30-second limit. If cleanup can't prove an entry's ownership and cleanliness
in that time, it keeps and reports the entry, then moves on to other entries in later passes, so
large or slow entries can stay in place. Private ownership receipts let interrupted creation and
removal resume, and `coop sessions check` checks their format before an upgrade.

When free disk space falls to twice the default reserve, new source downloads and checkouts wait
before they allocate space, while verified source cache hits keep working. The wait keeps the same
saved worker command, resumes when space returns and doesn't use up a model attempt. A later job for
the same repository, commit, tree and submodules links the verified checkout and LFS files already
on disk, and keeps its own Git metadata and its record of how the source was resolved.

An incomplete measurement reports `totals.unknown` and sets `storage.unattributed_bytes` to `null`.
co:op measures the full tree at most once per `budget.measure_seconds`, and `storage.measured_at`
lets callers check how old the measurement is.

`forks[]` lists each directory under a fork root, its `category` and, in `reason`, the evidence
for that category. Only `disposable` and `staged_discard` can be removed through the authorized cleanup
process. For the others, `reason` explains why removal is refused.

| `category` | The directory |
| --- | --- |
| `disposable` | belongs to a finished session, and its workspace is clean |
| `staged_discard` | holds workspaces proven removable whose deletion hasn't finished |
| `active` | belongs to a live session |
| `grace` | belongs to a session that closed within the grace window |
| `protected` | has to stay, for one of the reasons below |
| `control` | holds co:op's own fork lifecycle, generation, reservation and execution records |
| `unattributed` | has no co:op record identifying that fork instance |

A directory is `protected` in any of these cases:

- It belongs to a running worker or registered box activity.
- A merge was interrupted.
- The task system still needs it.
- Its session is quarantined.
- It holds uncommitted work.

co:op reports an `unattributed` directory for inspection instead of guessing that it can be
deleted.

When disk space is too low, the daemon refuses new workspaces with `storage_unavailable` and
explains the cause. Reads, cleanup and discard still work. co:op doesn't delete protected data
to make room.

Checkpoint capture and restore need space for extra copies, including during recovery, so they
have a separate storage check. A new capture or restore without enough space above the reserve
fails with `storage_unavailable`. That failed operation is finished, so free space and send the
request again with a new idempotency key. An interrupted restore waits for space instead, and its
session remains blocked from running work.

The worker stops creating workspaces when disk use reaches `storage.high_watermark_bytes`, and
starts accepting them again only when use drops to `storage.low_watermark_bytes` or below. New work
must leave `storage.reserve_bytes` free. These checks don't limit how much data an already-running
task writes in its workspace.

#### Capabilities in the hello

Before reporting support for a capability, the connector checks the running daemon's
`GET /v1/capabilities` response for the matching version. The field must list exactly that one
version. If the connector can't verify a capability, it leaves it out of the next hello.

| Capability | `/v1/capabilities` field |
| --- | --- |
| `job-setup:2` | `job_spec_versions: [2]` |
| `repository-freshness:2` | `repository_freshness_receipt_versions: [2]` |
| `session-evidence:1` | `session_evidence_versions: [1]` |
| `controller-tools:1` | `controller_tools_versions: [1]` |
| `project-runtime:1` | `project_runtime_versions: [1]` |
| `job-preset:1` | `job_preset_versions: [1]` |
| `review-commit-message:1` | `review_commit_message_versions: [1]` |
| `existing-pr-publication:1` | `existing_pr_publication_versions: [1]` |
| `existing-pr-check-override:1` | `existing_pr_check_override_versions: [1]` |
| `checkpoint-upstream:1` | `checkpoint_upstream_versions: [1]` |
| `project-secrets:1` | `project_secrets_versions: [1]` |
| `fast-target:1` | `fast_target_versions: [1]` |
| `project-service-budget:1` | `project_service_budget_versions: [1]` |
| `project-service-memory:1` | `project_service_memory_versions: [1]` |
| `service-relay:1` | `service_relay_versions: [1]` |
| `fleet-workspace-input:1` | `fleet_workspace_input_versions: [1]` |
| `model-proxy:1` | `model_proxy_versions: [1]` |

Worker protocol v2 reports supported features, runtime capacity and optional disk measurements.
It doesn't distribute lists of policies or repositories. Each controller job specifies its own
exact code and execution settings, which can't change after submission. The shared
[protocol fixture](../testdata/protocol/coop-worker-v2.json) shows one worker poll and the
controller's reply.

### Sessions

Your controller creates `create-session.json` with these fields:

| Field | What it holds |
| --- | --- |
| `task` | Your external task reference. co:op doesn't interpret its value. |
| `job` | A version-2 JobSpec. |
| `expected_job_digest` | The SHA-256 digest of the job's canonical representation. |
| `controller_tools` | Optional. Connects the session to your controller's authenticated tool endpoint. |
| `secrets` | Optional. The value of each secret the job's `secrets` field lists. See [API secrets in remote sessions](#api-secrets-in-remote-sessions). |

co:op refuses a job that is missing a required field, has an unknown field or would change when
co:op normalizes it. The error is `invalid_request`, and its detail describes the problem.

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:create:01J...' \
  -H 'Prefer: respond-async' \
  --data-binary @create-session.json \
  http://localhost/v1/sessions
```

The job selects model targets, network rules, queue and turn limits, and the complete work and
review setup. Its `mode` is always `"normal"`. Set `repository_read_only: true` for a job that must
not change its repository. A job that asks for `readonly` or `bare` mode is refused with
`invalid_request`. Besides the other required fields, version 2 requires:

```json
{
  "environment": {"CI": "1"},
  "check": {
    "argv": ["make", "test"],
    "environment": {"DATABASE_URL": "postgres://test-db/app"}
  },
  "resources": {
    "cpu_millis": 2000,
    "memory_bytes": 4294967296,
    "pids": 512
  }
}
```

These fields must be present even when the environment maps and check argv are empty.

co:op passes the job's environment variables only to processes in the box. Review uses those
variables plus `check.environment`, and the check's value wins when a name appears in both. Use
these variables for job settings, not for model or GitHub credentials:

- Names must be valid shell identifiers. `COOP_*`, provider credential variables, model variables
  and adapter-owned variables are reserved.
- Values must be UTF-8, with no line breaks or leading or trailing whitespace.

The check is a list of command arguments, passed directly to the process and never interpreted as
a shell command. If you need shell syntax, run a shell explicitly. If both `check.argv` and the
check environment are empty, no check runs. The review then reports `publishable: false`, and
it can reach a new draft PR only if your controller grants that publication.

| Field | Meaning | Accepted range |
| --- | --- | --- |
| `cpu_millis` | CPU, in thousandths of one core | 10 to 128000 |
| `memory_bytes` | Memory, in bytes | 6 MiB to 1 TiB |
| `pids` | Maximum processes per container | 1 to 65536 |

Every job must set positive, finite CPU, memory and process limits. If a requested limit exceeds
the worker's configured maximum, or the runtime can't enforce it, co:op refuses the job instead of
silently lowering the value.

The job's `limits` cap its turns, its queue and its patch pages:

| Field | Meaning | Accepted range |
| --- | --- | --- |
| `max_turns` | Turns the session may run | 1 to 10,000 |
| `max_queued_turns` | Turns that may wait in the queue | 1 to 1,000 |
| `max_queued_bytes` | Prompt bytes that may wait in the queue | 1 byte to 64 MiB |
| `turn_timeout_ms` | One turn's model timeout, in milliseconds | 1 to 86,400,000 (24 hours) |
| `warm_idle_timeout_ms` | How long a warm session may stay idle. `0` starts a new process for each turn. See [Lifecycle](#lifecycle). | 0 to 3,600,000 (1 hour) |
| `max_patch_bytes` | The largest `patch_limit` for a page of [changes](#changes), and the size limit of a review's patch preview | 1 byte to 1 MiB |

co:op refuses retries that change the saved job. Task text and repository settings can't change
what the worker is allowed to run. Your controller may use repository defaults, but it must choose
and include every setting before submission. The worker has no local policy name, policy catalog or
separate source selector.

Writable source jobs may additionally include an optional project runtime:

```json
"runtime": {
  "version": 1,
  "dockerfile": ".agent/Dockerfile",
  "compose": "dev/services.yml",
  "environment": {"PGHOST": "db"}
}
```

These are canonical repository-relative paths resolved by the controller at the frozen source.
An empty Dockerfile uses the shared image. An empty Compose path starts no services. Retained jobs
without this field keep their exact authority and digest. Send runtime-bearing jobs only to workers
advertising `project-runtime:1`, proven by `project_runtime_versions: [1]` on the local daemon.
The runtime's `environment` holds frozen project defaults, with a 64 KiB limit measured as escaped
JSON. Candidate `review.env` overrides those defaults. The job's root `environment` and
`check.environment` remain controller authority and override candidate values.

A job target may end its model and effort with `+fast` (`codex:gpt-6.2-sol/medium+fast@default`) to
run in the provider's fast mode. Send one only to a worker advertising `fast-target:1`, proven by
`fast_target_versions: [1]` on the local daemon. An older worker refuses the target.

A job can also include a version 1 `preset`. Its `name`, `lead_prompt` and ordered
`roles` are frozen alongside the job's lead `targets`. Each role carries `name`,
`mode`, `targets`, routing hints in `when`, and the contents of its `prompt`.
Every target includes one explicit account. The active lead and its roles must use the
same account for a given provider, even for Codex. A read-only job can use consult or
native roles. A delegate needs a writable job. The connector proves
`job-preset:1` before a controller places one. To export a global preset, such as
`~/.config/coop/presets/review/`, with its current prompts and default accounts:

```bash
coop presets review --export-job > review-preset.json
```

The output contains the job's `targets` and `preset` fields. Publish a new export
when approving a changed preset. Admitted jobs keep their original contents.

After each prompt, the worker records a `preset.peer` event for each configured role, with the
role, its mode, its reported status and its failed attempt count.

Consult and delegate wrappers report calls from that prompt, including unsuccessful attempts
before a fallback. Statuses are `answered`, `failed`, `not_called` and `unknown`. Native roles and
incomplete reports show `unknown`. The same worker process can handle several prompts, each with
its own report.

#### Project services

Work gets its own Compose project and default network, and services get finite job resource caps:

- At least one service must join the default network. Custom-only network topologies are refused
  before startup. Service aliases and additional project networks are preserved.
- Required setup failures stop the command.
- Host ports and globally named/external volumes are refused or removed from the job setup.
- Named data volumes survive ordinary turns on the same worker. Anonymous volumes and tmpfs are
  disposable.
- Final discard removes owned containers, networks and named volumes before deleting the
  workspace, using immutable labels even if project files changed.
- A replacement worker reconstructs test services. Checkpoints do not transfer database volumes.

A candidate's `review.compose` can replace the Work stack with a separate disposable review stack.

An open controller job exposes its service catalog at `GET /v1/sessions/{id}/services`. Each entry
identifies the service name, declared numeric TCP `expose` ports, runtime state and current full
container ID. A missing service has state `absent`.

For a present container,
`GET /v1/sessions/{id}/services/{name}/logs?container={id}&cursor={cursor}` returns retained
stdout and stderr records. Omit the cursor on the first read, and pass the last page's `cursor` to read on. A cursor also
permits polling at the end and becomes unusable if the logs rotate past it. The worker filters
credential-shaped records before transport. Ryker stores pages as encrypted response bodies and
applies its own secret redaction when displaying them.

Workers advertising `service-relay:1` can open an outbound, placement-scoped connection on
request. Ryker's operator command prints a private loopback HTTP URL:

```bash
scripts/compose.sh fleet-forward <job-uuid> <service> <port>
```

The worker needs the matching trusted helper image installed by `coop net setup`. Stopping the
preview closes the local listener. A changed placement, revoked certificate, completed job or
expired ten-minute grant closes the tunnel.

#### Job digest and version

co:op computes the job digest itself. It writes the job's JSON the way Go's `encoding/json` does,
with no extra whitespace and object keys in sorted order. Inside strings:

| Character | Written as |
| --- | --- |
| `&`, `<`, `>` | `\u0026`, `\u003c`, `\u003e` |
| U+2028, U+2029 | `\u2028`, `\u2029` |
| Tab, backspace, form feed | `\t`, `\b`, `\f` |
| Other control characters | Lowercase `\u00xx` |

The digest is the SHA-256 of those bytes, in lowercase hex. If it differs from
`expected_job_digest`, co:op refuses the session with `invalid_request`.

To check your encoder, use the [digest test vectors](../testdata/protocol/job-digest-v2.json). Each
one gives a job, the exact bytes co:op takes the digest of, and the digest. The file also lists
values of `source.binding.resolved_at` that co:op refuses, such as a fraction with trailing zeros.

Send version-2 jobs only to workers that report `job-setup:2`. co:op doesn't fill in missing
execution settings for v1 jobs. Older sessions and their evidence stay readable, but their turns,
reviews and interrupted creates can't run until they're resubmitted as v2 jobs.

#### Frozen repository source

Before creating the job, your controller resolves the requested default branch, named branch, PR
or commit to exact commits. `job.source` identifies the GitHub repository by its stable ID and
slug, and records the default, selected and base commits, the approved tree and the information
that binds the job to that source. It also lists every authorized submodule, including nested
ones, with the exact repository, commit and tree. Don't include a host checkout path, remote URL
or GitHub token in this document.

The worker gets short-lived credentials through its authenticated connection to the controller,
then downloads Git and LFS data directly from GitHub and verifies the complete working tree.
Repository files such as `.gitmodules` and `.lfsconfig` can't redirect those authenticated requests.
The job fails if history or LFS files are missing, submodule commit references don't match, or
there isn't enough disk space. When GitHub answers that a commit or ref the job refers to doesn't
exist, the worker tries 3 times in all, with a fresh grant each time, because a commit pushed a
moment ago can be missing for a short while. Then the create command fails with `invalid_command`
and the detail "private co:op API request was rejected before it was sent: a commit or ref the job
names is not on GitHub". A network or GitHub server error is tried again for as long as the command
is delivered. So is a source grant the controller can't answer for now (a 5xx, 408 or 429, or no
answer): the worker holds the create and asks again after 5 seconds, then 10, then every 15, so a
controller that is down for a minute gets about six grant requests per pending create. A job with
`source: null` uses an isolated empty workspace.

#### Session endpoints

The public session response identifies the fixed repository source, `job_ref`, `job_digest`, model
target, execution mode, project exposure settings, saved network settings and repository freshness.
It also includes companion aliases, base commits, the generated fork name, revision, state,
activity, queue and budget counts, the event cursor and timestamps. It excludes host paths, provider
state, prompts and credentials.

| Method | Path | Body/query |
| --- | --- | --- |
| `POST` | `/v1/sessions` | `task`, `job`, `expected_job_digest`, and optional `controller_tools` and `secrets` |
| `GET` | `/v1/sessions?after=<session_id>&limit=100` | Oldest first. `limit` is `1..1000`. |
| `GET` | `/v1/sessions/{session_id}` | none |
| `POST` | `/v1/sessions/{session_id}/prepare` | `expected_revision`. The job must turn on warm execution. Returns the session. |
| `POST` | `/v1/sessions/{session_id}/workspace` | `expected_revision`, `task`. The session must be open, writable and unused. See [Task binding](#task-binding). |

To read the next page of sessions, pass the last session ID you received as `after`. An empty page
means you have seen every session. An unknown `after` is `400 invalid_request`.

Prepare starts the warm session's agent process before the first turn, and records no operation.
A failure to start uses the code a failed turn would carry:

| Answer | What to do |
| --- | --- |
| `503 warm_limit_reached` | All warm slots are busy. Retry later. |
| `503 rate_limited`, `503 acp_timeout` | Retry later. |
| `409 credential_projection_error`, `409 invalid_session_target` | Fix the session. |
| `500 acp_process_error`, `500 acp_protocol_error` | The agent process failed. |
| `503 session_cleanup_error` | A runtime is waiting for cleanup. |

A stored session whose mode isn't `normal` is quarantined at startup and never runs. A new turn
returns `invalid_session_state`. Retire its record as described under quarantine.

#### Task binding

`POST /v1/sessions/{session_id}/workspace` writes one approved task into the session's workspace
and binds the session to it. Send it before the first turn. The body holds `expected_revision`
and a `task` object:

```json
{
  "expected_revision": 1,
  "task": {
    "offer_ref": "offer:checkout-idempotency",
    "title": "Make POST /checkout idempotent",
    "prompt": "A retried checkout request creates a second order.",
    "success_checks": ["A retry returns the first order."],
    "authority_limits": ["Don't change the public API."],
    "source_refs": ["issue:482"]
  }
}
```

| Field | Rule |
| --- | --- |
| `offer_ref` | Your stable reference for the approved task: 1 to 256 bytes of letters, digits, `_`, `.`, `:` and `-`. |
| `title` | One line, up to 120 bytes. |
| `prompt` | Up to 12,000 bytes. |
| `success_checks` | 1 to 20 distinct items, each up to 1,000 bytes. |
| `authority_limits` | Up to 20 distinct items, each up to 500 bytes. |
| `instruction_ref` | Optional. One reference, with the same rules as `offer_ref`. |
| `source_refs` | Up to 20 distinct references, with the same rules as `offer_ref`. |

Every string must be valid UTF-8, not blank and free of NUL. The encoded task is capped at
64 KiB. co:op adds the task to the workspace's task queue as a to-do task, with one subtask per
success check.

The response includes the `operation` and `session`. The session's `workspace_task` contains
`queue_id`, `task_id`, `id`, `offer_ref` and `draft_sha256`. `queue_id` and `task_id` are random
values co:op generates and saves, `id` is the task's folder name, and `draft_sha256` is the SHA-256
digest of the task as co:op encoded it. Binding the task increases the session revision by one and
records a `workspace.task_bound` event.

The session must be open, writable and parked, with no active, queued or previously used turns.
Otherwise, the request fails with `invalid_session_state`. Changing a task that the workspace
already holds under the same `offer_ref` also returns that error.

A stale `expected_revision` returns `revision_conflict`. An invalid task returns
`invalid_request`, as does submitting a different task to a session that is already bound.
Repeating the exact binding leaves the session unchanged.

### Workspace checkpoints

| Method | Path | Input/output |
| --- | --- | --- |
| `POST` | `/v1/sessions/{id}/checkpoint` | JSON: `session_ref`, `expected_revision`, `placement_generation`, `repository_ref`. Returns the operation and descriptor. |
| `GET` | `/v1/operations/{id}/checkpoint-bundle` | Streamed tar, exact `Content-Length`, SHA-256 `ETag` |
| `POST` | `/v1/sessions/{id}/workspace/restore` | Binary body plus `X-Coop-Expected-Revision` and base64-JSON `X-Coop-Workspace-Checkpoint` headers |

A credential found in newly exported content refuses capture with HTTP 409
`invalid_session_state`, including on replay of the same operation key. The workspace remains
intact and no checkpoint bundle is published. Correct the content before requesting a new capture.
One case answers `503` instead, when the job's default branch couldn't be checked.
[When capture finds a secret](#when-capture-finds-a-secret) lists every answer.

The other refusals of capture and restore:

| Answer | When |
| --- | --- |
| `409 invalid_session_state` | A workspace state you can fix: unresolved Git conflicts, changed submodules, an untracked link or special file, too many or too large untracked files, a missing or changed bound task, or a restore that must finish first. The detail says which. |
| `400 invalid_request` | Restore gets a malformed descriptor or bundle, or a bundle it must not apply: submodule changes, an unused LFS object, a file that would replace fork authority, or a task offer other than the session's task. |
| `400 invalid_request` | Restore's `Content-Length` is missing or differs from the descriptor's size. |
| `415` | Restore's content type differs from the descriptor's. |
| `500 internal_error` | A worker fault. |

The bundle download answers:

| Answer | When | Retry |
| --- | --- | --- |
| `404 operation_not_found` | The operation isn't a finished checkpoint. | No |
| `404 operation_not_found`, `workspace checkpoint bundle is no longer stored` | Cleanup has removed the bundle. | No |
| `500` | The worker couldn't read its own store. | Yes |

#### Capture and restore

To capture a checkpoint, the session must be idle, writable and bound to a task. You can capture an
open, exhausted or closed session, but not a discarded one. Capture keeps a closed session closed
and can't restart model execution. To restore a checkpoint, create an unused replacement session
with the same authorized base, and with the checkpoint's task offer (its bound task's `offer_ref`)
as the create request's `task`. Both requests require an idempotency key. Restore uses
the content type `application/vnd.coop.workspace-checkpoint.v2+tar`, and its `Content-Length` must
match the descriptor.

A v2 checkpoint streams Git objects with their types and verified LFS files. It includes new
commits, the final tracked tree, untracked files and task state. Restoring it recreates the exact
HEAD and working tree, but not the original split between staged and unstaged changes. The bundle
holds files only, so restore recreates the four task-state folders of `.agent/tasks` itself.
Other empty folders are not restored.

#### When capture finds a secret

A checkpoint leaves out Git objects the restoring worker can fetch from the job's
authorized source. That always covers the session's base. When the work was rebased onto, or merged,
a newer commit of the job's default branch, it can cover that commit's history too. Capture looks
for such a commit only after the export finds a credential. It then refreshes the job's source
through the controller's grant, as review does, and uses the newest commit the work shares with
the default branch. Refs, remotes and config in the workspace never count, because the agent can
write them. Every object that still travels is scanned again, so a credential the task added
refuses capture even if a later commit removed it. The bundle manifest records the commit as
`upstream_revision`.

Only the default branch counts. History from another branch, from a pull request or pinned commit
past the session's base, and every LFS file, upstream ones included, travels and is scanned. The
refusal says which case it met, never what matched and never a file path. A Git match can be a
commit message, a file name, or a file that many paths or commits share, so there is often no one
path to report. A path is also text the agent chose, and a file named after a token would put that
token in the answer. To find the match, run your own secret scan over the commits past the base,
their messages included, and over the untracked files:

| Answer | Meaning |
| --- | --- |
| `409 invalid_session_state`, `... a credential that neither the session base nor the job's default branch holds` | The Git content is the task's own, or comes from one of the sources above. Fix the content. |
| `409 invalid_session_state`, `... a credential in an LFS file` | An LFS file matched. LFS files always travel, upstream ones too. |
| `409 invalid_session_state`, `workspace checkpoint contains a credential` | An untracked file matched. |
| `503 repository_unavailable`, `... could not be refreshed ...` | The default branch couldn't be checked right now. Retry with a new idempotency key. |
| `409 invalid_session_state`, `... cannot be checked for it: ...` | The controller refuses read access to the job's repository, or the session no longer matches its job. Asking again won't change that. |

LFS files stay in the checkpoint even when they come from the upstream commit. The worker's
refresh downloads LFS content only for the job's selected commit and the current default head, not
for every commit between the base and the upstream, so a restoring worker can't yet fetch and
verify those files from the job's source. Leaving them out would also change what a worker
advertising `checkpoint-upstream:1` must be able to restore.

Restore refreshes the replacement session's source the same way and requires that exact commit to
be in the default branch's history. Every refusal comes before any file changes:

| Answer | Meaning |
| --- | --- |
| `503 repository_unavailable`, `... which could not be refreshed` | The default branch couldn't be checked right now, or the worker's copy couldn't be read. Retry with a new idempotency key on the same unused replacement session. |
| `409 invalid_session_state`, `... which the job's default branch no longer holds ...` | The refresh worked, and the default branch no longer contains the commit, for example after a force-push. The refused key keeps this answer, and the replacement session stays unused. Retrying won't help while the branch lacks the commit. If the branch gets the commit back (a force-push undone, or a refresh that read a default head from before a push), retry with a new idempotency key on the same session. |
| `409 invalid_session_state`, `... the controller refuses read access ...` or `... has no job authority` | Asking again won't change that. |

A restore that resumes after a crash already proved the commit before it started changing files,
so it checks only the worker's own copy and doesn't need the network again. If that copy lost the
commit, it answers `503 repository_unavailable`.

A worker that can restore a bundle with `upstream_revision` advertises `checkpoint-upstream:1`.
Restore such a checkpoint only on such a worker. The manifest is the bundle's first member, so a
controller can read the field there, or it can place every restore on a worker with the
capability. A checkpoint from v15.0.0 has no `upstream_revision` and restores as before. A worker
older than this change, v15.0.0 included, can't restore a bundle that has one. It reads the
unknown field as a malformed manifest, answers `500 internal_error` and changes no file. Retrying
there won't help.

To recover a retained workspace whose capture was refused only because of credentials already in
the upstream it was rebased onto, update both the worker that holds the workspace and the worker
that will restore it. Then request a new capture of the same session with a new idempotency key,
since the refused key replays its refusal. The session must still be idle and retained, and the
controller must still grant read access to the job's source. Restore the new checkpoint as usual,
and after a restore `503`, retry with a new key on the same unused replacement session. If capture
is refused again, the table above says why.

#### Limits and interrupted restores

Changed submodule commits need a separate authorized process to keep and verify their data, so
checkpoints refuse them, including intermediate submodule changes that were later reverted.

Checkpoint processing limits memory use and metadata size, but it sets no fixed limit on the data
itself. co:op checks disk space and cancellation throughout the transfer and Git operations, which
can stop the operation when space is low but can't prevent other host processes from filling the
filesystem.

co:op checks every archive entry and the task's identity in a separate area before changing live
files, and it saves the complete request body before marking the restore as running. If restore is
interrupted, the session can't run work, even after a restart. Restore resumes from the saved body.
Retry the same operation. Don't send a new key for a session that is already bound.

Capturing a checkpoint also reserves the runtime so a model turn can't change files during
capture. Restoring a checkpoint doesn't restore permission to publish. Review the candidate
again before publishing it.

Discard removes checkpoint artifacts only after verifying that the local session owns them, and it
resolves any interrupted restores for that session. You can still read older v1 artifacts, but you
can't restore them, because their patch-only format doesn't keep enough information to verify the
complete Git and LFS data.

### Turns

Submit a turn:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:turn:01J...' \
  -d '{"expected_revision":1,
       "prompt":"Investigate the failing readiness check."}' \
  http://localhost/v1/sessions/remote_.../turns
```

| Method | Path | Body/query |
| --- | --- | --- |
| `POST` | `/v1/sessions/{session_id}/turns` | `expected_revision`, `prompt`. Optional: `artifacts`, `min_target_index`, `rewind_target`, `output_contract`, `controller_tools` |
| `GET` | `/v1/sessions/{session_id}/turns?after=0&limit=100` | Continue after the numbered turn given by the cursor |
| `GET` | `/v1/sessions/{session_id}/turns/{turn_id}` | none |
| `GET` | `/v1/sessions/{session_id}/turns/{turn_id}/artifacts/{artifact_id}` | raw generated image |
| `POST` | `/v1/sessions/{session_id}/turns/{turn_id}/cancel` | `expected_revision` |
| `POST` | `/v1/sessions/{session_id}/turns/{turn_id}/validation` | `candidate_sha256`, `verdict`. `accept` forbids `violations`, and `reject` requires 1 to 20. |

Before accepting, rejecting or cancelling a turn awaiting validation, co:op stops and removes
the provider runtime and temporary credential files that produced its candidate. If it can't
confirm cleanup, the API returns `503 session_cleanup_error`. The candidate remains
`awaiting_validation`, and your decision hasn't taken effect.

That failed operation is finished: retrying its idempotency key returns the same failure. After
the background cleaner or an operator fixes cleanup, fetch the current candidate and submit your
decision with a new idempotency key.

A turn's `controller_tools` replaces the session's tool endpoint for that turn only. Without it
the turn uses the session's. Sessions and turns report the binding they used as
`controller_tools_digest`, never its token.

The public turn response excludes the prompt, idempotency data, `min_target_index` and
`rewind_target`. You can see the effect of those last two settings in the session's `target`
and `session.target_rotated` event. For a completed turn, `assistant_message` is the response
to show the user. co:op doesn't publish hidden reasoning, raw tool calls, raw ACP frames or box
logs in that response.

A completed turn's `stop_reason`, also in its `turn.completed` event, says why the agent stopped:

| `stop_reason` | Meaning |
| --- | --- |
| `end_turn` | A finished answer. |
| `max_tokens` | The agent ran out of output tokens. |
| `max_turn_requests` | The agent hit its request limit. |
| `refusal` | The agent declined. |

The last three still complete the turn with whatever reply the agent gave, so check the reason
before you treat `assistant_message` as final. With semantic validation, the candidate carries the
reason while it waits and keeps it when you accept it. A turn the agent ends with an error fails
with `acp_agent_error`. `acp_cancelled` means the turn was really cancelled.

A completed turn includes `usage` when the adapter reports it:

| Field | What it holds |
| --- | --- |
| `input_tokens` | fresh input tokens |
| `cached_input_tokens` | cached input tokens |
| `output_tokens` | output tokens |
| `reasoning_tokens` | reasoning tokens |
| `cost_usd` | the provider's cost, when available |
| `cost_recorded` | `true` only when the provider reported a cost |

Check `cost_recorded` to distinguish a reported zero cost from a missing cost: it is
`true` only when the provider reported a cost, and it is left out otherwise. A `usage` object
without `cost_recorded`, as Codex turns report it, means no cost was recorded, not a free turn.

ACP reports the cumulative cost of the provider session, and co:op calculates this turn's share
before returning it, including after daemon restarts or adapter-process resets. Fresh and cached
input tokens are reported separately because providers charge different rates for them, and
combining them before calculating cost would overestimate the bill. If the adapter reports no
usage, co:op leaves the object out. Missing measurements are never represented as zero usage or
free work.

A completed turn may include `output_artifacts` for images the agent generated or saved in the
turn's `.coop-output/<turn_id>` directory. Each record has an opaque ID, a safe filename, the
media type, a SHA-256 digest and the exact byte count, but not the image itself. Download it
through the raw endpoint, which returns the saved file with matching `Content-Type`,
`Content-Length` and `ETag` headers. The saved file can't change. An artifact ID the turn doesn't
have answers `404 turn_not_found` with the detail `output artifact not found`. A missing turn
keeps the detail `turn not found`.

co:op captures image blocks and embedded image resources from ACP tool updates in output order,
naming them `generated-1.<ext>`, `generated-2.<ext>` and so on. Image bytes don't count toward
the text transcript limit.

co:op inspects text tool updates one frame at a time and then discards them, so a long turn doesn't
fail only because its tool updates add up to a large transcript. Separate limits still apply to
assistant text, each incoming frame, the turn's duration and saved output artifacts.

Images follow these rules:

- Only PNG, JPEG, WebP and GIF are accepted.
- A turn returns at most five images. Images from tool updates and files in the turn's directory
  share that limit, and a repeated image is kept once.
- A file in that directory without a `.png`, `.jpg`, `.jpeg`, `.webp` or `.gif` extension is
  ignored.
- co:op rejects symlinks, special files, mismatched content, a sixth image, a file over 8 MiB, or
  more than 8 MiB in total.

co:op removes the temporary output directory before completing the turn, so generated charts don't
become repository changes. The container sees the path `.coop-output/...`, but its files are
stored in co:op's private session state on the host, never in the session's checkout. Text
attachments are kept there under `.coop-output/.inputs/` so later turns can reread them.

Cancellation first asks ACP to cancel the turn. co:op then closes the turn's ACP process and gives
it up to five seconds (thirty with filtered networking) to stop and remove its box, kills whatever
is still running, and removes the box. The cancel request waits about 15 seconds for that
cleanup, in both network modes, and answers with the `cancelled` turn once the cleanup is proven.
The wait is capped because a connected worker sends its write requests one at a time, so other
sessions' requests to the same worker wait behind a cancel. A cleanup still running when the wait
ends, or a process that could not be stopped, answers `operation_uncertain`. Read the turn later,
since the operation settles once the cleanup finishes. This doesn't undo actions already taken in
external systems.

### Events

```bash
curl --unix-socket "$SOCKET" \
  'http://localhost/v1/sessions/remote_.../events?after=41&limit=100'
```

The events endpoint returns a JSON array ordered by `sequence`, which increases within each
session. Save the last sequence you processed, and after a disconnect, request `after=<sequence>`
to continue from that point.

Events stored privately for the worker's owner include the identity, sequence, turn ID, type,
version, timestamp and payload.

Tool evidence has size limits but may include filesystem paths, arguments, results and diffs.
Events describing tool starts and finishes, thoughts, progress, plans, permission decisions and
sent prompts also carry `checkout_root`. The connector reads it to remove the checkout path before
forwarding the event.

The connector forwards a filtered version of activity events to the controller. It includes tool
titles, inputs and results, plus the model's thoughts, progress and plan, with the session's host
checkout path removed. The thought above reaches the controller as
`The failing test is lib/a_test.go.` Each field has a size limit:

| Field | Limit |
| --- | --- |
| Titles | 1 KiB |
| Text | 8 KiB |
| Tool fields | 16 KiB. Larger fields are sent as a `preview` marked `truncated`. |
| One event | 64 KiB |

If a field appears to contain a secret, the connector withholds the entire field. The event's
`withheld` object identifies the field and reason, such as `likely GitHub token`. When tool
input is withheld, the event still identifies the MCP server and tool. The structured
`path_context` includes only project-relative paths and scope warnings, never the host checkout
root.

Each event payload is limited to 256 KiB. A page also has a total byte limit, in addition to its
`limit` on event count, and the endpoint returns fewer events instead of cutting one short.

#### Lifecycle events

These event types record what co:op itself decided:

```text
session.created
workspace.task_bound
session.state_changed
turn.queued
turn.started
turn.awaiting_validation
output_contract.rejected
assistant.message
turn.completed
turn.failed
turn.cancelled
turn.interrupted
budget.exhausted
session.target_rotated
session.parked
session.closed
workspace.discarded
network                 # a filtered run: run_id, denials, alerts
```

co:op records a `network` event for blocked requests when a filtered run's network record is
finalized. It can also report alerts, such as a mismatch in network permissions or incomplete
evidence. A run with no refusals and no alerts produces no event, so this event isn't a heartbeat
for every turn. In the payload:

- Destinations are grouped and capped, with an `omitted_destinations` count.
- Alerts are capped.
- `evidence_id` identifies the saved event that `coop net blocked` can open.

The event follows the same disclosure rules as the network routes. A destination appears only when
the session job set `egress.export_destinations: true`.

`workspace.task_bound` records a [task binding](#task-binding). Its payload holds `offer_ref`,
`draft_sha256`, `queue_id`, `task_id` and `id`, the values in the session's `workspace_task`. A
checkpoint restore appends it too, with `base_commit` and `restored: true` added.

`output_contract.rejected` records a rejected candidate within a turn. When a provider response
fails the schema check, co:op records `attempt`, the contract's `sha256` and an `error` with
a size limit. When your controller sends a `reject` verdict, the event instead includes
`attempt`, `candidate_sha256`, `semantic: true` and your `violations`.

The connector forwards lifecycle events without their payloads, except for `network` events.

#### Activity events

Activity events describe what the model does during a turn. co:op records them before the event
that ends the turn, so a client that stops polling at `turn.completed` has already received
that turn's activity events:

| Event | Payload fields |
| --- | --- |
| `tool.started` | `tool_call_id`, `title`, `kind`, `input`, `path_context` |
| `tool.completed` | `tool_call_id`, `title`, `kind`, `status`, `input`, `output`, `content`, `locations`, `terminal_exit`, `path_context` |
| `model.plan` | `entries` |
| `model.thought` | `text` |
| `model.progress` | `text`: outward commentary, not private reasoning |
| `permission.decided` | `tool_call_id`, `title`, `outcome`, `option_id`, `option_kind` |
| `activity.elided` | `dropped`, `reason` |
| `provider.backoff` | `attempt`, `target`, `next_target`, `retry_after_seconds`, `reset_at`, `all_limited_until` |
| `provider.alive` | `frames`, `bytes`, `last_kind` |
| `prompt.sent` | `version`, `state`, `text_sha256`, `text_bytes`, `parts`, `blocks` |

Session activity replaces structured `input_values` fields with `"[REDACTED]"` before
saving previews. This covers JSON in tool titles, arguments, results, plans, progress
and thought summaries, even when other text surrounds the JSON. A message can span
several chunks. When the app cannot safely separate a private value from the rest of
the message, it can omit the whole string. The worker repeats this check before
forwarding older activity and permission events and withholds unsafe partial previews.
The tool still receives
its original arguments. Treat free text as sensitive if a tool repeats an input there.

When the provider reports it, `terminal_exit` contains the command's numeric `exit_code`, its
termination `signal` or both. These fields are separate from the output, so truncating an output
preview doesn't remove the exit result.

When a tool provides structured file information, `path_context` includes `basis: "lexical"`
and up to 16 `paths` entries. Each entry uses a JSON-pointer `source` to identify where the
information came from. Its `scope` is `project`, `outside` or `unknown`. Only project-relative
files receive a `path`.

The host checkout root is never exported. `partial: true` means some path information was left out.
co:op classifies paths by their spelling. It doesn't check where symlinks lead, decide whether
access is allowed or guess missing paths from tool titles or shell commands. A later tool update can
add paths to the completion event without changing the start event.

co:op extracts paths before shortening large diffs into previews. It marks URI-shaped paths as
unknown and doesn't treat them as checkout files. Before forwarding an event, the connector checks
the path fields again, drops entries it can't verify and marks the context `partial`. It also
applies the size limits and secret scan described under [Events](#events) to titles and inputs.

`provider.backoff` reports a confirmed provider rate limit. co:op sends at most one such event for
each configured model target in a turn.

- `attempt` numbers the events from 1 within the turn.
- `target` identifies the model target that reached its rate limit.
- `retry_after_seconds` says how long that target must wait. co:op uses the provider's reset time
  when available, or its own limited backoff otherwise.
- If co:op switches to another target, the event includes `next_target`.
- If every target is limited, the last backoff includes `all_limited_until` instead.

Use these events to tell a turn waiting for a rate limit from one that has stopped responding.
Waiting can still be expected progress, so silence alone isn't a reason to cancel the turn.

`provider.alive` confirms that the worker is still receiving data. It helps when the provider CLI
retries a rate limit internally: co:op's model selection never sees that limit, so it can't send a
backoff event, and the CLI may keep sending ACP frames with no tool calls or other activity events.

`frames` and `bytes` count all ACP frames received for the current turn's prompt. Compare these
cumulative counts, not the timestamp, to tell new activity from a repeated event. `last_kind`
identifies the latest frame as its JSON-RPC method, a session-update type after a colon, or
`response`, and contains no frame content. Repeated events with the same kind tell you what the
provider is still sending.

co:op sends this event at most once per minute, and only when it hasn't already reported other
activity in that interval. If the provider sends no frames, there's no event, so your client still
needs a timeout for turns that go completely silent.

`prompt.sent` records each prompt co:op sent to the model. `state` is `sent`, `failed` or
`uncertain`, and `text_sha256` and `text_bytes` describe the whole text. `parts` splits that text
in order, and each part's `kind` says what it holds:

| `kind` | The part |
| --- | --- |
| `caller_prompt` | Your prompt, as `sha256` and `bytes` only. |
| `output_schema` | Your output schema, as `sha256` and `bytes` only. |
| `text` | Text co:op wrote around them, with `text`, `sha256` and `bytes`. |
| `omitted` | Such text when it is too large, as `sha256` and `bytes` only. |

`blocks` lists the attached images and resources by `type`, `name`, `media_type`, `sha256` and
`bytes`. Rebuild the text from your own prompt and compare digests to prove what the model got.

The connector forwards `prompt.sent` too, without `checkout_root`. It sends a `text` part that
looks like a secret, contains the checkout path or is too large as `withheld`, with a `reason`.
These fields reach only the worker's own events route:

| Event | Field the connector leaves out |
| --- | --- |
| `provider.alive` | `last_kind` |
| `permission.decided` | `option_id` |
| `activity.elided` | `reason` |

A turn fails with `acp_quiet` if the model sends nothing for 15 minutes after its tools have
answered. Only the model's text, thoughts, plans and tool calls count as output, and liveness events
don't. This timeout doesn't apply before the first tool finishes or while a tool is running. The
error reports the silent duration and the provider's last frame kind. You may retry the turn,
because this error reports a silent model and not a failed project task.

If the ACP process exits before returning an answer, the turn fails with `acp_process_error`. The
detail includes its exit status or signal and a summary of stderr: line and byte counts, a digest
for grouping similar failures, and fixed categories such as rate limit, authentication, network or
crash. co:op masks digits and hexadecimal runs before it calculates the digest. The stderr text
itself never leaves co:op.

### Budget

Extend a session's turn budget:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:extend:01J...' \
  -d '{"expected_revision":9,"additional_turns":20}' \
  http://localhost/v1/sessions/remote_.../budget
```

You can extend the turn budget only up to co:op's global `max_turns` limit. Your controller must
decide who may authorize an extension and how much to spend. co:op enforces the numeric limit and
prevents the same request from being applied twice.

Submitting a turn to a session that has used its whole budget returns `409 budget_exhausted`.
Extend the budget, then submit again with a new key.

The budget counts turns that ran, not turns waiting in the queue. A submit is accepted while
`turns_used` is below `max_turns`, even if the turns already queued would use up the rest. When the
last budgeted turn finishes, the session becomes exhausted and each turn still in the queue ends in
state `budget_exhausted` with error code `budget_exhausted`, without running. To keep them, extend
the budget before the last budgeted turn finishes.

### Changes

```bash
curl --unix-socket "$SOCKET" \
  http://localhost/v1/sessions/remote_.../changes
```

`GET /v1/sessions/{session_id}/changes` returns:

- the immutable `base_commit`, the current `fork_head` and `fork_tree`, and the current
  `parent_head`
- the fixed `admitted_source_tree`, for a repository-backed session with a source binding
- paths classified as `committed`, `staged`, `unstaged`, `untracked` or `conflicts`
- ahead and behind counts, and base-to-head divergence counts, in `parent_divergence`
- a page of the binary patch, with a size limit
- `patch_digest`, the exact `patch_bytes`, `patch_offset`, `patch_next_offset` and `patch_has_more`

Compare `admitted_source_tree` with the current tree to distinguish changed content from empty
commits or changes that were committed and later reverted.

For a session whose job has a GitHub source, every changes read, each page included, finds the
current `parent_head` by fetching the default branch from GitHub. It asks your controller for a
fresh source grant each time, so the read needs the controller's read authority for that
repository. Without a grant it fails with `503 repository_unavailable`, or
`409 invalid_session_state` when the controller refuses the grant with `403`
([Errors](#errors)). A session without a source has no parent to fetch.

To fetch the next patch page, pass the last page's `patch_next_offset` as `patch_offset`, and a
`patch_limit` in bytes:

```bash
curl --unix-socket "$SOCKET" --get \
  --data patch_offset=65536 --data patch_limit=65536 \
  http://localhost/v1/sessions/remote_.../changes
```

`patch_limit` can't exceed the job's `max_patch_bytes`, and offsets can't exceed 1 GiB. Check
`patch_digest` as you page through the result. If it changes, start again at offset zero so you
don't combine pages from different patches. `patch_has_more` says whether pages remain, and
`truncated` is true whenever the response contains less than the complete patch.

For an operator fleet verification job, request the unpaged changes with
`verification_turn` and `candidate_sha256`. co:op checks that exact pending candidate
and finishes runtime cleanup before computing `working_source_digest`. The digest
covers HEAD, the index, the tracked working tree and unignored untracked files.
The bound task's generated artifacts travel in its checkpoint. Other untracked
files in the task folder still affect verification.

The JSON response encodes `patch`, `path_bytes` and `old_path_bytes` as base64. `patch_bytes` is an
integer giving the complete patch's size. A valid UTF-8 filename also appears in `path`. Filenames
containing arbitrary bytes are preserved in `path_bytes`. If Git fails, the endpoint returns an
error, never an empty change list. A discarded session has no workspace left, so reading its
changes returns `409 invalid_session_state` with a detail that says the session was discarded.

### Network

```bash
session=http://localhost/v1/sessions/remote_...
curl --unix-socket "$SOCKET" "$session/network"
curl --unix-socket "$SOCKET" "$session/network/connections"
curl --unix-socket "$SOCKET" \
  "$session/network/explanations/<event_id>"
curl --unix-socket "$SOCKET" "$session/network/receipt"
```

These four endpoints only read data. They don't probe a gateway or approve, grant or expand
network access, and the session API can't grant network permissions.

`GET /v1/sessions/{session_id}/network` returns:

- the session's fixed `mode` and `fingerprint`
- the `requested` and `effective` rule texts
- `current`: the newest run's saved observation summary, or `{"status":"no run yet"}`
- an `alerts` list with a size limit

`GET /v1/sessions/{session_id}/network/receipt` combines the records for all of the session's
runs into one versioned report. It tracks `finality` separately from `completeness`. The report
becomes `final` only after the session is closed and every run's record is final. A `final`
report can still be `partial` if some evidence is missing.

The worker saves these records in the owner's registry, so both endpoints keep working after
container cleanup. A session that never used filtered networking returns
`{"available":false,"reason":"..."}` instead of an empty record.

`GET /v1/sessions/{session_id}/network/connections` returns the collector's live connection records
for the newest run, with a row limit. The response includes `status` to describe freshness, using
the same values as the summary, plus `as_of` and `detail_truncated`. Before the first run, the
endpoint returns `{"status":"no run yet","connections":[]}`.

For an open or offline session, the summary's `current.status` stays `no run yet` however many runs
there were, and connections answers `{"status":"not filtered","connections":[]}`. Read `mode` to
tell these apart from a filtered session before its first run.

`GET /v1/sessions/{session_id}/network/explanations/{event_id}` returns one saved refusal from this
session's runs. It includes the event, the reason, where the evidence came from and whether co:op
drafted a proposed rule. Each run keeps a limited number of events. If the requested event has aged
out, the endpoint returns `{"available":false,"reason": "event_not_retained"}`, which doesn't mean
the event never existed.

`projection` states what the response discloses. It is `destinations-withheld` unless the
session job set `egress.export_destinations: true`. With that setting, it is
`destinations-included`, and the response includes rule texts and observed names.
The daemon controls this disclosure. The connector forwards each answer unchanged and can't choose
different destinations, rules or disclosure settings.

| Method | Path | Body/query |
| --- | --- | --- |
| `GET` | `/v1/sessions/{session_id}/network` | none |
| `GET` | `/v1/sessions/{session_id}/network/connections` | none |
| `GET` | `/v1/sessions/{session_id}/network/explanations/{event_id}` | none |
| `GET` | `/v1/sessions/{session_id}/network/receipt` | none |

### Session evidence

```bash
curl --unix-socket "$SOCKET" \
  http://localhost/v1/sessions/remote_.../evidence
```

This endpoint returns a versioned, size-limited report for a controller's session-inspection page.
It covers:

- the network settings approved for the session
- activity observed during its newest run
- the combined network record for all its runs
- the approved task assigned to its workspace, read from the current task folder

The endpoint reads saved evidence without probing a gateway or starting a runtime. It can't grant
additional access and accepts no query parameters, so callers can't change what it discloses. The
daemon checks the report against its format and disclosure rules before sending it. If the report
fails that check, the endpoint returns `500 internal_error` instead.

Each section reports whether its data was available, so you can tell a failed read from a successful
read that found no activity:

| Section | Status words |
| --- | --- |
| `network.access` | `captured`, `not_filtered`, `unavailable` |
| `network.observation` | `observed`, `no_run`, `not_filtered`, `unavailable` |
| `network.receipt` | `available`, `not_filtered`, `unavailable` |
| `task` | `bound`, `unbound`, `unavailable` |
| `task.snapshot.state_note` | `captured`, `absent`, `withheld` |

An `unavailable` section includes a `reason`. A session that never ran filtered reports
`not_filtered`. The network settings (`mode`, `fingerprint`) come from the saved session record and
can't change. If the host can't read the network registry, those settings stay available while the
affected sections report that they couldn't be read. Before its first run, a filtered session
reports `no_run` and a `provisional` receipt with `run_count` `0`, not an empty activity counter.
An open session's run records are kept, so its evidence and its final receipt stay as they were.
When a session has been closed or discarded for more than 90 days and each of its runs ended more
than 90 days ago with its cleanup finished, the worker removes those runs and the session's saved
network policy together. After that, `access`, `observation` and `receipt` report `unavailable`.

Counters are unsigned decimal strings so JavaScript clients can preserve values above 2^53
without rounding them. A `null` counter means the metric was not measured, never that it was
`0`.

Each response list has a size limit, and the report counts omitted entries in `omitted_denials`,
`omitted_connections`, `omitted_alerts` and `omitted_run_references`.

The report follows the network endpoints' `projection` setting. Destination names appear only
with `destinations-included`. When a name is withheld, the refusal includes
`destination_withheld`, so callers can distinguish a hidden name from a missing one.

`task` includes the fixed task identity saved for the session and a snapshot of its folder at
the time the report is captured:

- its state
- the same `state_sha256` used for the task data in a workspace checkpoint
- the checklist labels that match the checkpoint's completion flags
- a list of files and their digests
- the agent-written `state.md`

The `state.md` note has a size limit and is withheld in full if the scan flags a likely secret. The
worker keeps the current snapshot, not a history of task transitions, so save successive snapshots
if your controller needs that history. If a bound task's folder is missing, the report returns
`unavailable` and keeps the task's identity instead of returning an empty task.

| Method | Path | Body/query |
| --- | --- | --- |
| `GET` | `/v1/sessions/{session_id}/evidence` | none |

### Review

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:review:01J...' \
  -d '{"expected_revision":12,
       "commit_message":"Add per-worker memory metrics"}' \
  http://localhost/v1/sessions/remote_.../review
```

Use the optional `commit_message` to set the reviewed commit's message, up to 4,096 bytes. If
you omit it, co:op uses `Reviewed changes`. It also adds the `Coop-Review: <operation id>`
trailer. The message is saved in the reviewed commit and stays the same when that commit is
published.

You can review a session only when all of these are true:

- It is parked.
- It is open or exhausted.
- It has no queued turns.
- Its fork is clean and committed.

co:op records the exact source and parent commits and trees, then prepares a temporary candidate
based on the current parent `HEAD`. It runs the saved job's check against that candidate and
returns:

- the creation base, source, parent and candidate commit and tree identities
- the saved PR number, ref and head, when the session came from an existing PR
- the rebase result in `rebase`, `clean` or `conflict`, and the check result in `gate`
- `gate_output`: the check command, its `exit_code` if it returned one, the number of saved output
  bytes and whether all output was kept (`complete` confirms it was, `incomplete` explains what is
  missing, and `lost` means no output was kept)
- policy findings, with a size limit
- a size-limited inline preview of the patch from the parent tree to the candidate tree
- `patch_truncated`, `candidate_retained`, `publishable` and stable reason codes in
  `not_publishable_reasons`

| `gate` | The check |
| --- | --- |
| `passed` | passed |
| `failed` | failed |
| `none` | isn't configured |
| `startup_error` | couldn't start. `gate_error` holds the startup error text. |
| `not_run` | didn't run, as after a rebase conflict |

#### How the check runs

The saved job's `check.argv` is the only remote review command. The worker's `COOP_GATE`, the
parent's `gate:` and candidate changes can't replace it. The first two still apply to ordinary
local fork merges.

The check runs in an isolated container using the session's saved network mode and, for filtered
runs, the exact saved network permissions. It ignores the repository's `box:` settings and the
worker's runtime arguments, environment file and MCP configuration. It uses the saved work
environment plus check-only overrides, with the same CPU, memory and process limits as model
turns. It also applies the candidate's [`review:` settings](configuration.md#review-checks).
Where the job and `review.env` set the same variable, the job's value wins. Project defaults in
`runtime.environment` apply below `review.env`. The check uses the
same granted project toolchain or worker-configured image as the turns. Without a project runtime,
it continues to use the worker-configured image, or co:op's client image for a filtered job.

The check can create ignored build files in its temporary checkout. If it changes the reviewed
source, the result can't be published. A failed check blocks automatic publication. A review with
no configured check, or with a check that couldn't start, reports `publishable: false`. The
controller may grant publication of that unchecked change to a new draft PR. On an existing PR,
a controller can explicitly authorize handing a failed or unavailable check to repository CI.

When your controller authorizes publication, the change may edit CI workflows. Running repository
checks is part of the authorized task and doesn't need a separate human approval. The scan still
checks workflow contents for credentials and refuses files hidden from the box, changed
`.coopignore` files, automatic local hooks and new package installation scripts. A hook nested under
`.github/workflows/` still counts as a local execution finding. Local fork merges keep their own
protections. Publication still needs a fresh controller grant for the exact saved candidate and
destination, and repository CI permissions and environment protections also apply.

The JSON response encodes the patch preview as base64. A shortened preview doesn't prevent
publication, because co:op saves the exact candidate commit and verified LFS objects in private host
storage, separate from the model's workspace.

When a controller is fixing an existing PR, it may send `parent_head` with the review request.
This must be the exact commit selected by the job's source binding. The candidate is reviewed on
that immutable parent, including after the check finishes, so a newer default branch cannot
remove the PR author's original changes. Changing the parent under the same idempotency key is
refused. Use this field only when the worker advertises `existing-pr-publication:1`.

For the same saved inputs, co:op creates the same single candidate commit on the reviewed parent,
before running the check. `source_head` records the model's original commit before that candidate
was prepared.

co:op scans the changes between the parent and candidate for secrets, including large files, binary
Git objects and LFS files. If LFS attributes changed, it also scans the resulting LFS files. If any
content can't be read, review fails, because co:op doesn't assume that unreadable content is safe.

#### When a candidate can be published

`publishable` tells you whether this exact candidate passed the requirements for publication.
It doesn't grant permission to push or merge. It is false when `not_publishable_reasons` lists any
of these codes:

| Reason | The candidate has |
| --- | --- |
| `rebase_conflict` | a conflict |
| `gate_not_configured` | no configured check |
| `gate_failed` | a check that failed |
| `gate_startup_error` | a check that couldn't start |
| `gate_modified_candidate` | a check that changed the reviewed source |
| `policy_findings` | findings from policy checks |
| `parent_moved`, `source_moved` | a changed parent or source |
| `fork_owner_active` | a remaining fork-worker record, even if its process has exited |
| `no_changes` | no changes to publish |

`candidate_retained` tells you whether co:op saved the exact candidate, which it can do even if the
check is missing or fails. Saving it doesn't authorize publication.

`publishable` is advice for your controller, and the worker enforces a narrower rule. For a new
draft PR it refuses a conflict, a failed check, policy findings, an empty change and a candidate
that wasn't saved. It doesn't refuse a missing check or one that couldn't start, so your
controller decides whether to grant those. For an existing PR it requires `publishable: true`.

To publish, use the saved `candidate_head` unchanged, get a separate controller grant and update the
destination ref only if it still matches the expected value. Never reconstruct the result from a
patch or the model's later workspace. Discarding a session deletes its saved candidates, so keep
sessions whose reviewed changes still need to be published.

A review can continue after the requesting connection ends. Once its operation succeeds, fetch
`GET /v1/sessions/{session_id}/reviews/{operation_id}` for the saved `operation` and `review`
response. This doesn't start or resume the check. The endpoint refuses requests for another session,
an operation that isn't a review, or an unfinished review. `policy_findings` and
`not_publishable_reasons` are always arrays, even when empty.

#### Gate output

The review keeps the stdout and stderr of the gate (the check command) and co:op's startup messages
as printed, whether the gate passes or fails. Read the output page by page with
`GET /v1/sessions/{session_id}/reviews/{operation_id}/gate-output?cursor={cursor}`, starting without
a cursor:

```json
{
  "output": "1 test, 1 failure\n…",
  "next_cursor": "1048576",
  "bytes": 1843200,
  "complete": true
}
```

Each page contains at most 1 MiB of output and ends at a character boundary. Invalid UTF-8 bytes
appear as U+FFFD replacement characters. `next_cursor` is `null` on the last page. `bytes`
reports the total amount of saved output. When `complete: false`, `incomplete` explains what
is missing. co:op keeps at most the first 64 MiB.

If no output was saved, the response is `{"lost":"<why>"}`. This can happen because no check
ran, writing the output failed, or the session was discarded. Output can be read only through the
session that owns the review, and discarding that session removes it.

### Publish a reviewed candidate

`POST /v1/sessions/{session_id}/reviews/{review_operation_id}/publish` uses a new
`Idempotency-Key` and this JSON body:

```json
{
  "authorization_ref": "approval:42",
  "candidate_head": "<exact reviewed commit>",
  "candidate_tree": "<exact reviewed tree>",
  "branch": "automation/fix",
  "base_branch": "main",
  "expected_head": "",
  "pull_request_number": 0,
  "title": "Fix retry handling",
  "body": "Reviewed changes and verification details."
}
```

Leave `expected_head` empty to require a new branch. To update a previously authorized PR,
provide its number and the exact commit you expect it to point to. The operation returns `202`
while running. Use the operation key to check its state, then fetch
`GET /v1/sessions/{session_id}/publications/{operation_id}` for the completed `operation` and
`publication` response. Retry with the same key and identical request.

If the worker refused the publish, a retry with the same key returns that saved error with its
status again, as other mutations do. It never answers `202` for a publish that already failed.

The result's `status` is one of:

| `status` | Meaning |
| --- | --- |
| `published` | The commit was pushed. The result has the exact commit, tree and PR result. |
| `published_target_changed` | The commit was pushed, but the PR changed during the operation. |
| `published_target_unverified` | The commit was pushed, but its PR view could not be confirmed. |
| `conflict` | The result has the verified existing PR and its observed remote head. |
| `refused` | The result has a stable `error_code`. |

Treat any `error_code` you don't recognise on a `refused` publication as a final refusal: don't
retry it, and publish to a new branch. Ignore fields you don't recognise in a publication result.
Later versions may add codes and fields.

#### Publication grants

The worker requests fresh credentials from your authenticated controller at
`POST /v1/coop-workers/jobs/{job_ref}/publication-grants`. The request identifies the session,
job digest, review operation, original command key, repository and exact publication request.
Your controller returns that same repository identity, a `token`, its `expires_at` time and
the GitHub App's `actor_id`:

```json
{
  "repository_ref": "repo:acme-app",
  "github_repository": "acme/app",
  "github_repository_id": 734512908,
  "token": "ghs_...",
  "expires_at": "2026-12-01T16:04:05Z",
  "actor_id": 41898282
}
```

Your controller decides whether publication is approved. co:op doesn't require a product-specific
approval format. A `403` permanently refuses this operation. Temporary failures can be retried.

The worker sends Git and LFS data directly from the saved candidate to GitHub, and creates a
draft PR or updates the exact existing PR owned by the App. If a person has already marked that
PR ready for review, co:op preserves that choice.

#### When a publish is refused

A first publish settles as `published` only with a GitHub App installation token and the `actor_id`
of that App's bot user, because the worker accepts a PR it opened only when the bot is its author.
A refusal in this mode doesn't always mean nothing was written. The worker:

1. Looks for the PR.
2. When there is none, pushes the branch and looks again before it opens one, because an earlier
   attempt may have opened it. So `publication_existing_pull_request_changed` can arrive after the
   push.
3. Opens the draft PR or updates its title and body, then checks the PR GitHub returns. So
   `publication_pull_request_mismatch` can arrive after both writes, and the branch and PR stay on
   GitHub.

A personal token, or an `actor_id` that isn't the App's bot, gives exactly this
`publication_pull_request_mismatch` result. A retry after a lost response that is refused before it
sees the branch on GitHub reports `publication_push_outcome_unverified` instead, because an earlier
attempt may have pushed (see below). Fix the grant, then check GitHub before you publish again: a
later publish to the same branch is refused with `publication_existing_pull_request_changed` while
an open PR the App doesn't own exists for it, so close that PR and publish to a new branch.

The worker never adopts, reopens or pushes to a branch whose PR someone else opened, even after
that PR is closed. When every PR GitHub lists for the branch is closed and none is the App's own,
the publish is refused with `publication_branch_has_closed_pull_request`, and the result gives the
newest of them. The worker looks before it pushes, so this refusal normally comes before anything
is written. It looks again after the push, before it opens a PR, so when such a PR appears in
between, the refusal comes after the branch was pushed but never after a PR write. Only the first
100 PRs for the branch are read. When there are that many, the refusal is
`publication_existing_pull_request_changed` instead, since an open PR could be among the rest:

```json
{
  "status": "refused",
  "error_code": "publication_branch_has_closed_pull_request",
  "closed_pull_request": {
    "number": 3,
    "url": "https://github.com/example/repo/pull/3"
  }
}
```

Publish to a new branch. A PR of the App's own that someone closed still refuses as
`publication_existing_pull_request_changed`, so a publish never reopens what a person closed.

#### Update a person's PR

To update an existing PR owned by a person, send `mode: "existing_pull_request"`, its exact number,
branch, base branch and `expected_head`. This requires a review whose `parent_head` equals both that
expected head and the job's selected commit. An ordinary request requires a passed check. A worker
advertising `existing-pr-check-override:1` also accepts `check_override: true` on this request when
the controller grants that exact push. The reviewed candidate must be retained and its only
blocker must be a failed, unconfigured or unavailable local check. The review preserves its original
result. The worker proves the candidate descends from the selected commit, renews the controller grant after preparation, checks
the PR again, and pushes with an explicit lease for that exact old commit. A newer or deleted branch
is never overwritten. This mode never creates a PR or changes its title, body or draft state.
`title` and `body` remain required bounded strings in the request but are unused in this mode.

A confirmed push has a receipt even when the subsequent PR read fails or observes changed
metadata. GitHub's PR view can lag a push by a few seconds, so the worker reads the PR again for
up to 15 seconds before it reports `published_target_unverified`. It reports `published` only
after it sees the pushed commit on the PR. These results carry `target_observation` alongside the
original branch, commit and PR identity. Its state is `changed_after_push` or
`unverified_after_push`, with the bounded observed refs, repository IDs, head and PR state when
available. A controller must report the warning and must not treat this as permission to resolve
review threads or continue automatic edits.

#### Lost responses and the publication journal

In both modes the worker journals an attempted push before Git runs and retains confirmed results
independently of command acknowledgements. A confirmed result replays without new credentials,
even if the branch has changed since. If an earlier attempt has no confirmed result and a later one
is refused before it sees the branch at the candidate (permission revoked, the branch changed, or a
PR the App doesn't own appeared), the terminal code is `publication_push_outcome_unverified`. A
refusal found after the worker saw its branch at the candidate keeps its own code. The commit may
already have been pushed. Check the frozen intent and GitHub history manually. Do not automatically
retarget or start another fix.

The journal is one small file per publish intent in the worker's `publication-results` folder. The
service removes a file only when both of these hold:

- The file was last written more than 30 days ago.
- The publication operation with the intent's idempotency key has finished, as `succeeded` or
  `failed`.

Operations are never deleted, and a finished one answers every later request with its key,
including a controller's redelivery, from its saved result without running the push again, so the
file can no longer change an answer. The 30 days cover a state folder restored from an older copy.
A file that belongs to a running or unknown operation stays. A file that co:op can't read and
verify stays for good, since it may be the only evidence of a push. A temporary file that an
interrupted write left behind goes once it is 30 days old. The check reads only files older than 30
days, and runs when the service starts and after each publication finishes.

If a push or PR response is lost, co:op checks the remote result before retrying. A candidate
can't be discarded while publication is active. Later edits in the model workspace can't change
what gets published.

### Close and discard

Close a session:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:close:01J...' \
  -d '{"expected_revision":15}' \
  http://localhost/v1/sessions/remote_.../close
```

You can close a session only when it has no active or queued turns. Closing keeps the fork.

Plan a discard only after you close the session:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:discard-plan:01J...' \
  -d '{"expected_revision":16}' \
  http://localhost/v1/sessions/remote_.../discard-plan
```

The discard plan records the session revision, the specific fork instance and its reservation,
and the workspace's inode, branch, head, status digest and running, dirty and unmerged states.
The inode helps detect a replaced directory, but alone doesn't prove ownership.

By default, co:op refuses to discard uncommitted or unmerged work. If your controller has separate
permission to destroy that work, set `accept_dirty`, `accept_unmerged` or both when creating
the plan:

```json
{
  "expected_revision": 16,
  "accept_dirty": true,
  "accept_unmerged": true
}
```

The plan itself still succeeds without them and reports `dirty` and `unmerged`. It is the discard
that refuses.

Execute that exact plan:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:discard:01J...' \
  -d '{"plan_operation_id":"op_..."}' \
  http://localhost/v1/sessions/remote_.../discard
```

Discard first checks that the plan belongs to the session in the request path, then compares
the current workspace with every recorded detail in the plan. If the plan is stale, the workspace
was replaced or work is running, nothing is deleted. Otherwise, co:op deletes the fork workspace and
private ACP state, and saves a record that the session was discarded.

A refused discard deletes nothing. None of these refusals attempted anything, so none is
`operation_uncertain`:

| Answer | Cause | What to do |
| --- | --- | --- |
| `400 invalid_request` | `plan_operation_id` identifies some other kind of operation. | Send the discard plan's operation ID. |
| `409 discard_plan_stale` | The plan didn't finish, or belongs to another session. | Make a new plan. |
| `409 discard_plan_stale`, `discard plan lacks ...` | The workspace still matches the plan, but the plan lacks the acknowledgement its work needs. The detail gives the missing flag, for example `discard plan lacks accept_unmerged: ...`. | Make a new plan with that flag, only if your controller may destroy that work. |
| `409 discard_plan_stale`, `discard plan no longer matches workspace state` | The workspace or session changed since the plan. | Inspect the session again, then make a new plan. |
| `409 invalid_session_state`, `publication must finish before discarding its retained candidate` | A publication of the session's review is still running. | Wait until the publication finishes, then discard again under a new idempotency key. A new plan doesn't help, and the same plan still works if the workspace hasn't changed. |

At startup, the daemon blocks sessions whose workspace ownership it can't verify. This includes
session records without a store-owner binding or a fork generation, v1 reservations, and sessions
whose fork record
or workspace is missing. It also blocks a damaged session record: one with no saved job, no network
mode, or an execution mode other than `normal`.
The log identifies the session. These sessions are quarantined: you can't create or apply a discard
plan for them because co:op can't prove it owns the workspace. You can retire the session record
instead:

```bash
curl --unix-socket "$SOCKET" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: controller:retire:01J...' \
  -d '{"retire_quarantined":true,"expected_revision":16}' \
  http://localhost/v1/sessions/remote_.../discard
```

This marks the session record as retired without deleting its workspace:

- Queued turns are marked exhausted.
- A turn that was active when the daemon lost ownership remains in history without changes.
- The workspace, fork reservation, project services and provider's ACP history are kept.

A session that isn't quarantined is refused with `invalid_session_state`. The exception is a
retry after a lost response: a session this endpoint already retired, at exactly the next revision,
is returned as retired, with the same idempotency key or a new one.

Retiring a record doesn't show that its runtime has stopped. Separately, the daemon looks for
boxes with the exact `coop.run` labels derived from the store's session and turn IDs, and removes
matching boxes and temporary credential files in its private ACP state. If a check fails or
finishes only partly, the daemon retries and reports busy until cleanup is fully verified. These
checks continue after a restart.

Once runtime cleanup is verified, the worker can report free capacity again. It doesn't take
ownership of or delete the unowned workspace. Quarantined sessions still can't run and need
explicit retirement or recovery. If capacity stays busy, inspect the worker's runtime-cleanup
warning.

## Errors

Every error has one shape:

```json
{
  "error": {
    "code": "revision_conflict",
    "detail": "expected revision 4, current revision 5",
    "operation_id": "op_..."
  }
}
```

The error includes `operation_id` when co:op accepted an operation before it failed. The public
API leaves out private internal details.

The daemon also writes a size-limited JSON diagnostic to stderr, with the operation ID, method,
resource identity, error code and a detail with sensitive information removed: repository and
state-directory paths are replaced, and lines containing secrets are removed. Use the operation ID
to connect the client error, saved operation and supervisor log without opening SQLite directly.

Common status mapping:

| HTTP | Meaning | Common codes |
| --- | --- | --- |
| `400` | Invalid request, or a field exceeds its allowed limit | `invalid_request` |
| `404` | Session, turn or operation not found | `session_not_found`, `turn_not_found`, `operation_not_found` |
| `405` | The path exists but not for this method, such as a `GET` on a path that only takes `POST` | `method_not_allowed` |
| `409` | Idempotency, operation fence, revision, state, queue, budget, resume, uncertainty or discard conflict | `idempotency_conflict`, `operation_intent_conflict`, `operation_fenced`, `revision_conflict`, `invalid_session_state`, `queue_full`, `budget_exhausted`, `turn_not_runnable`, `native_session_conflict`, `operation_uncertain`, `discard_plan_stale`, `network_fingerprint_mismatch`, `credential_projection_error`, `invalid_session_target` |
| `413` | Ordinary request body exceeds 128 KiB, or turn submission exceeds 12 MiB | `request_too_large` |
| `500` | Internal failure. co:op leaves host paths and raw internal errors out of the response. | `internal_error`, `acp_process_error`, `acp_protocol_error`, `acp_quiet`, `acp_cancelled` |
| `503` | The worker is not ready, or it temporarily can't verify or use the required repository, runtime, network or storage access | `not_ready`, `repository_unavailable`, `network_unavailable`, `storage_unavailable`, `session_cleanup_error`, `warm_limit_reached`, `rate_limited`, `acp_timeout` |

`storage_unavailable` is a retryable `503`. The worker has reached its configured disk-space limits
and won't create another workspace until space is freed. If `storage.refusal_reason` is
`protected_storage_exceeds_budget`, you must reduce the protected data itself before the worker can
accept new workspaces. Read `/v1/storage` to see what is using space and why it is kept. Place the
session on another worker or free storage through the appropriate cleanup process. Don't retry in a
tight loop or delete protected workspaces to meet the limit.

`network_unavailable` is a `503`. The worker can't enforce, or verify that it can enforce,
the session's saved network permissions. Check its container runtime and network setup. The
worker stops execution instead of falling back to open networking. Don't change a saved job to
bypass the refusal.

A review without `parent_head` and `GET …/changes` read the current default branch of a
repository-backed job with a fresh controller source grant. When the controller can't grant it for
now, or the worker can't reach it, they return `503 repository_unavailable`, and a later retry may
succeed. When the controller refuses the grant with `403`, they return `409 invalid_session_state`:
asking again for the same job gets the same refusal.

For `operation_uncertain` or `turn.interrupted`, inspect the saved operation and resulting
session state to find out what happened. An unknown result isn't a reason to submit the same
action with a new key: that could run it twice.

`RunReview` is a limited exception because it only reviews a fixed candidate. Once co:op has
saved the exact source, parent and job, repeating the request with the same key resumes that
review under its original operation ID. It doesn't reread a moving branch to choose a new
candidate. If the saved instructions can't be read or verified, the operation remains
`operation_uncertain`.

## Operational recovery

| Situation | Action |
| --- | --- |
| Client response lost | Replay the exact mutation with the same idempotency key |
| Permission is withdrawn while a prepared create or submit may be arriving | Fence the exact operation. If it was already accepted, close or cancel the resulting work. |
| Socket reconnect | Resume event polling after the last sequence your controller saved as processed |
| Daemon already owns state | Stop or inspect that daemon. Don't remove the lock. |
| Stale socket after crash | Start the daemon with the same state directory. It acquires the state lock before removing the stale socket. |
| Queued turn at restart | co:op resumes queued turns in the order received |
| Running session create at restart | co:op resumes creation automatically from the saved request |
| Running publish at restart | co:op resumes publication from the saved request |
| Running review at restart | co:op resumes the review when it had already kept the candidate. Otherwise it marks it `operation_uncertain`. |
| Running cancel at restart | co:op completes the cancel when the turn already ended and cancels a turn that is still queued. Otherwise it marks it `operation_uncertain`. |
| Reserved operation at restart | co:op records that the operation was interrupted before acceptance. It hadn't attempted any external action. |
| Running checkpoint restore at restart | Resume from the saved request body while model work remains blocked. Never submit a new key. |
| Other running operation at restart | co:op marks it `operation_uncertain`. Inspect what happened before deciding what to do. Don't resubmit it under a new key. |
| Operation remains running after startup | The background watchdog resumes creates that are safe to retry. It marks stale operations uncertain when it can't determine their outcome. |
| Turn interrupted after co:op recorded its intent to send it | Report that the turn was interrupted. Don't submit the same user input automatically. |
| Active turn must stop | Cancel it with an idempotency key, then read the turn to confirm how it ended |
| Session should stop using runtime resources | Wait until it is parked, then close it if it is warm. co:op removes containers after each non-warm turn, or when a warm session times out or closes. If cleanup fails, it retries in the background. A parked state alone doesn't prove cleanup finished. |
| Incident is over | Close the session and keep its fork for review, or discard it explicitly later |
| New co:op build for the worker | Stop the worker and run `coop sessions check` with the new build before you swap it in. See [Upgrading a worker](#upgrading-a-worker). |
| Review patch preview is truncated | This response has no further patch pages. Don't treat a shortened preview as a complete diff. Publication uses the saved reviewed candidate, never a patch rebuilt from the preview. |

Stop the daemon before backing up the entire state directory. If you restore a database without
its matching forks, an operator must resolve the mismatch. co:op won't assign ownership based
only on directory names.

## Consumer responsibilities

When building a production controller, you are responsible for:

- deciding who can connect and which actions they may authorize
- reliably saving and delivering incoming and outgoing messages without processing duplicates
- assigning stable, globally unique idempotency keys
- saving event cursors and checking operations whose outcomes are uncertain
- preparing prompts and removing sensitive output before sending it through your chosen transport
- setting retention, audit, capacity and spending policies
- approving GitHub publication and supplying short-lived credentials for the authorized repository
- scanning for secrets before data leaves the host
- supervising the worker and providing a way to stop it

Never put chat-service tokens, GitHub credentials, Emisar administrative credentials or other
credentials that authorize publication into a co:op prompt or box.

### API secrets in remote sessions

A remote session uses the same [API secrets](secrets.md#api-secrets) as a local run, with
the controller as their authority. The job's `secrets` field lists each secret's request lines,
written as in `box.secrets`, and the job digest covers them. The create request's `secrets` field
carries each value:

```json
{
  "job": {
    "secrets": {
      "GH_TOKEN": ["GET https://api.github.com/repos/acme/app/**"]
    }
  },
  "secrets": {"GH_TOKEN": "ghp_..."}
}
```

The worker refuses a create whose values don't match the job's secrets exactly, a line it can't
enforce, or an offline job. A run also refuses a line on a host its own agent signs in to. The
worker keeps the values in one owner-only file in the session's private folder, and the session
database records only their digest. It gives them only to the session's broker, so the box gets a
fake value and a response never carries a value. The connector keeps each command, this create
included, in its owner-only journal until your controller acknowledges it. The repository's
`box.secrets` and the worker's own `coop secrets` play no part. Send `secrets` only to a worker that
reports `project-secrets:1`. `coop sessions fleet` refuses a job with secrets, since it keeps every
command it sends.

The repository's `box.ssh` doesn't apply to a remote session either: the worker holds no SSH agent
of yours. Push over HTTPS with a secret instead, as in
[Push over HTTPS](secrets.md#push-over-https).

### Controller-owned model access

A job may set `model_credentials` to `controller`. The controller then keeps all
provider keys and OAuth tokens and issues temporary proxy grants to the worker.
A filtered job uses the accounts named in the job without requiring those sign-ins
on the worker. If the model relay is unavailable, the worker refuses the job.
The shipped Docker runner advertises `model-proxy:1` only when its session service
has a model relay and runs on Linux with local Docker. The guard and worker host
must share a Linux filesystem for their private Unix socket. A macOS controller
can manage these workers. A macOS-hosted Docker worker refuses this new credential
mode and keeps accepting compatible jobs in its existing credential mode.

Model grants use a private worker API outside ordinary command journals. They bind
the selected provider/account and frozen job digest to a runtime reservation.
Wrong-account requests and uncertain cleanup fail closed.
