---
name: repository-source-copies
description: skills and fallback copies retain rooted content authority and validate links only after relocation; a lead's own agents are copied without following any link
subsystem: box
sources: [internal/runfiles/drafts.go, internal/box/filtered_cleanup.go, internal/box/reap.go, internal/networkstate/artifact.go, internal/box/native_roles.go, internal/box/native_conversations.go, internal/box/native_editable.go, internal/box/sourcecopies.go, internal/box/run.go, internal/box/services.go, internal/shadowpath/shadowpath.go, internal/safefile/safefile.go, internal/box/mounts_test.go]
updated: 2026-12-29
---

Skills and adapter fallback settings/hooks become writable provider-home copies. The source is
not trusted host authority: `repositorySources` pins a raw repository directory handle and uses
descriptor-relative no-follow opens for every copied byte. A fixed-source final symlink may point
to another path inside the same pinned repository; outward links and symlinked intermediate
components fail. Alias and target visibility policies are both applied before copying bytes.

`safefile` uses raw nonblocking/no-follow opens rather than `Root.FS()`/`CopyFS`; those helpers can
follow a swapped final link or hang on a FIFO. Settings are regular, bounded to 1 MiB, and copied
with mode 0600. `shadowpath.Snapshot` captures the policy in each actual pinned directory as it
walks, so swapping a child by pathname cannot pair one child's bytes with another's `.coopignore`.
Trees preserve safe internal symlinks; absolute internal links relocate to relative links. Every
link in the completed copy must still resolve inside it before exposure. The aggregate policy and
copy budgets bound untrusted trees.

Queue snapshots count `99_done/<task>` directories and their regular task
notes separately from live entries. The archive allowance bounds empty
files and folders too. All file contents share the original byte limit.
Links, nested paths and review evidence use the normal entry allowance.
Only queue snapshots select this behavior. Refresh copies live notes only.

Temporary copies use canonical paths outside the repository, credential configuration, exact ACP
transcript roots and companion mounts. Where they are made depends on the run: an ordinary run uses
the stable protected LocalHome runfiles parent, and a filtered run uses its execution's artifact directory,
because a filtered launch accepts only mounts that are canonical descendants of that directory and
exact-owned cleanup removes it. Either way the copy goes through `composedCopyDir` into
`compositionArtifactOps.parent`, every copy gets the exposed-roots check, and an empty parent is
refused (`privateTempDirUnder`), never read as TMPDIR or the working directory. Inode ancestry handles case aliases; exact transcript roots
also cover supported external ACP links. Service callers pass the same configuration roots through
snapshot and override creation; daemon teardown also excludes its projected session state.
Cleanup retains a separate local list: returning nil named result slices
before deferred cleanup would otherwise forget copies prepared before a later artifact failed.

`runWithCompositionArtifacts` prepares a parent before any copy, and `composedCopyDir` refuses an
empty one. It used to fall back to TMPDIR, where the temp sweep never removes a `coop-skills-*` or
`coop-home-*` folder, because neither prefix is in `tempPrefixes`. The refusal is the guard, not
just the missing fallback: `privateTempDirUnder("")` would allocate in the working directory. Eleven
of the fourteen test callers pass `copyParent(t)`, a fresh folder that fails the test if anything is
still in it after the test's own cleanup — the only check that catches a skills copy the helper
leaves behind on refusal or does not report. The other three pass their own: an empty parent and
the repository (`TestRepositoryCopiesRequirePrivateDestinations`), an exposed root
(`TestPrivateCopiesAndComposeRejectExposedRoots`) or a folder checked for leftovers
(`TestRepositoryCopiesCleanEarlierFallbackOnLaterFailure`).

Approved personal roles, skills, rules, commands, hooks and provider settings live beside a provider's mounted home. The owner record, generation and
account or editor scope select one approved snapshot. A writable launch copy produces a
separate draft on exit. Presets include the approved files in a read-only directory with
generated names winning. The `host_files` panel answers one group at a time. A personal file digest
binds even refused entries because an answer also retires them. Under home custody the host
recomputes the review and atomically saves the answer before retiring the draft. The last
draft marker covers an interrupted rename. An ordinary project-file answer never publishes
a personal file. The originals stay in the old home and remain untrusted until review.

A skill directory is one approval unit. Fingerprint file names, executable flags and
contents together. Refuse the whole skill when any member conflicts or cannot be shown.
Never import a synthesized project copy or Codex's bundled `.system` files as personal
changes. Private writable copies are exact runfile mounts for each selected provider.

Loose definitions may come from a writable home that sees only a subset of its own files.
Each
directory below the home is opened with `openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK)`, each listed
regular file with `openat(O_NOFOLLOW|O_NONBLOCK)`, and fstat must say regular and at most 1 MiB
before a byte is read. `os.Root` offers no no-follow open: `Root.OpenFile` follows a final link that
stays in the root despite its own O_NOFOLLOW, and `Root.OpenRoot` opens the last component without
O_DIRECTORY or O_NONBLOCK, so a FIFO there blocks the launch. `os.NewFile` puts an O_NONBLOCK fd in
Go's poller on every platform, so a read from a FIFO a writer holds open parks on Linux and darwin
alike — and on darwin never wakes, even after the writer leaves (golang/go#24164); a writer-less FIFO
reads EOF, so a reproduction must hold the writer open. (`os.OpenFile` is different: on darwin it
keeps FIFOs out of the poller, so the same read fails with EAGAIN there and hangs only on Linux.) A
hard link to a covered file is no way around this: the box has no path to the covered inode.

Pinned roots are not immutable snapshots of in-repository contents. Project artifacts still win
independently, inactive providers do not read their fallbacks, and the legacy shared Claude source
still requires a real directory rather than a symlink.

Synthesized home fallbacks are intentionally writable PRIVATE copies (`synthHomeFallbackMounts`
and `assembleOptions`), not read-only binds to committed sources or credentials. Cleanup tests
must parse their actual writable mount shape, count the selected provider's targets, and Lstat
each temporary source after Run. Making those copies read-only changes native CLI behavior;
it is not an assertion repair. Instruction and MCP mounts have separate read-only contracts.

Each writable personal copy carries a host-created `-draft-` name.
The temporary source list still authorizes the mount, but its cleanup skips that copy.
A filtered launch waits for the workload, guard and controller to leave before saving.
An ordinary launch waits for filesystem retirement. If the owner disappeared, the
ordinary run sweep or filtered artifact cleanup moves remaining drafts as opaque trees
to private `personal-recovery-*` folders under the same state root. The new folder
receives no approval. It can include links or incomplete files. Only the host can name
an immediate child of a run folder or its filtered `files` folder.

Antigravity keeps its index under the same host path. Its SQLite sidecars must stay in
one writable directory across overlapping launches. Only the guest gets generated links
to the index and the conversation, annotation and brain directories. Read-only mounts
hide the original cache, existing sign-in and prior settings at that second location.
A private cache starts with the current workspace’s last conversation. On exit a short
home lock protects the merge of that entry. A stale writer yields to a changed hint.
An unreadable list stays on disk and the summary database remains available.

## Changelog
- 2026-12-29 — Checked the read-only snapshot against 3,930 archived tasks and
  verified that oversized live output still stops the copy.
- 2026-12-23 — Separated Antigravity preferences and first-run answers from conversation storage. Retained independent approval for its MCP inputs.

- 2026-12-23 — Claude settings and plugin manifests bind to separate approval records. Recheck the complete plugin tree before each launch. See claude-first-run-answers.
- 2026-12-23 — Keep Claude personal hooks together for review. An existing project hooks mount takes precedence and stays outside the personal draft.
- 2026-12-23 — Review the Antigravity config directory as one group. Omit the nested agents mount and generated MCP file before scanning for edits. Changed private files stay outside mounted folders.
- 2026-12-23 — give Grok a writable private root with a nested sessions bind. Save only native settings and keep unexpected sign-ins for private recovery.
- 2026-12-23 — keep Codex settings proposals in the provider home and selected bytes in host custody. See the MCP projection card.
- 2026-12-23 — Added adapter-declared home rules and commands to the same review and recovery as roles. Keep new folder kinds in sync with runfiles.RescueDrafts and both provider fixture checks.

- 2026-12-23 — recover interrupted edits at cleanup and delay saves until the writer stops.

- 2026-12-23 — include personal skills and their executable scripts in provider file review.

- 2026-12-23 — isolate personal role copies, legacy review, acceptance and interrupted retirement.
- 2026-10-17 — the TMPDIR fallback is gone: `composedCopyDir` refuses an empty parent, every test
  caller passes one, and `pinTemp` is deleted. Mutation-checked through `go test -overlay`:
  pinTemp's leftover check alone caught a refused skills copy left behind and an unreported copy,
  so it moved to the parent (`copyParent`); restoring the fallback or deleting the refusal fails
  `TestRepositoryCopiesRequirePrivateDestinations`.
- 2026-10-17 — the empty parent is test-only and falls back to TMPDIR, where the sweep removes no
  `coop-skills-*` or `coop-home-*` folder; 11 of the 14 test callers now pin TMPDIR with `pinTemp`
  and the other three set it themselves. Before 5bd92778 one dropped its copy list and left 168
  `coop-skills-*` folders in one Mac's real TMPDIR. Verified against `runWithCompositionArtifacts`
  (parent prepared before `synthSkillsMounts`) and `tempPrefixes` (neither prefix listed).
- 2026-10-14 — verified private writable fallback mounts against current source; repaired exact
  provider/count/temporary-source cleanup assertions without adopting a stale read-only assumption.
- 2026-09-23 — re-verified the raw no-follow source read, alias/target visibility union,
  descendant policy capture, bounded copy, and stable runfiles placement; corrected stale
  root/temporary-directory claims after the filesystem authority repair.
- 2026-09-19 — a lead's own agent definitions are copied into the preset box's generated agents
  directory by fd-relative, no-follow opens; recorded the two os.Root traps and the FIFO read that
  parks a launch when a box swaps one in.
- 2026-09-18 — copies follow the composition parent: a filtered run makes them under its artifact
  directory. They had gone to the system temp dir, so every filtered launch in a repository with
  shared skills or a home fallback was refused as an unowned mount, for every agent.

- 2026-09-05 — regression-first source containment, safe/case-alias link relocation, FIFO/bounds,
  exposed-root and partial cleanup tests; verified Go 1.26 CopyFS rather than assuming no-follow behavior.
