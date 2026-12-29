---
name: box-toolchain-on-login-path
description: "a box toolchain goes on the login PATH too, not just the `ENV` PATH"
scope: box
sources: [internal/box/image.go, internal/scaffold/templates/dockerfile/asdf]
check: "go test ./internal/box -run 'TestBaseDockerfileInstallsTheQualifiedClients|TestToolchainImagePutsThePinsAndShimsOnEveryPath'"
updated: 2026-12-29
---

# A box toolchain must be on the login PATH, not just the ENV PATH

The box gets its `.tool-versions` toolchains (go, ruby, erlang, …) from asdf as
shims under `/home/node/.asdf/shims`. The image puts that dir on PATH via Docker
`ENV` (`internal/box/image.go`) — which only reaches the agent process and
non-login shells.

A **login shell** (`sh -lc`, `bash -l`, anything that sources `/etc/profile`)
hits Debian's `/etc/profile`, which *overwrites* PATH with a bare default that
omits the shims dir. So every asdf tool vanishes there, while node/python/git
(in `/usr/local/bin`, part of the default PATH) survive. Agents often shell out
through a profile-sourcing shell, so the gate reported `go: not found` even
though go was installed and asdf marked it current — for weeks, silently.

The shared base selects its PATH in `coop-entry` and `/etc/profile.d/coop-path.sh`.
Open and offline launches put the launchers first and the shims second. Filtered
launches omit the shims unless the project installs them. The generated asdf
Dockerfile adds them to both ENV and its own later profile drop-in.

**Why:** `/etc/profile` resets PATH; an `ENV PATH` alone never reaches a login shell.

**How to apply:** any PATH a boxed tool relies on must be set at startup
(non-login) and in an `/etc/profile.d/*.sh` drop-in (login). Never depend on
`ENV PATH` alone for something an agent might invoke via a login shell.

The same trap has a second axis: versions. asdf resolves a tool's version from the nearest
`.tool-versions` above the current directory, then `$HOME`, so a process started outside the checkout
(a test's temp dir) got "No version is set for command mix" in the base image while the project's own
image, which copies its pins to `$HOME`, worked. Since 2026-11-08 every toolchain lives in an image
built from the asdf template (`scaffold.ToolchainDockerfile`), which copies the pins to `$HOME`.

## Changelog
- 2026-12-29 — Verified the startup and profile paths in the shared base and the asdf scaffold.
- 2026-11-08 — start-time provisioning retired; toolchain images copy the pins to `$HOME`.
- 2026-06-20 — created
- 2026-08-06 — card metadata added (format v1); body unchanged
- 2026-09-19 — the qualified client launchers lead both PATHs; check renamed with its test. Swept
  the images and the asdf scaffold: each sets the order in ENV and a profile.d drop-in.
- 2026-09-28 — emisar's trusted review gate on Ryker's worker failed with "No version is set for
  command mix" in the base image; the entry script copies the project's `.tool-versions` to `$HOME`
  when absent. Swept the base and asdf scaffold: the scaffolded asdf Dockerfile already installs the
  project's pins at `$HOME`, like emisar's.
