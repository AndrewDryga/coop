package project

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestServePortsTakeNumbersAndNamedMappings(t *testing.T) {
	p, err := Parse([]byte("serve:\n  ports:\n    - 5173\n    - {port: 4000, name: api, ready: /health, ready_timeout: 10m, scheme: https}\n  command: ./run\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{5173, 4000}; !reflect.DeepEqual(p.Serve.Ports, want) {
		t.Fatalf("Ports = %v, want %v", p.Serve.Ports, want)
	}
	want := []ServePort{{Port: 5173}, {Port: 4000, Name: "api", Ready: "/health", ReadyTimeout: 10 * time.Minute, Scheme: "https"}}
	if !reflect.DeepEqual(p.Serve.Named, want) || p.Serve.Command != "./run" {
		t.Fatalf("Serve = %+v", p.Serve)
	}
	for ref, port := range map[string]int{"api": 4000, "4000": 4000, "5173": 5173} {
		if got, ok := p.Serve.Port(ref); !ok || got.Port != port {
			t.Errorf("Port(%q) = %+v, %v", ref, got, ok)
		}
	}
	if _, ok := p.Serve.Port("web"); ok {
		t.Error(`Port("web") found a port no entry names`)
	}
	if got := (Serve{Ports: []int{80}}).Entries(); !reflect.DeepEqual(got, []ServePort{{Port: 80}}) {
		t.Errorf("Entries of a Serve built in code = %+v", got)
	}
}

func TestServePortsRefuseBadEntries(t *testing.T) {
	for file, want := range map[string]string{
		"serve:\n  ports: [{port: 80, nme: api}]\n":                     `takes port, name, ready, ready_timeout and scheme, not "nme"`,
		"serve:\n  ports: [{port: 80, ready_timeout: soon}]\n":          `ready_timeout "soon" should be a duration such as 5m`,
		"serve:\n  ports: [{port: 80, ready_timeout: 300ms}]\n":         "ready_timeout: 300ms must be from 1s to 1h",
		"serve:\n  ports: [{port: 80, ready_timeout: 2h}]\n":            "ready_timeout: 2h0m0s must be from 1s to 1h",
		"serve:\n  ports: [{name: api}]\n":                              "needs port:",
		"serve:\n  ports: [{port: 80, name: Api}]\n":                    `name "Api" must be`,
		"serve:\n  ports: [{port: 80, name: a}, {port: 81, name: a}]\n": `name "a" is used twice`,
		"serve:\n  ports: [80, 80]\n":                                   "serve port 80 is listed twice",
		"serve:\n  ports: [{port: 80, scheme: ftp}]\n":                  `scheme: "ftp" must be`,
		"serve:\n  ports: [{port: 80, ready: health}]\n":                `ready: "health" must be tcp or an HTTP path`,
		"serve:\n  ports: [{port: 80, ready: '/a b'}]\n":                `ready: "/a b"`,
		"serve:\n  ports: [70000]\n":                                    "out of range",
		"serve:\n  ports: [{port: 0}]\n":                                "needs port:",
		"serve:\n  ports: [{port: [80]}]\n":                             "should be one value",
		"serve:\n  porst: [80]\n":                                       `unknown setting "porst"`,
		"serve:\n  ports: [80]\n  ports: [81]\n":                        "listed twice",
		"serve: [80]\n":                                                 "serve should be a mapping",
		"serve:\n  ports: 80\n":                                         "should be a list",
	} {
		if _, err := Parse([]byte(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", file, err, want)
		}
	}
}

func TestProvidesValuesAreLiteralOrOwnPorts(t *testing.T) {
	p, err := Parse([]byte("serve:\n  ports: [{port: 4000, name: api}]\nprovides:\n  realm: dev\n  issuer: '{api.url}/realms/dev'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ProvidesParts(p.Provides["realm"]); !reflect.DeepEqual(got, []TemplatePart{{Literal: "dev"}}) {
		t.Errorf("a bare word is literal in provides: %+v", got)
	}
	for file, want := range map[string]string{
		"provides:\n  issuer: '{api.url}'\n":                                   "not one of this project's serve ports",
		"provides:\n  token: '$SECRET'\n":                                      "must not contain $",
		"provides:\n  Bad: x\n":                                                `provides name "Bad"`,
		"serve:\n  ports: [{port: 1, name: api}]\nprovides:\n  api: x\n":       "has the name of a serve port",
		"serve:\n  ports: [{port: 1, name: api}]\nprovides:\n  u: '{api.x}'\n": "refers to {api.x}",
		"provides:\n  u: \"a\\nb\"\n":                                          "must be one line",
	} {
		if _, err := Parse([]byte(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", file, err, want)
		}
	}
}

func TestUsesValidatesAndFillsDefaults(t *testing.T) {
	p, err := Parse([]byte("uses:\n  auth:\n    repo: github.com/acme/auth.git\n    path: ../auth\n    ready_timeout: 5m\n    env:\n      AUTH_URL: api\n      ISSUER: '{api.url}/realms/{realm}'\n"))
	if err != nil {
		t.Fatal(err)
	}
	use := p.Uses["auth"]
	if use.Repo != "github.com/acme/auth" || use.Start != StartNever || use.InLoops != LoopsShared || use.Path != "../auth" || use.ReadyTimeout != 5*time.Minute {
		t.Fatalf("Uses = %+v", use)
	}
	for file, want := range map[string]string{
		"uses:\n  auth: {repo: acme/auth}\n":                               "host/owner/name",
		"uses:\n  auth: {repo: 'https://github.com/acme/auth'}\n":          "host/owner/name",
		"uses:\n  auth: {repo: github.com/a/b, start: always}\n":           `start "always" must be auto or never`,
		"uses:\n  auth: {repo: github.com/a/b, in_loops: none}\n":          `in_loops "none" must be shared or private`,
		"uses:\n  auth: {repo: github.com/a/b, env: {lower: api}}\n":       `env "lower" must be a variable name`,
		"uses:\n  auth: {repo: github.com/a/b, env: {COOP_X: api}}\n":      `outside COOP_`,
		"uses:\n  auth: {repo: github.com/a/b, env: {X: '${HOME}'}}\n":     "must not contain $",
		"uses:\n  auth: {repo: github.com/a/b, env: {X: '{api'}}\n":        "{ without a }",
		"uses:\n  auth: {repo: github.com/a/b, env: {X: 'a}'}}\n":          "} without a {",
		"uses:\n  auth: {repo: github.com/a/b, nope: 1}\n":                 `unknown setting "nope"`,
		"uses:\n  Auth: {repo: github.com/a/b}\n":                          `uses name "Auth"`,
		"uses:\n  auth: {repo: github.com/a/b, path: \"a\\nb\"}\n":         "path must be one line",
		"uses:\n  auth: {repo: github.com/a/b, env: {X: '{api.url.x}'}}\n": "refers to {api.url.x}",
		"uses:\n  auth: {repo: github.com/a/b, env: {X: ''}}\n":            "must be one line of 1 to",
		"uses:\n  auth: {repo: github.com/a/b, env: {X: '{API}'}}\n":       "refers to {API}",
		"uses:\n  auth: {repo: github.com/a/b, ready_timeout: 0s}\n":       "",
		"uses:\n  auth: {repo: github.com/a/b, ready_timeout: 61m}\n":      "uses.auth.ready_timeout: 1h1m0s must be from 1s to 1h",
		"uses:\n  auth: {repo: github.com/a/b, ready_timeout: later}\n":    "later",
		"uses:\n  auth: {repo: github.com/a/b, ready_timeout: 300}\n":      "300",
	} {
		if want == "" {
			if _, err := Parse([]byte(file)); err != nil {
				t.Errorf("Parse(%q) = %v, want no error: 0s is unset", file, err)
			}
			continue
		}
		if _, err := Parse([]byte(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", file, err, want)
		}
	}
}

func TestValueTemplatesExpand(t *testing.T) {
	values := map[string]string{"api.url": "http://localhost:24000", "api.port": "24000", "realm": "dev"}
	lookup := func(name, field string) (string, bool) {
		if field != "" {
			name += "." + field
		}
		v, ok := values[name]
		return v, ok
	}
	for value, want := range map[string]string{
		"realm":                      "dev",
		"{api.url}/realms/{realm}":   "http://localhost:24000/realms/dev",
		"localhost:{api.port}":       "localhost:24000",
		"plain text, no references.": "plain text, no references.",
	} {
		parts, err := ParseValue(value)
		if err != nil {
			t.Fatalf("ParseValue(%q): %v", value, err)
		}
		if got, err := ExpandValue(parts, lookup); err != nil || got != want {
			t.Errorf("ExpandValue(%q) = %q, %v; want %q", value, got, err, want)
		}
	}
	parts, _ := ParseValue("{web.url}")
	if _, err := ExpandValue(parts, lookup); err == nil || !strings.Contains(err.Error(), "{web.url} names no port") {
		t.Errorf("an unknown reference expanded: %v", err)
	}
}
