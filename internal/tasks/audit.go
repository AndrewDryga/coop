// Package tasks is coop's task-authority engine: the folder-mode task/backlog queue (a task's
// lifecycle state IS the directory it sits in), the durable claim + kernel-flock lease + ref
// authorities that decide who may act on a task and its checkout right now, and the trusted
// completion audit that a host applies to a box's finished work before trusting it. Command-line
// wiring, loop orchestration and fork landing remain in their owning packages.
//
// The full four-authority map — claim, lease, checkout (owned by internal/loop), ref — with their
// mechanisms, hold times, and workflow-specific lock nesting lives in
// .agent/kb/task-authority-model.md; read that first, this
// comment does not repeat it.
package tasks

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The Coop-Task trailer binds a commit to the task it completes. The agent writes it
// (loop.LoopWorkPrompt instructs it); the HOST controller reads it to verify attempts, resume informed
// after a crash, and bind reviewed fork candidates to exact assigned tasks. A trailer alone never
// authorizes queue completion. Without it nothing links a commit to a task, so "one task = one commit"
// is unobservable and a crash between commit and folder-move is ambiguous.
const (
	CoopTaskTrailer             = "Coop-Task"
	auditReopenHistoryLimit     = 4096
	auditReachableHistoryLimit  = 100000
	auditReachableEdgeLimit     = 200000
	auditReachableByteLimit     = 128 << 20
	auditLinearHistoryByteLimit = 128 << 20
	auditReopenCommitSizeLimit  = 1 << 20
	auditTaskTrailerValueLimit  = 4096
	auditTreeObjectSizeLimit    = 4 << 20
	auditTreeObjectCountLimit   = 100000
	auditTreeEntryLimit         = 1000000
	auditTreeByteLimit          = 64 << 20
	auditHistoryOutputLimit     = 20 << 20
	auditDiffOutputLimit        = 64 << 20
	auditMetadataOutputLimit    = 2 << 20
)

// CommitInfo is a commit's short sha and subject line — the same shape internal/loop's own
// commitInfo mirrors rather than shares; see its parseLoopCommits for the one-site conversion between
// the two.
type CommitInfo struct{ SHA, Subject string }

type TaskTrailerCommit struct {
	Info          CommitInfo
	fullSHA       string
	authorName    string
	authorEmail   string
	authorDate    string
	commitMessage string
	Values        []string
	Malformed     bool
}

// TaskTrailerCommits uses one NUL-delimited Git stream, so a trailer value can never be confused
// with the next commit record without paying one process launch per commit. Git's trailer parser
// identifies the final trailer block; the explicit inner separator preserves empty and duplicate
// Coop-Task occurrences so callers can fail closed. It returns an error rather than an ok-bool so a
// caller that REPORTS the failure (rather than just failing closed) has a cause to hand the human.
func TaskTrailerCommits(repo, rangeExpr string, reverse bool) ([]TaskTrailerCommit, error) {
	args := []string{"log"}
	if reverse {
		args = append(args, "--reverse")
	}
	format := "%h%x00%s%x00%(trailers:key=" + CoopTaskTrailer + ",only,unfold,separator=%x1f)"
	args = append(args, "-z", "--format="+format)
	if rangeExpr != "" {
		args = append(args, rangeExpr)
	}
	cmd, err := forkspace.GitCommand(context.Background(), repo, args...)
	if err != nil {
		return nil, err
	}
	raw, err := auditCommandOutput(cmd, auditHistoryOutputLimit)
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	fields := strings.Split(string(raw), "\x00")
	if len(fields) == 0 || fields[len(fields)-1] != "" || (len(fields)-1)%3 != 0 {
		return nil, errors.New("git log returned a truncated commit stream")
	}
	commits := make([]TaskTrailerCommit, 0, (len(fields)-1)/3)
	for i := 0; i < len(fields)-1; i += 3 {
		record := TaskTrailerCommit{Info: CommitInfo{SHA: fields[i], Subject: fields[i+1]}}
		if fields[i+2] != "" {
			for _, trailer := range strings.Split(fields[i+2], "\x1f") {
				key, value, ok := strings.Cut(trailer, ":")
				if !ok || !strings.EqualFold(strings.TrimSpace(key), CoopTaskTrailer) {
					record.Malformed = true
					continue
				}
				record.Values = append(record.Values, strings.TrimSpace(value))
			}
		}
		commits = append(commits, record)
	}
	return commits, nil
}

// auditStderrLimit caps the git diagnostic auditCommandOutput keeps for its error.
const auditStderrLimit = 4 << 10

// cappedBuffer keeps the first limit bytes written to it and drops the rest, so a chatty command
// cannot grow it without bound and never blocks on it.
type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func auditCommandOutput(cmd *exec.Cmd, limit int64) ([]byte, error) {
	stderr := &cappedBuffer{limit: auditStderrLimit}
	if cmd.Stderr == nil {
		cmd.Stderr = stderr
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	overflow := int64(len(raw)) > limit
	if overflow || readErr != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	waitErr := cmd.Wait()
	if overflow {
		return nil, fmt.Errorf("command output exceeds %d bytes", limit)
	}
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return nil, fmt.Errorf("%w: %s", waitErr, detail)
		}
		return nil, waitErr
	}
	return raw, nil
}

// CommitsForTask returns the short shas whose sole Coop-Task trailer equals id. rangeExpr limits
// the search (e.g. "base..HEAD"); empty scans all of HEAD's reachable history.
func CommitsForTask(repo, rangeExpr, id string) []string {
	shas, _ := TaskCommits(repo, rangeExpr, id)
	return shas
}

// BoundCommitPublished says whether commit may already be shared, so advice must never tell an
// agent to rewrite it: a remote-tracking ref reaches it. In a fork's clone those refs are the
// parent's branches as of its creation or its last merge, so a commit the parent branch has counts
// too. When git cannot say, it answers true, and the advice built on it blocks for a person.
// It only picks advice: the completion check never asks it.
func BoundCommitPublished(repo, commit string) bool {
	refs, err := forkspace.GitOutErr(repo, "for-each-ref", "--count=1", "--contains", commit, "--format=%(refname)", "refs/remotes/")
	return err != nil || refs != ""
}

// TaskCommits is CommitsForTask for a caller that must tell a task with no commit from a history it
// could not read.
func TaskCommits(repo, rangeExpr, id string) ([]string, error) {
	var shas []string
	commits, err := TaskTrailerCommits(repo, rangeExpr, false)
	if err != nil {
		return nil, err
	}
	for _, commit := range commits {
		if !commit.Malformed && len(commit.Values) == 1 && commit.Values[0] == id {
			shas = append(shas, commit.Info.SHA)
		}
	}
	return shas, nil
}

// gateGuardGlobs name the files that DEFINE what "green" means — the candidate's own verifier: the
// Makefile/gate, the loop + project config, the presets (the prompts and models of the lead and the
// roles that do and review the work), the hooks, CI. A task that edits these could weaken the
// gate to pass itself (cross-vendor review is no defense when every reviewer trusts the same mutable
// oracle). A trailing "/" matches a directory prefix; else an exact base name. They are written as
// hostsurface.Key spells them: lower case.
var gateGuardGlobs = []string{
	"makefile", "gnumakefile",
	".agent/project.yaml", ".agent/loop.yaml", ".agent/presets/",
	".agent/skills/sweep/", "queue-guard.sh",
	".claude/hooks/", ".claude/settings.json", ".claude/settings.local.json",
	".github/workflows/",
}

// isGateGuardPath reports whether a repo-relative path is gate-defining (in gateGuardGlobs). It
// judges the path's hostsurface.Key, so every spelling counts: on a Mac, MAKEFILE is the Makefile
// the gate runs.
func isGateGuardPath(f string) bool {
	f = hostsurface.Key(f)
	for _, g := range gateGuardGlobs {
		if strings.HasSuffix(g, "/") {
			if strings.HasPrefix(f, g) {
				return true
			}
		} else if f == g || strings.HasSuffix(f, "/"+g) {
			return true
		}
	}
	return false
}

// ProtectedGateFiles filters an arbitrary file list down to the deterministic, deduplicated set
// that defines the gate. Project sources are exact paths from the trusted startup config; built-in
// guards remain immutable. Iteration detection and review context pass the same list.
func ProtectedGateFiles(files, projectSources []string) []string {
	declared := make(map[string]bool, len(projectSources))
	for _, path := range projectSources {
		declared[hostsurface.Key(path)] = true
	}
	seen := map[string]bool{}
	for _, f := range files {
		if f = strings.TrimSpace(f); f != "" && (isGateGuardPath(f) || declared[hostsurface.Key(f)]) {
			seen[f] = true
		}
	}
	hits := make([]string, 0, len(seen))
	for f := range seen {
		hits = append(hits, f)
	}
	slices.Sort(hits)
	return hits
}

// ProtectedGateChanges returns the gate-defining files a commit range (base..head) touched — the
// boring first step of the verifier trust boundary: detect (host-side, deterministic) when a task
// edited its own checker, so the review can be told to scrutinize it rather than trust it blind.
// Empty when the range is empty or touched none. An error means the files could not be listed: a
// box can break the objects or refs the read needs, so a caller treats the range as a possible
// gate change, never as one that touched none.
func ProtectedGateChanges(repo, base, head string, projectSources []string) ([]string, error) {
	if base == "" || head == "" {
		return nil, fmt.Errorf("list the files changed in %q..%q: the range has no commit at one end", base, head)
	}
	if base == head {
		return nil, nil
	}
	out, err := forkspace.GitOutput(repo, "diff", "--no-renames", "--name-only", "-z", base+".."+head)
	if err != nil {
		return nil, err
	}
	return ProtectedGateFiles(strings.Split(out, "\x00"), projectSources), nil
}

// QueueSnapshot maps task id → state across the hosts for UI and audit bookkeeping.
func QueueSnapshot(hosts []string) (map[string]string, error) {
	m := map[string]string{}
	for _, h := range hosts {
		items, err := ReadOpenTaskTree(h)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			m[t.ID] = t.State
		}
	}
	return m, nil
}

func aggregateDuplicateTaskIDs(hosts []string) ([]string, error) {
	return taskIDDuplicates(hosts, false)
}

func NonArchivedDuplicateTaskIDs(hosts []string) ([]string, error) {
	return taskIDDuplicates(hosts, true)
}

func taskIDDuplicates(hosts []string, requireLive bool) ([]string, error) {
	counts := map[string]int{}
	live := map[string]bool{}
	for _, host := range hosts {
		items, err := ReadOpenTaskTree(host)
		if err != nil {
			return nil, err
		}
		for _, task := range items {
			counts[task.ID]++
			if task.State != StateDone {
				live[task.ID] = true
			}
		}
	}
	var duplicates []string
	for id, count := range counts {
		if count > 1 && (!requireLive || live[id]) {
			duplicates = append(duplicates, id)
		}
	}
	slices.Sort(duplicates)
	return duplicates, nil
}

// auditHistory reads the repository and HEAD commit the audit checks a reopen record against, from
// the project folder the caller resolved — the same history the record was captured from. Read from
// a queue folder instead (a member's .agent/tasks, a --tasks queue), git searches upward for the
// repository, and a trusted git view refuses a search that reaches the home folder, as it does when
// the home folder itself is the project. No project means no history: the audit
// refuses rather than let `git -C ""` read whatever repository holds the working directory.
func auditHistory(project string) (repo, head string) {
	if project == "" {
		return "", ""
	}
	if out, err := forkspace.GitOutErr(project, "rev-parse", "--show-toplevel", "HEAD^{commit}"); err == nil {
		if at := strings.LastIndexByte(out, '\n'); at > 0 && validAuditReopenHead(out[at+1:]) {
			return out[:at], out[at+1:]
		}
	}
	// No commit yet, or git failed: which of the two is known is asked one by one.
	return forkspace.GitOut(project, "rev-parse", "--show-toplevel"), forkspace.GitOut(project, "rev-parse", "--verify", "HEAD^{commit}")
}

// closeHistory is the history one close judges: the project's repository and HEAD, found once, and
// the commits carrying Coop-Task trailers, walked at most once, so the binding count and the host's
// proof of the binding read the same commits.
type closeHistory struct {
	repo, head string
	walked     bool
	history    rawTaskHistory
	err        error
}

func newCloseHistory(project string) *closeHistory {
	repo, head := auditHistory(project)
	return &closeHistory{repo: repo, head: head}
}

// commits walks the history from head the first time and returns that walk every time.
func (h *closeHistory) commits() (rawTaskHistory, error) {
	if !h.walked {
		h.history, h.err = readRawTaskHistory(h.repo, h.head)
		h.walked = true
	}
	return h.history, h.err
}

// CompleteTrustedTask is the host equivalent of the provider completion boundary. It holds the
// task authority lock across move, finalization, and receipt creation so a concurrent loop can
// observe either the old state or an accepted done inode, never a transient. project is the
// project folder whose history a reopened task's audit reads. It always requires a finished
// checklist; only a person's `coop tasks done --force` waives that, and the host's `coop tasks done`
// for a task nobody ever wrote, both through completeTrustedTask.
func CompleteTrustedTask(project, root string, task Item) error {
	_, err := completeTrustedTask(project, root, task, completionOptions{})
	return err
}

// completionOptions are a person's choices at `coop tasks done`. The zero value is the strict
// completion every agent path uses.
type completionOptions struct {
	force bool // close despite an unfinished checklist or a second bound commit
	// unwritten closes a task nobody ever wrote (neverWritten) as its template checklist and state.md
	// stand. Only the host's `coop tasks done` sets it. It waives nothing else: a task with one real
	// item, a filled state.md or a commit carrying its trailer is refused as before.
	unwritten bool
	actor     ClaimActor // who ran it: a box session's actor when claimed is set
	// claimed accepts several commits carrying the trailer only from the task's holder (actor), the
	// rule for a box's tools, which complete any task nobody else holds.
	claimed bool
	session *SessionCompletion
	// refuse, when set, judges the task's owner record while the lease authority is held: a box's
	// tools refuse a task someone else holds (CompleteBoxTask), and `coop tasks done` refuses the
	// process a forced claim took the task from (takenOverRefusal).
	refuse func(TaskOwnerRecord) error
	// landed, when set, takes the task from the fork assignment that holds it, whose commit already
	// reached the project's branch (`coop tasks done --from-fork`), instead of refusing it.
	landed *landedForkRelease
}

// errFinalReviewRunning refuses a forced close while a loop's final review could reopen the task.
var errFinalReviewRunning = errors.New("a loop's final review is running")

// errLoopRunning refuses a forced close of a task bound twice while a loop runs: the loop's final
// review would take the close as its subject and stop, since it cannot enroll a second binding.
var errLoopRunning = errors.New("a loop is running")

// finalReviewRunning reports a final review's window whose owner is alive.
func finalReviewRunning(root string) (bool, error) {
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		return false, err
	}
	for id, window := range index.Windows {
		if !window.ReviewWindow {
			continue
		}
		if live, err := completionWindowOwnerLive(root, id); err != nil || live {
			return live, err
		}
	}
	return false, nil
}

func completeTrustedTask(project, root string, task Item, opts completionOptions) (_ *closeNotes, retErr error) {
	windows, err := beginTaskCompletionWindow(root, task.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCompletionWindowSetup, err)
	}
	accepted, wrote := false, false
	var acceptedTask QueuedTask
	defer func() {
		switch {
		case accepted:
			retErr = errors.Join(retErr, windows.rejectAndClose(acceptedTask))
		case wrote:
			retErr = errors.Join(retErr, windows.Abandon()) // recovery finishes or undoes the close
		default:
			// Refused before any write: nothing to recover, and a window left behind would keep the
			// index at the one-task version, which an older Coop, a running loop too, refuses.
			retErr = errors.Join(retErr, windows.Close())
		}
	}()
	authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("task %s is %w", task.ID, ErrTaskLeased)
		}
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, unlockLeaseFile(authority)) }()
	// A projected completion is only candidate-ready. Ordinary host completion must
	// refuse it before moving or normalizing the canonical folder; exact fork landing owns that
	// transition through its generation-bound journal, and a person's --from-fork takes it from the
	// exact assignment its caller checked.
	if opts.landed != nil {
		if err := opts.landed.requireOwner(root, task.ID); err != nil {
			return nil, err
		}
	} else if err := refuseForkTaskOwner(root, task.ID, "complete"); err != nil {
		return nil, err
	}
	if opts.refuse != nil {
		if record, owned, err := ReadTaskClaim(root, task.ID); err != nil {
			return nil, err
		} else if owned {
			if err := opts.refuse(record); err != nil {
				return nil, err
			}
		}
	}
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return nil, err
	}
	if !ok || current.Dir != task.Dir || current.State != task.State {
		return nil, errLeaseCandidateGone
	}
	if opts.session != nil {
		if err := opts.session.check(root, current); err != nil {
			return nil, err
		}
	}
	// --force waives this check and the binding count below, for a person only. Every other refusal
	// still applies, and without --force an accepted task whose checklist reopened still refuses,
	// receipt intact.
	var waived *forcedClose
	var open *IncompleteChecklistError
	// Judged again under the authority lock: the command read the task before taking it.
	unwritten := opts.unwritten && !opts.force && neverWritten(project, current)
	if opts.unwritten && !opts.force && !unwritten {
		return nil, errWrittenSinceCheck
	}
	if err := RequireCompletedChecklist(current); err != nil && !unwritten {
		if !opts.force || !errors.As(err, &open) {
			return nil, err
		}
		waived = &forcedClose{checklist: open}
	}
	// A done folder that already holds its receipt was closed before; forcing it again finishes it
	// without recording a second forced close.
	alreadyAccepted := false
	if current.State == StateDone {
		_, alreadyAccepted = readLeaseCompletionReceipt(authority, current.Dir)
	}
	// Several commits carrying the trailer are accepted when no review can lose by them, and log.md
	// names them. Otherwise a person may still accept them, since published history cannot drop a
	// trailer, but never while a loop runs: its final review would take the close as a subject it
	// cannot enroll.
	var bound, uncounted *ExtraBindingsError
	history := newCloseHistory(project)
	if !alreadyAccepted {
		extra, release, err := extraBindingsRisk(history, root, current.ID, windows, opts)
		defer func() { retErr = errors.Join(retErr, release()) }()
		switch {
		case err != nil:
			return nil, err
		case extra == nil:
		case extra.Uncounted != "":
			uncounted = extra
		case extra.Why == "":
			bound = extra
		case !opts.force:
			return nil, extra
		case extra.Running:
			return nil, errLoopRunning
		default:
			if waived == nil {
				waived = &forcedClose{}
			}
			waived.bindings = extra
		}
	}
	// A loop's final review running now would enroll this close, and its reviewer reopens a task with
	// skipped items, silently undoing the person's decision. So the person waits for it to end. A
	// task nobody wrote waits too: that review would have no commit to judge it by.
	if (waived != nil || unwritten) && !alreadyAccepted {
		running, err := finalReviewRunning(root)
		if err != nil {
			return nil, fmt.Errorf("inspect active final-review windows: %w", err)
		}
		if running {
			return nil, errFinalReviewRunning
		}
	}
	reopen, reopened, err := ReadAuditReopenRecord(root, task.ID)
	if err != nil {
		return nil, err
	}
	if reopened {
		repo, head := history.repo, history.head
		if reopen.UnblockPending {
			return nil, &auditCompletionStateError{message: fmt.Sprintf(
				"task %s has non-authorizing pending audit authority from an interrupted unblock; "+
					"run `coop tasks unblock %s` to activate it, then retry completion",
				task.ID, task.ID,
			)}
		}
		_, matchErr := auditReopenCurrentHistory(repo, head, task.ID, reopen)
		if !auditReopenRecordActive(reopen) || repo == "" || matchErr != nil {
			recovery := fmt.Sprintf(
				"run `coop tasks unblock %s \"restored or validated audited baseline\"`",
				task.ID,
			)
			if current.State != StateBlocked {
				recovery = fmt.Sprintf(
					"run `coop tasks block %s` without changing Git history, then %s",
					task.ID, recovery,
				)
			}
			return nil, &auditCompletionStateError{message: fmt.Sprintf(
				"task %s complete-history audit authority no longer matches current HEAD; "+
					"its exact recorded baseline is %s: %v — %s before completion",
				task.ID, reopen.BaselineHead, matchErr, recovery,
			)}
		}
	}
	wrote = true
	if err := clearLeaseCompletionReceipt(authority); err != nil {
		return nil, err
	}
	if current.State != StateDone {
		if err := MoveTaskDir(root, current, StateDone); err != nil {
			return nil, err
		}
		current.State = StateDone
		current.Dir = filepath.Join(root, StateDone, current.ID)
	}
	finish := finalizeCompletedTask
	if unwritten || waived != nil && waived.checklist != nil {
		finish = finishCompletedTask // accepted as its checklist stands
	}
	if err := finish(current.ID, current.Dir); err != nil {
		return nil, err
	}
	generation := ""
	if reopened {
		generation = reopen.Generation
	}
	lease := &TaskLease{root: root, id: current.ID, authority: authority}
	// A box can close another unclaimed task through this helper too. Only the host entry
	// grants proof that a concurrent work attempt may set aside, tied to the exact binding.
	if !opts.claimed && history.repo != "" && history.head != "" {
		if walked, err := history.commits(); err == nil && len(walked.bindings[current.ID]) == 1 {
			lease.hostCommit = walked.bindings[current.ID][0]
		}
	}
	if reopened {
		lease.Reopen = &reopen
	}
	if err := lease.MarkCompleted(current.Dir); err != nil {
		return nil, err
	}
	if reopened {
		if err := removeAuditReopenRecordIfMatches(root, task.ID, generation); err != nil {
			return nil, err
		}
	}
	// done ends a human claim same as block/unblock/release — a task in 99_done/ is never a loop
	// candidate again, so a leftover record would only ever be silent dead weight, but clearing it
	// here (not just in tasksFolderMoveWith) covers the interactive verb and a re-run of `done` on
	// an already-done task. Fork landing finalizes its exact candidate through its durable journal.
	released := false
	if opts.landed != nil {
		if released, err = opts.landed.release(root, task.ID); err != nil {
			return nil, err
		}
	} else if err := removeTaskOwnerRecord(root, task.ID); err != nil {
		return nil, err
	}
	acceptedTask = QueuedTask{Root: root, Item: current}
	accepted = true
	if released {
		if err := AppendTaskLogStrict(current.Dir, opts.landed.note()); err != nil {
			return nil, fmt.Errorf("task %s is done, but its log.md could not record where its work landed: %w", current.ID, err)
		}
	}
	if uncounted != nil && !alreadyAccepted {
		if err := AppendTaskLogStrict(current.Dir, uncountedCloseNote(uncounted)); err != nil {
			return &closeNotes{forced: waived}, fmt.Errorf("task %s is done, but its log.md could not say its commits were not counted: %w", current.ID, err)
		}
	}
	switch {
	case alreadyAccepted:
		return nil, nil
	case waived != nil:
		if waived.bindings == nil {
			waived.bindings = bound // a forced checklist still names the commits it accepted
		}
		// Last, so the note never outlives a close that failed; a retry finds the receipt instead.
		if err := AppendTaskLogStrict(current.Dir, forcedCompletionNote(waived)); err != nil {
			return &closeNotes{forced: waived}, fmt.Errorf("task %s is done, but its log.md could not record the forced close: %w", current.ID, err)
		}
		return &closeNotes{forced: waived, bound: waived.bindings}, nil
	case unwritten:
		// Last, as the forced note is, and for the same reason.
		if err := AppendTaskLogStrict(current.Dir, neverWrittenNote); err != nil {
			return &closeNotes{unwritten: true}, fmt.Errorf("task %s is done, but its log.md could not record that it was never written: %w", current.ID, err)
		}
		return &closeNotes{unwritten: true}, nil
	case bound != nil:
		if err := AppendTaskLogStrict(current.Dir, boundCloseNote(bound)); err != nil {
			return nil, fmt.Errorf("task %s is done, but its log.md could not name the %d commits that carry its trailer: %w", current.ID, bound.Found, err)
		}
		return &closeNotes{bound: bound}, nil
	}
	return nil, nil
}

// ExtraBindingsError is a task whose history holds more than one commit with its Coop-Task trailer.
// A final review can reopen a task only while it has exactly one. Without Why it is a report (loop
// start), an accepted close, or --from-fork's refusal, which needs exactly one commit. With Why it is
// a close refused because a review could lose its verdict now.
type ExtraBindingsError struct {
	TaskID  string
	Found   int
	Commits []string // "<short id> by <author>", the first few
	Why     string   // what a review could lose by the close, as a clause
	Running bool     // a loop is running: the close goes through once it ends
	// Earlier names the tasks a final review still waits on that were committed before some of these
	// commits, and where each review stands. The close goes through and says so (earlierReviews).
	Earlier []EarlierReview
	// Uncounted is why a host close could not count the commits at all; it goes through, noted.
	Uncounted string
	// Transient is another close finishing: running the same command again goes through.
	Transient bool
	// After is the remedy for a Why that waiting on a loop does not fix.
	After string
}

// EarlierReview is a task a final review still waits on that was committed before a close's
// commits. Reopened says that review already sent it back for more work, and Parked that it sits in
// 50_blocked/ for a person's decision, where no review runs until they answer.
type EarlierReview struct {
	ID               string
	Reopened, Parked bool
}

// earlierReviewOf is where the final review in record stands: reopened by its phase, parked while
// its task sits in 50_blocked/. This only picks a note's words, so a task Coop cannot find in its
// queue reads as not parked.
func earlierReviewOf(record PendingReviewRecord) EarlierReview {
	review := EarlierReview{ID: record.Task.Ref.ID, Reopened: record.Phase == PendingReviewReopened}
	for _, queue := range record.Plan.Queues {
		if queue.ID == record.Task.Ref.QueueID {
			current, ok, err := CurrentTask(queue.Root, review.ID)
			review.Parked = err == nil && ok && current.State == StateBlocked
		}
	}
	return review
}

func (e *ExtraBindingsError) facts(task string) string {
	return fmt.Sprintf("%s %s has %d commits carrying %q: %s", task,
		bindingLabel(e.TaskID), e.Found, CoopTaskTrailer+": "+e.TaskID, strings.Join(e.Commits, ", "))
}

func (e *ExtraBindingsError) Error() string {
	if e.Why == "" {
		return e.facts("task") + "; a task binds one commit, so make the follow-up unbound by dropping its trailer, or file a new task for that work"
	}
	return e.facts("task") + "; " + e.Why + "; " + strings.ToLower(e.Remedy()[:1]) + e.Remedy()[1:]
}

// Cause is the refusal as sentences.
func (e *ExtraBindingsError) Cause() string {
	if e.Why == "" {
		return e.facts("Task") + ". A task binds one commit."
	}
	return e.facts("Task") + ". " + prose.Start(e.Why) + "."
}

// Remedy is the way out: wait for the loop, or what the refusal names; without Why, keep the
// follow-up's work and drop only the binding it should not carry.
func (e *ExtraBindingsError) Remedy() string {
	switch {
	case e.Running:
		return "Wait for the loop to end"
	case e.After != "":
		return e.After
	}
	return "Make the follow-up unbound by dropping its trailer, or file a new task for that work"
}

// loopRunLockPrefix names the lock a loop holds on its checkout for its whole run (HoldLoopRun).
const loopRunLockPrefix = "\x00loop-run"

// loopRunWait bounds how long a loop's start waits for closes holding its run lock shared, and
// windowBusyWait how long such a close waits for another close's completion window to end. A close
// holds either for well under a second.
var loopRunWait, windowBusyWait = 10 * time.Second, 2 * time.Second

// lockLoopRun takes the run lock of the folder dir: a loop takes its checkout's, so every queue in
// it, the subprojects' and the ones that do not exist yet included, is covered. The key is the
// folder's device and inode, not its spelling, so two spellings of one folder (a symlink, or letter
// case on a case-insensitive volume) share one lock. Without create, a lock no loop ever took reads
// as os.ErrNotExist.
//
// Once locked the name must still be the file locked, as for every other lock here
// (lockLeaseAuthorityWith): a lock held on an unlinked file excludes nobody.
func lockLoopRun(dir string, create bool, how int) (*os.File, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("read the identity of %s", dir)
	}
	key := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s%d:%d", loopRunLockPrefix, stat.Dev, stat.Ino)))
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	for range leaseRelinkAttempts {
		file, err := openLeaseLock(registry, key+".lock", create)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(file.Fd()), how); err != nil {
			return nil, errors.Join(err, file.Close())
		}
		if leaseLockStillLinked(registry, key+".lock", file) {
			return file, nil
		}
		if err := unlockLeaseFile(file); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("the run lock of %s kept being removed while co:op waited for it", dir)
}

// lockLoopRunsAbove takes, shared and without waiting, the run lock of root and of every folder
// above it, so it meets the loop of whichever checkout holds the queue. Nothing inside the checkout,
// which a box can write, decides which folder that is. running is a loop holding one of them; the
// caller releases what it got either way.
func lockLoopRunsAbove(root string) (release func() error, running bool, err error) {
	var held []*os.File
	release = func() error {
		var errs []error
		for _, file := range held {
			errs = append(errs, unlockLeaseFile(file))
		}
		held = nil
		return errors.Join(errs...)
	}
	dir, err := filepath.EvalSymlinks(root)
	if err != nil {
		return release, false, err
	}
	for {
		file, err := lockLoopRun(dir, true, syscall.LOCK_SH|syscall.LOCK_NB)
		switch {
		case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
			return release, true, nil
		case err != nil:
			return release, false, err
		}
		held = append(held, file)
		parent := filepath.Dir(dir)
		if parent == dir {
			return release, false, nil
		}
		dir = parent
	}
}

// HoldLoopRun marks a loop running over repo's checkout from before it reads the done folders its
// final review diffs against until it exits: that review takes every task closed meanwhile as a
// subject, and it cannot enroll a task several commits are bound to. A close accepting such a task
// holds the same lock shared and refuses while a loop holds it (extraBindingsRisk). The loop waits
// briefly for such a close to finish, then refuses.
func HoldLoopRun(repo string) (release func() error, err error) {
	deadline := time.Now().Add(loopRunWait)
	for {
		file, err := lockLoopRun(repo, true, syscall.LOCK_EX|syscall.LOCK_NB)
		busy := errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
		switch {
		case err == nil:
			return func() error { return unlockLeaseFile(file) }, nil
		case !busy:
			return nil, fmt.Errorf("mark the loop running over %s: %w", repo, err)
		case time.Now().After(deadline):
			return nil, fmt.Errorf("another coop loop is running over %s, or a task close there has not finished — wait for it, then run this again", repo)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// extraBindingsRisk counts the commits carrying id's trailer and, when there are several, says
// whether a final review could lose its verdict by closing the task now. That is so while a loop runs
// (its final review takes the close as a subject), while a final review's window was left by a
// stopped loop (the next start enrolls what it saw), or while id is a pending final-review subject.
// A review waiting on a task committed before these commits loses nothing by the close: its reopen
// reads Git alone, never id's folder, and with a later task bound several times it pins its
// subject's commit and sets every later commit aside (captureReviewReopen), so its rework never
// rewrites them. That close goes through and names the task (Earlier). Anything Coop cannot read
// counts as a risk, and a run lock it cannot probe is an error even --force does not pass. With no
// risk the close accepts the commits and log.md names them. release holds the run lock shared until
// the close is done, so a loop cannot start between this check and the move. No repository, or no
// commit yet, has nothing to count; a history Coop cannot walk is left to the checks that need it,
// which fail closed.
func extraBindingsRisk(walk *closeHistory, root, id string, own *CompletionWindowSet, opts completionOptions) (extra *ExtraBindingsError, release func() error, err error) {
	release = func() error { return nil }
	repo, head := walk.repo, walk.head
	if repo == "" || head == "" {
		return nil, release, nil
	}
	history, err := walk.commits()
	switch {
	case err != nil && opts.claimed:
		// A box can make the walk fail (a huge commit, a deleted parent object), so its close is
		// refused rather than skipping every check below.
		return nil, release, fmt.Errorf("could not count the commits carrying this task's %s trailer (%v), so a session cannot close it; block it for a person instead", CoopTaskTrailer, err)
	case err != nil:
		// A person's or host agent's close never gets stuck on a history too large to walk; its log
		// says the commits were not counted.
		return &ExtraBindingsError{TaskID: id, Uncounted: err.Error()}, release, nil
	}
	shas := history.bindings[id]
	if len(shas) < 2 {
		return nil, release, nil
	}
	if record, exists, err := ReadAuditReopenRecord(root, id); err != nil {
		return nil, release, err
	} else if exists && record.TaggedRepair != nil && AuditReopenCurrentValid(repo, head, id, record) {
		return nil, release, nil
	}
	extra = extraBindings(repo, id, shas)
	refuse := func(why, after string) (*ExtraBindingsError, func() error, error) {
		extra.Why, extra.After = why, after
		return extra, release, nil
	}
	unreadable := func(what string, err error) (*ExtraBindingsError, func() error, error) {
		return refuse(fmt.Sprintf("co:op could not read %s to tell whether a final review would lose its verdict (%v)", what, err),
			"Fix what stops co:op reading it")
	}
	const loopRuns = "a loop is running in this checkout, and its final review cannot take a task that several commits are bound to"
	// The checkout holding the queue, not the project: a fork's queue closed from its parent is the
	// fork loop's.
	runs, running, err := lockLoopRunsAbove(root)
	release = runs
	switch {
	case running:
		extra.Running = true
		return refuse(loopRuns, "")
	case err != nil:
		return nil, release, fmt.Errorf("could not tell whether a loop is running in this checkout: %w", err)
	}
	// A loop holds the run lock, so a live window without it is another close finishing, which takes
	// a moment; a final review's window without it is a loop from a build before the lock.
	for deadline := time.Now().Add(windowBusyWait); ; time.Sleep(20 * time.Millisecond) {
		index, err := ReadCompletionWindowIndex(root)
		if err != nil {
			return unreadable("this queue's completion windows", err)
		}
		busy := false
		for windowID, window := range index.Windows {
			if own != nil && slices.ContainsFunc(own.windows, func(w completionWindow) bool { return w.root == root && w.id == windowID }) {
				continue
			}
			live, err := completionWindowOwnerLive(root, windowID)
			switch {
			case err != nil:
				return unreadable("this queue's completion windows", err)
			case live && window.ReviewWindow:
				extra.Running = true
				return refuse(loopRuns, "")
			case live:
				busy = true
			case window.ReviewWindow:
				var plan PendingReviewPlan // a window without one names the plain command
				if window.PendingReview != nil {
					plan = *window.PendingReview
				}
				return refuse("a loop stopped during its final review, and the next loop would take this close into that review, which cannot enroll a task that several commits are bound to",
					"Run "+plan.ReviewOnlyCommand()+" to finish that review")
			}
		}
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			extra.Transient = true
			return refuse("another completion is in progress in this queue", "Run the same command again")
		}
	}
	// A box completes only a task it claimed: its claim is what makes the extra commits its own work.
	if opts.claimed {
		record, owned, err := ReadTaskClaim(root, id)
		if err != nil {
			return unreadable("the task's claim", err)
		}
		if !owned || record.Kind == TaskOwnerFork || opts.actor.PID == 0 || !sameClaimant(record, opts.actor) {
			return refuse("this session has not claimed it, and only a task's holder closes it with commits that a final review could not reopen",
				"Claim it with tasks_claim first, or leave it to its owner")
		}
	}
	subjects, err := pendingReviewSubjects(repo, root)
	var review PendingReviewRecord // the task's own
	var pending bool
	if err == nil {
		// The task's own record is keyed by its queue, which a workspace scan could miss.
		review, pending, err = readPendingReviewRecord(root, id)
	}
	if err != nil {
		return unreadable("the pending final reviews", err)
	}
	var earlier []EarlierReview
	for _, subject := range subjects {
		subjectID := subject.Task.Ref.ID
		switch {
		case subjectID == id:
			if !pending {
				review, pending = subject, true // a same-id task in another queue counts as this one
			}
		// Not a refusal: that review's reopen sets these commits aside, so the close only names it,
		// once even when same-id tasks in two queues each have a record.
		case history.descendsFromAny(shas, history.bindings[subjectID]) &&
			!slices.ContainsFunc(earlier, func(e EarlierReview) bool { return e.ID == subjectID }):
			earlier = append(earlier, earlierReviewOf(subject))
		}
	}
	slices.SortFunc(earlier, func(a, b EarlierReview) int { return strings.Compare(a.ID, b.ID) })
	// Set before the refusal too, so a person's --force names them as a close without one does.
	extra.Earlier = earlier
	if pending {
		// Only a loop settles a pending review. It does so before any other work, and with
		// --review-only it then stops: it runs the review, or hands its tasks to a person when the
		// review cannot run (HandOverUnreadableReviews). The command is the one the review's own loop
		// recorded, so it names that loop's target and queues.
		return refuse("a loop's final review is still waiting on it, and that review can reopen it only while one commit carries its trailer",
			"Run "+review.Plan.ReviewOnlyCommand()+" to settle that review")
	}
	return extra, release, nil
}

// completionWindowOwnerLive reports whether the window's owner still holds its lock: a killed loop's
// record stays behind.
func completionWindowOwnerLive(root, id string) (bool, error) {
	live, err := lockLeaseAuthority(root, completionWindowLockPrefix+id, false, syscall.LOCK_SH|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	return false, unlockLeaseFile(live)
}

// uncountedCloseNote is the log line a host close leaves when it could not walk the history to count
// the commits carrying the task's trailer, so no review check ran either.
func uncountedCloseNote(e *ExtraBindingsError) string {
	return fmt.Sprintf("Closed without counting the commits carrying its %s trailer: co:op could not read the history (%s), so it could not tell whether a final review would lose its verdict.",
		CoopTaskTrailer, ui.SafeInline(e.Uncounted))
}

// boundCloseNote is the log line a close leaves when it accepted several commits carrying the task's
// trailer because no review could lose by them. It names a review still waiting on an earlier task.
func boundCloseNote(e *ExtraBindingsError) string {
	closed := fmt.Sprintf("Closed with %d commits carrying its %s trailer (%s).", e.Found, CoopTaskTrailer, strings.Join(e.Commits, ", "))
	if earlier := e.earlierReviews(); earlier != "" {
		return closed + " No loop was running and no final review was waiting on this task. " + earlier + " A later review cannot reopen this task."
	}
	return closed + " No loop was running and no final review was waiting on it or on a task before those commits, so none lost its verdict; a later review cannot reopen this task."
}

// earlierReviews says which tasks a final review still waits on were committed before the commits a
// close accepted, where each review stands, and what it can still ask for, for the task's log, the
// terminal and a box's answer alike. Such a review reopens its task with those commits set aside
// (captureReviewReopen), and a person's unblock moves a parked task past them, so the rework is one
// repair on top or a close without a commit, never a rewrite. Empty when no such review waits.
func (e *ExtraBindingsError) earlierReviews() string {
	if len(e.Earlier) == 0 {
		return ""
	}
	var waiting, reopened, parked []string
	for _, review := range e.Earlier {
		switch {
		case review.Parked:
			parked = append(parked, review.ID)
		case review.Reopened:
			reopened = append(reopened, review.ID)
		default:
			waiting = append(waiting, review.ID)
		}
	}
	var said []string
	if len(waiting) > 0 {
		said = append(said, "A final review is still waiting on "+earlierTasks(waiting, "task")+" committed earlier.")
	}
	if len(reopened) > 0 {
		said = append(said, "A final review sent "+earlierTasks(reopened, "task")+" committed earlier, back for more work.")
	}
	if len(parked) > 0 {
		are, it, its := "is", "it", "its"
		if len(parked) > 1 {
			are, it, its = "are", "them", "their"
		}
		said = append(said, fmt.Sprintf("%s committed earlier, %s blocked until a person decides on %s, and %s final review waits until then.",
			earlierTasks(parked, "Task"), are, it, its))
	}
	const fix = "the fix is a new commit on top or closing it again without a new commit, never a rewrite of history."
	switch {
	case len(e.Earlier) > 1:
		said = append(said, "If one of them needs more work, "+fix)
	case len(waiting) == 1:
		said = append(said, "If that review reopens "+bindingLabel(waiting[0])+", "+fix)
	case len(reopened) == 1:
		said = append(said, "For "+bindingLabel(reopened[0])+", "+fix)
	default:
		said = append(said, "Once "+bindingLabel(parked[0])+" is unblocked, "+fix)
	}
	return strings.Join(said, " ")
}

// earlierTasks names ids for earlierReviews, a long list cut with a count: "task x, which was" or
// "tasks x and y, which were", led by noun.
func earlierTasks(ids []string, noun string) string {
	if len(ids) == 1 {
		return noun + " " + bindingLabel(ids[0]) + ", which was"
	}
	names := make([]string, 0, bindingProblemsShown+1)
	for i, id := range ids {
		if i == bindingProblemsShown {
			names = append(names, fmt.Sprintf("%d more", len(ids)-i))
			break
		}
		names = append(names, bindingLabel(id))
	}
	return noun + "s " + ui.List(names, "and") + ", which were"
}

// boundTaskNote is what a person taking a task up again must know when history already binds it:
// a loop binds one commit per task, while a close outside a loop accepts follow-up commits carrying
// the trailer when no review can lose by them (extraBindingsRisk). Empty when nothing binds the task
// or the history cannot be walked.
func boundTaskNote(project, id string) (fact, remedy string) {
	repo, head := auditHistory(project)
	if repo == "" || head == "" {
		return "", ""
	}
	// Almost no task taken up is bound, and the walk below reads every commit there is. A binding
	// commit has the ID in its message, so when git finds none that does, there is nothing to walk for.
	// Only for advice: --grep stops at a NUL byte in a message and the walk does not, so a caller that
	// decides by a binding must walk.
	if named, err := forkspace.GitOutErr(repo, "log", "-1", "--format=%H", "--fixed-strings", "--grep="+id, head); err == nil && named == "" {
		return "", ""
	}
	bindings, ok := rawTaskBindings(repo, head)
	switch shas := bindings[id]; {
	case !ok || len(shas) == 0:
		return "", ""
	case len(shas) > 1:
		return extraBindings(repo, id, shas).facts("Task") + ".",
			"A loop cannot finish it, since a loop binds one commit per task. Close it yourself with coop tasks done once no loop is running."
	default:
		return fmt.Sprintf("Its commit %s already carries %s: %s.", shortCommit(shas[0]), CoopTaskTrailer, bindingLabel(id)),
			"If you close it yourself, further commits may carry that trailer too. If a loop will finish it, name the task in the message body instead: a loop binds one commit per task."
	}
}

// ReopenedClaimNote is what an agent claiming a reopened task must know before it commits: the
// reopen's authority accepts one repair commit without the trailer, or a close with no commit, so a
// commit carrying the trailer needs explicit host acceptance. A committed-block answer keeps its
// original one-binding rule (answeredBlockReopen). The loop tells its own agents (auditResumeLine, answeredResumeLine);
// a claim outside it tells the rest. Empty for any other task and when the record cannot be read:
// the claim already holds, and this is advice.
func ReopenedClaimNote(root, id string) string {
	record, ok, err := ReadAuditReopenRecord(root, id)
	if err != nil || !ok || !auditReopenRecordActive(record) {
		return ""
	}
	const stuck = " A commit with this task's trailer needs a person's explicit coop tasks unblock before work can continue."
	if record.Answered {
		return "This task goes on from the commit it already made: commit any fix as one commit without a " +
			"Coop-Task trailer, or close it without a new commit. A commit with this task's trailer leaves the task stuck until that commit is rewritten."
	}
	if record.TaggedRepair != nil {
		return "A person's unblock accepted this task's original commit and tagged repair. Verify the finding and close it without another commit if the repair resolves it; any further fix must be one commit without a Coop-Task trailer. The final review still checks both accepted commits."
	}
	if record.Interrupted {
		return "co:op accepted this task's commit and was interrupted before its final review gave a verdict: verify it and " +
			"close the task again without a new commit, or commit a real fix as one commit without a Coop-Task trailer." + stuck
	}
	if record.Feedback != "" {
		return "A person reopened this task with feedback, in task.md's " + FeedbackHeading + " section: commit its fix as one " +
			"commit without a Coop-Task trailer, naming the task in the message body, or close it again without a commit " +
			"if the feedback asks only for a check or an answer." + stuck
	}
	return "A final review reopened this task: commit its fix as one commit without a Coop-Task trailer, " +
		"or close it again without a commit if the finding does not hold." + stuck
}

func extraBindings(repo, id string, shas []string) *ExtraBindingsError {
	return &ExtraBindingsError{TaskID: id, Found: len(shas), Commits: describeTaskCommits(repo, shas)}
}

// ExtraBindings lists, sorted, the tasks with more than one commit reachable from HEAD carrying
// their Coop-Task trailer where that still costs something: a task that will still complete (any
// state but done), which a loop cannot finish, and a done task that a review may reopen (one of
// reviewSubjects). An archived task no review names is left out, also when its commits follow a
// review subject's commit: that subject's reopen sets them aside (captureReviewReopen), nothing
// reopens the archived task, and published history cannot drop the trailer. The loop names them
// before a final review spends a run on a verdict the host could not apply. A history Coop cannot
// walk lists nothing here; the checks that need it fail closed on their own.
func ExtraBindings(repo string, snapshot map[string]string, reviewSubjects, hosts []string) []*ExtraBindingsError {
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if head == "" {
		return nil
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok {
		return nil
	}
	var extra []*ExtraBindingsError
	for _, id := range slices.Sorted(maps.Keys(snapshot)) {
		shas := bindings[id]
		if len(shas) < 2 {
			continue
		}
		if task, err := uniqueTaskAcrossRoots(hosts, id); err == nil {
			if audit, ok, err := ReadAuditReopenRecord(task.Root, id); err == nil && ok &&
				audit.TaggedRepair != nil && AuditReopenCurrentValid(repo, head, id, audit) {
				continue
			}
			if pending, ok, err := readPendingReviewRecord(task.Root, id); err == nil && ok && pending.TaggedRepair != nil {
				if _, err := pendingReviewSubjectCommits(repo, head, []PendingReviewRecord{pending}); err == nil {
					continue
				}
			}
		}
		if snapshot[id] != StateDone || slices.Contains(reviewSubjects, id) {
			extra = append(extra, extraBindings(repo, id, shas))
		}
	}
	return extra
}

// rawTaskHistory is HEAD's history as its raw commit objects name it: each task's binding commits
// and each commit's parents. Ancestry is answered from those links, never from Git's ancestry
// commands, which a planted shallow or graft file in a box's view of .git can cut.
type rawTaskHistory struct {
	bindings map[string][]string
	parents  map[string][]string
}

func readRawTaskHistory(repo, head string) (rawTaskHistory, error) {
	commits, err := rawReachableAuditCommits(repo, head)
	if err != nil {
		return rawTaskHistory{}, err
	}
	history := rawTaskHistory{bindings: taskBindingsOf(commits), parents: make(map[string][]string, len(commits))}
	for _, commit := range commits {
		history.parents[commit.sha] = commit.parentIDs
	}
	return history, nil
}

// reachableFrom includes the starting commit and follows every parent of a merge.
func (h rawTaskHistory) reachableFrom(start string) map[string]bool {
	seen := map[string]bool{}
	pending := []string{start}
	for len(pending) > 0 {
		commit := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if !seen[commit] {
			seen[commit] = true
			pending = append(pending, h.parents[commit]...)
		}
	}
	return seen
}

// descendsFromAny reports whether one of shas has one of ancestors as a proper ancestor. A commit
// the walk did not read counts as a descendant: history Coop cannot see is a risk.
func (h rawTaskHistory) descendsFromAny(shas, ancestors []string) bool {
	if len(ancestors) == 0 {
		return false
	}
	want := map[string]bool{}
	for _, ancestor := range ancestors {
		want[ancestor] = true
	}
	var pending []string
	for _, sha := range shas {
		parents, ok := h.parents[sha]
		if !ok {
			return true
		}
		pending = append(pending, parents...)
	}
	seen := map[string]bool{}
	for len(pending) > 0 {
		commit := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[commit] {
			continue
		}
		seen[commit] = true
		if want[commit] {
			return true
		}
		parents, ok := h.parents[commit]
		if !ok {
			return true
		}
		pending = append(pending, parents...)
	}
	return false
}

// moveTrustedTaskFromDone invalidates completion evidence under the same task authority lock before
// `coop tasks block` reopens an archived task. On a failed move it restores the old receipt, so
// concurrent supervised windows never see a false unowned completion.
func moveTrustedTaskFromDone(root string, task Item, newState string) error {
	return moveTrustedTaskFromDoneWith(root, task, newState, nil)
}

type TrustedTaskMove struct {
	Root          string
	Task          Item
	NewState      string
	SourceStates  []string
	MetadataNames []string
	Reopen        *AuditReopenRecord
	PendingReview *PendingReviewRecord
	AfterMove     func(string) error
}

type trustedTaskMoveState struct {
	move                TrustedTaskMove
	current             Item
	authority           *os.File
	metadata            map[string]taskMetadataSnapshot
	previous            leaseCompletionReceipt
	previousOK          bool
	previousReopen      AuditReopenRecord
	previousReopenOK    bool
	previousDeparture   trustedDoneDeparture
	previousDepartureOK bool
	receiptTouched      bool
	reopenTouched       bool
	departureTouched    bool
	moved               bool
	metadataTouched     bool
}

// moveTrustedTaskFromDoneWith is the one-task form of the atomic host move used for review
// verdicts. The callback may update only log.md and state.md.
func moveTrustedTaskFromDoneWith(root string, task Item, newState string, afterMove func(string) error) error {
	return MoveTrustedTasksFromDoneWith([]TrustedTaskMove{{
		Root: root, Task: task, NewState: newState, AfterMove: afterMove,
	}})
}

// MoveTrustedTasksFromDoneWith holds every task authority lock before the first mutation. Review
// verdicts use this all-or-nothing boundary so a later lease or metadata failure cannot leave an
// earlier subject reopened. Every declared metadata file and completion receipt is restored if any
// callback or move fails.
func MoveTrustedTasksFromDoneWith(moves []TrustedTaskMove) (retErr error) {
	if len(moves) == 0 {
		return nil
	}
	moves = slices.Clone(moves)
	slices.SortFunc(moves, func(a, b TrustedTaskMove) int {
		if byRoot := strings.Compare(a.Root, b.Root); byRoot != 0 {
			return byRoot
		}
		return strings.Compare(a.Task.ID, b.Task.ID)
	})
	var roots, taskIDs []string
	for i, move := range moves {
		if i > 0 && move.Root == moves[i-1].Root && move.Task.ID == moves[i-1].Task.ID {
			return fmt.Errorf("duplicate trusted task move for %s", move.Task.ID)
		}
		if i == 0 || move.Root != moves[i-1].Root {
			roots = append(roots, move.Root)
		}
		taskIDs = append(taskIDs, move.Task.ID)
	}
	windows, err := beginCompletionWindowsAllowingTasks(roots, taskIDs)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCompletionWindowSetup, err)
	}
	windowOpen := true
	defer func() {
		if windowOpen {
			retErr = errors.Join(retErr, windows.Abandon())
		}
	}()
	closeWindow := func(audit bool) error {
		windowOpen = false
		if audit {
			return windows.rejectAndClose(QueuedTask{})
		}
		return windows.Close()
	}
	var states []trustedTaskMoveState
	unlockAll := func() error {
		var errs []error
		for i := len(states) - 1; i >= 0; i-- {
			if states[i].authority != nil {
				errs = append(errs, unlockLeaseFile(states[i].authority))
				states[i].authority = nil
			}
		}
		return errors.Join(errs...)
	}
	failBeforeMutation := func(cause error) error {
		return errors.Join(cause, unlockAll(), closeWindow(true))
	}
	for _, move := range moves {
		authority, err := lockLeaseAuthority(move.Root, move.Task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				err = fmt.Errorf("task %s is leased by another controller", move.Task.ID)
			}
			return failBeforeMutation(err)
		}
		states = append(states, trustedTaskMoveState{move: move, authority: authority})
		current, ok, err := CurrentTask(move.Root, move.Task.ID)
		if err != nil {
			return failBeforeMutation(err)
		}
		if !ok {
			return failBeforeMutation(errLeaseCandidateGone)
		}
		if len(move.SourceStates) == 0 {
			if current.Dir != move.Task.Dir || current.State != StateDone {
				return failBeforeMutation(errLeaseCandidateGone)
			}
		} else if !slices.Contains(move.SourceStates, current.State) {
			return failBeforeMutation(fmt.Errorf(
				"task %s is %s, want one of %s",
				move.Task.ID,
				StateLabel(current.State),
				strings.Join(move.SourceStates, ", "),
			))
		}
		states[len(states)-1].current = current
		if move.PendingReview != nil {
			record, ok, err := readPendingReviewRecord(move.Root, move.Task.ID)
			if err != nil || !ok || !pendingReviewRecordMatchesExpected(record, *move.PendingReview) {
				return failBeforeMutation(errors.Join(err, fmt.Errorf("task %s pending review changed before verdict", move.Task.ID)))
			}
		}
		if move.AfterMove != nil {
			names := move.MetadataNames
			if len(names) == 0 {
				names = []string{"log.md", "state.md"}
			}
			metadata, err := snapshotTaskMetadata(current.Dir, names...)
			if err != nil {
				return failBeforeMutation(err)
			}
			states[len(states)-1].metadata = metadata
		}
		states[len(states)-1].previous, states[len(states)-1].previousOK =
			readLeaseCompletionReceipt(authority, current.Dir)
		previousReopen, previousReopenOK, err := ReadAuditReopenRecord(move.Root, move.Task.ID)
		if err != nil {
			return failBeforeMutation(err)
		}
		states[len(states)-1].previousReopen = previousReopen
		states[len(states)-1].previousReopenOK = previousReopenOK
		previousDeparture, previousDepartureOK, err := readTrustedDoneDeparture(move.Root, move.Task.ID)
		if err != nil {
			return failBeforeMutation(err)
		}
		states[len(states)-1].previousDeparture = previousDeparture
		states[len(states)-1].previousDepartureOK = previousDepartureOK
	}
	rollback := func(cause error) error {
		rollbackErr := rollbackTrustedTaskMoves(states)
		unlockErr := unlockAll()
		if rollbackErr != nil {
			return errors.Join(cause, fmt.Errorf("roll back trusted task moves: %w", rollbackErr), unlockErr)
		}
		return errors.Join(cause, unlockErr, closeWindow(false))
	}
	for i := range states {
		if states[i].current.State == StateDone && states[i].move.NewState != StateDone && states[i].previousOK {
			states[i].departureTouched = true
			if err := appendTrustedDoneDeparture(states[i].move.Root, states[i].current.ID, states[i].previous.Nonce); err != nil {
				return rollback(err)
			}
		}
		states[i].receiptTouched = true
		if err := clearLeaseCompletionReceipt(states[i].authority); err != nil {
			return rollback(err)
		}
		if states[i].move.Reopen != nil {
			states[i].reopenTouched = true
			if err := WriteAuditReopenRecord(states[i].move.Root, *states[i].move.Reopen); err != nil {
				return rollback(err)
			}
		}
	}
	for i := range states {
		state := &states[i]
		if state.current.State != state.move.NewState {
			if err := renameTaskDir(state.move.Root, state.current, state.move.NewState); err != nil {
				return rollback(err)
			}
			state.moved = true
		}
		if state.move.AfterMove != nil {
			state.metadataTouched = true
			dir := filepath.Join(state.move.Root, state.move.NewState, state.current.ID)
			if err := state.move.AfterMove(dir); err != nil {
				return rollback(err)
			}
		}
	}
	for i := range states {
		state := &states[i]
		if state.moved {
			noteTaskMove(state.move.Root, state.current, state.move.NewState)
		}
	}
	return errors.Join(unlockAll(), closeWindow(true))
}

func rollbackTrustedTaskMoves(states []trustedTaskMoveState) error {
	restored := make([]bool, len(states))
	var errs []error
	for i := len(states) - 1; i >= 0; i-- {
		state := &states[i]
		dir := filepath.Join(state.move.Root, state.move.NewState, state.current.ID)
		if !state.moved {
			dir = state.current.Dir
		}
		var metadataErr error
		if state.metadataTouched {
			metadataErr = restoreTaskMetadata(dir, state.metadata)
		}
		var moveErr error
		if state.moved {
			moved := state.current
			moved.State = state.move.NewState
			moved.Dir = dir
			moveErr = renameTaskDir(state.move.Root, moved, state.current.State)
		}
		restored[i] = metadataErr == nil && moveErr == nil
		if err := errors.Join(metadataErr, moveErr); err != nil {
			errs = append(errs, fmt.Errorf("restore task %s: %w", state.current.ID, err))
		}
	}
	for i := range states {
		state := &states[i]
		if state.departureTouched {
			var err error
			if state.previousDepartureOK {
				err = writeTrustedDoneDeparture(state.move.Root, state.previousDeparture)
			} else {
				err = removeTrustedDoneDeparture(state.move.Root, state.current.ID)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("restore task %s trusted done departure: %w", state.current.ID, err))
				restored[i] = false
			}
		}
		if state.reopenTouched {
			var err error
			if state.previousReopenOK {
				err = WriteAuditReopenRecord(state.move.Root, state.previousReopen)
			} else {
				err = removeAuditReopenRecord(state.move.Root, state.current.ID)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("restore task %s audit reopen authority: %w", state.current.ID, err))
				restored[i] = false
			}
		}
		if !state.receiptTouched || !state.previousOK || !restored[i] {
			continue
		}
		if err := writeLeaseCompletionReceiptValue(state.authority, state.previous); err != nil {
			errs = append(errs, fmt.Errorf("restore task %s completion receipt: %w", state.current.ID, err))
			continue
		}
		if state.move.PendingReview != nil {
			// Restoring bytes and renaming the archive changes its filesystem fingerprint.
			// Bind the restored debt to that archive while its original receipt is still locked.
			record := *state.move.PendingReview
			fingerprint, err := completionFingerprintWithReceipt(state.current, state.previous.Nonce, false)
			if err == nil {
				record.Fingerprint = fingerprint
				err = writePendingReviewRecord(state.move.Root, record)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("restore task %s pending review: %w", state.current.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

type taskMetadataSnapshot struct {
	body   []byte
	exists bool
}

func snapshotTaskMetadata(taskDir string, names ...string) (map[string]taskMetadataSnapshot, error) {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	snapshots := make(map[string]taskMetadataSnapshot, len(names))
	for _, name := range names {
		body, err := ReadTaskMetadataFile(root, name)
		if errors.Is(err, os.ErrNotExist) {
			snapshots[name] = taskMetadataSnapshot{}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot task metadata %q: %w", name, err)
		}
		snapshots[name] = taskMetadataSnapshot{body: body, exists: true}
	}
	return snapshots, nil
}

func restoreTaskMetadata(taskDir string, snapshots map[string]taskMetadataSnapshot) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var errs []error
	names := make([]string, 0, len(snapshots))
	for name := range snapshots {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		snapshot := snapshots[name]
		if snapshot.exists {
			errs = append(errs, AtomicWriteTaskFile(root, name, snapshot.body))
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove rolled-back task metadata %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// rejectUnownedCompletions restores folders this iteration moved without owning their lease. A
// foreign-held folder belongs to another live controller and is ignored. After both locks are
// acquired, only a matching host-only completion receipt proves a released foreign controller
// finalized the folder; provider-writable task metadata is never ownership evidence. changedArchive
// selects a review's subjects and previously receipted archives for an archive-change note.
// outside, set only for a review under a subject contract, picks the tasks that reached done during
// the window: a review box mounts every queue read-only, so a process outside the loop moved them,
// and their note says so instead of blaming the box. accepted, when set, decides under the task's
// held authority lock whether a changed archive keeps the authority to close again over the commit
// the host accepted (changedArchiveCompletionReopen).
func rejectUnownedCompletions(tasks []QueuedTask, assigned QueuedTask, changedArchive, outside func(QueuedTask) bool, accepted func(QueuedTask, *os.File) (AuditReopenRecord, bool)) ([]string, error) {
	var rejected []string
	var errs []error
	for _, task := range tasks {
		if task.Root == assigned.Root && task.Item.ID == assigned.Item.ID {
			continue
		}
		lock, current, acquired, err := lockCrashCompletion(task.Root, task.Item)
		if err != nil {
			errs = append(errs, fmt.Errorf("lock rejected task %s: %w", task.Item.ID, err))
			continue
		}
		if !acquired {
			continue
		}
		if lock.completed(current.Dir) {
			errs = append(errs, lock.release())
			continue
		}
		rejected = append(rejected, task.Item.ID)
		restore := restoreUnownedCompletion
		switch {
		case changedArchive != nil && changedArchive(task):
			restore = func(restored QueuedTask) error {
				// Decided while the folder is still in done, as restoreInterruptedProjection does.
				var reopen *AuditReopenRecord
				if accepted != nil {
					if record, ok := accepted(restored, lock.authority); ok {
						reopen = &record
					}
				}
				return restoreChangedReviewArchive(restored, reopen)
			}
		case outside != nil && outside(task):
			restore = restoreOutsideCompletion
		}
		errs = append(errs, restore(QueuedTask{Root: task.Root, Item: current}), lock.clearCompleted(), lock.release())
	}
	slices.Sort(rejected)
	return rejected, errors.Join(errs...)
}

// FinalizeInstalledCompletion preserves a sealed local publication's
// evidence on error. Its controller will park the task for a receipt retry.
func FinalizeInstalledCompletion(task QueuedTask) error {
	return finalizeCompletedTask(task.Item.ID, task.Item.Dir)
}

func FinalizeQueuedCompletion(task QueuedTask) error {
	if err := FinalizeInstalledCompletion(task); err != nil {
		if restoreErr := MoveTaskDir(task.Root, task.Item, StateInProgress); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore task %s after finalization failure: %w", task.Item.ID, restoreErr))
		}
		restored := filepath.Join(task.Root, StateInProgress, task.Item.ID)
		next := "fix the task metadata or cleanup obstruction, then re-run `coop loop`"
		if errors.Is(err, ErrIncompleteChecklist) {
			next = "finish the remaining checklist and required verification before completing; keep unavailable checks open"
		}
		recoveryErr := NormalizeTaskState(
			task.Item.ID,
			restored,
			"in progress — finalization failed",
			next,
			"completion finalization failed",
			"the task must finalize safely before completion is accepted",
		)
		if recoveryErr != nil {
			recoveryErr = fmt.Errorf("refresh restored task %s: %w", task.Item.ID, recoveryErr)
		}
		return errors.Join(err, recoveryErr)
	}
	return nil
}

// RecoverInterruptedCompletions allows a controller with a durable
// publication checkpoint to retry the exact range instead of rewriting
// its evidence as a rejected binding. The crash lock excludes a live lease.
func RecoverInterruptedCompletions(hosts []string, recoverLocal func(QueuedTask, bool) (bool, error)) error {
	var restoreErrs []error
	for _, host := range hosts {
		items, err := ReadOpenTaskTree(host)
		if err != nil {
			restoreErrs = append(restoreErrs, err)
			continue
		}
		for _, task := range items {
			if task.State != StateDone {
				restoreErrs = append(restoreErrs, clearTaskCompletionReceipt(host, task.ID))
				continue
			}
			if !crashCompletionCandidate(host, task) {
				continue
			}
			lock, current, acquired, err := lockCrashCompletion(host, task)
			if err != nil {
				restoreErrs = append(restoreErrs, fmt.Errorf("lock interrupted task %s: %w", task.ID, err))
				continue
			}
			if !acquired {
				continue
			}
			receipt, accepted := lock.completionReceipt(current.Dir)
			if !accepted && recoverLocal != nil {
				owned, err := recoverLocal(QueuedTask{Root: host, Item: current}, false)
				if err != nil {
					restoreErrs = append(restoreErrs, errors.Join(err, lock.release()))
					continue
				}
				if owned {
					err := renameTaskDir(host, current, StateInProgress)
					if err == nil {
						err = lock.clearCompleted()
					}
					restoreErrs = append(restoreErrs, errors.Join(err, lock.release()))
					continue
				}
			}
			if accepted {
				record, hasAuditAuthority, authorityErr := ReadAuditReopenRecord(host, current.ID)
				if authorityErr != nil {
					restoreErrs = append(restoreErrs, errors.Join(
						fmt.Errorf("inspect interrupted task %s audit authority: %w", current.ID, authorityErr),
						lock.release(),
					))
					continue
				}
				if receipt.AuditReopenGeneration != "" && hasAuditAuthority &&
					(!auditReopenRecordActive(record) ||
						record.Generation != receipt.AuditReopenGeneration) {
					restoreErr := RestoreQueuedCompletion(
						QueuedTask{Root: host, Item: current},
						hasAuditAuthority,
					)
					clearErr := lock.clearCompleted()
					unlockErr := lock.release()
					if err := errors.Join(restoreErr, clearErr, unlockErr); err != nil {
						restoreErrs = append(restoreErrs, err)
					}
					continue
				}
				if recoverLocal != nil {
					if _, err := recoverLocal(QueuedTask{Root: host, Item: current}, true); err != nil {
						restoreErrs = append(restoreErrs, errors.Join(err, lock.release()))
						continue
					}
				}
				cleanupErr := errors.Join(
					removeAuditReopenRecordIfMatches(host, current.ID, receipt.AuditReopenGeneration),
					removeLeaseAuthorityMetadata(host, current.ID),
					lock.release(),
				)
				if cleanupErr != nil {
					restoreErrs = append(restoreErrs, fmt.Errorf("clean accepted task %s lease metadata: %w", task.ID, cleanupErr))
				}
				continue
			}
			record, hasAuditAuthority, authorityErr := ReadAuditReopenRecord(host, current.ID)
			if authorityErr != nil {
				restoreErrs = append(restoreErrs, errors.Join(
					fmt.Errorf("inspect interrupted task %s audit authority: %w", current.ID, authorityErr),
					lock.release(),
				))
				continue
			}
			restoreErr := RestoreQueuedCompletion(
				QueuedTask{Root: host, Item: current},
				hasAuditAuthority && !record.UnblockPending,
			)
			clearErr := lock.clearCompleted()
			unlockErr := lock.release()
			if err := errors.Join(restoreErr, clearErr, unlockErr); err != nil {
				restoreErrs = append(restoreErrs, err)
			}
		}
	}
	return errors.Join(restoreErrs...)
}

type crashCompletionLock struct {
	authority *os.File
}

func (l crashCompletionLock) completed(taskDir string) bool {
	_, ok := l.completionReceipt(taskDir)
	return ok
}

func (l crashCompletionLock) completionReceipt(taskDir string) (leaseCompletionReceipt, bool) {
	if l.authority == nil {
		return leaseCompletionReceipt{}, false
	}
	return readLeaseCompletionReceipt(l.authority, taskDir)
}

func (l crashCompletionLock) clearCompleted() error {
	if l.authority == nil {
		return nil
	}
	return clearLeaseCompletionReceipt(l.authority)
}

func (l crashCompletionLock) release() error {
	if l.authority == nil {
		return nil
	}
	return unlockLeaseFile(l.authority)
}

func lockCrashCompletion(root string, task Item) (crashCompletionLock, Item, bool, error) {
	authority, err := lockLeaseAuthorityForAudit(root, task.ID, true, "task "+task.ID+" authority", func() bool {
		return leaseAuthorityMetadataExists(root, task.ID)
	})
	if errors.Is(err, errCompletionAuditLockOwned) {
		return crashCompletionLock{}, Item{}, false, nil
	}
	if err != nil {
		return crashCompletionLock{}, Item{}, false, err
	}
	lock := crashCompletionLock{authority: authority}
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return crashCompletionLock{}, Item{}, false, errors.Join(err, lock.release())
	}
	if !ok || current.State != StateDone || current.Dir != task.Dir {
		return crashCompletionLock{}, Item{}, false, lock.release()
	}
	return lock, current, true, nil
}

var errCompletionAuditLockOwned = errors.New("completion audit lock is owned")

// lockExclusiveForCompletionAudit waits out short host-only receipt readers. A real controller is
// identified by authority metadata; any other unresolved lock fails the audit so its durable
// journal is retained instead of accepting uncertainty.
func lockExclusiveForCompletionAudit(file *os.File, label string, owned func() bool) error {
	const (
		pollInterval = 2 * time.Millisecond
		waitLimit    = time.Second
	)
	deadline := time.Now().Add(waitLimit)
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if owned != nil && owned() {
			return errCompletionAuditLockOwned
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s remained busy without authoritative owner metadata", label)
		}
		time.Sleep(pollInterval)
	}
}

func unlockLeaseFile(file *os.File) error {
	return errors.Join(syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close())
}

func crashCompletionCandidate(root string, task Item) bool {
	return leaseAuthorityMetadataExists(root, task.ID) || auditReopenRecordExists(root, task.ID)
}

type CommittedTask struct {
	ID, Commit string
}

// AlreadyCommittedInProgress reports the in_progress tasks whose implementation commit is ALREADY
// reachable from HEAD, with their newest binding. That state means the
// run died between the commit and the folder move — a hard Ctrl-C, a crash, or a background-timeout
// handoff un-completing finished work — and nothing else surfaces it: the loop just re-picks the
// task, and the resume recipe is only safe while the commit is still HEAD. Reporting it at startup
// turns a silent trap into something a human can confirm or close. Sorted; read-only.
func AlreadyCommittedInProgress(repo string, snapshot map[string]string) []CommittedTask {
	var out []CommittedTask
	pending := map[string]bool{}
	for id, st := range snapshot {
		if st == StateInProgress {
			pending[id] = true
		}
	}
	if len(pending) == 0 {
		return nil
	}
	commits, _ := TaskTrailerCommits(repo, "", false)
	for _, commit := range commits {
		if commit.Malformed || len(commit.Values) != 1 || !pending[commit.Values[0]] {
			continue
		}
		id, sha := commit.Values[0], commit.Info.SHA
		delete(pending, id) // newest binding wins
		out = append(out, CommittedTask{ID: id, Commit: sha})
	}
	slices.SortFunc(out, func(a, b CommittedTask) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

type semanticHistoryCommit struct {
	sha      string
	semantic AuditReopenCommit
}

func semanticHistoryCommitsExact(repo string, rawHistory []rawAuditCommit) ([]semanticHistoryCommit, error) {
	return semanticHistoryCommitsRepeating(repo, rawHistory, nil)
}

// semanticHistoryCommitsRepeating is semanticHistoryCommitsExact where the tasks repeats names may
// be bound by more than one commit of rawHistory. Only auditReopenCurrentHistory passes one.
func semanticHistoryCommitsRepeating(repo string, rawHistory []rawAuditCommit, repeats func(task string) bool) ([]semanticHistoryCommit, error) {
	commits := make([]TaskTrailerCommit, len(rawHistory))
	for i := range rawHistory {
		raw := rawHistory[i]
		if raw.sha == "" || raw.authorDate == "" {
			return nil, errors.New("exact raw audit history metadata is incomplete")
		}
		commits[i] = TaskTrailerCommit{
			fullSHA: raw.sha, authorName: raw.authorName, authorEmail: raw.authorEmail,
			authorDate: raw.authorDate, commitMessage: raw.commitMessage,
			Values: slices.Clone(raw.taskValues), Malformed: raw.taskBindingInvalid,
		}
	}
	changeTrees, err := semanticRawHistoryChangeTrees(repo, rawHistory)
	if err != nil {
		return nil, err
	}
	return semanticHistoryCommitsFromChangeTrees(commits, changeTrees, repeats)
}

func semanticHistoryCommitsFromChangeTrees(
	commits []TaskTrailerCommit,
	changeTrees []string,
	repeats func(task string) bool,
) ([]semanticHistoryCommit, error) {
	if len(changeTrees) != len(commits) {
		return nil, errors.New("complete audit history changes are incomplete")
	}
	taskIDs := make([]string, len(commits))
	seen := map[string]bool{}
	for i, commit := range commits {
		if commit.Malformed || len(commit.Values) > 1 || (len(commit.Values) == 1 && commit.Values[0] == "") {
			return nil, errors.New("history contains an invalid task binding")
		}
		if !validAuditReopenHead(commit.fullSHA) {
			return nil, errors.New("history contains an invalid commit id")
		}
		if len(commit.Values) == 1 {
			taskIDs[i] = commit.Values[0]
			if seen[taskIDs[i]] && (repeats == nil || !repeats(taskIDs[i])) {
				return nil, fmt.Errorf("commit %s adds a duplicate task binding %s", shortCommit(commit.fullSHA), taskIDs[i])
			}
			seen[taskIDs[i]] = true
		}
	}
	result := make([]semanticHistoryCommit, len(commits))
	for i, commit := range commits {
		result[i] = semanticHistoryCommit{
			sha: commit.fullSHA,
			semantic: AuditReopenCommit{
				TaskID:        taskIDs[i],
				ChangeTree:    changeTrees[i],
				AuthorName:    commit.authorName,
				AuthorEmail:   commit.authorEmail,
				AuthorDate:    commit.authorDate,
				CommitMessage: commit.commitMessage,
			},
		}
	}
	return result, nil
}

// semanticRawHistoryChangeTrees hashes diffs between explicit raw parent/child objects. No Git
// traversal metadata participates after the raw walk, so a concurrent graft or shallow-file edit
// cannot change a commit's semantic identity between validation and diff extraction.
func semanticRawHistoryChangeTrees(repo string, history []rawAuditCommit) ([]string, error) {
	if len(history) == 0 {
		return []string{}, nil
	}
	emptyTree := auditObjectID("tree", nil, len(history[0].tree))
	if emptyTree == "" {
		return nil, errors.New("derive repository empty tree")
	}
	type treePair struct{ parent, child string }
	pairs := make([]treePair, len(history))
	var input strings.Builder
	for i, commit := range history {
		if !validAuditReopenHead(commit.tree) {
			return nil, fmt.Errorf("audit history commit %s has an invalid raw tree", commit.sha)
		}
		parentTree := emptyTree
		if commit.parent != "" {
			if i > 0 && history[i-1].sha == commit.parent {
				parentTree = history[i-1].tree
			} else {
				var err error
				parentTree, err = auditCommitTree(repo, commit.parent)
				if err != nil {
					return nil, fmt.Errorf("resolve audit history commit %s parent tree", commit.sha)
				}
			}
		}
		pairs[i] = treePair{parent: parentTree, child: commit.tree}
		input.WriteString(parentTree)
		input.WriteByte(' ')
		input.WriteString(commit.tree)
		input.WriteByte('\n')
	}
	treeRoots := make([]string, 0, len(pairs)*2)
	for _, pair := range pairs {
		treeRoots = append(treeRoots, pair.parent, pair.child)
	}
	treeSnapshot, err := snapshotAuditTreeDAGs(repo, treeRoots)
	if err != nil {
		return nil, fmt.Errorf("validate exact raw audit history trees: %w", err)
	}
	defer os.RemoveAll(treeSnapshot)
	cmd, err := forkspace.GitCommand(context.Background(), treeSnapshot,
		"diff-tree", "--stdin", "--root", "--always", "--raw", "-z", "-r", "--no-renames")
	if err != nil {
		return nil, err
	}
	cmd.Stdin = strings.NewReader(input.String())
	raw, err := auditCommandOutput(cmd, auditDiffOutputLimit)
	if err != nil {
		return nil, fmt.Errorf("read exact raw audit history changes: %w", err)
	}
	trees := make([]string, 0, len(pairs))
	for i, pair := range pairs {
		header := []byte(pair.parent + " " + pair.child + "\n")
		if !bytes.HasPrefix(raw, header) {
			return nil, errors.New("exact raw audit history changes are out of order")
		}
		raw = raw[len(header):]
		var diff bytes.Buffer
		for len(raw) > 0 {
			if i+1 < len(pairs) {
				next := []byte(pairs[i+1].parent + " " + pairs[i+1].child + "\n")
				if bytes.HasPrefix(raw, next) {
					break
				}
			}
			if raw[0] != ':' {
				return nil, errors.New("parse exact raw audit history change")
			}
			metaEnd := bytes.IndexByte(raw, 0)
			if metaEnd < 0 {
				return nil, errors.New("parse exact raw audit history metadata")
			}
			pathEnd := bytes.IndexByte(raw[metaEnd+1:], 0)
			if pathEnd < 0 {
				return nil, errors.New("parse exact raw audit history path")
			}
			pathEnd += metaEnd + 1
			diff.Write(raw[:pathEnd+1])
			raw = raw[pathEnd+1:]
		}
		sum := sha256.Sum256(diff.Bytes())
		trees = append(trees, fmt.Sprintf("%x", sum))
	}
	if len(raw) != 0 {
		return nil, errors.New("exact raw audit history changes have trailing output")
	}
	return trees, nil
}

func snapshotAuditTreeDAGs(repo string, roots []string) (snapshot string, err error) {
	if len(roots) == 0 {
		return "", errors.New("audit tree snapshot needs a root")
	}
	objectIDBytes := len(roots[0]) / 2
	if objectIDBytes != 20 && objectIDBytes != 32 {
		return "", errors.New("audit tree has an unsupported object id")
	}
	snapshot, err = os.MkdirTemp("", "coop-audit-trees-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(snapshot))
		}
	}()
	initArgs := []string{"init", "--bare", "--quiet"}
	if objectIDBytes == sha256.Size {
		initArgs = append(initArgs, "--object-format=sha256")
	}
	initCmd := forkspace.GitRefCommand(context.Background(), snapshot, initArgs...) // no repository exists yet to view
	if _, err = auditCommandOutput(initCmd, auditMetadataOutputLimit); err != nil {
		return "", fmt.Errorf("initialize audit tree snapshot: %w", err)
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, batch.close()) }()

	pending := make([]string, 0, len(roots))
	queued := make(map[string]bool, len(roots))
	for _, root := range roots {
		if !validAuditReopenHead(root) || len(root) != objectIDBytes*2 {
			return "", errors.New("audit tree has an invalid object id")
		}
		if !queued[root] {
			pending = append(pending, root)
			queued[root] = true
		}
	}
	emptyTree := auditObjectID("tree", nil, objectIDBytes*2)
	seen := map[string]bool{}
	var totalBytes int64
	totalEntries := 0
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		delete(queued, current)
		if seen[current] {
			continue
		}
		if len(seen) >= auditTreeObjectCountLimit {
			return "", fmt.Errorf("audit tree history exceeds %d tree objects", auditTreeObjectCountLimit)
		}
		var raw []byte
		if current != emptyTree {
			var readErr error
			raw, readErr = batch.tree(current)
			if readErr != nil {
				return "", readErr
			}
		}
		totalBytes += int64(len(raw))
		if totalBytes > auditTreeByteLimit {
			return "", fmt.Errorf("audit tree history exceeds %d bytes", auditTreeByteLimit)
		}
		children, entries, parseErr := auditTreeChildren(raw, objectIDBytes)
		if parseErr != nil {
			return "", fmt.Errorf("parse raw audit tree %s: %w", current, parseErr)
		}
		totalEntries += entries
		if totalEntries > auditTreeEntryLimit {
			return "", fmt.Errorf("audit tree history exceeds %d entries", auditTreeEntryLimit)
		}
		if err := writeAuditSnapshotObject(snapshot, "tree", current, raw); err != nil {
			return "", err
		}
		seen[current] = true
		for _, child := range children {
			if !seen[child] && !queued[child] {
				pending = append(pending, child)
				queued[child] = true
			}
		}
	}
	return snapshot, nil
}

func writeAuditSnapshotObject(snapshot, objectType, objectID string, raw []byte) (retErr error) {
	if auditObjectID(objectType, raw, len(objectID)) != objectID {
		return fmt.Errorf("verify audit snapshot %s %s", objectType, objectID)
	}
	dir := filepath.Join(snapshot, "objects", objectID[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, objectID[2:]), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	compressed := zlib.NewWriter(file)
	header := []byte(fmt.Sprintf("%s %d%c", objectType, len(raw), 0))
	if _, err := compressed.Write(header); err != nil {
		_ = compressed.Close()
		return err
	}
	if _, err := compressed.Write(raw); err != nil {
		_ = compressed.Close()
		return err
	}
	return compressed.Close()
}

func auditTreeChildren(raw []byte, objectIDBytes int) ([]string, int, error) {
	var children []string
	entries := 0
	for len(raw) > 0 {
		modeEnd := bytes.IndexByte(raw, ' ')
		if modeEnd <= 0 {
			return nil, 0, errors.New("invalid tree mode")
		}
		mode := string(raw[:modeEnd])
		switch mode {
		case "40000", "100644", "100755", "120000", "160000":
		default:
			return nil, 0, errors.New("invalid or noncanonical tree mode")
		}
		nameStart := modeEnd + 1
		nameEnd := bytes.IndexByte(raw[nameStart:], 0)
		if nameEnd <= 0 {
			return nil, 0, errors.New("invalid tree name")
		}
		nameEnd += nameStart
		if bytes.IndexByte(raw[nameStart:nameEnd], '/') >= 0 {
			return nil, 0, errors.New("invalid tree name")
		}
		objectStart := nameEnd + 1
		objectEnd := objectStart + objectIDBytes
		if objectEnd > len(raw) {
			return nil, 0, errors.New("truncated tree object id")
		}
		entries++
		if mode == "40000" {
			children = append(children, hex.EncodeToString(raw[objectStart:objectEnd]))
		}
		raw = raw[objectEnd:]
	}
	return children, entries, nil
}

func auditCommitTree(repo, sha string) (tree string, err error) {
	if !validAuditReopenHead(sha) {
		return "", fmt.Errorf("resolve audit history commit %s tree", sha)
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	raw, err := batch.commit(sha)
	if err != nil {
		return "", err
	}
	tree, _, err = auditCommitHeaderFromRaw(sha, raw)
	return tree, err
}

func auditCommitHeaderFromRaw(sha string, raw []byte) (string, []string, error) {
	lines := strings.Split(string(raw), "\n")
	tree, ok := strings.CutPrefix(lines[0], "tree ")
	if !ok || !validAuditReopenHead(tree) {
		return "", nil, fmt.Errorf("resolve audit history commit %s parent", sha)
	}
	tree = strings.Clone(tree)
	var parents []string
	parentSet := map[string]bool{}
	parentsDone := false
	headersDone := false
	for _, line := range lines[1:] {
		if line == "" {
			headersDone = true
			break
		}
		candidate, isParent := strings.CutPrefix(line, "parent ")
		if line == "parent" || (isParent && parentsDone) {
			return "", nil, fmt.Errorf("resolve audit history commit %s parent", sha)
		}
		if isParent {
			if !validAuditReopenHead(candidate) {
				return "", nil, fmt.Errorf("resolve audit history commit %s parent", sha)
			}
			candidate = strings.Clone(candidate)
			if parentSet[candidate] {
				return "", nil, fmt.Errorf("audit history commit %s repeats parent %s", sha, candidate)
			}
			parentSet[candidate] = true
			parents = append(parents, candidate)
			continue
		}
		parentsDone = true
	}
	if !headersDone {
		return "", nil, fmt.Errorf("resolve audit history commit %s parent", sha)
	}
	return tree, parents, nil
}

func auditTaskTrailersFromRaw(raw []byte) ([]string, bool) {
	separator := bytes.Index(raw, []byte("\n\n"))
	if separator < 0 {
		return nil, false
	}
	return auditTaskTrailersFromMessage(raw[separator+2:])
}

func auditTaskTrailersFromMessage(raw []byte) ([]string, bool) {
	message := strings.TrimRight(string(raw), "\n")
	lines := strings.Split(message, "\n")
	start := len(lines) - 1
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" {
		start--
	}
	var values []string
	invalid := false
	currentCoop := false
	sawTrailer := false
	invalidBlock := false
	for _, line := range lines[start:] {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if !sawTrailer {
				invalidBlock = true
			}
			if currentCoop {
				invalid = true
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			invalidBlock = true
			if strings.EqualFold(strings.TrimSpace(line), CoopTaskTrailer) {
				invalid = true
			}
			currentCoop = false
			continue
		}
		sawTrailer = true
		currentCoop = strings.EqualFold(strings.TrimSpace(key), CoopTaskTrailer)
		if !currentCoop {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" || len(value) > auditTaskTrailerValueLimit {
			invalid = true
			continue
		}
		values = append(values, strings.Clone(value))
	}
	if len(values) > 0 && invalidBlock {
		invalid = true
	}
	return values, invalid
}

type rawAuditCommit struct {
	sha, tree, parent  string
	authorName         string
	authorEmail        string
	authorDate         string
	commitMessage      string
	taskValues         []string
	taskBindingInvalid bool
}

// auditMergeCommitError is a merge commit in history read as a straight line, which the audit and a
// final review's window cannot replay. Its parents come from the hash-checked object, so nothing
// written in .git can make one up or hide one.
type auditMergeCommitError struct{ sha string }

func (e *auditMergeCommitError) Error() string {
	return fmt.Sprintf("audit history merge commit %s cannot be replayed safely", e.sha)
}

func rawAuditCommitFromObject(sha string, raw []byte) (rawAuditCommit, error) {
	tree, parents, err := auditCommitHeaderFromRaw(sha, raw)
	if err != nil {
		return rawAuditCommit{}, err
	}
	if len(parents) > 1 {
		return rawAuditCommit{}, &auditMergeCommitError{sha: sha}
	}
	parent := ""
	if len(parents) == 1 {
		parent = parents[0]
	}
	separator := bytes.Index(raw, []byte("\n\n"))
	if separator < 0 {
		return rawAuditCommit{}, fmt.Errorf("parse raw audit commit %s message", sha)
	}
	var authorLine string
	for _, line := range strings.Split(string(raw[:separator]), "\n") {
		if candidate, ok := strings.CutPrefix(line, "author "); ok {
			if authorLine != "" {
				return rawAuditCommit{}, fmt.Errorf("parse raw audit commit %s author", sha)
			}
			authorLine = candidate
		}
	}
	authorName, authorEmail, authorDate, err := auditAuthorIdentity(authorLine)
	if err != nil {
		return rawAuditCommit{}, fmt.Errorf("parse raw audit commit %s author: %w", sha, err)
	}
	message := bytes.Clone(raw[separator+2:])
	taskValues, taskBindingInvalid := auditTaskTrailersFromMessage(message)
	return rawAuditCommit{
		sha: sha, tree: tree, parent: parent,
		authorName: authorName, authorEmail: authorEmail, authorDate: authorDate,
		commitMessage: string(message),
		taskValues:    taskValues, taskBindingInvalid: taskBindingInvalid,
	}, nil
}

func auditAuthorIdentity(raw string) (string, string, string, error) {
	emailEnd := strings.LastIndex(raw, "> ")
	if emailEnd < 0 {
		return "", "", "", errors.New("missing email")
	}
	emailStart := strings.LastIndex(raw[:emailEnd], " <")
	if emailStart < 0 {
		return "", "", "", errors.New("missing email")
	}
	dateFields := strings.Fields(raw[emailEnd+2:])
	if len(dateFields) != 2 || len(dateFields[1]) != 5 ||
		(dateFields[1][0] != '+' && dateFields[1][0] != '-') {
		return "", "", "", errors.New("invalid date")
	}
	unixSeconds, err := strconv.ParseInt(dateFields[0], 10, 64)
	if err != nil {
		return "", "", "", errors.New("invalid date")
	}
	hours, hoursErr := strconv.Atoi(dateFields[1][1:3])
	minutes, minutesErr := strconv.Atoi(dateFields[1][3:5])
	if hoursErr != nil || minutesErr != nil || hours > 23 || minutes > 59 {
		return "", "", "", errors.New("invalid timezone")
	}
	offset := (hours*60 + minutes) * 60
	if dateFields[1][0] == '-' {
		offset = -offset
	}
	date := time.Unix(unixSeconds, 0).
		In(time.FixedZone("", offset)).
		Format(time.RFC3339)
	return strings.Clone(raw[:emailStart]), strings.Clone(raw[emailStart+2 : emailEnd]), date, nil
}

type auditCommitBatch struct {
	cmd     *exec.Cmd
	input   io.WriteCloser
	output  *bufio.Reader
	stderr  bytes.Buffer
	aborted bool
}

func openAuditCommitBatch(repo string) (*auditCommitBatch, error) {
	batch := &auditCommitBatch{}
	cmd, err := forkspace.GitCommand(context.Background(), repo, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	batch.cmd = cmd
	input, err := batch.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := batch.cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	batch.input = input
	batch.output = bufio.NewReader(output)
	batch.cmd.Stderr = &batch.stderr
	if err := batch.cmd.Start(); err != nil {
		_ = input.Close()
		return nil, err
	}
	return batch, nil
}

func (b *auditCommitBatch) close() error {
	closeErr := b.input.Close()
	waitErr := b.cmd.Wait()
	if b.aborted {
		return nil
	}
	if waitErr != nil && b.stderr.Len() > 0 {
		waitErr = fmt.Errorf("%w: %s", waitErr, strings.TrimSpace(b.stderr.String()))
	}
	return errors.Join(closeErr, waitErr)
}

func (b *auditCommitBatch) abort() {
	b.aborted = true
	_ = b.input.Close()
	if b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
	}
}

func (b *auditCommitBatch) object(
	sha, peel, objectType string,
	sizeLimit int,
) ([]byte, error) {
	if _, err := fmt.Fprintln(b.input, sha+peel); err != nil {
		b.abort()
		return nil, err
	}
	header, err := b.output.ReadString('\n')
	if err != nil {
		b.abort()
		return nil, err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || !strings.EqualFold(fields[0], sha) || fields[1] != objectType {
		b.abort()
		return nil, fmt.Errorf("resolve raw audit %s %s", objectType, sha)
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 || size > sizeLimit {
		b.abort()
		return nil, fmt.Errorf("read raw audit %s %s size", objectType, sha)
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(b.output, raw); err != nil {
		b.abort()
		return nil, err
	}
	if terminator, err := b.output.ReadByte(); err != nil || terminator != '\n' {
		b.abort()
		return nil, fmt.Errorf("read raw audit %s %s terminator", objectType, sha)
	}
	if auditObjectID(objectType, raw, len(sha)) != strings.ToLower(sha) {
		b.abort()
		return nil, fmt.Errorf("verify raw audit %s %s content", objectType, sha)
	}
	return raw, nil
}

func auditObjectID(objectType string, raw []byte, hexLength int) string {
	header := []byte(fmt.Sprintf("%s %d%c", objectType, len(raw), 0))
	switch hexLength {
	case sha1.Size * 2:
		hash := sha1.New()
		_, _ = hash.Write(header)
		_, _ = hash.Write(raw)
		return hex.EncodeToString(hash.Sum(nil))
	case sha256.Size * 2:
		hash := sha256.New()
		_, _ = hash.Write(header)
		_, _ = hash.Write(raw)
		return hex.EncodeToString(hash.Sum(nil))
	default:
		return ""
	}
}

func (b *auditCommitBatch) commit(sha string) ([]byte, error) {
	return b.object(sha, "^{commit}", "commit", auditReopenCommitSizeLimit)
}

func (b *auditCommitBatch) tree(sha string) ([]byte, error) {
	return b.object(sha, "", "tree", auditTreeObjectSizeLimit)
}

type rawReachableAuditCommit struct {
	sha                string
	taskValues         []string
	taskBindingInvalid bool
	parents            int      // as the raw object names them, so no graft or shallow file hides a merge
	firstParent        string   // "" for a root commit
	parentIDs          []string // every parent the raw object names, for ancestry no shallow file can cut
}

func rawReachableAuditCommits(repo, head string) (commits []rawReachableAuditCommit, err error) {
	return rawReachableAuditCommitsLimit(
		repo,
		head,
		auditReachableHistoryLimit,
		auditReachableEdgeLimit,
		auditReachableByteLimit,
		nil,
	)
}

// rawAuditCommitsBetween is every commit in base's history that is not in below's, merges included,
// read from raw objects as rawReachableAuditCommits reads them. It returns errAuditBoundaryMissing
// when below is not in base's history.
func rawAuditCommitsBetween(repo, below, base string) ([]rawReachableAuditCommit, error) {
	older, err := rawReachableAuditCommits(repo, below)
	if err != nil {
		return nil, err
	}
	below = older[0].sha
	known := make(map[string]bool, len(older))
	for _, commit := range older {
		known[commit.sha] = true
	}
	switch base = forkspace.GitOut(repo, "rev-parse", "--verify", base+"^{commit}"); {
	case base == below:
		return []rawReachableAuditCommit{}, nil
	case known[base]:
		return nil, errAuditBoundaryMissing
	}
	reached := false
	commits, err := rawReachableAuditCommitsLimit(repo, base, auditReachableHistoryLimit, auditReachableEdgeLimit, auditReachableByteLimit,
		func(parent string) bool {
			reached = reached || parent == below
			return known[parent]
		})
	if err != nil {
		return nil, err
	}
	if !reached {
		return nil, errAuditBoundaryMissing
	}
	return commits, nil
}

// rawReachableAuditCommitsLimit walks head's whole history; prune, when set, keeps the walk out of
// each parent it reports and that parent's own history.
func rawReachableAuditCommitsLimit(
	repo, head string,
	commitLimit, edgeLimit int,
	byteLimit int64,
	prune func(parent string) bool,
) (commits []rawReachableAuditCommit, err error) {
	current := forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
	if !validAuditReopenHead(current) {
		return nil, fmt.Errorf("resolve raw audit terminal %s", head)
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	pending := []string{current}
	seen := map[string]bool{}
	queued := map[string]bool{current: true}
	edges := 0
	var rawBytes int64
	for len(pending) > 0 {
		current = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		delete(queued, current)
		if seen[current] {
			continue
		}
		if len(seen) >= commitLimit {
			return nil, fmt.Errorf("raw reachable audit history exceeds %d commits", commitLimit)
		}
		raw, readErr := batch.commit(current)
		if readErr != nil {
			return nil, readErr
		}
		rawBytes += int64(len(raw))
		if rawBytes > byteLimit {
			return nil, fmt.Errorf("raw reachable audit history exceeds %d bytes", byteLimit)
		}
		_, parents, parseErr := auditCommitHeaderFromRaw(current, raw)
		if parseErr != nil {
			return nil, parseErr
		}
		taskValues, taskBindingInvalid := auditTaskTrailersFromRaw(raw)
		seen[current] = true
		commits = append(commits, rawReachableAuditCommit{
			sha: current, taskValues: taskValues, taskBindingInvalid: taskBindingInvalid, parents: len(parents),
			firstParent: firstOf(parents), parentIDs: parents,
		})
		for i := len(parents) - 1; i >= 0; i-- {
			edges++
			if edges > edgeLimit {
				return nil, fmt.Errorf("raw reachable audit history exceeds %d parent edges", edgeLimit)
			}
			if prune != nil && prune(parents[i]) {
				continue
			}
			if !seen[parents[i]] && !queued[parents[i]] {
				pending = append(pending, parents[i])
				queued[parents[i]] = true
			}
		}
	}
	return commits, nil
}

func rawTaskBindings(repo, head string) (map[string][]string, bool) {
	commits, err := rawReachableAuditCommits(repo, head)
	if err != nil {
		return nil, false
	}
	return taskBindingsOf(commits), true
}

// taskBindingsOf is the commits that bind a task, by task: those with exactly one valid Coop-Task
// trailer.
func taskBindingsOf(commits []rawReachableAuditCommit) map[string][]string {
	bindings := map[string][]string{}
	for _, commit := range commits {
		if !commit.taskBindingInvalid && len(commit.taskValues) == 1 {
			bindings[commit.taskValues[0]] = append(bindings[commit.taskValues[0]], commit.sha)
		}
	}
	return bindings
}

func rawAuditHistoryCount(repo, head string, count int) (history []rawAuditCommit, err error) {
	if count < 1 || count > auditReopenHistoryLimit+1 {
		return nil, errors.New("audit history length is outside its bound")
	}
	current := forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
	if !validAuditReopenHead(current) {
		return nil, fmt.Errorf("resolve raw audit terminal %s", head)
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	history = make([]rawAuditCommit, count)
	var rawBytes int64
	for i := count - 1; i >= 0; i-- {
		raw, readErr := batch.commit(current)
		if readErr != nil {
			return nil, readErr
		}
		if err := addAuditLinearHistoryBytes(&rawBytes, raw); err != nil {
			return nil, err
		}
		commit, parseErr := rawAuditCommitFromObject(current, raw)
		if parseErr != nil {
			return nil, parseErr
		}
		history[i] = commit
		if i > 0 {
			if commit.parent == "" {
				return nil, errors.New("audit history exceeds its raw ancestry")
			}
			current = commit.parent
		}
	}
	if history[0].parent != "" {
		raw, err := batch.commit(history[0].parent)
		if err != nil {
			return nil, err
		}
		if err := addAuditLinearHistoryBytes(&rawBytes, raw); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func rawAuditHistoryUntil(
	repo, head string,
	limit int,
	stop func(rawAuditCommit) bool,
) (history []rawAuditCommit, err error) {
	current := forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
	if !validAuditReopenHead(current) {
		return nil, fmt.Errorf("resolve raw audit terminal %s", head)
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, batch.close()) }()
	var rawBytes int64
	for len(history) < limit {
		raw, readErr := batch.commit(current)
		if readErr != nil {
			return nil, readErr
		}
		if err := addAuditLinearHistoryBytes(&rawBytes, raw); err != nil {
			return nil, err
		}
		commit, parseErr := rawAuditCommitFromObject(current, raw)
		if parseErr != nil {
			return nil, parseErr
		}
		history = append(history, commit)
		if stop(commit) {
			if commit.parent != "" {
				raw, err := batch.commit(commit.parent)
				if err != nil {
					return nil, err
				}
				if err := addAuditLinearHistoryBytes(&rawBytes, raw); err != nil {
					return nil, err
				}
			}
			slices.Reverse(history)
			return history, nil
		}
		if commit.parent == "" {
			return nil, errAuditBoundaryMissing
		}
		current = commit.parent
	}
	return nil, fmt.Errorf("raw audit history exceeds %d commits", limit)
}

// errAuditBoundaryMissing is a straight line of commits that ends without reaching the boundary
// commit, which is therefore not in that history.
var errAuditBoundaryMissing = errors.New("raw audit history ended before its required boundary")

func addAuditLinearHistoryBytes(total *int64, raw []byte) error {
	*total += int64(len(raw))
	if *total > auditLinearHistoryByteLimit {
		return fmt.Errorf("raw linear audit history exceeds %d bytes", auditLinearHistoryByteLimit)
	}
	return nil
}

// auditReviewedHead is the commit that ends a record's reviewed Subject and History.
func auditReviewedHead(record AuditReopenRecord) string {
	if record.ReviewedHead != "" {
		return record.ReviewedHead
	}
	return record.BaselineHead
}

func auditReviewedSubject(repo string, record AuditReopenRecord) (rawAuditCommit, error) {
	reviewed, err := auditReviewedHistory(repo, record)
	if err != nil {
		return rawAuditCommit{}, err
	}
	return reviewed[0], nil
}

// auditReviewedHistory is the raw Subject and History a record pins, oldest first, each matching
// what the review recorded.
func auditReviewedHistory(repo string, record AuditReopenRecord) ([]rawAuditCommit, error) {
	rawHistory, err := rawAuditHistoryCount(repo, auditReviewedHead(record), len(record.History)+1)
	if err != nil {
		return nil, err
	}
	semantics, err := semanticHistoryCommitsExact(repo, rawHistory)
	if err != nil || len(semantics) != len(record.History)+1 {
		return nil, errors.New("read raw recorded audit history")
	}
	if semantics[0].semantic != record.Subject {
		return nil, errors.New("raw audit subject does not match its recorded semantic identity")
	}
	for i := range record.History {
		if semantics[i+1].semantic != record.History[i] {
			return nil, fmt.Errorf("raw audit history commit %d does not match its recorded semantic identity", i+1)
		}
	}
	return rawHistory, nil
}

func auditReviewedSubjectParent(repo string, record AuditReopenRecord) (string, error) {
	subject, err := auditReviewedSubject(repo, record)
	if err != nil {
		return "", err
	}
	return subject.parent, nil
}

func rawAuditHistory(repo, head string, count int) ([]semanticHistoryCommit, string, error) {
	rawHistory, err := rawAuditHistoryCount(repo, head, count)
	if err != nil {
		return nil, "", err
	}
	semantics, err := semanticHistoryCommitsExact(repo, rawHistory)
	if err != nil {
		return nil, "", err
	}
	return semantics, rawHistory[0].parent, nil
}

func rawAuditRewriteHistory(repo, head, reviewedParent string, limit int) ([]rawAuditCommit, error) {
	return rawAuditHistoryUntil(
		repo,
		head,
		limit,
		func(commit rawAuditCommit) bool { return commit.parent == reviewedParent },
	)
}

func CaptureAuditReopen(repo, id string) (AuditReopenRecord, error) {
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if !validAuditReopenHead(head) {
		return AuditReopenRecord{}, errors.New("resolve audit reopen baseline HEAD")
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok {
		return AuditReopenRecord{}, errors.New("read raw reachable task bindings for audit reopen")
	}
	subjects := bindings[id]
	if len(subjects) != 1 {
		return AuditReopenRecord{}, fmt.Errorf(
			"review subject %s needs exactly one reachable %s binding before reopen", id, CoopTaskTrailer,
		)
	}
	rawHistory, err := rawAuditHistoryUntil(
		repo,
		head,
		auditReopenHistoryLimit+1,
		func(commit rawAuditCommit) bool { return commit.sha == subjects[0] },
	)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	commits, err := semanticHistoryCommitsExact(repo, rawHistory)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	if len(commits) == 0 || commits[0].semantic.TaskID != id {
		return AuditReopenRecord{}, fmt.Errorf("resolve raw review subject %s", id)
	}
	seen := map[string]bool{id: true}
	history := make([]AuditReopenCommit, 0, len(commits)-1)
	for _, commit := range commits[1:] {
		taskID := commit.semantic.TaskID
		if taskID != "" && (seen[taskID] || len(bindings[taskID]) != 1) {
			return AuditReopenRecord{}, fmt.Errorf(
				"descendant task %s needs exactly one reachable %s binding before review reopens %s",
				taskID, CoopTaskTrailer, id,
			)
		}
		if taskID != "" {
			seen[taskID] = true
		}
		history = append(history, commit.semantic)
	}
	generation := newAuditReopenGeneration()
	return AuditReopenRecord{
		Version: auditReopenVersion, Generation: generation, TaskID: id, BaselineHead: head,
		Subject: commits[0].semantic, History: history,
	}, nil
}

// captureReviewReopen is CaptureAuditReopen for a review's verdict, checked as every later use of
// the record checks it. Other work lands in shapes the exact replay refuses, such as one task bound
// by several commits, one commit closing two tasks, or a merge, and a task an unblock moved past
// them keeps them after its commit for good, so no later review could reopen it (2026-11-06). Then
// the record pins the task's commit alone and sets every commit after it aside as other work, as
// that unblock does (movedAuditReopen): none may name the task, Git must bind the task to its commit
// alone, and the rework starts at HEAD with a zero-commit re-close or one repair, never a rewrite.
func captureReviewReopen(repo, id string) (AuditReopenRecord, error) {
	record, err := CaptureAuditReopen(repo, id)
	if err == nil {
		if _, err = auditReopenCurrentHistory(repo, record.BaselineHead, id, record); err == nil {
			return record, nil
		}
	}
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	bindings, ok := rawTaskBindings(repo, head)
	if !ok || len(bindings[id]) != 1 {
		return AuditReopenRecord{}, err
	}
	subject, ok := bindingContent(repo, bindings[id][0])
	if !ok || subject.TaskID != id {
		return AuditReopenRecord{}, err
	}
	reviewed := AuditReopenRecord{
		Version: auditReopenVersion, Generation: newAuditReopenGeneration(), TaskID: id,
		BaselineHead: bindings[id][0], Subject: subject, History: []AuditReopenCommit{},
	}
	moved, err := movedAuditReopen(repo, id, reviewed, head)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	moved.Repaired = false // the review saw every commit it set aside, so none is a repair made after it
	return moved, nil
}

func auditReopenCurrentHistory(repo, head, id string, record AuditReopenRecord) ([]semanticHistoryCommit, error) {
	if err := validateAuditReopenRecord(record, id); err != nil {
		return nil, fmt.Errorf("validate persisted audit authority: %w", err)
	}
	if !auditReopenRecordActive(record) {
		return nil, errors.New("audit authority is not active")
	}
	resolvedHead := forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
	if !validAuditReopenHead(resolvedHead) {
		return nil, fmt.Errorf("resolve current audit HEAD %s", head)
	}
	reviewed, err := auditReviewedHistory(repo, record)
	if err != nil {
		return nil, fmt.Errorf("locate recorded raw audit subject: %w", err)
	}
	var rawCurrent []rawAuditCommit
	if record.ReviewedHead != "" {
		if rawCurrent, err = auditReopenMovedChain(repo, resolvedHead, id, record, reviewed); err != nil {
			return nil, err
		}
	} else if rawCurrent, err = rawAuditHistoryUntil(
		repo,
		resolvedHead,
		auditReopenHistoryLimit+1,
		func(commit rawAuditCommit) bool { return commit.sha == reviewed[0].sha },
	); err != nil {
		return nil, fmt.Errorf("read current raw audit history: %w", err)
	}
	// Another task may be bound more than once here: outside a loop a follow-up commit may carry its
	// trailer again (2026-12-18), and that must not stop this task closing. Its commits are judged
	// below (repeatedTaskBindings); the reopened task's own binding stays exactly one.
	recorded := map[string]bool{id: true}
	for _, commit := range record.History {
		recorded[commit.TaskID] = true
	}
	complete, err := semanticHistoryCommitsRepeating(repo, rawCurrent, func(task string) bool { return !recorded[task] })
	if err != nil {
		return nil, fmt.Errorf("read current complete audit history: %w", err)
	}
	if len(complete) < len(record.History)+1 {
		return nil, fmt.Errorf(
			"current audit history has %d commits, shorter than recorded prefix %d",
			len(complete)-1, len(record.History),
		)
	}
	if complete[0].semantic != record.Subject {
		return nil, fmt.Errorf("task %s subject no longer matches its recorded semantic identity", id)
	}
	for i := range record.History {
		if complete[i+1].semantic != record.History[i] {
			return nil, fmt.Errorf("current audit history commit %d does not match the recorded prefix", i+1)
		}
	}
	if complete[len(record.History)].sha != auditReviewedHead(record) {
		return nil, fmt.Errorf("recorded history prefix does not terminate at baseline %s", auditReviewedHead(record))
	}
	bindings, ok := rawTaskBindings(repo, resolvedHead)
	if !ok {
		return nil, errors.New("read reachable task bindings for current audit history")
	}
	for _, commit := range complete {
		if commit.semantic.TaskID == id && record.TaggedRepair != nil {
			if _, err := acceptedRepairCommits(repo, resolvedHead, id, record.TaggedRepair); err != nil {
				return nil, err
			}
			continue
		}
		if commit.semantic.TaskID != "" &&
			len(bindings[commit.semantic.TaskID]) != 1 &&
			!repeatedTaskBindings(complete[len(record.History)+1:], id, commit.semantic.TaskID, bindings) {
			return nil, fmt.Errorf("task %s no longer has exactly one reachable history binding: %s", commit.semantic.TaskID, shortCommits(bindings[commit.semantic.TaskID]))
		}
	}
	// The raw parse above judged every commit after the baseline, and a moved record's accepted
	// commits, by their last paragraph alone; Git, which reads bindings everywhere else, may not agree.
	if err := auditReopenGitBindings(repo, resolvedHead, id, record, bindings); err != nil {
		return nil, err
	}
	return complete[1:], nil
}

// repeatedTaskBindings reports that task, another task than the reopened id, may keep several
// commits carrying its trailer in this audit: every one of them landed after the history the review
// recorded (later, the replayed commits after it), as when a follow-up commit outside a loop repeats
// a finished task's trailer. A task the review recorded keeps the one-binding rule, so a later commit
// binding it again still makes the record stale for a person's unblock to move it past them
// (movedAuditReopen), and so does a binding before the reopened task's commit or among commits a
// moved record sets aside. Git must still read the same commits (auditReopenGitBindings), a rewrite
// of the reopened task's commit still needs every task bound once (auditReopenCompletionValid), and a
// loop attempt that adds a trailer is still judged by its own range checks.
func repeatedTaskBindings(later []semanticHistoryCommit, id, task string, bindings map[string][]string) bool {
	if task == id || len(bindings[task]) < 2 {
		return false
	}
	for _, sha := range bindings[task] {
		if !slices.ContainsFunc(later, func(c semanticHistoryCommit) bool { return c.sha == sha && c.semantic.TaskID == task }) {
			return false
		}
	}
	return true
}

// auditReopenGitBindings refuses when Git's own reading of HEAD's history binds the task, a task of
// its History, or any task a commit after the baseline names, to anything but the one commit the raw
// parse binds it to. Git skips trailing comment lines and everything after a scissors line, which
// the raw parse takes as the message's last paragraph, so a commit can bind a task for Git alone: a
// repair that names another task above a comment line, say.
func auditReopenGitBindings(repo, head, id string, record AuditReopenRecord, raw map[string][]string) error {
	if err := auditShallowRefusal(repo, id); err != nil {
		return err
	}
	commits, err := TaskTrailerCommits(repo, head, false)
	if err != nil {
		return fmt.Errorf("read the commits Git binds to tasks in HEAD's history: %w", err)
	}
	later, err := TaskTrailerCommits(repo, record.BaselineHead+".."+head, false)
	if err != nil {
		return fmt.Errorf("read the commits Git binds to tasks after the review: %w", err)
	}
	tasks := []string{id}
	for _, commit := range record.History {
		if commit.TaskID != "" {
			tasks = append(tasks, commit.TaskID)
		}
	}
	recorded := len(tasks)
	for _, commit := range later {
		if commit.Malformed || len(commit.Values) > 1 || slices.Contains(commit.Values, "") {
			return fmt.Errorf("commit %s, made after the review, has %s trailers Git cannot read as one task id",
				commit.Info.SHA, CoopTaskTrailer)
		}
		if len(commit.Values) == 1 && !slices.Contains(tasks, commit.Values[0]) {
			tasks = append(tasks, commit.Values[0])
		}
	}
	for i, task := range tasks {
		if task == id && record.TaggedRepair != nil {
			if _, err := acceptedRepairCommits(repo, head, id, record.TaggedRepair); err != nil {
				return err
			}
			continue
		}
		var read []string
		for _, commit := range commits {
			if !commit.Malformed && len(commit.Values) == 1 && commit.Values[0] == task {
				read = append(read, commit.Info.SHA)
			}
		}
		if len(read) == 1 && len(raw[task]) == 1 && strings.HasPrefix(raw[task][0], read[0]) {
			continue
		}
		// Another task bound several times after the review (repeatedTaskBindings): Git must read
		// the same commits.
		if i >= recorded && len(raw[task]) > 1 && sameBindings(read, raw[task]) {
			continue
		}
		shown := "none"
		if len(read) > 0 {
			shown = shortCommits(read)
		}
		if i >= recorded {
			return fmt.Errorf("a commit made after the review binds task %s for Git alone: Git reads %s as %s: %s in HEAD's history",
				bindingLabel(task), shown, CoopTaskTrailer, bindingLabel(task))
		}
		return fmt.Errorf("the review recorded one commit for task %s, but Git reads %s as %s: %s in HEAD's history",
			bindingLabel(task), shown, CoopTaskTrailer, bindingLabel(task))
	}
	return nil
}

// sameBindings reports that Git's abbreviated reading and the raw parse's full ids are one set.
func sameBindings(read, raw []string) bool {
	if len(read) != len(raw) {
		return false
	}
	for _, sha := range raw {
		if !slices.ContainsFunc(read, func(short string) bool { return short != "" && strings.HasPrefix(sha, short) }) {
			return false
		}
	}
	for _, short := range read {
		if !slices.ContainsFunc(raw, func(sha string) bool { return short != "" && strings.HasPrefix(sha, short) }) {
			return false
		}
	}
	return true
}

// auditShallowRefusal refuses a shallow history. Git's log stops at a shallow boundary, which a box
// can plant in front of a merged commit the raw walks still read, so Git's reading of the trailers
// would miss that commit. A real shallow clone lacks the objects the raw walks need anyway.
func auditShallowRefusal(repo, id string) error {
	shallow, err := forkspace.GitOutErr(repo, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return fmt.Errorf("could not tell whether this repository is shallow, so co:op cannot trust its reading of task %s's commits: %w", bindingLabel(id), err)
	}
	if shallow == "false" {
		return nil
	}
	way := "fetch the full history (git fetch --unshallow)"
	if project, fork := ForkFolder(repo); fork != "" {
		way = "this folder is fork " + fork + ", so fetch the full history into your checkout (" +
			ui.ShellLine([]string{"git", "-C", project, "fetch", "--unshallow"}) + "), then start a new fork from it"
	}
	return fmt.Errorf("this repository is shallow, so Git can miss a commit that binds task %s; %s", bindingLabel(id), way)
}

// ForkFolder is the project checkout and the fork's name when repo is a fork's own folder, as when a
// person runs coop inside one; otherwise both are "". A shallow refusal there names the checkout,
// where the full history is fetched, never a fetch in the fork, which runs the transport programs
// the fork's config names.
func ForkFolder(repo string) (project, fork string) {
	project, identity, err := forkspace.ResolveProjectBinding(repo)
	if err != nil || identity == nil {
		return "", ""
	}
	return project, identity.Name
}

// ShallowCheckoutCause says why Coop cannot check an attempt in a shallow clone, and the way on.
// It names no commit and nothing of the shallow file, which a box can write.
const ShallowCheckoutCause = "this checkout is a shallow clone, and co:op reads the whole history to check an attempt: " +
	"fetch the full history (git fetch --unshallow); for a fork, fetch it in your checkout, then start a new fork"

// ShallowCheckout reports that Git calls repo's repository shallow. It only chooses what a refusal
// says: what Coop accepts never depends on it.
func ShallowCheckout(repo string) bool {
	shallow, err := forkspace.GitOutErr(repo, "rev-parse", "--is-shallow-repository")
	return err == nil && shallow == "true"
}

// HistoryReadable reports that the audit's raw walk reads all of head's history, as every check
// of an attempt does.
func HistoryReadable(repo, head string) bool {
	_, err := rawReachableAuditCommits(repo, head)
	return err == nil
}

// auditReopenMovedChain is what a moved record replays from its reviewed subject to head: reviewed,
// the commits the review recorded, then the rework after BaselineHead, which head must reach in a
// straight line. The commits a person's unblock accepted in between (movedAuditReopen) belong to
// other work, merges included, and may bind other tasks more than once, so they are never replayed;
// each must still name neither this task nor a task of its History.
func auditReopenMovedChain(repo, head, id string, record AuditReopenRecord, reviewed []rawAuditCommit) ([]rawAuditCommit, error) {
	rework, err := rawAuditHistoryAfter(repo, head, record.BaselineHead, reviewed[0].sha)
	switch {
	case errors.Is(err, errAuditBoundaryMissing):
		return nil, fmt.Errorf("HEAD no longer contains commit %s, where rework on task %s starts", shortCommit(record.BaselineHead), id)
	case err != nil:
		return nil, fmt.Errorf("HEAD does not reach commit %s, where rework on task %s starts, through commits co:op can check: %w",
			shortCommit(record.BaselineHead), id, err)
	}
	accepted, err := rawAuditCommitsBetween(repo, record.ReviewedHead, record.BaselineHead)
	switch {
	case errors.Is(err, errAuditBoundaryMissing):
		return nil, fmt.Errorf("commit %s, where rework on task %s starts, is not built on the commits the review recorded",
			shortCommit(record.BaselineHead), id)
	case err != nil:
		return nil, fmt.Errorf("read the commits accepted after the review of task %s: %w", id, err)
	}
	for _, commit := range accepted {
		if record.TaggedRepair != nil && len(commit.taskValues) == 1 && commit.taskValues[0] == id {
			content, ok := bindingContent(repo, commit.sha)
			if ok && content == record.TaggedRepair.Repair {
				continue
			}
		}
		if err := auditReopenUnrelated(commit.sha, commit.taskValues, id, record); err != nil {
			return nil, err
		}
	}
	return slices.Concat(reviewed, rework), nil
}

// rawAuditHistoryAfter is the straight line of commits after base up to head, oldest first: empty when
// head is base, which is never read as one of them and so may be a merge. Reaching floor, a commit
// below base, first means base is not in that line (errAuditBoundaryMissing).
func rawAuditHistoryAfter(repo, head, base, floor string) ([]rawAuditCommit, error) {
	if head == base {
		return []rawAuditCommit{}, nil
	}
	history, err := rawAuditHistoryUntil(repo, head, auditReopenHistoryLimit+1, func(commit rawAuditCommit) bool {
		return commit.parent == base || commit.sha == floor
	})
	if err == nil && history[0].sha == floor {
		return nil, errAuditBoundaryMissing
	}
	return history, err
}

// auditReopenUnrelated refuses a commit after a reopened task's reviewed history that names the task,
// or a task its History records, in any Coop-Task trailer: such a commit is not other work.
func auditReopenUnrelated(sha string, values []string, id string, record AuditReopenRecord) error {
	for _, value := range values {
		if value == id {
			return fmt.Errorf("commit %s, made after the review, also carries %s: %s",
				shortCommit(sha), CoopTaskTrailer, bindingLabel(id))
		}
		for _, later := range record.History {
			if later.TaskID != "" && later.TaskID == value {
				return fmt.Errorf("commit %s, made after the review, also carries %s: %s, a task the review recorded after this one",
					shortCommit(sha), CoopTaskTrailer, bindingLabel(value))
			}
		}
	}
	return nil
}

func AuditReopenCurrentValid(repo, head, id string, record AuditReopenRecord) bool {
	_, err := auditReopenCurrentHistory(repo, head, id, record)
	return err == nil
}

// auditReopenAppendedRepair accepts the boring rework shape: keep the reviewed history intact and
// add one real, unbound repair commit. The host's reopen record supplies task authority, so adding
// another Coop-Task trailer would only create a duplicate binding. The repair binds no task in
// either reading: the raw parse is checked here, and Git's, which a comment or scissors line can
// make differ, by auditReopenCurrentHistory (auditReopenGitBindings).
func auditReopenAppendedRepair(repo, base, head, id string, record AuditReopenRecord) ([]semanticHistoryCommit, bool) {
	resolvedBase := forkspace.GitOut(repo, "rev-parse", "--verify", base+"^{commit}")
	if !validAuditReopenHead(resolvedBase) {
		return nil, false
	}
	raw, err := rawAuditHistoryCount(repo, head, 1)
	if err != nil || len(raw) != 1 || raw[0].parent != resolvedBase ||
		raw[0].taskBindingInvalid || len(raw[0].taskValues) != 0 {
		return nil, false
	}
	baseTree, err := auditCommitTree(repo, resolvedBase)
	if err != nil || raw[0].tree == baseTree {
		return nil, false
	}
	baseHistory, err := auditReopenCurrentHistory(repo, resolvedBase, id, record)
	if err != nil {
		return nil, false
	}
	current, err := auditReopenCurrentHistory(repo, head, id, record)
	if err != nil || len(current) != len(baseHistory)+1 {
		return nil, false
	}
	return current, true
}

func auditReopenCompletionValid(repo, base, head, id string, record AuditReopenRecord) bool {
	if base == head {
		return AuditReopenCurrentValid(repo, head, id, record)
	}
	if _, ok := auditReopenAppendedRepair(repo, base, head, id, record); ok {
		return true
	}
	// The commits a re-anchored record accepted belong to other work. A rewrite of the subject would
	// have to replay them, and the check below compares only the history the record still replays,
	// so it would let a rewrite drop them all.
	if record.ReviewedHead != "" {
		return false
	}
	// A rewrite generation authorizes a transition only from the exact semantic state the host
	// reviewed. Without this baseline check, a raw-moved stale record could authorize a second
	// rewrite merely because the new subject differed from the much older recorded tree.
	baseHistory, err := auditReopenCurrentHistory(repo, base, id, record)
	if err != nil {
		return false
	}
	reviewedParent, err := auditReviewedSubjectParent(repo, record)
	if err != nil {
		return false
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok || len(bindings[id]) != 1 {
		return false
	}
	rangeCommits, rewrittenParent, err := rawAuditHistory(repo, head, len(baseHistory)+1)
	if err != nil || rewrittenParent != reviewedParent {
		return false
	}
	if len(rangeCommits) != len(baseHistory)+1 || rangeCommits[0].semantic.TaskID != id ||
		rangeCommits[0].semantic.ChangeTree == record.Subject.ChangeTree {
		return false
	}
	for i := range baseHistory {
		if rangeCommits[i+1].semantic != baseHistory[i].semantic {
			return false
		}
	}
	for _, commit := range rangeCommits {
		if commit.semantic.TaskID != "" &&
			len(bindings[commit.semantic.TaskID]) != 1 {
			return false
		}
	}
	return true
}

func rebasedAuditReopenRecord(repo, base, head, id string, record AuditReopenRecord) (AuditReopenRecord, error) {
	if !auditReopenCompletionValid(repo, base, head, id, record) {
		return AuditReopenRecord{}, fmt.Errorf("audit rework for task %s changed history outside the host authority", id)
	}
	if current, ok := auditReopenAppendedRepair(repo, base, head, id, record); ok {
		rebased := record
		rebased.UnblockPending = false
		rebased.Repaired = true
		if record.ReviewedHead != "" {
			// A re-anchored record keeps its baseline and the repair stays a later commit. Moving the
			// baseline onto the repair would pin a commit the loop signs right away, and a re-anchored
			// record cannot be found again by trailer after signing, as an ordinary one is.
			return rebased, nil
		}
		history := make([]AuditReopenCommit, len(current))
		for i := range current {
			history[i] = current[i].semantic
		}
		rebased.BaselineHead = forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
		rebased.History = history
		if validateAuditReopenRecord(rebased, id) == nil {
			return rebased, nil
		}
		// Another task bound more than once after the review (repeatedTaskBindings) cannot join
		// History, which holds each task to one commit. The record keeps its reviewed history and
		// sets those commits and the repair aside as a person's unblock does (movedAuditReopen), so
		// the reopened task and the tasks the review recorded keep every check.
		moved, err := movedAuditReopen(repo, id, unmovedAuditReopen(record), head)
		if err != nil {
			return AuditReopenRecord{}, err
		}
		moved.UnblockPending, moved.Repaired = false, true
		return moved, nil
	}
	baseHistory, err := auditReopenCurrentHistory(repo, base, id, record)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	replacement, _, err := rawAuditHistory(repo, head, len(baseHistory)+1)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	if len(replacement) != len(baseHistory)+1 {
		return AuditReopenRecord{}, fmt.Errorf("resolve complete audit rewrite for task %s", id)
	}
	history := make([]AuditReopenCommit, len(replacement)-1)
	for i := range history {
		history[i] = replacement[i+1].semantic
	}
	baselineHead := forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
	if !validAuditReopenHead(baselineHead) {
		return AuditReopenRecord{}, fmt.Errorf("resolve rebased audit HEAD for task %s", id)
	}
	rebased := record
	rebased.Version = auditReopenVersion
	rebased.BaselineHead = baselineHead
	rebased.Subject = replacement[0].semantic
	rebased.History = history
	rebased.UnblockPending = false
	rebased.Repaired = true
	return rebased, nil
}

type auditCompletionRecoveryError interface {
	error
	auditCompletionRecovery()
}

type auditCompletionStateError struct{ message string }

func (e *auditCompletionStateError) Error() string          { return e.message }
func (*auditCompletionStateError) auditCompletionRecovery() {}

// rebaseBlockedAuditReopen recovers accepted rework from the exact baseline recorded by the host,
// for a person's explicit unblock only. A single appended repair is preferred. When HEAD's history
// still holds the end of the reviewed history, merges after it included, that history is unchanged
// and the commits after it decide alone (movedAuditReopen), or after the task's commit alone when a
// later task the review recorded was bound again (subjectAloneAuditReopen). The complete-rewrite
// path remains for older attempts, never for a moved record.
func rebaseBlockedAuditReopen(repo, head, id string, record AuditReopenRecord) (AuditReopenRecord, error) {
	if validateAuditReopenRecord(record, id) != nil || !auditReopenRecordActive(record) {
		return AuditReopenRecord{}, fmt.Errorf("invalid audit reopen authority for task %s", id)
	}
	if record.TaggedRepair == nil && !record.Answered {
		if repaired, err := acceptTaggedRepair(repo, head, id, record); err == nil {
			return repaired, nil
		}
	}
	reviewed := unmovedAuditReopen(record)
	if err := auditShallowRefusal(repo, id); err != nil {
		return AuditReopenRecord{}, err
	}
	baselineRecord := reviewed
	// Accepted repairs are later than the original reviewed prefix; check that prefix on its own.
	baselineRecord.TaggedRepair = nil
	if !AuditReopenCurrentValid(repo, reviewed.BaselineHead, id, baselineRecord) {
		return AuditReopenRecord{}, fmt.Errorf(
			"the review's record of task %s no longer matches its recorded baseline %s: the record was changed, or that commit is gone",
			id, reviewed.BaselineHead,
		)
	}
	// Checked against the record itself, so a moved record stays moved: it never regains the rewrite
	// authority an ordinary one has.
	if _, ok := auditReopenAppendedRepair(repo, record.BaselineHead, head, id, record); ok {
		return rebasedAuditReopenRecord(repo, record.BaselineHead, head, id, record)
	}
	where := fmt.Sprintf("commit %s, where the review left task %s", shortCommit(reviewed.BaselineHead), id)
	moved, err := movedAuditReopen(repo, id, reviewed, head)
	if err != nil && !errors.Is(err, errAuditBoundaryMissing) && len(reviewed.History) > 0 {
		// What still refuses once the later commits are set aside concerns this task itself, so
		// that is the refusal to name.
		moved, err = subjectAloneAuditReopen(repo, id, reviewed, head)
	}
	switch {
	case !errors.Is(err, errAuditBoundaryMissing):
		return moved, err
	case record.ReviewedHead != "":
		return AuditReopenRecord{}, fmt.Errorf(
			"HEAD no longer contains %s: the task's commit or the commits the review recorded after it were rewritten, "+
				"and a record moved past other work accepts no rewrite", where)
	}
	reviewedParent, err := auditReviewedSubjectParent(repo, reviewed)
	if err != nil {
		return AuditReopenRecord{}, fmt.Errorf("resolve blocked audit subject parent for task %s: %w", id, err)
	}
	replacement, err := blockedAuditRewrite(repo, head, id, record, reviewedParent)
	if err != nil {
		return AuditReopenRecord{}, fmt.Errorf("HEAD no longer contains %s: %w", where, err)
	}
	return replacement, nil
}

// unmovedAuditReopen is record as the review left it, before any unblock moved it past later work.
func unmovedAuditReopen(record AuditReopenRecord) AuditReopenRecord {
	if record.ReviewedHead != "" {
		record.BaselineHead, record.ReviewedHead = record.ReviewedHead, ""
	}
	return record
}

// movedAuditReopen moves where rework on a reopened task starts to head, past the commits after its
// reviewed history, merges included. reviewed is the record as the review left it
// (unmovedAuditReopen). It returns errAuditBoundaryMissing when head's history no longer holds the
// end of the reviewed history. Like every later check (auditReopenMovedChain), it refuses when one
// of those commits names this task or a task of its History, or when Git binds either to any other
// commit (auditReopenGitBindings). Subject and History stay as reviewed. The commits it accepts
// belong to other work, so the record authorizes no rewrite from then on
// (auditReopenCompletionValid), and it moves again from the same reviewed history after anything
// rewrote them, such as the host signing them or an amend.
func movedAuditReopen(repo, id string, reviewed AuditReopenRecord, head string) (AuditReopenRecord, error) {
	landed, err := rawAuditCommitsBetween(repo, reviewed.BaselineHead, head)
	switch {
	case errors.Is(err, errAuditBoundaryMissing):
		return AuditReopenRecord{}, err
	case err != nil:
		return AuditReopenRecord{}, fmt.Errorf("HEAD does not reach commit %s, where the review left task %s, through commits co:op can check: %w",
			shortCommit(reviewed.BaselineHead), id, err)
	}
	moved := reviewed
	if len(landed) > 0 {
		moved.ReviewedHead, moved.BaselineHead = reviewed.BaselineHead, forkspace.GitOut(repo, "rev-parse", "--verify", head+"^{commit}")
		// An unbound commit may be a repair this task's worker made before it blocked, so a re-close
		// without a commit no longer counts as no work (carryAuditReopen decides the same way).
		moved.Repaired = reviewed.Repaired || slices.ContainsFunc(landed, func(commit rawReachableAuditCommit) bool {
			return len(commit.taskValues) == 0
		})
	}
	if _, err := auditReopenCurrentHistory(repo, moved.BaselineHead, id, moved); err != nil {
		return AuditReopenRecord{}, err
	}
	return moved, nil
}

// subjectAloneAuditReopen is the unblock's way on for a record whose History names later tasks,
// once movedAuditReopen refused it although HEAD still holds the reviewed history. Beyond this
// task's own checks, that record holds each of those tasks to its one recorded commit, so once one
// of them is bound again after the review, by a follow-up commit for it, say (2026-11-28), the
// record could never hold again without a history rewrite. The record then pins this task's commit
// alone and sets every commit after it aside as other work, as a review capturing at head does
// (captureReviewReopen). Every check of this task stays: its commit as reviewed, no commit after it
// naming the task, Git binding it to that commit alone, and rework that is a re-close without a
// commit or one repair, never a rewrite; what still refuses is returned. A commit that landed after
// the review still counts as a possible repair, as movedAuditReopen counts it; the ones the review
// recorded do not.
func subjectAloneAuditReopen(repo, id string, reviewed AuditReopenRecord, head string) (AuditReopenRecord, error) {
	subject, err := auditReviewedSubject(repo, reviewed)
	if err != nil {
		return AuditReopenRecord{}, fmt.Errorf("locate the commit the review recorded for task %s: %w", id, err)
	}
	alone := reviewed
	alone.BaselineHead, alone.History = subject.sha, []AuditReopenCommit{}
	moved, err := movedAuditReopen(repo, id, alone, head)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	landed, err := rawAuditCommitsBetween(repo, reviewed.BaselineHead, head)
	if err != nil {
		return AuditReopenRecord{}, fmt.Errorf("read the commits made after the review of task %s: %w", id, err)
	}
	moved.Repaired = reviewed.Repaired || slices.ContainsFunc(landed, func(commit rawReachableAuditCommit) bool {
		return len(commit.taskValues) == 0
	})
	return moved, nil
}

// carriedMovedAuditReopen follows a moved record across the host's rewrite of the commits after its
// reviewed history, from oldHead to the current HEAD. They must come back in the same order, each
// with the same change, author and message, as a signing pass leaves them; otherwise the record
// stays where it was. The baseline moves to the rewritten copy of itself, never further, so a commit
// that landed after the rewrite still gets the strict check at the next lease.
func carriedMovedAuditReopen(repo, oldHead, id string, record AuditReopenRecord) (AuditReopenRecord, bool) {
	reviewed := unmovedAuditReopen(record)
	stop := func(commit rawAuditCommit) bool { return commit.sha == reviewed.BaselineHead }
	before, err := rawAuditHistoryUntil(repo, oldHead, auditReopenHistoryLimit+1, stop)
	if err != nil {
		return AuditReopenRecord{}, false
	}
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD^{commit}")
	after, err := rawAuditHistoryUntil(repo, head, auditReopenHistoryLimit+1, stop)
	if err != nil || len(after) < len(before) {
		return AuditReopenRecord{}, false
	}
	after = after[:len(before)]
	beforeChanges, beforeErr := semanticRawHistoryChangeTrees(repo, before[1:])
	afterChanges, afterErr := semanticRawHistoryChangeTrees(repo, after[1:])
	if beforeErr != nil || afterErr != nil {
		return AuditReopenRecord{}, false
	}
	anchor := 0
	for i := 1; i < len(before); i++ {
		was, now := before[i], after[i]
		if beforeChanges[i-1] != afterChanges[i-1] || was.authorName != now.authorName ||
			was.authorEmail != now.authorEmail || was.authorDate != now.authorDate || was.commitMessage != now.commitMessage {
			return AuditReopenRecord{}, false
		}
		if was.sha == record.BaselineHead {
			anchor = i
		}
	}
	if anchor == 0 {
		return AuditReopenRecord{}, false
	}
	moved, err := movedAuditReopen(repo, id, reviewed, after[anchor].sha)
	if err != nil {
		return AuditReopenRecord{}, false
	}
	return moved, true
}

// blockedAuditRewrite accepts the complete rewrite an older attempt left: a new version of the
// reviewed subject on its exact parent, followed by an exact replay of the recorded history.
func blockedAuditRewrite(repo, head, id string, record AuditReopenRecord, reviewedParent string) (AuditReopenRecord, error) {
	replaced := errors.New("the task's commit was replaced, but not by a new version of it followed by the same later commits")
	current, err := rawAuditRewriteHistory(repo, head, reviewedParent, auditReopenHistoryLimit+1)
	rewriteLen := len(record.History) + 1
	if err != nil || len(current) < rewriteLen {
		return AuditReopenRecord{}, replaced
	}
	replacement, err := rebasedAuditReopenRecord(repo, record.BaselineHead, current[rewriteLen-1].sha, id, record)
	if err != nil {
		return AuditReopenRecord{}, replaced
	}
	if _, err := auditReopenCurrentHistory(repo, head, id, replacement); err != nil {
		return AuditReopenRecord{}, fmt.Errorf("the task's commit was rewritten, but the commits after the rewrite cannot be checked: %w", err)
	}
	return replacement, nil
}

// auditReopenForUnblock is record as a person's unblock activates it at head: unchanged while it
// still holds there, else rebased over the rework or the later commits HEAD gained.
func auditReopenForUnblock(repo, head, id string, record AuditReopenRecord) (AuditReopenRecord, error) {
	if AuditReopenCurrentValid(repo, head, id, record) {
		return record, nil
	}
	return rebaseBlockedAuditReopen(repo, head, id, record)
}

type blockedAuditUnblock struct {
	authority                      *os.File
	root                           string
	previous, pending, replacement *AuditReopenRecord // previous is nil when this unblock grants new authority
	pendingPersisted               bool
	committedBlock                 string // the task whose committed-block note this unblock spends
}

// movedNote is the task log's account of an unblock that moved the record past later work, or ""
// when it did not move it.
func (u *blockedAuditUnblock) movedNote() string {
	if u != nil && u.replacement != nil && u.replacement.TaggedRepair != nil &&
		(u.previous == nil || u.previous.TaggedRepair == nil) {
		return "Unblock accepted the task-tagged repair; the final review still holds this task and will check both its original commit and repair."
	}
	if u == nil || u.previous == nil || u.replacement == nil || u.replacement.ReviewedHead == "" ||
		u.replacement.BaselineHead == u.previous.BaselineHead {
		return ""
	}
	note := fmt.Sprintf("Unblock accepted the commits after %s, which leave this task alone; its rework starts at %s",
		shortCommit(u.replacement.ReviewedHead), shortCommit(u.replacement.BaselineHead))
	// A record moved by subjectAloneAuditReopen stops holding later tasks to the commits the review
	// saw. Say which, so log.md shows that their reviewed commit and its follow-up became work the
	// rework leaves alone.
	kept := make(map[string]bool, len(u.replacement.History))
	for _, commit := range u.replacement.History {
		kept[commit.TaskID] = true
	}
	var released []string
	for _, commit := range u.previous.History {
		if commit.TaskID != "" && !kept[commit.TaskID] && !slices.Contains(released, bindingLabel(commit.TaskID)) {
			released = append(released, bindingLabel(commit.TaskID))
		}
	}
	switch len(released) {
	case 0:
		return note
	case 1:
		return note + ". It no longer holds task " + released[0] + " to the commit the review saw, since that task gained another commit after the review"
	default:
		return note + ". It no longer holds tasks " + strings.Join(released, ", ") + " to the commits the review saw, since each gained another commit after the review"
	}
}

func (u *blockedAuditUnblock) markPending() error {
	if u == nil || u.pending == nil {
		return nil
	}
	if u.previous == nil {
		if _, exists, err := ReadAuditReopenRecord(u.root, u.pending.TaskID); err != nil || exists {
			return errors.Join(err, fmt.Errorf("audit reopen authority changed while unblocking task %s", u.pending.TaskID))
		}
		if err := WriteAuditReopenRecord(u.root, *u.pending); err != nil {
			return err
		}
	} else if err := replaceAuditReopenRecordIfMatches(u.root, *u.previous, *u.pending); err != nil {
		return err
	}
	u.pendingPersisted = true
	return nil
}

func (u *blockedAuditUnblock) persist() error {
	if u == nil || u.replacement == nil {
		return nil
	}
	previous := u.previous
	if u.pendingPersisted {
		previous = u.pending
	}
	if err := replaceAuditReopenRecordIfMatches(u.root, *previous, *u.replacement); err != nil {
		return err
	}
	return nil
}

func (u *blockedAuditUnblock) restorePrevious() error {
	if u == nil || !u.pendingPersisted {
		return nil
	}
	if u.previous == nil {
		return removeAuditReopenRecordIfMatches(u.root, u.pending.TaskID, u.pending.Generation)
	}
	return replaceAuditReopenRecordIfMatches(u.root, *u.pending, *u.previous)
}

// finish releases the authority flock after the caller has either completed the transition or
// restored the folder state. A durable pending bit makes every crash boundary unusable as
// completion authority while retaining enough host proof for the next lease or explicit retry.
func (u *blockedAuditUnblock) finish(operationErr error) error {
	if u == nil {
		return operationErr
	}
	return errors.Join(operationErr, unlockLeaseFile(u.authority))
}

// prepareBlockedAuditReopenUnblock validates a blocked task and computes any required authority rebase
// of the same host generation. The returned transaction holds the authority flock; before moving,
// it persists a non-authorizing pending form that makes a crash safe and recoverable. answered says
// the person gave this unblock their answer. Only then does a task its own attempt committed and
// then blocked gain authority to close without a new commit, because a box can write decision.md.
func prepareBlockedAuditReopenUnblock(project, root string, task Item, answered bool) (*blockedAuditUnblock, error) {
	observed, ok, err := ReadAuditReopenRecord(root, task.ID)
	if err != nil {
		return nil, fmt.Errorf("read blocked audit reopen authority for task %s: %w", task.ID, err)
	}
	if !ok {
		authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			return nil, fmt.Errorf("lock blocked task authority for task %s: %w", task.ID, err)
		}
		transition := &blockedAuditUnblock{authority: authority, root: root}
		current, currentOK, currentErr := CurrentTask(root, task.ID)
		if currentErr != nil {
			return nil, transition.finish(currentErr)
		}
		if !currentOK || current.State != StateBlocked || current.Dir != task.Dir {
			return nil, transition.finish(fmt.Errorf("task %s changed state while its blocked authority was locked", task.ID))
		}
		if answered {
			if err := transition.answerCommittedBlock(project, task.ID); err != nil {
				return nil, transition.finish(err)
			}
		}
		return transition, nil
	}
	return lockBlockedAuditReopenUnblock(project, root, task, observed)
}

func lockBlockedAuditReopenUnblock(project, root string, task Item, observed AuditReopenRecord) (*blockedAuditUnblock, error) {
	authority, err := lockLeaseAuthority(root, task.ID, false, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, fmt.Errorf("lock blocked audit reopen authority for task %s: %w", task.ID, err)
	}
	transition := &blockedAuditUnblock{authority: authority, root: root}
	fail := func(err error) (*blockedAuditUnblock, error) {
		return nil, transition.finish(err)
	}
	record, ok, err := ReadAuditReopenRecord(root, task.ID)
	if err != nil {
		return fail(fmt.Errorf("re-read blocked audit reopen authority for task %s: %w", task.ID, err))
	}
	if !ok || !AuditReopenRecordsEqual(record, observed) {
		return fail(fmt.Errorf("audit reopen authority changed while unblocking task %s", task.ID))
	}
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return fail(err)
	}
	if !ok || current.State != StateBlocked || current.Dir != task.Dir {
		return fail(fmt.Errorf("task %s changed state while its blocked audit authority was locked", task.ID))
	}
	repo, head := auditHistory(project)
	if repo == "" || head == "" {
		return fail(fmt.Errorf("resolve repository history for blocked audit task %s", task.ID))
	}
	if record.UnblockPending {
		active := record
		active.Version = auditReopenVersion
		active.UnblockPending = false
		replacement, err := auditReopenForUnblock(repo, head, task.ID, active)
		if err != nil {
			return fail(fmt.Errorf("pending audit unblock for task %s no longer matches repository history: %w", task.ID, err))
		}
		transition.previous = &record
		transition.replacement = &replacement
		return transition, nil
	}
	replacement := record
	if auditReopenCompletionValid(repo, head, head, task.ID, record) {
		if record.DisputedReceipt == "" {
			return transition, nil
		}
	} else {
		replacement, err = rebaseBlockedAuditReopen(repo, head, task.ID, record)
		if err != nil {
			return fail(err)
		}
	}
	if record.DisputedReceipt != "" {
		// A human's resolution starts a new attempt, not another automatic dispute cycle.
		replacement.DisputedReceipt = ""
		if replacement.TaggedRepair == nil {
			replacement.Finding, replacement.Repaired = "", false
		}
	}
	pending := replacement
	pending.Version = auditReopenPendingVersion
	pending.UnblockPending = true
	transition.previous = &record
	transition.pending = &pending
	transition.replacement = &replacement
	return transition, nil
}

// finishPendingAuditUnblock is the explicit host recovery for a crash after the authorized folder
// move. Pending authority never self-activates from queue state or lease acquisition.
func finishPendingAuditUnblock(project, root string, task Item, observed AuditReopenRecord) (bool, error) {
	authority, err := lockLeaseAuthority(root, task.ID, false, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return false, fmt.Errorf("lock pending audit unblock authority for task %s: %w", task.ID, err)
	}
	fail := func(err error) (bool, error) {
		return false, errors.Join(err, unlockLeaseFile(authority))
	}
	record, ok, err := ReadAuditReopenRecord(root, task.ID)
	if err != nil {
		return fail(fmt.Errorf("re-read pending audit unblock authority for task %s: %w", task.ID, err))
	}
	if !ok || !record.UnblockPending || !AuditReopenRecordsEqual(record, observed) {
		return fail(fmt.Errorf("pending audit unblock authority changed for task %s", task.ID))
	}
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return fail(err)
	}
	if !ok || current.State != StateTodo || current.Dir != task.Dir {
		return fail(fmt.Errorf("task %s is no longer the todo task from its pending audit unblock", task.ID))
	}
	repo, head := auditHistory(project)
	if repo == "" || head == "" {
		return fail(fmt.Errorf("resolve repository history for the pending audit unblock of task %s", task.ID))
	}
	active := record
	active.Version = auditReopenVersion
	active.UnblockPending = false
	replacement, err := auditReopenForUnblock(repo, head, task.ID, active)
	if err != nil {
		return fail(fmt.Errorf("pending audit unblock for task %s no longer matches repository history: %w", task.ID, err))
	}
	if _, err := reconcileTodoUnblockOwnerLocked(root, task, true); err != nil {
		return fail(err)
	}
	if err := replaceAuditReopenRecordIfMatches(root, record, replacement); err != nil {
		return fail(err)
	}
	if err := unlockLeaseFile(authority); err != nil {
		return true, err
	}
	return true, nil
}

// reconcileTodoUnblockOwnerLocked completes the owner half of a crash-interrupted unblock while
// the caller holds the canonical task-authority flock. Fork ownership is retained but paused;
// human ownership is removed only when an audit-pending record proves this really is an unblock.
func reconcileTodoUnblockOwnerLocked(root string, task Item, allowHuman bool) (bool, error) {
	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return false, err
	}
	if !ok || current.State != StateTodo || current.Dir != task.Dir {
		return false, fmt.Errorf("task %s changed while recovering its unblock owner", task.ID)
	}
	ownerLock, err := lockTaskOwner(root, task.ID)
	if err != nil {
		return false, err
	}
	defer ownerLock.Close()
	record, owned, err := ownerLock.Read()
	if err != nil || !owned {
		return false, err
	}
	if record.Kind != TaskOwnerFork {
		if !allowHuman {
			return false, nil
		}
		return true, removeTaskOwnerRecordFile(root, task.ID)
	}
	if record.Fork == nil || (record.Fork.Phase != ForkAssignmentBlocked && record.Fork.Phase != ForkAssignmentPaused) {
		return false, fmt.Errorf("fork assignment for task %s is %s, not a recoverable unblock", task.ID, func() ForkAssignmentPhase {
			if record.Fork == nil {
				return ""
			}
			return record.Fork.Phase
		}())
	}
	if record.Fork.Phase == ForkAssignmentPaused {
		return true, nil
	}
	record.Fork.Phase = ForkAssignmentPaused
	record.Fork.CandidateID = ""
	record.Fork.ProjectionDigest = ""
	record.Fork.UpdatedAt = time.Now().UTC()
	return true, ownerLock.Write(record)
}

func finishInterruptedForkUnblock(root string, task Item) (bool, error) {
	authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return false, err
	}
	committed, reconcileErr := reconcileTodoUnblockOwnerLocked(root, task, false)
	return committed, errors.Join(reconcileErr, unlockLeaseFile(authority))
}

// PreserveBlockedAuditReopen rebases an accepted review rewrite without consuming its single-use
// generation when the worker parks the task for external acceptance. The same semantic replay
// validation as completion prevents the provider from changing descendants, and the still-held
// authority lock makes replacement of the host record fail closed.
func (l *TaskLease) PreserveBlockedAuditReopen(repo, base, head string) error {
	return l.checkBlockedAuditReopen(repo, base, head, l.RebaseTimedOutAuditReopen)
}

func (l *TaskLease) CheckBlockedPrivateAuditReopen(repo, base, head string) error {
	return l.checkBlockedAuditReopen(repo, base, head, l.CheckPrivateAuditReopen)
}

func (l *TaskLease) checkBlockedAuditReopen(repo, base, head string, check func(string, string, string) error) error {
	if l.Reopen == nil || base == head {
		return nil
	}
	current, ok, err := CurrentTask(l.root, l.id)
	if err != nil {
		return err
	}
	if !ok || current.State != StateBlocked {
		return nil
	}
	return check(repo, base, head)
}

// CheckPrivateAuditReopen validates a parked repair without advancing the
// host authority to a commit that is only reachable in a private checkout.
func (l *TaskLease) CheckPrivateAuditReopen(repo, base, head string) error {
	if l.Reopen == nil || base == head {
		return nil
	}
	_, err := rebasedAuditReopenRecord(repo, base, head, l.id, *l.Reopen)
	return err
}

// RebaseTimedOutAuditReopen keeps held audit authority truthful after a timed-out attempt.
// An unchanged tree leaves the recorded baseline valid. A tree-changing attempt is accepted
// only when it is a complete, semantically valid rewrite of the reviewed subject — then the
// authority rebases onto the new head without consuming its single-use generation. Anything
// else errors so the caller can park the task fail-closed instead of retrying on a tree the
// audit never authorized.
func (l *TaskLease) RebaseTimedOutAuditReopen(repo, base, head string) error {
	if l.Reopen == nil || base == head {
		return nil
	}
	replacement, err := rebasedAuditReopenRecord(repo, base, head, l.id, *l.Reopen)
	if err != nil {
		return err
	}
	if err := replaceAuditReopenRecordIfMatches(l.root, *l.Reopen, replacement); err != nil {
		return err
	}
	l.Reopen = &replacement
	return nil
}

// CompletionUnbindableTasks is unbindableTasks' entry point from the work loop. Under ordinary
// authority it defers straight to unbindableTasks, threading touched through unchanged. A lease
// carrying host audit-reopen authority for exactly the finished task instead validates by semantic
// replay (auditReopenCompletionValid): that authority already proves the descendant history is a
// faithful reproduction, which trailer counting would otherwise reject as the very foreign-binding
// shape reopened work necessarily has. touched is unused on that branch — replay validation subsumes
// the foreign-binding question for it — so it always returns a nil tolerated set.
func CompletionUnbindableTasks(repo, base, head string, finished []string, reopen *AuditReopenRecord, touched map[string]string) (missing, tolerated []string) {
	if reopen == nil || len(finished) != 1 || finished[0] != reopen.TaskID {
		return unbindableTasks(repo, base, head, finished, touched)
	}
	if auditReopenCompletionValid(repo, base, head, finished[0], *reopen) {
		if reopen.TaggedRepair != nil {
			if _, err := acceptedRepairCommits(repo, head, finished[0], reopen.TaggedRepair); err == nil {
				return nil, nil
			}
		} else if ordinaryBindingMatchesRaw(repo, head, finished[0]) {
			return nil, nil
		}
	}
	return slices.Clone(finished), nil
}

func ordinaryBindingMatchesRaw(repo, head, id string) bool {
	ordinary := CommitsForTask(repo, head, id)
	raw, ok := rawTaskBindings(repo, head)
	if !ok || len(ordinary) != 1 || len(raw[id]) != 1 {
		return false
	}
	resolved := forkspace.GitOut(repo, "rev-parse", "--verify", ordinary[0]+"^{commit}")
	return resolved == raw[id][0]
}

// unbindableTasks returns finished ids without exactly one Coop-Task binding both in this
// iteration's range and across history reachable from the proposed HEAD. Reopened work therefore
// has to rewrite its existing bound commit instead of adding a second one. A no-HEAD-change
// completion always fails closed — a zero-commit close is valid ONLY under fresh host audit
// authority, so task prose claiming a reopen can never buy one; crash recovery restores it for a
// fresh range.
//
// A commit in range that binds a task OUTSIDE finished is foreign. It fails the WHOLE completion
// closed when it names a task this iteration's authority consumption could touch: touched is
// host-side knowledge the box cannot influence (built once per attempt by internal/loop from the
// leased task id, the audit-reopen record's task, every id whose queue state this completion window
// observed change, and every id windows.BaselineDoneIDs() reports — every task already archived
// before the box ever ran), each mapped to why it counts, the clause a refusal quotes.
// That last member matters even when the archived task's folder never moves: its history is meant to
// be closed, so a forged extra commit corrupts that closed record without needing to touch its
// folder at all — unbindableTasks alone cannot tell "genuinely untracked" from "already closed" by
// git content alone, so the caller must supply both. That is the guard's actual job
// (.agent/kb/loop-range-rejects-outside-commits.md): stop an iteration from smuggling in authority
// over a task it could touch, not censor every unrelated trailer that happens to share the range by
// timing. A foreign binding for an id never seen reachable before base is the genuinely unrelated
// case — a human's own commit landing mid-iteration, for a task this queue never tracked at all or
// that is still live and untouched — so outside touched it is tolerated: named in the returned
// tolerated slice for the caller to report and journal, while the completion proceeds unrejected. A
// foreign binding that instead REPLACES one already reachable from base (its old commit no longer
// reachable from head) is never tolerated regardless of touched: that can only happen if an ancestor
// was rewritten, which means some OTHER task's already-bound commit was reparented — silently
// altering another task's committed content without ever moving its queue folder is exactly the
// smuggling this guard exists to stop.
func unbindableTasks(repo, base, head string, finished []string, touched map[string]string) (missing, tolerated []string) {
	if base == "" || head == "" || base == head {
		return slices.Clone(finished), nil
	}
	scan, ok := scanTaskBindings(repo, base, head, "", allowedTasks(finished), nil, touched)
	if !ok {
		return slices.Clone(finished), nil
	}
	for _, id := range finished {
		if scan.inRange[id] != 1 || scan.reachable[id] != 1 || scan.invalid[id] != "" {
			missing = append(missing, id)
		}
	}
	return missing, scan.tolerated
}

func allowedTasks(ids []string) map[string]bool {
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	return allowed
}

// UnbindableTaskProblems says why unbindableTasks found ids unbindable over base..head, one sentence
// each, naming the commits and task ids, so a refusal can say what broke the binding instead of only
// that something did. It reads the same immutable objects again, so it sees what the check saw.
func UnbindableTaskProblems(repo, base, head string, ids []string, touched map[string]string) []string {
	if base != "" && base == head {
		problems := make([]string, 0, len(ids))
		for _, id := range ids {
			problems = append(problems, fmt.Sprintf("this attempt made no commit, so nothing new binds task %s", bindingLabel(id)))
		}
		return problems
	}
	scan, ok := scanTaskBindings(repo, base, head, "", allowedTasks(ids), nil, touched)
	if !ok {
		return scan.refused
	}
	published := func(commit string) bool { return BoundCommitPublished(repo, commit) }
	var problems []string
	for _, id := range ids {
		if problem := scan.countProblem(id, published); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

// AttemptBindingsRefused applies unbindableTasks' refusal to one work attempt, base..head, whether
// or not it completed its task. Checking only completing attempts let a box forge or rewrite a
// binding in an attempt that then failed, below every later attempt's base. The assigned task's own
// bindings are its count check's business, not a refusal here. runBase, the run's recorded base,
// also counts as a base for rewrites, so a binding rewritten below base outside any checked attempt
// still refuses a trailer that replaces it. reopen is the host's audit authority when the attempt is
// review rework, which gets the same check: only a rewrite of its task's commit, which an ordinary
// record allows, may replace the bindings of the commits after it, by replaying them, and the
// semantic replay check judges that rewrite (auditReopenCompletionValid). refused is nil when the
// attempt passes, else one sentence per commit that broke it, naming the commit, the task ids and
// why they count.
func AttemptBindingsRefused(repo, runBase, base, head, assigned string, reopen *AuditReopenRecord, touched map[string]string) (tolerated, refused []string) {
	if base != "" && base == head {
		return nil, nil
	}
	scan, _ := scanTaskBindings(repo, base, head, runBase, map[string]bool{assigned: true}, auditReopenReplayed(repo, base, head, reopen), touched)
	return scan.tolerated, scan.refused
}

// ReviewCommits checks the commits a repository-writable review (writes: repo) left on top of base,
// the HEAD it started from, and returns the review's own, oldest first. They must extend base
// without rewriting or merging, and they pass the binding scan every work attempt passes, with one
// difference: a review binds no task, so a trailer an attempt may carry for a task it never touched
// is refused too. concurrent names completions another session landed during the review: their own
// commits may share the range, are not the review's, and the next round reviews them.
func ReviewCommits(repo, runBase, base, head string, concurrent []string) ([]string, error) {
	if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", base, head); err != nil {
		return nil, fmt.Errorf("HEAD no longer contains commit %s, where the review started", shortCommit(base))
	}
	listed, err := forkspace.GitOutErr(repo, "rev-list", "--reverse", "--parents", base+".."+head)
	if err != nil {
		return nil, fmt.Errorf("could not read the review's commits: %w", err)
	}
	scan, ok := scanTaskBindings(repo, base, head, runBase, allowedTasks(concurrent), nil, nil)
	if !ok {
		return nil, errors.New(strings.Join(scan.refused, "; "))
	}
	var problems []string
	for _, id := range scan.tolerated {
		if commits := CommitsForTask(repo, base+".."+head, id); len(commits) > 0 {
			problems = append(problems, fmt.Sprintf("commit %s binds task %s, and a review binds no task", shortCommits(commits), bindingLabel(id)))
		} else {
			problems = append(problems, fmt.Sprintf("a commit binds task %s, and a review binds no task", bindingLabel(id)))
		}
	}
	theirs := map[string]bool{}
	for _, id := range concurrent {
		if len(scan.newBound[id]) == 0 {
			continue
		}
		// A second binding beside the completion's own would let the review bind its task too.
		if scan.invalid[id] != "" || scan.reachable[id] != 1 {
			problems = append(problems, fmt.Sprintf("task %s, which another session completed during the review, does not have exactly one commit", bindingLabel(id)))
			continue
		}
		for _, sha := range scan.newBound[id] {
			theirs[sha] = true
		}
	}
	var reviewer []string
	for _, line := range strings.Split(listed, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case len(fields) > 2:
			problems = append(problems, fmt.Sprintf("commit %s is a merge, and a review may only add commits on top", shortCommit(fields[0])))
		case !theirs[fields[0]]:
			reviewer = append(reviewer, fields[0])
		}
	}
	if len(problems) > 0 {
		if len(problems) > bindingProblemsShown {
			problems = append(problems[:bindingProblemsShown], fmt.Sprintf("%d more problems like these", len(problems)-bindingProblemsShown))
		}
		return nil, errors.New(strings.Join(problems, "; "))
	}
	return reviewer, nil
}

// auditReopenReplayed is the tasks bound by the commits after reopen's task commit, which head
// replays when it is a rewrite of that commit the record accepts (auditReopenCompletionValid). It is
// empty when there is no record, the record allows no rewrite, or head is no such rewrite, so a
// commit that replaces a binding without being the exact replay is named.
func auditReopenReplayed(repo, base, head string, reopen *AuditReopenRecord) map[string]bool {
	if reopen == nil || reopen.ReviewedHead != "" || !auditReopenCompletionValid(repo, base, head, reopen.TaskID, *reopen) {
		return nil
	}
	history, err := auditReopenCurrentHistory(repo, base, reopen.TaskID, *reopen)
	if err != nil {
		return nil
	}
	replayed := map[string]bool{}
	for _, commit := range history {
		if commit.semantic.TaskID != "" {
			replayed[commit.semantic.TaskID] = true
		}
	}
	return replayed
}

// taskBindingScan is what one walk over the Coop-Task trailers head reaches learns about allowed
// ids, split at base.
type taskBindingScan struct {
	tolerated          []string            // sorted outside ids whose in-range trailers were tolerated
	refused            []string            // why the scan failed, one sentence per offending commit
	reachable, inRange map[string]int      // single valid bindings per allowed id
	bound              map[string][]string // each allowed id's single valid bindings, walked from head
	newBound           map[string][]string // the in-range subset of bound
	invalid            map[string]string   // allowed ids on an invalid or shared reachable trailer, by commit
}

// countProblem says why id lacks exactly one valid binding both in range and reachable, or "".
// published says whether a commit from before the attempt may already be shared, which turns the
// fold advice into blocking for a person.
func (scan taskBindingScan) countProblem(id string, published func(commit string) bool) string {
	label := bindingLabel(id)
	if commit := scan.invalid[id]; commit != "" {
		return fmt.Sprintf("commit %s names task %s in a trailer block that also names another task or cannot be read, so it binds nothing", shortCommit(commit), label)
	}
	older := slices.DeleteFunc(slices.Clone(scan.bound[id]), func(sha string) bool { return slices.Contains(scan.newBound[id], sha) })
	switch added := scan.newBound[id]; {
	case len(added) == 0 && len(older) == 0:
		return fmt.Sprintf("no commit carries the trailer %s", CoopTaskTrailer+": "+label)
	case len(added) == 0 && len(older) == 1 && published(older[0]):
		// The fold rewrites that commit, and a published one is shared history.
		return fmt.Sprintf("task %s's commit %s is from before this attempt, which added no commit with its trailer; that commit is already on a remote-tracking or parent branch, or co:op could not tell, so never reset, amend or rebase it: %s",
			label, shortCommits(older), blockForPerson)
	case len(added) == 0 && len(older) == 1:
		// A follow-up made unbound, as the refusals below advise, lands here in the next attempt.
		bound := shortCommit(older[0])
		return fmt.Sprintf("task %s's commit %s is from before this attempt, which added no commit with its trailer; if `git log %s..HEAD` shows only this task's own work, fold it into that commit (git reset --soft %s, then git commit --amend --no-edit --only -- <changed paths>); if another task's commit sits after it, never rewrite it: %s",
			label, bound, bound, bound, blockForPerson)
	case len(added) == 0:
		return fmt.Sprintf("task %s's commit %s is from before this attempt, which added no commit with its trailer", label, shortCommits(older))
	case len(added) > 1:
		return fmt.Sprintf("this attempt added %d commits carrying %s (%s); a task binds one commit, so make the follow-ups unbound or file a new task for them", len(added), CoopTaskTrailer+": "+label, shortCommits(added))
	case len(older) > 0:
		return fmt.Sprintf("task %s already has commit %s carrying its trailer, and this attempt added %s; a task binds one commit, so make the follow-up unbound or file a new task for it", label, shortCommits(older), shortCommits(added))
	}
	return ""
}

// blockForPerson ends advice that must not rewrite history. A box's agent and a person on the host
// both read these problems, in the refusal and in the task's log.
const blockForPerson = "block the task for a person (tasks_block in a box, coop tasks block on the host)"

// The most commits or problems a refusal names before it says how many more there are: a box can
// plant any number.
const bindingProblemsShown = 5

// bindingLabel is a trailer value fit to quote: a box writes trailers, so hidden characters are
// escaped and a long value is cut.
func bindingLabel(value string) string {
	const maxRunes = 80
	if runes := []rune(value); len(runes) > maxRunes {
		value = string(runes[:maxRunes]) + "…"
	}
	return ui.SafeInline(value)
}

func shortCommit(sha string) string { return sha[:min(12, len(sha))] }

func shortCommits(shas []string) string {
	shown := make([]string, 0, min(len(shas), bindingProblemsShown)+1)
	for i, sha := range shas {
		if i == bindingProblemsShown {
			shown = append(shown, fmt.Sprintf("and %d more", len(shas)-i))
			break
		}
		shown = append(shown, shortCommit(sha))
	}
	return strings.Join(shown, ", ")
}

func bindingLabels(values []string) string {
	labels := make([]string, len(values))
	for i, value := range values {
		labels[i] = bindingLabel(value)
	}
	return strings.Join(labels, ", ")
}

// scanTaskBindings walks the history head reaches. ok is false when that history cannot be read or
// a commit in base..head carries a binding no attempt may add: an invalid or several trailers, or a
// trailer outside allowed for a touched task or for one whose single bound commit base (or
// runBase, when set) reached and head no longer does, unless replayed names that task: head is then
// an audit rewrite its record accepts, which replays the commit that bound it. refused then says
// why, one sentence per offending commit, so the scan walks on to name each of them.
func scanTaskBindings(repo, base, head, runBase string, allowed, replayed map[string]bool, touched map[string]string) (scan taskBindingScan, ok bool) {
	unreadable := func(err error) (taskBindingScan, bool) {
		if ShallowCheckout(repo) {
			return taskBindingScan{refused: []string{ShallowCheckoutCause}}, false
		}
		return taskBindingScan{refused: []string{fmt.Sprintf("co:op could not read this attempt's commits: %v", err)}}, false
	}
	if base == "" || head == "" {
		return unreadable(errors.New("the range has no commit at one end"))
	}
	headCommits, headErr := rawReachableAuditCommits(repo, head)
	baseCommits, baseErr := rawReachableAuditCommits(repo, base)
	if err := errors.Join(headErr, baseErr); err != nil {
		return unreadable(err)
	}
	baseReachable := make(map[string]bool, len(baseCommits))
	for _, commit := range baseCommits {
		baseReachable[commit.sha] = true
	}
	headReachable := make(map[string]bool, len(headCommits))
	for _, commit := range headCommits {
		headReachable[commit.sha] = true
	}
	// rewritten[id] names id's valid single-trailer binding reachable from base whose commit fell out
	// of head's reachable set — only possible if something rebased or amended an ancestor. A
	// fast-forward (the ordinary case) never drops a base-reachable commit.
	rewritten := make(map[string]string)
	markRewritten := func(commits []rawReachableAuditCommit) {
		for _, commit := range commits {
			if commit.taskBindingInvalid || len(commit.taskValues) != 1 || headReachable[commit.sha] {
				continue
			}
			rewritten[commit.taskValues[0]] = commit.sha
		}
	}
	markRewritten(baseCommits)
	// The run base is normally below base, so base's walk already covered it.
	if runBase != "" && !baseReachable[forkspace.GitOut(repo, "rev-parse", "--verify", runBase+"^{commit}")] {
		runCommits, err := rawReachableAuditCommits(repo, runBase)
		if err != nil {
			return unreadable(err)
		}
		markRewritten(runCommits)
	}
	scan = taskBindingScan{reachable: map[string]int{}, inRange: map[string]int{}, invalid: map[string]string{},
		bound: map[string][]string{}, newBound: map[string][]string{}}
	toleratedSeen := map[string]bool{}
	refuse := func(format string, args ...any) {
		scan.refused = append(scan.refused, fmt.Sprintf(format, args...))
	}
	for _, commit := range headCommits {
		inRange := !baseReachable[commit.sha]
		if inRange && commit.taskBindingInvalid {
			refuse("commit %s has a %s trailer co:op cannot read as one task id", shortCommit(commit.sha), CoopTaskTrailer)
			continue
		}
		if inRange && len(commit.taskValues) > 1 {
			refuse("commit %s carries %d %s trailers (%s); one commit can bind only one task",
				shortCommit(commit.sha), len(commit.taskValues), CoopTaskTrailer, bindingLabels(commit.taskValues))
			continue
		}
		for _, id := range commit.taskValues {
			if !allowed[id] {
				if inRange {
					switch {
					case rewritten[id] != "" && replayed[id]:
						// an audit rewrite's replay of the commit that bound it
					case rewritten[id] != "":
						refuse("commit %s binds task %s and replaces its bound commit %s, which is no longer in history: another task's history was rewritten",
							shortCommit(commit.sha), bindingLabel(id), shortCommit(rewritten[id]))
					case touched[id] != "":
						refuse("commit %s binds task %s, which %s", shortCommit(commit.sha), bindingLabel(id), touched[id])
					case !toleratedSeen[id]:
						toleratedSeen[id] = true
						scan.tolerated = append(scan.tolerated, id)
					}
				}
				continue
			}
			if commit.taskBindingInvalid || len(commit.taskValues) != 1 {
				scan.invalid[id] = commit.sha
				continue
			}
			scan.reachable[id]++
			scan.bound[id] = append(scan.bound[id], commit.sha)
			if inRange {
				scan.inRange[id]++
				scan.newBound[id] = append(scan.newBound[id], commit.sha)
			}
		}
	}
	if len(scan.refused) > 0 {
		if len(scan.refused) > bindingProblemsShown {
			scan.refused = append(scan.refused[:bindingProblemsShown], fmt.Sprintf("%d more commits break the binding the same way", len(scan.refused)-bindingProblemsShown))
		}
		return taskBindingScan{refused: scan.refused}, false
	}
	slices.Sort(scan.tolerated)
	return scan, true
}

// ReportToleratedForeignBindings surfaces every foreign Coop-Task trailer unbindableTasks tolerated
// instead of rejecting (see its doc comment and .agent/kb/loop-range-rejects-outside-commits.md). It
// never fails the iteration: a task id that no longer resolves to a folder on any host is skipped,
// not treated as an error, since bookkeeping about a task this iteration never touched must never
// block a legitimate completion. The operator sees one line naming all of them; each named task also
// gets its own best-effort log.md entry, so a human who later resumes that task is pointed at the
// truth by resumeLine's existing "read log.md" instruction — CommitsForTask's unconditional history
// scan will already surface the stray commit and trigger that instruction once the task is picked up
// — instead of mistaking it for that task's own completion. The mark is deliberately informational,
// not mechanical: unbindableTasks' own reachable-binding count already refuses to let that task's
// real next completion silently ride on a binding it did not itself just create.
func ReportToleratedForeignBindings(repo string, hosts []string, base, head, leasedID string, tolerated []string) error {
	if len(tolerated) == 0 {
		return nil
	}
	ui.Warn("task %s's commit range also carries Coop-Task trailer(s) for %s, which this iteration's authority never touched — tolerated, not rejected; see each task's log.md", leasedID, strings.Join(tolerated, ", "))
	for _, id := range tolerated {
		sha := ""
		if commits := CommitsForTask(repo, base+".."+head, id); len(commits) == 1 {
			sha = " (" + commits[0] + ")"
		}
		note := fmt.Sprintf(
			"a commit in task %s's completion range carries this task's Coop-Task trailer%s, without this task's queue state changing during that iteration — tolerated as harmless rather than rejecting %s's completion (see .agent/kb/loop-range-rejects-outside-commits.md); this is NOT a valid completion for this task, and this task's own next completion still needs exactly one fresh reachable Coop-Task binding of its own",
			leasedID, sha, leasedID,
		)
		for _, host := range hosts {
			// The id is commit text: a case-insensitive disk would open the folder of another task
			// by another case of its name, and that task may be another run's.
			t, ok, err := exactTask(host, id)
			if errors.As(err, new(*inexactTaskNameError)) {
				continue
			}
			if err != nil {
				return err
			}
			if ok {
				appendTaskLog(t.Dir, note)
				break
			}
		}
	}
	return nil
}

// RestoreQueuedCompletion returns a task Coop rejected to in progress, from whichever folder its
// attempt moved it to, and records why: problems, when the caller knows them, name what broke the
// binding, so the next attempt does not mistake another task's commit for its own mistake.
func RestoreQueuedCompletion(task QueuedTask, audit bool, problems ...string) error {
	id := task.Item.ID
	if task.Item.State != StateInProgress {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := fmt.Sprintf("implementation completion rejected: expected exactly one commit with one matching %s trailer in the iteration's range and exactly one reachable binding overall; %s; rewrite or squash duplicate bindings down to one, then re-run `coop loop`", CoopTaskTrailer, taskBindingRecovery(id))
	if len(problems) > 0 {
		note = "implementation completion rejected because " + strings.Join(problems, "; ") + ". " +
			fmt.Sprintf("Expected exactly one commit with one matching %s trailer in the iteration's range and exactly one reachable binding overall; %s; then re-run `coop loop`", CoopTaskTrailer, taskBindingRecovery(id))
	}
	normalize := normalizeRejectedTaskState
	if audit {
		cause := ""
		if len(problems) > 0 {
			cause = " because " + strings.Join(problems, "; ")
		}
		note = fmt.Sprintf("completion rejected%s: %s; then re-run `coop loop`", cause, auditBindingRecovery(id))
		normalize = normalizeAuditRejectedTaskState
	}
	var errs []error
	if err := AppendTaskLogStrict(dir, note); err != nil {
		errs = append(errs, fmt.Errorf("record rejection for task %s: %w", id, err))
	}
	if err := normalize(id, dir); err != nil {
		errs = append(errs, fmt.Errorf("refresh rejected task %s: %w", id, err))
	}
	return errors.Join(errs...)
}

// RestoreBackgroundHandoffCompletion rejects a completion produced before the provider observed
// its background gate/consult result. The next fresh provider gets a precise resume note instead
// of treating an incomplete asynchronous attempt as success.
func RestoreBackgroundHandoffCompletion(task QueuedTask) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore background handoff task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	return errors.Join(
		AppendTaskLogStrict(dir, "provider exited while an agent-owned background job remained live; host drained or terminated it, so this completion is restored for a fresh observed attempt"),
		NormalizeTaskState(id, dir, "in progress — background handoff", "inspect the background result and rerun any ambiguous gate in the foreground", "the provider ended before its background work settled", "do not mark complete until every started gate, consult, or delegate has finished"),
	)
}

// RestoreProviderTimeoutCompletion rejects a completion produced by an attempt the watchdog
// killed for proven silence. The provider may have moved the folder and then wedged before the
// host could observe a trustworthy finish, so the completion is restored for a fresh observed
// attempt with the standard recovery contract for any commit it already landed.
func RestoreProviderTimeoutCompletion(task QueuedTask, audit bool) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore timed-out task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	trap := "if the prior attempt already committed, follow the informed-resume recovery: verify the work, then amend with a unique Coop-Recovery trailer while preserving exactly one Coop-Task binding"
	if audit {
		trap = "the next completion stays under the host audit authority: zero new commits or a real tree change, never a Coop-Recovery receipt"
	}
	return errors.Join(
		AppendTaskLogStrict(dir, "the host watchdog killed this provider attempt after it stopped producing observable progress; its completion was restored for a fresh observed attempt"),
		NormalizeTaskState(id, dir, "in progress — provider timeout", "resume the task and complete it under a live provider attempt", "the provider went silent and was killed before its completion could be trusted", trap),
	)
}

func restoreUnownedCompletion(task QueuedTask) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore unowned task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := "completion rejected: this task was moved to done while a loop ran, without its lease and without `coop tasks done`, so it is back in progress. An agent completes only the task it was assigned; a person closes a finished task with `coop tasks done`"
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — completion rejected", "finish it and close it with coop tasks done, or let a loop take it", "completion was rejected as unowned", "it was moved to done without its lease while a loop ran"),
	)
}

// restoreChangedReviewArchive names the observed archive change without attributing a move or
// claiming that the task was a subject of this review. reopen is the authority to close again over
// the commit the host accepted, when its records still prove that commit is HEAD
// (changedArchiveCompletionReopen), or nil. Without it the task's commit stays at HEAD with nothing
// able to close over it but a person, and a fork's copy of a task has no such person: the next
// worker could only rewrite the accepted commit. The caller holds the task's authority lock. The
// folder moves before the record is written, so a stop in between leaves a task in progress with no
// authority, as every such restore left it before, and never an archived task carrying authority.
func restoreChangedReviewArchive(task QueuedTask, reopen *AuditReopenRecord) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore changed review archive %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	var grantErr error
	if reopen != nil {
		if grantErr = WriteAuditReopenRecord(task.Root, *reopen); grantErr == nil {
			next := "run the loop again: its worker verifies the accepted commit, then calls tasks_complete without outcome and with no new commit, and never amends that commit"
			note := "completion restored: this task's archive changed during the review. The loop fails closed when an archived task's folder changes, so it is back in progress. " +
				"No reviewer reported a problem with this task. co:op had accepted its commit " + shortCommit(reopen.BaselineHead) + ", which is still HEAD. To finish, " + next
			return errors.Join(
				AppendTaskLogStrict(dir, note),
				NormalizeTaskState(id, dir, "in progress — archive changed during the review (loop fails closed)", next, "co:op accepted this task's commit, then its archived folder changed during the review", "—"),
			)
		}
		grantErr = fmt.Errorf("record task %s's accepted commit: %w", id, grantErr)
	}
	next := fmt.Sprintf("verify this task is finished, close it again from the host with `coop tasks done %s` while no loop is running, then run `coop loop`", id)
	note := "completion restored: this task's archive changed during the review. The loop fails closed when an archived task's folder changes, so it is back in progress. To finish, " + next
	return errors.Join(
		grantErr,
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — archive changed during the review (loop fails closed)", next, "its archived folder changed during the review", "—"),
	)
}

// restoreOutsideCompletion restores a task that reached done while a review box ran. That box
// cannot change the task queue, so a process outside the loop moved it, and the note says so
// instead of blaming the box. The task keeps its notes, as after a work box's unleased move, and
// closes again through `coop tasks done` or the loop.
func restoreOutsideCompletion(task QueuedTask) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore task %s moved outside the loop: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := "completion rejected: a process outside this loop moved this task to done while a review ran, without `coop tasks done`. It is back in progress with its notes kept. Finish it, then close it with `coop tasks done` or re-run `coop loop`."
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — moved to done outside the loop", "finish this task, then close it with `coop tasks done` or re-run `coop loop`", "it was moved to done outside the loop", "—"),
	)
}

func RestoreCompromisedCompletion(task QueuedTask, audit bool) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore assigned task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	// The restored task's next completion is validated by its lease authority: a Coop-Recovery
	// receipt closes an ordinary rejected range, but under audit authority that same receipt is the
	// message-only rewrite audit validation rejects.
	trap := "the next completion needs a unique Coop-Recovery trailer"
	if audit {
		trap = "the next completion stays under the host audit authority: zero new commits or a real tree change, never a Coop-Recovery receipt"
	}
	note := "completion rejected: this iteration also moved an unleased task, so its assigned completion was restored for a clean reviewed attempt"
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — completion rejected", "resume the assigned task and complete it without touching another task", "the assigned work committed but its iteration violated task ownership", trap),
	)
}

// RestoreRefAuthorityFailure restores a completion the box already folder-moved when the ref
// authority window could not be trusted through consumption — either the lock itself could not be
// acquired, or the compare-and-swap proved HEAD moved since validation. Neither is a binding or
// ownership problem, so it gets its own reason text instead of reusing unbindable/unowned wording.
// The tree the provider committed is untouched: only the folder move and its state notes are undone,
// so the same commit is still there for the next iteration to resume, exactly as
// .agent/kb/loop-range-rejects-outside-commits.md describes for a foreign in-range commit.
func RestoreRefAuthorityFailure(task QueuedTask, reason string) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := fmt.Sprintf("completion rejected: %s; the commit is still in history, so re-running `coop loop` resumes it", reason)
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — completion rejected", "re-run `coop loop`; it resumes this task", "completion was rejected: ref authority could not be confirmed", reason),
	)
}

func RestoreUnrecordedCompletion(task QueuedTask) error {
	id := task.Item.ID
	if task.Item.State == StateDone {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore unrecorded task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := "completion rejected: host-only completion evidence could not be recorded before releasing the task lease"
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — finalization failed", "fix the host completion-receipt error, then re-run `coop loop`", "the implementation committed but host finalization did not finish", "completion evidence must be recorded under the task authority lock"),
	)
}

func normalizeRejectedTaskState(id, taskDir string) error {
	return NormalizeTaskState(
		id,
		taskDir,
		"in progress — completion rejected",
		"repair the commit binding or record an eligible no-change outcome, then re-run `coop loop`",
		"completion was rejected as unbindable",
		"implementation needs exactly one matching Coop-Task trailer; no-change completion needs an explicit outcome with reason and evidence",
	)
}

func normalizeAuditRejectedTaskState(id, taskDir string) error {
	return NormalizeTaskState(
		id,
		taskDir,
		"in progress — completion rejected",
		"independently verify the audit finding, then re-close with zero commits or one real unbound repair commit, and re-run `coop loop`",
		"completion was rejected by the host audit authority",
		"preserve reviewed history; never add a Coop-Task or Coop-Recovery trailer to the repair",
	)
}

func UnbindableCompletionError(ids, problems []string, restoreErr error) error {
	recoveries := make([]string, 0, len(ids))
	for _, id := range ids {
		recoveries = append(recoveries, fmt.Sprintf("%s: %s", id, taskBindingRecovery(id)))
	}
	cause := ""
	if len(problems) > 0 {
		cause = " because " + strings.Join(problems, "; ")
	}
	msg := fmt.Sprintf("implementation completion rejected for task(s) %s%s: the new commit range and reachable HEAD each need exactly one commit with one parseable `%s: <id>` trailer per task; task(s) restored to in_progress — %s; rewrite/squash duplicate bindings down to one, then re-run `coop loop`", strings.Join(ids, ", "), cause, CoopTaskTrailer, strings.Join(recoveries, "; "))
	if restoreErr != nil {
		return fmt.Errorf("%s; recovery bookkeeping also failed: %w", msg, restoreErr)
	}
	return errors.New(msg)
}

// taskBindingRecovery describes the safe history shapes. A bare amend is deliberately absent:
// without --only it can absorb unrelated staged work, and when the implementation is not HEAD it
// would attach the task to the wrong commit. Rewriting a commit that is not HEAD is never
// prescribed — it reparents every descendant, and a binding that is already reachable needs no
// rewrite to count.
func taskBindingRecovery(id string) string {
	return fmt.Sprintf(
		"if this task has no existing binding and no source or Git history changed in this attempt, verify its requirements and use tasks_complete with outcome already_satisfied, or could_not_reproduce/wont_fix for an investigation, plus concrete reason and evidence; do not create an empty commit or report unfinished work as complete; human decisions use tasks_block; "+
			"if the implementation commit is HEAD and only lacks the trailer, amend its message without touching the index "+
			"(`git commit --amend --only --no-edit --trailer %q`); if a commit carrying that trailer is already "+
			"reachable but is NOT HEAD, do not rewrite it — that reparents every commit after it — and never add a "+
			"second task-bound commit: verify the work and park the task in 50_blocked/, its decision.md naming "+
			"what you verified, so a human can finish it",
		CoopTaskTrailer+": "+id,
	)
}

// auditBindingRecovery replaces the generic trailer recipe when the host's audit-reopen authority
// owns the completion. The case-(a) receipt (a Coop-Recovery trailer on an unchanged tree) is
// exactly the shape audit validation rejects, so the remedy never prescribes it: either the
// finding is false and the re-close needs zero commits, or it is real and one unbound repair commit
// must actually change the tree while preserving reviewed history.
func auditBindingRecovery(id string) string {
	return fmt.Sprintf(
		"task %s is host-authorized review rework: independently verify the recorded finding; if it is false, "+
			"re-close with zero new commits; if it is real, add one real repair commit without a %s trailer, "+
			"preserving the reviewed history; a second repair commit, a task trailer on the repair, or a message-only commit will be rejected",
		id, CoopTaskTrailer,
	)
}

// AuditCompletionError is the refusal of an audit-reopened task's completion; problems, when the
// caller knows them, name the commits that broke it.
func AuditCompletionError(id string, problems []string, restoreErr error) error {
	cause := ""
	if len(problems) > 0 {
		cause = " because " + strings.Join(problems, "; ")
	}
	msg := fmt.Sprintf("completion rejected for audit-reopened task %s%s: the host audit authority accepts a zero-commit verification-only re-close or one real unbound repair commit preserving reviewed history; task restored to in_progress — %s; then re-run `coop loop`", id, cause, auditBindingRecovery(id))
	if restoreErr != nil {
		return fmt.Errorf("%s; recovery bookkeeping also failed: %w", msg, restoreErr)
	}
	return errors.New(msg)
}

// RefAuthorityFailureError reports why the ref-authority window refused to consume task authority
// for id — either the lock itself could not be acquired (a stuck holder, named in reason) or the
// compare-and-swap proved HEAD moved since validation (reason names the observed and expected SHAs).
// Either way the task is restored, actionable, and nothing was consumed.
func RefAuthorityFailureError(id, reason string, restoreErr error) error {
	msg := fmt.Sprintf("completion rejected for task %s: %s; task restored to in_progress with its commit intact — re-run `coop loop` to resume it", id, reason)
	if restoreErr != nil {
		return fmt.Errorf("%s; recovery bookkeeping also failed: %w", msg, restoreErr)
	}
	return errors.New(msg)
}

func UnownedCompletionError(ids []string, restoreErr error) error {
	msg := "could not validate a completion outside this iteration's lease"
	if len(ids) > 0 {
		msg = fmt.Sprintf("completion rejected for unleased task(s) %s: this iteration may complete only its assigned task; task(s) restored to in_progress", strings.Join(ids, ", "))
	}
	if restoreErr != nil {
		return fmt.Errorf("%s; recovery bookkeeping also failed: %w", msg, restoreErr)
	}
	return errors.New(msg)
}

// resumeLine is the informed-resume hint for an in_progress task that ALREADY has a commit carrying
// its Coop-Task trailer in history. Empty when there's none (a genuinely mid-work task — the
// blind-resume path stays byte-identical). It names the fact but doesn't assume the case, because a
// landed trailer means EITHER a crash after commit before the folder-move OR a review reopen for
// rework — so it tells the agent to disambiguate from the task's own log.md/state.md.
func resumeLine(id string, commits []string, atHead bool) string {
	if len(commits) == 0 {
		return ""
	}
	line := "Task " + id + " has commit(s) " + strings.Join(commits, ", ") + " already in history carrying " +
		"its Coop-Task trailer. Read its log.md/state.md and determine which case applies: (a) a prior " +
		"attempt COMMITTED then was interrupted before moving the folder to 99_done/ — verify that work " +
		"against the acceptance criteria, amend the commit with a unique `Coop-Recovery: <current UTC timestamp>` " +
		"trailer while preserving exactly one Coop-Task trailer, and finish the move, but do NOT redo it; or (b) the review REOPENED it " +
		"(its log.md will say what's wrong) — independently reproduce the finding; if it is false, re-close without a receipt-only commit; " +
		"otherwise do the rework by amending or rewriting the already-bound implementation commit (at HEAD: `git commit --amend --no-edit --only -- <changed paths>`; " +
		"a follow-up commit cannot bind), leaving exactly one reachable Coop-Task " +
		"binding and semantically unchanged later task commits; do not add a second task-bound commit. Disambiguate before acting."
	if atHead {
		return line
	}
	// Both recipes above end at "amend/rewrite the bound commit". That is safe only while it IS
	// HEAD. Deeper, the same instruction reparents every descendant — it rewrote a whole 286-commit
	// branch once — and the result can never pass validation anyway, because the reparented
	// descendants carry OTHER tasks' trailers and trip the foreign-binding guard.
	stop := line + " STOP — that bound commit is NOT HEAD: amending or rewriting it would reparent every " +
		"commit after it and rewrite the branch. Never do that, by rebase, cherry-pick, or plumbing. "
	if len(commits) != 1 {
		// Nothing closes a task with two bindings: an outcome needs exactly one.
		return stop + "Neither recipe is workable here, so move this task's folder into 50_blocked/ and record in its " +
			"decision.md which case applies and what you verified, so a human can finish it. Then stop."
	}
	return stop + "Neither recipe is workable here. If the work in that commit meets the acceptance criteria and nothing " +
		"is left to change, commit nothing and close the task with tasks_complete, outcome already_satisfied, " +
		"naming that commit and what you verified in reason and evidence. If it needs any change, move this " +
		"task's folder into 50_blocked/ and record in its decision.md which case applies and what you " +
		"verified, so a human can finish it. Then stop."
}

// boundTaskCommitIsHead reports whether the task's single bound commit is HEAD itself. Only then is
// the amend recipe safe: rewriting any older commit reparents everything after it.
func boundTaskCommitIsHead(repo string, commits []string) bool {
	if len(commits) != 1 {
		return false
	}
	head := forkspace.GitOut(repo, "rev-parse", "--verify", "HEAD")
	return head != "" && head == forkspace.GitOut(repo, "rev-parse", "--verify", commits[0]+"^{commit}")
}

// auditResumeLine is the informed-resume preamble when the assigned lease carries the host's
// audit-reopen authority. The record — not commit presence — selects the remedy: this is
// host-authorized review rework, never case-(a) crash recovery, and the case-(a) recipe (a
// Coop-Recovery receipt on an unchanged tree) is exactly what audit completion validation rejects.
func auditResumeLine(id string) string {
	return "Task " + id + " is host-authorized review rework: a host audit reopened it, and its Coop-Task " +
		"commit is already in history — this is NOT crash recovery. Read its log.md/state.md for the recorded " +
		"finding and independently verify it. If the finding is false, re-close with ZERO new commits: leave " +
		"history untouched and move the task folder to 99_done/ — the host audit authority accepts a " +
		"verification-only completion. A zero-commit re-close of a finding asking for missing evidence must include " +
		"that evidence in state.md or durable artifacts: run the requested checks and record exact commands, results, " +
		"and artifact paths. A bare assertion that the finding is false is not evidence. If the finding is real, add exactly one real repair commit WITHOUT a " +
		"Coop-Task or Coop-Recovery trailer on top of the current HEAD, preserving the reviewed history; co:op's commit hook adds no trailer during rework. " +
		"The host audit authority binds that repair to this task. Never amend, rebase, squash, or fold the bound commit or any reviewed commit, and do not " +
		"add a receipt-only commit."
}

// answeredResumeLine is the informed-resume preamble when the lease's authority came from a person's
// unblock of a task its own attempt committed and then blocked (answeredBlockReopen). The rules are
// the audit rework's, with the answer in place of a review finding.
func answeredResumeLine(id string) string {
	return "Task " + id + " already has its Coop-Task commit in history: an earlier attempt committed it, then blocked the " +
		"task for a person, who has answered in its decision.md. This is NOT crash recovery: do not amend that commit or add a " +
		"Coop-Recovery trailer. The host lets you re-close it under the audit rework rules below, with the answer in place of a " +
		"review finding. If the answer asks only for checks, run them, record the exact commands and results in state.md, and " +
		"re-close with ZERO new commits: leave history untouched and call tasks_complete without outcome. If the answer needs a " +
		"change, add exactly one real repair commit WITHOUT a Coop-Task or Coop-Recovery trailer on top of the current HEAD. " +
		"Never amend, rebase, squash, or fold the bound commit or any later one."
}

// interruptedResumeLine is the informed-resume preamble when the lease's authority came from the
// host taking back a completion it had accepted (interruptedCompletionReopen). No review found
// anything, so it names no finding, and commit is the accepted one from the host's record. The
// work prompt's rework rules still apply to a problem the check turns up.
func interruptedResumeLine(id, commit string) string {
	return "Task " + id + ": co:op accepted this task's commit " + shortCommit(commit) + " and was interrupted before handing it back. " +
		"Verify it, then call tasks_complete without outcome and with no new commit; never amend it. " +
		"This is NOT crash recovery and no review reported a finding: add no Coop-Recovery trailer and no receipt-only commit. " +
		"Only if your verification finds a real problem, fix it in exactly one new commit WITHOUT a Coop-Task or Coop-Recovery trailer on top of the current HEAD. " +
		"The final review then runs again on the result."
}

// ResumePrefixFor builds the informed-resume preamble for the assigned task. A lease carrying the
// host's audit-reopen authority selects the audit-rework preamble regardless of commit presence, the
// answered-block one when a person's unblock granted it, or the interrupted one when the host took
// back a completion it had accepted; otherwise the Coop-Task trailer already
// in history selects the crash/reopen disambiguation line. With neither, an interrupted attempt may
// still have left UNCOMMITTED work behind, so that case gets its own line. Empty only for a
// genuinely untouched resume.
func ResumePrefixFor(repo, id, state string, reopen *AuditReopenRecord, commits []string) string {
	if reopen != nil && reopen.Answered {
		return answeredResumeLine(id)
	}
	if reopen != nil && reopen.Feedback != "" {
		return feedbackResumeLine(id)
	}
	// Only while the record still names the accepted commit alone: once a rejected attempt or a
	// person's unblock moved it, the ordinary rework preamble is the true one.
	if reopen != nil && reopen.Interrupted && reopen.TaggedRepair == nil && reopen.ReviewedHead == "" && len(reopen.History) == 0 {
		return interruptedResumeLine(id, reopen.BaselineHead)
	}
	if reopen != nil {
		return auditResumeLine(id)
	}
	if len(commits) == 0 {
		// Only for a RESUMED task. A fresh claim in a dirty checkout means someone else's work is
		// in the tree, and telling a new task to go read it would be noise at best and an
		// invitation to touch another task's files at worst.
		if state != StateInProgress {
			return ""
		}
		return uncommittedResumeLine(id, interruptedWorkFiles(repo))
	}
	return resumeLine(id, commits, boundTaskCommitIsHead(repo, commits))
}

// uncommittedResumeLine covers the OTHER interrupted shape: an in_progress task with NO bound
// commit, resumed while the working tree carries changes. state.md cannot be trusted to reveal
// this — a hard kill (OOM, a crashed container runtime, `docker kill`) never runs the agent's
// checkpoint, so the snapshot keeps whatever it last said. Measured: a task killed after ~13h left
// four modified files and a new rule card uncommitted while its state.md still read "not started";
// a fresh agent had every reason to start over and redo all of it.
//
// It deliberately does NOT claim the changes belong to this task — in a shared checkout they may be
// another task's, or a human's. It says what is there and makes reading it the first step, because
// the expensive mistake is not reading at all.
func uncommittedResumeLine(id string, files []string) string {
	if len(files) == 0 {
		return ""
	}
	shown := files
	if len(shown) > 12 {
		shown = shown[:12]
	}
	line := "Task " + id + " is being resumed and has NO commit in history, but the working tree already " +
		"carries uncommitted changes: " + strings.Join(shown, ", ")
	if len(files) > len(shown) {
		line += fmt.Sprintf(" (+%d more)", len(files)-len(shown))
	}
	return line + ". A previous attempt may have been killed before it could commit or checkpoint, so " +
		"its state.md may understate what was done — do not trust it over the tree. FIRST run `git diff` " +
		"and `git status` and read that work; judge it on its merits and finish or correct it rather than " +
		"starting over. Some of it may belong to a DIFFERENT task or to a human, so commit only the paths " +
		"that are yours, never `git add -A`."
}

// interruptedWorkFiles lists the working tree's changed paths for the resume hint. The task queue
// is gitignored working state, so it never appears here; a clean tree yields nothing and the
// blind-resume prompt stays byte-identical.
func interruptedWorkFiles(repo string) []string {
	var files []string
	ctx, cancel := context.WithTimeout(context.Background(), forkspace.PayloadTimeLimit)
	defer cancel()
	err := forkspace.VisitStatus(ctx, repo, func(entry string) error {
		if _, path, _, ok := forkspace.StatusPath(entry); ok {
			files = append(files, ui.SafeInline(path)) // the line goes into an agent's prompt
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return files
}

func ValidateLeasedAuditReopen(repo, head, id string, reopen *AuditReopenRecord) error {
	if reopen == nil {
		return nil
	}
	if _, err := auditReopenCurrentHistory(repo, head, id, *reopen); err == nil {
		return nil
	} else {
		return fmt.Errorf(
			"task %s host audit-reopen authority no longer matches current HEAD; "+
				"its exact recorded baseline is %s — no provider started: %w",
			id, reopen.BaselineHead, err,
		)
	}
}

func StaleAuditReopenRecovery(id, baseline string) string {
	return fmt.Sprintf(
		"task parked in blocked: first run `coop tasks unblock %s \"<answer>\"`, which accepts other work "+
			"that landed and changes nothing when it refuses; if it refuses because this task's history was "+
			"rewritten, preserve any wanted work separately, restore the exact audited "+
			"pre-attempt baseline %s from reflog or backup, verify `git rev-parse HEAD` prints %s, "+
			"then run `coop tasks unblock %s \"restored audited pre-attempt HEAD\"`; blocking and "+
			"unblocking alone cannot repair Git history",
		id, baseline, baseline, id,
	)
}

// ParkStaleAuditReopen removes a stale host authority from the unattended work queue without
// discarding the rejected Git rewrite. The operator must restore the exact audited baseline before
// explicit unblock can reactivate that generation. Metadata and the folder move roll back together
// so a failed decision/state write never leaves a malformed blocked task.
func ParkStaleAuditReopen(task QueuedTask, baseline string) error {
	id := task.Item.ID
	if task.Item.State != StateInProgress {
		return fmt.Errorf("park stale audit task %s from %s: want in progress", id, StateLabel(task.Item.State))
	}
	if !validAuditReopenHead(baseline) {
		return fmt.Errorf("park stale audit task %s without a valid recorded baseline", id)
	}
	metadata, err := snapshotTaskMetadata(task.Item.Dir, "decision.md", "log.md", "state.md")
	if err != nil {
		return fmt.Errorf("snapshot stale audit task %s: %w", id, err)
	}
	if err := MoveTaskDir(task.Root, task.Item, StateBlocked); err != nil {
		return fmt.Errorf("move stale audit task %s to blocked: %w", id, err)
	}
	blockedDir := filepath.Join(task.Root, StateBlocked, id)
	rollback := func(cause error) error {
		metadataErr := restoreTaskMetadata(blockedDir, metadata)
		current := task.Item
		current.State = StateBlocked
		current.Dir = blockedDir
		moveErr := renameTaskDir(task.Root, current, StateInProgress)
		return errors.Join(cause, metadataErr, moveErr)
	}
	if err := writeStaleAuditReopenDecision(blockedDir, id, task.Item.Title, baseline, metadata["decision.md"]); err != nil {
		return rollback(fmt.Errorf("write stale audit decision for task %s: %w", id, err))
	}
	if err := AppendTaskLogStrict(blockedDir, fmt.Sprintf(
		"host preflight parked this task because current HEAD no longer matches its audit-reopen authority; "+
			"an explicit unblock accepts other work that landed; if it refuses because this task's history was "+
			"rewritten, restore exact baseline %s and verify `git rev-parse HEAD` before unblocking again — "+
			"blocking and unblocking alone cannot repair Git history",
		baseline,
	)); err != nil {
		return rollback(fmt.Errorf("record stale audit park for task %s: %w", id, err))
	}
	if err := NormalizeTaskState(
		id,
		blockedDir,
		"blocked — stale audit authority",
		fmt.Sprintf("a person unblocks this task; if the unblock refuses because its history was rewritten, "+
			"preserve wanted work separately, restore exact baseline %s, verify `git rev-parse HEAD`, then unblock again", baseline),
		"the host stopped before provider launch because current HEAD no longer matches its audit authority",
		"blocking and unblocking alone cannot repair Git history; never add a Coop-Recovery receipt",
	); err != nil {
		return rollback(fmt.Errorf("refresh stale audit task %s: %w", id, err))
	}
	return nil
}

func writeStaleAuditReopenDecision(taskDir, id, title, baseline string, previous taskMetadataSnapshot) error {
	body := fmt.Sprintf(
		"# Decision: HEAD moved under reopened task %q\n\n"+
			"**Blocks:** this task (`%s`).\n\n"+
			"**The decision:** Current HEAD no longer matches the host authority captured before "+
			"this audit-rework attempt. co:op cannot safely infer which rejected history to discard.\n\n"+
			"**Options:**\n"+
			"- **A.** Accept other work: run `coop tasks unblock %s \"<answer>\"`. It moves the task's "+
			"audit record past other work that landed, or names what stopped it and changes nothing.\n"+
			"- **B.** Restore the audited baseline: preserve any wanted work separately, then restore "+
			"the exact pre-attempt baseline `%s` from reflog or backup; verify "+
			"`git rev-parse HEAD` prints `%s`.\n"+
			"- **C.** Stop for manual authority repair: use this when the exact baseline is unavailable; "+
			"do not manufacture a recovery receipt or merely cycle the task state.\n\n"+
			"**Recommendation:** A. Try it first. If it refuses because this task's history was rewritten, "+
			"choose B, verify the repository is back at the exact audited baseline, then run "+
			"`coop tasks unblock %s \"restored audited pre-attempt HEAD\"`. Blocking and "+
			"unblocking alone cannot repair Git history.\n\n"+
			"---\n\n"+
			"**Resolution:** <!-- HUMAN: record what you chose, then explicitly unblock -->\n",
		title, id, id, baseline, baseline, id,
	)
	if previous.exists && strings.TrimSpace(string(previous.body)) != "" {
		var quoted strings.Builder
		for _, line := range strings.Split(strings.TrimRight(string(previous.body), "\n"), "\n") {
			quoted.WriteString("> ")
			quoted.WriteString(line)
			quoted.WriteByte('\n')
		}
		body += "\n## Previous decision record\n\n" + quoted.String()
	}
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return AtomicWriteTaskFile(root, "decision.md", []byte(body))
}

type TaskAssignmentOutcome uint8

const (
	AssignmentDrained TaskAssignmentOutcome = iota
	AssignmentUnavailable
	assignmentReady
)

type TaskAssignment struct {
	Counts  TaskCounts
	Task    QueuedTask
	Lease   *TaskLease
	Outcome TaskAssignmentOutcome
	Busy    TaskLeaseSummary
}

// The lease owns the queue/id lock. Keep the actual directories open as well,
// so a removed directory cannot lend its inode number to a new assignment.
func readyAssignment(candidate QueuedTask, lease *TaskLease, counts TaskCounts, busy TaskLeaseSummary) (TaskAssignment, error) {
	queue, err := openQueueRoot(candidate.Root)
	if err != nil {
		return TaskAssignment{}, errors.Join(err, lease.Release())
	}
	task, err := openProjectedTask(queue, candidate.Item.State, candidate.Item.ID)
	if err != nil {
		return TaskAssignment{}, errors.Join(err, queue.Close(), lease.Release())
	}
	lease.assignedQueue, lease.assignedTask = queue, task
	return TaskAssignment{Counts: counts, Task: candidate, Lease: lease, Outcome: assignmentReady, Busy: busy}, nil
}

const maxLeaseRescans = 3

// skipOwnedCandidate reports whether id carries a durable human-claim record (TaskOwnerRecord) — if
// so, the loop must not adopt it, lease or no lease: `coop tasks claim` holds no flock, so an
// unheld lease proves nothing about whether a human still owns the work. Checked BEFORE
// TryTaskLease, not after, for two reasons: it avoids taking (and then having to release) a flock on
// work the loop was never going to adopt anyway, and `coop tasks claim` writes this record BEFORE it
// moves the task's folder (see claimTaskOwnerRecord), so the record protects an in-flight claim from
// the instant it starts — before a concurrent scan could even see the folder move. noted dedupes the
// human-facing notice per AssignLoopTaskExcept call, so a candidate seen again on an internal rescan
// (maxLeaseRescans) is skipped again silently rather than re-announced.
func skipOwnedCandidate(root, id string, noted map[string]bool) (bool, error) {
	rec, ok, err := ReadTaskClaim(root, id)
	if err != nil {
		// A claim nobody can read is still a claim: skip the task rather than stop the whole loop,
		// which a box could otherwise do on purpose by damaging the identity of a task it claimed.
		if !noted[id] {
			noted[id] = true
			var stale *staleClaimError
			if errors.As(err, &stale) {
				ui.Warn("%v — the loop will not adopt it", err)
			} else {
				ui.Warn("%s has an owner record co:op cannot read (%v) — the loop will not adopt it", id, err)
			}
		}
		return true, nil
	}
	if !ok {
		return false, nil
	}
	if !noted[id] {
		noted[id] = true
		if rec.Kind == TaskOwnerFork {
			ui.Note("%s is %s — the local loop will not adopt it", id, TaskOwnerLabel(rec))
		} else {
			ui.Note("%s is %s — the loop will not adopt it; release it first: coop tasks release %s",
				id, TaskOwnerLabel(rec), id)
		}
	}
	return true, nil
}

// beforeCandidateLease, when a test sets it, runs between a candidate's claim check and its lease:
// the window releaseClaimedLease closes.
var beforeCandidateLease func(QueuedTask)

// releaseClaimedLease re-reads a just-leased candidate's claim. The read before the lease is only a
// cheap filter: a box session claims under this same lease authority, so a claim that landed while
// the loop was choosing is visible once the loop holds the lease, and it wins — the loop lets go.
func releaseClaimedLease(candidate QueuedTask, lease *TaskLease, noted map[string]bool, busy *TaskLeaseSummary) (bool, error) {
	claimed, err := skipOwnedCandidate(candidate.Root, candidate.Item.ID, noted)
	if err != nil || !claimed {
		if err != nil {
			err = errors.Join(err, lease.Release())
		}
		return false, err
	}
	busy.Owned++
	return true, lease.Release()
}

// AssignLoopTaskExcept leaves this run's pending host approvals visible to
// dependency checks and progress counts, without retrying them in a loop.
func AssignLoopTaskExcept(hosts []string, owner TaskLeaseOwner, onlyID string, waiting map[string]bool) (TaskAssignment, error) {
	return selectLoopAssignment(hosts, owner, onlyID, waiting, false)
}

// ReacquireLoopTask pins a still active assignment. Never claim a todo
// with the same name if the user moved it during a pending review.
func ReacquireLoopTask(root, id string, owner TaskLeaseOwner) (TaskAssignment, error) {
	return selectLoopAssignment([]string{root}, owner, id, nil, true)
}

func selectLoopAssignment(hosts []string, owner TaskLeaseOwner, onlyID string, waiting map[string]bool, resumeOnly bool) (TaskAssignment, error) {
	noted := map[string]bool{} // spans every rescan attempt below, so an owned skip is reported once
	for attempt := 0; attempt < maxLeaseRescans; attempt++ {
		var counts TaskCounts
		var busy TaskLeaseSummary
		var inProgress, todo []QueuedTask
		index := queueIndex{}
		for _, root := range hosts {
			items, err := ReadOpenTaskTree(root)
			if err != nil {
				return TaskAssignment{}, err
			}
			for _, item := range items {
				index.add(item)
				switch item.State {
				case StateTodo:
					counts.Todo++
					if !resumeOnly && (onlyID == "" || item.ID == onlyID) {
						todo = append(todo, QueuedTask{Root: root, Item: item})
					}
				case StateInProgress:
					counts.Doing++
					if onlyID == "" || item.ID == onlyID {
						if waiting[filepath.Join(root, item.ID)] {
							busy.Host++
							continue
						}
						inProgress = append(inProgress, QueuedTask{Root: root, Item: item})
					}
				case StateBlocked:
					counts.Blocked++
				case StateDone:
					counts.Done++
				}
			}
		}

		claimOrder(todo, index)
		changed := false
		for _, candidate := range inProgress {
			if owned, err := skipOwnedCandidate(candidate.Root, candidate.Item.ID, noted); err != nil {
				return TaskAssignment{}, err
			} else if owned {
				busy.Owned++
				continue
			}
			if beforeCandidateLease != nil {
				beforeCandidateLease(candidate)
			}
			lease, observed, err := TryTaskLease(candidate.Root, candidate.Item, owner)
			if errors.Is(err, errLeaseCandidateGone) {
				changed = true
				break
			}
			if err != nil {
				return TaskAssignment{}, fmt.Errorf("lease task %s: %w", candidate.Item.ID, err)
			}
			if lease == nil {
				busy.add(observed)
				continue
			}
			if claimed, err := releaseClaimedLease(candidate, lease, noted, &busy); err != nil {
				return TaskAssignment{}, err
			} else if claimed {
				continue
			}
			current, ok, currentErr := CurrentTask(candidate.Root, candidate.Item.ID)
			if currentErr != nil {
				return TaskAssignment{}, errors.Join(currentErr, lease.Release())
			}
			if !ok || current.State != candidate.Item.State {
				if err := lease.Release(); err != nil {
					return TaskAssignment{}, err
				}
				changed = true
				break
			}
			candidate.Item = current
			if current.NeedsHost != "" {
				busy.Host++
				if err := lease.Release(); err != nil {
					return TaskAssignment{}, err
				}
				continue
			}
			return readyAssignment(candidate, lease, counts, busy)
		}
		if changed {
			continue
		}

		for _, candidate := range todo {
			if candidate.Item.NeedsHost == "" && index.waiting(candidate.Item) {
				// SettleTaskWaits releases a wait for a task, or hands one it can never meet to a
				// person. A not_before time passes by itself.
				busy.addWaiting(index, candidate.Item)
				continue
			}
			if owned, err := skipOwnedCandidate(candidate.Root, candidate.Item.ID, noted); err != nil {
				return TaskAssignment{}, err
			} else if owned {
				busy.Owned++
				continue
			}
			if beforeCandidateLease != nil {
				beforeCandidateLease(candidate)
			}
			lease, observed, err := TryTaskLease(candidate.Root, candidate.Item, owner)
			if errors.Is(err, errLeaseCandidateGone) {
				changed = true
				break
			}
			if err != nil {
				return TaskAssignment{}, fmt.Errorf("lease task %s: %w", candidate.Item.ID, err)
			}
			if lease == nil {
				busy.add(observed)
				continue
			}
			if claimed, err := releaseClaimedLease(candidate, lease, noted, &busy); err != nil {
				return TaskAssignment{}, err
			} else if claimed {
				continue
			}
			current, ok, currentErr := CurrentTask(candidate.Root, candidate.Item.ID)
			if currentErr != nil {
				return TaskAssignment{}, errors.Join(currentErr, lease.Release())
			}
			if !ok || current.State != candidate.Item.State {
				if err := lease.Release(); err != nil {
					return TaskAssignment{}, err
				}
				changed = true
				break
			}
			candidate.Item = current
			if current.NeedsHost != "" {
				busy.Host++
				if err := lease.Release(); err != nil {
					return TaskAssignment{}, err
				}
				continue
			}
			// The scan above skips the wait check for a task that needs the host. If the host cleared
			// needs_host since, its waits_on or not_before still holds it back.
			if index.waiting(current) {
				busy.addWaiting(index, current)
				if err := lease.Release(); err != nil {
					return TaskAssignment{}, err
				}
				continue
			}
			if err := MoveTaskDir(candidate.Root, candidate.Item, StateInProgress); err != nil {
				_ = lease.Release()
				if errors.Is(err, errTaskMoved) {
					changed = true
					break
				}
				return TaskAssignment{}, fmt.Errorf("claim task %s: %w", candidate.Item.ID, err)
			}
			candidate.Item.State = StateInProgress
			candidate.Item.Dir = filepath.Join(candidate.Root, StateInProgress, candidate.Item.ID)
			counts.Todo--
			counts.Doing++
			return readyAssignment(candidate, lease, counts, busy)
		}
		if changed {
			continue
		}
		// A scoped task that waits for another one is not workable now, as a parked one is not.
		if onlyID != "" && len(inProgress)+len(todo) == busy.Waiting+busy.Host {
			return TaskAssignment{Counts: counts, Outcome: AssignmentDrained, Busy: busy}, nil
		}
		if counts.Todo+counts.Doing == 0 {
			return TaskAssignment{Counts: counts, Outcome: AssignmentDrained}, nil
		}
		// When every task left is a todo task that waits, nobody holds any of them, and at least one
		// waits only for its not_before time, the waits all end by themselves: nothing is left for
		// this run and nothing belongs to another controller. That is a drained queue, so the run
		// goes on to its final review instead of stopping as it does on foreign-held work. Busy
		// says when the next task can start.
		if busy.Host > 0 && busy.Host+busy.Waiting == counts.Todo+counts.Doing &&
			busy.Busy+busy.Stalled+busy.Owned == 0 {
			return TaskAssignment{Counts: counts, Outcome: AssignmentDrained, Busy: busy}, nil
		}
		if busy.NotYet > 0 && busy.Waiting == counts.Todo+counts.Doing {
			return TaskAssignment{Counts: counts, Outcome: AssignmentDrained, Busy: busy}, nil
		}
		return TaskAssignment{Counts: counts, Outcome: AssignmentUnavailable, Busy: busy}, nil
	}
	return TaskAssignment{}, fmt.Errorf("task queue kept changing while leasing — retry the loop")
}

// UnblockResolved is the loop's built-in preflight, run host-side (no box, no model): every
// ordinary blocked task whose decision.md now carries a filled-in Resolution — the same bar
// `coop tasks unblock` applies (decisionResolved) — moves back to 00_todo/ with a log note.
// Audit-reopened tasks require an explicit host `coop tasks unblock`, and tasks their own attempt
// committed before blocking them an answer given to it: provider-writable prose can never invoke
// the host-authority rebase path or grant re-close authority.
// A task with no decision.md or an unanswered one stays parked. An unreadable decision or queue
// stops the pass before it can be mistaken for an unanswered/empty state; move failures still
// warn and skip the affected task.
// Returns the unblocked ids in ReadTaskTree order.
func UnblockResolved(hosts []string) ([]string, error) {
	var ids []string
	for _, host := range hosts {
		items, err := ReadOpenTaskTree(host)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			if t.State != StateBlocked || !t.HasDecision {
				continue
			}
			resolved, err := decisionResolved(filepath.Join(t.Dir, "decision.md"))
			if err != nil {
				return nil, err
			}
			if !resolved {
				continue
			}
			if _, err := unblockOrdinaryTask(host, t, ClaimActor{}, 0, ""); err != nil {
				ui.Warn("pre-flight: could not unblock %s: %v", t.ID, err)
				continue
			}
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

// ReleaseGoneOwners is the pre-flight tidy for process-bound claims: a human claim whose owning
// process is provably gone (a dead pid, or a reused pid with a different start token) is released
// so the loop can resume the task from its state.md. A claim with no process identity — a person
// at a keyboard — is never touched, and an identity that cannot be inspected counts as alive.
// Work of the ended session that co:op can still publish or close keeps the claim, as in
// ReleaseEndedClaims: the loop would do the same task a second time.
// Returns the released ids in ReadTaskTree order.
func ReleaseGoneOwners(ctx context.Context, repo string, hosts []string) ([]string, error) {
	var ids []string
	var saved []box.SavedWork
	looked := false
	for _, host := range hosts {
		items, err := ReadOpenTaskTree(host)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			if t.State != StateInProgress {
				continue
			}
			// A claim on an earlier folder of the task reads as the claim, as releaseGoneOwner reads it.
			record, owned, _, err := claimOf(readTaskOwnerRecordOf(host, t))
			if err != nil {
				ui.Warn("pre-flight: could not read the owner of %s: %v — claim left in place", t.ID, err)
				continue
			}
			if !owned {
				if err := dropReleasedClaim(host, t.ID); err != nil {
					ui.Warn("pre-flight: could not forget the ended claim on %s: %v", t.ID, err)
				}
				continue
			}
			if record.Kind != TaskOwnerHuman || record.ActorPID == 0 || ownerProcessLive(record) {
				continue
			}
			if !looked {
				if saved, err = box.SavedWorks(ctx, repo); err != nil {
					ui.Warn("pre-flight: could not read the saved work of ended sessions: %v — their claims left in place", err)
					return ids, nil
				}
				looked = true
			}
			if savedWorkNames(saved, host, t.ID) {
				continue
			}
			released, err := releaseGoneOwner(host, t.ID, record)
			if err != nil {
				ui.Warn("pre-flight: could not release %s: %v", t.ID, err)
				continue
			}
			if !released {
				continue
			}
			appendTaskLog(t.Dir, fmt.Sprintf("preflight: released the claim — %s", TaskOwnerLabel(record)))
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

// releaseGoneOwner removes one process-bound human claim under the owner lock, re-reading the
// record and re-inspecting the process there so a claim replaced or revived in between survives.
func releaseGoneOwner(root, id string, expected TaskOwnerRecord) (bool, error) {
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	record, ok, err := lock.Read()
	if err != nil || !ok {
		return false, err
	}
	if record.Kind != TaskOwnerHuman || record.ActorPID != expected.ActorPID ||
		record.ActorStart != expected.ActorStart || ownerProcessLive(record) {
		return false, nil
	}
	return true, removeTaskOwnerRecordFile(root, id)
}

// AppendTaskLogStrict appends one host note to a task's log.md as a bullet line. A new note's opening
// words belong in coopLogNotes, so a log holding only Coop's notes still reads as having no entry.
func AppendTaskLogStrict(taskDir, note string) error {
	return appendTaskLogChunk(taskDir, taskLogNote(note))
}

// appendTaskLogNoteIn is AppendTaskLogStrict for a task folder already open as root.
func appendTaskLogNoteIn(root *os.Root, note string) error {
	return appendTaskLogChunkIn(root, taskLogNote(note))
}

func taskLogNote(note string) string { return "\n- " + note + "\n" }

// AppendTaskLogEntry appends an agent-authored entry (a heading, bullets, prose — any lines) to a
// task's log.md, separated from what precedes it by a blank line. The in-box task channel uses it
// so a box appends under the same single-link, size-bounded discipline as a host note.
func AppendTaskLogEntry(taskDir, entry string) error {
	return appendTaskLogChunk(taskDir, "\n"+strings.TrimRight(entry, "\n")+"\n")
}

func appendTaskLogChunk(taskDir, line string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return appendTaskLogChunkIn(root, line)
}

// appendTaskLogChunkIn is appendTaskLogChunk for a task folder already open as folder. Another
// writer may replace log.md by rename meanwhile: a fork's accepted copy, a rolled-back move, an
// agent's editor. A log replaced before the line is written is looked up again
// (forkspace.ReadSettled) and the line goes to the file the name has now; an attempt that met the
// change wrote nothing. A writer that read the log before this line and renames its copy into
// place afterwards still drops the line: the writers of a task's files share no lock.
func appendTaskLogChunkIn(folder forkspace.RecordFolder, line string) error {
	_, err := forkspace.ReadSettled(`task metadata file "log.md"`, func() ([]byte, error) {
		return nil, appendTaskLogChunkOnce(folder, line)
	})
	return err
}

func appendTaskLogChunkOnce(folder forkspace.RecordFolder, line string) error {
	before, statErr := folder.Lstat("log.md")
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if statErr == nil {
		if forkspace.NoLinkLeft(before) {
			return forkspace.ErrRecordChanged
		}
		if err := validateTaskMetadataFile("log.md", before); err != nil {
			return err
		}
	}
	f, after, err := openTaskLogForAppend(folder, before)
	if err != nil {
		return err
	}
	if after.Size()+int64(len(line)) > taskMetadataFileLimit {
		_ = f.Close()
		return fmt.Errorf("task metadata file %q exceeds %d bytes", "log.md", taskMetadataFileLimit)
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// openTaskLogForAppend pins the checked regular file without waiting if its
// directory entry was replaced by a FIFO between inspection and open.
func openTaskLogForAppend(folder forkspace.RecordFolder, before os.FileInfo) (*os.File, os.FileInfo, error) {
	f, err := folder.OpenFile("log.md", os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, nil, err
	}
	after, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	// Replaced between the lookup and the open, or between the open and this second status.
	if before != nil && !os.SameFile(before, after) || forkspace.NoLinkLeft(after) {
		_ = f.Close()
		return nil, nil, forkspace.ErrRecordChanged
	}
	if err := validateTaskMetadataFile("log.md", after); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, after, nil
}

// appendTaskLog appends a one-line note to a task folder's log.md, best-effort.
func appendTaskLog(taskDir, note string) {
	_ = AppendTaskLogStrict(taskDir, note)
}

// ReceivedAdvance checks that every new parent comes from exactly one
// host close whose receipt was verified against this head by the window.
func ReceivedAdvance(repo, before, head string, received []string) bool {
	if len(received) == 0 || !validAuditReopenHead(head) {
		return false
	}
	history, err := rawAuditHistoryUntil(repo, head, min(len(received), auditReopenHistoryLimit), func(c rawAuditCommit) bool { return c.parent == before })
	if err != nil || len(history) == 0 || history[0].parent != before {
		return false
	}
	seen := map[string]bool{}
	for _, commit := range history {
		if commit.taskBindingInvalid || len(commit.taskValues) != 1 {
			return false
		}
		id := commit.taskValues[0]
		if _, found := slices.BinarySearch(received, id); !found || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
