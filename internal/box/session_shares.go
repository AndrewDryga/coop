package box

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
)

// A parked editor child can outlive a change made with coop approve. Record
// what its file guard actually used, even if the approval changes before the
// box starts. No paths or file contents leave the host.
type sessionShares struct {
	repo, source    string
	checkout        serviceCheckout
	shared, private []string
	approved        []approvedFile
	captured        bool
}

func newSessionShares(repo string) *sessionShares {
	checkout, err := identifyServiceCheckout(repo)
	if err != nil {
		return nil
	}
	return &sessionShares{repo: repo, source: repo, checkout: checkout}
}

func (s *sessionShares) record(repo string, files []string) {
	if s != nil && s.source == repo {
		s.shared, s.captured = files, true
	}
}

// recordApproved keeps the approvals of tracked hidden files the launch read. An approval changed
// after that no longer matches what SessionSharing reads next, so the box is replaced.
func (s *sessionShares) recordApproved(repo string, files []approvedFile) {
	if s != nil && s.source == repo {
		s.approved = files
	}
}

func (s *sessionShares) checkMounts(expected string, mounts []Mount, workdir string) error {
	if expected == "" {
		return nil
	}
	if s == nil {
		return errors.New("cannot identify the parked editor checkout")
	}
	for _, m := range mounts {
		s.private = append(s.private, strings.TrimPrefix(m.Target, workdir+"/"))
	}
	slices.Sort(s.private)
	if s.digest() != expected {
		return errors.New("file sharing changed while preparing the parked editor box")
	}
	return nil
}

func (s *sessionShares) digest() string {
	if s == nil || !s.captured || s.checkout.check(s.repo) != nil {
		return ""
	}
	// The approval store may represent an empty list as either [] or nil.
	data, err := json.Marshal(struct {
		Repo           string
		Files, Private []string
		Approved       []approvedFile `json:",omitempty"`
	}{canonicalWorkspace(s.repo), append([]string{}, s.shared...), append([]string{}, s.private...), s.approved})
	if err != nil {
		return ""
	}
	return s.checkout.definition(data, nil)
}

// SessionSharing binds an editor spare to the checkout and the file grants
// that a fresh launch would use. Only read project settings if this child
// actually uses private volumes. An ordinary save leaves the digest unchanged.
func SessionSharing(repo string, cache bool) string {
	view := newSessionShares(repo)
	if view == nil {
		return ""
	}
	controller, err := ControllerJobFromEnvironment()
	if err != nil {
		return ""
	}
	_, lasting, err := lastingCheckout(RunSpec{Repo: repo, Cache: cache, ControllerJob: controller})
	if err != nil {
		return ""
	}
	if lasting {
		p, err := project.Load(repo)
		if err != nil {
			return ""
		}
		review, err := ReviewPrivateFolders(repo, p.Box.Private)
		if err != nil {
			return ""
		}
		view.private = review.effective()
	}
	view.record(repo, sharedIgnoredFiles(repo))
	view.recordApproved(repo, trackedShares(repo))
	return view.digest()
}
