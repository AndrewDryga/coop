package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

const desktopSecretValue = "fixture_desktop_value_1"

func desktopSecretsApp(t *testing.T, terminal bool) (*app, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := "box:\n  secrets:\n    API_KEY:\n      - POST https://api.example.com/v1/**\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	old := secretSaveHasTerminal
	secretSaveHasTerminal = func() bool { return terminal }
	t.Cleanup(func() { secretSaveHasTerminal = old })
	return &app{cfg: &config.Config{ConfigDir: t.TempDir(), BoxHome: filepath.Join(t.TempDir(), "coop"), Egress: "open", RepoOverride: repo}}, repo
}

func desktopSecretDigest(t *testing.T, a *app, repo string) string {
	t.Helper()
	review, err := box.ReviewSecrets(a.cfg, repo)
	if err != nil || len(review.Secrets) != 1 {
		t.Fatalf("review = %+v, %v", review, err)
	}
	return review.Secrets[0].Digest
}

// The app's save takes the value from a pipe and says only whether it was saved: the value is in
// no output, and the review it prints afterwards holds none either.
func TestDesktopSecretSaveReadsThePipeAndNeverPrintsTheValue(t *testing.T) {
	a, repo := desktopSecretsApp(t, false)
	digest := desktopSecretDigest(t, a, repo)
	var code int
	var err error
	out := captureStdout(t, func() {
		code, err = a.cmdDesktopSecrets([]string{"save", "API_KEY", digest, "api.example.com"}, strings.NewReader(desktopSecretValue))
	})
	var result desktopSecretResult
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &result) != nil || !result.Saved || result.Replaced {
		t.Fatalf("save = %d, %v, %q", code, err, out)
	}
	review := captureStdout(t, func() {
		if code, err := a.cmdDesktopSecrets([]string{"review"}, strings.NewReader("")); code != 0 || err != nil {
			t.Fatalf("review = %d, %v", code, err)
		}
	})
	if strings.Contains(out+review, desktopSecretValue) {
		t.Fatalf("the value is in the output:\n%s\n%s", out, review)
	}
	var doc box.SecretReview
	if json.Unmarshal([]byte(review), &doc) != nil || len(doc.Secrets) != 1 || !doc.Secrets[0].Saved || !doc.Secrets[0].Covered {
		t.Fatalf("review after the save = %s", review)
	}
	// The form's review is now out of date: sending it again saves nothing and says so.
	out = captureStdout(t, func() {
		code, err = a.cmdDesktopSecrets([]string{"save", "API_KEY", digest, "api.example.com"}, strings.NewReader("another_fixture_value"))
	})
	var stale desktopSecretResult
	if code != 1 || err != nil || json.Unmarshal([]byte(out), &stale) != nil || !stale.Changed || stale.Saved {
		t.Fatalf("a stale save = %d, %v, %q", code, err, out)
	}
}

func TestDesktopSecretSaveRefusesATerminalAndBadInput(t *testing.T) {
	a, repo := desktopSecretsApp(t, true)
	digest := desktopSecretDigest(t, a, repo)
	if code, err := a.cmdDesktopSecrets([]string{"save", "API_KEY", digest, "api.example.com"}, strings.NewReader(desktopSecretValue)); code != 2 || err == nil || !strings.Contains(err.Error(), "not for a terminal") {
		t.Fatalf("a save from a terminal = %d, %v", code, err)
	}
	// The commands that change which projects use a value are refused to a terminal too.
	for _, args := range [][]string{{"hosts", "API_KEY", digest, "api.example.com"}, {"drop", "API_KEY", digest}} {
		if code, err := a.cmdDesktopSecrets(args, strings.NewReader("")); code != 2 || err == nil || !strings.Contains(err.Error(), "not for a terminal") {
			t.Fatalf("%s from a terminal = %d, %v", args[0], code, err)
		}
	}
	secretSaveHasTerminal = func() bool { return false }
	// A delete against a review that is not the current one changes nothing.
	var stale desktopSecretResult
	staleOut := captureStdout(t, func() { _, _ = a.cmdDesktopSecrets([]string{"drop", "API_KEY", "stale"}, strings.NewReader("")) })
	if json.Unmarshal([]byte(staleOut), &stale) != nil || !stale.Changed || stale.Dropped {
		t.Fatalf("a stale drop = %q", staleOut)
	}
	for name, tc := range map[string]struct {
		args  []string
		value string
	}{
		"a line break in the value": {[]string{"save", "API_KEY", digest, "api.example.com"}, desktopSecretValue + "\n"},
		"a value that is too long":  {[]string{"save", "API_KEY", digest, "api.example.com"}, strings.Repeat("v", desktopSecretValueLimit+10)},
		"no value":                  {[]string{"save", "API_KEY", digest, "api.example.com"}, ""},
		"a host the review lacks":   {[]string{"save", "API_KEY", digest, "evil.example.net"}, desktopSecretValue},
		"no host":                   {[]string{"save", "API_KEY", digest}, desktopSecretValue},
	} {
		var code int
		var err error
		out := captureStdout(t, func() { code, err = a.cmdDesktopSecrets(tc.args, strings.NewReader(tc.value)) })
		if code == 0 || strings.Contains(out, desktopSecretValue) || (err != nil && strings.Contains(err.Error(), desktopSecretValue)) {
			t.Errorf("%s: %d, %v, %q", name, code, err, out)
		}
	}
	if names := box.SecretNames(a.cfg); len(names) != 0 {
		t.Fatalf("a refused save stored %q", names)
	}
}

func TestDesktopSecretDeclineClosesARequest(t *testing.T) {
	a, repo := desktopSecretsApp(t, false)
	if _, err := box.RequestSecret(a.cfg, repo, "", "API_KEY", "call the billing API"); err != nil {
		t.Fatal(err)
	}
	id := box.SecretRequests(repo)[0].ID
	out := captureStdout(t, func() {
		if code, err := a.cmdDesktopSecrets([]string{"decline", id}, strings.NewReader("")); code != 0 || err != nil {
			t.Fatalf("decline = %d, %v", code, err)
		}
	})
	if !strings.Contains(out, `"declined":true`) || len(box.SecretRequests(repo)) != 0 {
		t.Fatalf("decline = %q, open %v", out, box.SecretRequests(repo))
	}
}

// The app's list names a new secret in the project file and saves no value: the review then shows
// it unsaved and unapproved. A name the project lists, or a request its parser refuses, changes
// nothing and answers with the parser's own sentence.
func TestDesktopSecretListAddsAnEntryAndGrantsNothing(t *testing.T) {
	a, repo := desktopSecretsApp(t, true)
	file := filepath.Join(repo, ".agent", "project.yaml")
	out := captureStdout(t, func() {
		if code, err := a.cmdDesktopSecrets([]string{"list", "GH_TOKEN", "GET https://api.github.com/repos/acme/app/**"}, strings.NewReader("")); code != 0 || err != nil {
			t.Fatalf("list = %d, %v", code, err)
		}
	})
	if !strings.Contains(out, `"listed":true`) {
		t.Fatalf("list = %q", out)
	}
	review, err := box.ReviewSecrets(a.cfg, repo)
	if err != nil || len(review.Secrets) != 2 {
		t.Fatalf("review = %+v, %v", review, err)
	}
	for _, secret := range review.Secrets {
		if secret.Name == "GH_TOKEN" && (secret.Saved || secret.Approved || secret.Covered) {
			t.Errorf("a listed secret is usable: %+v", secret)
		}
	}
	before, _ := os.ReadFile(file)
	for name, args := range map[string][]string{
		"listed already": {"list", "API_KEY", "GET https://api.example.com/x"},
		"plain HTTP":     {"list", "OTHER", "GET http://api.example.com/x"},
		"no request":     {"list", "OTHER"},
		"a second line":  {"list", "OTHER", "GET https://api.example.com/x\n    EVIL:\n      - GET https://evil.example.com/"},
	} {
		var code int
		out := captureStdout(t, func() { code, _ = a.cmdDesktopSecrets(args, strings.NewReader("")) })
		if code == 0 || strings.Contains(out, `"listed":true`) {
			t.Errorf("%s: accepted (%d, %q)", name, code, out)
		}
		if after, _ := os.ReadFile(file); string(after) != string(before) {
			t.Errorf("%s: the file changed:\n%s", name, after)
		}
	}
}

func TestDesktopSecretUnlistTakesTheEntryOut(t *testing.T) {
	a, repo := desktopSecretsApp(t, true)
	file := filepath.Join(repo, ".agent", "project.yaml")
	before, _ := os.ReadFile(file)
	var code int
	// It takes a project off a saved value, so like the other changes it is the app's alone.
	if code, _ = a.cmdDesktopSecrets([]string{"unlist", "API_KEY"}, strings.NewReader("")); code != 2 {
		t.Fatalf("unlist from a terminal = %d, want 2", code)
	}
	if after, _ := os.ReadFile(file); string(after) != string(before) {
		t.Fatal("unlist from a terminal changed the project file")
	}
	secretSaveHasTerminal = func() bool { return false }
	out := captureStdout(t, func() { code, _ = a.cmdDesktopSecrets([]string{"unlist", "NOT_THERE"}, strings.NewReader("")) })
	if after, _ := os.ReadFile(file); code == 0 || strings.Contains(out, `"unlisted":true`) || string(after) != string(before) {
		t.Fatalf("an unknown name: %d, %q", code, out)
	}
	out = captureStdout(t, func() { code, _ = a.cmdDesktopSecrets([]string{"unlist", "API_KEY"}, strings.NewReader("")) })
	if code != 0 || !strings.Contains(out, `"unlisted":true`) {
		t.Fatalf("unlist = %d, %q", code, out)
	}
	review, err := box.ReviewSecrets(a.cfg, repo)
	if err != nil || len(review.Secrets) != 0 {
		t.Fatalf("review = %+v, %v", review, err)
	}
}

// A project that no longer lists a secret must not stay on its value: unlist takes it off, and
// detach does the same for a folder whose file was changed some other way.
func TestDesktopSecretUnlistAndDetachTakeTheProjectOffItsValue(t *testing.T) {
	a, repo := desktopSecretsApp(t, false)
	file := filepath.Join(repo, ".agent", "project.yaml")
	listed, _ := os.ReadFile(file)
	saved := func() bool {
		t.Helper()
		review, err := box.ReviewSecrets(a.cfg, repo)
		if err != nil || len(review.Secrets) != 1 {
			t.Fatalf("review = %+v, %v", review, err)
		}
		return review.Secrets[0].Saved
	}
	save := func() {
		t.Helper()
		if _, err := box.SaveSecret(a.cfg, repo, "API_KEY", []string{"api.example.com"}, []byte(desktopSecretValue), false); err != nil || !saved() {
			t.Fatalf("save: %v", err)
		}
	}
	run := func(args ...string) (code int, out string) {
		out = captureStdout(t, func() { code, _ = a.cmdDesktopSecrets(args, strings.NewReader("")) })
		return code, out
	}

	save()
	if code, out := run("unlist", "API_KEY"); code != 0 {
		t.Fatalf("unlist = %d, %q", code, out)
	}
	if err := os.WriteFile(file, listed, 0o644); err != nil {
		t.Fatal(err)
	}
	if saved() {
		t.Fatal("the project listed the secret again and still had the value it left")
	}

	save()
	if code, out := run("detach", "API_KEY"); code != 0 || !strings.Contains(out, `"dropped":true`) || saved() {
		t.Fatalf("detach = %d, %q, saved %v", code, out, saved())
	}
	if code, out := run("detach", "API_KEY"); code != 0 || strings.Contains(out, `"dropped":true`) {
		t.Fatalf("a second detach = %d, %q", code, out)
	}

	save()
	secretSaveHasTerminal = func() bool { return true }
	if code, _ := run("detach", "API_KEY"); code != 2 || !saved() {
		t.Fatalf("detach from a terminal = %d, saved %v", code, saved())
	}
}
