# The box

The box is the container your agent runs in. co:op mounts your project at its real path, but
leaves your home folder and SSH keys unmounted. By default its networking is filtered, inside or
outside a co:op project, so the box reaches the agent's provider and the destinations you approved.
Add `--egress open` for unrestricted access or `--egress offline` for none. See [restricted
networking](networking.md#network-modes). For an overview, see
[the sandbox](https://coop.dryga.com/docs.html#sandbox), [hiding
secrets](https://coop.dryga.com/docs.html#secrets) and [toolchain and
services](https://coop.dryga.com/docs.html#toolchain).

`coop run` and `coop shell` pass piped or redirected input to the command. As with `docker run -i`
or `ssh`, that input is read as soon as the box starts, even if the command never reads it. In a
shell `while read` loop, give each `coop run` its own input, as in
`coop run -- make test < /dev/null`, or it takes the lines meant for the loop.

An agent's own session, such as `coop claude`, a preset or `coop fork <name> <agent>`, needs a
terminal and doesn't read piped input. Without a terminal, co:op stops before it starts a box and
points to `coop claude -p "…"` for one prompt or `coop fork <name> <agent> -d` for a fork.

## Hiding secrets

The box can't read `.env`, private keys or the files you list in `.coopignore`. `coop secrets find`
looks for secrets left in other files, and `coop secrets add` keeps your app's API tokens outside the
box. See [secrets](secrets.md) for all three and how hiding works.

## Your checkout and Git

A normal writable run shares your checkout with the agent. The agent can change Git and editor
files that later run code when you use tools on the host, including files in a new child
repository. co:op adds safeguards to its own host Git commands, but cannot protect other commands
you run yourself.

co:op's Git commands don't follow pointers in `.git` that lead to another repository, since the
agent can write them. They still follow the ones Git creates for linked worktrees and submodules,
which Git can check from both ends. A repository that keeps its Git folder elsewhere
(`git init --separate-git-dir`) or links its `objects`, `refs` or `packed-refs` to another place is
refused, and the message says how to fix it.

Shared clones (`git clone --shared` or `--reference`) keep working. The `objects/info/alternates`
file they use lets Git read another repository's objects, but only ones whose hash is already
known. These checks run before each co:op Git command, so an agent that is still running can swap
a pointer in between. For independent Git storage that is checked before committed changes enter your
checkout, use [`coop fork <name> <target> --isolated`](forks.md#isolated-write-forks).

## Toolchain: .tool-versions

A repo with a `.tool-versions` file at its root and no `.agent/Dockerfile` gets its tools built
into an image of their own: co:op's box plus the versions the file lists, installed with asdf.
Every box of the project uses that image, and no box can change it. An open-network run builds it
when it is missing, so a repo with `.tool-versions` needs no other setup:

```bash
cd ~/code/phoenix-app       # has a .tool-versions
coop claude --egress open   # builds elixir/erlang/node/… into the project's image, then runs the agent
```

co:op reads only the `.tool-versions` at the repository root. The first build of a new toolchain
can be slow (Erlang compiles, for example). Later runs reuse the image, and projects that pin the
same versions share it. Changing `.tool-versions` builds a new image on the next open run. A fork
runs with its project's tools, so a pin a fork changes takes effect after it merges.

Filtered and offline runs never build by themselves. With filtered networking, the default, the
box uses co:op's locked image without your tools, so build your toolchain into an `.agent/Dockerfile`
instead:

- `coop init` writes one when it finds a `.tool-versions`.
- `coop init --stack asdf` writes one later.
- `coop build` builds it.

An offline run uses the tools image once `coop build` has built it.

The default box has no Go, Terraform, Elixir or Rust. When `coop init` finds one of these
languages in a project that has no `.agent/Dockerfile`, for example Go from a `go.mod`, it prints
the commands that pin it in `.tool-versions` and build the project's box. Until then the commit
check cannot format that language's files, so it skips them and prints a warning.

## Your own image: .agent/Dockerfile

```bash
coop init --stack asdf # writes an asdf .agent/Dockerfile (from .tool-versions)
coop build             # builds the image for this project's network mode
```

A repository with an `.agent/Dockerfile` gets its own image tag, and every `coop`, `coop loop`,
`coop fork` and `coop acp` run in that repo uses it.

The generated Dockerfile installs the exact versions in `.tool-versions`, so keep them there and
don't repeat them in the Dockerfile. For a different setup, write an `.agent/Dockerfile` that meets
[the box contract](#the-box-contract).

When the agent needs a new system package, add it to the `RUN` line and run `coop build` again. If
you change `.agent/Dockerfile` or `.tool-versions` but forget to rebuild, `coop` notices on the next
run and reminds you to run `coop build`.

The selected Dockerfile must be a regular file inside the repo, not a symlink. The same goes for the
ignore files a build reads, `.dockerignore` and the one named after the Dockerfile.

You can reuse a stage of your app's existing `Dockerfile` or use your own `docker-compose.yml`
for service containers. Set the paths relative to the repository in `.agent/project.yaml`:

| Key | Default |
| --- | --- |
| `box.dockerfile` | `.agent/Dockerfile` |
| `box.compose` | `.agent/compose.yml` |

### Builds and network modes

With filtered networking, the default, review the Dockerfile and the files it copies, then run
`coop build` on the host. Plain `coop build` follows the project's network mode, so it builds the
filtered image unless the project or `COOP_EGRESS` chooses open or offline.
`coop build --egress filtered` asks for it explicitly.

A filtered launch uses an image built from files you approved. Running `coop build` approves the
Dockerfile and the files it copies, for this project, Docker daemon and build settings. If only
co:op's client base changed or the image is missing, the next launch rebuilds those same files by
itself. If the files changed, co:op waits for you, because an agent can edit them and a project
build runs them with ordinary networking. Changing a network rule asks only for `coop approve`,
because no build reads `.agent/project.yaml` and an image never holds it.

When changed files need a build, an interactive provider launch in a host terminal can offer
`Build and continue?`, defaulting to No. The prompt shows a saved snapshot of the build files.
Review it, because only those saved files are approved for that build. Headless commands and
unattended runs never ask: they stop and name the build to run. `coop update` rebuilds approved
files and leaves changed ones for `coop build`, because an update is not a review. An editor
connects anyway, holds your messages and says what to run. See
[editors](integrations.md#when-the-project-box-is-not-ready).

An editor connection with open networking can build a missing project image automatically.
Ordinary runs don't rebuild an image after its inputs change: they warn, and you run
`coop build --egress open` yourself. Offline launches never run project build instructions
automatically.

Project builds use ordinary Docker networking. The restrictions on the running box do not apply
during the build, and `--egress` selects the runtime image without filtering build traffic. See
[restricted networking](networking.md) for the image checks and the limits of build protection.

After a build, new runs use the rebuilt image. Supervised editor sessions that run the replaced
image restart and reconnect. Other running boxes keep the old image until their next start. An
unchanged image restarts nothing.

### Box-only environment: box.env

Put non-secret defaults for the box under `box.env` and commit them with the project. Values are
literal strings, so quote values that look like numbers. Your `~/.config/coop/agents/env`
overrides these defaults. Names beginning with `COOP_*` are reserved for co:op. For an API token
your app needs, use [API secrets](secrets.md#api-secrets), which keep the real value outside the
box.

```yaml
box:
  env:
    PGHOST: db
    PGPORT: "5432"
```

### The box contract

You can choose your own base image where the network mode allows it, but filtered runs must inherit
co:op's fixed client base. An agent box needs the following:

1. It runs as a non-root user. Claude Code refuses `--dangerously-skip-permissions` as root.
2. That user's home is `/home/node`. co:op mounts the selected provider folders from `agents/`
   at `$HOME/.claude`, `$HOME/.codex`, `$HOME/.gemini` and `$HOME/.grok`. On a different base,
   set `COOP_HOME_IN_BOX=/home/<user>`.
3. `claude`, `codex`, `gemini` and `grok` are on `PATH` (the first three need Node), plus the ACP
   adapters if you want `coop acp`. Grok's ACP server is the `grok` binary itself.
4. It runs `git config --system --add safe.directory '*'` so Git can use the repository files
   owned by your host user. They normally appear at the repo's real path. New remote sessions
   use `/workspace` inside their private boxes.

On native Linux, the user inside the image must have the same UID/GID as your host user so it
can read a private checkout and the selected provider's files. co:op builds its managed images
with those IDs automatically. If you supply `COOP_BASE_IMAGE` or another custom image, configure
its user to match. Managed images on Docker Desktop for macOS keep UID/GID 1000.

co:op sets the working directory itself, so no `WORKDIR` is required. Here is a skeleton:

```dockerfile
FROM <your-language-base>
RUN <install your toolchain> \
 && npm install -g @anthropic-ai/claude-code@2.1.331 @openai/codex@0.171.0 @google/gemini-cli@0.71.1 \
      @agentclientprotocol/claude-agent-acp@0.111.0 @agentclientprotocol/codex-acp@2.11.0 \
 && curl -fsSL "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.92-linux-$(uname -m).gz" \
      | gunzip > /usr/local/bin/grok && chmod 755 /usr/local/bin/grok \
 && git config --system --add safe.directory '*'
ARG COOP_BOX_UID=1000
ARG COOP_BOX_GID=1000
RUN if id -u node >/dev/null 2>&1; then \
      if ! getent group "$COOP_BOX_GID" >/dev/null; then groupmod -g "$COOP_BOX_GID" "$(id -gn node)"; fi \
   && usermod -u "$COOP_BOX_UID" -g "$COOP_BOX_GID" node \
   && chown -R "$COOP_BOX_UID:$COOP_BOX_GID" /home/node; \
    else \
      if ! getent group "$COOP_BOX_GID" >/dev/null; then groupadd -g "$COOP_BOX_GID" node; fi \
   && useradd -m -u "$COOP_BOX_UID" -g "$COOP_BOX_GID" -s /bin/bash node; \
    fi
USER node
```

Install Node first if your base doesn't include it. This example also needs the standard `useradd`,
`usermod` and `groupmod` tools. `coop build` passes your host UID/GID as build arguments for project
Dockerfiles. When you build `COOP_BASE_IMAGE` separately, you must supply those arguments yourself.

This example pins the client versions checked for this co:op release. If you use another base,
update those versions when you update co:op. You can also [inherit co:op's
base](#inherit-coops-base), which supplies the clients for you.

Images based on co:op already include Gemini's settings in the root-owned `/etc/gemini-cli/`
folder. If you build an independent image, add `thinking/low.json`, `thinking/high.json` and
`login.json` there too. co:op needs them to set thinking effort for each call and restrict tools
during sign-in, and Gemini ignores system settings inside a user-owned home.

Before starting a command, co:op's startup scripts check that Claude's selected account settings
and trust configuration are ready. Rebuild images that inherit from co:op to get this check. An
independent startup script does not provide it.

### Inherit co:op's base

Start from co:op's image to keep its client setup and add your own toolchain. `coop build`
selects the base image, builds it if needed and passes it to your Dockerfile:

```dockerfile
ARG COOP_BASE_IMAGE=coop-box   # coop build overrides this with the resolved base
FROM ${COOP_BASE_IMAGE}        # agent CLIs + ACP adapters, asdf, browser libs, non-root node — all inherited
USER root
RUN <install your toolchain>
USER node
```

Each box definition gets its own base-image tag, `coop-box:<definition>`, which `coop build`
prints. After an upgrade, the next launch builds the new base if needed.

A plain `docker build` of this file needs that tag passed in:
`--build-arg COOP_BASE_IMAGE=coop-box:<definition>`. `docker image ls coop-box` lists them.

Builds also remove old images that co:op owns: its versioned `coop-box`, `coop-clients` and
`coop-network` images, plus `<project>-filtered` images when you explicitly build the project's
box. co:op removes an image only when no run has used it for 14 days and no container references
it, and it prints the images it removes.

co:op leaves older images without its ownership mark alone. Every launch records which image it
used, so an older co:op version you still run keeps its base. co:op never removes images you
created yourself, regardless of their tags.

### Reusing a devcontainer

If a repo already has a `.devcontainer/`, reuse its image as your base and add the agent layer on
top:

```dockerfile
FROM your-devcontainer-image          # the team's source of truth for the env
RUN npm install -g @anthropic-ai/claude-code@2.1.331 @openai/codex@0.171.0 @google/gemini-cli@0.71.1 \
      @agentclientprotocol/claude-agent-acp@0.111.0 @agentclientprotocol/codex-acp@2.11.0 \
 && curl -fsSL "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.92-linux-$(uname -m).gz" \
      | gunzip > /usr/local/bin/grok && chmod 755 /usr/local/bin/grok \
 && git config --system --add safe.directory '*'
USER <the devcontainer's non-root user>
# If that user's home isn't /home/node, run with COOP_HOME_IN_BOX=/home/<user>.
```

Reusing the image gives the agent your team's tools. What it can read also depends on what
you mount. VS Code Dev Containers normally shares the workspace when you use an image or
Dockerfile. A project `.env` can be readable through that mount even if Git ignores it.
You can [mount a narrower folder](https://code.visualstudio.com/remote/advancedcontainers/change-default-source-mount).

VS Code can also [forward a running SSH agent](https://code.visualstudio.com/remote/advancedcontainers/sharing-git-credentials).
That lets tools in the container use a loaded key while the key file stays on your computer.
With co:op, the [SSH agent stays outside by default](secrets.md#ssh-keys-and-agent-forwarding) and
[common secret files are hidden](secrets.md).

### What Claude Code can read on your Mac

On our Mac, Claude’s Bash tool could read the README in both sandboxes. It could also read `.env.coop-demo` in Claude’s native sandbox until we added a rule to block it. co:op hid the secret file by default.

| From Claude’s Bash tool | Built-in sandbox | co:op with filtered networking |
|---|---|---|
| Read the README | 21 bytes | 21 bytes |
| Read `.env.coop-demo` | 20 bytes | Permission denied |
| Reach example.com | Blocked | Blocked |
| Connect to the Mac’s SSH agent | Permission denied | No SSH agent socket |

> **How we tested it**
>
> We asked Claude’s Bash tool to count the bytes in both files, connect to `example.com`, and try the socket of an empty SSH agent. Neither sandbox had a rule allowing the website. For the second file check, we added `.env.coop-demo` to Claude’s `sandbox.filesystem.denyRead` setting.
>
> Both runs used the same Mac. The [commands, versions and output](../examples/sandbox/2026-11-24-shell-checks.txt) include the settings for each sandbox. Claude’s built-in `Read` tool has [its own permissions](https://code.claude.com/docs/en/sandboxing#what-runs-outside-the-sandbox).

[Try the file check with Claude Code](https://coop.dryga.com/claude-code-sandbox.html#shadow-secret) or [see the results for the other agents](coding-agent-sandboxes.md).

## Project services

Services such as databases run in separate containers alongside the box. None are added by
default. `coop init` asks which ones you want, or you can pass `--services postgres,redis`, and it
writes their configuration to `.agent/compose.yml`. In a project with filtered network access, it
also asks for a network rule for each service in `.agent/project.yaml`. Run `coop approve` once so
the box can reach them.

```bash
coop up                      # starts the configured Compose services, waits until ready
coop claude                  # the box reaches each service by its Compose name
coop down                    # stop services; stored data is kept
coop down --delete-volumes   # stop them and permanently delete their volumes (asks first)
coop init --services         # add another service to a project that already has some
```

An open box joins the services' private network. A filtered box starts the services its approved
rules name, so it needs no `coop up` first, and reaches each one only through its rule. Connect with
a URL such as `DATABASE_URL=postgres://postgres:dev-password@db:5432/app_dev`, and put it in
`agents/env`.

### Development and loop stacks

Your development services keep the same Compose project and data between runs. A loop gets its own
Compose project, network, volumes and published ports for the entire run. It reuses them across
task and provider retries, then removes them when the run ends. If a loop or `coop run` is killed
while its box runs, co:op removes the box and these services within seconds. An editor session's box
goes when the process running it dies, but its services wait for the next `coop acp`, loop or
`coop down` in that checkout, as does anything else left, such as from a loop killed between tasks.
That cleanup leaves alone the services of a session that is still running. Both stacks can run in
one checkout without sharing service data or ports. They still share the source files, so edits are visible through both
stacks' mounts.

Boxes in one checkout don't wait for each other to start services, and neither does `coop up`: a
start waits only for another start of the same stack. Docker mounts each project folder a service
binds through a volume bound to the checkout, and checks the path every time it starts the
container, so a folder swapped for a link out of the checkout fails to mount. Services need Docker
Engine 26 or later for this. Where co:op's [filesystem protection](secrets.md#filesystem-protection-contract)
can't run, a service start still waits until the other boxes in the checkout have stopped.

### Starting and stopping

When services are ready, `coop up` prints a message such as `✓ Services ready: db, redis`, using the
actual service names in the order your Compose file lists them, followed by each URL it published and the service and
container port it reaches, such as `http://localhost:43517 → web port 8080`. A filtered box moves
the services onto its private network, which turns those URLs off until you run `coop up` again;
co:op warns when that happens. If it can't read the
service list from Compose, it starts nothing. If a service exits or fails its healthcheck, `coop up`
names it as your Compose file does and shows the last lines it printed.

`coop down --delete-volumes` lists each of this project's volumes and its contents, then asks before
permanently deleting anything. The default answer is No, and `-y`/`--yes` confirms without a prompt.
Having no terminal never counts as consent. An `external: true` volume or a project file mounted
from the host is never deleted.

The next `coop up` or box launch applies changes to the Compose file, including stopping services
you removed, and `coop down` also stops those services. Each workspace gets a Compose project name
derived from its path, so repositories with the same folder name stay separate. If the Compose file
was deleted or no longer passes co:op's checks, `coop down` says so and removes the project's
containers by that name instead. It runs nothing from the file.

Agents can change data in services they can reach, so use disposable development databases.

Each project's `~/.cache` is a volume of its own that keeps downloads between runs, so one
project's box cannot change the modules another project's box uses. Forks share their project's
cache; isolated forks share one of their own. These volume names start with `coop-cache-`: list
them with `docker volume ls --filter name=coop-cache-` and remove one with `docker volume rm` when
you no longer need the project. Claude's MCP logs at `~/.cache/claude-cli-nodejs` are kept
separately: each run starts with an empty log folder.

### Volumes from outside the project

An `external: true` or custom-named volume may contain another project's data. When you run
`coop up` in a terminal, it shows the actual Docker volume name, which services will use it and
whether they can write to it, then asks you to approve access for this repository. The review also
shows the selected Docker daemon and, for an existing plain local volume, where it stores the data.

- Only plain local volumes are supported. co:op refuses a volume backed by a bind mount, driver
  options or a plugin. Mount an explicit repository path instead.
- co:op creates a missing custom-named volume as plain local storage only after you answer Yes.
- An approval does not automatically transfer to a different daemon or a replaced volume.
- Answering No or closing the input stops the command before Compose runs.
- Automatic box launches, filtered service containers and `coop up` without a terminal refuse
  these volumes, even if you approved them before.

Named volumes that belong only to this project need no approval prompt.

### Secret files in services

Services get the same secret hiding as the box, including when they mount the repo or one of its
directories. A mount of `.env`, `*.key` or a path hidden by `.coopignore` cannot expose its contents
to the service, even when the mount source is itself a hidden file, so an agent-written Compose file
can't pass those secrets to a container the agent controls.

If a service needs a hidden file, such as a generated development TLS key for Keycloak, mount
that individual file read-only with `:ro` or `read_only: true`. Run `coop up` in a terminal to
review the eligible files and approve them. Hidden directories stay protected, and so do files
that a writable mount can also reach. Use named volumes for data the service needs to change.

The approval is tied to:

- The exact Compose file you reviewed. co:op stores approval outside the repo, so an agent cannot
  update it by editing the file. After any edit, box launches hide these files until you
  approve again. co:op explains which files are hidden and why.
- This checkout's private identity. Copying the Compose file or its marker does not transfer
  approval to another checkout. An approval saved by an older co:op doesn't count until you renew it
  with `coop up`, and automatic starts hide these files until then.
- The exact files you reviewed. A new secret added under an approved directory mount stays
  hidden until you approve that file too.

When you approve secret files or outside volumes for a service, co:op also records the exact
local Docker image ID shown in the review and starts that image with pulling disabled. Changing
what a tag points to can't give a different image the same access without review.

- Run `coop up` in a terminal to review an updated local tag. If you decline, the old approval
  stays in place and this startup stops.
- If the approved image was removed, startup stops before creating a container. Pull the tag,
  then run `coop up` to review it again.
- Before asking for a first approval, co:op may pull an image that is not cached, using Docker's
  existing registry login. If you decline, the service gets no access: a declined volume stops
  startup, and a declined secret file stays hidden while the services start. The downloaded image
  stays in Docker's cache.

Services without access to approved secret files or outside volumes keep their normal image
update behavior.

co:op gives Compose a private Docker client configuration. It keeps the registry login details,
including a validated `DOCKER_AUTH_CONFIG`, but leaves out proxy credentials from your host
configuration so they cannot reach the services.

List the files your services need in the repo, so teammates can review the access
request before a service fails to start:

```yaml
# .agent/project.yaml — committed with the repo
services:
  require_real_files:
    - dev/keycloak/certs/generated/tls.key  # a generated dev TLS key Keycloak reads
```

The list helps reviewers recognize expected files, but does not grant access. An agent can edit
it, so co:op still asks you to approve the files. In that prompt:

- Files listed by the repo are marked as expected.
- Files the repo did not list appear first so you can review the unexpected access.
- Files added since your last approval are identified.

You must approve access separately on each machine.

New forks copy these files and their regular siblings that Compose binds from the parent when
present. Copying grants no service access. Before starting services, co:op refuses a missing bind
source by name; create the file or directory and retry. A requested real file must be a regular
file. Compose cannot create an empty directory in place of a missing source, and `coop down`
remains available when a source is missing.

### One URL inside and out

Some services, such as an OIDC issuer like Keycloak, need the same URL in your host browser and in
the app running inside the box. Give the service an `expose:` port in `.agent/compose.yml`:

```yaml
services:
  keycloak:
    image: quay.io/keycloak/keycloak
    expose: ["8443"]                     # coop publishes this to a stable, per-workspace localhost port
    labels:
      coop.service.scheme: https         # scheme for COOP_SERVICE_*_URL
```

co:op assigns a stable host port for each development workspace or loop run, so concurrent stacks
have separate ports. The host port listens only on loopback. Inside the box,
`https://localhost:<port>` reaches the same Keycloak service, so both sides use the same issuer URL
without `host.docker.internal` or broader network access. The box's command starts only after
these `localhost` ports accept connections; if one is still closed after about five seconds, the
box says which service on stderr and starts anyway.

The box receives `COOP_SERVICE_KEYCLOAK_URL=https://localhost:<port>`, using the scheme from the
label. Host tools can read every workspace's service URLs from the `services` field of
`coop fork ls --json`, keyed by `<service>:<port>`.

The scheme is the label's. A service with no label gets `postgres://` for a `postgres` image,
`redis://` for a `redis` image and `http://` for any other. co:op never wraps a service's traffic in
TLS, so `https` means the service serves TLS itself, and only its label can say so.

A service gets one variable. When it exposes several ports, such as a database and its admin page,
the variable names the first one listed, and the box still reaches every port. To name another
port, add a second label:

```yaml
    expose: ["5432", "8080"]
    labels:
      coop.service.port: "8080"          # COOP_SERVICE_*_URL names this port
```

The label must name one of the service's `expose` ports. The variable's name is the service's name
in capitals with every other character turned into `_`, so `auth-db` becomes
`COOP_SERVICE_AUTH_DB_URL`. co:op refuses a Compose file where two services with `expose` ports
would share a variable, such as `auth-db` and `auth.db`.

The same URL needs open egress. A filtered box reaches a service only through its approved rule, at
the service's name, so it receives `COOP_SERVICE_KEYCLOAK_URL=https://keycloak:8443`, with the same
scheme. The variable names the first `expose` port its rule allows. With a `coop.service.port`
label it names that port instead, and when the rule doesn't allow the labelled port the box gets no
variable for the service. The services it starts run on a private network
with no host port, so use open egress for a service your host browser must reach too.

### What a Compose file may do

co:op sends `.agent/compose.yml` to your host's Docker daemon to create the service containers, and
validates the file before `coop up` and before every networked box launch.

co:op accepts these service settings:

- an `image`
- inline `environment`
- named volumes or repo-relative binds
- `healthcheck`
- `depends_on`
- loopback-only published ports

co:op refuses settings that give a service access beyond the allowed project container and
explains which setting failed. These include:

- `privileged`
- `cap_add`
- a host bind like `/:/host` or `/var/run/docker.sock`
- `network_mode: host`
- `env_file`
- `build`
- a port published on `0.0.0.0`
- a symlink that points outside the allowed project path
- bind options that relabel host files or change mount propagation

A read-only session, such as an investigation or review, can still use service containers, but
every service mount of the repository must also be read-only, using `:ro` or `read_only: true`.
Otherwise the service could change files the agent is not allowed to write. The mount source must
already exist, because Compose can't create a host directory for a read-only session.

The file-approval rules above still apply. An agent can create `.agent/compose.yml` for you, but its
configuration must pass these checks before co:op starts it.

Where co:op's [filesystem protection](secrets.md#filesystem-protection-contract) can't run, stop any Compose
service that can write to the checkout before starting another service stack. co:op's error names
the writable mount and suggests `coop down`. co:op also refuses mounts nested inside a writable
service mount: on restart, Docker could open a path that the service had replaced.

co:op automatically starts only configurations within these restrictions. Run other
configurations yourself.

## Dev servers in your browser

When the agent builds a website in the box, you can open it on your machine. List the ports the
dev server listens on in `.agent/project.yaml`:

```yaml
serve:
  ports: [5173]        # what the server binds INSIDE the box
```

Each box for the repo (`coop acp`, `coop run`) maps these ports to stable host ports based on
the repo's path. The URL stays the same between launches and differs between projects, so one
Zed agent definition can serve all of them. When an ACP thread starts, co:op posts a browser link
for each port and for the [project services](#project-services) it starts. It also names problems
it found while starting, such as a saved sign-in that no longer works. Terminal runs print the
port links on stderr.

- The dev server must bind `0.0.0.0` inside the box (`vite --host`, `next dev -H 0.0.0.0` and so
  on), because a server on the container's localhost isn't reachable through the mapping. In an
  editor thread, co:op tells you when a server starts, with the command and the link, or warns you
  when the server is only on localhost.
- Ports bind to your localhost only, never the LAN.
- Publishing needs networking: `filtered` (the default), which publishes the port on the run's
  gateway, or `open`. See [restricted networking](networking.md).
- co:op skips a host port that is already in use and prints a note. `COOP_SERVE_URL_<port>` still
  carries the workspace's assigned URL for configuration and discovery.
- An editor session takes a port only while a server in its box listens on it, so a server on
  your host can use the same port the rest of the time. If the port is in use when the box server
  starts, the thread says so instead of posting a link, and the session takes the port when it frees.
- In an editor session the link always reaches the box the thread is using, including after you
  switch provider or account.
- A box restart (a credential switch, a rebuild) takes the dev server down with the old box. The
  URL stays the same, so run the server again.

## Keeping the box current

```bash
coop update              # self-update coop, then prepare this project's box image
coop update --self-only  # just upgrade the coop binary
coop update --box-only   # just prepare this project's box image
```

`coop update` prepares the image for the project's network mode, using the definitions of the
co:op version it installed. A filtered project keeps co:op's pinned client base, and an open or
offline project gets fresh OS packages. See [stable and fresh rebuilds](#stable-and-fresh-rebuilds).

If GitHub has a newer release, `coop update` downloads its versioned archive and checksum, verifies
the archive and replaces the `coop` binary atomically. If cosign is installed, it first verifies the
release signature, as `install.sh` does, and stops if the signature is missing or does not match.
The new binary takes effect on your next `coop` run.

When the binary is not replaced:

- A dev or source build, or a binary that is already current or newer, skips the self-update with a
  note and still prepares the image.
- If `coop` is installed somewhere it cannot write (a package-manager prefix), the self-update
  fails with an error that tells you to update co:op with the tool that installed it. `coop update`
  still prepares the image, then exits 1. `coop update --self-only` stops at the error.

### A newer co:op repairs its own box

If your installed co:op uses a different box definition from the current shared image, the next
interactive launch rebuilds that image before starting the agent. This can happen after
`coop update --self-only` or `go install`. The `Checking the Coop box` section names both versions
and ends with `✓ Box updated`. Filtered runs use the client image checked for filtered networking,
so they do not trigger this repair.

- A current image prints nothing.
- An old image with the same box definition gets a reminder to run `coop update` under that
  heading. co:op does not rebuild it without being asked.
- An image co:op did not build (`COOP_IMAGE`) is never replaced.
- If the repair cannot run because Docker is not answering, the launch stops there and says what to
  start before you repeat the same command.

### Stable and fresh rebuilds

| Command | Base image | Result |
| --- | --- | --- |
| `coop build` (stable) | fixed to a specific image digest | rebuilding uses the same OS and runtime |
| `coop update`, filtered project | co:op's pinned client base | the OS and runtime change only with a co:op release |
| `coop update`, open or offline project (fresh) | uses the current `node:24-bookworm-slim` image and rebuilds with `--pull --no-cache` | updates the OS packages and runtime to the newest available versions |

### Agent clients

All standard co:op boxes use the same fixed versions of the agent CLIs and ACP adapters, including
plain runs, filtered runs, loops, presets and editor sessions. These are the versions checked for
this co:op release, and co:op verifies Grok's binary against its checksum. Each client's own updater
is disabled, so the versions change only with co:op.

With open or offline networking, you can use other client versions in a custom image selected
with `COOP_IMAGE` or built from an `.agent/Dockerfile` on another base. Those clients are not
covered by the checks for co:op's own image. Filtered runs require co:op's fixed client base
and reject images that replace its clients.
