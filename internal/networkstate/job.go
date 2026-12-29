package networkstate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

// JobSnapshotRef identifies controller authority after the worker has authenticated and
// journaled the immutable job. Neither field comes from repository content or a box.
type JobSnapshotRef struct {
	JobDigest string
	SessionID string
}

func (r JobSnapshotRef) Validate() error {
	if !randid.IsHex(r.JobDigest, 64) || !safeRecordToken(r.SessionID, 128) {
		return errors.New("invalid controller job network identity")
	}
	return nil
}

func (s *Store) jobScope(ref JobSnapshotRef) (string, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if err := s.authorityAvailable(); err != nil {
		return "", err
	}
	return jobScopeOf(ref), nil
}

// jobScopeOf is the policy scope of a valid job's snapshot and of every run under it.
func jobScopeOf(ref JobSnapshotRef) string {
	sum := sha256.Sum256([]byte("controller-job-v2\x00" + ref.JobDigest + "\x00" + ref.SessionID))
	return hex.EncodeToString(sum[:])
}

// CaptureJob publishes only controller-authored filtered rules plus release-owned provider
// dependencies. It intentionally does not read project approval, remembered posture or requests.
func (s *Store) CaptureJob(ref JobSnapshotRef, rules []egress.Rule, bundles []egress.Bundle, exportDestinations bool) (egress.Snapshot, error) {
	scope, err := s.jobScope(ref)
	if err != nil {
		return egress.Snapshot{}, err
	}
	if err := s.checkBundles(bundles); err != nil {
		return egress.Snapshot{}, err
	}
	snapshot, err := egress.Compile(scope, egress.Filtered,
		[]egress.Input{{Rules: rules, Origin: egress.Origin{Kind: "controller", Name: ref.JobDigest}}},
		bundles, exportDestinations, s.key)
	if err != nil {
		return egress.Snapshot{}, err
	}
	// Snapshot retention never removes it: the session row about to name it is kept forever, in
	// a session store this store cannot see. Its session service removes it once it proves the
	// session closed long enough ago (RemoveClosedSessions).
	if err := s.saveSnapshot(snapshot, false); err != nil {
		return egress.Snapshot{}, err
	}
	return snapshot, nil
}

// LoadJobSnapshot proves that an exact session is reusing only its own captured authority.
func (s *Store) LoadJobSnapshot(ref JobSnapshotRef, fingerprint string) (egress.Snapshot, error) {
	scope, err := s.jobScope(ref)
	if err != nil {
		return egress.Snapshot{}, err
	}
	return s.loadSnapshotScope(scope, fingerprint)
}
