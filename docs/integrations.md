# Editors, MCP and controllers

Use this reference to connect an editor over ACP, define MCP servers once for every agent, or run
co:op as a worker for a controller. For a shorter introduction, see the overview's
[Editors](https://coop.dryga.com/docs.html#editors),
[MCP servers](https://coop.dryga.com/docs.html#mcp-remote) and
[Remote sessions](https://coop.dryga.com/docs.html#remote-sessions) sections.

## Remotely control co:op from your phone

Install [OnlyTTY](https://onlytty.com/) on the computer where you run co:op:

```bash copy
curl -fsSL https://onlytty.com/install.sh | sh
```

From your project directory, start the agent through OnlyTTY:

```bash copy
onlytty -- coop claude
```

Scan the QR code with your phone, then tap **Take control** to type. The agent runs in its usual
sandbox while OnlyTTY shares the terminal from your computer. Anyone with the full link can
control the session. To share a watch-only session, start it with `onlytty --control view-only -- coop claude`.
Sharing ends when the command exits.

## Zed and other ACP editors

co:op serves an agent to your editor over [ACP](https://agentclientprotocol.com), the Agent Client
Protocol. You send prompts from the agent panel of Zed or another ACP editor, and the agent runs in
the box. We call this an editor session.

### Set up Zed

1. Install co:op. The [install script](install.md) puts `coop` in `~/.local/bin`. If it finds
   Docker or Apple Container, it also builds the box image with the ACP adapters. Check that your
   shell can find `coop`:

```bash
command -v coop      # for example /Users/you/.local/bin/coop
```

2. Sign in to the agent you'll use. See [Authentication](agents.md#authentication).

```bash
coop login claude    # or codex / antigravity / grok
```

3. Add co:op to Zed as a custom agent, with one entry for each target or preset you use. In the
   agent panel, use Add Custom Agent, or edit `settings.json`:

```jsonc
{
  "agent_servers": {
    "coop": {
      "type": "custom",
      "command": "coop",  // or the absolute path from step 1
      "args": ["acp"]     // the first signed-in provider
    },
    "coop · second opinion": {
      "type": "custom",
      "command": "coop",
      // Claude Opus leads, and Codex is a read-only peer
      "args": ["acp", "claude:opus/xhigh", "--peer", "codex"]
    }
  }
}
```

4. Open the agent panel, pick `coop` from the dropdown and start a thread.

GUI apps don't always inherit your shell's `PATH`. If Zed can't find `coop`, use the absolute path
from step 1 as `command`.

### Pick the provider, model and account

To choose the provider, model, reasoning effort and account a session starts on, add a target to
`args` in the form `<agent>[:<model>][/<effort>][+fast][@<account>]`. A preset goes in the same place:

```jsonc
{
  "agent_servers": {
    "coop · opus at work": {
      "type": "custom",
      "command": "coop",
      "args": ["acp", "claude:opus/xhigh@work"]
    },
    "coop · frontier": {
      "type": "custom",
      "command": "coop",
      "args": ["acp", "frontier"]
    }
  }
}
```

Set the model, effort and account here, not in the editor's own defaults. The toolbar starts on
the target's choices, and you can still change them during the thread.

Options go in `args` after the target, like `"--peer", "codex"` in the setup example:

| Option | What it does |
| --- | --- |
| `--peer <target>` | Starts a read-only peer agent. A peer takes no `@account`. Repeat it for more. |
| `--egress <mode>` | Sets network access: `filtered` (the default), `open` or `offline`. |
| `--allow-domain <host>` | Allows TLS to this exact host on port 443. Repeat it for more. |
| `--egress-rules <path>` | Adds the network rules in this file. |

Without a target, co:op starts Claude when it is signed in, and otherwise the first signed-in
provider of Antigravity, Codex and Grok, in that order, on its default account. You can change the provider or choose a preset in the
toolbar. If no provider is signed in, run `coop login <agent>` and reconnect the editor.

### Remote repositories

For a repository on another machine, use Zed Remote Development. Open the repository through
Zed's SSH remote workflow, then add the custom agent there with `command: "coop"` and
`args: ["acp", "<target>"]`. The editor, the terminal and `coop acp` then use the same remote
filesystem and absolute paths.

If the editor must stay on your computer, set the custom agent's command to `ssh`:

```jsonc
{
  "agent_servers": {
    "coop · remote": {
      "type": "custom",
      "command": "ssh",
      "args": [
        "-T", "dev@coop-host",
        "cd /srv/projects/my-repo && exec coop acp claude"
      ]
    }
  }
}
```

SSH carries the input and output of `coop acp`, which doesn't open a TCP listener. Use this setup
only if Zed can resolve the absolute repository paths that the remote `coop acp` reports. If the
machines use different paths, use Remote Development.

### What runs in the box

Zed runs `coop acp [<target|preset>]` in the project directory. co:op starts the provider's ACP
adapter in the box and passes ACP messages between the adapter and the editor over stdio.

| Provider | Adapter in the box |
| --- | --- |
| Claude | `@agentclientprotocol/claude-agent-acp` |
| Codex | `@agentclientprotocol/codex-acp` |
| Antigravity | `agy acp` |
| Grok | `grok agent stdio` |

In a session started with `coop acp`, co:op mounts a private copy of the repository at its
real host path, so Zed's absolute file paths resolve in the box. Ordinary saves sync both ways,
even after you stage a file. Your staged copy stays intact. See
[your checkout and Git](box.md#your-checkout-and-git).

A folder that co:op cannot read, such as the data folder of a database container, stays out of the
copy if Git ignores it. The thread names the folder, and any file left out because it may be a hard
link to a hidden file in there. Those can be all files in `node_modules`, which pnpm links to its
store. List that folder in [`box.private`](box.md#private-folders-boxprivate) and install the
packages in the box, which then has its own copy. An unreadable folder that Git does not ignore stops
the session.

Tool calls don't ask for permission. co:op approves them in every editor session, whatever the
provider's settings say, and ignores the editor's permission `mode` setting. The box limits what
those calls can reach, and co:op refuses an agent's requests for
[files and terminals on your computer](#files-and-terminals-on-your-computer).

co:op keeps an editor session's provider folder in
`~/.config/coop/agents/<agent>/acp-homes/<repository-key>/home/`. Each repository has its own
folder, shared by the provider's accounts, so you can switch accounts during a thread without
losing the conversation or exposing another project's threads. `coop <agent>` and `coop loop`
runs use separate folders.

### The toolbar

A plain session, started without a preset, shows the Preset, Provider and Account menus. co:op
hides a menu with only one choice, such as Preset when you have no presets.

- Changing the account, or another choice within the same provider, keeps the conversation.
- Changing the provider starts a new session. co:op tries to carry over the message text and a
  one-line description of each tool call, but not tool inputs or results.
- If you switch during a turn, co:op sends the current prompt again to the new target.
- The model menu starts on the target's `:model` or your configured default.

With a preset, the toolbar shows only the Preset menu. The preset's fallback list chooses the
provider, model, effort, account and roles, and co:op doesn't apply Provider and Account choices
the editor saved.

Select None in the Preset menu to choose a provider or account yourself. The Provider menu then
shows the provider in use, and Account is set to Auto.

### Usage limits

When a provider reports a usage limit during a turn, co:op hides the error and sends your prompt
again. With the Account menu on Auto, co:op first switches to your next signed-in account and
updates the menu. With a preset, co:op moves to the next target in the preset's fallback list.

An account you chose, with `@account` in the target or in the Account menu, is the only one that
session uses, so co:op waits for its reset. If no account is available, co:op posts
`Waiting for account "<account>" on <Provider> to reset its usage limit at <Mon 15:04 MST> (in MM:SS). Your message will send automatically.`
and sends your prompt when the limit resets.

### Restarts

A box can stop during `coop build` or `coop update`, when it runs out of memory, or when the runtime
restarts. co:op keeps the editor connected and starts another box, even for a thread that hasn't
received a message yet.

### Dev servers

To open the box's dev server in your browser, list its port in
[`.agent/project.yaml`](box.md#dev-servers-in-your-browser):

```yaml
serve:
  ports: [5173]
```

The thread shows a stable `http://localhost:<port>` URL for each port and tells you when a server
starts. After you switch provider or account, the URLs reach the box the thread is using.

### Tracing a session

To record a session's ACP traffic, create the `acp-debug` file:

```bash
touch ~/.config/coop/acp-debug   # turn tracing on
rm ~/.config/coop/acp-debug      # new processes start without it
```

Or set `COOP_ACP_TRACE=1` in the custom agent's `env`:

```jsonc
{
  "agent_servers": {
    "coop": {
      "type": "custom",
      "command": "coop",
      "args": ["acp"],
      "env": { "COOP_ACP_TRACE": "1" }
    }
  }
}
```

Each `coop acp` process then appends the traffic between the editor and the box to
`~/.local/state/coop/acp-trace-<pid>.log`. Creating the file also turns tracing on for `coop acp`
processes that are already running, so you can use it after a problem appears. The trace shows
the size of each streamed message, thought and terminal fragment. One fragment can contain a
private value without the field name that identifies it. The editor still receives the full text.
Treat traces as sensitive because they can include prompts and file contents. See
[Troubleshooting](https://coop.dryga.com/docs.html#troubleshooting).

### Filtered networking

With [filtered networking](networking.md), the toolbar offers only the providers whose accounts
work with it, and only the presets that can run in full under those network rules.

| Provider | A filtered editor session works with |
| --- | --- |
| Claude | its own supported credentials, or an API key |
| Codex | its own supported credentials, or an API key |
| Antigravity | a Google sign-in or a Gemini API key, but not Vertex AI |
| Grok | its OAuth login |

co:op's provider broker keeps API keys and OAuth grants outside the box.

Switching providers never widens the session's network access. If the target asks for an
unsupported provider or preset, co:op refuses the session before launch.

### Forks

To keep the agent's edits out of your checkout, run the editor session in a [fork](forks.md).
Create the fork first:

```bash
coop fork perf codex   # create the fork and start Codex
```

Then add a custom agent that opens it:

```jsonc
{
  "agent_servers": {
    "coop · perf fork": {
      "type": "custom",
      "command": "coop",
      "args": ["fork", "perf", "acp"]
    }
  }
}
```

You review and merge the result on your computer without pushing the fork. The fork
starts from your last commit and can also include [files your services need](forks.md#what-a-new-fork-gets).
Secrets already in Git history can remain.

The session starts the target the fork was created with, or the one it last switched to. To start
another, add a target to `args`, as in `["fork", "perf", "acp", "claude:opus"]`.

Add this custom agent with the parent project open in Zed, and co:op maps that directory to the
fork inside the box. If the editor is open on an unrelated directory, co:op refuses the session.
The fork, provider and account stay fixed, so co:op hides the Provider and Preset menus. You can
still use the model and effort choices the adapter offers.

A fork made from a preset runs that preset, as `coop acp <preset>` does. The Preset menu shows the
preset and its current target, and co:op refuses a switch to another preset or to a plain session.

### Services and custom images

An editor session starts the project's services the way `coop up` does, so you don't need to run
`coop up` first:

- With open networking, the session starts every service in `.agent/compose.yml`.
- With filtered networking, it starts the services your approved network rules allow, so add a
  rule for each service and run `coop approve`.

Each session runs its own copy of the services and removes it, volumes and network included, when
the session ends.

A custom image must include the ACP adapters. An image built on co:op's box with
`FROM ${COOP_BASE_IMAGE}`, as `coop init` sets up, already has them. On another base image, install
them as shown in [box.md](box.md#your-own-image-agentdockerfile). For filtered runs, the image must
inherit co:op's client base and keep its client versions. Without the adapter, `coop acp` fails
with an error such as `codex-acp: not found`.

### When the project box is not ready

With filtered networking, the editor connects even when the project's box can't start yet, for
example because its image needs a build. The thread says why, and co:op holds your messages until
the box is ready, so the agent never runs without your project's tools.

- If your build files haven't changed since you last ran `coop build`, co:op rebuilds the box
  without asking.
- If the build files are new or changed, co:op waits for you, because an agent can edit them and a
  build runs them with open networking. Review them, then run `coop build --egress filtered` in
  the project. Or send `/build` in the thread. co:op saves the files and shows where the copy is
  on your computer, and `/build <code>`, with the code co:op gives, builds exactly those saved
  files. The code works once, within ten minutes.
- If co:op refused the build files, for example because the Dockerfile is a symlink, the thread
  gives the reason and doesn't offer `/build`, which would refuse the same files. Fix them and
  build again as above.
- If the project has services and no network rules for them, run `coop approve`, which lists the
  services and offers to add their rules. Or set `box.network: false` to start without services.
- If the project's network settings aren't approved yet, run `coop approve`. No agent runs
  until you do.
- If `.agent/project.yaml` doesn't load, the thread says what's wrong and where. No agent runs
  until you fix the file, and the session then continues without a reconnect. Anything new the
  file sets still waits for `coop approve`.
- If the box exits as it starts for any other reason, such as a service that changed since you
  approved it, the agent log has the reason. co:op tries again after 30 seconds, then waits twice as
  long after each failure, up to 8 minutes. It also tries whenever the project changes.
- If the box starts but doesn't answer within a minute, co:op stops the box and keeps trying.
  co:op also stops and retries a box that is still getting ready after 5 minutes, not counting the
  time it waits for another box.

When the box can start, the session moves onto it without a reconnect, and a thread with a message
waiting says the box is starting. Starting the project's services can take a minute or two. Once
the box answers, co:op sends what was waiting. You can cancel a waiting message as usual.

There is one exception. A session started with filtered networking can't move to a project that
now has open networking or none, so the thread asks you to reconnect. A message you sent isn't
delivered, so send it again after you reconnect.

A waiting session runs on a box that only keeps the editor connected. If that box can't start
either, as happens when the runtime has stopped, the session stops, and the agent log has the reason. A
session started with `--egress offline` doesn't wait on a broken `.agent/project.yaml`, because
that box would have a network. The editor's log says what's wrong.

### Files and terminals on your computer

ACP lets an agent ask the editor to work on your computer, outside the box. Every editor session
refuses these requests, whatever its network mode, and co:op doesn't tell the agent that the
editor can handle them:

| The agent asks the editor to | In an editor session |
| --- | --- |
| read or write a file on your computer (`fs/read_text_file`, `fs/write_text_file`) | refused |
| run a command in a terminal on your computer (`terminal/*`) | refused |
| offer a login button, which can run a command there | hidden |
| ask you a question | allowed |
| offer you a web link | allowed in an open session. A filtered or offline session refuses any link the box chose. |

The agent works on the project inside the box, so it reads what's saved on disk, not your unsaved
edits.

Zed loads an image in an agent's message without a click. A remote image would send a request to an
address outside the network rules, and a project path can be a symlink the box made, which Zed
follows on your computer. A filtered or offline session blocks both. co:op turns any image the box
writes into a plain link that you have to click, and only an image carried in the message as image
data still shows. Inside a code block, a Markdown image and a line that starts like a Markdown link
definition, such as `[key: string]: number;`, show a backslash.

`coop claude` and `coop loop` have no editor connection, so none of this applies to them.

## MCP servers

Define your MCP servers once, in one shared file, and co:op gives them to every agent, in every
project or only in the [projects you choose](#choose-the-projects). `coop init`
creates an empty `~/.config/coop/agents/mcp.json` in the standard `{ "mcpServers": { ... } }`
format. Add your servers to it:

```json
{
  "mcpServers": {
    "playwright": {
      "command": "npx",
      "args": [
        "-y", "@playwright/mcp@latest", "--headless", "--no-sandbox"
      ]
    },
    "github": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": {
        "GITHUB_PERSONAL_ACCESS_TOKEN": "ghp_your_token"
      }
    },
    "sentry": {
      "type": "http",
      "url": "https://mcp.sentry.dev/mcp",
      "bearer_token_env_var": "SENTRY_TOKEN"
    }
  }
}
```

`playwright` and `github` are command servers that run in the box. `sentry` is a remote server.
With filtered networking, a remote server's `url` must be a plain `https://` address on port 443
(see [MCP servers in filtered runs](networking.md#mcp-servers)).

### Where the file lives

To use a file other than `~/.config/coop/agents/mcp.json`, set `COOP_MCP_FILE` to its absolute
path:

```bash
export COOP_MCP_FILE="$HOME/.config/coop/agents/mcp-work.json"
```

If no file exists at that path, co:op refuses to start the run.

Keep the file outside repositories, companion repositories and provider folders, including those
of editor sessions. co:op mounts those directories in full, which would expose the file to the
box, so co:op refuses a `COOP_MCP_FILE` in any of them before launch, even if the file is empty or
doesn't exist yet. The file must also:

- be a regular file, not a symlink or special file
- be 4 MiB or smaller
- have a canonical path without `..`

To keep token variables out of filtered and offline boxes, co:op reads the default `mcp.json` and
the `COOP_MCP_FILE` file, even when another file is active or MCP is turned off. A filtered or
offline launch stops if one of these files exists but can't be read, or if the file or the target
of its symlink is in a directory co:op mounts in full.

The agents' own config files must follow the same file rules. If one breaks a rule or can't be
read, co:op stops that launch:

| Agent's file | co:op reads it |
| --- | --- |
| Codex's `config.toml` | on every Codex launch |
| Grok's `config.toml` | on a Grok launch when the shared file is active |

### Choose the projects

A server goes to every project until you choose its projects:

```bash
coop mcp                                      # your servers and who gets them
coop mcp projects sentry ~/src/web ~/src/api  # only these two projects
coop mcp projects sentry --all                # every project again
```

The folders replace the server's earlier list, and `--none` gives it to no project. A fork gets the
servers of the project it was made from. Boxes of other projects don't get the server, or any token
variable from your env file that only that server reads, even with MCP turned off. The list goes by
server name, so choose the projects again after you rename a server. Running boxes keep their servers until they
restart.

co:op keeps the list in `~/.config/coop/mcp-projects.json`, outside every box. If the file can't be
read, co:op refuses to start a box that loads your servers. A project can't take the name of one of
your servers for its own, even when it doesn't get that server.

In the desktop app, **Loadout** does the same: select a project and use the switch on a server's row,
or open the server to change its address, token and projects. An open server lists its tools, read
from your computer.

An agent in the app can also ask for a web server its work needs. Its message shows a card with the
server's name, address and the agent's reason, and a field for a token. Only you can add it, and it
goes to that project unless you choose more. The agent's box then starts again with the server.

### How each agent gets them

At launch, co:op passes the shared servers to each agent in the agent's own format:

| Agent | Where the servers go |
| --- | --- |
| Claude | `--mcp-config` |
| Antigravity | a generated `~/.gemini/config/mcp_config.json` |
| Codex, Grok | converted to their provider-specific `[mcp_servers.*]` tables in `config.toml` |

co:op mounts the generated configs read-only over the existing ones inside the box and leaves your
own files unchanged. For Codex, Grok and Antigravity, the personal settings used at
launch are the ones you accepted in [the project review](agents.md#personal-agent-settings).
The same versions determine which personal server names are taken.

When the shared file is active, co:op leaves the `[mcp_servers.*]` tables of your own Codex and
Grok `config.toml` out of the box, and the generated `mcp_config.json` replaces Antigravity's own,
so those agents get their servers only from the shared file. co:op can't remove `mcp_servers`
entries written in dotted, quoted or inline form, and refuses the launch. Remove those entries or
move them into the shared file.

A [remote session](#controllers-and-workers) doesn't use the worker's shared `mcp.json` or env
file. Its only MCP server is the controller's tool endpoint, which the controller sets with
`controller_tools`.

### Tokens and headers

To keep a token out of `mcp.json`, set `bearer_token_env_var` to a variable (`sentry` above), and
put the value in co:op's env file:

```bash
echo 'SENTRY_TOKEN=…' >> ~/.config/coop/agents/env
```

co:op reads the value from this file, not from your shell. For Antigravity, Claude and Grok, co:op
turns `bearer_token_env_var` into an `Authorization` header. Codex reads it directly.

Every agent passes a command server's `env` block (`github` above) to that server unchanged. The
values are literal strings, so `$VAR` is not expanded.

Every agent also supports a remote server's `headers`. For Codex, the form of each value matters:

| Header value | For Codex |
| --- | --- |
| literal text, as `"application/json"` | becomes a static header |
| exactly one variable, as `"${SEARCH_API_KEY}"` | becomes a reference to that variable, which keeps the secret out of the generated config |
| text and a variable, as `"Bearer ${TOKEN}"` | stops the launch. Use `bearer_token_env_var` for that form. |

For Antigravity, Codex and Grok, every variable in a header must be set. If one isn't, co:op stops
the launch and reports the variable, so the agent never sends the literal `${…}` text to the server.
co:op reads the value once at launch, and it stays fixed for the run. Antigravity sends header
values exactly as written, so co:op writes the values into its generated `mcp_config.json`. A
filtered run refuses any `${…}` reference in a header. See [Filtered runs](#filtered-runs).

### SSE servers

The agents handle a legacy SSE server (`"type": "sse"`) differently:

| Agent | What happens |
| --- | --- |
| Grok | Grok supports legacy SSE, and co:op passes the declaration through. |
| Claude | co:op passes the declaration through. Support depends on the agent. |
| Antigravity | co:op stops before launch and reports the server. Antigravity supports only streamable HTTP. |
| Codex | co:op stops before launch and reports the server, which Codex would treat as streamable HTTP. |

Each refusal applies wherever that agent takes part, including as a `--peer` of another lead.

### Network modes

The network mode decides which MCP servers a box can reach and where co:op keeps their tokens.

#### Filtered runs

In a filtered run, the run's broker keeps a server's `bearer_token_env_var` token outside the
box and sends it to the server for the agent. The box gets a config that points to a loopback
listener and reads `COOP_MCP_TOKEN_<n>`, a variable that holds a fake value. The fake value works
only for this server during this run. In an editor session, the ACP adapter also receives only the
fake value.

The token variables in co:op's env file never reach a filtered box, even one that doesn't load MCP.
That applies to every variable the default `mcp.json` or the `COOP_MCP_FILE` file reads in
`bearer_token_env_var` or in a header, such as `SENTRY_TOKEN` above, whichever file is active.
co:op also stops a launch that passes one of these variables with `-e`.

Header values must be literal in a filtered run, for every agent. co:op builds the approved network
policy from the literal values, so it refuses a `${…}` reference before launch and reports the
server and the header.

A legacy SSE server with a bearer token needs a broader allowed route: `GET` on its stream path and
`POST` on any clean path at the same host. The token still stays outside the box, and co:op reports
the broader route at launch. Prefer a streamable HTTP URL when the server provides one, because
that limits the route to an exact path.

#### Open runs

An open run also keeps a remote server's secret outside the box, for the servers it supports. co:op
starts a small, unprivileged helper container on the box's network and removes it when the run
ends. Like the broker of a filtered run, the helper holds each server's secret and accepts only a
fake value that is valid for that run. The box's config points to `coop-broker` and reads
`COOP_MCP_TOKEN_<n>`.

The box reaches the helper over plain HTTP on the box's container network, or on the default bridge
if the project has no network. On that network, only the fake value gives access to the secret. At
launch, co:op lists the servers whose secrets stay outside the box.

A server the helper can't handle still works, but its secret stays inside the box. co:op reports
each such server and the reason at launch. [Open runs](networking.md#open-runs) lists the cases.

Remote sessions with open networking use the same helper, with the same exceptions.

#### Offline runs

An offline run (`--egress offline`) can't reach a remote MCP server, so co:op leaves every remote
server out and lists them at launch. Command servers still work. The token variables stay outside
the box, as in a filtered run.

### Playwright

The image includes Chromium's system libraries. On first use, the `playwright` server in the
example downloads the Playwright package and browser, then keeps the browser in the cache volume.
In a filtered run, you must approve the download destinations and any sites the browser needs to
visit. If co:op blocks a download, review the destination it reports before you allow it.

The browser runs with `--headless --no-sandbox` and relies on the box for isolation.

### Project MCP servers

A project can declare MCP servers in `.agent/project.yaml` under `mcp:`. Only that project's boxes
run them, next to the servers in your `mcp.json`, so a browser server stays out of projects that
have no web app. A project server is a command server: `command`, `args` and `env`, as in
`mcp.json`. co:op refuses a `url` server here.

For a web project, install Playwright and its browser in the project's
[Dockerfile](box.md#your-own-image-agentdockerfile), so the server starts with no download, even in
a filtered box:

```dockerfile
ARG COOP_BASE_IMAGE=coop-box
FROM ${COOP_BASE_IMAGE}
USER root
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright
WORKDIR /opt/playwright-mcp
RUN npm install @playwright/mcp@0.0.87 \
 && node_modules/.bin/playwright install chromium \
 && chmod -R a+rX /ms-playwright
WORKDIR /
USER node
```

The browser comes from the Playwright version that `@playwright/mcp` installs, so the two match.
The example pins the version it was checked with; a new version can rename its program, so check
the `command:` path below when you change the pin.
Then declare the server:

```yaml
# .agent/project.yaml
mcp:
  playwright:
    command: /opt/playwright-mcp/node_modules/.bin/playwright-mcp
    args: [--headless, --no-sandbox, --browser, chromium]
    env:
      PLAYWRIGHT_BROWSERS_PATH: /ms-playwright
```

Run `coop build`, then `coop approve`. The agent opens your dev server at the same `localhost` URL
your browser uses, including a [`uses:`](box.md#using-another-projects-dev-server) dependency's.
In a filtered box the browser reaches only the sites your network rules allow.

`mcp:` is in the repository, so an agent can change it. co:op runs the servers only after
`coop approve` shows them and you confirm, and asks again after any change to a command, an
argument or an environment value. Until then, boxes start with your own servers only and print
`coop approve` as the next command. A new [fork](forks.md) gets a copy of the approval when you
create it. A change in the fork, or an approval you give your project later, needs `coop approve`
in the fork.

A project can't replace a server you configured. If your `mcp.json`, your Codex or Grok
`config.toml` or your Antigravity `mcp_config.json` has a server with the same name, ignoring
letter case, your server runs and the project's doesn't. In a Claude editor session, a server you
added in the editor also wins over the project's. `coop approve` lists each such name, and asks again
when your own server goes away.

Values must be literal. co:op refuses a `$` and any value that looks like a credential.

Project servers follow MCP: `--no-mcp` and `mcp: false` in `.agent/loop.yaml` leave them out too.
While a project has approved servers, they count as a shared MCP file for Codex, Grok and
Antigravity, so those agents' own servers are left out of that project's boxes, as described in
[How each agent gets them](#how-each-agent-gets-them). `coop approve` says so when your `mcp.json`
has no servers.

## Controllers and workers

A controller is your platform that assigns jobs to co:op workers, and a worker runs each job as a
remote session. Start a worker, which connects out to the controller, on the controller's VM or a
separate VM:

```bash
coop sessions connect --controller https://controller.example \
  --token-file /run/secrets/coop-token
```

The controller supplies jobs with fixed repositories, context, model targets, network settings
and execution limits. co:op authenticates the controller, fetches complete Git/LFS working trees
and authorized submodules, runs the models in isolation and saves session state between runs.

A worker needs Git, Git LFS and a container runtime, but no local policy catalog or configuration
file. Any controller can use the same protocol, and Ryker is one example.

A private Unix API manages sessions, turns in first-in-first-out order, inspection, checkpoints,
review, publication, cancellation, budgets and explicit cleanup. The API stays on the host, doesn't
listen on TCP and isn't reachable from a box.

After each turn, co:op removes the box unless the job uses a warm-idle timeout to keep it ready.
If cleanup fails, co:op retries in the background, so a parked session alone doesn't confirm that
its containers are gone. Companion repositories are read-only snapshots of exact pinned versions.

With a new grant limited to the repository, the worker can push the exact candidate that was
reviewed and open a draft PR or [update an existing PR](session-api.md#update-a-persons-pr).
The model never receives the GitHub credential.

The [worker API reference](session-api.md) has the full detail, and its
[Connect](session-api.md#connect) section has the worker command.

### Maintain a worker

`coop sessions` has a command for each part of running a worker:

| Command | What it does |
| --- | --- |
| `coop sessions connect` | Connects this machine to a controller and starts the local service. |
| `coop sessions doctor` | Checks that the service `connect` started is ready. `--json` prints the result as JSON. |
| `coop sessions inspect` | Shows [worker and session diagnostics](session-api.md#worker-diagnostics) as JSON. |
| `coop sessions check` | Shows whether this build can use the session data as it is. |
| `coop sessions quiescence` | Shows queued and running work before a restart. |
| `coop sessions compact` | Backs up session data and reduces its disk usage. |
| `coop sessions fleet` | Runs a local fleet controller and submits jobs. |

Before you upgrade a worker, stop it and run the check with the new build:

```bash
coop sessions check   # exits 0 if the data needs no change
```

The other exit codes, and what to do for each, are in
[Upgrading a worker](session-api.md#upgrading-a-worker).

If an old database has duplicate prompts in retry receipts, stop the worker and run:

```bash
coop sessions compact \
  --backup "$HOME/session-before-compact.sqlite"
```

The backup must be a new file outside the state root, in a folder that already exists. Treat it as
sensitive. Compaction preserves the original turns and prompts. Follow the API's
[backup and recovery instructions](session-api.md#compacting-old-turn-receipts).
