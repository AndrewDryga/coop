package scaffold

import (
	"os"
	"path/filepath"
	"testing"
)

// A .tool-versions is setup's only when its last lines are the ones PinTools adds for the lines
// before them, and, for a file the last commit has, when those lines before are that file.
func TestSetupPinnedTools(t *testing.T) {
	langs := []string{"go"}
	write := func(dir string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name      string
		now       string
		committed string
		tracked   bool
		want      bool
	}{
		{"pins added to the committed file", "nodejs 26.0.0\ngolang 1.26.5\n", "nodejs 26.0.0\n", true, true},
		{"pins added to a committed file with no last line end", "nodejs 26.0.0\ngolang 1.26.5\n", "nodejs 26.0.0", true, true},
		{"pins added to an empty committed file", "golang 1.26.5\n", "", true, true},
		{"a file setup created", "golang 1.26.5\n", "", false, true},
		{"pins added to a file that was never committed", "nodejs 26.0.0\ngolang 1.26.5\n", "", false, true},
		{"the committed file, unchanged", "nodejs 26.0.0\ngolang 1.26.5\n", "nodejs 26.0.0\ngolang 1.26.5\n", true, false},
		{"another line changed too", "nodejs 27.0.0\ngolang 1.26.5\n", "nodejs 26.0.0\n", true, false},
		{"a line added after the pins", "nodejs 26.0.0\ngolang 1.26.5\nruby 3.4.0\n", "nodejs 26.0.0\n", true, false},
		{"another version of the tool", "nodejs 26.0.0\ngolang 1.25.0\n", "nodejs 26.0.0\n", true, false},
		{"a tool setup does not pin", "nodejs 26.0.0\nruby 3.4.0\n", "nodejs 26.0.0\n", true, false},
		{"no last line end", "nodejs 26.0.0\ngolang 1.26.5", "nodejs 26.0.0\n", true, false},
		{"a file that was never committed, with no pin of setup's", "nodejs 26.0.0\n", "", false, false},
	} {
		dir := t.TempDir()
		write(dir, map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": tc.now})
		if got := SetupPinnedTools(dir, langs, []byte(tc.committed), tc.tracked); got != tc.want {
			t.Errorf("%s: SetupPinnedTools = %v, want %v", tc.name, got, tc.want)
		}
	}
	// What PinTools writes is what SetupPinnedTools reads, whatever the file held.
	for _, before := range []string{"", "nodejs 26.0.0", "nodejs 26.0.0\n", "# tools\n\nnodejs 26.0.0\n\n"} {
		dir := t.TempDir()
		write(dir, map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": before})
		if SetupPinnedTools(dir, langs, []byte(before), true) {
			t.Errorf("%q: read as pinned before setup pinned it", before)
		}
		var pins []string
		for _, tc := range Toolchains(dir, langs) {
			pins = append(pins, tc.Pins...)
		}
		if err := PinTools(dir, pins); err != nil {
			t.Fatal(err)
		}
		if !SetupPinnedTools(dir, langs, []byte(before), true) {
			t.Errorf("%q: the file PinTools wrote is not read as pinned", before)
		}
	}
	// A project that names no version has no line setup would write.
	dir := t.TempDir()
	write(dir, map[string]string{"Cargo.toml": "[package]\n", ".tool-versions": "rust <version>\n"})
	if SetupPinnedTools(dir, []string{"rust"}, nil, false) {
		t.Error("a line without a version is read as setup's pin")
	}
	// Setup leaves a line that installs nothing to the person, so a pin after one is theirs.
	dir = t.TempDir()
	write(dir, map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "golang system\ngolang 1.26.5\n"})
	if SetupPinnedTools(dir, langs, []byte("golang system\n"), true) {
		t.Error("a pin added after a system line is read as setup's")
	}
	// A link is not a file setup added to.
	dir = t.TempDir()
	write(dir, map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", "tv": "golang 1.26.5\n"})
	if err := os.Symlink("tv", filepath.Join(dir, ".tool-versions")); err != nil {
		t.Fatal(err)
	}
	if SetupPinnedTools(dir, langs, nil, false) {
		t.Error("a linked .tool-versions is read as pinned by setup")
	}
}
