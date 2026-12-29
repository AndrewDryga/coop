package forkctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// gitFetchInto imports only the named branch's commit. Git's short fetch
// refspec also matches tags, and a destination refspec follows symbolic refs.
// A rebase can move the review branch backwards, but only from the tip we saw.
func gitFetchInto(repo, ws, name string) error {
	tip, err := reviewForkTip(ws, name)
	if err != nil {
		if refusal := requireForkBranch(ws, name); refusal != nil {
			return refusal
		}
		return err
	}
	ref := "refs/heads/review/" + name
	old, err := reviewDestination(repo, ref, len(tip))
	if err != nil {
		return err
	}
	ctx := context.Background()
	if err := forkspace.GitFetchPinnedContext(ctx, ws, repo, tip); err != nil {
		return err
	}
	if current, err := reviewForkTip(ws, name); err != nil || current != tip {
		return errors.Join(fmt.Errorf("fork %s changed while fetching it", name), err)
	}
	// A checkout of the review branch would do the same as one of the project's own.
	if err := forkspace.CheckLFSSizes(ctx, repo, tip); err != nil {
		return err
	}
	if busy, err := forkspace.ReviewBranchInUse(ctx, repo, ref); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("cannot update %s while it is checked out or in use", ref)
	}
	if old != tip && strings.Trim(old, "0") != "" {
		if own, err := forkspace.ReviewBranchHasOwnCommits(ctx, repo, ws, old); err != nil {
			return err
		} else if own {
			return ownReviewBranchError(name)
		}
	}
	cmd := forkspace.GitRefCommand(ctx, repo, "update-ref", "--no-deref", ref, tip, old)
	if err := cmd.Run(); err != nil {
		if branch := reviewRefBlocker(repo, name); branch != "" {
			return ui.CommandFailed("Your branch "+ui.SafeInline(branch)+" is in the way of fork "+name,
				"co:op puts the fork's commits on a branch named review/"+name+", and Git cannot hold both names. Nothing changed.",
				[2]string{"Rename your branch, then try again:", ui.ShellLine([]string{"git", "branch", "-m", branch, strings.ReplaceAll(branch, "/", "-") + "-mine"})})
		}
		return fmt.Errorf("update %s from the reviewed tip: %w", ref, err)
	}
	return nil
}

// RefuseOwnReviewBranch refuses to make fork name while the project has a branch review/<name> with
// commits the checked out branch lacks: the fork's clone would hold them too, and nothing could tell
// them from the fork's own once the fork is deleted, which deletes the branch. ws is the fork about
// to be replaced, whose commits do not count, or "".
func RefuseOwnReviewBranch(repo, name, ws string) error {
	tip := forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+name)
	if tip == "" {
		return nil
	}
	if own, err := forkspace.ReviewBranchHasOwnCommits(context.Background(), repo, ws, tip); err != nil {
		return err
	} else if own {
		return ownReviewBranchError(name)
	}
	return nil
}

func ownReviewBranchError(name string) error {
	return ui.CommandFailed("Your branch review/"+name+" has commits of its own",
		"co:op puts fork "+name+"'s commits on a branch with that name and deletes it with the fork, so yours would be lost. Nothing changed.",
		[2]string{"Rename your branch, then try again:", renameReviewBranch(name)})
}

func renameReviewBranch(name string) string {
	return "git branch -m review/" + name + " " + name + "-mine"
}

// reviewRefBlocker names the branch Git cannot hold beside review/<name>: one named review, or one
// below review/<name>/. "" when there is none.
func reviewRefBlocker(repo, name string) string {
	return forkspace.GitOut(repo, "for-each-ref", "--count=1", "--format=%(refname:lstrip=2)",
		"refs/heads/review", "refs/heads/review/"+name+"/")
}

func reviewDestination(repo, ref string, width int) (string, error) {
	var exit *exec.ExitError
	_, err := forkspace.GitOutErr(repo, "symbolic-ref", "--quiet", ref)
	if err == nil {
		return "", fmt.Errorf("cannot update %s because it is a symbolic reference", ref)
	}
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return "", err
	}
	old, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref)
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return strings.Repeat("0", width), nil
	}
	if err != nil || !forkspace.ValidObjectID(old) {
		return "", errors.Join(fmt.Errorf("cannot read %s", ref), err)
	}
	return old, nil
}

// requireForkBranch refuses a fork folder with no branch named after the fork. The fork's agent
// can rename or delete that branch, and Git's own refusal to fetch it does not say so.
func requireForkBranch(ws, name string) error {
	if _, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+name); err == nil {
		return nil
	}
	return ui.CommandFailed(
		fmt.Sprintf("Fork %q has no branch named %s", name, name),
		"co:op reads a fork's commits from the branch named after it.",
		[2]string{"Its commits:", ForkGitCommand(ws, "log", "--oneline", "-5")},
		[2]string{"Keep its work on a branch:", ForkGitCommand(ws, "switch", "-c", name)},
		[2]string{"Or delete the fork:", "coop fork rm " + name},
	)
}

// forkReviewCandidate is a disposable, rebased view of a fork. base remains the parent commit the
// clone captured; name is the candidate branch. The caller owns cleanup whenever dir is non-empty.
//
// sessionsvc.reviewScratch is its deliberate near-twin — same scaffold, opposite anchor: this one
// PREVIEWS against the parent's current HEAD, that one rebuilds a CAPTURED intent and verifies it.
// Assessed and kept separate; read .agent/kb/fork-review-scratch-two-copies.md before merging them.
type forkReviewCandidate struct {
	dir      string
	base     string
	target   string // full symbolic parent reference, or HEAD when detached
	name     string
	tip      string // the fork's own tip, before the rebase gave its commits ids that exist only here
	conflict bool
	// conflictFiles is the paths the rebase stopped on, read before it was aborted.
	conflictFiles []string
}

// conflictCause says where the fork's commits conflict, when the rebase named files, and that no
// check ran.
func (g forkReviewGate) conflictCause() string {
	if len(g.conflictFiles) == 0 {
		return "Project checks did not run."
	}
	return "Its commits conflict in " + conflictFilesWords(g.conflictFiles) + ". Project checks did not run."
}

type forkReviewGateOutcome uint8

const (
	forkReviewGateUnchecked forkReviewGateOutcome = iota
	forkReviewGateNone
	forkReviewGateGreen
	forkReviewGateRed
	forkReviewGateConflict
	forkReviewGateChanged // the checks passed, and left the temporary copy different from the fork's commits
)

func (o forkReviewGateOutcome) exitCode() int {
	if o == forkReviewGateRed || o == forkReviewGateConflict || o == forkReviewGateChanged {
		return 1
	}
	return 0
}

// forkReviewGate is what the dossier says of the project's checks: how they ended, the checks the
// project sets, how each one ended when they ran, and the files they changed when that is how they
// ended.
type forkReviewGate struct {
	outcome    forkReviewGateOutcome
	configured bool
	checks     []gateCheck
	results    []checkResult
	changed    []string
	// rebase says the conflict is of the fork's reviewed commits, and its loop rebases them and
	// reviews the result (recordReviewConflict).
	rebase bool
	// isolated says the fork is an isolated one, whose conflict no loop rebases; conflictFiles is the
	// files the rebase in the review's copy stopped on, for any fork.
	isolated      bool
	conflictFiles []string
}

// checkLines says how each named check ended, one line each, led by the given marks. The
// one-command form has none: its verdict says it all.
func (g forkReviewGate) checkLines(passed, failed string) []string {
	run := checkRun{results: g.results}
	if !run.named() {
		return nil
	}
	lines := make([]string, 0, len(g.results))
	for _, result := range g.results {
		lines = append(lines, result.line(passed, failed))
	}
	return lines
}

// checkCause is checkLines as more lines of a block's cause, which is plain text.
func (g forkReviewGate) checkCause() string {
	lines := g.checkLines("✓", "✗")
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

func (c forkReviewCandidate) cleanup() { _ = os.RemoveAll(c.dir) }

func (c forkReviewCandidate) detachBase() error {
	return forkspace.GitDetach(context.Background(), c.dir, c.base)
}

// Read both from a single metadata snapshot. Switching branches at the same
// commit changes which branch a person would think the review applies to.
func reviewParent(repo string) (string, string, error) {
	pair, err := observed(repo, "rev-parse", "HEAD", "--symbolic-full-name", "HEAD")
	base, target, ok := strings.Cut(pair, "\n")
	if err != nil || !ok || !forkspace.ValidObjectID(base) || target == "" || strings.Contains(target, "\n") {
		return "", "", errors.Join(errors.New("cannot read parent HEAD for review"), err)
	}
	return base, target, nil
}

func (c forkReviewCandidate) parentBranch() string {
	return strings.TrimPrefix(c.target, "refs/heads/")
}

func reviewForkTip(repo, name string) (string, error) {
	ref := "refs/heads/" + name
	commit, err := observed(repo, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil || !forkspace.ValidObjectID(commit) {
		return "", errors.Join(fmt.Errorf("cannot read review commit for %s", ref), err)
	}
	return commit, nil
}

func (c forkReviewCandidate) checkSources(repo, ws string) error {
	base, target, err := reviewParent(repo)
	if err != nil || base != c.base || target != c.target {
		return errors.Join(errors.New("parent changed during review. Run the review again"), err)
	}
	tip, err := reviewForkTip(ws, c.name)
	if err != nil || tip != c.tip {
		return errors.Join(errors.New("fork changed during review. Run the review again"), err)
	}
	return nil
}

// Pin both inputs before copying. Local clones can hardlink parent objects into
// the writable check tree. Use the same independent transfer as session review.
// Preview rebases stay unsigned to avoid prompting for a signing key.
func prepareForkReviewCandidate(cfg *config.Config, repo, ws, name string) (c forkReviewCandidate, err error) {
	c.dir, err = box.PrivateReviewDir(cfg, repo, ws)
	if err != nil {
		return c, err
	}
	keep := false
	defer func() {
		if !keep {
			c.cleanup()
			c = forkReviewCandidate{}
		}
	}()
	ctx := context.Background()
	c.name = name
	if c.base, c.target, err = reviewParent(repo); err != nil {
		return c, err
	}
	if c.tip, err = reviewForkTip(ws, name); err != nil {
		return c, err
	}
	if err = forkspace.GitClonePinnedContext(ctx, repo, c.dir, c.base); err != nil {
		return c, fmt.Errorf("clone parent into review scratch: %w", err)
	}
	if err = forkspace.PropagateGitIdentity(repo, c.dir); err != nil {
		return c, fmt.Errorf("prepare review scratch Git identity: %w", err)
	}
	// The fork can have the same name as the parent's current branch.
	if err = c.detachBase(); err != nil {
		return c, fmt.Errorf("detach review scratch base: %w", err)
	}
	if err = forkspace.GitFetchPinnedContext(ctx, ws, c.dir, c.tip); err != nil {
		return c, fmt.Errorf("fetch fork into review scratch: %w", err)
	}
	if err = forkspace.GitRefCommand(ctx, c.dir, "update-ref", "refs/heads/"+name, c.tip).Run(); err != nil {
		return c, fmt.Errorf("set review branch: %w", err)
	}
	// As the merge does, replay only the fork's own commits when it still holds copies of commits
	// the branch has rewritten: the gate then checks what the merge would land.
	upstream := []string{c.base}
	if own := forkOwnBase(repo, "refs/heads/review/"+name); own != "" && c.base == forkspace.GitOut(repo, "rev-parse", "HEAD") &&
		c.tip == forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+name) {
		upstream = []string{"--onto", c.base, own}
	}
	if _, err = forkGitOut(c.dir, append(append([]string{"rebase"}, upstream...), name)...); err != nil {
		// The abort forgets which paths did not merge, so they are read first.
		c.conflictFiles = isolatedConflictFiles(context.Background(), c.dir)
		if _, abortErr := forkGitOut(c.dir, "rebase", "--abort"); abortErr != nil {
			return c, fmt.Errorf("rebase review scratch failed and abort failed: %v; %w", err, abortErr)
		}
		c.conflict = true
	}
	// Read again on purpose: the fork or the parent can move while the copy is made and rebased.
	if err = c.checkSources(repo, ws); err != nil {
		return c, err
	}
	keep = true
	return c, nil
}

// recordReviewConflict keeps a gated review's conflict for the fork's loop and listing, which
// otherwise learn of one only from a refused merge, and reports whether the loop rebases this fork:
// its reviewed commits have an open request to rebase them onto the parent and review the result.
// It records only what the temporary copy rebased: the fork still on the tip the copy fetched and
// the parent still on the commit it cloned. A fork with no reviewed work, or with commits newer
// than its review, gets no record: its loop has other work first. The record is one of Coop's own
// fork records, so the review still changes neither the checkout nor the fork.
func recordReviewConflict(repo, ws, name string, candidate forkReviewCandidate) bool {
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		return false
	}
	if forkspace.GitOut(ws, "rev-parse", "HEAD") == candidate.tip && forkspace.GitOut(repo, "rev-parse", "HEAD") == candidate.base {
		// A record that cannot be written leaves the review as it was without one: the conflict is
		// still reported, and a merge finds it again.
		_, _ = tasks.RecordForkReviewConflict(repo, identity, candidate.tip, candidate.base, candidate.parentBranch())
	}
	return forkNeedsRebase(repo, name)
}

// closeReviewedConflict is recordReviewConflict's other half: the temporary copy rebased with no
// conflict, so a conflict an earlier merge recorded for the fork's reviewed commits no longer holds
// for the fork tip the copy fetched on the parent commit it cloned, and the listing stops showing
// it. Whether the checks then pass does not matter to that. A request that cannot be closed stays
// as it was: the next merge or loop decides again.
func closeReviewedConflict(repo, name string, candidate forkReviewCandidate) {
	if identity, ok, err := forkspace.ReadGeneration(repo, name); err == nil && ok {
		_, _ = tasks.CloseForkCandidateConflictAfterReview(repo, identity, candidate.tip, candidate.base)
	}
}

func (c *Control) ForkReview(args []string) (int, error) {
	const usage = "coop fork review <name> [<options>]"
	stat, tool, open, gate, asJSON := false, false, false, false, false
	var pos []string
	for i, x := range args {
		switch x {
		case "--blob":
			if len(args) != 3 || i != 1 {
				return 2, &ui.UsageError{
					Headline: "Use --blob with a full object ID and no other options",
					Rows:     [][2]string{{"Usage:", "coop fork review <name> --blob <full-id>"}},
				}
			}
			return c.ReadForkObject(args[0], "blob", args[2])
		case "--stat":
			stat = true
		case "--tool":
			tool = true
		case "--open":
			open = true
		case "--gate":
			gate = true
		case "--json":
			asJSON = true
		default:
			if strings.HasPrefix(x, "-") {
				return 2, ui.UnknownOptionAmong(x, "coop fork review", []string{"--stat", "--tool", "--open", "--gate", "--json", "--blob"})
			}
			pos = append(pos, x)
		}
	}
	name, err := oneForkName("review", usage, pos)
	if err != nil {
		return 2, err
	}
	if name == "" {
		return 2, ui.MissingArgument("fork name", "coop fork review", usage)
	}
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork review")
	}
	if gate && open {
		conflict := ui.ConflictingOptions("--gate", "--open", "coop fork review")
		conflict.Cause = "Use --gate with --stat or --tool, so co:op can remove the review's temporary copy reliably."
		return 2, conflict
	}
	for _, option := range []struct {
		flag string
		set  bool
	}{{"--tool", tool}, {"--open", open}} {
		if flag := option.flag; asJSON && option.set {
			conflict := ui.ConflictingOptions("--json", flag, "coop fork review")
			conflict.Cause = "--json prints the review for a program to read; " + flag + " opens it for a person."
			return 2, conflict
		}
	}
	// With --json each check's output goes into the review it prints, and to stderr as it arrives.
	if asJSON {
		c.gateOutput = os.Stderr
		defer func() { c.gateOutput = nil }()
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	ws, refusal := ForkWorkspace(repo, name)
	if refusal != nil {
		return 2, refusal
	}
	if identity, isolated, err := isolatedForkIdentity(repo, name); err != nil {
		return 1, err
	} else if isolated {
		return c.forkReviewIsolated(repo, ws, name, identity, stat, tool, open, gate, asJSON)
	}
	// Before the review reads the fork, so what it records is never of a later fork with this name.
	identity, _, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, err
	}
	identity.Name = name // empty for a fork without a generation
	checks, err := c.gateFor(repo)
	if err != nil {
		return -1, err
	}
	reviewRepo, ref := repo, "refs/heads/review/"+name
	var into string
	var commits string // the fork's own commits, which a person can look up afterwards
	outcome := forkReviewGateUnchecked
	var changed, conflictFiles []string
	var results []checkResult
	loopRebases := false
	if gate {
		candidate, err := prepareForkReviewCandidate(c.cfg, repo, ws, name)
		if err != nil {
			return -1, err
		}
		defer candidate.cleanup()
		reviewRepo, ref = candidate.dir, "refs/heads/"+candidate.name
		into = candidate.parentBranch()
		// The copy's commits are the fork's rebased onto the parent, with new ids that exist nowhere
		// once the copy is gone, so the dossier lists the fork's own, as the review without --gate does.
		commits = candidate.base + ".." + candidate.tip
		if own := forkOwnBase(repo, "refs/heads/review/"+name); own != "" {
			commits = own + ".." + candidate.tip
		}
		subject := checkSubject{fork: name, commit: candidate.tip, base: candidate.base, preview: &candidate}
		pinnedCandidateHead := ""
		if candidate.conflict {
			outcome = forkReviewGateConflict
			conflictFiles = candidate.conflictFiles
		} else {
			candidateHead, candidateTree, identityErr := sessionsvc.ReviewGitIdentity(candidate.dir, ref)
			if identityErr != nil {
				return -1, fmt.Errorf("pin review scratch: %w", identityErr)
			}
			pinnedCandidateHead = candidateHead
			plan, gateErr := c.prepareGate(repo, checks)
			if gateErr != nil {
				return -1, gateErr
			}
			if plan.image == "" {
				outcome = forkReviewGateNone
			} else {
				run, mutated, files, gateErr := c.checkReviewCopy(repo, ws, plan, subject, candidateHead, candidateTree)
				if gateErr != nil {
					if len(run.results) > 0 && candidate.checkSources(repo, ws) == nil {
						run.green = false
						gateErr = errors.Join(gateErr, recordChecks(repo, true, candidate.base, subject, run))
					}
					return -1, fmt.Errorf("run review gate: %w", gateErr)
				}
				results = run.results
				switch {
				case !run.green:
					outcome = forkReviewGateRed
				case mutated:
					outcome, changed = forkReviewGateChanged, files
				default:
					outcome = forkReviewGateGreen
				}
			}
		}
		// The candidate branch stays at its rebased tip while HEAD returns to the captured parent base,
		// preserving the existing HEAD...ref dossier/diff contract inside the scratch clone.
		if err := candidate.detachBase(); err != nil {
			return -1, fmt.Errorf("detach review scratch after gate: %w", err)
		}
		if outcome != forkReviewGateConflict {
			if err := forkspace.GitRun(candidate.dir, "branch", "-f", candidate.name, pinnedCandidateHead); err != nil {
				return -1, fmt.Errorf("restore pinned review branch after gate: %w", err)
			}
		}
		if err := candidate.checkSources(repo, ws); err != nil {
			return -1, err
		}
		if candidate.conflict {
			loopRebases = recordReviewConflict(repo, ws, name, candidate)
			recordConflictRun(repo, candidate.base, subject, checks, conflictFiles)
		} else {
			closeReviewedConflict(repo, name, candidate)
		}
		if len(results) > 0 {
			run := checkRun{checks: checks, results: results, green: outcome == forkReviewGateGreen}
			if err := recordChecks(repo, true, candidate.base, subject, run); err != nil {
				ui.Warn("Could not record this check run of fork %s: %v", name, err)
			}
		}
	} else {
		if err := gitFetchInto(repo, ws, name); err != nil {
			return -1, fmt.Errorf("%s: git fetch: %w", name, err)
		}
		commits = forkLogRange(repo, ref)
		into = gitBranch(repo)
	}
	local, err := reviewLocalFiles(repo, ws, false)
	if err != nil {
		return -1, fmt.Errorf("inspect fork worktree: %w", err)
	}
	gateState := forkReviewGate{outcome: outcome, configured: len(checks) > 0, checks: checks, results: results, changed: changed, rebase: loopRebases, conflictFiles: conflictFiles}
	if asJSON {
		brief, err := readForkBrief(reviewRepo, repo, into, commits, name, ref, gateState)
		if err != nil {
			return -1, err
		}
		cost, _, _ := c.host.forkCost(ws)
		out := reviewJSONOut{local: local, cost: cost, ref: ref}
		if !stat {
			out.diffRepo = reviewRepo
		}
		if out.sparse, err = readSparseReview(repo, name, reviewRepo, ref); err != nil {
			return -1, err
		}
		if err := printReviewJSON(brief, out); err != nil {
			return -1, err
		}
		if !stat { // the app asks for the summary on its own, with nobody reading it
			RecordReviewedSparse(repo, identity)
		}
		return outcome.exitCode(), nil
	}
	// Into names the parent's branch: in the gated copy HEAD is detached, so it could only say "HEAD".
	if err := c.forkBriefAt(reviewRepo, repo, into, commits, name, ref, gateState); err != nil {
		return -1, err
	}
	local.report()
	if len(local.files) > 0 {
		fmt.Println(ui.AlertBlock(ui.For(os.Stdout), "Uncommitted fork changes",
			"Uncommitted changes are omitted from this review's counts and committed diff. Open the fork, commit intended work, then review again.",
			[2]string{"Open fork:", "coop fork open " + name}))
	}
	if s := c.host.costLine(ws); s != "" {
		ui.Note("  Reported cost: %s", s)
	}
	reviewSparse(repo, identity, name, reviewRepo, ref)
	finish := func(code int, err error) (int, error) {
		if err != nil || code != 0 {
			return code, err
		}
		return outcome.exitCode(), nil
	}

	switch {
	case open: // open the fork in your IDE; review via its SCM panel
		return c.openInEditor(ws, name)
	case tool: // hand the diff to your GLOBAL git difftool (diff.tool), forced via -c so a
		// repo-poisoned diff.tool / difftool.<tool>.cmd can't run on `coop fork review --tool`.
		if t := gitGlobalOut("diff.tool"); t != "" {
			cargs := []string{"-c", "diff.tool=" + t}
			// Pin the tool's command from global too (empty neutralizes any repo override and lets
			// git use the built-in for a known tool), so the repo can't redirect even a named tool.
			cargs = append(cargs, "-c", "difftool."+t+".cmd="+gitGlobalOut("difftool."+t+".cmd"))
			if err := gitInteractive(reviewRepo, append(cargs, "difftool", forkDiffRange(reviewRepo, ref))...); err != nil {
				return 1, err
			}
		} else {
			ui.Note("No global Git diff tool is configured. Showing the diff here.")
			if err := gitInteractive(reviewRepo, "diff", "--no-ext-diff", forkDiffRange(reviewRepo, ref)); err != nil {
				return 1, err
			} // internal diff (see default case)
		}
		return finish(0, nil)
	case stat:
		return finish(0, nil) // the brief already lists the files
	case c.cfg.ReviewCmd != "": // a user-defined review command
		return finish(c.runReviewCmd(reviewRepo, ws, name, ref))
	default:
		// --no-ext-diff: a broken diff.external / GIT_EXTERNAL_DIFF in the host environment would
		// otherwise make the diff "external diff died" (the -c diff.external= hardening blanks the
		// config but can't override the env var). Force git's internal diff so review always renders.
		if err := gitInteractive(reviewRepo, "diff", "--no-ext-diff", forkDiffRange(reviewRepo, ref)); err != nil {
			return 1, err
		}
		return finish(0, nil)
	}
}

// checkReviewCopy never hands the directory used by host review tools to a
// project command. Even ignored output and local Git changes die with the
// check copy. Keep the preview’s parent tags, remote refs and identity.
func (c *Control) checkReviewCopy(repo, ws string, plan gatePlan, subject checkSubject, head, tree string) (run checkRun, mutated bool, files []string, err error) {
	preview := subject.preview
	gate, err := box.NewReviewGateCheckout(c.cfg, repo, ws, preview.dir, func(dir string) error {
		return withPayloads(func(ctx context.Context) error {
			pointers, err := forkspace.CopyReviewCheckout(ctx, preview.dir, dir, head, preview.name,
				forkspace.ForkLFS{Fork: ws, Project: repo, Onto: preview.base})
			warnForkPointers("the copy the checks run on", pointers)
			return err
		})
	})
	if err != nil {
		return run, false, nil, err
	}
	defer func() { err = errors.Join(err, gate.Close()) }()
	subject.gate = gate
	dir := gate.Dir()
	run, err = c.runChecks(repo, dir, plan, true, "", subject)
	if err != nil {
		return run, false, nil, err
	}
	if err := gate.Validate(); err != nil {
		return run, false, nil, err
	}
	if !run.green {
		return run, false, nil, nil
	}
	// A check can change what Git reports as clean. Inspect the tracked
	// bytes, index, branch and untracked files in a trusted Git view.
	inspection := checkoutInspection{remaining: 1024, disposable: true, preview: true}
	state, err := inspection.capture(dir, false, 0, head)
	if err != nil || state.Head != head || state.Tree != tree || state.Target != "refs/heads/"+preview.name {
		return run, true, reviewGateChanges(dir), nil
	}
	return run, false, nil, nil
}

// reviewGateChanges names the files a gate's checks left changed in the review copy: tracked files
// that differ from the commit, and files they added that no ignore rule hides. It reads before the
// copy is discarded. An unreadable status names nothing, because the review fails for the change itself.
func reviewGateChanges(dir string) []string {
	out, err := forkspace.GitOutput(dir, "status", "--porcelain", "-z", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return nil
	}
	var names []string
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		names = append(names, entry[3:])
		if strings.ContainsAny(entry[:2], "RC") {
			i++ // a rename or copy lists the path it came from as an entry of its own
		}
	}
	return names
}

// changedFilesPhrase says what the checks changed as the end of a sentence about them, naming up to
// three files. With none to name, the change was to the copy's Git state rather than to a file.
func changedFilesPhrase(changed []string) string {
	if len(changed) == 0 {
		return "left it different from the fork's commits"
	}
	const shown = 3
	names := make([]string, 0, shown+1)
	for _, path := range changed[:min(len(changed), shown)] {
		names = append(names, ui.SafeInline(path))
	}
	if more := len(changed) - len(names); more > 0 {
		names = append(names, ui.Count(more, "more file"))
	}
	return "changed " + ui.List(names, "and")
}

// resolveEditor picks the command used to open a fork for review, in order:
// $COOP_EDITOR, then your GLOBAL git core.editor, then a detected GUI editor, then
// $VISUAL/$EDITOR. Returns "" if nothing is configured or found. The editor is read from
// GLOBAL config only — never the agent-writable repo, which could otherwise point core.editor
// at a planted binary that runs on `coop fork review --open`.
func resolveEditor(cfgEditor string) string {
	if cfgEditor != "" {
		return cfgEditor
	}
	if e := gitGlobalOut("core.editor"); e != "" {
		return e // honor your global `git config core.editor`, e.g. "zed --wait"
	}
	return detectEditor()
}

// openInEditor opens the folder ws of fork in an editor so you can review via its SCM panel. ws is
// the fork's own folder, or the private copy of an isolated fork's committed files: the fork is
// named either way, never the copy's folder. See resolveEditor for how the editor is chosen.
func (c *Control) openInEditor(ws, fork string) (int, error) {
	// Split like git does, so a quoted path with a space stays one argument.
	parts := config.ShellSplit(resolveEditor(c.cfg.Editor))
	if len(parts) == 0 {
		return 1, errors.New("no editor found — set $COOP_EDITOR, git config core.editor, or $VISUAL/$EDITOR (or install code/cursor/zed/idea)")
	}
	parts = append(parts, ws)
	ui.Note("Opening fork %s in %s", fork, filepath.Base(parts[0]))
	ui.Note("  %s", ws)
	cmd := exec.Command(parts[0], parts[1:]...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	if err := cmd.Run(); err != nil {
		return 1, fmt.Errorf("couldn't launch your editor %q: %w — check $COOP_EDITOR / git core.editor", parts[0], err)
	}
	return 0, nil
}

// detectEditor finds a GUI editor on PATH (for opening a fork as a folder), falling
// back to $VISUAL/$EDITOR.
func detectEditor() string {
	for _, e := range []string{"cursor", "code", "zed", "idea", "subl"} {
		if _, err := exec.LookPath(e); err == nil {
			return e
		}
	}
	if v := os.Getenv("VISUAL"); v != "" {
		return v
	}
	return os.Getenv("EDITOR")
}

// runReviewCmd runs COOP_REVIEW_CMD via sh -c from the parent repo, with the fork's
// path/name/ref in the environment so the command can use them.
func (c *Control) runReviewCmd(repo, ws, name, ref string) (int, error) {
	cmd := exec.Command("sh", "-c", c.cfg.ReviewCmd)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(),
		"COOP_FORK_PATH="+ws, "COOP_FORK_NAME="+name, "COOP_REVIEW_REF="+ref)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	if err := cmd.Run(); err != nil {
		return 1, fmt.Errorf("COOP_REVIEW_CMD failed: %w", err)
	}
	return 0, nil
}

// forkBriefAt prints the review dossier before the diff — what changed and where it is going, the
// commits, the agent's own account of the work, the files, and what the project's checks have (or
// have not) said about it. Everything except the task notes is computed by the parent from git
// facts; the notes are the fork's own voice and are labeled as such, so a fork can't steer its
// review through its narrative. It shares stdout with the diff that follows, so a redirected
// review keeps the dossier attached to the patch it describes.
//
// It prints the dossier of ref as the diff HEAD...ref in repo, into the branch it is going to, with
// the commits range listed as the fork's own commits (a range of repo's history); authority is the
// project whose fork records hold the task notes.
func (c *Control) forkBriefAt(repo, authority, into, commits, name, ref string, gate forkReviewGate) error {
	b, err := readForkBrief(repo, authority, into, commits, name, ref, gate)
	if err != nil {
		return err
	}
	b.print()
	return nil
}

// forkBrief is what the review dossier says, read once, so the printed dossier and coop fork review
// --json are the same facts.
type forkBrief struct {
	name, into string
	commits    []briefCommit
	ins, del   int
	notes      []tasks.ForkTaskNote
	// round is the round that last passed review, nil when the fork has none; unreviewed is the
	// fork's commit when it is not that round's.
	round      *tasks.ForkReviewedRound
	unreviewed string
	tasks      []tasks.ForkReviewedTask
	blocked    []string // findings of the merge policy, which blocks the merge
	review     []briefFinding
	sections   []dossierSection
	hasChanges bool
	gate       forkReviewGate
}

type briefCommit struct{ id, short, subject string }

// briefFinding is one changed file that runs on this computer: when, and the name of what runs it.
type briefFinding struct{ path, reason, when string }

func readForkBrief(repo, authority, into, commits, name, ref string, gate forkReviewGate) (forkBrief, error) {
	b := forkBrief{name: name, into: into, gate: gate}
	diffRange := forkDiffRange(repo, ref)
	changes, err := readForkChangesIn(repo, diffRange)
	if err != nil {
		return b, err
	}
	rawCounts, err := forkspace.GitOutput(repo, "diff", "--numstat", "-z", diffRange)
	if err != nil {
		return b, err
	}
	counts, err := gitdiff.Numstat(rawCounts)
	if err != nil {
		return b, err
	}
	for _, lines := range counts { // -1 for a binary file, which has no lines to count
		b.ins += max(lines[0], 0)
		b.del += max(lines[1], 0)
	}
	// One commit per line: full id, short id and subject, split on a byte no subject contains.
	for _, line := range strings.Split(forkspace.GitOut(repo, "log", "--no-decorate", "--format=%H%x1f%h%x1f%s", commits), "\n") {
		if f := strings.SplitN(line, "\x1f", 3); len(f) == 3 {
			b.commits = append(b.commits, briefCommit{id: f[0], short: f[1], subject: f[2]})
		}
	}
	if b.notes, err = tasks.ForkTaskNotes(authority, name, 12); err != nil {
		return b, err
	}
	if b.tasks, err = tasks.ForkReviewedTasks(authority, name); err != nil {
		return b, err
	}
	if identity, ok, err := forkspace.ReadGeneration(authority, name); err != nil {
		return b, err
	} else if ok {
		round, reviewed, err := tasks.ReadForkReviewedRound(authority, identity)
		if err != nil {
			return b, err
		}
		if reviewed {
			b.round = &round
			if head := forkspace.GitOut(forkspace.Workspace(authority, name), "rev-parse", "HEAD"); head != round.Head {
				b.unreviewed = head
			}
		}
	}
	b.hasChanges = len(changes) != 0
	if b.hasChanges { // the sections below are diff-derived; an empty diff has nothing to map
		// The SAME scan `coop fork merge` enforces — surfaced here so findings appear at review,
		// not as a failed merge. Only a deny-policy hit actually blocks; a host-executed file is
		// advisory, and calling it blocked would send a reviewer to --force it never needed.
		warns, scanErr := policyScanOf(repo, ref, diffRange, changes)
		if scanErr != nil {
			warns = append(warns, "co:op could not check these changes: "+scanErr.Error())
		}
		b.blocked = warns
		for _, f := range forkRuns(repo, ref, changes) {
			b.review = append(b.review, briefFinding{path: f.Path, reason: f.Reason, when: f.When})
		}
		b.sections = classifyChanged(changes, counts)
	}
	return b, nil
}

// notesBeforeRebase is the round a task's notes were written for, when the records show they predate
// the latest rebase among the fork's rounds: its record in the fork is what a round before that
// rebase reviewed, and that round is the earliest it is unchanged since. Otherwise 0.
func (b forkBrief) notesBeforeRebase(note tasks.ForkTaskNote) uint64 {
	if b.round == nil || b.round.Rebase == nil {
		return 0
	}
	return b.round.Rebase.WrittenFor[note.ID]
}

// shortCommit is a commit id cut to the shortest length the dossier's commit list uses.
func shortCommit(id string) string {
	if len(id) > 7 {
		return id[:7]
	}
	return id
}

// print writes the review dossier.
func (b forkBrief) print() {
	p := ui.For(os.Stdout)
	say := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	name, into, gate := b.name, b.into, b.gate
	files := 0
	for _, sec := range b.sections {
		files += len(sec.files)
	}
	say("Changes in fork %s", name)
	say("  Into: %s", b.into)
	say("  %s · %s · +%d −%d", ui.Count(len(b.commits), "commit"), ui.Count(files, "file"), b.ins, b.del)
	if len(b.commits) != 0 {
		say("")
		say("Commits")
		for _, commit := range b.commits {
			say("  %s %s", commit.short, commit.subject)
		}
	}
	// What the review records say of the commit, so a reader can tell it from what the notes below
	// describe: after a conflict the notes are the task's, written before the rebase resolved it.
	if round := b.round; round != nil {
		say("")
		say("Reviewed commit")
		say("  %s passed review round %d", shortCommit(round.Head), round.Round)
		if rebase := round.Rebase; rebase != nil {
			// The rebase may have made an earlier round, so its rows name that round and its commit.
			say("  Round %d is round %d rebased onto %s at %s", rebase.Round, rebase.FromRound, ui.SafeInline(rebase.Branch), shortCommit(rebase.Onto))
			if rebase.Checks == "" {
				say("  Rebase checks the agent reported for %s: none", shortCommit(rebase.Head))
			} else {
				say("  Rebase checks the agent reported for %s:", shortCommit(rebase.Head))
				say("%s", indent(indent(safeLines(rebase.Checks))))
			}
		}
		if b.unreviewed != "" {
			say("  Fork commit %s is not reviewed", shortCommit(b.unreviewed))
		}
	}
	// A task without notes is omitted: an empty section is not evidence, and the commits above
	// already say what landed. The agent wrote the notes, so they are escaped like its file names.
	if len(b.notes) != 0 {
		say("")
		say("Agent's notes")
		for _, note := range b.notes {
			scope := ""
			if written := b.notesBeforeRebase(note); written != 0 {
				scope = fmt.Sprintf(" (written for round %d, before the rebase)", written)
			}
			say("%s", indent(ui.SafeInline(note.Title)+scope+":"))
			say("%s", indent(indent(safeLines(note.Notes))))
		}
	}
	if b.hasChanges {
		if len(b.blocked) > 0 || len(b.review) > 0 {
			cause := append([]string{}, b.blocked...)
			for _, f := range b.review {
				cause = append(cause, ui.SafeInline(f.path)+"\n  "+f.reason)
			}
			row := [2]string{"Review the diff before running commands that use these files.", ""}
			if len(b.blocked) > 0 {
				row = [2]string{"Merge is blocked by the project's merge policy:", "coop help fork merge"}
			}
			say("%s", ui.AlertBlock(p, "This change needs your review before merging", strings.Join(cause, "\n"), row))
		}
		say("")
		say("Files")
		for _, sec := range b.sections {
			if sec.title != "" {
				say("%s", indent(sec.title+":"))
			}
			for _, f := range sec.files {
				say("%s", indent(indent(f.render())))
			}
		}
	}
	// The checks have exactly one truthful thing to say per state, and "not run yet" is one of
	// them: a rebase that applied cleanly is not a passing check.
	say("")
	switch {
	case gate.outcome == forkReviewGateUnchecked && !gate.configured:
		say("%s", ui.AlertBlock(p, "No project checks are configured",
			"Set gate: in "+project.File+", or COOP_GATE, to check a fork before it merges."))
	case gate.outcome == forkReviewGateUnchecked:
		say("Project checks will run when you merge.")
	case gate.outcome == forkReviewGateNone:
		say("%s", ui.AlertBlock(p, "No project checks are configured",
			"The fork rebased cleanly onto "+into+", which is not the same as passing checks."))
	case gate.outcome == forkReviewGateGreen:
		say("  %s Project checks passed", p.Green("✓"))
		for _, line := range gate.checkLines(p.Green("✓"), p.Red("✗")) {
			say("    %s", line)
		}
	case gate.outcome == forkReviewGateRed:
		say("%s", ui.FailureBlock(p, "Project checks failed for fork "+name,
			"They ran on a temporary copy rebased onto "+into+"."+gate.checkCause(),
			[2]string{"Open the fork:", "coop fork open " + name}))
	case gate.outcome == forkReviewGateChanged:
		say("%s", ui.FailureBlock(p, "Project checks changed files in fork "+name,
			"They ran on a temporary copy rebased onto "+into+" and "+changedFilesPhrase(gate.changed)+"."+gate.checkCause()+"\n"+
				"Make them only read files, or commit what they write, then review again.",
			[2]string{"Open the fork:", "coop fork open " + name}))
	case gate.outcome == forkReviewGateConflict && gate.isolated:
		// No agent may rebase an isolated fork, so the ways on are the two its refused merge names.
		say("%s", ui.FailureBlock(p, "Fork "+name+" conflicts with "+into,
			gate.conflictCause(),
			[2]string{"Change " + into + " until the fork's commits apply, then merge:", "coop fork merge " + name},
			[2]string{"Or discard its work and start a new isolated fork from " + into + ":", "coop fork rm " + name + " --force"}))
	case gate.outcome == forkReviewGateConflict && gate.rebase:
		say("%s", ui.FailureBlock(p, "Fork "+name+" conflicts with "+into,
			gate.conflictCause(),
			[2]string{"Rebase and review:", "coop fork " + name + " --loop"},
			[2]string{"Then merge it:", "coop fork merge " + name}))
	case gate.outcome == forkReviewGateConflict:
		say("%s", ui.FailureBlock(p, "Fork "+name+" conflicts with "+into,
			gate.conflictCause(),
			[2]string{"Open the fork:", "coop fork open " + name}))
	}
}
