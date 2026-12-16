<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 18.1.0

**See what Super Agent is doing during startup.** Open available logs from the timer row. If a step stalls, cancel it from the same row.

**Focus on work you can start.** Scheduled tasks stay visible and join the open count when their start date arrives. Removing a selected worktree takes you back to its parent project. In Review, look for **Uncommitted changes** beside **Open in editor**.

**Set up the Mac command line without editing your PATH.** Move co-op.app to Applications and choose **Install Command-Line Tool**. macOS may ask for permission to create the link.

**Keep working while Docker starts.** If Docker stalls during startup, co:op can use a running Apple Container. An explicit `COOP_RUNTIME` setting still takes precedence.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Avoid extracting untrusted archives with it because of known archive-extraction and memory-exhaustion issues.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v18.0.0...v18.1.0)
