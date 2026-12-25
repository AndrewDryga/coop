package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// A box shares the project's Git folder, so its commits and staging reach the host as they
// happen. The same access lets it move a tag, delete a branch, drop a stash, repoint a submodule or
// leave a rebase whose next step runs a command, and none of that shows in a diff. Nothing here
// stops it: GitFacts records that state before a box starts and Changes lists what differs when it
// has ended, each with the command that puts it back.

// GitChangesHeading is the title over a list of GitChange rows. Another session or the person may
// have made the change, so it names the time and not the box as the cause.
const GitChangesHeading = "Git state changed while this box ran"

// gitFactsLimit bounds all the Git commands of one capture or one comparison. A box can put a FIFO
// where Git reads a ref or a reflog, and Git then waits for a writer that never comes: past the
// limit there is no report, and the launch or the loop goes on.
var gitFactsLimit = 3 * time.Second

const (
	gitChangeRows      = 20   // rows of one kind before the rest become a count
	gitAncestorChecks  = 128  // ancestry is one git process per moved ref
	gitPointerFiles    = 256  // gitlinks whose pointer file is recorded
	gitModuleFolders   = 2048 // folders read under .git/modules
	gitDetailRunes     = 120
	gitRebaseTodoLimit = 1 << 20
)

// GitChange is one row of the report. Name and Detail hold text a box wrote (a ref, a path, a
// line of a rebase list). Fix is the command that restores the earlier state, when there is one:
// it is printed on a line of its own, so no text a box wrote can pass for a command.
type GitChange struct {
	Name, What, Detail, Fix string
}

// Row is the change as one line, without its command, made safe to print by safe.
func (c GitChange) Row(safe func(string) string) string {
	parts := []string{gitRowText(safe, c.Name), c.What}
	if c.Detail != "" {
		parts = append(parts, gitRowText(safe, c.Detail))
	}
	return strings.Join(parts, " · ")
}

// gitRowText is box-written text as one field of a row: the field separator and every space but
// the plain one are written as their codes, so the text cannot start a field of its own.
func gitRowText(safe func(string) string, text string) string {
	var out strings.Builder
	for _, r := range safe(text) {
		if r == '·' || r != ' ' && unicode.IsSpace(r) {
			fmt.Fprintf(&out, "\\u%04X", r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

type gitFactRef struct{ id, symref string }

type gitPointer struct{ kind, data string }

// GitFacts is the Git state of one checkout that co:op leaves writable to a box, as it was at one
// moment.
type GitFacts struct {
	repo string
	refs map[string]gitFactRef
	// branch is the ref checked out at capture. A box commits there, so only a rewrite of it is a
	// change. head is the commit of a detached HEAD, which no ref holds.
	branch, head string
	stash        []string
	pointers     map[string]gitPointer
	modules      map[string]bool // nil when .git/modules has more folders than are read
	operations   map[string]string
}

// CaptureGitFacts records repo's refs, stash entries, submodule pointer files and unfinished
// operations. It returns nil when repo's .git is not a real folder (a linked worktree, a submodule
// or no repository), as a box cannot reach that repository's Git folder.
func CaptureGitFacts(repo string) (*GitFacts, error) {
	gitDir := filepath.Join(repo, ".git")
	if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
		return nil, nil
	}
	ctx, done := context.WithTimeout(context.Background(), gitFactsLimit)
	defer done()
	facts := &GitFacts{repo: repo}
	var err error
	if facts.refs, facts.branch, err = gitFactRefs(ctx, repo); err != nil {
		return nil, err
	}
	if facts.branch == "" {
		// Detached, or a branch with no commit yet, which has nothing to lose.
		facts.head = gitFactHead(ctx, repo)
	}
	if _, ok := facts.refs["refs/stash"]; ok {
		if facts.stash, err = gitStashEntries(ctx, repo); err != nil {
			return nil, err
		}
	}
	work, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	git, err := work.OpenRoot(".git")
	if err != nil {
		return nil, err
	}
	defer git.Close()
	// Listing the index costs a git process on every launch, and a submodule Git made has both of
	// these.
	if rootHas(work, ".gitmodules") || rootHas(git, "modules") {
		links, err := gitLinks(ctx, repo)
		if err != nil {
			return nil, err
		}
		facts.pointers = map[string]gitPointer{}
		for _, link := range links {
			facts.pointers[link] = readGitPointerFact(work, link)
		}
	}
	facts.modules = gitModuleFacts(git)
	facts.operations, _ = gitOperationFacts(git)
	return facts, nil
}

// Changes lists what differs from the capture now: refs that are gone or moved, stash entries that
// were dropped, submodule pointer files that changed, Git folders that are new under .git/modules,
// and an unfinished operation that is new or changed. New refs other than replacements are omitted, as
// are branches that only moved forward. Nil facts, a repository Git can no longer read
// and an unchanged one all give no rows.
func (f *GitFacts) Changes() []GitChange {
	if f == nil {
		return nil
	}
	rows := f.refChanges()
	work, err := os.OpenRoot(f.repo)
	if err != nil {
		return rows
	}
	defer work.Close()
	git, err := work.OpenRoot(".git")
	if err != nil {
		return rows
	}
	defer git.Close()
	rows = append(rows, f.pointerChanges(work, git)...)
	return append(rows, f.operationChanges(git)...)
}

func (f *GitFacts) refChanges() []GitChange {
	ctx, done := context.WithTimeout(context.Background(), gitFactsLimit)
	defer done()
	now, _, err := gitFactRefs(ctx, f.repo)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(f.refs))
	for name := range f.refs {
		names = append(names, name)
	}
	// New branches and tags are ordinary work. A replacement changes
	// how Git on the host interprets an object that already exists.
	for name := range now {
		if _, seen := f.refs[name]; !seen && strings.HasPrefix(name, "refs/replace/") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	type lost struct {
		change GitChange
		id     string
	}
	var changed []lost
	// Remote-tracking refs are counted, not listed: a fetch moves them forward, a pruning fetch
	// removes them and a force-push upstream rewrites them, and the next fetch sets them again.
	forwarded, rewritten, unchecked := 0, 0, 0
	checks := gitAncestorChecks
	for _, name := range names {
		was, existed := f.refs[name]
		is, kept := now[name]
		restore := "git update-ref " + shellWord(name) + " " + was.id
		switch {
		case !existed:
			changed = append(changed, lost{GitChange{Name: name, What: "new replacement " + shortID(is.id)}, ""})
		case name == "refs/stash":
			// A new stash moves it and loses nothing: the entries are compared below.
		case strings.HasPrefix(name, "refs/remotes/"):
			switch {
			case kept && is == was:
			case !kept || was.symref != "" || is.symref != "":
				// A link that names the same ref is unchanged even when that ref moved.
				if !kept || is.symref != was.symref {
					rewritten++
				}
			case checks == 0:
				unchecked++
			case gitIsAncestor(ctx, f.repo, was.id, is.id):
				checks--
				forwarded++
			default:
				checks--
				rewritten++
			}
		case was.symref != "":
			if is.symref == was.symref {
				if strings.HasPrefix(name, "refs/replace/") && is.id != was.id {
					changed = append(changed, lost{GitChange{Name: name, What: "replacement changed from " + shortID(was.id) + " to " + shortID(is.id), Detail: "via " + is.symref}, ""})
				}
				break
			}
			change := GitChange{Name: name, What: "link changed", Detail: "was: " + was.symref}
			if !kept {
				change.What = "gone, was a link"
			}
			// Git takes a link to any name, and only one under refs/ is a ref to restore.
			if strings.HasPrefix(was.symref, "refs/") {
				change.Fix = "git symbolic-ref -- " + shellWord(name) + " " + shellWord(was.symref)
			}
			changed = append(changed, lost{change, ""})
		case !kept:
			changed = append(changed, lost{GitChange{Name: name, What: "gone, was " + shortID(was.id), Fix: restore}, was.id})
		case is.symref != "":
			// update-ref follows a link and would move the ref it names.
			changed = append(changed, lost{GitChange{Name: name, What: "now a link, was " + shortID(was.id), Detail: "now: " + is.symref,
				Fix: "git update-ref --no-deref " + shellWord(name) + " " + was.id}, was.id})
		case is.id == was.id:
		case name == f.branch:
			if !gitIsAncestor(ctx, f.repo, was.id, is.id) {
				changed = append(changed, lost{GitChange{Name: name, What: "rewritten from " + shortID(was.id) + " to " + shortID(is.id), Fix: restore}, was.id})
			}
		default:
			// New commits on any branch lose nothing, and the command would discard them. Past
			// the limit a branch is listed without asking which way it moved.
			if strings.HasPrefix(name, "refs/heads/") && checks > 0 {
				checks--
				if gitIsAncestor(ctx, f.repo, was.id, is.id) {
					break
				}
			}
			what := "moved"
			if strings.HasPrefix(name, "refs/heads/") {
				what = "rewritten"
			}
			changed = append(changed, lost{GitChange{Name: name, What: what + " from " + shortID(was.id) + " to " + shortID(is.id), Fix: restore}, was.id})
		}
	}
	if f.head != "" {
		head := gitFactHead(ctx, f.repo)
		if head != f.head && (head == "" || !gitIsAncestor(ctx, f.repo, f.head, head)) {
			changed = append(changed, lost{GitChange{Name: "HEAD", What: "detached at " + shortID(f.head) + ", now elsewhere",
				Fix: "git checkout --detach " + f.head}, f.head})
		}
	}
	if _, ok := now["refs/stash"]; len(f.stash) > 0 {
		var left []string
		known := true
		if ok {
			// A stash has an entry while its ref exists. A log Git cannot read, or reads as
			// empty, says nothing about what was dropped.
			left, err = gitStashEntries(ctx, f.repo)
			known = err == nil && len(left) > 0
		}
		for i, id := range f.stash {
			if known && !slices.Contains(left, id) {
				changed = append(changed, lost{GitChange{Name: "stash@{" + strconv.Itoa(i) + "}", What: "dropped, was " + shortID(id),
					Fix: "git stash store " + id}, id})
			}
		}
	}
	shown := changed[:min(len(changed), gitChangeRows)]
	var ids []string
	for _, row := range shown {
		if row.id != "" {
			ids = append(ids, row.id)
		}
	}
	kinds := gitObjectKinds(ctx, f.repo, ids)
	if ctx.Err() != nil {
		// A command that was stopped answers like one that found nothing.
		return nil
	}
	var rows []GitChange
	for _, row := range shown {
		if row.id != "" {
			if kind := kinds[row.id]; kind != "" {
				row.change.What += ", old " + kind + " exists"
			} else {
				row.change.What += ", old object missing"
			}
		}
		rows = append(rows, row.change)
	}
	if more := len(changed) - len(shown); more > 0 {
		rows = append(rows, GitChange{Name: countOf(more, "more ref"), What: "changed"})
	}
	if rewritten > 0 {
		rows = append(rows, GitChange{Name: countOf(rewritten, "remote-tracking ref"), What: "gone or rewritten"})
	}
	if unchecked > 0 {
		rows = append(rows, GitChange{Name: countOf(unchecked, "remote-tracking ref"), What: "moved"})
	}
	// A fetch alone moves remote-tracking refs forward and loses nothing, so it is no report.
	if forwarded > 0 && len(rows) > 0 {
		rows = append(rows, GitChange{Name: countOf(forwarded, "remote-tracking ref"), What: "moved forward"})
	}
	return rows
}

func (f *GitFacts) pointerChanges(work, git *os.Root) []GitChange {
	var rows []GitChange
	links := make([]string, 0, len(f.pointers))
	for link := range f.pointers {
		links = append(links, link)
	}
	sort.Strings(links)
	for _, link := range links {
		was, is := f.pointers[link], readGitPointerFact(work, link)
		switch {
		case was.kind != is.kind:
			rows = append(rows, GitChange{Name: link + "/.git", What: "was " + was.kind + ", now " + is.kind})
		case was.data != is.data:
			rows = append(rows, GitChange{Name: link + "/.git", What: "changed", Detail: "was: " + gitDetail(was.data)})
		}
	}
	if now := gitModuleFacts(git); f.modules != nil && now != nil {
		var added []string
		for folder := range now {
			if !f.modules[folder] {
				added = append(added, folder)
			}
		}
		sort.Strings(added)
		for _, folder := range added {
			rows = append(rows, GitChange{Name: ".git/" + folder, What: "new Git folder"})
		}
	}
	if more := len(rows) - gitChangeRows; more > 0 {
		rows = append(rows[:gitChangeRows], GitChange{Name: countOf(more, "more submodule path"), What: "changed"})
	}
	return rows
}

// Observe the same operation files for reporting, publication and approval.
// The trusted view has its own narrower list of operations that it can resume.
var checkoutOperations = slices.Concat(viewOperationState, []string{"sequencer", "BISECT_START"})

var operationFiles = map[string][]string{
	"sequencer": {"head", "abort-safety", "todo", "opts"},
	"rebase-merge": slices.Concat(rebaseFiles, []string{
		"strategy", "strategy_opts", "update-refs", "amend", "message", "message-fixup", "message-squash",
		"rewritten-list", "rewritten-pending", "gpg_sign_opt",
	}),
	"rebase-apply": slices.Concat(rebaseFiles, []string{
		"abort-safety", "final-commit", "apply-opt", "threeway", "utf8", "sign", "messageid",
	}),
}

var rebaseFiles = []string{"head-name", "onto", "orig-head", "stopped-sha", "git-rebase-todo", "msgnum", "next", "last", "applying", "original-commit", "author-script", "autostash"}

// A leftover message does not start an operation. Only the matching
// worktree marker makes these files inputs to a pending decision.
var operationCompanions = map[string][]string{
	"rebase-merge":     {"MERGE_MSG", "REBASE_HEAD"},
	"rebase-apply":     {"MERGE_MSG", "REBASE_HEAD"},
	"MERGE_HEAD":       {"MERGE_MSG", "MERGE_MODE", "MERGE_AUTOSTASH"},
	"CHERRY_PICK_HEAD": {"MERGE_MSG"},
	"REVERT_HEAD":      {"MERGE_MSG"},
}

// rebase-apply also holds `git am`, which operationChanges tells apart.
var gitOperations = map[string]string{
	"rebase-merge":     "rebase",
	"rebase-apply":     "rebase",
	"MERGE_HEAD":       "merge",
	"CHERRY_PICK_HEAD": "cherry-pick",
	"REVERT_HEAD":      "revert",
	"sequencer":        "Git sequence",
	"BISECT_START":     "bisect",
}

func (f *GitFacts) operationChanges(git *os.Root) []GitChange {
	now, todo := gitOperationFacts(git)
	var rows []GitChange
	current, changed := "", false
	// A rebase that stopped on a commit leaves CHERRY_PICK_HEAD too: the first name present owns
	// the state, and a change in any of it counts.
	for _, name := range checkoutOperations {
		state, ok := now[name]
		if !ok {
			continue
		}
		// A bisect can be in progress alongside another operation.
		if name == "BISECT_START" {
			if was, had := f.operations[name]; !had || was != state {
				rows = append(rows, GitChange{Name: gitOperations[name], What: "unfinished"})
			}
			continue
		}
		if current == "" {
			current = name
		}
		if was, had := f.operations[name]; !had || was != state {
			changed = true
		}
	}
	if !changed {
		return rows
	}
	// Another session may be in the middle of the operation, so only the one that would run a
	// command gets the command that abandons it.
	row := GitChange{Name: gitOperations[current], What: "unfinished"}
	switch current {
	case "rebase-merge":
		// `git rebase --continue` on the host runs every exec line left in the list.
		if count, first := rebaseExecLines(todo); count > 0 {
			row.What = "git rebase --continue runs " + countOf(count, "exec line")
			row.Detail = "first: " + gitDetail(first)
			row.Fix = "git rebase --abort"
		}
	case "rebase-apply":
		if rootHas(git, "rebase-apply/applying") {
			row.Name = "am"
		}
	}
	return append(rows, row)
}

// gitFactOutput is one Git command of a capture or a comparison, stopped with ctx.
func gitFactOutput(ctx context.Context, repo string, args ...string) (string, error) {
	cmd, err := GitCommand(ctx, repo, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	return string(out), err
}

// gitFactRefs reads every ref with its commit and, for a symbolic ref, the ref it names, plus the
// branch HEAD is on ("" when detached or not yet born).
func gitFactRefs(ctx context.Context, repo string) (map[string]gitFactRef, string, error) {
	out, err := gitFactOutput(ctx, repo, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)%00%(HEAD)")
	if err != nil {
		return nil, "", err
	}
	refs, branch := map[string]gitFactRef{}, ""
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) != 4 || !ValidObjectID(fields[1]) {
			continue
		}
		refs[fields[0]] = gitFactRef{id: fields[1], symref: fields[2]}
		if fields[3] == "*" {
			branch = fields[0]
		}
	}
	return refs, branch, nil
}

// gitFactHead is HEAD's commit, or "" when it has none.
func gitFactHead(ctx context.Context, repo string) string {
	out, _ := gitFactOutput(ctx, repo, "rev-parse", "-q", "--verify", "HEAD^{commit}")
	if id := strings.TrimSpace(out); ValidObjectID(id) {
		return id
	}
	return ""
}

// gitStashEntries lists the stash's commits, newest first, as `git stash list` numbers them.
func gitStashEntries(ctx context.Context, repo string) ([]string, error) {
	out, err := gitFactOutput(ctx, repo, "log", "-g", "--format=%H", "refs/stash")
	if err != nil {
		return nil, err
	}
	var entries []string
	for _, id := range strings.Fields(out) {
		if ValidObjectID(id) {
			entries = append(entries, id)
		}
	}
	return entries, nil
}

func gitIsAncestor(ctx context.Context, repo, old, tip string) bool {
	_, err := gitFactOutput(ctx, repo, "merge-base", "--is-ancestor", old, tip)
	return err == nil
}

// gitObjectKinds asks Git which of ids it still has, in one process. A missing id has no entry.
func gitObjectKinds(ctx context.Context, repo string, ids []string) map[string]string {
	kinds := map[string]string{}
	if len(ids) == 0 {
		return kinds
	}
	cmd, err := GitCommand(ctx, repo, "cat-file", "--batch-check")
	if err != nil {
		return kinds
	}
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		return kinds
	}
	for _, line := range strings.Split(string(out), "\n") {
		if fields := strings.Fields(line); len(fields) == 3 {
			kinds[fields[0]] = fields[1]
		}
	}
	return kinds
}

// gitLinks lists the index's submodule paths, up to gitPointerFiles of them.
func gitLinks(ctx context.Context, repo string) ([]string, error) {
	out, err := gitFactOutput(ctx, repo, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var links []string
	for _, record := range strings.Split(out, "\x00") {
		header, name, ok := strings.Cut(record, "\t")
		if ok && strings.HasPrefix(header, "160000 ") && len(links) < gitPointerFiles {
			links = append(links, name)
		}
	}
	return links, nil
}

// readGitPointerFact reads a submodule's .git: a file that names its Git folder, or the folder
// itself. The box can make it anything, so it is read inside the checkout, without waiting on a
// FIFO and up to the size of a pointer.
func readGitPointerFact(work *os.Root, link string) gitPointer {
	kind, data := readRootFile(work, path.Join(link, ".git"), gitPointerLimit)
	return gitPointer{kind: kind, data: strings.TrimSpace(string(data))}
}

// gitModuleFacts lists the Git folders under .git/modules by their path in .git: a folder with
// objects and refs, and those under its own modules folder. Nil when there are more folders than
// gitModuleFolders, or one holds that many names, so a list cut short is never compared.
func gitModuleFacts(git *os.Root) map[string]bool {
	found := map[string]bool{}
	queue, read := []string{"modules"}, 0
	for len(queue) > 0 {
		folder := queue[0]
		queue = queue[1:]
		if read++; read > gitModuleFolders {
			return nil
		}
		// The box can put a FIFO where a folder was listed a moment ago.
		dir, err := git.OpenFile(folder, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		entries, err := dir.ReadDir(gitModuleFolders)
		dir.Close()
		if err != nil && err != io.EOF {
			continue
		}
		if len(entries) >= gitModuleFolders {
			return nil
		}
		folders := map[string]bool{}
		for _, entry := range entries {
			if entry.IsDir() {
				folders[entry.Name()] = true
			}
		}
		if folder != "modules" && folders["objects"] && folders["refs"] {
			found[folder] = true
			if folders["modules"] {
				queue = append(queue, path.Join(folder, "modules"))
			}
			continue
		}
		for name := range folders {
			queue = append(queue, path.Join(folder, name))
		}
	}
	return found
}

// gitOperationFacts digests unfinished operations and returns an interactive
// rebase's remaining list. Sequencer instructions never appear in the report.
func gitOperationFacts(git *os.Root) (state map[string]string, todo []byte) {
	state = map[string]string{}
	for _, name := range checkoutOperations {
		kind, data := readRootFile(git, name, gitPointerLimit)
		if kind == "gone" {
			continue
		}
		sum := sha256.New()
		add := func(file, kind string, data []byte) {
			fmt.Fprintf(sum, "%s\x00%s\x00%d\x00", file, kind, len(data))
			sum.Write(data)
		}
		add(name, kind, data)
		if kind == "a folder" {
			for _, file := range operationFiles[name] {
				rel := path.Join(name, file)
				fileKind, fileData := readRootFile(git, rel, gitRebaseTodoLimit)
				add(rel, fileKind, fileData)
				if name == "rebase-merge" && file == "git-rebase-todo" {
					todo = fileData
				}
			}
		}
		for _, file := range operationCompanions[name] {
			fileKind, fileData := readRootFile(git, file, gitRebaseTodoLimit)
			add(file, fileKind, fileData)
		}
		state[name] = hex.EncodeToString(sum.Sum(nil))
	}
	return state, todo
}

// rebaseExecLines counts the exec lines of a rebase list and returns the first.
func rebaseExecLines(todo []byte) (count int, first string) {
	for _, line := range bytes.Split(todo, []byte("\n")) {
		fields := strings.Fields(string(line))
		if len(fields) == 0 || (fields[0] != "exec" && fields[0] != "x") {
			continue
		}
		if count++; count == 1 {
			first = strings.Join(fields, " ")
		}
	}
	return count, first
}

// readRootFile says what name is inside root, in the words a row prints, with the bytes of a file
// up to limit or the target of a link. It never follows a link out of root and never waits on a
// FIFO.
func readRootFile(root *os.Root, name string, limit int64) (kind string, data []byte) {
	info, err := root.Lstat(name)
	switch {
	case os.IsNotExist(err):
		return "gone", nil
	case err != nil:
		return "unreadable", nil
	case info.IsDir():
		return "a folder", nil
	case info.Mode()&os.ModeSymlink != 0:
		target, _ := root.Readlink(name)
		return "a link", []byte(target)
	case !info.Mode().IsRegular():
		return "a special file", nil
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "unreadable", nil
	}
	defer file.Close()
	if info, err = file.Stat(); err != nil || !info.Mode().IsRegular() {
		return "unreadable", nil
	}
	if info.Size() > limit {
		// Its size and time stand in for bytes nobody reads.
		return "a file", fmt.Appendf(nil, "%d bytes, changed %d", info.Size(), info.ModTime().UnixNano())
	}
	data, err = io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return "unreadable", nil
	}
	return "a file", data
}

func rootHas(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return err == nil
}

func shortID(id string) string { return id[:min(len(id), 7)] }

func countOf(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func gitDetail(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > gitDetailRunes {
		return string(runes[:gitDetailRunes]) + "…"
	}
	return text
}

// shellWord writes a ref name as one shell word: a box names refs, and a person pastes the
// command, so a name with anything a shell reads is quoted whole.
func shellWord(value string) string {
	plain := value != ""
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=,./-", r)) {
			plain = false
		}
	}
	if plain {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// HasPrivateRefs includes new refs, unlike the ordinary Git-change
// report. The session publishes only its active branch. When observation
// fails, keep the recovery handle visible.
func (f *GitFacts) HasPrivateRefs() bool {
	if f == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitFactsLimit)
	defer cancel()
	refs, branch, err := gitFactRefs(ctx, f.repo)
	if err != nil || branch != f.branch || len(refs) != len(f.refs) {
		return true
	}
	for name, ref := range refs {
		if name != branch && f.refs[name] != ref {
			return true
		}
	}
	return false
}
