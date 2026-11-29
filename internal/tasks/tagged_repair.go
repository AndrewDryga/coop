package tasks

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// AcceptedTaskRepair lives only in host authority. Both identities survive signing, but neither
// can be replaced by another commit carrying the same trailer.
type AcceptedTaskRepair struct {
	Subject AuditReopenCommit `json:"subject"`
	Repair  AuditReopenCommit `json:"repair"`
}

func validateAcceptedTaskRepair(pair *AcceptedTaskRepair, id string) error {
	if pair != nil && (pair.Subject.TaskID != id || pair.Repair.TaskID != id ||
		pair.Subject.ChangeTree == "" || pair.Repair.ChangeTree == "" || pair.Subject == pair.Repair) {
		return errors.New("invalid accepted task repair")
	}
	return nil
}

func acceptedTaskRepairsEqual(a, b *AcceptedTaskRepair) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// acceptedRepairCommits returns original then repair, requiring raw objects and Git to agree on
// exactly those two bindings. The raw ancestry walk does not trust shallow/graft/replacement views.
func acceptedRepairCommits(repo, head, id string, pair *AcceptedTaskRepair) ([]string, error) {
	if pair == nil {
		return nil, errors.New("no host-accepted task repair")
	}
	if err := validateAcceptedTaskRepair(pair, id); err != nil {
		return nil, err
	}
	if err := auditShallowRefusal(repo, id); err != nil {
		return nil, err
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok || len(bindings[id]) != 2 {
		return nil, fmt.Errorf("task %s needs its original and accepted repair alone; found commits %s", id, shortCommits(bindings[id]))
	}
	shas := make([]string, 2)
	for _, sha := range bindings[id] {
		content, ok := bindingContent(repo, sha)
		switch {
		case ok && content == pair.Subject:
			shas[0] = sha
		case ok && content == pair.Repair:
			shas[1] = sha
		default:
			return nil, fmt.Errorf("commit %s no longer matches task %s's accepted repair pair", shortCommit(sha), id)
		}
	}
	if shas[0] == "" || shas[1] == "" {
		return nil, fmt.Errorf("task %s's original or accepted repair is missing", id)
	}
	if _, err := rawAuditCommitsBetween(repo, shas[0], shas[1]); err != nil {
		return nil, fmt.Errorf("repair %s is not built on task %s's original commit: %w", shortCommit(shas[1]), id, err)
	}
	commits, err := TaskTrailerCommits(repo, head, false)
	if err != nil {
		return nil, err
	}
	var read []string
	for _, commit := range commits {
		if slices.Contains(commit.Values, id) {
			if commit.Malformed || len(commit.Values) != 1 {
				return nil, fmt.Errorf("commit %s has ambiguous trailers for task %s", commit.Info.SHA, id)
			}
			read = append(read, commit.Info.SHA)
		}
	}
	if len(read) != 2 || !slices.ContainsFunc(read, func(sha string) bool { return strings.HasPrefix(shas[0], sha) }) ||
		!slices.ContainsFunc(read, func(sha string) bool { return strings.HasPrefix(shas[1], sha) }) {
		return nil, fmt.Errorf("Git binds task %s to %s instead of its original and accepted repair", id, shortCommits(read))
	}
	return shas, nil
}

// acceptTaggedRepair is called only by explicit host unblock, before its pending/move/activate
// transaction. Ordinary completion and automatic recovery never manufacture this exception.
func acceptTaggedRepair(repo, head, id string, record AuditReopenRecord) (AuditReopenRecord, error) {
	if record.Answered || record.TaggedRepair != nil {
		return AuditReopenRecord{}, errors.New("no new tagged repair can be accepted for this authority")
	}
	// The review's entire recorded prefix must still be present, not merely a matching trailer.
	if !AuditReopenCurrentValid(repo, record.BaselineHead, id, record) {
		return AuditReopenRecord{}, errors.New("the recorded review baseline no longer matches")
	}
	bindings, ok := rawTaskBindings(repo, head)
	if !ok || len(bindings[id]) != 2 {
		return AuditReopenRecord{}, fmt.Errorf("task %s needs exactly one additional repair; found commits %s", id, shortCommits(bindings[id]))
	}
	subject, err := auditReviewedSubject(repo, record)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	var repair string
	for _, sha := range bindings[id] {
		if sha != subject.sha {
			repair = sha
		}
	}
	if repair == "" {
		return AuditReopenRecord{}, errors.New("no additional repair commit")
	}
	if _, err := rawAuditCommitsBetween(repo, record.BaselineHead, repair); err != nil {
		return AuditReopenRecord{}, fmt.Errorf("repair %s is not built on the review baseline: %w", shortCommit(repair), err)
	}
	raw, err := rawAuditHistoryCount(repo, repair, 1)
	if err != nil || len(raw) != 1 || raw[0].parent == "" {
		return AuditReopenRecord{}, fmt.Errorf("repair %s must be a single-parent commit", shortCommit(repair))
	}
	parentTree, err := auditCommitTree(repo, raw[0].parent)
	if err != nil || raw[0].tree == parentTree {
		return AuditReopenRecord{}, fmt.Errorf("repair %s has no tree change", shortCommit(repair))
	}
	content, ok := bindingContent(repo, repair)
	if !ok {
		return AuditReopenRecord{}, fmt.Errorf("cannot read repair %s", shortCommit(repair))
	}
	pair := &AcceptedTaskRepair{Subject: record.Subject, Repair: content}
	if _, err := acceptedRepairCommits(repo, head, id, pair); err != nil {
		return AuditReopenRecord{}, err
	}
	reviewed := unmovedAuditReopen(record)
	reviewed.TaggedRepair = pair
	moved, err := movedAuditReopen(repo, id, reviewed, head)
	if err != nil && len(reviewed.History) > 0 {
		moved, err = subjectAloneAuditReopen(repo, id, reviewed, head)
	}
	if err != nil {
		return AuditReopenRecord{}, err
	}
	moved.Repaired = true
	return moved, nil
}

func captureAcceptedRepairReopen(repo, id string, pair *AcceptedTaskRepair) (AuditReopenRecord, error) {
	head, err := pendingReviewHead(repo)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	shas, err := acceptedRepairCommits(repo, head, id, pair)
	if err != nil {
		return AuditReopenRecord{}, err
	}
	record := AuditReopenRecord{
		Version: auditReopenVersion, Generation: newAuditReopenGeneration(), TaskID: id,
		Subject: pair.Subject, History: []AuditReopenCommit{}, TaggedRepair: pair,
		ReviewedHead: shas[0], BaselineHead: head,
	}
	if _, err := auditReopenCurrentHistory(repo, head, id, record); err != nil {
		return AuditReopenRecord{}, err
	}
	return record, nil
}

// carriedTaggedRepair follows signing even when it rewrites the original binding. Every commit
// from that subject through the old HEAD must return unchanged and in order; the work baseline
// moves only to its signed copy, never past additional work.
func carriedTaggedRepair(repo, oldHead, id string, record AuditReopenRecord) (AuditReopenRecord, bool) {
	head, err := pendingReviewHead(repo)
	if err != nil {
		return AuditReopenRecord{}, false
	}
	beforePair, err := acceptedRepairCommits(repo, oldHead, id, record.TaggedRepair)
	if err != nil {
		return AuditReopenRecord{}, false
	}
	afterPair, err := acceptedRepairCommits(repo, head, id, record.TaggedRepair)
	if err != nil {
		return AuditReopenRecord{}, false
	}
	before, err := rawAuditHistoryUntil(repo, oldHead, auditReopenHistoryLimit+1, func(c rawAuditCommit) bool { return c.sha == beforePair[0] })
	if err != nil {
		return AuditReopenRecord{}, false
	}
	after, err := rawAuditHistoryUntil(repo, head, auditReopenHistoryLimit+1, func(c rawAuditCommit) bool { return c.sha == afterPair[0] })
	if err != nil || len(after) < len(before) {
		return AuditReopenRecord{}, false
	}
	after = after[:len(before)]
	oldChanges, oldErr := semanticRawHistoryChangeTrees(repo, before)
	newChanges, newErr := semanticRawHistoryChangeTrees(repo, after)
	if oldErr != nil || newErr != nil {
		return AuditReopenRecord{}, false
	}
	moved := record
	for i, was := range before {
		now := after[i]
		if oldChanges[i] != newChanges[i] || was.authorName != now.authorName || was.authorEmail != now.authorEmail ||
			was.authorDate != now.authorDate || was.commitMessage != now.commitMessage {
			return AuditReopenRecord{}, false
		}
		if was.sha == record.BaselineHead {
			moved.BaselineHead = now.sha
		}
		if was.sha == record.ReviewedHead {
			moved.ReviewedHead = now.sha
		}
	}
	return moved, AuditReopenCurrentValid(repo, head, id, moved)
}
