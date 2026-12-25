package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/scaffold"
)

// Only the host can request setup. Read the actual files afresh for every
// preview and answer. A retained helper is evidence, never a replacement.
type setupRequest struct {
	Project  uint64
	ID       string
	Git      bool
	Provider string
	Declined string
}

type setupReview struct {
	Request setupRequest
	Hooks   scaffold.HookActivation
	Gate    scaffold.GateSettings
}

func (r HostFilesReview) Setup() bool { return r.setup != nil }

func (r HostFilesReview) setupDigest() string {
	keys := make([]string, len(r.Changes))
	for i, c := range r.Changes {
		keys[i] = c.approvalKey()
	}
	req := r.setup.Request
	req.Declined = ""
	data, _ := json.Marshal([]any{"coop-setup-v1", r.Repo, req, r.setup.Hooks, r.parents, keys})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func setupPath(home string) string { return filepath.Join(home, "setup.json") }

func loadSetup(home string) (setupRequest, error) {
	var req setupRequest
	body, err := forkspace.ReadRecord(setupPath(home), "setup review", 4096)
	if errors.Is(err, os.ErrNotExist) {
		return req, nil
	}
	if err != nil {
		return req, err
	}
	err = json.Unmarshal(body, &req)
	return req, err
}

func (q setupRequest) save(home string) error {
	body, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(setupPath(home), body, 0600)
}

// FinishSetup is called only for a real setup. The scratch copy used to
// plan setup cannot request or grant permission to run a retained script.
func FinishSetup(ctx context.Context, repo string, langs []string, notices []scaffold.Notice, ordinary bool) ([]scaffold.Notice, error) {
	repo = hostFilesProject(repo)
	var req setupRequest
	for _, n := range notices {
		if n.PendingGate != "" {
			req.Provider = n.PendingGate
		}
	}
	notices = slices.DeleteFunc(notices, func(n scaffold.Notice) bool { return n.PendingGate != "" })
	if ordinary && scaffold.GitRoot(repo) != "" {
		_, set, err := scaffold.ReadHooksPath(repo)
		if err != nil {
			return notices, err
		}
		req.Git = !set
	}
	if !req.Git && req.Provider == "" {
		return notices, nil
	}
	home, err := hostFilesHome(repo)
	if err != nil {
		return notices, err
	}
	err = withHostFilesLock(ctx, home, func() error {
		ino, err := projectIdentity(repo)
		if err != nil {
			return err
		}
		req.Project = ino
		previous, err := loadSetup(home)
		if err != nil {
			return err
		}
		if req.Git {
			review, kept, err := scaffold.InstalledHooks(repo, langs)
			switch {
			case err != nil:
				notices = append(notices, scaffold.Notice{Headline: "Git’s hook path stays unchanged", Reason: "co:op could not verify all the files and links in .githooks.", Action: "Check the hook folders before enabling them."})
				req.Git = false
			case len(kept) == 0 && !setupBusy(review.Root):
				if err := EnableSetupHooks(repo, review); err != nil {
					return err
				}
				req.Git = false
			}
		}
		if req.Provider != "" {
			// Even a stock file is enabled only from the version checked
			// at publication. No box gets a chance to supply the program.
			stock := setupRequest{ID: "generated", Provider: req.Provider, Project: ino}
			group, err := stock.review(repo)
			if err != nil {
				return err
			}
			want := sha256.Sum256([]byte(scaffold.GeneratedGate(req.Provider, langs)))
			if len(group.Applicable()) == 1 && group.Changes[0].helpers[0].SHA256 == hex.EncodeToString(want[:]) {
				if err := group.installSetup(ctx); err != nil {
					return err
				}
				req.Provider = ""
			}
		}
		if previous.Project == ino {
			if req.Provider == "" {
				req.Provider = previous.Provider
			}
			if !ordinary {
				req.Git = previous.Git
			}
			req.ID, req.Declined = previous.ID, previous.Declined
		}
		if !req.Git && req.Provider == "" {
			return nil
		}
		if req.ID == "" {
			req.ID = randid.Hex(16)
		}
		group, err := req.review(repo)
		if err != nil {
			return err
		}
		if !group.Pending() {
			return nil
		}
		if group.Digest() == req.Declined {
			return nil
		}
		if group.setup.Gate.Path != "" {
			notices = append(notices, scaffold.Notice{Headline: "co:op kept your " + req.Provider + " commit hook", Reason: "Creating " + group.setup.Gate.Path + " would enable an existing script.", Action: "Run coop approve to review it first."})
		}
		if group.setup.Hooks.Root != "" {
			notices = append(notices, scaffold.Notice{Headline: "Git’s hook path stays unchanged", Reason: "Enabling .githooks can run existing scripts on this computer.", Action: "Run coop approve to review the hooks."})
		}
		return req.save(home)
	})
	return notices, err
}

func setupBusy(root string) bool {
	roots, err := forkspace.HookWorktrees(root)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(roots, setupWriters)
}

func setupWriters(repo string) bool {
	home, err := hostFilesHome(repo)
	if err != nil || hasMountWriter(home) {
		return true
	}
	writers, err := filesystemWriters(repo)
	return err != nil || len(writers) != 0
}

// EnableSetupHooks rechecks the reviewed tree and the worktrees that will
// use the setting. The setup plan and ordinary init share this boundary.
func EnableSetupHooks(repo string, review scaffold.HookActivation) error {
	if setupBusy(review.Root) || repo != review.Root && setupWriters(repo) {
		return errors.New("finish running boxes and services before enabling Git hooks")
	}
	actual, _, err := scaffold.PreviewHooks(repo, nil)
	if err != nil || actual != review {
		return ErrHostFilesChanged
	}
	_, set, err := scaffold.ReadHooksPath(repo)
	if err != nil {
		return err
	}
	if set {
		return ErrHostFilesChanged
	}
	return scaffold.SetHooksPath(repo, ".githooks")
}

func (q setupRequest) review(repo string) (HostFilesReview, error) {
	s := &setupReview{Request: q}
	r := HostFilesReview{Repo: repo, setup: s}
	if q.ID == "" {
		return r, nil
	}
	ino, err := projectIdentity(repo)
	if err != nil || ino != q.Project {
		return r, err
	}
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return r, err
	}
	defer root.Close()
	if q.Provider != "" {
		g, err := scaffold.ProjectGate(q.Provider)
		if err != nil {
			return r, err
		}
		if _, err := os.Lstat(filepath.Join(repo, g.Path)); errors.Is(err, os.ErrNotExist) {
			h, err := readHostHelper(root, g.Program, nil, true)
			// A removed or redirected helper cannot be enabled. The rest
			// of setup and unrelated approvals remain available.
			if err == nil && h.SHA256 != "" && h.Resolved == g.Program && h.Links == "" {
				sum := sha256.Sum256(g.Data)
				c := HostFileChange{Path: g.Path, Operation: "create", Trigger: "Claude can run " + g.Program + " before every Bash command.", Origin: "coop init", Box: q.ID, Mode: g.Mode, CandidateSHA256: hex.EncodeToString(sum[:]), helpers: []hostHelper{h}}
				c.Diff, c.Refused = hostFileDiff(nil, g.Data, &c)
				c.Diff = append(c.Diff, HostFileDiffRow{Kind: "note", Text: g.Program + "  sha256 " + h.SHA256})
				r.Changes = append(r.Changes, c)
				s.Gate = g
				if h.Mode&0111 == 0 {
					r.Changes[0].hold("Make " + g.Program + " executable before enabling it.")
				}
			}
		} else if err != nil {
			return r, err
		}
	}
	if q.Git {
		_, set, err := scaffold.ReadHooksPath(repo)
		if err != nil {
			return r, err
		}
		if !set {
			hooks, names, err := scaffold.PreviewHooks(repo, nil)
			if err != nil {
				return r, err
			}
			s.Hooks = hooks
			c := HostFileChange{Path: ".githooks", Operation: "enable", Trigger: "Git can run these hooks in every worktree on this computer.", Origin: "coop init", Box: q.ID, CandidateSHA256: hooks.Digest}
			c.Diff = []HostFileDiffRow{{Kind: "add", Text: "core.hooksPath = .githooks"}}
			for _, name := range names {
				c.Diff = append(c.Diff, HostFileDiffRow{Kind: "note", Text: "Executable " + strconv.Quote(name)})
			}
			r.Changes = append(r.Changes, c)
		}
	}
	if err := r.reviewParents(root); err != nil {
		return r, err
	}
	if r.Waiting() && len(r.Changes) > 1 {
		r.Changes[1].hold("Resolve the pending commit hook before enabling this group.")
	}
	if r.Pending() && (setupWriters(repo) || s.Hooks.Root != "" && setupBusy(s.Hooks.Root)) {
		for i := range r.Changes {
			r.Changes[i].hold("Finish running boxes and services before enabling setup hooks. Run coop approve again.")
		}
	}
	return r, nil
}

func setupGroups(repo string) ([]HostFilesReview, error) {
	home, err := hostFilesHome(repo)
	if err != nil {
		return nil, err
	}
	q, err := loadSetup(home)
	if err != nil {
		return nil, err
	}
	r, err := q.review(repo)
	if err != nil {
		return nil, err
	}
	if r.Pending() && r.Digest() != q.Declined {
		return []HostFilesReview{r}, nil
	}
	return nil, nil
}

func (r HostFilesReview) answerSetup(ctx context.Context, yes bool) (HostFilesResult, error) {
	var result HostFilesResult
	home, err := hostFilesHome(r.Repo)
	if err != nil {
		return result, err
	}
	err = withHostFilesLock(ctx, home, func() error {
		groups, err := setupGroups(r.Repo)
		if err != nil {
			return err
		}
		current, ok := FindApprovalGroup(groups, r.Digest())
		if !ok || yes && len(current.Applicable()) != len(current.Changes) {
			return ErrHostFilesChanged
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s := current.setup
		if !yes {
			q := s.Request
			q.Declined = r.Digest()
			return q.save(home)
		}
		if err := current.installSetup(ctx); err != nil {
			return err
		}
		for _, c := range current.Changes {
			result.Published = append(result.Published, c.Path)
		}
		return os.Remove(setupPath(home))
	})
	return result, err
}

func (r HostFilesReview) installSetup(ctx context.Context) error {
	root, err := safefile.OpenRoot(r.Repo)
	if err != nil {
		return err
	}
	defer root.Close()
	staging := &hostFileStaging{root: root, parents: r.parents}
	defer staging.close()
	verify := func(c HostFileChange, before bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.parents.visit(root, c, checkParent); err != nil {
			return err
		}
		if err := c.checkHelpers(root, r.Changes); err != nil {
			return err
		}
		if before && readHostFile(root, c.Path).exists {
			return ErrHostFilesChanged
		}
		return nil
	}
	var written bool
	if r.setup.Gate.Path != "" {
		written, err = writeHostFile(root, staging, r.Changes[0], r.setup.Gate.Data, verify)
	}
	if err == nil && r.setup.Hooks.Root != "" {
		err = EnableSetupHooks(r.Repo, r.setup.Hooks)
	}
	if err != nil && written {
		// Remove only the file we created. A simultaneous save belongs
		// to the editor, even if the Git config write failed.
		c := r.Changes[0]
		installed := hostFileState{exists: true, sha256: c.CandidateSHA256, mode: c.Mode}
		err = errors.Join(err, restoreHostFile(root, staging, c.Path, hostFileState{}, installed))
	}
	return err
}
