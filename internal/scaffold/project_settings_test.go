package scaffold

import (
	"errors"
	"os"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

func settingsOf(t *testing.T, repo string) ProjectSettings {
	t.Helper()
	settings, err := ReadProjectSettings(repo)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

// Each edit changes the setting's own lines: comments, order and every other setting stay.
func TestSetProjectChecksKeepsTheRestOfTheFile(t *testing.T) {
	for name, c := range map[string]struct {
		before, want string
		present      bool
		checks       []project.Check
	}{
		"no file":        {"", "gate:\n  lint: make lint\n", false, []project.Check{{Name: "lint", Command: "make lint"}}},
		"one command":    {"# top\ngate: make check # all\nserve:\n  ports: [3000]\n", "# top\ngate: make test # all\nserve:\n  ports: [3000]\n", true, []project.Check{{Command: "make test"}}},
		"command to two": {"gate: make check\n", "gate:\n  lint: make lint\n  test: make test\n", true, []project.Check{{Name: "lint", Command: "make lint"}, {Name: "test", Command: "make test"}}},
		"change, add and drop": {"gate: # ours\n    # fast\n    lint: make lint\n    old: make old\n    # slow\n    test: \"make test\"\n\nserve:\n  ports: [3000]\n",
			"gate: # ours\n    # slow\n    test: \"make test\"\n    # fast\n    lint: make lint\n    types: 'echo \"a: b\" # c'\n\nserve:\n  ports: [3000]\n", true,
			[]project.Check{{Name: "test", Command: "make test"}, {Name: "lint", Command: "make lint"}, {Name: "types", Command: `echo "a: b" # c`}}},
		"none left": {"gate:\n  lint: make lint\nserve:\n  ports: [3000]\n", "serve:\n  ports: [3000]\n", true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.before, c.present)
			if err := SetProjectChecks(repo, settingsOf(t, repo).Digest, c.checks); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(file); string(got) != c.want {
				t.Fatalf("file =\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

func TestSetProjectBoxKeepsTheRestOfTheFile(t *testing.T) {
	const before = "box:\n  # network\n  egress: filtered\n  memory: 4g # cap\n  env:\n    # level\n    LOG: debug\n    OLD: x\n  auto_up: false\nserve:\n  ports: [3000]\n"
	repo, file := secretRepo(t, before, true)
	now := settingsOf(t, repo)
	if now.Box.Memory != "4g" || now.Box.Egress != "filtered" || now.Box.Env["LOG"] != "debug" {
		t.Fatalf("settings = %+v", now)
	}
	want := BoxSettings{Memory: "12g", CPUs: "6", Egress: "offline", Env: map[string]string{"LOG": "debug", "RETRIES": "1"}}
	if err := SetProjectBox(repo, now.Digest, want); err != nil {
		t.Fatal(err)
	}
	const after = "box:\n  # network\n  egress: offline\n  memory: 12g # cap\n  env:\n    # level\n    LOG: debug\n    RETRIES: \"1\"\n  auto_up: false\n  cpus: \"6\"\nserve:\n  ports: [3000]\n"
	if got, _ := os.ReadFile(file); string(got) != after {
		t.Fatalf("file =\n%s\nwant\n%s", got, after)
	}
	if err := SetProjectBox(repo, now.Digest, BoxSettings{}); !errors.Is(err, ErrSettingsChanged) {
		t.Fatalf("an edit from an old form = %v", err)
	}
	// Everything the panel holds taken out leaves the settings it does not show.
	if err := SetProjectBox(repo, settingsOf(t, repo).Digest, BoxSettings{}); err != nil {
		t.Fatal(err)
	}
	const cleared = "box:\n  # network\n  auto_up: false\nserve:\n  ports: [3000]\n"
	if got, _ := os.ReadFile(file); string(got) != cleared {
		t.Fatalf("file =\n%s\nwant\n%s", got, cleared)
	}
	empty, emptyFile := secretRepo(t, "", false)
	if err := SetProjectBox(empty, settingsOf(t, empty).Digest, BoxSettings{CPUs: "0.5"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(emptyFile); string(got) != "box:\n  cpus: \"0.5\"\n" {
		t.Fatalf("new file =\n%s", got)
	}
}

func TestProjectSettingsRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		file   string
		change func(repo, digest string) error
	}{
		"a check name with a space": {"gate: x\n", func(r, d string) error {
			return SetProjectChecks(r, d, []project.Check{{Name: "Unit tests", Command: "x"}})
		}},
		"two checks, one unnamed": {"", func(r, d string) error {
			return SetProjectChecks(r, d, []project.Check{{Name: "a", Command: "x"}, {Command: "y"}})
		}},
		"the same name twice": {"", func(r, d string) error {
			return SetProjectChecks(r, d, []project.Check{{Name: "a", Command: "x"}, {Name: "a", Command: "y"}})
		}},
		"a command with a line": {"", func(r, d string) error {
			return SetProjectChecks(r, d, []project.Check{{Command: "x\nserve: 1"}})
		}},
		"a command over two lines": {"gate:\n  a: |\n    one\n    two\n  b: x\n", func(r, d string) error {
			return SetProjectChecks(r, d, []project.Check{{Name: "b", Command: "x"}})
		}},
		"a flow box":  {"box: {memory: 4g}\n", func(r, d string) error { return SetProjectBox(r, d, BoxSettings{Memory: "8g"}) }},
		"bad memory":  {"", func(r, d string) error { return SetProjectBox(r, d, BoxSettings{Memory: "lots"}) }},
		"bad CPUs":    {"", func(r, d string) error { return SetProjectBox(r, d, BoxSettings{CPUs: "-1"}) }},
		"bad network": {"", func(r, d string) error { return SetProjectBox(r, d, BoxSettings{Egress: "none"}) }},
		"a variable name with a space": {"", func(r, d string) error {
			return SetProjectBox(r, d, BoxSettings{Env: map[string]string{"A B": "x"}})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.file, true)
			if err := c.change(repo, settingsOf(t, repo).Digest); err == nil {
				t.Fatal("accepted")
			}
			if got, _ := os.ReadFile(file); string(got) != c.file {
				t.Errorf("the file changed:\n%s", got)
			}
		})
	}
}
