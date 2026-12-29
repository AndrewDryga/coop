# Secrets

Your project holds secrets of its own: `.env` files, private keys, API tokens. co:op keeps them
out of the box in three ways:

- [Secret files stay hidden.](#hidden-files) The box can't read `.env`, private keys or the files
  you list in `.coopignore`.
- [`coop secrets find`](#secrets-inside-files) finds secrets left inside ordinary files.
- [`coop secrets add`](#api-secrets) lets your app use an API token while the box holds only a
  fake value.

`coop doctor` checks that hiding works on your computer. See
[what it checks](https://coop.dryga.com/docs.html#doctor).

## Hidden files

co:op leaves hidden files and folders out of the [private checkout](box.md#your-checkout-and-git).
On a shared mount, the box can see that a hidden file exists, but can't read it.
How the box treats common names:

| Files and folders | Example | In the box |
|---|---|---|
| `.env`, `.env.*` | `.env.production` | hidden |
| `*.tfvars` | `infra/prod.tfvars` | hidden |
| `*.pem`, `*.key`, `id_rsa*` | `certs/server.key` | hidden |
| `secrets/`, `.ssh` | `secrets/stripe.json` | hidden |
| dotfiles ending in `secrets` | `.shell-secrets` | hidden |
| config files called `secrets` | `secrets.env`, `secrets.yml` | hidden |
| source files and docs | `secrets.go`, `secrets.md` | readable |
| recognized certificate bundle names | `cacert.pem` | readable |
| templates ending in `.example`, `.sample` or `.template` | `.env.example` | readable |
| key files, even as templates | `id_rsa.example` | hidden |

The built-in list recognizes certificate bundles by filename, ignoring letter case. The only
`.pem` exceptions are `cacert.pem`, `cacerts.pem`, `ca-bundle.pem` and `ca-cert.pem`. It also
recognizes `ca-bundle.crt` and `ca-certificates.crt`. A file called `C2PA-TRUST-LIST.pem` stays
hidden even if it contains only certificates. A hidden folder or a `.coopignore` rule can
still hide any of these files.

The rules look at names, not at Git: a tracked file that matches is hidden too. A project image build
leaves out every file that is hidden in the box, so `COPY` can't find it. It also leaves out `.git`,
`.agent/project.yaml`, files Git ignores and what the build's `.dockerignore` excludes.

### Show one tracked file

To show a tracked file that a built-in name hides, such as a public certificate list, approve its
present content. Run this in a terminal on your computer from the checkout:

```bash
coop approve --share-file marker/trust/C2PA-TRUST-LIST.pem
```

New boxes and image builds can then read that version. A box cannot change the file. When the file
changes, it is hidden again until you approve the new version: `coop approve` asks about it, and a
launch names it. In the Mac app, select the project, open **Loadout** and **Secrets**, and use
**Hidden files**. A green eye marks each file that boxes read.

The approval is for one path in one checkout, and it stays on your computer, out of every box's
reach. New forks take a copy. The file must be in the last commit and at most 1 MiB. A hidden folder, a
[`box.private`](box.md#private-folders-boxprivate) folder or a `.coopignore` rule still hides it, and a project service still needs
[its own approval](box.md#secret-files-in-services). To hide the file again, run
`coop approve --unshare-file` with its path.

A private key, or a file with another secret name such as `.env`, can be shown the same way. The
question then says that it is a secret. In the Mac app, a key icon after the file's name marks it. A
program that answers with `--digest <digest> --yes` must add `--secret`.

If co:op cannot read its record of these approvals, every file stays hidden. Run
`coop approve --reset-hidden-files`, or press **Reset** in the Mac app, to start a new record.

co:op also hides [Git-ignored dotfiles and local editor settings](box.md#local-editor-settings).
An ordinary ignored file such as `serviceAccount.json` can still be readable. Add it to
`.coopignore` to keep it private regardless of Git's index or ignore rules.

### Your own paths: .coopignore

The built-in list can't know where your repo keeps its own secrets, such as live keys in
`config/stripe.live.json`. List those paths in a `.coopignore` file at the repo root, one pattern
per line:

```text
# every prod.yml, at any depth
prod.yml
# a path from the repo root
config/stripe.live.json
# the .yml files directly in config/
config/*.yml
# every vault folder, with its contents
vault/
```

Patterns can use `*`, `?` and `[...]` within one path segment, but not the `**` or `!` of
`.gitignore`. A comment needs its own line: `prod.yml  # note` is one pattern, comment included.

A path without wildcards, such as `config/stripe.live.json`, also hides every file or folder
called `stripe.live.json` below that `.coopignore`. Renaming `config/` therefore can't reveal the
secret.

A `.coopignore` applies below its folder, including to nested repositories such as submodules and
Git worktrees. co:op also reads the `.coopignore` files in the folders above the project, except
in your home folder and the folders that contain it, such as `/`. An agent that creates `sub/.git`
therefore can't reveal `sub/secret.yml` to a new box started in `sub/`.

To share rules across projects, put a `.coopignore` in a folder above them, such as
`~/Projects/.coopignore`. Paths in that file start from its folder:

```text
# ~/Projects/.coopignore
# hides config/*.yml in the ~/Projects/app project
app/config/*.yml
```

co:op ignores `~/.coopignore`, and a `.coopignore` in a folder that another user owns, such as
`/tmp`.

If a box moves a hidden file or folder to a path that no rule matches, such as a file hidden by
`config/*.yml` after `mv config cfg`, later boxes and co:op's commands still hide it there. At its
original path, the current rules decide whether it is visible.

`coop fork merge` refuses a change to a hidden file unless you pass `--force`. A merge from an
isolated fork always refuses it.

A `.coopignore` must be a readable regular file of at most 1 MiB. If an invalid `.coopignore`
could hide a file that no other rule hides, co:op refuses to start the box.

### SSH keys and agent forwarding

We don't recommend giving an agent SSH access. Once the agent signs in to a server, it works
outside the box: it can do anything your account on that server allows, and co:op's file and
network rules don't apply there. For servers, we recommend [emisar](https://emisar.dev/). emisar
gives the agent only the actions it needs, such as reading container logs, without your SSH key,
and can ask you before a change like a restart. For Git,
[HTTPS with an API secret](#push-over-https) is narrower: a fine-grained token can push to one
repository and nothing else.

co:op hides `.ssh` folders in your project and never gives the box your SSH agent. If a run still
needs SSH, allow it one server at a time.

#### Example: sign in to a server

Say an agent should check logs on `deploy.example.com` as the `deploy` user.

1. Make sure your key is in your SSH agent:

   ```bash
   ssh-add -l                  # the keys it holds
   ssh-add ~/.ssh/id_ed25519   # add one
   ```

2. Add the server to `.agent/project.yaml`:

   ```yaml
   box:
     ssh:
       - host: deploy.example.com
         user: deploy
   ```

3. Run `coop approve` and confirm the server, the user and your key. Then confirm the server's
   host keys, which co:op reads from the server and compares with your `~/.ssh/known_hosts`.
4. Start a run. `ssh` works in the box as usual:

   ```bash
   coop run -- ssh deploy@deploy.example.com \
     'tail -n 50 /var/log/app.log'
   ```

After that, every run in this project can sign in to that server until you remove it from
`box.ssh`. After you remove or change an approved entry, runs don't start until you run
`coop approve` again. After you only add an entry, runs start without it until you approve it.

For GitHub, add this entry, and `git push` over SSH works in the box:

```yaml
box:
  ssh:
    - host: github.com
      user: git
```

Every field is in the [`box.ssh` reference](configuration.md#ssh-hosts-boxssh).

To allow a server for one run without saving anything, pass `--ssh` to `coop run`, `coop shell` or
an agent command, and confirm the server's host keys when the run starts. Add `:<port>` for a port
other than 22, and repeat the option for more servers:

```bash
coop claude --ssh deploy.example.com
```

#### How it works

Your key never enters the box. The box gets an SSH agent run by co:op. That agent passes a sign-in
to your own SSH agent only when:

- the sign-in goes to an approved server
- the server shows the host key that co:op recorded
- the user matches the entry's `user:`, if it has one

Everything else is refused:

- other servers
- adding or removing keys
- forwarding the agent with `ssh -A`
- signing anything that isn't a sign-in, so commits can't be SSH-signed in the box

`coop net inspect` shows every sign-in and refusal, and `coop net blocked <host>` explains a
refusal.

Rules and limits:

- Use the server's host name, not its IP address. In a filtered run, co:op's gateway connects to
  the server by that host name (see [SSH in filtered runs](networking.md#ssh)), and a server on a
  private address needs an open run. If you only know the IP address, try the host name that
  `dig -x <ip>` prints.
- If your SSH agent holds more than one key, set `key:` to the one to use.
- If a server's host key changes, set `host_key:` to the new fingerprint and run `coop approve`.
- Offline runs and remote sessions get no SSH agent.

What an approval still allows:

- A sign-in opens a whole session: a shell on the server, and connections from that server to
  other hosts through `ssh -D`, `-L`, `-W` and `ProxyJump`.
- On GitHub, the approval applies to every repository your key can push to, force pushes
  included.
- Every server that shares a recorded host key is approved too.

Mounts, environment variables and MCP servers you add can give the agent more access. Keep
folders that hold keys or tokens out of the box, and give the agent tools limited to the actions
it needs. See how to [connect MCP servers](integrations.md#mcp-servers).

## Secrets inside files

co:op hides whole files, so a token pasted into an ordinary file stays readable.
`coop secrets find` scans for known provider tokens, private keys and long random values assigned
to variables like `API_KEY` or `PASSWORD`. It reports each finding as `file:line` and exits 1 when
it finds one, so it works before a run and in CI:

```bash
coop secrets find
coop secrets find --include-ignored  # also files Git ignores
```

The report never shows a value. In a project that hides `config/stripe.live.json` with
`.coopignore`, the scan still reports the key in it:

```text
✗ 1 possible secret found

  config/stripe.live.json:2
    Stripe key
    Hidden from the box, but Git would commit this file.

Remove real secrets from files you intend to commit.
If this is a false positive, add this entry to .coopsecretsignore
and replace <reason> with an explanation:

  # config/stripe.live.json — Stripe key
  fp-v1:01e7bb5857e09cfa0f03f0785ddbaed4cd8c0c11945566069d0709fc0df27dd4 # <reason>
```

- The default scan reads the files Git would commit, hidden ones included, because hiding a file
  from the box doesn't stop you from committing or pushing it. It also reads co:op's Git-ignored
  task files and notes under `.agent/`.
- `--include-ignored` adds the other Git-ignored files the box can read, except those in
  dependency and build folders such as `node_modules`, `vendor` and `dist`.
- If the scan can't read a file, it fails, so a permission error can't produce a clean result.
  If it can't open a folder, the default scan warns that the files Git doesn't track in that
  folder weren't checked, and `--include-ignored` fails.
- The command also lists changed files that can run commands on your machine, such as commit
  hooks, editor or agent settings, Compose files and the Makefile. With `--include-ignored` it
  also lists Git-ignored files, including local settings hidden at launch, and checks build and
  install commands in staged and working files. A changed npm script appears even if the working
  copy has since changed back. A dependency version bump alone stays quiet. Read these changes
  before running your tools. This list never changes the exit code.

After a change to the `Makefile`, for example, the scan ends with:

```text
Review files that run commands
  Makefile
    Runs when you use make.

  Read these changes before running your tools.
```

For a false positive you've reviewed, copy the entry the scan prints into `.coopsecretsignore` at
the project root and replace `<reason>` with your reason. Here a test fixture holds an expired
token:

```text
# test/fixtures/expired-session.json — JWT
fp-v1:f144933b669bf2af2af27f0cb621255d178e6762edc3c6f6fa7216f88d0f3b8b # expired test token
```

The next scan passes:

```text
✓ No new possible secrets found
  1 finding ignored by .coopsecretsignore.
```

An entry without a reason, or with `<reason>` left in, stops the scan with the line to fix. The
entry identifies that exact finding without storing the secret. Adding a line above the finding
doesn't invalidate the entry, but changing the value or moving the file does. The entry applies
only to this command: fork merges, checkpoint uploads and session redaction still check every
finding.

## API secrets

When the app you're building needs a real API token, such as `GH_TOKEN` for GitHub, save it with
`coop secrets add` instead of keeping it in a file. Inside the box, the `GH_TOKEN` environment
variable is set to a fake value. co:op replaces it with the real token in the request headers, but
only on requests you approved. An agent that prints the variable, or sends it anywhere else,
reveals only the fake value.

### Example: gh api

Say your scripts read issues with `gh api`. Save the token once, followed by every host it may be
sent to:

```bash
coop secrets add GH_TOKEN api.github.com
```

Type or paste the value at the prompt:

```text
GH_TOKEN:
✓ Saved GH_TOKEN for api.github.com

List the requests it may be used for in .agent/project.yaml, then run coop approve:
  box:
    secrets:
      GH_TOKEN:
        - GET https://api.github.com/**
```

co:op saves the value in `~/.config/coop/secrets.json`, which no box can mount. A project can't
add hosts to that list. The printed line allows every `GET` request to the API. Narrow it to the
requests your scripts make, and approve them:

```yaml
box:
  secrets:
    GH_TOKEN:
      - GET https://api.github.com/repos/acme/app/**
```

```bash
coop approve
```

Now `gh` works in the box as usual. It sends the fake value in its `Authorization` header, and
co:op replaces that with the real token because the request matches the approved line:

```bash
coop run -- gh api repos/acme/app/issues --jq '.[].title'
```

The variable holds only the fake value:

```bash
coop run -- sh -c 'echo $GH_TOKEN'
```

```text
coop_decoy_GH_TOKEN_…
```

co:op refuses a request that isn't on the list, such as `gh api -X DELETE repos/acme/app`, with a
403 that shows the line to add.

`gh` isn't in co:op's base image. Add it to your
[`.agent/Dockerfile`](box.md#your-own-image-agentdockerfile) (`apt-get install gh` on the Debian
base) and run `coop build`.

### Push over HTTPS

Git in the box can push to github.com with a saved token. Save the token for `github.com`, list
the two requests a push makes, and run `coop approve`:

```bash
coop secrets add GH_TOKEN github.com
```

```yaml
box:
  secrets:
    GH_TOKEN:
      - GET https://github.com/acme/app.git/info/refs
      - POST https://github.com/acme/app.git/git-receive-pack
```

co:op sets a Git credential helper for `https://github.com` in the box. The helper answers with
the user `x-access-token` and the fake value, and co:op replaces the fake value with the token on
these two requests. To fetch with the token too, add
`POST https://github.com/acme/app.git/git-upload-pack`. The paths follow the remote URL, so use an
`https://github.com/acme/app.git` remote. We recommend a fine-grained token limited to that
repository, with Contents write, so the token can't change anything else in your account.

The helper works for github.com only. Keep the Git lines for github.com under one secret. When two
secrets have them, Git gets no credential.

### Which requests a line allows

Each line is a method and an `https` URL. The method is `GET`, `HEAD`, `POST`, `PUT`, `PATCH`,
`DELETE`, `OPTIONS` or `ANY`. A trailing slash is optional. Query values may vary. When a URL has a
`_method` query parameter, using the secret requires an `ANY` line for that host and path.
The review in `coop approve` and the desktop explains the patterns in the proposed rules.

| Line | Allows |
|---|---|
| `GET https://api.github.com/repos/acme/app` | `GET` and `HEAD` requests to that path |
| `POST https://api.github.com/repos/acme/*/issues` | `POST` requests where `*` is one path segment, such as `web` |
| `GET https://api.github.com/repos/acme/app/**` | `GET` and `HEAD` requests to that path and every path below it |
| `ANY https://api.github.com/**` | every GitHub API request, with any method |
| `GET https://*.example.com/**` | `GET` and `HEAD` requests to one label under `example.com`, such as `eu.example.com`, as in network rules. Save the secret for `*.example.com` too. |

When a download redirects, the broker returns the redirect to the client. If the client
follows it, co:op checks the new request separately. For a public archive on a second
host, the client can download without a token if the network rules allow that host.
Approve token use on the second host only if the archive needs it.

A project can list up to 16 secrets, 64 lines per secret and 32 hosts in total.

`coop approve` records each secret's requests with the project's network approval. After you
change an approved secret's requests or its `optional` mark, filtered and open runs don't start until
you approve it again. After you only add a secret, they start without it until you approve it.
After you only remove a secret, they start without it and need no new approval. Offline runs don't
use secrets. A remote session gets its secrets from its controller. See
[the session API](session-api.md#api-secrets-in-remote-sessions).

### Optional secrets

A box doesn't start while a secret it lists isn't saved on the machine. When only some work needs
a secret, such as a paid API key, mark it optional with the mapping form:

```yaml
box:
  secrets:
    GH_TOKEN:
      - GET https://api.github.com/repos/acme/app/**
    OPENAI_API_KEY:
      optional: true
      requests:
        - POST https://api.openai.com/v1/**
```

When an optional secret isn't saved, the box starts without its variable, and the launch names it
with the command that saves it:

```text
⚠ OPENAI_API_KEY not set: not saved on this machine · coop secrets add OPENAI_API_KEY api.openai.com
```

The agent's instructions name the missing secrets too. A filtered box doesn't allow the secret's
requests while the secret is missing. `coop approve` marks each optional secret, and turning
`optional` on or off is a change you approve again. A secret in the list form is required.

### Change or delete a saved secret

```bash
coop secrets                               # values, hosts, projects and use
coop secrets add GH_TOKEN api.github.com   # a new value and hosts for this project
coop secrets use GH_TOKEN                  # use a value another project has
coop secrets rm GH_TOKEN                   # this project stops using it
```

A secret's value belongs to the projects you give it to. `coop secrets add` saves it for the
project you run it in, and no other project can use it until you run `coop secrets use` there. A
name can have several values, and a project has one value of a name at most. Two client projects
can each hold their own `GH_TOKEN`, and two checkouts of one project can share a value.

`coop secrets` prints one row per saved value: its hosts and projects, never the value, and how
runs on this machine used the name: how many requests carried it, when the last one did, and how
many requests co:op refused. A row with more than two hosts or projects shows the first two and
how many more; `coop secrets ls --json` lists all of them.

Saving again replaces the value and hosts for every project that shares it. `--own` gives this
project a value of its own and leaves the shared one to the others. With several values saved,
`coop secrets use GH_TOKEN <folder>` takes the one the project in that folder uses.

`coop secrets rm` makes this project stop using its value. The value is deleted when no other
project uses it, and co:op asks first, because it can't show or restore a value.
`coop secrets rm GH_TOKEN --all` deletes every value of the name. Running boxes keep
the value until they stop. A project that still lists the secret in `box.secrets` doesn't start
until it has a value again, or you remove it from `box.secrets`. An
optional secret only goes missing from the next box.

### In the desktop app

The Loadout page holds what agents are given: presets, MCP servers, skills, secrets and SSH servers. Its **Secrets**
tile shows how often runs used a secret and opens a table with one row per saved value: the secret's name, the sites the value may go to,
how runs used the name, and the projects that use the value. A secret that projects list and
nobody saved has a row with **Add the value**. Selecting a project in the sidebar keeps the rows
of that project.

A press on a row opens a panel beside the page. Leave the value field empty to keep the saved value, or
type a new one. Under it you tick the sites the value may be sent to and the projects that use
it. A project that lists the name and has another value, or none, is listed too: ticking it gives
it this value. Unticking a project takes it off the value, and its file keeps the entry.

**Add** above the table lists a new secret in a project. You choose the project and give the
name and one row per request it may be sent with: a method and an `https` URL, such as `GET` and
`https://api.github.com/repos/acme/app/**`. The form marks a field it can't use as you type.
co:op adds the entry under `box.secrets` in `.agent/project.yaml` and changes no other line. The
form then asks for the value, and after that opens the project's access request for your approval.

**Delete** in the panel deletes that value, after it asks once more, and takes the entry out of the
file of each project that used it. Other values of the same name stay.

Saving a value approves nothing. The request lines still wait for your approval under Needs you,
as with `coop approve`. A change to a project's file is a change you approve before its next run.

An agent can also put a card for a secret in its conversation. The card shows the name and the
sites and requests the project file lists, and has a field for the value. The agent never sees
what you type. After the save, co:op tells the agent that a value is saved, so it can test it.

The value goes from the form to co:op's store and nowhere else. The app keeps it out of drafts,
undo, the clipboard, search, diagnostics and the files it writes for agents.

### When an agent needs a secret

An agent can't save or receive a secret. It has one tool, `secrets_request`, which tells you that
its work needs a secret the project file lists, with one line of reason. The request appears in the
desktop app under Needs you and on the Loadout page, with the agent's reason shown as its
own words. You save the value there, or decline.

The tool tells the agent only how far your answer has come: waiting, saved, ready or declined. It
never tells the agent which secrets are saved on your computer or for which sites. A name the
project file doesn't list is refused, and a fork asks for its project, so a secret added only in
a fork has to land before anyone is asked. A project can hold 8 open requests, and a request you
don't answer goes away after 7 days.

### What happens to a request

In filtered and open runs, co:op's broker reads every request the box sends to a host listed in
`box.secrets`. Clients reach the broker in two ways: the box's `/etc/hosts` points each exact host
at it, and clients that use the box's `HTTPS_PROXY` are sent there too. `NO_PROXY` lists
`localhost` and the services in the project's `compose.yaml`, so the box reaches those directly.
co:op adds the run's certificate to the box's system certificate list and points Python's
`requests` at it.

- If a request carries the fake value in a header and a line approves it, the broker sends it
  with the real value. In the `Authorization` header, the broker also replaces a fake value inside
  a base64 token, such as Basic auth.
- If no line approves it, the broker refuses the request with a 403 that shows the line to add.
  In a filtered run, `coop net blocked` lists the refusal.
- A request without the fake value is sent when a line matches it or the run may reach the host
  anyway. In a filtered run, a line allows its requests without a network rule.
- In a response, the broker replaces the real value with the fake value, and a re-encoded
  `Authorization` token with the one the box sent. Range requests are sent without their range, so
  a value can't come back in pieces.

The fake value stays the same for one project on one machine, so a token your app saved in its
development data keeps working.

### What it doesn't cover

- The broker replaces the fake value only in headers. A token sent in a URL or a request body
  arrives as the fake value.
- A signed request, such as AWS SigV4, is computed from the secret, so the fake value can't sign
  it.
- A WebSocket or other upgraded connection can't use a secret. A response that co:op can't
  decompress is refused when its request used a secret, because co:op can't check it for the real
  value.
- Project services don't get API secrets.
- `/etc/hosts` can't hold a wildcard host such as `*.github.com`, so only clients that use
  `HTTPS_PROXY` reach the broker for it. For Node's built-in `fetch`, set
  `NODE_USE_ENV_PROXY: "1"` in `box.env`.
- Point clients that ship their own certificate list, such as Java or Elixir's CAStore, at
  `/etc/ssl/certs/ca-certificates.crt`. An image that isn't built on co:op's base image keeps its
  system list unchanged, so point clients at `$SSL_CERT_FILE` there.
- In an open run of a project that lists port 443 in `serve.ports`, the box keeps that port, so
  its secret hosts are reached only through `HTTPS_PROXY`.
- A response that repeats the real value in another encoding, such as hex, reaches the box.
- A run refuses a secret for a host that its agent signs in to, such as `api.openai.com` in a
  Codex run. Other agents' runs can use it, and a host an agent only downloads from is allowed.
- The agent can still do everything the approved requests allow, so give the token only the access
  your app needs.
- co:op doesn't read request bodies. On a server that takes a request's method from a `_method`
  form field, a `POST` line also allows `PUT`, `PATCH` and `DELETE` on the same path.

## How hiding works

On shared mounts, co:op hides files in one of two ways. **eBPF protection** denies access to
a hidden file in the kernel. **Mount protection** mounts an empty read-only file or folder over it.
Run `coop doctor` to check which protection you have. Only kernel protection can
block a new Git-ignored dotfile in a shared folder after the box starts.

A ready [Apple Container](networking.md#apple-container) runtime enforces the rules in the
box's own kernel. On Docker, co:op uses eBPF protection when all of these hold, and mount
protection otherwise:

- The box runs on Docker, without rootless mode or user-namespace remapping, and without
  container options that conflict with the protection.
- The project is on APFS on a Mac, where the Docker VM enforces the rules, or on ext4 or xfs on
  Linux.
- Docker uses cgroup v2 with the `cgroupfs` or `systemd` cgroup driver. With `systemd`, co:op asks
  systemd over the system bus for the cgroups that hold its boxes.
- The kernel runs the BPF security module (BPF LSM) and provides every hook co:op needs.
  On 64-bit Arm and x86 Linux 6.12, co:op can guard file attributes through both
  ioctl hooks when the kernel lacks the newer attribute hooks and system calls.
  A partial set does not qualify. If the module is off, add `bpf` to the `lsm=` boot parameter.

What a box image's Dockerfile says does not change the choice. If the image has a `HEALTHCHECK`,
co:op starts the agent's box under eBPF protection with the healthcheck off, because Docker would run that command
outside the protection. A service keeps its healthcheck. A box image that declares a `VOLUME` at
`/` or `/.coop-fs`, the folder the protection runs from, does not start: remove that line and run
`coop build`.

`coop doctor` reports why a project gets mount protection, and tries to read test secrets in a
real box. A launch doesn't test the protection, so run `coop doctor` after you update Docker or
OrbStack. co:op builds the eBPF helper inside Docker, so you don't install any packages on the
host.

### What the box sees with eBPF protection

With eBPF protection, the box can't read or change a secret, including through another letter
case, an equivalent Unicode spelling, a symlink or an existing hardlink. Each attempt returns
`Permission denied`. The box also can't connect to a Unix socket in a hidden folder, such as
one another container serves from the project. Public files stay writable, ordinary public
hardlinks work, and `.coopignore` is readable but can't be changed.

Some tools stop at that error, such as Terraform when it opens `terraform.tfvars`. To keep them
working, each hidden file that exists when the box starts, up to 1,000 per launch, shows up as an
empty read-only file instead. In a Git repository, only Git-ignored files do, because an agent's
`git add -A` would commit a tracked or new file as empty. So add your secrets to `.gitignore`. The
box can't delete or rename a folder that holds one of these files.

A hidden file that Git tracks stays denied. In the box, `git status` shows it as modified, and a
Git command that reads it, such as `git diff HEAD`, stops with `cannot hash` and exit status 128.
That exit status is a failed check, not a clean tree. co:op lists these paths in the agent's
instructions, with `git status` and `git diff` commands that leave them out. Those commands say
nothing about the hidden paths, so check those on the host. `coop-delegate` leaves the same paths
out of the checks it makes before it tries a fallback agent. `git rebase` refuses to start in such a
box, so a fork's loop rebases such a fork on your machine
([When forks conflict](forks.md#when-forks-conflict)).

`stat` works on the other hidden files, so `find` and tools that list a folder keep working:

| On a hidden path | Result |
|---|---|
| `stat` on a file | the file's real size, times, mode, owner and link count |
| extended attributes of a file | read as empty |
| `readlink` on a symlink | fails |
| `stat` on a folder, or on anything inside it | fails |
| `ls -l` in the folder's parent | shows the folder's entry with an error |

The [filesystem protection contract](#filesystem-protection-contract) says how eBPF protection
treats files that you create or edit after the box starts.

### Tools that scan the project

For tools that scan the repository, co:op sets `COOP_BOX=1` inside the box. When it is set:

- Skip paths that return a permission error (`EPERM` or `EACCES`) on metadata lookup, folder
  traversal or file reads, including a denied folder's subtree.
- Treat a denied path as unreadable, not as an empty file.
- Report the skipped paths, so the result shows which files were checked, and keep reporting other
  errors.

A successful `stat`, or a path in the list of tracked files, doesn't mean the contents can be read.
The box has no list of hidden paths, so handle the filesystem error instead of reproducing the
hiding rules.

### What the box sees with mount protection

With mount protection, `stat` on a secret shows the size and times of the empty file or folder,
not the real ones. On a case-insensitive disk, co:op also mounts an empty file over every
uppercase and lowercase spelling of a hidden filename with up to 11 letters, and over every
spelling of `.coopignore`.

Before starting the agent, co:op checks the checkout again after service setup. If a new hidden
file, a change to the rules or a sharing decision changes what the agent would see, co:op asks
you to start the box again. Ordinary source edits can continue during setup.

On a shared mount, mount protection hides only what exists when the agent or service starts.
A secret you create on the host later at a public path, such as a new `late.pem` or `.env.local`,
is readable in that box until it restarts. A file created inside an already hidden folder is not,
because the box sees only the empty folder. So create secrets before you start an agent, keep them in a hidden folder
such as `secrets/`, or restart the agent after you add one. The box can't rename a hidden folder.
It can rename a folder that holds a hidden file, and the file stays hidden at its new path.

An agent with mount protection also checks the hidden symlinks when it starts, as eBPF protection
does: a hidden symlink that leads to a path the box can read, such as from `.env` to `notes.txt`,
stops the launch and is named, with the same rules as in the contract below. A service with mount
protection doesn't check them.

### When mount protection can't cover a filename

A filename with more than 11 letters or a non-ASCII letter, or a project with too many spellings
in total, exceeds what co:op can mount. The box or service could then read the file under another
letter case, so co:op refuses to start the agent or service. To fix it, either:

- move the file into a hidden folder, or
- run `coop approve --case-exposure` to review the listed files and accept that they stay readable
  under another letter case with mount protection. Plain `coop approve` reviews network access and
  doesn't accept any file exposure.

The approval applies to those exact paths, including their future contents, for new agent and
service runs. A newly exposed path needs another approval, and running boxes don't change.
`.coopignore` can't be approved this way. `COOP_ALLOW_CASE_EXPOSED_SECRETS=1` exposes the files
for a single run. With eBPF protection, these files stay hidden and need neither.

### Filesystem protection contract

This contract describes eBPF protection. Mount protection hides only what exists at start, as
described above, and a launch that uses it says so under "Protecting secrets".

co:op trusts the host and your editors. Each time co:op starts an agent or service with eBPF
protection, it records the current hiding rules and the protected files and folders. While the box
runs, it checks every file the box opens against the built-in list. As a result:

- Ordinary edits to public files work immediately.
- A path that is already protected stays protected when you edit it or save it atomically on the
  host, even when a parent folder is replaced. Existing hardlinks keep their protection when the
  original file is replaced.
- A new file that the built-in list matches, such as `late.pem` or `.env`, is unreadable in the
  box as soon as it exists, in any letter case or Unicode spelling. The box can still create,
  overwrite, truncate or delete such a file, so installers and key generators keep working. The
  box can't read the file, rename it, or rename another file to a matching filename. So a tool in
  the box that saves a new secret by writing a temporary file and renaming it fails with
  `Permission denied`. Writing the file directly under its final name works. `unzip` also opens
  each file it extracts for reading, so it can't extract such a file.
- The box can make a symlink with such a filename only to another filename that the built-in list
  matches, in the link's folder or a folder above it, such as `ln -s .env.production .env` or
  `ln -s ../../.env .env`. The host follows a symlink when it writes the file, so a link from
  `.env` to `notes.txt` would put your secret where the box can read it. Any other link with such a
  filename fails with `Permission denied`: a link to `.env.example`, which the box can read, a link
  through another folder such as `certs/server.pem`, an absolute link, and a link to a non-ASCII
  filename. A `git clone` or `git checkout` that would make such a link fails at that file.
- Such a link can lead to a folder above the project. In a project at `~/app`, a link from `.env`
  to `../.netrc` makes a file you save as `.env` replace `~/.netrc`, and a link from `.ssh` to
  `../.ssh` makes a tool that writes `~/app/.ssh/authorized_keys` write `~/.ssh/authorized_keys`.
  The box still can't read either file.
- A hidden symlink that exists when the agent or service starts, such as one an earlier box made,
  must lead by a relative path, through folders that are not links, to a hidden file or folder in
  the project or to a missing name inside a hidden folder, or lead to a filename that the built-in
  list matches in the link's folder or a folder above it. Otherwise co:op doesn't start the agent
  or service and names the link. This covers a link named in any letter case or Unicode spelling
  that the disk treats as a name on the list, such as `x.tfvarſ`, which a Mac opens for
  `x.tfvars`. A link to a file outside the project, such as from `.env` to
  `/Users/you/keys/app.env` or to `../main/.env` in another Git worktree, is refused too. Replace
  such a link with the file it leads to, which co:op hides by its name. To share one file between
  Git worktrees, keep it in the folder above them and link `.env` to `../.env`. When the link leads
  to a secret in the project that co:op doesn't hide, list that file in `.coopignore`.
- The box can rename a folder that held no hidden file when it started, and put a symlink in its
  place that leads outside the project, such as to its provider folder, to a folder you mount with
  `COOP_RUN_ARGS`, or, with OrbStack, to a Docker volume that the box mounts. A file you then save
  into that folder on the host is written there, and the box can read it. The box can't rename or
  replace the project folder, a hidden folder such as `secrets/`, or a folder that held a hidden
  file when it started, so save a new secret in one of those.
- The box can set such a file's permissions to the ones it has or fewer, as `chmod 600` and
  `install -m 600` do, but it can't add a permission with `chmod` or change the file's owner or
  group. A tool that creates the file and then adds permissions with `chmod`, such as
  `install -m 644` or `rsync --inplace`, fails with `Permission denied`. Tools that create the file
  with its final permissions, such as `ssh-keygen`, `cp`, `tar -x`, `npm install` and
  `pip install`, work. ACLs are not checked: on Linux, `setfacl` can still add permissions, and so
  can `cp -p`, which copies them as an ACL. Docker's file share on a Mac has no ACLs, so there
  `cp -p` fails, and `chown` on such a file fails even when it names the owner the box shows.
- The box can create such a file before you save it on the host, or delete one you saved after the
  start and create it again. It still can't read the file. A host tool that writes into an
  existing file keeps that file's permissions, so a secret you then save there, such as with
  `printf > .env` or `ssh-keygen -f id_ed25519` answering yes to overwrite, keeps the box's `644`,
  or `666` if the box chose it, and other accounts on this computer can read it. After you save a
  secret into a file that a box may have created, run `chmod 600` on it.
- Inside a hidden folder, the box can't create a file or folder, or move a file in.
- Restart the affected agent or service after you change `.coopignore`, create a file that only
  `.coopignore` hides, create a hidden folder, mark an already-public file or folder as secret, or
  create an unprotected hardlink to a secret from the host. Protection that is already running
  doesn't reload its rules or revoke memory mappings that were already readable.
- On the host, to save a secret atomically, write the temporary file outside the project or
  inside an already hidden folder. A new temporary file at a public path is protected only when
  the built-in list matches its filename.
- Protection belongs to the file or folder, not to its path. Removing the hiding rule doesn't make
  a hidden secret public while it still has another hardlink in the project. Remove the other
  hardlinks and restart before you make the original file public.
- When you approve a hidden file for a service, the service can read that file, its other
  hardlinks and your later in-place edits on the host. The approval never allows writes. If the
  file is replaced, start the service through co:op again so that it can read the new file.

A separate helper enforces the rules in the kernel, and the agent gets no BPF privileges. If the
helper exits, all access to the shared project files is denied until co:op removes that agent or
service. On Linux the denial applies to the whole disk that holds the project, so the box usually
can't run its own programs either.

Stopped service containers keep their protection for a later restart. After a VM reboot, co:op's
guard runs before an image's start command and its healthchecks, and refuses to run image code
under the old protection. Start the service through co:op to get new protection.

### The helper on AppArmor hosts

With the `systemd` driver, the helper talks to systemd over the system bus. Docker's default
AppArmor profile blocks that, so on an AppArmor host such as Ubuntu the helper runs without
AppArmor. To run the helper under co:op's own profile, run this once:

```bash
coop setup apparmor
```

`coop doctor` suggests the command when it would help, and again when an update changes the
profile. The command installs the profile in `/etc/apparmor.d` through Docker, without sudo, and
the profile loads on every boot.

The profile has Docker's default rules, which deny mounts and writes to kernel settings, plus the
two systemd calls that start and stop co:op's slices. Other system bus calls stay blocked. AppArmor
can't check the arguments of those two calls, so the profile doesn't limit what the helper could
do through systemd.
