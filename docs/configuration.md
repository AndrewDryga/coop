# Configuration

co:op reads its settings from environment variables, from `~/.config/coop/coop.conf` and from the
committed `.agent/project.yaml`. The [overview](https://coop.dryga.com/docs.html#config)
lists the settings you're most likely to change.

co:op works on the project of the folder you run it from: the nearest folder at or above it with
`.git`, or the folder itself outside a repository. It refuses your home folder and the folders
above it. To work on another project, `cd` to its folder first.

## Environment variables

Set these in your shell or in [`coop.conf`](#coopconf):

```bash
export COOP_CPUS=4            # every command in this shell
COOP_MEMORY=16g coop claude   # one run
```

On/off settings take `1`/`true`/`yes`/`on` or `0`/`false`/`no`/`off` in any letter case, and co:op
rejects any other value.

### Box and runtime

| Variable | Default | What it does |
|---|---|---|
| `COOP_HOME` | `$XDG_CONFIG_HOME/coop`, or `~/.config/coop` | Environment only. Absolute path of co:op's settings folder, which holds accounts and `coop.conf`. Use it to keep them out of a sync service, and set it for your editor too. co:op doesn't move existing files. |
| `COOP_RUNTIME` | auto (prefers a running Docker daemon) | The container runtime: `docker` or `container`. |
| `COOP_IMAGE` | auto | Runs boxes from this image, skipping `.agent/Dockerfile` detection. co:op never builds or replaces it, so pull or build it yourself. With it set, `coop build` and every automatic build refuse, and no filtered box starts. |
| `COOP_BASE_IMAGE` | `coop-box` | The shared base image. `coop-box` selects co:op's own image, tagged `coop-box:<definition>` for each box definition. |
| `COOP_WORKDIR` | the repo's real path | Where the repo mounts in the box, as an absolute path. |
| `COOP_HOME_IN_BOX` | `/home/node` | The box's home folder, where provider folders and instructions mount. |
| `COOP_RUN_ARGS` | unset | Extra arguments for the container runtime. A filtered box accepts bind mounts, `-e KEY=VALUE`, `--label KEY=VALUE` and, on [supported Docker storage drivers](networking.md), `--storage-opt size=8G`. |
| `COOP_BOX` | `1` in every box | Lets a process detect that it runs inside the box. |
| `COOP_PIDS` | `4096` | Limits the number of processes in the box. `0`, `unlimited` or empty turns off co:op's limit. The host's own limit still applies (on systemd hosts, `DefaultTasksMax`). |
| `COOP_MEMORY`, `COOP_CPUS` | unset | Limits the box's memory and CPUs, for example `4g` and `2`. By default Docker boxes get up to 1 GiB of private `/dev/shm` and up to 4 GiB for gate temporary files. On small machines co:op reduces those defaults to leave room for other work. With a memory limit, co:op gives `/dev/shm` a quarter of that limit, between 64 MiB and 4 GiB and never above the limit. Only bytes in use count against memory. A gate can use its own temporary folder on disk when memory is tight. Disk storage has a [separate limit on supported drivers](networking.md). |
| `COOP_NO_NEW_PRIVILEGES` | `1` | Runs the box with `--security-opt no-new-privileges`. Filtered boxes always run with it, so `0` applies only with `--egress open` or `offline`. |
| `COOP_ALLOW_CASE_EXPOSED_SECRETS` | off | On a case-insensitive disk such as a Mac's, lets a run start when mount protection can't hide every letter-case spelling of a long filename. The box or a service can then read a secret under another spelling, such as `.ENV.PRODUCTION`. To keep this access for paths you've reviewed, run `coop approve --case-exposure`. eBPF protection keeps these files hidden and needs neither. See [hiding secrets](secrets.md). |
| `COOP_HOMES` | `1` | Mounts each selected agent's provider folder for this repo into the box: its settings, memory and history. Agents sign in through these folders, so with `0` an agent runs only offline, and co:op refuses presets, peers and fork sessions. |
| `COOP_EGRESS` | `filtered` | The box's network mode: `filtered`, `open` or `offline`. See the list below and [networking](networking.md). |
| `COOP_NETWORK` | `1` | Lets an open box join the project services' network. A filtered box never joins it and reaches only the services its approved rules list. Without such rules, it refuses to start in a project with services unless this is `0`. |
| `COOP_CACHE` | `1` | Mounts the project's cache at `~/.cache` in the box, and the checkout's [private folders](box.md#private-folders-boxprivate). |
| `COOP_AUTO_UP` | `1` | Starts the project services in `.agent/compose.yml` for working boxes: all of them for an open box, and the ones its approved network rules list for a filtered box. Set `0` to manage them yourself with `coop up` and `coop down`. A filtered box whose approved rules list services then won't start, because it reaches only the services co:op starts for it. |
| `COOP_SERVICES_NET` | auto | The network an open box joins to reach services, so parallel forks can share one database. A filtered box with this set and no approved `service:` rule refuses to start. |

`COOP_EGRESS` takes one of these values:

- `filtered`, the default, lets the box reach only its AI provider and the destinations you approve.
  See [Apple Container](networking.md#apple-container) for its HTTPS proxy and the supported rules.
- `open` allows all outbound traffic.
- `offline` starts the box without a network (`--network none`). The box can't send the repo,
  secrets or credentials over the network, and installs and model API calls fail too.

A run takes its network mode from the first of these that is set:

1. the `--egress` flag
2. `COOP_EGRESS=offline`, which keeps the run offline even when the project has an approval
3. the project's saved `coop approve` decision. When it overrides `COOP_EGRESS=filtered` or
   `open`, the run warns.
4. `COOP_EGRESS`. When it allows more than `box.egress` asks for, the run and `coop net` warn.
5. `box.egress` in `.agent/project.yaml`
6. the default, `filtered`

A `box.egress` changed after the saved decision waits for `coop approve`, with or without
`COOP_EGRESS`.

On Apple Container, co:op enforces process, memory and CPU limits inside each VM.
On Docker, co:op passes the following options to the runtime.

| Docker option | Set by |
|---|---|
| `--pids-limit` | `COOP_PIDS`, `4096` by default |
| `--memory` | `COOP_MEMORY` |
| `--cpus` | `COOP_CPUS` |
| `--security-opt no-new-privileges` | `COOP_NO_NEW_PRIVILEGES`, on by default |
| `--cap-drop ALL` | always set |

On Docker, even a box whose `.agent/Dockerfile` sets `USER root` runs
processes that hold no capabilities such as `CAP_DAC_OVERRIDE`, `CAP_NET_RAW` or `CAP_MKNOD`.

### Agents and config

| Variable | Default | What it does |
|---|---|---|
| `COOP_CONFIG_DIR` | `~/.config/coop/agents` | Absolute path of the folder for each agent's credentials and settings. |
| `COOP_CONF` | `~/.config/coop/coop.conf` | Environment only. The absolute path co:op reads `coop.conf` from, which must be a readable regular file. |
| `NO_COLOR` | unset | Environment only. Any value, even an empty one, turns off ANSI color everywhere ([no-color.org](https://no-color.org)). |
| `COOP_<AGENT>_CMD`, like `COOP_CLAUDE_CMD` | the agent's command with permission prompts off | Replaces the agent's base command. |
| `COOP_<AGENT>_MODEL`, like `COOP_CLAUDE_MODEL` | the CLI's default | The agent's default model everywhere it runs, written `model[/effort]`. A box that would use an invalid value doesn't start. See [picking models](agents.md#picking-models). |
| `COOP_CONSULT_TIMEOUT` | `0` (unlimited) | How long `coop-consult` waits for each peer, in seconds. See below. |
| `COOP_CONSULT_STREAM_LIMIT` | `0` (unlimited) | The most output, in bytes, `coop-consult` accepts from a peer's reply or diagnostics. A larger reply is discarded. Set it in `agents/env`. See [limits](agents.md#limits). |
| `COOP_DELEGATE_TIMEOUT` | `1800` (30 minutes) | How long one `coop-delegate` attempt may run, in whole seconds from `1` to `86400`. Set it in `agents/env`. See [delegates](agents.md#delegates). |
| `COOP_PRESETS_DIR` | `~/.config/coop/presets` | Absolute path of the folder for global presets. See [where presets live](agents.md#where-presets-live). |
| `COOP_MCP_FILE` | `~/.config/coop/agents/mcp.json` | Absolute path of the file that defines MCP servers. If you set it, the file must exist. It must be a regular file of at most 4 MiB, outside any directory co:op mounts in full. |
| `COOP_SHELL` | `bash` | The shell `coop shell` opens. |
| `COOP_NO_UPDATE_CHECK` | off | Turns off the once-a-day check for a newer co:op release. |

By default, `coop-consult` waits for a peer without a time limit. In a loop, the lead's own limits
still apply: 2 hours for one tool call and 48 hours for one attempt. To add a timeout, set
`COOP_CONSULT_TIMEOUT` to a whole number of seconds, at most `86400`. If a peer doesn't answer in
time, co:op skips it and the lead uses the replies that arrived.

A timeout can't tell a slow answer from a stalled peer. If the timeout stops a peer that was still
working, that answer is lost and needs a retry.

### Forks and loop

| Variable | Default | What it does |
|---|---|---|
| `COOP_GATE` | unset | The check command, such as `make check`, that runs in the box during a local fork merge or a review with `--gate`, overriding the project's `gate:`. A controller review uses the submitted job's check instead. |
| `COOP_EDITOR` | detected | The editor for `coop fork open` and `coop fork review --open`. |
| `COOP_REVIEW_CMD` | unset | Replaces `coop fork review` with your own command, run with `sh -c`. |
| `COOP_TASKS` | derived | The task queue folders for `coop tasks` and the loop, separated by spaces. Each must be inside the project. If unset, co:op uses `.agent/tasks`, and in a [monorepo](loop.md#monorepos) each subproject's queue too. A `--tasks` flag replaces this list for one run. |
| `COOP_CAFFEINATE` | `1` | On a Mac, runs `caffeinate` to prevent idle sleep while a loop runs. Set `0` to turn it off. |
| `COOP_ACP_WARM` | `1` | Environment only. In an editor session, keeps a box running for each other provider you're signed in to, so switching to that provider's default model skips box startup. Set `0` to save memory. |
| `COOP_ACP_CARRY_TOKENS` | `200000` | How much of an editor session's conversation, in tokens of about 4 bytes, co:op carries to a new provider when you switch. The oldest messages are dropped first. |
| `COOP_ACP_TRACE` | unset | Environment only. Set it to any non-empty value in the editor's agent environment to record each `coop acp` process's traffic. See [tracing a session](integrations.md#tracing-a-session). |
| `COOP_SPINNER` | `1` | Environment only. Animates the spinners on progress bars and in task rows (`◰ ◳ ◲ ◱`). Set `0` to freeze them and stop the loop screen's frequent redraws. |
| `COOP_STREAM_TRACE` | off | Saves each streaming loop attempt's raw provider JSONL and rendered output under `.agent/runs/<run>.streams/`. |

Loop settings are in `.agent/loop.yaml`. See [the loop](loop.md) for the whole file.

| Key | What it does |
|---|---|
| `work.command` | Replaces the command each work iteration runs. |
| `work.agent`, `between.agent`, `signoff.agent` | The targets or presets for work, per-task review and final review. |
| `signoff.rounds` | Limits the number of final review rounds. The default is `5`. |
| `preflight.enabled` | Runs the queue check (preflight) before every loop in this project. |

The `--preflight` flag turns on the same check for one run.

### Command-valued settings

co:op splits these settings into arguments:

- `COOP_GATE`, and `gate:` in `.agent/project.yaml`
- `COOP_RUN_ARGS`
- `COOP_EDITOR`
- the `COOP_<AGENT>_CMD` overrides, such as `COOP_CLAUDE_CMD`

Single and double quotes group text into one argument, and `\` escapes a character. co:op doesn't
run these settings through a shell, so wildcard paths and `$VAR` values aren't expanded:

| Setting | Arguments |
|---|---|
| `COOP_GATE='bash -lc "make check && make lint"'` | `bash`, `-lc`, `make check && make lint` |
| `COOP_GATE='make check && make lint'` | `make`, `check`, `&&`, `make`, `lint` |

A bare `&&`, `|` or `$VAR` is passed literally, so wrap commands that need those shell features in
`bash -lc "…"`. `COOP_REVIEW_CMD` is the exception: co:op runs it through `sh -c`.

## coop.conf

`~/.config/coop/coop.conf` takes the same settings as `KEY=VALUE` lines, and a line that starts
with `#` is a comment. The environment overrides the file.

```bash
# ~/.config/coop/coop.conf
COOP_MEMORY=8g
COOP_CPUS=4
COOP_CLAUDE_MODEL=opus/high
COOP_CONSULT_TIMEOUT=600
```

The default file is optional, but a file you set with `COOP_CONF` must exist. If co:op can't read
the file, the error shows the path. If a line is malformed, repeats a setting or holds a setting
co:op doesn't read, the error shows the path and line number. Setting the same variable in the
environment doesn't make a broken file pass. `coop version` works as usual. Help and `coop doctor`
show the error, then run without that file alone. `coop doctor` names the file it left out and ends
with exit code 1. Every other command stops until you fix the file.

Some settings can't go in `coop.conf`:

| Setting | Where to set it |
|---|---|
| `COOP_HOME`, `COOP_CONF`, `NO_COLOR`, `COOP_ACP_WARM`, `COOP_ACP_TRACE`, `COOP_SPINNER` | the process environment, which is the only place co:op reads them |
| `COOP_CONSULT_STREAM_LIMIT`, `COOP_DELEGATE_TIMEOUT` | `agents/env`, because the box reads them |

### What can sync

`~/.config/coop` holds your settings and accounts, so you can sync it across machines with Dropbox
or a similar service. If two machines refresh the same single-use sign-in, one of them can get
signed out. Run `coop login` on that machine.

Records that belong to one machine are stored in `$XDG_STATE_HOME/coop`, or in
`~/.local/state/coop` when `XDG_STATE_HOME` isn't set: each run's generated files, image records,
usage caches, editor session traces, network approvals and Git views. They never need syncing. Of
an account, only `agents/<agent>/credentials/<account>/authority.json` needs to sync. The account's
other files are journals and locks for one machine, and each repository's provider folders
(`agents/<agent>/native-homes/` and `acp-homes/`) belong to one machine too. With Dropbox, write rules in
`rules.dropboxignore` at the Dropbox root that keep those files on each machine and let
`authority.json` sync. `coop doctor` reports when that file has rules for the folder, but doesn't
check them.

Some records stay in `~/.local/state/coop` even when `XDG_STATE_HOME` is set. Every co:op process
on the machine has to find the same ones, including one your editor starts without your shell's
variables:

- Service approvals, the record of files co:op hides from services, and the records co:op uses to
  clean up after a run that stopped before cleaning up. An approval you give in one shell applies
  in every other.
- Fork records, and the locks that stop two launches from starting a project's services at once.
  `coop fork rm --gone` removes the records of repositories that no longer exist.
- [Task leases](loop.md#task-locks-and-claims), so two loops never work the same task.
- The [worker's](session-api.md) session store and its control socket, where a worker keeps the
  identity it reconnects with. Use `--state` to choose another folder.

co:op also writes a `.gitignore` in `~/.config/coop` if there is none, so a dotfiles repository
keeps only shared settings. Accounts and `agents/env` stay out of Git.

co:op starts no box, and no project services, in a folder that is or holds its settings folder or
state folder, such as a dotfiles repository at `~/.config`. The same applies to a settings file or
folder that `COOP_CONF`, `COOP_CONFIG_DIR`, `COOP_PRESETS_DIR` or `COOP_MCP_FILE` keeps elsewhere.
The box could change the settings and records that the next launch uses. Commands that start no
box, such as `coop tasks`, still work there.

Optional [provider usage reports](usage-reports.md) use a separate host-only
`~/.config/coop/usage-reports.json`. co:op never adds their API spend to local usage estimates.
Reporting keys belong in host environment variables, not `coop.conf`, project files or `agents/env`.

## Project settings: .agent/project.yaml

`.agent/project.yaml` holds the project's committed settings.

| Key | What it holds |
|---|---|
| `subprojects:` | A monorepo's members. See [monorepos](loop.md#monorepos). |
| `serve:` | The dev server, and the ports co:op publishes for it. See [the dev server in your browser](box.md#dev-servers-in-your-browser). |
| `provides:` | Values that are not secret, which projects that use this one can read. See [using another project's dev server](box.md#using-another-projects-dev-server). |
| `uses:` | Other projects' dev servers this project uses, and the variables it takes from them. See [using another project's dev server](box.md#using-another-projects-dev-server). |
| `mcp:` | MCP servers that only this project's boxes run, once you approve them. See [project MCP servers](integrations.md#project-mcp-servers). |
| `box:` | The box's settings. See [box settings](#box-settings-box). In the desktop app, the settings button beside a project in **Boxes** changes the limits and variables. |
| `services:` | `require_real_files:`, the hidden files your services need to read. Listing a file grants no access. See [secret files in services](box.md#secret-files-in-services). |
| `gate:` | The checks that `coop fork merge` runs in the box: one command, or check names with their commands. See [run your checks before a merge](forks.md#run-your-checks-before-a-merge). `COOP_GATE` overrides it. In the desktop app, **Edit** on a fork's **Checks** tab changes them. |
| `gate_sources:` | The exact paths of project-specific files that define the gate. The loop always reviews changes to them. |
| `review:` | Services and environment for review checks only. See [review checks](#review-checks). |
| `context:` | The routes for [path-routed context](#path-routed-context). |

### Box settings: box

`box:` sets how the project's box runs for everyone who clones the project:

```yaml
# .agent/project.yaml
box:
  egress: filtered
  memory: 8g
  cpus: 4
  pids: 1024        # lower than the default 4096
  env:
    MIX_ENV: test
```

Every key is optional. A `COOP_*` setting in your environment or `coop.conf` overrides the key on
its row:

| Key | What it sets | Overridden by |
|---|---|---|
| `dockerfile` | The box image's Dockerfile, `.agent/Dockerfile` by default. See [your own image](box.md#your-own-image-agentdockerfile). | none |
| `compose` | The project services' Compose file, `.agent/compose.yml` by default. | none |
| `env` | Literal environment defaults for the box. A `TZ` here replaces the host's timezone. See [box-only environment](box.md#box-only-environment-boxenv). | none |
| `private` | Checkout folders, such as `node_modules`, that each box keeps in a volume of the checkout's own. See [private folders](box.md#private-folders-boxprivate). | none |
| `egress` | The network mode. See [which setting wins](#box-and-runtime). | `COOP_EGRESS` |
| `egress_rules` | What a filtered box may reach after `coop approve`. See [networking](networking.md). | none |
| `secrets` | The requests each saved API secret may be used for, as a list, or as a mapping of `requests` and `optional: true` for a secret a box may start without. See [API secrets](secrets.md#api-secrets) and [optional secrets](secrets.md#optional-secrets). | none |
| `ssh` | The servers a run may sign in to. See [SSH hosts](#ssh-hosts-boxssh). | none |
| `auto_up` | Whether co:op starts the project services. | `COOP_AUTO_UP` |
| `network` | Whether an open box joins the project services' network. | `COOP_NETWORK` |
| `memory`, `cpus` | The box's memory and CPU limits. Use at least one byte for a positive size and up to nine decimal places for CPUs. co:op rejects sizes of 4 EiB or more and CPU counts above 9223372036.854775807. If the project asks for more CPUs or memory than the runtime has, co:op uses three quarters of the available total for that resource to leave room for the host. Limits that fit stay unchanged. Explicit host settings still win. | `COOP_MEMORY`, `COOP_CPUS` |
| `pids` | The process limit, which this key can only lower. To raise or remove the limit, set `COOP_PIDS` yourself. | `COOP_PIDS` |

An agent in the box can edit this file, so the file can tighten security restrictions but can't
relax them:

- `egress` can choose `filtered` or `offline` without approval.
- `open` is a request that you approve with `coop approve`.
- You can't set `no_new_privileges` here.

### SSH hosts: box.ssh

`box.ssh` lists the servers a run may sign in to with a key from your SSH agent. No server is
allowed until `coop approve` records the list, the key each server uses and its host keys. After
that, every run in the project can use them. See
[SSH keys](secrets.md#ssh-keys-and-agent-forwarding) for how it works and what an approval allows.

```yaml
box:
  ssh:
    - host: github.com
      user: git
    - host: deploy.example.com
      port: 2222
      user: deploy
      key: SHA256:2QkbVdKbBjzGs0Ksd5mbgAcbjS7G9Q0kOsyK0ehzF8Y
      host_key: SHA256:Xq7mZt3RbW9kVn2HcLp5YsJd8GfA0eUoN4iTr6wQx1M
```

| Field | Default | What it holds |
|---|---|---|
| `host` | required | The server's host name. An IP address or a wildcard such as `*.example.com` is refused, because access is tied to one server's host key. |
| `port` | `22` | The SSH port. |
| `user` | any user | The only user the key may sign in as, such as `git` or `deploy`. |
| `key` | the SSH agent's only key | The key to use, as the `SHA256:…` fingerprint `ssh-add -l` prints. Required when your SSH agent holds more than one key. |
| `host_key` | the keys the server offers | A server key fingerprint, as `ssh-keygen -lf` prints. `coop approve` then trusts only that key. |

The list holds up to 16 servers. co:op refuses a mistake with a message that gives the entry's
number, for example `.agent/project.yaml: box.ssh entry 2 host "10.0.0.5" is an address; use the
server's host name`. After any change to the list, run `coop approve` again. Until then, runs stop if an approved entry
changed or is gone, and start without the new entries if you only added some.
When a server changes its host key, set `host_key:` to the new fingerprint and run `coop approve`.

### Review checks

`review:` applies only to the check that `coop fork review --gate` or a controller review runs:

```yaml
# .agent/project.yaml
review:
  compose: dev/review-compose.yml  # services the check needs
  env:
    DATABASE_URL: postgres://postgres:test@db:5432/app_test
```

`review.env` values are literal strings, set only in the check's box. Variables that start with
`COOP_` are reserved. A controller review with open networking starts the services in
`review.compose` before the check, then removes them and their volumes. `coop fork review --gate`
doesn't start them.

co:op sets two variables a check can read:

| Variable | Holds | Set for |
|---|---|---|
| `COOP_REVIEW_BASE` | The commit the changes are compared against. | The project checks that `coop fork merge` and `coop fork review --gate` run, controller reviews, and a loop's task boxes. |
| `COOP_REVIEW` | `1` | Reviews only: `coop fork review --gate` and controller reviews, so a script can tell a review from a merge check. |

A check can use `COOP_REVIEW_BASE` to look only at what changed:

```bash
git diff --name-only "$COOP_REVIEW_BASE"...HEAD
git diff --name-only "$COOP_REVIEW_BASE"
git ls-files --others --exclude-standard
```

The first command lists the committed changes. A task's box gets the commit the task started from,
so a check still sees the task's changes once they are committed, including after a retry or after
a review reopened the task. The box may also hold uncommitted work: the second command compares the
base with the working tree, and the third lists new files.

## Path-routed context

Use `coop context` to give an agent the committed docs relevant to the files it's working on,
without loading every rule and knowledge-base note for a small change. co:op always includes the
complete `AGENTS.md`/`CLAUDE.md`, then adds documents whose configured path patterns match.

```yaml
# .agent/project.yaml
context:
  routes:
    - paths: [portal/**, "**/*.ex"]
      include: [.agent/kb/portal.md]
```

When a path matches a pattern in `paths`, co:op adds the repo-relative docs in `include`. In a
pattern, `*` matches within a path segment and `**` across segments.

```bash
coop context portal/lib/user.ex    # these paths
coop context --changed             # the files Git reports changed
coop context --task <id>           # a task's paths: frontmatter
coop context --changed --rendered  # contents, shared files first
coop context --changed --json      # the selection as JSON
```

With the route above, `coop context portal/lib/user.ex` prints:

```text
Instructions for portal/lib/user.ex

  AGENTS.md
    Shared agent instructions

  .agent/kb/portal.md
    Matches portal/**

  2 files selected
```

co:op takes the paths from your arguments, Git's changed files, the task's declared paths or the
current subproject, and never guesses them from a prompt. Paths are relative to the repository
root, even when you run `coop context` inside a subproject. When the work is inside a subproject,
co:op adds that subproject's own `AGENTS.md` after the root's, and its `.agent/kb/rules/README.md`
after the root's when a route includes the root's. co:op reports an error if a route includes a
missing document or a path outside the repo.

Routes come from the committed `project.yaml`, so a fork uses its parent's routes but matches them
against paths in its own tree.

## Exit codes

Commands use these exit codes so CI and scripts can check the result without parsing messages.

| Code | Meaning |
|---|---|
| `0` | Success. |
| `1` | A failure, or findings, such as a secret `coop secrets find` found. Answering no to a confirmation also exits `1`, and nothing changes. `coop net blocked` exits `1` when no recorded block matches, as `grep` does. |
| `2` | A usage error: an unknown command or flag, bad arguments, a run ID that `coop net` has no record of, or a deletion with no terminal to confirm it in and no `--yes`. |
| `3` | `coop loop` stopped with a task blocked on a human decision. `coop net check` found that the rules block the connection, or that new runs need approval first. `coop sessions quiescence` found queued or running work. `coop fork merge` refused before any step because your checkout has uncommitted changes to tracked files. `coop tasks reopen` refused because more than two commits carry the task’s trailer, or two it cannot keep (the newer one a merge, changing no file, or not built on the older). |
| `4` | `coop sessions check`: this build can't use the session data. `coop tasks reopen`: another co:op process kept the checkout busy for the whole wait, and nothing changed. |
| `130` | Ctrl-C stopped the command: `coop loop` before its final verdict, a launch such as `coop run` before its box started or while its input was redirected, or `coop login` at any point. A closed terminal stops `coop login` with `129`. |

If final verification is enabled and fails, `coop loop` keeps the completed work and exits with
`1`, or with `3` if the only work left is blocked. A `--max-tasks N` pause exits `0` but leaves
final review pending. See [the loop's exit codes](loop.md#exit-codes), and
[upgrading a worker](session-api.md#upgrading-a-worker) for `coop sessions check`.

## JSON output

Most commands that change state report success or failure through exit codes, not through
`--json`. Read-only commands offer JSON for tools that need the current state:

| Command | Prints |
|---|---|
| `coop tasks watch --json` | One snapshot of the project's tasks and activity. |
| `coop fork ls --json` | Each workspace (`name`, `path`), its published URLs and each fork's `status`. |
| `coop fork review <name> --json` | The fork's review: commits, files, findings, the project's checks and the diff. |
| `coop context --json` | The selected files and the reason for each. |
| `coop net --json` | What a new run in this project may reach, and whether runs wait for an approval. |
| `coop credentials [<agent>] --json` | Each agent's accounts and whether each is signed in. |
| `coop usage [<agent>[@<account>]] --json` | Each account's limits and its 30-day estimate. |
| `coop tasks add … --json`, `coop backlog add … --json` | The new task's `id`, `path` to its `task.md`, and `state`. |
| `coop status --json [--watch] [--all-projects]` | This project's whole state in one document. `--watch` prints it again each time it changes. `--all-projects` covers every project co:op was run in. |
| `coop stop <id> [--kill] --json` | The stopped box's `id`, `kind`, `role` and `pid`, the `result` and `containers_removed`. |
| `coop net runs`, `inspect`, `check`, `blocked` or `watch` with `--json` | That view's records. `watch` prints one record per update. |
| `coop net watch --all-projects --json` | One record per update of every project's runs, including runs that start later, each with `run_id`, `project_name` and `project_path`. |
| `coop net export <run>` | A run's network record, always as JSON. |
| `coop sessions inspect --section <name>` | One section of the [worker and session diagnostics](session-api.md#worker-diagnostics). |
| `coop sessions doctor --json`, `coop sessions quiescence --json` | The session service's check, and its queued and running work. |

In `coop fork ls --json`, the URLs are in `serve`, keyed by box port, and `services`, keyed by
`<service>:<port>`, each present only when the workspace publishes one. `uses` holds each approved
[`uses:` dependency's](box.md#using-another-projects-dev-server) variables, keyed by its name and
then by variable, the same on every workspace. While the dependencies are not approved, `uses` is
left out and `problems` says so.

Each fork's `status` also carries what the listing prints:

| Field | Value |
|---|---|
| `state` | One word: `idle`, `running`, `ready`, `changed`, `conflict`, `failed` and others. |
| `agent` | The saved target, such as `codex:gpt-6/high@work`. |
| `branch` | The fork's branch. |
| `insertions`, `deletions` | Lines its commits add and remove. |
| `uncommitted` | The fork has work that is not committed. A merge leaves it behind. |
| `updated_at` | When the fork last did something, in UTC. Absent when nothing recorded it. |
| `tasks` | Its tasks by state. Reviewed tasks count as `done`. |
| `phases` | Its tasks by the phase of the fork's work: `in_progress`, `reviewing`, `ready` (passed review) and `blocked`. |
| `start_error` | Why its first start stopped before the agent ran. |
| `loop_error` | Why its loop stopped, when `state` is `failed`. |
| `drift`, `drift_line` | When `state` is `changed` or `conflict`: what moved the branch off its reviewed commit (`ahead`, `rebased`, `changed`, `conflicts`, `rebasing`, `skipped`, `empty`, `merges`, `shallow`, `boundary` or `diverged`), and the listing's line for it with the next step. |
| `last_loop` | Why its last loop took no task, when `state` is `idle`. |
| `reported_cost_usd` | What its loops reported spending. Absent when none was reported. |
| `last_checks` | The last run of the project's checks on the fork. See below. |
| `requested_changes` | Your latest request with `coop fork rework`: `state` (`working`, `answered`, `not_answered` or `waiting` for a decision), `asked_at`, `answered_at` once the fork has a new reviewed version, and `tasks`. |

A field the listing would leave out is absent, except the counts and flags, which are always
present.

`last_checks` is the last time `coop fork review --gate` or `coop fork merge` ran the project's
checks on the fork: passed, failed, or not run because the fork's commits conflicted with your
branch. It has `at` (UTC), `kind` (`review` or `merge`), `commit`
(the fork's commit whose changes were checked, read before the first check; a merge of a fork's
ready tasks puts the fork back as it was when a check fails, so its rebased commit may no longer be
on a branch), `base` (the commit of your branch they were rebased onto), `state` (`passed` when every check passed, `conflict` when the fork's commits did not rebase onto `base` and no check ran, else `failed`), `conflict_files` (for a conflict, the paths the rebase stopped on) and `list`: each check in run
order, with `name` (absent for a one-command `gate:`), `command`, `state` (`passed`, `failed` or
`not_run`) and, when it ran, `exit_code` and `duration_ms`. It holds no output. co:op keeps it in
its own state folder, outside the fork, and removes it with the fork.

`coop fork review <name> --json` prints one document with `"version": 2`:

| Field | Value |
|---|---|
| `fork`, `into`, `isolated` | The fork, the branch it merges into, and whether it is isolated. |
| `commits` | The fork's own commits, each with `id` and `subject`. |
| `insertions`, `deletions` | The size of the change. |
| `files` | Each changed file: `status` (`A`, `M`, `D`, `R`…), `path`, `group` (`config`, `code`, `tests` or `docs`), and `insertions` and `deletions` unless it is binary. |
| `notes` | The agent's notes for each task: `task_id`, `title`, `notes`. The agent wrote them. `before_rebase` is true when the task's record is unchanged since a round before the rebase in `reviewed`, and `written_for_round` is then the earliest such round. |
| `reviewed` | The round that last passed review: `round` and `commit`. `unreviewed_fork_commit` is the fork's commit when it is another one. `rebase` is the latest rebase among that round and the rounds it builds on, present when one of them is the round before it rebased onto your branch: `round` and `commit` (the round the rebase made and its commit, which are the reviewed ones unless later rounds added commits), `from_round`, `onto` (the commit of your branch), `branch` and `reported_checks`, what the agent reported checking on the rebase's `commit`, empty when it reported nothing. co:op did not run those checks. Absent when no round passed review. |
| `tasks` | Each done task of the work: `task_id`, `title`, `dir` (its folder in the fork's copy of the queue), `completed` (checked subtask labels, when present), `screenshots` (relative to `dir/screenshots`) and `artifacts` (relative to `dir/artifacts`). |
| `attention` | `merge_blocked`: what the merge policy refuses. `review`: the changed [files that run on your computer](forks.md#files-that-run-on-your-computer), each with `path`, `reason` (a sentence that says when it runs) and `when` (the short name of what runs it, such as `Git hook`, `make` or `npm scripts`). `local`: the same for files that can run when you work in the fork itself, outside the committed diff. `local_truncated` is true when that list is partial. |
| `uncommitted` | The fork has work its commits leave out. |
| `uncommitted_files` | That work as `git status` lists it, each with `status` (`M`, `A`, `D`, `??` for a new file…) and `path`. At most 200; `uncommitted_truncated` is true when there are more. |
| `sparse_checkout` | Your project's own `git sparse-checkout`: `active`, `digest` (for `coop fork merge --sparse-checkout <digest>`), `changed` (true when it is not the selection the fork was reviewed with), and `left_out`, the changed files a merge keeps out of your project's folder: at most 200 of `left_out_count`. Absent when all files are checked out and that did not change. |
| `reported_cost_usd` | What its loops reported spending, when they reported it. |
| `checks` | `configured`; `state`: `not_run`, `not_configured`, `passed`, `failed`, `changed_files` or `conflict`; `changed_files` for `changed_files`; `conflict_files`, the paths the fork's commits conflict in, for `conflict`; and `list`, each check as co:op resolves them (`COOP_GATE`, else `gate:`) in run order, as in `last_checks`, with `output`, what the check printed, when it ran. |
| `diff` | The unified diff with full Git object IDs. `--stat` leaves it out. |

To save one version of a changed file, use the full ID on either side of the
diff’s `index` line. Run `coop fork review <name> --blob <full-id> > picture.png`
without other options. It writes the committed bytes, up to 16 MiB. An all-zero
ID means that side has no file.

With `--gate`, the checks' output also goes to stderr as it is printed. Only the last 256 KiB of
each check's output is kept in its `output`, and `output_truncated` is then `true`. The exit code
is the same as without `--json`.

`coop net --json` has `mode` (`filtered`, `open` or `none`), `source` (what set it: `approval`,
`host` for `COOP_EGRESS`, `project` or `default`), `summary` (the sentence `coop net` prints),
`approved_rules` (in the form `box.egress_rules` takes), `approved_secrets` (names only),
`approved_ssh` (`host`, `port`, `user`) and, when new runs wait for `coop approve`, `pending` with
its `headline`, `reason`, `remedy`, `refused` (true when the request itself must change),
`runs_on_approval` (true when the request only adds to the approval, so new runs start with the
approved access) and the rules it would `add` and `remove`. `services_missing_files` lists each file the approved services
need and the host does not have, with its `service` and its `path` in the repository.

When a command run with `--json` fails, it prints one object on stdout,
`{"error": {"headline", "cause", "rows", "exit_code"}}`, and exits with that code. `rows` are
`[label, command]` pairs. The message for a person still goes to stderr.

`coop credentials --json` lists `agents`, each with its `accounts`: `account`, `default`,
`sign_in` (`ok`, `not_signed_in` or `sign_in_again`), `login` (the command that fixes a sign-in
that is not `ok`), `source` (`stored`, or `environment` for a key in the environment file) and
`refreshed_at`. It never contains a key or a token.

`coop usage --json` lists `accounts`, each with `agent`, `account`, `plan`, `limits` (`name`,
`used_percent`, `remaining`, `resets_at`, `available`), `limits_error` when the provider's limits
could not be read, `login` (the command that fixes the sign-in, when that is why) and `spend_30_days` (`usd`, `available`, `partial`, `approximate`). Provider
billing reports are not in it.

`coop status --json` is for a program that supervises a project, such as an editor panel or a
dashboard: one read instead of one per command. It has `queues` and `tasks` (as in
`coop tasks watch --json`; a task with pictures in its `screenshots/` folder lists them in
`screenshots`, as `<view>/<file>` for a view's folder), `backlog` (each idea's `queue`, `id`,
`title`, `labels` and `updated_at`), `forks` (the `workspaces` of
`coop fork ls --json`, without Compose service URLs), `runs`, `branch`, `network` (the `coop net --json` document),
`unapproved` (what else `coop approve` reviews and you haven't approved: `uses` for the project's
dependencies, which `coop up` won't start until then, and `mcp` for its MCP servers, which runs
start without until then), `host_files` (the path of each
[file Claude Code runs on the host](box.md#files-claude-code-runs-on-the-host) that a box proposes to
change and `coop approve` has no answer for yet), `checks`
(`configured`, and `list`: the `name` and `command` of each check a merge runs, in run order) and
`accounts` (the `coop credentials --json` document). A part that could not be read is left out and
named in `problems`. Account usage is not in it, because reading it takes seconds. The document
also has its `version`, 2, the project's folder as `project`, and `generated_at`.

For what `coop up` can start, `auto_services` is true when a `uses:` dependency has `start: auto`, and
`auto_service_projects` lists the projects it starts. `dev_server` is true when
[`serve:`](box.md#running-the-dev-server-yourself) names a command. `serve_ports` lists the ports under `serve:`: each has its `port`
in the box, its stable `host` port on this computer, its `name` and its `scheme`. `published` is
true while a running box publishes that host port, as the box of `coop up --serve` does, so its URL is
`<scheme>://localhost:<host>`. An editor session forwards the host port itself, so there `published`
stays false. When the containers cannot be read, `published` is left out and `problems` says why.

When the Mac app reads the document, it also has `secrets` (the project's secrets and what an agent
asked for, without values), `fork_approvals` (by fork folder, what waits for approval there: its
`reason`, `refused`, and `runs_on_approval` when agents still start with the access approved before)
and, in a first partial document, `loading_archive` (the done task IDs whose details follow).
Another program does not get these.

Each task also has `priority` (`high`, `low`, or empty for a normal task), `labels`, `subtasks`
(each with `done` and `text`), `updated_at` (the `updated:` time in its `task.md`, or the time
`task.md` or `decision.md` last changed when it has none) and, when it is blocked, `decisions`:
one entry per question in its `decision.md`, in order, with the `question`, `why`, `options` (a
list of strings, one per option, each starting with its letter, as in `A. Local disk: …`),
`recommendation`, `recommended` (the letter of the option the recommendation starts with, or empty
when it names none, as in a `decision.md` written by hand without letters), whether it is
`answered`, and the `answer`. A
task that was blocked has `blocked_periods`: one entry per time in `50_blocked/`, oldest first,
with the `question` it waited on first (counting from 1), `since` and, once it was unblocked,
`until`. They come from the lines co:op adds to the task's `log.md` as it moves the task into and
out of `50_blocked/`, so a task blocked before those lines existed has none. A
task that is not done has `standing`, which
is where `coop tasks` lists it: its `section` (`now`, `stopped`, `needs_you`, `up_next`, or `merge`
for a task its fork's merge stands for), a `reason` such as `working`, `claim_ended`,
`worker_gone`, `usage_limit`, `at_capacity` or `decision_pending`, the `agent` on it, `since` (when that began;
for a stopped task, when its files last changed), `fix` (the commands that move a stopped task on,
in order) and the `failure` a stopped fork loop reported. `coop tasks watch --json` has the same
`standing`. A done task has `closing_commits`: the commits
whose `Coop-Task:` trailer names it, newest first, each with `sha`, `subject`, and the lines
`added` and `removed`. They are read from the newest 300 such commits, for the 50 done tasks
committed last.

When the project is a linked Git worktree, `worktree` has `worktree_of` (the main repository's
folder), `dirty` (it has uncommitted changes or new files) and `unpushed`: the commits, each with
`sha` and `subject`, that its upstream lacks, or without one, the remote's default branch.

Each of `runs` is a box running now: its `id`, `kind` (`local-loop`, `fork-loop`, `interactive`,
`acp`, `review`, `gate` and others), `workspace`, `fork`, `task`, `started_at` and, when the box
runs an agent, who works in it: `agent`, `target` (`agent:model/effort@account`), `stage` (`work`
or `review`, for a loop's box) and `roles`, each with its `name`, `mode` (`consult`, `delegate` or
`native`) and `target`. A loop's box also has the run's `tokens_in` and `tokens_out` over the
stages it finished before this box started, and `reported_cost_usd` once a provider reported a
cost. Before the run's first stage finished they are absent, not zero. `waiting_for_services` is true
while the box waits for another box to finish starting the project's services. A background loop's own
process is listed there too, with `kind` `local-loop` and `role` `detached-worker`.

One `coop acp` process keeps several boxes: the one the editor talks to and a warm one for each
other provider. Each of them has the same `session`, and `label` when the session was started
with `coop acp --label <text>`. Runs of other kinds have neither.

`coop stop <id>` stops one of `runs` by its `id`. Without an `id`, it lists the running boxes with
their kind, role, age, fork and task. The co:op process that runs the box gets SIGTERM,
then SIGKILL if it still runs after 15 seconds; `--kill` sends SIGKILL at once. co:op then removes
the containers and the record a killed process left. Each box of an editor session has its own
process, so stopping one box keeps the session. `--json` prints `id`, `kind`, `role`, `pid`,
`result` (`stopped`, `killed` or `already_gone`) and `containers_removed`.

`loop` is the project's background loop (`coop loop -d`), left out when none has run: `running`,
`pid`, `started_at` and `log`, the file `coop loop logs` prints. Once it ended, `running` is false
and it adds `ended_at`, `exit_code` (as listed in `coop help loop`) and, when it failed or was
refused, `error`, the reason its log ends with.

`saved_work` lists what stopped sessions could not put into the project, each with `checkout` (the
key `coop shell --publish-checkout` takes), `updated_at`, `reason` (left out before the first
attempt) and `tasks`, each with `id`, `queue` when known, and `finished` when the session asked to
complete it. `approval` is true when it waits for `coop approve`. `landed` is true when co:op
added the commits to the project and only a task could not close.

Each run also has `containers`: the containers co:op started for that box, each with `id`, `name`,
`role` (`box`, `service`, `files`, `task-tools`, `gateway` or `ssh`), `published_ports` (as
`host:port->container/protocol`), and `cpu_percent` and `memory_bytes` when the runtime reported
them. `stray_containers` lists the containers co:op started for this project whose box is gone,
each with `id`, `name`, `role`, `published_ports` and its `labels`. A container's role and box come
from co:op's labels, never from its name. One container listing and one reading of resource use
serve every read for a second. Resource use comes from Docker's local socket, two samples 0.2
seconds apart, or from `docker stats` when Docker has no local socket or the socket does not
answer. When the runtime cannot be read, both are null and `problems` says why.

`branch` is the checked-out branch, its `upstream`, and `ahead`: the commits the upstream does not
have, newest first and at most 2000, each with `id`, `subject`, `signed` and `committed_at`. A
commit counts as signed when it carries a signature, as `coop sign` decides. `head` is the full ID
of the commit the branch points at, or of the checked-out commit when no branch is checked out.
`behind` is how many commits the upstream has that the branch lacks, as of the last fetch. `unborn`
is true while the branch has no commit yet, and `head` is then left out.

`box_build` is set when a filtered project needs its image built. `reason` gives the cause.
When `approved` is true, the desktop can run `["coop", "build", "--approved-only"]` in
the project folder. That command rechecks approval against the staged build inputs and
can never grant approval. Otherwise `command` names the explicit build a person can run
(`["coop", "build", "--egress", "filtered"]`). `refused` is true when co:op refused
these exact files, and `reason` then says what to fix first. The field is left out when the image
is built, when the project has no box Dockerfile or its boxes do not use restricted networking,
and when co:op could not look, for example because the container runtime is stopped. co:op only
reads to answer it: it hashes the files a build would read and asks the runtime about two images.

With `--watch`, each line is a whole document, printed when anything in it changed. Every two
seconds it checks the times of the task queue folders, each open task's `task.md`, `decision.md`
and `screenshots/`, each backlog idea's `task.md`, the fork and running-box records, each fork's and the branch's Git log and refs,
`.agent/project.yaml`, the box Dockerfile and the record of its last build, and the project's network, `uses:` and `mcp:` approvals, and reads the project again when one moved. For changes no file time
shows, it also reads the project every 30 seconds while a box runs there, and every five minutes
otherwise. While a box runs and those reads find nothing new, the wait doubles up to two minutes; any change sets it back to 30 seconds.

With `--all-projects`, the document is `version`, `generated_at` and `projects`: the status
document of every project co:op was run in on this computer, the most recently used first. co:op
records a project's folder in its private state when a command works on the project there. A
fork's folder is not recorded, a project whose folder is gone is left out, and `COOP_TASKS` is not
used. With
`--watch` as well, one process follows them all: each line is one project's document, told apart
by its `project` path, printed when that project changed. A project co:op is first run in joins
the watch.

For the route in [path-routed context](#path-routed-context),
`coop context portal/lib/user.ex --json` prints:

```json
{
  "files": [
    {
      "file": "AGENTS.md",
      "reason": "canonical"
    },
    {
      "file": ".agent/kb/portal.md",
      "reason": "route portal/** → portal/lib/user.ex"
    }
  ],
  "scope": [
    "portal/lib/user.ex"
  ]
}
```
