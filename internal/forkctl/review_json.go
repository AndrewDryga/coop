package forkctl

import (
	"encoding/json"
	"fmt"
	"github.com/AndrewDryga/coop/internal/tasks"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// reviewJSON is coop fork review --json: what the review prints, as values, so a tool reads a fork
// without parsing the dossier. version changes only when a field changes meaning or goes away.
type reviewJSON struct {
	Version    int                `json:"version"`
	Fork       string             `json:"fork"`
	Into       string             `json:"into"`
	Isolated   bool               `json:"isolated"`
	Commits    []reviewJSONCommit `json:"commits"`
	Insertions int                `json:"insertions"`
	Deletions  int                `json:"deletions"`
	Files      []reviewJSONFile   `json:"files"`
	Notes      []reviewJSONNote   `json:"notes,omitempty"`
	// Reviewed is the round that last passed review; absent when the fork has none.
	Reviewed *reviewJSONReviewed `json:"reviewed,omitempty"`
	// Tasks is each done task of the reviewed work, with its folder in the fork's copy of the queue.
	Tasks       []reviewJSONTask    `json:"tasks,omitempty"`
	Attention   reviewJSONAttention `json:"attention"`
	Uncommitted bool                `json:"uncommitted"`
	// UncommittedFiles is that work as git status lists it, up to uncommittedFilesMax entries.
	UncommittedFiles     []reviewJSONUncommitted `json:"uncommitted_files"`
	UncommittedTruncated bool                    `json:"uncommitted_truncated,omitempty"`
	Cost                 float64                 `json:"reported_cost_usd,omitempty"`
	Checks               reviewJSONChecks        `json:"checks"`
	// SparseCheckout is there when the project has one, or had another selection when the fork was
	// reviewed before.
	SparseCheckout *reviewJSONSparse `json:"sparse_checkout,omitempty"`
	// Diff is the unified diff the review shows; --stat leaves it out.
	Diff *string `json:"diff,omitempty"`
}

// reviewJSONUncommitted is one line of git status --porcelain: its two status letters with the
// blanks removed ("M", "A", "??", "MM"…) and the path as git wrote it.
type reviewJSONUncommitted struct {
	Status string `json:"status"`
	Path   string `json:"path"`
}

// reviewJSONSparse is the project's own sparse checkout, which a merge keeps to.
type reviewJSONSparse struct {
	Active bool `json:"active"`
	// Digest names this selection: coop fork merge --sparse-checkout <digest> merges with it and no other.
	Digest string `json:"digest"`
	// Changed is set when it is not the selection reviewed before. A merge without the digest stops.
	Changed bool `json:"changed"`
	// LeftOut are files of the fork's change that a merge keeps out of the project's folder, up to
	// leftOutMax of LeftOutCount.
	LeftOut      []string `json:"left_out"`
	LeftOutCount int      `json:"left_out_count"`
}

const leftOutMax = 200

func (r sparseReview) json() *reviewJSONSparse {
	if !r.now.Active() && !r.changed {
		return nil
	}
	return &reviewJSONSparse{Active: r.now.Active(), Digest: sparseDigest(r.now), Changed: r.changed,
		LeftOut: append([]string{}, r.leftOut[:min(len(r.leftOut), leftOutMax)]...), LeftOutCount: len(r.leftOut)}
}

// uncommittedFilesMax bounds the list: a fork that left a build folder untracked has thousands.
const uncommittedFilesMax = 200

type reviewJSONCommit struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
}

type reviewJSONFile struct {
	Status string `json:"status"` // A, M, D, R, C or T, as git --name-status gives it
	Path   string `json:"path"`
	// Group is where the review files it: config (instructions and build settings), code, tests
	// or docs.
	Group string `json:"group"`
	// The counts are absent for a binary file.
	Insertions *int `json:"insertions,omitempty"`
	Deletions  *int `json:"deletions,omitempty"`
}

type reviewJSONTask struct {
	TaskID    string   `json:"task_id"`
	Title     string   `json:"title"`
	Dir       string   `json:"dir"` // absolute
	Completed []string `json:"completed,omitempty"`
	// Screenshots and Artifacts are relative to Dir/screenshots and Dir/artifacts.
	Screenshots []string `json:"screenshots,omitempty"`
	Artifacts   []string `json:"artifacts,omitempty"`
}

// Only the finished checklist belongs in a public summary. A task's log and
// handoff can contain private paths, command output and instructions.
func reviewedTask(task tasks.ForkReviewedTask) reviewJSONTask {
	item := task.Item
	out := reviewJSONTask{TaskID: item.ID, Title: task.Title, Dir: item.Dir,
		Screenshots: tasks.TaskScreenshots(item.Dir), Artifacts: tasks.TaskArtifacts(item.Dir)}
	for i, done := range item.Subtasks {
		if done && i < len(item.SubtaskLabels) && strings.TrimSpace(item.SubtaskLabels[i]) != "" {
			out.Completed = append(out.Completed, item.SubtaskLabels[i])
		}
	}
	return out
}

type reviewJSONNote struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
	Notes  string `json:"notes"` // the agent wrote these
	// BeforeRebase is set when the task's record is what a round before the rebase reviewed, and
	// WrittenForRound is then the earliest round it is unchanged since.
	BeforeRebase    bool   `json:"before_rebase,omitempty"`
	WrittenForRound uint64 `json:"written_for_round,omitempty"`
}

type reviewJSONReviewed struct {
	Round  uint64 `json:"round"`
	Commit string `json:"commit"`
	// ForkCommit is the fork's commit when it is not Commit: that one is not reviewed.
	ForkCommit string `json:"unreviewed_fork_commit,omitempty"`
	// Rebase is the latest rebase among the round and the rounds before it: set when the round, or one
	// it builds on, is the round before it rebased onto the branch.
	Rebase *reviewJSONRebase `json:"rebase,omitempty"`
}

type reviewJSONRebase struct {
	// Round is the round the rebase made and Commit that round's commit: the reviewed round and
	// commit, or an earlier round's when later rounds added commits on top.
	Round     uint64 `json:"round"`
	Commit    string `json:"commit"`
	FromRound uint64 `json:"from_round"`
	Onto      string `json:"onto"`
	Branch    string `json:"branch"`
	// Checks is what the agent reported checking on Commit's files, "" for none.
	Checks string `json:"reported_checks"`
}

// reviewJSONAttention is what the review asks a person to look at before merging.
type reviewJSONAttention struct {
	LocalTruncated bool `json:"local_truncated,omitempty"`
	// Local files can run when using the fork, outside the committed diff.
	Local []reviewJSONFinding `json:"local,omitempty"`
	// MergeBlocked are findings of the project's merge policy: coop fork merge refuses the change.
	MergeBlocked []string `json:"merge_blocked,omitempty"`
	// Review are files a person should read before running commands that use them.
	Review []reviewJSONFinding `json:"review,omitempty"`
}

// reviewJSONFinding is one changed file that runs on this computer. Reason is a sentence saying
// when; When is the short fixed name of what runs it ("Git hook", "make", "npm scripts").
type reviewJSONFinding struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	When   string `json:"when"`
}

// reviewJSONChecks is the project's checks for this review. State is one of not_run (--gate was
// not given), not_configured, passed, failed, changed_files (they passed and changed files they
// should only read) or conflict (the fork does not rebase onto the branch, so they did not run; an
// isolated fork's review rebases a private copy even without --gate, so it can say so then too).
// ConflictFiles is the paths that rebase stopped on.
type reviewJSONChecks struct {
	Configured    bool     `json:"configured"`
	State         string   `json:"state"`
	ChangedFiles  []string `json:"changed_files,omitempty"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	// List is each check as coop resolves them (COOP_GATE, else gate: in project.yaml), in run
	// order, with how it ended and what it printed when it ran. A long output keeps its end.
	List []checkJSON `json:"list"`
}

func (o forkReviewGateOutcome) jsonState() string {
	switch o {
	case forkReviewGateNone:
		return "not_configured"
	case forkReviewGateGreen:
		return "passed"
	case forkReviewGateRed:
		return "failed"
	case forkReviewGateConflict:
		return "conflict"
	case forkReviewGateChanged:
		return "changed_files"
	}
	return "not_run"
}

func dossierGroup(title string) string {
	switch title {
	case dossierConfig:
		return "config"
	case dossierTests:
		return "tests"
	case dossierDocs:
		return "docs"
	}
	return "code"
}

// gateTail keeps the end of what the checks print, up to max bytes, and copies everything to
// a person's terminal as it arrives, so a --json review still shows its progress on stderr.
type gateTail struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
	echo      io.Writer
}

func newGateTail(max int, echo io.Writer) *gateTail { return &gateTail{max: max, echo: echo} }

func (t *gateTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.echo != nil {
		_, _ = t.echo.Write(p)
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	return len(p), nil
}

func (t *gateTail) text() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf), t.truncated
}

// gateOutputMax is how much of each check's output a --json review keeps: the end, where a
// failure is.
const gateOutputMax = 256 << 10

// reviewJSONOut is what printReviewJSON needs beside the brief.
type reviewJSONOut struct {
	isolated bool
	local    localReview
	cost     float64
	diffRepo string // where to read the diff, "" with --stat
	ref      string
	sparse   sparseReview
}

func printReviewJSON(b forkBrief, out reviewJSONOut) error {
	doc := reviewJSON{
		Version: 2, Fork: b.name, Into: b.into, Isolated: out.isolated,
		Commits: []reviewJSONCommit{}, Insertions: b.ins, Deletions: b.del, Files: []reviewJSONFile{},
		Uncommitted: len(out.local.files) > 0, Cost: out.cost,
		Checks: reviewJSONChecks{Configured: b.gate.configured, State: b.gate.outcome.jsonState(), ChangedFiles: b.gate.changed,
			ConflictFiles: b.gate.conflictFiles,
			List:          checksJSON(b.gate.checks, b.gate.results)},
	}
	doc.UncommittedFiles, doc.UncommittedTruncated = out.local.files, out.local.truncated
	doc.SparseCheckout = out.sparse.json()
	doc.Attention.LocalTruncated = out.local.incomplete
	for _, f := range out.local.runs {
		doc.Attention.Local = append(doc.Attention.Local, reviewJSONFinding{Path: f.Path, Reason: f.Reason, When: f.When})
	}
	for _, commit := range b.commits {
		doc.Commits = append(doc.Commits, reviewJSONCommit{ID: commit.id, Subject: commit.subject})
	}
	for _, section := range b.sections {
		for _, f := range section.files {
			file := reviewJSONFile{Status: f.status, Path: f.path, Group: dossierGroup(section.title)}
			if f.adds >= 0 {
				adds, dels := f.adds, f.dels
				file.Insertions, file.Deletions = &adds, &dels
			}
			doc.Files = append(doc.Files, file)
		}
	}
	for _, task := range b.tasks {
		doc.Tasks = append(doc.Tasks, reviewedTask(task))
	}
	for _, note := range b.notes {
		doc.Notes = append(doc.Notes, reviewJSONNote{TaskID: note.ID, Title: note.Title, Notes: note.Notes, BeforeRebase: b.notesBeforeRebase(note) != 0, WrittenForRound: b.notesBeforeRebase(note)})
	}
	if round := b.round; round != nil {
		doc.Reviewed = &reviewJSONReviewed{Round: round.Round, Commit: round.Head, ForkCommit: b.unreviewed}
		if rebase := round.Rebase; rebase != nil {
			doc.Reviewed.Rebase = &reviewJSONRebase{Round: rebase.Round, Commit: rebase.Head, FromRound: rebase.FromRound, Onto: rebase.Onto, Branch: rebase.Branch, Checks: rebase.Checks}
		}
	}
	doc.Attention.MergeBlocked = b.blocked
	for _, f := range b.review {
		doc.Attention.Review = append(doc.Attention.Review, reviewJSONFinding{Path: f.path, Reason: f.reason, When: f.when})
	}
	if out.diffRepo != "" {
		diff, err := forkspace.GitOutput(out.diffRepo, reviewDiffArgs(forkDiffRange(out.diffRepo, out.ref))...)
		if err != nil {
			return fmt.Errorf("read the fork's diff: %w", err)
		}
		doc.Diff = &diff
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, strings.TrimRight(string(body), "\n"))
	return err
}

// reviewDiffArgs is the git command for the diff in the review JSON. Its readers parse the text,
// so the settings of the fork's repository that change a patch's shape are pinned: the a/ and b/
// prefixes (diff.noprefix, diff.mnemonicPrefix), the space on an empty context line
// (diff.suppressBlankEmpty) and signature output (log.showSignature).
func reviewDiffArgs(revRange string) []string {
	return []string{
		"-c", "diff.suppressBlankEmpty=false",
		"-c", "log.showSignature=false",
		"diff", "--no-ext-diff", "--no-textconv", "--full-index", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", revRange,
	}
}
