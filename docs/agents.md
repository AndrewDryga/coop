# Agents, accounts and presets

co:op runs four coding agents: Claude Code, Codex CLI, Antigravity CLI and Grok CLI. This page is the
reference for their sign-in, accounts, models, peers, presets and instructions.

A **target** is the agent with its model, reasoning effort, fast mode and account, written like
`claude:opus/xhigh@work`. Everything after the agent is optional:

| Part | Example | What it sets |
| --- | --- | --- |
| `<agent>` | `claude` | the agent: `claude`, `codex`, `antigravity` or `grok` |
| `:<model>` | `:opus` | the [model](#picking-models) |
| `/<effort>` | `/xhigh` | the [reasoning effort](#reasoning-effort) |
| `+fast` | `+fast` | the provider's [fast mode](#fast-mode) |
| `@<account>` | `@work` | the [account](#several-accounts-and-failover) |

For short introductions, see
[credentials](https://coop.dryga.com/docs.html#credentials),
[models](https://coop.dryga.com/docs.html#models),
[second opinions](https://coop.dryga.com/docs.html#peers) and
[presets](https://coop.dryga.com/docs.html#presets).

## Where agent settings live

An agent keeps its conversation history, saved sessions, settings and indexes in a home folder,
like `~/.claude`. co:op keeps a copy of that folder for each repository and account, and mounts
it in the box at the same path. This page calls the copy a provider folder.

| Provider | Home in the box | Settings inside that home |
| --- | --- | --- |
| Claude | `~/.claude` | `settings.json` |
| Codex | `~/.codex` | `config.toml` |
| Antigravity | `~/.gemini` | `antigravity-cli/settings.json` |
| Grok | `~/.grok` | `config.toml` |

On the host, the folders are under `~/.config/coop/agents/<agent>/`:

| Path | What it holds |
| --- | --- |
| `credentials/<account>/` | the account's credentials and sign-in records, kept only on the host |
| `native-homes/<account>/<repository-key>/home/` | the provider folder for this repository and account |
| `acp-homes/<repository-key>/home/` | one repository's editor-session files, kept when you switch accounts |
| `profiles/<account>/` | logins saved by co:op before v11. co:op still reads the account labels and each account's sign-in marker from it, so keep it. No box mounts it, and only removing the account deletes it |

co:op writes its defaults into a new provider folder once and doesn't overwrite your later
changes. An ordinary fork shares its parent repository's provider folders.
[Isolated forks](forks.md#isolated-write-forks) get their own folders and keep their conversations
when you reopen them. Unrelated repositories never share a folder.

When a repository's folder is deleted, co:op removes its provider folders, with their conversation
history, once the folder has been missing and the provider folders unused for 30 days. The
editor-session links for that repository go with the last of them. A repository on a disk that
isn't attached keeps its folders, and so does one a running box still uses. Provider folders
belong to one machine: if you sync `~/.config/coop`, keep `native-homes/` and `acp-homes/` out of
the sync, as [Configuration](configuration.md) describes.

Antigravity writes an editor session to `acp-homes/<repository-key>/home/` once a turn finishes, so
a finished turn can be reopened after the box stops or the editor restarts. A session that was
closed during its first turn may have nothing saved. co:op then starts a new session, and the
desktop app sends the conversation so far with your next message.

### Personal agent settings

To change your personal Codex or Grok settings, edit `config.toml` in the provider folder on
this computer and run `coop approve` in the project. The desktop app offers the same
review. Settings can start commands or MCP servers. Check the file at the path shown
before applying it. The review says what kinds of settings the file holds, such as MCP servers
or hooks. It leaves out values because they can contain credentials; **Read** in the desktop
app opens the whole file. A new empty file is not part of the review.

Each session starts with the last settings you accepted, plus co:op's managed defaults
and the project's approved MCP configuration. On upgrade, review existing custom
settings once. Declining keeps the original on disk. Changing the file during review
requires a new answer. Native accounts have separate settings. Editor sessions keep
their settings when you switch accounts.

Claude can save personal `settings.json` changes in its own session. Run `coop approve`
afterward to use them again. A project that supplies `.agent/claude/settings.json`
without `.claude/settings.json` uses the project copy instead. Shared MCP servers
do not replace your personal settings.

Claude keeps conversation history, prompt recall and undo data across sessions.
co:op restores display preferences such as theme and editor mode and sets up the
current account and working folder each time. Review plugins separately. Check the
whole folder at the path shown, including any marketplace and installed commands.
Approving the folder lets later sessions reuse those files, including offline.
Changes to the plugin folder need a new review.

Grok can also save its settings in a box when there are no shared or project MCP
servers or task tools. The box uses its own copy. Once it stops, run `coop approve`
to keep the changes for future sessions. You can resume the conversation immediately.
When co:op supplies MCP servers, the merged file stays read-only. To change accounts,
use `coop login grok`.

Each Antigravity session gets a fresh `.gemini` folder. Your conversations, plans
and annotations stay available. Review changes to `antigravity-cli/settings.json`
with `coop approve` after the session ends. co:op sets up your current workspace
and account automatically. Those steps need no separate approval.

Antigravity also gets a private copy of its `config/` folder. You can save a personal
`mcp_config.json` there when co:op supplies no MCP servers. Review the configuration
and its helper files together with `coop approve`. The review lists changes to
`config/agents/` separately. Your conversation history stays available throughout.

### Personal roles and skills

Use `coop approve` in the project to review changes to personal roles and skills
that an agent loads from its home. The same review covers Codex and Claude rules
and Claude commands and hooks. Rules can change the instructions an agent follows or which
commands it can run without asking. Review the hooks folder as a whole because a hook can
run other files in it. If the project has `.agent/claude/hooks/` and no `.claude/hooks/`,
co:op uses the project fallback in place of personal hooks. The desktop approval panel shows the same files.

A native session uses
the files you accepted for that project, provider and account. Editor sessions keep their own
settings across account switches.

Each box can edit a private copy. When it exits, co:op saves the changes for review. A new
session starts with the last version you accepted. If two boxes change the same definition,
accepting one leaves the other for review as a conflict. Generated roles from a preset take
precedence and their folder remains read-only. Project roles in the checkout stay live.

If co:op stops before it can save a draft, cleanup keeps the unfinished copy in a
`personal-recovery-*` folder in co:op's private run files or network state. You can
inspect the files there. A new session won't load them automatically.

A skill and its scripts go together. If a file cannot be reviewed in full, co:op leaves
the whole skill out. Other skills can still be accepted. The review includes changes to
whether a script can run. Codex installs its bundled skills in a fresh `.system` folder
and those files never enter the review. When co:op already supplies a copy of shared
project skills at the same location, that copy keeps precedence.

On upgrade, co:op leaves existing personal files in place and shows them for review.
Declining a version keeps the file and leaves the last accepted definition in use. If the
project also has pending changes to host files, co:op shows those first. Reopen the review
to see the next group. Review each group separately. Approving network access never approves
personal files.

### Resume a session

When an interactive agent exits, co:op prints the command that continues its session:

```text
Resume this session with co:op:
  coop claude@work --resume 6f1d2b3c-4a5e-4f60-8a7b-9c0d1e2f3a4b
```

Run it from the same checkout. It starts the agent in the box with the same history and account.
Each agent's command has this form:

```bash
coop claude@work --resume <id>
coop codex@work resume <id>
coop antigravity@work --conversation <id>
coop grok@work --resume <id>
```

The agent may also print resume instructions for its own CLI. co:op prints its command only when
exactly one saved session was created or updated during the run. Switching conversations in the
agent, or running another box on the same repository and account, can change several sessions.

## What each run can see

A box gets provider folders only for the agents its run uses:

| Run | Provider folders in the box |
| --- | --- |
| an agent, like `coop claude` | one for the lead (the agent you started), each peer you add with `--peer`, and each provider of a preset's consult and delegate roles |
| `coop login` | one for that provider, with no project mounted |
| `coop shell`, `coop run` and maintenance boxes | none |

API keys and OAuth access and refresh tokens stay outside every box that runs an agent. Each run
has a broker that adds the credentials to requests sent to the selected providers, and the host
renews expiring credentials without stopping the run.

[Codex helpers](#fallback-ladders) in a preset can use different accounts. All agents in the
box can use the accounts you selected for the run. Run agents that shouldn't share access
in separate boxes.

### Blast radius

A compromised agent can read and change the history and settings in its provider folders, and it
can use the selected accounts through the run's broker. A hook it adds to those settings runs
again in later boxes for the same repository and account. A separate folder for each repository
doesn't protect that folder from the agent or limit what the agent spends with the provider.

The agent can't reach another repository's provider folders. With open networking it can still
send data to any destination. Filtered networking limits the destinations, and `--egress offline`
or `COOP_EGRESS=offline` turns networking off. An offline run gets no provider credentials.

Sign in and remove accounts on the host, with `coop login` and
`coop credentials <agent> <account> rm`. Don't run a provider's own login or logout command in a
box. If the authentication files in a provider folder don't match the account co:op selected,
co:op refuses the next launch and keeps the files so you can recover them. The error shows the
provider folder and, labeled `recovery custody`, the folder that holds it. To recover:

1. Stop the sessions that use that provider folder.
2. Back up the whole recovery custody folder, including `home/`, `owner.json` and the auth and
   import receipts.
3. If you signed in inside the box, sign in on the host instead, with `coop login`.
4. Restore the authentication files from a known-good backup, or move the whole recovery custody
   folder aside to start fresh. If you move only `home/`, the ownership receipts stay behind and
   co:op refuses to start.

Keep the backup. A fresh provider folder doesn't recover the history in the old one.

## Authentication

### Sign in

Sign in on the host with `coop login`. co:op keeps the credentials in storage on the host only.
Each agent signs in its own way:

| Command | How you sign in |
| --- | --- |
| `coop login claude` | Claude's interactive login |
| `coop login codex` | a device code, because the box has no browser for an OAuth redirect |
| `coop login antigravity` | Antigravity's own Google sign-in: open the link it prints, approve, and paste the code back |
| `coop login grok` | a device code, like Codex |

`coop claude login` does the same as `coop login claude`, and `coop claude@work login` signs in
to the `work` account.

### API keys

Instead of signing in, you can give Claude, Codex or Antigravity an API key. A key works with open
and filtered networking. Put it in the shared env file:

```bash
install -d -m 700 ~/.config/coop/agents
touch ~/.config/coop/agents/env
chmod 600 ~/.config/coop/agents/env
echo 'ANTHROPIC_API_KEY=sk-…' >> ~/.config/coop/agents/env
echo 'OPENAI_API_KEY=sk-…'    >> ~/.config/coop/agents/env
echo 'GEMINI_API_KEY=AIza…'   >> ~/.config/coop/agents/env
```

co:op lets only your user access the credential folder (`0700`) and its secret files (`0600`).

| Provider | Supported key | Refused alternatives |
| --- | --- | --- |
| Claude | `ANTHROPIC_API_KEY` | `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN` |
| Codex | `OPENAI_API_KEY` | `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` |
| Antigravity | `GEMINI_API_KEY` | none |
| Grok | none | `XAI_API_KEY` |

Antigravity reads only `GEMINI_API_KEY`. co:op treats `GOOGLE_API_KEY` as an ordinary variable and
passes it to every box, so keep it out of the env file. Vertex AI and Gemini Enterprise accounts
aren't supported.

A key is its provider's default account. `coop credentials <agent> default rm` removes that account
and deletes the provider's key lines from the env file. Add a key line again to use a key later.

Subscription and OAuth accounts use the same broker as API keys, in loops, peers, presets, editor
sessions and remote sessions. You can switch between API-key and subscription accounts across
runs, and neither account's credentials enter the box.

On Apple Container, the broker runs on your Mac. On Docker, it uses a private network namespace.
A provider session can't use host networking or join another container's network.
co:op also refuses custom provider base URLs and credential types it doesn't support. See
[provider networking](networking.md#provider-credentials-stay-outside-the-box).

### Other inference servers

co:op can also run on [OpenRouter](https://openrouter.ai) or on a server you run that speaks the
OpenAI Responses API, such as Ollama, LM Studio or vLLM. Sign in to the server once:

```bash
coop login openrouter                        # OpenRouter: asks for your key
coop login local                             # a server on this computer
coop login lab https://llm.example.com/v1    # your own HTTPS server, under a name you choose
coop login local --model coder=qwen3-coder:30b
```

A server is then named like an agent, with one of its models:

```bash
coop openrouter:gpt-mini-latest
coop loop lab:coder
coop models openrouter
```

The program in the box is Codex, so a server takes the same options as `codex`. Each model has
its own reasoning effort levels. In an editor session, a model that does not take the target's
level keeps its own, and the session says which level it runs at. In a terminal and in a loop, the
server gets the level exactly as you wrote it, and it decides what to do with one the model lacks.

co:op asks the server for its models and gives each a short alias. `--model <alias>=<id>` names
the models yourself; repeat it for several. A server holds up to 1024 models. Without `--model`
OpenRouter gets every model it lists, each under the last part of its ID: `gpt-mini-latest` for
`~openai/gpt-mini-latest`.

| Server | Address | Key |
| --- | --- | --- |
| `openrouter` | fixed: `https://openrouter.ai/api/v1` | required, billed by OpenRouter |
| `local` | exactly `http://127.0.0.1:11434/v1` | none |
| a name you choose | `https://<domain>/v1` on port 443 | asked for; an empty answer saves none |

A second OpenRouter key is an account of it: `coop login openrouter@work`, then
`coop openrouter:<model>@work`. A server of your own has one key. Its name is lowercase letters,
digits, `.`, `_` and `-`, and can't be an agent, a command, a preset or `openrouter`.

The key is typed at a prompt and saved with the server on your computer. The box gets no key and
no access to your computer: a broker outside the box sends only the server's Responses request
(`POST /v1/responses`, or `POST /api/v1/responses` for OpenRouter), only for the server's models,
and adds the key itself. A request for another model or another path is refused.

`coop usage` shows what an OpenRouter account has left: the account's credit, and the key's own
limit when it has one. co:op reads both from OpenRouter on your computer with the saved key. A key
the account's owner did not make is refused the account's credit and shows only its own limit.
Other ports and plain HTTP to another computer aren't supported.

A server is never used unless a target names it: no agent's runs switch to it, and a run on it
never switches to another account. When the server doesn't answer, the run stops with that error.
It never falls back to a hosted model.

Codex's web search is off on a server. With filtered networking, your own HTTPS server must have a
public address. Run `coop login` again with the same name to change its key or models, and with an
address to change where it is. `coop credentials` lists the servers; remove one with
`coop credentials codex <name> rm`.

### The env file

`~/.config/coop/agents/env` holds API keys and other variables for every box:

```bash
# ~/.config/coop/agents/env
ANTHROPIC_API_KEY=sk-…
OPENAI_API_KEY
DATABASE_URL=postgres://db:5432/shop
```

`KEY=value` sets a value. A bare `KEY`, like `OPENAI_API_KEY` here, copies the value from the
environment co:op runs in, and co:op skips it when that variable is unset. When a variable
appears more than once, the last line that set a value wins.

A key in this file becomes that provider's default account in `coop credentials`. Other accounts
need their own sign-in, like `coop login claude@work`. When a run uses a signed-in account, even
as the default, co:op leaves that provider's key variables out of the run, so they can't override
the account you selected.

Every box gets the variables that aren't provider credentials, such as `DATABASE_URL`. To give
your app an API token that never enters the box, use [API secrets](secrets.md#api-secrets).

### What the box receives

The box receives the public authentication values the provider's client needs, and a private
connection to the run's broker. Before launch, co:op removes reusable provider keys and tokens
from the user and project environment. co:op refuses a provider credential passed to the box with
`-e`, for example in `COOP_RUN_ARGS`, because the box could read it. A sign-in box gets none of
the API keys in the env file or the accounts saved on the host.

### First run

After you sign in, an agent starts without setup prompts. co:op answers them in the box:

| Agent | Prompts co:op answers |
| --- | --- |
| Claude | the theme, and the folder-trust and bypass warnings |
| Codex | "trust this directory?" |
| Antigravity | the color scheme, the terms of service and folder trust |
| Grok | folder trust |

co:op marks the mounted repository as trusted because the box limits what the agent can reach.
For Antigravity it keeps agy's default color scheme and accepts the terms. agy stores the
data-use choice from its terms screen in your Google account, and co:op leaves that setting
unchanged.

## Several accounts and failover

When an account reaches its usage limit, a loop or an editor session switches to the next account
you signed in to. A plain interactive run doesn't switch. Label each account when you sign in,
like `work` or `personal`:

```bash
coop login claude@work
coop login claude@personal
coop login codex@work
```

`coop credentials` lists each agent's accounts and its default, and says when an account needs a
new sign-in:

```text
Accounts available to co:op

Antigravity
  No accounts. Sign in: coop login antigravity

Claude
  work       refreshed 2 hours ago  default
  personal   refreshed 3 days ago

Codex
  work       refreshed yesterday    default

Grok
  No accounts. Sign in: coop login grok
```

`coop usage` shows each account's limits and a [30-day API estimate](usage-reports.md):

```bash
coop usage               # every account
coop usage codex@work    # one account, with its history and prices
```

### Accounts selected by a project

When a project preset or loop stage names an account other than your default, run
`coop approve` or open the project access panel. You can see which setting wants to
use which account, such as `loop signoff` and `codex@work`. Declining leaves your
other presets and direct launches available. Reopen an editor session after approval
to refresh its preset menu.

Approval follows that setting, provider and account name in this checkout. Editing a
model or temporarily removing and restoring the same selection keeps the approval.
Approving a new set replaces the old one. A new fork takes an independent copy.
Choosing an account yourself, using a global preset directly and automatic failover
need no extra approval.

### Failover

When a loop, including a fork's loop, reaches a rate or usage limit, it switches to the next
target and waits only when every target is at its limit. An [editor session](integrations.md)
also switches, sends your prompt again and updates its Account menu. When every account is
limited, the session waits for the first reset. A session on an account you chose, with
`@account` or in the menu, never switches and waits for that account's reset.

The targets set the order, so there is no account pool to configure:

- `coop loop claude` uses Claude's default model on every signed-in account, the default first.
- A target without `@account`, like `claude:opus`, also uses every signed-in account.
- A target with `@account`, like `claude:opus@work`, uses only that account.
- [Another inference server](#other-inference-servers) is used only when a target names it.

co:op tracks limits for each model and account pair, so `claude:opus@personal` stays usable while
`claude:opus@work` waits for its reset.

To fall back to another model or provider, list the targets in a preset's lead `agent:`, in the
order to try them. co:op's messages call this list a ladder. For example, run
`coop presets init my-ladder`, then edit that preset's lead:

```yaml
# .agent/presets/my-ladder/preset.yaml (lead excerpt)
lead:
  # Opus on all accounts, then Fable on work.
  agent: [claude:claude-opus-5-6, claude:claude-fable-5-2@work]
```

```bash
coop loop my-ladder            # tries that list in order
coop loop claude:opus@work     # one target, no preset
```

No work is lost in a switch: each loop iteration is a new run, and the progress is in the task
queue and Git.

### Choose the default account

A plain `coop claude` runs on the default account, and a loop tries it first. The first account
you sign in to becomes the default, whatever its label. co:op says so when that sign-in finishes:

```text
✓ Signed in to Claude as work
✓ Claude will use work by default

Start Claude:
  coop claude
```

To change the default, run `coop credentials <agent> <account> default`. To make `coop claude`
run on the personal account:

```bash
coop credentials claude personal default
```

To remove an account, run `coop credentials <agent> <account> rm`. This also deletes the
account's saved history for every repository. Editor-session history is kept. co:op asks you to
confirm first, and `--yes` skips the question:

```bash
coop credentials claude personal rm
```

To remove the default account, choose another default first, unless it is the last one.

## Picking models

To choose the model for a run, put it in the target after a colon. This works for interactive
runs, loops, forks and editor sessions:

```bash
coop claude:opus                  # an interactive run on Opus
coop claude:fable --peer codex    # Fable for the lead, not the peer
coop loop claude:haiku            # a loop on a cheaper model
coop fork risky claude:opus       # a fork on Opus
coop acp claude:sonnet            # an editor session on Sonnet
```

`coop models` lists each agent's models, and the default `COOP_<AGENT>_MODEL` sets, if any. With
`COOP_CLAUDE_MODEL=fable`, `coop models claude` prints:

```text
Claude
  opus[1m] · fable · sonnet · haiku
  Default for Claude runs: fable

Start Claude with a model
  → coop claude:fable

Set models for presets and loops
  → coop help models
```

A target can also set the reasoning effort, and a preset takes the target's place:

```bash
coop claude:opus/xhigh    # Opus at extra-high reasoning effort
coop frontier             # the frontier preset's lead and roles
```

### Set a default model

[`COOP_<AGENT>_MODEL`](configuration.md#environment-variables) sets an agent's default model, in
your shell or in `coop.conf`:

```bash
# ~/.config/coop/coop.conf
COOP_CLAUDE_MODEL=fable
COOP_CODEX_MODEL=gpt-6-astra/high
```

To reuse a lead model with its roles, save them in a [preset](#presets). The account never sets
the model.

In a loop, [`.agent/loop.yaml`](loop.md) sets the model for each step: `work.agent` for the tasks
and `signoff.agent` for the final review, which can use a stronger model:

```yaml
# .agent/loop.yaml
work:
  agent: [claude:sonnet/low]
signoff:
  agent: [claude:opus/xhigh]
```

A fork takes its target or preset on its command: `coop fork <name> <target|preset> --loop`.

If several settings choose a model, the most specific wins:

1. the target's `:model`
2. the active entry of the preset's fallback list
3. `COOP_<AGENT>_MODEL`
4. a model set in `COOP_<AGENT>_CMD`
5. the agent CLI's own default

### Reasoning effort

Reasoning effort goes after a slash, following the model or the agent:

```bash
coop codex:gpt-6-astra/high    # GPT-6 Astra at high effort
coop codex/high                # the default model at high effort
coop loop claude:opus/low      # a loop on Opus at low effort
```

The levels are `low`, `medium`, `high`, `xhigh` and `max`, and each provider supports its own
subset.

co:op checks the level before starting where the agent would otherwise ignore it: Claude takes
only these five. Antigravity, Codex and Grok get the level as you wrote it. Antigravity itself
refuses a level that its model family lacks, before it sends a request.

| Agent | Where the level goes |
| --- | --- |
| Claude | `--effort` (`low` to `max` only) |
| Codex | `model_reasoning_effort` |
| Grok | `--reasoning-effort` |
| Antigravity | `--effort` |

Haiku 4.5 has no reasoning-effort setting, so co:op refuses an effort on it before starting. Run
it without an effort, or choose another model. The `claude:haiku` alias is Haiku 5.5, which takes
an effort like the other current models.

Effort follows the same priority order as the model, and you set both in the same places: a
target, `COOP_<AGENT>_MODEL` and a loop.yaml step's `agent:` all accept `model[/effort]`. The
[`loop.yaml` above](#set-a-default-model) runs the final review at `xhigh` while the work step
stays at `low`.

### Fast mode

Add `+fast` after the model and effort to run a target in its provider's fast mode:

```bash
coop codex:gpt-6.2-sol+fast
coop claude:opus/high+fast@work
```

Fast mode answers about twice as fast and costs more. Codex's Fast tier uses more of the plan's
allowance, and Claude's fast mode is billed at a higher rate.

| Agent | How co:op turns it on |
| --- | --- |
| Codex | `service_tier = "priority"` at the top of the box's generated `config.toml` |
| Claude | `--settings {"fastMode":true}` on the CLI, and the adapter's `fast` option in an editor or job |

Only Codex and Claude have a fast mode, and co:op refuses `+fast` for any other agent. Not every
model has one. A Claude model without it runs at standard speed, and Codex uses the tier only for
a model whose catalog lists it. A box gets Codex's `config.toml` once, so a fallback list that
moves from a `+fast` Codex target to one without it keeps the fast tier.

### Which model runs

A peer's model follows the same priority order, and a peer whose target has no model uses its
agent's default. `coop loop` shows the model the agent reports at the start of each iteration.

Model IDs change, so co:op passes the ID to the agent's CLI without checking it against the
`coop models` list, and a typo gets the CLI's own error. co:op refreshes that list with the
agent's default account. If that account needs a sign-in, co:op uses the next signed-in account
in failover order and says which one.

## Second opinions

A peer is a second agent that the lead can ask for a read-only opinion on a difficult or risky
decision. The lead decides whether to ask and how to use the answer, and only the lead changes
files. `--peer` needs no setup and uses the same `coop-consult` as a preset's
[consult role](#presets). Add it to interactive runs, loops, fork loops and editor sessions:

```bash
coop codex --peer claude --peer antigravity
coop loop claude --peer codex --peer antigravity
coop acp claude --peer codex
```

Repeat `--peer <target>` for each peer. Any of the four agents can be the lead or a peer, and the
lead can ask several peers in parallel.

A peer's target can set a model and effort but not an account.
A peer of the lead's provider runs on the lead's account. Any other peer runs
on its provider's default account:

```bash
coop claude@work --peer claude:haiku   # Haiku, on the work account
coop claude@work --peer codex/high     # on Codex's default account
```

A run has only the peers you add. co:op mounts each peer's provider folder writable, and the
run's broker authenticates the peer's requests.

Only the lead gets the instructions for consulting, so a peer doesn't consult other peers. Each
consultation is another read-only model run, so count that usage when you choose how many peers
to add.

### Inside the box

The lead calls `coop-consult` with a peer's agent or a preset's consult role:

```bash
coop-consult claude --fresh "<prompt>"      # new read-only session
coop-consult claude --continue "<prompt>"   # send only what changed
coop-consult critic --fresh "<prompt>"      # a consult role
```

Several roles can use the same provider, each with its own model and prompt. A peer sees none of
the lead's conversation, so the lead writes a self-contained prompt and doesn't forward your
message word for word. Without a prompt argument, `coop-consult` reads the prompt from stdin.

### Continuity and fallback

`--fresh` starts a new consultation, and `--continue` follows up on the last one with that peer
or role. `coop-consult` keeps the session IDs. When the peer's session can't be resumed, co:op
starts a new one from the transcript it saved, so the lead still sends only what changed. With no
saved transcript, the first line of output tells the lead to send the full context again. co:op
can continue a session only after it returned a usable reply.

If resuming fails, co:op reports the failure, discards the session ID and doesn't retry that
target. The next `--continue` starts a new session from the last complete transcript.

A consult role moves to its next fallback target after:

- a confirmed rate limit
- a permanent failure: the target can't start, has an option or model its CLI rejects, or can't
  sign in. Inside `coop loop`, co:op then skips that target for the rest of the run.
- an ordinary failure that repeats on one retry
- a prompt larger than that target takes

A timeout or output over a limit ends the call with an error, and co:op makes no paid attempt on
another target. A follow-up uses the target that last succeeded.

### Limits

co:op prints the provider's stderr as diagnostics and never treats it as the peer's answer.

| What | Cap |
| --- | --- |
| Provider reply and diagnostic streams | unlimited by default. `COOP_CONSULT_STREAM_LIMIT` in `agents/env` sets a limit in bytes |
| Consult time | unlimited by default. `COOP_CONSULT_TIMEOUT` sets a limit in whole seconds, up to `86400` |
| stdin | 512 KiB |
| Constructed prompts | 512 KiB, or 180 KiB for Antigravity, whose CLI cuts a longer one |
| Saved transcripts | 512 KiB |

Grok's CLI shows its model only the start and end of a prompt of about 100 KB or more, with the path
of the whole prompt and the lines to read from it.

co:op discards a reply that exceeds the stream limit. If a complete reply is too large for the
saved transcript, co:op returns it but can't resume that conversation, so use `--fresh` for the
next call.

Consultations with one peer or role run one at a time, and a second call waits for the first. A
custom image without `flock` uses a `mkdir` lock instead. If a consultation is killed while it
holds that lock, later calls can't run until the lock directory is removed.

### Token usage in loops

Inside `coop loop`, co:op records consultation usage in the run's private, Git-ignored
`.agent/runs/<run>.peers.jsonl`. Each successful consultation adds at most one row with the token
counts and cost the provider reported. Every consultation also adds one status row with its
outcome, and later calls in the run read these rows to skip a target that failed permanently. A
failed call's status row keeps the reason: the last line of the provider's output or stderr, up
to 300 bytes. If the box can't write that file, the first consultation prints why its usage
wasn't recorded, and the reply is unaffected.

## The orchestrator pattern

In the orchestrator pattern, your strongest model leads: it plans the work, splits it into tasks
and combines the results. Subagents on cheaper models do the routine implementation, and peers
from other providers give independent opinions:

```bash
coop claude:claude-fable-5-2 --peer codex --peer antigravity
```

Define the subagents in `.claude/agents/`, with a larger model for reasoning and a cheaper one
for routine implementation. These are Claude Code's own subagents: the lead chooses one from its
description, and each turn is billed at the subagent's model. `coop init` creates none, so write
your own or use a [preset](#presets), which generates a `coop-<role>` subagent in the box and
starts the whole setup with one command, like `coop frontier` or `coop loop frontier`.

The lead asks a peer through `coop-consult <peer>`. That needs no vendor plugin, keeps one writer
in each working tree and limits provider access to the accounts selected for the run.

For a high-stakes decision, we recommend telling the lead to ask a subagent and a peer the same
question in parallel, and to compare the answers only after both finish.

The same setup runs unattended in a loop, or in a fork's loop. Each iteration gets the repo's
subagents and the peers:

```bash
coop loop claude:claude-fable-5-2 --peer codex --peer antigravity
coop fork api claude --loop --peer codex --peer antigravity
```

## Presets

A preset saves a team of models in one file, `.agent/presets/<name>/preset.yaml`: the lead, its
fallback targets and the roles the lead can call. Each role has a mode that sets how the lead
uses it:

| Mode | What the role is |
| --- | --- |
| `native` | a subagent running inside the lead's own session |
| `consult` | a read-only peer the lead asks with `coop-consult` |
| `delegate` | a worker that can edit files, called with `coop-delegate` |

For example:

```yaml
lead:
  # One target, or fallbacks tried in order, from any providers.
  agent: [claude:claude-opus-5-6/xhigh, codex:gpt-6-astra/xhigh]
  prompt: roles/lead.md       # optional Markdown for the lead

roles:
  thinker:                    # reasoning and review, read-only
    mode: consult             # native needs every lead on claude
    agent: claude:claude-fable-5-2/max
    when: [architecture, debugging, code-review, before-commit]
    prompt: roles/thinker.md  # put before every question

  critic:                     # another provider's review, read-only
    mode: consult
    agent: [codex:gpt-6-astra/xhigh, grok:grok-4.5/high]
    when: [plan-review, security, tradeoffs]

  fast:                       # routine edits on a cheaper model
    mode: delegate
    agent: [antigravity:gemini-4-hydrogen, codex:gpt-6-luna]
    when: [boilerplate, bulk-edits, test-scaffolding, repo-survey]
    commit: never             # the lead checks and commits
    concurrent: never         # delegates run one at a time
```

In the desktop app, open **Loadout → Presets** to add or edit presets.

### Run a preset

`coop presets init` creates the starter preset, `frontier`, and its prompt files:

```text
✓ Created preset "frontier"

Edit the preset template: .agent/presets/frontier/preset.yaml

To run it, use:
  coop frontier
```

Use a preset in place of an agent. A target in that position
(`<agent>[:<model>][/<effort>][+fast][@<account>]`) runs that agent with no preset:

```bash
coop frontier         # an interactive run of its lead and roles
coop loop frontier    # a loop, with failover at a usage limit
coop acp frontier     # the same preset in an editor session
```

An interactive run uses only the first target of the lead's `agent:` list. A loop and an editor
session use the whole list.

### Where presets live

co:op looks for a preset in two places, the repository first:

1. the repo's `.agent/presets/<name>/`
2. the per-user global directory `~/.config/coop/presets/`, which `COOP_PRESETS_DIR` overrides

A global preset such as `frontier` works in every repository, with no symlinks. If a repository
has its own `frontier`, co:op uses only that copy and doesn't merge the two. The SOURCE column of
`coop presets` says `project` or `global`. `coop presets init` writes to the repository, so
create a global preset by writing its files in the global directory, or by moving a new preset
there:

```bash
coop presets init review
mkdir -p ~/.config/coop/presets
mv .agent/presets/review ~/.config/coop/presets/
```

### What co:op generates

From the preset, co:op generates instructions that tell the lead which roles it has, when to use
each and how to call it:

| Mode | How the lead calls the role |
| --- | --- |
| `native` | the `coop-<role>` subagent |
| `consult` | `coop-consult critic --fresh "…"` |
| `delegate` | a `coop-delegate fast <<'EOF' … EOF` heredoc |

If co:op can't create a required instruction file, helper or role prompt, it stops before
starting the agent.

A native role runs inside the lead's session, so every target in the lead's list must use that
role's provider. If one doesn't, co:op stops before launch and reports which role to change.
co:op generates the `coop-<role>` subagent for any of the four agents, in that agent's own
format, from the role's model, `when` hints and prompt. An Antigravity subagent can't name its own model or
effort: the lead chooses them when it calls the subagent, so co:op stops before launch if the
role's `agent:` sets either one.
The subagent exists only in the box, and
the `.gitignore` rule from `coop init` keeps Claude's generated files out of commits. To use a
subagent the lead's agent already has, set `subagent: <name>`.

`coop presets init` writes starter prompts to `roles/lead.md`, `roles/thinker.md`,
`roles/critic.md` and `roles/fast.md`. Edit them, or delete one together with its `prompt:` line.
co:op adds a prompt's text to the instructions it generates, and that text can't replace the
safety rules or the rules for calling roles.

### Fallback ladders

A consult or delegate role can use one target or a list of fallbacks. By default a helper
uses the lead’s account for the same provider, or the other provider’s default account.

In **Loadout → Presets**, choose a named Codex login such as `codex@personal` or select a
configured server such as OpenRouter. Plain **codex** leaves the account unpinned. For example,
an OpenRouter lead can ask a reviewer on a Codex subscription for advice and use a different
OpenRouter model for edits.

```yaml
lead: {agent: openrouter:kimi-pro-latest}
roles:
  thinker: {mode: consult, agent: openrouter:glm}
  critic: {mode: consult, agent: codex:gpt-6.3-astra@personal}
  worker: {mode: delegate, agent: openrouter:deepseek-flash}
```

Use your server’s exact model aliases. Each pinned account must be signed in and each
project pin needs approval. Each additional Codex account has its own temporary session
files. The roles still work in the same box and can use the accounts authorized for that box.
**Join the lead** uses the lead’s client and account on every rung. A box supports one
loopback model server. Remote controller jobs require one account per provider.

A consult role moves down its list under the rules in
[Continuity and fallback](#continuity-and-fallback). A delegate follows the stricter rules below.

### Delegates

A delegate edits files in the lead's working tree. Delegates run one at a time and must never
commit: the lead reviews `git diff`, runs the configured checks, fixes or reverts changes it
doesn't accept, and makes the commit.

co:op checks `HEAD`, Git refs and reflogs before and after each attempt. If a delegate changes
Git history, co:op reports an error and keeps the evidence. Commits made meanwhile in another
worktree of the same repository don't count, so co:op also can't catch a delegate that changes a
branch another worktree has checked out.

A delegate moves to its next target only after a confirmed rate limit, a failure to start or a
refused login. Inside `coop loop`, co:op skips a target that couldn't start or sign in for the
rest of the run. Before the next target runs, co:op checks that the working tree was clean before
the attempt and that the attempt changed no Git history or files, including tracked, untracked,
staged and ignored files. The only exception is co:op's own run record in `.agent/runs`.

co:op limits each delegate attempt:

| What | Cap |
| --- | --- |
| Prompt | 96 KiB |
| Output | 1 MiB of reply and diagnostics. The output of commands the delegate runs doesn't count |
| Time | 30 minutes. `COOP_DELEGATE_TIMEOUT` in `agents/env` sets it in whole seconds, from `1` to `86400` |

```bash
# ~/.config/coop/agents/env
COOP_DELEGATE_TIMEOUT=3600
```

A delegate needs `flock`, `setsid` and `timeout`. The standard image includes them, and a custom
image without them refuses to run the delegate.

A delegate can't start another delegate, but it can still ask for read-only advice with
`coop-consult`.

If co:op refuses a delegate attempt, inspect the result:

```bash
git status --short
git diff
git diff --cached
git log       # if history changed
git reflog    # if history changed
```

## Instructions

`coop init` writes one `AGENTS.md`, which Antigravity, Codex and Grok read, and links `CLAUDE.md`
to it when it sets up Claude. Every agent it sets up gets the same project skills. `coop init` keeps an instruction file that is a regular file and replaces a `CLAUDE.md` symlink
that points elsewhere. An `AGENTS.md` that is a symlink is kept as it is: co:op doesn't replace
it and doesn't write to the file it names.

A repo that already had its own `AGENTS.md` keeps it, so the file lacks co:op's instructions for
agents: where to start, the task queue and one commit per task. To add them, run:

```bash
coop init --add-instructions
```

co:op prints the section it would add and asks before it writes. The default answer is no, and a
no leaves the file as it is. On a yes it appends the section after the last line of your file,
between a line that starts with `<!-- coop:instructions:start` and the line
`<!-- coop:instructions:end -->`. Your own text keeps every byte, and `CLAUDE.md` and your Compose
files are not touched. Running the command again adds nothing. The desktop app offers the same
choice on its setup page and shows the file before and after.

The first line of the section records a SHA-256 hash of the section's lines. When a later co:op
version has a different text, `coop init` says so, and `coop init --add-instructions` prints the
lines it would remove and add, then asks before it replaces the section. It offers this only while
the section's lines still match the recorded hash, which means nobody edited them. The text
outside the section stays as it is.

co:op does not edit the file when it cannot tell that the addition is safe: `AGENTS.md` is a link,
`.coopignore` hides it, it is larger than 1 MiB, it already has one of the section's headings, or
it has a co:op section whose text was edited or whose first line has no hash. The command then
changes nothing, says which of these it found, and prints the section for you to add yourself. If
you save `AGENTS.md` between the preview and your yes, co:op also changes nothing; run the command
again to see the new preview.

### Instructions that follow you

Put instructions for all your repositories in `~/.config/coop/agents/INSTRUCTIONS.md`, and
project-specific rules in that repo's `AGENTS.md`. For example, `INSTRUCTIONS.md` can hold your own
conventions:

```markdown
## How I work

- Write commit messages in the imperative mood.
- Ask before you add a dependency.
```

In the box, each agent reads the shared file at its global instruction path:

| Agent | Global instruction path |
| --- | --- |
| Claude | `~/.claude/CLAUDE.md` |
| Codex | `~/.codex/AGENTS.md` |
| Antigravity | `~/.gemini/AGENTS.md` |
| Grok | `~/.grok/AGENTS.md` |

If the repository's provider folder already has its own instruction file with text in it, co:op
uses that file and not the shared one. Edit it to change one repository, or the shared
`INSTRUCTIONS.md` to change every repository without such a file. co:op leaves an empty file
there after the first run; it doesn't count.

### Share skills between projects

Keep a skill once and give it to the projects you choose. In the desktop app, open **Loadout** and
press **Skills**:

- **Add** writes a new skill: its name, when agents should use it, the instructions and any other files.
- **Import from URL** finds the skills in a public GitHub repository or folder, or at an `https://`
  link to one `SKILL.md`. Read each one, scripts included, before you import it: agents follow this text.
- Give a skill to all projects or to chosen ones. With one project selected, each row has a switch.
- Open a skill from a project's own repository to edit it there, or press **Share with other
  projects** to give them a copy.

An imported skill stays at the commit you read. **Check for update** shows the newer version, and
nothing changes until you press **Update**. An update replaces any edits you made to the skill.

Agents get a copy of the skill at their next start. An agent can change that copy, but the change ends with
the box. When a project or one of your accepted [personal skills](#personal-roles-and-skills) has a skill
of the same name, agents use that one. co:op never runs a skill's scripts on your computer.

co:op keeps the skills in `~/.config/coop/skills.json`, outside every box. If the file can't be
read, the box starts without them and co:op prints a warning.

### Skills and the .agent/ folder

`coop init` creates an agent directory (`.claude/`, `.codex/`, `.agents/` for Antigravity,
`.grok/`) only for each agent you're signed in to, on any account. To choose them, pass `--agents`:

```bash
coop init --agents claude,codex
coop init --agents all
```

You can delete an agent's directory from a repo that doesn't use it. If you later run that agent
in a box, co:op copies the workflow skills from `.agent/skills` into the agent's home in the box,
like `~/.claude/skills`, or `~/.gemini/skills` for Antigravity. The agent can write to the copy,
and the host source stays unchanged. You need the directory again only to run the agent's own CLI
on the host.

When the repository has the agent's directory, co:op uses that committed copy as it is, and the
agent can edit it. If the repo has a `.claude/skills` directory that isn't a link, and no
`.agent/skills`, `coop init` keeps `.claude/skills` as the skills source and adds none of co:op's
templates. Existing valid skills links stay unchanged.

### Claude settings and hooks

`coop init` writes fallback Claude settings to `.agent/claude/settings.json` and hooks to
`.agent/claude/hooks/`. Each run copies whichever of the two the project lacks into `~/.claude`
in the box. A project `.claude/settings.json` or `.claude/hooks/` replaces only its own fallback,
so having one doesn't turn off the other. The copies never change the `.agent/` source on the
host.
