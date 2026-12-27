---
name: release-qualification
description: "tagged releases reuse exact-commit CI, validate finalized notes and preserve tag identity; a live qualification fails on a skip outside the platform allow-list"
subsystem: release
sources: [Makefile, .github/workflows/ci.yml, .github/workflows/release.yml, .goreleaser.yaml, tools/releasenotes/main.go, .github/release-notes.md, release_test.go, internal/cli/help.go, internal/cli/selfupdate.go, tools/livequal/main.go, tools/livequal/allow-darwin.txt, tools/livequal/allow-linux.txt]
updated: 2026-12-26
---

Release `ci` locally calls ci.yml from the event commit; its Make-owned broad checks, Docker
doctor, Docker review-write, network-runtime and `image-vuln` jobs must succeed before the privileged publisher
starts (see [[supply-chain-checks]] for the image scan).
Every checkout explicitly uses github.sha. CI remains contents-read only. It makes no live model
calls and needs no live-provider run or version-specific waiver.

The status-only `check` job runs even after a dependency fails and passes only when every free
owner, both runtime jobs and the image scan succeeded. Read-only jobs may cache modules and compiled objects;
tests rerun. The publisher remains fresh, uncached and without imported CI artifacts. See
[[ci-free-checks]].

After `ci`, `goreleaser` builds the archives into a draft release and
attests them. `desktop` (macos-15) builds the Mac app's disk image from the same commit with
`make desktop-release`, which signs it with the Developer ID, notarizes and staples it, then attests
it and uploads it to the draft with `appcast.xml`, the update feed. `publish` needs both and runs the one
`gh release edit --draft=false`, with no checkout and no action. So a release whose desktop image
failed to build stays a draft; a rerun replaces it. The signing keys are
secrets of the GitHub environment `release`, whose deployment rule admits only `v*` tags, so a
workflow run on a branch cannot read them. Only `desktop`, `publish` and `cask` name this environment
(`gui/RELEASING.md`). Installed apps read `releases/latest/download/appcast.xml`, so the feed
becomes public with the release.

After publication, `cask` reads the event tag's DMG checksum and the tap's cask as data.
Only the final Contents API write uses `HOMEBREW_TAP_TOKEN`. The version check prevents
rollback on a rerun and the original blob SHA protects concurrent edits. Homebrew evaluates
Ruby, so `audit-cask` runs on a fresh Mac outside the release environment. Only the
strict online audit receives the job's `github.token` as `HOMEBREW_GITHUB_API_TOKEN`.
It uses `contents: read` for release lookups and avoids the runner's shared anonymous
API quota. See `TestReleaseWorkflowQualification` and `TestReleaseCaskUpdate`.

The preflight, `go run ./tools/releasenotes notes <tag>`, runs right after checkout and Go setup.
It compares the event tag's peeled commit to HEAD, requires CHANGELOG.md's first real ATX H2
section to be the tag's, and prints the same section of `.github/release-notes.md`, the short
summary the finalize commit carries, which becomes the whole release body. Each file's heading
must exactly match the SemVer tag without `v`; Unreleased, empty notes,
Setext release headings, raw HTML blocks and unclosed comments/fences refuse. Code examples stay
literal, comments outside code are removed, and failures emit no partial notes. This is a
release-format validator, not a general Markdown renderer.

GoReleaser prefers GORELEASER_CURRENT_TAG over other tags at HEAD, so the workflow pins it
to the validated event tag. Its changelog pipe must remain enabled to consume --release-notes.
Its dirty-tree check precedes before hooks: `go mod tidy -diff` refuses graph drift without
rewriting the files after qualification; the completions hook remains generated from source.
The canonical gate starts with the same nonmutating `mod-check`, so module metadata drift
fails before long behavioral suites, not for the first time in the privileged publisher.

The remote raw/peeled tag recheck, `verify-remote <tag>`, runs just before GoReleaser starts, not
atomically with GitHub publication. It requires RELEASE_REMOTE_URL, supplied by the workflow
from github.server_url and github.repository; it never resolves origin from the checkout.
Local identity queries use a trusted observation view. Remote lookup uses a fresh private Git
directory and independent environment, so checkout sshCommand and URL rewrites cannot execute
a transport. Missing remote authority fails closed. Keep v* update/deletion rules enforced; trusted bypass actors
must not mutate the tag or protection during build/publication. Local fixture tests cannot prove
hosted CI, signing or publication succeeded. Test refs/remotes are confined to temporary
filesystem repositories.

Before tagging, check that the addresses the binary prints or fetches resolve: the help's links,
the release API `coop update` asks and the installer its errors name. A broken one ships in every
install, and a binary cannot repair its own release source. This exits non-zero on any failure:

    grep -hvE '"--certificate-(identity|oidc-issuer)"' internal/cli/help.go internal/cli/selfupdate.go |
      grep -oE 'https://[A-Za-z0-9._~:/?#@%+=&-]+' |
      grep -vE 'example|/releases/download/$' | sort -u |
      xargs -n1 curl -fsSL -o /dev/null --max-time 20 -w '%{http_code} %{url}\n'

A repository's first release has no `releases/latest` until it is published; check it again then.

The Docker filesystem and network live suites stay out of the free gate. Their own
targets (`make filesystem-runtime-e2e`, `make network-runtime-e2e`) pass when a test skips because
the host lacks something: "requires COOP_NETWORK_TRIAL_STATE and a local Docker daemon", "no
protected address inside the bridge network on this runtime". A qualification of a host runs
`make live-qualification OUT=<task folder>/artifacts/<name>`. `tools/livequal` runs the suites'
targets with `go test -json` (`LIVE_TEST_FLAGS=-json`, and `make -k`, so the second suite runs after
the first fails) and fails when a test fails or does not finish, when a package run fails or runs
no test, when the command fails, or when a test skips that `tools/livequal/allow-<GOOS>.txt` does
not name. Matching is by exact test name; a parent's name does not allow its subtests. Into OUT it
writes `qualification.log`, the whole output as `go test -v` prints it with make's lines kept, and
`summary.md`: the `git describe` version, platform, command, each package run, every test with its
result, the last line each failed or skipped test logged, and the allow-list names that did not
skip. A rerun into the same OUT replaces both files, so give each run its own folder and keep the
files as they are; a log is evidence only for the version its summary names.
`QUALIFY_SUITES=network-runtime-e2e` runs one suite, as CI's network-runtime job does.
With `COOP_RUNTIME=container`, the default is `apple-runtime-e2e`. Its nested Make targets
pass the same JSON flag to every Go test. Apple uses per-VM policy and a host proxy, so the
Docker controller and gateway fault tests remain specific to Docker.
The shared task and private-folder suites select Docker's sibling and disk scratch
checks as prerequisites only outside Apple Container. Run the Docker targets with
`COOP_RUNTIME=docker` to include both. Keep their skips out of the Darwin allow-list
so a missing Docker case still fails qualification. The Compose and init suite
has a 20-minute package limit. A cold run with Apple Container 1.8 took over
ten minutes while fetching images and starting one VM per workload. A service
command can finish before a host edit is visible. For a writable private
service, wait for the exact saved bytes with `waitForServiceSave`.

A new skip on some runtime fails the qualification until the host is fixed or the test is named in
that platform's list with the reason. The lists hold only skips that are by design: the child
processes the crash and killed-run tests start (`TestFilesystemCrashOwnerRuntime`,
`TestKilledFilteredRunSupervisor`), the opt-in filesystem benchmark, and the editor box-wait tests,
which run only on a host with a signed-in Claude. `TestAllowListsNameLiveTests` keeps every name one
that a live test in `internal/box` declares.

## Changelog

- 2026-12-26 — documented the read-only job token for the online cask audit and corrected the list of release environment jobs.
- 2026-12-25 — separated the two Docker gate checks after confirming both skipped on Apple Container 1.8.0.
- 2026-12-14 — route explicit Apple qualification through the strict live report.
- 2026-12-11 — added `make live-qualification` and `tools/livequal` after a Fedora qualification
  artifact kept a pre-fix log with four service failures while its task claimed success (security
  review of 6aa18a96). The tool's tests use recorded `go test -json` output; the live suites were
  not run through it when it landed (task 2026-11-08-qualification-runs-that-fail-on-skipped-live-tes).
- 2026-11-25 — the address check skips cosign's certificate identity and issuer arguments.
  Cosign compares these strings with the signing certificate when verifying an update.
- 2026-11-17 — the release also waits on the image-vuln job (audit K4-3; checked the check job's needs in ci.yml and release.yml).
- 2026-11-03 — added the pre-tag address check after `coop update --check` met a 404 from a moved
  release source; all 5 addresses on main answered 200, and a missing repository fails it.
- 2026-10-17 — isolated release Git queries and moved remote authority into workflow context;
  hostile origin, sshCommand and URL-rewrite regression preserves tag identity checks.
- 2026-10-17 — the published body is `.github/release-notes.md`'s section, not the CHANGELOG
  section (owner decision); CHANGELOG.md is still checked, and both files share the parser.
- 2026-10-16 — the preflight is Go (tools/releasenotes), so unit tests need no python3; it gives
  byte-identical notes for all 42 release tags. verify-remote accepts only LF-separated ls-remote
  lines.
- 2026-10-16 — the saved provider report and its targets are gone; nothing in CI or the release
  read it since 2026-10-14, so the release path is unchanged.
- 2026-10-15 — CI lost its CHANGELOG-only path, so a release call and a main push run the same
  jobs; the required status passes only when all of them succeed.
- 2026-10-15 — the reusable CI call runs every Make owner in CI_OWNERS, not four; owner caches
  are restored from main only, and the publisher stays uncached.
- 2026-10-14 — verified Make partition coverage, strict metadata routing and aggregate refusal
  controls; exact-tag broad checks and uncached publisher identity/signing remain unchanged.
- 2026-10-14 — renamed the reusable release job to ci and removed saved-provider-report release
  permission. Exact-tag free CI, Docker checks, publisher isolation and signing are unchanged.
- 2026-10-09 — v11 publication refused untidy direct-dependency classification and stale sums
  after qualification. Kept the publisher refusal and added the identical early canonical check;
  dependency versions remain unchanged. Focused release contract and four-platform snapshot
  validate module hygiene and packaging; hosted publication/signing remain separate proof.
- 2026-09-30 — updated GoReleaser pin; config check and unsigned four-platform local snapshot
  pass under Go 1.27.1. Hosted signing/publication still require exact-tag qualification.
- 2026-09-17 — Podman removed; the qualifying doctor job is Docker only.
- 2026-09-06 — created from M01; verified workflow dependencies, tag/notes helper fixtures and
  pinned GoReleaser pipeline ordering. No repository settings change or public tag probe.
- 2026-12-11 — the release also waits on CI's network-runtime job.
- 2026-12-13 — the release builds and attests the Mac desktop image in a `desktop` job, and a separate
  `publish` job undrafts after both builders. The hosted macOS build had not run yet when this was written.
- 2026-12-13 — the desktop job signs and notarizes with keys from the tag-only `release` environment
  and uploads the update feed. Rehearsed on the maintainer's Mac with the same key files; the hosted
  job had not run yet when this was written.
- 2026-12-14 — the cask update and its isolated online audit follow publication.
