package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

const projectSnapshotVersion = 1

type ProjectQueueSnapshot struct {
	Root   string     `json:"root"`
	Label  string     `json:"label"`
	ID     string     `json:"queue_id,omitempty"`
	Counts TaskCounts `json:"counts"`
	// Error is why the queue could not be read; its Counts are then zero, not empty.
	Error string `json:"error,omitempty"`
	// Forks names, sorted, the forks whose assignments bring in a queue that is not among the roots
	// the snapshot was asked to read: a fork started with its own tasks folder. A queue that is
	// among them has none, whichever forks work it, so a reader names it by its folder and this
	// queue by its forks.
	Forks []string `json:"forks,omitempty"`
}

// QueueError reports every queue the snapshot could not read. Zero counts from an unreadable
// queue are unknown work, never a drained queue, so watchers fail instead of settling on them.
func (s ProjectSnapshot) QueueError() error {
	var errs []error
	for _, queue := range s.Queues {
		if queue.Error != "" {
			errs = append(errs, fmt.Errorf("queue %s is unreadable: %s", queue.Root, queue.Error))
		}
	}
	return errors.Join(errs...)
}

type ProjectTaskSnapshot struct {
	Queue        string                           `json:"queue"`
	QueueLabel   string                           `json:"queue_label"`
	QueueID      string                           `json:"queue_id,omitempty"`
	ID           string                           `json:"id"`
	Title        string                           `json:"title"`
	State        string                           `json:"state"`
	Path         string                           `json:"path"`
	Task         *TaskInstance                    `json:"task,omitempty"`
	Owner        string                           `json:"owner,omitempty"`
	Lease        string                           `json:"lease,omitempty"`
	Loop         *ProjectTaskLoop                 `json:"loop,omitempty"` // a task in progress that nothing holds
	Fork         *forkspace.Identity              `json:"fork,omitempty"`
	AssignmentID string                           `json:"assignment_id,omitempty"`
	Phase        ForkAssignmentPhase              `json:"phase,omitempty"`
	Executions   []forkspace.ExecutionObservation `json:"executions,omitempty"`
	// WaitsOn and NotBefore are the task's waits as its task.md writes them (wait.go), met or not:
	// the reader compares them with the other tasks and with generated_at.
	WaitsOn   string    `json:"waits_on,omitempty"`
	NeedsHost string    `json:"needs_host,omitempty"`
	NotBefore time.Time `json:"not_before,omitzero"`
	// Screenshots are the pictures in the task's screenshots/ folder, as "<what>/before.png" and
	// "<what>/v1.png" for a view's folder, so a tool need not read the folder itself.
	Screenshots []string `json:"screenshots,omitempty"`
	// Priority is "high" or "low" as task.md writes it, and "" for a normal task.
	Priority string `json:"priority"`
	// Rank is a todo task's place among its queue's tasks of its priority (coop tasks edit
	// --before), lowest first; 0 for none, which comes after every ranked task.
	Rank      int            `json:"rank,omitempty"`
	Labels    []string       `json:"labels"`
	Subtasks  []TaskSubtask  `json:"subtasks"`
	UpdatedAt time.Time      `json:"updated_at"`          // Item.Updated
	Decisions []TaskDecision `json:"decisions,omitempty"` // a blocked task's questions, in decision.md's order
	// BlockedPeriods are the times the task waited in blocked for a person, oldest first, as its
	// log.md notes them (blocked_periods.go).
	BlockedPeriods []BlockedPeriod `json:"blocked_periods,omitempty"`
	StatePeriods   []StatePeriod   `json:"state_periods,omitempty"`
	// Standing is where coop tasks puts a task that is not done, and why.
	Standing *TaskStanding `json:"standing,omitempty"`
	// ClosingCommits are a done task's commits with its Coop-Task trailer, newest first. coop
	// status fills them; coop tasks watch leaves them out.
	ClosingCommits []ClosingCommit `json:"closing_commits,omitempty"`
	Item           Item            `json:"-"`
	ownerRecord    *TaskOwnerRecord
}

// TaskSubtask is one checkbox of a task's subtask list.
type TaskSubtask struct {
	Done bool   `json:"done"`
	Text string `json:"text"`
}

// ClosingCommit is one commit that names a task in its Coop-Task trailer, with the lines it added
// and removed.
type ClosingCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// TaskDecision is one question a task's decision.md asks, and the person's answer to it. Options are
// the bullets under its Options label, each as one line of plain text that starts with its letter
// ("A. Local disk: …") when the file letters it. Recommended is the letter the recommendation starts
// with when an option carries that letter, and "" otherwise, as in a decision somebody wrote by hand
// without letters: a reader offers that option as the recommended answer without reading the prose.
type TaskDecision struct {
	Question       string       `json:"question"`
	Why            string       `json:"why"`
	Options        []string     `json:"options"`
	Recommendation string       `json:"recommendation"`
	Recommended    string       `json:"recommended"`
	Answered       bool         `json:"answered"`
	Answer         string       `json:"answer"`
	AnswerSource   AnswerSource `json:"answer_source,omitempty"`
	QuestionKey    string       `json:"question_key,omitempty"`
}

// ProjectBacklogItem is one idea in a queue's backlog drawer.
type ProjectBacklogItem struct {
	Queue     string    `json:"queue"`
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Labels    []string  `json:"labels"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ReadProjectBacklog lists the backlog of each queue root, in root order. A drawer that cannot be
// read is named in problems; the others still count.
func ReadProjectBacklog(roots []string) (items []ProjectBacklogItem, problems []string) {
	items = []ProjectBacklogItem{}
	for _, root := range roots {
		ideas, err := ReadBacklog(root)
		if err != nil {
			problems = append(problems, "backlog "+root+": "+err.Error())
			continue
		}
		for _, idea := range ideas {
			items = append(items, ProjectBacklogItem{Queue: root, ID: idea.ID, Title: idea.Title, Labels: nonNil(idea.Labels), UpdatedAt: idea.Updated.UTC()})
		}
	}
	return items, problems
}

// taskPriority is the priority a reader needs to tell apart: high, low, or "" for normal and for
// a value coop does not know, which the loop treats as normal (priorityRank).
func taskPriority(item Item) string {
	switch item.Priority {
	case "high", "low":
		return item.Priority
	}
	return ""
}

func taskSubtasks(item Item) []TaskSubtask {
	subtasks := make([]TaskSubtask, len(item.Subtasks))
	for i, done := range item.Subtasks {
		subtasks[i].Done = done
		if i < len(item.SubtaskLabels) {
			subtasks[i].Text = item.SubtaskLabels[i]
		}
	}
	return subtasks
}

// taskDecisions reads a blocked task's decision.md (parseDecisions): each question with why the task
// is blocked, its options, the recommendation and the answer. The texts are agent-authored, so they
// are sanitized like a title. nil when the task is not blocked or has no readable decision.
func taskDecisions(root string, item Item) []TaskDecision {
	if item.State != StateBlocked || !item.HasDecision {
		return nil
	}
	sourced, _, err := SourcedTaskDecisions(root, item.ID, item.Dir)
	if err != nil {
		// A registry error must not hide open questions or attribute an answer.
		plain, readErr := readDecisionSections(filepath.Join(item.Dir, "decision.md"))
		if readErr != nil {
			return nil
		}
		for _, d := range plain {
			d.QuestionKey = d.snapshotKey
			sourced = append(sourced, SourcedDecision{TaskDecision: d.TaskDecision})
		}
	}
	var decisions []TaskDecision
	for _, entry := range sourced {
		d := entry.TaskDecision
		d.AnswerSource = entry.Source
		d.Question, d.Why, d.Recommendation = sanitizeCell(d.Question), sanitizeCell(d.Why), sanitizeCell(d.Recommendation)
		lines := strings.Split(d.Answer, "\n")
		for i := range lines {
			lines[i] = sanitizeCell(lines[i])
		}
		d.Answer = strings.Join(lines, "\n")
		options := make([]string, len(d.Options))
		for j, option := range d.Options {
			options[j] = sanitizeCell(option)
		}
		d.Options = options
		decisions = append(decisions, d)
	}
	return decisions
}

// taskScreenshots lists the pictures in a task's screenshots/ folder: the files directly in it by
// name, and the files of each folder in it as "<folder>/<name>", where a folder holds one view's
// before.png and numbered versions. A task without the folder has none. Only regular files and
// real folders count: a link could name anything on the host.
func taskScreenshots(dir string) []string {
	root := filepath.Join(dir, "screenshots")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries { // os.ReadDir sorts by name
		if entry.Type().IsRegular() && isPicture(entry.Name()) {
			names = append(names, entry.Name())
			continue
		}
		if !entry.IsDir() {
			continue
		}
		inner, err := os.ReadDir(filepath.Join(root, entry.Name()))
		if err != nil {
			continue
		}
		for _, file := range inner {
			if file.Type().IsRegular() && isPicture(file.Name()) {
				names = append(names, entry.Name()+"/"+file.Name())
			}
		}
	}
	return names
}

// taskScreenshotsOf is taskScreenshots for a task just read, skipping the look into a kept done
// task's folder that is known to hold no screenshots.
func taskScreenshotsOf(item Item) []string {
	if item.noScreenshots {
		return nil
	}
	return taskScreenshots(item.Dir)
}

func isPicture(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

type ProjectForkSnapshot struct {
	Name             string                           `json:"name"`
	Identity         *forkspace.Identity              `json:"identity,omitempty"`
	WorkspaceValid   bool                             `json:"workspace_valid"`
	DetachedRunning  bool                             `json:"detached_running"`
	DetachedSystem   string                           `json:"detached_system,omitempty"` // set only for a loop another OS started
	CleanupPending   bool                             `json:"cleanup_pending"`
	Assignments      int                              `json:"assignments"`
	Candidate        bool                             `json:"candidate"`
	CandidateUnknown bool                             `json:"-"`
	CandidatePhase   string                           `json:"candidate_phase,omitempty"`
	CandidateRound   uint64                           `json:"candidate_round,omitempty"`
	PendingLand      bool                             `json:"pending_land"`
	Reservation      *forkspace.WorkspaceReservation  `json:"reservation,omitempty"`
	Executions       []forkspace.ExecutionObservation `json:"executions,omitempty"`
	ActiveExecutions int                              `json:"active_executions"`
	// LoopError is the failure this generation's loop recorded when it ended (forkctl.NoteForkLoopExit),
	// as coop fork ls shows it, while nothing runs the fork's loop: a running loop's is stale.
	LoopError string `json:"loop_error,omitempty"`

	// For the board's merge row, not the JSON contract: when the candidate was published and how
	// many tasks it carries, and when its merge started.
	candidateAt    time.Time
	candidateTasks int
	landingAt      time.Time
}

type ProjectSnapshot struct {
	Version     int                              `json:"version"`
	Repository  string                           `json:"repository"`
	GeneratedAt time.Time                        `json:"generated_at"`
	Queues      []ProjectQueueSnapshot           `json:"queues"`
	Tasks       []ProjectTaskSnapshot            `json:"tasks"`
	Executions  []forkspace.ExecutionObservation `json:"executions"`
	Forks       []ProjectForkSnapshot            `json:"forks"`
	Problems    []string                         `json:"problems,omitempty"`
	// PendingReviews are the tasks whose final review no loop has settled yet. A running loop's own
	// are among them, which coop tasks leaves out.
	PendingReviews []PendingReview `json:"pending_reviews,omitempty"`
}

func appendSnapshotProblem(snapshot *ProjectSnapshot, scope string, err error) {
	if err != nil {
		snapshot.Problems = append(snapshot.Problems, scope+": "+err.Error())
	}
}

func queueSnapshotLabel(repo, root string) string {
	label, err := filepath.Rel(repo, root)
	if err != nil || label == "." || label == ".." || strings.HasPrefix(label, ".."+string(filepath.Separator)) {
		return root
	}
	return label
}

// ReadProjectSnapshot is the one read model for the canonical queue and every host-observed
// sandbox. It never reads a fork's copied task tree: one assigned task is projected for execution,
// while canonical folders and host-side records remain the lifecycle authority.
//
// A queue is read one state folder after another, with no lock against the loop that moves a task
// between them. A task that moves during the read is then seen in no state or in two, and the box
// working on it matches no task. Such a read is taken once more, and the second one is the answer:
// a real mismatch is still there, and the move is over.
func ReadProjectSnapshot(repo string, roots []string) ProjectSnapshot {
	snapshot, unmatched := readProjectSnapshot(repo, roots, snapshotQueueRead)
	if unmatched {
		snapshot, _ = readProjectSnapshot(repo, roots, snapshotQueueRead)
	}
	return snapshot
}

// LargeArchive is only a scheduling hint. A missing or unreadable folder
// takes the ordinary full read, which reports any errors.
func LargeArchive(root string) bool {
	const threshold = 128
	return archiveHolds(root, threshold)
}

// HasArchive is the same kind of hint: whether the queue at root has anything in its done folder.
func HasArchive(root string) bool { return archiveHolds(root, 1) }

// archiveHolds reports whether the done folder at root lists at least n names.
func archiveHolds(root string, n int) bool {
	queue, err := openQueueRoot(root)
	if err != nil {
		return false
	}
	defer queue.Close()
	done, err := openRealSubroot(queue, StateDone)
	if err != nil {
		return false
	}
	defer done.Close()
	dir, err := done.Open(".")
	if err != nil {
		return false
	}
	defer dir.Close()
	names, _ := dir.Readdirnames(n)
	return len(names) == n
}

// ReadActiveProjectSnapshot is for display while a full read is in flight.
// Keep completed IDs (including duplicates) for counts, dependencies and
// ambiguous names, without reading their histories or loading their cards.
func ReadActiveProjectSnapshot(repo string, roots []string) (ProjectSnapshot, []string) {
	var ids []string
	counts := map[string]int{}
	snapshot, unmatched := readProjectSnapshot(repo, roots, func(root string) ([]Item, error) {
		items, err := readTree(root, TaskStates, []string{StateDone}, true)
		active := items[:0]
		for _, item := range items {
			if item.State == StateDone {
				counts[root]++
				ids = append(ids, item.ID)
			} else {
				active = append(active, item)
			}
		}
		return active, err
	})
	if unmatched || len(snapshot.Problems) != 0 || len(ids) == 0 {
		return ProjectSnapshot{}, nil
	}
	for i, q := range snapshot.Queues {
		snapshot.Queues[i].Counts.Done = counts[q.Root]
	}
	snapshot.FillStandings()
	return snapshot, ids
}

// snapshotQueueRead reads one queue for a snapshot. A test replaces it to move a task mid-read.
var snapshotQueueRead = readTaskTreeWithInstances

// readProjectSnapshot is one reading. unmatched says a running box named a task the reading did
// not find exactly once.
func readProjectSnapshot(repo string, roots []string, readQueue func(string) ([]Item, error)) (snapshot ProjectSnapshot, unmatched bool) {
	repo = filepath.Clean(repo)
	snapshot = ProjectSnapshot{Version: projectSnapshotVersion, Repository: repo, GeneratedAt: time.Now().UTC()}

	indexes, indexProblems := AllIndexedForkAssignments(repo)
	for _, problem := range indexProblems {
		appendSnapshotProblem(&snapshot, "assignment registry", problem)
	}
	indexByID := make(map[string]ForkAssignmentIndex, len(indexes))
	identitySet := map[forkspace.Identity]bool{}
	// Queues are keyed by folder: an assignment records its queue in the spelling it was reached by,
	// through a link or in another case, which can differ from a configured queue's. That one wins.
	var queueRoots []string
	spellings := map[string]string{} // a spelling seen, and the queue root it reaches
	addQueueRoot := func(root string) string {
		root = filepath.Clean(root)
		if known, seen := spellings[root]; seen {
			return known
		}
		known := root
		if i := slices.IndexFunc(queueRoots, func(queue string) bool { return box.SameFolder(queue, root) }); i >= 0 {
			known = queueRoots[i]
		} else {
			queueRoots = append(queueRoots, root)
		}
		spellings[root] = known
		return known
	}
	configured := map[string]bool{}
	for _, root := range roots {
		if root != "" {
			configured[addQueueRoot(root)] = true
		}
	}
	forksOf := map[string][]string{} // a queue only forks bring in, and their names
	for _, index := range indexes {
		if previous, exists := indexByID[index.AssignmentID]; exists && previous != index {
			appendSnapshotProblem(&snapshot, "assignment "+index.AssignmentID, errors.New("identity collision across generation indexes"))
			continue
		}
		indexByID[index.AssignmentID] = index
		identitySet[index.Fork] = true
		if root := addQueueRoot(index.CanonicalRoot); !configured[root] && !slices.Contains(forksOf[root], index.Fork.Name) {
			forksOf[root] = append(forksOf[root], index.Fork.Name)
		}
	}

	observations, executionProblems := forkspace.Executions(repo)
	snapshot.Executions = observations
	for _, problem := range executionProblems {
		appendSnapshotProblem(&snapshot, "execution registry", problem)
	}
	for _, observation := range observations {
		if observation.Record.Fork != nil {
			identitySet[*observation.Record.Fork] = true
		}
	}

	reservations, reservationProblems := forkspace.WorkspaceReservations(repo)
	reservationByFork := make(map[forkspace.Identity]forkspace.WorkspaceReservation, len(reservations))
	for _, problem := range reservationProblems {
		appendSnapshotProblem(&snapshot, "workspace reservation", problem)
	}
	for _, reservation := range reservations {
		identitySet[reservation.Fork] = true
		reservationByFork[reservation.Fork] = reservation
	}

	generations, generationProblems := forkspace.GenerationIdentities(repo)
	currentGeneration := make(map[string]forkspace.Identity, len(generations))
	for _, problem := range generationProblems {
		appendSnapshotProblem(&snapshot, "fork generation", problem)
	}
	for _, identity := range generations {
		identitySet[identity] = true
		currentGeneration[identity.Name] = identity
	}

	sort.Strings(queueRoots)
	type durableKey struct{ queue, task string }
	taskIndexesByDurableKey := map[durableKey][]int{}
	taskIndexesByReadableID := map[string][]int{}
	for _, root := range queueRoots {
		items, err := readQueue(root)
		queueError := ""
		if err != nil {
			appendSnapshotProblem(&snapshot, "queue "+root, err)
			queueError = err.Error()
		}
		counts, _ := TaskTreeCounts(items)
		label := queueSnapshotLabel(repo, root)
		queueID := ""
		queueIdentity, identityErr := readQueueIdentity(root)
		if identityErr == nil {
			queueID = queueIdentity.ID
		} else if !errors.Is(identityErr, os.ErrNotExist) {
			appendSnapshotProblem(&snapshot, "queue "+root+" identity", identityErr)
		}
		forks := forksOf[root]
		slices.Sort(forks)
		snapshot.Queues = append(snapshot.Queues, ProjectQueueSnapshot{Root: root, Label: label, ID: queueID, Counts: counts, Error: queueError, Forks: forks})
		// Overlap screenshot and log reads with the registry reads, keeping queue order.
		type history struct {
			screenshots []string
			states      []StatePeriod
			blocks      []BlockedPeriod
		}
		histories := make([]history, len(items))
		var logs sync.WaitGroup
		readers := min(2, len(items))
		for start := range readers {
			logs.Go(func() {
				for i := start; i < len(items); i += readers {
					histories[i].screenshots = taskScreenshotsOf(items[i])
					if read := items[i].instance; read != nil {
						histories[i].states, histories[i].blocks = read.states, read.blocks
						continue
					}
					histories[i].states, histories[i].blocks = taskPeriods(items[i])
				}
			})
		}
		reviews, unreadable := PendingReviews(root, items)
		snapshot.PendingReviews = append(snapshot.PendingReviews, reviews...)
		for _, err := range unreadable {
			appendSnapshotProblem(&snapshot, "pending final review", err)
		}
		var instances []TaskInstance
		var instanceErrs []error
		if identityErr == nil {
			instances, instanceErrs = taskInstancesOf(root, queueIdentity, items)
		}
		logs.Wait()
		ownerOf := taskOwnerRecordsOf(root)
		snapshot.Tasks = slices.Grow(snapshot.Tasks, len(items))
		for i, item := range items {
			// State is the name the counts use (in_progress), not the folder (10_in_progress); code
			// that needs the folder reads Item.State.
			view := ProjectTaskSnapshot{
				Queue: root, QueueLabel: label, QueueID: queueID,
				ID: item.ID, Title: item.Title, State: StateLabel(item.State), Path: item.Dir, Item: item,
				WaitsOn: item.WaitsOn, NotBefore: item.NotBefore, NeedsHost: item.NeedsHost,
				Screenshots: histories[i].screenshots,
				Priority:    taskPriority(item), Rank: item.Rank, Labels: nonNil(item.Labels), Subtasks: taskSubtasks(item),
				UpdatedAt: item.Updated.UTC(), Decisions: taskDecisions(root, item),
			}
			view.StatePeriods, view.BlockedPeriods = histories[i].states, histories[i].blocks
			// The item was just read from this tree, so its owner record is checked against it
			// rather than a fresh read of the whole tree per owned task, and its instance reuses the
			// queue identity read above (ReadTaskInstance fails the same way without one). A claim made
			// on an earlier folder of the task shows as its claim, as the loop and claim judge it.
			owner, owned, _, ownerErr := claimOf(ownerOf(item))
			if identityErr == nil && instanceErrs[i] == nil {
				view.Task = &instances[i]
				view.QueueID = view.Task.Ref.QueueID
			}
			if item.State == StateInProgress {
				// Only a HELD lock is a lease (busy or stalled); an unleased task carries no field.
				if lease := observeTaskLease(item, time.Now()); lease.State != leaseUnleased {
					view.Lease = lease.label()
				}
			}
			if ownerErr != nil {
				appendSnapshotProblem(&snapshot, "task "+item.ID+" owner", ownerErr)
			} else if owned {
				view.Owner = TaskOwnerLabel(owner)
				view.ownerRecord = &owner
				if owner.Fork != nil {
					index, indexed := indexByID[owner.Fork.AssignmentID]
					exact := indexed && index.Fork == owner.Fork.Fork && box.SameFolder(index.CanonicalRoot, root) &&
						index.Task.Ref.ID == item.ID && owner.Task != nil && sameTaskInstance(index.Task, *owner.Task)
					if !exact {
						appendSnapshotProblem(&snapshot, "task "+item.ID+" assignment", errors.New("owner does not match its host reverse index"))
					} else {
						fork := owner.Fork.Fork
						view.Fork = &fork
						view.AssignmentID = owner.Fork.AssignmentID
						view.Phase = owner.Fork.Phase
					}
				}
			}
			// What the loop that let go of a task in progress says about it. A fork's loop leases its
			// own copy of the task, and a person's claim is not a loop's.
			if item.State == StateInProgress {
				switch now := time.Now(); {
				case view.Fork != nil && owner.Fork.Projection != "":
					if observeLeaseAt(owner.Fork.Projection, item.ID, now).State == leaseUnleased {
						view.Loop = taskLoopNote(owner.Fork.Projection, item.ID, now)
					}
				case !owned && view.Lease == "":
					view.Loop = taskLoopNote(root, item.ID, now)
				}
			}
			position := len(snapshot.Tasks)
			snapshot.Tasks = append(snapshot.Tasks, view)
			if len(observations) != 0 {
				if view.Task != nil {
					key := durableKey{view.Task.Ref.QueueID, view.Task.Ref.TaskID}
					taskIndexesByDurableKey[key] = append(taskIndexesByDurableKey[key], position)
				}
				taskIndexesByReadableID[item.ID] = append(taskIndexesByReadableID[item.ID], position)
			}
		}
	}

	for _, observation := range observations {
		ref := observation.Record.Task
		if ref == nil {
			continue
		}
		// A reading given no queues holds only the queues forks bring in: coop fork ls reads so. A
		// loop's box works on a task of the project's own queue, which such a reading never read,
		// so it cannot say that task is missing.
		if observation.Record.Fork == nil && len(configured) == 0 {
			continue
		}
		var candidates []int
		if ref.QueueID != "" && ref.TaskID != "" {
			candidates = taskIndexesByDurableKey[durableKey{ref.QueueID, ref.TaskID}]
		} else if observation.Record.Fork == nil {
			candidates = taskIndexesByReadableID[ref.ID]
		}
		if len(candidates) != 1 {
			// The task's own ID tells a person which work this is; the execution ID is for a diagnosis.
			problem := fmt.Errorf("no task in the queue matches %s", ref.ID)
			if len(candidates) > 1 {
				problem = fmt.Errorf("%d tasks in the queue match %s", len(candidates), ref.ID)
			}
			appendSnapshotProblem(&snapshot, "execution "+observation.Record.ID, problem)
			unmatched = true
			continue
		}
		view := &snapshot.Tasks[candidates[0]]
		if observation.Record.Fork != nil &&
			(view.Fork == nil || *view.Fork != *observation.Record.Fork || ref.Assignment == "" || ref.Assignment != view.AssignmentID) {
			appendSnapshotProblem(&snapshot, "execution "+observation.Record.ID, errors.New("fork task binding does not match canonical assignment"))
			continue
		}
		if observation.Record.Fork == nil && view.Fork != nil {
			appendSnapshotProblem(&snapshot, "execution "+observation.Record.ID, errors.New("local execution cannot claim a fork-owned task"))
			continue
		}
		view.Executions = append(view.Executions, observation)
	}

	nameSet := map[string]bool{}
	lifecycleNames, err := forkspace.LifecycleNames(repo)
	if err != nil {
		appendSnapshotProblem(&snapshot, "fork discovery", err)
	}
	for _, name := range lifecycleNames {
		nameSet[name] = true
	}
	for identity := range identitySet {
		nameSet[identity.Name] = true
	}
	identities := make([]forkspace.Identity, 0, len(identitySet))
	for identity := range identitySet {
		identities = append(identities, identity)
	}
	sort.Slice(identities, func(i, j int) bool {
		if identities[i].Name != identities[j].Name {
			return identities[i].Name < identities[j].Name
		}
		return identities[i].Generation < identities[j].Generation
	})
	for _, identity := range identities {
		identityCopy := identity
		fork := ProjectForkSnapshot{Name: identity.Name, Identity: &identityCopy}
		if current, ok := currentGeneration[identity.Name]; ok && current == identity {
			if err := forkspace.ValidateGenerationWorkspace(repo, identity); err == nil {
				fork.WorkspaceValid = true
			} else if !forkspace.WorkspaceGone(repo, identity.Name) {
				// A folder that is gone was not misread: coop fork ls lists the fork as partly removed.
				appendSnapshotProblem(&snapshot, "fork "+identity.Name+" workspace", err)
			}
			state, stateErr := forkspace.ReadWorkerState(repo, identity.Name)
			if stateErr == nil {
				if state.Generation != identity.Generation {
					appendSnapshotProblem(&snapshot, "fork "+identity.Name+" worker", errors.New("worker belongs to another generation"))
				} else {
					fork.DetachedRunning = forkspace.RunningPid(repo, identity.Name) != 0
					fork.DetachedSystem = forkspace.WorkerElsewhere(repo, identity.Name)
					fork.CleanupPending = forkspace.NeedsStop(repo, identity.Name) && !fork.DetachedRunning && fork.DetachedSystem == ""
				}
			} else if !errors.Is(stateErr, os.ErrNotExist) {
				appendSnapshotProblem(&snapshot, "fork "+identity.Name+" worker", stateErr)
				fork.CleanupPending = true
			}
		}
		for _, index := range indexes {
			if index.Fork == identity {
				fork.Assignments++
			}
		}
		if status, ok, err := ReadForkCandidateRoundStatus(repo, identity); err != nil {
			fork.CandidateUnknown = true
			appendSnapshotProblem(&snapshot, "fork "+identity.Name+" candidate", err)
		} else if ok {
			fork.CandidatePhase = status.Phase
			fork.CandidateRound = status.CurrentRound
			if status.PendingRound > 0 {
				fork.CandidateRound = status.PendingRound
			} else if status.Phase == forkCandidateSuperseding {
				fork.CandidateRound++
			}
			fork.Candidate = status.Phase == forkCandidateActive
			if candidate, ok, err := ReadForkCandidate(repo, identity); fork.Candidate && err == nil && ok {
				fork.candidateAt, fork.candidateTasks = candidate.CreatedAt, len(candidate.Assignments)
			}
		}
		if info, err := os.Lstat(forkspace.LandIntentPath(repo, identity)); err == nil {
			fork.PendingLand, fork.landingAt = true, info.ModTime()
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				appendSnapshotProblem(&snapshot, "fork "+identity.Name+" land", errors.New("land journal is not a regular file"))
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			appendSnapshotProblem(&snapshot, "fork "+identity.Name+" land", err)
		}
		if reservation, ok := reservationByFork[identity]; ok {
			copy := reservation
			fork.Reservation = &copy
		}
		for _, observation := range observations {
			if observation.Record.Fork != nil && *observation.Record.Fork == identity {
				fork.Executions = append(fork.Executions, observation)
				if observation.Active {
					fork.ActiveExecutions++
				}
			}
		}
		if current, ok := currentGeneration[identity.Name]; ok && current == identity &&
			!fork.DetachedRunning && fork.DetachedSystem == "" && fork.ActiveExecutions == 0 {
			fork.LoopError = forkLoopFailure(repo, identity)
		}
		snapshot.Forks = append(snapshot.Forks, fork)
		delete(nameSet, identity.Name)
	}
	for name := range nameSet {
		fork := ProjectForkSnapshot{Name: name, DetachedRunning: forkspace.RunningPid(repo, name) != 0}
		fork.DetachedSystem = forkspace.WorkerElsewhere(repo, name)
		fork.CleanupPending = forkspace.NeedsStop(repo, name) && !fork.DetachedRunning && fork.DetachedSystem == ""
		if _, err := forkspace.ReadWorkerState(repo, name); err != nil && !errors.Is(err, os.ErrNotExist) {
			appendSnapshotProblem(&snapshot, "fork "+name+" worker", err)
		}
		snapshot.Forks = append(snapshot.Forks, fork)
	}

	sort.Slice(snapshot.Tasks, func(i, j int) bool {
		if snapshot.Tasks[i].Queue != snapshot.Tasks[j].Queue {
			return snapshot.Tasks[i].Queue < snapshot.Tasks[j].Queue
		}
		return snapshot.Tasks[i].ID < snapshot.Tasks[j].ID
	})
	sort.Slice(snapshot.Forks, func(i, j int) bool {
		if snapshot.Forks[i].Name != snapshot.Forks[j].Name {
			return snapshot.Forks[i].Name < snapshot.Forks[j].Name
		}
		if snapshot.Forks[i].Identity == nil {
			return true
		}
		if snapshot.Forks[j].Identity == nil {
			return false
		}
		return snapshot.Forks[i].Identity.Generation < snapshot.Forks[j].Identity.Generation
	})
	sort.Strings(snapshot.Problems)
	snapshot.Problems = slices.Compact(snapshot.Problems)
	// The always-present lists encode as [] when empty, never null, so a JSON reader handles one shape.
	snapshot.Queues = nonNil(snapshot.Queues)
	snapshot.Tasks = nonNil(snapshot.Tasks)
	snapshot.Executions = nonNil(snapshot.Executions)
	snapshot.Forks = nonNil(snapshot.Forks)
	return snapshot, unmatched
}

// loopFailureLimit bounds a recorded loop failure as forkctl writes it, so a note an agent rewrote
// in the fork's workspace still reads as one short line.
const loopFailureLimit = 300

// forkLoopFailure is the failure the fork's loop recorded for this generation in its workspace's
// .coop/loop-error, as "<generation>\n<reason>", or "". The workspace is agent-writable, so the note
// is read through the no-follow metadata root and comes back one bounded line, its hidden characters
// escaped as coop fork ls shows them.
func forkLoopFailure(repo string, identity forkspace.Identity) string {
	root, err := OpenTaskMetadataRoot(filepath.Join(forkspace.Workspace(repo, identity.Name), ".coop"))
	if err != nil {
		return ""
	}
	data, err := ReadTaskMetadataFile(root, "loop-error")
	root.Close()
	generation, reason, ok := strings.Cut(strings.TrimSpace(string(data)), "\n")
	if err != nil || !ok || generation != string(identity.Generation) {
		return ""
	}
	reason = ui.SafeInline(oneLineTitle(reason))
	if r := []rune(reason); len(r) > loopFailureLimit {
		reason = string(r[:loopFailureLimit-1]) + "…"
	}
	return reason
}

func (snapshot ProjectSnapshot) ActiveExecutions() int {
	n := 0
	for _, execution := range snapshot.Executions {
		if execution.Active {
			n++
		}
	}
	return n
}

// nonNil is list, or an empty one in place of nil.
func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
