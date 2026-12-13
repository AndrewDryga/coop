<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 17.0.0

**A desktop app for Mac.** Each release now includes `co-op-v17.0.0-macos-arm64.dmg`, signed and notarized, for macOS 13 or later on Apple silicon. The app shows what every agent is doing, sets a project up from its window, carries its own `coop` and updates itself after you press Install. It needs Docker, from OrbStack or Docker Desktop.

**Antigravity replaces Gemini CLI.** The `gemini` agent is gone and the new `antigravity` agent runs Google's Antigravity CLI. Run `coop login antigravity` to sign in again, and rename `gemini` in presets, `loop.yaml` steps and settings.

**Dev servers and the projects a project uses.** `coop up --serve` starts the project's dev server and `--watch` restarts it when build files change. `uses:` in `.agent/project.yaml` names other projects this one needs, and boxes reach their dev servers at `localhost:<port>`.

**Send work back.** `coop fork rework <name> "<feedback>"` sends your feedback to a fork's agent and starts its loop again. `coop tasks reopen <id> "<feedback>"` returns a finished task to todo.

**Larger reviews and queues.** A final review or a fork's review that does not fit one prompt runs in parts. `gate:` can name several checks and a blocked task can ask several questions. Task commands and `coop status --json` stay fast with thousands of archived tasks.

**Boxes.** Boxes run Node.js 26 on Debian 13, with Claude Code 2.1.346, Codex 0.177.3 and Antigravity CLI 1.5.30. `box.private` keeps folders such as `node_modules` in a volume of the checkout's own.

**Breaking changes.** Coop no longer reads `COOP_REPO`: run it from the project's folder. `coop fork review --json` and `coop status --json` are now version 2, with checks and a blocked task's questions as lists. [MIGRATING.md](https://github.com/AndrewDryga/coop/blob/v17.0.0/MIGRATING.md) has each change and what to do.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Its known archive-extraction and memory-exhaustion issues remain when handling untrusted archives.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v16.2.2...v17.0.0)
