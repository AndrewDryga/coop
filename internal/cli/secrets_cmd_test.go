package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

func secretsApp(t *testing.T, value string, terminal bool) (*app, *int) {
	t.Helper()
	prompts := 0
	oldRead, oldTTY := readSecretValue, secretInputIsTerminal
	readSecretValue = func(prompt string) ([]byte, error) {
		prompts++
		if value == "" {
			return nil, ui.ErrCancelled
		}
		return []byte(value), nil
	}
	secretInputIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { readSecretValue, secretInputIsTerminal = oldRead, oldTTY })
	return &app{cfg: &config.Config{BoxHome: filepath.Join(t.TempDir(), "coop")}}, &prompts
}

func TestSecretsAddListRemove(t *testing.T) {
	a, prompts := secretsApp(t, "ghp_fixture_value_1", true)
	out := captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com", "github.com"}); code != 0 || err != nil {
			t.Fatalf("add = %d, %v", code, err)
		}
	})
	if *prompts != 1 || !strings.Contains(out, "Saved GH_TOKEN for api.github.com, github.com") || strings.Contains(out, "ghp_fixture") {
		t.Fatalf("add output (prompts %d):\n%s", *prompts, out)
	}
	listing := captureStdout(t, func() {
		if code, err := a.cmdSecrets(nil); code != 0 || err != nil {
			t.Fatalf("list = %d, %v", code, err)
		}
	})
	if !strings.Contains(listing, "GH_TOKEN  api.github.com, github.com") || strings.Contains(listing, "ghp_fixture") || strings.Contains(listing, "more") {
		t.Fatalf("listing:\n%s", listing)
	}
	removed := captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"rm", "GH_TOKEN", "--yes"}); code != 0 || err != nil {
			t.Fatalf("rm = %d, %v", code, err)
		}
	})
	if !strings.Contains(removed, "Removed GH_TOKEN") {
		t.Fatalf("rm output:\n%s", removed)
	}
	if code, err := a.cmdSecrets([]string{"rm", "GH_TOKEN"}); code != 1 || !strings.Contains(usageBlock(t, err), `No secret named "GH_TOKEN" is saved`) {
		t.Fatalf("second rm = %d, %v", code, err)
	}
	empty := captureStderr(t, func() { _, _ = a.cmdSecrets([]string{"ls"}) })
	if !strings.Contains(empty, "No secrets saved.") {
		t.Fatalf("empty listing:\n%s", empty)
	}
}

func TestSecretsAddChecksBeforeAsking(t *testing.T) {
	a, prompts := secretsApp(t, "ghp_fixture_value_1", true)
	for _, args := range [][]string{{"add"}, {"add", "GH_TOKEN"}, {"add", "gh-token", "api.github.com"},
		{"add", "GH_TOKEN", "localhost"}, {"add", "GH_TOKEN", "--hosts", "api.github.com"}} {
		code, err := a.cmdSecrets(args)
		var usage *ui.UsageError
		if code != 2 || !errors.As(err, &usage) {
			t.Errorf("secrets %q = %d, %v; want a usage error", args, code, err)
		}
	}
	if *prompts != 0 {
		t.Fatalf("a refused add asked for the value %d times", *prompts)
	}
	if names := box.SecretNames(a.cfg); len(names) != 0 {
		t.Fatalf("a refused add saved %q", names)
	}
}

func TestSecretsAddNeedsATerminalAndCanBeCancelled(t *testing.T) {
	a, prompts := secretsApp(t, "ghp_fixture_value_1", false)
	code, err := a.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "interactive terminal") || *prompts != 0 {
		t.Fatalf("piped add = %d, %v (prompts %d)", code, err, *prompts)
	}
	cancelled, _ := secretsApp(t, "", true)
	if code, err := cancelled.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com"}); code != interruptedStatus || err != nil {
		t.Fatalf("cancelled add = %d, %v", code, err)
	}
	if names := box.SecretNames(cancelled.cfg); len(names) != 0 {
		t.Fatalf("a cancelled add saved %q", names)
	}
}

// coop secrets rm asks first, as every unrecoverable delete does: piped with no --yes it refuses
// (exit 2), a no keeps the secret (exit 1), and only a yes deletes it.
func TestSecretsRemoveAsksBeforeDeleting(t *testing.T) {
	a, _ := secretsApp(t, "ghp_fixture_value_1", true)
	captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com"}); code != 0 || err != nil {
			t.Fatalf("add = %d, %v", code, err)
		}
	})
	saved := func() bool { return slices.Contains(box.SecretNames(a.cfg), "GH_TOKEN") }
	var code int
	var err error
	captureStderr(t, func() { code, err = a.cmdSecrets([]string{"rm", "GH_TOKEN"}) })
	if got := usageBlock(t, err); code != 2 || !strings.Contains(got, "Confirmation required") || !saved() {
		t.Fatalf("piped rm = %d (saved %v):\n%s", code, saved(), got)
	}
	defer ui.AnswerConfirmationsFrom(strings.NewReader("n\ny\n"))()
	out := captureStderr(t, func() { code, err = a.cmdSecrets([]string{"rm", "GH_TOKEN"}) })
	if code != 1 || !errors.Is(err, ui.ErrReported) || !saved() || !strings.Contains(out, "Permanently delete the saved secret GH_TOKEN?") {
		t.Fatalf("declined rm = %d, %v (saved %v):\n%s", code, err, saved(), out)
	}
	out = captureStderr(t, func() { code, err = a.cmdSecrets([]string{"rm", "GH_TOKEN"}) })
	if code != 0 || err != nil || saved() || !strings.Contains(out, "Removed GH_TOKEN") {
		t.Fatalf("confirmed rm = %d, %v (saved %v):\n%s", code, err, saved(), out)
	}
	// --yes has answered already: no question prints, only the result.
	captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com"}); code != 0 || err != nil {
			t.Fatalf("add = %d, %v", code, err)
		}
	})
	out = captureStderr(t, func() { code, err = a.cmdSecrets([]string{"rm", "--yes", "GH_TOKEN"}) })
	if code != 0 || err != nil || saved() || strings.Contains(out, "?") || !strings.Contains(out, "Removed GH_TOKEN") {
		t.Fatalf("rm --yes = %d, %v (saved %v):\n%s", code, err, saved(), out)
	}
}

// Removing a secret from one project keeps it for the others and says how many still use it.
func TestSecretsRemoveCountsTheProjectsStillUsingIt(t *testing.T) {
	a, _ := secretsApp(t, "ghp_fixture_value_1", true)
	projects := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	a.cfg.RepoOverride = projects[0]
	captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"add", "GH_TOKEN", "api.github.com"}); code != 0 || err != nil {
			t.Fatalf("add = %d, %v", code, err)
		}
	})
	for _, repo := range projects[1:] {
		if err := box.UseSecret(a.cfg, repo, "GH_TOKEN", ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"2 projects still use the value.", "1 project still uses the value."} {
		a.cfg.RepoOverride = projects[i]
		out := captureStderr(t, func() {
			if code, err := a.cmdSecrets([]string{"rm", "GH_TOKEN"}); code != 0 || err != nil {
				t.Fatalf("rm = %d, %v", code, err)
			}
		})
		if !strings.Contains(out, want) {
			t.Errorf("rm in project %d printed %q, want %q", i, out, want)
		}
	}
}

// A secret with many hosts names two and counts the rest, so it widens no row; --json lists every
// host, and a leading --json is the listing's.
func TestSecretsListNamesTwoHostsAndJSONListsEvery(t *testing.T) {
	a, _ := secretsApp(t, "ghp_fixture_value_1", true)
	// The project column shows the project folder's name: give the test its own, so the
	// listing does not depend on what the checkout's folder is called.
	a.cfg.RepoOverride = filepath.Join(t.TempDir(), "coop")
	if err := os.Mkdir(a.cfg.RepoOverride, 0o755); err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for i := range 32 { // the most a secret may have
		hosts = append(hosts, fmt.Sprintf("api%02d.example.com", i))
	}
	captureStderr(t, func() {
		for _, args := range [][]string{append([]string{"add", "MANY"}, hosts...), {"add", "ONE", "api.github.com"}} {
			if code, err := a.cmdSecrets(args); code != 0 || err != nil {
				t.Fatalf("add = %d, %v", code, err)
			}
		}
	})
	listing := captureStdout(t, func() {
		if code, err := a.cmdSecrets([]string{"ls"}); code != 0 || err != nil {
			t.Fatalf("list = %d, %v", code, err)
		}
	})
	for _, want := range []string{
		"  MANY  api00.example.com, api01.example.com +30 more  coop  never used\n",
		"  ONE   api.github.com                                 coop  never used\n",
		"\nEvery host and project: coop secrets ls --json\n",
	} {
		if !strings.Contains(listing, want) {
			t.Errorf("missing %q in:\n%s", want, listing)
		}
	}
	for _, line := range strings.Split(listing, "\n") {
		if len(line) > 80 {
			t.Errorf("a row is %d columns: %q", len(line), line)
		}
	}
	for _, args := range [][]string{{"ls", "--json"}, {"--json"}} {
		var doc secretsJSON
		if err := json.Unmarshal([]byte(captureStdout(t, func() {
			if code, err := a.cmdSecrets(args); code != 0 || err != nil {
				t.Fatalf("secrets %q = %d, %v", args, code, err)
			}
		})), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Version != 2 || len(doc.Secrets) != 2 || doc.Secrets[0].Name != "MANY" || !slices.Equal(doc.Secrets[0].Hosts, hosts) || len(doc.Secrets[0].Projects) != 1 {
			t.Errorf("secrets %q = %+v", args, doc)
		}
	}
}

func TestSecretsRefusesUnknownVerbsAndArguments(t *testing.T) {
	a, _ := secretsApp(t, "x", true)
	for _, args := range [][]string{{"remove"}, {"--all"}, {"ls", "extra"}, {"ls", "--json", "extra"}, {"--jsn"}, {"rm"}, {"rm", "A", "B"}, {"rm", "--force"}, {"rm", "A", "--force"}, {"find", "extra"}, {"find", "--bogus"}} {
		if code, err := a.cmdSecrets(args); code != 2 || err == nil {
			t.Errorf("secrets %q = %d, %v; want a usage error", args, code, err)
		}
	}
}

func TestSecretUsageReadsInAFewWords(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		usage box.SecretUse
		want  string
	}{
		{box.SecretUse{}, "never used"},
		{box.SecretUse{Uses: 1, LastUse: now}, "1 use · last just now"},
		{box.SecretUse{Uses: 312, LastUse: now.Add(-2 * time.Hour), Refused: 3, LastRefused: now.Add(-26 * time.Hour)}, "312 uses · last 2 hours ago · 3 refused, last yesterday"},
		{box.SecretUse{Refused: 2, LastRefused: now}, "never used · 2 refused, last just now"},
	} {
		if got := usageText(c.usage); got != c.want {
			t.Errorf("usageText(%+v) = %q, want %q", c.usage, got, c.want)
		}
	}
}

// Giving a project a saved value is for a person at a terminal, as saving one is.
func TestSecretsUseNeedsATerminal(t *testing.T) {
	a, _ := secretsApp(t, "", false)
	if code, err := a.cmdSecrets([]string{"use", "GH_TOKEN"}); code != 2 || err == nil || !strings.Contains(err.Error(), "needs an interactive terminal") {
		t.Fatalf("use with no terminal = %d, %v", code, err)
	}
}
