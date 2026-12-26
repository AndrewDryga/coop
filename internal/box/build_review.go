package box

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/ui"
)

// BuildReview has the same display rows as a host file review, but grants
// nothing. Only the process holding this PreparedProjectBuild can build it.
type BuildReview struct {
	Changes    []BuildChange `json:"changes"`
	External   bool          `json:"external"`
	More       int           `json:"more"`
	Directory  string        `json:"directory"`
	Dockerfile string        `json:"dockerfile"`
}

type BuildChange struct {
	Path      string            `json:"path_display"`
	Operation string            `json:"operation"`
	Trigger   string            `json:"trigger,omitempty"`
	Diff      []HostFileDiffRow `json:"diff,omitempty"`
}

// Read display text from the very stream being verified. Even when there
// is no room for a preview, the digest must cover every byte.
func (b *PreparedProjectBuild) reviewFiles(ctx context.Context) (map[string]networkstate.BuildFile, error) {
	files := make(map[string]networkstate.BuildFile)
	remaining := int64(256 << 10)
	err := b.verifyFiles(ctx, func(e contextEntry, r io.Reader) error {
		name := filepath.ToSlash(e.rel)
		f := networkstate.BuildFile{Mode: uint32(e.mode)}
		switch {
		case r == nil:
			if _, _, hidden := hiddenCharacter([]byte(e.target)); !hidden && utf8.ValidString(e.target) {
				f.Text, f.Full = e.target, true
			}
		case e.file.Size() <= remaining || name == b.dockerfile:
			data, err := io.ReadAll(io.LimitReader(r, (128<<10)+1))
			if err != nil {
				return err
			}
			if _, _, hidden := hiddenCharacter(data); !hidden && len(data) <= 128<<10 && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
				f.Text, f.Full = string(data), true
				remaining -= int64(len(data))
			}
		}
		files[name] = f
		if r == nil {
			return nil
		}
		_, err := io.Copy(io.Discard, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	for name, f := range files {
		f.Digest = b.files[name]
		files[name] = f
	}
	return files, nil
}

func (b *PreparedProjectBuild) Review(ctx context.Context, cfg *config.Config, apple bool) (BuildReview, error) {
	after, err := b.reviewFiles(ctx)
	if err != nil {
		return BuildReview{}, err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return BuildReview{}, err
	}
	exposed, err := networkExposureRoots(cfg, RunSpec{Repo: b.repo})
	if err != nil {
		return BuildReview{}, err
	}
	store, err := networkstate.Open(root, exposed)
	if err != nil {
		return BuildReview{}, err
	}
	defer store.Close()
	appleTag := ""
	if apple {
		appleTag = "apple-" + ImageForRepo(b.repo, appleBase(), "")
	}
	before := store.BuildText(b.repo, appleTag)
	// A different entry point can run an otherwise unchanged input.
	if before.Dockerfile != b.dockerfile {
		before.Files = nil
	}
	review := b.compareFiles(before.Files, after)
	if fileUntracked(b.repo, b.dockerfile) {
		for i := range review.Changes {
			c := &review.Changes[i]
			if c.Path == review.Dockerfile {
				c.Trigger = "Dockerfile not tracked in Git. " + c.Trigger
				break
			}
		}
	}
	return review, nil
}

func (b *PreparedProjectBuild) compareFiles(before, after map[string]networkstate.BuildFile) BuildReview {
	review := BuildReview{Directory: b.dir, Dockerfile: ui.SafeInline(b.dockerfile)}
	var names []string
	for name, f := range after {
		if f.Digest != before[name].Digest {
			names = append(names, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			names = append(names, name)
		}
	}
	// A change of builder or settings alone still deserves the Dockerfile.
	if len(names) == 0 {
		names = append(names, b.dockerfile)
		before = nil
	}
	parents := changedBuildFolders(names)
	names = slices.DeleteFunc(names, func(name string) bool {
		if !parents[name] {
			return false
		}
		// A file replaced by a directory, or vice versa, still needs its own row.
		old, had := before[name]
		next, has := after[name]
		return (!had || fs.FileMode(old.Mode).IsDir()) && (!has || fs.FileMode(next.Mode).IsDir())
	})
	slices.Sort(names)
	if i := slices.Index(names, b.dockerfile); i > 0 {
		copy(names[1:i+1], names[:i])
		names[0] = b.dockerfile
	}
	lines := 4000
	for i, name := range names {
		if i >= 200 || lines <= 0 {
			review.External, review.More = true, len(names)-i
			break
		}
		old, had := before[name]
		next, has := after[name]
		c := BuildChange{Path: ui.SafeInline(name), Operation: "edit"}
		switch {
		case !has:
			c.Operation = "delete"
		case !had:
			c.Operation = "create"
		}
		mode := fs.FileMode(next.Mode)
		switch {
		case has && !next.Full:
			c.Trigger = "Review this file in the saved folder."
			review.External = true
		case mode.IsDir():
			c.Trigger = "Folder"
		default:
			if mode&fs.ModeSymlink != 0 {
				c.Trigger = "Symbolic link"
			}
			if had && !old.Full && has {
				c.Trigger = "Full file · Earlier contents unavailable"
			}
			if !had && mode.IsRegular() && mode.Perm()&0111 != 0 {
				c.Trigger = "Executable file"
			}
			change := HostFileChange{Operation: c.Operation}
			if had && has {
				if old.Full && old.Text == next.Text && old.Mode != next.Mode {
					c.Operation, change.Operation = "mode", "mode"
				}
				change.BaseSHA256, change.BaseMode, change.Mode = old.Digest, fs.FileMode(old.Mode), mode
			}
			rows, refusal := hostFileDiff([]byte(old.Text), []byte(next.Text), &change)
			if refusal != "" || len(rows) > lines {
				if has {
					review.External = true
					c.Trigger = "Review this file in the saved folder."
				}
			} else {
				c.Diff = rows
				lines -= len(rows)
			}
		}
		review.Changes = append(review.Changes, c)
	}
	return review
}

// A desktop confirmation never silently rolls forward to new inputs. The
// builder independently rechecks the private copy before and after the build.
func (b *PreparedProjectBuild) StillCurrent(ctx context.Context) bool {
	if b.settings != projectBuildSettings() || filteredProjectDockerfile(b.repo) != b.dockerfile {
		return false
	}
	entries, err := buildContextSelection(ctx, b.repo)
	if err != nil {
		return false
	}
	digest, err := contextDigest(ctx, b.repo, entries, nil)
	return err == nil && digest == b.digest && b.verifySnapshot(ctx) == nil
}
