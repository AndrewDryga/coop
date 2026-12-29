<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="brand/assets/coop-lockup.svg">
  <img src="brand/assets/coop-lockup-light.svg" alt="co:op" width="420">
</picture>

Run Claude Code, Codex, Antigravity CLI, Grok or models from OpenRouter in a sandbox that keeps your secret files, SSH keys and other projects out of reach. Then give them a task queue and let them work through it overnight.

[![CI](https://github.com/AndrewDryga/coop/actions/workflows/ci.yml/badge.svg)](https://github.com/AndrewDryga/coop/actions/workflows/ci.yml)
[![Release](https://badgen.net/github/release/AndrewDryga/coop/latest)](https://github.com/AndrewDryga/coop/releases/latest)
[![License](https://img.shields.io/github/license/AndrewDryga/coop)](LICENSE)

</div>

## What is co:op?

We believe AI security should be practical, accessible to everyone and easy to fit into the way
you already work. You should be able to set limits on what an agent can do and check that
they hold, even if you've never written a firewall rule. You can do that locally with co:op, for free.

co:op started as a sandbox. We work with a lot of sensitive infrastructure, and we wanted to
use coding agents without giving them the same access we have. An agent fixing a test in one
repo has no reason to read our SSH keys or poke around in another project. That idea grew
into a workspace for coding agents.

1. The [sandbox](#sandbox) keeps your secret files, SSH keys and other repos out of the agent's reach.
2. The [orchestrator](#orchestrator) lets agents from different providers work through a task queue
   and review each other's work.
3. [Distributed agents](#distributed-agents) let you run jobs across multiple machines from
   one controller.
4. The [Mac app](#agent-workspace-app) lets you plan, delegate and review work without editing
   code by hand.

[Install co:op](#install) · [Quickstart](#quickstart) · [Website](https://coop.dryga.com) · [Documentation](https://coop.dryga.com/docs.html)

### Sandbox

A coding agent needs to edit files and run commands. On your computer, those same permissions let
it read your SSH keys, upload your code or delete the wrong folder, whether by mistake or because
a web page told it to.

co:op runs the agent in a box, a container with a private copy of your project. Your home folder,
SSH keys, cloud logins and other repos stay outside. By default, the box can reach only your AI
provider and the sites you approve. Inside those limits, the agent can work for hours without
stopping to ask you to approve each new command.

<a name="why-a-box"></a>

- A comment hidden in a README can tell your agent to post your SSH key in an issue. In the box
  there is no key to post.
- A package the agent installs can try to send your `.env` to a stranger's server. The box hides
  `.env`, and filtered networking blocks the connection unless you approved that server.

The agent can still change or delete files in the project you give it. For a cleanup or a large
refactor, use a [fork](https://coop.dryga.com/forks.html), so you review the changes before they
reach your checkout.

See [what stays out of the box](#what-stays-out-of-the-box), how
[eBPF and mount protection](https://coop.dryga.com/secrets.html#how-hiding-works) hide files
and [where the limits are](#limitations).

### Orchestrator

We wanted to be able to queue up a few hundred tasks, run a loop in a fork overnight and
review the results in the morning. Here's how the pieces fit together.

- A [task](#a-task-queue-that-works-overnight) keeps the problem, the plan and what counts as
  done in one folder. As the agent works, it leaves notes there so another agent can pick up
  where it left off, even if the original conversation gets cut short or summarized.
- A [loop](https://coop.dryga.com/loop.html) starts a fresh agent for each task. If one task
  needs your input, the loop moves on to the next one. A final review sends unfinished work
  back for another pass.
- A [fork](#forks) is a local Git clone with its own copy of the Git objects that worktrees
  normally share. You can keep working in your checkout while the loop runs in the fork.

With a [preset](#accounts-models-and-presets), you can have one model plan the work, ask a
second for a critique and delegate parts of the implementation to a third, even across
providers. In the morning, you can review the commits alongside the screenshots and other
artifacts each agent saved with its task.

If an account hits a usage limit, the loop tries the next configured account or model. If
they're all at their limits, it waits and retries the same task when one becomes available.

### Distributed agents

If you want to run agents on several machines, co:op gives you the pieces to build your own
platform. We built [Ryker](https://ryker.emisar.dev) on co:op's
[worker API](https://coop.dryga.com/session-api.html). One controller sends jobs to workers
on different hosts and collects the results. Each worker runs the agent in a box. Git
credentials stay on the worker's host, outside the box.

For example, put two workers in the same pool. If one is busy, the other can pick up the
next job if it has the right model account. If both are offline, the job waits.
[Set up a controller and two workers](https://coop.dryga.com/session-api.html#run-your-own-controller).

### Agent workspace app

We built the Mac app for vibe coders who want to work locally without having to edit code
by hand. You can start a loop in a fork, switch models or providers and review the changes
without leaving the app. You can also manage boxes, network access, presets, skills, MCP
servers and SSH keys there.

There's one Super Agent for all your projects and one for each project. Ask the global
Super Agent, “What needs my attention this morning?” It reads the project summaries you
share with it and can offer buttons right in the conversation. Choose **Review** to inspect
a fork or **Hand off** to see the message it drafted for a project's Super Agent. You decide
whether to send it.

The project's Super Agent can read the code and act as your project manager. For example,
ask it to find out why a CSV export failed, write up a task and delegate the fix.

#### A tour of the Mac app

Start with Overview to see which agents are running and what needs your attention.
These screenshots show the Mac app with sample projects. Click any image to see it full size.

[![Overview showing a network approval, a sign-in request, task questions and a fork ready to merge alongside running agents and account limits](.github/assets/overview-d9eed4490b0c.png)](.github/assets/overview-d9eed4490b0c.png)

| [![Task board with the search indexing task open beside its progress, fork and agent conversation](.github/assets/tasks-86ac1b0cc925.png)](.github/assets/tasks-86ac1b0cc925.png) | [![Needs you with an approval, a sign-in request, questions, fork reviews and unsigned commits](.github/assets/needs-you-c86fbe63e49f.png)](.github/assets/needs-you-c86fbe63e49f.png) |
| --- | --- |
| **Tasks** · Check progress and chat with an agent in the task panel. | **Needs you** · Answer questions, approve access and sign commits. |
| [![Tasks open to Screens with before and after images from two completed tasks](.github/assets/screens-cf7328d86d0f.png)](.github/assets/screens-cf7328d86d0f.png) | [![A link preview before and after a change, with differences outlined side by side](.github/assets/compare-2ba54448f23f.png)](.github/assets/compare-2ba54448f23f.png) |
| **Screens** · Review before-and-after screenshots from completed tasks. | **Compare** · Step through the highlighted changes and comment on a detail. |
| [![Fork summary with steps to try the change and three reviewed tasks](.github/assets/fork-257685aec287.png)](.github/assets/fork-257685aec287.png) | [![Three unsigned commits above a Super Agent conversation about which forks can merge](.github/assets/branch-181136bd93d3.png)](.github/assets/branch-181136bd93d3.png) |
| **Review** · Read the agent's summary and check the changes before merging. | **Git** · See which commits are still local, sign them and push when you're ready. |
| [![A preset with a lead agent, three helpers and a fallback model](.github/assets/loadout-1061b2f5514e.png)](.github/assets/loadout-1061b2f5514e.png) | [![Claude and Codex accounts with usage limits and reset times](.github/assets/accounts-fae5bd992f45.png)](.github/assets/accounts-fae5bd992f45.png) |
| **Loadout** · Choose the presets, skills, MCP servers, secrets and SSH keys your agents can use. | **Accounts** · Compare usage limits and reset times for each account. |
| [![Agent boxes, a running dev server and database services grouped by project](.github/assets/boxes-d15b8bf0f1d6.png)](.github/assets/boxes-d15b8bf0f1d6.png) | [![Network map of allowed and blocked connections beside the connection log](.github/assets/network-97323e70ef10.png)](.github/assets/network-97323e70ef10.png) |
| **Boxes** · See how much CPU and memory your agents, Postgres and Redis are using. | **Network** · See which sites each box reached and which the filter blocked. |

To try a change in a running app, open [a development preview](#your-projects-tools-and-services).

## Install

You need Git and a [container runtime](https://coop.dryga.com/install.html#container-runtimes).
Use Docker on macOS or Linux, or Apple Container on a supported Apple silicon Mac.

Choose the [Mac app](#mac-app) or the [command line](#command-line). They share your
projects, accounts and task queues, so you can start a loop in the terminal and review
the result in the app.

### Mac app

On Apple silicon with macOS 13 or later, download the `.dmg` from the
[latest release](https://github.com/AndrewDryga/coop/releases/latest) and drag co:op to
Applications. The app includes the CLI. To use `coop` from a terminal, choose
**Install Command-Line Tool** in the app menu.
The [Mac setup guide](https://coop.dryga.com/install.html#desktop-app-for-macos) also covers Homebrew.

### Command line

```bash
curl -fsSL https://coop.dryga.com/install.sh | sh
```

The script downloads the `coop` binary for your system into `~/.local/bin`. It needs `curl` or
`wget`, `tar`, and `sha256sum` or `shasum`. If it finds Docker or Apple Container, it also builds the box image and runs
`coop doctor` to test the box. If you install the runtime later, run those two steps yourself:

```bash
coop build --egress open && coop doctor
```

`coop` is one static binary. To build it from source, run
`git clone https://github.com/AndrewDryga/coop && cd coop && make install`.

<a name="verifying-a-download"></a>
To check a download yourself, follow [Verifying a download](https://coop.dryga.com/install.html#verifying-a-download).

## Quickstart

[Mac app quickstart](#mac-app-quickstart) · [CLI quickstart](#cli-quickstart)

### Mac app quickstart

1. Choose **Open a project** (⌘O) and select your repo. To explore with sample data first,
   choose **Try a demo project**.
2. Follow the setup prompts to sign in, review the project settings and build the sandbox.
3. Press ⌘J to open the Super Agent. Choose an agent and model above the message box.
4. Ask “How do I run the tests in this project? Show me where you found the command.”

You can keep working in the app. Open **Tasks** to queue work or **Review** to inspect changes.

### CLI quickstart

From the root of a Git repo, sign in once, set up the project and start your agent.

```bash
coop login claude
coop init
coop claude
```

For Codex, use `coop login codex`, `coop init` and `coop codex`. When the agent starts,
ask “How do I run the tests in this project?”

`coop init` adds project settings with filtered networking, a task queue, formatting checks on
commit, and shared instructions and skills for the
[agents you're signed in to](https://coop.dryga.com/agents.html#instructions). That is why you sign
in first.

### How the box handles permissions and edits

Every agent starts with its permission prompts off. That's on purpose: the box limits what the
agent can reach, so you don't have to approve every command.

| Agent | Flag co:op starts it with |
|---|---|
| Claude Code | `--dangerously-skip-permissions` |
| Codex CLI | `--dangerously-bypass-approvals-and-sandbox` |
| Antigravity CLI | `--dangerously-skip-permissions` |
| Grok CLI | `--permission-mode bypassPermissions` |

The agent works in a private folder. Ordinary saves sync both ways, so you see changes in
your editor as the agent works. When the command ends, co:op checks the branch, staged files
and working files before bringing back Git changes. If the agent changes startup
settings, review them with `coop approve` on your computer.
See [your checkout and Git](https://coop.dryga.com/box.html#your-checkout-and-git).

### CLI options

Arguments after `coop claude` go to Claude Code:

```bash
coop claude --continue                # resume its last session
coop claude -p "Fix the failing test" # run one prompt and exit
coop claude -- --help                 # Claude Code's own help
```

co:op handles its own options, such as `--help`, `--peer` and `--egress`, and a leading `help` or
`login`. Put `--` before one of them to pass it to the agent.

Other ways into the box:

```bash
coop codex                                # Codex CLI
coop antigravity                          # Antigravity CLI
coop grok                                 # Grok CLI
coop shell                                # a shell in the box
coop run -- npm test                      # one command in the box
```

For a first run on a test project, follow the walkthrough for
[Claude Code](https://coop.dryga.com/claude-code-sandbox.html) or
[Codex CLI](https://coop.dryga.com/codex-sandbox.html). Each one lets you try the file and network
limits yourself.

## What stays out of the box

With the default settings, here's what stays on your computer and what the agent can use.

- **Personal files.** Your home folder, cloud logins and other repos stay outside the box.
  Each repo has its own agent history and settings.
- **Local settings.** In a Git repo, co:op hides ignored dotfiles and ignored files inside
  dot folders. For example, the agent can edit a tracked `.vscode/settings.json` while an
  ignored `.vscode/tasks.json` stays private.
- **Secret files.** The box can't read `.env`, private keys or files you list in
  `.coopignore`. It can read `.env.example`. Run `coop secrets find` to look for secrets
  pasted into source files.
- **Git and SSH credentials.** Your Git configuration, private keys and SSH agent stay on
  the host. If you approve SSH access, the agent can use the remote account's permissions
  without seeing your key.
- **Provider and MCP credentials.** co:op adds your provider's credentials to requests
  outside the box. With filtered networking, it also keeps MCP bearer tokens configured
  through `bearer_token_env_var` outside the box.
- **Your app's API tokens.** With [`coop secrets add`](https://coop.dryga.com/secrets.html#api-secrets),
  the box gets a fake value. co:op substitutes the real token only for approved requests.
- **Network access.** Filtered networking lets the box reach your provider and approved
  destinations. In the Mac app, open **Network** to see which connections went through
  and which were blocked.

`coop doctor` tests secret hiding, host access, credential isolation and offline networking
against the real box on your computer, and CI runs it on every push. See
[what it checks](https://coop.dryga.com/docs.html#doctor). `coop net setup` checks that your
computer can enforce filtered networking.

## Hand off the work

### A task queue that works overnight

Each task has a folder in `.agent/tasks` with the problem, the plan and what counts as done.
For example, suppose your load balancer needs a way to check that your app is running.

**Mac app** · Open **Tasks → New task**. Ask for a `/health` endpoint that returns
`200` and `{"ok":true}`, with a test for both. Choose **Start** in the Todo column to
work through the queue, or [assign the task to a fork](#forks) first.

**CLI** · Add the same task and check what else is in the queue.

```bash
coop tasks add "Add a /health endpoint" \
  --context "The load balancer needs a cheap liveness check." \
  --acceptance 'GET /health returns 200 with {"ok":true}, and a test covers it.' \
  --approach "Add the route beside the others, then a handler test." \
  --subtask "Route and handler" --subtask "Test"
coop tasks ls --todo --in-progress
```

Run `coop loop claude` to work through eligible tasks in this checkout. To review the work
before it reaches your branch, leave the task in the queue and start the loop in a fork.

See [task queues and loops](https://coop.dryga.com/loop.html).

### Forks

A fork starts from your last commit. Commit the files the agent needs, including project
settings and instructions. If you just ran `coop init`, use `coop init --commit` to review
and commit the setup files. Leave the task queue uncommitted.

**Mac app** · In **Tasks**, switch to **Forks**, choose **New fork** and name it `api`.
Drag the task onto the fork and choose **Start**. When the loop finishes, open **Review**,
select the fork and inspect the commits, changed files and checks before you merge.

**CLI** · Start the loop in an isolated fork. This command can run every eligible task in
the queue. Use `codex` in place of `claude` if that's the agent you signed in to.

```bash
coop fork api claude --isolated --loop -d
```

In the morning, check how the loop ended and review the changes.

```bash
coop fork ls
coop fork logs api
coop fork review api --stat
coop fork review api --gate
```

For the health check, look for both the route and its test. If you set `gate:` in
`.agent/project.yaml`, `--gate` runs that command. Without it, a clean rebase is enough
for the check to pass. When you're ready, run `coop fork merge api`.

See the [overnight walkthrough](https://coop.dryga.com/overnight-guide.html) and
[forks and review](https://coop.dryga.com/forks.html).

### Accounts, models and presets

**Mac app** · Sign in under **Accounts**. You can add OpenRouter there too. Choose an
agent and model above the Super Agent message box, or build a team in **Loadout → Presets**.

**CLI** · Pick the model, reasoning effort and account in the target, as in
`coop claude:opus/xhigh@work`. A loop or an editor session can switch accounts at a usage
limit. An interactive CLI run stays on the account you chose.

To use [OpenRouter](https://coop.dryga.com/agents.html#other-inference-servers), sign in
and list its models. This example runs one through Codex.

```bash
coop login openrouter
coop models openrouter
coop openrouter:gpt-mini-latest
```

You choose OpenRouter explicitly. If the server stops responding, the run stops.

A preset is a team of models in one file: a lead, its fallback models, and the roles it consults
or delegates work to. `coop presets init` writes a starter preset called `frontier` for you to
change, and `coop loop frontier` runs it. For a one-off second opinion from another model, add
`--peer codex` to any run.

`coop usage` shows your account limits and estimates your usage from agent sessions on this
computer. [Provider reports](https://coop.dryga.com/usage-reports.html) show API spend separately.

See [accounts, models and presets](https://coop.dryga.com/agents.html).

## Your project's tools and services

**Mac app** · For a project with a configured preview, choose **Start preview** on
**Overview**, review what will run and choose **Open preview** when it's ready.
In **Boxes**, choose **Start dev server** to run the app. If the project has no dev server,
choose **Start services** to run dependencies such as Postgres and Redis.

**CLI** · Run `coop up --serve` for a project with `serve.command` configured, or `coop up`
for services alone.

The box starts with the agents and a few basic tools. If your repo pins versions in
`.tool-versions`, `coop init` writes an `.agent/Dockerfile` that installs them, and `coop build`
builds the box image from it. For anything else, edit `.agent/Dockerfile` yourself.

Postgres, Redis and anything else in your Compose file run as project services, each in its own
container. With filtered networking, they share a private network with no direct internet access.
`coop down` stops them and keeps their data, and
`coop down --delete-volumes` also deletes their data.

See [files, images and services](https://coop.dryga.com/box.html).

## Editors, MCP and your own platform

- Editors: use the agent in the box from Zed, or any editor that supports ACP. Editor sessions
  can switch accounts at a usage limit unless pinned to one account.
- MCP servers: add them in **Loadout → MCP servers** or configure them once outside your
  repo. co:op makes them available to every agent that supports MCP.
- Your own platform: run co:op as a worker that takes jobs from your controller. Your Git
  credentials stay on the worker's host, outside the box.

See [editors and MCP](https://coop.dryga.com/integrations.html) and
[the worker API](https://coop.dryga.com/session-api.html).

## Evaluations

Evaluations compare models, presets or loop settings on the same tasks. A separate verifier grades
each result, so the model never grades its own work. Start with a dry run, which starts no
container and spends nothing:

```bash
coop eval run core codex --timeout 35m --dry-run
```

To compare agents on your own code,
[turn a bug you've fixed into a repeatable test](https://coop.dryga.com/evals.html#try-a-bug-from-your-own-project).

## Updating

In the Mac app, choose **co:op → Check for Updates…**.

From the CLI, `coop update` installs the newest co:op release, then rebuilds the box image for this project's
network mode.

## Agent skill

To teach your agent to set up co:op, run commands in the box, delegate work to forks and manage
task queues, install the co:op skill:

```bash
npx skills add AndrewDryga/coop --skill coop
```

This installs only the [skill](skills/coop/SKILL.md). Install the `coop` CLI and a
[container runtime](https://coop.dryga.com/install.html#container-runtimes) separately.

For a one-time setup, choose **Copy a setup prompt for your agent** in the Mac app
before you commit the setup files.
It includes the [setup guide](skills/coop/references/setup.md) and your choices.
You can paste it into a coding agent without installing the skill.

## Limitations

- The agent can change or delete working files, including uncommitted edits. Your editor
  may load changes to tracked settings before you've reviewed them. An
  [isolated fork](https://coop.dryga.com/forks.html#isolated-write-forks) keeps your checkout
  and later commits out of reach. The agent can still read the history copied into the fork,
  including secrets committed there.
- A key pasted into an ordinary source file stays readable.
- Whatever the agent can read can go to your AI provider and to any domain you approve.
- A compromised agent can keep using the account it runs on, which costs you subscription limits
  or API charges. A hook it adds to its own settings runs again in later boxes for the same
  repository.
- Filtered networking reaches IPv4 addresses only.
- On a shared mount, a new secret file can stay readable until the box restarts.
  [eBPF protection](https://coop.dryga.com/secrets.html#how-hiding-works) hides a new file at once
  when it matches the built-in list, such as `.env` or `*.pem`.
- co:op relies on your container runtime for isolation, so it can't protect you from a bug in that
  runtime or the kernel.

## Documentation

[The docs](https://coop.dryga.com/docs.html) have a menu and search:

- Get started: [overview](https://coop.dryga.com/docs.html), [install](https://coop.dryga.com/install.html),
  [first sandbox run](https://coop.dryga.com/sandbox-guide.html) and
  [first overnight run](https://coop.dryga.com/overnight-guide.html).
- Sandbox: [files, images and services](https://coop.dryga.com/box.html),
  [secrets](https://coop.dryga.com/secrets.html) and
  [networking](https://coop.dryga.com/networking.html).
- Agents: [accounts, models and presets](https://coop.dryga.com/agents.html),
  [editors and MCP](https://coop.dryga.com/integrations.html) and
  [usage and billing](https://coop.dryga.com/usage-reports.html).
- Hand off work: [task queues and loops](https://coop.dryga.com/loop.html),
  [forks and review](https://coop.dryga.com/forks.html) and
  [evaluations](https://coop.dryga.com/evals.html).
- Reference: [commands](https://coop.dryga.com/cli.html),
  [configuration](https://coop.dryga.com/configuration.html),
  [the worker API](https://coop.dryga.com/session-api.html) and
  [upgrading](https://coop.dryga.com/migrating.html).
- What changed: [the changelog](CHANGELOG.md).
- The background, in two write-ups:
  [Running an AI coding agent you can't trust](https://dryga.com/blog/untrusted-ai-coding-agent/)
  (the sandbox) and [One brain, two agents](https://dryga.com/blog/os-for-coding-agents/) (the
  task queue and the loop that runs it unattended).

## Build and test

`make install` builds `coop` into `~/.local/bin`, and `make check` runs nearly every check CI runs.
[CONTRIBUTING.md](CONTRIBUTING.md) covers the source layout, the test layers and the one CI pass
that `make check` leaves out.

## License

MIT. See [LICENSE](LICENSE).
