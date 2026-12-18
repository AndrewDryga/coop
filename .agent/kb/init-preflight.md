---
name: init-preflight
description: init resolves stack prerequisites and renders the Dockerfile before any scaffold or hook mutation; its in-place edits (Compose, project.yaml, .gitignore) refuse links and files hidden from the box, new files and agent links are created, checked and removed through one parent handle, and what it prints from the repository goes through ui.SafeInline
subsystem: scaffold
sources: [internal/scaffold/scaffold.go, internal/scaffold/compose_add.go, internal/scaffold/projectfile.go, internal/scaffold/gates.go, internal/scaffold/docker.go, internal/shadowpath/shadowpath.go, internal/cli/init_cmd.go, internal/cli/init_test.go, internal/cli/net_cmd.go, internal/cli/cli.go, internal/cli/report.go, internal/agent/antigravity.go]
updated: 2026-12-18
---

# Stack validation precedes scaffold writes

`scaffold.Init` resolves its stack, verifies the explicit asdf prerequisite and renders any
Dockerfile before creating directories, writing instructions/configuration, or configuring Git
hooks. Invalid stacks fail even when `.tool-versions` exists; explicit asdf still requires that
file on re-init, including when a customized Dockerfile already exists.

The existing create-only write path owns the Dockerfile and its auto-detection announcement.
Unknown tools are accepted. `.tool-versions` is read without waiting on a FIFO, as a regular file
of at most 1 MiB that may be a link inside the project; one coop cannot read that way stops init as
"Could not read .tool-versions", with or without --stack. The CLI calls Compose and global MCP
scaffolding only after Init succeeds. First-run prompts remain CLI-owned and precede Init; this
preflight does not introduce a second CLI validation implementation.

Without a terminal the CLI refuses two runs before anything is written: a bare `--services`
chooser nobody can answer (exit 2, as on an initialized project), and a folder outside Git
(`forkspace.RepositoryRoot`, exit 1), since nothing init sets up can run there and nobody can be
asked whether to create the repository. At a terminal Git is offered on every run while
`forkspace.RepositoryRoot` finds no repository, even where an earlier run left files; a folder
inside a repository, such as a subfolder an override names, is never offered a nested one. Any answer
but yes returns that same refusal (`notAGitRepository`) before another question or a write, so
init never finishes outside Git and its result has no Git job.

Additive `init --services` edits (the Compose file, then the service rules a filtered project.yaml
asks for, `AddServiceRules`), subproject registration in project.yaml and co:op's stanzas in the
root `.gitignore` share one reader and one staged replacement (temporary file, then rename). The
reader opens the file's directory once as an `os.Root` handle, and the read, the temporary file and
the rename all go through it: a parent a box swaps for a link mid-edit cannot carry content read in
one directory, say one `.coopignore` hides from the box, into another the box can read. os.Root
follows a link that stays inside it even with `O_NOFOLLOW`, so the reader also compares the opened
file with the named entry. Leaf symlinks (in-repo ones included) and nonregular files, FIFOs
included, are refused as "<file> must be a regular file"; that refusal matches `ErrNotRegular`, so
`coop init` says to fix the path, not its permissions. An outside parent or a lexical escape is
refused with its own error. Parent aliases that resolve inside the repository work. Because the
edit is renamed into place, a `.gitignore` a box swaps for a link between the read and the write is
replaced, never written through, so the box's bytes cannot reach a host file such as `~/.zshrc`.
Staged edits retain permissions independently of umask and preserve the original on write failure.
No edit re-checks for a concurrent edit before the rename (a same-user host editor is outside the
threat model, audit decision 3.5), so the last writer wins. A Compose file or `.gitignore` that
appears between the read and the exclusive create is reported as existing, never overwritten.

The reader also refuses a file the box cannot see, before reading or writing a byte: the temporary
copy and the renamed result land where the box may look, and a box can write `box.compose` or link
`.agent` into a hidden folder. It judges the path the box's mounts walk, with the box's rules
(`shadowpath`). Links in the file's directory are resolved first; the directory is then opened one
real directory at a time (`openRealDir`: Lstat must find a real directory and the directory opened
must be that one; os.Root follows a link that stays inside the repository, so a link swapped in
after the Lstat is refused only when it leads to another directory, and one leading back to the
same directory still reads the directory that was judged; each is opened with `openDir`, below, so
a FIFO swapped in after the Lstat fails at once with ENOTDIR); every name judged is the one the
volume stores (`storedName`), since a case-insensitive Mac volume opens `config/prod.yml` as
`CONFIG/prod.yml` while `.coopignore` rules match case-sensitively. Each directory's `.coopignore`
is read through the handle the edit holds (`heldPolicy`: `shadowpath.OpenTree`, then
`Snapshot.Extend`, judged by `Snapshot.Shadowed`), never by path: a box that swaps a held directory
for one without rules would otherwise pair the real file's bytes with the newcomer's empty rules.
That reader accepts only a regular `.coopignore` of at most 1 MiB that coop can read. Any other (a
link, a folder, a FIFO, one without read permission or one over 1 MiB) stops the edit as
`shadowpath.UnreadableCoopignore`, which names that `.coopignore` repository-relative (`.coopignore`
at the root) and why; `coop init` reports it as "Could not read <that file>" with its own fix line.
The box's visibility rules (`NewDecider`) refuse the same file the same way, so a launch, a review
scan and `coop secrets find` stop on it too ([[secret-shadow-walk]]).

The refusal is `HiddenFile`; it names the file, plus the hidden path a link or another spelling
leads to. `coop init` says to stop hiding the file in `.coopignore`, or to fix the path when a link
leads there, and `coop init --services` to point `box.compose` at a file the box can see.
`coop init` checks `.gitignore` before it writes anything (`CheckGitignore`), so a hidden or linked
one leaves the repository unchanged; registration edits `.agent/project.yaml` last, so a refusal
there keeps the files already written. The refusal holds even when no edit is needed, so a
`.coopignore` that hides `.gitignore`, or a root `.coopignore` coop cannot read, stops every
`coop init`. A file whose directory does not exist yet is created unjudged: it holds only co:op's
own lines. Paths are judged as they are when init runs, while the box's decoys were placed at
launch.

New files take the same discipline in `writeNewRepoFile`: it opens the file's parent once as an
`os.Root` handle, creates the file there with `O_EXCL`, and after a failed write checks and removes
it by name through that handle. An `os.Root` call on a nested path walks every parent again, so a
check and a removal by that path are two walks: a box that fails the write (say by filling the
disk) and swaps a parent for a link between them could have the removal take a same-named file the
link reaches, such as one `.coopignore` hides. The parent is opened with `openDir`, as `<dir>/.`:
os.Root opens the last component of a path without `O_DIRECTORY`, so opening the folder itself
blocked init on a FIFO a box swapped in after `MkdirAll`, while `<dir>/.` makes every folder on the
way a directory open and still follows in-repo parent links. The in-place reader above opens each
of its folders through the same `openDir`, which never creates one. A handle reports a bare name
when a create fails and spells its open files `<dir>/./<name>`, so `repoPath` puts the path
`coop init` prints back on those errors, the reader's and its staged copy's included.

Agent links use the same helper. `linkIfAbsent` (CLAUDE.md to AGENTS.md) and
`linkSkillsIfAbsent` (each selected agent's `skills` to the shared source) replace a link, never a
file or folder, and open the link's folder with `openRepoParent`, the helper `writeNewRepoFile`
uses, then check, remove and create the link by name through that one handle, so a folder swapped
for a link after the check cannot redirect the removal.
`linkSkillsIfAbsent` still follows an existing link by path to keep one that leads to a folder,
since that folder may be outside the repository; a swap there only changes whether the link stays.
The handle reports a failed link by its bare name, so the link is returned as a `create`
`*fs.PathError` on its path and init prints "Could not create .claude/skills: …" as for a file.

The two read-only walks, `DetectSubprojects` and `detectDocker` (the pointer to the project's own
Dockerfile and Compose file), list a folder and then open each folder in it from its parent with
`safefile.OpenDir`, which follows no link and never waits on a FIFO. A folder swapped after the
listing stops the subproject walk with an error naming it, because the walk decides which queues
get registered; Docker detection skips it, because it only names a file for init to point at. Both
call the `afterListed` test seam after each listing. `os.ReadDir`, and so `filepath.WalkDir`,
already opens each folder with `O_DIRECTORY` and fails at once on a FIFO, but it follows a link
swapped in for a folder. `(*os.File).ReadDir`, unlike `os.ReadDir`, returns entries in the order
the volume keeps them, which on APFS is not name order, so `detectDocker` sorts them: init points
at the first file found.

Init prints text a box chose through `ui.SafeInline`, so a name holding an escape sequence or a
newline shows as `\u001B…` and cannot repaint the terminal: member folders (registered or left to
register by hand), the project's own Dockerfile and Compose paths (`detectDocker` takes any
`Dockerfile.*` in the root or a first-level folder), `box.dockerfile` and `box.compose` from
project.yaml, the hooks notice's `core.hooksPath` (`.git` is read-write in a box), the reasons of
setup and `--services` failures, and the network-access warning (`netPendingNotice`; yaml.v3
errors quote project.yaml and Compose keys and values). co:op's fixed file names, its closed lists (agents,
languages, services), the project folder's own path and the person's arguments print as they are.
yaml.v3 lists one problem a line, so the network-access warning prints each `TypeError` entry on a
line of its own, escaped by itself: an honest typo still reads as two lines, and a newline inside a
key cannot start a line. An unreadable `.coopignore` is drawn by `reportUnreadableCoopignore`, which
escapes its path too. The dispatcher's fallback error line (`reportExit`, and `Main` for a
`coop.conf` that does not load) escapes through `safeErrorText`: each line and tab-separated cell by
itself, so an error's own line breaks stay, and first, whole, the text an error quotes as written —
yaml's `TypeError` entries and the paths of `fs.PathError` and `os.LinkError` — so a newline a box
put in a key or a file name stays on its line.

## Changelog
- 2026-12-12 — `COOP_REPO` retired; reworded the nested-folder example (task 2026-10-17-decide-how-coop-treats-a-coop-repo-whose-parent).
- 2026-12-05 — `coop init` no longer links GEMINI.md: Antigravity reads AGENTS.md itself
  (`antigravityAgent.InstructionFile`).
- 2026-11-29 — the command is `coop secrets find` now; `coop check-secrets` is gone (task
  2026-11-29-rename-coop-check-secrets-to-coop-secrets-find).
- 2026-11-17 — added the files where the card's named symbols live to sources (audit K3-7; checked with grep).
- 2026-11-06 — declining the Git question at a terminal now stops init with the no-terminal
  refusal and writes nothing (it used to ask the other questions, write the whole project into
  the plain folder and end with a "Finish setup: git init" job, now removed). The offer follows
  `forkspace.RepositoryRoot` instead of a first-run-only `.git` check, so a rerun in a folder an
  earlier run filled is asked again. Pinned by TestApprovedInitGitDeclined (13c),
  TestAskGitInit, TestInitAsksForGitAgainInAFolderAnEarlierRunFilled and
  TestInitOffersNoGitInsideARepository (task 2026-11-06-stop-coop-init-from-writing-files-after-the-pers).
- 2026-11-04 — `coop approve` adds rules through the same edit (`AddApprovedServiceRules`), for a service of any
  name and ports, and a file with no list and no commented example now gets a new `egress_rules:` under its `box:`,
  or a new `box:` at the end. An edited example, a flow-style box or list, and any result that does not read back
  still return Unplaced (task 2026-11-04-let-coop-approve-add-the-service-rules-a-project).
- 2026-11-03 — outside Git and without a terminal, init refuses before writing (it used to create
  the project and report success), and a bare `--services` there is refused instead of read as
  "none"; at a terminal the fresh-project chooser now opens. Pinned by
  TestApprovedInitWithoutATerminal (13d), TestInitServicesSpellingsWithoutTerminal and
  TestInitBareServicesOpensTheChooser (task 2026-11-03-diagnose-folders-that-are-not-git-repositories-c).
- 2026-11-03 — `coop init --services` on a filtered project also asks for each catalog service's
  `to: {service: …}` rule in project.yaml (`AddServiceRules`, the same reader and staged rename):
  it fills the template's untouched commented example or joins a real `egress_rules` list, and
  returns the rules unplaced, file untouched, for any other layout or a result that does not read
  back with exactly those rules added. Pinned by TestAddServiceRules* and the leaf-link and
  hidden-file tables (task 2026-11-03-make-coop-init-services-work-with-the-default-fi).
- 2026-10-17 — the fallback error line now escapes (`safeErrorText` in internal/cli/cli.go); was
  "not escaped (queued)".
- 2026-10-17 — the second-review entry's `MaxCoopIgnoreBytes` is now the unexported `ignoreLimit`
  (internal/shadowpath/shadowpath.go); noted where the entry names it.
- 2026-10-17 — `detectDocker` walked with `filepath.WalkDir`, which opens each folder by path
  and follows a link a box swaps in after the listing, so init's pointer could name a Dockerfile
  from a folder outside the project. It now opens each first-level folder from the root with
  `safefile.OpenDir`, skips one swapped after the listing, and sorts entries to keep WalkDir's
  name order. A FIFO swap never froze it: a probe and the old WalkDir with the seam both got
  ENOTDIR at once. Pinned by TestDetectDockerSkipsAFolderSwappedAfterItsListing (its link case
  fails on the old WalkDir; its FIFO case hits the 60 s deadline when the open is a plain
  `os.Open`) and TestDetectDockerFindsInNameOrder (fails without the sort; TestDetectDocker sorts
  before comparing, so it cannot catch an order change).
- 2026-10-17 — escaped what init prints from the repository (task
  2026-10-17-escape-the-subproject-names-coop-init-prints): member names, Docker setup paths,
  `box.dockerfile`, `box.compose` in `--services`, the hooks notice and the network-access warning.
  TestInitEscapesNamesABoxChose plants an ESC sequence and a newline in each; all thirteen cases
  fail with the sites unescaped (negative control, 2026-10-17).
- 2026-10-17 — the decider refuses an unreadable `.coopignore` too, so the in-place reader's
  refusal and the box's visibility rules agree; both report `shadowpath.UnreadableCoopignore`
  (task 2026-10-17-refuse-a-coopignore-the-secret-decider-cannot-re).
- 2026-10-17 — the remaining reads went the same way. `.tool-versions` (toolVersions, CheckStack,
  DetectStacks) and the Compose service list (`ComposeServiceNames`, now repo + path) read through
  `readRegular`: no FIFO wait, a regular file of at most 1 MiB, and a link only if it stays in the
  project (os.Root refuses one that leads out), since these only read. The stock
  prepare-commit-msg comparison (`isStockPrepareHook`) uses the edits' stricter `openRegular` (no
  link at all) and reads no further than the stock hook. DetectSubprojects opens each folder from
  its parent with `safefile.OpenDir`, stops with "the folder X changed while coop was opening it"
  on a swap, and goes no deeper than `maxWalkPath` (1024 bytes, macOS's PATH_MAX), so a box cannot
  make it hold a folder open per level of an endless chain. An unreadable .tool-versions is
  `ToolVersionsUnreadable`, which coop init reports as "Could not read .tool-versions" with or
  without --stack. `openRealDir` says "X is not a folder" for a FIFO that was always there; errors
  name the step once ("open .tool-versions: permission denied", `pathCause`). Setup failures escape
  folder names (`ui.SafeInline`). TestReadsRefuseAFIFODeviceOrLinkOutAtOnce hangs to its deadline
  with the old blocking `.tool-versions` read; TestDetectSubprojectsStopsAtTheLongestPath registers
  a 1205-byte member without the bound (negative controls, 2026-10-17).
- 2026-10-17 — the in-place reader opened each folder by name after `openRealDir`'s Lstat, so a
  FIFO a box swapped in between them froze `coop init --services` and registration (a FIFO already
  in place was refused by that Lstat). It now opens them with `openDir`, split out of
  `openRepoParent` without its folder creation, so the swap fails at once with ENOTDIR; its read and
  staged-copy errors name the repo path, not `<repo>/./.agent/./…`. Pinned by
  TestInPlaceEditsFailFastOnAFIFOFolder (with the old open it hung in `openRealDir` 3 of 3 bounded
  runs and missed its 60 s deadline) and TestInPlaceEditErrorsNameTheRepoPath (fails without
  `repoPath`).
- 2026-10-17 — agent links went by absolute path, so a box that swapped `.claude` for a link
  between the check and the removal could have the host delete a `skills` entry wherever the link
  pointed; they now go through one parent handle.
- 2026-10-16 — agent links moved onto the parent handle: `linkIfAbsent` checks, removes and
  creates through `openRepoParent` (shared with writeNewRepoFile) instead of by absolute path, and
  a failed link names its path. Pinned by TestLinkIfAbsentIgnoresSwappedParent (a swap to an
  in-repo folder and to one outside; both fail on the old by-path calls and on a by-path removal
  alone) and TestLinkIfAbsentErrorsNameTheLink (fails on the handle's bare-name error).
- 2026-10-17 — second review (same task). Any `.coopignore` the snapshot reader refuses now stops
  the edit as `UnreadableCoopignore`, naming that `.coopignore` and why, instead of a bare read
  error blamed on the edited file ("Fix .agent/compose.yml"); `coop init` gives it its own headline
  and fix (`reportUnreadableCoopignore`). `shadowpath` exported `MaxCoopIgnoreBytes` (later the
  unexported `ignoreLimit`) and its read error names the `.coopignore` rather than `in ""`. Pinned
  by TestInPlaceEditsRefuseAnUnreadableCoopignore (link, folder, FIFO, over 1 MiB, no read
  permission) and TestInitNamesAnUnreadableCoopignore (the .gitignore check, `--services`,
  registration), both failing with the old pass-through. The `openRealDir` wording now says what
  holds: os.Root follows an in-repository link, and the identity check refuses it unless it leads
  back to the same folder.
- 2026-10-16 — review fixes (same task). The `.coopignore` rules are now read through the
  directories the edit holds (`heldPolicy`), not by path: a reviewer reproduced a box swapping a
  held `config/` for a rule-free one during a slow listing and getting the secret staged in the
  moved folder; TestHiddenCheckReadsRulesFromHeldDirectories fails with the path-based decider.
  `coop init` checks `.gitignore` before writing (`CheckGitignore`); the refusal type is the
  exported `HiddenFile` (no `ErrHidden`), the remedy says to stop hiding a `.coopignore`-hidden file
  (`initFix`, TestInitFixMatchesTheRefusal), and registration names `.agent/project.yaml`
  repo-relative. Added nested `.coopignore` cases; TestInPlaceEditsJudgeStoredNames now runs on
  case-sensitive volumes too, where another spelling makes a new file and the hidden one stays put.
- 2026-10-16 — the reader refuses a file hidden from the box (`ErrHidden`), judged by
  `shadowpath.NewDecider` on the stored names of its real path, before reading or writing (task
  2026-10-16-coop-init-never-writes-a-temp-file-beside-a-path; a box could point `box.compose` at
  `config/database.yml` and read the temporary copy). Parent aliases now resolve with EvalSymlinks
  and open link-free, so ones that resolve inside the repository work even when absolute. Pinned by
  TestInPlaceEditsRefuseHiddenFiles (fails with the check off; its two link cases fail when the
  given path is judged), TestInPlaceEditsJudgeStoredNames (fails when the given spelling is judged;
  skips where case matters), TestOpenRealDirRefusesALink, and in the CLI by
  TestInitServicesRefusesHiddenCompose and TestInitRefusesAHiddenGitignore.
- 2026-10-16 — the create-only path keeps one parent handle, opened as `<dir>/.` so a FIFO parent
  fails at once, and removes a partial file by name through it, no longer by checking and removing
  the repo path (two walks a swapped parent could split). Pinned by
  TestWriteNewRepoFileCleanupIgnoresSwappedParent (fails on the old cleanup and with a by-path
  removal), TestWriteNewRepoFileFailsFastOnAFIFOParent (hung 6 of 6 runs on a plain
  `OpenRoot(dir)`), TestWriteNewRepoFileFollowsAnInRepoParentLink,
  TestWriteNewRepoFileErrorsNameTheRepoPath and 13w-init-write-failed. Probed the in-place reader:
  `AddComposeServices` blocks in `readProjectFile` on a FIFO at `.agent`; `project.Load` refuses
  that first in the CLI, so there it takes a race.
- 2026-10-16 — `.gitignore` joined the in-place edits. updateGitignore had used os.ReadFile and
  os.WriteFile, which followed a link a box planted (out to a host file such as ~/.zshrc, or to an
  in-repo file `.coopignore` hides); a missing file is now created exclusively. The regular-file
  refusal now matches ErrNotRegular, so init's remedy no longer mentions permissions. Pinned by
  TestUpdateGitignoreRefusesLinks (fails on the old read and write) and
  TestUpdateGitignoreReplacesALinkSwappedInBeforeTheWrite (fails when the edit is written by name
  instead of renamed).
- 2026-10-15 — review: the read now refuses in-repo leaf links (opened file compared with the named
  entry; os.Root had followed them, so a link to a hidden file could be copied into a box-readable
  one), and the read, temporary file and rename share one directory handle. Pinned by
  TestInPlaceEditsRefuseLeafLinks and TestRegisterSubprojectsEditStaysWhereItRead, both of which
  fail with their guard disabled.
- 2026-10-15 — removed the concurrent-edit check: no identity/content re-check before the rename,
  no three-attempt registration retry and no "kept changing" refusal from coop init. Rooted reads,
  FIFO refusal, umask-independent permissions and write-failure preservation are unchanged (the
  identity check at the file itself came back with the review fix above); sources now name
  init_cmd.go, where cmdInit lives.
- 2026-09-13 — verified additive Compose edits against rooted helpers and synthetic
  outside-link/partial-write/intervening-edit/FIFO/umask regressions; no service startup.
- 2026-09-05 — created after reproducing fresh scaffold writes and re-init Git-config rewrites
  before stack rejection; direct and CLI regressions snapshot complete isolated trees and retry.
