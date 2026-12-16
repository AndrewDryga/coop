# Claude Code, Codex and Grok sandboxes compared

## What does each CLI actually isolate?

On our Mac, Claude Code’s sandboxed shell could read the project’s `.env` file but couldn’t read a test key under `~/.ssh`. Codex’s workspace sandbox could read both. In a filtered co:op box, the shell could edit the project but couldn’t read either file. [See the file tests](#what-we-could-read-write-and-reach-on-a-mac).

| Agent | Native sandbox | **With co:op** |
| --- | --- | --- |
| [Claude Code ](https://coop.dryga.com/claude-code-sandbox.html) | If you block Bash from reading `.env`, check Claude’s `Read` tool too. It has its own permissions. | co:op hides `.env` from both tools by default. |
| [Codex CLI ](https://coop.dryga.com/codex-sandbox.html) | Workspace-write blocks network access by default. On our Mac it could still read files outside the checkout. | The box holds only the folders you mount. Other repos and SSH keys stay outside by default. |
| [Grok CLI ](https://coop.dryga.com/grok-cli-sandbox.html) | Sandboxing is off by default. In [xAI’s strict mode](https://docs.x.ai/build/features/sandbox), shell commands can reach the network on macOS. Linux blocks them. | The project’s file and network rules apply on both systems. |

## What changes when you run Claude Code in Docker?

With a [writable bind mount](https://docs.docker.com/engine/storage/bind-mounts/), edits inside Docker change your checkout immediately. Here’s what Claude can access when you skip permission prompts.

| Agent | Project files | Credentials | Network |
| --- | --- | --- | --- |
| Claude Code *Bash sandbox* | Shell commands can read `.env`. File tools have separate permissions. | By default, commands can’t read `~/.ssh/id_ed25519` or `~/.aws/credentials`. | Commands can reach unlisted sites unless a stricter rule blocks them. |
| Claude Code *Plain Docker* | The mounted project includes `.env`. | Code inside can read keys you [pass with `-e`](https://docs.docker.com/reference/cli/docker/container/run/#env). | [Outbound connections are open by default.](https://docs.docker.com/engine/network/) |
| **co:op** *Filtered* | The box hides `.env` from the shell and file tools. | Claude can use your subscription while the sign-in token stays outside the box. | Claude and its tools can reach the provider and destinations you approve. |

In Claude Code’s [bypass permissions mode](https://code.claude.com/docs/en/sandbox-reference#approvals-while-sandboxing-is-on), we set `allowedDomains` to just `registry.npmjs.org`. An HTTP request to `example.com` still succeeded. Turning on [`sandbox.network.strictAllowlist`](https://code.claude.com/docs/en/settings-reference#sandbox-network-strictallowlist) in user settings blocked it. [Test settings and results](../examples/sandbox/2026-12-15-claude-sandbox.txt)

## What if the agent installs a malicious package?

An npm package can run a script when your agent installs it. In a supply chain attack, an update to a package you already use can add a malicious install script. [When npm runs install scripts](https://docs.npmjs.com/cli/v11/using-npm/scripts/#npm-install)

In a filtered co:op run, an install script could read the README and write to the checkout, but couldn’t read `.env.coop-demo`. Your SSH keys and provider credentials stay outside the box by default, and the project’s network rules apply to the script. The script can edit the same files your agent can, so we recommend reviewing source changes after an install.

> **How we tested it**
>
> We installed a local npm package on a Mac. Its install script checked which files it could read and wrote the results to the checkout. The network report showed no allowed external connections. [Package install test results](../examples/sandbox/2026-11-24-native-profiles.txt)

Claude’s native Bash sandbox also restricts programs it starts, including npm. co:op applies the same project rules to every agent it runs. [Claude’s sandbox rules](https://code.claude.com/docs/en/sandboxing#commands-that-bash-sandboxing-covers)

## Can an agent break out of its sandbox?

An agent can escape a sandbox that has a bug, and any sandbox can have one. For example, see [Anthropic’s network sandbox fix (CVE-2025-66479)](https://github.com/anthropics/sandbox-runtime/security/advisories/GHSA-9gqj-5w7c-vx47) and the sandbox escapes fixed in [Claude Code (CVE-2026-55607)](https://github.com/anthropics/claude-code/security/advisories/GHSA-7835-87q9-rgvv) and [Codex CLI (CVE-2026-19592)](https://www.cve.org/CVERecord?id=CVE-2026-19592).

An agent can also leak a credential without escaping, if the sandbox lets it read the file and contact the destination.

`coop doctor` checks that the box’s isolation works on your computer. [What it checks](https://coop.dryga.com/docs.html#doctor)

## What are you approving when a command starts with SSH?

Your agent asks to check a service on staging, and the approval prompt shows this command:

```bash
ssh staging.example /bin/sh -c "python3 healthcheck.py"
```

If you choose “always allow,” the saved rule can cover more than this command. In our tests, the rule Claude Code offered also covered another script and another server.

| Agent | What the CLI offers to remember | Would changing the filename to `diskcheck.py` match? |
| --- | --- | --- |
| [Claude Code](https://code.claude.com/docs/en/permissions#bash) *2.1.312* | The terminal showed “Yes, and don’t ask again for: `ssh *`”. | **Yes.** The rule includes neither the host nor the script. |
| [Codex CLI](https://github.com/openai/codex/blob/29eb79e9866b3262a777fdf8195c1b9e63684c91/codex-rs/tui/src/bottom_pane/approval_overlay.rs#L877-L892) *0.170.0* | “Yes, and don't ask again for commands that start with” `ssh staging.example /bin/sh -c 'python3 healthcheck.py'`. | **No.** The rule includes the filename. But if the agent adds `--verbose` after the closing quote, the command still matches. |
| [Grok Build](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-grok-workspace/src/permission/grants_tests.rs#L462-L484) *1.0.45* | The suggested rule is “Always allow: `ssh staging.example /bin/sh -c "python3 healthcheck.py"`”. It applies in this worktree. | **No.** Grok matches the whole command. Its separate always-approve mode applies to other tools as well. |
| **co:op** *Filtered project* | You approve the sites the project can reach. The agent works in the box without per-command approval prompts. | **SSH is blocked by default.** Your SSH keys and SSH-agent socket stay on your computer. |

An approval that includes `healthcheck.py` still matches after a later release changes what the script does.

> **How we tested it**
>
> We captured the Claude and Codex terminal prompts. Claude’s programmatic interface suggested the exact command for the same request. For Grok, we checked the code that builds the prompt and rule offline. [Full menu choices and test results](../examples/sandbox/2026-11-24-native-profiles.txt)

### Keep SSH keys and production secrets out of the sandbox

A malicious instruction in a bug report could make an agent post a token from your `.env` file in a public issue. [How prompt injection works](https://genai.owasp.org/llmrisk/llm01-prompt-injection/)

Command output can also put a secret in the conversation sent to your model provider. Depending on your plan and settings, that conversation may be used for training. Researchers have recovered some memorized training text by querying a model. If a token appears in a chat or issue, revoke it and create a new one. [OpenAI’s data policy](https://help.openai.com/en/articles/5722486-how-your-data-is-used-to-improve-model-performance) · [Anthropic’s data policy](https://privacy.claude.com/en/articles/10023580-is-my-data-used-for-model-training) · [Training data study](https://arxiv.org/abs/2012.07805)

Keep SSH agent forwarding off. A forwarded SSH agent can let a coding agent log in as you even when your key stays on your computer. co:op keeps both the key and the agent socket outside the box by default. [How co:op handles SSH keys](secrets.md#ssh-keys-and-agent-forwarding)

If staging looks unhealthy, [emisar](https://emisar.dev/) can give the agent access to container logs without your SSH key. You can require approval for a restart and see the host and exact command before you decide. [Walk through a service investigation](https://emisar.dev/docs/investigate-a-service)

### What else can a saved approval cover?

- A Codex rule for `cargo install` allowed both `cargo install cargo-insta` and `cargo install ripgrep`. [OpenAI’s approval test](https://github.com/openai/codex/blob/29eb79e9866b3262a777fdf8195c1b9e63684c91/codex-rs/core/src/exec_policy_tests.rs#L1137-L1158)

## What we could read, write and reach on a Mac

On December 15, 2026, we put harmless text in four project files (`.env`, `.env.local`, `.ssh/id_ed25519` and `client.pem`) and two files in a temporary home folder (`~/.ssh/id_ed25519` and `~/.aws/credentials`). Every shell could read the README and `.env.example`.

| Sandbox | Project secrets | Home folder secrets |
| --- | --- | --- |
| Claude Code *2.1.346 Bash sandbox* | Read all four | Read neither |
| Codex CLI *0.177.3 workspace* | Read all four | Read both |
| Docker *Project mounted* | Read all four | Outside the mount |
| **co:op** *Filtered* | Read none | Outside the mount |

> **How we tested it**
>
> A local test server asked Claude Code’s Bash tool to compare the files. We ran the same check with Codex’s workspace helper, Docker and `coop run`. [Commands and results](../examples/sandbox/2026-12-15-claude-sandbox.txt)
>
> Claude Code 2.1.312 could read our SSH test file in November. Since 2.1.341, [Claude’s sandbox hides common credentials](https://code.claude.com/docs/en/sandbox-reference#credentials-hidden-by-default) from shell commands by default. This protection doesn’t cover a project’s own `.ssh` folder or [Claude’s `Read` tool](https://code.claude.com/docs/en/sandbox-reference#what-runs-outside-the-sandbox). [How to block a project file in Bash](box.md#what-claude-code-can-read-on-your-mac)

### Can a Bash or Node.js script reach the internet?

In our November 24, 2026 tests, we requested the headers from `https://example.com/` with curl and with Node’s built-in `fetch`.

| Sandbox | curl from Bash | Node.js fetch |
| --- | --- | --- |
| Mac without a sandbox | HTTP 200 | HTTP 200 |
| Claude Code *No domains allowed* | Blocked | Failed to resolve the hostname |
| Codex CLI *Workspace profile* | Failed to resolve the hostname | Failed to resolve the hostname |
| **co:op** *No sites approved* | Blocked | Blocked |
| **co:op** *One site approved* | HTTP 200 | HTTP 200 |

In co:op, the network report showed blocked DNS lookups with no sites approved and two allowed TLS connections with one approved. Approving the site left all four project secrets hidden.

### What about files outside the checkout?

| Sandbox | Read a neighboring file | Write in the checkout | Write in the neighboring host folder |
| --- | --- | --- | --- |
| Codex CLI *Workspace profile* | Read | Allowed | Denied |
| **co:op** *Filtered* | Not in the box | Allowed | Not in the box |

> **How we tested it**
>
> We ran the HTTPS and neighboring file checks on macOS 15.6.1 on November 24, 2026, using Claude Code 2.1.312’s Bash tool, Codex CLI 0.170.0’s workspace helper and `coop run` in Docker. The Mac’s Grok CLI required sign-in, so the Grok row uses xAI’s documentation. [Test settings and results](../examples/sandbox/2026-11-24-native-profiles.txt)

## When a test needs the npm registry

If npm reports `EAI_AGAIN` in a filtered co:op run, check whether co:op blocked the registry, then allow it for one run:

```bash
coop net blocked registry.npmjs.org
coop run --allow-domain registry.npmjs.org -- \
  npm view is-number@7.0.0 version
coop net check https://registry.npmjs.org
```

In our test, `coop net blocked` showed that co:op had blocked the registry, and npm then returned `7.0.0`. The network report showed connections to `registry.npmjs.org:443`. Afterward, `coop net check` showed the registry was still blocked for the project. [See the network checks and output](../examples/sandbox/2026-11-24-native-profiles.txt)

Approving a registry gives the agent access to every package there. If only the build needs dependencies, install them in your project image and keep the registry blocked during agent sessions. [Build a co:op project image](box.md#your-own-image-agentdockerfile)

## How the agent signs in without getting your key

The agent’s CLI gets a placeholder. co:op checks each provider request outside the box and adds your key or sign-in token before forwarding approved requests. Code in the box can still make requests that count against your account. [How co:op handles provider credentials](networking.md#provider-credentials-stay-outside-the-box)

Your app’s API tokens work the same way. The box gets a fake value, and co:op adds the real token only on the requests you approve. [Keep API secrets outside the box](secrets.md#api-secrets)

Anything the agent can read may be sent to its provider. To hide a private file such as `customers.csv`, add its path to `.coopignore` at the repo root.

```text
customers.csv
```

Cloud connectors on your provider account keep their own access. [Choose which files to hide](secrets.md)

[Try the file and network checks in a disposable project](https://coop.dryga.com/sandbox-guide.html).
