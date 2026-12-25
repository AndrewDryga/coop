package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
)

var (
	ErrLocalApproval = errors.New("review this task with coop approve, then resume the loop")
	ErrLocalDeclined = errors.New("task update declined, kept the private checkout for changes")
)

func (r HostFilesReview) LocalWorker() bool {
	return r.WorkerTask() != "" && r.RebaseFork() == ""
}

// This host-only copy is an invitation to decide on one journal. Only
// the loop holding that journal has authority to finish publication.
type localDecision struct {
	Plan   localPublication
	Answer string
}

func localAnswerName(home, request string) string {
	return filepath.Join(home, "local-"+request+".json")
}

func (d localDecision) save(home string) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(localAnswerName(home, d.Plan.Request), data, 0600)
}

func readLocalDecision(home, request string) (localDecision, error) {
	var d localDecision
	data, err := forkspace.ReadRecord(localAnswerName(home, request), "local task approval", 16<<20)
	if err != nil {
		return d, err
	}
	if json.Unmarshal(data, &d) != nil || d.Plan.Request != request || len(d.Plan.Approval) != 64 || d.Plan.Task.ID == "" || d.Plan.Phase != "prepared" || d.Plan.Authorized {
		return d, ErrHostFilesChanged
	}
	return d, nil
}

func (p localPublication) review(ctx context.Context, host string) (HostFilesReview, error) {
	host = hostFilesProject(host)
	var empty HostFilesReview
	root, err := safefile.OpenRoot(host)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	e := &sourceEdits{roots: [2]*os.File{root, nil}}
	if err = p.checked(ctx, e); err != nil {
		return empty, err
	}
	if err = p.verifyFiles(e, false); err != nil {
		return empty, err
	}
	if err = p.update().Check(ctx, host); err != nil {
		return empty, err
	}
	stage, err := localStaged(ctx, host, p.Base.Head)
	if err != nil {
		return empty, err
	}
	protected := map[string]bool{}
	byName := map[string]localPath{}
	for _, f := range p.Paths {
		if stage[hostsurface.Key(f.Name)] || hasNestedStore(root, f.Name) {
			return empty, ErrHostFilesChanged
		}
		protected[f.Name] = f.Review
		byName[f.Name] = f
	}
	group, err := reviewGitUpdate(ctx, host, host, forkspace.Identity{}, p.Base.Head, p.Tip, p.Request, "", p.Task.ID, protected)
	if err != nil {
		return empty, err
	}
	if !group.Pending() || len(group.Changes) != len(p.Paths) {
		return empty, ErrHostFilesChanged
	}
	for i := range group.Changes {
		c := &group.Changes[i]
		f, ok := byName[c.Path]
		if !ok {
			return empty, ErrHostFilesChanged
		}
		// The person must see the installed bytes, including any conversion.
		if f.Review || c.CandidateSHA256 != "" || c.BaseSHA256 != "" {
			if c.CandidateSHA256 != f.After.Sum || (f.Review && c.BaseSHA256 != f.Before.Sum) {
				return empty, ErrHostFilesChanged
			}
			c.Mode = f.After.Mode
			c.BaseMode = f.Before.Mode
		}
	}
	if err = group.reviewParents(root); err != nil {
		return empty, err
	}
	if len(orderHostHelpers(group.Changes)) != len(p.Paths) {
		return empty, errors.New("cannot apply the complete task helper group")
	}
	data, err := json.Marshal([]any{"local-task-v1", p.Base, p.Task, p.Draft, p.Tip, p.Request, p.Policy, p.Inputs, p.Paths, group.parents})
	if err != nil {
		return empty, err
	}
	sum := sha256.Sum256(data)
	group.rebase.ReviewDigest = hex.EncodeToString(sum[:])
	if p.Approval != "" && group.Digest() != p.Approval {
		return empty, ErrHostFilesChanged
	}
	return group, nil
}

func localGroups(repo string) ([]HostFilesReview, error) {
	home, err := hostFilesHome(repo)
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var groups []HostFilesReview
	var failed error
	for _, file := range files {
		request := strings.TrimSuffix(strings.TrimPrefix(file.Name(), "local-"), ".json")
		if len(request) != 32 || !lowerHex(request) || file.Name() != filepath.Base(localAnswerName(home, request)) {
			continue
		}
		d, err := readLocalDecision(home, request)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			failed = err
			continue
		}
		if d.Answer != "" {
			continue
		}
		g, err := d.Plan.review(context.Background(), repo)
		if err != nil {
			failed = err
			continue
		}
		groups = append(groups, g)
	}
	return groups, failed
}

func (r HostFilesReview) answerLocal(ctx context.Context, yes bool) (HostFilesResult, error) {
	var result HostFilesResult
	home, err := hostFilesHome(r.Repo)
	if err != nil {
		return result, err
	}
	return result, withHostFilesLock(ctx, home, func() error {
		d, err := readLocalDecision(home, r.rebase.Request)
		if err != nil {
			return err
		}
		if d.Answer != "" || d.Plan.Approval != r.Digest() {
			return ErrHostFilesChanged
		}
		if _, err = d.Plan.review(ctx, r.Repo); err != nil {
			return err
		}
		d.Answer = "no"
		if yes {
			d.Answer = "yes"
		}
		return d.save(home)
	})
}

func (p *localPublication) requestReview(ctx context.Context, e *sourceEdits) error {
	p.Request = randid.Hex(16)
	p.Policy = e.Policy
	p.Inputs = p.inputDigest(e.authority)
	group, err := p.review(ctx, e.roots[0].Name())
	if err != nil {
		return err
	}
	p.Approval = group.Digest()
	return nil
}

func (p *localPublication) authorize(ctx context.Context, e *sourceEdits, home string) error {
	if p.Authorized {
		return nil
	}
	d, err := readLocalDecision(home, p.Request)
	if errors.Is(err, os.ErrNotExist) {
		if _, err = p.review(ctx, e.roots[0].Name()); err != nil {
			return err
		}
		if err = (localDecision{Plan: *p}).save(home); err != nil {
			return err
		}
		return ErrLocalApproval
	}
	if err != nil {
		return err
	}
	if d.Plan.Approval != p.Approval || p.Policy != e.Policy {
		return ErrHostFilesChanged
	}
	switch d.Answer {
	case "":
		if _, err := p.review(ctx, e.roots[0].Name()); err != nil {
			return err
		}
		return ErrLocalApproval
	case "no":
		return ErrLocalDeclined
	case "yes":
	default:
		return ErrHostFilesChanged
	}
	group, err := p.review(ctx, e.roots[0].Name())
	if err != nil {
		return err
	}
	return p.acceptGroup(ctx, group, e)
}

func (p *localPublication) acceptGroup(ctx context.Context, group HostFilesReview, e *sourceEdits) error {
	order := orderHostHelpers(group.Changes)
	if len(group.Changes) != len(p.Paths) || len(order) != len(p.Paths) || len(group.Applicable()) != len(group.Changes) {
		return ErrHostFilesChanged
	}
	files := map[string]localPath{}
	for _, f := range p.Paths {
		files[f.Name] = f
	}
	for i, j := range order {
		c := group.Changes[j]
		f, ok := files[c.Path]
		if !ok {
			return ErrHostFilesChanged
		}
		delete(files, c.Path)
		f.Helpers = c.helpers
		p.Paths[i] = f
	}
	if len(files) != 0 {
		return ErrHostFilesChanged
	}
	if err := p.bindSettingDeletes(ctx, e); err != nil {
		return err
	}
	p.Parents = group.parents
	p.Authorized = true
	return p.save(e)
}

func (p localPublication) checkHelpers(root *os.File, item localPath) error {
	if p.Parents != nil {
		if err := p.Parents.visit(root, HostFileChange{Path: item.Name, helpers: item.Helpers}, checkParent); err != nil {
			return err
		}
	}
	if len(item.Helpers) == 0 {
		return nil
	}
	var changes []HostFileChange
	for _, f := range p.Paths {
		changes = append(changes, HostFileChange{Path: f.Name, CandidateSHA256: f.After.Sum, Mode: f.After.Mode})
	}
	return (HostFileChange{helpers: item.Helpers}).checkHelpers(root, changes)
}

// Compare the host inputs that are outside this transaction. The files
// changed by the transaction itself have per-path before and after checks.
func (p localPublication) inputDigest(policy sourcePolicy) string {
	inputs := maps.Clone(policy.inputs)
	for _, f := range p.Paths {
		delete(inputs, f.Name)
	}
	data, _ := json.Marshal([]any{inputs, policy.profile, policy.private, policy.git, policy.hidden.steps})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Removing an included file also removes the inputs it used to name.
// Predict only that change, before the first write. Record the exact
// graph after each approved deletion so recovery checks the right prefix.
func (p *localPublication) bindSettingDeletes(ctx context.Context, e *sourceEdits) error {
	var snap *filesystemSnapshot
	expected := e.authority
	project := func() []hostGitPath {
		inv := &filesystemInventory{objects: snap.objects, paths: slices.Sorted(maps.Keys(snap.objects))}
		tree := &hostFileTree{root: snap.root, inventory: inv, profile: e.authority.profile, children: map[string]map[string]string{}}
		named := readGitTargets(tree)
		return append(named.resolve(tree), sourceHooks(tree, named).resolve(tree)...)
	}
	for i, f := range p.Paths {
		if !f.Review || f.After.Sum != "" {
			continue
		}
		if !slices.ContainsFunc(e.authority.git, func(use hostGitPath) bool {
			return use.Kind == hostsurface.GitSettingsFile && hostsurface.Key(use.Path) == hostsurface.Key(f.Name)
		}) {
			continue
		}
		if snap == nil {
			var err error
			snap, err = captureRememberedFilesystemSnapshot(ctx, e.roots[0].Name(), e.authority.profile, nil, e.views...)
			if err != nil {
				return err
			}
			if !slices.Equal(project(), expected.git) {
				return ErrHostFilesChanged
			}
			snap.objects = maps.Clone(snap.objects)
			p.DeletionInputs = map[int]string{}
		}
		if len(p.DeletionInputs) >= maxGitIncludeFiles {
			return ErrHostFilesChanged
		}
		delete(snap.objects, f.Name)
		projected := project()
		// A deletion cannot grant a new use, even through another link.
		for _, use := range projected {
			if !slices.Contains(expected.git, use) {
				return ErrHostFilesChanged
			}
		}
		expected.git = projected
		p.DeletionInputs[i+1] = p.inputDigest(expected)
	}
	return nil
}

func (p localPublication) sameInputs(policy sourcePolicy) bool {
	expected := p.Inputs
	if p.Authorized {
		last := 0
		for at, sum := range p.DeletionInputs {
			if at > last && at <= p.Attempted {
				last, expected = at, sum
			}
		}
	}
	return expected != "" && p.inputDigest(policy) == expected
}

func (e *sourceEdits) readPublication() (localPublication, error) {
	var p localPublication
	body, err := forkspace.ReadRecord(filepath.Join(e.stage.Name(), localJournal), "local worker publication", 128<<20)
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal(body, &p); err != nil {
		return p, err
	}
	if p.Request != "" && (len(p.Request) != 32 || !lowerHex(p.Request)) {
		return p, ErrHostFilesChanged
	}
	return p, nil
}

// Retire only a proposal that did not start. An amended commit gets a
// new request even when it changes exactly the same files.
func (e *sourceEdits) retireInvitation(ctx context.Context, p localPublication) error {
	home, err := hostFilesHome(hostFilesProject(e.roots[0].Name()))
	if err != nil {
		return err
	}
	return withHostFilesLock(ctx, home, func() error { return e.removeInvitation(home, p) })
}

func (e *sourceEdits) removeInvitation(home string, p localPublication) error {
	if p.Authorized || p.Phase != "prepared" || p.Attempted != 0 {
		return ErrHostFilesChanged
	}
	if p.Request != "" {
		if err := os.Remove(localAnswerName(home, p.Request)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(e.stage.Name(), localJournal)); err != nil {
		return err
	}
	return e.stage.Sync()
}

// RefreshLocalReview replaces only an unstarted invitation. The reviewed
// base changed, so even an affirmative answer cannot travel with the task.
// This operation never installs files, updates refs or consumes a yes.
func (g *GateCheckout) RefreshLocalReview(ctx context.Context, previous string, replay LocalReplay) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.validateLocked(); err != nil {
		return err
	}
	if g.draft == nil || g.draft.edits == nil || g.worker == nil || g.draft.record.Owner != [2]string{} || replay.tip == "" {
		return ErrHostFilesChanged
	}
	e := g.draft.edits
	home, err := hostFilesHome(hostFilesProject(g.parent))
	if err != nil {
		return err
	}
	return withHostFilesLock(ctx, home, func() error {
		p, err := e.readPublication()
		if err != nil {
			return err
		}
		if p.Task != g.worker.task || p.Draft != g.draft.record.Name || p.Request == "" ||
			p.Authorized || p.Attempted != 0 || p.Phase != "prepared" ||
			(p.Tip != previous && p.Tip != replay.tip) {
			return ErrHostFilesChanged
		}
		d, err := readLocalDecision(home, p.Request)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			if d.Plan.Approval != p.Approval {
				return ErrHostFilesChanged
			}
			if d.Answer == "no" {
				return ErrLocalDeclined
			}
		}
		// A restart may find the new journal before the completion record.
		if p.Tip == replay.tip {
			if _, checkErr := p.review(ctx, g.parent); checkErr != nil {
				return checkErr
			}
			if err == nil {
				return nil
			}
		} else {
			if err == nil {
				if err = os.Remove(localAnswerName(home, p.Request)); err != nil {
					return err
				}
			}
			p, err = g.prepareLocal(ctx, replay.original, replay.kind, replay)
			if err != nil {
				return err
			}
			if p.Request == "" {
				return ErrHostFilesChanged
			}
		}
		return (localDecision{Plan: p}).save(home)
	})
}
