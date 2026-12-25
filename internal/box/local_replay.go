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
}

func (r LocalReplay) Tip() string { return r.tip }

func (g *GateCheckout) ReplayLocalWorker(ctx context.Context, parent, original string) (LocalReplay, error) {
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
	raw, err := forkspace.ObserveGit(ctx, host, "cat-file", "commit", original)
	if err != nil {
		return r, err
	}
	headers, body, ok := bytes.Cut(raw, []byte("\n\n"))
	lines := bytes.Split(headers, []byte("\n"))
	if !ok || len(lines) != 4 || string(lines[1]) != "parent "+before ||
		!bytes.HasPrefix(lines[2], []byte("author ")) || !bytes.HasPrefix(lines[3], []byte("committer ")) {
		return r, errors.New("preserved the original commit because its headers cannot be replayed")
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
			return fmt.Errorf("preserving concurrent changes to %q", name)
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
	changes := map[string]string{}
	if err := forkspace.VisitTreeDelta(ctx, host, before, original, func(header, name string) error {
		key := hostsurface.Key(name)
		if !fs.ValidPath(key) || key == "." {
			return ErrHostFilesChanged
		}
		if parents[key] || len(changes) >= 100000 {
			return ErrHostFilesChanged
		}
		for k := key; k != "."; k = filepath.Dir(k) {
			if incoming[k] {
				return fmt.Errorf("preserving overlapping changes to %q", name)
			}
		}
		changes[name] = header
		return nil
	}); err != nil {
		return r, err
	}

	dir, err := os.MkdirTemp(e.stage.Name(), "replay-")
	if err != nil {
		return r, err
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
			return r, err
		}
		out, err := cmd.Output()
		if err != nil {
			return r, fmt.Errorf("build concurrent task tree: %w", err)
		}
		tree = strings.TrimSpace(string(out))
	}
	if !forkspace.ValidObjectID(tree) {
		return r, ErrHostFilesChanged
	}
	// The original is unsigned. Preserve both identities and the complete
	// message, including the binding. Host signing follows installation.
	cmd := forkspace.GitRefCommand(ctx, host, "hash-object", "-w", "-t", "commit", "--stdin")
	cmd.Stdin = bytes.NewReader(fmt.Appendf(nil, "tree %s\nparent %s\n%s\n%s\n\n%s", tree, parent, lines[2], lines[3], body))
	out, err := cmd.Output()
	if err != nil {
		return r, err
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
		return r, errors.Join(err, errors.New("task replay changed its file delta"))
	}
	return LocalReplay{parent, original, tip}, nil
}

func (g *GateCheckout) PublishLocalReplay(ctx context.Context, r LocalReplay) error {
	if r.tip == "" {
		return ErrHostFilesChanged
	}
	return g.publishLocal(ctx, r.original, false, r)
}
