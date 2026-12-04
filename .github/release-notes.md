<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.2.2

**More reliable session retries.** When a provider hits a rate limit, the next provider gets the context it needs to continue the repair. Coop preserves caller corrections, input attachments, and generated files. Escalated turns try healthy providers at or above the requested minimum.

**Complete review handoffs.** Reopened tasks retain the full findings and failing checks, and long valid PASS reports no longer trigger another correction round.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Its known archive-extraction and memory-exhaustion issues remain when handling untrusted archives.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v16.2.1...v16.2.2)
