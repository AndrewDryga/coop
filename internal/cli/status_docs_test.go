package cli

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// A program reads coop status --json by its documentation, so docs/configuration.md names every field.
func TestDocsNameEveryStatusField(t *testing.T) {
	data, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(data), "\n`coop status --json` is for a program")
	section, _, found := strings.Cut(section, "\nWith `--watch`, each line is a whole document")
	if !found {
		t.Fatal("docs/configuration.md has no section on coop status --json")
	}
	for _, part := range []any{statusJSON{}, statusRun{}, statusLoop{}, statusContainer{}, statusStray{}, statusBranch{}, statusBoxBuild{}, statusChecks{}, statusWorktree{}, statusServePort{}, statusForkApproval{}} {
		typ := reflect.TypeOf(part)
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && !strings.Contains(section, "`"+name+"`") {
				t.Errorf("docs/configuration.md does not name %s of %s", name, typ.Name())
			}
		}
	}
}

// The fork review's table of files that can run lists each folder whose files it shows as a Git hook.
func TestDocsListTheGitHookFolders(t *testing.T) {
	data, err := os.ReadFile("../../docs/forks.md")
	if err != nil {
		t.Fatal(err)
	}
	_, row, _ := strings.Cut(string(data), "\n| `Git hook` | ")
	row, _, _ = strings.Cut(row, "\n")
	hook := hostsurface.PublicationBlocker("A", ".githooks/pre-commit")
	for _, folder := range []string{".githooks", ".git-hooks", "githooks", ".husky"} {
		if hostsurface.PublicationBlocker("A", folder+"/pre-commit") != hook {
			t.Errorf("%s/ is not reviewed as a hook folder", folder)
		}
		if !strings.Contains(row, "`"+folder+"/`") {
			t.Errorf("the Git hook row of docs/forks.md leaves out %s/", folder)
		}
	}
}
