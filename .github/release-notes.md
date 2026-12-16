<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 18.2.0

**Get Mac updates from the sidebar.** co:op now checks at launch and every four hours. Choose **Update available** to review a release. In **Settings** (⌘,), you can enable downloads for installation on quit. You can also allow co:op to restart after a minute in the background with no active agents, services or queued work across your projects. Both options are off by default.

**Choose how your boxes run.** Pick Docker or Apple Container for the next launch, or keep your existing configuration. Set idle Super Agent boxes to stop after 10, 30, 60 or 120 minutes. The default is still 30 minutes.

**Find the installed version and logs.** About shows the app version, build and release notes. Help opens diagnostics and local logs and lets you copy debug information.

**Upgrading from an earlier version?** Choose **co:op → Check for Updates…** to get this release now. The new schedule takes effect after you upgrade.

**Known issue.** The bundled npm 12.2.3 still uses tar 7.5.22. Avoid extracting untrusted archives with it because of known archive-extraction and memory-exhaustion issues.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v18.1.0...v18.2.0)
