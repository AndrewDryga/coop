<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.0.0

**API secrets without handing over the token.** A box can now use an API token such as `GH_TOKEN`
without ever holding it. Save the token with `coop secrets add`, list the requests it may be used
for in `.agent/project.yaml`, and approve them with `coop approve`. The box only sees a decoy, and
Coop puts the real value on approved requests. `coop net blocked` tells you the line to add when a
request is refused, and `git push` over HTTPS to GitHub works with a token limited to one
repository. See [API secrets](https://coop.dryga.com/secrets.html#api-secrets).

**SSH without handing over your key.** List the servers a project may sign in to under `box.ssh`
and approve them with `coop approve`, which pins each server's host keys. Your key stays in your
SSH agent: the box gets one from Coop that signs only sign-ins to those servers, as the user you
allow, and refuses everything else, such as `ssh -A` or signing commits. `coop net inspect` shows
every sign-in. We still recommend emisar for servers and HTTPS with an API secret for git. See
[SSH keys](https://coop.dryga.com/secrets.html#ssh-keys-and-agent-forwarding).

**Steadier remote workers.** A slow model reply, a busy Docker daemon or a leftover process in a
worker container no longer cuts a session short.

**Tasks that wait for you or for a time.** Mark a task `needs_host` with a short reason, and the
loop and forks leave it alone until you have done the host work. Give a task `not_before` (or
`coop tasks add --not-before <time>`), and nothing starts it before that time. `coop tasks` shows
why each task is waiting, and also lists final reviews a stopped loop left unfinished, which
`coop loop --review-only` finishes.

**Fast mode in your editor.** An editor session started with `+fast`, such as
`coop acp codex+fast`, now runs in fast mode, and the editor's toolbar shows it. Before, it ran at
normal speed.

**Before you upgrade.** `coop check-secrets` is now `coop secrets find`, and the old name no longer
works, so update scripts and CI jobs that call it. Services started by `coop up` or a box now need
Docker Engine 26 or later. Interactive agent sessions such as `coop claude` need a terminal. Use
`coop claude -p "…"` for a single prompt from a script, or `-d` for a fork. The box image and the
network helper changed, so the first run rebuilds the image and filtered projects may ask for
`coop net setup` once.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v15.5.0...v16.0.0)
