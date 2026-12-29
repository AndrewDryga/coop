---
name: box-base-image-tags
description: co:op's shared base is tagged by its box definition so two co:op versions on one host keep their own; why there is no :latest alias, how an upgrade is repaired, and what stays shared
subsystem: box
sources: [internal/box/build_output.go, internal/box/build-module-git.sh, internal/box/reclaim.go, internal/box/derived_image.go, internal/box/network_setup.go, internal/runtime/docker.go, internal/runtime/runtime.go, internal/box/project_preparation.go, internal/box/network_admission.go, internal/box/network_qualification.go, internal/box/filtered.go, internal/box/image.go, internal/box/staleness.go, internal/box/locked_image.go, internal/cli/launch_box.go, internal/cli/commands.go, internal/cli/loop_cmd.go, internal/cli/cli.go, internal/cli/build_cmd.go, internal/cli/project_build.go, internal/cli/selfupdate.go, internal/runtime/project_build.go, internal/cli/eval_cmd.go, internal/cli/session_cmd.go, internal/forkctl/host.go, internal/forkctl/merge.go, internal/sessionsvc/service.go, internal/cli/tempreap.go, internal/box/run.go, internal/box/gone_checkouts.go]
updated: 2026-12-29
---

`COOP_BASE_IMAGE` defaults to the bare repository `coop-box`, which `box.ResolveBaseImage` (run
right after `config.Load` in `cli.Main`, `coop eval` and the session service) turns into
`coop-box:<first 32 hex of baseDefHash>`: the hash of the base definition this binary would build.
On native Linux, the host user's UID/GID are part of that definition and the locked-client image's
build arguments, so two users of one Docker daemon do not reuse images with mismatched `/home/node`
ownership. macOS Docker Desktop retains UID/GID 1000. Native Linux cache volume names also
include non-default UID/GID. Toolchain images (`coop-toolchain:<digest>`) hash the base
tag, so they inherit that separation. An ordinary project's built image
gets the same per-user separation, while filtered project tags already hash the locked client image.
Open, filtered and offline launches share this tag. Any other value — `coop-box:latest`, a registry image — is the operator's and
stands as written; `IsManagedBase` tells the two apart.

What moves the tag: `baseDefHash` hashes every rendered file for amd64 and arm64, so any pin the
shared template renders moves it — the client lock, Grok's digest, the verified npm distribution,
asdf's version/source commit/checksum, or the shared pinned Go builder (`image.go`). Both
architectures compile the same verified asdf source; the supervisor and the module helper build script are embedded directly.
The helper compiles in a separate stage from the same distro layer. The final stage verifies
the installed Git binaries against the ones in the builder. The pinned Node digest and both closure digests also move the tag.
A changed definition invalidates the old network setup
record: the next filtered launch sets the host up again, or, where a launch may not
(`ExistingQualification`), asks for `coop net setup`. A filtered project image is keyed on the client
image too (`filteredProjectTag`), so a project with its own box Dockerfile rebuilds on its next launch
when its files still match what a person approved, and otherwise needs `coop build --egress filtered`. The shared base compiles static helpers in the
shared pinned Go stage and copies them into the pinned Node runtime stage. co:op's Go gate analyzers
are separate and do not move this tag.

Why: with one shared `coop-box:latest`, two installed co:op versions (a checkout's and a deployment's)
each saw the other's definition in the build record and rebuilt the tag on their next launch, running
the other's clients in between (seen 2026-09-19: v9.0.0-372 and v9.0.0-226 on one Mac). There is
deliberately NO `:latest` alias from a tagged co:op: an older co:op reads its own untagged record, so it
would run a newer base under that name without noticing. Manual `docker build`s pass the tag instead.

An upgrade is a new tag, so nothing is "skewed" any more for a managed base (`BaseImageSkew` returns
false for one; the record-vs-definition check remains for an operator's base). Instead
`box.ManagedBaseRepair` says when co:op builds its own base itself: managed, missing, the daemon
answers (a stopped daemon reads as a missing image and must stay the caller's to report), and some
managed-base record exists on the host — an untagged `coop-box` one, another definition's, or this
tag's own (then the image was removed, and the section says "The box image is missing"). A host
with no record still gets "run 'coop build'": a first build stays the operator's.
`box.BuildManagedBase` builds the base alone, reading nothing and writing to the given writer,
because an ACP child and the session daemon reach it too.

Where it runs: an ordinary interactive launch resolves with `resolveLaunchImage()`, which lets
the missing base through, and builds it in `checkCoopBox` after network admission. A filtered launch uses the same image by immutable ID.
On a compatible Docker engine, an ordinary managed build uses the bound setup builder and
records its exact ID under `docker-stock-`. Setup verifies this record and the image before
the normal smoke. A tag or label alone never qualifies an ordinary build. The install RUN
seals the client tree before committing the layer. `COOP_FILTERED_PATH` chooses whether
`coop-entry` and the login profile include the ordinary asdf shims. Fork and ACP launch callers also defer
ordinary-image availability until admission or capture reconstruction. An ordinary merge
or controller-job review gate builds it through `forkctl.Host.EnsureBaseImage` (the CLI's
`ensureManagedBase`; the daemon's build output goes to the controller-readable review log).
Filtered gates defer to their captured image instead. `coop build --egress open` prints
`Image: coop-box:<definition>` when preparing the shared image. `coop update` prepares the
effective project mode: filtered uses the locked client/gateway pair and explicitly records
the derived project build; open/offline refresh the ordinary image. Verified self-update
executes the resolved installed binary before building, retaining cwd/environment/terminal.
`update --check` deliberately needs no Docker and labels filtered readiness as unchecked.

Filtered project readiness is inspected before network qualification or mount scanning.
An eligible native host TUI can confirm one private saved build context before continuing.
The prompt displays that snapshot's Dockerfile, not the mutable checkout. The fixed local
daemon and default Buildx builder are used for setup, build and re-admission. Final launch
still proves current inputs, immutable image derivation and pinned client bytes; later edits
cannot inherit the decision. See [[restricted-project-builds-are-explicit]].
Saved review contexts live in owner-private leased bundles, never agent mounts. Host and Docker
client hold the same flock; later preparation reaps only independently unlocked bundles after
checking their inodes. Closing the host lease never unlocks a surviving client's copy.

A controller job's turns and reviews never resolve a project image. A worker stages every job source in a
folder named `repository`, so `ImageForRepo` there names one `coop-repository` tag for every
repository, and nothing on a worker may build repository instructions. Under
`COOP_CONTROLLER_JOB`, `resolveLaunchImage` picks `box.SharedImage` (the operator's `COOP_IMAGE`,
else the worker's base) without parsing the job's project file: `project.Parse` rejects unknown
keys, so a file written for a newer co:op would refuse every job on an older worker. A filtered
job runs the locked client image (`filteredProjectImage` returns nothing for a job). The session
review gate uses
`forkctl.ReviewControllerJob`: it selects the worker image, runs with `ControllerJob`, and reopens
the session's saved filtered capture instead of consulting repository box policy or Dockerfile.
`coop eval` selects the same shared-image family for its trials; invoking it from a checkout with
its own Dockerfile never changes the trial image.

Still shared across co:op versions for one user: a project image (`coop-<repo>`, from `.agent/Dockerfile`;
on native Linux with a non-default UID/GID it has a user suffix) keeps one name per user, so two
versions still take turns on it, and a project box built on an older base keeps those clients until
`coop build` — `checkCoopBox` never replaces a project's image. A superseded base, including a retired `coop-clients` tag, is reclaimed
(`reclaim.go`), but only after 14 days with no recorded use and no container referencing it. A
project's own derived image is reclaimed by the same rule, with one extra proof: that repository is
the PROJECT's name, so only images carrying the `coop.derived=<project>` label the build applies are
candidates — an image an operator built into the same name is never one, and neither is one co:op
built before it started marking them (remove those by hand). Note WHAT supersedes one:
`filteredProjectTag` hashes the LOCKED CLIENT IMAGE, not the Dockerfile, so editing
`.agent/Dockerfile` rewrites the same tag (the old image goes untagged; see the next paragraph);
a tagged predecessor appears when the client image changes — a co:op upgrade, or `coop net setup`
again.

**Same-tag rebuilds** leave the image they replaced untagged, out of the 14-day rule's sight:
`coop update`'s fresh base, an edited project Dockerfile under its derived tag, a `coop net setup`
after Docker pruned its build cache (a 3.46 GB untagged `coop-clients` image sat on one Mac for a
week). So non-Docker base and derived builds first read the ID their tag names, only where co:op's
ownership is proven: a managed base tag (`IsManagedBase`), a derived image carrying
`coop.derived=<project>`, an open-mode `coop-<repo>` image carrying `coop.derived=coop-<repo>`
(`ownedImageID`; open builds carry that label since 2026-12-14, so an earlier one is never weighed).
After the build, `removeReplacedImages` removes that ID once the rebuild
really untagged it (`ImageUntagged`: a cache hit keeps the tag, and an image someone tagged since
is theirs) and no container, running or stopped, was created from it. Docker base builds and network setup never remove
their predecessor IDs: a capture made before the setup (a running loop, an ACP or remote session)
runs that pair BY ID for as long as it lives, so an untagged network image stays until
`docker image prune`. An image still in use at build time is kept for good too: nothing records its
ID afterwards.

**Leftover image proofs** hold images too. A proof reads pinned files out of a created, never
started `coop-image-proof-*` container (label `coop.image.proof=<image>`) and removes it in a defer
that shares the proof's context, so an interrupted proof leaves it behind. `createImageProofContainer`
first prunes proof containers older than an hour (`runtime.Docker.PruneContainers`, the daemon's own
`container prune` with label and `until` filters, which never touches a running container); a prune
that fails is ignored, and the next proof asks again.

A use record is per *user* (`~/.local/state/coop/image-use/`, `Config.LocalHome`), while the images are
per *daemon*. On the
usual one-user host that is the same thing; where two users share one Docker, each sees only its own
records, so A's build can reclaim an image B still runs weekly (B's next launch rebuilds the managed
base; a filtered project image requires an explicit rebuild). What
stops that being routine: nothing without a record is ever removed on sight (first sight SEEDS the
record, so the 14 days start then), and an image any container still references — running or
stopped, whoever owns it — is kept.

**The daily pass** (`cli.reapTemp`) runs what no build reaches. `coop-filesystem` is a reclaim
family, but a launch builds that image inside its filesystem admission, which runs no reclaim, so
the pass runs `ReclaimFilesystemImages`; a launch with filesystem protection records the image's use
(`markLaunchImages` in run.go). It then drops image-use, image-meta and image-inputs records whose
image the runtime no longer lists (`DropImageRecordsWithoutImages`; 228 of 234 use marks on one Mac
named gone images, since only co:op's own reclaim removed a mark). A record is bookkeeping: one
dropped for an image another daemon holds only restarts that image's 14 days, because a missing
record is seeded, never read as disuse. A runtime that cannot list drops nothing.

Every project build (`buildStagedProjectOnBase` and the open build) also labels its image
`coop.checkout=<canonical checkout>`. Once a checkout has been missing for 30 days the pass removes
its images (`ReapGoneCheckouts`, gone_checkouts.go), but only when every tag is one co:op gives that
checkout: its `<project>-filtered:<16 hex>` tags, or its `coop-<folder>:latest` name while no
checkout that is still there builds under the same folder name. A container created from it keeps it.

Apple Container 1.8 shares a builder across projects. Its
[startup check](https://github.com/apple/container/blob/1.8.0/Sources/ContainerBuild/Builder%2BStart.swift)
replaces the builder if even the presence of `NO_COLOR` or the value of
`BUILDKIT_COLORS` changes. That closes the stream of an unrelated build.
`Runtime.commandEnv` omits both variables only for Apple builds. The parent
still controls the displayed colors through `buildOutput`. Other programs
can still replace the builder by changing its configuration.

## Changelog

- 2026-12-29 — Tested progress with a helper descriptor still open. Redirected progress reads bounded sections of an unlinked file while the build runs. It never waits for EOF from a helper. Checked the base image search path during a derived build.
- 2026-12-29 — Verified shared base construction, profile selection, private proof and legacy tag cleanup.

- 2026-12-26 — Keep the desktop and terminal on the same Apple builder settings.
- 2026-12-24 — Include the module helper script in both managed image definitions.
- 2026-12-14 — project images carry their checkout, and the daily pass removes a gone checkout's
  (task 2026-12-14-remove-docker-volumes-images-and-per-run-service).
- 2026-12-14 — the filesystem helper family, the open-mode rebuild's replaced image and the daily
  drop of image records whose image is gone (task 2026-12-14-reclaim-the-image-network-helper-and-image-recor);
  checked reclaim.go, image.go, run.go, tempreap.go.
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K1-5; checked with grep).
- 2026-11-10 — rechecked definition inputs after shared supervisor/asdf helper builds and the
  verified npm replacement; removed obsolete native-asdf pin and single-stage descriptions.
- 2026-10-17 — identifier check: `box.JobImage` is `box.SharedImage` since f90505e4, and the
  launch-recording helper was always the unexported `markImageUsed` (internal/box/reclaim.go), never
  `MarkImageUsed`.
- 2026-10-17 — readonly and bare jobs are refused now, so `restrictedImage` and its image rule are gone.
- 2026-10-16 — a same-tag rebuild of the managed base or a derived image removes the image it
  untagged when no container uses it right after the build (network setup never does: earlier
  captures run its pair by ID), and a new image proof first prunes proof containers over an hour
  old; verified against `reclaim.go`, `image.go`, `derived_image.go` and `network_setup.go`.
- 2026-10-16 — the Go tools stage (Staticcheck, govulncheck, jv) left both images, and with it the
  `GO_IMAGE` build argument; re-verified what moves the tag against `image.go`, `locked_image.go`
  and `verifyNetworkCandidate`.
- 2026-10-15 — asdf's tarball is now checked against a pinned per-architecture digest. Recorded
  what moves the base tag and the filtered client definition, verified against `baseDefHash`,
  `lockedImageDefinition` and `verifyNetworkCandidate`.
- 2026-10-11 — reverified update/admission/derived-image sources. Documented effective-mode
  preparation, installed-executable handoff, early readiness and one-snapshot confirmation.
- 2026-09-30 — rechecked eval and controller image selection after the empty-repository eval
  lookup selected the caller's project tag. `SharedImage` now names the common override-or-base
  choice; a checkout's Dockerfile does not affect eval trials or controller jobs.
- 2026-09-30 — reverified the dedicated controller review path and its saved-mode tests. Replaced
  the stale ordinary `JobGate` claim; review build output now enters the review log. The open and
  offline gate cases share one config without mutation, and filtered review reopens the job snapshot.
- 2026-09-28 — Ryker's worker failed every emisar/ryker turn on the never-built
  `coop-repository` tag: controller jobs now run the worker's base (`box.JobImage`, renamed
  `box.SharedImage` on 2026-09-30) for turns and
  the session review gate. Corrected the stale `resolveLaunchImage(true)` reference.
- 2026-09-25 — rechecked image tagging against UID-aware base and locked-image builds and
  per-identity cache volumes for native Linux users.
- 2026-09-22 — filtered launches no longer require the unused ordinary project tag; only an
  explicit host build constructs the filtered project image.
- 2026-09-20 — a project's own derived images join the reclaim, recognized by the `coop.derived`
  label their build now applies (never by the `-filtered` name alone).
- 2026-09-20 — a build reclaims its family's superseded images (`box/reclaim.go`): 14 days without a
  recorded use and no container referencing it. Every launch records its image (`markImageUsed`,
  through `markLaunchImages`), which is what keeps a second installed co:op's base alive; `:latest`,
  an operator's own image and any non-definition tag are never candidates.
- 2026-09-19 — created with the per-definition base tag.
