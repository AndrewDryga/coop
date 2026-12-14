package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Without a terminal, pending dependencies fail coop approve, and the refusal offers no program
// path, since coop approve --json does not review them.
func TestApproveWithoutTerminalRefusesPendingUses(t *testing.T) {
	consumer, _ := usesPair(t, webUsesAPI)
	a := &app{cfg: &config.Config{RepoOverride: consumer}}
	code, err := a.approveWithoutTerminal(false)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "needs your confirmation in a terminal") || strings.Contains(err.Error(), "--json") {
		t.Fatalf("pending uses = %d, %v", code, err)
	}
}

// usesPair is a producer checkout with a GitHub remote and named ports, and a consumer next to it
// that uses it through path:.
func usesPair(t *testing.T, consumerYAML string) (consumer, producer string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	parent := t.TempDir()
	producer, consumer = filepath.Join(parent, "api"), filepath.Join(parent, "web")
	for _, dir := range []string{producer, consumer} {
		repo := initRepo(t)
		if err := os.Rename(repo, dir); err != nil {
			t.Fatal(err)
		}
	}
	git(t, producer, "remote", "add", "origin", "git@github.com:acme/api.git")
	writeProjectYAML(t, producer, "serve:\n  ports:\n    - {port: 5173, name: api, ready: /health}\n    - 9000\nprovides:\n  realm: dev\n  base: '{api.url}/v2'\n")
	writeProjectYAML(t, consumer, consumerYAML)
	var err error
	if consumer, err = box.ResolveRepo(consumer); err != nil {
		t.Fatal(err)
	}
	if producer, err = box.ResolveRepo(producer); err != nil {
		t.Fatal(err)
	}
	return consumer, producer
}

func writeProjectYAML(t *testing.T, repo, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func resolveUses(t *testing.T, consumer string) ([]box.ResolvedUse, error) {
	t.Helper()
	p, err := project.Load(consumer)
	if err != nil {
		t.Fatal(err)
	}
	return box.ResolveUses(context.Background(), consumer, p)
}

const webUsesAPI = "uses:\n  api:\n    repo: github.com/acme/api\n    path: ../api\n    env:\n      API_URL: api\n      BASE: base\n      ISSUER: '{api.url}/realms/{realm}'\n      PORT: '{9000.port}'\n"

func TestUsesResolvesAPathByItsRemoteAndFillsTheValues(t *testing.T) {
	consumer, producer := usesPair(t, webUsesAPI)
	uses, err := resolveUses(t, consumer)
	if err != nil {
		t.Fatal(err)
	}
	if len(uses) != 1 || uses[0].From != box.UseFromPath || uses[0].Path != producer {
		t.Fatalf("resolved = %+v", uses)
	}
	api := project.HostPort(producer, 5173)
	url := "http://localhost:" + strconv.Itoa(api)
	want := map[string]string{"API_URL": url, "BASE": url + "/v2", "ISSUER": url + "/realms/dev", "PORT": strconv.Itoa(project.HostPort(producer, 9000))}
	for k, v := range want {
		if uses[0].Env[k] != v {
			t.Errorf("%s = %q, want %q", k, uses[0].Env[k], v)
		}
	}
	if len(uses[0].Ports) != 2 || uses[0].Ports[0].Name != "api" || uses[0].Ports[0].Ready != "/health" {
		t.Errorf("ports = %+v", uses[0].Ports)
	}
}

func TestUsesRefusesWhatItCannotResolveWithTheFix(t *testing.T) {
	t.Run("a path whose remote is another repository", func(t *testing.T) {
		consumer, producer := usesPair(t, webUsesAPI)
		git(t, producer, "remote", "set-url", "origin", "https://github.com/acme/other.git")
		_, err := resolveUses(t, consumer)
		if err == nil || !strings.Contains(err.Error(), "is not a checkout of github.com/acme/api") || !strings.Contains(err.Error(), "github.com/acme/other") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no checkout", func(t *testing.T) {
		consumer, _ := usesPair(t, strings.Replace(webUsesAPI, "../api", "../gone", 1))
		_, err := resolveUses(t, consumer)
		if err == nil || !strings.Contains(err.Error(), "no checkout of github.com/acme/api") || !strings.Contains(err.Error(), "git clone https://github.com/acme/api ../gone") || !strings.Contains(err.Error(), "coop uses set api") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an optional dependency that is missing", func(t *testing.T) {
		consumer, _ := usesPair(t, strings.Replace(webUsesAPI, "../api", "../gone", 1)+"    optional: true\n")
		uses, err := resolveUses(t, consumer)
		if err != nil || len(uses) != 1 || !uses[0].Missing() || uses[0].Env != nil {
			t.Fatalf("resolved = %+v, %v", uses, err)
		}
	})
	t.Run("an optional dependency that does not offer a name", func(t *testing.T) {
		consumer, _ := usesPair(t, strings.Replace(webUsesAPI, "API_URL: api", "API_URL: web", 1)+"    optional: true\n")
		uses, err := resolveUses(t, consumer)
		if err != nil || len(uses) != 1 {
			t.Fatalf("resolved = %+v, %v", uses, err)
		}
		if _, ok := uses[0].Env["API_URL"]; ok || uses[0].Env["BASE"] == "" || len(uses[0].Warnings) != 1 ||
			!strings.Contains(uses[0].Warnings[0], "API_URL is not set: {web} names no port or provides value") ||
			!strings.Contains(uses[0].Warnings[0], "names it offers: api, 9000, base, realm") {
			t.Fatalf("env %v warnings %q; want API_URL unset with a warning and the other variables set", uses[0].Env, uses[0].Warnings)
		}
	})
	t.Run("a name the producer does not offer", func(t *testing.T) {
		consumer, _ := usesPair(t, strings.Replace(webUsesAPI, "API_URL: api", "API_URL: web", 1))
		_, err := resolveUses(t, consumer)
		if err == nil || !strings.Contains(err.Error(), "{web} names no port or provides value") || !strings.Contains(err.Error(), "api, 9000, base, realm") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestUsesFindsAKnownCheckoutAndRefusesTwo(t *testing.T) {
	consumer, producer := usesPair(t, strings.Replace(webUsesAPI, "    path: ../api\n", "", 1))
	box.RememberProject(producer)
	uses, err := resolveUses(t, consumer)
	if err != nil || uses[0].From != box.UseFromKnown || uses[0].Path != producer {
		t.Fatalf("resolved = %+v, %v", uses, err)
	}
	second := initRepo(t)
	git(t, second, "remote", "add", "origin", "https://github.com/acme/api")
	box.RememberProject(second)
	if _, err := resolveUses(t, consumer); err == nil || !strings.Contains(err.Error(), "Coop knows 2 checkouts") {
		t.Fatalf("two known checkouts: %v", err)
	}
	// coop uses set settles it.
	if code, err := setUses(consumer, mustLoad(t, consumer), "api", producer); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if uses, err := resolveUses(t, consumer); err != nil || uses[0].From != box.UseFromOverride || uses[0].Path != producer {
		t.Fatalf("after coop uses set: %+v, %v", uses, err)
	}
}

func TestUsesSetARemoteURLAndItsValues(t *testing.T) {
	consumer, _ := usesPair(t, webUsesAPI)
	p := mustLoad(t, consumer)
	if code, err := setUses(consumer, p, "api", "https://api.example.com/"); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	uses, err := resolveUses(t, consumer)
	if err != nil {
		t.Fatal(err)
	}
	// The local checkout says api is the first port: it is the URL. realm and base are not.
	if uses[0].URL != "https://api.example.com" || uses[0].Env["API_URL"] != "https://api.example.com" || len(uses[0].Ports) != 0 {
		t.Fatalf("remote = %+v", uses[0])
	}
	if _, ok := uses[0].Env["ISSUER"]; ok || len(uses[0].Warnings) != 3 {
		t.Fatalf("unset values: env %v warnings %q", uses[0].Env, uses[0].Warnings)
	}
	if code, err := setUses(consumer, p, "api.realm", "prod"); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if uses, _ := resolveUses(t, consumer); uses[0].Env["ISSUER"] != "https://api.example.com/realms/prod" {
		t.Errorf("ISSUER = %q", uses[0].Env["ISSUER"])
	}
	if err := box.SetUsesOverride(consumer, "api", "", ""); err != nil {
		t.Fatal(err)
	}
	if uses, _ := resolveUses(t, consumer); uses[0].From != box.UseFromPath {
		t.Errorf("after unset: %+v", uses[0])
	}
}

func TestUsesSetRefusesBadInput(t *testing.T) {
	consumer, _ := usesPair(t, webUsesAPI)
	p := mustLoad(t, consumer)
	for _, tc := range []struct{ target, value, want string }{
		{"web", "../api", "no uses.web"},
		{"api", "ftp://x", "is not a URL"},
		{"api", "https://user@x", "is not a URL"},
		{"api", t.TempDir(), "is not the top folder of a Git checkout"},
		{"api", consumer, "That is this project"},
		{"api.realm", "a\nb", "one line"},
		{"web.realm", "x", "no uses.web"},
	} {
		code, err := setUses(consumer, p, tc.target, tc.value)
		if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("setUses(%q, %q) = %d, %v; want %q", tc.target, tc.value, code, err, tc.want)
		}
	}
}

func TestApproveUsesAsksOnlyForAChange(t *testing.T) {
	consumer, producer := usesPair(t, webUsesAPI)
	asked := 0
	answer := false
	confirm := func(string) bool { asked++; return answer }
	var out bytes.Buffer
	if code, _ := approveUses(context.Background(), &out, consumer, confirm); code != 1 || asked != 1 {
		t.Fatalf("declined review = %d, asked %d", code, asked)
	}
	for _, want := range []string{"api  github.com/acme/api", "at     " + producer, "start  never, in loops shared", "localhost:" + strconv.Itoa(project.HostPort(producer, 5173)) + " (port 5173)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("review lacks %q:\n%s", want, out.String())
		}
	}
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil || !review.Pending() {
		t.Fatalf("declined review left pending=%v, %v", review.Pending(), err)
	}
	answer = true
	if code, err := approveUses(context.Background(), &out, consumer, confirm); code != 0 || err != nil || asked != 2 {
		t.Fatalf("approved review = %d, %v, asked %d", code, err, asked)
	}
	if code, err := approveUses(context.Background(), &out, consumer, confirm); code != 0 || err != nil || asked != 2 {
		t.Fatalf("unchanged review asked again: %d, %v, asked %d", code, err, asked)
	}
	// A change to the start policy is reviewed again.
	writeProjectYAML(t, consumer, webUsesAPI+"    start: auto\n")
	review, _ = box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if !review.Pending() {
		t.Error("a changed start policy is not pending")
	}
	// A dependency that does not resolve is an error, not a question.
	writeProjectYAML(t, consumer, strings.Replace(webUsesAPI, "../api", "../gone", 1))
	if code, err := approveUses(context.Background(), &out, consumer, confirm); code != 1 || err == nil || asked != 2 {
		t.Fatalf("unresolved review = %d, %v", code, err)
	}
}

func TestUsesListShowsWhereAndValues(t *testing.T) {
	consumer, producer := usesPair(t, webUsesAPI)
	var out bytes.Buffer
	if code, err := listUses(context.Background(), &out, ui.Palette{}, consumer, mustLoad(t, consumer)); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	for _, want := range []string{"api  github.com/acme/api", "Found:     " + producer + " (path)", "Running:   no", "API_URL", "Not approved. Review: coop approve"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list lacks %q:\n%s", want, out.String())
		}
	}
}

// coop uses in a producer lists the projects approved to use it and the variables its boxes get;
// before the consumer's approval, none, with COOP_CONSUMER_URLS still shown.
func TestUsesListShowsApprovedConsumers(t *testing.T) {
	consumer, producer := usesPair(t, webUsesAPI+"serve:\n  ports: [3000]\n")
	list := func() string {
		t.Helper()
		var out bytes.Buffer
		if code, err := listUses(context.Background(), &out, ui.Palette{}, producer, mustLoad(t, producer)); code != 0 || err != nil {
			t.Fatal(code, err)
		}
		return out.String()
	}
	if out := list(); !strings.Contains(out, "Used by\n  no project approved on this computer\n  COOP_CONSUMER_URLS\n") {
		t.Errorf("unapproved consumer listed:\n%s", out)
	}
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	url := "http://localhost:" + strconv.Itoa(project.HostPort(consumer, 3000))
	out := list()
	for _, want := range []string{consumer + "  " + url, "COOP_CONSUMER_URLS          " + url, "COOP_CONSUMER_WEB_3000_URL  " + url} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
}

func TestRepoIdentityNormalizesRemotes(t *testing.T) {
	for remote, want := range map[string]string{
		"https://github.com/acme/api.git":      "github.com/acme/api",
		"git@github.com:acme/api.git":          "github.com/acme/api",
		"ssh://git@GitHub.com:22/acme/api":     "github.com/acme/api",
		"https://token@gitlab.com/g/sub/repo/": "gitlab.com/g/sub/repo",
		"/srv/git/api.git":                     "",
		"../api":                               "",
		"file:///srv/git/api":                  "",
	} {
		if got := box.RepoIdentity(remote); got != want {
			t.Errorf("RepoIdentity(%q) = %q, want %q", remote, got, want)
		}
	}
}

func mustLoad(t *testing.T, repo string) *project.Project {
	t.Helper()
	p, err := project.Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
