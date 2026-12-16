<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 18.0.0

**Before upgrading**, update scripts that block tasks. Start each recommendation with the letter of the chosen option, such as `B. It works across machines.` See the [migration guide](https://github.com/AndrewDryga/coop/blob/v18.0.0/MIGRATING.md) for the new validation and exit codes.

**Run co:op on a Mac without Docker.** On Apple silicon with macOS 26 or later, install [Apple Container](https://coop.dryga.com/install.html#container-runtimes) 1.7.1 or a newer 1.x release. The CLI and desktop app can run agents with filtered networking and start project services from your Compose file.

**Choose your runtime.** If Docker is running, co:op still prefers it. To use Apple Container, run `container system start` and set `COOP_RUNTIME=container`. For the desktop app, put that setting in `~/.config/coop/coop.conf`. Run `coop net setup` once, then `coop doctor` to check the installation.

**Review setup changes before applying them.** Preview the edits to `AGENTS.md`, commit just `.tool-versions` without disturbing other staged changes, or fix missing tools and let co:op rebuild and recheck the sandbox.

**Start the whole project from Boxes.** Follow the dev server and its dependencies in the bottom terminal, open named ports and check readiness. Quitting stops services the app started when no other project needs them.

**Work with Super Agent.** See where startup time goes, switch providers and choose a response speed on supported accounts. Edit queued messages with their attachments in the main composer.

**Resolve blockers in the app.** Review network approvals and box builds in Needs you. In Review, inspect local changes, commit selected files or undo a discard.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Its known archive-extraction and memory-exhaustion issues remain when handling untrusted archives.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v17.1.0...v18.0.0)
