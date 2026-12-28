# Migrating

Older upgrade notes are in
[the v16.2.2 copy of this file](https://github.com/AndrewDryga/coop/blob/v16.2.2/MIGRATING.md).

## v20.0.0

### Before upgrading

Finish sessions in older isolated forks with the old version. When you reopen a fork,
co:op copies the conversations it can match to that workspace once per agent and account.
The original history stays in the project. Older forks may need to reinstall dependencies.

Then stop all co:op processes, including any running `coop loop`. Different major versions
cannot share a task queue.

Check `box.private` in `.agent/project.yaml` if you changed it in the old version.
The first launch with private folders records the current list. After that, sharing a
previously private folder needs your approval.

### Resume Git work in the same checkout

Agents, editor sessions, `coop shell` and `coop run` now use private working folders.
Ordinary edits sync as you work. co:op checks Git changes before bringing them back.
Your local Git settings stay separate. A new command starts a fresh checkout, so scripts
that rely on a previous command’s stash or unfinished merge need to use the same checkout.

Keep the key co:op prints when work stops, or run `coop shell --list-checkouts` in the
same project or fork. Use `coop shell --resume-checkout KEY` to inspect the files. For
example, after resolving conflicts, run `coop run --resume-checkout KEY -- git rebase --continue`.
A checkout key selects the files and Git state. A provider’s session ID selects the conversation.
See [Your checkout and Git](docs/box.md#your-checkout-and-git) for recovery and size limits.

### Review settings and file access

Review existing personal agent settings, plugins, roles and skills once in the desktop app
or with `coop approve`. Declining leaves the original files in place. The Mac app’s
**Loadout** page now includes **Secrets**.

Git-ignored dotfiles and ignored files inside hidden folders stay private by default.
If a box needs one, run `coop approve --share-file PATH` from the checkout on your computer.
This lets new boxes and services read and edit that path. Restart any affected boxes and services.
Use `coop approve --unshare-file PATH` to remove the exception.

### Update approval scripts

If you use `coop approve --digest DIGEST --yes`, check the output of `coop approve --json`
first. When `project_accounts` is present, show the requested accounts and settings and
include `--use-accounts` only after reviewing them. For `private_folders`, show which
folders will be shared and which will stay private before including `--share-folders`.
An older script that skips a required review stops without granting that access.

## v19.0.0

### A saved secret belongs to projects

Before, one saved value of a secret served every project that listed its name. Now a value
belongs to the projects it was given to, and `~/.config/coop/secrets.json` has a new form. This
version doesn't read or convert the old file: it refuses it and names it. Remove the file and save
each secret again with `coop secrets add <NAME> <host>...` in a project that uses it, then run
`coop secrets use <NAME>` in every other project that should share the value, or tick those
projects in the desktop app's Secrets page.
`coop secrets rm <NAME>` now makes the current project stop using its value;
`coop secrets rm <NAME> --all` deletes every value of the name, as `rm` did before.
`coop secrets ls --json` is version 2: one object per value, with a `projects` list.

### Records from older versions are not read

This version reads one version of each record it keeps under `~/.local/state/coop` and
`~/.config/coop`, and no longer names the older version that could convert an old one.
A record in an older format is refused with a message that names the file. Finish or
remove forks, reviews and claimed tasks that an older version started before you upgrade,
or remove the named file afterwards. Network approvals and withdrawals that v11.3.0 or
earlier saved are no longer looked for: a project that such a file barred is not barred
by it, so withdraw it again with this version. Fork records that v12.0.0 or earlier kept in
`<repo>-forks/.coop` are not read either: stop and merge or remove such forks first.
A record of the files a launch hid that v17.0.0 or earlier wrote is
not read: the next launch hides what the project's rules name and remembers from there. A file
that was hidden and then moved to a name no rule covers is no longer hidden, so check
`.coopignore` before the first launch.
Session data on a worker is read the same way. Its session store must already be at schema 27,
which v15.0.0 and every later version write: a store at an older schema is refused and left
unchanged, and no version converts it any more. Start a worker that last ran a version before
v15.0.0 once with any version from v15.0.0 to v18.2.0 before you upgrade. Then stop it and run
`coop sessions check` with the new build before you swap it. The check exits 0 when the build can
use the data and 4 when it can't. It no longer exits 3.
The check also exits 4 for a worker event stream with no create origin, which only an older
build wrote. The new worker reports that stream as an error on every poll and still
runs new commands, so let the old build finish that session before the swap.

## v18.0.0

### Name the recommended option when blocking a task

Update scripts that call `coop tasks block` and clients of the `tasks_block` tool.
co:op labels options in order starting with A. Begin each recommendation with the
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
- **A plain `coop acp` may start Antigravity.** Without a target, editor sessions start Claude when
  it is signed in, and otherwise the first signed-in provider in Antigravity, Codex, Grok order. To
  choose one, name it: `["acp", "codex"]`.
- **Old Gemini data stays where it is.** co:op doesn't read, change or delete
  `~/.config/coop/agents/gemini/`, and Gemini CLI conversations can't be resumed. Delete the folder
  when you no longer need it.
- **Repositories.** `coop init` now links `.agents/skills` for Antigravity and no longer creates
  `GEMINI.md`, because Antigravity reads `AGENTS.md` itself. Delete the `GEMINI.md` link and the
  `.gemini/skills` link that an older `coop init` made, then run `coop init --agents antigravity`.
- **Doctor checks.** `credential.gemini_home` is now `credential.antigravity_home`.
  `credential.peer_alias`, which checked `GOOGLE_API_KEY`, is replaced by
  `credential.antigravity_env`, which checks `GEMINI_API_KEY`.
