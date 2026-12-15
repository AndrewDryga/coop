package box

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// Apple's builder skips excluded directories even when a later exception
// selects a descendant. BuildKit rejects the orphan as “changes out of order”.
// The private snapshot already has the selected files and their parents.
// Only the build control files can be present despite an exclusion.
func (b *PreparedProjectBuild) appleDockerfile() (string, error) {
	for _, active := range dockerIgnoreFiles(b.dockerfile) {
		if _, ok := b.files[active]; !ok {
			continue
		}
		data, err := readRepositoryRegularFileNoFollow(b.dir, active, imageInputFileLimit)
		if err != nil {
			return "", err
		}
		match, err := appleIgnoreMatcher(data)
		if err != nil {
			return "", err
		}
		if !match.Exclusions() {
			break
		}
		for name := range b.files {
			if path.Dir(name) == "." {
				continue
			}
			hidden, err := match.MatchesOrParentMatches(name)
			if err != nil {
				return "", err
			}
			if hidden {
				continue
			}
			missing, err := match.MatchesOrParentMatches(path.Dir(name))
			if err != nil {
				return "", err
			}
			if missing {
				return b.appleBuildControls(match, active)
			}
		}
		break
	}
	return b.dockerfile, nil
}

func appleIgnoreMatcher(data []byte) (*patternmatcher.PatternMatcher, error) {
	rules, err := ignorefile.ReadAll(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return patternmatcher.New(rules)
}

// Only the builder sees this pair. COPY sees the original reviewed bytes.
// The snapshot's lease covers this sibling directory through teardown.
func (b *PreparedProjectBuild) appleBuildControls(match *patternmatcher.PatternMatcher, active string) (string, error) {
	var rules strings.Builder
	escape := strings.NewReplacer("\\", "\\\\", "[", "\\[", "*", "\\*", "?", "\\?", "!", "[!]")
	for _, file := range []string{b.dockerfile, active} {
		hidden, err := match.MatchesOrParentMatches(file)
		if err != nil {
			return "", err
		}
		if hidden {
			// The shim transports exclusions as a comma-separated list.
			if strings.ContainsAny(file, ",\r\n") {
				return "", fmt.Errorf("cannot represent Apple build exclusion %q", file)
			}
			rules.WriteString("/" + escape.Replace(file) + "\n")
		}
	}
	// A nonempty ignore file also prevents fallback to the root rules.
	rules.WriteString(".com.apple.container\n")
	data := []byte(rules.String())
	projected, err := appleIgnoreMatcher(data)
	if err != nil {
		return "", err
	}
	for _, entry := range b.entries {
		if entry.mode.IsDir() {
			continue
		}
		name := filepath.ToSlash(entry.rel)
		before, err := match.MatchesOrParentMatches(name)
		if err != nil {
			return "", err
		}
		after, err := projected.MatchesOrParentMatches(name)
		if err != nil {
			return "", err
		}
		if before != after {
			return "", fmt.Errorf("building with Apple Container would change visibility of %q", name)
		}
	}
	recipe, err := readRepositoryRegularFileNoFollow(b.dir, b.dockerfile, imageInputFileLimit)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(b.cleanupDir, "apple-build-")
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(file, recipe, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(file+".dockerignore", data, 0o600); err != nil {
		return "", err
	}
	return filepath.Rel(b.dir, file)
}
