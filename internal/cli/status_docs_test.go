package cli

import (
	"os"
	"reflect"
	"strings"
	"testing"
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
