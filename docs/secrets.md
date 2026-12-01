# Secrets

Your project holds secrets of its own: `.env` files, private keys, API tokens. co:op keeps them
out of the box in three ways:

- [Secret files stay hidden.](#hidden-files) The box can't read `.env`, private keys or the files
  you list in `.coopignore`.
- [`coop secrets find`](#secrets-inside-files) looks for secrets left inside ordinary files.
- [`coop secrets add`](#api-secrets) lets your app use an API token while the box holds only a
  decoy.

`coop doctor` checks that hiding works on your computer. See
[what it checks](https://coop.dryga.com/docs.html#doctor).

## Hidden files

co:op hides files and directories whose names look like secrets, including `.env`, `*.tfvars`,
`*.pem`, `*.key`, `id_rsa*`, `secrets/`, `.ssh`, dotfiles ending in `secrets` such as `.shell-secrets`, and config
files such as `secrets.env`. Source and docs like `secrets.go` and `secrets.md` stay readable, and
templates (`*.example`, `*.sample`, `*.template`) stay visible, except key names such as
`id_rsa.example`.

A normal `coop run`, `coop loop` or `coop shell` mounts your whole working tree, and `.gitignore`
doesn't control what the agent can read. A file Git ignores, such as `serviceAccount.json`, stays
visible unless a hiding rule covers it, so add it to `.coopignore`.

### Your own paths: .coopignore

Add a `.coopignore` at the repo root to hide your own paths:

```gitignore
# a file name, matched at any depth
prod.yml
# an exact path; its final name stays hidden if the parent moves
config/stripe.live.json
# a directory, hidden whole
vault/
```

Comments go on their own lines, as in `.gitignore`. `prod.yml  # note` is one pattern, comment and
all, and co:op warns about it at launch.

An exact-path rule also hides its final file or directory name everywhere that `.coopignore`
applies, so renaming the parent directory can't reveal the secret.

If a box moves a hidden file or folder somewhere no rule matches, the next box and co:op's own tools
still hide it wherever it appears in the project. This includes a file hidden by `config/*.yml` and
moved by `mv config cfg`, or a folder moved outside a nested `.coopignore`'s scope. At its original
path, the current rules decide whether it's visible.

A `.coopignore` applies below its folder, including to repositories nested inside it, such as
submodules or worktrees. co:op also reads the `.coopignore` files above the project, stopping
before your home folder, or just below `/` when the project is outside your home. Creating
`sub/.git` therefore doesn't let an agent reveal `sub/secret.yml` to a new box started in `sub/`.

To share hiding rules across projects, put a `.coopignore` in a parent folder such as
`~/Projects/.coopignore`. Paths in that file start from its own folder: `app/config/*.yml` hides
`config/*.yml` in the `app` project. These rules affect both box visibility and fork merges:
`coop fork merge` refuses changes to a hidden file unless you pass `--force`, and isolated forks
have no override.

co:op doesn't apply `~/.coopignore` to projects below your home folder, and it ignores a
`.coopignore` in a folder owned by another user, such as `/tmp`.

A `.coopignore` must be a readable regular file no larger than 1 MiB. If an invalid `.coopignore`
could hide a file that no other rule hides, co:op refuses to start the box and names the invalid
file.

### SSH keys and agent forwarding

We don't recommend giving an agent SSH access. A sign-in runs outside the sandbox: on the server,
the agent can do anything your account there allows, and none of co:op's file or network rules
apply. In practice it is a way out of the sandbox. For servers, we recommend
[emisar](https://emisar.dev/): it gives the agent only the actions it needs, such as reading
container logs, without your SSH key, and can ask for your approval before a change like a
restart. For git, use [HTTPS with an API secret](#push-over-https): a fine-grained token can push
to one repository and nothing else.

co:op hides `.ssh` folders in your project and never mounts your SSH-agent socket into the box. If
a run still needs SSH, list the hosts under `box.ssh` in `.agent/project.yaml`. Your key stays in
your SSH agent. The box gets a proxy that signs only sign-ins to those hosts, checked against each
server's pinned host key and, when you name one, the user you allow. Everything else is refused,
and every sign-in and refusal is recorded.

```yaml
box:
  ssh:
    - host: github.com
    - host: deploy.example.com
      port: 2222                    # default 22
      user: deploy                  # the only user the key may sign in as
      key: SHA256:abc…              # which key in your agent; needed when it holds several
      approve: always               # ask before every sign-in
```

```sh
coop approve
```

`coop approve` shows each host with its user and key. After your yes, it reads each server's host
keys, compares them with your `~/.ssh/known_hosts`, under the host's name or the addresses it
resolves to, and asks you to trust them before it pins them. A key that differs from your
known_hosts is shown in red and needs its own yes. Until a changed `box.ssh` is approved, launches
stop. Every field is in the [`box.ssh` reference](configuration.md#ssh-hosts-boxssh).

The key must be in your agent: `ssh-add -l` lists it, and `ssh-add` adds it. Without `key:`, co:op
uses the agent's only key and records which one it is, so adding keys later changes nothing.

For one run, pass `--ssh` to `coop run`, `coop shell` or `coop <agent>`. co:op shows the host keys
and asks before the run starts, and saves nothing:

```sh
coop claude --ssh github.com
```

In the box, `ssh` and `git` work as usual. Filtered runs reach an approved host by name through
co:op's gateway, so an IP address is refused, and a server on a private address needs an open run.
See [SSH in filtered runs](networking.md#ssh). `coop net inspect` shows each sign-in, and
`coop net blocked <host>` explains a refusal.

With `approve: always`, the run prints a line when a server asks for a sign-in, and you answer
with `coop approve` in another terminal within a minute. A loop has nobody to ask, so it refuses
those sign-ins.

The box sees only the approved keys. It can't add, remove or lock keys in your agent, forward it
with `ssh -A`, or have it sign anything but a sign-in, so commits can't be SSH-signed in the box.
What one approval still covers:

- A sign-in opens a whole session. On a server, that is a shell and the server's own network
  reach through `ssh -D`, `-L`, `-W` and `ProxyJump`, which co:op's network rules don't control.
- On GitHub, a sign-in covers every repository your key can push to, force pushes included.
- Pinning is by host key, so every server that shares a pinned host key is covered too.

Remote sessions and Apple's `container` runtime get no SSH agent.

Mounts, environment variables and MCP servers you add can give the agent more
access. Keep credential folders out of the sandbox. If the agent needs production access, give it
tools limited to the actions it needs.
See how to [connect MCP servers](integrations.md#mcp-servers).

## Secrets inside files

Hiding works by name, so a key pasted into an ordinary file stays readable. `coop secrets find`
looks for credentials inside files. It reports each finding as `file:line` and exits 1 when it
finds one, so it works before a run or in CI:

```sh
coop secrets find
coop secrets find --include-ignored  # also files Git ignores
```

- The scan still reports files hidden by built-in rules or `.coopignore` when Git would commit
  them. Hiding a file from the box does not prevent committing or pushing it.
- `--include-ignored` expands the scan to the whole visible tree.
- If the scan can't read a file, it fails and names that file, so a permission error can't produce
  a clean result. If it can't open a folder, the default scan still passes but names the folder
  in a warning, since files Git does not track there were not checked; `--include-ignored` fails.
- It also lists changed files that can affect what runs on your machine, such as commit hooks,
  editor or agent settings, Compose files and the Makefile. With `--include-ignored` it also lists
  such files that Git ignores, like `.claude/settings.local.json`. Review them before running
  anything. This separate report never changes the exit code.

To make this check ignore a finding you've reviewed, add the printed entry to `.coopsecretsignore`
at the project root and explain why. The entry identifies that exact finding without storing the
credential. Adding a line above the finding doesn't invalidate the entry, but changing the value or
moving the file does. The exception applies only to this check. Fork merges, checkpoint uploads and
session redaction still check every finding.

## API secrets

An app you're building may need a real API token, such as `GH_TOKEN` for GitHub. `coop secrets add`
lets the box use it without holding it. The box gets a decoy under the same name, and co:op puts the
real token in its place only on the requests you approved. An agent that prints the variable, or
sends it anywhere else, gives away only the decoy.

### Example: gh api

Say your scripts read issues with `gh api`. Save the token once, with the hosts it may ever be sent
to:

```sh
coop secrets add GH_TOKEN api.github.com
```

co:op asks for the value without showing it and keeps it beside your accounts in
`~/.config/coop/secrets.json`, which no box can mount. The project can't add hosts to that list.

Then list the requests the token may be used for in `.agent/project.yaml`, and approve them:

```yaml
box:
  secrets:
    GH_TOKEN:
      - GET https://api.github.com/repos/acme/app/**
```

```sh
coop approve
```

Now `gh` works in the box as usual. It sends the decoy in its `Authorization` header, and co:op
swaps in the real token because the request matches the approved line:

```sh
coop run -- gh api repos/acme/app/issues --jq '.[].title'
```

The variable itself holds only the decoy:

```console
$ coop run -- sh -c 'echo $GH_TOKEN'
coop_decoy_GH_TOKEN_…
```

A request the list doesn't cover, such as `gh api -X DELETE repos/acme/app`, is refused with a 403
that names the line to add.

`gh` isn't in co:op's base image. Add it to your
[`.agent/Dockerfile`](box.md#your-own-image-agentdockerfile) (`apt-get install gh` on the Debian
base) and run `coop build`.

### Push over HTTPS

git in the box can push to github.com with a saved token. Save it for `github.com`, list the two
requests a push makes, and run `coop approve`:

```sh
coop secrets add GH_TOKEN github.com
```

```yaml
box:
  secrets:
    GH_TOKEN:
      - GET https://github.com/acme/app.git/info/refs
      - POST https://github.com/acme/app.git/git-receive-pack
```

co:op gives the box's git a credential helper for `https://github.com` that answers with the user
`x-access-token` and the decoy, and the broker swaps in the token on these two requests. Add
`POST https://github.com/acme/app.git/git-upload-pack` to fetch with it too. The paths follow the
remote URL, so use an `https://github.com/acme/app.git` remote. A push to any other repository is
refused with a 403 that names the line to add. A fine-grained token limited to the repository, with
Contents write, keeps the rest of your account out of reach.

The helper covers github.com only. Keep its git lines under one secret: when two secrets have them,
git gets no credential and the launch says so.

### Which requests a line allows

Each line is a method and an https URL. `GET` also covers `HEAD`, and `ANY` covers every method. In
the path, `*` matches one segment and `**` any number of them, and a line matches any query string.
`*.example.com` covers one label under the name, as in network rules, and the secret must be saved
for `*.example.com` too. `ANY https://api.github.com/**` allows every GitHub API request.

`coop approve` shows each secret's requests and records them with the project's network approval. A
changed list needs approval again, and until then a launch stops, whether the run is filtered or
open. Offline runs don't use secrets. A remote session gets its secrets from its controller instead;
see [the session API](session-api.md#api-secrets-in-remote-sessions).

### What happens to a request

co:op's broker reads each request the box sends to a host that one of the lines names, in filtered and
open runs. Every client reaches it: the box's `/etc/hosts` sends each exact host to the broker, and
clients that use the box's `HTTPS_PROXY` reach it that way too. The run's certificate is added to the
box's system list, and Python's `requests` is pointed at it.

- If a line approves a request that carries the decoy in a header, the request goes out with the
  real value. In the `Authorization` header this includes a decoy inside a base64 value, such as
  Basic auth.
- If no line approves it, the request is refused with a 403 that names the line to add. Filtered
  runs record the refusal in `coop net blocked`.
- A request without the decoy goes out unchanged when a line matches it or the host is otherwise
  allowed. In a filtered run, a line allows its requests without a network rule.
- Responses carry the decoy wherever they repeat the real value, or the encoded header the box sent.
  Range requests go out without their range, so a value never comes back in pieces.

The decoy stays the same for one project on one machine, so a token your app saved in its
development data keeps working. `coop secrets` shows how often runs on this machine used each
secret, when they last did, and any refused decoys.

### What it doesn't cover

- The decoy is swapped only in headers. A token sent in a URL or a request body arrives as the
  decoy.
- Signed requests, such as AWS SigV4, are computed from the secret, so the decoy can't sign them.
- A WebSocket or other upgraded connection can't use a secret, and a response compressed in a way
  co:op can't read is refused, since co:op couldn't check what comes back.
- Compose services don't get secrets.
- A wildcard host such as `*.github.com` can't go in `/etc/hosts`, so only clients that use
  `HTTPS_PROXY` reach it through the broker. Node's built-in `fetch` needs `NODE_USE_ENV_PROXY: "1"`
  in `box.env` for that.
- Clients that bring their own certificate list, such as Java or Elixir's CAStore, need to be pointed
  at `/etc/ssl/certs/ca-certificates.crt`. An image with its own base keeps its system list as it is,
  so point clients at `$SSL_CERT_FILE` there.
- An open box that serves port 443 itself keeps that port, so its secret hosts are reached only
  through `HTTPS_PROXY`.
- A response that repeats the value in another encoding, such as hex, reaches the box.
- A run refuses a secret on a host its own agent signs in to, such as `api.openai.com` in a Codex
  run. Other agents' runs, and hosts an agent only downloads from, are fine.
- The agent can still do everything the approved requests allow, so give the token only the access
  your app needs.

## How hiding works

co:op hides files in one of two ways. Projects get eBPF protection automatically on
supported Docker runtimes: APFS projects on a Mac, enforced in the Docker VM, and ext4 or xfs
projects on Linux. Docker must use cgroup v2 with the `cgroupfs` or `systemd` cgroup driver. The
kernel must run the BPF security module and have every file hook the filter attaches to, which
recent kernels such as Fedora 44's do. With the `systemd` driver, co:op asks systemd over the system
bus for the cgroups that hold its boxes. Other filesystems, rootless Docker, older kernels (such as
RHEL 10's 6.12) and incompatible container options use mount protection; `coop doctor` names the
reason.

With eBPF protection, the box can't read or change a secret, including through another letter
case, an equivalent Unicode spelling, a symlink or an existing hardlink. It also can't connect to a
Unix socket in a hidden folder, such as one another container serves from the project. Public files
stay writable, ordinary public hardlinks work, and `.coopignore` stays readable and read-only.

Each hidden file already in the project, up to 1,000 per launch, also gets an empty read-only file
over it. A tool that opens one, such as Terraform with `terraform.tfvars`, reads it as empty and
keeps working, and the secret stays out of reach. The box can't delete or rename a folder that
holds a covered file. In a repository, only a file Git ignores gets a cover, because an agent's
`git add -A` would commit a tracked or new file as empty. Add your secrets to `.gitignore`.

eBPF protects everything else: other letter cases, hardlinks, files past the limit and hidden
directories. Reading or changing one of those returns `Operation not permitted`. A file created
after the box starts is protected at once when its name is on the built-in list, such as `*.pem`,
`*.key` or `.env`: the box can create, overwrite or delete such a file, so installers and key
generators keep working, but it can't read one or give it another name. A new file that only
`.coopignore` hides, and a new hidden folder, need a restart.

`stat` still works on a hidden file without a cover, so `find` and tools that list a folder keep
working. It shows the file's real size, times, mode, owner and link count. The box still can't
read the contents, and extended attributes read as empty. A hidden symlink shows no target, and
`readlink` on it fails. `stat` fails on a hidden directory and on everything inside it, and `ls -l`
shows that directory's entry with an error.

For tools that scan the repository, co:op sets `COOP_BOX=1` inside the box. When it is set,
skip paths that return a permission error (`EPERM` or `EACCES`) during metadata lookup,
directory traversal or file reads. Skip a denied directory's subtree. Report skipped paths so
the result makes clear which files were checked, and keep reporting other errors normally.
A denied path is unreadable, not an empty file. Don't rely on a successful `stat` or a list of
tracked files to mean that their contents can be read. co:op does not expose a hidden-path list
inside the box. Handle the filesystem error rather than trying to reproduce its hiding rules.

co:op builds the eBPF helper inside Docker, so you don't need any host packages, filesystem changes
or kernel settings.

Launches don't test the protection itself, so run `coop doctor` after you update Docker or OrbStack.
It tries to read test secrets in a real box. See
[filesystem protection](#filesystem-protection-contract) for how eBPF protection behaves when you
edit files on the host.

With mount protection, co:op covers a secret file or directory with a read-only empty one, so `stat`
shows the cover's size and times, not the real ones. On a case-insensitive disk, it also covers the
uppercase and lowercase spellings of a hidden filename with up to 11 letters, and every spelling of
`.coopignore`.

Mount protection lays its covers when the agent or service starts. A secret you create on the host
afterwards at a public path, such as a new `late.pem` or `.env.local`, stays readable in that box until
it restarts. A file created inside a folder that is already hidden stays out of reach, because the box
sees only the folder's empty cover. So create secrets before you start an agent, keep them in a hidden
folder such as `secrets/`, or restart the agent after you add one. The box can't rename a hidden
folder, but it can rename a folder that only holds a covered file; the file stays covered at its new
path.

A longer filename, or a project with too many spellings, can exceed the mount limit. The box or
service could then read the file under another letter case, so co:op refuses to launch the agent
or service. Either:

- move the file into a hidden folder, or
- run `coop approve --case-exposure` to review the listed files and accept that they stay readable
  under another letter case with mount protection. co:op remembers your approval. Ordinary
  `coop approve` reviews network access and does not accept any file exposure.

That approval covers those exact paths, including their future contents, for new agent and
service runs. Newly exposed paths need another approval, and running boxes stay unchanged.
`.coopignore` cannot be approved this way. `COOP_ALLOW_CASE_EXPOSED_SECRETS=1` exposes the files
for a single run. eBPF protects these paths without either kind of approval.

### Filesystem protection contract

This contract describes eBPF protection. Mount protection hides only what exists at start, as
described above, and a launch that uses it says so under "Protecting secrets".

co:op trusts the host and its editors. Each time it starts an agent or service with eBPF protection,
it captures the current hiding rules and the protected files and folders, and it keeps checking
every file name the box opens against the built-in list. In practice:

- Ordinary edits to public files work immediately.
- A path that is already protected stays protected when you edit it or save it atomically on the
  host, even when a parent folder is replaced. Existing hardlinks keep their protection when the
  original file is replaced.
- A new file whose name is on the built-in list, such as `late.pem` or `.env`, is unreadable in the
  box as soon as it exists, in any letter case or Unicode spelling. The box can still create,
  overwrite, truncate or delete such a file, but it can't read one, give it another name, or rename
  another file to such a name. A tool in the box that saves a new secret file by writing a
  temporary file and renaming it must write it inside an already hidden folder.
- Restart the affected agent or service after you change `.coopignore`, create a hidden folder,
  mark an already-public file or folder as secret, or create an unprotected hardlink to a secret
  from the host. Protection that is already running does not reload its rules or revoke memory
  mappings that were already readable.
- To save a secret atomically, write the temporary file outside the shared tree or inside an
  already hidden folder. A new temporary file at a public path is protected only when its own name
  is on the built-in list.
- Protection follows the file or folder itself, not its path. Removing its hiding rule alone doesn't
  make a hidden secret public while it still has another hardlink in the project. Remove the other
  hardlinks and restart before you make the original file public.
- When you approve a hidden file for a service, the service can read that file, its other hardlinks
  and your later in-place edits on the host. The approval never allows writes. If the file is
  replaced, start the service through co:op again so that it can read the new file.

A separate helper runs the kernel enforcement, and the agent gets no BPF privileges. If the helper
exits, access to the protected share is denied until co:op removes that agent or service. On Linux
that covers the project's whole disk, so the box usually can't run its own programs either.

With the `systemd` driver the helper talks to systemd over the system bus, which Docker's default
AppArmor profile blocks, so on an AppArmor host such as Ubuntu it runs without AppArmor. Run
`coop setup apparmor` once to run it under co:op's own profile instead: Docker's default rules,
which deny mounts and writes to kernel settings, plus the two systemd calls that start and stop
co:op's slices. Other system bus calls stay blocked. AppArmor can't check those two calls'
arguments, so the profile doesn't limit what the helper could do through systemd. The command
installs the profile in `/etc/apparmor.d` through Docker, without sudo, and it loads on every boot.
`coop doctor` suggests it when it would help. Stopped
service containers keep their protection for a later restart. After a VM reboot, co:op's guard runs
before an image's start command and its healthchecks, and refuses to run image code under the old
protection. Start the service through co:op to get fresh protection.
