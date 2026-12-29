package box

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// SessionFollowHeld means the project branch moved and the session's own
// commits cannot be carried onto it without a person or the agent choosing.
// Nothing in either checkout changed.
type SessionFollowHeld struct {
	Path, Reason string
	// Rebase is set when the session's agent can fit its commits onto
	// SessionProjectRef itself.
	Rebase       bool
	TasksPending bool
}

func (err *SessionFollowHeld) Error() string {
	if err.Path == "" {
		return "the project branch changed and " + err.Reason
	}
	return fmt.Sprintf("the project branch changed and %q %s", err.Path, err.Reason)
}

func (err *SessionFollowHeld) Unwrap() error { return errHostBranchMoved }

// SessionProjectRef names the project's commit inside a private checkout
// whose session could not follow it, so its agent can rebase onto it.
const SessionProjectRef = "refs/coop/project"

type followPath struct {
	Name string
	Git  []string `json:",omitempty"` // its names in Git, when Name is not the only one
	// The project's committed versions at the old and the new base.
	Before, After sourceVersion
	// Plain files can be compared and brought over. Everything else only
	// changes the private index.
	Plain, Review bool
	// Session is set when the session's own commits leave this file
	// different from the project's: Tip is its version at the new private
	// tip, in the blob Object, and Mine its version at the old one.
	Session   bool `json:",omitempty"`
	Mine, Tip sourceVersion
	Object    string `json:",omitempty"`
}

// sessionFollow is the journal of one move of a stopped session checkout
// from the commit it was lent at to the project's current commit. It is
// saved before the private checkout changes and removed with the last write.
type sessionFollow struct {
	Host      localGitBase
	From, Tip string // the private branch before and after
	Initial   string // the lent index carried to the new base
	Index     string // the private index generation the update expects
	Paths     []followPath
	Names     []string // paths whose private index entries change
	// Old private commits and the ones that replace them, for task
	// completion requests bound to a commit.
	Commits map[string]string `json:",omitempty"`
}

// followSession makes a stopped session checkout continue from the
// project's current commit. Another agent or the person committing on the
// same branch is ordinary work in a shared folder: carry the session's own
// commits onto the new tip and bring the project's committed files over,
// then publish through the normal path. Only an overlapping change holds.
func (g *GateCheckout) followSession(ctx context.Context) error {
	e := g.draft.edits
	if e.Host.Folder {
		return nil
	}
	for range 4 {
		if e.Follow == nil {
			now, err := observeLocalBase(ctx, g.parent)
			if err != nil {
				return err
			}
			if now == e.Host {
				return nil
			}
			if err := g.planFollow(ctx, now); err != nil {
				return err
			}
		}
		if err := g.finishFollow(ctx); err != nil && !errors.Is(err, errFollowAgain) {
			return err
		}
	}
	return &SessionFollowHeld{Reason: "keeps changing"}
}

// errFollowAgain reports a plan that was given up before the private
// checkout's Git state moved, because the project moved once more.
var errFollowAgain = errors.New("the project moved during the follow")

// dropFollow gives a plan up while the private branch is still where the
// plan found it. The checkout stays usable and the next attempt plans anew.
func (e *sourceEdits) dropFollow(reason error) error {
	e.Follow = nil
	if err := e.save(); err != nil {
		return err
	}
	return reason
}

const followDirty = "has changes the session has not committed and changed in the project"

func (g *GateCheckout) planFollow(ctx context.Context, now localGitBase) error {
	d, e := g.draft, g.draft.edits
	host, work := g.parent, g.dir
	hold := func(path, reason string) error { return &SessionFollowHeld{Path: path, Reason: reason} }
	rebase := func(path, reason string) error { return &SessionFollowHeld{Path: path, Reason: reason, Rebase: true} }
	if now.Folder || now.Unborn || e.Host.Unborn || now.Checkout != e.Host.Checkout || now.Branch != e.Host.Branch {
		return hold("", "the project is on another branch")
	}
	if err := forkspace.CheckGitPublication(host); err != nil {
		return err
	}
	private, err := observeLocalBase(ctx, work)
	if err != nil || private.Unborn || private.Branch != e.Host.Branch {
		return errors.Join(err, hold("", "the session is on another branch"))
	}
	if !forkspace.ValidObjectID(d.record.InitialIndex) {
		return ErrHostFilesChanged
	}
	before, target, from := e.Host.Head, now.Head, private.Head
	if err := forkspace.GitFetchPinnedContext(ctx, host, work, target); err != nil {
		return err
	}
	f := sessionFollow{Host: now, From: from, Commits: map[string]string{before: target}}
	if f.Tip, err = replaySession(ctx, work, before, target, from, f.Commits); err != nil {
		return err
	}
	tip := f.Tip
	// A manual rebase leaves no replay mapping. Only follow a replacement
	// that includes the requested work. A reset can also drop the commit.
	requests, err := e.sessionTasks()
	if err != nil {
		return err
	}
	for _, request := range requests {
		var task struct{ Head string }
		if json.Unmarshal(request, &task) != nil || !forkspace.ValidObjectID(task.Head) || f.Commits[task.Head] != "" {
			continue
		}
		if tip != target && replacedTaskCommit(ctx, work, before, task.Head, tip) {
			f.Commits[task.Head] = tip
		}
	}
	var conflict string
	if f.Initial, conflict, err = mergeTrees(ctx, work, before, d.record.InitialIndex, target); err != nil {
		return err
	}
	if conflict != "" {
		return hold(conflict, "was staged when the session started")
	}
	// The person can have replaced the session's last commit, and Git then
	// removed it. The comparison reads the project's own store, so put it back.
	if _, err := forkspace.ObserveGit(ctx, host, "cat-file", "-e", before+"^{commit}"); errors.As(err, new(*exec.ExitError)) && ctx.Err() == nil {
		if err := forkspace.GitFetchPinnedContext(ctx, work, host, before); err != nil {
			return err
		}
	}
	budget := sourceFileBudget
	changes, clash, err := e.treeChanges(ctx, host, before, target)
	if errors.Is(err, errInvalidPaths) {
		return errors.Join(ErrHostFilesChanged, err)
	}
	if err != nil {
		return err
	}
	if clash != "" {
		return errors.Join(ErrHostFilesChanged, twoSpellings(clash))
	}
	for _, change := range changes {
		name := change.Name
		if hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) {
			return hold(name, "is inside another repository")
		}
		item := followPath{Name: name, Git: change.names()}
		eligible := true
		for _, at := range change.Git {
			item.Review = item.Review || !e.authority.allows(at)
			eligible = eligible && (e.authority.allows(at) || e.authority.eligible(at, true))
		}
		if eligible {
			old, oldErr := checkoutVersion(ctx, host, change.Old.ID, change.was(), cmp.Or(change.Old.Mode, "000000"), &budget, item.Review)
			next, nextErr := checkoutVersion(ctx, host, change.New.ID, change.now(), cmp.Or(change.New.Mode, "000000"), &budget, item.Review)
			if oldErr == nil && nextErr == nil {
				item.Before, item.After, item.Plain = old, next, true
			}
		}
		f.Paths = append(f.Paths, item)
	}
	slices.SortStableFunc(f.Paths, func(a, b followPath) int { return removalsFirst(a.After, b.After) })
	removed := map[string]bool{}
	for _, item := range f.Paths {
		removed[item.Name] = item.Plain && item.After.Sum == ""
	}
	for _, item := range f.Paths {
		if item.Plain && item.After.Sum != "" && item.Before.Sum == "" && holdsFolder(e.roots[1], item.Name) {
			if _, err := e.emptyFolders(e.roots[1], item.Name, removed); err != nil {
				return rebase(item.Name, "is a folder with other files here and became a file in the project")
			}
		}
	}
	hidden := shadowpath.NewDecider(host)
	session := map[string]bool{} // what the session's commits change
	index := map[string]int{}
	for i, item := range f.Paths {
		index[item.Name] = i
	}
	// What the session's commits change on top of the project, then what
	// carrying them over changed in the session's own tree.
	for _, side := range []string{target, from} {
		if side == tip {
			continue
		}
		// Two names left in the session's own tree stay two files here.
		// Publication then refuses them.
		changes, _, err := e.treeChanges(ctx, work, side, tip)
		if errors.Is(err, errInvalidPaths) {
			return errors.Join(ErrHostFilesChanged, err)
		}
		if err != nil {
			return err
		}
		for _, change := range changes {
			name := change.Name
			review := slices.ContainsFunc(change.Git, func(at string) bool { return !e.authority.allows(at) })
			old, oldErr := checkoutVersion(ctx, work, change.Old.ID, change.was(), cmp.Or(change.Old.Mode, "000000"), &budget, review)
			next, nextErr := checkoutVersion(ctx, work, change.New.ID, change.now(), cmp.Or(change.New.Mode, "000000"), &budget, review)
			if side == from {
				// Only the index entry moves here. A link or a module
				// would stay behind in the session's files and look like
				// its own change. Its agent's Git can move those.
				for _, file := range []gitFile{change.Old, change.New} {
					if file.ID != "" && file.Mode != "100644" && file.Mode != "100755" {
						return rebase(name, "is a link or a module that changed in the project")
					}
				}
				if f.Names = append(f.Names, change.Git...); len(f.Names) > 100000 {
					return ErrHostFilesChanged
				}
				// The index entry moves without the file. A file with an edit
				// the session has not committed would then show the project's
				// change as its own removal, and the next commit would undo it.
				skip, hideErr := hidden(name)
				if file, ok := readWorkingSource(e.roots[1], name, review); ok && oldErr == nil && nextErr == nil && hideErr == nil && !skip {
					// Besides a clean file, only one the session's commits
					// leave alone may differ: when it is what the project
					// folder shows, or the person's own edit not yet resent.
					now, common, key := workingVersion(file), e.Common[name], hostsurface.Key(name)
					outside := e.Outside[key] || e.Outside[name]
					shared, ok := e.readProject(name, review)
					same := ok && file.matches(shared.sha256, shared.mode) || outside && file.matches(common.Sum, common.Mode)
					if !now.matchesGit(old) && !now.matchesGit(next) && (session[key] || !same) {
						return rebase(name, followDirty)
					}
				}
			} else if session[hostsurface.Key(name)] = true; len(f.Paths) != 0 && slices.ContainsFunc(change.Git, func(at string) bool { return path.Base(at) == ".gitattributes" }) {
				// Git reads merge rules from the trees it merges. The
				// session's own rules must not decide how its commits meet
				// the project's.
				return rebase(name, "sets merge rules in the session's commits")
			}
			i, found := index[name]
			if !found || !f.Paths[i].Plain {
				continue
			}
			item := &f.Paths[i]
			switch {
			case oldErr != nil || nextErr != nil:
				item.Plain = false
			case side == target:
				item.Session, item.Mine, item.Tip, item.Object = true, next, next, change.New.ID
			case item.Session:
				item.Mine = old
			}
		}
	}
	if len(f.Names) != 0 {
		if err := (forkspace.ReviewedIndexUpdate{Before: from, After: tip}).Check(ctx, work); err != nil {
			return errors.Join(rebase("", "the session staged a file that the project changed"), err)
		}
		if f.Index, err = forkspace.IndexGeneration(ctx, work); err != nil {
			return err
		}
	}
	// Never re-enable live writes for private staging that paused the
	// watcher before the project moved.
	if base, err := forkspace.ObserveSourceBase(ctx, work); err != nil {
		return err
	} else if e.Git[1] != base {
		e.Git[1] = ""
	}
	e.Follow = &f
	if err := e.save(); err != nil {
		e.Follow = nil
		return err
	}
	return nil
}

// finishFollow can run again after any interruption. Every step first
// checks whether it already happened.
func (g *GateCheckout) finishFollow(ctx context.Context) error {
	d, e := g.draft, g.draft.edits
	host, work := g.parent, g.dir
	f := e.Follow
	private, err := observeLocalBase(ctx, work)
	if err != nil {
		return err
	}
	if private.Branch != f.Host.Branch || private.Head != f.Tip && private.Head != f.From {
		// The session moved its branch during an unfinished follow. The
		// plan no longer describes it. Plan again from where it is now.
		return e.dropFollow(errFollowAgain)
	}
	unmoved := private.Head == f.From && f.From != f.Tip
	if forkspace.CheckGitPublication(host) != nil || forkspace.CheckGitPublication(work) != nil {
		return ErrHostFilesChanged
	}
	// The project may have moved again. Its files are then no longer
	// the ones this journal names, and the next follow brings them.
	current := func(ctx context.Context) bool {
		now, err := observeLocalBase(ctx, host)
		return err == nil && now == f.Host && forkspace.CheckGitPublication(host) == nil && forkspace.CheckGitPublication(work) == nil
	}
	hidden := shadowpath.NewDecider(host)
	read := func(item followPath) (src, dst hostFileState, ok bool) {
		src, found := e.readProject(item.Name, item.Review)
		dst, ok = readWorkingSource(e.roots[1], item.Name, item.Review)
		return src, dst, found && ok
	}
	// Bring over only a file the session left alone and the person has
	// not edited since committing it. The live watcher keeps both sides
	// of every other difference, exactly as it does between commits. A
	// file that cannot be written now is left to the watcher too.
	for _, item := range f.Paths {
		src, dst, ok := read(item)
		if !item.Plain || !ok || !workingVersion(src).matchesGit(item.After) || dst.matches(src.sha256, src.mode) {
			continue
		}
		if !current(ctx) {
			if unmoved && ctx.Err() == nil {
				return e.dropFollow(errFollowAgain)
			}
			continue
		}
		if skip, err := hidden(item.Name); skip || err != nil || hasNestedStore(e.roots[0], item.Name) || hasNestedStore(e.roots[1], item.Name) {
			continue
		}
		if item.Session {
			// The session's commits change this file. Its copy stays, and
			// publication carries it to the project. A copy still at the
			// old private commit becomes the merged file.
			if item.Tip.Sum == "" || workingVersion(dst).matchesGit(item.Tip) || !workingVersion(dst).matchesGit(item.Mine) {
				continue
			}
			var merged bytes.Buffer
			if forkspace.ObserveCheckoutBlob(ctx, work, item.Object, item.Name, &merged) != nil {
				continue
			}
			mode := dst.mode
			if mode&0100 != item.Tip.Mode&0100 {
				mode = item.Tip.Mode
			}
			err = replaceFileAt(e.roots[1], e.stage, nil, item.Name, merged.Bytes(), mode, hostFileInstall{expected: dst.sha256, expectedMode: dst.mode})
		} else if common := e.Common[item.Name]; dst.matches(common.Sum, common.Mode) {
			err = e.transfer(ctx, 1, item.Name, src, dst, nil, current)
		} else {
			continue
		}
		// The file would stay behind its index entry. Before the branch
		// moves that is still a choice for the session's agent.
		if err != nil && unmoved && ctx.Err() == nil {
			if !current(ctx) {
				return e.dropFollow(errFollowAgain)
			}
			return e.dropFollow(&SessionFollowHeld{Path: item.Name, Reason: "changed in the project and could not be brought into the session", Rebase: true})
		}
	}
	folders := map[string]bool{}
	for _, item := range f.Paths {
		if item.Git != nil && item.Plain && !item.Review {
			e.respellAll(item.Name, folders, e.authority.allows, func() bool { return current(ctx) })
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publishStep("follow-files", nil, ""); err != nil {
		return err
	}
	if len(f.Names) != 0 {
		update := forkspace.ReviewedIndexUpdate{Before: f.From, After: f.Tip}
		applied, err := update.Applied(ctx, work, f.Names)
		if err == nil && !applied {
			// Apply holds the index lock here, so only the branch can be checked.
			same := func() bool {
				now, err := observeLocalBase(ctx, work)
				return err == nil && now == private
			}
			err = update.Apply(ctx, work, f.Index, same)
		}
		if err != nil {
			if ctx.Err() != nil || private.Head == f.Tip {
				return err
			}
			// Nothing in Git moved yet. Give the plan up so the checkout
			// stays usable, and say why it could not follow.
			return e.dropFollow(&SessionFollowHeld{Reason: "the session's staging area could not follow: " + err.Error(), Rebase: true})
		}
	}
	if err := publishStep("follow-index", nil, ""); err != nil {
		return err
	}
	if private.Head != f.Tip {
		if err := forkspace.GitRefCommand(ctx, work, "update-ref", "--no-deref", f.Host.Branch, f.Tip, f.From).Run(); err != nil {
			return err
		}
	}
	if err := publishStep("follow-branch", nil, ""); err != nil {
		return err
	}
	if err := e.retargetTasks(f.Commits); err != nil {
		return err
	}
	staged, err := localStaged(ctx, host, f.Host.Head)
	if err != nil {
		return err
	}
	for _, item := range f.Paths {
		if !item.Plain {
			continue
		}
		src, dst, ok := read(item)
		if !ok {
			continue
		}
		committed := workingVersion(src).matchesGit(item.After)
		// The person's own edit stays protected until all of it is
		// committed. Staging or more typing keeps the file theirs. The
		// session's commit can hold a part of it the person left out, so a
		// file both committed also needs their whole version in their commit.
		if key := hostsurface.Key(item.Name); !staged[key] && (!item.Session && committed ||
			item.Session && (committed || workingVersion(src).matchesGit(item.Tip)) && !e.ownersPart(item)) {
			for _, name := range []string{key, item.Name} {
				delete(e.Outside, name)
				delete(e.Received, name)
				delete(e.LeftOut, name)
			}
		} else if item.Session && e.ownersPart(item) {
			if e.LeftOut == nil {
				e.LeftOut = map[string]bool{}
			}
			e.LeftOut[item.Name] = true
		}
		// A file that was clean when the session started, or whose earlier
		// edit the person has now committed, is clean at the new base too.
		if original := e.Original[item.Name]; original.matchesGit(item.Before) || original.matchesGit(item.After) {
			setVersion(e.Original, item.Name, item.After)
		}
		if dst.matches(src.sha256, src.mode) || item.Session && committed && workingVersion(dst).matchesGit(item.Tip) {
			setVersion(e.Common, item.Name, workingVersion(src))
		}
	}
	maps.Copy(e.Outside, staged)
	for i, root := range e.roots {
		if i == 1 && e.Git[i] == "" {
			// Keep the checkpoint due, but compare live editor saves at
			// the new common ancestor, including after a crash and reopen.
			if editorKind(d.record.Session.Kind) {
				_, e.Index[i], err = forkspace.ObserveSourceIndexChange(ctx, root.Name(), "", f.Host.Head)
				if err != nil {
					return err
				}
			}
			continue
		}
		e.Git[i], e.Index[i], err = forkspace.ObserveSourceIndex(ctx, root.Name())
		if err != nil {
			return err
		}
	}
	// The draft record is checked against this base when the checkout
	// opens. The journal stays until both files agree.
	e.Host = f.Host
	if err := e.save(); err != nil {
		return err
	}
	if err := publishStep("follow-host", nil, ""); err != nil {
		return err
	}
	d.record.Base, d.record.InitialIndex = f.Host.Head, f.Initial
	e.bases.initialIndex = f.Initial
	d.record.EditorHold, d.record.HeldFile = "", ""
	if err := d.write(); err != nil {
		return err
	}
	if err := publishStep("follow-record", nil, ""); err != nil {
		return err
	}
	e.Follow = nil
	return e.save()
}

// ownersPart reports whether the project's commit may lack a part of what
// the session received from the project folder. A commit of a version the
// session's save made of it there has everything the folder showed.
func (e *sourceEdits) ownersPart(item followPath) bool {
	versions := e.Received[item.Name]
	if len(versions) == 0 {
		versions = []sourceVersion{e.Original[item.Name]}
	}
	return !versions[0].matchesGit(item.Before) &&
		!slices.ContainsFunc(versions, func(v sourceVersion) bool { return v.matchesGit(item.After) })
}

// Reapplying the session's work up to the requested commit must leave
// the new tip unchanged. An unreadable, empty or unrelated commit is not
// evidence of a replacement. Leave its original binding for the host.
func replacedTaskCommit(ctx context.Context, repo, before, head, tip string) bool {
	_, err := forkspace.ObserveGit(ctx, repo, "merge-base", "--is-ancestor", head, tip)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return false
	}
	if _, err := forkspace.ObserveGit(ctx, repo, "merge-base", "--is-ancestor", before, head); err != nil {
		return false
	}
	base, err := treeOf(ctx, repo, before)
	if err != nil {
		return false
	}
	old, err := treeOf(ctx, repo, head)
	if err != nil || base == old {
		return false
	}
	current, err := treeOf(ctx, repo, tip)
	if err != nil {
		return false
	}
	merged, conflict, err := mergeTreeIDs(ctx, repo, [3]string{base, current, old})
	return err == nil && conflict == "" && merged == current
}

// A completion request names the private commit it was made at. Point it
// at the commit that replaced that one, so the published history contains it.
func (e *sourceEdits) retargetTasks(commits map[string]string) error {
	requests, err := e.sessionTasks()
	if err != nil || len(requests) == 0 {
		return err
	}
	changed := false
	for i, request := range requests {
		var fields map[string]json.RawMessage
		var head string
		if json.Unmarshal(request, &fields) != nil || json.Unmarshal(fields["Head"], &head) != nil {
			continue
		}
		next, found := commits[head]
		if !found || next == head {
			continue
		}
		if fields["Head"], err = json.Marshal(next); err != nil {
			return err
		}
		if requests[i], err = json.Marshal(fields); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	data, err := json.Marshal(requests)
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(filepath.Join(e.stage.Name(), sessionTasksFile), data, 0600)
}

func workingVersion(file hostFileState) sourceVersion {
	if !file.exists {
		return sourceVersion{}
	}
	return sourceVersion{file.sha256, file.mode}
}

func setVersion(versions map[string]sourceVersion, name string, v sourceVersion) {
	if v.Sum == "" {
		delete(versions, name)
		return
	}
	versions[name] = v
}

// replaySession carries each private commit after before onto target and
// returns the new private tip. A commit that the session already rebased
// onto target stays as it is, and one whose whole change is already in
// the project is left out. commits receives every replaced commit.
func replaySession(ctx context.Context, repo, before, target, from string, commits map[string]string) (string, error) {
	hold := func(reason string) error { return &SessionFollowHeld{Reason: reason, Rebase: true} }
	const strayed = "the session's commits do not follow the commit it started from"
	history, err := forkspace.ObserveGit(ctx, repo, "rev-list", "--reverse", "--topo-order", "--parents", "--max-count=4097", from, "^"+before, "^"+target)
	if err != nil {
		return "", err
	}
	// The person may already have integrated a prefix of this session.
	// Still refuse a private branch moved behind its original base.
	published := func(id string) bool {
		if id == before || id == target {
			return true
		}
		if _, err := forkspace.ObserveGit(ctx, repo, "merge-base", "--is-ancestor", before, id); err != nil {
			return false
		}
		_, err := forkspace.ObserveGit(ctx, repo, "merge-base", "--is-ancestor", id, target)
		return err == nil
	}
	tip, last := target, ""
	rows := strings.Split(strings.TrimSpace(string(history)), "\n")
	if len(rows) > 4096 {
		return "", hold("the session has too many commits")
	}
	for _, line := range rows {
		row := strings.Fields(line)
		if len(row) == 0 {
			continue
		}
		if len(row) != 2 {
			return "", hold("the session has a merge commit")
		}
		if last == "" && !published(row[1]) || last != "" && row[1] != last {
			return "", hold(strayed)
		}
		last = row[0]
		if row[1] == tip {
			tip = row[0]
			continue
		}
		if tip, err = replayOnto(ctx, repo, tip, row[1], row[0]); err != nil {
			return "", err
		}
		commits[row[0]] = tip
	}
	if last == "" && !published(from) || last != "" && last != from {
		return "", hold(strayed)
	}
	return tip, nil
}

func replayOnto(ctx context.Context, repo, onto, parent, original string) (string, error) {
	raw, err := forkspace.ObserveGit(ctx, repo, "cat-file", "commit", original)
	if err != nil {
		return "", err
	}
	headers, body, signed, err := carriedHeaders(raw, 1)
	_, afterTree, _ := bytes.Cut(raw, []byte("\n"))
	if err != nil || signed || !bytes.HasPrefix(afterTree, []byte("parent "+parent+"\n")) {
		return "", &SessionFollowHeld{Reason: "a session commit has headers that cannot be carried over", Rebase: true}
	}
	tree, conflict, err := mergeTrees(ctx, repo, parent, onto, original)
	if err != nil {
		return "", err
	}
	if conflict != "" {
		return "", &SessionFollowHeld{Path: conflict, Reason: "changed in the project and in the session's commit", Rebase: true}
	}
	current, err := treeOf(ctx, repo, onto)
	if err != nil {
		return "", err
	}
	if tree == current {
		return onto, nil
	}
	// The original is unsigned. Keep both identities and the whole
	// message, including a task binding. Host signing follows publication.
	return writeObject(ctx, repo, "commit", fmt.Appendf(nil, "tree %s\nparent %s\n%s\n\n%s", tree, onto, headers, body))
}

func treeOf(ctx context.Context, repo, id string) (string, error) {
	out, err := forkspace.ObserveGit(ctx, repo, "rev-parse", "--verify", id+"^{tree}")
	tree := strings.TrimSpace(string(out))
	if err != nil || !forkspace.ValidObjectID(tree) {
		return "", errors.Join(err, ErrHostFilesChanged)
	}
	return tree, nil
}

func writeObject(ctx context.Context, repo, kind string, object []byte) (string, error) {
	cmd := forkspace.GitRefCommand(ctx, repo, "hash-object", "-w", "-t", kind, "--stdin")
	cmd.Stdin = bytes.NewReader(object)
	out, err := cmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !forkspace.ValidObjectID(id) {
		return "", errors.Join(err, ErrHostFilesChanged)
	}
	return id, nil
}

// mergeTrees is a three-way merge of trees with base as the exact common
// ancestor. When both sides changed the same lines it also names one
// conflicting path: see forkspace.MergeTrees.
func mergeTrees(ctx context.Context, repo, base, ours, theirs string) (tree, conflict string, err error) {
	var ids [3]string
	for i, id := range []string{base, ours, theirs} {
		if ids[i], err = treeOf(ctx, repo, id); err != nil {
			return "", "", err
		}
	}
	return mergeTreeIDs(ctx, repo, ids)
}

func mergeTreeIDs(ctx context.Context, repo string, ids [3]string) (tree, conflict string, err error) {
	switch {
	case ids[0] == ids[2] || ids[1] == ids[2]:
		return ids[1], "", nil
	case ids[0] == ids[1]:
		return ids[2], "", nil
	}
	commits, err := mergeCommits(ctx, repo, ids)
	if err != nil {
		return "", "", err
	}
	return forkspace.MergeTrees(ctx, repo, commits[1], commits[2])
}

// mergeCommits wraps the trees of a merge, its base first, in commits. Git
// picks the merge base from history, so these have only the base we mean: the
// real ones mislead it when the project branch was reset or signed again.
func mergeCommits(ctx context.Context, repo string, trees [3]string) (commits [3]string, err error) {
	const who = "co:op <checkout@localhost> 0 +0000"
	for i, id := range trees {
		parent := ""
		if i > 0 {
			parent = "parent " + commits[0] + "\n"
		}
		commits[i], err = writeObject(ctx, repo, "commit", fmt.Appendf(nil, "tree %s\n%sauthor %s\ncommitter %s\n\nfollow\n", id, parent, who, who))
		if err != nil {
			return commits, err
		}
	}
	return commits, nil
}

// holdFollow suppresses automatic retries of a follow that cannot finish
// until the session or the project changes again, and leaves the project's
// commit where the session's agent can rebase onto it.
func (g *GateCheckout) holdFollow(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	d, e := g.draft, g.draft.edits
	requests, _ := e.sessionTasks()
	var held *SessionFollowHeld
	if !errors.As(err, &held) {
		return err
	}
	held.TasksPending = len(requests) != 0
	d.record.HeldFile = ""
	if held.Reason == followDirty {
		d.record.HeldFile = held.Path
	}
	version, _ := e.editorVersion(ctx)
	d.record.EditorHold = e.holdVersion(ctx, version, requests, d.record.HeldFile)
	if saveErr := d.write(); saveErr != nil {
		return saveErr
	}
	if now, baseErr := observeLocalBase(ctx, g.parent); baseErr == nil && !now.Unborn && forkspace.GitFetchPinnedContext(ctx, g.parent, g.dir, now.Head) == nil {
		_ = forkspace.GitRefCommand(ctx, g.dir, "update-ref", SessionProjectRef, now.Head).Run()
	}
	return err
}
