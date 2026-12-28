package box

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// buildExclusions are Docker's rules for what a project build leaves out of its context, from the
// Dockerfile's own ignore file or the project's. Filter the staged bytes as well as their digest.
// Ignored source is mounted at runtime; it cannot affect an explicit image build and must not revoke
// that image when an editor saves it.
type buildExclusions struct {
	active     string // the ignore file in force, or "" when the project has none
	dockerfile string
	matcher    *patternmatcher.PatternMatcher
}

func readBuildExclusions(repo string) (buildExclusions, error) {
	rules := buildExclusions{dockerfile: filepath.FromSlash(project.DockerfilePath(repo))}
	ignoreFiles := dockerIgnoreFiles(rules.dockerfile)
	for _, rel := range ignoreFiles {
		if err := refuseLinkedBuildFile(repo, rel); err != nil {
			return rules, err
		}
	}
	for _, rel := range ignoreFiles {
		data, err := readRepositoryRegularFileNoFollow(repo, rel, imageInputFileLimit)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return rules, fmt.Errorf("read build exclusions %s: %w", rel, err)
		}
		patterns, err := ignorefile.ReadAll(bytes.NewReader(data))
		if err != nil {
			return rules, fmt.Errorf("read build exclusions %s: %w", rel, err)
		}
		if rules.matcher, err = patternmatcher.New(patterns); err != nil {
			return rules, fmt.Errorf("invalid build exclusions %s: %w", rel, err)
		}
		rules.active = rel
		break // An empty Dockerfile-specific file still overrides the root rules.
	}
	return rules, nil
}

// excludes reports whether the rules leave rel out.
func (r buildExclusions) excludes(rel string) (bool, error) {
	// Docker sends its control files even when their own patterns exclude them. This only
	// retains already sanitized entries: exceptions cannot restore secrets or Git output.
	if r.active == "" || rel == r.dockerfile || rel == r.active {
		return false, nil
	}
	excluded, err := r.matcher.MatchesOrParentMatches(filepath.ToSlash(rel))
	if err != nil {
		return false, fmt.Errorf("invalid build exclusions %s: %w", r.active, err)
	}
	return excluded, nil
}

// excludesTree reports whether the rules leave out the folder rel and everything below it, so the
// selection need not walk it. A path below an excluded folder is excluded too, unless an exception
// can match something there. An exception with a wildcard counts as far as its literal folders
// agree with rel, so the answer errs toward walking.
func (r buildExclusions) excludesTree(rel string) (bool, error) {
	excluded, err := r.excludes(rel)
	if err != nil || !excluded {
		return false, err
	}
	folder := rel + string(filepath.Separator)
	if strings.HasPrefix(r.dockerfile, folder) || strings.HasPrefix(r.active, folder) {
		return false, nil
	}
	for _, pattern := range r.matcher.Patterns() {
		if !pattern.Exclusion() {
			continue
		}
		literal := pattern.String()
		if wildcard := strings.IndexAny(literal, `*?[\`); wildcard >= 0 {
			literal = literal[:strings.LastIndexByte(literal[:wildcard], filepath.Separator)+1]
			if strings.HasPrefix(folder, literal) {
				return false, nil
			}
		}
		if strings.HasPrefix(literal, folder) {
			return false, nil
		}
	}
	return true, nil
}
