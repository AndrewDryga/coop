package forkspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// A person's open request for changes in a fork (`coop fork rework`): what coop fork ls shows until
// the fork publishes its next reviewed round. Host-only, beside the fork's other records, so no box
// can write it. A new request replaces the old one; one from an earlier generation is no request.

const (
	requestSuffix  = ".request.json"
	requestVersion = 1
	requestLimit   = 64 << 10

	RequestReopened = "reopened" // a task of a fork ready to merge reopened
	RequestResumed  = "resumed"  // a task in progress took the feedback
	RequestAdded    = "added"    // a new task was made from the feedback
)

// ChangeRequest is a fork's request record.
type ChangeRequest struct {
	Version    int        `json:"version"`
	Generation Generation `json:"generation"`
	AskedAt    time.Time  `json:"asked_at"`
	Kind       string     `json:"kind"`
	Tasks      []string   `json:"tasks"`
	Round      uint64     `json:"round,omitempty"` // the reviewed round it reworks, for a fork ready to merge
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
}

// WriteChangeRequest replaces fork identity's request record with a new open one.
func WriteChangeRequest(repo string, identity Identity, kind string, tasks []string, round uint64, at time.Time) error {
	data, err := json.Marshal(ChangeRequest{
		Version: requestVersion, Generation: identity.Generation, AskedAt: at.UTC().Truncate(time.Second),
		Kind: kind, Tasks: tasks, Round: round,
	})
	if err != nil {
		return err
	}
	return replaceStateFile(repo, identity.Name+requestSuffix, data)
}

// ReadChangeRequest is fork identity's request record, when it has one for this generation.
func ReadChangeRequest(repo string, identity Identity) (ChangeRequest, bool, error) {
	data, err := ReadRecord(filepath.Join(StateDir(repo), identity.Name+requestSuffix), "fork change request", requestLimit)
	if errors.Is(err, os.ErrNotExist) {
		return ChangeRequest{}, false, nil
	}
	if err != nil {
		return ChangeRequest{}, false, err
	}
	var request ChangeRequest
	if err := json.Unmarshal(data, &request); err != nil || request.Version != requestVersion {
		return ChangeRequest{}, false, fmt.Errorf("fork %s: unreadable change request record", identity.Name)
	}
	return request, request.Generation == identity.Generation, nil
}

// AnswerChangeRequest stamps fork identity's open request as answered at at: the fork published a
// reviewed round after it. A fork with no open request is left alone.
func AnswerChangeRequest(repo string, identity Identity, at time.Time) error {
	request, ok, err := ReadChangeRequest(repo, identity)
	if err != nil || !ok || request.AnsweredAt != nil {
		return err
	}
	stamp := at.UTC().Truncate(time.Second)
	request.AnsweredAt = &stamp
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return replaceStateFile(repo, identity.Name+requestSuffix, data)
}
