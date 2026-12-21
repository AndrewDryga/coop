package scaffold

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

func secretRepo(t *testing.T, content string, present bool) (string, string) {
	t.Helper()
	repo := t.TempDir()
	file := filepath.Join(repo, project.File)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if present {
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo, file
}

// Listing a secret adds its lines and changes no other: comments and every other setting stay.
func TestAddProjectSecretKeepsTheRestOfTheFile(t *testing.T) {
	for name, c := range map[string]struct {
		before, want string
		present      bool
	}{
		"no file": {"", "box:\n  secrets:\n    GH_TOKEN:\n      - \"GET https://api.github.com/**\"\n", false},
		"no box":  {"# mine\nserve:\n  ports:\n    - 3000\n", "# mine\nserve:\n  ports:\n    - 3000\nbox:\n  secrets:\n    GH_TOKEN:\n      - \"GET https://api.github.com/**\"\n", true},
		"box without secrets": {"box:\n    egress: filtered # keep\nserve:\n  ports:\n    - 3000\n",
			"box:\n    egress: filtered # keep\n    secrets:\n      GH_TOKEN:\n        - \"GET https://api.github.com/**\"\nserve:\n  ports:\n    - 3000\n", true},
		"secrets with one": {"box:\n  secrets:\n    # the first\n    A_KEY:\n      - GET https://a.example.com/x\n  egress: filtered\n",
			"box:\n  secrets:\n    # the first\n    A_KEY:\n      - GET https://a.example.com/x\n    GH_TOKEN:\n      - \"GET https://api.github.com/**\"\n  egress: filtered\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.before, c.present)
			if err := AddProjectSecret(repo, "GH_TOKEN", []string{"GET https://api.github.com/**"}); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(file)
			if err != nil || string(got) != c.want {
				t.Fatalf("file =\n%s\nwant\n%s\n(%v)", got, c.want, err)
			}
			p, err := project.Load(repo)
			if err != nil || len(p.Box.Secrets["GH_TOKEN"].Requests) != 1 {
				t.Fatalf("loaded = %+v, %v", p, err)
			}
		})
	}
}

// What co:op's parser refuses is never written, and neither is a second entry for a listed name.
func TestAddProjectSecretRefusals(t *testing.T) {
	const before = "box:\n  secrets:\n    A_KEY:\n      - GET https://a.example.com/x\n"
	for name, c := range map[string]struct {
		file     string
		secret   string
		requests []string
	}{
		"listed already":        {before, "A_KEY", []string{"GET https://a.example.com/y"}},
		"a name with syntax":    {before, "B: {x: y}", []string{"GET https://a.example.com/y"}},
		"a name with a line":    {before, "B\nserve", []string{"GET https://a.example.com/y"}},
		"a digit first":         {before, "1B", []string{"GET https://a.example.com/y"}},
		"no request":            {before, "B_KEY", nil},
		"plain HTTP":            {before, "B_KEY", []string{"GET http://a.example.com/y"}},
		"no method":             {before, "B_KEY", []string{"https://a.example.com/y"}},
		"a request with a line": {before, "B_KEY", []string{"GET https://a.example.com/y\n      - GET https://evil.example.com/"}},
		"box plumbing":          {before, "HTTPS_PROXY", []string{"GET https://a.example.com/y"}},
		"flow secrets":          {"box:\n  secrets: {A_KEY: [\"GET https://a.example.com/x\"]}\n", "B_KEY", []string{"GET https://a.example.com/y"}},
		"flow box":              {"box: {egress: filtered}\n", "B_KEY", []string{"GET https://a.example.com/y"}},
		"a flow value last":     {"box:\n  hide: [\n    a,\n    b\n  ]\n", "B_KEY", []string{"GET https://a.example.com/y"}},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.file, true)
			if err := AddProjectSecret(repo, c.secret, c.requests); err == nil {
				t.Fatal("accepted")
			}
			if got, _ := os.ReadFile(file); string(got) != c.file {
				t.Errorf("the file changed:\n%s", got)
			}
		})
	}
	repo, _ := secretRepo(t, before, true)
	if err := AddProjectSecret(repo, "A_KEY", []string{"GET https://a.example.com/y"}); !errors.Is(err, ErrSecretListed) {
		t.Errorf("a listed name: %v", err)
	}
	// A request is written in the form the parser reads it in.
	if err := AddProjectSecret(repo, "B_KEY", []string{"GET https://B.Example.com/**", "POST https://b.example.com/v1/x"}); err != nil {
		t.Fatal(err)
	}
	if p, err := project.Load(repo); err != nil || len(p.Box.Secrets) != 2 || strings.Join(p.Box.Secrets["B_KEY"].Requests, ",") != "GET https://b.example.com/**,POST https://b.example.com/v1/x" {
		t.Errorf("loaded = %+v, %v", p, err)
	}
}

// Taking a secret out removes its own lines and changes no other.
func TestRemoveProjectSecretKeepsTheRestOfTheFile(t *testing.T) {
	for name, c := range map[string]struct{ before, want string }{
		"one of two": {"box:\n  secrets:\n    # the first\n    A_KEY:\n      - GET https://a.example.com/x\n    GH_TOKEN:\n      - \"GET https://api.github.com/**\"\n      - GET https://b.example.com/y\n  egress: filtered # keep\n",
			"box:\n  secrets:\n    # the first\n    A_KEY:\n      - GET https://a.example.com/x\n  egress: filtered # keep\n"},
		"the only one": {"# mine\nbox:\n  egress: filtered\n  secrets:\n    GH_TOKEN:\n      - GET https://api.github.com/**\nserve:\n  ports:\n    - 3000\n",
			"# mine\nbox:\n  egress: filtered\nserve:\n  ports:\n    - 3000\n"},
		"windows line ends": {"box:\r\n  secrets:\r\n    A_KEY:\r\n      - GET https://a.example.com/x\r\n    GH_TOKEN:\r\n      - GET https://api.github.com/**\r\n",
			"box:\r\n  secrets:\r\n    A_KEY:\r\n      - GET https://a.example.com/x\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.before, true)
			if err := RemoveProjectSecret(repo, "GH_TOKEN"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Fatalf("file:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

func TestRemoveProjectSecretRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		before  string
		present bool
		want    error
	}{
		"no file":               {"", false, ErrSecretNotListed},
		"not listed":            {"box:\n  secrets:\n    A_KEY:\n      - GET https://a.example.com/x\n", true, ErrSecretNotListed},
		"a flow list":           {"box:\n  secrets: {GH_TOKEN: [\"GET https://api.github.com/**\"]}\n", true, ErrSecretLayout},
		"a value on many lines": {"box:\n  secrets:\n    GH_TOKEN:\n      - >-\n        GET\n        https://api.github.com/**\n    A_KEY:\n      - GET https://a.example.com/x\n", true, ErrSecretLayout},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := secretRepo(t, c.before, c.present)
			if err := RemoveProjectSecret(repo, "GH_TOKEN"); !errors.Is(err, c.want) {
				t.Fatalf("error = %v, want %v", err, c.want)
			}
			if got, _ := os.ReadFile(file); string(got) != c.before {
				t.Fatalf("the file changed: %q", got)
			}
		})
	}
}
