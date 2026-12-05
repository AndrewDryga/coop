# Migrating

Upgrade notes for v7 and earlier are in the v12.1.0 copy of this file:
`git show v12.1.0:MIGRATING.md`.

## Unreleased: Antigravity CLI replaces Gemini CLI

co:op no longer runs Gemini CLI. The `gemini` agent is gone, and the new `antigravity` agent runs
Google's Antigravity CLI (`agy`). co:op reads nothing that names `gemini`: its accounts, presets,
`loop.yaml` steps, settings and options stop working, and no message points to the new name.

- **Sign in again.** Run `coop login antigravity`. It prints a Google link: open it, approve, and
  paste the code back. Add more accounts the same way, like `coop login antigravity@work`.
- **Or use an API key.** Put `GEMINI_API_KEY` in `~/.config/coop/agents/env`. `coop login` no
  longer asks for a key.
- **Remove `GOOGLE_API_KEY` from the env file.** Antigravity reads only `GEMINI_API_KEY`, and co:op
  now passes `GOOGLE_API_KEY` to every box like any other variable. Vertex AI and Gemini Enterprise
  accounts aren't supported.
- **Rename `gemini` to `antigravity`** wherever you name the agent. Gemini model names keep their
  spelling, but Antigravity offers the models your account has: a free Google sign-in offers
  `gemini-4-hydrogen` alone. Run `coop models antigravity` to see yours.

  | Where | Before | After |
  |---|---|---|
  | targets and `--peer` | `gemini:gemini-3.8-flash@work` | `antigravity:gemini-4-hydrogen@work` |
  | presets and `loop.yaml` | `agent: [gemini:gemini-3.8-flash]` | `agent: [antigravity:gemini-4-hydrogen]` |
  | editor agent settings | `["acp", "gemini"]` | `["acp", "antigravity"]` |
  | `coop.conf` and the environment | `COOP_GEMINI_MODEL`, `COOP_GEMINI_CMD` | `COOP_ANTIGRAVITY_MODEL`, `COOP_ANTIGRAVITY_CMD` |
  | usage reports | `"provider": "gemini"` | `"provider": "antigravity"` |

  A `coop.conf` that still sets `COOP_GEMINI_MODEL` or `COOP_GEMINI_CMD` stops every command with
  `Unknown setting`, so rename or delete those lines first.
- **Effort is Antigravity's own.** A target's `/<effort>` becomes `agy --effort`, and Antigravity
  refuses a level that the model family lacks before it sends a request. Gemini's `low` and `high`
  thinking settings are gone.
- **A plain `coop acp` may start Antigravity.** Without a target, editor sessions now try providers
  in Antigravity, Claude, Codex, Grok order. To keep Claude, name it: `["acp", "claude"]`.
- **Old Gemini data stays where it is.** co:op doesn't read, change or delete
  `~/.config/coop/agents/gemini/`, and Gemini CLI conversations can't be resumed. Delete the folder
  when you no longer need it.
- **Repositories.** `coop init` now links `.agents/skills` for Antigravity and no longer creates
  `GEMINI.md`, because Antigravity reads `AGENTS.md` itself. Delete the `GEMINI.md` link and the
  `.gemini/skills` link that an older `coop init` made, then run `coop init --agents antigravity`.
- **Doctor checks.** `credential.gemini_home` is now `credential.antigravity_home`.
  `credential.peer_alias`, which checked `GOOGLE_API_KEY`, is replaced by
  `credential.antigravity_env`, which checks `GEMINI_API_KEY`.

## v16.0.0: `coop check-secrets` is `coop secrets find`

- **`coop check-secrets` is now `coop secrets find`.** Its option and exit codes are the same.
  The old name is an unknown command: change scripts, CI jobs and hooks that call it.

## v15.3.0: stricter targets and closes, a new worker hello field, refused Git links

- **Workers and controllers.**
  - A worker's hello now carries `account_usage`, and a controller that decodes the hello strictly
    refuses it. Upgrade the controller to one that accepts `account_usage` first, then the worker.
  - Workers also advertise `fast-target:1`. Send a `+fast` job target only to a worker that does.
- **Session API.**
  - A cancel now waits about 15 seconds for its turn's cleanup, up from 5, before it answers
    `409 operation_uncertain`. Keep reading the turn after that answer, as before.
  - A restore of a malformed checkpoint bundle answers `400 invalid_request` instead of
    `500 internal_error`: do not retry it.
- **Claude efforts.** A Claude target with an effort other than low, medium, high, xhigh or max
  is refused before the box starts. Claude Code only warned and ran at its default effort. Fix
  such a target in `loop.yaml`, a preset or `COOP_CLAUDE_MODEL`.
- **`COOP_<AGENT>_MODEL`.** A run of that agent that reads the setting now refuses a value a
  target would refuse, such as one with two `/` or an `@account`.
- **`coop tasks done` on a blocked task.** A plain close is refused while the task's decision has
  no answer. Answer it with `coop tasks unblock`, or close it yourself with `--force`.
- **Loops.**
  - A final review whose commits now include a merge commit no longer makes the loop exit 1 every
    time: its tasks move to blocked for you, and the loop exits 3 when that is all that is left.
  - A loop in a shallow clone refuses at start. Run `git fetch --unshallow` first.
- **Git links.** `.git/config`, `.git/commondir` and a worktree's `gitdir` backlink are refused
  when they are symbolic links. Replace such a link with a copy of the linked file.
- **`coop help`.** An unknown option after `coop help` exits 2. It used to print help and exit 0.

## v15.2.0: new session API answers, checkpoint bundles and fork requests

- **Session API, publication.**
  - A new-PR publish can now be refused with `publication_branch_has_closed_pull_request` (with
    `closed_pull_request {number, url}`) or with `publication_push_outcome_unverified`.
  - Treat any `error_code` you don't recognise on a `refused` publication as a final refusal:
    don't retry it, and publish to a new branch. Ignore fields you don't recognise.
  - The same new-PR request sent again after a confirmed publish now replays `published` instead
    of checking the branch again.
- **Session API, checkpoints.** A checkpoint of work rebased onto a newer default-branch commit
  carries an `upstream_revision` in its manifest.
  - Both the capturing and the restoring worker must have this version. A 15.0.0 worker answers
    `500 internal_error` to such a bundle and changes nothing. Send those restores only to workers
    that advertise `checkpoint-upstream:1`.
  - A capture that cannot check the default branch right now answers 503. Retry it with a new
    idempotency key.
- **Forks.** A fork rebase request written for a merge-commit round, a changed land or a skipped
  commit is not readable by 15.0.0. Finish or discard such a fork before downgrading.
- **`coop fork --loop` on a conflicted isolated fork exits 1.** It used to exit 0.
- **An isolated fork has no `origin` remote.** One created before 15.2.0 still has your checkout as
  `origin`. co:op never fetches from it. Remove it:

  ```bash
  git -C "$(coop fork path <name>)" \
    config --remove-section remote.origin
  ```
- **A first Ctrl-C in `coop fork --loop` exits 130 after the running pass.** It used to continue
  to the review. Run the loop again to review.
- **Session API, checkpoints.** A restore whose upstream commit is not on the refreshed default
  branch now answers `409 invalid_session_state` instead of `503 repository_unavailable`.

## v15.0.0: session store schema 27 has no way back

The worker's session store moves from schema 26 to 27 the first time this build opens it. Schema
27 only adds two indexes and drops a duplicate one. No session data changes. Once converted, a
build that uses schema 26 refuses the store as newer than it supports, so the worker cannot be
rolled back to it.

1. Stop the worker, then check its state folder with the new build:

   ```bash
   coop sessions check --state /var/lib/coop/sessions
   ```

   Exit 3 means the new build will convert the store.
2. Copy the stopped state folder aside. That copy and the old build are your only way back.
3. Start the new build. On a store with many events, building the indexes makes the first start
   take longer.

## v15.0.0: changed session API answers, service variables and fork merges

- **Session API.** Controllers that match on error answers need a look. CHANGELOG.md lists each
  one under 15.0.0. In short:

  | Case | Answer now |
  |---|---|
  | a replayed refused publish | its saved error, not `202` |
  | a bad workspace restore | `400` or `415`, not `413` |
  | a bad discard | `400 invalid_request` or `409 discard_plan_stale`, not `409 operation_uncertain` |
  | a turn on a spent budget | `409 budget_exhausted` |
  | a worker that cannot read its store | `500` |
  | a controller's 403 on a source grant | `409 invalid_session_state`, not a retryable 503 |
  | a job whose network rules include a provider rule | refused when it is created: drop that rule |
- **Service variables.** `COOP_SERVICE_<NAME>_URL` uses a service's first `expose` port, not the
  last. If your app relied on the last one, add the `coop.service.port` label to that service in
  `.agent/compose.yml`. A Compose file where two services map to the same variable name is now
  refused: rename one.
- **Fork merges.** A fork whose commits include a merge commit, or whose repository is shallow,
  is refused at review and at merge. Make its commits a straight line with the `git rebase` the
  refusal prints, then run the fork's loop so the result is reviewed.

## v14.0.0: stricter defaults, changed exit codes and session API answers

- **`coop build` refuses while `COOP_IMAGE` is set.** Unset it to build this project. The override
  image is never rebuilt.
- **`project.yaml` can only lower the process cap.** A `box.pids` that raises or removes the cap is
  refused. Set `COOP_PIDS` yourself to raise it.
- **An agent's `coop tasks claim` over a task you claimed at a terminal needs `--force`.** Scripts
  that relied on the silent takeover add the flag.
- **MCP settings are checked at launch for every agent.** In `mcp.json`:
  - A Grok or Gemini launch refuses a header that refers to an environment variable that is not
    set, as Codex already did. Set the variable.
  - Any launch refuses a header or env value that is not a string. Fix the value.
- **With eBPF protection a box cannot rename a file onto a secret name** such as `.env` or
  `key.pem`. A tool in the box that saves a new secret by writing a temporary file and renaming it
  must write inside a hidden folder.
- **Options that were silently ignored are refused.**
  - `coop fork --loop` and `-d` refuse `--continue` and `--new`.
  - `coop context` refuses a second `--task`.
- **Exit codes.**

  | Command | When | Exits |
  |---|---|---|
  | `coop context` | `.agent/project.yaml` can't be read | 1, not 2 |
  | `coop presets init` | it cannot write | 1, not 2 |
  | the `coop sessions` commands | there is no home folder | 1, not 2 |
  | `coop eval run` | its options make the plan impossible | 2, not 1 |
- **`coop update` checks the release signature when cosign is installed** and refuses a release
  whose signature is missing or does not verify.
- **Run files stay in the state folder.** When co:op cannot create its run-files folder there, it
  stops and prints the folder's path instead of using the settings folder. Fix the folder's
  permissions.
- **Session API.**
  - A failed `POST /v1/sessions/{id}/prepare` answers 503, 409 or 500 with the code a failed turn
    would carry, not a bare 500. Clients that treated every 500 as retryable should read the code.
  - Checkpoint capture and restore answer 409 `invalid_session_state` or 400 for requests they
    refuse.
  - A completed turn records why the agent stopped.
- **Helper images are rebuilt** (Go 1.27.4). A filtered project may ask for `coop net setup` once.
- **A Gemini settings file from before v11 no longer picks the key.** co:op no longer reads
  `profiles/<account>/settings.json` under `~/.config/coop/agents/gemini/` to choose between
  `GEMINI_API_KEY` and `GOOGLE_API_KEY`. The file is not changed or deleted.
  - A leftover file that selected `vertex-ai` no longer picks the Vertex key.
  - One that selected `oauth-personal`, or nothing, no longer hides a key you set.
  - The key is chosen in `agents/env`: keep the one you want there.

## v13.1.0: per-project tools, Git folders and Docker Engine 28

- **`COOP_NO_ASDF` is retired.** A `coop.conf` that still sets it stops every command except
  `coop version`, and the error shows the file and line. Delete the line.
- **Offline runs need a tools image.** A repo with a `.tool-versions` and no `.agent/Dockerfile`
  now runs on an image with its tools built in. An open-network run builds it when it is missing.
  Before an offline run, run `coop build --egress offline` once.
- **The `coop-asdf` and `coop-cache` volumes are no longer used.** Remove them. On native Linux
  with IDs other than 1000, the names end with your user and group IDs:

  ```bash
  docker volume rm coop-asdf coop-cache       # macOS, or IDs 1000
  docker volume rm "coop-asdf-$(id -u)-$(id -g)" \
    "coop-cache-$(id -u)-$(id -g)"            # other Linux IDs
  ```
- **A checkout made with `git init --separate-git-dir` is refused.** Move its Git folder back into
  `.git`. The message gives the commands.
- **Filtered runs with Compose services need Docker Engine 28 or later.** With an older Docker they
  refuse to start services and say so. Upgrade Docker.

## v13.0.0: old host state is refused or read as unknown

co:op no longer reads these records of builds up to v12.1.0. None is changed or deleted.

- **A box left behind with a version 1 `coop.host` label.** `coop doctor` lists it as a box co:op
  cannot attribute. Once you know its co:op is gone, remove the box and its run's volumes yourself:

  ```bash
  docker rm -f <id>
  docker volume rm <volume>
  ```
- **A record with a `linux-proc-v1:` start token**, written by a Linux co:op that could not read
  its PID namespace:
  - a fork `.pid` file
  - a task claim
  - a network run record
  - a label

  It counts as unverifiable, so the record stays and its owner is never judged gone. Remove it
  yourself if you know the process is gone.
- **A filesystem custody record in `~/.local/state/coop/filesystem/coop-fs-*` that has an `Image`
  and no `Controller`.** Written only by main builds of 2026-11-01 and 2026-11-02. The message
  "filesystem custody record from before the shared filesystem controller" identifies it. Its
  protection keeps holding. Run co:op v12.1.0 in the project: its daily sweep retires a record
  whose owner is gone. Then come back.
- **A credential renewal journal without `received_at`**
  (`~/.config/coop/agents/<agent>/credentials/<account>/renewal.json`, kept by co:op v11.3.0 or
  earlier). The message says it was kept without an arrival time. Open the account once with co:op
  v12.1.0 to finish it, or run `coop login <agent>@<account>`.
- **Version 4 service approvals** grant nothing and are not read. `coop up` shows the review again.

## v13.0.0: old session store data is refused by name

co:op no longer converts session data below schema 26 and no longer reads a few old session shapes.
Nothing is deleted: the data is refused or quarantined until you act. A turn that was running when
the worker stopped is still marked interrupted, as before.

1. Stop the worker or service, then check its state folder with the new build:

   ```bash
   coop sessions check --state /var/lib/coop/sessions
   ```

   Exit 0 means the data is current. Exit 4 with "session schema N is older than this coop build
   supports" means the store needs the converting build first.
2. For a store below schema 26, back up the stopped state folder, open it once with a co:op build at
   or before commit 29133b0e, such as v12.1.0 (it converts to schema 26 on start), stop it, then
   use the new build.
3. For a stored session that the log shows as quarantined (no saved job, a blank mode, or the
   removed `readonly` or `bare` mode), either retire its record with
   `{"retire_quarantined": true, "expected_revision": N}` on `/v1/sessions/{id}/discard`, or cancel,
   close and discard it with a build at or before commit 29133b0e before you upgrade.
4. A read-only fork that the error says has no primary snapshot receipt: discard its session with a
   build at or before commit 29133b0e, then upgrade.

## v13.0.0: old network records are refused by name

co:op no longer reads network approvals, withdrawals and run records written by co:op v11.3.0 and
earlier. If your network folder (`~/.local/state/coop/network`) still holds any, a project they
could belong to stops with a message that lists each file. A withdrawal still keeps its project
closed.

- For a project that still exists, run `coop net forget --project <path>`. It removes the old
  approval and withdrawal files, keeps the project closed, and `coop approve` there opens it again.
- If the project no longer exists, delete the files the message lists from
  `~/.local/state/coop/network`. Each name is `approval-<64 hex digits>.json` or
  `withdrawn-<64 hex digits>.json`. A matching `project-<64 hex digits>-<32 hex digits>.anchor` can go
  with them.
- A listed `execution-<32 hex digits>.json` run record is not cleaned up by this co:op. Open the
  project once with co:op v12.1.0, which removes that run's leftovers, or delete the file if the run
  is long gone.
- co:op leaves these files on disk and changes none of them. A project they provably do not belong
  to starts as usual.
- Policy copies an old `coop net setup` check saved without a marker stay on disk, unused.

## v13.0.0: logins and history from before v11 are not converted

co:op no longer moves a login out of `profiles/<account>` or `host-credentials/<account>` under
`~/.config/coop/agents/<agent>/`, and no longer imports history or editor thread bindings from the
folders co:op before v11 used.

- Run `coop login <agent>@<account>` for every account that `coop credentials` shows as needing a
  new sign-in:

  ```bash
  coop credentials
  coop login claude@work
  ```

  The old folder stays where it is, untouched. A co:op-held API key (Gemini) is saved again the
  same way.
- To convert an account instead of signing in again, open it once with co:op v12.1.0 or earlier
  (for example `coop credentials <agent>` or starting a box with that account), then upgrade.
- A launch that says a history import "was started by an older Coop and never finished" needs the
  same: open that project once with co:op v12.1.0 or earlier, then upgrade.
- History and editor threads never imported stay in the old folders. They are not read, and a thread
  from before v11 reopens by its editor id only.

## v13.0.0: old fork and task records are refused, not converted

co:op no longer converts the fork and task records that builds up to v12.1.0 could. It refuses
them and leaves them as they are. co:op v12.1.0 is the last release that converts them. If
`coop fork ls` or `coop tasks` reports one of these records, open the project once with v12.1.0,
then come back. Check before you upgrade. Most installations have none.

- **Fork generation records of version 1 or 2.** The refusal says "version 1 generation record" or
  "version 2". To anchor the fork as version 3:
  1. Run `coop fork stop <name>`.
  2. Start the fork once with v12.1.0: `coop fork <name> <agent>`.
- **Version 1 workspace reservations.** Every read of the project's reservations fails and the fork
  name stays blocked. Recover it offline, or end the remote session that made it with v12.1.0.
- **Version 1 review candidates, and lands that lost their candidate record.** Run the review or
  `coop fork merge <name>` once with v12.1.0.
- **Version 1 task owner records (a `coop tasks claim` from v8.1.0 or earlier).** Release the claim
  with v12.1.0: `coop tasks release <id>`.
- **Version 1 pending final reviews, completion fingerprints without `tree_format`, and a
  completion window's `allowed_done_departure`.** Finish the loop or review that left them with
  v12.1.0.
- **`owner-v1` worker records** (`<name>.pid`, from v8.1.0 or earlier). `coop fork stop <name>`
  prints the steps that stop the worker and remove the file. co:op never edits a worker record.
- **A discard interrupted by a build that let the fork take new work.** The refusal says the fork
  "holds an assignment its interrupted discard did not journal". Finish it with v12.1.0:
  `coop fork rm <name> --force`.
- **Execution records in `~/.local/state/coop/executions/v1/<key>/`.** Each is reported by path. If
  its process is gone, remove the file. Otherwise stop that process first.
- **Fork records still in `<project>-forks/.coop`.** Anything but lock files there is refused. Open
  the project once with v12.1.0 (any fork command), which moves them to
  `~/.local/state/coop/forks/<key>/`.

Nothing the new version refuses is changed, so v12.1.0 reads it as it always did.

## v13.0.0: `coop codex -p` runs one prompt

`coop codex -p <name>` used to pick a Codex profile. It now runs `<name>` as a prompt, as `-p` does
on every other agent. To pick a profile, use `coop codex --profile <name>`.

## v13.0.0: boxes use filtered networking by default

Boxes now use filtered networking unless you choose another mode. An agent can reach its provider
and the destinations you approved. A plain `coop run` or `coop shell` can reach only the destinations
you approved.

- For unrestricted access, set open networking in one of these places:

  | Where | Setting |
  |---|---|
  | one command | `--egress open`, as in `coop claude --egress open` |
  | editor agent settings | `["acp", "--egress", "open"]` |
  | your environment or `coop.conf` | `COOP_EGRESS=open` |
  | the project | `box.egress: open` in `.agent/project.yaml`, approved with `coop approve` |
- A filtered box runs without your `.tool-versions` tools, and it starts and reaches only the
  `.agent/compose.yml` services its approved rules list. Run with `--egress open` to keep the old
  behavior, or:
  - Build the tools into `.agent/Dockerfile` (`coop init --stack asdf` writes one).
  - Add `service:` rules under `box.egress_rules` and run `coop approve`, which offers them. A rule
    for a Postgres service named `db`:

    ```yaml
    box:
      egress_rules:
        - to: {service: "db"}
          protocol: tcp
          ports: [5432]
    ```
- A project with its own `.agent/Dockerfile` and no `box.egress` needs one more `coop build`. After
  that, co:op rebuilds those files itself when its client image changes.
- Filtered project images have new names, so an existing filtered project also needs `coop build`
  once. `coop update` no longer builds new or changed files.
- Filtered networking needs Docker. On Apple's `container`, choose `--egress open` or
  `--egress offline`, or set `COOP_EGRESS`.
- The first filtered run on a host prepares the network images and checks the host, as
  `coop net setup` does.

## v13.0.0: the no-network mode is called offline

The command line and `COOP_EGRESS` now say `offline`, as `.agent/project.yaml` already did. co:op
refuses `none` with a message that lists `offline`. Replace the old value:

| Where | Old | New |
|---|---|---|
| scripts and aliases | `--egress none` | `--egress offline` |
| editor agent settings | `["acp", "--egress", "none"]` | `["acp", "--egress", "offline"]` |
| your environment and `coop.conf` | `COOP_EGRESS=none` | `COOP_EGRESS=offline` |

Controller JobSpec documents and the session API keep `none` for their offline mode.

## v13.0.0: `coop tasks watch --json` names task states like its counts

Each task's `state` now uses the words of the counts, not the folder name. Update scripts that
matched the folder names:

| Old `state` | New `state` |
|---|---|
| `00_todo` | `todo` |
| `10_in_progress` | `in_progress` |
| `50_blocked` | `blocked` |
| `99_done` | `done` |

## v12.0.0: network records are renamed

co:op now names each project's network records by the project's folder. Run these once after the
upgrade:

```bash
coop net setup                 # on this host
coop approve                   # in each filtered project
coop build --egress filtered   # if it has its own .agent/Dockerfile
```

- This release's new images already need `coop net setup`, and co:op no longer reads the old setup
  record.
- `coop approve` reviews the project's access again and shows what changed since you last
  approved. Until you run it, the project's runs stop with "coop renamed its network records". To
  take a project's access back instead, run `coop net forget`.
- A project whose access you took back with `coop net forget` stays that way.
- Create a new session to replace each filtered worker session from before the upgrade. The old one
  can't find its saved network rules, and restarting the worker doesn't help.
- Copies of launch network rules that earlier versions saved stay on disk, because co:op can't
  tell which sessions still use them. Copies made by `coop net setup` are the exception: co:op
  removes them with their check's run record.

## v12.0.0: fork records move into Coop's private folder

co:op now keeps each project's fork records in `~/.local/state/coop/forks/<key>/` instead of
`<project>-forks/.coop`. Fork workspaces stay in `<project>-forks/`.

- Stop every co:op process that uses forks before you upgrade: fork loops, `coop fork <name> acp`
  sessions and the session service. The first command of the new version in a project moves its
  records, and an older process still running would keep writing to the old place, which the new
  version never reads.
- In each project that has forks, start a box or run `coop fork ls` once after upgrading. Do this
  before you start a box from a folder that holds several projects. Until a project's records move, a box
  that can write to that project's forks folder could change them.
- Forks need each fork's folder and your home folder on one disk. co:op refuses forks for a project
  on another disk (an external drive or a separate APFS volume) and prints both folders' paths.
  That project's old folder stays in place, so an older co:op can still use its forks. On a
  session worker, check before you upgrade that its state root (`--state`) is on the same disk as
  the worker's home folder, because its job forks live under the state root.
- To go back to an older co:op, move the folder back first. `<key>` is the SHA-256 of the
  project's real path:

  ```bash
  # prints <key>
  printf %s "$(cd <project> && pwd -P)" | shasum -a 256
  mv ~/.local/state/coop/forks/<key> <project>-forks/.coop
  ```

## v12.0.0: read-only and bare runs are removed

`--readonly` and `--bare` are refused as unknown options, and every box is writable.

| Old | New |
|---|---|
| `--readonly`, for a read-only second opinion | `--peer <target>` |
| `--readonly`, for isolation | a fork: `coop fork <name> <target>` |
| `--bare` | no replacement. Claude Code's own `--bare` still works after `--`. |
| a session job with `mode: "readonly"` or `"bare"` | `mode: "normal"`, with `repository_read_only: true` for a job that must not change its repository |

A session job that asks for a removed mode is refused. A session created in a removed mode can't
run again. Close and discard it.

## v11.1.0: project image preparation

If you upgrade from v11.0.2 or earlier, run `coop update --box-only` once with the newly installed
binary. The older updater keeps running in its old process after installation, so that first update
can still build an ordinary image from the old definitions.

When you start a provider interactively with filtered networking in a host terminal, co:op may also
offer Build and continue. The default answer is No. Review the saved snapshot that the prompt shows,
because a yes approves only those build files, not future edits. Non-interactive commands, editor
connections, loops and controller jobs don't get this prompt. Project builds still use ordinary
networking, whatever network restrictions apply to the running box.

## v11.0.0: upgrading from v10.1.2

Coding and editor sessions now each use a complete native home for their repository: a folder with
the provider's own history, settings and other files. An ordinary home also belongs to the selected
account, while an editor home stays when you switch accounts. co:op copies native settings into a
new home once, and after that they stay local to that home.

The first time co:op uses a home, it imports only the older transcripts that it can prove belong to
the repository, and leaves the originals as they are. It keeps history that's ambiguous or
unsupported, and doesn't show it to another project. While older sessions are writing history, co:op
postpones the import without stopping them, so finish them and retry. An old source can't silently
bring back sessions you deleted natively.

co:op moves account credentials into one main store that stays on the host, and retires the old
credential sources only after it has saved the credentials in a form it can recover and has checked
for other writers. It doesn't copy refresh grants into repository homes, and the host renews them.
Online provider runs now require Docker, including open-network runs. Raw workloads without
credentials can still use Apple's container runtime.

Sign in and remove accounts on the host:

```bash
coop login claude@work
coop credentials claude work rm     # remove, after you confirm
```

Removal deletes that account's ordinary repository histories, but not editor conversations.

Logging in or out with the native client inside a box isn't a supported way to manage the shared
account. If it changes local credential files, co:op refuses to reuse that home, and its error shows
the native home and the home's recovery directory, labeled "recovery custody". To recover:

1. Stop the sessions that use that home.
2. Back up the entire recovery directory, including `home/`, `owner.json`, auth and import receipts.
3. To recover credentials that were created locally, sign in explicitly on the host.
4. Restore public auth files from a known-good backup, or explicitly move the entire backed-up
   recovery directory aside to start fresh. If you move only `home/`, the ownership receipts aren't
   moved and co:op refuses to start.

Keep the backup. A fresh home doesn't prove that the old home's unique history has been recovered.

Before you upgrade an existing installation, finish older sessions and keep a verified backup of
its stopped credential and history roots. After co:op moves the credentials, don't run older
binaries against those roots. A rollback must use the current stored credentials or a fresh sign-in
on the host, because restoring tokens from before a refresh can invalidate the account access you
have left. Old binaries and native clients on the host don't take part in co:op's checks for other
writers.

## v10.1.2: upgrading from v8.1.0

These steps cover the changes since v8.1.0. Do the ones that apply to you before you use the new
binary to start workers, fork loops or sessions with MCP.

### Controller-owned workers and session schema 25

A worker now connects with one command:

```bash
coop sessions connect \
  --controller https://controller.example \
  --token-file /private/enrollment-token
```

| Option | What it does |
|---|---|
| `--controller <https-url>` | The controller to trust and connect to. |
| `--token-file <path>` | The enrollment token, needed only on the first connection. |
| `--state <path>` | A separate private worker root. |
| `--ca-file <path>` | A private controller CA. |

Before you run the command against an existing root, prepare that root:

1. Stop the connection or service that owns it.
2. Back it up. Use the old binary's `sessions compact --backup <path>` when it's available, or a
   verified copy of the stopped root.

When the new service opens the state, it upgrades the SQLite schema to 25. An older binary can't
reopen the upgraded root, so keep the backup and the old binary for rollback.

The connection owns its local service: it refuses a root that's already listening, and never
reuses or replaces it. These are gone, and there's no worker JSON file or local execution-policy
catalog to translate:

- `coop worker`
- `sessions serve`
- `sessions policies`
- `connect --config`

Controllers must:

- send worker protocol v2 and canonical version-2 JobSpec documents
- select workers that advertise live `job-setup:2`
- resolve repository defaults before they submit a job, because worker `COOP_GATE` and repository
  `gate:` no longer choose controller reviews

Each job freezes its setup, and work and review use the same frozen setup:

- source and companions
- targets, mode and networking
- explicit `environment`, `check.argv` and `check.environment` values. Check-only environment
  values override work values.
- positive CPU, memory and PID caps

[The session API](docs/session-api.md#sessions) lists the fields, limits and digest requirements.

You can still read older jobs. A job without the current setup can't run new turns or reviews, and
can't finish a session creation that was interrupted. For each of those jobs:

1. Preserve the work and history you need.
2. Where you can, finish, close or discard it through the supported old workflow.
3. Resubmit unfinished work as a new v2 job.

Never edit saved documents or create your own permission records to make an old record run.

Sign in to the provider accounts on each worker with co:op's normal login flow. Controllers don't
transfer model credentials.

### Anchored fork and network identity

co:op no longer identifies a fork or an approved project by directory metadata, because Linux
overlay filesystems can reuse all of it, including the inode and birth time, right after a
deletion. Fork generations and project network approvals now use a filesystem anchor: two hardlinks
to one file.

A fork has a `.coop-fork-generation` file, linked to a file in the fork state. A reviewed project
has a `.coop-network-approval` file, linked to a file in co:op's network state. Only the owner can
access the fork state and the network state, and the visible files hold identifiers and no
credentials. Whenever co:op uses an anchor, both names must still be the same owner-controlled
`0600` inode with exactly two links.

The two names must be on one filesystem that supports hardlinks. Fork state is in the same folder
as its workspace, so for forks this is normally automatic. For network approvals, keep the checkout
and `$XDG_STATE_HOME` (or the default `~/.local/state`) on the same filesystem. If co:op can't
create the link, it reports a clear error and doesn't fall back to timestamps.

co:op migrates a stopped v1/v2 fork record to a hardlink anchor only when all of these are true:

- Its Git branch and absolute local origin still match.
- It has no execution record and no unfinished merge.
- It has no reservation.

co:op never guesses ownership from a missing or foreign reservation, or from a live execution. It
quarantines a remote session with an old reservation, and
[Canonical tasks across isolated forks](#canonical-tasks-across-isolated-forks) says what to do
with it. If a legacy fork is still active, stop it and retry.

Older network approvals grant nothing under the new binary. Run `coop approve` once to review and
enroll the current project. Task records and remote-session discard plans keep their format.

Ordinary Git status doesn't show the markers, but a manual `git clean -x` can still remove them. To
repair a damaged project approval:

1. Inspect it with `ls -l -- ./.coop-network-approval`.
2. Once you've verified that the damaged name is stale, run `rm -- ./.coop-network-approval`.
3. Run `coop approve`.

If you move an intact checkout to a new path, run only `coop approve`. co:op verifies and retires
the old pair before it enrolls the new path. Copying the marker's bytes never transfers access, and
never retires the original project's anchor.

To repair a damaged fork marker:

1. Preserve any Git work, task notes or other data you need.
2. Remove the fork and its anchor with the normal `coop fork rm <name> --force` flow, which asks you
   to confirm. This permanently deletes the fork's unmerged work and service volumes, so inspect the
   list of what will be deleted before you confirm.
3. Recreate the fork.

Don't remove only `.coop-fork-generation`, because the generation record and the private link must
retire together.

When an anchor exists, runtime arguments may mount the exact project. They may not mount:

- a path inside the project that an existing agent could swap before the runtime resolves the bind
- a writable folder above the project that could replace it

No mount may expose co:op's private anchor, execution-record or launch-lock state, even read-only.
That includes paths the first approval or fork will create. co:op refuses `--volumes-from`, whose
sources it can't inspect, and custom volume drivers. It inspects existing named volumes before
launch. To mount a cache, put it outside the checkout and give its path explicitly, so co:op can
inspect it.

Saved service-file approvals from earlier formats, including the first repository-scoped format,
no longer grant access. Run `coop up` at a terminal to review eligible read-only secret files
again. You can't approve secret directories or writable binds.

An external or custom-named Docker volume now also needs an explicit review at a terminal.
Automatic, filtered and non-terminal starts refuse such a volume and stop, even after approval. Your
approval applies only to the selected Docker daemon and the inspected plain-local volume object, so
switching the daemon or replacing a volume needs another review.

The approval belongs to the repository's `.coop-service-approval` marker and a private hardlink in
co:op state. Keep both on one filesystem. Copying the marker into another checkout doesn't copy the
approval. Inspect a damaged marker before you remove it and review again.

co:op now refuses service repository binds that use SELinux relabel or propagation options. Remove
those options before you retry. A read-only session also requires its bind source to exist
already, because Compose's short syntax would otherwise create a directory on the host.

### Canonical tasks across isolated forks

Fork loops now take their tasks from the project's canonical task queue instead of copying a
complete `.agent/tasks` tree into each fork, and `coop tasks split` is retired.

Before you upgrade:

1. Stop every detached fork loop with the co:op version that started it.
2. Inspect each fork's Git work and copied task folders.
3. Preserve any fork-only notes, decisions, artifacts or unfinished changes before you start the
   new loop. The new controller won't choose which of two copied folders is correct.

The first new loop on a fork refuses to start while that workspace still has tasks under its own
`.agent/tasks`, including configured subproject queues. Review and reconcile those copies, then
recreate the fork with `coop fork <name> <target> --fresh --loop`. Add `--force` only after you've
reviewed any unmerged Git work and decided to discard it.

co:op doesn't import or delete old `.agent/tasks.sliceN` directories in the canonical checkout.
Turn work that's really separate into canonical tasks yourself, and archive the old slice only
after you've verified that every note and change has a home.

After you migrate, start any number of forks against the same queue:

```bash
coop fork perf codex --loop -d
coop fork docs claude --loop -d
coop tasks watch
```

`--tasks <path>` now selects a canonical queue, not a place to copy tasks to. The host gives each
fork one assignment, which survives a stop or a crash, and shows the fork only that task in
`.coop/task-executions/`. The canonical task completes only when the exact candidate reviewed for
that fork generation lands through `coop fork merge`. Don't run an older worker that uses a copied
queue while the new scheduler runs.

Current detached workers use `owner-v2` state, which records a fork generation that can't change.
An `owner-v1` worker can't claim current task work or attach to a replacement workspace, and co:op
reads its state only to handle an older worker that's stopped or waiting for cleanup. Never edit a
pidfile to add a generation. Stop the old worker, let co:op bind a fresh generation, and restart it.

Remote sessions created before their fork generation was saved need the same care. Before you
upgrade, finish or discard them with the version that created them, and preserve any Git work you
want to keep.

On first start, the new co:op quarantines the record of each such session. Its session and turn
history stays readable, but co:op doesn't run turns, inspect or review the workspace, clean its
runtime or services, close it or discard it. This keeps a deleted and recreated fork with the same
name from being mistaken for the old session.

For a quarantined session:

1. Inspect and preserve the quarantined workspace directly.
2. Create a new remote session. Never fabricate a generation or reservation file to make the old
   record attach.
3. When you're done with the record, retire it. `POST /v1/sessions/<id>/discard` with
   `{"retire_quarantined":true,"expected_revision":<n>}` marks the record as retired and leaves the
   workspace to you.

The same applies to a session that co:op quarantines later because its workspace vanished.

### Strict `coop.conf`, one removal verb and supported runtimes

co:op validates `coop.conf` on every command. An unknown key, a duplicate key, a malformed line or
a retired key stops co:op before any work, and the error shows the file and line. Replace the
retired loop settings with their `.agent/loop.yaml` fields, and delete the rest:

| Retired `coop.conf` key | Replace with |
| --- | --- |
| `COOP_LOOP_MODEL` | `work.agent` in `.agent/loop.yaml` |
| `COOP_REVIEW_MODEL` | `signoff.agent` in `.agent/loop.yaml` |
| `COOP_MAX_REVIEW_ROUNDS` | `signoff.rounds` in `.agent/loop.yaml` |
| `COOP_LOOP_CMD` | `work.command` in `.agent/loop.yaml` |
| `COOP_PREFLIGHT` | `preflight.enabled` in `.agent/loop.yaml` |
| `COOP_NO_ASDF` (retired in v13.1.0) | nothing: delete the line |

Remove `COOP_AGENT_PACKAGES`, because images that co:op manages use locked client versions. If you
need different tooling, review a custom image and select it explicitly.

Project networking uses `box.egress: offline` instead of `none`, so update `.agent/project.yaml`.
Controller JobSpec documents still use `none` for their offline mode.

Filtered project images need an explicit build. Review the project's build inputs, then run
`coop build --egress filtered` before you reuse that image under filtered networking. Old
automatic build records don't allow that reuse.

Removal and privacy flags now have explicit names. Replace these commands and flags:

| Retired | Use |
| --- | --- |
| `coop down -v` or `--volumes` | `coop down --delete-volumes` (still deletes stored service data) |
| `coop net export --include-destinations` | `--include-addresses` (still exposes hostnames/IPs) |
| `coop tasks clear` | `coop tasks rm --all-done` |
| `coop net approve` | `coop approve` |
| `coop net explain` | `coop net blocked` |

`coop tasks flags` is gone, with no replacement. No tagged release shipped it. A `flags.json` that
an untagged build left in a task folder does nothing now, and co:op leaves it in place.

On a machine with both Docker and Apple `container` installed, automatic runtime detection now picks
Docker, where it used to pick `container`. Your box image must exist on the runtime you end up on,
so if your images lived on the other one, run `coop build` once after you upgrade. To keep Apple
`container`, set `COOP_RUNTIME=container`. co:op falls back to `container` only when Docker's daemon
doesn't answer, and it tells you when it falls back.

co:op no longer supports Podman as a container runtime. Auto-detection no longer looks for Podman,
and an explicit `COOP_RUNTIME=podman` now stops with the reason. co:op no longer manages anything
on the Podman side, so first stop leftover sibling stacks there:

```bash
podman compose -p <project> -f .agent/compose.yml \
  down --remove-orphans
```

Then install Docker, or Apple `container` on macOS 26, and run `coop build && coop doctor`.

### One composition model, direct fork loops

co:op removes `coop fusion` and its mandatory "consult everyone before every action" governor
prompt. Presets, peers, roles and consultation all stay.

| Retired | Use |
| --- | --- |
| `coop fusion <target> --peer <target>...` | `coop <target> --peer <target>...`: peers remain read-only, explicit, and optional |
| `coop fusion <preset>` | `coop <preset>`: the preset lead, native/consult/delegate roles, ladders, and personas are unchanged |
| `coop acp fusion <target> --peer <target>...` | `coop acp <target> --peer <target>...` |
| `coop acp fusion <preset>` | `coop acp <preset>` |

Plain `coop acp` again starts automatically with the first signed-in provider, in Claude, Codex,
Gemini, Grok order, and its default account. An editor entry can use `["acp"]` and choose through
the live Preset, Provider and Account selectors. Explicit targets and presets still take
precedence, and `--bare` still requires a single explicit target. Filtered sessions offer only
compatible providers and whole presets. An unrelated signed-in provider no longer prevents a
supported lead from starting.

Before the first launch with MCP after you upgrade, prepare your MCP config files:

- Make the configured `COOP_MCP_FILE` a private readable regular file no larger than 4 MiB.
- Set `COOP_MCP_FILE` to a canonical path without `..`.
- Shared MCP also inspects the selected Codex or Grok native config, so prepare that file the same
  way.
- co:op reads Gemini's native `settings.json` and generates the box's version even without shared
  MCP, so that file must be safe before any Gemini launch.
- Replace a final symlink with a private regular copy.
- Keep the shared source outside repositories, companion repositories, credential homes and ACP
  session stores that co:op mounts as a whole.

co:op leaves an unsafe input untouched and refuses the launch it affects. After you correct the
file or source path, retry the original command.

A project Dockerfile selected by `.agent/Dockerfile` or `box.dockerfile` must now be a regular file
inside the repository. If it's a symlink, replace it with a regular copy before `coop build`.

co:op removes Fleet's commands, its live board and its `.agent/fleet.yaml` parser. Use the direct
fork and loop commands:

| Retired | Use |
| --- | --- |
| `coop fleet init` / `.agent/fleet.yaml` | No manifest. Start each fork explicitly with `coop fork <name> <target\|preset> --loop -d --tasks <path>`. co:op doesn't delete an existing ignored file, so remove it manually after you translate its entries. |
| `coop fleet up` | Run the direct detached fork command once per worker. Point workers at the same canonical queue, or use `--tasks <path>` only to select a genuinely separate canonical queue. |
| `coop fleet down` | `coop fork stop <name>` for each running fork. |
| `coop fleet watch` | `coop tasks watch` for merged task progress, `coop fork ls` for fork state and cost, and `coop fork logs -f` for output. |
| `coop fleet prune` | `coop fork rm <name>` for each obsolete fork (`--yes` confirms without a prompt, and `--force` separately overrides the protection for dirty or unmerged forks). |

`coop fork merge --all` still lands every fork through a rebase queue that checks each fork again.
There's no batch up/down command, so start and stop each worker explicitly.

co:op also no longer inspects or removes Compose projects named only after the folder, which date
from before project names included a hash for each workspace. Finish or stop sibling services
before you upgrade. If one of those old stacks remains afterwards, inspect it, then stop it:

```bash
docker compose ls
docker compose -p <legacy-project> -f .agent/compose.yml \
  down --remove-orphans
```

When you re-enter a fork session, co:op uses one record, `.coop/session.<provider>.<account>`. It
ignores the older provider-only `.coop/session.<provider>` file, which you can remove whenever you
like, and no longer adopts the latest Codex session by working directory. The first re-entry without
a current exact hint starts a new conversation. When the provider creates one unambiguous session,
co:op records an exact hint for later resumes.

`coop init` now maintains only the current scaffold, and doesn't rewrite files that versions before
v8 generated. If you're upgrading from a version older than v8, make these changes yourself:

- In `.githooks/prepare-commit-msg`, replace `$HOME/.config/coop/git-hooks/prepare-commit-msg`
  with `$HOME/.coop-git-hooks/prepare-commit-msg`, then run
  `chmod +x .githooks/prepare-commit-msg`.
- If `.agent/rules/` exists, move it with Git, so the rule cards stay tracked at their current
  path:

  ```bash
  mkdir -p .agent/kb
  git mv .agent/rules .agent/kb/rules
  ```

  Then update project-owned instructions, such as `AGENTS.md`, to refer to `.agent/kb/rules/`.
- In `.gitignore`, remove the old co:op stanza that contains `.agent/*` or `**/.agent/*` together
  with `!.agent/rules/` or `!**/.agent/rules/`. Then run `coop init` once to append the current
  monorepo-aware stanza.

Existing project-owned hooks and custom hook paths stay protected. Instead of overwriting them,
`init` describes how to chain co:op's current hook.

Audit-reopen records also support only the current formats. No tagged co:op release wrote the
retired v1/v2 formats, so upgrades between released versions need no conversion. The now-unused
`coop tasks unblock --adopt-audit-head` bridge has no replacement.

If an untagged developer build left a v1/v2 record, reconcile that task with the build that wrote
it before you upgrade. Current co:op leaves the record intact and refuses to lease, complete or
unblock the task. Don't delete raw task-authority registry files to get around that refusal.

## The /sweep Stop hook in older repos

The `/sweep` skill's `Stop` hook keeps only an active sweep running and holds no other session
open. New projects get this setup from `coop init`, but `init` preserves existing files, so
update a repo set up by an older co:op yourself:

1. Remove only the stock `Stop` group from `.claude/settings.json`. Keep `PreToolUse` and custom
   hooks.
2. Delete `.claude/hooks/stop-guard.sh`, but only if it's the old stock guard.
3. Remove a stale `.agent/active`.
4. Merge the current `.agent/skills/sweep/` files, keeping your local customizations.
