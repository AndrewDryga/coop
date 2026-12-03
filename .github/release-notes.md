<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.2.1

**Updated clients.** Coop boxes now run Claude Code 2.1.335, Codex 0.172.0, Gemini CLI 0.72.0 and Grok 1.0.100. Editor sessions use Claude ACP 0.114.0 and Codex ACP 2.13.0. The first launch after upgrading rebuilds the box image.

**More reliable network setup.** If the Ubuntu snapshot service cannot deliver a package, the filtered gateway can fetch the same package from an official Ubuntu mirror. Its version and checksum still come from the signed snapshot.

**Known issue.** npm 12.2.3 in the box images bundles tar 7.5.22. It has 19 known high-severity advisories, including archive-extraction risks and two additional memory-exhaustion issues (CVE-2026-140230 and CVE-2026-140231). Handling an untrusted archive can exhaust the npm process's memory. No published npm release bundles the fixes.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v16.2.0...v16.2.1)
