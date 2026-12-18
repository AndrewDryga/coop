package scaffold

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// PinTools adds to a regular .tool-versions only. Through a link it would change a file the
// project did not name, or create one where a link leads nowhere, so it refuses and writes nothing.
func TestPinToolsRefusesALinkedToolVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string // what the link's target holds, or "" for a link that leads nowhere
	}{
		{"a link to a file in the project", "nodejs 26.0.0\n"},
		{"a link that leads nowhere", ""},
	} {
		dir := t.TempDir()
		target := filepath.Join(dir, "tools", "versions")
		if err := os.Mkdir(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if tc.target != "" {
			if err := os.WriteFile(target, []byte(tc.target), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join("tools", "versions"), filepath.Join(dir, ".tool-versions")); err != nil {
			t.Fatal(err)
		}
		if !ToolVersionsLinked(dir) {
			t.Errorf("%s: not reported as a link", tc.name)
		}
		err := PinTools(dir, []string{"golang 1.26.5"})
		if err == nil || !errors.Is(err, ErrNotRegular) || err.Error() != ".tool-versions is a link, and co:op edits only a regular file" {
			t.Errorf("%s: PinTools = %v, want the refusal of a link", tc.name, err)
		}
		if data, _ := os.ReadFile(target); string(data) != tc.target {
			t.Errorf("%s: the link's target holds %q, want %q", tc.name, data, tc.target)
		}
		if _, err := os.Lstat(target); tc.target == "" && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the refused write created the link's target", tc.name)
		}
		if info, err := os.Lstat(filepath.Join(dir, ".tool-versions")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: the link was replaced", tc.name)
		}
	}
	// A regular file is not a link, and takes the pins.
	dir := t.TempDir()
	if ToolVersionsLinked(dir) {
		t.Error("a missing .tool-versions is reported as a link")
	}
	if err := PinTools(dir, []string{"golang 1.26.5"}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, ".tool-versions")); string(data) != "golang 1.26.5\n" || ToolVersionsLinked(dir) {
		t.Errorf(".tool-versions = %q", data)
	}
}

// The box Dockerfile needs .tool-versions in the checkout when a COPY or ADD line names the file
// as a source, as the Dockerfile setup writes does.
func TestBoxCopiesToolVersions(t *testing.T) {
	stock, err := asdfDockerfile(map[string]bool{"golang": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dockerfile string
		want             bool
	}{
		{"the Dockerfile setup writes", stock, true},
		{"a lowercase instruction with a path prefix", "FROM x\ncopy ./.tool-versions /home/node/\n", true},
		{"several sources", "FROM x\nCOPY --chown=node:node go.mod .tool-versions /work/\n", true},
		{"named only as the destination", "FROM x\nCOPY versions /home/node/.tool-versions\n", false},
		{"named only in a comment and a RUN line", "FROM x\n# COPY .tool-versions /x\nRUN cat .tool-versions\n", false},
		{"no Dockerfile", "", false},
	} {
		dir := t.TempDir()
		if tc.dockerfile != "" {
			if err := os.Mkdir(filepath.Join(dir, ".agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".agent", "Dockerfile"), []byte(tc.dockerfile), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := BoxCopiesToolVersions(dir); got != tc.want {
			t.Errorf("%s: BoxCopiesToolVersions = %v, want %v", tc.name, got, tc.want)
		}
	}
}
