package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// askerRe matches a string literal that makes a file or a project the one who requests or asks
// for access, as ".agent/project.yaml requests changes to network access." did. The rule
// say-what-changed-not-who-asks wants the fact instead: what changed and whether it is approved.
var askerRe = regexp.MustCompile(`"[^"]*(\.agent/project\.yaml|[Tt]his project|[Tt]he project|[Tt]he file) (requests|asks for|asks to|wants)`)

func TestAskerDetector(t *testing.T) {
	for _, s := range []string{
		`Cause: ".agent/project.yaml requests changes to network access."`,
		`Reason: "this project asks for network access that has not been approved"`,
		`line("The project asks for network rules you have not approved.".into())`,
		`"The file wants a new rule"`,
	} {
		if !askerRe.MatchString(s) {
			t.Errorf("askerRe should flag %s", s)
		}
	}
	for _, s := range []string{
		`Cause: "Network rules changed since your last approval."`,
		`"The network settings in " + project.File + " cannot be approved: "`,
		`// what .agent/project.yaml asks for is reviewed by coop approve`,
		`"As set in .agent/project.yaml, "`,
	} {
		if askerRe.MatchString(s) {
			t.Errorf("askerRe should not flag %s", s)
		}
	}
}

// TestNoMessageSaysAFileAsks scans the CLI's and the desktop app's sources, tests aside.
func TestNoMessageSaysAFileAsks(t *testing.T) {
	for _, root := range []string{"internal", filepath.Join("gui", "src")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			source := strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".rs")
			if !source {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if askerRe.MatchString(line) {
					t.Errorf("%s:%d makes a file or project the asker; say what changed: %s", path, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
