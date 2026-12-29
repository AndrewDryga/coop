# coop — see README.md
.DEFAULT_GOAL := help

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/AndrewDryga/coop/internal/cli.Version=$(VERSION)

# The gate tool pins. CI installs exactly these versions (it reads them from here), and the
# corresponding targets refuse any other build, so a laptop, a box, and CI cannot silently use
# different analyzers. Staticcheck's isolated module also pins its Go export-data importer,
# golang.org/x/tools, which deadcode comes from. This repository's .agent/Dockerfile installs them
# for the gate in its box: Staticcheck and deadcode from that module, the scanner and ShellCheck at
# pins mirrored there (agent_config_test.go holds them equal).
STATICCHECK_MODFILE := tools/staticcheck.mod
# VET_TAGS are the build tags vet and staticcheck add, so the tagged suites are linted too.
VET_TAGS := filesystemruntimee2e,acpe2e,boxruntimee2e,networkruntimee2e,providere2e,providerlivee2e,reviewwritee2e,fakeruntime
# ./... skips testdata folders, so lint names the fixture programs the suites build and run.
# TestLintCoversEveryTestdataProgram keeps this list complete.
TESTDATA_PACKAGES := ./internal/acpproxy/testdata/acpfixture ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/box/testdata/sshagentclient ./internal/cli/testdata/providerfixture
STATICCHECK_VERSION := $(shell awk '$$1 == "honnef.co/go/tools" {print $$2}' $(STATICCHECK_MODFILE))
STATICCHECK_XTOOLS_VERSION := $(shell awk '$$1 == "golang.org/x/tools" {print $$2}' $(STATICCHECK_MODFILE))
GOVULNCHECK_VERSION := v1.11.0
NPM_VERSION := 12.2.3
TRIVY_VERSION := 0.77.0
SHELLCHECK_VERSION := 0.12.0

build: ## Build the coop binary to ./coop
	@go build -trimpath -ldflags "$(LDFLAGS)" -o coop .

install: ## Build from source and install to ~/.local/bin/coop
	@go build -trimpath -ldflags "$(LDFLAGS)" -o "$(HOME)/.local/bin/coop" .
	@echo "installed $(HOME)/.local/bin/coop ($(VERSION)) — run 'coop build' to build the box image"

# The desktop app (gui/) has its own Rust build. GPUI follows the newest stable Rust, so a
# toolchain kept in ~/.cache/coop-gui/rust goes first when it is there.
DESKTOP_ENV := PATH="$(HOME)/.cache/coop-gui/rust/bin:$(PATH)"

desktop: ## Assemble the optimized desktop app in gui/target/dist/co-op.app without opening it (macOS)
	@VERSION="$(VERSION)" gui/package.sh app

desktop-install: ## Build the desktop app and put it in /Applications, in place of the one there; APP_DIR=<folder> installs elsewhere (macOS)
	@VERSION="$(VERSION)" APP_DIR="$(APP_DIR)" gui/package.sh install

# FSEvents can lose a real edit during the other Git tests' filesystem bursts.
# Run the native subscription alone and keep the rest of the suite parallel.
DESKTOP_WATCH_TEST := git::tests::checkout_watch_tracks_edits_and_the_linked_index
desktop-unit: ## Desktop unit tests including the native checkout watcher (macOS)
	@cd gui && $(DESKTOP_ENV) cargo test --locked -- --exact $(DESKTOP_WATCH_TEST)
	@cd gui && $(DESKTOP_ENV) cargo test --locked -- --exact --skip $(DESKTOP_WATCH_TEST)

desktop-history-test: ## Tests of the network-history reader the desktop app bundles
	@go test -count=1 ./gui/blocked

desktop-test: desktop-unit ## Desktop unit tests, the window self-test on simulated data, and a packaged bundle that checks itself (macOS)
	@cd gui && $(DESKTOP_ENV) cargo build --locked && ./target/debug/coop-gui --selftest
	@VERSION="$(VERSION)" gui/package.sh app

readme-shots: ## Capture the README gallery from the current desktop app (Retina Mac)
	@$(DESKTOP_ENV) gui/readme-shots.sh

readme-shots-check: ## Check the gallery against its desktop sources and linked PNGs without opening a window
	@gui/readme-shots.sh --check

desktop-dmg: ## Build the desktop disk image with an Applications shortcut, signed ad hoc for this Mac (macOS)
	@VERSION="$(VERSION)" gui/package.sh dmg

desktop-release: ## Sign, notarize, staple and verify the desktop disk image; needs VERSION=vX.Y.Z, CODESIGN_IDENTITY and notary credentials (macOS)
	@VERSION="$(VERSION)" gui/package.sh release

test: require-git-lfs ## Run unit tests (no container runtime needed)
	@# -p 4 for the same reason as the race target: every package at once oversubscribes a laptop
	@# until fixture guards and production grace periods expire in tests that pass alone.
	@# Serial session Git/LFS fixtures can outlast Go's default 10 m package timeout under gate load.
	@# This 20 m bound guards a hung package, not operation deadlines; behavioral
	@# timing assertions remain tight, as in the race target.
	@go test -count=1 -p 4 -timeout 20m ./...

# The host programs a unit test may run without skipping, besides go. A test that needs any other
# program (jq, node, shellcheck, ssh-keygen, bash, zsh, expect, script, cloc, sha256sum, ...) skips
# and names it when it is missing; CONTRIBUTING.md lists both sets. `which`, not `command -v`,
# because true and false are shell builtins and the tests need the programs. CGO_ENABLED=0 builds
# the tests the way the release builds coop, which no C compiler on PATH would force anyway.
TEST_HOST_PROGRAMS := git git-lfs sh awk basename cat chmod cmp cp cut date dd dirname env false find grep gzip head install ln ls mkdir mkfifo mktemp mv od ps rm rmdir sed sleep stat tail tar tee touch tr true uname wc

test-minimal-path: require-git-lfs ## Run unit tests with only TEST_HOST_PROGRAMS and go on PATH
	@bin="$$(mktemp -d)" && trap 'rm -rf "$$bin"' EXIT && ln -s "$$(go env GOROOT)/bin/go" "$$bin/go" && \
	for p in $(TEST_HOST_PROGRAMS); do \
	  src="$$(which "$$p")" || { echo "test-minimal-path: $$p is not installed"; exit 1; }; \
	  ln -s "$$src" "$$bin/$$p" || exit 1; \
	done && \
	CGO_ENABLED=0 PATH="$$bin" "$$bin/go" test -count=1 -p 4 -timeout 20m ./...

cover: require-git-lfs ## Run unit tests with a coverage summary
	@# The same bounds as test: fresh results, four packages at a time, a hung package fails.
	@go test -count=1 -p 4 -timeout 20m -cover ./...

mod-check: ## Verify module metadata is tidy without changing qualified sources
	@go mod tidy -diff

gateway-sources-check: ## Verify embedded network helper sources match the checkout
	@go test ./internal/gatewayimage -run '^TestEmbeddedGatewaySourcesExactlyMatchCheckout$$' -count=1

# fmt-check judges the tracked and new non-ignored Go files git lists, never the whole directory: a
# recursive `gofmt -l .` also walked ignored task scratch (.agent/tasks/*/tmp), where a box hides
# secret-shaped paths, and failed on "operation not permitted" before judging a single file. The
# list goes through a file so a git failure fails the check; a tracked file deleted from the work
# tree is skipped, and any file gofmt cannot read fails it.
fmt-check: ## gofmt check over the tracked and new non-ignored Go files
	@set -e; list="$$(mktemp)"; trap 'rm -f "$$list"' EXIT; \
	git ls-files -z -c -o --exclude-standard -- '*.go' >"$$list"; \
	files="$$(xargs -0 sh -c 'for f do [ ! -e "$$f" ] || printf "%s\0" "$$f"; done' sh <"$$list" | xargs -0 gofmt -l)"; \
	[ -z "$$files" ] || { printf '%s\n' "$$files"; echo 'gofmt: files need formatting (run: gofmt -w <file>)'; exit 1; }

lint: fmt-check ## gofmt check + go vet + Staticcheck at the pinned version, for Linux and macOS alike
# Coop ships Linux and macOS and CI runs Linux, while this gate often runs on a Mac, where a
# *_linux.go file never compiles. So each check below covers both platforms, whichever host runs
# it — with cgo off, which the tree never uses, so the other platform never needs a C toolchain.
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os go vet ./... $(TESTDATA_PACKAGES) || exit 1; done
# The e2e/live files sit behind build tags, so the pass above never compiles them. Every tag in the
# tree in one pass.
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os go vet -tags $(VET_TAGS) ./... $(TESTDATA_PACKAGES) || exit 1; done
	@command -v staticcheck >/dev/null 2>&1 || { echo "staticcheck is not installed — run: make install-staticcheck"; exit 1; }
	@staticcheck -version | grep -qF "($(patsubst v%,%,$(STATICCHECK_VERSION)))" || { echo "$$(staticcheck -version) is not the pinned $(STATICCHECK_VERSION) — run: make install-staticcheck"; exit 1; }
	@staticcheck -debug.version | awk '$$1 == "golang.org/x/tools@$(STATICCHECK_XTOOLS_VERSION)" {found=1} END {exit !found}' || { echo "staticcheck needs the pinned Go importer $(STATICCHECK_XTOOLS_VERSION) — run: make install-staticcheck"; exit 1; }
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os staticcheck ./... $(TESTDATA_PACKAGES) || exit 1; done
	@# Again with go vet's tag set: the scripted and runtime suites live behind build tags, and two
	@# files are only built without them, so neither pass covers everything alone.
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os staticcheck -tags $(VET_TAGS) ./... $(TESTDATA_PACKAGES) || exit 1; done

install-staticcheck: ## Install the pinned analyzer and compatible Go importer
	@go install -modfile=$(STATICCHECK_MODFILE) -mod=readonly honnef.co/go/tools/cmd/staticcheck

# deadcode lists the functions no program in the module reaches, which is code only tests call. A
# test helper belongs in a _test.go file, and a seam other packages' tests need is listed, with its
# reason, in DEADCODE_ALLOWLIST. One deadcode run judges one platform and tag set, so a function
# fails the check only when every run reports it. A listed name that no run reports fails too, so
# the list cannot outlive its code. deadcode does not report an exported method of a type that
# reaches reflection, so such a method can still be dead.
DEADCODE_ALLOWLIST := tools/deadcode-allowlist.txt

deadcode: ## Fail on production functions only tests reach, beyond the seams in tools/deadcode-allowlist.txt
	@command -v deadcode >/dev/null 2>&1 || { echo "deadcode is not installed — run: make install-deadcode"; exit 1; }
	@go version -m "$$(command -v deadcode)" | awk '$$1 == "mod" && $$2 == "golang.org/x/tools" && $$3 == "$(STATICCHECK_XTOOLS_VERSION)" {found=1} END {exit !found}' || { echo "deadcode is not built from the pinned golang.org/x/tools $(STATICCHECK_XTOOLS_VERSION) — run: make install-deadcode"; exit 1; }
	@set -e; dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; module="$$(go list -m)/"; runs=0; \
	for os in linux darwin; do for tags in '' '$(VET_TAGS)'; do \
	  CGO_ENABLED=0 GOOS=$$os deadcode -tags "$$tags" -f '{{range .Funcs}}{{$$.Path}}.{{.Name}}{{"\n"}}{{end}}' ./... >"$$dir/raw"; \
	  runs=$$((runs + 1)); LC_ALL=C sort -u "$$dir/raw" >"$$dir/run.$$runs"; \
	done; done; \
	LC_ALL=C sort "$$dir"/run.* | uniq -c | awk -v runs=$$runs -v module="$$module" \
	  '$$1 == runs && index($$2, module) == 1 { name = substr($$2, length(module) + 1); if (name !~ /^internal\/testutil\//) print name }' >"$$dir/dead"; \
	sed 's/#.*//' $(DEADCODE_ALLOWLIST) | awk NF | LC_ALL=C sort -u >"$$dir/allowed"; \
	unreached="$$(LC_ALL=C comm -23 "$$dir/dead" "$$dir/allowed")"; stale="$$(LC_ALL=C comm -13 "$$dir/dead" "$$dir/allowed")"; \
	[ -z "$$unreached" ] || printf 'deadcode: no program reaches these functions; delete them or move them into a _test.go file:\n%s\n' "$$unreached"; \
	[ -z "$$stale" ] || printf 'deadcode: $(DEADCODE_ALLOWLIST) lists functions a program reaches or that are gone; remove them:\n%s\n' "$$stale"; \
	[ -z "$$unreached$$stale" ]

install-deadcode: ## Install the pinned dead-code analyzer
	@go install -modfile=$(STATICCHECK_MODFILE) -mod=readonly golang.org/x/tools/cmd/deadcode

govulncheck-version:
	@echo $(GOVULNCHECK_VERSION)

vuln: ## Report reachable Go vulnerabilities with the pinned govulncheck
	@command -v govulncheck >/dev/null 2>&1 || { echo "govulncheck is not installed — run: go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)"; exit 1; }
	@version="$$(govulncheck -version)" || { echo "govulncheck version check failed — run: go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)"; exit 1; }; \
		scanner="$$(printf '%s\n' "$$version" | sed -n 's/^Scanner: govulncheck@//p')"; \
		[ "$$scanner" = "$(GOVULNCHECK_VERSION)" ] || { echo "govulncheck@$${scanner:-unknown} is not the pinned $(GOVULNCHECK_VERSION) — run: go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)"; exit 1; }
	@govulncheck ./...

shellcheck: ## ShellCheck every tracked .sh except the eval starter workloads
	@command -v shellcheck >/dev/null 2>&1 || { echo "shellcheck is not installed — run: make install-shellcheck"; exit 1; }
	@version="$$(shellcheck --version | awk '$$1 == "version:" {print $$2}')"; \
		[ "$$version" = "$(SHELLCHECK_VERSION)" ] || { echo "shellcheck $${version:-unknown} is not the pinned $(SHELLCHECK_VERSION) — run: make install-shellcheck (it installs to ~/.local/bin; put that first on PATH)"; exit 1; }
# The file list comes from git, so a new .sh is covered the moment it is tracked — no list here to
# forget to update. An empty list means git failed or the tree moved, never "nothing to check":
# that is the one way a lint silently stops running, so it fails closed.
	@git ls-files '*.sh' | grep -q . || { echo "shellcheck: no tracked .sh files found — refusing to pass by checking nothing"; exit 1; }
# An eval starter's `files/` are WORKLOADS, not Coop's shell: they contain the bug the case is about,
# so linting them would demand we fix the thing a model is supposed to find. Everything else, including
# every starter's verifier, is ours and is checked.
	@git ls-files -z '*.sh' | grep -zv '^internal/eval/starters/[^/]*/files/' | xargs -0 shellcheck

install-npm: ## Install the pinned npm for the lockfile audit
	@npm install --global --ignore-scripts --no-audit --no-fund npm@$(NPM_VERSION)

npm-audit: ## Audit the bundled client lockfile; HIGH/CRITICAL findings and registry errors fail
	@command -v npm >/dev/null 2>&1 || { echo 'npm is missing; install Node, then make install-npm'; exit 1; }
	@version="$$(npm --version)" && [ "$$version" = "$(NPM_VERSION)" ] || { echo 'npm must be $(NPM_VERSION); run make install-npm'; exit 1; }
	@config="$$(mktemp)" && trap 'rm -- "$$config"' EXIT && \
	 npm audit --prefix internal/agent/locked-clients --package-lock-only --ignore-scripts --offline=false \
	 --include=prod --include=dev --include=optional --include=peer \
	 --audit-level=high --registry=https://registry.npmjs.org --userconfig=/dev/null --globalconfig="$$config"

install-shellcheck: ## Install the pinned ShellCheck after verifying its reviewed release checksum
	@go run ./tools/installshellcheck --version $(SHELLCHECK_VERSION) --dest "$(HOME)/.local/bin/shellcheck"

install-trivy: ## Install the pinned scanner after verifying its reviewed release checksum
	@go run ./tools/installtrivy --version $(TRIVY_VERSION) --dest "$(HOME)/.local/bin/trivy"

# Builds and scans exact final images, so this check needs Docker and runs as its own required
# CI job. Keep it out of check-static and the runtime-independent local make check.
image-vuln: ## Block fixable HIGH/CRITICAL findings in four images; retain all reports under OUT
	@go run ./tools/imagevuln --trivy-version $(TRIVY_VERSION) --out "$(or $(OUT),.agent/image-vuln)"

require-git-lfs:
	@command -v git-lfs >/dev/null 2>&1 || { echo "git-lfs is not installed — run: brew install git-lfs (macOS) or apt-get install -y git-lfs (Debian)"; exit 1; }

# Signing is intentionally skipped: release signatures are keyless (Sigstore via GitHub
# OIDC), which only exists in the release workflow — a local snapshot validates packaging.
snapshot: ## Build a local release snapshot with GoReleaser (no publish, no signing)
	@goreleaser release --snapshot --clean --skip=sign

doctor: build ## Integration check: prove isolation holds (needs a runtime)
	@./coop doctor

docs: ## Regenerate the CLI docs and manpage from internal/cli/help.go, and the site's pages from tools/site/
	@go run ./tools/gendocs

docs-tests: ## Run the package-owned checks of published Markdown
	@go test -count=1 -run '^TestDocs' . ./internal/agent ./internal/box ./internal/cli ./internal/sessionsvc

docs-check: docs-tests ## Fail if the generated docs or site pages drifted (run 'make docs' to fix) or the site fails its content tests
	@go run ./tools/gendocs -check
	@go test -count=1 ./tools/gendocs

align: ## Check trailing-# comment alignment in README + site + CLI docs (run 'go run ./tools/aligncomments -write' to fix)
	@go run ./tools/aligncomments -check

bench-tools-test: ## Test the lifecycle and services benches (each bench runs this first)
	@go test -count=1 ./tools/lifecyclebench ./tools/servicesbench

# Deliberately OUT of `check`: the benches launch real boxes, so they need a container runtime and
# take minutes, and their numbers are a measurement to compare against — not a threshold to fail on.
# A wall-clock assertion in the gate fails on a busy laptop and says nothing about the change.
lifecycle-bench: build bench-tools-test ## Measure real box start/stop latency (needs a runtime; writes samples + a report)
	@go run ./tools/lifecyclebench --coop ./coop --repo $(or $(WORKSPACE),$(CURDIR)) \
	  --out $(or $(OUT),$(shell mktemp -d)/coop-lifecycle-bench) $(BENCH_ARGS)

services-bench: require-services-workspace build bench-tools-test ## Measure a warm start beside Compose services (needs a runtime; WORKSPACE=<project with approved services>)
	@go run ./tools/servicesbench --coop ./coop --repo $(WORKSPACE) \
	  --out $(or $(OUT),$(shell mktemp -d)/coop-services-bench) $(BENCH_ARGS)

require-services-workspace:
	@test -n "$(WORKSPACE)" || { echo 'WORKSPACE is required: a project whose Compose services are approved'; exit 2; }

rules-check: ## Fail if a .agent/kb card or rule is malformed, unindexed, or names a source/check that doesn't exist
	@go run ./tools/checkrules
	@go test -count=1 ./internal/agent -run 'TestProviderDecisionsStayInAdapters|TestProviderDecisionGuard'

build-all: ## Compile every package (a package no test imports can still break the build)
	@go build ./...

# A data race does not fail the plain `make test` run. Its own target so a race failure is legible;
# -race is ~2-3× slower, which is why its slowest package runs as two shards.
race: check-race-rest check-race-sessionsvc-1 check-race-sessionsvc-2 ## Full unit suite under the race detector (the slowest gate step)

# The race suite's long pole is internal/sessionsvc, so it runs as two shards beside the rest.
# -run and -skip take the same pattern, so every test, example and fuzz seed is in exactly one
# shard, and a new or renamed test can only move between them, never out. The pattern halves the
# package's race time; release_test.go keeps both sides non-empty.
SESSIONSVC := github.com/AndrewDryga/coop/internal/sessionsvc
SESSIONSVC_SHARD := ^Test(Session|Large|Replacement)

check-race-rest: require-git-lfs ## Race-detector tests of every package except internal/sessionsvc
	@# -p 4: the race detector multiplies each test binary's CPU, and running every package at
	@# once oversubscribes the host badly enough that production grace periods (a 3 s TERM wait
	@# before a fork's box is reaped) expire in tests that pass alone. Bounded parallelism, not a
	@# longer grace, is the fix: the gate must fail on a real regression, not on a busy laptop.
	@# Serial session Git/LFS fixtures take over 20 m with race instrumentation. The 30 m bound
	@# gives this whole-package hang guard contention headroom, not a longer per-operation deadline.
	@# Fill the four slots with long packages. Start forkctl when the first frees up.
	@# Everything else keeps go list order, including new packages.
	@pkgs="$$(go list ./...)" || exit 1; rest="$$(printf '%s\n' "$$pkgs" | grep -vx '$(SESSIONSVC)')"; \
	{ [ -n "$$rest" ] && [ "$$rest" != "$$pkgs" ]; } || { echo 'check-race-rest: go list must name $(SESSIONSVC) and other packages'; exit 1; }; \
	first=; next=; later=; \
	for pkg in $$rest; do \
	  case "$$pkg" in \
	    */internal/box|*/internal/cli|*/internal/loop|*/internal/tasks) first="$$first $$pkg" ;; \
	    */internal/forkctl) next="$$next $$pkg" ;; \
	    *) later="$$later $$pkg" ;; \
	  esac; \
	done; \
	go test -count=1 -race -p 4 -timeout 30m $$first $$next $$later

check-race-sessionsvc-1: require-git-lfs ## Race-detector tests of internal/sessionsvc that match the shard pattern
	@go test -count=1 -race -timeout 30m -run '$(SESSIONSVC_SHARD)' ./internal/sessionsvc

check-race-sessionsvc-2: require-git-lfs ## Race-detector tests of internal/sessionsvc outside the shard pattern
	@go test -count=1 -race -timeout 30m -skip '$(SESSIONSVC_SHARD)' ./internal/sessionsvc

# THE GATE. One Make-owned union of owners: CI runs each owner in CI_OWNERS on a runner of its
# own; `make check` runs the static owner first, then the test owners side by side. CI installs the
# pinned tools. A new check belongs HERE, never in the workflow's step list: a check only one side
# runs can go red where the other cannot see it. Ordered so the cheap and most common failures
# surface first. Required tools hard-fail with their install line — a soft skip is how a check
# silently stops running.
# Locally the race owners stand in for check-unit: they run the same packages and tests under the
# race detector, since no Go file has a race build constraint (release_test.go holds that), so the
# plain pass would only add time. CI runs both. One part of check-unit has no local stand-in: it
# runs the tests with only TEST_HOST_PROGRAMS on PATH and CGO_ENABLED=0 (test-minimal-path), which
# the race owners cannot do: on Linux -race needs cgo, and they keep the
# full PATH so the tests of optional programs still run somewhere. Run 'make test-minimal-path' by
# hand after a test starts using a program.
# CI-only by necessity: doctor, review-writes and image-vuln need a real container runtime,
# so they stay separate CI jobs and this target stays runtime-independent. Run them by hand with
# make doctor, make box-runtime-e2e, make review-writes-e2e and make image-vuln.
CI_OWNERS := check-static check-unit check-process-loop check-process-rest check-race-rest check-race-sessionsvc-1 check-race-sessionsvc-2
# The local test owners, longest first. Four run at once and the last starts when one ends, so at
# most check-race-rest's four packages and three single-package owners share the host (see
# check-race-rest for why the gate bounds its parallelism).
GATE_TEST_OWNERS := check-race-sessionsvc-1 check-race-sessionsvc-2 check-process-loop check-race-rest check-process-rest
# The gate builds with a cache of its own, which no other checkout or `go clean -cache` shares, so
# another session clearing the shared cache cannot kill a running gate. -trimpath keeps the folder
# out of each cache key, so every checkout that runs the gate shares that cache instead of adding its
# own copy.
GATE_GOCACHE ?= $(HOME)/.cache/coop-gate/go-build

# A main loop and its forks each run this gate in a box at the same moment, and together they loaded
# a 12-core Mac past 40 until suites timed out. So the gate first takes one of a few slots shared
# by the project's boxes (tools/gateslot): the project's cache volume is each of its boxes' ~/.cache,
# so a flock there is seen by the project and its forks. A gate that waits says so, and its timeouts
# start only once it runs. Inside another gate, such as the fork merge gate's coop-gate-slot, it runs
# at once in that gate's slot. check-local's tests take a slot the same way. go run puts Go's own bin
# folder first on PATH, where a stale staticcheck or govulncheck would shadow the caller's pinned
# ones, so the gate gets the caller's PATH back.
# Both keep the gate's temp files in a coop box's memory folder (box.GateTmpPath), as the box's
# coop-gate-slot does: on the box's disk an fsync is slow, and internal/tasks' tests took 163 s
# there and 54 s in memory (2026-11-29, loop box image). The folder is a quarter of a box's memory
# limit, up to 4g with none. Each gate checks free space before using it. The full
# gate's suites peaked at 2.6 GiB (12 cores; Go's build folder and the tests' must share one disk,
# so both go there), and check-local at 686 MiB, twice over for a worker and its delegate. With less
# free the gate runs on disk, which is slower. Under coop-gate-slot, which already chose the folder,
# neither applies. On a host nothing changes.
GATE_SLOT := go run ./tools/gateslot -tmp /tmp/coop-gate -tmp-min 4096 "$(HOME)/.cache/coop-gate/slots" env PATH="$$PATH"
LOCAL_SLOT := go run ./tools/gateslot -tmp /tmp/coop-gate -tmp-min 2048 "$(HOME)/.cache/coop-gate/slots" env PATH="$$PATH"
# VirtioFS locks stop at the VM boundary. Use the mounted helper for both
# gates when Coop has connected this box to the Mac's project slots.
ifneq ($(and $(filter 1,$(COOP_BOX)),$(wildcard /tmp/coop-gate.sock)),)
GATE_SLOT := /usr/local/bin/coop-gate-slot
LOCAL_SLOT := $(GATE_SLOT)
else ifneq ($(and $(filter 1,$(COOP_BOX)),$(wildcard /coop/tasks/gate.sock)),)
# The host queues this box. Keep the Go helper's free-space checks for each gate.
GATE_SLOT := COOP_GATE_TOOL_TMP=1 /usr/local/bin/coop-gate-slot $(GATE_SLOT)
LOCAL_SLOT := COOP_GATE_TOOL_TMP=1 /usr/local/bin/coop-gate-slot $(LOCAL_SLOT)
endif
check: export GOCACHE := $(GATE_GOCACHE)
check: export GOFLAGS := $(strip $(shell go env GOFLAGS) -trimpath)
check: ## Full free gate: the static owner, then the test owners side by side (CI also runs check-unit)
	@$(GATE_SLOT) $(MAKE) --no-print-directory full-gate

# Each gate run logs into a folder of its own: two gates can run at once in one checkout (a host
# agent and a loop box), and a shared folder let one truncate or delete the other's logs.
# Folders older than a day are from finished runs, since a test owner times out long before that.
full-gate: trim-gate-cache check-static
	@mkdir -p .agent/gate && find .agent/gate -mindepth 1 -maxdepth 1 -mmin +1440 -exec rm -rf {} + && \
	run=$$(mktemp -d .agent/gate/run.XXXXXX) && echo "== $(GATE_TEST_OWNERS) side by side; logs in $$run" && \
	$(MAKE) --no-print-directory -j4 GATE_LOGS="$$run" $(addprefix gate-,$(GATE_TEST_OWNERS))

# One test owner of the local gate, its output in a log of its own, so owners running side by side
# never interleave: a pass is one line, a failure is the log's tail.
GATE_LOGS ?= .agent/gate
gate-%: FORCE
	@mkdir -p "$(GATE_LOGS)"; log="$(GATE_LOGS)/$*.log"; start=$$(date +%s); \
	if $(MAKE) --no-print-directory $* > "$$log" 2>&1; then \
	  echo "elapsed $$(( $$(date +%s) - start )) s" >> "$$log"; echo 'ok   $*'; \
	else \
	  tail -n 60 "$$log"; echo "FAIL $* (full log: $$log)"; exit 1; \
	fi

FORCE:

# Go keeps a cache entry for five days, so a busy day grows this cache without bound. Go refreshes an
# entry's time whenever it uses one over an hour old, so an entry untouched for 180 minutes is in no
# running gate's working set: removing it costs at most a rebuild, and a gate running in another
# checkout keeps its own. Only the 00..ff folders hold entries; README, trim.txt and testexpire.txt
# stay. Never go clean -cache here. The result is checked by looking again: BSD find exits 0 when it
# cannot delete a file, and any find fails when a gate trimming at the same moment got there first.
# The second look allows ten more minutes, so an entry that crosses the floor during the delete is no failure.
GATE_CACHE_ENTRIES = find "$(GATE_GOCACHE)" -mindepth 2 -maxdepth 2 -type f -path '*/[0-9a-f][0-9a-f]/*'
trim-gate-cache:
	@if [ -d "$(GATE_GOCACHE)" ]; then \
	  $(GATE_CACHE_ENTRIES) -mmin +180 -delete 2>/dev/null; \
	  left="$$($(GATE_CACHE_ENTRIES) -mmin +190 | wc -l | tr -d ' ')"; \
	  [ "$$left" = 0 ] || { echo "Could not remove $$left old entries from $(GATE_GOCACHE): check its permissions"; exit 1; }; \
	fi

check-static: mod-check gateway-sources-check filesystem-sources-check lint deadcode shellcheck build-all vuln npm-audit align docs-check rules-check ## Free source, analyzer, build, docs and tool checks
check-unit: test-minimal-path ## Free ordinary unit tests, with only the host programs CONTRIBUTING.md requires
check-process: check-process-loop check-process-rest ## Free scripted-provider and process-control tests
check-process-loop: provider-scripted-loop-e2e ## The scripted provider suite's loop tests
check-process-rest: provider-scripted-other-e2e live-process-control ## The rest of the scripted provider suite and process-control tests
check-race: race ## Free race-detector tests

# Explicit reviewed owners, not an automatic changed-file router. The import-closure test
# includes tagged/test/root/tool consumers; shared foundations/build inputs still need check.
# LOCAL_* package lists are guarded by TestLocalCheckScopesCoverReverseConsumers.
LOCAL_agent := . ./gui/blocked ./cmd/coop-net ./internal ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/agent ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/consult ./internal/forkctl ./internal/ladder ./internal/loop ./internal/loopcfg ./internal/networkgateway ./internal/preset ./internal/scaffold ./internal/sessionsvc ./internal/sshagent ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./internal/workerconnector ./internal/workerproto ./tools/gendocs ./tools/lifecyclebench ./tools/imagevuln ./internal/fleet ./tools/modelcontracts
LOCAL_runtime := . ./gui/blocked ./cmd/coop-net ./internal ./internal/networkgateway ./internal/networkreport ./internal/networkstate ./internal/networkview ./internal/applevm ./internal/box/supervisor ./internal/fsfilter ./internal/fsimage ./tools/genfsimage ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/forkctl ./internal/gatewayimage ./internal/loop ./internal/runtime ./internal/scaffold ./internal/sessionsvc ./internal/sshagent ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./internal/testutil/nativedocker ./tools/gendocs ./tools/gennetimage ./tools/lifecyclebench ./tools/imagevuln
LOCAL_sessions := . ./gui/blocked ./internal ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/forkctl ./internal/loop ./internal/session ./internal/sessionsvc ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./internal/workerconnector ./internal/workerproto ./tools/gendocs ./tools/lifecyclebench ./tools/imagevuln ./internal/fleet
LOCAL_tasks := . ./gui/blocked ./internal ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/forkctl ./internal/loop ./internal/scaffold ./internal/sessionsvc ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./tools/gendocs ./tools/lifecyclebench ./tools/imagevuln
LOCAL_connector := . ./gui/blocked ./internal ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/fleet ./internal/forkctl ./internal/loop ./internal/sessionsvc ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./internal/workerconnector ./tools/gendocs ./tools/imagevuln ./tools/lifecyclebench
LOCAL_cli := . ./gui/blocked ./internal ./internal/acpctl ./internal/acpproxy ./internal/acpproxy/testdata/acpfixture ./internal/box ./internal/box/testdata/initprobe ./internal/box/testdata/mcpprobe ./internal/cli ./internal/cli/testdata/providerfixture ./internal/forkctl ./internal/loop ./internal/sessionsvc ./internal/taskmcp ./internal/tasks ./internal/testutil/liveprovider ./tools/gendocs ./tools/imagevuln ./tools/lifecyclebench

# The packages check-local runs as several processes (tools/testshard), and how many: their tests
# run one after another and mostly wait, so each alone outlasted the rest of the suite. In a loop
# box's image, with temp files in memory, the tasks scope's tests took 243 s with go test -p 4 and
# 158 s split with -p 6 (2026-11-29; sessionsvc 173 s and acpproxy 162 s whole, the next package
# 68 s), and the whole check-local 377-681 s and 293-313 s beside a running loop.
TEST_PARTS := ./internal/sessionsvc=3 ./internal/acpproxy=3

ITERATION_SCOPE := $(if $(filter 1,$(words $(SCOPE))),$(filter agent runtime sessions tasks connector cli,$(SCOPE)))
ifneq ($(ITERATION_SCOPE),)
check-local: require-git-lfs fmt-check ## Scoped local checks; SCOPE=docs|rules|agent|runtime|sessions|tasks|connector|cli (unknown = broad)
	@echo 'Local checks: $(ITERATION_SCOPE) owner and reverse consumers; no race or live providers'
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os go vet $(LOCAL_$(ITERATION_SCOPE)) || exit 1; done
	@for os in linux darwin; do CGO_ENABLED=0 GOOS=$$os go vet -tags $(VET_TAGS) $(LOCAL_$(ITERATION_SCOPE)) || exit 1; done
	@$(LOCAL_SLOT) go run ./tools/testshard -p 6 -parts '$(TEST_PARTS)' -flags '-count=1 -timeout 20m' $(LOCAL_$(ITERATION_SCOPE))
else ifeq ($(SCOPE),docs)
check-local: docs-check align rules-check
	@echo 'Local checks: docs, site content, alignment and rules'
else ifeq ($(SCOPE),rules)
check-local: rules-check
	@echo 'Local checks: rules'
else
check-local: check
	@echo 'Local checks: missing/unknown scope used the full free gate'
endif

provider-scripted-e2e: provider-scripted-loop-e2e provider-scripted-other-e2e ## Deterministic all-provider process e2e (no runtime or credentials needed)

# The suite runs ~11 minutes on a Mac and 4.5 on CI, so it runs as two shards, the loop tests (60%
# of its time) and the rest: -run and -skip take the same pattern, so each test is in exactly one.
# Under ordinary load it can outlast Go's 10-minute default with every test passing. The 40-minute
# bound is a hang guard; the behavior deadlines live inside the tests. Nearly all of a case's time is
# process starts, which load multiplies: the loop shard took 10.5 minutes at a load of 20-50 on
# 2026-11-05 and ran out of a 20-minute bound beside the race owners with no test hung.
PROVIDER_SHARD := ^TestProviderScriptedLoop

provider-scripted-loop-e2e: ## The scripted provider suite's loop tests
	@go test -tags providere2e -run '$(PROVIDER_SHARD)' -count=1 -timeout 40m -v ./internal/cli/

provider-scripted-other-e2e: ## The scripted provider suite's other tests and its fixtures
	@go test -count=1 ./internal/testutil/procharness ./internal/cli/testdata/providerfixture
	@go test -tags providere2e -run '^TestWorkerRunsFrozen(Review|Contributor)ThroughACP$$' -count=1 ./internal/sessionsvc/
	@go test -tags providere2e -run '^TestProviderScripted' -skip '$(PROVIDER_SHARD)' -count=1 -timeout 40m -v ./internal/cli/

# Selects every deterministic test in the providerlivee2e files; a test that needs a
# real provider is named …LiveCompatibility (its subprocess …LiveChild) and runs only on demand.
# live_selection_test.go fails when a tagged test is neither, its package is not listed here, or a
# prefix selects a paid test, so a rename or a new package cannot drop one or run one silently. Keep
# one go test line that runs tests; others may only compile (-c).
live-process-control: ## Deterministic tests of the tagged live-provider harness and contracts
	@go test -race -tags providerlivee2e -run '^Test(ProviderConsultLiveContract|ProviderLoopLiveContract|ProviderResumeLiveContract|ProviderNetworkLiveContract|ProviderLiveStreamContract|ProviderAccountsLiveContract|SeedProviderBoot)' -count=1 ./internal/cli/ ./internal/loop/ ./internal/applevm/
	@tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' 0; go test -c -tags acpe2e -o "$$tmp" ./internal/acpproxy/

provider-live-e2e: ## Opt-in read-only upstream CLI probe (set COOP_LIVE_TARGETS=provider,...)
	@test -n "$$COOP_LIVE_TARGETS" || { echo 'COOP_LIVE_TARGETS is required (for example: codex,antigravity@work)'; exit 2; }
	@go test -timeout 30m -tags providerlivee2e -run '^TestProviderLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-live-e2e-all: ## Strict read-only upstream CLI probe for every registered provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 30m -tags providerlivee2e -run '^TestProviderLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-resume-live-e2e: ## Opt-in two-process native session resume (set COOP_LIVE_TARGETS=provider,...)
	@test -n "$$COOP_LIVE_TARGETS" || { echo 'COOP_LIVE_TARGETS is required (for example: codex,antigravity@work)'; exit 2; }
	@go test -timeout 30m -tags providerlivee2e -run '^TestProviderResumeLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-resume-live-e2e-all: ## Strict two-process native session resume for every provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 30m -tags providerlivee2e -run '^TestProviderResumeLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-network-live-e2e: ## Opt-in credentialed provider probe THROUGH the restricted gateway (set COOP_LIVE_TARGETS=provider,...)
	@test -n "$$COOP_LIVE_TARGETS" || { echo 'COOP_LIVE_TARGETS is required (for example: claude,codex@work)'; exit 2; }
	@go test -timeout 55m -tags providerlivee2e -run '^TestProviderNetworkLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-network-live-e2e-all: ## Strict filtered-egress provider probe for every registered provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 55m -tags providerlivee2e -run '^TestProviderNetworkLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-loop-live-e2e: ## Opt-in one-attempt live provider task completion (set COOP_LIVE_TARGETS=provider,...)
	@test -n "$$COOP_LIVE_TARGETS" || { echo 'COOP_LIVE_TARGETS is required (for example: codex,antigravity@work)'; exit 2; }
	@go test -timeout 30m -tags providerlivee2e -run '^TestProviderLoopLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-loop-live-e2e-all: ## Strict one-attempt task completion for every registered provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 30m -tags providerlivee2e -run '^TestProviderLoopLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-consult-live-e2e: ## Opt-in four-provider real coop-consult probe (four peer CLI sessions)
	@test -n "$$COOP_LIVE_TARGETS" || { echo 'COOP_LIVE_TARGETS is required (antigravity,claude,codex,grok in that order)'; exit 2; }
	@go test -timeout 30m -tags providerlivee2e -run '^TestProviderConsultLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-consult-live-e2e-all: ## Strict real coop-consult probe for every provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 30m -tags providerlivee2e -run '^TestProviderConsultLiveCompatibility$$' -count=1 -v ./internal/cli/

provider-accounts-live-e2e-all: ## Live model calls: real loop recovery for each provider with two configured accounts
	@COOP_LIVE_TARGETS=all go test -timeout 55m -tags providerlivee2e -run '^TestProviderAccountsLiveCompatibility$$' -count=1 -v ./internal/loop/

provider-delegate-live-e2e-all: ## Strict write-capable coop-delegate probe for every provider
	@COOP_LIVE_TARGETS="$${COOP_LIVE_TARGETS:-all}" COOP_LIVE_REQUIRE_ALL=1 \
		go test -timeout 30m -tags providerlivee2e -run '^TestProviderDelegateLiveCompatibility$$' -count=1 -v ./internal/cli/

acp-scripted-e2e: ## Deterministic ACP process e2e (no runtime or provider credentials needed)
	@go test -run '^TestScriptedACP' -count=1 -v ./internal/acpproxy/

# This target and the runtime ones below pick their acpe2e, reviewwritee2e, boxruntimee2e and
# networkruntimee2e/filesystemruntimee2e tests by -run pattern. runtime_selection_test.go fails on such a test none of
# them runs (its file built by the target's -tags, its package listed, its name matched).
acp-e2e: ## Real ACP adapter e2e (isolated binary; needs a configured runtime, built box, and credentials)
	@COOP_ACP_LIVE_REQUIRE_ALL=1 go test -timeout 30m -tags acpe2e -run 'Test(LiveProviderConformance|LiveCrossProviderCarry|ForeignSessionLoadRejectsUnknownID|PresetOwnsSelectorState|CodexTargetRolloutTruth|FrontierStoredTargetTruth)$$' -count=1 -v ./internal/acpproxy/

review-writes-e2e: ## Review mount isolation with a small Alpine image
	@if [ "$$COOP_RUNTIME" = container ]; then container image inspect alpine:3.25.1 >/dev/null 2>&1 || container image pull alpine:3.25.1; else docker image inspect alpine:3.25.1 >/dev/null 2>&1 || docker pull alpine:3.25.1; fi
	@go test -tags reviewwritee2e -run '^TestReviewWritesDockerRuntime$$' -count=1 -v $(LIVE_TEST_FLAGS) ./internal/box/

native-roles-e2e: ## Offline role discovery for Codex/Grok; Claude validates explicit role files (needs locked image)
	@go test -tags boxruntimee2e -run '^TestRuntimeNativeRolesAreCheckedByPinnedClients$$' -count=1 -v $(LIVE_TEST_FLAGS) ./internal/box/

skills-e2e: ## Offline skill discovery for Codex/Grok; Claude validates skill layout (needs locked image)
	@go test -tags boxruntimee2e -run '^TestRuntimeSharedSkillsAreCheckedByPinnedClients$$' -count=1 -v $(LIVE_TEST_FLAGS) ./internal/box/

mcp-e2e: ## Offline shared MCP handshake for Codex/Grok; Claude is live-only (needs locked image)
	@go test -tags boxruntimee2e -run '^TestRuntimeSharedMCPServersAreReachedByEveryProbeableClient$$' -count=1 -v $(LIVE_TEST_FLAGS) ./internal/box/

# The Apple Container workflow's own checks: the first two need a Mac but no VM, the third the boot
# files coop net setup keeps.
.PHONY: apple-unit apple-live-compile apple-boot-assets
apple-unit: ## Tests of Apple runtime selection, service plans and desktop integration (macOS)
	@go test -count=1 -run 'Apple|DesktopRuntime|RejectChangedKernel' -skip '^TestAppleBootAssets$$' ./internal/runtime ./internal/applevm ./internal/box ./internal/cli ./gui/blocked

apple-live-compile: ## Compile the live runtime tests without starting VMs
	@go test -c -o /dev/null -tags boxruntimee2e,networkruntimee2e,filesystemruntimee2e,reviewwritee2e ./internal/box

apple-boot-assets: ## Check the Apple VM boot files coop net setup installed (macOS)
	@go test -count=1 -run '^TestAppleBootAssets$$' ./internal/applevm

# Copies only the boot cache into isolated test homes. Ensure checks the
# pinned kernel and the init image identity on each launch.
.PHONY: apple-runtime-e2e apple-filesystem-e2e
apple-runtime-e2e: export COOP_RUNTIME := container
apple-runtime-e2e: export COOP_TEST_SERVICE_RELAY := 1
apple-runtime-e2e apple-boot-assets: export COOP_TEST_APPLE_BOOT := $(if $(COOP_TEST_APPLE_BOOT),$(COOP_TEST_APPLE_BOOT),$(if $(XDG_STATE_HOME),$(XDG_STATE_HOME),$(HOME)/.local/state)/coop)
apple-runtime-e2e: ## Exercise real Apple VMs after coop net setup, without live model calls
	@test -d "$$COOP_TEST_APPLE_BOOT/apple-vm" || { echo 'Run COOP_RUNTIME=container coop net setup first or set COOP_TEST_APPLE_BOOT to the co:op state directory'; exit 2; }
	@$(MAKE) --no-print-directory box-runtime-e2e
	@go test -tags networkruntimee2e -run '^TestRestrictedNetworkRuntime$$' -count=1 -v -timeout 5m $(LIVE_TEST_FLAGS) ./internal/box/
	@$(MAKE) --no-print-directory review-writes-e2e task-channel-e2e private-folders-e2e ssh-channel-e2e
	@$(MAKE) --no-print-directory native-roles-e2e skills-e2e mcp-e2e
	@$(MAKE) --no-print-directory apple-filesystem-e2e

apple-filesystem-e2e: export COOP_RUNTIME := container
apple-filesystem-e2e:
	@COOP_FILESYSTEM_RUNTIME_TEST=1 go test -tags filesystemruntimee2e -run '^TestFilesystem(BoxRun|GitMetadata|GitSettings|GitHostFiles|LinkedGitSettings|RelativeModuleInputs|RebaseGate|RebaseAttempt|MergeGate|IgnoredHidden|IgnoredHiddenService|ServiceSources|GateCheckout|LocalReviewer|LocalWorker|EditorCheckout|SessionCheckout|SessionOperationResume|SessionBoundaries|SessionWorkspace|SessionNested|SessionLinkedModule|WorkerCheckout|ForkReview|SessionDevServices|ToolProbe|ExistingSparseCheckout|LinkedModuleSettings|LateSecrets|LateSecretModes|LateSecretLinks|HiddenLinksAtLaunch|DesktopBrief|BoxRunNamesItsStop|BoxRunStopsOnAHostSignal|PolicyOperations|HiddenSockets|Service|ServiceGrants|ServiceReuse|WarmedPublicAliases)Runtime$$' -count=1 -timeout 20m -v $(LIVE_TEST_FLAGS) ./internal/box/

box-runtime-e2e: ## Init/reaping, signal, and entrypoint descendant-supervision contracts (set COOP_RUNTIME=docker or container)
	@test -n "$$COOP_RUNTIME" || { echo 'COOP_RUNTIME is required (for example: COOP_RUNTIME=docker make box-runtime-e2e)'; exit 2; }
	@# A cold Apple run starts a separate VM for each Compose workload.
	@go test -tags boxruntimee2e -run '^TestRuntime(Init|Entrypoint|Compose)' -count=1 -timeout 20m -v $(LIVE_TEST_FLAGS) ./internal/box/

# Test binaries move HOME into a folder of their own, and the docker CLI finds its plugins (Buildx,
# Compose) under its config folder. These suites drive a real Docker, so they keep the person's.
filesystem-runtime-e2e network-runtime-e2e box-runtime-e2e task-channel-e2e private-folders-e2e ssh-channel-e2e ssh-access-e2e ssh-route-e2e: export DOCKER_CONFIG ?= $(HOME)/.docker
docker-gate-sibling-e2e docker-disk-scratch-e2e: export DOCKER_CONFIG ?= $(HOME)/.docker

filesystem-runtime-e2e: ## Filesystem enforcement and crash recovery on a supported APFS Docker runtime (needs a local client image)
	@test -n "$$COOP_FILESYSTEM_CLIENT_IMAGE" || { echo 'COOP_FILESYSTEM_CLIENT_IMAGE must name a locally built client image'; exit 2; }
	@COOP_FILESYSTEM_RUNTIME_TEST=1 go test -tags filesystemruntimee2e -run '^TestFilesystem' -count=1 -timeout 15m -v $(LIVE_TEST_FLAGS) ./internal/box/

# Apple runs each command in a VM. Its qualification must not select Docker's
# shared gate tests or allow their skips to pass on Docker.
ifneq ($(COOP_RUNTIME),container)
task-channel-e2e: docker-gate-sibling-e2e
private-folders-e2e: docker-disk-scratch-e2e
endif

.PHONY: docker-gate-sibling-e2e docker-disk-scratch-e2e
docker-gate-sibling-e2e:
	@go test -tags boxruntimee2e -run '^TestDockerGateSiblingProgress$$' -count=1 -v $(LIVE_TEST_FLAGS) ./internal/box/

docker-disk-scratch-e2e:
	@go test -tags boxruntimee2e -run '^TestDiskScratchLiveInARealBox$$' -count=1 -timeout 15m -v $(LIVE_TEST_FLAGS) ./internal/box/

task-channel-e2e: ## In-box task claims, completion, handoff and concurrent gate access (needs the coop-box image)
	@go test -tags boxruntimee2e -run '^TestTaskChannel(LiveInARealBox|PrivateHandoff|PrivateSession|InteractiveClaims)$$' -count=1 -timeout 20m -v $(LIVE_TEST_FLAGS) ./internal/box/

private-folders-e2e: ## Check private folders, offline caches and concurrent disk scratch (needs Docker Compose and the coop-box image)
	@go test -tags boxruntimee2e -run '^Test(PrivateFolders|IsolatedCache)LiveInARealBox$$' -count=1 -timeout 15m -v $(LIVE_TEST_FLAGS) ./internal/box/

ssh-channel-e2e: ## The SSH agent channel: a container lists only the approved key through a run's socket, and nothing else reaches it (needs Docker; builds the gateway image)
	@go test -tags boxruntimee2e -run '^TestSSHChannelLiveInARealContainer$$' -count=1 -timeout 20m -v $(LIVE_TEST_FLAGS) ./internal/box/

ssh-access-e2e: ## box.ssh end to end: a real OpenSSH client signs in through the proxy with a throwaway agent and sshd, and every refusal is logged (needs Docker and ssh-agent)
	@go test -tags boxruntimee2e -run '^TestSSHAccessLiveWithARealAgentAndServer$$' -count=1 -timeout 25m -v ./internal/box/

ssh-route-e2e: ## box.ssh in a filtered run: the box's ssh reaches github.com only through the gateway's SSH route; unapproved and private-address hosts are refused and shown by coop net blocked (needs Docker, ssh-agent and the internet; builds the image pair)
	@go test -tags networkruntimee2e -run '^TestRestrictedNetworkSSHRoute$$' -count=1 -timeout 60m -v ./internal/box/

# The suite the published network support matrix rests on. It stays out of `check` because it needs
# Docker. Its fixture container has a fixed name, so two runs on one daemon break each other.
# Records go to a fresh owner-only folder or the one COOP_NETWORK_TRIAL_STATE names, never Coop's
# own store.
network-runtime-e2e: ## Filtered-network enforcement, transports and killed-run recovery (needs Docker; builds the image pair; the editor tests also use a signed-in Claude when there is one)
	@state="$${COOP_NETWORK_TRIAL_STATE:-$$(mktemp -d)}" || exit 1; echo "network trial records: $$state"; \
	COOP_NETWORK_TRIAL_STATE="$$state" go test -tags networkruntimee2e -run '^Test(RestrictedNetwork|KilledFilteredRun|EditorBoxWait)' -count=1 -timeout 45m -v $(LIVE_TEST_FLAGS) ./internal/box/

# The suites' own targets pass when a test skips because the host lacks something it needs. A
# qualification runs them through tools/livequal with -json, which fails when a test fails or does
# not finish, when one skips that tools/livequal/allow-<GOOS>.txt does not name, or when no test
# runs. It writes qualification.log and summary.md into OUT for a task artifact to keep as they are.
# -k runs the next suite after one fails. QUALIFY_SUITES=network-runtime-e2e runs one suite.
ifeq ($(COOP_RUNTIME),container)
QUALIFY_SUITES := apple-runtime-e2e
else
QUALIFY_SUITES := filesystem-runtime-e2e network-runtime-e2e
endif

live-qualification: ## Qualify Docker or COOP_RUNTIME=container with strict skip checks (OUT=<folder> keeps the log and summary)
	@go run ./tools/livequal -allow "tools/livequal/allow-$$(go env GOOS).txt" -out "$(or $(OUT),.agent/qualification)" -version "$(VERSION)" -- \
	  $(MAKE) --no-print-directory -k $(QUALIFY_SUITES) LIVE_TEST_FLAGS=-json

thread-messages-check: ## Every message Coop writes into an editor thread has its titles, paragraphs and code blocks in order
	@go test ./internal/acpctl ./internal/acpproxy ./internal/cli -run '^TestThreadMessagesAreStructured$$' -count=1

clean: ## Remove build artifacts
	@rm -f coop
	@rm -rf dist completions

help: ## List targets
	@grep -hE '^[a-z][a-z0-9-]*:.*##' $(MAKEFILE_LIST) | sed -E 's/:.*## / — /' | sort

.PHONY: thread-messages-check
.PHONY: deadcode install-deadcode live-qualification
.PHONY: install-npm npm-audit install-shellcheck install-trivy image-vuln build install test test-minimal-path cover fmt-check lint install-staticcheck govulncheck-version vuln shellcheck snapshot doctor docs docs-check align rules-check build-all race check provider-scripted-e2e live-process-control provider-live-e2e provider-live-e2e-all provider-resume-live-e2e provider-resume-live-e2e-all provider-network-live-e2e provider-network-live-e2e-all provider-loop-live-e2e provider-loop-live-e2e-all provider-consult-live-e2e provider-consult-live-e2e-all acp-scripted-e2e acp-e2e review-writes-e2e native-roles-e2e skills-e2e mcp-e2e box-runtime-e2e task-channel-e2e private-folders-e2e ssh-channel-e2e ssh-access-e2e ssh-route-e2e network-runtime-e2e clean help
.PHONY: provider-delegate-live-e2e-all provider-accounts-live-e2e-all
.PHONY: desktop desktop-install desktop-unit desktop-history-test desktop-test desktop-dmg desktop-release readme-shots readme-shots-check
.PHONY: check-local docs-tests bench-tools-test services-bench lifecycle-bench require-services-workspace
.PHONY: full-gate trim-gate-cache check-static check-unit check-process check-race
.PHONY: check-process-loop check-process-rest check-race-rest check-race-sessionsvc-1 check-race-sessionsvc-2
.PHONY: provider-scripted-loop-e2e provider-scripted-other-e2e FORCE
.PHONY: require-git-lfs
.PHONY: mod-check
.PHONY: gateway-sources-check

.PHONY: filesystem-sources-check filesystem-runtime-e2e
filesystem-sources-check: ## Verify embedded filesystem helper sources match the checkout
	@go test ./internal/fsimage -run '^TestEmbeddedFilesystemSourcesExactlyMatchCheckout$$' -count=1
