package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/secretscan"
	"github.com/AndrewDryga/coop/internal/ui"
)

// maxScanBytes caps the file size `coop secrets find` reads; anything larger is data, not a
// secret in source. Matches the fork-merge policy's blob limit.
const maxScanBytes = 5 << 20

// findSecrets scans for secret-looking content so a committed token is caught before
// the repo is handed to an agent. By default it scans the commit-candidate files (tracked +
// untracked, gitignored excluded) — but a `coop run`/`shell`/`loop` bind-mounts the WHOLE
// working tree, so a gitignored-but-not-shadowed file is still visible to the agent;
// `--include-ignored` scans that full visible tree too. Exits non-zero on any hit, and on a
// scan that could not finish (usable in CI / as a pre-flight check).
func (a *app) findSecrets(args []string) (int, error) {
	includeIgnored := false
	for _, x := range args {
		if x != "--include-ignored" {
			return 2, extraArgErr(x, "coop secrets find", "coop secrets find [--include-ignored]", []string{"--include-ignored"})
		}
		includeIgnored = true
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// The exact invocation the user typed, so the retry advice is a command they can press up
	// and re-run rather than a narrower scan than the one that failed.
	retry := "coop secrets find"
	if includeIgnored {
		retry += " --include-ignored"
	}

	listing := listProject(repo)
	scan, err := scanVisibleTree(listing, includeIgnored)
	// The default scan's blind spot is found before anything is printed: a .coopignore coop cannot
	// read leaves it unknown, and stops the command as it stops the scan.
	var unscanned, unlisted []string
	if err == nil && !includeIgnored {
		unscanned, unlisted, err = unscannedIgnoredFiles(listing)
	}
	if err != nil {
		if refused := reportUnreadableCoopignore(err, retry, ""); refused != nil {
			return 1, refused
		}
		return 1, reported("Could not check project files", pathReason(repo, "read", err),
			"Fix the path or permissions, then run "+retry+" again.")
	}
	// A clean default scan can be false assurance: a box bind-mounts the WHOLE tree, so a
	// gitignored-but-not-shadowed file is still readable by the agent yet skipped here. Name the
	// files --include-ignored would add, so the default's blind spot is visible.
	warnUnscanned := func(said *bool) {
		if n := len(unscanned); n > 0 {
			verb, object := "were", "them"
			if n == 1 {
				verb, object = "was", "it"
			}
			blankBefore(said)
			warnBlock(fmt.Sprintf("%s %s not checked", ui.Count(n, "Git-ignored file"), verb),
				fmt.Sprintf("The box can read %s:\n%s", object, fileList(unscanned)),
				fmt.Sprintf("Check %s with coop secrets find --include-ignored.", object))
		}
		// A folder coop could not open was skipped, not checked: every one is named, since a
		// shortened list would again claim more than the scan saw.
		if n := len(unlisted); n > 0 {
			pronoun := "them"
			if n == 1 {
				pronoun = "it"
			}
			lines := make([]string, n)
			for i, rel := range unlisted {
				lines[i] = "  " + ui.SafeInline(rel)
			}
			blankBefore(said)
			warnBlock(fmt.Sprintf("%s could not be opened", ui.Count(n, "folder")),
				fmt.Sprintf("Files Git does not track in %s were not checked:\n%s", pronoun, strings.Join(lines, "\n")),
				"Fix the folder permissions, then run "+retry+" again.")
		}
	}
	if scan.checked == 0 && len(scan.unreadable) == 0 {
		// Zero findings is not the same answer as zero files: a scan that had nothing to read
		// proves nothing, and saying "no secrets found" here would be false assurance.
		ui.Note("No files to check.")
		said := true
		warnUnscanned(&said) // nothing to commit can still leave ignored files the box reads
		if includeIgnored {
			reportHostChanges(repo, listing, &said)
		}
		return 0, nil
	}

	// Detection is pure and happens above; the reviewed exceptions are applied HERE, in this one
	// check, and nowhere else — a fork merge, a checkpoint upload and session redaction keep
	// seeing every finding, because an in-repository note is not permission to move a secret.
	exceptions, err := secretscan.LoadExceptions(filepath.Join(repo, secretscan.ExceptionsFile))
	if err != nil {
		var bad *secretscan.ExceptionsError
		action := "Fix the file permissions, then run " + retry + " again."
		if errors.As(err, &bad) && bad.Line > 0 {
			action = "Fix the entry, then run " + retry + " again."
		}
		return 1, reported("Could not read "+secretscan.ExceptionsFile, err.Error(), action)
	}
	var kept []scanFinding
	ignored := 0
	// Whether anything has been said yet, so the blocks below are separated by one blank line
	// without the first of them opening on one.
	said := false
	for _, f := range scan.findings {
		if exceptions.Excuses(f.Fingerprint) {
			ignored++
			continue
		}
		kept = append(kept, f)
	}

	switch {
	case len(kept) > 0:
		reportFindings(kept)
		said = true
	case len(scan.unreadable) > 0:
		// The incomplete-scan block below is the whole result: a clean line above it would read
		// as a verdict on files nobody managed to read.
	case ignored > 0:
		ui.OK("No new possible secrets found")
		ui.Note("  %s ignored by %s.", ui.Count(ignored, "finding"), secretscan.ExceptionsFile)
		said = true
	default:
		ui.OK("No possible secrets found")
		ui.Note("  %s", scanScope(includeIgnored, scan.git))
		said = true
	}

	warnUnscanned(&said)
	var full *projectListing
	if includeIgnored {
		full = listing
	}
	reportHostChanges(repo, full, &said)

	if len(scan.unreadable) > 0 {
		blankBefore(&said)
		actions := []string{"Fix the file permissions, then run " + retry + " again."}
		if len(kept) == 0 {
			actions = append(actions, "No possible secrets were found in the files that could be checked.")
		}
		failBlock("Could not finish checking for secrets", strings.Join(scan.unreadable, "\n"), actions...)
		if ignored > 0 {
			blankBefore(&said)
			ui.Note("%s ignored by %s.", ui.Count(ignored, "finding"), secretscan.ExceptionsFile)
		}
		return 1, ui.ErrReported
	}
	if len(kept) > 0 {
		return 1, ui.ErrReported
	}
	return 0, nil
}

// blankBefore separates one block from the last thing printed — and prints nothing when this is
// the first thing said, so a report never opens on an empty line.
func blankBefore(said *bool) {
	if *said {
		ui.Note("")
	}
	*said = true
}

// scanScope names what the scan actually covered, so a clean result can be read for what it is.
func scanScope(includeIgnored, usedGit bool) string {
	switch {
	case includeIgnored:
		return "Checked project files, including Git-ignored files the box can read."
	case !usedGit:
		return "Checked project files using a directory scan."
	default:
		return "Checked commit-candidate files and co:op's task files and notes."
	}
}

// reportFindings prints the findings and the one copyable block that turns a reviewed false
// positive into a .coopsecretsignore entry. The value never appears: the report names where it
// is, the entry names which finding it is, and neither carries the credential itself.
func reportFindings(findings []scanFinding) {
	failBlock(ui.Count(len(findings), "possible secret")+" found", "")
	for _, f := range findings {
		ui.Note("")
		ui.Note("  %s:%d", ui.SafeInline(f.Path), f.Line)
		ui.Note("    %s", f.Label())
		if f.shadowed {
			ui.Note("    Hidden from the box, but Git would commit this file.")
		}
	}
	ui.Note("")
	ui.Note("Remove real secrets from files you intend to commit.")
	if len(findings) == 1 {
		ui.Note("If this is a false positive, add this entry to %s", secretscan.ExceptionsFile)
	} else {
		ui.Note("For false positives, copy the matching entries to %s", secretscan.ExceptionsFile)
	}
	ui.Note("and replace <reason> with an explanation:")
	for _, f := range findings {
		ui.Note("")
		ui.Note("  # %s — %s", ui.SafeInline(f.Path), f.Label())
		ui.Note("  %s # <reason>", f.Fingerprint)
	}
}

// scanFinding is one finding with the file it came from and whether that file is one coop hides
// from the box but git would still commit.
type scanFinding struct {
	secretscan.SecretFinding
	Path     string
	shadowed bool
}

// treeScan is one pass over the project: what was found, what could not be read, how many files
// were actually examined, and whether git chose the candidates.
type treeScan struct {
	findings   []scanFinding
	unreadable []string // one sentence per file, in scan order
	checked    int      // files whose content was actually examined
	git        bool     // the candidate list came from git, not a directory walk
}

// unscannedIgnoredFiles lists files the box can read but the default scan skipped — gitignored
// files (in the full visible tree but not the commit-candidate set) that aren't shadowed. It tells
// the user what --include-ignored would add, so a clean default scan isn't false assurance.
// Returns none when git is unavailable (both sets fall back to the same full walk), and the
// refusal of a .coopignore that coop cannot read, which leaves the list unknown. unlisted names the
// folders the walk could not open: whatever they hold was not checked, so the warning says so
// rather than the scan claiming it looked everywhere.
func unscannedIgnoredFiles(l *projectListing) (files, unlisted []string, err error) {
	if !l.gitOK {
		return nil, nil, nil
	}
	all, holes, err := l.visibleTree(true)
	if err != nil {
		return nil, nil, nil // the root itself; the scan above already read it, so nothing to add
	}
	for _, hole := range holes {
		unlisted = append(unlisted, hole.rel)
	}
	scanned, _, err := l.candidates(false)
	if err != nil {
		return nil, nil, err
	}
	inScan := make(map[string]bool, len(scanned))
	for _, r := range scanned {
		inScan[r] = true
	}
	for _, r := range all {
		if inScan[r] {
			continue // already scanned by default (incl. coop's .agent/ state)
		}
		hidden, err := l.shadowed(r)
		if err != nil {
			return nil, nil, err
		}
		if !hidden && !isApprovalMarker(l.repo, r) {
			files = append(files, r) // box-visible, user-gitignored, unprotected → a real blind spot
		}
	}
	return files, unlisted, nil
}

// boxWritableIgnored lists the Git-ignored files a box can write: the full walk less what Git would
// commit and less what the box never sees. Coop's own .agent/ working state is included, as the
// box writes it too. None when git is unavailable, since nothing then says which files are ignored.
func (l *projectListing) boxWritableIgnored() []string {
	if !l.gitOK {
		return nil
	}
	all, _, err := walkVisibleTree(l.repo)
	if err != nil {
		return nil
	}
	committable := make(map[string]bool, len(l.commit))
	for _, rel := range l.commit {
		committable[rel] = true
	}
	var out []string
	for _, rel := range all {
		if committable[rel] {
			continue
		}
		// An undecidable file is listed: naming one the box could not write costs a line, while
		// leaving out one it could write is the gap this list closes.
		if hidden, err := l.shadowed(rel); err == nil && hidden {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// isApprovalMarker reports whether rel is the network approval marker Coop keeps at the project
// root, holding exactly what Coop writes there. That is a format line and two IDs, so nothing in it
// needs checking, and naming it on every approved project would bury the files that do. Anything
// else at that name, by its content or its file type, is an ordinary unchecked file.
func isApprovalMarker(repo, rel string) bool {
	if rel != networkstate.ProjectApprovalMarker {
		return false
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	content, status := readScannable(root, rel)
	return status.kind == scanRead && networkstate.IsProjectMarkerBody(content)
}

// maxListedFiles bounds a list of paths inside a warning: the first few say what kind of files
// these are, and a count says the rest exist.
const maxListedFiles = 5

// fileList renders paths one per line, indented under the sentence that introduces them, with
// anything a path could do to the terminal shown escaped.
func fileList(paths []string) string {
	var lines []string
	for i, path := range paths {
		if i == maxListedFiles {
			lines = append(lines, fmt.Sprintf("  and %d more", len(paths)-i))
			break
		}
		lines = append(lines, "  "+ui.SafeInline(path))
	}
	return strings.Join(lines, "\n")
}

// unchangedSetupFiles says how many of Coop's own setup files the review list left out.
func unchangedSetupFiles(n int) string {
	if n == 1 {
		return "1 unchanged co:op setup file that runs commands is not listed."
	}
	return fmt.Sprintf("%d unchanged co:op setup files that run commands are not listed.", n)
}

// scanVisibleTree scans the listing's candidates, skipping only hidden noncandidates. It shares
// detectors with the fork-merge policy and box.NewShadowDecider with the mount plan.
// Hidden commit candidates still need scanning: hiding protects the box, not a push.
// includeIgnored widens the candidate set to the full tree (gitignored files included),
// but hidden noncandidates stay excluded.
//
// A file it could not READ is recorded, not skipped: an intentionally skipped binary or oversized
// blob is a decision, while a permission error is a hole in the answer, and reporting a clean
// scan over a hole is the failure mode this exists to prevent.
func scanVisibleTree(l *projectListing, includeIgnored bool) (treeScan, error) {
	rels, usedGit, err := l.candidates(includeIgnored)
	if err != nil {
		return treeScan{}, err
	}
	scan := treeScan{git: usedGit}
	repoRoot, err := os.OpenRoot(l.repo)
	if err != nil {
		return treeScan{}, err
	}
	defer repoRoot.Close()
	committable := make(map[string]bool, len(l.commit))
	for _, rel := range l.commit {
		committable[rel] = true
	}
	for _, rel := range rels {
		// Built-in names and explicit .coopignore rules both protect only the box.
		// Every commit candidate is scanned; only an exact reviewed finding may be excused.
		// A shadowed file git would not commit
		// (gitignored, or coop's own .agent/ state) is protected on both sides and skipped.
		hidden, err := l.shadowed(rel)
		if err != nil {
			return treeScan{}, err // a .coopignore coop cannot read leaves this file undecided
		}
		if hidden && !committable[rel] {
			continue
		}
		content, status := readScannable(repoRoot, filepath.FromSlash(rel))
		switch status.kind {
		case scanUnreadable:
			scan.unreadable = append(scan.unreadable, fmt.Sprintf("%s could not be read: %s.", ui.SafeInline(rel), status.cause))
			continue
		case scanSkipped:
			continue // binary or oversized: a deliberate exclusion, and a quiet one
		}
		scan.checked++
		for _, s := range secretscan.ScanFile(rel, content) {
			scan.findings = append(scan.findings, scanFinding{SecretFinding: s, Path: rel, shadowed: hidden})
		}
	}
	return scan, nil
}

// projectListing is what one `coop secrets find` run asks Git about the project, asked once: the
// scan and the blind-spot warning read the same lists rather than running the same Git commands
// again, and share one shadow decider.
type projectListing struct {
	repo     string
	commit   []string // what Git would commit: tracked plus untracked, gitignored excluded
	gitOK    bool     // false when git is unavailable or repo is not a work tree
	agent    []string // Coop's gitignored .agent/ working state (ignoredAgentFiles)
	shadowed func(rel string) (bool, error)
}

// listProject lists repo's commit candidates through gitArgs, so the hardening (-c core.fsmonitor=,
// core.hooksPath=/dev/null, …) applies: ls-files refreshes the index, which would otherwise EXECUTE
// a poisoned repo's core.fsmonitor on the host — the repo's .git is agent-writable, so a prior box
// run can plant it. It keeps the raw output (not forkspace.GitOut) so "git failed" (→ filesystem
// fallback) stays distinct from "git succeeded, empty list"; forkspace.GitOut collapses both to "".
func listProject(repo string) *projectListing {
	l := &projectListing{repo: repo, shadowed: box.NewShadowDecider(repo)}
	out, err := gitOutputBytes(repo, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return l
	}
	l.gitOK = true
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			l.commit = append(l.commit, p)
		}
	}
	l.agent = ignoredAgentFiles(repo)
	return l
}

// candidates lists the repo-relative paths worth scanning. The default is the commit-candidate
// set: tracked plus untracked files, gitignored ones excluded — what you'd commit (and what a fork
// sees), not vendored deps or build output. includeIgnored instead walks the full working tree,
// since a `coop run`/`shell`/`loop` bind-mounts the whole tree and a gitignored file is still
// visible to the agent. Both fall back to the full walk when repo isn't a git work tree; usedGit
// reports which list the caller got, so the result can say what it actually covered.
func (l *projectListing) candidates(includeIgnored bool) ([]string, bool, error) {
	if !includeIgnored && l.gitOK {
		// Also scan coop's own gitignored .agent/ working state — the box reads it (the task queue +
		// backlog + agent notes), so a secret pasted into a task's .agent/.../log.md or state.md is a
		// real exposure the commit-candidate set (gitignored excluded) misses.
		return slices.Concat(l.commit, l.agent), true, nil
	}
	// git unavailable / not a work tree → the full walk (covers .agent too). A scan over a folder it
	// could not list would report a clean result over a hole, so here that fails the command.
	rels, unlisted, err := l.visibleTree(includeIgnored)
	if err == nil && len(unlisted) > 0 {
		err = unlisted[0].err
	}
	return rels, false, err
}

// visibleTree is the full walk, widened by withCommit to every file Git would commit, plus the
// folders the walk could not list.
func (l *projectListing) visibleTree(withCommit bool) (rels []string, unlisted []unlistedDir, err error) {
	rels, unlisted, err = walkVisibleTree(l.repo)
	if err != nil || !withCommit {
		return rels, unlisted, err
	}
	// The walk prunes dependency and build folders by name. A file Git would commit under one of
	// them (vendor/key.pem) is in the default scan, so the wider scan keeps it too.
	walked := make(map[string]bool, len(rels))
	for _, rel := range rels {
		walked[rel] = true
	}
	for _, rel := range l.commit {
		if !walked[rel] {
			rels = append(rels, rel)
		}
	}
	return rels, unlisted, nil
}

// ignoredAgentFiles lists the gitignored files under .agent/ — coop's own working state (the task
// queue, logs, notes) that `coop init` ignores but a box still reads. `coop secrets find` scans them
// by default, so a secret pasted into agent prose isn't a silent, box-readable leak. Empty when git
// is unavailable or .agent/ has no ignored files (e.g. a repo that doesn't gitignore it — then they're
// already untracked/tracked and in the default set). .agent/kb/rules + .agent/skills are tracked, so
// they arrive via --cached, not here.
func ignoredAgentFiles(repo string) []string {
	out, err := gitOutputBytes(repo, "ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", ".agent")
	if err != nil {
		return nil
	}
	var rels []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			rels = append(rels, p)
		}
	}
	return rels
}

// skipScanDir is the set of directory names a full-tree scan prunes: .git plus the obvious
// dependency/build trees that are gitignored anyway and would only drown the scan in noise.
var skipScanDir = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "deps": true,
	"_build": true, "build": true, "dist": true, "target": true,
	".venv": true, "venv": true, ".tox": true, "__pycache__": true,
	".next": true, ".cache": true,
}

// walkVisibleTree lists every repo-relative file, pruning .git and the obvious
// dependency/build directories (see skipScanDir) — so a full-tree scan reaches gitignored
// secrets without walking thousands of vendored files. A folder below the root that cannot be
// listed is skipped and returned in unlisted, so the caller decides whether that hole fails the
// command or is named in a warning; only an unreadable root is an error.
func walkVisibleTree(repo string) (rels []string, unlisted []unlistedDir, err error) {
	err = filepath.WalkDir(repo, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if d == nil || p == repo {
				return walkErr
			}
			rel, relErr := filepath.Rel(repo, p)
			if relErr != nil {
				return walkErr
			}
			unlisted = append(unlisted, unlistedDir{rel: filepath.ToSlash(rel), err: walkErr})
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if skipScanDir[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(repo, p)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	return rels, unlisted, err
}

// unlistedDir is a folder the walk could not list, and why.
type unlistedDir struct {
	rel string
	err error
}

// scanStatus separates the two reasons a file yields no content: coop chose not to read it, or
// coop could not. Only the second one is a hole in the result.
type scanStatus struct {
	kind  int
	cause string
}

const (
	scanRead = iota
	scanSkipped
	scanUnreadable
)

// readScannable returns a file's text for scanning. An oversized or binary file is skipped on
// purpose and quietly; anything coop failed to open or read comes back as unreadable, with the
// OS cause, so the command can say the scan did not finish.
func readScannable(root *os.Root, path string) (string, scanStatus) {
	entry, err := root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", scanStatus{kind: scanSkipped}
	case err != nil:
		return "", scanStatus{kind: scanUnreadable, cause: osCause(err)}
	case entry.Mode()&os.ModeSymlink != 0:
		return "", scanStatus{kind: scanSkipped}
	}
	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ELOOP):
		return "", scanStatus{kind: scanSkipped} // missing or symlink: no regular candidate content
	case err != nil:
		return "", scanStatus{kind: scanUnreadable, cause: osCause(err)}
	}
	defer file.Close()
	fi, err := file.Stat()
	switch {
	case err != nil:
		return "", scanStatus{kind: scanUnreadable, cause: osCause(err)}
	case !fi.Mode().IsRegular():
		return "", scanStatus{kind: scanSkipped} // a socket or device holds no committed secret
	case fi.Size() > maxScanBytes:
		return "", scanStatus{kind: scanSkipped}
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(maxScanBytes)+1))
	if err != nil {
		return "", scanStatus{kind: scanUnreadable, cause: osCause(err)}
	}
	if len(data) > maxScanBytes {
		return "", scanStatus{kind: scanSkipped}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", scanStatus{kind: scanSkipped}
	}
	return string(data), scanStatus{kind: scanRead}
}

// osCause is the bare reason an OS error carries — "permission denied" — without the syscall and
// absolute path Go wraps around it; the caller already named the repo-relative file.
func osCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err.Error()
	}
	return err.Error()
}

// This advice is independent of the secret scan's verdict. Suppress
// unchanged setup files so a fresh coop init does not bury the result.
func reportHostChanges(repo string, full *projectListing, said *bool) {
	surfaces, stock := hostSurfacesToReview(repo, full)
	if len(surfaces) > 0 {
		blankBefore(said)
		ui.Note("%s", ui.Bold("Review files that run commands"))
		for _, finding := range surfaces {
			ui.Note("  %s", ui.SafeInline(finding.Path))
			ui.Note("    %s", finding.Reason)
			ui.Note("")
		}
		ui.Note("  Read these changes before running your tools.")
		if stock > 0 {
			ui.Note("  %s", unchangedSetupFiles(stock))
		}
	} else if stock > 0 {
		blankBefore(said)
		ui.Note("%s", unchangedSetupFiles(stock))
	}
}

// The default scan lists the configured execution surfaces. The full scan
// also reports deliberate build and install commands, including visible
// ignored files and staged changes hidden by later working tree edits.
func hostSurfacesChanged(repo string, full *projectListing) ([]hostsurface.Finding, map[string]bool) {
	out, err := gitOutputBytes(repo, "status", "--porcelain=v2", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, nil
	}
	type versions struct{ head, index string }
	objects := map[string]versions{}
	// A stock working copy does not tell us what was staged.
	mixed := map[string]bool{}
	var changes []gitdiff.Change
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if len(entry) < 3 {
			continue
		}
		switch entry[0] {
		case '?':
			changes = append(changes, gitdiff.Change{Status: "A", Path: entry[2:]})
		case 'u':
			// An unresolved merge has no single index copy to compare.
			if fields := strings.SplitN(entry, " ", 11); len(fields) == 11 {
				path := fields[10]
				mixed[path] = true
				changes = append(changes, gitdiff.Change{Status: "U", Path: path})
			}
		case '1':
			// 1 XY sub mH mI mW hH hI path. Preserve whitespace in the path.
			fields := strings.SplitN(entry, " ", 9)
			if len(fields) != 9 || len(fields[1]) != 2 {
				continue
			}
			xy, path := fields[1], fields[8]
			if full != nil {
				if xy[0] != '.' && xy[0] != 'D' {
					changes = append(changes, gitdiff.Change{Status: "S", Path: path})
					mixed[path] = xy[1] != '.'
				}
				objects[path] = versions{fields[6], fields[7]}
			}
			if !strings.Contains(xy, "D") && (full == nil || xy[1] != '.') {
				changes = append(changes, gitdiff.Change{Status: "M", Path: path})
			}
		}
	}
	inputs := committedProjectInputs(repo)
	if full == nil {
		return inputs.Findings(changes), mixed
	}
	for _, path := range full.boxWritableIgnored() {
		changes = append(changes, gitdiff.Change{Status: "A", Path: path})
	}
	inputs.HooksFolder = forkspace.HooksFolder(repo)
	root, err := os.OpenRoot(repo)
	if err == nil {
		defer root.Close()
	}
	// All object IDs came from the same status. Read just the manifests
	// whose executable sections matter, through a single Git process.
	var blobs *forkspace.BlobReader
	defer func() {
		if blobs != nil {
			_ = blobs.Close()
		}
	}()
	read := func(id string) ([]byte, bool) {
		if strings.Trim(id, "0") == "" {
			return nil, true
		}
		if blobs == nil {
			var err error
			blobs, err = forkspace.GitBlobs(context.Background(), repo)
			if err != nil {
				return nil, false
			}
		}
		body, err := blobs.Read(id, maxScanBytes)
		if err != nil {
			// Read closes its stream on error. A large manifest should not
			// make every later dependency bump look like a script change.
			blobs = nil
			return nil, false
		}
		return body, true
	}
	return inputs.Runs(changes, func(c gitdiff.Change) ([]byte, []byte, bool) {
		if c.Status == "U" {
			return nil, nil, false
		}
		file := objects[c.Path]
		old, ok := read(file.head)
		if c.Status == "S" {
			staged, readOK := read(file.index)
			return old, staged, ok && readOK
		}
		if root == nil {
			return nil, nil, false
		}
		current, status := readScannable(root, c.Path)
		return old, []byte(current), ok && status.kind == scanRead
	}), mixed
}

// committedProjectInputs names the box inputs the committed project.yaml points Coop at, so an
// edited Dockerfile or compose file outside .agent is listed too. It reads HEAD's copy, never the
// working tree's: an edit there could point a setting away from the file it changes, and the
// edited project.yaml is listed on its own.
func committedProjectInputs(repo string) hostsurface.Configured {
	data, err := gitOutputBytes(repo, "cat-file", "blob", "HEAD:"+project.File)
	if err != nil {
		return hostsurface.Configured{} // no commit or no committed project.yaml: nothing configured
	}
	p, _ := project.Parse(data) // nil when invalid: such a file names no box inputs
	review, _ := project.ParseReview(data)
	return forkctl.ProjectInputs(p, review)
}

// hostSurfacesToReview is hostSurfacesChanged without the files that hold exactly what Coop's own
// scaffold ships there (scaffold.Stock), and how many of those it left out.
func hostSurfacesToReview(repo string, full *projectListing) (review []hostsurface.Finding, stock int) {
	findings, mixed := hostSurfacesChanged(repo, full)
	for _, finding := range findings {
		if !mixed[finding.Path] && scaffold.Stock(repo, finding.Path) {
			stock++
			continue
		}
		review = append(review, finding)
	}
	return review, stock
}
