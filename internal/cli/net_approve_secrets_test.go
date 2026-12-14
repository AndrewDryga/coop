package cli

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestApprovalShowsWhatEachSecretMayBeUsedFor(t *testing.T) {
	before := &networkstate.Approval{Secrets: map[string][]string{
		"GH_TOKEN":  {"GET https://api.github.com/repos/o/r/**", "POST https://api.github.com/gists"},
		"NPM_TOKEN": {"GET https://registry.npmjs.org/**"},
	}}
	requested := map[string][]string{"GH_TOKEN": {"GET https://api.github.com/repos/o/r/**", "POST https://api.github.com/graphql"}}
	var b strings.Builder
	writeSecretsChange(&b, ui.Palette{}, before, &networkstate.Approval{Secrets: requested}, egress.Open)
	want := `
SECRETS (+ new, - removed)
  GH_TOKEN may be used for:
      GET https://api.github.com/repos/o/r/**
    - POST https://api.github.com/gists
    + POST https://api.github.com/graphql
  NPM_TOKEN will no longer be used for:
    - GET https://registry.npmjs.org/**
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	writeSecretsChange(&b, ui.Palette{}, nil, &networkstate.Approval{}, egress.Filtered)
	if b.String() != "" {
		t.Fatalf("a project with no secrets printed %q", b.String())
	}
	b.Reset()
	writeSecretsChange(&b, ui.Palette{}, nil, &networkstate.Approval{Secrets: requested}, egress.Filtered)
	if !strings.HasSuffix(b.String(), "  Filtered runs also allow these requests without the secret.\n") {
		t.Fatalf("a filtered approval does not say its lines open requests:\n%s", b.String())
	}
}

func TestApprovalMarksAnOptionalSecret(t *testing.T) {
	after := &networkstate.Approval{Secrets: map[string][]string{
		"GH_TOKEN":       {"GET https://api.github.com/user"},
		"OPENAI_API_KEY": {"POST https://api.openai.com/v1/**"},
	}, OptionalSecrets: []string{"OPENAI_API_KEY"}}
	var b strings.Builder
	writeSecretsChange(&b, ui.Palette{}, nil, after, egress.Open)
	if got := b.String(); !strings.Contains(got, "  GH_TOKEN may be used for:\n") || !strings.Contains(got, "  OPENAI_API_KEY (optional) may be used for:\n") {
		t.Fatalf("got:\n%s", got)
	}
}

// A flag flip alone leaves every line unchanged, so the name says what approval is asked for.
func TestApprovalMarksAnOptionalFlip(t *testing.T) {
	lines := map[string][]string{"OPENAI_API_KEY": {"POST https://api.openai.com/v1/**"}}
	for _, c := range []struct {
		before, after []string
		want          string
	}{
		{nil, []string{"OPENAI_API_KEY"}, "  OPENAI_API_KEY (now optional) may be used for:\n"},
		{[]string{"OPENAI_API_KEY"}, nil, "  OPENAI_API_KEY (now required) may be used for:\n"},
		{[]string{"OPENAI_API_KEY"}, []string{"OPENAI_API_KEY"}, "  OPENAI_API_KEY (optional) may be used for:\n"},
	} {
		var b strings.Builder
		before := &networkstate.Approval{Secrets: lines, OptionalSecrets: c.before}
		writeSecretsChange(&b, ui.Palette{}, before, &networkstate.Approval{Secrets: lines, OptionalSecrets: c.after}, egress.Open)
		if !strings.Contains(b.String(), c.want) {
			t.Errorf("%v → %v: got:\n%s", c.before, c.after, b.String())
		}
	}
}
