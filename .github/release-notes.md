<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.0.0

**API secrets without handing over the token.** A box can now use an API token such as `GH_TOKEN`
without ever holding it. Save the token with `coop secrets add`, list the requests it may be used
for in `.agent/project.yaml`, and approve them with `coop approve`. The box only sees a decoy, and
Coop puts the real value on approved requests. `coop net blocked` tells you the line to add when a
request is refused. See [API secrets](https://coop.dryga.com/networking.html#api-secrets).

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
