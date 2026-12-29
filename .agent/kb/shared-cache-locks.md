---
name: shared-cache-locks
description: which package tools keep two writers of a shared ~/.cache apart with file locks, which Apple Container boxes do not see across VMs, and which with atomic renames; evidence per tool for box.lockedDownloads
subsystem: box
sources: [internal/box/apple.go, internal/scaffold/docker.go]
updated: 2026-12-29
---

Boxes of a project share `~/.cache`. On Docker they share a kernel, so `flock` and `fcntl` locks hold. On
Apple Container each box is its own VM and `flock` does not cross (tested on an M1, CLI 1.8.0; `fcntl` was not
tested there). `lockedDownloads` in apple.go lists the tools below that rely on such locks: one box at
a time has their shared folders. Add a tool only with its evidence here. All sources were read on
2026-12-29, on the default branch unless a version is named. No tool's damage was reproduced.

## Rely on file locks: leased

- **Cargo** (`cargo`): `flock(file, libc::LOCK_EX)` in
  https://github.com/rust-lang/cargo/blob/0.85.0/src/cargo/util/flock.rs, on `.package-cache` and
  `.package-cache-mutate` (https://github.com/rust-lang/cargo/blob/0.85.0/src/cargo/util/cache_lock.rs).
- **Go modules** (`go-mod`): `cmd/go/internal/lockedfile/internal/filelock/filelock_unix.go` calls
  `syscall.Flock`. `modfetch/fetch.go` removes a partly unpacked module: "This is only safe to do because the
  lock file ensures that their writers are no longer active" (Go 1.27.5).
- **uv** (`uv`): `cache_shard.lock()` ("Acquire the advisory lock") around every source build in
  https://github.com/astral-sh/uv/blob/main/crates/uv-distribution/src/source/mod.rs, and
  `LockedFile::acquire` around a Git fetch in
  https://github.com/astral-sh/uv/blob/main/crates/uv-git/src/resolver.rs. `LockedFile` is Rust's `File::lock`
  (https://github.com/astral-sh/uv/blob/main/crates/uv-fs/src/locked_file.rs).
- **pnpm** (`pnpm`): files are safe, written to a temporary name and renamed (`optimisticRenameOverwrite`,
  https://github.com/pnpm/pnpm/blob/v10.0.0/store/cafs/src/writeBufferToCafs.ts). Since pnpm 11 the store's
  index is one SQLite database, `index.db`, opened with `PRAGMA journal_mode=WAL`
  (https://github.com/pnpm/pnpm/blob/v11.0.0/store/index/src/index.ts). SQLite: "All processes
  using a database must be on the same host computer" (https://www.sqlite.org/wal.html).
- **Bundler** (`bundle`): `ProcessLock.lock` holds `bundler.lock` in the bundle path for the whole install
  (https://github.com/ruby/rubygems/blob/master/lib/bundler/process_lock.rb), through
  `Gem.open_file_with_flock`, `io.flock(File::LOCK_EX)`
  (https://github.com/ruby/rubygems/blob/master/lib/rubygems.rb).
- **Gradle** (`gradle`): "The Gradle dependency cache uses file-based locking to ensure that it can safely be
  used by multiple Gradle processes concurrently", and "This concurrent access is only supported if the
  different Gradle processes can communicate together. This is usually not the case for containerized
  builds" (dependency_caching.adoc, "Cache locking", in https://github.com/gradle/gradle). So two Docker
  boxes do not fully meet its terms either, and this is left as it is. The documented way to share is a read-only
  cache (`GRADLE_RO_DEP_CACHE`, "an incubating feature"), a separate copy that no build writes: "You shouldn't
  use an existing Gradle installation cache as the read-only cache, because this directory may contain locks and
  may be modified by the seeding build" (same page). The shared home is such a cache, so it cannot be that copy,
  and a home per box without one downloads everything again in each box.
- **Maven** (`maven`): the resolver's records in the local repository are read and written under
  `FileChannel.lock` (`DefaultTrackingFileManager.fileLock`,
  https://github.com/apache/maven-resolver/blob/maven-resolver-1.9.22/maven-resolver-impl/src/main/java/org/eclipse/aether/internal/impl/DefaultTrackingFileManager.java).
  Maven 3's artifact locks default to `rwlock-local`, inside one JVM
  (https://github.com/apache/maven-resolver/blob/maven-resolver-1.9.22/src/site/markdown/configuration.md). So
  `toolchainEnv` sets `file-lock` with the `file-gav` mapper in `MAVEN_ARGS`: "concurrently running Maven processes
  set up to use file-lock implementation can safely share one local repository", and "the file-* name mapper MUST
  be used with file-lock"
  (https://maven.apache.org/resolver-archives/resolver-LATEST-1.x/maven-resolver-named-locks/index.html). Both are
  the defaults of Maven 4's resolver 2.0.9 (`NamedLockFactoryAdapterFactoryImpl`). The wait is 900 s, the default
  since 1.9.27 (https://maven.apache.org/resolver-archives/resolver-LATEST-1.x/configuration.html); it was 30 s in
  1.9.4 to 1.9.24, too short for another box's large download. Maven reads `MAVEN_ARGS` since 3.9.0
  (https://maven.apache.org/configure.html). An older one ignores all of it and keeps its repository in the box's
  own `~/.m2`, which no box shares.
- **NuGet** (`nuget`): `ExecuteWithFileLockedAsync` around each unpack, "to prevent the race condition when
  multiple processes are extracting to the same destination simultaneously"
  (https://github.com/NuGet/NuGet.Client/blob/dev/src/NuGet.Core/NuGet.Packaging/PackageExtractor.cs). It opens a
  file with `FileShare.None` (ConcurrencyUtilities.cs in NuGet.Common), which .NET turns into `flock`
  `LOCK_EX` (https://github.com/dotnet/runtime/blob/main/src/libraries/System.Private.CoreLib/src/Microsoft/Win32/SafeHandles/SafeFileHandle.Unix.cs).
  The lock files are in `lock` under NuGet's scratch folder, by default `/tmp/NuGetScratch<username>`, which boxes
  do not share. So `toolchainEnv` moves it into the shared cache with `NUGET_SCRATCH`: "including the lock files
  used to synchronize concurrent NuGet processes", from NuGet 6.2
  (https://github.com/NuGet/docs.microsoft.com-nuget/blob/main/docs/reference/cli-reference/cli-ref-environment-variables.md).
  An older NuGet ignores it.

The settings for Maven and NuGet are in the Dockerfile `coop init` writes; a project's own Dockerfile has only what
it sets. No build with either was run here.

## Links into a box's own downloads

A box without the lease has its own downloads, and they go when it ends. A tool set to link into its cache leaves
links in the checkout that then point nowhere: pnpm's global virtual store ("Each project's node_modules contains
only symlinks pointing into this shared location", https://pnpm.io/global-virtual-store) and uv's
`link-mode = "symlink"` (https://docs.astral.sh/uv/reference/settings/#link-mode). Neither is a default: pnpm keeps
its virtual store in `node_modules`, and uv clones or copies. docs/box.md says so.

## Do not: shared by every box

- **pip** (`pip`): "Common file writing logic with proper permissions and atomic replacement", a temporary file
  and `replace` (https://github.com/pypa/pip/blob/main/src/pip/_internal/network/cache.py).
- **Yarn 2 and later** (`yarn`): "Doing a rename is important to ensure the cache is atomic"
  (https://github.com/yarnpkg/berry/blob/master/packages/yarnpkg-core/sources/Cache.ts). **Yarn 1** takes no lock
  between processes unless a person passes `--mutex`
  (https://github.com/yarnpkg/yarn/blob/master/src/cli/index.js), so a lease would not restore anything it has.
- **Playwright** (`ms-playwright`): a lock folder, `__dirlock`, made with `mkdir`: "Use mkdir to create the
  lockfile (atomic operation)"
  (https://github.com/microsoft/playwright/blob/main/packages/utils/third_party/lockfile.ts). Both VMs create
  it in the same host folder. That `mkdir` stays atomic across them was not tested.

## Not in the shared cache

- **npm**: the cache is `~/.npm` (https://docs.npmjs.com/cli/v11/using-npm/config), which a box does not keep. Its
  store is "Lockless, high-concurrency cache access" (https://github.com/npm/cacache).
- **Mix and Hex**: Hex uses `~/.hex` unless `HEX_HOME` or `MIX_XDG` is set (`find_config_home`,
  https://github.com/hexpm/hex/blob/main/lib/hex/config.ex). Mix's own lock "is implemented using TCP sockets and
  hard links" (https://github.com/elixir-lang/elixir/blob/main/lib/mix/lib/mix/sync/lock.ex).

## Changelog
- 2026-12-29 — Maven's and NuGet's locks work between Docker boxes; why Gradle's do not; links into a box's own
  downloads.
- 2026-12-29 — created with the lease on Apple Container.
