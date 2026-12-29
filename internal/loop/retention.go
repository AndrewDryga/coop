package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// Keep the desktop's full history window, plus every run named by a task.
// Only the project's loop owns these stage and peer ledgers. Fork spending
// is lifetime accounting and follows the fork itself.
const retainedRuns = 400

func PruneRuns(ctx context.Context, repo string, references func() (map[string]bool, error)) {
	pruneRuns(ctx, repo, references, retainedRuns)
}

func pruneRuns(ctx context.Context, repo string, references func() (map[string]bool, error), keep int) {
	// Test commands can remember the developer's checkout in a temporary
	// registry. The run ledgers themselves live in that checkout.
	if config.CheckTestFolder("project run logs", repo) != nil {
		return
	}
	root, err := openRunsRoot(repo, false)
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil || len(entries) <= keep {
		return
	}
	type ledger struct {
		id   string
		info os.FileInfo
	}
	now := time.Now()
	var runs []ledger
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || !randid.IsHex(id, 16) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return
		}
		// Match the timeline, which ignores future timestamps.
		if !info.ModTime().After(now) {
			runs = append(runs, ledger{id, info})
		}
	}
	if len(runs) <= keep {
		return
	}
	refs, err := references()
	if err != nil {
		return
	}
	slices.SortFunc(runs, func(a, b ledger) int {
		if cmp := b.info.ModTime().Compare(a.info.ModTime()); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.id, a.id)
	})
	for _, run := range runs[keep:] {
		if ctx.Err() != nil {
			return
		}
		if refs[run.id] || now.Sub(run.info.ModTime()) < 24*time.Hour {
			continue
		}
		stage, peer := run.id+".jsonl", run.id+".peers.jsonl"
		if !retiredLedger(root, stage, run.id, refs, false) {
			continue
		}
		peerInfo, err := root.Lstat(peer)
		if err == nil {
			if now.Sub(peerInfo.ModTime()) < 24*time.Hour || !retiredLedger(root, peer, run.id, refs, true) {
				continue
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			continue
		}
		tasks.WithIdleLoop(repo, func() {
			if !sameLedger(root, stage, run.info) {
				return
			}
			if peerInfo != nil && (!sameLedger(root, peer, peerInfo) || root.Remove(peer) != nil) {
				return
			}
			_ = root.Remove(stage)
		})
	}
}

func sameLedger(root *os.Root, name string, info os.FileInfo) bool {
	now, err := root.Lstat(name)
	return err == nil && os.SameFile(info, now) && now.Size() == info.Size() && now.ModTime().Equal(info.ModTime())
}

func retiredLedger(root *os.Root, name, id string, refs map[string]bool, peer bool) bool {
	data, err := readRunFileAt(root, name)
	if err == nil && peer && len(data) == 0 {
		return true
	}
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return false
	}
	for line := range bytes.SplitSeq(data[:len(data)-1], []byte{'\n'}) {
		var row struct {
			Run, Stage, Role string
			Finished         []string
		}
		if json.Unmarshal(line, &row) != nil || row.Run != id || peer && row.Role == "" || !peer && row.Stage == "" {
			return false
		}
		for _, task := range row.Finished {
			if refs[task] {
				return false
			}
		}
	}
	return true
}
