package forkctl

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork review must stay responsive even in a large working tree. The
// explicit secrets scan still walks its full selection.
const (
	localReviewPaths = 4096
	localReviewReads = 128
	localReviewBytes = 16 << 20
	localReviewRows  = 200
)

// Local findings describe the fork's own folder. They never enter the
// reviewed commit, the merge policy or the count of files in the diff.
type localReview struct {
	files      []reviewJSONUncommitted
	truncated  bool
	runs       []hostsurface.Finding
	incomplete bool
}

func reviewLocalFiles(parent, ws string, isolated bool) (localReview, error) {
	env := os.Environ()
	if isolated {
		env = forkspace.IndependentGitEnv()
	}
	cmd, cleanup, err := forkspace.ReviewStatusCommand(context.Background(), ws, env, "--ignored=matching")
	if err != nil {
		return localReview{}, err
	}
	out, err := cmd.Output()
	cleanup()
	if err != nil {
		return localReview{}, forkspace.GitStalled(cmd, err)
	}
	inputs := configuredSurfaces(parent)
	inputs.HooksFolder = forkspace.HooksFolder(ws)
	changes := localStatus(string(out), true, localReviewPaths)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runs := changes.runs(ctx, ws, inputs)
	if len(runs) > localReviewRows {
		changes.incomplete = true
		runs = runs[:localReviewRows]
	}
	return localReview{files: changes.files, truncated: changes.truncated, runs: runs, incomplete: changes.incomplete}, nil
}

func (r localReview) report() {
	if len(r.runs) == 0 && !r.incomplete {
		return
	}
	fmt.Println("Local files that run in the fork (excluded from this merge)")
	for _, run := range r.runs {
		fmt.Println("  " + run.Row(ui.SafeInline))
	}
	if r.incomplete {
		fmt.Println("  Partial list. Run coop secrets find --include-ignored in the fork for a fuller review.")
	}
}

// LocalFindings shares fork review's staged and working comparisons with
// coop secrets find. The latter owns its ignored file list and suppresses
// stock templates only when no other version of the file needs review.
func LocalFindings(repo string, inputs hostsurface.Configured, status string, full bool, ignored []string) ([]hostsurface.Finding, map[string]bool) {
	c := localStatus(status, full, 0)
	if !full {
		return inputs.Findings(c.changes), c.mixed
	}
	for _, path := range ignored {
		c.changes = append(c.changes, gitdiff.Change{Status: "A", Path: path})
	}
	inputs.HooksFolder = forkspace.HooksFolder(repo)
	return c.runs(context.Background(), repo, inputs), c.mixed
}

type localVersions struct{ head, index string }

type localChanges struct {
	files               []reviewJSONUncommitted
	truncated           bool
	mixed               map[string]bool
	objects             map[string]localVersions
	changes             []gitdiff.Change
	bounded, incomplete bool
}

// Read porcelain v2 -z without splitting filenames on whitespace. The
// display limit applies only to the file list, never to classification.
func localStatus(out string, full bool, limit int) localChanges {
	c := localChanges{bounded: limit > 0, files: []reviewJSONUncommitted{}, mixed: map[string]bool{}, objects: map[string]localVersions{}}
	for len(out) > 0 {
		var entry string
		entry, out, _ = strings.Cut(out, "\x00")
		if len(entry) < 3 {
			continue
		}
		keep := !c.bounded || len(c.changes) < limit
		if !keep && !(entry[0] == '!' && strings.HasSuffix(entry, "/")) {
			c.incomplete = true
		}
		xy, label := "??", entry[2:]
		switch entry[0] {
		case '!', '?':
			if keep && !strings.HasSuffix(label, "/") {
				c.changes = append(c.changes, gitdiff.Change{Status: "A", Path: label})
			}
			if entry[0] == '!' {
				continue // ignored inputs are advisory, never dirty
			}
		case 'u':
			fields := strings.SplitN(entry, " ", 11)
			if len(fields) != 11 {
				continue
			}
			xy, label = fields[1], fields[10]
			if keep {
				c.mixed[label] = true
				c.changes = append(c.changes, gitdiff.Change{Status: "U", Path: label})
			}
		case '1', '2':
			// 1 XY sub mH mI mW hH hI path. A rename adds a score
			// before the path and its old name as the next record.
			n := 9
			if entry[0] == '2' {
				n++
			}
			fields := strings.SplitN(entry, " ", n)
			if len(fields) != n || len(fields[1]) != 2 {
				continue
			}
			path := fields[n-1]
			xy, label = fields[1], path
			if entry[0] == '2' {
				var old string
				old, out, _ = strings.Cut(out, "\x00")
				label = old + " -> " + path
			}
			if keep && full {
				if xy[0] != '.' && xy[0] != 'D' {
					c.changes = append(c.changes, gitdiff.Change{Status: "S", Path: path})
					c.mixed[path] = xy[1] != '.'
				}
				c.objects[path] = localVersions{fields[6], fields[7]}
			}
			if keep && !strings.Contains(xy, "D") && (!full || xy[1] != '.') {
				c.changes = append(c.changes, gitdiff.Change{Status: "M", Path: path})
			}
		default:
			continue
		}
		if len(c.files) < uncommittedFilesMax {
			c.files = append(c.files, reviewJSONUncommitted{Status: strings.ReplaceAll(xy, ".", ""), Path: label})
		} else {
			c.truncated = true
		}
	}
	return c
}

func (c *localChanges) runs(ctx context.Context, repo string, inputs hostsurface.Configured) []hostsurface.Finding {
	if len(c.changes) == 0 {
		return nil
	}
	root, err := safefile.OpenRoot(repo)
	if err == nil {
		defer root.Close()
	}

	// All object IDs came from the same status. Read just the manifests
	// whose executable sections matter, through a single Git process.
	var blobs *forkspace.BlobReader
	defer func() {
		if blobs != nil {
			_ = blobs.Close()
		}
	}()
	remaining, reads := int64(localReviewBytes), localReviewReads
	// Runs flags an unreadable file conservatively. For files beyond the
	// review budget, show a single incomplete-list notice instead.
	skipped := map[string]bool{}
	limit := func(path string) int64 {
		if !c.bounded {
			return policyReadLimit
		}
		if ctx.Err() != nil || reads == 0 || remaining <= 0 {
			c.incomplete = true
			skipped[path] = true
			return 0
		}
		reads--
		return min(remaining, policyReadLimit)
	}
	read := func(path, id string) ([]byte, bool) {
		if strings.Trim(id, "0") == "" {
			return nil, true
		}
		maxBytes := limit(path)
		if maxBytes == 0 {
			return nil, false
		}
		if blobs == nil {
			var err error
			blobs, err = forkspace.ObserveBlobs(ctx, repo)
			if err != nil {
				return nil, false
			}
		}
		body, err := blobs.Read(id, maxBytes)
		remaining -= int64(len(body))
		if err != nil {
			// Read closes its stream on error. A large manifest should not
			// make every later dependency bump look like a script change.
			blobs = nil
			return nil, false
		}
		return body, true
	}
	runs := inputs.Runs(c.changes, func(change gitdiff.Change) ([]byte, []byte, bool) {
		if change.Status == "U" {
			return nil, nil, false
		}
		file := c.objects[change.Path]
		old, ok := read(change.Path, file.head)
		if change.Status == "S" {
			staged, readOK := read(change.Path, file.index)
			return old, staged, ok && readOK
		}
		if root == nil {
			return nil, nil, false
		}
		maxBytes := limit(change.Path)
		if maxBytes == 0 {
			return nil, nil, false
		}
		current, err := safefile.ReadRegular(root, change.Path, maxBytes)
		if err == nil {
			remaining -= int64(len(current))
		} else {
			remaining -= maxBytes
		}
		return old, current, ok && err == nil
	})
	return slices.DeleteFunc(runs, func(f hostsurface.Finding) bool { return skipped[f.Path] })
}
