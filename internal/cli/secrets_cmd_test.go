package cli

import (
	"errors"
	"path/filepath"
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
	if !strings.Contains(listing, "GH_TOKEN  api.github.com, github.com") || strings.Contains(listing, "ghp_fixture") {
		t.Fatalf("listing:\n%s", listing)
	}
	removed := captureStderr(t, func() {
		if code, err := a.cmdSecrets([]string{"rm", "GH_TOKEN"}); code != 0 || err != nil {
			t.Fatalf("rm = %d, %v", code, err)
		}
	})
	if !strings.Contains(removed, "Removed GH_TOKEN") {
		t.Fatalf("rm output:\n%s", removed)
	}
	if code, err := a.cmdSecrets([]string{"rm", "GH_TOKEN"}); code != 1 || err == nil || !strings.Contains(err.Error(), "no secret named GH_TOKEN") {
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

func TestSecretsRefusesUnknownVerbsAndArguments(t *testing.T) {
	a, _ := secretsApp(t, "x", true)
	for _, args := range [][]string{{"remove"}, {"--all"}, {"ls", "extra"}, {"rm"}, {"rm", "A", "B"}, {"rm", "--force"}, {"find", "extra"}, {"find", "--bogus"}} {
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
