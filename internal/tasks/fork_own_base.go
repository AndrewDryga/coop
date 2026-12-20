package tasks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ForkOwnBase is where the fork's own work starts when the parent's commits were rewritten under
// it, as `git pull --rebase` or `coop sign` rewrites unpushed commits: each gets a new ID, and a
// fork made before that still holds the old copies under its own commits. It returns the newest of
// the leading commits of head that are such copies, and how many they are; with none it is
// ForkCommitsBase.
//
// A leading commit is a copy when the parent's history, above where the two part, has a commit of
// its own with the same author line, the same message to the byte and the same line edits between
// the same three lines of context; each parent commit stands for one copy. A commit that binds one of ownTasks, the tasks this fork was
// given, is never a copy: its change already on the parent is the case a merge refuses. A commit
// with no line edits, a merge or a commit after the first one that is no copy is not one either.
//
// The edits are compared with their context and without their line numbers, so a commit set aside
// here may still differ from the parent's in where it edits, between the same lines. That is safe
// only because the merge of a reviewed candidate
// replays the commits above this base and nothing under it (`git rebase --onto`): a commit set
// aside never lands, and what does land is compared with what was reviewed. Everything is read
// from raw objects and tree IDs taken from them, so a shallow file, graft or replacement a box
// writes changes nothing here.
func ForkOwnBase(repo, parent, head string, ownTasks []string) (base string, copies int, err error) {
	base, err = ForkCommitsBase(repo, parent, head)
	if err != nil {
		return "", 0, err
	}
	own, err := rawCommitsOutside(repo, parent, head)
	if err != nil || len(own) == 0 {
		return base, 0, err
	}
	theirs, err := rawCommitsOutside(repo, head, parent)
	if err != nil || len(theirs) == 0 {
		return base, 0, err
	}
	// The fork's commits in order, oldest first, along the one line ForkCommitsBase checked.
	above := make(map[string]rawReachableAuditCommit, len(own))
	for _, commit := range own {
		above[commit.firstParent] = commit
	}
	line := make([]rawReachableAuditCommit, 0, len(own))
	for at := base; ; {
		next, ok := above[at]
		if !ok {
			break
		}
		line = append(line, next)
		at = next.sha
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return "", 0, err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	// The parent's own commits by author and message. Reading them costs one object each, so it
	// waits until the fork's first commit is known to be a candidate at all.
	type twin struct {
		sha, tree, under string
		used             bool
	}
	read := func(commit rawReachableAuditCommit) (identity string, t twin, err error) {
		raw, err := batch.commit(commit.sha)
		if err != nil {
			return "", twin{}, err
		}
		tree, _, err := auditCommitHeaderFromRaw(commit.sha, raw)
		if err != nil {
			return "", twin{}, err
		}
		identity, ok := commitIdentity(raw)
		if !ok {
			return "", twin{}, fmt.Errorf("read commit %s: no author or message", commit.sha)
		}
		return identity, twin{sha: commit.sha, tree: tree, under: commit.firstParent}, nil
	}
	mine := map[string]bool{}
	for _, id := range ownTasks {
		mine[id] = true
	}
	binds := func(commit rawReachableAuditCommit) bool {
		for _, value := range commit.taskValues {
			if mine[value] {
				return true
			}
		}
		return commit.taskBindingInvalid
	}
	var twins map[string][]*twin
	type pair struct {
		commit twin
		with   []*twin
	}
	var leading []pair
	for _, commit := range line {
		if commit.parents != 1 || binds(commit) {
			break
		}
		identity, t, err := read(commit)
		if err != nil {
			return "", 0, err
		}
		if twins == nil {
			twins = map[string][]*twin{}
			for _, theirCommit := range theirs {
				if theirCommit.parents != 1 {
					continue
				}
				theirIdentity, theirTwin, err := read(theirCommit)
				if err != nil {
					return "", 0, err
				}
				twins[theirIdentity] = append(twins[theirIdentity], &theirTwin)
			}
		}
		if len(twins[identity]) == 0 {
			break
		}
		leading = append(leading, pair{commit: t, with: twins[identity]})
	}
	if len(leading) == 0 {
		return base, 0, nil
	}
	// One diff per commit that may take part, all from one git process.
	treeOf := map[string]string{}
	need := func(sha string) error {
		if _, ok := treeOf[sha]; ok {
			return nil
		}
		raw, err := batch.commit(sha)
		if err != nil {
			return err
		}
		tree, _, err := auditCommitHeaderFromRaw(sha, raw)
		treeOf[sha] = tree
		return err
	}
	var pairs [][2]string
	asked := map[string]bool{}
	ask := func(t twin) error {
		if asked[t.sha] {
			return nil
		}
		asked[t.sha] = true
		if err := need(t.under); err != nil {
			return err
		}
		pairs = append(pairs, [2]string{treeOf[t.under], t.tree})
		return nil
	}
	for _, p := range leading {
		if err := ask(p.commit); err != nil {
			return "", 0, err
		}
		for _, t := range p.with {
			if err := ask(*t); err != nil {
				return "", 0, err
			}
		}
	}
	edits, err := treeLineEdits(repo, pairs)
	if err != nil {
		return "", 0, err
	}
	key := func(t twin) string { return edits[[2]string{treeOf[t.under], t.tree}] }
	for _, p := range leading {
		want := key(p.commit)
		var match *twin
		for _, t := range p.with {
			if !t.used && want != "" && key(*t) == want {
				match = t
				break
			}
		}
		if match == nil {
			break
		}
		match.used = true
		base, copies = p.commit.sha, copies+1
	}
	return base, copies, nil
}

// commitIdentity is a raw commit's author line and its message, the parts a rewrite of the commit
// keeps: its ID, parent, tree, committer and signature all change.
func commitIdentity(raw []byte) (string, bool) {
	headers, message, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		return "", false
	}
	for _, line := range bytes.Split(headers, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("author ")) {
			return string(line) + "\x00" + string(message), true
		}
	}
	return "", false
}

// LineEditArgs are the `git diff` options under which a change is read as its line edits alone, and
// LineEditLine says which lines of that output are kept: all but the line numbers and blob names,
// which the same change has differently on another base. No driver, text conversion or rename
// detection takes part. forkctl's land check and ForkOwnBase must read a change the same way, so
// both use these.
var LineEditArgs = []string{"-U0", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--binary", "--full-index"}

// copyEditArgs is LineEditArgs with three lines of context instead of none.
func copyEditArgs() []string {
	args := make([]string, 0, len(LineEditArgs))
	for _, arg := range LineEditArgs {
		if arg == "-U0" {
			arg = "-U3"
		}
		args = append(args, arg)
	}
	return args
}

func LineEditLine(line string) bool {
	return !strings.HasPrefix(line, "@@") && !strings.HasPrefix(line, "index ")
}

// treeLineEdits is a digest of the line edits between each pair of trees, "" for a pair with none:
// each file's removed and added lines in order with three lines of context around them, its mode
// and binary content, and without line numbers or blob names, which the same change has
// differently on another base. No driver, text conversion or rename detection takes part. It reads
// as forkctl's lineEdits does, for many pairs at once, and with the context that one leaves out: a
// rebase changes the context of a change it keeps, and a rewrite of a commit keeps it.
func treeLineEdits(repo string, pairs [][2]string) (map[[2]string]string, error) {
	edits := make(map[[2]string]string, len(pairs))
	if len(pairs) == 0 {
		return edits, nil
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop() // a read that gave up stops git, which would else wait for its output to be taken
	cmd, err := forkspace.GitCommand(ctx, repo, append([]string{"diff-tree", "--stdin", "-p"}, copyEditArgs()...)...)
	if err != nil {
		return nil, err
	}
	var input bytes.Buffer
	for _, pair := range pairs {
		if !validAuditReopenHead(pair[0]) || !validAuditReopenHead(pair[1]) {
			return nil, fmt.Errorf("compare trees %q and %q: not object IDs", pair[0], pair[1])
		}
		input.WriteString(pair[0] + " " + pair[1] + "\n")
	}
	cmd.Stdin = &input
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(output, 1<<16)
	at := -1
	digest := sha256.New()
	wrote := false
	finish := func() {
		if at >= 0 {
			if wrote {
				edits[pairs[at]] = fmt.Sprintf("%x", digest.Sum(nil))
			} else {
				edits[pairs[at]] = ""
			}
		}
		digest.Reset()
		wrote = false
	}
	var readErr error
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			text := strings.TrimSuffix(line, "\n")
			// Git answers the pairs in the order asked, each under a line that repeats the pair.
			if at+1 < len(pairs) && text == pairs[at+1][0]+" "+pairs[at+1][1] {
				finish()
				at++
			} else if at < 0 {
				readErr = errors.New("git diff-tree printed a change before any pair of trees")
				break
			} else if LineEditLine(text) {
				digest.Write([]byte(line))
				wrote = true
			}
		}
		if err != nil {
			break
		}
	}
	finish()
	if readErr != nil {
		stop()
		_ = cmd.Wait()
		return nil, readErr
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("git diff-tree: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if at != len(pairs)-1 {
		return nil, fmt.Errorf("git diff-tree answered %d of %d pairs of trees", at+1, len(pairs))
	}
	return edits, nil
}
