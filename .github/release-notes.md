<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 20.0.5

**Editor sessions close more reliably.** On Apple Container, closing your editor while a spare box was starting could leave it waiting for three minutes. co:op now cancels the pending start. On Docker, co:op checks whether Docker already removed the box before reporting a cleanup error.

Upgrading from v19 or earlier? Finish old sessions first and read the [v20 migration guide](https://github.com/AndrewDryga/coop/blob/v20.0.5/MIGRATING.md#v2000) for changes to Git checkouts and approvals.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v20.0.4...v20.0.5)
