package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// The host may have closed an independent task while the worker ran.
// After the controller verifies those receipts, build a new candidate from
// the exact same worker delta. Neither checkout nor its index is changed.
type LocalReplay struct {
	parent, original, tip string
	kind                  localUpdateKind
}

// ErrReplayRefused says that the project's new commits, not a failure of this run, keep the task's
// own commit from being added on top of them. Its changes can still move there for the agent to check.
var ErrReplayRefused = errors.New("the task's commit does not fit on the project's new commits")

func (r LocalReplay) Tip() string { return r.tip }

func (g *GateCheckout) ReplayLocalWorker(ctx context.Context, parent, original string) (LocalReplay, error) {
	return g.replayLocal(ctx, parent, original, localTask)
}

// ReplayLocalCommand retains every draft commit from a failed custom
// attempt. Each delta must still be disjoint from the host's changes.
func (g *GateCheckout) ReplayLocalCommand(ctx context.Context, parent, original string) (LocalReplay, error) {
	return g.replayLocal(ctx, parent, original, localCommand)
}

func (g *GateCheckout) replayLocal(ctx context.Context, parent, original string, kind localUpdateKind) (LocalReplay, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var r LocalReplay
	if err := g.validateLocked(); err != nil {
		return r, err
	}
	if g.draft == nil || g.draft.edits == nil || g.draft.record.Owner != [2]string{} ||
		!forkspace.ValidObjectID(parent) || !forkspace.ValidObjectID(original) {
		return r, ErrHostFilesChanged
	}
	e := g.draft.edits
	host, before := g.parent, e.Host.Head
	if err := forkspace.ImportIsolatedObjects(ctx, g.dir, host, original); err != nil {
		return r, err
	}
	// Only a sealed proposal, or a correction on its exact verified
	// parent, may cross a disjoint protected change. The new proposal
	// needs its own answer.
	p, readErr := e.readPublication()
	held := len(g.draft.record.Completion) > 0 && readErr == nil && p.Request != "" &&
		!p.Authorized && p.Attempted == 0 && p.Phase == "prepared" &&
		p.Task == g.worker.task && p.Draft == g.draft.record.Name
	reviewedParent := g.draft.record.ReplayParent == parent
	incoming := map[string]bool{}
	parents := map[string]bool{}
	if err := forkspace.VisitTreeDelta(ctx, host, before, parent, func(_, name string) error {
		if (!e.authority.allows(name) && !((held || reviewedParent) && e.authority.eligible(name, true))) || hasNestedStore(e.roots[0], name) || len(incoming) >= 100000 {
			return fmt.Errorf("%w: preserving concurrent changes to %q", ErrReplayRefused, name)
		}
		key := hostsurface.Key(name)
		if !fs.ValidPath(key) || key == "." {
			return ErrHostFilesChanged
		}
		incoming[key] = true
		for k := filepath.Dir(key); k != "."; k = filepath.Dir(k) {
			parents[k] = true
		}
		return nil
	}); err != nil {
		return r, err
	}
	tip := parent
	apply := func(from, to string) error {
		next, err := e.replayCommit(ctx, tip, from, to, incoming, parents)
		if err == nil {
			tip = next
		}
		return err
	}
	if kind == localCommand {
		if _, _, err := e.sessionChanges(ctx, original, forkspace.ReviewedIndexUpdate{}); err != nil {
			return r, err
		}
		if err := e.visitSessionTrees(ctx, original, forkspace.ReviewedIndexUpdate{}, apply); err != nil {
			return r, err
		}
	} else if err := apply(before, original); err != nil {
		return r, err
	}
	if tip == parent {
		return r, ErrHostFilesChanged
	}
	return LocalReplay{parent, original, tip, kind}, nil
}

func (e *sourceEdits) replayCommit(ctx context.Context, parent, before, original string, incoming, parents map[string]bool) (string, error) {
	host := e.roots[0].Name()
	raw, err := forkspace.ObserveGit(ctx, host, "cat-file", "commit", original)
	if err != nil {
		return "", err
	}
	headers, body, ok := bytes.Cut(raw, []byte("\n\n"))
	lines := bytes.Split(headers, []byte("\n"))
	if !ok || len(lines) != 4 || string(lines[1]) != "parent "+before ||
		!bytes.HasPrefix(lines[2], []byte("author ")) || !bytes.HasPrefix(lines[3], []byte("committer ")) {
		return "", fmt.Errorf("%w: preserved the original commit because its headers cannot be replayed", ErrReplayRefused)
	}

	changes := map[string]string{}
	if err := forkspace.VisitTreeDelta(ctx, host, before, original, func(header, name string) error {
		key := hostsurface.Key(name)
		if !fs.ValidPath(key) || key == "." {
			return ErrHostFilesChanged
		}
		if len(changes) >= 100000 {
			return ErrHostFilesChanged
		}
		if parents[key] {
			return fmt.Errorf("%w: preserving overlapping changes to %q", ErrReplayRefused, name)
		}
		for k := key; k != "."; k = filepath.Dir(k) {
			if incoming[k] {
				return fmt.Errorf("%w: preserving overlapping changes to %q", ErrReplayRefused, name)
			}
		}
		changes[name] = header
		return nil
	}); err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp(e.stage.Name(), "replay-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var tree string
	for _, args := range [][]string{
		{"read-tree", "-i", "--reset", parent},
		{"read-tree", "--no-sparse-checkout", "--no-recurse-submodules", "-i", "-m", before, original},
		{"write-tree"},
	} {
		cmd, err := forkspace.GitCommandWithIndex(ctx, host, filepath.Join(dir, "index"), args...)
		if err != nil {
			return "", err
		}
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("build concurrent task tree: %w", err)
		}
		tree = strings.TrimSpace(string(out))
	}
	if !forkspace.ValidObjectID(tree) {
		return "", ErrHostFilesChanged
	}
	// The original is unsigned. Preserve both identities and the complete
	// message, including the binding. Host signing follows installation.
	cmd := forkspace.GitRefCommand(ctx, host, "hash-object", "-w", "-t", "commit", "--stdin")
	cmd.Stdin = bytes.NewReader(fmt.Appendf(nil, "tree %s\nparent %s\n%s\n%s\n\n%s", tree, parent, lines[2], lines[3], body))
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	tip := strings.TrimSpace(string(out))
	err = forkspace.VisitTreeDelta(ctx, host, parent, tip, func(header, name string) error {
		if changes[name] != header {
			return ErrHostFilesChanged
		}
		delete(changes, name)
		return nil
	})
	if err != nil || len(changes) != 0 {
		return "", errors.Join(err, errors.New("task replay changed its file delta"))
	}
	return tip, nil
}

func (g *GateCheckout) PublishLocalReplay(ctx context.Context, r LocalReplay) error {
	if r.tip == "" {
		return ErrHostFilesChanged
	}
	return g.publishLocal(ctx, r.original, r.kind, r)
}
