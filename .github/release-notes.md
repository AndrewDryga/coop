<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 20.0.1

**Keep Mac builds running.** With Apple Container, starting a second co:op build in the terminal could stop a build in the Mac app with “Stream unexpectedly closed.” The app and terminal now share the same builder color settings. You can retry an interrupted build without changing memory limits.

Upgrading from v19 or earlier? Finish old sessions first and read the [v20 migration guide](https://github.com/AndrewDryga/coop/blob/v20.0.1/MIGRATING.md#v2000) for changes to Git checkouts and approvals.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v20.0.0...v20.0.1)
