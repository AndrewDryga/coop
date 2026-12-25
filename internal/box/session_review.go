package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/runtime"
)

var ErrSessionApproval = errors.New("your session update is saved privately. Review it with coop approve")

// The invitation and the checkout have independent host-only records.
// Recover an interrupted installation from the exact accepted journal,
// without rebuilding a preview out of partially installed files.
type sessionReview struct {
	Key, Name, Request, Digest string
	Changes                    []HostFileChange
	cfg                        *config.Config
}

func (r HostFilesReview) SessionUpdate() bool { return r.session != nil }

func sessionReviewPath(home, request string) string {
	return filepath.Join(home, "session-"+request+".json")
}

func (g *GateCheckout) sessionPreview(ctx context.Context, p localPublication) (HostFilesReview, error) {
	e := g.draft.edits
	host := e.roots[0].Name()
	var empty HostFilesReview
	if p.Authorized || p.Phase != "prepared" || p.Attempted != 0 || p.Request == "" || p.Policy != e.Policy || !p.sameInputs(e.authority) ||
		len(p.Paths) == 0 || len(p.Paths) > maxHostFileCount {
		return empty, ErrHostFilesChanged
	}
	if err := p.checked(ctx, e); err != nil {
		return empty, err
	}
	if err := p.checkSessionIndex(ctx, host); err != nil {
		return empty, err
	}
	staged, err := p.Base.staged(ctx, host)
	if err != nil {
		return empty, err
	}
	s := &sessionReview{Key: g.worker.session.Key, Name: g.draft.record.Name, Request: p.Request}
	group := HostFilesReview{Repo: host, session: s}
	origin := "Local session on " + strings.TrimPrefix(p.Base.Branch, "refs/heads/")
	if p.Base.Folder {
		origin = "Local session"
	}
	if p.Base.Head != p.Tip {
		origin += fmt.Sprintf(" from %s to %s", p.Base.Head, p.Tip)
	}
	gitRows, err := p.sessionGitRows(ctx, host)
	if err != nil {
		return empty, err
	}
	keys := make([]string, 0, len(p.Paths))
	budget := 4 << 20
	// Resolve commands before rendering their targets. A previously
	// ordinary source file can become a startup program in this update.
	helpers := map[string]bool{}
	paths := slices.Clone(p.Paths)
	slices.SortStableFunc(paths, func(a, b localPath) int {
		if a.Review == b.Review {
			return 0
		}
		if a.Review {
			return -1
		}
		return 1
	})
	for _, f := range paths {
		if staged[hostsurface.Key(f.Name)] || !e.authority.eligible(f.Name, f.Review) || hasNestedStore(e.roots[0], f.Name) || hasNestedStore(e.roots[1], f.Name) {
			return empty, ErrHostFilesChanged
		}
		review := f.Review || helpers[hostsurface.Key(f.Name)]
		a, ok := readWorkingSource(e.roots[0], f.Name, review)
		b, found := readWorkingSource(e.roots[1], f.Name, review)
		if !ok || !found || !a.matches(f.Before.Sum, f.Before.Mode) || !b.matches(f.After.Sum, f.After.Mode) {
			return empty, ErrHostFilesChanged
		}
		change := HostFileChange{Path: f.Name, Box: s.Request, Origin: origin, BaseSHA256: a.sha256, BaseMode: a.mode, CandidateSHA256: b.sha256, Mode: b.mode}
		switch {
		case a.sha256 == b.sha256 && a.mode == b.mode:
			change.Operation = "git"
		case !a.exists:
			change.Operation = "create"
		case !b.exists:
			change.Operation = "delete"
		case a.sha256 == b.sha256:
			change.Operation = "mode"
		default:
			change.Operation = "modify"
		}
		if review {
			budget -= len(a.data) + len(b.data)
			if budget < 0 {
				return empty, errors.New("session settings exceed the review limit")
			}
			change.Trigger = "Git or an agent can load this file on this computer."
			for suffix := f.Name; suffix != ""; {
				key := hostsurface.Key(suffix)
				if trigger, ok := hostsurface.HostFile(key); ok {
					change.Trigger = trigger
					if commands, ok := hostsurface.FileCommandsIn(key, b.data, strings.TrimSuffix(f.Name, suffix)); ok {
						change.readHelpers(e.roots[0], commands, hostFilesManifest{})
						for _, helper := range change.helpers {
							change.Names = append(change.Names, helper.Name)
							helpers[hostsurface.Key(helper.Name)] = true
							helpers[hostsurface.Key(helper.Resolved)] = true
						}
						change.Unread = commands.Notes(func(string) bool { return true })
					}
					break
				}
				_, suffix, _ = strings.Cut(suffix, "/")
			}
			change.Diff, change.Refused = hostFileDiff(a.data, b.data, &change)
			if helpers[hostsurface.Key(f.Name)] && a.sha256 == b.sha256 && b.exists {
				change.Diff, change.Refused = hostFileDiff(nil, b.data, &HostFileChange{})
				change.Trigger = "Program used by these settings. Current contents shown in full."
			}
		} else {
			change.Trigger = "Included in the same Git update."
			if b.exists && b.sha256 != a.sha256 {
				change.Diff = []HostFileDiffRow{{Kind: "note", Text: "Working file SHA256 " + b.sha256}}
			}
		}
		change.Diff = append(change.Diff, gitRows[f.Name]...)
		keys = append(keys, change.approvalKey())
		group.Changes = append(group.Changes, change)
	}
	if len(orderHostHelpers(group.Changes)) != len(group.Changes) {
		return empty, errors.New("cannot apply the complete session helper group")
	}
	if len(helpers) != 0 {
		if err := e.checkSessionHelpers(ctx, p, helpers, group.Changes, budget); err != nil {
			return empty, err
		}
	}
	if err := group.reviewParents(e.roots[0]); err != nil {
		return empty, err
	}
	s.Changes = group.Changes
	p.Approval, p.Display = "", ""
	body, err := json.Marshal([]any{"coop-session-v1", s.Key, s.Name, p, group.parents, group.Changes, keys})
	if err != nil {
		return empty, err
	}
	digest := sha256.Sum256(body)
	s.Digest = hex.EncodeToString(digest[:])
	return group, nil
}

// The index and the working copy are independent. In particular, a
// partially staged file can have no working copy delta at all.
func (p localPublication) sessionGitRows(ctx context.Context, host string) (map[string][]HostFileDiffRow, error) {
	rows := map[string][]HostFileDiffRow{}
	for _, tree := range []struct{ label, before, after string }{{"Commit", p.Base.Head, p.Tip}, {"Index", p.Staging.Before, p.Staging.After}} {
		if tree.before == tree.after {
			continue
		}
		err := forkspace.VisitTreeDelta(ctx, host, tree.before, tree.after, func(header, name string) error {
			fields := strings.Fields(header)
			if len(fields) != 5 || len(rows) > maxHostFileCount {
				return ErrHostFilesChanged
			}
			text := tree.label + " removes this file"
			if fields[1] != "000000" {
				text = tree.label + " mode " + fields[1] + " Git blob " + fields[3]
			}
			rows[name] = append(rows[name], HostFileDiffRow{Kind: "note", Text: text})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func sessionDisplay(changes []HostFileChange) string {
	body, _ := json.Marshal(changes)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Check every incoming version of a newly named program, including
// helpers reached through a link. A working copy alone can't prove
// what's in a commit or the staged tree.
func (e *sourceEdits) checkSessionHelpers(ctx context.Context, p localPublication, helpers map[string]bool, changes []HostFileChange, budget int) error {
	unshown := maps.Clone(helpers)
	for _, f := range p.Paths {
		delete(unshown, hostsurface.Key(f.Name))
	}
	// Ordinary saves already visible to the host have no remaining
	// delta. Show their full text before enabling a command that runs them.
	for i, c := range changes {
		for _, h := range c.helpers {
			if !unshown[hostsurface.Key(h.Resolved)] || h.SHA256 == "" || e.Original[h.Resolved].Sum == h.SHA256 {
				continue
			}
			if !e.authority.allows(h.Resolved) && !e.authority.eligible(h.Resolved, true) {
				return ErrHostFilesChanged
			}
			state, ok := readSource(e.roots[0], h.Resolved)
			if !ok || !state.matches(h.SHA256, h.Mode) || len(state.data) > budget {
				return ErrHostFilesChanged
			}
			budget -= len(state.data)
			rows, refused := hostFileDiff(nil, state.data, &HostFileChange{})
			if refused != "" {
				return errors.New(refused)
			}
			changes[i].Diff = append(changes[i].Diff, HostFileDiffRow{Kind: "note", Text: "Current program used by these settings: " + h.Resolved})
			changes[i].Diff = append(changes[i].Diff, rows...)
			delete(unshown, hostsurface.Key(h.Resolved))
		}
	}
	draft := e.roots[1].Name()
	remaining := 128 << 20
	return e.visitSessionTrees(ctx, p.Tip, *p.Staging, func(before, after string) error {
		return forkspace.VisitTreeDelta(ctx, draft, before, after, func(header, name string) error {
			if !helpers[hostsurface.Key(name)] {
				return nil
			}
			fields := strings.Fields(header)
			if len(fields) != 5 {
				return ErrHostFilesChanged
			}
			cur, ok := readSource(e.roots[1], name)
			next, err := checkoutVersion(ctx, draft, fields[3], name, fields[1], &remaining, true)
			if err != nil || !ok || !(sourceVersion{cur.sha256, cur.mode}).matchesGit(next) {
				return errors.Join(err, ErrHostFilesChanged)
			}
			return nil
		})
	})
}

func (g *GateCheckout) requestSessionApproval(ctx context.Context, p localPublication) error {
	if p.Phase == "declined" {
		return errors.New("session update declined, kept its private checkout")
	}
	if p.Authorized {
		e := g.draft.edits
		repo := e.roots[0].Name()
		home, err := hostFilesHome(repo)
		if err != nil {
			return err
		}
		return withHostFilesLock(ctx, home, func() error {
			if p.Phase != "installed" && setupWriters(repo) {
				return errors.New("finish running boxes before publishing startup files")
			}
			if err := p.finishSession(ctx, e); err != nil {
				return err
			}
			err := os.Remove(sessionReviewPath(home, p.Request))
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		})
	}
	group, err := g.sessionPreview(ctx, p)
	if err != nil {
		return err
	}
	if p.Approval != "" && p.Approval != group.Digest() {
		return ErrHostFilesChanged
	}
	home, err := hostFilesHome(group.Repo)
	if err != nil {
		return err
	}
	return withHostFilesLock(ctx, home, func() error {
		p.Approval = group.Digest()
		p.Display = sessionDisplay(group.Changes)
		data, err := json.Marshal(group.session)
		if err != nil {
			return err
		}
		if err := p.save(g.draft.edits); err != nil {
			return err
		}
		if err := config.WriteFileAtomicMode(sessionReviewPath(home, p.Request), data, 0600); err != nil {
			return err
		}
		return ErrSessionApproval
	})
}

func sessionGroups(cfg *config.Config, repo string) ([]HostFilesReview, error) {
	home, err := hostFilesHome(repo)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var groups []HostFilesReview
	for _, file := range entries {
		request := strings.TrimSuffix(strings.TrimPrefix(file.Name(), "session-"), ".json")
		if len(request) != 32 || !lowerHex(request) || file.Name() != filepath.Base(sessionReviewPath(home, request)) {
			continue
		}
		data, err := forkspace.ReadRecord(sessionReviewPath(home, request), "session review", 32<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return groups, err
		}
		var s sessionReview
		if err := json.Unmarshal(data, &s); err != nil || s.Request != request || len(s.Key) != 32 || !lowerHex(s.Key) || len(s.Digest) != 64 || !lowerHex(s.Digest) {
			return groups, ErrHostFilesChanged
		}
		s.cfg = cfg
		groups = append(groups, HostFilesReview{Repo: repo, Changes: s.Changes, session: &s})
	}
	return groups, nil
}

// Reacquire a stopped draft without starting a runtime, creating a new
// working tree or granting a provider access to the proposal.
func (s *sessionReview) lock(repo string) (*workerDraft, error) {
	d, err := lockDraft(repo, forkspace.Identity{}, workerAssignment{session: &sessionBinding{Key: s.Key}})
	if err != nil {
		return nil, err
	}
	data, err := forkspace.ReadRecordIn(d.state, workerDraftFile, "session checkpoint", workerDraftLimit)
	var record workerDraftRecord
	if err != nil || json.Unmarshal(data, &record) != nil || record.Session == nil || record.Session.Key != s.Key || record.Name != s.Name || !strings.HasPrefix(s.Name, "checkout-") || len(s.Name) != len("checkout-")+8 || !lowerHex(s.Name[len("checkout-"):]) || record.Owner != [2]string{} {
		return nil, errors.Join(ErrHostFilesChanged, err, d.close())
	}
	d.record = record
	return d, nil
}

func (d *workerDraft) openReview(ctx context.Context, repo string) (*GateCheckout, error) {
	record := d.record
	if err := record.Session.checkWorkspace(repo); err != nil {
		return nil, errors.Join(err, d.close())
	}
	w := workerAssignment{session: record.Session, localQueues: record.Session.Queues}
	if w.localQueues == nil {
		w.localQueues = []string{}
	}
	var withheld []string
	g, err := d.open(ctx, repo, forkspace.Identity{}, workerRequest{w, runtime.Runtime{}, record.Name}, record.Base, record.Private, &withheld, &checkShares{}, nil)
	if err != nil {
		return nil, errors.Join(err, d.close())
	}
	return g, nil
}

type sessionSignerKey struct{}

// WithSessionSigning finishes signing after releasing ref authority,
// while the stopped editor checkout is still exclusively held.
func WithSessionSigning(ctx context.Context, sign func(string, SessionCommits)) context.Context {
	return context.WithValue(ctx, sessionSignerKey{}, sign)
}

func (r HostFilesReview) answerSession(ctx context.Context, yes bool) (result HostFilesResult, err error) {
	s := r.session
	if s.cfg == nil {
		return result, errors.New("open this project with coop approve to review the session")
	}
	home, err := hostFilesHome(r.Repo)
	if err != nil {
		return result, err
	}
	d, err := s.lock(r.Repo)
	if err != nil {
		return result, err
	}
	var g *GateCheckout
	if yes {
		g, err = d.openReview(ctx, r.Repo)
		if err != nil {
			return result, err
		}
		defer func() { err = errors.Join(err, g.ParkWorker()) }()
		if sign, ok := ctx.Value(sessionSignerKey{}).(func(string, SessionCommits)); ok && d.record.Session.Fork.Project == "" {
			defer func() {
				if err == nil {
					sign(r.Repo, result.Session)
				}
			}()
		}
	} else {
		// A changed policy may prevent opening the checkout. Decline
		// needs only the stopped owner's untouched host journal.
		defer func() { err = errors.Join(err, d.close()) }()
		stage, openErr := d.state.Open(d.record.editsName())
		if openErr != nil {
			return result, openErr
		}
		d.edits = &sourceEdits{stage: stage}
	}
	release, _, err := s.cfg.TryLock("ref", r.Repo)
	if err != nil {
		return result, err
	}
	defer release()
	if yes {
		unlock, err := d.record.Session.lockWorkspace(r.Repo)
		if err != nil {
			return result, err
		}
		defer unlock()
	}
	err = withHostFilesLock(ctx, home, func() error {
		groups, err := sessionGroups(s.cfg, r.Repo)
		if err != nil {
			return err
		}
		current, ok := FindApprovalGroup(groups, s.Digest)
		if !ok || current.session == nil || current.session.Key != s.Key || current.session.Request != s.Request {
			return ErrHostFilesChanged
		}
		e := d.edits
		p, err := e.readPublication()
		if err != nil || p.Request != s.Request || p.Approval != s.Digest || p.Display != sessionDisplay(r.Changes) || p.Display != sessionDisplay(current.Changes) || p.Base.Head != d.record.Base || yes && p.Base != e.Host || p.Staging == nil || p.Staging.Before != d.record.InitialIndex {
			return errors.Join(err, ErrHostFilesChanged)
		}
		if !yes {
			if p.Authorized || p.Attempted != 0 {
				return ErrHostFilesChanged
			}
			p.Phase = "declined"
			if err := p.save(e); err != nil {
				return err
			}
		} else {
			if setupWriters(r.Repo) {
				return errors.New("finish running boxes before publishing startup files")
			}
			if !p.Authorized {
				preview, err := g.sessionPreview(ctx, p)
				if err != nil || preview.Digest() != s.Digest {
					return errors.Join(err, ErrHostFilesChanged)
				}
				if err := p.acceptGroup(ctx, preview, e); err != nil {
					return err
				}
			}
			if err := p.finishSession(ctx, e); err != nil {
				return err
			}
			result.Published = p.names()
			result.Session = p.sessionCommits(e)
		}
		return os.Remove(sessionReviewPath(home, p.Request))
	})
	return result, err
}
