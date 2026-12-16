# Migrating

Older upgrade notes are in
[the v16.2.2 copy of this file](https://github.com/AndrewDryga/coop/blob/v16.2.2/MIGRATING.md).

## Unreleased

### Name the recommended option when blocking a task

Update scripts that call `coop tasks block` and clients of the `tasks_block` tool.
Coop labels options in order starting with A. Begin each recommendation with the
chosen letter, for example `--recommendation "B. It works across machines."` for the
second option. A free-text recommendation without a choice now leaves the task in
place and returns an error. Existing open decisions need no edits.

### Handle two more refusals with exit code 3

- `coop fork merge` exits 3 before starting a merge if tracked files in the checkout
  have uncommitted changes. Review those changes before retrying.
- `coop tasks reopen` exits 3 when multiple commits carry the task's trailer.
  File a follow-up task for the fix.

## v17.0.0: checks and a blocked task's questions are lists in `coop fork review --json` and `coop status --json`

`coop fork review --json` and `coop status --json` now have `"version": 2`, because `gate:` can
name several checks and a blocked task can ask several questions. `checks.list` holds one entry
per check, in run order, and replaces `checks.command` and `checks.output`. In `coop status --json`,
each blocked task's `decisions` holds one entry per question of its `decision.md`, in order, and
replaces `decision`. A script that reads either document must change:

| Document | Old field | New field |
|---|---|---|
| `coop fork review --json` | `checks.command` | `checks.list[].command` |
| `coop fork review --json` | `checks.output`, `checks.output_truncated` | `checks.list[].output`, `checks.list[].output_truncated`, one per check |
| `coop status --json` | `checks.command` | `checks.list[].command` |
| `coop status --json` | `tasks[].decision` | `tasks[].decisions[]`, one per question |

- **Check for version 2.** A script that checks for `"version": 1` must now expect 2. The
  `coop status --json --all-projects` envelope keeps `"version": 1`; each project's document in it
  has `"version": 2`.
- **A project with one `gate:` command** has one entry in `checks.list`, with no `name`. Its
  `command` and `output` are what `checks.command` and `checks.output` were.
- **The verdict stays in `checks.state`.** Each entry also has its own `state` (`passed`,
  `failed` or `not_run`), and `exit_code` and `duration_ms` when it ran.
- **A task with one question** has one entry in `decisions`. Its `question`, `why` and `answered`
  are what `decision` held. Each entry also has `options` (a list of strings), `recommendation` and
  the `answer`.

## v17.0.0: Antigravity CLI replaces Gemini CLI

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

## v13.0.0: `coop tasks watch --json` names task states like its counts

Each task's `state` now uses the words of the counts, not the folder name. Update scripts that
matched the folder names:

| Old `state` | New `state` |
|---|---|
| `00_todo` | `todo` |
| `10_in_progress` | `in_progress` |
| `50_blocked` | `blocked` |
| `99_done` | `done` |

## v10.1.2: controller-owned workers and session schema 25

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
