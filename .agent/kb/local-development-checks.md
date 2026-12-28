---
name: local-development-checks
description: explicit local check scopes, reverse-consumer guard and conservative broad fallback
subsystem: development
sources: [Makefile, docs_selection_test.go, tools/testshard/main.go, internal/local_checks_test.go, release_test.go, runtime_selection_test.go, live_selection_test.go, AGENTS.md, CONTRIBUTING.md, .agent/project.yaml, internal/testutil/procharness/binaries.go, internal/testutil/procharness/binaries_test.go, internal/testutil/procharness/stdio.go, internal/testutil/procharness/capture.go, internal/testutil/gitrepo/committed.go, internal/scaffold/adapter_manifest_test.go, internal/scaffold/scaffold_test.go, .github/workflows/ci.yml]
updated: 2026-12-28
---

`make check-local SCOPE=<owner>` has explicit rules/docs and six Go scopes: agent, runtime
(runtime + networkgateway, networkreport, networkstate and networkview), sessions (session +
sessionsvc), tasks (internal/tasks only), connector (workerconnector) and cli. `forkspace` and
`egress` have consumers in most scopes, so an edit there takes the broad gate.
Go scopes include reviewed reverse consumers, capped unit tests and both-platform/all-tag vet.
Tagged live suites are compiled, not run. For the fastest edit loop, use the owning named test
with `go test ... -run ...`; reverse-consumer batches can still be substantial.

Go scopes run their tests through `tools/testshard` under `LOCAL_SLOT`: the packages in
`TEST_PARTS` (sessionsvc and acpproxy, 2026-11-29) run as several `go test` processes. Their tests
run one at a time and mostly wait, so each outlasted the rest of the suite; `go test -p` overlaps
packages, not tests. The last part runs every test the other parts were not given, so a test the
listing misses still runs once. A failing part prints `FAIL ... (part i/N)` and the final
`testshard: FAIL` line names it; rerun one test with `go test -run '^Name$' ./internal/<pkg>`.
`TestTestPartsNameCheckLocalPackages` holds the table's names to the `LOCAL_` lists.

Missing/unknown/wildcard/multiword scopes take the full free `make check` gate. There is no
automatic changed-file selector. Shared foundations, build tags, modules, toolchains, harnesses
and workflows require broad proof. Fork landing retains `gate: make check`.

The independent structural guard reads all tagged/test/root/tool imports, attributes standalone
fixtures to their owner, and holds observed dynamic consumers: ACP builds the root program;
CLI's network fixture builds box/testdata/mcpprobe. Missing/deleted consumers/fixtures fail.
It validates reviewed Make constants; it never chooses checks at runtime. Keep those source
ownership facts current when a subprocess caller changes.

`TestInitAdapterManifest` pins the complete generated scaffold, including embedded skill bytes,
paths, modes and links. After an intentional template edit, review and refresh its fixed digests
and run the full `go test -count=1 ./internal/scaffold` package;
`TestSkillsTemplatesMatchCanonical` proves the two skill copies agree but does not qualify the
changed generated output. Docs-only checks do not exercise either Go test.

The docs scope also runs `docs-tests`, selecting `TestDocs` in the root, agent, CLI and
session-service packages with `-count=1`. Tests that read published Markdown use that prefix.
`TestDocsReadersAreSelected` checks the target against page readers discovered in test source,
including path slices, split paths, local helpers and the root tracked-Markdown scan. The
complete gendocs package runs in `docs-check`.

Docs/rules run actual docs, alignment, site and KB checks; they do not run Docker, race,
process benchmarks or live models. A local scope pass is not the completed broad candidate gate.

No scope and no `make check` owner needs a container runtime. CI's doctor job runs `make doctor`
and `make box-runtime-e2e`, its review-writes job `make review-writes-e2e`; the filtered-network
suite, `make network-runtime-e2e`, is never in `make check`; CI's network-runtime job runs it through
`make live-qualification` ([[restricted-networking]]).
Runtime targets pick tests by -run pattern, so `runtime_selection_test.go` (in `make check`) fails
on a boxruntimee2e, networkruntimee2e, reviewwritee2e or acpe2e test no target runs: none whose own
-tags build its file, that lists its package and whose pattern matches it. A subprocess helper
takes its parent's prefix. `live_selection_test.go` holds live-process-control the same way
([[provider-live-e2e]]).

CI runs the Make-owned broad owners (`CI_OWNERS`) on isolated runners ([[ci-free-checks]]).
`make check` runs the static owner, then the others but `check-unit` four at a time, each into
its own log under `.agent/gate/`, with a Go build cache of its own (another session once cleared
the shared one under a running gate). The race owners stand in for `check-unit` there: no Go file
has a race build constraint, and a release test holds that along with the owner lists. What they
do not stand in for is `check-unit`'s minimal PATH: run `make test-minimal-path` after adding a
test that runs a host program outside `TEST_HOST_PROGRAMS`.
Module/build caches reuse compilation, not behavioral test results: child-built or read inputs
can be invisible to Go's result cache, so unit, race and scoped tests use `-count=1`.

Scripted CLI/ACP fixture builds reuse immutable bytes only within one package test process.
The TestMain owns a private cache root and freezes the Go executable/environment before cases
change PATH/HOME. Canonical source root, package and normalized build tags distinguish entries;
builds with different tags never alias. Every case gets a new writable executable inode.
Do not change source/build inputs during m.Run or treat this as persistent cross-version caching.

Corruption checks use a separate never-executed copy and retain same-inode damage, then verify
subsequent executable identity and refusal to overwrite an existing destination. An isolated
Linux/arm64 probe reproduced post-CombinedOutput ETXTBSY without BinaryCache; the kernel holder
remains unidentified.

ACP/task helpers own their stdout reader independently of Cmd.Wait; final buffered frames cannot
be lost when the child is reaped. Cleanup is registered before readiness and joins readers and
the one Wait receipt. Shared capture drains concurrently and restores streams on panic/Goexit,
but callers must still own process-global streams serially. This is not a production lock.

Review fixtures copy an in-memory empty Git seed into independent .git files; no mutable refs,
worktrees, databases, credentials or task authority are shared. Cold initialization/LFS/hydration
owners still build their real inputs. Pure log cap/rune tests avoid full review staging; the real
large-output pager, HTTP, session custody and failed-review owners remain.

## Changelog
- 2026-12-28 — the runtime scope gained the four network packages and cmd/coop-net, which no scope ran.
- 2026-12-02 — added package-owned Markdown assertions to the docs scope and a source guard for reader selection.
- 2026-11-29 — check-local runs sessionsvc and acpproxy as several processes (tools/testshard).
- 2026-11-28 — isolate corruption checks on an unexecuted copy after Linux ETXTBSY repro.
- 2026-10-28 — documented the embedded-template output fingerprint after approved skill edits
  passed focused copy checks but left five manifest expectations stale; reproduced the failure
  and confirmed that restoring only the four prior skill templates restores the old fingerprints.
- 2026-10-17 — `check-unit` runs the unit tests with only `TEST_HOST_PROGRAMS` on PATH; the race
  owners do not stand in for that part, so the card names the by-hand `make test-minimal-path`
  (task 2026-10-16-inventory-the-host-programs-untagged-unit-tests).
- 2026-10-17 — runtime_selection_test.go holds every runtime-tagged test to a target's -run pattern.
  Its first run found three no target ran: two took an existing prefix, and the task-channel test,
  which fits none, got `make task-channel-e2e`. A target counts only for files its own -tags build
  (&&, && ! and || fixtures), and recipes read past blank and comment lines as GNU Make does.
- 2026-10-17 — says which runtime suites CI's jobs run and that `make network-runtime-e2e` runs only
  by hand; checked against .github/workflows/ci.yml and the Makefile.
- 2026-10-15 — the fixture-build cache note no longer names the retired cooplivetest tag.
- 2026-10-15 — deleted the Make recipe tests (tools/test_make_checks.py), which ran real Make with
  stub binaries; release_test.go now holds the owner lists, the race-constraint fact and shard
  sides, and the CI metadata path is gone.
- 2026-10-15 — `make check` runs its test owners side by side without the plain unit pass, in its
  own build cache: the 52-minute local gate spent a quarter of its time repeating the race
  owners' tests without -race. Real Make fixtures cover the order-free union and failure.
- 2026-10-14 — verified the broad Make union, CI partitions and uncached behavioral test results;
  real Make fixtures cover every partition, independent tool calls and failure propagation.
- 2026-10-14 — added explicit scopes and import/fixture ownership guard. Real Make fixtures cover
  each accepted scope, invalid broad fallback, owner errors and formatter failure/output.
  Canonical/embedded workflow skills remain byte-identical and generic for other projects.
- 2026-10-14 — package-owned binary/seed reuse and abort-safe stdio/capture/lease helpers.
  Queued-frame, missing-close, missing-cleanup, output-limit and rune mutations fail the keepers.
  Production signal grace is unchanged; one real tool escalation owner remains.
- 2026-12-11 — CI now runs the filtered-network suite in its network-runtime job.
