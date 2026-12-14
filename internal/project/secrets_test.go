package project

import (
	"slices"
	"strings"
	"testing"
)

func TestParseSecretsCanonicalizesLines(t *testing.T) {
	p, err := Parse([]byte(`box:
  secrets:
    GH_TOKEN:
      - GET  https://API.github.com/repos/o/r/**
      - POST https://api.github.com/graphql
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"GET https://api.github.com/repos/o/r/**", "POST https://api.github.com/graphql"}
	if got := p.Box.Secrets["GH_TOKEN"].Requests; !slices.Equal(got, want) {
		t.Fatalf("secrets = %q, want %q", got, want)
	}
}

func TestParseSecretsRefusesWhatCoopCannotEnforce(t *testing.T) {
	many := "box:\n  secrets:\n"
	for i := range maxSecrets + 1 {
		many += "    S" + strings.Repeat("X", i+1) + ": [\"GET https://api.github.com/user\"]\n"
	}
	for body, want := range map[string]string{
		"box:\n  secrets:\n    gh-token: [\"GET https://api.github.com/user\"]\n":                                "POSIX environment name",
		"box:\n  secrets:\n    COOP_TOKEN: [\"GET https://api.github.com/user\"]\n":                              "reserved COOP_",
		"box:\n  secrets:\n    https_proxy: [\"GET https://api.github.com/user\"]\n":                             "reach its broker",
		"box:\n  secrets:\n    GH_TOKEN: []\n":                                                                   "lists no requests",
		"box:\n  secrets:\n    GH_TOKEN: [\"GET http://api.github.com/user\"]\n":                                 `box.secrets.GH_TOKEN line 1 "GET http://api.github.com/user" needs a URL that starts with https://`,
		"box:\n  secrets:\n    GH_TOKEN: [\"GET https://api.github.com/a\", \"GET https://API.github.com/a\"]\n": "twice",
		"box:\n  env:\n    GH_TOKEN: x\n  secrets:\n    GH_TOKEN: [\"GET https://api.github.com/user\"]\n":       "both box.env and box.secrets",
		"box:\n  secrets:\n    GH_TOKEN: GET https://api.github.com/user\n":                                      "should be a list",
		many: "more than 16 secrets",
		"box:\n  secrets:\n    " + strings.Repeat("A", 65) + ": [\"GET https://api.github.com/user\"]\n": "longer than 64",
	} {
		_, err := Parse([]byte(body))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want an error containing %q", body, err, want)
		}
	}
}

func TestParseSecretsBoundsHosts(t *testing.T) {
	body := "box:\n  secrets:\n    GH_TOKEN:\n"
	for i := range maxSecretHosts + 1 {
		body += "      - GET https://h" + strings.Repeat("x", i+1) + ".example.com/\n"
	}
	if _, err := Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), "more than 32 hosts") {
		t.Fatalf("Parse = %v, want the host bound", err)
	}
}

func TestParseSecretsReadsTheOptionalForm(t *testing.T) {
	p, err := Parse([]byte(`box:
  secrets:
    GH_TOKEN: ["GET https://api.github.com/user"]
    OPENAI_API_KEY:
      optional: true
      requests:
        - POST  https://API.openai.com/v1/**
    NPM_TOKEN:
      requests: ["GET https://registry.npmjs.org/**"]
`))
	if err != nil {
		t.Fatal(err)
	}
	openai := p.Box.Secrets["OPENAI_API_KEY"]
	if !openai.Optional || !slices.Equal(openai.Requests, []string{"POST https://api.openai.com/v1/**"}) {
		t.Fatalf("OPENAI_API_KEY = %+v", openai)
	}
	if got := p.Box.Secrets.Optional(); !slices.Equal(got, []string{"OPENAI_API_KEY"}) {
		t.Fatalf("optional = %q; a list and a mapping without optional are required", got)
	}
	for body, want := range map[string]string{
		"box:\n  secrets:\n    K:\n      optional: yes please\n      requests: [\"GET https://a.example.com/\"]\n":                  "optional should be true or false",
		"box:\n  secrets:\n    K:\n      requests: GET https://a.example.com/\n":                                                    "requests should be a list",
		"box:\n  secrets:\n    K:\n      request: [\"GET https://a.example.com/\"]\n":                                               "no field request",
		"box:\n  secrets:\n    K:\n      optional: true\n":                                                                          "lists no requests",
		"box:\n  secrets:\n    K:\n      optional: true\n      optional: false\n      requests: [\"GET https://a.example.com/\"]\n": "twice",
	} {
		if _, err := Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want an error containing %q", body, err, want)
		}
	}
}
