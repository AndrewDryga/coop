package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// Keep at most 4 MiB of recent editor text for a second round of edits.
// A cached base is useful only for the exact digest in the save journal.
type editorBases struct {
	initialIndex string
	files        [16]hostFileState
	next         int
}

func mergeable(file hostFileState) bool {
	return file.exists && file.filled == "" && file.data != nil && len(file.data) <= maxHostFileBytes &&
		!bytes.ContainsRune(file.data, 0) && !(forkspace.LFSSave{Start: file.data}).Names()
}

func (e *sourceEdits) rememberText(file hostFileState) {
	if !e.editor || len(file.data) > 256<<10 || !mergeable(file) {
		return
	}
	cache := &e.bases
	cache.files[cache.next] = file
	cache.next = (cache.next + 1) % len(cache.files)
}

func (e *sourceEdits) mergeBaseText(ctx context.Context, name, sum string) []byte {
	for _, file := range e.bases.files {
		if file.sha256 == sum {
			return file.data
		}
	}
	// A file already staged at launch can differ from HEAD, even if both
	// sides have staged newer edits since. Neither live index is the base.
	repo := e.roots[1].Name()
	var previous string
	for _, tree := range []string{e.Host.Head, e.bases.initialIndex} {
		if !forkspace.ValidObjectID(tree) {
			continue
		}
		id, err := forkspace.ObserveGit(ctx, repo, "rev-parse", "--verify", tree+":"+name)
		object := strings.TrimSpace(string(id))
		if err != nil || object == previous {
			continue
		}
		previous = object
		budget := maxHostFileBytes
		file, err := rebaseBlob(ctx, repo, object, "100644", &budget, name, true)
		if err == nil && file.sha256 == sum && mergeable(file) {
			return file.data
		}
	}
	return nil
}

// Only use a clean result. Git never writes either working file or index,
// and no project merge driver chooses between competing edits.
func (e *sourceEdits) mergeSaves(ctx context.Context, name string, a, b hostFileState) (hostFileState, bool) {
	base := e.Common[name]
	if !e.editor || base.Sum == "" || !mergeable(a) || !mergeable(b) {
		return hostFileState{}, false
	}
	mode := a.mode
	if mode == base.Mode {
		mode = b.mode
	} else if b.mode != base.Mode && mode != b.mode {
		return hostFileState{}, false
	}
	merged := a
	switch {
	case a.sha256 == base.Sum:
		merged = b
	case b.sha256 == base.Sum || a.sha256 == b.sha256:
	default:
		before := e.mergeBaseText(ctx, name, base.Sum)
		if before == nil {
			return hostFileState{}, false
		}
		dir, err := os.MkdirTemp(e.stage.Name(), "merge-")
		if err != nil {
			return hostFileState{}, false
		}
		defer os.RemoveAll(dir)
		for file, data := range map[string][]byte{"project": a.data, "base": before, "editor": b.data} {
			if os.WriteFile(filepath.Join(dir, file), data, 0600) != nil {
				return hostFileState{}, false
			}
		}
		cmd, err := forkspace.GitCommand(ctx, dir, "merge-file", "-p", "project", "base", "editor")
		if err != nil {
			return hostFileState{}, false
		}
		data, err := cmd.Output()
		if err != nil || len(data) > maxHostFileBytes {
			return hostFileState{}, false
		}
		hash := sha256.Sum256(data)
		merged = hostFileState{exists: true, data: data, sha256: hex.EncodeToString(hash[:])}
	}
	merged.mode = mode
	return merged, mergeable(merged)
}
