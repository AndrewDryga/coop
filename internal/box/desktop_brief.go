package box

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
)

// Only a desktop project agent using mount protection needs this copy.
// Each warm box gets its own directory. The desktop refreshes its contents
// from host state, never from the writable checkout. The run owns cleanup.
func desktopBriefMount(repo, workdir string, mounts []Mount) (Mount, string, error) {
	target := filepath.Join(workdir, desktopBrief)
	for _, m := range mounts {
		if m.Target != workdir && (pathContains(m.Target, target) || pathContains(target, m.Target)) {
			// Keep an explicit shadow or private mount in effect.
			return Mount{}, "", nil
		}
	}
	hidden := NewShadowDecider(repo)
	rel := ""
	for _, part := range strings.Split(desktopBrief, "/") {
		rel = filepath.Join(rel, part)
		if deny, err := hidden(rel); err != nil || deny {
			return Mount{}, "", err
		}
		info, err := os.Lstat(filepath.Join(repo, rel))
		if err != nil || !info.IsDir() {
			return Mount{}, "", fmt.Errorf("desktop context needs a real directory at %s", rel)
		}
	}
	// The brief may not have been published yet when the box warms up.
	// Respect explicit exclusions even when there is no decoy to see yet.
	for _, name := range []string{"status.md", "loop.log", "conversations.json", "conversations", "conversations/thread.md"} {
		if deny, err := hidden(filepath.Join(desktopBrief, name)); err != nil || deny {
			return Mount{}, "", err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Mount{}, "", err
	}
	// Matches gui/src/brief.rs. Neither project configuration nor the
	// agent selects a source path. Do not place it under a writable bind.
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(canonicalWorkspace(repo))))
	base := filepath.Join(home, ".local/state/coop-gui/briefs", key)
	for _, m := range mounts {
		if m.Kind == Bind && !m.RO {
			if overlap, err := authorityPathsOverlap(base, m.Source); err != nil || overlap {
				return Mount{}, "", fmt.Errorf("desktop context needs host storage outside %s", m.Source)
			}
		}
	}
	if err := config.EnsurePrivateDir(base); err != nil {
		return Mount{}, "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return Mount{}, "", err
	}
	run, err := os.MkdirTemp(base, "run-")
	if err != nil {
		return Mount{}, "", err
	}
	source := filepath.Join(run, desktopBrief)
	if err := os.MkdirAll(source, 0755); err != nil {
		os.RemoveAll(run)
		return Mount{}, "", err
	}
	return Mount{Kind: Bind, Source: source, Target: target, RO: true}, run, nil
}
