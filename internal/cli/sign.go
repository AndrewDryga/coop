package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Box commits are made unsigned (no key ever enters a box), so a remote that requires signed
// commits — a protected main, like many projects — rejects work a loop or an interactive box
// produced. `coop sign` signs the UNPUSHED range with your host key on the host, where your
// signing config lives. Only unsigned commits and their descendants need new IDs. The loop and
// box exit also sign, but never automatically rewrite a merge. No signing pass pushes.

// signBase resolves the base of the unpushed range: @{upstream} when the branch tracks one, else the
// explicit from ref (required with no upstream).
func signBase(repo, from string) (string, error) {
	base := from
	if base == "" {
		if u := forkspace.GitOut(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); u != "" {
			base = u
		} else {
			return "", ui.CommandFailed("Could not determine which commits to sign", "This branch has no upstream.",
				[2]string{"", "Use --from with the last commit you pushed."},
				[2]string{"Help:", "coop help sign"})
		}
	}
	if forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", base+"^{commit}") == "" {
		return "", ui.CommandFailed(fmt.Sprintf("No commit named %q", base), "Git cannot find it in this repository.",
			[2]string{"", "Use --from with a commit, branch or tag that exists, such as origin/main."},
			[2]string{"Help:", "coop help sign"})
	}
	return base, nil
}

// rangeCount is the number of commits in base..head.
func rangeCount(repo, base, head string) int {
	n := 0
	fmt.Sscanf(forkspace.GitOut(repo, "rev-list", "--count", base+".."+head), "%d", &n)
	return n
}

// signRangeBase bounds the rewrite to work descended from base. A loop iteration may amend its
// starting commit, making the old and new commits siblings; in that case their merge base is the
// last commit that must remain untouched. Unrelated histories are refused rather than guessed.
func signRangeBase(repo, base, head string) (string, error) {
	if forkspace.GitRun(repo, "merge-base", "--is-ancestor", base, head) == nil {
		return base, nil
	}
	common := strings.Fields(forkspace.GitOut(repo, "merge-base", "--all", base, head))
	if len(common) == 0 {
		return "", fmt.Errorf("cannot safely re-sign work from %s: it has no common base with %s", base, head)
	}
	if len(common) != 1 {
		return "", fmt.Errorf("cannot safely re-sign work from %s: it has multiple common bases with %s", base, head)
	}
	return common[0], nil
}

type signingPlan struct {
	commits []string // parents before children, only commits that need new IDs
	roots   []string // the first affected commit on each independent line of work
	count   int      // all commits in the original range, including untouched ones
}

// Keep the original exclusion throughout. Moving base to the last signed commit
// can bring published commits on a merge's other side back into the range.
func planSigning(repo, base, head string, allowMerges bool) (signingPlan, error) {
	out, err := gitOutputBytes(repo, "rev-list", "--reverse", "--topo-order", "--header", base+".."+head)
	if err != nil {
		return signingPlan{}, fmt.Errorf("read the commits in %s..%s: %w", base, head, err)
	}
	var plan signingPlan
	changed := make(map[string]bool)
	for record := range strings.SplitSeq(string(out), "\x00") {
		id, raw, _ := strings.Cut(record, "\n")
		if id == "" {
			continue
		}
		plan.count++
		c, err := parseSigningCommit(id, raw)
		if err != nil {
			return signingPlan{}, err
		}
		inherited := slices.ContainsFunc(c.parents, func(p string) bool { return changed[p] })
		if !inherited {
			if c.signed {
				continue
			}
			plan.roots = append(plan.roots, id)
		}
		if c.mergeTag {
			// commit-tree cannot reproduce the signed tag embedded in this commit.
			return signingPlan{}, fmt.Errorf("cannot sign merge %.12s without losing its embedded tag signature", id)
		}
		if len(c.parents) > 1 && !allowMerges {
			return signingPlan{}, automaticMergeRefusal()
		}
		changed[id] = true
		plan.commits = append(plan.commits, id)
	}
	return plan, nil
}

func automaticMergeRefusal() error {
	return ui.CommandFailed("Could not sign these commits", "Automatic signing stopped at a merge commit.",
		[2]string{"", "Review the branch, then run coop sign to include the merge."},
		[2]string{"Help:", "coop help sign"})
}

// Every affected commit descends from at least one root. A push on either
// side of a merge must stop the whole pass, even while waiting for a key.
func refusePushedRewrite(repo, branchRef string, roots []string) error {
	branch := strings.TrimPrefix(branchRef, "refs/heads/")
	upstream := forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", branch+"@{upstream}^{commit}")
	if upstream == "" {
		return nil
	}
	var exitErr *exec.ExitError
	for _, commit := range roots {
		switch err := forkspace.GitRun(repo, "merge-base", "--is-ancestor", commit, upstream); {
		case err == nil:
			return pushedCommitRefusal(forkspace.GitOut(repo, "rev-parse", "--short", commit),
				forkspace.GitOut(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", branch+"@{upstream}"))
		case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
			continue
		default:
			return fmt.Errorf("check whether %s is already pushed: %w", commit, err)
		}
	}
	return nil
}

// A merge can start without moving the branch or changing the index.
// Check before asking for a key and again after the signer returns.
func checkSigningTarget(repo, branchRef string, roots []string) error {
	if err := refusePushedRewrite(repo, branchRef, roots); err != nil {
		return err
	}
	if err := forkspace.CheckGitPublication(repo); err != nil {
		return ui.CommandFailed("Could not sign these commits", sentence(ui.SafeInline(firstLine(err))),
			[2]string{"", "Check git status and finish any pending Git operation, then run coop sign again."})
	}
	return nil
}

// pushedCommitRefusal names the unsigned commit the upstream already has. `coop sign` with no
// --from starts at the upstream, so it signs what is left without touching pushed history.
func pushedCommitRefusal(commit, upstream string) error {
	return ui.CommandFailed("Could not sign without rewriting pushed history",
		fmt.Sprintf("Commit %s is not signed and is already pushed to %s.", commit, upstream),
		[2]string{"", "To sign only the commits you have not pushed, run coop sign."},
		[2]string{"Help:", "coop help sign"})
}

// commitSigned reports whether a raw commit object carries a signature: a gpgsig header, or
// gpgsig-sha256 in a SHA-256 repository. Only the header counts, since a message line can say
// anything. The signature is not verified: git's %G? reads a signed SSH commit as unsigned when no
// allowedSignersFile is set. A signed commit keeps its ID unless a parent changes.
func commitSigned(raw string) bool {
	header, _, _ := strings.Cut(raw, "\n\n")
	for _, line := range strings.Split(header, "\n") {
		if strings.HasPrefix(line, "gpgsig ") || strings.HasPrefix(line, "gpgsig-sha256 ") {
			return true
		}
	}
	return false
}

// Automatic signing stays within the linear work of the box or loop. Only
// an explicit Sign can authorize rewriting a merge and its other line of work.
func (a *app) signUnpushed(repo, base string) (int, error) {
	return a.signRange(repo, base, false)
}

// signRange rebuilds commits directly from Git objects. Neither the index nor
// working files participate, and the branch moves once by compare-and-swap.
func (a *app) signRange(repo, base string, allowMerges bool) (int, error) {
	return a.signRangeWithReview(repo, base, allowMerges, nil, box.SessionCommits{})
}

func (a *app) signWorker(repo, base string, plan tasks.PendingReviewPlan) (int, error) {
	return a.signRangeWithReview(repo, base, false, &plan, box.SessionCommits{})
}

func (a *app) signRangeWithReview(repo, base string, allowMerges bool, review *tasks.PendingReviewPlan, session box.SessionCommits) (int, error) {
	branchRef := forkspace.GitOut(repo, "symbolic-ref", "--quiet", "HEAD")
	if !strings.HasPrefix(branchRef, "refs/heads/") {
		return 0, ui.CommandFailed("Could not sign these commits", "No branch is checked out.",
			[2]string{"", "Check out the branch you want to sign."})
	}
	oldHead := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if session.Tip != "" && (branchRef != session.Branch || oldHead != session.Tip || base != session.Base) {
		return 0, errors.New("the session branch moved before signing")
	}
	resolvedBase := forkspace.GitOut(repo, "rev-parse", "--verify", base+"^{commit}")
	if oldHead == "" || resolvedBase == "" {
		return 0, fmt.Errorf("cannot resolve signing range %s..HEAD", base)
	}
	replacements, err := forkspace.ObserveReplacements(context.Background(), repo)
	if err != nil {
		return 0, fmt.Errorf("check Git replacements before signing: %w", err)
	}
	base, err = signRangeBase(repo, resolvedBase, oldHead)
	if err != nil {
		return 0, err
	}
	plan, err := planSigning(repo, base, oldHead, allowMerges)
	if err != nil || len(plan.commits) == 0 {
		return 0, err
	}
	if err := checkSigningTarget(repo, branchRef, plan.roots); err != nil {
		return 0, err
	}

	// Ctrl-C at a passphrase prompt must still remove the scratch folder: the signals are held for
	// this pass and stop git through ctx, so the deferred cleanup runs.
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	tempRoot, err := forkspace.GitScratchDir(repo)
	if err != nil {
		return 0, fmt.Errorf("create signing scratch: %w", err)
	}
	defer os.RemoveAll(tempRoot)
	copies := make(map[string]string, len(plan.commits))
	signArgs := forkspace.TrustedSignArgs()
	for _, commit := range plan.commits {
		signed, err := resignCommit(ctx, repo, tempRoot, commit, copies, signArgs)
		if err != nil {
			return 0, err
		}
		copies[commit] = signed
	}
	// Each copy was checked against its own original. A count also catches
	// two formerly distinct siblings becoming the same signed object.
	newHead := copies[oldHead]
	if newHead == "" || rangeCount(repo, base, newHead) != plan.count {
		return 0, errors.New("re-signing changed the commit count; refusing to update the branch")
	}
	if err := os.RemoveAll(tempRoot); err != nil {
		return 0, fmt.Errorf("remove signing scratch before updating the branch: %w", err)
	}
	// This is coop's own host-side ref mutation: the same per-worktree ref-authority lock that
	// guards the work loop's validate→consume window guards this compare-and-swap too, so a signing
	// rewrite can never land in the middle of another controller's window (and vice versa) — coop
	// never trips its own compare-and-swap. Acquired only for this short tail, never the signing above.
	release, lockErr := tasks.LockRefAuthority(a.cfg, repo)
	if lockErr != nil {
		return 0, fmt.Errorf("lock the branch before applying signed commits in %s: %w", repo, lockErr)
	}
	defer release()
	if a.beforeSignRefUpdate != nil {
		a.beforeSignRefUpdate(repo, branchRef, oldHead, newHead)
	}
	if currentRef := forkspace.GitOut(repo, "symbolic-ref", "--quiet", "HEAD"); currentRef != branchRef {
		return 0, ui.CommandFailed("Could not apply the signed commits", "The branch changed while co:op was signing.",
			[2]string{"", "Review the current branch before running coop sign again."})
	}
	// Signing took seconds, or minutes at a pinentry prompt, and a push in that window must not
	// be rewritten either: read the upstream again under the lock, just before the swap.
	if err := checkSigningTarget(repo, branchRef, plan.roots); err != nil {
		return 0, err
	}
	current, err := forkspace.ObserveReplacements(ctx, repo)
	if err != nil {
		return 0, fmt.Errorf("recheck Git replacements before applying signed commits: %w", err)
	}
	if current != replacements {
		return 0, ui.CommandFailed("Could not apply the signed commits", "Git replacements changed while co:op was signing.",
			[2]string{"", "Review the replacements before running coop sign again."})
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if review != nil {
		if err := tasks.PrepareWorkerSigning(*review, oldHead, newHead); err != nil {
			return 0, err
		}
	}
	if err := session.PrepareSigning(oldHead, newHead); err != nil {
		return 0, err
	}
	// Once started, finish the swap and carry any reopened reviews even if
	// the signer is interrupted. A killed Git may already have moved the ref.
	if err := forkspace.GitRefCommand(context.Background(), repo, "update-ref", "-m", forkspace.ResignReflogMessage, branchRef, newHead, oldHead).Run(); err != nil {
		return 0, ui.CommandFailed("Could not apply the signed commits", "The branch changed while co:op was signing.\n"+err.Error(),
			[2]string{"", "Review the current branch before running coop sign again."})
	}
	// A task the final review reopened records by ID the commits its rework must keep, and this pass
	// may have replaced them with signed copies.
	if err := tasks.CarryReopenedReviewsAfterSigning(repo, oldHead); err != nil {
		ui.Warn("signed the commits, but could not move a reopened task's review authority to them: %v", err)
	}
	return len(plan.commits), nil
}

// signingFailure is the signing rebase itself failing: a missing or locked key, an unreachable
// agent, a declined passphrase prompt. It is the one failure the Git signing setup explains, so it
// is the one that gets advice about that setup. Its message is the wrapped error's, unchanged.
type signingFailure struct{ err error }

func (f signingFailure) Error() string { return f.err.Error() }
func (f signingFailure) Unwrap() error { return f.err }

// signedContent is what re-signing must keep of a commit: its tree, author line, encoding and
// message bytes. The parent, committer and signature are what change.
type signedContent struct{ tree, author, encoding, message string }

type signingCommit struct {
	signedContent
	parents          []string
	signed, mergeTag bool
}

func readSignedContent(repo, commit string) (signingCommit, error) {
	raw, err := gitOutputBytes(repo, "cat-file", "commit", commit)
	if err != nil {
		return signingCommit{}, fmt.Errorf("read commit %s: %w", commit, err)
	}
	return parseSigningCommit(commit, string(raw))
}

// rev-list --header indents the message. Use it only to plan the rewrite,
// then read the exact message bytes from cat-file for the signature.
func parseSigningCommit(commit, raw string) (signingCommit, error) {
	header, message, _ := strings.Cut(raw, "\n\n")
	c := signingCommit{signed: commitSigned(raw)}
	c.message = message
	for i, line := range strings.Split(header, "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			switch key {
			case "parent":
				// Git reads parents only immediately after the tree header.
				if i != len(c.parents)+1 || len(value) != len(commit) {
					return signingCommit{}, fmt.Errorf("invalid parent in commit %s", commit)
				}
				c.parents = append(c.parents, value)
			case "mergetag":
				c.mergeTag = true
			case "tree":
				c.tree = value
			case "author":
				c.author = value
			case "encoding":
				c.encoding = value
			}
		}
	}
	if c.tree == "" || c.author == "" {
		return signingCommit{}, fmt.Errorf("commit %s has no tree or author", commit)
	}
	return c, nil
}

// Preserve parent order, including parents outside the range. Only replace
// a parent when this very pass signed it.
func resignCommit(ctx context.Context, repo, scratch, commit string, copies map[string]string, signArgs []string) (string, error) {
	old, err := readSignedContent(repo, commit)
	if err != nil {
		return "", err
	}
	// "Name <email> <seconds> <zone>": git's ident line, split where commit-tree reads it back.
	lt, gt := strings.IndexByte(old.author, '<'), strings.LastIndexByte(old.author, '>')
	if lt < 0 || gt < lt {
		return "", fmt.Errorf("commit %s has an author git cannot read", commit)
	}
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+strings.TrimSuffix(old.author[:lt], " "),
		"GIT_AUTHOR_EMAIL="+old.author[lt+1:gt],
		"GIT_AUTHOR_DATE="+strings.TrimSpace(old.author[gt+1:]))
	messageFile := filepath.Join(scratch, "message")
	if err := os.WriteFile(messageFile, []byte(old.message), 0o600); err != nil {
		return "", fmt.Errorf("write commit message for signing: %w", err)
	}
	args := slices.Clone(signArgs)
	if old.encoding != "" {
		args = append(args, "-c", "i18n.commitEncoding="+old.encoding)
	}
	args = append(args, "commit-tree", "-S")
	for i, parent := range old.parents {
		if replacement, ok := copies[parent]; ok {
			old.parents[i] = replacement
		}
		args = append(args, "-p", old.parents[i])
	}
	args = append(args, "-F", messageFile, old.tree)
	signed, err := gitSignOut(ctx, os.Stderr, repo, env, args...)
	if err != nil {
		return "", signingFailure{fmt.Errorf("could not re-sign %s: %w", commit, err)}
	}
	kept, err := readSignedContent(repo, signed)
	if err != nil {
		return "", err
	}
	if !kept.signed || kept.signedContent != old.signedContent || !slices.Equal(kept.parents, old.parents) {
		return "", fmt.Errorf("could not verify the signed copy of %s; refusing to update the branch", commit)
	}
	return signed, nil
}

// shouldSignOnExit decides whether an interactive/run box's exit should trigger a host-side re-sign
// of the commits it made: only when you sign by default and it's NOT a fork (fork-merge re-signs at
// land). Dirty state is safe because signUnpushed never operates in the active checkout. Pure.
func shouldSignOnExit(isFork, wantsSigning bool) bool {
	return wantsSigning && !isFork
}

// signOnBoxExit re-signs the commits a box made this session (preHead..HEAD) with your host key,
// after the box has exited. Scoped to the SESSION range — not @{upstream}..HEAD — so it signs
// exactly what this box produced and needs no upstream; a session that made no commits is a no-op.
// Best-effort: it never blocks teardown. Forks are skipped because merge-time signing owns them.
func (a *app) signOnBoxExit(repo, preHead string, isFork bool) {
	if repo == "" || preHead == "" || preHead == forkspace.GitOut(repo, "rev-parse", "HEAD") {
		return // no repo, or the session made no commit → nothing to sign
	}
	if !shouldSignOnExit(isFork, forkspace.WantsSigning()) {
		return
	}
	a.noteSigned(a.signUnpushed(repo, preHead))
}

func (a *app) signSession(repo string, commits box.SessionCommits) {
	if commits.Base == "" || commits.Base == commits.Tip || !forkspace.WantsSigning() {
		return
	}
	a.noteSigned(a.signRangeWithReview(repo, commits.Base, false, nil, commits))
}

func (a *app) noteSigned(n int, err error) {
	if err != nil {
		// A warning, not a failure: the session's work is committed either way. The cause is the
		// host signing operation's own — a branch that moved, pushed history, a key problem — and
		// it is carried verbatim. Only the signing rebase failing is about the Git signing setup;
		// every other cause names its own next step or has none to name.
		action := ""
		if errors.As(err, new(signingFailure)) {
			action = "Run coop sign after fixing your Git signing setup."
		}
		ui.Warning("Could not sign this session's commits", err.Error(), action)
	} else if n > 0 {
		ui.Note("signed %s with your host key", ui.Count(n, "commit"))
	}
}

// headUnsigned reports whether HEAD carries NO signature header (see commitSigned). One bounded
// git call.
func headUnsigned(repo string) bool {
	obj := forkspace.GitOut(repo, "cat-file", "commit", "HEAD")
	return obj != "" && !commitSigned(obj)
}

// cmdSign re-signs the current branch's unpushed commits with your host signing key — for a remote
// (a protected main) that requires signatures, since box commits are unsigned. Never pushes, never
// rewrites pushed history.
func (a *app) cmdSign(args []string) (int, error) {
	from := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--from":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return 2, ui.MissingOptionValue("--from", "coop sign", "coop sign --from origin/main")
			}
			from, i = args[i+1], i+1
		case "-h", "--help":
			return helpForPath([]string{"sign"}, a.cfg, false)
		default:
			return 2, extraArgErr(args[i], "coop sign", "coop sign [--from <ref>]", []string{"--from"})
		}
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// Outside Git there is nothing to sign, and the missing upstream the range check would report
	// next sends the reader looking for a branch that cannot exist.
	if _, inGit, err := forkspace.RepositoryRoot(repo); err == nil && !inGit {
		return 1, ui.CommandFailed("Could not sign commits", "This folder is not a Git repository.",
			[2]string{"", "Run coop sign inside the repository whose commits you want to sign."},
			[2]string{"Help:", "coop help sign"})
	}
	base, err := signBase(repo, from)
	if err != nil {
		return 1, err
	}
	n, err := a.signRange(repo, base, true)
	if err != nil {
		return -1, err
	}
	// An explicit --from is TRUSTED on a branch with no upstream: those commits may well be pushed
	// already, so the result counts commits and says which reference they follow. Only the default
	// range — git's own @{upstream}..HEAD — has the evidence to call them unpushed.
	if n == 0 {
		// Nothing was rewritten: the range is empty, or every commit in it is already signed.
		signed := rangeCount(repo, base, "HEAD") > 0
		switch {
		case from != "" && signed:
			ui.Note("Every commit after %s is already signed.", from)
		case from != "":
			ui.Note("No commits after %s to sign.", from)
		case signed:
			ui.Note("Every unpushed commit is already signed.")
		default:
			ui.Note("No unpushed commits to sign.")
		}
		return 0, nil
	}
	if from != "" {
		ui.OK("Signed %s with your host key", ui.Count(n, "commit"))
		return 0, nil
	}
	ui.OK("Signed %s with your host key", ui.Count(n, "unpushed commit"))
	return 0, nil
}
