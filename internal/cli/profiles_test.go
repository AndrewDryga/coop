package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestCmdProfiles(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	// claude: a signed-in "work" profile + an unsigned "personal".
	seedNativeFixture(t, cfg, "claude", "work")
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "personal"), 0o700); err != nil {
		t.Fatal(err)
	}

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code, err := (&app{cfg: cfg}).cmdCredentials([]string{"claude"})
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)

	if code != 0 || err != nil {
		t.Fatalf("cmdCredentials: code=%d err=%v", code, err)
	}
	for _, want := range []string{"Accounts available to Coop", "work", "refreshed", "personal", "⚠ Not signed in", "coop login claude@personal"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// When the marked default points at a profile that no longer exists, the listing must surface it
// (otherwise an interactive run silently lands on nothing).
func TestCmdProfilesDanglingDefault(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetDefaultProfile("claude", "ghost"); err != nil { // ghost was never created / was removed
		t.Fatal(err)
	}
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	(&app{cfg: cfg}).cmdCredentials([]string{"claude"})
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), `⚠ Default account "ghost" is missing`) || !strings.Contains(string(out), "coop credentials claude work default") {
		t.Errorf("expected a dangling-default note naming ghost and its remedy:\n%s", out)
	}
}

// A failed listing may hide accounts, so the listing says so with its cause instead of offering a
// sign-in for an empty block or calling a default it could not see missing. Other agents stay whole.
func TestCredentialsListingSaysWhenAccountsCannotBeListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory regardless of its mode")
	}
	cfg := freshConfig(t)
	// Claude lists work, but its default, solo, is in a credentials folder that can be searched and
	// not listed. Codex's only account is in such a profiles folder.
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	claudeCredentials := filepath.Join(cfg.ConfigDir, "claude", "credentials")
	if err := os.MkdirAll(filepath.Join(claudeCredentials, "solo"), 0o700); err != nil {
		t.Fatal(err)
	}
	setDefault(t, cfg, "claude", "solo")
	if err := os.MkdirAll(cfg.AgentProfileDir("codex", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	codexProfiles := filepath.Dir(cfg.AgentProfileDir("codex", "work"))
	for _, dir := range []string{claudeCredentials, codexProfiles} {
		if err := os.Chmod(dir, 0o100); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	out := captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).cmdCredentials(nil); code != 0 || err != nil {
			t.Fatalf("cmdCredentials = (%d, %v)", code, err)
		}
	})
	_, rest, _ := strings.Cut(out, "\nClaude\n")
	claude, rest, _ := strings.Cut(rest, "\nCodex\n")
	codex, rest, _ := strings.Cut(rest, "\nGemini\n")
	gemini, _, _ := strings.Cut(rest, "\nGrok\n")
	if want := "  work   ⚠ Not signed in\n           coop login claude@work\n\n  ⚠ Could not list every Claude account\n    open " + claudeCredentials + ": permission denied\n"; claude != want {
		t.Errorf("Claude block = %q, want %q", claude, want)
	}
	if want := "  ⚠ Could not list every Codex account\n    open " + codexProfiles + ": permission denied\n"; codex != want {
		t.Errorf("Codex block = %q, want %q", codex, want)
	}
	if want := "  No accounts. Sign in: coop login gemini\n"; gemini != want {
		t.Errorf("one agent's failed listing changed another's block: Gemini block = %q", gemini)
	}
}

// Every command that names an account refuses one a failed listing may hide, as before, but says
// the accounts could not be listed, with the cause, instead of advising a sign-in that would not
// help, and exits 1: the command could not do its job, the input was fine. An account that is
// simply missing keeps its exit code, and an account the listing still returned stays usable.
func TestAccountRefusalsNameAFailedListing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory regardless of its mode")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := freshConfig(t)
	if err := os.Mkdir(filepath.Join(cfg.RepoOverride, ".git"), 0o755); err != nil { // eval resolves the repository
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "work"), 0o700); err != nil { // listed from profiles/
		t.Fatal(err)
	}
	credentials := filepath.Join(cfg.ConfigDir, "claude", "credentials")
	if err := os.MkdirAll(filepath.Join(credentials, "solo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(credentials, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(credentials, 0o700) })
	// A preset whose lead pins each account: its refusal arrives wrapped in the preset's own words.
	for _, account := range []string{"solo", "ghost"} {
		writePresetFile(t, cfg.RepoOverride, "lead-"+account, "lead:\n  agent: [claude@"+account+"]\n")
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	// An account that does not exist is rejected input (exit 2) everywhere; one a failed listing
	// may hide is a command that could not do its job (exit 1).
	commands := []struct {
		name   string
		refuse func(account string) (int, error)
	}{
		{"credential", func(account string) (int, error) { return a.cmdCredentials([]string{"claude", account}) }},
		{"default", func(account string) (int, error) { return a.cmdCredentials([]string{"claude", account, "default"}) }},
		{"remove", func(account string) (int, error) { return a.cmdCredentials([]string{"claude", account, "rm"}) }},
		{"launch", func(account string) (int, error) { return a.launchAgent("claude@"+account, nil) }},
		{"preset", func(account string) (int, error) {
			p, err := a.loadRunPreset("coop", "lead-"+account)
			if err != nil {
				return 0, err
			}
			return a.launchPreset(p, nil)
		}},
		{"acp", func(account string) (int, error) { return a.cmdACP([]string{"claude@" + account}) }},
		{"fork", func(account string) (int, error) { return a.forkCreate([]string{"scratchfork", "claude@" + account}) }},
		{"eval", func(account string) (int, error) {
			return a.evalRun([]string{"core", "claude@" + account, "--timeout", "35m"})
		}},
	}
	// Each refusal is checked as the block a person sees, which a wrapped one prints unwrapped.
	want := "Could not list every Claude account — open " + credentials + ": permission denied"
	for _, tc := range commands {
		t.Run(tc.name, func(t *testing.T) {
			if code, err := tc.refuse("solo"); code != 1 || asUsage(err) == nil || asUsage(err).Error() != want {
				t.Fatalf("refusal = (%d, %v), want (1, %q)", code, err, want)
			}
		})
	}
	if pathExists(recorder) || cfg.DefaultProfileOf("claude") == "solo" || !pathExists(filepath.Join(credentials, "solo")) {
		t.Fatal("an account a failed listing hides was used or removed")
	}
	if err := a.selectRunProfile("claude", "work"); err != nil {
		t.Fatalf("an account the listing returned was refused: %v", err)
	}
	if err := os.Chmod(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range commands {
		t.Run(tc.name+"-missing", func(t *testing.T) {
			if code, err := tc.refuse("ghost"); code != 2 || asUsage(err) == nil || !strings.HasPrefix(asUsage(err).Error(), `No Claude account named "ghost"`) {
				t.Fatalf("missing account = (%d, %v), want (2, the missing-account refusal)", code, err)
			}
		})
	}
}

// `coop credentials ls` steers to the bare listing (which already lists) instead of reading `ls`
// as an unknown agent (rule: `ls` is the list verb, it must lead somewhere useful).
func TestProfilesLsRedirect(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	code, err := a.cmdCredentials([]string{"ls"}) // only `ls` redirects; `list` reads as an unknown agent
	if code != 2 || err == nil || !strings.Contains(err.Error(), "coop credentials") {
		t.Errorf("cmdCredentials([ls]) = (%d, %v), want (2, pointing at bare `coop credentials`)", code, err)
	}
}

func TestCmdProfilesUnknownAgent(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	if code, err := a.cmdCredentials([]string{"nope"}); code != 2 || err == nil {
		t.Errorf("unknown agent: code=%d err=%v, want 2 + error", code, err)
	}
}

func TestCmdProfilesDefault(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	for _, p := range []string{"work", "personal"} {
		if err := os.MkdirAll(cfg.AgentProfileDir("claude", p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: cfg}

	for _, tc := range []struct {
		name string
		args []string
	}{ // path grammar: coop credentials <agent> <account> default
		{"unknown agent", []string{"nope", "work", "default"}},
		{"unknown profile", []string{"claude", "ghost", "default"}},
	} {
		if code, err := a.cmdCredentials(tc.args); code != 2 || err == nil {
			t.Errorf("%s: code=%d err=%v, want 2 + error", tc.name, code, err)
		}
	}

	// Set the default (discard the confirmation listing on stdout).
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code, err := a.cmdCredentials([]string{"claude", "personal", "default"})
	_ = w.Close()
	os.Stdout = old
	_, _ = io.ReadAll(r)
	if code != 0 || err != nil {
		t.Fatalf("set default: code=%d err=%v", code, err)
	}
	if got := cfg.DefaultProfileOf("claude"); got != "personal" {
		t.Errorf("default = %q, want personal", got)
	}
}

// profiles rm without --yes (non-TTY) refuses and keeps the profile — deleting one drops its login
// token + session history with no undo, so it can't happen unattended without an explicit opt-in.
func TestProfilesRemoveGate(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	for _, p := range []string{"personal", "work"} {
		if err := os.MkdirAll(cfg.AgentProfileDir("claude", p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}
	code, err := a.cmdCredentials([]string{"claude", "work", "rm"}) // path grammar
	if code != 2 || err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("profiles rm without --yes = (%d, %v), want (2, a refusal naming --yes)", code, err)
	}
	if !pathExists(cfg.AgentProfileDir("claude", "work")) {
		t.Error("a refused profile rm must not delete the profile dir")
	}
}

func TestRemoveProfile(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	for _, p := range []string{"personal", "personal_backup", "default"} {
		if err := os.MkdirAll(cfg.AgentProfileDir("claude", p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}

	for _, tc := range []struct {
		name string
		args []string
	}{ // path grammar: coop credentials <agent> <account> rm
		{"unknown agent", []string{"nope", "default", "rm"}},
		{"unknown profile", []string{"claude", "ghost", "rm"}},
		{"refuses the marked default", []string{"claude", "personal", "rm"}},
	} {
		if code, err := a.cmdCredentials(tc.args); code != 2 || err == nil {
			t.Errorf("%s: code=%d err=%v, want 2 + error", tc.name, code, err)
		}
	}
	// personal (the default) must survive the refused deletion.
	if !pathExists(cfg.AgentProfileDir("claude", "personal")) {
		t.Fatal("refused deletion still removed the default profile dir")
	}

	// Remove the stray "default" profile (--yes skips the gate in this non-TTY test; discard the
	// confirmation listing on stdout).
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code, err := a.cmdCredentials([]string{"claude", "default", "rm", "--yes"})
	_ = w.Close()
	os.Stdout = old
	_, _ = io.ReadAll(r)
	if code != 0 || err != nil {
		t.Fatalf("rm default: code=%d err=%v", code, err)
	}
	if pathExists(cfg.AgentProfileDir("claude", "default")) {
		t.Error("default profile dir was not removed")
	}
	if !pathExists(cfg.AgentProfileDir("claude", "personal")) {
		t.Error("removing default wrongly affected personal")
	}
}

func TestRemoveGeminiProfileAlsoRemovesHostCredential(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	gemini, _ := agents.Get("gemini")
	if err := box.SaveHostCredential(cfg, gemini, "personal", []byte("personal-key")); err != nil {
		t.Fatal(err)
	}
	if err := box.SaveHostCredential(cfg, gemini, "work", []byte("work-key")); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetDefaultProfile("gemini", "personal"); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).removeProfile("gemini", "work", true); code != 0 || err != nil {
			t.Fatalf("remove Gemini work profile = (%d, %v)", code, err)
		}
	})
	if _, _, found, err := box.LoadHostCredential(cfg, gemini, "work"); err != nil || found {
		t.Fatalf("removed Gemini key = (%v, %v)", found, err)
	}
	if _, value, found, err := box.LoadHostCredential(cfg, gemini, "personal"); err != nil || !found || value != "personal-key" {
		t.Fatalf("default Gemini key changed = (%q, %v, %v)", value, found, err)
	}
}

// TestProfileStateRenewable: an expired access token with a refresh token reads as signed in
// (claude renews it on use), not "token expired" — the false alarm that read as blocked. Only an
// expired token with no refresh token, a genuinely dead OAuth login, needs a re-login.
func TestProfileStateRenewable(t *testing.T) {
	dir := t.TempDir()
	a := &app{cfg: &config.Config{ConfigDir: dir}}
	write := func(profile, body string) {
		d := a.cfg.AgentProfileDir("claude", profile)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".credentials.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A saved sign-in is signed in whatever its access token's age, since it renews on use.
	seedNativeFixture(t, a.cfg, "claude", "renew")
	if issue := signInLabel(a.cfg, "claude", "renew"); issue != "" {
		t.Errorf("expired-but-renewable = %q, want no issue", issue)
	}
	// Expired access token, no refresh token → genuinely needs a re-login.
	write("dead", `{"claudeAiOauth":{"accessToken":"a","expiresAt":1,"scopes":["user:inference"]}}`)
	if issue := signInLabel(a.cfg, "claude", "dead"); issue != "Sign in again" {
		t.Errorf("expired-no-refresh = %q, want \"Sign in again\"", issue)
	}
	// A projected/stripped OAuth marker has no token or refresh authority. Presence alone must not
	// claim it is signed in, or live verification sends the operator toward the wrong diagnosis.
	write("stripped", `{"claudeAiOauth":{"expiresAt":0,"scopes":["user:inference"]}}`)
	if issue := signInLabel(a.cfg, "claude", "stripped"); issue != "Sign in again" {
		t.Errorf("stripped = %q, want \"Sign in again\"", issue)
	}
	write("future-no-access", `{"claudeAiOauth":{"expiresAt":4102444800000,"scopes":["user:inference"]}}`)
	if issue := signInLabel(a.cfg, "claude", "future-no-access"); issue != "Sign in again" {
		t.Errorf("future-no-access = %q, want \"Sign in again\"", issue)
	}
	write("malformed", `{`)
	if issue := signInLabel(a.cfg, "claude", "malformed"); issue != "Sign in again" {
		t.Errorf("malformed = %q, want \"Sign in again\"", issue)
	}
	// No credential at all → not signed in.
	if issue := signInLabel(a.cfg, "claude", "ghost"); issue != "Not signed in" {
		t.Errorf("missing credential = %q, want \"Not signed in\"", issue)
	}
}

func TestProfileStateEnvOnlyDoesNotRequireRelogin(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(cfg.EnvFile(), []byte("ANTHROPIC_API_KEY=token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := cfg.DefaultProfileOf("claude")
	if issue := signInLabel(cfg, "claude", profile); issue != "" {
		t.Errorf("env-only Claude = %q, want no issue", issue)
	}
}

func TestGeminiNamedNativeAPIKeyRequiresPortableLogin(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	dir := cfg.AgentProfileDir("gemini", "personal2")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"gemini-api-key"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gemini-credentials.json"), []byte("opaque-native-store"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{cfg: cfg}
	if issue := signInLabel(a.cfg, "gemini", "personal2"); issue != "Sign in again" {
		t.Fatalf("native stored Gemini API key issue = %q, want Sign in again", issue)
	}
	out := captureStdout(t, func() {
		if code, err := a.cmdCredentials([]string{"gemini"}); code != 0 || err != nil {
			t.Fatalf("cmdCredentials = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "personal2") || !strings.Contains(out, "Sign in again") || !strings.Contains(out, "coop login gemini@personal2") {
		t.Fatalf("host-bound Gemini API key did not ask for portable login:\n%s", out)
	}
}

func TestProfileStateExpiredGrok(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	dir := cfg.AgentProfileDir("grok", "default")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := grokProfileCredential("2020-01-01T00:00:00Z", "")
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if issue := signInLabel(cfg, "grok", "default"); issue != "Sign in again" {
		t.Errorf("expired Grok = %q, want \"Sign in again\"", issue)
	}
	seedNativeFixture(t, cfg, "grok", "work")
	if issue := signInLabel(cfg, "grok", "work"); issue != "" {
		t.Errorf("saved Grok sign-in = %q, want no issue", issue)
	}
}

func TestCredentialOutputOffersReloginForInvalidMarker(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	dir := cfg.AgentProfileDir("claude", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{"scopes":["user:inference"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}
	for name, render := range map[string]func(){
		"listing": func() { _, _ = a.cmdCredentials([]string{"claude"}) },
		"detail":  func() { _, _ = a.showProfile("claude", "work") },
	} {
		out := captureStdout(t, render)
		if !strings.Contains(out, "Sign in again") || strings.Count(out, "coop login claude@work") != 1 {
			t.Errorf("%s did not show one exact re-login remedy:\n%s", name, out)
		}
	}
}

// One account that needs a new sign-in reads the same in every command that meets it: the credentials
// listing, the model menu's refresh, coop usage and a launch's heads-up all give the state the
// listing gives, with its exact login, and none asks a provider or a runtime to find out. A grant the
// provider refused reads the same (box.ProfileSignIn); this one simply expired with nothing to renew it.
func TestSignInStateReadsTheSameInEveryCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NO_COLOR", "1")
	cfg := freshConfig(t)
	cfg.RuntimeName = "must-not-run"
	writeAccount(t, cfg, "grok", "default", grokProfileCredential("2020-01-01T00:00:00Z", ""))
	a := &app{cfg: cfg}
	const remedy = "Sign in again: coop login grok@default"

	// The listing's row, with its login under the warning's text (2 + "default" + 3 + "⚠ ").
	listing := captureStdout(t, func() { _, _ = a.cmdCredentials([]string{"grok"}) })
	if !strings.Contains(listing, "\n  default   ⚠ Sign in again  default\n"+strings.Repeat(" ", 14)+"coop login grok@default\n") {
		t.Errorf("credentials:\n%s", listing)
	}
	if _, err := a.fetchModelCatalog("grok"); modelFetchCause("grok", err) != remedy {
		t.Errorf("models refresh cause = %q, want %q", modelFetchCause("grok", err), remedy)
	}
	if usage := captureStdout(t, func() { _, _ = a.cmdUsage([]string{"grok"}) }); !strings.Contains(usage, remedy) {
		t.Errorf("usage:\n%s", usage)
	}
	if launch := captureStderr(t, func() { _ = a.selectRunProfile("grok", "default") }); !strings.Contains(launch, "\n  "+remedy+"\n") {
		t.Errorf("launch heads-up:\n%s", launch)
	}
	if a.rtSet {
		t.Error("a sign-in check initialized the container runtime")
	}
}

// A renewal holds an account's lock while its provider answers. A listing taken meanwhile cannot read
// the account, which says nothing against it: the row reads as signed in with its age, never "Sign in
// again", and the listing does not wait the renewal out.
func TestCredentialsListingDuringARenewalShowsTheAccountSignedIn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NO_COLOR", "1")
	cfg := freshConfig(t)
	cfg.RuntimeName = "must-not-run"
	seedNativeFixture(t, cfg, "grok", "default")
	lock, err := os.OpenFile(filepath.Join(cfg.ConfigDir, "grok", "credentials", "default", ".authority.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	listing := captureStdout(t, func() { _, _ = (&app{cfg: cfg}).cmdCredentials([]string{"grok"}) })
	if strings.Contains(listing, "Sign in") || !strings.Contains(listing, "  default   refreshed ") {
		t.Errorf("credentials during a renewal:\n%s", listing)
	}
}

func grokProfileCredential(expiresAt, refresh string) string {
	return fmt.Sprintf(`{"issuer::id":{"key":"access","refresh_token":%q,"expires_at":%q,"auth_mode":"oauth","oidc_issuer":"issuer","oidc_client_id":"client","principal_id":"principal","principal_type":"user","user_id":"user","team_id":"team","create_time":"2026-07-16T01:00:00Z"}}`, refresh, expiresAt)
}

// The listing is a human overview, not a status ledger: being listed says an account is usable,
// so a healthy row carries no status word — only when it was last refreshed. The default is
// marked once, by an explicit `default` (an accent beside it said the same thing twice), and every
// `default` starts at the same column across ALL agent blocks, so the eye can run down it.
func TestCredentialsListingIsAnOverviewNotALedger(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	for _, p := range []string{"personal", "backup"} {
		if err := os.MkdirAll(cfg.AgentProfileDir("claude", p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.AgentProfileDir("claude", p), ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"x","refreshToken":"r","scopes":["user:inference"]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A codex account with nothing in it: the one row that must say what is wrong and how to fix it.
	if err := os.MkdirAll(cfg.AgentProfileDir("codex", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).cmdCredentials(nil); code != 0 || err != nil {
			t.Fatalf("cmdCredentials = (%d, %v)", code, err)
		}
	})
	if !strings.HasPrefix(out, "Accounts available to Coop\n") {
		t.Errorf("listing does not open with its title:\n%s", out)
	}
	for _, unwanted := range []string{"rotated ", "(default)", "✓", "*"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("healthy listing still carries %q:\n%s", unwanted, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "signed in") && !strings.Contains(line, "Not signed in") {
			t.Errorf("a healthy row still claims a status:\n%s", out)
		}
	}
	var defaults, issue, remedy int
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(line, "  default") {
			defaults++
			if got := strings.LastIndex(line, "default"); got != strings.LastIndex(firstDefaultLine(out), "default") {
				t.Errorf("`default` starts at a different column than the first block's:\n%s", out)
			}
		}
		if strings.Contains(line, "Not signed in") {
			issue++
		}
		if strings.TrimSpace(line) == "coop login codex@empty" {
			remedy++
		}
	}
	if defaults == 0 || issue != 1 || remedy != 1 {
		t.Errorf("defaults=%d issue=%d remedy=%d in:\n%s", defaults, issue, remedy, out)
	}
	if strings.Contains(out, "  \n") || strings.Contains(out, " \n") {
		t.Errorf("a row ends in trailing whitespace:\n%q", out)
	}
}

// firstDefaultLine is the first row carrying the `default` tag, for the column comparison above.
func firstDefaultLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(line, "  default") {
			return line
		}
	}
	return ""
}

// signInLabel is how the credentials listing labels an account's state: "" when it can run.
func signInLabel(cfg *config.Config, agent, account string) string {
	return box.ProfileSignIn(cfg, agent, account, time.Now()).Label()
}

// The last account has no other default to give way to, so it can be removed, and no account named
// as a default is left behind.
func TestRemoveTheLastAccount(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "only"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetDefaultProfile("claude", "only"); err != nil {
		t.Fatal(err)
	}
	var code int
	var err error
	captureStderr(t, func() { code, err = (&app{cfg: cfg}).cmdCredentials([]string{"claude", "only", "rm", "--yes"}) })
	if code != 0 || err != nil {
		t.Fatalf("removing the last account = (%d, %v)", code, err)
	}
	if pathExists(cfg.AgentProfileDir("claude", "only")) {
		t.Error("the account is still there")
	}
	if got := cfg.DefaultProfileOf("claude"); got != config.DefaultProfile {
		t.Errorf("default = %q after removing it", got)
	}
}

// The account view offers only commands that would work: rm refuses the default while another
// account could take over, so the default's view leaves it out and still offers export.
func TestAccountViewLeavesOutARemovalThatWouldBeRefused(t *testing.T) {
	cfg := freshConfig(t)
	writeAccount(t, cfg, "claude", "personal", claudeReadyCredential)
	writeAccount(t, cfg, "claude", "personal_backup", claudeReadyCredential)
	setDefault(t, cfg, "claude", "personal")
	out := showProfileOutput(t, cfg, "claude", "personal")
	if strings.Contains(out, "personal rm") || !strings.Contains(out, "Copy or move it:  coop credentials claude personal export") {
		t.Errorf("default account view with another account present:\n%s", out)
	}
}
