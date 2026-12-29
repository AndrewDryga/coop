package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// sharingChange is the last publication of a session whose project now
// shares other files than its private checkout was made with.
type sharingChange struct {
	before   sourcePolicy
	policy   string // the digest the checkout was opened with
	withheld map[string]bool

	originals string // the ref that keeps the commits as the session made them
	unsigned  int
	tasks     []SharingTask
	offer     *SharedCommits
	settled   bool // OfferCommits decided about them, so nothing publishes later
}

// SharingResult is what a publication under changed sharing rules did.
type SharingResult struct {
	Published bool     // commits, staging or files reached the project
	Hidden    []string // changed files the project does not share
	Added     []string // changed files it shares now, but not when the session started
	Originals string   // the ref with the commits as the session made them, if any was rewritten
	Unsigned  int      // rewritten commits that lost their signature
	Tasks     []SharingTask
	Offer     *SharedCommits
	Refused   string // why OfferCommits failed, set by its caller
}

// SharedCommits are the commits of a session that could not be published,
// without the files that must stay private. The checkout does not open again
// under the new rules, so a person applies them to the project themselves.
// The project's own store has them, at shareableRefs + Tip.
type SharedCommits struct {
	Base, Tip string
	Merges    bool     // some have more than one parent, so they cannot be picked one by one
	Review    []string // changed files that the project's own tools run or read as settings
}

// Commands are what a person runs in the project to read the commits and to
// apply them.
func (o SharedCommits) Commands() (read, apply string) {
	commits := o.Base + ".." + o.Tip
	if o.Merges {
		return "git log -p " + commits, "git merge " + o.Tip
	}
	return "git log -p " + commits, "git cherry-pick " + commits
}

// waitingOffers leaves out the offers whose ref is gone and those the
// project's own branch holds by now. When Git cannot tell, it returns the
// error with every offer that names real commit ids.
func waitingOffers(ctx context.Context, repo string, offers []SharedCommits) ([]SharedCommits, error) {
	offers = slices.DeleteFunc(slices.Clone(offers), func(o SharedCommits) bool {
		return !forkspace.ValidObjectID(o.Base) || !forkspace.ValidObjectID(o.Tip)
	})
	if len(offers) == 0 {
		return nil, nil
	}
	kept, err := forkspace.ObserveGit(ctx, repo, "for-each-ref", "--format=%(refname)", "--no-merged=HEAD", shareableRefs)
	if err != nil {
		return offers, err
	}
	refs := strings.Fields(string(kept))
	return slices.DeleteFunc(offers, func(o SharedCommits) bool { return !slices.Contains(refs, shareableRefs+o.Tip) }), nil
}

// offerRefs returns the refs that still keep an offered commit in the
// project, by the commit, and those that point somewhere else by now.
func offerRefs(ctx context.Context, repo string, offers []SharedCommits) (kept map[string]string, moved []string, err error) {
	kept = map[string]string{}
	for _, o := range offers {
		if forkspace.ValidObjectID(o.Tip) {
			kept[o.Tip] = shareableRefs + o.Tip
		}
	}
	if len(kept) == 0 {
		return kept, nil, nil
	}
	out, err := forkspace.ObserveGit(ctx, repo, "for-each-ref", "--format=%(refname) %(objectname)", shareableRefs)
	if err != nil {
		return nil, nil, err
	}
	now := map[string]string{}
	for line := range strings.Lines(string(out)) {
		ref, at, _ := strings.Cut(strings.TrimSpace(line), " ")
		now[ref] = at
	}
	maps.DeleteFunc(kept, func(tip, ref string) bool {
		if at := now[ref]; at != "" && at != tip {
			moved = append(moved, ref)
		}
		return now[ref] != tip
	})
	return kept, moved, nil
}

// dropOffers removes the refs, each only while it is still at its commit. It
// returns the ones the person moved in the meantime.
func dropOffers(ctx context.Context, repo string, refs map[string]string) (moved []string, err error) {
	for tip, ref := range refs {
		remove := forkspace.GitRefCommand(ctx, repo, "update-ref", "--stdin")
		remove.Stdin = strings.NewReader("delete " + ref + " " + tip + "\n")
		if err := remove.Run(); err != nil {
			left, elsewhere, readErr := offerRefs(ctx, repo, []SharedCommits{{Tip: tip}})
			if readErr != nil || len(left) != 0 {
				return moved, fmt.Errorf("remove %s: %w", ref, err)
			}
			moved = append(moved, elsewhere...)
		}
	}
	return moved, nil
}

// SharingTask is a completion request whose commits lost files.
type SharingTask struct {
	Request  json.RawMessage
	Withheld []string
	Dropped  bool // no commit is left to publish it with, so the task stays open
}

// withheldRefs keeps the session's own commits in its private checkout when
// the published ones leave files out. Each name ends in the original tip, so
// a later change never replaces the only ref to earlier commits.
const withheldRefs = "refs/coop/withheld/"

// shareableRefs keeps SharedCommits in the project, by their tip.
const shareableRefs = "refs/coop/shareable/"

// ChangeSharing makes the next PublishSession publish only what both the
// session's own sharing rules and the project's present ones permit. No
// command may run in the checkout again: it can hold files that the project
// stopped sharing.
func (g *GateCheckout) ChangeSharing() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sharing = &sharingChange{withheld: map[string]bool{}}
}

// SharingResult reports the publication ChangeSharing asked for.
func (g *GateCheckout) SharingResult() SharingResult {
	g.mu.Lock()
	defer g.mu.Unlock()
	var r SharingResult
	s := g.sharing
	if s == nil || s.policy == "" {
		return r
	}
	for _, name := range slices.Sorted(maps.Keys(s.withheld)) {
		if g.draft.edits.authority.carries(name) {
			r.Added = append(r.Added, name)
		} else {
			r.Hidden = append(r.Hidden, name)
		}
	}
	r.Originals, r.Unsigned, r.Tasks, r.Offer = s.originals, s.unsigned, s.tasks, s.offer
	p, err := g.draft.edits.readPublication()
	r.Published = err == nil && p.Phase == "installed" &&
		(p.Tip != p.Base.Head || len(p.Paths) != 0 || p.Staging != nil && p.Staging.Before != p.Staging.After)
	return r
}

// carries reports whether a change to name can be published at all, by
// itself or after a review.
func (p sourcePolicy) carries(name string) bool { return p.allows(name) || p.eligible(name, true) }

func (s *sharingChange) carries(e *sourceEdits, name string) bool {
	return s == nil || s.policy == "" || s.before.carries(name) && e.authority.carries(name)
}

// adoptSharing moves the stopped session to the project's present rules
// before anything is assembled, so a review is bound to them too.
func (g *GateCheckout) adoptSharing(ctx context.Context) error {
	d, e, s := g.draft, g.draft.edits, g.sharing
	if s.settled {
		return errSharingChanged // OfferCommits already decided about these commits
	}
	if s.policy != "" {
		return nil
	}
	now, digest, err := g.presentRules(ctx)
	if err != nil {
		return err
	}
	// Mark the checkout first: a stop at any later point must not leave one
	// that opens for commands under the new rules.
	s.before, s.policy = e.authority, e.Policy
	d.record.Retired = true
	if err := d.write(); err != nil {
		return err
	}
	e.authority, e.Policy = now, digest
	e.openPolicy = e.Policy
	if err := e.save(); err != nil {
		return err
	}
	if err := g.withholdFiles(ctx); err != nil || e.Host.Folder {
		return err
	}
	return g.withholdCommits(ctx)
}

func (g *GateCheckout) presentRules(ctx context.Context) (sourcePolicy, string, error) {
	e := g.draft.edits
	snap, err := captureSourceSnapshot(ctx, g.parent, e.authority.profile, e.views...)
	if err != nil {
		return sourcePolicy{}, "", err
	}
	now, err := sourceRules(snap, e.private)
	return now, sourceAuthority(snap, now), err
}

// withholdFiles notes the changed working files the project stopped sharing.
func (g *GateCheckout) withholdFiles(ctx context.Context) error {
	e, s := g.draft.edits, g.sharing
	files, err := e.census(ctx)
	if err != nil {
		return err
	}
	for name := range e.Common {
		if _, found := files[name]; !found {
			files[name] = [2]sourceStamp{}
		}
	}
	for name := range files {
		if !s.before.carries(name) || e.authority.carries(name) {
			continue
		}
		file, ok := readWorkingSource(e.roots[1], name, false)
		if !ok || !e.untouched(name, file) {
			s.withheld[name] = true
		}
	}
	return nil
}

// OfferCommits brings the commits a failed publication left in the private
// checkout into the project's store as SharedCommits, for SharingResult. It
// must run under the host ref authority window. The project's branch, staging
// and files stay as they are, and so do the private branch, the completion
// requests and the saved rules: the checkout still refuses to open. Its record
// names the commits until a person discards it.
func (g *GateCheckout) OfferCommits(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Only a session's checkout stays until a person discards it.
	if g.sharing == nil || g.sharing.settled || g.draft == nil || g.draft.edits == nil || g.worker == nil || g.worker.session == nil {
		return errNoSavedSession
	}
	e, s, work := g.draft.edits, g.sharing, g.dir
	if e.Host.Folder || e.Host.Unborn {
		return nil // no commit of the project to apply them to
	}
	if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) || e.Follow != nil {
		return causeOr(err, errSavedUpdate) // an unfinished update decides about these commits
	}
	s.settled = true
	if err := g.validateLocked(); err != nil {
		return err
	}
	private, err := observeLocalBase(ctx, work)
	if err != nil {
		return err
	}
	if private.Unborn || private.Branch != e.Host.Branch || private.Head == e.Host.Head {
		return nil
	}
	if s.policy == "" {
		now, _, err := g.presentRules(ctx)
		if err != nil {
			return err
		}
		s.before, s.policy, e.authority = e.authority, e.Policy, now
		if err := g.withholdFiles(ctx); err != nil {
			return err
		}
	}
	adopted, unsigned := s.tasks, s.unsigned
	s.tasks, s.unsigned = nil, 0
	history, err := g.sessionHistory(ctx, private.Head)
	if err != nil {
		return err
	}
	tip, err := g.withholdHistory(ctx, history, map[string]string{})
	if err != nil {
		return err
	}
	s.tasks, s.unsigned = append(adopted, s.tasks...), s.unsigned+unsigned
	if tip == e.Host.Head {
		return nil // every commit changed private files only
	}
	if tip != private.Head && s.originals == "" {
		ref := withheldRefs + private.Head
		if err := forkspace.GitRefCommand(ctx, work, "update-ref", ref, private.Head).Run(); err != nil {
			return err
		}
		s.originals = ref
	}
	offer, payloads, err := g.checkOffer(ctx, tip)
	if err != nil {
		return err
	}
	for commit, names := range payloads {
		if _, err := forkspace.PublishChangedLFS(ctx, work, g.parent, commit, names); err != nil {
			return err
		}
	}
	if err := forkspace.ImportIsolatedObjects(ctx, work, g.parent, tip); err != nil {
		return err
	}
	// Name them first: a stop before the notice must not leave a ref that
	// nothing lists or removes.
	if r := &g.draft.record; !slices.ContainsFunc(r.Offers, func(o SharedCommits) bool { return o.Tip == tip }) {
		r.Offers = append(slices.Clone(r.Offers), *offer)
		if err := g.draft.write(); err != nil {
			return err
		}
	}
	if err := forkspace.GitRefCommand(ctx, g.parent, "update-ref", shareableRefs+tip, tip).Run(); err != nil {
		return err
	}
	s.offer = offer
	if g.draft.record.Held == nil {
		return nil
	}
	held := *g.draft.record.Held
	held.Offer = tip
	g.draft.record.Held = &held
	return g.draft.write()
}

// checkOffer holds every commit up to tip to what a publication accepts. A
// person applies them with Git alone, which would also install a link, a
// module or two names for one file. It returns the files each commit has.
func (g *GateCheckout) checkOffer(ctx context.Context, tip string) (*SharedCommits, map[string]map[string]bool, error) {
	e, s, work := g.draft.edits, g.sharing, g.dir
	offer := &SharedCommits{Base: e.Host.Head, Tip: tip}
	payloads, review, budget, changes := map[string]map[string]bool{}, map[string]bool{}, sourceFileBudget, 0
	names := map[string]map[string]bool{} // by the key two spellings share
	err := e.visitSessionTrees(ctx, tip, forkspace.ReviewedIndexUpdate{}, func(before, after string) error {
		payloads[after] = map[string]bool{}
		return forkspace.VisitTreeDelta(ctx, work, before, after, func(header, name string) error {
			fields, err := sessionChange(header, name)
			if err != nil {
				return err
			}
			if changes++; changes > 100000 {
				return errors.New("the session's commits change too many files")
			}
			if !s.carries(e, name) || hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) {
				return fmt.Errorf("kept %q in the private session", name)
			}
			protected := !s.before.allows(name) || !e.authority.allows(name)
			if _, err := checkoutVersion(ctx, work, fields[3], name, fields[1], &budget, protected); err != nil {
				return fmt.Errorf("kept %q in the private session: %w", name, err)
			}
			if protected {
				review[name] = true
			}
			key := hostsurface.Key(name)
			if names[key] == nil {
				names[key] = map[string]bool{}
			}
			names[key][name] = true
			if fields[1] != "000000" {
				payloads[after][name] = true
			}
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	// The project can already have another spelling of a file they add.
	tracked, err := forkspace.ObserveGit(ctx, work, "ls-tree", "-r", "-z", "--name-only", e.Host.Head)
	if err != nil {
		return nil, nil, err
	}
	for name := range strings.SplitSeq(string(tracked), "\x00") {
		if group := names[hostsurface.Key(name)]; group != nil {
			group[name] = true
		}
	}
	for _, group := range names {
		if len(group) == 1 {
			continue
		}
		spelled := slices.Sorted(maps.Keys(group))
		had, err := e.spellings(ctx, e.Host.Head, spelled)
		if err != nil {
			return nil, nil, err
		}
		for commit := range payloads {
			if has, err := e.spellings(ctx, commit, spelled); err != nil || has > max(had, 1) {
				return nil, nil, causeOr(err, fmt.Errorf("a commit has two spellings of %q", spelled[0]))
			}
		}
	}
	merges, err := forkspace.ObserveGit(ctx, work, "rev-list", "--min-parents=2", "--max-count=1", tip, "^"+e.Host.Head)
	if err != nil {
		return nil, nil, err
	}
	offer.Merges, offer.Review = len(bytes.TrimSpace(merges)) != 0, slices.Sorted(maps.Keys(review))
	return offer, payloads, nil
}

// settleSharing puts the old digest back once nothing is left to finish.
// The checkout then opens again only if the project restores its old rules.
func (g *GateCheckout) settleSharing() error {
	d, s := g.draft, g.sharing
	if s == nil || s.policy == "" {
		return nil
	}
	p, err := d.edits.readPublication()
	if err == nil && (p.Phase != "installed" || !p.tasksFinished()) {
		return nil // a review or an interrupted update still needs the new rules
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.edits.Policy = s.policy
	if err := d.edits.save(); err != nil {
		return err
	}
	d.record.Retired = false
	return d.write()
}

// withhold returns the rows that give tree the version base has of every
// file that must stay private, and how many other files differ.
func (g *GateCheckout) withhold(ctx context.Context, base, tree string) (rows []byte, kept int, err error) {
	err = forkspace.VisitTreeDelta(ctx, g.dir, base, tree, func(header, name string) error {
		fields := strings.Fields(header)
		if len(fields) != 5 || kept+len(g.sharing.withheld) >= 100000 {
			return ErrHostFilesChanged
		}
		if g.sharing.carries(g.draft.edits, name) {
			kept++
			return nil
		}
		g.sharing.withheld[name] = true
		rows = fmt.Appendf(rows, "%s %s\t%s\x00", strings.TrimPrefix(fields[0], ":"), fields[2], name)
		return nil
	})
	return rows, kept, err
}

func (g *GateCheckout) withoutWithheld(ctx context.Context, base, tree string) (string, error) {
	rows, kept, err := g.withhold(ctx, base, tree)
	if err != nil || len(rows) == 0 {
		return tree, err
	}
	next, err := forkspace.ReplaceTreeEntries(ctx, g.dir, tree, rows)
	if err != nil {
		return "", err
	}
	// Bringing a file back can remove another one that took its folder's name.
	if rows, left, err := g.withhold(ctx, base, next); err != nil || len(rows) != 0 || left != kept {
		return "", errors.Join(err, errors.New("the files the project stopped sharing cannot be separated from the session's commits"))
	}
	return next, nil
}

// withholdCommits rewrites the session's commits and staging without the
// files that must stay private. The working files are not touched.
func (g *GateCheckout) withholdCommits(ctx context.Context) error {
	d, e, work := g.draft, g.draft.edits, g.dir
	private, err := observeLocalBase(ctx, work)
	if err != nil || private.Branch != e.Host.Branch {
		return errors.Join(err, errors.New("the session changed branches"))
	}
	// An unborn branch has no commit to name yet.
	tip, commits := private.Head, map[string]string{}
	if !private.Unborn && private.Head != e.Host.Head {
		history, err := g.sessionHistory(ctx, private.Head)
		if err != nil {
			return err
		}
		if tip, err = g.withholdHistory(ctx, history, commits); err != nil {
			return err
		}
	}
	index, err := forkspace.CapturePrivateIndex(ctx, work, nil)
	if err != nil {
		return err
	}
	staged, err := g.withoutWithheld(ctx, d.record.InitialIndex, index)
	if err != nil {
		return err
	}
	if tip == private.Head && staged == index {
		return nil
	}
	if e.Host.Unborn && tip == e.Host.Head {
		return errors.New("the project no longer shares any file of the session's commits")
	}
	if tip != private.Head {
		ref := withheldRefs + private.Head
		if err := forkspace.GitRefCommand(ctx, work, "update-ref", ref, private.Head).Run(); err != nil {
			return err
		}
		g.sharing.originals = ref
	}
	if staged != index {
		generation, err := forkspace.IndexGeneration(ctx, work)
		if err != nil {
			return err
		}
		same := func() bool {
			now, err := observeLocalBase(ctx, work)
			return err == nil && now == private
		}
		if err := (forkspace.ReviewedIndexUpdate{Before: index, After: staged}).Apply(ctx, work, generation, same); err != nil {
			return err
		}
	}
	if tip == private.Head {
		return nil
	}
	if err := e.retargetTasks(commits); err != nil {
		return err
	}
	return forkspace.GitRefCommand(ctx, work, "update-ref", "--no-deref", private.Branch, tip, private.Head).Run()
}

// sessionHistory lists the session's commits up to tip, each with its parents.
func (g *GateCheckout) sessionHistory(ctx context.Context, tip string) ([]string, error) {
	host := g.draft.edits.Host
	args := []string{"rev-list", "--reverse", "--topo-order", "--parents", "--max-count=4097", tip}
	if !host.Unborn {
		args = append(args, "^"+host.Head)
	}
	history, err := forkspace.ObserveGit(ctx, g.dir, args...)
	return strings.Split(strings.TrimSpace(string(history)), "\n"), err
}

// withholdHistory writes the commits again and returns the new tip. A commit
// with nothing left is dropped, and commits does not name it: a completion
// request made there finds no published work and leaves its task open.
func (g *GateCheckout) withholdHistory(ctx context.Context, rows []string, commits map[string]string) (string, error) {
	e, work := g.draft.edits, g.dir
	if len(rows) > 4096 {
		return "", errors.New("the session has too many commits")
	}
	base := e.Host.Head
	placed, tip := map[string]string{base: base}, base
	history, lost, dropped := map[string][]string{}, map[string][]string{}, map[string]bool{}
	for _, line := range rows {
		row := strings.Fields(line)
		if len(row) == 0 {
			continue
		}
		original, parents := row[0], row[1:]
		history[original] = parents
		old, err := treeOf(ctx, work, original)
		if err != nil {
			return "", err
		}
		tree, err := g.withoutWithheld(ctx, base, old)
		if err != nil {
			return "", err
		}
		if tree != old {
			if lost[original], err = g.commitWithheld(ctx, original, parents); err != nil {
				return "", err
			}
		}
		moved, empty := false, false
		var next []string
		for _, parent := range parents {
			at, found := placed[parent]
			if !found {
				return "", errors.New("session history does not descend from the captured checkout")
			}
			moved = moved || at != parent
			if len(parents) == 1 && tree != old {
				was, err := treeOf(ctx, work, parent)
				if err != nil {
					return "", err
				}
				empty = was == old // the agent made it so, and it stays
			}
			// A first commit whose files all stayed private leaves no parent.
			if at != base || !e.Host.Unborn {
				next = append(next, at)
			}
		}
		if tree == old && !moved {
			placed[original], tip = original, original
			continue
		}
		if len(parents) < 2 && tree != old && !empty {
			before := base
			if len(next) == 1 {
				before = next[0]
			}
			if before, err = treeOf(ctx, work, before); err != nil {
				return "", err
			}
			if tree == before {
				tip = base
				if len(next) == 1 {
					tip = next[0]
				}
				placed[original], dropped[original] = tip, true
				continue
			}
		}
		raw, err := forkspace.ObserveGit(ctx, work, "cat-file", "commit", original)
		if err != nil {
			return "", err
		}
		header, body, signed, err := carriedHeaders(raw, len(parents))
		if err != nil {
			return "", err
		}
		if signed {
			g.sharing.unsigned++
		}
		object := fmt.Appendf(nil, "tree %s\n", tree)
		for _, parent := range next {
			object = fmt.Appendf(object, "parent %s\n", parent)
		}
		object = fmt.Appendf(object, "%s\n\n%s", header, body)
		if tip, err = writeObject(ctx, work, "commit", object); err != nil {
			return "", err
		}
		placed[original], commits[original] = tip, tip
	}
	return tip, g.noteTasks(history, lost, dropped)
}

// carriedHeaders returns the lines a rewritten commit keeps after its tree
// and parents, and whether it had a signature. That signed the old content,
// so it is dropped. A header with another meaning, such as a merged tag,
// cannot be judged here.
func carriedHeaders(raw []byte, parents int) (header, body []byte, signed bool, err error) {
	headers, body, ok := bytes.Cut(raw, []byte("\n\n"))
	lines := bytes.Split(headers, []byte("\n"))
	refused := errors.New("a session commit has headers that cannot be carried over")
	if !ok || len(lines) < parents+3 || !bytes.HasPrefix(lines[parents+1], []byte("author ")) || !bytes.HasPrefix(lines[parents+2], []byte("committer ")) {
		return nil, nil, false, refused
	}
	kept, signature := slices.Clone(lines[parents+1:parents+3]), false
	for _, line := range lines[parents+3:] {
		switch name, _, _ := bytes.Cut(line, []byte(" ")); {
		case string(name) == "encoding":
			kept, signature = append(kept, line), false
		case string(name) == "gpgsig" || string(name) == "gpgsig-sha256":
			signed, signature = true, true
		case len(name) == 0 && signature: // the signature's next line
		default:
			return nil, nil, false, refused
		}
	}
	return bytes.Join(kept, []byte("\n")), body, signed, nil
}

// commitWithheld lists the files that must stay private and that this commit
// itself changed. A merge changed one only if it differs from every parent.
func (g *GateCheckout) commitWithheld(ctx context.Context, commit string, parents []string) ([]string, error) {
	if len(parents) == 0 {
		parents = []string{g.draft.edits.Host.Head}
	}
	changed := map[string]int{}
	for _, parent := range parents {
		err := forkspace.VisitTreeDelta(ctx, g.dir, parent, commit, func(_, name string) error {
			if !g.sharing.carries(g.draft.edits, name) {
				changed[name]++
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	maps.DeleteFunc(changed, func(_ string, n int) bool { return n != len(parents) })
	return slices.Sorted(maps.Keys(changed)), nil
}

// noteTasks finds the completion requests whose commits lost files. A
// request covers the commits made since the one before it.
func (g *GateCheckout) noteTasks(history, lost map[string][]string, dropped map[string]bool) error {
	requests, err := g.draft.edits.sessionTasks()
	if err != nil {
		return err
	}
	for _, request := range requests {
		var at struct{ Head string }
		if json.Unmarshal(request, &at) != nil {
			continue
		}
		withheld := map[string]bool{}
		for next := []string{at.Head}; len(next) != 0; {
			commit := next[len(next)-1]
			next = next[:len(next)-1]
			for _, name := range lost[commit] {
				withheld[name] = true
			}
			next = append(next, history[commit]...)
			delete(history, commit)
			delete(lost, commit)
		}
		if len(withheld) != 0 || dropped[at.Head] {
			g.sharing.tasks = append(g.sharing.tasks, SharingTask{request, slices.Sorted(maps.Keys(withheld)), dropped[at.Head]})
		}
	}
	return nil
}
