<!-- The GitHub release body: a short, plain-English summary of the release named below. The
     release skill rewrites this file in each finalize commit, and the release workflow publishes
     its section as is (tools/releasenotes). CHANGELOG.md keeps every change. -->

## 20.2.0

**Decide which large and secret-looking files your agents get.** When an agent writes a Git LFS pointer to contents it never had, boxes keep getting only the pointer until you release the file, in the Mac app or with `coop lfs`. You can also show boxes one tracked file that its name hides, such as a public certificate in a `.pem` file: use `coop approve --share-file`, or **Loadout → Secrets → Hidden files** in the Mac app.

**Work in the project while your agents do.** You can commit, amend and rebase while `coop loop` runs a task, also in a file the task changed. When you and an editor agent save different parts of one file at the same time, co:op keeps both edits.

**Set up more projects with less work.** `coop init` reads `mise.toml`, `.nvmrc` and `.node-version`, and recognizes more Gradle, .NET and Rust projects. Boxes now build Rust, Gradle and PHP projects, run .NET and have pnpm and Yarn. The Mac app's setup prompt takes an agent through the whole setup after one approval.

**Wait less.** Boxes start faster in large projects and in projects with services. The Mac app no longer stays busy when co:op, Git or Docker stops answering: it ends the command and says so. It also uses less of the Mac while idle.

**Keep a Claude subscription working after January 5, 2027.** From that date Claude Code sends some requests to paths that earlier versions of co:op refuse. Update before then.

`install.sh` now downloads only over HTTPS with a checked certificate, works with `wget`, and never leaves half an install.

Upgrading from v19 or earlier? Finish old sessions first and read the [v20 migration guide](https://github.com/AndrewDryga/coop/blob/v20.2.0/MIGRATING.md#v2000).

[Full changelog](https://github.com/AndrewDryga/coop/compare/v20.1.0...v20.2.0)
