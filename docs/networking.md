# Filtered networking: what is supported

By default, a box uses filtered networking: it can reach its agent's AI provider and the
destinations you approved, and other connections are blocked. A box with no agent, started with
`coop run` or `coop shell`, reaches only the approved destinations. On Docker, a gateway enforces
these rules. On [Apple Container](#apple-container), a packet filter in the VM works with a
proxy on your Mac.

Filtering works on the network itself, so changing proxy settings can't bypass the rules. The same
rules apply to every tool in the box: the provider CLI, `curl`, an SDK or a subprocess. The
[provider broker](#provider-credentials-stay-outside-the-box) for API-key and subscription
accounts works behind the packet filter and doesn't replace it.

`coop net` and its commands show what runs in this project can reach, and what they reached:

```bash
coop net                       # what new runs can reach, and why
coop net check example.com     # whether a new run can reach it
coop net blocked example.com   # its block and the rule to add
coop net runs                  # recorded runs
coop net --help                # every network command
```

## Allow one website

Add a rule for the site under `box.egress_rules` in the project's `.agent/project.yaml`:

```yaml
box:
  egress: filtered
  egress_rules:
    - to: {domain: "api.github.com"}
      protocol: tls
      ports: [443]
```

Then run `coop approve` on the host, read the request and answer `y`:

```text
Review the requested project access.

Why approval is needed:
  Network rules are not approved yet.

NETWORK ACCESS
  Filtered: only approved network traffic is allowed.

NETWORK RULES (+ new)
  + api.github.com:443 · TLS
Approve this access for new runs and running editor sessions? [y/N] y
✓ Approved for new runs and running editor sessions
```

New runs can reach `api.github.com` over HTTPS, but not its subdomains or other ports. A `tls` rule
approves the whole host: the box can send it any request, with any method and path, and on a host
that many accounts share, such as a storage service, that includes accounts that aren't yours.
Everything else stays blocked:

```text
$ coop run -- curl -sS -o /dev/null -w '%{http_code}\n' \
  https://api.github.com/
200
$ coop run -- curl -sS -o /dev/null -w '%{http_code}\n' \
  https://example.com/
curl: (6) Could not resolve host: example.com
000
```

A registry can receive a publish request over that connection. The registry decides
whether to accept it. To let a package manager download with a project token, review
the [requests that may use the token](secrets.md#which-requests-a-line-allows) in
`coop approve`. A download rule for the token gives it no permission to publish.

`coop net check <url>` answers the same question without starting a box. For a blocked site, such
as `https://example.com`, it prints the rule to add:

```text
✗ example.com:443 is blocked — no approved rule allows it.

Add this rule under box.egress_rules in .agent/project.yaml:

  - to: {domain: "example.com"}
    protocol: tls
    ports: [443]

Then run:
  coop approve
```

To allow a site for a single run, see [access for one run](#access-for-one-run).
[Asking for access](#asking-for-access) explains how approval works.

## Network modes

In the desktop app, select the project and open **Network → Network settings**.
While a request waits for your approval, that button shows the count, such as
**1 pending approval**.
Choose the mode and whether to **Let agents use this project's databases and services**. The preview lists any
rules the change removes. When the mode change is the only permission to review,
**Save and approve** updates `.agent/project.yaml` and approves the change for
new runs and running editor sessions. **Save only** and **Save settings** just
update the file. If the permissions change or include other requests, co:op
shows a separate review. Declining leaves the saved file in place.

For a project without extra destinations or services, Filtered works without
adding rules. If a Compose file lists services this box can skip, clear **Let agents use
this project's databases and services**. This sets `box.network` to `false` and removes service rules
while keeping other filtered rules. Open and Offline remove all filtered rules.
Offline also prevents the agent from reaching its provider.

The CLI offers the same preview. For example, `coop net settings --json filtered off`
shows the change and its digest. A matching mode review also includes
`approval_digest` for `coop approve`. Save the file edit with
`coop net settings --apply <digest> filtered off`, then use `coop approve` for
any pending permissions.

Every box uses filtered networking unless you or the project choose another mode, even outside a
co:op project. `coop init` writes `box.egress: filtered` into new projects and leaves an existing
project file unchanged. When the mode comes from the default, the run's
`Configuring network access` section starts with
`Filtered by default.`

| Mode | What the box can reach |
| --- | --- |
| `filtered` | its agent's provider and the destinations you approved. The default. |
| `open` | everything: all network traffic is allowed |
| `offline` | nothing: networking is off |

The command line, `COOP_EGRESS` and the project file use the same three words:

```bash
coop claude --egress open     # this run
export COOP_EGRESS=open       # runs started from this shell
```

```yaml
# .agent/project.yaml: this project, after coop approve
box:
  egress: open
```

Where you set the mode decides which runs it applies to:

- For a single run, use `--egress open` or `--egress offline`. The project's network rules don't
  apply to that run, approved or not, and its `Configuring network access` section says
  `This project's network rules do not apply to this run.`
- For all your runs, set `COOP_EGRESS`. `COOP_EGRESS=offline` keeps a run offline unless you pass
  `--egress`. For `filtered` and `open`, a project's saved approval takes precedence over
  `COOP_EGRESS`, and the run shows a warning.
- For one project, set `box.egress`. `COOP_EGRESS` overrides it, with a warning when that allows
  more than the project sets. A project set to `open` needs your approval on the host.
  After you approve a project, a changed `box.egress` needs your approval again, with or without
  `COOP_EGRESS`.

## Apple Container

On [Apple silicon](install.md#container-runtimes), `coop net setup` builds the managed client
image and a Linux kernel with the BPF filesystem hooks co:op needs. The first build takes
several minutes. co:op verifies the kernel digest and the client and init images before use.
Run `coop doctor` to check the installation. In a co:op source checkout,
`make apple-runtime-e2e` runs the service, lifecycle, filesystem, SSH, task and
client probes in real VMs. It needs the managed images from setup. The probes
use temporary projects and test keys. They reach the internet to fetch images and
check HTTPS, and make no calls to language models. For a report that fails on unexpected
skips, run `COOP_RUNTIME=container make live-qualification OUT=/tmp/coop-apple-check`.

Each box boots its own VM. Before the entry point runs, co:op installs the filesystem policy,
checks the mounted sources again and applies the process limit. This also protects files
created after startup. The Mac keeps provider credentials, the task server and the SSH
signing agent. A private socket carries requests to them.

With filtered access, co:op checks the TLS server name even when a client ignores
`HTTPS_PROXY`. The guest redirects direct connections on approved TLS ports to
the host over a private socket. co:op checks the original port and the name,
resolves the name over HTTPS and refuses private addresses and host interfaces.
Try `coop run --allow-domain example.com -- curl --noproxy '*' -fsS https://example.com`.

A packet filter inside each VM blocks other traffic unless a rule grants a specific
address, protocol and port. Service names resolve to the project's running instances.
co:op reads the project's Compose file and starts those services with Apple Container.
Use `coop up` and `coop down` as usual.

Each filtered run starts its approved services on a private network. A service can
reach approved HTTPS destinations directly or through its own proxy. The network
log names the service that made the request. Services have no access to the
agent's credentials. co:op tracks each launch separately so recovery can remove
an interrupted run's services and network while preserving session data.

Use `coop net runs` and `coop net inspect` to see host proxy activity and guest packet
counts. If a VM exits before the final counters arrive, co:op keeps the measured totals
and marks the record partial. `coop net recover` checks the installation, supervisor and
run identity before removing an interrupted run.

A project Dockerfile needs an explicit `coop build`. Review its context first. Builds
have network access. co:op checks the resulting layers and refuses changes to the locked
client paths. Changed inputs require a new build.

## Setting up a host

Before your first filtered run on Docker, co:op runs five checks that Docker can
enforce the network rules. Runs start only after all five checks pass. Later runs skip the checks while
the saved results are still valid. You still need to [approve](#asking-for-access) what each
project can reach.

The checks use co:op's pinned gateway and client images with the selected Docker daemon, and
co:op builds those images if needed.

Run `coop net setup` to do these checks ahead of time:

- before an unattended run
- after upgrading Docker or co:op
- when troubleshooting network setup

On a host that is ready, it prints:

```text
Setting up filtered networking using Docker 29.4.0 on linux/arm64.
The gateway and client images are already available and will be reused.

Checking filtered access:
  ✓ approved TLS access to example.com works
  ✓ unapproved domains are blocked
  ✓ direct IP connections cannot bypass domain rules
  ✓ the cloud metadata address is blocked
  ✓ DNS does not resolve unapproved domains

✓ All 5 checks passed. This host is ready for filtered runs
```

If a check fails, co:op shows the error and the checks that passed before it. The output ends with
`✗ this host is not ready for filtered runs` and `No setup was saved`.

If you press Ctrl-C during the checks, co:op stops them and removes what they set up. A launch
prints `Stopped before the box started.` and exits `130`. `coop net setup` prints
`Setup stopped. No setup was saved.` and exits `130`.

### Fleet workers and Docker-in-Docker

A worker accepts filtered jobs only after `coop net setup` passes, because session API requests
don't build images or run these checks. Run the command as the worker's OS user, using the same
Docker endpoint and network state directory as the worker. If setup fails, don't retry the jobs
with open networking. Before accepting a job, co:op checks that the saved results still match the
daemon, runtime requirements and exact images in use.

Filtered runs need:

- a Linux Docker daemon running as root, on amd64 or arm64. Rootless Docker and daemons with
  user-namespace remapping aren't supported.
- access to that daemon through a local Unix socket
- a Docker CLI and a matching Buildx plugin that work together through `docker build`. Buildx
  alone isn't enough: Debian bookworm's Docker CLI 20.10 doesn't pass that command to the plugin.
- Docker Engine 28 or later, for project services only

With Docker-in-Docker (DinD), mount the worker's state and temporary directories at the same
absolute paths in the daemon container. Never mount the Docker socket into the agent's container.
Docker CLI 27.5.1 with Buildx 0.20.1 is a supported pairing for a DinD daemon running Docker
27.5.1, except for project services.

## Supported today

A rule has a destination under `to:`, a `protocol:`, and its `ports:` or, for ICMP, its `types:`.
[Allow one website](#allow-one-website) shows a complete rule. These are the kinds of rule:

| Rule | Meaning | Enforced by |
| --- | --- | --- |
| `to: {domain: "api.example.com"}` · `protocol: tls` · `ports: [443]` | that exact host name over TLS on port 443 | the gateway checks the visible SNI and routes to a validated IPv4 address |
| `to: {domain: "*.example.com"}` · `protocol: tls` · `ports: [443]` | one label under that domain (`www.example.com`), but never the bare domain and never `a.b.example.com` | the same hostname check applies to DNS requests and the SNI |
| `to: {domain: "dns.google"}` · `protocol: tls` · `ports: [853, 8443]` | that host name over TLS on those ports, and on no other | the gateway redirects only those ports, then checks the original port that the kernel reports |
| `to: {ip: "10.42.8.12"}` / `to: {cidr: "10.42.9.0/24"}` · `protocol: tcp\|udp` · `ports: [...]` | raw TCP or UDP to those IPv4 addresses on those ports | an nftables rule allows the traffic and keeps its own packet and byte counts |
| `to: {ip: ...}` / `to: {cidr: ...}` · `protocol: icmp` · `types: [echo-request]` | IPv4 ping to those addresses | an nftables rule allows echo requests, and conntrack allows the replies |
| `to: {service: "db"}` · `protocol: tcp` · `ports: [5432]` | one of this project's Compose services | co:op reads the service container's exact IP address from the runtime at launch |
| `serve: {ports: [3000]}` in `.agent/project.yaml` | the host browser, and the project's other filtered boxes, reach the box's dev server | co:op publishes the port for your browser and lets [other boxes in the project](#the-projects-own-dev-server) reach the server |

In a filtered run, `COOP_RUN_ARGS` and extra runtime arguments accept only:

- bind mounts, with `-v`, `--volume` or `--mount type=bind`
- `-e KEY=VALUE`
- `--label KEY=VALUE`
- `--storage-opt size=8G` on Docker, once in `COOP_RUN_ARGS` only

```bash
export COOP_RUN_ARGS="-v $HOME/data:/data:ro -e LOG_LEVEL=debug"
```

co:op refuses any other flag and quotes it in the error. co:op's own tracking labels take
precedence over your labels with the same key.

To limit a Docker box's writable layer, set `COOP_RUN_ARGS="--storage-opt size=8G"`.
Choose a positive size in whole 4 KiB blocks. Check [Docker's storage driver requirements](https://docs.docker.com/reference/cli/docker/container/run/#set-storage-driver-options-per-container---storage-opt)
first. If Docker refuses the size or reports a different limit, co:op stops before
running the agent. Mounted projects, caches, temporary filesystems and service
containers have separate storage.

## Provider access

Each agent gets access to the provider endpoints its client needs, for the account's sign-in
method:

| Agent | Hosts a filtered run reaches |
| --- | --- |
| `coop claude` | `api.anthropic.com`, `mcp-proxy.anthropic.com` (the claude.ai connectors a login has on by default) and `downloads.claude.ai` (the plugin marketplace). An API-key account reaches no connectors |
| `coop codex` | `chatgpt.com`. An API-key account also uses `api.openai.com` |
| `coop antigravity` | `daily-cloudcode-pa.googleapis.com` and `www.googleapis.com`. A Gemini API key uses `generativelanguage.googleapis.com` instead |
| `coop grok` | `cli-chat-proxy.grok.com` and `code.grok.com` |

co:op renews sign-ins on the host, so a run never reaches the token hosts (`platform.claude.com`,
`auth.openai.com`, `oauth2.googleapis.com`, `auth.x.ai`). The box of `coop login` reaches them.

`coop net check api.anthropic.com` shows which agent's provider access allows a host:

```text
✓ api.anthropic.com:443 is allowed by Claude's provider access.
```

Provider rules don't include release feeds, package registries, update checks or telemetry
(`raw.githubusercontent.com`, `registry.npmjs.org`, `api.github.com` and the Datadog intakes).
co:op disables this traffic through each client's settings inside the box, and the clients'
settings on your host stay unchanged. Updates are also disabled in co:op's images, so clients can't
update themselves even when their home folders aren't mounted.

| Client | In the box | Update switch in co:op's image |
| --- | --- | --- |
| Claude | runs with `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` and `DISABLE_UPDATES=1` | `DISABLE_UPDATES` |
| Codex | reads a generated `config.toml` that sets `check_for_update_on_startup = false`, `analytics.enabled = false` and the `otel` exporters to `none`, in addition to your own settings | `/etc/codex/managed_config.toml`, which also turns off the background server, its updater and remote feature checks (`statsig_gates`) |
| Antigravity | has no setting for its updater, and none for telemetry outside editor sessions, which start it with `--disable-telemetry` | none: `agy` is installed in a folder the box user can't write, so its updater skips, and co:op never allows the update host |
| Grok | runs with `GROK_TELEMETRY_ENABLED=false` and `GROK_DISABLE_AUTOUPDATER=1` | `GROK_DISABLE_AUTOUPDATER` |

A run that only answers a prompt should produce no blocked requests from these background
features. If the agent or your project requests one of these hosts directly, co:op records the
blocked request as usual, and you can inspect it and approve access.

Antigravity is the exception: outside editor sessions it sends telemetry to `play.googleapis.com`.
Filtered networking blocks these requests and records them. With open networking the
[provider broker](#provider-credentials-stay-outside-the-box), which is agy's proxy, refuses them,
so the telemetry doesn't reach Google either.

Grok may also ask whether it can keep your coding data. That choice is stored on your Grok account,
not in the box, so co:op doesn't set it. A box can't save it either: the
[provider broker](#provider-credentials-stay-outside-the-box) passes only the requests Grok needs
to run, and co:op records the refused one. Set the choice in Grok outside co:op.

## Provider credentials stay outside the box

In open and filtered runs, a broker outside the box adds your credentials to provider requests.
Both runtimes support API keys, OAuth and subscription accounts.
The broker accepts requests only for the selected providers and accounts,
and the provider folders mounted into the box never contain reusable credentials.

co:op accepts some credentials and refuses others:

| Credential | In a run |
| --- | --- |
| `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY` | supported |
| a Google sign-in made with `coop login antigravity` | supported |
| alternate token variables, `XAI_API_KEY` | refused, instead of exposed |
| Vertex AI and Gemini Enterprise accounts | not supported |
| a custom provider base URL | refused |
| [OpenRouter or your own server](agents.md#other-inference-servers) | supported |

The host can refresh credentials during a long run without restarting the client. Removing or
replacing an account stops the old run from using it. A fallback list can include both API-key and
subscription accounts.

A preset can give [Codex helpers](agents.md#fallback-ladders) different accounts. The agents
in the box can use all the accounts selected for that run. Run agents in separate boxes if
they shouldn't trust one another.

Offline runs receive no provider keys and don't start a broker. Online runs use a private
socket on Apple Container. On Docker they need an ordinary bridge or a project services
network. Host networking and arbitrary joins to another container's network prevent brokering.

### How the provider broker works

Clients keep using their original provider URLs. co:op's adapter for each provider lists the origins
and routes its client may use. A private loopback listener handles TLS for those origins. The
listener checks each request's path, method and query, then adds the selected account's credentials
before forwarding the request. Requests to undeclared routes on those origins are blocked. Other
origins follow the run's open or filtered network rules.

Only that run receives the broker's certificate authority, and co:op never installs it on the host
or in a global trust store. The broker still verifies the provider's TLS certificate.

On Docker, a separate container with no Linux capabilities holds the short-lived credential snapshot. The box
joins that container's network namespace after co:op inspects the container, but can't read the
private snapshot or the CA signing key. When the run stops, co:op removes that container, so
nothing can reach the broker. If the host stops renewing or publishing snapshots, they expire and
the broker refuses access. Filtered runs keep their approved network rules, and co:op still records
which traffic came from the box. Open runs still allow ordinary outbound traffic.

## A client's own downloads

A client may need to download public files as well as call its model API. For example, Codex
fetches its curated plugin store from chatgpt.com and github.com whenever an API-key run starts,
and Claude Code registers its official plugin marketplace from downloads.claude.ai on a new
Claude home's first interactive start.

These downloads use credential-free broker routes, which send no credentials and reject any that
the box supplies. The routes allow only the exact requests that the provider's adapter lists,
including their query strings, and refuse redirects. For Codex, these are:

| Host | Request lines |
| --- | --- |
| chatgpt.com | `GET /backend-api/plugins/featured?platform=codex` |
| github.com | `GET /openai/plugins.git/info/refs?service=git-upload-pack` and `POST /openai/plugins.git/git-upload-pack` |

The github.com lines fetch one public repository and never push. The same discovery path with
`service=git-receive-pack` isn't in the list.

For Claude Code, a filtered run allows two requests on downloads.claude.ai:

| Host | Request lines |
| --- | --- |
| downloads.claude.ai | `GET /claude-code-releases/plugins/claude-plugins-official/latest` and `GET /claude-code-releases/plugins/claude-plugins-official/<sha1>.zip` |

The broker checks that `latest` returns a 40-character SHA-1 commit hash before allowing that
commit's ZIP archive. Binary updates and other paths on downloads.claude.ai follow the project's
network rules. Claude's fallback repository on github.com also needs an approved rule in filtered
mode.

At startup, Codex also copies the plugins installed on your ChatGPT account, downloading each one
from `sdmntpr*.oaiusercontent.com`. Those hosts serve every ChatGPT user's uploaded files, so a
filtered box never allows them. The box's broker asks chatgpt.com for the installed-plugin list
without download links, so Codex has nothing to fetch and your account's plugins don't sync into a
filtered box. The curated store isn't affected, and an open box downloads your plugins as usual.

## MCP servers

### Filtered runs

A filtered run takes a remote MCP server only when its `url` is a plain `https://` address on port
443, with no user name, password, query string, fragment or `${…}` variable. Otherwise the launch
stops and names the server. Change its URL, or start the run with `--egress open`.

Bearer tokens for MCP servers stay outside filtered boxes. When a server in your MCP configuration
uses `bearer_token_env_var`, as `sentry` does in this `~/.config/coop/agents/mcp.json`, co:op adds
a route for it to the run's broker:

```json
{
  "mcpServers": {
    "sentry": {
      "type": "http",
      "url": "https://mcp.sentry.dev/mcp",
      "bearer_token_env_var": "SENTRY_TOKEN"
    }
  }
}
```

The MCP configuration inside the box points to that route's loopback listener and uses
`COOP_MCP_TOKEN_<n>`, which holds a fake value in place of `SENTRY_TOKEN`. The fake value works
only for that server and that run, and the broker adds the real token when it forwards the
request.

The route allows only the server's exact URL path and the methods MCP uses: POST, GET and DELETE.
The route waits for long tool calls to finish. The agent can't bypass the broker by connecting
directly to that server's host.

Your token variables never enter a filtered box. This applies to every variable the default
`~/.config/coop/agents/mcp.json` or your `COOP_MCP_FILE` reads a secret from, whichever file is
active and even with MCP turned off, because the env file holds those tokens either way. A
session's ACP adapter receives the fake value too. Tools supplied by a remote session's
controller use the same route, restricted to the server's exact path.

The launch stops in three cases:

- One of these files exists but co:op can't read it. The error identifies the file.
- A token is missing. The error identifies the server and says to set the token in `agents/env`.
- A token variable is passed with `-e`.

### Legacy SSE servers

Legacy SSE servers need broader access because they choose a message endpoint during each
connection. co:op allows `GET` on the stream's path and `POST` on any path at the same host. Other
hosts and methods are blocked, and the broker still sends only one secret header. The credential
still stays outside the box.

Use a server's streamable HTTP URL when it offers one. The launch lists the servers that use legacy
SSE and says to ask for a streamable HTTP URL.

Some legacy SSE servers return a full endpoint URL instead of a path, and the client then posts
directly to that URL, bypassing the broker. Filtered networking blocks that request. With open
networking, the request carries only the fake value, so authentication fails without exposing
the real token. Such a server works only through its streamable HTTP URL.

### Offline runs

An offline box can't reach remote MCP servers, so co:op removes them from its MCP configuration.
The launch reports: "MCP servers that need network access are left out: …". Local command servers remain
available, and the token variables stay outside the box, as in a filtered run. An offline remote
session's editor adapter also receives only the local servers.

### Open runs

With open networking, the box connects directly to the internet. On Apple Container, your Mac
adds supported MCP credentials when it forwards a request to the configured server.

On Docker, if a remote MCP server needs a secret, co:op starts a helper from the
gateway image (`coop-net broker`), which it builds on first use. The helper joins the box's network,
and co:op adds a hosts entry so the box can find it. The helper:

- runs without privileges: `--cap-drop ALL`, uid 65532, a read-only root and 256 MB of memory
- has the label `coop=broker` and the box's supervisor labels
- exits with the `coop` process that started it, even after a crash. Box cleanup removes any
  helper that remains.

Inside the box, each brokered MCP server points to `http://coop-broker:<port>`, where the port is
15580 plus the server's index. The box sends a fake value, and the helper replaces it with the
real credential and connects only to that server's host.

The box talks to the helper over plain HTTP on the container network. If the project has no
co:op-managed network, the helper uses Docker's default bridge, which is shared with other
containers that have no assigned network. On that bridge, only the fake value gives access to the
credential. The fake value is a random 256-bit value created for the run and accepted only by its
own listener for its server's route. co:op controls the helper's hosts entry and rejects any
`--add-host` argument that would replace it.

Remote sessions with open networking also use the helper for tools the controller provides.

The MCP helper is separate from the provider broker used in open and filtered runs. The helper
allows exact paths for streamable HTTP and the same-host routes described above for legacy SSE.

The following servers still run with their secrets inside the box, and the launch lists each one:

- a server whose secret is in two places, or whose secret header is anything other than literal
  text followed by one variable reference
- a server whose URL isn't plain `https` on port 443
- every server when Docker cannot reach the helper because your runtime arguments include
  `--network none` or `--network container:…`. This happens only when
  co:op has no sign-in or API key for the agent. With one, such a run doesn't start, because the
  [provider broker](#provider-credentials-stay-outside-the-box) needs the same network.

## API secrets

Your app can use a real API token on the requests you approve while the box holds only a fake
value. See [API secrets](secrets.md#api-secrets), which has an example for `gh api`.

## SSH

A filtered run can reach the SSH servers that `box.ssh` or `--ssh` allow, such as
`deploy.example.com`, without a network rule:

```yaml
box:
  ssh:
    - host: deploy.example.com
      user: deploy
```

```bash
coop claude --ssh deploy.example.com   # one run, after you confirm
```

In the desktop app, **Loadout** lists the SSH servers of every project, with their sign-ins and
refusals. You can add, change, test and delete one there; each project then asks for approval.

When `ssh` in the box connects, co:op's gateway checks the host name and port against that list,
resolves the host name and connects only to a public address. The box still can't reach the
server's address directly. This works for anything that reads `/etc/ssh/ssh_config`, such as `ssh`
and git.

The gateway refuses:

- a server that isn't on the list: `coop: github.com:22 is not in box.ssh`
- an IP address: `coop: SSH hosts are reached by name`
- a host name that resolves only to private addresses

To reach a server on your own network, use an open run, which connects directly. In both modes,
co:op signs only sign-ins to the approved servers. `coop net blocked github.com` explains a
refusal and shows the `box.ssh` entry to add. See
[SSH keys](secrets.md#ssh-keys-and-agent-forwarding) and the
[`box.ssh` fields](configuration.md#ssh-hosts-boxssh).

## Project services

A filtered box reaches a project service, such as a Postgres database, only through a `service:`
rule that you approved:

```yaml
box:
  egress_rules:
    - to: {service: "db"}
      protocol: tcp
      ports: [5432]
```

`coop init --services` adds a rule for each service it sets up, so one `coop approve` lets the box
reach them:

```bash
coop init --services postgres   # the db service and the rule above
coop approve
```

co:op rejects `box.network: true` without a `service:` rule, and `coop net` shows the same
refusal with the rules to add.

For any other Compose file, `coop approve` lists the services and their ports and asks once whether
to add and approve their rules:

- If you answer yes, `coop approve` writes the rules under `box.egress_rules`, keeping the file's
  comments and order. If you answer no, nothing changes.
- A yes approves only those rules. If anything else the approval covers changes while the question
  waits, such as `box.secrets` or an approved `box.ssh` host, the command names the change and
  approves nothing. The added rules stay in the file, and the next `coop approve` reviews them with
  the change.
- A service that declares no TCP port gets no guessed port. You need to finish its rule yourself.
- With no terminal, the command asks nothing and writes nothing. The command shows the rules and
  `box.network: false`, and exits non-zero.

Approving a `service:` rule also approves the Compose definition you reviewed, and each launch
compares that definition with the current file. Changing `db:` to use a different image or network
setup requires another approval. Changing an unrelated service doesn't. If the definition changed,
the launch stops and tells you how to review it. `coop net` lists the change under
`⚠ New runs need your approval` as
`The Compose service "db" changed after its network access was approved.`

A filtered run starts the project services it needs without waiting for other boxes, except where
co:op's filesystem protection can't run (see [Project services](box.md#project-services)). Each
loop run and editor session gets its own Compose project, network and volumes. A run started
directly uses the project's development stack.

The box reaches only the services co:op starts for it, so it won't start with `COOP_AUTO_UP=0` or
`box.auto_up: false` while its approved rules include a `service:` rule. Unset the setting, or
remove those rules and run `coop approve`.

For each service a rule allows, the box gets `COOP_SERVICE_<NAME>_URL`, such as
`COOP_SERVICE_DB_URL=postgres://db:5432`:

| Part of the URL | Comes from |
| --- | --- |
| port | the first `expose` port a rule allows, or the one in the service's `coop.service.port` label |
| scheme | the service's `coop.service.scheme` label, else the scheme of an image `coop init` writes (see [`coop.service.scheme`](box.md#one-url-inside-and-out)), else `http` |

The gateway never wraps a service's traffic in TLS. See
[one URL inside and out](box.md#one-url-inside-and-out).

On Docker, before a filtered run starts, co:op recreates each of those services and its dependencies on an
internal network owned by the project. The services can talk to each other but have no direct
internet connection. Docker gives your computer no address on that network, so a service can't
reach anything listening on your computer. This needs Docker Engine 28 or later, and with an older
Docker, filtered runs refuse to start services. Docker's DNS server on this network resolves only
service names. The filtered box sends its own DNS requests only to the gateway.

The services reach the gateway through the standard HTTPS proxy variables. The gateway forwards
requests only to host names that a `tls` rule allows, after checking the host name in the actual
ClientHello. Removing the proxy variables disconnects a service from the internet and doesn't
bypass the gateway.

Allowed and blocked external requests appear in `coop net watch`, `inspect`, `blocked` and the JSON
views, labeled with the Compose service they came from. Direct traffic between services stays on
the internal network and isn't reported as external traffic.

## Another project's dev server

A project that [uses another project's dev server](box.md#using-another-projects-dev-server)
reaches it over a private network, not through your computer, and needs no rule for it: the
dependencies you approved with `coop approve` are the grant.

On Apple Container, co:op checks each approved project pair and port before connecting to the producer.
On Docker, co:op makes one internal network for each pair of projects, the consumer and the producer.
Docker gives your computer no address on it, and it has no route to the internet and no IPv6, so
it needs Docker Engine 28 or later. Only two kinds of box join it: the consumer's boxes, and the
producer's box that holds the producer's [stable serve ports](box.md#dev-servers-in-your-browser),
such as the one `coop up --serve` runs, which joins at a fixed address. No other project's box and
no Compose service is on it.

On that network, a filtered box allows only what the approved dependencies name:

- A consumer's box may connect to the producer's address on the container ports the consumer's
  variables name, and nowhere else on the network. Replies come back only on those connections.
- A producer's box accepts connections from the consumers' addresses only on those same serve
  ports, and may not open a connection into the network.

The box joins the network after the gateway's rules are in place, and the network's subnet is in
the box's protected ranges, so these two rules are the only way across it. A filtered box that
can't join the network as planned doesn't start: without the network, its connections to the
producer's address would leave through Docker's default network.

Only a filtered box sets these limits. When both boxes run with open networking, the network has
no port or direction limits: the producer's box can connect to any port a consumer's box listens
on, and pass traffic between its consumers. A filtered consumer of an open producer reaches
whatever the producer's dev server reaches or forwards, such as a proxy to the internet. Run the
producer filtered to limit it to the mapped ports and its own rules.

A change to the approval reaches a box when the box starts. After you withdraw a dependency, a
running producer's box stays on that consumer's network and accepts its connections until it
restarts. The producer's box joins the network of every consumer approved on this computer,
whether or not one is running, so a consumer that starts later reaches it without a restart. Each
network holds a subnet from Docker's address pool until `coop down` removes it.

## The project's own dev server

The project's other boxes reach [its own dev server](box.md#the-dev-server-in-the-projects-other-boxes)
the same way, with no rule and no approval: the project's own `serve.ports` are the grant. co:op
makes an internal network for each checkout and network mode. The checkout's boxes join it, and so
does the box that holds the checkout's stable serve ports, at the fixed address. No other
project's box, and no fork's, is on it. A filtered box allows the same two things as above: its
connections to the serve box on the serve ports, and, in the serve box, connections from the other
boxes on those ports.

A filtered box joins only the network for filtered boxes, and only a filtered serve box joins that
one. An open dev server runs code the agent can change with no network limits, so a filtered agent
that could call it could reach whatever that code reaches. A filtered serve box also joins the
network for open boxes, which gains them nothing they didn't have.

Each box of an editor session joins these networks as a serve box would, at an address Docker
picks, and its gateway allows the same connections in. The box that the session's link reaches,
while its dev server runs, moves to the fixed address, and moves back when the link moves on. A
box that can't join still starts: its gateway allows only connections in from the network, so
being off it opens nothing.

co:op removes such a network when its last box ends, unless another box is about to join it. The
daily cleanup removes the empty networks, these and the ones for another project's dev server, of a
checkout that has been missing for 30 days.

## TLS ports and localhost

A `tls` rule isn't limited to port 443. The rule lists its ports, such as `[443]`, `[853]` or
`[443, 8443]`, and the gateway redirects only those. The gateway reads the original destination
port from the kernel's `SO_ORIGINAL_DST` record, so the client can't choose a different port after
the redirect.

A request to an unlisted port is blocked and recorded with its port number. With the
`api.github.com` rule from [Allow one website](#allow-one-website),
`coop net check api.github.com --port 8443` prints:

```text
✗ api.github.com:8443 is blocked — no approved rule allows it.

Add this rule under box.egress_rules in .agent/project.yaml:

  - to: {domain: "api.github.com"}
    protocol: tls
    ports: [8443]

Then run:
  coop approve
```

Connecting directly to the gateway's TLS listener is also blocked and counted, because that
connection has no original destination port.

You can run a test server on `127.0.0.1:3000` and use `curl` to reach it inside the box. This
traffic stays inside the box's network namespace and never reaches your host or the gateway. The
exception is Docker's DNS address, `127.0.0.11`, which is blocked so the box uses only the gateway
for DNS.

## Your project's image

You can use your own project image in filtered mode if its `.agent/Dockerfile` starts with
`ARG COOP_BASE_IMAGE=coop-box` / `FROM ${COOP_BASE_IMAGE}`. The base image uses the non-root box
user. To install packages, put `USER root` before the installation commands and `USER node` after
them:

```dockerfile
ARG COOP_BASE_IMAGE=coop-box
FROM ${COOP_BASE_IMAGE}
USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client
USER node
```

Review the Dockerfile and the files it copies, then build the image on the host:

```bash
coop build --egress filtered
```

Plain `coop build` does the same when the project's effective network mode is filtered. The review
matters because the build runs project instructions with ordinary Docker networking: `--egress`
selects the image to build and doesn't filter traffic during the build. co:op uses its client
image as the base and tags the result `coop-<repo>-<path hash>-filtered:<hash>`. The build then
saves approval for the image's exact inputs outside the agent's mounts. If saving approval fails,
the command fails even if Docker finished the build.

A filtered launch uses only a project image built from files you approved by running `coop build`:

- If the image is missing or the clients changed, co:op rebuilds those same files without asking.
  The rebuild works on a private snapshot, which co:op first compares with your approval, and
  fetches again whatever the approved Dockerfile fetches.
- If the build inputs changed, co:op asks you to review and rebuild, and `coop update` leaves that
  to you too. Build inputs include copied scripts and file modes, but not the secrets and Git
  metadata that co:op leaves out of the build. The message lists the files that changed, or says
  that only a build setting or co:op's own client image did.

Because co:op rebuilds only files you approved, an agent can't use a build's ordinary networking
by editing the build files.

With open networking, an editor connection may build a missing image, and a run warns when the
build inputs have changed but keeps using the old image until you run `coop build --egress open`.
Offline launches don't build project images automatically. co:op may still prepare its own embedded
base, gateway and client images, but those builds don't run instructions from your repository.

A change to any file in the build context asks for another build, even a file the Dockerfile never
copies, and `coop build` warns when the context holds many such files. To keep unrelated edits from
requiring a rebuild, list the files this image doesn't build from in
`.agent/Dockerfile.dockerignore`, or in `<path>.dockerignore` for a Dockerfile you set with
`box.dockerfile`. This file's rules take precedence over the root `.dockerignore`.

For a toolchain-only image, exclude everything with `**` and add `!path/to/input` for each file
the Dockerfile copies. This one is for a Dockerfile that copies only `.tool-versions`, and
`coop init` writes it beside the Dockerfile it generates:

```text
# .agent/Dockerfile.dockerignore
**
!.tool-versions
```

- Excluded files are still present in the running box through its repository mount.
- The Dockerfile and the active ignore file always count as build inputs.
- A `!` exception can't include secrets, Git metadata, generated output or `.agent/project.yaml`.
  co:op leaves all of these out.

`.agent/project.yaml` is never a build input, with or without an ignore file. Adding a network rule
needs `coop approve` and no rebuild, and `COPY . .` can't put that file in an image. co:op refuses a
Dockerfile whose `COPY` or `ADD` source is that file or a pattern that matches it, so copy another
file instead. Pointing `box.dockerfile` at another Dockerfile still needs a review and a build.

Before starting the box, co:op checks the built image, because the Dockerfile's `FROM` line can't
show what the image contains. Two checks must pass:

1. The client image's layers must be the first layers of the built image, so the box is that exact
   image plus your own layers.
2. Every pinned client entry point must match the file in the client image byte for byte. This
   includes each launcher, the program it execs, and the native binaries it needs. co:op reads them
   from a container that it creates and never starts, so no code from the image runs for the check.

You can add tools to the image, but you can't replace, wrap or delete a pinned client. The host
setup checks apply to co:op's own image, and your project image must pass both checks above on
every launch. co:op rejects `COOP_IMAGE` because an arbitrary image hasn't passed those checks.

A build gets its tag only after both checks pass. co:op removes an image that fails them, unless
another tag or a container still uses it, and a run on the same files says why it was refused.

co:op caches what it reads from an image, keyed by the image's ID, outside every agent mount.

## Refused, with the reason you will see

co:op refuses each request below with the message shown. For a rule in `.agent/project.yaml`,
`coop net` and `coop approve` show the reason too.

| Requested | Message |
| --- | --- |
| IPv6 address, CIDR, or `icmpv6` | `IPv6 destinations are not supported yet — a filtered box runs on IPv4 only` |
| `tls` on port 53 | `TLS on port 53 is not allowed here — the gateway takes 53 for DNS; use 443 or another port` |
| raw `tcp`/`udp` on port 443 or 53 | `raw tcp to <dest> on port 443 is not allowed — the gateway takes 443 for TLS; use another port` (on 53, `for DNS`) |
| raw `tcp` on a port a `tls` rule also lists | `raw tcp to <dest> on port 8443 clashes with a TLS rule on the same port — the gateway takes that port for TLS; use another port` |
| a `serve` port on a port the gateway takes for TLS or DNS | `port 8443 is one the gateway uses for TLS and DNS — serve on another port in filtered mode` |
| ICMP beyond echo-request | `ICMP N to <dest> is not supported yet — only echo-request is` |
| `cidr: 0.0.0.0/0` | `a /0 rule allows everything, which is not filtering — use --egress open if that is what you want` |
| `to: {provider: …}` | `this release has no optional provider features to approve — an agent's core endpoints are allowed automatically, so drop the provider rule` |
| a host, loopback, link-local or metadata range | `<range> is a protected range (your host, loopback, link-local or cloud metadata) — no rule can allow it` |
| a project image not built on the client image | `this project's .agent/Dockerfile did not build on coop's client image — start it with ARG COOP_BASE_IMAGE=coop-box and FROM ${COOP_BASE_IMAGE} …` |
| a project image that changes a pinned client | `this project's .agent/Dockerfile changes claude's cli client at /opt/coop/bin/claude — a filtered box runs only the clients that coop net setup checked on this host …` |
| `COOP_IMAGE` | `a filtered box runs coop's own image — unset COOP_IMAGE to start one` |
| `box.network: true` with no `service:` rule | `<Agent> cannot start because filtered boxes reach project services only through approved network rules`, then a complete rule to paste for each Compose service. In a terminal, `coop approve` offers to add them |
| `COOP_AUTO_UP=0` with an approved `service:` rule | `a filtered box starts the project services its approved network rules name, and COOP_AUTO_UP=0 says not to start them — unset COOP_AUTO_UP, or drop the service rules from box.egress_rules and run coop approve`. With `box.auto_up: false`, the message shows that setting instead |
| `-v /var/run:/x` (or any mount of `/run`, `/proc`, `/sys`, `/dev`, `/`, or the Docker socket's directory) | `a filtered box cannot mount …: it is or holds …, which reaches Docker or the kernel` |
| `protocol: ssh` in a network rule | `SSH hosts go under box.ssh in .agent/project.yaml, not in network rules` |
| `--ssh` with `--egress offline` | `Cannot combine "--egress offline" and "--ssh" in "coop claude"` · `--ssh needs network access. Use --egress filtered or open, or leave out --ssh.` (exit 2) |
| a project file with a rule and no approval, or with an approved rule dropped or changed | `<Agent> cannot start because the network rules are not approved yet`, or `… because the network rules changed since your last approval` · `Review it: coop approve` |
| a `box.egress` changed after the project's approval | `<Agent> cannot start because the network mode changed to offline since your last approval` · `Review it: coop approve`. With `COOP_EGRESS=open` set, it adds `, and COOP_EGRESS=open does not override an approval` |
| a project file with a rule that `coop approve` refuses | `<Agent> cannot start because the network settings cannot be approved:` and the reason above · `Change .agent/project.yaml, then review it: coop approve` |
| an `--egress-rules` file inside the project | `egress rules file <path> is inside <project>, which the box can reach — keep the rules file outside the project` |
| `--allow-domain` or `--egress-rules` with `--egress open` or `--egress offline` | `Cannot combine "--egress offline" and "--allow-domain" in "coop run"` · `--allow-domain only adds to filtered access. Use --egress filtered, or leave out --allow-domain.` (exit 2) |
| `--allow-domain` or `--egress-rules` on a run that `COOP_EGRESS`, the project or its approval makes open or offline | `<Agent> cannot start because --allow-domain only adds to filtered access, and COOP_EGRESS=offline makes this run offline` · `Use --egress filtered, or leave out --allow-domain.` |
| a rules file that is a bare list, or nests its rules under `box:` | `--egress-rules takes a file that lists its rules under one top-level egress_rules key, like this:`, then a rules file to copy |
| `open`, in a project with no approval yet | `<Agent> cannot start because unrestricted network access is not approved yet` · `Review it: coop approve` |
| an approved Compose service whose definition changed | `<Agent> cannot start because the Compose service "db" changed since it was approved` · `Review it: coop approve` |
| an approved project directory replaced by another at the same path | `<Agent> cannot start because the project directory at <path> was replaced since it was approved` · `Review it: coop approve` |
| an approved project whose marker was deleted, as by `git clean -x` | `<Agent> cannot start because this project's network approval marker is gone, as after git clean -x` · `Review it: coop approve` |
| an approved project whose marker was written over in place | `<Agent> cannot start because this project's network approval marker was written over` · `Review it: coop approve` |
| a checkout moved to a new folder with its marker | `<Agent> cannot start because this checkout has a network approval marker but no approval for its current location` · `Review it: coop approve` |

If co:op can't enforce a rule, it stops the launch before saving approval or creating a container.
co:op never starts a run with a requested restriction silently removed.

### Ranges no rule can reach

No rule, `cidr:` or other, can allow these destinations:

- the host's own interface addresses
- every subnet the container runtime allocates and the gateway address it holds in each one, so
  the box can't reach other containers, other sessions' boxes or the daemon's own address
- the loopback, link-local and metadata ranges

co:op reads this list from the daemon at launch and updates it while the box runs. When another
filtered box creates a network, or a VPN adds an interface, co:op adds the new subnets,
gateways and host addresses to the running box's protected set in one atomic kernel update. A
network change stops the box only if the update is refused or the protected set would exceed 256
ranges. An address remains blocked after it disappears from the host.

An approved CIDR can't override these protected ranges, and packets to protected addresses are
still dropped and counted. There are two exceptions. An approved `service:` rule allows that
service's exact container address without allowing the rest of its subnet. An approved `uses:`
dependency allows the producer's exact address on its private network, on the ports the dependency
maps (see [Another project's dev server](#another-projects-dev-server)).

### Serve ports and mounts

A published `serve` port accepts connections only from the host. Other containers on the same bridge
can't connect through it. The exception is a project that uses this one: its boxes reach the ports
its approved dependency maps over their private network (see
[Another project's dev server](#another-projects-dev-server)).

A Docker socket or kernel control directory could let the agent bypass the gateway. For example,
one `curl` request to a Docker socket could start another container outside the filtered network.
So filtered runs reject mounts of `/var/run`, `/run`, `/proc`, `/sys`, `/dev`, `/` and the Docker
endpoint's socket directory, and the error shows the blocked mount. Filtered runs also reject a
mount whose source doesn't exist, which `--egress open` lets Docker create as an empty folder.

## Observed versus counted

`coop net inspect [<run>]` shows network activity for a run, or this project's newest one if you
omit the run:

```bash
coop net inspect               # this project's newest run
coop net inspect <run>         # one run
coop net inspect <run> --json  # every field
```

The report starts with totals for allowed traffic, then lists every destination the box or its
Compose services reached. This run made one connection, to `example.com`:

```text
Network run e644f07a

  Allowed   1 connection · 773 B sent · 5.3 KB received
    example.com:443 · TLS
      104.20.23.154:443 · 1 connection · 773 B sent · 5.3 KB received

Full details: coop net inspect e644f07a --json
```

The rest of the report lists problems: blocked attempts, alerts, missing evidence, parts of the
network setup that didn't run normally, and unfinished cleanup. A clean run, like the one above,
omits these sections. Each list shows its first 10 rows, then a `+N more` row for the rest, which
`--json` lists.

At the end of an interactive filtered run, co:op saves the final network record and prints the same
report on stderr under `Networking stats:`. Before the report, co:op prints why the box stopped, as
in `The co:op box has stopped: main process exited with status 0.` When Ctrl-C reached `coop`, the
reason is `interrupted by Ctrl-C`.

A run you stop with Ctrl-C before the box starts has no network report.

What the report shows depends on what co:op could record:

- For TLS traffic, the gateway records each connection's requested host name, resolved address and
  transferred bytes. The gateway also saves an event when it blocks a host name, which
  [`coop net blocked`](#why-a-connection-was-blocked) explains.
- A blocked DNS lookup doesn't record which port the program wanted, so `coop net blocked` shows a
  rule for TLS on the port you gave, or on 443, labeled as the likely fix.
- In a run with no TLS rule, a blocked host name gets no rule from the gateway. When the program
  asked for the name on port 443, as `npm` does through the box's proxy, `coop net blocked` shows a
  rule for TLS on 443, labeled as the likely fix.
- A direct connection to an address the run looked up is listed under the host name that resolved
  to it, with the address and port, so `coop net blocked <host>` finds it. Examples are `http://`
  to a host approved only for TLS and `https://` to a port its rule doesn't list. For each port
  other than 80, `coop net blocked` shows a rule for TLS on that port, labeled as the likely fix,
  even when port 80 was blocked too. An address that two looked-up host names share is listed as an
  address.
- For raw traffic, the kernel counts packets and bytes for each approved address rule. These
  appear under `Raw traffic` in `coop net inspect`, each row labeled with its rule, such as
  `10.42.8.0/24:5432 · TCP` or `1.1.1.1 · ICMP echo-request`, and as `address_grants` in `--json`.
  Raw traffic isn't counted as connections, so a run that sent only raw traffic shows
  `Allowed   raw traffic only`. Individual hosts within a CIDR aren't recorded or shown.
- For other blocked packets, the filter counts how many it drops but doesn't record their
  destinations, so the report shows only a count
  (`N packets were blocked, and co:op did not record where they were going`). `coop net blocked`
  has no destination record to open, so check the program's own error for the address it wanted.
  When the report also lists a direct connection, whose packets are part of that count, the line
  reads `N packets were dropped in all, direct connections included`.
- An unmeasured metric appears as UNKNOWN, never zero. A total is also UNKNOWN if any part of it
  wasn't measured.
- Only traffic co:op can identify as coming from the box or its Compose services appears as
  `Allowed`. co:op's own resolver connection and a closing kernel socket with no owner appear only
  in `--json`. Other connections that co:op can't attribute to the box or its services appear under
  `Other observed endpoints` with the reason, and don't count as allowed traffic.

### Why a connection was blocked

In the desktop app, click a row in **Network → Connections**. **Blocked** means co:op
refused the connection. **Failed** means co:op allowed it but the connection failed.
The details include the method, port, redacted path and query names when available.
Query values and request bodies stay private.

Open **Network → Blocked sites** and select a destination.
The list shows the attempts, which project made each one and why it failed.
If co:op suggests a rule, check the destination and port. **Allow** saves the rule
to that checkout and opens the access review. The rule takes effect only after you approve it.
If the checkout is gone, you can still inspect the recorded attempts.

`coop net blocked <host>` finds this project's newest run that blocked that host, groups its
blocked attempts by cause and counts repeats:

```bash
coop net blocked registry.example.com              # the newest run
coop net blocked registry.example.com:8443         # port 8443 only
coop net blocked registry.example.com --run <run>  # one run
coop net blocked db                                # a project service
```

When the record proves the address and port, the command shows the rule to add:

```text
registry.example.com was blocked
  Run cb375d22 · today at 16:03

  DNS · 2 attempts
    No approved rule allowed the lookup.
  TLS on port 443 · 1 attempt
    No approved rule allowed the connection.

Add this rule under box.egress_rules in .agent/project.yaml:

  - to: {domain: "registry.example.com"}
    protocol: tls
    ports: [443]

Then run:
  coop approve
```

A program that connects to an IPv4 address, such as `postgres://93.184.216.34:5432`, makes no
lookup, so its attempt has no host name. `coop net blocked 93.184.216.34:5432` finds it by the
address. For a public address it shows a rule for TCP to that one address on the ports it tried,
except 443 and 53, which the gateway uses itself. A filtered box can reach a host name only over
TLS. To reach a service without TLS, connect by address. A rule for an address allows every service
at that address on its ports. co:op cannot check a name or what is sent. A private address gets no
suggested rule. Add one to `.agent/project.yaml` yourself if the box should reach it.

`coop net settings --json --add-rule <host> <yaml>` previews adding the suggested rule, with the
rule in `added` and a digest. `--apply <digest>` with the same arguments saves it. It takes one
port and only these rules: TLS to the host name, TCP to the public IPv4 address, or TCP to a
project service unless the file sets `box.network: false`. When a rule already in the file covers
the request, approved or not, nothing is added and there is no digest. `covered_by` then lists
every rule that covers it, and these can allow more than you asked for. Nothing is allowed until
`coop approve`.

`coop net settings --json --remove-rule <host> <yaml>` previews taking that rule out of the file
again, with the rule in `removed` and a digest, and `--apply <digest>` saves it. It removes only a
rule with the same destination, protocol and port. A wider rule that also covers the host stays,
and then there is no digest. The desktop app uses it when you decline a rule you just added there.

With `--run`, you can supply an exact event ID instead of a host. When no recorded block matches,
the command says so and exits `1`, as `grep` does. With `--json`, the entry it shows is in `fix`:
`file`, `key` (`box.egress_rules` or `box.ssh`), `yaml`, `likely` (true when the record shows
only a lookup, so the rule assumes TLS on port 443) and `then` (`coop approve`). When the command
offers no rule and says why, `no_fix` has that sentence.

## Runs, checks and exports

`coop net runs` shows this project's 25 newest runs, and marks a run that is still running `live`.
The listings use the same project as `coop run`: the Git repository you're in, or the current
folder outside Git.

```bash
coop net runs                  # this project's 25 newest runs
coop net runs --all            # every run in this project
coop net runs --all-projects   # each project's 25 newest runs on this host
```

| Option | What it does |
| --- | --- |
| `--all` | Shows every run. Without it, a listing with more runs shows a count and this option. |
| `--all-projects` | Shows each project's 25 newest runs, labeled with its folder and path. A project with more runs shows a count; `coop net runs --all` in that project lists them all. `--json` lists every run. |
| `--json` | Prints the listing with `total` and `more`, and `live` for each run. With `--all-projects`, each run also has `project_name` and `project_path`. |

Use any unique prefix of a run's ID to select it. The eight characters shown by `coop net runs` work
with every run command. A run ID is looked up among the runs of every project on this machine, so
a short prefix can match runs from other projects too. If a prefix matches more than one run, co:op
refuses it and shows the longer prefixes you can use.

### Follow runs as they happen

`coop net watch [<run>]` follows one run: it prints new connections, blocks and alerts as they are
recorded, then the run's final report. Without a run ID it picks this project's only unfinished
run. With `--json` it prints the run's inspection, as `coop net inspect --json` shows it, each time
it changes.

`coop net watch --all-projects --json` follows every project's runs in one stream, including runs
that start after it began. Each line is one run's inspection with `run_id`, `project_name` and
`project_path` added. It starts with the runs that are still unfinished and prints a run again
whenever its record changes. An open connection's `sent_bytes` and `received_bytes` grow while it is
open, about once a second, and a run's last line has its `receipt`. A run that finished before the
watch began is not printed; `coop net runs --all-projects --json` lists those. The watch runs until
you stop it, and on a host with no filtered run yet it waits for the first one.

```bash
coop net watch                          # this project's unfinished run
coop net watch e644f07a --json          # one run, as JSON
coop net watch --all-projects --json    # every project's runs
```

### How long records are kept

co:op keeps a finished run's record for 90 days after it ends. If cleanup is still pending, co:op
keeps the record until cleanup finishes. An editor session's runs are removed together, once each
of them ended more than 90 days ago, so a session with a box still running keeps all of them. A
worker session's runs are kept while the session is open, so its network evidence and final record
don't change. When the session has been closed or discarded for more than 90 days, and each of its
runs ended more than 90 days ago with its cleanup finished, the worker removes those runs and the
session's copy of the rules together.

Each run also keeps a copy of the rules it started with, which
[`coop net check --run`](#check-a-destination-before-a-run) reads. co:op removes the saved copy of
a launch's rules only when no retained run record refers to it and no launch has used it for 90
days. A worker session keeps the copy it was created with until its runs are removed. An editor
session that starts no box for 90 days may need to be started again. A copy made by
`coop net setup` is removed along with that check's run record. Each `coop net setup` also keeps a
record of what it proved. When a newer setup proves the same images, co:op removes the older
record once no running box uses it and nothing has used it for 90 days.

Records of what an image holds are removed once the image is gone and the record is 90 days old. The
approved build of a deleted project is removed 90 days after its last build. If you create a project
at the same path later, it needs a new `coop build --egress filtered`.

No rule removes the other files in co:op's network folder, such as build records that name no project
and copies of rules saved before co:op marked the copies it may remove. `coop doctor` counts
those files and their size by kind. co:op does not remove them.

### Check a destination before a run

`coop net check <url-or-host>` tells you whether the rules would allow a normal new run in this
project to reach a destination. The command gives one answer and one reason, based on the approved
project rules and each agent's provider access. The check sends no network traffic, with or
without `--run`.

```bash
coop net check https://example.com
coop net check example.com --run <run>
coop net check 10.42.8.12 --run <run> --protocol tcp --port 5432
coop net check 10.42.8.12 --run <run> --icmp
```

| Option | What it does |
| --- | --- |
| `--run <run>` | Checks the rules that a recorded run started with, instead of a new run's. |
| `--port <n>` | Checks that port. Defaults to the URL's port, or 443. |
| `--protocol <tcp\|udp>` | Sets the connection type for an IP address. |
| `--icmp` | Checks an ICMP echo request to an IP address. |
| `--json` | Prints the answer for scripts. |

To check an IP address, also specify `--protocol` and `--port` (or `--icmp`) and a run, because
the answer depends on the transport and that run's protected ranges. A blocked answer says what no
rule allowed: the address, its port, or the connection type. The exit status is the answer:

| Exit status | Meaning |
| --- | --- |
| `0` | the rules allow the connection |
| `3` | the rules block it, or new runs need approval first |
| `1` | the check could not finish |
| `2` | invalid arguments |

### Export a run's record

`coop net export <run>` exports the run's final record as JSON. The export leaves out destination
host names and addresses by default, because even a blocked host name can contain a secret. Use
`--include-addresses` to include them:

```bash
coop net export <run> > network-record.json
coop net export <run> --include-addresses > network-record.json
```

The `digest` is a checksum of the exported content. A digest isn't a signature and doesn't make a
partial record complete.

## Asking for access

To give a project more network access, add the rule to `.agent/project.yaml` under
`box.egress_rules`, then run `coop approve` on the host. The file only requests access. co:op
stores approval outside the repository, so editing or deleting the file can't widen access, and
nothing inside the box can approve its own request. New runs use the approved rules,
and a box that's already running keeps the rules it started with.

A running editor session (`coop acp`) applies a new approval without reconnecting. Once no prompt
is running, co:op starts a box with the new rules, then stops the old box and any processes left in
it. A box started for another reason, such as a crash or provider switch, also gets the new rules.

If co:op can't apply the rules, or the new box stops before the switch, the session keeps its
previous rules and explains why. After `coop net forget`, a running session keeps its rules until
you reconnect the editor.

### Reviewing a request

`coop approve` compares the request with the access already approved. Unchanged rules have no
marker, additions use `+` and removals use `-`. Here `registry.npmjs.org` was replaced with
`pypi.org`:

```text
Review the requested project access.

Why approval is needed:
  Network rules changed since your last approval.

NETWORK ACCESS
  Filtered: only approved network traffic is allowed.

NETWORK RULES (+ new, - removed)
    api.github.com:443 · TLS
  + pypi.org:443 · TLS
  - registry.npmjs.org:443 · TLS
Approve this access for new runs and running editor sessions? [y/N] y
✓ Approved for new runs and running editor sessions
```

A network mode change is described in words, and a request for `open` gets a red warning because
it would allow unrestricted traffic. To confirm, answer `y` to the prompt. Provider endpoints
aren't shown as access the project requested, because co:op allows the endpoints each agent needs.

An approval applies to the file's exact network mode, its rules and the reviewed definition of
every service a `service:` rule lists. The same approval records the file's
[`box.secrets`](secrets.md#api-secrets) lines and [`box.ssh`](configuration.md#ssh-hosts-boxssh)
servers. Before saving approval, `coop approve` checks that the runtime can enforce the rules, as
it does at launch. The command refuses these, so they can't be approved and then fail at every
launch:

- unsupported rules, such as an IPv6 destination
- rules that clash, such as raw TCP on a port a TLS rule lists
- a `serve` port the gateway takes

If the file is already exactly what was approved, `coop approve` grants nothing new and lists what
is approved:

```text
No approval needed: this project's requested access has not changed.

APPROVED NETWORK RULES
  api.github.com:443 · TLS
```

If a filtered box still can't start because the project's services have no network rules, the
command says that instead and offers to add them. See [project services](#project-services).

Plain `coop approve` doesn't allow any file exposure. With mount protection, a launch may refuse
hidden files that stay readable under another letter case. To review that permission as well, use
`coop approve --case-exposure`. A run that uses eBPF protection keeps those files hidden without this
approval. See [hiding secrets](secrets.md).

### Approving from a program

Without a terminal, `coop approve` asks nothing and saves nothing. A program on the host, such as
an app that shows the review in its own window, uses two commands instead:

```bash
coop approve --json                     # print the review and its digest; saves nothing
coop approve --digest <digest> --yes    # save that review
```

`coop approve --json` prints the review as one JSON document:

| Field | Value |
| --- | --- |
| `version` | `2`. Version 1 had no `service_rules`, `uses` or `mcp`, so a pending review always had `approve` or `file_access`, and no `ssh_after_yes`: it set `needs_terminal` for the `box.ssh` questions asked after the yes |
| `pending` | `false` when nothing needs approval; the document then has no `digest` |
| `why` | the reason the terminal prints under `Why approval is needed:` |
| `approved` | the network approval a yes replaces, if there is one; for the service rules offer, the approval a yes adds the rules to |
| `approve` | the network approval a yes saves: `mode`, `rules`, the digest of each Compose service definition in `services`, `secrets` and `ssh` |
| `secret_scope` | notes for display explaining the methods, paths, hosts and query strings covered by the remaining secret requests. The request lines in `approve` determine access |
| `file_access` | with `--case-exposure`, the paths a yes approves, exactly as saved |
| `file_access_display` | the same paths as the terminal prints them, with characters that hide or reorder text written as codes such as `\u200B`; show these |
| `project_accounts` | account selections to review in `requests`, each with a `source` (preset or loop stage), `provider` and `account`. The `scope` binds this set to the previous approval |
| `private_folders` | the folders currently covered (`previous`), the new list (`requested`), the computer’s folders that become visible (`share`) and the lines to show (`display`) |
| `uses` | the project's `uses:` dependencies a yes approves, when they changed since your last approval: each with its `name`, `repo`, `location` (its checkout, or with `remote` the dev server `coop uses set` named; absent when an optional one isn't on this computer), `location_display`, `start`, `in_loops` and the `ports` the box may reach, each as `host_port` and the producer's `port` |
| `mcp` | the project's `mcp:` servers a yes approves, when they changed since your last approval: `servers`, each with its `name`, `command`, `args`, `env`, `command_line` and `env_display` as the terminal prints them, and `skipped` (`shared` or `agent`) when one of your own servers has the name and runs instead; `replaces_agent_servers` when you have no shared MCP servers, so these replace each agent's own in the project's boxes |
| `host_files` | the changes boxes propose to the [files Claude Code runs on the host](box.md#files-claude-code-runs-on-the-host) and to the [Git settings files in the checkout](box.md#settings-files-in-the-checkout), a review of its own: it is no part of `pending`, `needs_terminal` or `digest`. `digest` names the changes a yes applies. `changes` lists each one: its `path` and `path_display`, `location` (where a personal settings file or plugin folder can be read, since the review shows no values), `operation` (`create`, `modify`, `delete` or `mode`), `trigger` (what runs the file and when), the proposing `box`, its `origin` as the terminal prints it and `box_running`, `base_sha256` and `base_mode` of the version the box started from, `candidate_sha256` and `mode` of the proposed one, and `diff`, the whole change as rows with a `kind` (`context`, `remove`, `add`, `gap` for lines left out between two places, or `note`) and the line's `text`, escaped for display with its tabs kept: a character a line cannot show as it is reads as its code, such as `\u202E`. `path_display`, `origin`, `names`, `unread`, `refused` and `conflict` are escaped the same way, so a program draws them as they are. `names` lists each script the proposed settings or `.mcp.json` run that running boxes can still write, and `unread` each command in them that co:op could not read to the end. `refused` is why co:op does not apply a change and `conflict` why it cannot apply it to the file as it is now; such a change has no `diff`, has `candidate_folder` (where the proposal is on this computer) and is left out of a yes. `applied` is set when the checkout already holds the proposal. The field is absent when no box proposes a change |
| `more_host_files` | the other groups of files that wait, each shaped like `host_files` with its own `digest`: an agent's own settings and plugins are a group for each agent and account |
| `uses_problem` | why the project's `uses:` dependencies could not be read, such as a dependency with no checkout on this computer. It isn't an approval: `coop up` refuses until it's fixed, and a yes saves the rest of the review and repeats it as a warning |
| `ssh_not_approved` | each `box.ssh` host a yes leaves out, and why |
| `ssh_after_yes` | each `box.ssh` host with questions after the yes: its `host`, `port`, `user`, `key` and `host_key` as written in `box.ssh`, `changed` when it's new or asks for something else, the client key it uses as `use_key` and `use_key_display`, and `key_note` when the approval keeps a key your SSH agent no longer holds. `read_host_keys` is set when co:op reads its server's host keys after the yes. `agent_key` and `agent_key_display` are the one key your SSH agent holds now, offered in place of `use_key` |
| `needs_terminal` | why only `coop approve` in a terminal can answer this review: a path that is not valid UTF-8. `--yes` refuses it |
| `services_need_rules` | with no access review pending, why a filtered box can't start because its services have no rules |
| `service_rules` | the rules co:op offers to add for those services: `add`, each service a yes writes a rule for with its TCP `ports`; `services`, the digest of each Compose service definition those rules pin; `paste`, each service co:op adds no rule for, such as one whose port it can't tell, with the `rule` to add by hand; `turn_off`, how to start without the services instead. When `add` isn't empty, the offer is the review: `pending` is `true` and the document has a `digest` |
| `services_missing_files` | the files the approved services need and the host does not have, each with its `service` and its `path` in the repository; a filtered start is refused until they exist |
| `digest` | a SHA-256 of everything a yes saves |

`coop approve --digest <digest> --yes` saves the review only if its digest is still `<digest>`. If
nothing is pending any more, or the project's request, the saved approval, the file access, the
dependencies, project accounts, private folders or MCP servers changed since, it saves nothing and exits `1`. One yes saves every
part of the review. A terminal asks about each part on its own. Run `coop approve --json` again to see the new
review. Pass `--case-exposure` to both commands or to neither.

When `project_accounts` is present, show each source and its `provider@account`. Include
`--use-accounts` with `--digest <digest> --yes` only after the person approves those selections.
Leaving it out keeps the whole review pending.

When `private_folders` is present, show its `display` lines and explain that boxes can read and
write the shared folders on this computer. Include `--share-folders` with `--digest <digest> --yes`.
Without it, co:op leaves the whole review pending so older apps cannot approve a change they
did not show.

`host_files` is answered on its own, with its own digest:
`coop approve --host-files-digest <digest> --yes` writes the changes that have no `refused` and no
`conflict`, and `--no` declines them. The digest of any group in `more_host_files` is answered the same
way, one command for each. Either does nothing and exits `1` when the proposals or the
files in the checkout are no longer the versions the digest names. A yes applies all of its files
or none: when a write fails part-way, the files already written are put back, the command exits `1`
and prints a `restored`, `unchanged` or `not restored` row for each path. A yes or a no to the rest of the
review never writes a file, and the files never hold up the rest. After a no, the same changes are
not listed again; a box that has ended has its proposal moved aside, and the command prints the
folder in a `kept` row.

For the service rules offer, the second command writes the rules in `add` to `.agent/project.yaml`
and approves them, as a yes in a terminal does. If anything else in `.agent/project.yaml` changed by
then, it saves no approval and names what changed; the added rules stay in the file for the next
review.

The second command saves only what the digest covers, so a project or file path that is not valid
UTF-8, which JSON can't carry exactly, stays with `coop approve` in a terminal.

Any program that runs as you on the host can use these commands. A box can't.

#### SSH questions after the yes

co:op reads a `box.ssh` server's host keys only after the yes, because the project file chose the
server. When a host in `ssh_after_yes` has `read_host_keys`, a program reads them between the two
commands, and answers with the second:

```bash
coop approve --digest <digest> --host-keys     # read the servers' host keys; saves nothing
coop approve --digest <digest> --yes --host-keys-digest <keys-digest> --trust-host-keys
```

`--host-keys` reads the keys only while the review still has `<digest>`, and prints them as JSON:

| Field | Value |
| --- | --- |
| `version` and `project` | as in the review |
| `review` | the review's digest |
| `hosts` | each server read, with its `host`, `port` and `keys`, and `problem` when none of its keys can be trusted, such as a server that couldn't be reached |
| `keys` | each key the server offered: its `type`, `fingerprint`, and `known`, how it compares with your `~/.ssh/known_hosts`: `match`, `new`, `different` (with `known_fingerprint` and `known_line`, the key it replaces), `other_type` or `revoked`. `via` is the address `known_hosts` knows the server by, when it isn't the host name |
| `known_hosts_problem` | why your `~/.ssh/known_hosts` couldn't be read. No server was contacted, and no key can be trusted |
| `digest` | a SHA-256 of the review's digest and each server's keys, as `--host-keys-digest` takes it |

The answers are the questions a terminal asks:

| Option | Answer |
| --- | --- |
| `--use-agent-key <host:port>` | use the one key your SSH agent holds now, offered in `agent_key`. A review that reads no host keys needs only this answer |
| `--trust-host-keys` | trust the keys that match `known_hosts` or are new to it |
| `--trust-changed-key <host:port>` | also trust that server's keys that differ from `known_hosts`, only when its owner said they changed. When other keys match or are new, it needs `--trust-host-keys` too, as a terminal asks about a changed key only after a yes to those |

`--yes` reads the keys again and saves nothing unless they still have `<keys-digest>`. A host whose
keys aren't trusted stays out of the approval and stays pending, as after a no in a terminal.

### Pending requests

If the project's request differs from your saved approval, co:op treats it as pending:

- `coop init` ends with `⚠ New runs need your approval`, the reason, and
  `Review changes: coop approve`.
- Running `coop net` without a subcommand shows the same comparison under
  `⚠ New runs need your approval`, as in the example below.
- Every launch stops before starting a box or its main process. The launch explains why and prints
  `Review it: coop approve`. This applies to `coop run`, an agent command such as `coop claude`,
  `coop loop`, an interactive fork, fork ACP, and a fork review or merge gate.
- A request that only adds to your approval does not stop a launch. See
  [additions to an approval](#additions-to-an-approval).
- If `coop approve` would refuse the request, a launch and `coop net` give its reason and ask you to
  change `.agent/project.yaml` first.
- `coop acp` connects your editor anyway and runs no agent until you approve. See
  [editors](integrations.md#when-the-project-box-is-not-ready). A withdrawn approval, a replaced
  project folder or an offline setting still stops it.

#### Additions to an approval

When the project already has an approval and the request keeps everything in it, new runs start with
the approved access while the rest waits for `coop approve`. The request may add network rules,
`box.secrets` entries and `box.ssh` hosts, and may change `box.egress` from `filtered` to `open`.
The run gets none of what the request adds.

- The launch prints the reason and `Review the change: coop approve`.
- The agent's instructions say which kinds of access wait, so it reports the wait instead of
  retrying.
- `coop init` and `coop net` show `⚠ New runs use your last approval` with the same comparison.
  `coop net --json` and `coop status --json` set `pending.runs_on_approval`.
- After `coop approve`, new runs get the new access. An editor session replaces its idle boxes.

A request that removes or changes anything you approved still stops every launch: a rule or SSH host
that is dropped or reads differently, a secret whose requests or `optional` mark changed, an approved
Compose service whose definition changed, or a narrower `box.egress`. A project with no approval
stops too. A secret that is only removed from `box.secrets` is the exception: runs start without it
and need no new approval.

After you add `registry.npmjs.org` to a project that has `api.github.com` approved, `coop net`
prints:

```text
⚠ New runs need your approval

      Network rules changed since your last approval.

  Access:
    api.github.com:443 · TLS      approved
  + registry.npmjs.org:443 · TLS  requested

  Review changes: coop approve
```

### Access for one run

For one run, use `--allow-domain <host>` to allow that exact host over TLS on port 443. Repeat it
for more hosts:

```bash
coop run --allow-domain registry.npmjs.org \
  -- npm view is-number@7.0.0 version
```

To add other rules, pass `--egress-rules <path>`. Both flags add to the project's approved rules
for that run only, and co:op refuses them on an open or offline run. A rules file lists its rules
under one top-level `egress_rules` key, the way `.agent/project.yaml` lists them under
`box.egress_rules`:

```yaml
# ~/coop-rules/docs.yaml
egress_rules:
  - to: {domain: "docs.example.com"}
    protocol: tls
    ports: [443]
```

```bash
coop claude --egress-rules ~/coop-rules/docs.yaml
```

Keep the file outside the project. co:op refuses a rules file inside a folder mounted into the
agent's box, where the agent could write its own rules. co:op also refuses a file with other hard
links or one that someone else can change.

### Linked Git worktrees

A linked Git worktree can use the main checkout’s network approval when its mode, rules and
Compose service definitions match the approved settings. co:op checks Git’s registration in
both directions and verifies the main checkout’s approval each time a new run starts. An
independent clone needs its own approval, even with the same remote and settings.

If you change a rule, run `coop approve` in the worktree to review its new policy. Policies
with API secrets or SSH keys always need a separate approval. A local approval takes precedence.
Run `coop net forget` in a worktree to stop inheritance there. Withdrawing the main checkout’s
approval stops new runs from using it in every worktree that relied on it.

### The approval follows the directory

An approval belongs to the project directory you approved, not to whatever is at its path. If you
move an approved checkout away and put another checkout at the same path, co:op refuses the next
launch until you run `coop approve` again. `coop net` reports that access is blocked and shows the
command to review it.

co:op identifies the directory by a hidden marker file, `.coop-network-approval`, with `0600`
permissions. The marker is hard-linked to a file in co:op's private state, so the checkout and
`$XDG_STATE_HOME` (or `~/.local/state`) must be on the same filesystem, and that filesystem must
support hard links. The marker contains identifiers, not credentials.

Running `git clean -x` removes ignored files, including this marker. Run `coop approve` again to
review and restore access. Copying the marker's contents doesn't restore its hard link.

If you move a checkout with its marker intact, run `coop approve` to recover the approval. The
command verifies the marker against co:op's private hard link, removes the old marker and private
link, then asks you to approve the checkout's new path. A copied marker can't inherit the original
checkout's access or cancel its approval.

A marker that names private state this computer no longer has, as after co:op's state folder was
removed or the checkout came from another computer, grants nothing. co:op treats the project as
one it has not seen, and `coop approve` replaces the marker.

If a marker is malformed, inspect it inside that checkout. Only after confirming it's stale, remove
it and run `coop approve` again:

```bash
ls -l -- ./.coop-network-approval
rm -- ./.coop-network-approval
coop approve
```

Writing the marker in place, as `printf … > .coop-network-approval` does, also changes co:op's
private hard link, so the approval no longer applies. `coop approve` replaces both once you review
the access again, and `coop net forget` removes them.

The box can see the marker, so co:op also checks the paths in runtime mount arguments:

- You may mount the exact project directory.
- You may not mount a path inside it that an existing agent could swap before Docker opens the
  mount, or a writable parent directory that would let the agent replace the project.
- No mount may expose co:op's private state, even read-only. This includes the paths co:op will
  use for network state, forks, execution records and launch locks on a first run, before those
  paths exist.
- co:op inspects existing named volumes. When co:op uses the marker to verify approval, it refuses
  `--volumes-from` and custom volume-driver options. To mount a cache, keep it outside the
  checkout and give its path explicitly so co:op can inspect it.

### Forgetting an approval

`coop net forget` removes a project's network approval. Run it in the project, or pass
`--project <path>` if the checkout is already gone:

```bash
coop net forget                            # this project
coop net forget --project ~/Projects/api   # a checkout that is gone
```

The confirmation prompt and the success message show the project's canonical folder path but never
the saved access, so run `coop net` first if you want to see the mode and rules.

When you confirm in the terminal, the command removes only that approval record.
`.agent/project.yaml`, run records and this host's setup results stay. Until you run `coop approve`
again, only offline runs of that project start.

If the approved path was a symlink, the approval belongs to the directory it pointed to. Once both
the symlink and directory are gone, co:op can't find the approval from that path. `coop net forget`
explains this and leaves other projects' approvals unchanged.

## When a run is interrupted

The `coop` process that starts a filtered run manages its gateway containers, volumes and network
record. If that process dies because of `SIGKILL`, a crash or a reboot, the run stays
`cleanup pending` until co:op recovers it. If the process died after cleanup but before saving the
final record, the status is `final record missing`. co:op attempts recovery automatically:

- If a loop or `coop run` is killed while its box runs, the run is recovered within seconds.
- `coop net inspect` makes one recovery attempt for that run, with a time limit, before
  reporting its cleanup status.
- Starting a loop, fork or build checks for runs waiting for cleanup and attempts recovery.
- Every filtered launch does the same before starting its own box.

If recovery can't finish, co:op reports what prevented it, such as:

- Docker is stopped
- a different daemon is at the saved endpoint
- a resource co:op couldn't remove
- a resource Docker may still be creating

If Docker never answered a request to create a resource, co:op counts that resource as gone only
if it's still missing ten minutes later. `coop net inspect` shows
`⚠ Cleanup incomplete — <the blocker>` and what to do next, and co:op retries automatically.

To recover runs now:

```bash
coop net recover          # every run waiting for cleanup
coop net recover <run>    # one run
```

Without a run, `coop net recover` reports only the runs it cleaned up or couldn't clean up:

```text
✓ Cleaned up network run e644f07a
  Removed 3 temporary containers and 2 temporary volumes.

View the record
  coop net inspect e644f07a
```

A run whose own `coop` process is still running, in this project or another, is left for that
process to clean up and isn't listed. Pass that run's ID to see why it was skipped.

When `coop net recover` can't finish a run, it prints `⚠ Cleanup incomplete for network run <run>`,
followed by the causes and what to do next. An unreadable run record doesn't stop recovery of the
others: co:op lists the records it couldn't read and exits 1.

Recovery removes only that run's resources, using their exact names and the run's labels. Recovery
never matches a name prefix or runs a general prune. A recovered run gets a final record marked
`partial`, with the workload outcome `supervisor_lost`.
