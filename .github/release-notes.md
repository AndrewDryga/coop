<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 16.1.0

**Evaluation results in tables.** `coop eval run`, `coop eval inspect` and `coop eval compare` now
print aligned tables in place of dense sentence lines. `compare` shows the two runs side by side,
with a row for each case and its change. Failed counts are red, and trials without a verdict are
yellow.

**Faster repeat jobs on workers.** A worker that has staged one revision of a repository reuses the
unchanged files for the next one. On filesystems that support copy-on-write, a job's workspace can
start from a private clone of those files.

**Before you upgrade.** The evaluation commands print the same figures in a new layout, without the
sentences that explained them. If a script reads their output as text, update it.

[Full changelog](https://github.com/AndrewDryga/coop/compare/v16.0.0...v16.1.0)
