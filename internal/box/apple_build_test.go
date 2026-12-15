package box

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppleBuildNestedException(t *testing.T) {
	pinHome(t)
	const recipe = "ARG COOP_BASE_IMAGE\nFROM ${COOP_BASE_IMAGE}\nCOPY .tool-versions /pin\nCOPY tools/nested/in /copy\n"
	for _, specific := range []bool{false, true} {
		active := ".dockerignore"
		if specific {
			active = ".agent/Dockerfile.dockerignore"
		}
		t.Run(active, func(t *testing.T) {
			repo, write := gitProject(t, recipe)
			write(".tool-versions", "pin")
			write("tools/nested/in", "value")
			write("tools/nested/other", "no")
			write("tools/extra", "no")
			if specific {
				write(".dockerignore", "tools/**\n")
			}
			write(active, "**\n!.tool-versions\n!tools/nested/in\n")
			build, err := snapshotProjectBuild(t.Context(), t.TempDir(), repo)
			if err != nil {
				t.Fatal(err)
			}
			defer build.Close()
			if err := build.verifySnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			file, err := build.appleDockerfile()
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(build.dir, file)
			if got, err := os.ReadFile(name); err != nil || string(got) != recipe {
				t.Fatalf("recipe changed %v", err)
			}
			ignore := name + ".dockerignore"
			if file == build.dockerfile {
				ignore = filepath.Join(build.dir, active)
			}
			data, err := os.ReadFile(ignore)
			if err != nil {
				t.Fatal(err)
			}
			matcher, err := appleIgnoreMatcher(data)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"tools", "tools/nested", "tools/nested/in", ".tool-versions", ".agent/Dockerfile", active, "tools/nested/other", "tools/extra"} {
				_, included := build.files[path]
				hidden, err := matcher.MatchesOrParentMatches(path)
				want := path == "tools" || path == "tools/nested" || path == "tools/nested/in" || path == ".tool-versions"
				if err != nil || (included && !hidden) != want {
					t.Errorf("%s staged=%v hidden=%v want visible=%v: %v", path, included, hidden, want, err)
				}
			}
			if err := build.verifySnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAppleBuildControlVisibility(t *testing.T) {
	pinHome(t)
	for _, tc := range []struct {
		name, file, patterns string
		external, reject     bool
	}{
		{"control only", ".agent/Dockerfile", "**\n!.agent/Dockerfile\n", true, false},
		{"ordinary", ".agent/Dockerfile", "*.md\n", false, false},
		{"leading bang", "!Build", "**\n!dir/src\n", true, false},
		{"comma", "build,me", "**\n!dir/src\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, write := gitProject(t, reusableDockerfile)
			if tc.file != ".agent/Dockerfile" {
				write(".agent/project.yaml", "box:\n  dockerfile: '"+tc.file+"'\n")
				write(tc.file, reusableDockerfile)
			}
			write("dir/src", "selected")
			write(".dockerignore", tc.patterns)
			b, err := snapshotProjectBuild(t.Context(), t.TempDir(), repo)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if err := b.verifySnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := b.appleDockerfile()
			if tc.reject {
				if err == nil {
					t.Fatal("accepted a rule Apple splits on commas")
				}
				return
			}
			if err != nil || (got != tc.file) != tc.external {
				t.Fatalf("builder recipe %q: %v", got, err)
			}
			if tc.external {
				data, err := os.ReadFile(filepath.Join(b.dir, got) + ".dockerignore")
				if err != nil {
					t.Fatal(err)
				}
				match, err := appleIgnoreMatcher(data)
				if err != nil {
					t.Fatal(err)
				}
				hidden, err := match.MatchesOrParentMatches(tc.file)
				if err != nil || hidden != (tc.file == "!Build") {
					t.Fatalf("control visibility changed: hidden %v, error %v", hidden, err)
				}
			}
		})
	}
}
