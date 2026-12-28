package box

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

func TestBuildContextHonorsDockerignore(t *testing.T) {
	pinHome(t)
	for _, tc := range []struct {
		name, root, specific, config string
		want                         []string
	}{
		{name: "root rules", root: "**\n!main.go\n", want: []string{".agent/Dockerfile", ".dockerignore", "main.go"}},
		{name: "specific overrides root", root: "main.go\n", specific: "**\n!main.go\n", want: []string{".agent/Dockerfile", ".agent/Dockerfile.dockerignore", "main.go"}},
		{name: "empty specific overrides root", root: "main.go\n", specific: "# empty\n", want: []string{".agent/Dockerfile", ".agent/Dockerfile.dockerignore", ".dockerignore", "main.go", "notes.txt"}},
		{name: "nested exception", root: "**\n!tools/nested/input.txt\n", want: []string{".agent/Dockerfile", ".dockerignore", "tools/nested/input.txt"}},
		{name: "custom Dockerfile", root: "main.go\n", specific: "**\n!main.go\n", config: "box:\n  dockerfile: docker/box.Dockerfile\n", want: []string{"docker/box.Dockerfile", "docker/box.Dockerfile.dockerignore", "main.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, write := gitProject(t, reusableDockerfile)
			write("notes.txt", "not a build input\n")
			write("tools/nested/input.txt", "selected\n")
			write(".dockerignore", tc.root)
			dockerfile := ".agent/Dockerfile"
			if tc.config != "" {
				write(".agent/project.yaml", tc.config)
				dockerfile = "docker/box.Dockerfile"
				write(dockerfile, reusableDockerfile)
			}
			if tc.specific != "" {
				write(dockerfile+".dockerignore", tc.specific)
			}
			entries, err := buildContextSelection(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, entry := range entries {
				if !entry.mode.IsDir() {
					files = append(files, filepath.ToSlash(entry.rel))
				}
			}
			if tc.name == "empty specific overrides root" {
				tc.want = append(tc.want, ".gitignore", "tools/nested/input.txt")
			}
			slices.Sort(tc.want)
			if !slices.Equal(files, tc.want) {
				t.Fatalf("selected files = %v, want %v", files, tc.want)
			}
			dir, digest, cleanup, err := stageContextEntries(t.Context(), repo, entries)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if err := validateProjectBuildFiles(dir, entries, dockerfile); err != nil {
				t.Fatal(err)
			}
			if live := projectContextDigest(t, repo); live != digest {
				t.Fatalf("staged digest %s != live %s", digest, live)
			}
			for _, file := range files {
				if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDockerignoredEditsDoNotChangeBuildInputs(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write(".agent/Dockerfile.dockerignore", "**\n!main.go\n")
	write("docs/notes.txt", "before\n")
	digest := projectContextDigest(t, repo)
	write("docs/notes.txt", "after\n")
	write("new/source/file.go", "package source\n")
	if err := os.Chmod(filepath.Join(repo, "docs/notes.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := projectContextDigest(t, repo); got != digest {
		t.Fatal("excluded source edits or directories changed the build fingerprint")
	}
	if err := os.Remove(filepath.Join(repo, "docs/notes.txt")); err != nil {
		t.Fatal(err)
	}
	if got := projectContextDigest(t, repo); got != digest {
		t.Fatal("deleting excluded source changed the build fingerprint")
	}
	write("main.go", "package main // changed build input\n")
	if got := projectContextDigest(t, repo); got == digest {
		t.Fatal("changed selected build input did not change the fingerprint")
	}
}

func TestDockerignoreCannotRestoreSanitizedInputs(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write(".dockerignore", "**\n!main.go\n!.env\n!.git/**\n!build/**\n!.agent/project.yaml\n")
	write(".env", "SECRET=hidden\n")
	write("build/generated", "ignored output\n")
	write(".agent/project.yaml", "box:\n  egress: filtered\n")
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		rel := filepath.ToSlash(entry.rel)
		if rel == ".env" || rel == ".agent/project.yaml" || strings.HasPrefix(rel, ".git/") || strings.HasPrefix(rel, "build/") {
			t.Fatalf("Dockerignore restored sanitized input %s", rel)
		}
	}
}

// Skipping an excluded folder must select exactly the files Docker's matcher keeps one by one,
// whatever the order, wildcards and nesting of the rules.
func TestExcludedFoldersHideNoSelectedFile(t *testing.T) {
	var files []string
	for _, a := range []string{"", "src/", "srcs/", "docs/"} {
		for _, b := range []string{"", "gen/", "a.b/"} {
			for _, c := range []string{"", "deep/"} {
				for _, name := range []string{"x.go", "y.txt", "gen"} {
					if b == "" && c == "" && name == "gen" {
						continue // a folder elsewhere in this tree
					}
					files = append(files, a+b+c+name)
				}
			}
		}
	}
	rules := []string{"**", "*", "src", "src/", "src/gen", "src/**", "*/gen", "**/gen", "docs", "**/*.go", "src/gen/deep", "a.b", "src?", "[ds]*",
		"!src", "!src/gen", "!src/gen/deep/x.go", "!**/x.go", "!*/gen", "!src/*/deep", "!src/**", "!sr*/gen/x.go", "!docs/a.b", "!/docs/y.txt", "!src/[g]en", "!x.go"}
	random := rand.New(rand.NewPCG(1, 20))
	skipped := 0
	for range 20000 {
		patterns := make([]string, 1+random.IntN(5))
		for i := range patterns {
			patterns[i] = rules[random.IntN(len(rules))]
		}
		cleaned, err := ignorefile.ReadAll(strings.NewReader(strings.Join(patterns, "\n")))
		if err != nil {
			t.Fatal(err)
		}
		matcher, err := patternmatcher.New(cleaned)
		if err != nil {
			t.Fatal(err)
		}
		exclusions := buildExclusions{active: ".dockerignore", dockerfile: ".agent/Dockerfile", matcher: matcher}
		for _, file := range files {
			for dir := filepath.Dir(file); dir != "."; dir = filepath.Dir(dir) {
				skip, err := exclusions.excludesTree(dir)
				if err != nil {
					t.Fatal(err)
				}
				if !skip {
					continue
				}
				skipped++
				if excluded, err := matcher.MatchesOrParentMatches(file); err != nil || !excluded {
					t.Fatalf("rules %q skip %s, and Docker sends %s (%v)", patterns, dir, file, err)
				}
			}
		}
	}
	if skipped < 10000 {
		t.Fatalf("only %d skipped folders checked", skipped)
	}
}

// A database container leaves its data folder unreadable to the person who builds. Naming it in the
// ignore file is what Docker's own refusal asks for, so the build must not try to read it.
func TestExcludedUnreadableFolderDoesNotStopTheBuild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write(".dockerignore", "data\n")
	write("data/postgres/PG_VERSION", "17\n")
	data := filepath.Join(repo, "data/postgres")
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o755) })
	if _, err := buildContextSelection(t.Context(), repo); err != nil {
		t.Fatalf("an excluded folder stopped the build: %v", err)
	}
}

// Every filtered launch of a project with a box Dockerfile selects its build context.
func BenchmarkBuildContextSelection(b *testing.B) {
	repo, write := gitProject(b, reusableDockerfile)
	write(".agent/Dockerfile.dockerignore", scaffold.ToolchainDockerignore)
	write(".tool-versions", "python 3.12.12\n")
	for i := range 20000 {
		write(fmt.Sprintf("src/pkg%03d/file%d.go", i/50, i), "package x\n")
	}
	for b.Loop() {
		if _, err := buildContextSelection(b.Context(), repo); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBuildContextRejectsInvalidDockerignore(t *testing.T) {
	for _, kind := range []string{"syntax", "symlink", "oversized", "gitignored", "shadowed"} {
		t.Run(kind, func(t *testing.T) {
			repo, write := gitProject(t, reusableDockerfile)
			path := filepath.Join(repo, ".agent/Dockerfile.dockerignore")
			switch kind {
			case "syntax":
				write(".agent/Dockerfile.dockerignore", "[\n")
			case "symlink":
				write("outside.txt", "**\n")
				if err := os.Symlink("../outside.txt", path); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				write(".agent/Dockerfile.dockerignore", strings.Repeat("#", imageInputFileLimit+1))
			case "gitignored":
				write(".gitignore", ".agent/Dockerfile.dockerignore\n")
				write(".agent/Dockerfile.dockerignore", "**\n")
			case "shadowed":
				write(".coopignore", ".agent/Dockerfile.dockerignore\n")
				write(".agent/Dockerfile.dockerignore", "**\n")
			}
			if _, err := buildContextSelection(t.Context(), repo); err == nil {
				t.Fatal("invalid active Dockerignore was accepted")
			}
		})
	}
}

// The Dockerfile coop init generates copies one file, and the context file init writes beside it
// names that file: an edited test asks for no build, a changed pin does.
func TestGeneratedToolchainContextIsThePinFile(t *testing.T) {
	pinHome(t)
	dockerfile, err := scaffold.ToolchainDockerfile([]byte("python 3.12.12\n"))
	if err != nil {
		t.Fatal(err)
	}
	repo, write := gitProject(t, dockerfile)
	write(".agent/Dockerfile.dockerignore", scaffold.ToolchainDockerignore)
	write(".tool-versions", "python 3.12.12\n")
	write("tests/test_version.py", "# before\n")
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.rel)
	}
	if want := []string{".agent", ".agent/Dockerfile", ".agent/Dockerfile.dockerignore", ".tool-versions"}; !slices.Equal(got, want) {
		t.Fatalf("build context = %v, want %v", got, want)
	}
	digest := projectContextDigest(t, repo)
	write("tests/test_version.py", "# after\n")
	write("tests/qa_input_probe.py", "# a new test\n")
	if projectContextDigest(t, repo) != digest {
		t.Fatal("a test edit changed the build inputs of an image that copies only the pin file")
	}
	write(".tool-versions", "python 3.12.13\n")
	if projectContextDigest(t, repo) == digest {
		t.Fatal("a changed pin left the build inputs unchanged")
	}
	write(".tool-versions", "python 3.12.12\n")
	if projectContextDigest(t, repo) != digest {
		t.Fatal("the restored pin did not restore the build inputs")
	}
	write(".agent/Dockerfile", dockerfile+"RUN true\n")
	if projectContextDigest(t, repo) == digest {
		t.Fatal("a changed Dockerfile left the build inputs unchanged")
	}
}
