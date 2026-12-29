---
name: supply-chain-checks
description: Lockfile auditing and final-image vulnerability coverage
subsystem: development
sources: [internal/box/image.go, internal/gatewayimage/Dockerfile, Makefile, .github/workflows/ci.yml, tools/imagevuln/main.go, tools/imagevuln/waivers.go, tools/installtrivy/main.go, tools/installtrivy/checksums.txt, tools/internal/releaseasset/releaseasset.go, internal/box/base_candidate.go, internal/fsimage/Dockerfile, .agent/project.yaml, agent_config_test.go, .agent/Dockerfile, internal/box/locked_image.go]
updated: 2026-12-28
---

`npm-audit` uses the embedded-client source lock without installation or lifecycle scripts. Its
registry is explicit, user/global configuration is isolated, and HIGH/CRITICAL or operational
errors fail the static gate. Explicit online mode and all dependency classes override ambient
offline/omit settings: npm offline audit can otherwise return a false zero-vulnerability result. npm refuses using the same file for user and global config, so the
empty global config must have a distinct temporary path.

`image-vuln` builds all four release-owned final images and scans immutable IDs through the captured
Docker endpoint. The ordinary base candidate deliberately skips operator metadata publication and
image reclamation. Trivy is installed from a versioned archive whose hash is reviewed in-tree,
without adding its dependency graph to co:op's Go module; `tools/internal/releaseasset` does the
download, digest check and extraction for it and for ShellCheck. Every run retains JSON and build logs in a
fresh directory, including failed scans. The owner-selected policy blocks HIGH/CRITICAL findings
with a nonempty fixed version. Findings without published fixes remain in JSON and per-image
counts. Trivy exits zero for findings; the report evaluator applies the policy after validating
inventories. Scanner/build/database failures always fail, independently of finding counts.

Trivy runs with an empty ignore file, so the only way to accept a fixable finding is an entry in
`tools/imagevuln/waivers.go`: one advisory, package and installed version, each with a reason and an
expiry date. A waived finding stays in the JSON report and is counted as waived in the image's line
and `summary.json`. Past its date the finding counts as fixable again and the failure names the
expired waiver; a passing run names any waiver that matched no finding, so it gets removed.

Trivy's image mode disables lockfile analyzers: verify the installed `node-pkg` inventory and each
direct client's exact package path/version; the separate npm audit covers the full cross-platform
lock. The filesystem image is scratch, so it explicitly carries its four runtime libraries' dpkg
status and Debian identity. Trivy's Debian analyzer requires `/etc/debian_version`; os-release alone
is insufficient. Never copy the whole build-stage package database, which names absent compilers.

Scans identify known package advisories, not exploitability or coverage of opaque native client
internals. They do not replace locked-client request-shape and runtime qualification.

The Node base's npm is replaced by a complete, hash-checked npm distribution after client
installation. Remove its old directory before extraction so obsolete bundled dependencies cannot
survive; existing npm/npx links point into the replacement tree. The source client lock is
unchanged. A root guard keeps image npm, the Make audit pin and this repo's development image
on the same reviewed release. Both worker images verify the npm and tar archives before
removing either installed tree. They replace just npm's bundled tar with 7.5.24. The development
image checks npm and tar separately, applying the same verified tar patch on older bases.

asdf's unchanged release source is compiled in the existing pinned Go helper stage because
upstream's latest binary release still embeds an affected Go runtime. Verify the immutable source
archive before extraction, forbid implicit toolchain downloads and module-file updates, and copy
only the static executable into both final images. The source checksum is architecture-neutral;
the existing per-platform image build selects the native compiler target. No host Go is needed.

Image OS fixes retain their existing distro families. Both ordinary and fresh Node bases stay on
Node 26/trixie; their shared Go helper stage stays on golang:bookworm, since only its static
binaries reach the image. The gateway retains its Envoy digest and installs exact patched Jammy
packages from a dated snapshot. Updating one base image cannot patch the other image's OS
packages. The filesystem image ships its Go build stage's libc6, so a glibc fix there is an exact
pin of the Go base's four glibc packages from the dated bookworm-security snapshot, not a wait for
a rebuilt golang digest.

## Changelog

- 2026-12-28 — the owner extended the 21 npm tar waivers by four weeks, to 2027-01-28. npm 12.2.3 was
  still the newest release and needs tar 7, whose newest version is the 7.5.24 the images carry; with
  tar 8.2.3 in its place `npm pack` fails with `source.once is not a function`. Look for a fixed npm
  before that date.
- 2026-12-25 — Verified tar 7.5.24 against the registry integrity value. The refreshed scan
  dropped CVE-2026-140242. The other 21 exceptions retain the December 31 deadline.
  Keep explanatory comments outside the generated Dockerfile. The added integrity checks
  pushed it past the 14,000-byte Apple builder limit enforced by TestAppleBaseRecipeSize.
  Moving the comments back into Go preserved the image layers.
- 2026-12-12 — the base and client images moved to node:26-trixie-slim (Debian 13.8). The new
  client image, scanned in place with Trivy 0.77.0 (`trivy rootfs /` inside the container, the
  host's refreshed database mounted read-only, image-vuln's scanner options): 0 fixable
  HIGH/CRITICAL, the 22 npm tar waivers still matched, and 171 findings without a fix against the
  bookworm image's 264. The four-image `make image-vuln` did not run locally: building the base
  too would have left under 8 GB free on the host. CI's run covers it.
- 2026-12-12 — CI run 48958149495 failed on CVE-2026-140118 and CVE-2026-140119 in the same
  npm-bundled tar 7.5.22 (fixed only in tar 8.0.0), now waived with the others: 22 through
  December 31. glibc CVE-2026-136270 was fixed by exact pins, never waived: the filesystem image's
  libc6, libc6-dev, libc-bin and libc-dev-bin at 2.36-9+deb12u15 (security snapshot 20261210), the
  gateway's libc6 and libc-bin at 2.35-0ubuntu3.19. Both images rebuilt and scanned with Trivy
  0.77.0 at zero fixable findings; CI's base and clients reports pass with the new waivers.
- 2026-12-07 — approved the exception for CVE-2026-140229 in npm 12.2.3's bundled tar 7.5.22
  through December 31. npm has no compatible release with the fix, and substituting tar 8.1.4
  breaks `npm pack`. The image report still lists the advisory.
- 2026-12-03 — CVE-2026-140230 and CVE-2026-140231 affect the same npm-bundled tar 7.5.22, taking the list to 19 through December 31. Replacing it with tar 8.1.1 breaks ordinary npm pack, ci and diff operations.
- 2026-12-02 — the scanner's database gained fixed versions for 16 more advisories in the same tar
  7.5.22 (CVE-2026-140234 to CVE-2026-140251; fixes in tar 7.5.24, 8.0.0 and 8.0.2), and they
  failed image-vuln. The waiver list now covers all 17, built by `npmTar` with one expiry, and an
  image's line counts waived findings per package version: `17 waived until 2026-12-31 (tar
  7.5.22)`. Checked against CI's own base and clients reports.
- 2026-12-02 — added expiring waivers (`tools/imagevuln/waivers.go`) after CVE-2026-140252 in npm's
  bundled tar 7.5.22 failed the scan with no npm release shipping tar 8.0.0; the one waiver expires
  2026-12-31. Checked by the package tests with a pinned clock.
- 2026-12-01 — CI's image scan and the npm audit caught two new advisories: zlib CVE-2026-85091 (fixed in
  1:1.2.13.dfsg-1+deb12u1, on debian-security from 2026-11-29) and cross-spawn GHSA-ghv9-86vm-4v8m. The box
  install list now upgrades zlib1g, the filesystem helper's security snapshot moved to 20261130 with the
  new zlib1g-dev pin, and the client lock moved cross-spawn to 7.1.2. A snapshot date pins its fixes too:
  a new fix in a pinned package needs the snapshot date moved, not only the version.
- 2026-11-28 — verified that refreshing APT indexes alone leaves inherited PAM and zstd packages at the versions in the Node base. The shared install list now explicitly upgrades them in both worker images. The four-image scan confirmed zero fixable high or critical findings.
- 2026-11-17 — added the gate-pin tests, the repo's own Dockerfile and locked_image.go to sources (audit K6-9; checked with grep).
- 2026-11-10 — rebuilt unchanged asdf0.20.2 from its verified source commit with the existing
  pinnedGo1.27.3 stage; removed vulnerable prebuilt downloads and architecture-specific asset map.
- 2026-11-10 — replaced vulnerable inherited npm with verified11.21.2, without lifecycle scripts
  or overlay leftovers; pinned gate/development tools to the same version.
- 2026-11-10 — patched Debian apt/PCRE2 through the same-family Node image and Jammy apt/OpenSSL
  through explicit snapshot package versions; checked vendor fixed versions and both architectures.
- 2026-11-09 — added Make-owned npm and image checks; verified npm's config-path restriction and
  Trivy's Debian/node package detection against real scans and v0.72.0 analyzer sources.
