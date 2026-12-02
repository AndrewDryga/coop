<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.2.0

**Setup and session times.** An interactive run says how long setup took when the agent starts,
as in `Starting Claude Code · setup took 5s`. The time counts from the moment you ran the command,
so a rebuild of the box counts too. When the agent exits, the run says how long the session ran:
`Stopping Claude Code · ran for 1h 12m`.

**Messages use the docs' words.** Errors and hints say "filtered networking", "fake value" and
"dry run", the same terms the docs use.

**Docs with examples.** Each page of the [docs](https://coop.dryga.com/docs.html) shows the
commands, settings and output for the features it covers, and lists flags and settings in tables.

**Before you upgrade.** Some output lines changed. The `coop eval` hints start with `Dry run:`,
errors about the filtered mode and `coop net setup` say "filtered networking", and four Docker
errors no longer name a mode. If a script matches these lines, update it. A tool in the box that
saves a new secret file must write it under its final name: with eBPF protection, it can't create
a file inside a hidden folder.

**Known issue.** npm in the box images bundles tar 7.5.22, which 17 advisories affect
(CVE-2026-140234 to CVE-2026-140252), among them crafted archives that create links outside the
folder npm extracts to. No npm release ships a fixed tar yet.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v16.1.0...v16.2.0)
