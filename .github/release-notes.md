<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 20.0.0

**Keep Git work separate.** Agents, editor sessions, `coop shell` and `coop run` now work in private checkouts. Ordinary edits still sync as you work. co:op checks the branch and staged changes before bringing them back. If a rebase stops or your files conflict, the private copy stays available.

**Review changes that can run code on your computer.** The Mac app shows the changed lines in startup files and agent settings. Unchanged settings stay folded away. You can also review pending changes with `coop approve`.

**Choose what each project gets.** Loadout replaces Secrets in the Mac app. Manage secrets, MCP and SSH servers, skills and presets there. Read an imported skill before sharing it, or use `coop mcp projects` to limit a shared server and its token to specific projects.

**Before upgrading**, finish sessions in older isolated forks, stop all co:op processes and check your project’s private folders. Scripts that rely on shared Git state or automate approvals may need changes. The [migration guide](https://github.com/AndrewDryga/coop/blob/v20.0.0/MIGRATING.md) explains how to resume work and review existing settings.

**Known issues.** On Docker Desktop for Mac, a tool that reads a file just as you save it can briefly report that the file is missing. Retry the read. Avoid extracting untrusted archives with npm’s bundled tar 7.5.24.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v19.0.0...v20.0.0)
