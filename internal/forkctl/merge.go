package forkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func readForkChanges(repo, ref string) ([]gitdiff.Change, error) {
	return readForkChangesIn(repo, forkDiffRange(repo, ref))
}

// readForkChangesIn is readForkChanges over a range forkDiffRange already gave.
func readForkChangesIn(repo, diffRange string) ([]gitdiff.Change, error) {
	out, err := forkspace.GitOutput(repo, "diff", "--name-status", "-z", diffRange)
	if err != nil {
		return nil, fmt.Errorf("read the fork's changes: %w", err)
	}
	changes, err := gitdiff.NameStatus(out)
	if err != nil {
		return nil, fmt.Errorf("read the fork's changes: %w", err)
	}
	return changes, nil
}

// configuredSurfaces names the box inputs the PARENT's project.yaml points Coop at, so a fork's
// change to a Dockerfile or compose file kept outside .agent still counts as running on your
// machine. A project file that does not load names none: the build or launch that reads it
// refuses on its own.
func configuredSurfaces(repo string) hostsurface.Configured {
	p, _ := project.Load(repo) // nil when invalid: such a file names no box inputs
	review, _ := project.LoadReview(repo)
	return ProjectInputs(p, review)
}

// ProjectInputs is the hostsurface.Configured one project.yaml names: box.dockerfile, box.compose
// and review.compose. p is nil when the file did not load; its review stack, read on its own as a
// review reads it, still counts. `coop secrets find` shares it.
func ProjectInputs(p *project.Project, review project.Review) hostsurface.Configured {
	var c hostsurface.Configured
	if p != nil {
		c.Dockerfiles = append(c.Dockerfiles, p.Box.Dockerfile)
		c.Composes = append(c.Composes, p.Box.Compose)
	}
	c.Composes = append(c.Composes, review.Compose)
	return c
}

// forkRuns is the fork's changed files that run on this computer once its commits are in repo, as
// the review and the merge both list them: hostsurface's table, the Dockerfile and compose files
// the parent's project.yaml names, and the folder core.hooksPath names here. A package.json, and
// each other file listed by a part of its contents, is compared with the copy the fork's changes
// start from.
func forkRuns(repo, ref string, changes []gitdiff.Change) []hostsurface.Finding {
	surfaces := configuredSurfaces(repo)
	surfaces.HooksFolder = forkspace.HooksFolder(repo)
	base := forkOwnBase(repo, ref)
	if base == "" {
		base = forkspace.GitOut(repo, "merge-base", "HEAD", ref)
	}
	return surfaces.Runs(changes, hostsurface.Between(base, ref, func(rev, path string) ([]byte, bool) {
		return forkspace.BlobAt(repo, rev, path, policyReadLimit)
	}))
}

// noteRuns prints the files of runs under their heading after a blank line, and nothing for none.
func noteRuns(runs []hostsurface.Finding) {
	if len(runs) == 0 {
		return
	}
	ui.Note("")
	ui.Note("%s", hostsurface.RunsHeading)
	for _, run := range runs {
		ui.Note("  %s", run.Row(ui.SafeInline))
	}
}

// PolicyScan returns human-readable concerns about a fork's added/changed files:
// secret-looking filenames, large blobs, and — by scanning each changed blob's
// content — real tokens sitting in ordinary files (which a filename check can't see).
// Empty means nothing flagged. A box can write the fork's repository, so it can make git fail to
// read it, for example by giving the fork a history unrelated to the project's: the error comes
// back, never an empty scan that would read as nothing flagged.
func PolicyScan(repo, ref string) ([]string, error) {
	diffRange := forkDiffRange(repo, ref) // told once: every file's added lines are read from it
	changes, err := readForkChangesIn(repo, diffRange)
	if err != nil {
		return nil, err
	}
	return policyScanOf(repo, ref, diffRange, changes)
}

// policyScanOf is PolicyScan over the changes readForkChangesIn already listed for diffRange.
func policyScanOf(repo, ref, diffRange string, changes []gitdiff.Change) ([]string, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	// Flag a credential-looking filename with the SAME decider that shadows secrets from the box,
	// so the merge gate can't drift from the shadow denylist.
	shadowed := box.NewShadowDecider(repo)
	surfaces := configuredSurfaces(repo)
	entries, err := forkEntries(repo, ref, changes)
	if err != nil {
		return nil, err
	}
	var blobs *forkspace.BlobReader // started at the first file whose content is read
	defer func() {
		if blobs != nil {
			_ = blobs.Close()
		}
	}()
	unreadable := map[string]bool{} // each .coopignore coop cannot read is one warning, not one per file
	var warns []string
	for _, change := range changes {
		// A .coopignore decides what every later box is shown, so a fork that adds, edits, removes
		// or renames one waits for --force. One that is not a regular file is named below instead.
		changed := ""
		for _, p := range []string{change.OldPath, change.Path} {
			if box.IsCoopignoreName(filepath.Base(p)) {
				changed = p
			}
		}
		if changed != "" && (change.Status == "D" || !notRegularCoopignore(change.Path, entries[change.Path].mode)) {
			warns = append(warns, ui.SafeInline(changed)+" — the fork changes a .coopignore, which decides what boxes are shown")
		}
		if change.Status == "D" { // deleting any other file is never a concern
			continue
		}
		path := change.Path
		label := ui.SafeInline(path)
		// A file the readable rules or a secret name hide comes back without an error even under a
		// .coopignore coop cannot read, so it is named whatever that file says. Its Key counts too:
		// .ENV in a commit is the .env a Mac checks out.
		hidden, err := shadowed(filepath.ToSlash(path))
		if err == nil && !hidden {
			hidden, err = shadowed(hostsurface.Key(filepath.ToSlash(path)))
		}
		switch {
		case err != nil: // coop cannot tell whether the file is hidden, so the merge waits for --force
			if !unreadable[err.Error()] {
				unreadable[err.Error()] = true
				warns = append(warns, err.Error()+" — remove it if you did not create it, or make it a readable regular file of at most 1 MiB, then merge again")
			}
		case hidden:
			warns = append(warns, "secret-like file: "+label)
		}
		// The fork's own policy file must stay one coop can read, or every later launch refuses.
		if notRegularCoopignore(path, entries[path].mode) {
			warns = append(warns, label+" — the fork makes a .coopignore something other than a regular file, which co:op cannot read")
		}
		// Files that change what runs on the HOST the moment a human touches the merged tree — a
		// hook on their next commit, a settings file their editor session runs, a compose file
		// their Docker runs — path-based, so a huge/binary blob can't dodge it below.
		// .coop is Coop's private fork state, hidden from git status by the fork's exclude file. A file
		// there reached a commit only through a forced add, and it is never project source.
		if rel := hostsurface.Key(filepath.ToSlash(path)); rel == ".coop" || strings.HasPrefix(rel, ".coop/") {
			warns = append(warns, label+" — this is co:op's private fork folder, not project source")
		}
		if reason, automatic := surfaces.Classify(change.Status, path); automatic {
			warns = append(warns, label+" — "+reason) // runs by itself: blocks the merge unless forced
		}
		// Tasks come from the host's queue, never from a fork: a task a box committed would land as
		// ready work a later loop runs. The queue's README is ordinary project text.
		if queue := forkTaskQueuePath(repo, path); queue != "" {
			warns = append(warns, label+" — the fork adds or changes a task in the "+queue+" queue; tasks come from the host, not a fork")
		}
		entry, ok := entries[path]
		if !ok {
			return nil, fmt.Errorf("read %s from the fork: Git did not return the exact file", label)
		}
		if entry.mode == "160000" {
			continue // a submodule's commit: the fork changed which one, and has no content here to read
		}
		if entry.size > policyReadLimit {
			warns = append(warns, fmt.Sprintf("large file (%dMB): %s", entry.size>>20, label))
			continue // don't read a huge blob's content
		}
		if blobs == nil {
			if blobs, err = forkspace.GitBlobs(context.Background(), repo); err != nil {
				return nil, fmt.Errorf("read %s from the fork: %w", path, err)
			}
		}
		data, err := blobs.Read(entry.object, policyReadLimit)
		if err != nil {
			return nil, fmt.Errorf("read %s from the fork: %w", path, err)
		}
		content := string(data)
		if strings.IndexByte(content, 0) >= 0 { // skip binaries
			continue
		}
		if filepath.Base(hostsurface.Key(filepath.ToSlash(path))) == "package.json" {
			if k := addedLifecycleScript(repo, ref, path, content); k != "" {
				warns = append(warns, label+" adds a "+k+" script — npm runs it automatically on `npm install`")
			}
		}
		if findings := box.ScanSecrets(content); len(findings) > 0 {
			added, err := forkAddedLines(repo, diffRange, change)
			if err != nil {
				return nil, err
			}
			for _, s := range findings {
				if added.Contains(s.Line) {
					warns = append(warns, fmt.Sprintf("possible secret in %s:%d (%s) — review the finding and remove any real credential from the fork before merging", label, s.Line, s.Kind))
				}
			}
		}
	}
	return warns, nil
}

// forkAddedLines is which lines of change's file the fork adds: all of a file it adds, else the
// lines its diff against the merge base adds. A finding on any other line was already in the
// project's copy, and merging the fork does not bring it (emisar, 2026-11-05: fake credentials in
// redaction tests the fork never touched held up its merge).
func forkAddedLines(repo, diffRange string, change gitdiff.Change) (gitdiff.LineRanges, error) {
	if change.Status == "A" {
		return gitdiff.LineRanges{{1, math.MaxInt}}, nil
	}
	args := []string{"diff", "-U0", "--no-color", diffRange, "--", ":(literal)" + change.Path}
	if change.OldPath != "" {
		args = append(args, ":(literal)"+change.OldPath)
	}
	patch, err := forkspace.GitOutput(repo, args...)
	if err == nil {
		var added gitdiff.LineRanges
		if added, err = gitdiff.AddedLines(patch); err == nil {
			return added, nil
		}
	}
	return nil, fmt.Errorf("read the fork's changes to %s: %w", ui.SafeInline(change.Path), err)
}

// notRegularCoopignore reports whether the fork's change at path, whose mode in the fork is mode
// ("" when Git did not list it), leaves a .coopignore, in any case, that is not a regular file: a
// link named .coopignore, or anything inside a folder named .coopignore.
func notRegularCoopignore(path, mode string) bool {
	slash := filepath.ToSlash(path)
	parts := strings.Split(slash, "/")
	for _, folder := range parts[:len(parts)-1] {
		if box.IsCoopignoreName(folder) {
			return true
		}
	}
	if !box.IsCoopignoreName(parts[len(parts)-1]) {
		return false
	}
	return mode != "" && mode != "100644" && mode != "100755"
}

// policyReadLimit is the largest file PolicyScan reads; a larger one is named as large instead.
const policyReadLimit = 5 << 20

// forkEntry is one file of the fork's tree: its mode, object and size (-1 for a submodule).
type forkEntry struct {
	mode, object string
	size         int64
}

// forkPathspecBytes bounds the pathspecs of one ls-tree, well under any system's argument limit.
const forkPathspecBytes = 64 << 10

// forkEntries lists the files changes leaves in the fork at ref, by path, from `git ls-tree -r -l`,
// which carries each one's size: one Git process per 64 KiB of paths, where reading them one by one
// took two per file. A path Git does not list is missing from the map.
func forkEntries(repo, ref string, changes []gitdiff.Change) (map[string]forkEntry, error) {
	entries := map[string]forkEntry{}
	var specs []string
	size := 0
	flush := func() error {
		if len(specs) == 0 {
			return nil
		}
		out, err := forkspace.GitOutput(repo, append([]string{"ls-tree", "-r", "-l", "-z", "--full-tree", ref, "--"}, specs...)...)
		if err != nil {
			return fmt.Errorf("read the fork's files: %w", err)
		}
		for _, record := range strings.Split(out, "\x00") {
			if record == "" {
				continue
			}
			header, path, ok := strings.Cut(record, "\t")
			fields := strings.Fields(header)
			if !ok || len(fields) != 4 {
				return fmt.Errorf("read the fork's files: Git listed %q", ui.SafeInline(record))
			}
			n := int64(-1)
			if fields[3] != "-" {
				if n, err = strconv.ParseInt(fields[3], 10, 64); err != nil || n < 0 {
					return fmt.Errorf("read the fork's files: Git listed %q", ui.SafeInline(record))
				}
			}
			entries[path] = forkEntry{mode: fields[0], object: fields[2], size: n}
		}
		specs, size = nil, 0
		return nil
	}
	for _, change := range changes {
		if change.Status == "D" {
			continue
		}
		spec := ":(literal)" + change.Path
		if size+len(spec) > forkPathspecBytes {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		specs = append(specs, spec)
		size += len(spec)
	}
	return entries, flush()
}

// addedLifecycleScript returns the name of an npm lifecycle script that a bare `npm install` runs
// which the fork ADDS or changes in package.json — so a fork can plant one to execute host code
// post-merge — or "" when the change touches no such script (an ordinary dependency bump isn't
// flagged).
func addedLifecycleScript(repo, ref, path, newContent string) string {
	return changedLifecycleScript(forkspace.GitOut(repo, "show", "HEAD:"+path), newContent)
}

// npmInstallHooks are the scripts a bare `npm install` runs by itself in the project.
var npmInstallHooks = []string{"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"}

func changedLifecycleScript(oldContent, newContent string) string {
	newS := npmHookScripts(newContent)
	oldS := npmHookScripts(oldContent)
	for _, k := range npmInstallHooks {
		if v, ok := newS[k]; ok && v != `""` && v != oldS[k] {
			return k
		}
	}
	return ""
}

// npmHookScripts reads package.json's install hooks as npm does — the "scripts" key is matched
// exactly and its last copy wins — as compact raw JSON, so a hook that is not a string still counts
// as changed. A hook-shaped member can hide neither behind a sibling of another type nor behind a
// "SCRIPTS" copy, the two shapes that blanked a typed decode. nil when scripts is not an object.
func npmHookScripts(content string) map[string]string {
	var top, scripts map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &top) != nil || json.Unmarshal(top["scripts"], &scripts) != nil {
		return nil
	}
	hooks := map[string]string{}
	for _, k := range npmInstallHooks {
		if v, ok := scripts[k]; ok {
			var compact bytes.Buffer
			if json.Compact(&compact, v) != nil {
				return nil
			}
			hooks[k] = compact.String()
		}
	}
	return hooks
}

// MergeGateCommand is the checks a merge of repo's forks revalidates with, as one shell line that
// runs them in order, "" when none is configured.
func (c *Control) MergeGateCommand(repo string) (string, error) {
	checks, err := c.gateFor(repo)
	if err != nil || len(checks) == 0 {
		return "", err
	}
	return checksLine(checks), nil
}

// MergeCheck is one check a merge of repo's forks runs: its name, empty for the one-command form,
// and its command as one shell line.
type MergeCheck struct {
	Name    string
	Command string
}

// MergeChecks lists the checks a merge of repo's forks runs, in order; none when none is configured.
func (c *Control) MergeChecks(repo string) ([]MergeCheck, error) {
	checks, err := c.gateFor(repo)
	if err != nil {
		return nil, err
	}
	list := make([]MergeCheck, 0, len(checks))
	for _, check := range checks {
		list = append(list, MergeCheck{Name: check.name, Command: ui.ShellLine(check.command)})
	}
	return list, nil
}

// A gate's commands and image travel together from selection through
// reporting. A change to the parent during preparation or confirmation
// belongs to the next invocation, even if the new gate has no checks.
type gatePlan struct {
	expected  *tasks.ForkCandidate
	image     string
	checks    []gateCheck
	parentRef string // ordinary merge destination, selected before confirmation
	// sparse is the project's sparse checkout as it was before confirmation; nil reads it when needed.
	sparse *forkspace.SparseCheckout
	// acceptedSparse is the digest of the selection a person accepted for this merge, "" for none.
	acceptedSparse string
}

func (c *Control) mergeGate(repo string) (gatePlan, error) {
	checks, err := c.gateFor(repo)
	if err != nil {
		return gatePlan{}, err
	}
	return c.prepareGate(repo, checks)
}

// Reviews have already selected the ordered checks for their dossier.
func (c *Control) prepareGate(repo string, checks []gateCheck) (gatePlan, error) {
	if len(checks) == 0 {
		return gatePlan{}, nil // no runtime needed
	}
	plan := gatePlan{image: box.ImageForRepo(repo, c.cfg.BaseImage, c.cfg.ImageOverride), checks: checks}
	if plan.image == "" {
		return gatePlan{}, errors.New("project checks require a box image")
	}
	if err := c.ensureRuntime(); err != nil {
		return gatePlan{}, err
	}
	access, err := box.ProjectNetworkAccess(context.Background(), c.cfg, repo)
	if err != nil {
		return gatePlan{}, err
	}
	if access.Mode == "filtered" {
		// Admission in runCheck proves the separately approved filtered image. Requiring
		// the ordinary tag here would strand a project prepared with `coop build --egress filtered`.
		return plan, nil
	}
	return plan, c.ensureGateImage(repo, plan.image, nil)
}

func (c *Control) ensureGateImage(repo, img string, output io.Writer) error {
	if img == c.cfg.BaseImage {
		if err := c.host.ensureBaseImage(output); err != nil {
			return err
		}
	}
	if output == nil {
		output = os.Stderr
	}
	if err := box.EnsureToolchainImage(c.rt, c.cfg, repo, img, "", output); err != nil {
		return err
	}
	if !box.ImageExists(c.rt, img) {
		// Same rule as requireLaunchImage: `image inspect` cannot tell a missing image from a dead daemon,
		// and a gate blocked on the wrong one sends the fix at a build that would not have helped.
		if err := c.rt.EnsureDaemon(); err != nil {
			return err
		}
		return fmt.Errorf("a gate is set but image %q isn't built — run 'coop build --egress open'", img)
	}
	return nil
}

// ReviewGateRun is what a controller job's review gate ran and how it ended. ExitCode is set
// only when the gate's command ran to an exit status.
type ReviewGateRun struct {
	Configured bool
	Command    []string
	ExitCode   *int
}

// Passed is a gate that ran and exited 0.
func (r ReviewGateRun) Passed() bool { return r.Configured && r.ExitCode != nil && *r.ExitCode == 0 }

// ReviewControllerJob runs the worker-owned checker against a disposable controller-job candidate.
// The ordinary local merge path keeps its project settings; only this path ignores repository box
// policy and the daemon's ambient run args, environment, MCP, and networking defaults. Everything
// the gate prints, and what Coop prints while starting it, goes to the request's Output.
func (c *Control) ReviewControllerJob(ctx context.Context, request sessionsvc.ReviewGateRequest) (ReviewGateRun, error) {
	gate := append([]string(nil), request.Command...)
	if len(gate) == 0 {
		return ReviewGateRun{}, nil
	}
	run := ReviewGateRun{Configured: true, Command: append([]string(nil), gate...)}
	if request.NetworkMode != "open" && request.NetworkMode != "none" && request.NetworkMode != "filtered" {
		return run, errors.New("controller review has an invalid saved network mode")
	}
	if err := c.ensureRuntime(); err != nil {
		return run, err
	}
	launchCfg, err := sessionsvc.AdmitJobResources(c.cfg, c.rt, request.Resources)
	if err != nil {
		return run, err
	}
	image := box.SharedImage(c.cfg.BaseImage, c.cfg.ImageOverride)
	if request.NetworkMode != "filtered" {
		if err := c.ensureGateImage("", image, request.Output); err != nil {
			return run, err
		}
	}
	base := strings.TrimSpace(forkspace.GitOut(request.Candidate, "rev-parse", "--verify", "refs/coop/session-parent^{commit}"))
	if base == "" {
		return run, errors.New("resolve trusted review base commit")
	}
	launchCfg.SetEgress(request.NetworkMode)
	launchCfg.ExtraRunArgs = nil
	launchCfg.MCPFile = ""
	spec := box.RunSpec{
		Image: image, Repo: request.Candidate, PolicyRepo: request.Repository, Cmd: gate,
		ControllerJob: true, Review: true, Batch: true, Ctx: ctx,
		ControllerReviewRoot: request.StateRoot, ControllerReviewID: request.OperationID,
		ActivityRepo: request.Repository, ActivityKind: forkspace.ExecutionReview,
		ExtraArgs: []string{"-e", "COOP_REVIEW_BASE=" + base},
		Stdout:    request.Output, Stderr: request.Output,
	}
	keys := make([]string, 0, len(request.Environment))
	for key := range request.Environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		spec.ExtraArgs = append(spec.ExtraArgs, "-e", key+"="+request.Environment[key])
	}
	if request.NetworkMode == "filtered" {
		capture, err := box.CapturedEgressFromReference(launchCfg, spec, box.SessionNetworkCapture{
			Project: request.Repository, Fingerprint: request.NetworkFingerprint,
			Qualification: request.NetworkQualification, SessionID: request.SessionID,
			AttemptID: request.OperationID, JobDigest: request.JobDigest,
		})
		if err != nil {
			return run, err
		}
		defer capture.Close()
		spec.CapturedEgress = capture
		c.host.settleFilteredRuns(c.rt)
	}
	if request.Runtime != nil {
		spec.ControllerRuntime = &box.ControllerRuntime{Version: 1, JobDigest: request.JobDigest, Repository: request.Repository, Runtime: request.Runtime}
	}
	code, err := box.Run(launchCfg, c.rt, spec)
	if err != nil {
		return run, err
	}
	run.ExitCode = &code
	return run, nil
}

var errMergeTreeChanged = errors.New("the rebased fork changed before or during project checks")

// VerifyRebaseStart preserves edits before a new rebase attempt. The
// recovery pass may have to switch back from a clean detached HEAD.
func VerifyRebaseStart(ws, fork, head string) error {
	resume, err := forkspace.PendingBranchRebase(ws, fork)
	if err != nil {
		return forkStateError(ws, "co:op cannot start the rebase of fork "+fork, err)
	}
	if resume || leftoverRebaseState(ws) != "" {
		return nil
	}
	if !forkspace.ValidObjectID(head) {
		return errors.New("missing fork commit before rebase")
	}
	remaining := 1024
	if err := forkWorktreeClean(ws, 0, &remaining, "", head); err != nil {
		return forkStateError(ws, "co:op cannot start the rebase of fork "+fork, err)
	}
	return nil
}

// VerifyRebasedTree checks a fork and its populated submodules against
// a pinned branch and commit, leaving untracked build output alone.
func VerifyRebasedTree(treeDir, fork, head string) error {
	if !forkspace.ValidObjectID(head) || fork == "" {
		return fmt.Errorf("missing branch or commit: %w", errMergeTreeChanged)
	}
	remaining := 1024
	if err := forkWorktreeClean(treeDir, 0, &remaining, fork, head); err != nil {
		refusal := forkStateError(treeDir, "Fork "+fork+" has changes co:op did not expect", err)
		refusal.cause = errors.Join(errMergeTreeChanged, err)
		return refusal
	}
	return nil
}

// Keep the fork's dependencies and build output between commands. Only a
// run bracketed by the same clean checkout can approve the rebased commit.
func (c *Control) mergeChecks(gateRepo, fork, treeDir, base, head string, plan gatePlan) (checkRun, error) {
	subject := checkSubject{fork: fork, commit: head, base: base}
	if err := VerifyRebasedTree(treeDir, fork, head); err != nil {
		return checkRun{}, err
	}
	gate, err := box.NewMergeGateCheckout(context.Background(), c.cfg, gateRepo, treeDir, fork, head)
	if err != nil {
		return checkRun{}, JoinForkErrors(err, VerifyRebasedTree(treeDir, fork, head))
	}
	subject.gate = gate
	private := gate.Dir()
	verifyPrivate := func() error {
		remaining := 1024
		return forkWorktreeClean(private, 0, &remaining, fork, head)
	}
	if err := JoinForkErrors(verifyPrivate(), VerifyRebasedTree(treeDir, fork, head)); err != nil {
		return checkRun{}, JoinForkErrors(err, gate.Close())
	}
	run, err := c.runChecks(gateRepo, private, plan, false, "", subject)
	run.rejected = err == nil && !run.green
	// A failed command may still have left an edit, or a service writing
	// through its mount. Retire the writers before inspecting either tree.
	if validateErr := gate.Validate(); validateErr != nil {
		err = errors.Join(err, errMergeTreeChanged, validateErr, gate.KeepChanges())
	} else if changed := verifyPrivate(); changed != nil {
		err = errors.Join(err, fmt.Errorf("merge check changed its private checkout%s: %w", run.failedNote(), changed), gate.KeepChanges())
	}
	err = JoinForkErrors(err, gate.Close(), VerifyRebasedTree(treeDir, fork, head))
	run.green = run.green && err == nil
	if len(run.results) != 0 {
		if recordErr := recordChecks(gateRepo, false, base, subject, run); recordErr != nil {
			ui.Warn("Could not record this check run of fork %s: %v", fork, recordErr)
		}
	}
	return run, err
}

// checksFailed is the refusal of a merge whose checks failed on the rebased fork ws, naming the
// named checks that failed.
func checksFailed(name, ws string, run checkRun) error {
	return fmt.Errorf("%s: gate failed on the rebased fork%s — parent untouched; fix it in the fork (%s), then re-run", name, run.failedNote(), ws)
}

type forkMergeLifecycleError struct{ cause error }

func (e *forkMergeLifecycleError) Error() string { return e.cause.Error() }
func (e *forkMergeLifecycleError) Unwrap() error { return e.cause }

func isForkMergeLifecycleError(err error) bool {
	var target *forkMergeLifecycleError
	return errors.As(err, &target)
}

// lockForkForMerge is the destructive merge authority. The early command preflight gives a useful
// refusal before runtime work, but only this flock closes the check-to-rebase/delete race with a
// concurrent detached start. Callers hold it for every host mutation of the fork or its workspace.
func lockForkForMerge(repo, name string) (func(), error) {
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return nil, fmt.Errorf("lock fork %s state: %w", name, err)
	}
	if err := CheckWorkerStateFormat(repo, name); err != nil {
		unlock()
		return nil, &forkMergeLifecycleError{cause: err}
	}
	if forkspace.NeedsStop(repo, name) {
		unlock()
		return nil, &forkMergeLifecycleError{cause: fmt.Errorf("fork %q is running or awaiting cleanup — stop it first: coop fork stop %s", name, name)}
	}
	if identity, ok, readErr := forkspace.ReadGeneration(repo, name); readErr != nil {
		unlock()
		return nil, &forkMergeLifecycleError{cause: fmt.Errorf("read fork %s generation: %w", name, readErr)}
	} else if ok {
		if activityErr := forkspace.RequireNoForkExecutionsLocked(repo, identity); activityErr != nil {
			unlock()
			return nil, &forkMergeLifecycleError{cause: activityErr}
		}
		if reservationErr := forkspace.RequireNoWorkspaceReservationLocked(repo, identity); reservationErr != nil {
			unlock()
			return nil, &forkMergeLifecycleError{cause: reservationErr}
		}
	}
	return unlock, nil
}

func fetchForkForMerge(repo, ws, name string) error {
	unlock, err := lockForkForMerge(repo, name)
	if err != nil {
		return err
	}
	defer unlock()
	if _, refusal := ForkWorkspace(repo, name); refusal != nil {
		return refusal
	}
	// Refused here, before the merge's header: a shallow history makes its commit count meaningless.
	if err := RefuseShallowFork(ws, name); err != nil {
		return err
	}
	if err := gitFetchInto(repo, ws, name); err != nil {
		return fmt.Errorf("%s: git fetch: %w", name, err)
	}
	return nil
}

type mergeOutcome struct {
	landed   bool
	skipped  bool
	approval *landedFork
}

// A successful land transfers the open workspace pin to its caller. A name alone
// is not deletion authority: the user may keep editing while answering the prompt.
type landedFork struct {
	pin           *os.File
	info          os.FileInfo
	identity      forkspace.Identity
	hasGeneration bool
	head          string
	publishedHead string // isolated land rewrites private history, never the model source
}

func (f *landedFork) close() {
	if f != nil && f.pin != nil {
		f.pin.Close()
		f.pin = nil
	}
}

func (f *landedFork) validateLand(repo, name string) error {
	if f == nil || f.pin == nil || f.info == nil || f.head == "" {
		return errors.New("landed fork has no open deletion approval")
	}
	if _, err := f.pin.Stat(); err != nil {
		return fmt.Errorf("landed fork pin is no longer open: %w", err)
	}
	ws := forkspace.Workspace(repo, name)
	if !forkspace.SamePinned(ws, f.info) {
		return errors.New("landed fork workspace changed before removal")
	}
	identity, exists, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return err
	}
	if exists != f.hasGeneration || identity != f.identity {
		return errors.New("landed fork generation changed before removal")
	}
	var head string
	if f.publishedHead != "" {
		head, err = observed(ws, "rev-parse", "--verify", "HEAD^{commit}")
	} else {
		head, err = forkspace.GitOutErr(ws, "rev-parse", "--verify", "HEAD^{commit}")
	}
	if err != nil {
		return fmt.Errorf("inspect landed fork HEAD: %w", err)
	}
	if head != f.head {
		return errors.New("landed fork HEAD changed before removal")
	}
	publication := f.head
	if f.publishedHead != "" {
		publication = f.publishedHead
		if _, err := observed(repo, "merge-base", "--is-ancestor", publication, "HEAD"); err != nil {
			return fmt.Errorf("cannot confirm isolated publication in the parent: %w", err)
		}
		return nil
	}
	if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", publication, "HEAD"); err != nil {
		return fmt.Errorf("cannot confirm the parent contains the landed commit: %w", err)
	}
	return nil
}

func (f *landedFork) validateRemoval(repo, name string) error {
	if err := f.validateLand(repo, name); err != nil {
		return err
	}
	ws := forkspace.Workspace(repo, name)
	if f.publishedHead != "" {
		if _, err := captureIsolatedCheckout(ws, true, 0); err != nil {
			return err
		}
		remaining := 1024
		if err := isolatedSourceUntracked(ws, 0, &remaining); err != nil {
			return err
		}
	} else if err := ForkWorktreeClean(ws); err != nil {
		return err
	}
	work, err := otherWork(repo, ws, f.head)
	if err == nil && len(work) > 0 {
		err = fmt.Errorf("the fork has commits that were not merged: %s", ui.List(work, "and"))
	}
	return err
}

// destroyLanded deletes a landed fork on this command's runtime, detected first: a merge with no
// gate never needed one before, and destroyLandedFork reads a zero runtime as "no services".
func (c *Control) destroyLanded(repo, name string, approval *landedFork) error {
	if err := c.ensureRuntime(); err != nil && !noRuntimeInstalled(c.cfg) {
		return fmt.Errorf("kept the merged fork: stopping its services needs the container runtime (%w) — start it, then run coop fork rm %s", err, name)
	}
	return destroyLandedFork(c.rt, repo, name, approval, box.ConfigExposureRoots(c.cfg)...)
}

func destroyLandedFork(rt runtime.Runtime, repo, name string, approval *landedFork, exposedRoots ...string) error {
	unlock, err := lockForkForMerge(repo, name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := approval.validateRemoval(repo, name); err != nil {
		return err
	}
	identity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return err
	}
	if hasGeneration {
		if pending, err := ForkHasPendingLand(repo, identity); err != nil {
			return err
		} else if pending {
			return errors.New("land finalization is still pending; rerun merge before destroying the fork")
		}
		if active, err := tasks.ForkTaskState(repo, identity); err != nil {
			return err
		} else if active {
			return errors.New("landed fork still owns canonical task authority")
		}
	}
	_ = stopForkServices(rt, repo, name, exposedRoots...) // best effort; the warnings name what failed
	// Services have writable binds and stopping them can take time. Check again
	// after teardown, not merely before giving those processes their last turn.
	if err := approval.validateRemoval(repo, name); err != nil {
		return err
	}
	if err := box.RetireForkApprovals(context.Background(), repo, forkspace.Workspace(repo, name), exposedRoots...); err != nil {
		return fmt.Errorf("kept the merged fork: co:op could not retire its approvals (%w) — fix what this names, then run coop fork rm %s", err, name)
	}
	if err := destroyForkWorkspace(rt, repo, name, approval.info); err != nil {
		return err
	}
	if hasGeneration {
		if err := forkspace.RemoveGenerationIfMatchesLocked(repo, identity); err != nil {
			return err
		}
	}
	forkspace.RemoveLockLocked(repo, name)
	return nil
}

// mergeOne rebases a fork's branch onto the parent's HEAD and, when a gate is
// configured, checks that rebased fork before fast-forwarding the parent to it. A red
// gate leaves the parent as it was, so there is nothing to roll back. "green" thus
// means green against the tree as it stands now, not the stale base the fork was cut from. Reports whether the merge landed: landed=false with an error is a merge that
// did NOT happen, while landed=true WITH an error means the commits are in the parent but exact
// candidate bookkeeping or final validation failed — the caller reports it and stops, never rolls
// the land back. Task landing resumes from its durable intent; trailers alone never complete tasks.
func (c *Control) mergeOne(repo string, plan gatePlan, name string, force bool) (outcome mergeOutcome, retErr error) {
	return c.mergeOneMode(repo, plan, name, force, false)
}

// noteRebasing says the rebase starts, after the blank line a header left for it (blankBeforeRebase).
func (c *Control) noteRebasing(target string) {
	if c.blankBeforeRebase {
		c.blankBeforeRebase = false
		ui.Note("")
	}
	ui.Note("Rebasing onto %s", target)
}

// mergeOneMode keeps the batch-only empty decision inside the same lifecycle lock as land-journal
// replay and task authority inspection. Single-fork merge gives an empty fork a no-op landing
// approval, which cleanup validation also uses.
func (c *Control) mergeOneMode(repo string, plan gatePlan, name string, force, skipEmpty bool) (outcome mergeOutcome, retErr error) {
	ws, refusal := ForkWorkspace(repo, name)
	if refusal != nil {
		return mergeOutcome{}, refusal
	}
	unlock, err := lockForkForMerge(repo, name)
	if err != nil {
		return mergeOutcome{}, err
	}
	defer unlock()
	if _, refusal := ForkWorkspace(repo, name); refusal != nil {
		return mergeOutcome{}, refusal
	}
	if plan.expected != nil {
		if err := checkAutoCandidate(repo, name, plan.expected, nil); err != nil {
			return mergeOutcome{}, err
		}
	}
	if identity, isolated, err := isolatedForkIdentity(repo, name); err != nil {
		return mergeOutcome{}, err
	} else if isolated {
		if plan.expected != nil {
			return mergeOutcome{}, errors.New("cannot automatically merge an isolated fork")
		}
		return c.mergeIsolatedLocked(repo, plan, name, identity, force, skipEmpty, nil)
	}
	pin, info, err := forkspace.Pin(ws)
	if err != nil {
		return mergeOutcome{}, fmt.Errorf("pin fork before land: %w", err)
	}
	defer func() {
		if outcome.approval == nil {
			pin.Close()
		}
	}()
	if err := RefuseShallowFork(ws, name); err != nil {
		return mergeOutcome{}, err
	}
	if err := gitFetchInto(repo, ws, name); err != nil {
		return mergeOutcome{}, fmt.Errorf("%s: git fetch: %w", name, err)
	}
	identity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return mergeOutcome{}, err
	}
	finishLand := func(landed bool, head string, err error) (mergeOutcome, error) {
		result := mergeOutcome{landed: landed}
		if !landed || err != nil {
			return result, err
		}
		approval := &landedFork{pin: pin, info: info, identity: identity, hasGeneration: hasGeneration, head: head}
		if err := approval.validateLand(repo, name); err != nil {
			return result, err
		}
		result.approval = approval
		return result, nil
	}
	if plan.parentRef == "" {
		plan.parentRef, err = mergeParentRef(repo)
		if err != nil {
			return mergeOutcome{}, err
		}
	}
	if err := plan.readSparse(repo); err != nil {
		return mergeOutcome{}, err
	}
	if plan.acceptedSparse != "" {
		if err := acceptSparse(repo, identity, name, *plan.sparse, plan.acceptedSparse); err != nil {
			return mergeOutcome{}, err
		}
	}
	if hasGeneration {
		if intent, ok, err := readLandIntent(repo, identity); err != nil {
			return mergeOutcome{}, err
		} else if ok {
			ui.Note("Finishing interrupted merge bookkeeping for %s.", name)
			finished, landed, err := c.advanceTaskLand(repo, ws, name, plan, intent)
			return finishLand(landed, finished.RebasedHead, err)
		}
	}
	ref := "refs/heads/review/" + name
	if skipEmpty && forkspace.GitOut(repo, "rev-list", "--count", "HEAD.."+ref) == "0" {
		if !hasGeneration {
			return mergeOutcome{skipped: true}, nil
		}
		summary, err := tasks.ReadForkTaskStateSummary(repo, identity)
		if err != nil {
			return mergeOutcome{}, err
		}
		if !summary.Active() {
			return mergeOutcome{skipped: true}, nil
		}
	}
	if err := checkParentOperation(repo, plan.parentRef, false); err != nil {
		return mergeOutcome{}, err
	}
	if err := checkSparse(repo, name, *plan.sparse); err != nil { // again right before the files change
		return mergeOutcome{}, err
	}
	warns, scanErr := PolicyScan(repo, ref)
	reviewIt := [2]string{"Review it:", "coop fork review " + name}
	if scanErr != nil && !force {
		return mergeOutcome{}, ui.CommandFailed(fmt.Sprintf("co:op could not check fork %s", name),
			"co:op could not check the fork's changes against the merge policy, so it did not merge them.\n"+scanErr.Error(),
			reviewIt, [2]string{"Merge without the check:", "coop fork merge " + name + " --force"})
	}
	if len(warns) > 0 && !force {
		return mergeOutcome{}, ui.CommandFailed(fmt.Sprintf("Fork %s changes files co:op flags as risky", name),
			strings.Join(warns, "\n"), reviewIt, [2]string{"Merge anyway:", "coop fork merge " + name + " --force"})
	}
	// A rebase refuses over uncommitted changes to tracked files. Say so before "Rebasing onto", which
	// would read as a rebase that failed, and before the land journal or the rebase touches anything.
	if err := requireTrackedClean(ws, name); err != nil {
		return mergeOutcome{}, err
	}
	if err := checkInterruptedRebase(repo, ws, name); err != nil {
		return mergeOutcome{}, err
	}
	// Say which branch we're landing onto — merge rebases onto your *current* branch,
	// so this is your chance to notice you're on the wrong one. Said only once a rebase does start,
	// not above a refusal that never rebases.
	target := strings.TrimPrefix(plan.parentRef, "refs/heads/")
	if target == "HEAD" {
		target = "the current commit (detached HEAD)"
	}
	if hasGeneration {
		candidate, hasCandidate, err := tasks.ReadForkCandidate(repo, identity)
		if err != nil {
			return mergeOutcome{}, err
		}
		indexes, problems := tasks.IndexedForkAssignments(repo, identity)
		if len(problems) > 0 {
			return mergeOutcome{}, errors.Join(problems...)
		}
		if len(indexes) > 0 && !hasCandidate {
			return mergeOutcome{}, noReviewedWorkError(repo, name, identity)
		}
		if hasCandidate {
			if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
				return mergeOutcome{}, err
			}
			head, tree := forkspace.GitOut(ws, "rev-parse", "HEAD"), forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}")
			if err := tasks.ValidateForkCandidateLocked(repo, candidate, head, tree); err != nil {
				rebase, requested, rebaseErr := tasks.ReadForkCandidateRebase(repo, identity)
				if rebaseErr != nil {
					return mergeOutcome{}, rebaseErr
				}
				var open *tasks.ForkCandidateRebase
				if requested {
					open = &rebase
				}
				if drift := forkCandidateDrift(ws, name, candidate, head, open); drift != driftNone {
					return mergeOutcome{}, candidateDriftError(ws, name, candidate, head, drift, open, true)
				}
				return mergeOutcome{}, fmt.Errorf("%s reviewed candidate is stale: %w", name, err)
			}
			// A person's edit to a finished task's task.md is kept or refused here, before anything lands.
			if err := tasks.CheckForkCandidateTaskFiles(repo, candidate); err != nil {
				return mergeOutcome{}, fmt.Errorf("%s: %w", name, err)
			}
			if err := c.refuseReviewedMergeCommits(repo, name, candidate); err != nil {
				return mergeOutcome{}, err
			}
			// A new receipt must not make a later resolution look like
			// the interrupted rebase of this candidate.
			if err := checkForkOperation(ws, name); err != nil {
				return mergeOutcome{}, err
			}
			intent := landIntent{
				Version: landIntentVersion, Candidate: candidate, ParentRef: plan.parentRef,
				ParentBefore: forkspace.GitOut(repo, "rev-parse", "HEAD"), Phase: landPreparing, CreatedAt: time.Now().UTC(),
			}
			if err := writeLandIntent(repo, intent); err != nil {
				return mergeOutcome{}, err
			}
			c.noteRebasing(target)
			finished, landed, err := c.advanceTaskLand(repo, ws, name, plan, intent)
			return finishLand(landed, finished.RebasedHead, err)
		}
	}
	parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
	tip := forkspace.GitOut(ws, "rev-parse", "--verify", "refs/heads/"+name)
	c.noteRebasing(target)
	// Rebase the fork onto the parent's HEAD inside the fork's OWN clone — an isolated candidate.
	// The parent tree is NOT touched here, so a red gate below has nothing to roll back.
	if plan.image != "" && hasGeneration {
		if err := forkspace.EnsurePrivateObjectsLocked(repo, identity); err != nil {
			return mergeOutcome{}, err
		}
	}
	if forkspace.ValidObjectID(tip) && forkspace.ValidObjectID(parentHead) { // else the rebase refuses
		if err := forkspace.WriteUncheckedRebase(repo, name, forkspace.UncheckedRebase{Tip: tip, Onto: parentHead, Named: true}); err != nil {
			return mergeOutcome{}, err
		}
	}
	if err := c.rebaseForkOntoParent(repo, ws, name, parentHead, nil); err != nil {
		// The rebase moved nothing, so there is no result for the next merge to check.
		if forkspace.GitOut(ws, "rev-parse", "--verify", "refs/heads/"+name) == tip {
			err = errors.Join(err, forkspace.RemoveUncheckedRebase(repo, name))
		}
		return mergeOutcome{}, err
	}
	landedHead, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return mergeOutcome{}, fmt.Errorf("inspect candidate before land: %w", err)
	}
	if err := refuseLostMergeWork(repo, ws, name, parentHead, tip, landedHead); err != nil {
		return mergeOutcome{}, err
	}
	if err := forkspace.RemoveUncheckedRebase(repo, name); err != nil {
		return mergeOutcome{}, err
	}
	// Gate the CANDIDATE (the rebased fork), never the live parent — with the parent's own gate
	// policy. A red gate leaves the parent exactly as it was: no reset --hard of a shared tree.
	if plan.image != "" {
		run, gateErr := c.mergeChecks(repo, name, ws, parentHead, landedHead, plan)
		if errors.Is(gateErr, errMergeTreeChanged) {
			return mergeOutcome{}, gateErr
		}
		if gateErr != nil {
			return mergeOutcome{}, &gateStartError{name: name, cause: gateErr}
		}
		if !run.green {
			return mergeOutcome{}, checksFailed(name, ws, run)
		}
	} else {
		c.noteUncommittedGate(repo, nil) // no checks, though the last commit may configure some
	}
	update := ForkUpdate{ParentRef: plan.parentRef, ParentHead: parentHead, CheckedHead: landedHead, Sparse: *plan.sparse}
	if err := c.FastForwardParent(repo, ws, name, update); err != nil {
		return mergeOutcome{}, err
	}
	hydrateLanded(repo, parentHead, landedHead)
	// The parent has the fork's work, so a fork kept after the merge has changed nothing yet.
	SetForkBase(repo, ws, landedHead)
	// A fork with no task candidate lands Git only. Canonical task completion is never inferred from
	// a trailer; generation candidates above carry exact task and projection authority.
	return finishLand(true, landedHead, nil)
}

// noReviewedWorkError refuses to merge a fork that holds tasks but has published no reviewed work.
// A fork loop publishes its work once it takes no other task, so the refusal names the tasks not
// reviewed yet and the flag that makes the loop stop as soon as they are.
func noReviewedWorkError(repo, name string, identity forkspace.Identity) error {
	assignments, err := tasks.ForkAssignments(repo, identity)
	if err != nil {
		return err
	}
	var open []string
	for _, assignment := range assignments {
		if phase := assignment.Record.Fork.Phase; phase != tasks.ForkAssignmentReviewing && phase != tasks.ForkAssignmentReady {
			open = append(open, assignment.Item.ID)
		}
	}
	cause := "its loop stopped before the final review of all its work"
	if len(open) == 0 {
		// A final review that started and was stopped holds the fork's work: its loop takes no new
		// task until that review ends, so a plain rerun finishes it, as the stop message says.
		if summary, err := tasks.ReadForkTaskStateSummary(repo, identity); err == nil && summary.Candidate {
			return fmt.Errorf("%s has no reviewed work to merge: its final review did not finish — run its loop again to finish it: coop fork %s --loop, then merge it", name, name)
		}
	}
	if len(open) == 1 {
		cause = open[0] + " is not reviewed yet"
	} else if len(open) > 1 {
		cause = ui.List(open, "and") + " are not reviewed yet"
	}
	return fmt.Errorf("%s has no reviewed work to merge: %s — run its loop again with --stop-after-review, then merge it when it stops", name, cause)
}

// rebaseForkOntoParent rebases the fork's branch onto the parent's current HEAD inside the fork's
// OWN clone (ws), producing the landing candidate WITHOUT touching the parent, so forks land as a
// linear replay, never a merge commit. Box commits are unsigned (the box holds no key); when you
// sign, the rebase re-signs the rewritten commits with your host key (-f forces the rewrite so even
// a fast-forward land gets signed), the signing config coming from the parent via
// forkspace.TrustedSignArgs, never the fork.
// A fork landing a reviewed candidate passes it: its copies of commits the branch has rewritten
// (tasks.ForkOwnBase) are then left out of the rebase itself, so none of them can land, whatever
// git's own matching of changes would have skipped or kept.
func (c *Control) rebaseForkOntoParent(repo, ws, name, head string, candidate *tasks.ForkCandidate) (err error) {
	// A rebase that FAILS is aborted below, but a coop killed mid-rebase (a host crash, a SIGKILL)
	// leaves git's state dir behind, and every later merge then dies on the leftover state instead of
	// recovering it. Clear it first — under the same ownership rule as every other destructive path.
	if err := recoverInterruptedRebase(repo, ws, name); err != nil {
		return err
	}
	// The same refusal as mergeOneMode's, for a fork that changed while the merge waited on its prompt
	// or its journal: git would fail the rebase below with "You have unstaged changes".
	if err := requireTrackedClean(ws, name); err != nil {
		return err
	}
	if !forkspace.ValidObjectID(head) {
		// A parent with no commits yet → `git rebase ""` fails with a cryptic "invalid upstream";
		// give a clear cause instead.
		return fmt.Errorf("%s: the parent repo has no commits yet — make an initial commit before landing a fork", name)
	}
	// Every git command here runs on an agent-controlled tree (the fork ws AND the parent repo,
	// whose .git the agent could have poisoned), so all go through the hardened helpers — a planted
	// .git/hooks/* or malicious .git/config must not execute on the host (forkspace.GitHardening).
	if err := forkspace.GitFetchPinnedContext(context.Background(), repo, ws, head); err != nil {
		return fmt.Errorf("%s: fetching parent into the fork: %w", name, err)
	}
	// Rebase the fork's branch by NAME, not whatever the agent left checked out, so the branch we
	// sign and rebase is provably the same one the parent fast-forwards to (an agent that `git
	// checkout`ed a different branch in the ws can't make us land un-rebased, unsigned commits).
	// The switch itself happens on the real git dir (HEAD is rewritten there; the trusted view
	// would keep it to itself) and only on a clean tree; the rebase then runs under the view, where
	// the repository's config can name no filter, merge, or diff driver for it to run.
	if current := strings.TrimPrefix(forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD"), "refs/heads/"); current != name {
		if current == "" {
			if err := refuseUnheldCommits(ws, name); err != nil {
				return err
			}
		}
		if gitDirty(ws) {
			return fmt.Errorf("%s: the fork has %q checked out with uncommitted changes — commit or discard them, then re-run", name, current)
		}
		// A switch to a missing branch would leave HEAD on an empty one.
		if forkspace.GitOut(ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+name) == "" {
			return fmt.Errorf("%s: the fork has no branch %s — nothing was merged", name, name)
		}
		if err := checkForkOperation(ws, name); err != nil {
			return err
		}
		from := forkspace.GitOut(ws, "rev-parse", "HEAD")
		if err := forkspace.GitSwitchBranch(context.Background(), ws, name, forkspace.CheckoutEnv()); err != nil {
			return fmt.Errorf("%s: switching the fork to its own branch: %w", name, err)
		}
		if err := movedFiles(repo, ws, head, from, forkspace.GitOut(ws, "rev-parse", "HEAD")).restore(); err != nil {
			return err
		}
	}
	// Git replays the commits above upstream. With copies under the fork's work that is the newest
	// copy, and the commits go onto the branch: `rebase --onto <branch> <newest copy> <fork>`.
	upstream := []string{head}
	if candidate != nil {
		// The boundary was read for the reviewed commit, so that is the commit to replay from it.
		if tip := forkspace.GitOut(ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+name); tip != candidate.Head {
			return fmt.Errorf("%s: the fork's branch is not on its reviewed commit %s; nothing was merged", name, candidate.Head)
		}
		// A branch with nothing new has no rewritten commits, and landedAsReviewed then requires
		// the reviewed tree itself. Otherwise that check reads this same boundary, so a failure to
		// find it stops the merge: a plain rebase would replay commits the check sets aside.
		unmoved, err := tasks.InRawHistory(ws, head, candidate.Head)
		if err != nil {
			return fmt.Errorf("%s: reading the fork's history: %w", name, err)
		}
		if !unmoved {
			from, copies, err := tasks.ForkOwnBase(ws, head, candidate.Head, candidate.TaskIDs())
			if err != nil {
				return fmt.Errorf("%s: reading which commits are the fork's own: %w", name, err)
			}
			if copies > 0 {
				upstream = []string{"--onto", head, from}
			}
		}
	}
	var rebaseErr error
	var signOutput []byte
	signing := forkspace.WantsSigning()
	if err := checkForkOperation(ws, name); err != nil {
		return err
	}
	files, err := beforeRebase(repo, ws, forkspace.GitOut(ws, "rev-parse", "--verify", "refs/heads/"+name), head)
	if err != nil {
		return fmt.Errorf("%s: prepare its Git LFS files for the rebase: %w", name, err)
	}
	defer func() { err = errors.Join(err, files.restore()) }()
	env := append(forkspace.CheckoutEnv(), "GIT_REFLOG_ACTION="+mergeRebaseAction)
	if signing {
		args := append(forkspace.TrustedSignArgs(), "rebase", "-f", "--gpg-sign")
		signOutput, rebaseErr = gitSignQuiet(ws, env, append(append(args, upstream...), name)...)
	} else {
		_, rebaseErr = forkspace.GitOutErrWithEnv(ws, env, append(append([]string{"rebase"}, upstream...), name)...) // its error carries git's own words
	}
	if rebaseErr != nil {
		// Unmerged paths tell a conflict from any other refusal, such as signing, which leave none.
		conflicts := unmergedPaths(ws)
		if len(conflicts) == 0 {
			_, _ = os.Stderr.Write(signOutput) // what the signer said; a conflict's git hints stay out
		}
		if err := checkForkOperation(ws, name); err != nil {
			return err
		}
		_, _ = forkGitOut(ws, "rebase", "--abort")
		return &rebaseFailedError{name: name, branch: gitBranch(repo), ws: ws, onto: head, conflicts: conflicts, signing: signing, cause: rebaseErr}
	}
	// The fork stands on head now, so the parent's commits up to it are no changes of the fork's, even
	// if the checks below fail and leave it rebased.
	SetForkBase(repo, ws, head)
	return nil
}

// unmergedPaths lists the paths a stopped rebase left unmerged in ws, and leaves the fork's index as
// it found it: a diff of the work tree rewrites a stale index under index.lock whatever
// GIT_OPTIONAL_LOCKS says, so this read turns that off, as forkspace.WorkspaceChanges does. A
// failed read lists none, as the rebase's own error is what the caller reports.
func unmergedPaths(ws string) []string {
	out, _ := forkspace.GitOutput(ws, "-c", "diff.autoRefreshIndex=false", "diff", "--name-only", "--diff-filter=U", "-z")
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
}

// rebaseFailedError is a rebase onto the parent that git refused (a conflict, or signing) and that
// was aborted. Its advice fits a fork without a reviewed candidate; a task land gives its own.
// conflicts names the paths git could not merge, none when something else stopped it; signing says
// whether the rebase was signing its commits, and cause is git's own error.
type rebaseFailedError struct {
	name, branch, ws, onto string
	conflicts              []string
	signing                bool
	cause                  error
}

func (e *rebaseFailedError) Error() string { return e.block().Error() }

func (e *rebaseFailedError) block() *ui.UsageError {
	onto := parentBranchWords(e.branch)
	again := "coop fork merge " + e.name
	byHand := [][2]string{
		{"Rebase it by hand:", ForkGitCommand(e.ws, "rebase", e.onto, e.name)},
		{"After resolving conflicts, continue:", continueRebaseCommand(e.ws)},
		ForkGitDrivers,
		{"Then merge it:", again},
	}
	switch {
	case len(e.conflicts) > 0:
		return ui.CommandFailed("Fork "+e.name+"'s commits conflict with "+onto,
			"They conflict in "+fileList(e.conflicts)+". Nothing was merged.", byHand...)
	case e.signing:
		return ui.CommandFailed("Fork "+e.name+"'s commits could not be signed onto "+onto,
			"Git stopped while signing them. Its output is above. Nothing was merged.",
			[2]string{"Fix the signing, then merge again:", again})
	}
	cause := "Git stopped the rebase. Nothing was merged."
	if e.cause != nil {
		cause += "\n" + ui.SafeInline(e.cause.Error())
	}
	return ui.CommandFailed("Fork "+e.name+"'s commits could not be rebased onto "+onto, cause, byHand...)
}

// leftoverRebaseState returns the state directory of an unfinished rebase in ws, or "". Git keeps it
// in the worktree's own git dir — rebase-merge for the default backend, rebase-apply for the am one —
// and --git-path resolves it, in a plain clone as in a linked worktree.
func leftoverRebaseState(ws string) string {
	path := forkspace.GitOut(ws, "rev-parse", "--git-path", "rebase-merge")
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(ws, path)
	}
	return rebaseStateAt(path)
}

// untrustedRebaseState is rebase state sitting in the fork's OWN git dir rather than coop's
// trusted view of it — left by a rebase run outside coop (or planted). Coop never aborts it:
// an abort checks files out with that git dir's config, which is exactly what the view exists to
// keep off the host. It is named so the human can finish it by hand.
func untrustedRebaseState(ws string) string {
	out, err := forkspace.GitRefCommand(context.Background(), ws, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge").Output()
	if err != nil {
		return ""
	}
	return rebaseStateAt(strings.TrimSpace(string(out)))
}

// rebaseStateAt is the rebase state directory that exists: merge, the path of rebase-merge, or the
// rebase-apply Git keeps beside it.
func rebaseStateAt(merge string) string {
	if merge == "" {
		return ""
	}
	for _, path := range []string{merge, filepath.Join(filepath.Dir(merge), "rebase-apply")} {
		if pathExists(path) {
			return path
		}
	}
	return ""
}

// forkGitError is Git's own error in a fork, drawn as block: the command that helps carries the many
// flags that keep the fork's hooks off, so it needs a line of its own.
type forkGitError struct {
	block *ui.UsageError
	cause error
}

func (e *forkGitError) Error() string   { return e.block.Error() }
func (e *forkGitError) Unwrap() []error { return []error{e.block, e.cause} }

// forkStateError is a refusal because of what fork checkout ws holds, err, with the command that shows it.
func forkStateError(ws, headline string, err error) *forkGitError {
	return &forkGitError{cause: err, block: ui.CommandFailed(headline, err.Error(),
		[2]string{"Check the fork:", ForkGitCommand(ws, "status")}, ForkGitDrivers,
		[2]string{"", "Finish or undo what it shows, then try again."})}
}

// JoinForkErrors is errors.Join, but when one of errs is drawn as a block, which is then all a person
// sees, the block says what the others say too.
func JoinForkErrors(errs ...error) error {
	joined := errors.Join(errs...)
	at := slices.IndexFunc(errs, func(err error) bool { return errors.As(err, new(*forkGitError)) })
	if at < 0 {
		return joined
	}
	var drawn *forkGitError
	errors.As(errs[at], &drawn)
	block := *drawn.block
	for i, err := range errs {
		if i != at && err != nil {
			block.Cause += "\n" + err.Error()
		}
	}
	return &forkGitError{block: &block, cause: joined}
}

// A clean staging area is possible halfway through a Git operation.
// Only Coop's private rebase state belongs to the recovery path.
func checkForkOperation(ws, name string) error {
	if err := forkspace.CheckGitPublication(ws); err != nil {
		return &forkGitError{cause: err, block: ui.CommandFailed("Fork "+name+" has an unfinished Git operation",
			ui.SafeInline(err.Error())+".",
			[2]string{"Check the fork:", ForkGitCommand(ws, "status")}, ForkGitDrivers,
			[2]string{"", "Finish the operation, then try again."})}
	}
	return nil
}

// movedSinceRebase reports whether the branch that the unfinished rebase in dir replays is on another
// commit than when it started. Git moves the branch last, so either somebody moved it since, or the
// rebase was done but for its cleanup: an abort would put the branch back and drop those commits.
func movedSinceRebase(ws, name, dir string) (bool, error) {
	branch, err := os.ReadFile(filepath.Join(dir, "head-name"))
	if err != nil || strings.TrimSpace(string(branch)) != "refs/heads/"+name {
		return false, nil // state too short-lived to have a start, or another branch's: Git's abort judges it
	}
	start, err := os.ReadFile(filepath.Join(dir, "orig-head"))
	if err != nil {
		return false, nil
	}
	tip, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", "refs/heads/"+name)
	return tip != strings.TrimSpace(string(start)), err
}

// clearLeftoverRebase ends the unfinished rebase that a killed co:op left in dir, and reports whether it
// kept a branch that has moved since, with its files, rather than put it back.
func clearLeftoverRebase(ws, name, dir string) (kept bool, err error) {
	if kept, err = movedSinceRebase(ws, name, dir); err != nil {
		return false, err
	}
	if kept {
		return true, forkspace.DropViewOperation(ws)
	}
	// Not forkspace.GitRun: git's own stderr is the only explanation a human gets for a failed abort.
	_, err = forkGitOut(ws, "rebase", "--abort")
	return false, err
}

// recoverInterruptedRebase clears rebase state a CRASHED land left in the fork's clone, so the next
// merge recovers instead of failing on it forever. Recovery is destructive — `rebase --abort` resets
// that worktree — so it runs only when the fork's lifecycle state names nobody who could still be
// running (same pid + start-token test the stop path signals by; see forkspace.StateOwner). Both
// outcomes are loud: what was found and what was done, or who owns it and how to stop them.
func recoverInterruptedRebase(repo, ws, name string) error {
	if dir := untrustedRebaseState(ws); dir != "" {
		return ui.CommandFailed("Fork "+name+" has a rebase in progress",
			"Its state ("+filepath.Base(dir)+") is in the fork's own git dir, which co:op does not run Git against. Nothing was merged.",
			unfinishedRebaseRows(ws, [2]string{"Then merge it:", "coop fork merge " + name})...)
	}
	if err := checkForkOperation(ws, name); err != nil {
		return err
	}
	dir := leftoverRebaseState(ws)
	if dir == "" {
		return nil
	}
	if pid, held := forkspace.StateOwner(repo, name); held {
		owner := "an owner co:op cannot verify"
		if pid > 0 {
			owner = fmt.Sprintf("pid %d", pid)
		}
		return fmt.Errorf("%s: the fork worktree has an unfinished rebase (%s) from an interrupted land, but its lifecycle state is still held by %s — stop it first: coop fork stop %s", name, filepath.Base(dir), owner, name)
	}
	ui.Warn("fork %s has an unfinished rebase (%s) from an interrupted land — clearing it to recover the worktree", name, filepath.Base(dir))
	kept, err := clearLeftoverRebase(ws, name, dir)
	if err != nil {
		return &forkGitError{cause: err, block: ui.CommandFailed("co:op could not abort fork "+name+"'s interrupted rebase",
			ui.SafeInline(err.Error()),
			[2]string{"See where it stopped:", ForkGitCommand(ws, "status")},
			[2]string{"Abort it by hand:", ForkGitCommand(ws, "rebase", "--abort")}, ForkGitDrivers,
			[2]string{"Then merge it:", "coop fork merge " + name})}
	}
	if kept {
		ui.Detail("%s has moved since that rebase started, so its commits and files stay as they are", name)
		return nil
	}
	ui.Detail("aborted the unfinished rebase; %s is back on its branch", name)
	return nil
}

// A switch between branches at the same commit leaves the object ID
// unchanged. Keep the full ref, or HEAD for a detached checkout.
func mergeParentRef(repo string) (string, error) {
	out, err := forkspace.GitOutput(repo, "rev-parse", "--symbolic-full-name", "HEAD")
	ref := strings.TrimSuffix(out, "\n")
	if err != nil || ref != "HEAD" && !strings.HasPrefix(ref, "refs/heads/") {
		return "", errors.Join(errors.New("could not identify the parent branch"), err)
	}
	return ref, nil
}

func checkMergeParentRef(repo, expected string) error {
	current, err := mergeParentRef(repo)
	if err != nil {
		return err
	}
	return matchMergeParentRef(current, expected)
}

func matchMergeParentRef(current, expected string) error {
	if current != expected {
		return ui.CommandFailed("The parent branch changed",
			"The merge was prepared for "+ui.SafeInline(strings.TrimPrefix(expected, "refs/heads/"))+".",
			[2]string{"", "Return to that checkout and retry the merge."})
	}
	return nil
}

// The private Git view used for a fast-forward may omit the parent's
// paused operation. Check the actual worktree, including after the gate.
func checkParentOperation(repo, ref string, journaled bool) error {
	err := forkspace.CheckGitPublication(repo)
	if err != nil {
		if refusal := parentRefusal(err, journaled); refusal != nil {
			return refusal
		}
		return fmt.Errorf("check git status and wait for Git to finish before merging again: %w", err)
	}
	return checkMergeParentRef(repo, ref)
}

// ForkUpdate identifies the parent used for rebase and the candidate sent to checks.
type ForkUpdate struct {
	ParentRef, ParentHead, CheckedHead string
	Sparse                             forkspace.SparseCheckout // the project's, when the merge began
}

// FastForwardParent checks the parent and fetched commit under ref authority.
// External Git clients do not take that lock. Git also refuses divergence
// during the final merge, but --ff-only alone would accept an earlier parent.
func (c *Control) FastForwardParent(repo, ws, name string, update ForkUpdate) error {
	if err := gitFetchInto(repo, ws, name); err != nil {
		return fmt.Errorf("%s: git fetch: %w", name, err)
	}
	// This is coop's own host-side ref mutation on the PARENT checkout — the same worktree a `coop
	// loop` there may be validating a completion against. The ref-authority lock keeps this
	// fast-forward from landing inside that loop's validate→consume window (and vice versa), so
	// landing a fork can never trip the loop's own compare-and-swap.
	release, lockErr := tasks.LockRefAuthority(c.cfg, repo)
	if lockErr != nil {
		return fmt.Errorf("%s: acquire ref authority for %s: %w", name, repo, lockErr)
	}
	defer release()
	checked := update.CheckedHead
	if !forkspace.ValidObjectID(checked) || forkspace.GitOut(repo, "rev-parse", "--verify", "refs/heads/review/"+name) != checked {
		return fmt.Errorf("%s: the fork changed during its checks. Review it and retry the merge", name)
	}
	// Name untracked collisions separately from a changed parent.
	if collisions := untrackedCollisions(repo, checked, false); len(collisions) > 0 {
		return fmt.Errorf("%s: the fork adds %s, which %s already has as untracked files — nothing landed; move or delete them, then merge again", name, fileList(collisions), repo)
	}
	if !forkspace.ValidObjectID(update.ParentHead) || forkspace.GitOut(repo, "rev-parse", "HEAD") != update.ParentHead {
		return fmt.Errorf("%s: the parent changed during the merge — nothing landed. Retry to rebase onto the new HEAD", name)
	}
	if err := checkForkOperation(ws, name); err != nil {
		return err
	}
	if err := checkParentOperation(repo, update.ParentRef, false); err != nil {
		return err
	}
	return fastForward(repo, ws, name, update.ParentHead, checked, update.Sparse)
}

// fastForward moves the parent's branch and files from one commit to the fork's landing head, and
// brings the Git LFS payloads those commits name, which no Git transfer carries: the fork goes after
// the merge, and its copy was the only one. The caller holds ref authority and just saw the parent
// at from. sparse is the project's sparse checkout when the merge began.
func fastForward(repo, ws, name, from, head string, sparse forkspace.SparseCheckout) error {
	ctx := context.Background()
	if err := checkSparse(repo, name, sparse); err != nil {
		return err
	}
	var elsewhere string
	if err := withPayloads(func(ctx context.Context) (err error) {
		elsewhere, err = forkspace.CopyLandedLFS(ctx, ws, repo, repo, from, head)
		return err
	}); err != nil {
		return fmt.Errorf("%s: could not copy the fork's Git LFS files into %s — nothing landed: %w", name, repo, err)
	}
	// Under the trusted view Git LFS finds no payload and fails the checkout partway, so it leaves the
	// pointers and hydrateLanded writes the files. Git overwrites an ignored file, such as your local
	// .env, unless told not to. LANGUAGE keeps the words matched below in English.
	merge, err := sparse.MergeCommand(ctx, repo, append(forkspace.CheckoutEnv(), "LANGUAGE=en"), "merge", "--ff-only", "--no-overwrite-ignore", head)
	if err != nil {
		return err
	}
	incoming, err := forkspace.ChangedFiles(ctx, repo, from, head)
	if err != nil {
		return err
	}
	if taken, err := sparseOverwrites(ctx, repo, from, head, sparse); err != nil {
		return fmt.Errorf("%s: look for files the merge would replace — nothing landed: %w", name, err)
	} else if len(taken) > 0 {
		return untrackedInTheWay(name, repo, fileList(taken))
	}
	// The record comes before the first file changes, so interruptedCheckoutRefusal knows each of them.
	if err := forkspace.WriteMergeCheckout(repo, name, forkspace.MergeCheckout{From: from, To: head}); err != nil {
		return err
	}
	// With Git LFS set up only in the project's config, the view calls a hydrated file changed, and the
	// merge would not replace it.
	var pointers map[string]bool
	// The record goes only once the files are back, or Git's own error says what it left.
	putBack := func() {
		if len(pointers) == 0 || hydrateProject(repo, from, pointers, forkspace.HydrateLFSFiles) {
			_ = forkspace.RemoveMergeCheckout(repo, name)
		}
	}
	if err := withPayloads(func(ctx context.Context) (err error) {
		pointers, err = forkspace.DehydrateLFSFiles(ctx, repo, incoming)
		return err
	}); err != nil {
		putBack()
		return fmt.Errorf("%s: prepare the Git LFS files of %s — nothing landed: %w", name, repo, err)
	}
	out, err := merge.CombinedOutput()
	if err = forkspace.GitStalled(merge, err); err == nil {
		_ = forkspace.RemoveMergeCheckout(repo, name) // the branch has moved, so one left over is never used
		if elsewhere != "" {
			ui.Warn("the fork's Git LFS files are in the project's .git/lfs, not in its lfs.storage (%s): co:op follows only the one in your global Git config, since a box can change the project's — copy .git/lfs/objects there before git lfs push",
				ui.SafeInline(elsewhere))
		}
		if sparse.Active() {
			noteLeftOut(repo, from, head)
		}
		return nil
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != from {
		return fmt.Errorf("%s: the parent advanced during the merge — nothing landed; re-run to rebase onto the new HEAD", name)
	}
	if merge.ProcessState == nil || merge.ProcessState.Exited() {
		// Git gave up by itself and says why below. Only a killed one leaves its record to the next merge.
		putBack()
	}
	if said := string(out); strings.Contains(said, "untracked working tree files would be") || strings.Contains(said, "would lose untracked files") {
		// git status does not list an ignored file, so only git's own list names it.
		return untrackedInTheWay(name, repo, strings.TrimSpace(said))
	}
	return fmt.Errorf("%s: git could not update the files in %s, and the branch did not move: %w: %s — check git status there, since some files may have changed, then merge again", name, repo, err, strings.TrimSpace(string(out)))
}

func untrackedInTheWay(name, repo, files string) error {
	return fmt.Errorf("%s: the fork changes files that %s has and Git does not track, so nothing landed: %s — move or delete those files, then merge again", name, repo, files)
}

// hydrateLanded writes the Git LFS files a land left as pointers in the parent checkout, as the
// person's own Git would have. The commits are already in the branch, so a file it cannot write is
// named with the command that does, and never fails the land. Where neither your config nor the
// project's sets up Git LFS they stay pointers, since your own Git would call the payloads changes.
func hydrateLanded(repo, from, head string) {
	if !forkspace.UsesLFS(repo) {
		return
	}
	names, err := forkspace.ChangedFiles(context.Background(), repo, from, head)
	if err != nil {
		ui.Warn("could not list the Git LFS files the merge changed (%v) — git lfs ls-files in %s shows which are still pointers", err, repo)
		return
	}
	hydrateProject(repo, head, names, forkspace.HydrateLandedLFSFiles)
}

// hydrateProject writes the payloads of the named files of commit, which the project has checked out,
// with write, says which it could not write and the command that does, and reports whether it got
// through them all.
func hydrateProject(repo, commit string, names map[string]bool, write func(context.Context, string, string, map[string]bool) ([]string, error)) bool {
	var left []string
	err := withPayloads(func(ctx context.Context) (err error) {
		left, err = write(ctx, repo, commit, names)
		return err
	})
	_ = forkspace.DropViewLFSPayloads(repo) // only disk space, which the next merge frees
	if err != nil {
		next := "See which are still pointers: git lfs ls-files"
		if pointers, listErr := forkspace.UnhydratedLFSFiles(context.Background(), repo, commit, names); listErr == nil && len(pointers) > 0 {
			row := lfsCheckoutRow(pointers)
			next = row[0] + " " + row[1]
		}
		ui.Warn("could not write every Git LFS file the merge changed in %[2]s (%[1]s). %[3]s", ui.SafeInline(err.Error()), repo, next)
	}
	if len(left) > 0 {
		ui.Warn("%s still Git LFS pointers — run git lfs pull in %s: %s", ui.Count(len(left), "file is", "files are"), repo, fileList(left))
	}
	return err == nil
}

// mergeNeedsConfirmation refuses a merge nothing could confirm, as ui.ConfirmationRequired refuses
// an unanswered deletion: a merge also removes the fork, and without a terminal only --yes answers.
func mergeNeedsConfirmation() *ui.UsageError {
	return &ui.UsageError{
		Headline: "Confirmation required",
		Cause: "Merging brings the fork's commits into your branch and removes the fork.\n" +
			"Run this command in a terminal, or pass --yes to confirm.",
		Rows: [][2]string{{"Help:", ui.HelpCommand("coop fork merge")}},
	}
}

func (c *Control) ForkMerge(args []string) (int, error) {
	const usage = "coop fork merge <name> [<options>]"
	const sparseFlag = "--sparse-checkout"
	all, force, yes, sparse := false, false, false, ""
	var pos []string
	for i := 0; i < len(args); i++ {
		x := args[i]
		if value, ok := strings.CutPrefix(x, sparseFlag); ok && (value == "" || value[0] == '=') {
			value = strings.TrimPrefix(value, "=")
			if x == sparseFlag && i+1 < len(args) {
				i++
				value = args[i]
			}
			if sparse != "" {
				return 2, ui.RepeatedOption(sparseFlag, "coop fork merge")
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return 2, ui.MissingOptionValue(sparseFlag, "coop fork merge", "coop fork merge <name> --sparse-checkout <digest>")
			}
			sparse = value
			continue
		}
		switch x {
		case "--all":
			all = true
		case "--force", "-f":
			force = true
		case "--yes", "-y":
			yes = true
		default:
			if strings.HasPrefix(x, "-") {
				return 2, ui.UnknownOptionAmong(x, "coop fork merge", []string{"--all", "--force", "-f", sparseFlag, "--yes", "-y"})
			}
			pos = append(pos, x)
		}
	}
	name, err := oneForkName("merge", usage, pos)
	if err != nil {
		return 2, err
	}
	// Validate the static args before the environment: a missing <name> (without --all) is a usage
	// error (exit 2), not the dirty-tree / non-interactive error (exit 1) the env gates below report.
	if !all && name == "" {
		return 2, &ui.UsageError{
			// One command, two spellings: the second row continues the first instead of
			// pretending to be another instruction.
			Headline: `Missing fork name for "coop fork merge"`,
			Rows: [][2]string{
				{"Usage:", usage},
				{ui.Continuation, "coop fork merge --all [<options>]"},
				{"Help:", ui.HelpCommand("coop fork merge")},
			},
		}
	}
	if all && name != "" {
		return 2, ui.ConflictingOptions("<name>", "--all", "coop fork merge")
	}
	if all && sparse != "" {
		return 2, ui.ConflictingOptions("--all", sparseFlag, "coop fork merge")
	}
	if !all && !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork merge")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if sparse != "" {
		if _, isolated, err := isolatedForkIdentity(repo, name); err != nil {
			return 1, err
		} else if isolated {
			return 2, &ui.UsageError{Headline: "Option " + sparseFlag + " does not apply to isolated fork " + name,
				Cause: "An isolated fork cannot merge into a sparse checkout.", Rows: [][2]string{{"Help:", ui.HelpCommand("coop fork merge")}}}
		}
	}
	// One confirmation covers a whole batch. Select its checks once, but
	// keep image preparation lazy for refusals and interrupted landings.
	gate := sync.OnceValues(func() (gatePlan, error) {
		plan, err := c.mergeGate(repo)
		plan.acceptedSparse = sparse
		return plan, err
	})
	return c.mergeSelected(repo, name, all, force, yes, gate)
}

type selectGate func() (gatePlan, error)

func (c *Control) mergeSelected(repo, name string, all, force, yes bool, gate selectGate) (int, error) {
	var err error
	var names []string
	if all {
		names, err = forkspace.Names(repo)
		if err != nil {
			return -1, err
		}
		for _, n := range names {
			if !forkspace.ValidExistingName(n) {
				return 2, InvalidForkName(n, "coop fork merge")
			}
			if err := CheckWorkerStateFormat(repo, n); err != nil {
				return 1, err
			}
		}
	} else if err := CheckWorkerStateFormat(repo, name); err != nil {
		return 1, err
	} else if _, refusal := ForkWorkspace(repo, name); refusal != nil {
		return 2, refusal // before a dirty tree or a confirmation asks about it
	}
	if all {
		for _, n := range names {
			if _, isolated, err := isolatedForkIdentity(repo, n); err != nil {
				return 1, err
			} else if isolated {
				return c.forkMergeIsolatedBatch(repo, names, force, yes, gate)
			}
		}
	} else if identity, isolated, err := isolatedForkIdentity(repo, name); err != nil {
		return 1, err
	} else if isolated {
		return c.forkMergeIsolatedCommand(repo, name, identity, force, yes, false, gate)
	}
	// Exit 3 (ExitCheckoutChanged) tells a tool that nothing ran and the person's checkout, not the
	// fork, must change: the desktop app offers Merge again here rather than sending the fork back.
	if refusal := interruptedCheckoutRefusal(repo); refusal != nil {
		return ExitCheckoutChanged, refusal
	}
	if gitTrackedDirty(repo) {
		refusal := ui.CommandFailed("Your working tree has uncommitted changes",
			"Merging needs a clean working tree.", [2]string{"", "Commit or stash them, then merge again."})
		refusal.ExitCode = ExitCheckoutChanged
		return ExitCheckoutChanged, refusal
	}
	// Merging lands work and (by default) deletes the fork. A non-interactive run has
	// no one to answer the prompts, so refuse rather than proceed on the default —
	// pass --yes to opt in explicitly.
	if !yes && !ui.CanAsk() {
		return 2, mergeNeedsConfirmation()
	}
	parentRef, err := mergeParentRef(repo)
	if err != nil {
		return 1, err
	}
	plan, err := gate()
	if err != nil {
		return -1, err
	}
	if plan.parentRef == "" {
		plan.parentRef = parentRef
	} else if err := matchMergeParentRef(parentRef, plan.parentRef); err != nil {
		return 1, err
	}
	if err := plan.readSparse(repo); err != nil {
		return 1, err
	}
	if all {
		return c.forkMergeAll(repo, names, plan, force, yes)
	}
	ws, refusal := ForkWorkspace(repo, name) // name is non-empty here (the !all && name=="" check above returned)
	if refusal != nil {
		return 2, refusal
	}
	// Rebasing/deleting a fork whose loop is still mid-iteration corrupts the in-flight work and
	// orphans the worker. Stop the loop first.
	if err := fetchForkForMerge(repo, ws, name); err != nil {
		if block := mergeRefusal(err); block != nil {
			return blockExit(block), block
		}
		if isForkMergeLifecycleError(err) {
			return 1, err
		}
		return -1, err
	}
	ref := "refs/heads/review/" + name
	ahead := forkspace.GitOut(repo, "rev-list", "--count", forkLogRange(repo, ref))
	ins, del := forkspace.ParseShortstat(forkspace.GitOut(repo, "diff", "--shortstat", forkDiffRange(repo, ref)))
	aheadN, _ := strconv.Atoi(ahead)
	ui.Note("Merge fork %s into %s", name, strings.TrimPrefix(plan.parentRef, "refs/heads/"))
	ui.Note("  %s · +%d −%d", ui.Count(aheadN, "commit"), ins, del)
	if s := c.host.costLine(ws); s != "" {
		ui.Note("  Reported cost: %s", s)
	}
	// A list Git cannot read prints no rows here: the merge's policy scan reports that failure.
	if changes, err := readForkChanges(repo, ref); err == nil {
		noteRuns(forkRuns(repo, ref, changes))
	}
	// One blank line ends the header: before the question, or, with --yes, before "Rebasing onto". A
	// refusal before any rebase brings its own, so the header's would make two.
	if yes {
		c.blankBeforeRebase = true
	} else {
		ui.Note("")
	}
	if !approve("Merge these commits?", yes) {
		ui.Note("")
		ui.Note("Cancelled. No commits merged.")
		return 1, nil // a declined confirmation exits 1, as every other one does: nothing changed
	}
	result, err := c.mergeOne(repo, plan, name, force)
	defer result.approval.close()
	owedBlank := c.blankBeforeRebase // no rebase started to print it
	c.blankBeforeRebase = false
	if result.landed {
		// Say it BEFORE any error: the commits are in the parent branch either way.
		ui.Note("")
		ui.OK("Merged fork %s into %s", name, gitBranch(repo))
	}
	if err != nil {
		// A refusal draws its block and exits as that block says; the commits stayed where they were.
		if block := mergeRefusal(err); block != nil && !result.landed {
			return blockExit(block), block
		}
		if owedBlank {
			ui.Note("")
		}
		// A landed fork whose queue reconciliation failed keeps its workspace and its exit code: the
		// human is being asked to check the queue, so this is no moment to delete anything.
		ui.Error("%v", err)
		return 1, nil
	}
	if !result.landed {
		return 1, nil
	}
	// The merge landed the committed work (via review/<name>); an interrupted iteration can still leave
	// uncommitted changes in the fork's worktree, so keep a dirty fork with a note rather than discard it.
	if gitDirty(ws) {
		ui.Alert("The fork still has uncommitted changes",
			"The fork was kept so you can review those files.",
			[2]string{"Open it:", "coop fork open " + name})
		return 0, nil
	}
	if work, _ := otherWork(repo, ws, result.approval.head); len(work) > 0 {
		ui.Alert("The fork still has commits that were not merged",
			"A merge takes only the fork's branch "+name+". Not merged: "+ui.List(work, "and")+".\nThe fork was kept.",
			[2]string{"Open it:", "coop fork open " + name},
			[2]string{"Or delete it:", "coop fork rm " + name + " --force"})
		return 0, nil
	}
	// Default-No delete confirm (the land above was the default-Yes step); --yes is already required
	// for a non-interactive run, so this only prompts at a TTY. Declining just keeps the landed fork.
	ui.Note("")
	if forkHasServices(repo, name) {
		ui.Note("Will be permanently deleted:")
		ui.Note("  - This fork's service containers, Docker volumes, and their stored data.")
		ui.Note("")
	}
	if ui.DestroyGate("Delete the merged fork", yes) == nil {
		// --yes asked nothing, so there is no answered question to separate from what follows.
		if !yes {
			ui.Note("")
		}
		if err := c.destroyLanded(repo, name, result.approval); err != nil {
			if isForkMergeLifecycleError(err) {
				return 1, err
			}
			return -1, err
		}
		ui.OK("Deleted fork %s", name)
		return 0, nil
	}
	ui.Note("")
	ui.Note("Kept fork %s.", name)
	return 0, nil
}

// forkMergeAll lands every fork as a revalidating rebase queue: each is rebased onto
// the result of the previous one and re-gated, so a later fork can't ride in green
// against a base that an earlier landing already changed. It stops at the first
// conflict or gate failure, leaving the remaining forks untouched.
func (c *Control) forkMergeAll(repo string, names []string, plan gatePlan, force, yes bool) (int, error) {
	if len(names) == 0 {
		ui.Note("No forks to merge.")
		return 0, nil
	}
	// Never touch a fork whose loop is still running — rebasing/deleting its live worktree corrupts
	// in-flight work and orphans the worker. Skip those with a notice and land the rest.
	skip := map[string]bool{}
	live := runningForkNames(repo, names)
	for _, n := range live {
		skip[n] = true
	}
	if len(skip) == len(names) {
		ui.Note("No forks are ready to merge. %s running or need cleanup.",
			ui.Count(len(live), "fork is", "forks are"))
		for _, n := range live {
			ui.Note("  Stop it: coop fork stop %s", n)
		}
		return 0, nil
	}
	eligible := make([]string, 0, len(names))
	for _, n := range names {
		if !skip[n] {
			eligible = append(eligible, n)
		}
	}
	if plan.parentRef == "" {
		ref, err := mergeParentRef(repo)
		if err != nil {
			return 1, err
		}
		plan.parentRef = ref
	}
	ui.Note("Process %s for merge into %s", ui.Count(len(eligible), "fork"), strings.TrimPrefix(plan.parentRef, "refs/heads/"))
	for _, n := range eligible {
		ui.Note("  %s", n)
	}
	if len(live) > 0 {
		ui.Note("")
		ui.Note("Will be kept:")
		for _, n := range live {
			ui.Note("  - %s is still running and will be skipped.", n)
		}
	}
	ui.Note("")
	ui.Note("After processing:")
	ui.Note("  - Each fork that lands will be deleted.")
	ui.Note("  - A fork with no new commits or pending landing will be kept.")
	if anyForkHasServices(repo, eligible) {
		ui.Note("  - Service containers, Docker volumes, and stored data for forks that land will be deleted.")
	}
	ui.Note("")
	// Landing every fork also DELETES each one — and unlike the single-fork path (which prompts per
	// fork), this runs unattended. Ask once before destroying anything; --yes (already required for a
	// non-interactive run) skips the prompt.
	if err := ui.DestroyGate("Merge and delete forks that land", yes); err != nil {
		return ui.DeclineExit(err), ForkCancelled(err, "coop fork merge", "No fork was merged or deleted.")
	}
	// --yes asked nothing, so there is no answered question to separate from the first fork.
	if !yes {
		ui.Note("")
	}
	var landed []string
	var cleanupErrors []error
	for _, n := range names {
		if skip[n] {
			continue
		}
		ws := forkspace.Workspace(repo, n)
		result, err := c.mergeOneMode(repo, plan, n, force, true)
		if result.skipped {
			ui.Note("Skipped %s — no new commits or pending landing.", n)
			result.approval.close()
			continue
		}
		if result.landed {
			ui.Note("") // a section of its own, after the landing's gate output and any warning
			ui.OK("Merged fork %s into %s", n, gitBranch(repo))
			// Keep the fork when its worktree still holds uncommitted work (an interrupted iteration),
			// and when its queue reconciliation failed — deleting a workspace right after an
			// unexplained bookkeeping failure removes the one thing left to inspect.
			if gitDirty(ws) {
				ui.Note("Kept fork %s — it still has uncommitted changes.", n)
			} else if err == nil {
				if work, _ := otherWork(repo, ws, result.approval.head); len(work) > 0 {
					ui.Note("Kept fork %s — it still has commits that were not merged: %s.", n, ui.List(work, "and"))
				} else if destroyErr := c.destroyLanded(repo, n, result.approval); destroyErr != nil {
					ui.Alert("Merged fork "+n+", but its cleanup is incomplete", destroyErr.Error())
					cleanupErrors = append(cleanupErrors, fmt.Errorf("cleanup fork %s: %w", n, destroyErr))
				} else {
					ui.OK("Deleted fork %s", n)
				}
			}
			landed = append(landed, n)
		}
		result.approval.close()
		if err != nil {
			remaining := remainingForks(names, skip, landed, n)
			// A refusal with a plain form of its own keeps it here, with what the batch did and left.
			headline, cause := "Could not merge fork "+n, err.Error()
			var rows [][2]string
			if result.landed {
				// Its commits are in the branch; only the bookkeeping after them failed.
				headline = "Merged fork " + n + ", but its records did not finish"
			} else if block := mergeRefusal(err); block != nil {
				headline, cause, rows = block.Headline, block.Cause, block.Rows
			}
			lines := []string{"Merged: " + mergedList(landed) + "."}
			if cause != "" {
				lines = append([]string{cause}, lines...)
			}
			if len(remaining) > 0 {
				lines = append(lines, "Untouched: "+ui.List(remaining, "and")+".")
			}
			ui.Failure(headline, strings.Join(lines, "\n"), rows...)
			return 1, ui.Reported(errors.Join(append(cleanupErrors, err)...))
		}
	}
	if len(landed) == 0 {
		return 0, nil
	}
	ui.Note("")
	ui.OK("Merged %s", ui.Count(len(landed), "fork"))
	if err := errors.Join(cleanupErrors...); err != nil {
		return 1, err
	}
	return 0, nil
}

// forkHasServices reports whether removing this fork would also remove service containers and
// their volumes, so a confirmation can name that loss instead of implying only a checkout goes.
func forkHasServices(repo, name string) bool {
	return box.ComposeFileAt(forkspace.Workspace(repo, name), project.DefaultCompose) != ""
}

func anyForkHasServices(repo string, names []string) bool {
	for _, n := range names {
		if forkHasServices(repo, n) {
			return true
		}
	}
	return false
}

// mergedList names what actually landed before a failure, so a halted batch reports durable
// results rather than a bare count.
func mergedList(landed []string) string {
	if len(landed) == 0 {
		return "nothing"
	}
	return ui.List(landed, "and")
}

// remainingForks is the eligible forks a halted batch never touched — named, so nobody has to
// diff the list themselves.
func remainingForks(names []string, skip map[string]bool, landed []string, failed string) []string {
	done := map[string]bool{failed: true}
	for _, n := range landed {
		done[n] = true
	}
	var out []string
	for _, n := range names {
		if !skip[n] && !done[n] {
			out = append(out, n)
		}
	}
	return out
}

// forkTaskQueuePath names the task queue a repository-relative path lies in, or "" when it lies in
// none or is the queue's README. It compares Keys: .AGENT/tasks/… is the real queue on a Mac.
func forkTaskQueuePath(repo, path string) string {
	rel := hostsurface.Key(filepath.ToSlash(filepath.Clean(path)))
	// Every configured queue, including a subproject's, ends in .agent/tasks.
	if !strings.Contains(rel, tasks.TasksRoot+"/") {
		return ""
	}
	roots := []string{tasks.TasksRoot}
	if dirs, err := project.TaskDirs(repo); err == nil {
		roots = append(roots, dirs...)
	}
	for _, root := range roots {
		root = filepath.ToSlash(filepath.Clean(root))
		if inside, ok := strings.CutPrefix(rel, hostsurface.Key(root)+"/"); ok && inside != hostsurface.Key("README.md") {
			return root
		}
	}
	return ""
}
