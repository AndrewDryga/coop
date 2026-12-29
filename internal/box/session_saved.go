package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// sessionHeld is what the last publication left in the private checkout.
// It lets another process say so without opening the checkout or its Git.
type sessionHeld struct {
	Reason string   // empty until a publication ends, see workerDraft.retire
	Tasks  []string `json:",omitempty"` // named by the commits that wait
	Offer  string   `json:",omitempty"` // the tip of their copy in the project's Git, see OfferCommits
}

// offers returns the copy for the person while the project's branch does not
// have it yet.
func (h *sessionHeld) offers(ctx context.Context, repo string, all []SharedCommits) ([]SharedCommits, error) {
	return waitingOffers(ctx, repo, slices.DeleteFunc(slices.Clone(all), func(o SharedCommits) bool { return o.Tip != h.Offer }))
}

// SavedWork is work of a stopped session that is not in the project yet, or
// a finished task that co:op could not close.
type SavedWork struct {
	record   os.FileInfo // the exact parked generation observed under the shared lock
	Key      string
	Updated  time.Time
	Reason   string            // empty before the first attempt
	Approval bool              // waits for the person's coop approve
	Offered  bool              // the project's Git already has a copy for the person, see OfferCommits
	Landed   bool              // the commits were added to the project, only tasks are open
	Refused  bool              // co:op no longer tries to close the task, so only a person can
	Tasks    []string          // named by the commits
	Requests []json.RawMessage // completions the session asked for
}

// MatchesSavedWork checks the stopped generation under its exclusive
// lease. An editor can resume and park the same key between list and retry.
func (g *GateCheckout) MatchesSavedWork(work SavedWork) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || work.record == nil {
		return false
	}
	info, err := g.draft.state.Lstat(workerDraftFile)
	return err == nil && info.ModTime().Equal(work.Updated) && os.SameFile(info, work.record)
}

// SavedWorks lists what stopped sessions of this project left, oldest first.
// A session that is running, or that another process publishes now, is not
// in the list. It starts no runtime. Only a session that crashed needs its
// Git read, to see whether it had commits.
func SavedWorks(ctx context.Context, repo string) ([]SavedWork, error) {
	rows, err := SavedCheckouts(repo)
	if err != nil {
		return nil, err
	}
	var out []SavedWork
	for _, row := range slices.Backward(rows) {
		out = append(out, savedWork(ctx, repo, row.Key)...)
	}
	return out, nil
}

// lockSession takes a session's checkout for one process. A status read holds
// the lock for a moment and a retry for as long as it publishes, so wait a
// little before saying the checkout is in use.
func lockSession(lock *os.File) error {
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			return err
		}
	}
}

// SavedWorkStamp changes when SavedWorks may answer differently, except for a
// commit made outside co:op. It reads no record and no Git.
func SavedWorkStamp(repo string) string {
	root := filepath.Join(forkspace.StateDir(repo), "local-sessions")
	entries, _ := os.ReadDir(root)
	var b strings.Builder
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		lock, err := os.Open(dir)
		if err != nil {
			continue
		}
		running := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil
		_ = lock.Close()
		fmt.Fprintf(&b, "%s %t\n", entry.Name(), running)
		if running {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*-edits-*", localJournal))
		for _, path := range append(files, filepath.Join(dir, workerDraftFile)) {
			if info, err := os.Lstat(path); err == nil {
				fmt.Fprintf(&b, "%s %d\n", path, info.ModTime().UnixNano())
			}
		}
	}
	return b.String()
}

func savedWork(ctx context.Context, repo, key string) []SavedWork {
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), false)
	if err != nil {
		return nil
	}
	defer state.Close()
	lock, err := state.Open(".")
	if err != nil {
		return nil
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
		return nil
	}
	info, err := state.Lstat(workerDraftFile)
	if err != nil {
		return nil
	}
	r, err := readSessionRecord(state, repo, key)
	if err != nil || r.editsName() == "" {
		return nil
	}
	var out []SavedWork
	row := func(landed bool, reason string, requests ...json.RawMessage) *SavedWork {
		out = append(out, SavedWork{record: info, Key: key, Updated: info.ModTime(), Reason: reason, Landed: landed, Requests: requests})
		return &out[len(out)-1]
	}
	open := func(retries int, reason string, request json.RawMessage) {
		row(true, reason, request).Refused = retries == 0
	}
	for _, task := range r.Unfinished {
		open(task.Retries, task.Reason, task.Request)
	}
	reason := ""
	if r.Held != nil {
		reason = r.Held.Reason
	}
	stage, err := safefile.OpenRoot(filepath.Join(state.Name(), r.editsName()))
	if err != nil {
		return out
	}
	defer stage.Close()
	e := &sourceEdits{stage: stage}
	p, err := e.readPublication()
	switch {
	case err == nil && p.Phase == "installed":
		for i, request := range p.TaskRequests {
			switch {
			case i >= len(p.TaskResults) || !p.TaskResults[i]:
				row(true, reason, request)
			case i < len(p.TaskReasons) && p.TaskReasons[i] != "":
				retries := 0
				if i < len(p.TaskRetries) {
					retries = p.TaskRetries[i]
				}
				open(retries, p.TaskReasons[i], request)
			}
		}
		return out
	case err == nil && p.Phase == "declined":
		return out
	case err == nil:
		w := row(false, "", p.TaskRequests...)
		if w.Approval = p.Request != "" && !p.Authorized; !w.Approval {
			w.Reason = reason
		}
		if r.Held != nil {
			w.Tasks = r.Held.Tasks
		}
		return out
	case !errors.Is(err, os.ErrNotExist):
		return out
	}
	requests, err := e.sessionTasks()
	if err != nil || r.Declined != "" && len(requests) == 0 {
		return out
	}
	offered := r.Held != nil && r.Held.Offer != ""
	if offered {
		// The person settles these in the project. Once its branch has them,
		// or their ref is gone, nothing waits here.
		if waiting, err := r.Held.offers(ctx, repo, r.Offers); err == nil && len(waiting) == 0 {
			return out
		}
	}
	held := r.Held
	if reason == "" && (held != nil || r.Owner != [2]string{}) {
		// Its process was killed, so nothing looked at the commits.
		held = heldCommits(ctx, filepath.Join(state.Name(), r.Name), r.Base)
	}
	if held == nil && len(requests) == 0 {
		return out
	}
	w := row(false, reason, requests...)
	if w.Offered = offered; held != nil {
		w.Tasks = held.Tasks
	}
	return out
}

// heldCommits describes the private commits after base, or nil without any.
func heldCommits(ctx context.Context, dir, base string) *sessionHeld {
	if !forkspace.ValidObjectID(base) {
		return nil
	}
	head, err := forkspace.ObserveGit(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	tip := strings.TrimSpace(string(head))
	if err != nil || tip == base || !forkspace.ValidObjectID(tip) {
		return nil
	}
	held := &sessionHeld{}
	out, err := forkspace.ObserveGit(ctx, dir, "log", "--no-show-signature", "--max-count=1000", "--format=%(trailers:key=Coop-Task,valueonly)", tip, "^"+base)
	if err != nil {
		return held
	}
	for id := range strings.SplitSeq(string(out), "\n") {
		if id = strings.TrimSpace(id); id != "" && len(id) <= 255 && !slices.Contains(held.Tasks, id) && len(held.Tasks) < 100 {
			held.Tasks = append(held.Tasks, id)
		}
	}
	return held
}

// noteHeld records why the publication that just ended left work behind, or
// that it left none.
func (d *workerDraft) noteHeld(ctx context.Context, dir string, err error) error {
	var held *sessionHeld
	if err != nil && !errors.Is(err, ErrDeclinedSession) {
		held = heldCommits(context.WithoutCancel(ctx), dir, d.record.Base)
		if held == nil {
			held = &sessionHeld{}
		}
		if held.Reason = err.Error(); ctx.Err() != nil {
			// Someone stopped this attempt. That says nothing about the work.
			if held.Reason = ""; d.record.Held != nil {
				held.Reason = d.record.Held.Reason
			}
		}
	}
	// A retry often ends the same way. Leave the record alone then, so
	// nothing that watches it reads the project again.
	if reflect.DeepEqual(held, d.record.Held) {
		return nil
	}
	d.record.Held = held
	return d.write()
}

// OpenSavedSession reopens a stopped session only to publish what it left.
// No command runs in it.
func OpenSavedSession(ctx context.Context, cfg *config.Config, rt runtime.Runtime, repo, key string) (*GateCheckout, error) {
	checkpoint, err := SavedSessionCheckpoint(repo, key)
	if err != nil {
		return nil, err
	}
	spec := RunSpec{Ctx: ctx, Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Workdir: repo}
	g, _, _, err := OpenSessionCheckout(cfg, rt, spec, checkpoint)
	return g, err
}

// NoteSavedSession records why a saved session could not be reopened.
func NoteSavedSession(repo, key string, reason error) error {
	d, err := lockDraft(repo, forkspace.Identity{}, workerAssignment{session: &sessionBinding{Key: key}})
	if err != nil {
		return err
	}
	defer d.close()
	record, err := readSessionRecord(d.state, repo, key)
	if err != nil {
		return err
	}
	if d.record = record; record.Held != nil {
		held := *record.Held
		held.Reason = reason.Error()
		d.record.Held = &held
	} else {
		d.record.Held = heldCommits(context.Background(), filepath.Join(d.state.Name(), record.Name), record.Base)
		if d.record.Held == nil {
			d.record.Held = &sessionHeld{}
		}
		d.record.Held.Reason = reason.Error()
	}
	return d.write()
}

// SavedSessionPatch returns the commits a stopped session could not publish
// as a mailbox of patches, for an agent that works from the project's files.
// It is text for that agent. Nothing here applies it.
func SavedSessionPatch(ctx context.Context, repo, key string) ([]byte, error) {
	d, err := lockDraft(repo, forkspace.Identity{}, workerAssignment{session: &sessionBinding{Key: key}})
	if err != nil {
		return nil, err
	}
	defer d.close()
	record, err := readSessionRecord(d.state, repo, key)
	if err != nil {
		return nil, err
	}
	dir, commits := filepath.Join(d.state.Name(), record.Name), record.Base+"..HEAD"
	if heldCommits(ctx, dir, record.Base) == nil {
		return nil, errors.New("this checkout has no unpublished commits")
	}
	if record.Held != nil && record.Held.Offer != "" {
		// The copy for the person leaves out what the project stopped sharing.
		offers, err := record.Held.offers(ctx, repo, record.Offers)
		if err != nil || len(offers) == 0 {
			return nil, causeOr(err, errors.New("the project already has these commits"))
		}
		dir, commits = repo, offers[0].Base+".."+offers[0].Tip
	}
	log := func(args ...string) ([]byte, error) {
		args = append([]string{"log", "--no-show-signature", "--reverse", "--no-renames", "--no-ext-diff", "--no-textconv"}, args...)
		return forkspace.ObserveGit(ctx, dir, append(args, commits, "--")...)
	}
	// The session may have seen files that the project hides by now. The
	// agent that gets this patch must not.
	names, err := log("--name-only", "--format=", "-z")
	if err != nil {
		return nil, err
	}
	private, err := readPrivateFolders(repo)
	if err != nil {
		return nil, err
	}
	hidden := NewShadowDecider(repo)
	for name := range strings.SplitSeq(string(names), "\x00") {
		if name = strings.TrimPrefix(name, "\n"); name == "" {
			continue
		}
		if skip, err := hidden(name); err != nil {
			return nil, err
		} else if skip || covers(private, name) {
			return nil, fmt.Errorf("the saved commits change %q, which this project hides from agents", name)
		}
	}
	return log("--patch", "--format=email", "--binary")
}
