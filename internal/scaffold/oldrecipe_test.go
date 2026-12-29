package scaffold

import (
	"os"
	"path/filepath"
	"testing"
)

// testdata/oldrecipe holds files co:op 10.1.2, 12.0.0 and 20.1.0 wrote. Setup kept them, so a PHP
// project's build stayed broken after the recipe was fixed and nothing said so. A file with one edit
// is the project's own.
func TestDockerfileOutdatedKnowsWhatEarlierReleasesWrote(t *testing.T) {
	files, err := filepath.Glob("testdata/oldrecipe/*")
	if err != nil || len(files) < 4 {
		t.Fatalf("recipes = %v, %v", files, err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		write(t, repo, ".agent/Dockerfile", string(data))
		if DockerfileOutdated(repo) {
			t.Errorf("%s: outdated with no .tool-versions to write it again from", file)
		}
		write(t, repo, ".tool-versions", "php 8.4.1\n")
		if !DockerfileOutdated(repo) || len(DockerfileNotices(repo)) != 1 {
			t.Errorf("%s: not recognized", file)
		}
		edited := string(data) + "RUN true\n"
		write(t, repo, ".agent/Dockerfile", edited)
		if DockerfileOutdated(repo) {
			t.Errorf("%s: recognized after an edit", file)
		}
		if err := RewriteDockerfile(repo, ""); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, ".agent/Dockerfile")); string(got) != edited {
			t.Errorf("%s: an edited file was replaced", file)
		}
		write(t, repo, ".agent/Dockerfile", string(data))
		if err := RewriteDockerfile(repo, ""); err != nil {
			t.Fatal(err)
		}
		if !Stock(repo, ".agent/Dockerfile") || DockerfileOutdated(repo) {
			t.Errorf("%s: not replaced by this version's recipe", file)
		}
	}
	repo := t.TempDir()
	write(t, repo, ".tool-versions", "php 8.4.1\n")
	if _, err := Init(repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if DockerfileOutdated(repo) {
		t.Error("this version's own recipe reads as an earlier one")
	}
}
