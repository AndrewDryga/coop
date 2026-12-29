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
  boxes do not fully meet its terms either.
- **Maven** (`maven`): the resolver's records in the local repository are read and written under
  `FileChannel.lock` (`DefaultTrackingFileManager.fileLock`,
  https://github.com/apache/maven-resolver/blob/maven-resolver-1.9.22/maven-resolver-impl/src/main/java/org/eclipse/aether/internal/impl/DefaultTrackingFileManager.java).
  Its artifact locks default to `rwlock-local`, inside one JVM
  (https://github.com/apache/maven-resolver/blob/maven-resolver-1.9.22/src/site/markdown/configuration.md), so they
  protect no two boxes on any runtime.
- **NuGet** (`nuget`): `ExecuteWithFileLockedAsync` around each unpack, "to prevent the race condition when
  multiple processes are extracting to the same destination simultaneously"
  (https://github.com/NuGet/NuGet.Client/blob/dev/src/NuGet.Core/NuGet.Packaging/PackageExtractor.cs). It opens a
  file with `FileShare.None` (ConcurrencyUtilities.cs in NuGet.Common), which .NET turns into `flock`
  `LOCK_EX` (https://github.com/dotnet/runtime/blob/main/src/libraries/System.Private.CoreLib/src/Microsoft/Win32/SafeHandles/SafeFileHandle.Unix.cs).
  The lock files are in NuGet's home or temp folder (`GetLockDirectoryPath`), not in the package folder. A box
  shares neither, so Docker boxes do not see these locks either.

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
- 2026-12-29 — created with the lease on Apple Container.
