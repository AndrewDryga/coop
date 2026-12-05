package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

// Antigravity keeps its sign-in one folder down, in antigravity-cli/antigravity-oauth-token. A sign-in
// imports that nested artifact from the staging home, and custody keeps it by name inside the one
// authority document: it reads back byte for byte, custody grows no folder of the client's, the rest
// of the client's folder stays behind, and a later sign-in replaces it the same way.
func TestNestedNativeArtifactImportsAndRoundTripsThroughCustody(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("antigravity")
	const name = "antigravity-cli/antigravity-oauth-token"
	signIn := func(account string) []byte {
		t.Helper()
		token := canonicalFixtureFiles(t, "antigravity", account)[name]
		stage := t.TempDir()
		if err := os.Chmod(stage, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stage, "antigravity-cli"), 0o700); err != nil {
			t.Fatal(err)
		}
		for file, data := range map[string][]byte{name: token, "antigravity-cli/settings.json": []byte(`{"modelProvider":""}`)} {
			if err := os.WriteFile(filepath.Join(stage, file), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := ImportNativeSignIn(ctx, cfg, "antigravity", "work", stage); err != nil {
			t.Fatalf("nested sign-in import: %v", err)
		}
		return token
	}
	check := func(token []byte, epoch uint64) *accountAuthority {
		t.Helper()
		record, exists, err := readNativeAccount(ctx, cfg, ag, "work")
		if err != nil || !exists || record.Selection != "oauth-personal" || record.Epoch != epoch {
			t.Fatalf("custody read = %+v, %v, %v", record, exists, err)
		}
		if len(record.Artifacts) != 1 || strings.TrimSpace(string(record.Artifacts[name])) != string(token) {
			t.Fatalf("custody artifacts = %q, want only %s as signed in", record.Artifacts, name)
		}
		state, err := ag.NativeCredentials().Inspect(record.Artifacts, time.Now())
		if err != nil || !state.Ready || !state.Refreshable || state.AccountID == "" {
			t.Fatalf("custody state = %+v, %v", state, err)
		}
		return record
	}
	first := check(signIn("work"), 1)
	custody := filepath.Join(cfg.ConfigDir, "antigravity", "credentials", "work")
	if info, err := os.Stat(filepath.Join(custody, "authority.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("authority is not private: %v %v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(custody, "antigravity-cli")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("custody laid the artifact out as a path: %v", err)
	}
	if !ProfileCredentialReady(cfg, "antigravity", "work", time.Now()) || ProfileSignIn(cfg, "antigravity", "work", time.Now()) != agents.SignedIn {
		t.Fatal("the imported sign-in is not ready")
	}
	second := check(signIn("renewed"), first.Epoch+1)
	if string(second.Artifacts[name]) == string(first.Artifacts[name]) {
		t.Fatal("a second sign-in did not replace the first")
	}
}

// A canonical artifact name is a file name or one folder and a file name; anything that could
// leave the home, or reach deeper into it, is refused.
func TestNativeArtifactNameValid(t *testing.T) {
	for _, name := range []string{"auth.json", ".credentials.json", "antigravity-cli/antigravity-oauth-token"} {
		if !nativeArtifactNameValid(name) {
			t.Errorf("%q refused", name)
		}
	}
	for _, name := range []string{"", ".", "..", "/abs", "a/b/c", "../escape", "a/..", "a/.", "./a", "a//b", "a/", "/a", `a\b`, "-flag", "a/-flag", "a\x00b", "a/b\nc"} {
		if nativeArtifactNameValid(name) {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestNativeAccountSignInRenewalReadinessAndRemoval(t *testing.T) {
	cfg, staging := &config.Config{ConfigDir: t.TempDir()}, t.TempDir()
	if err := os.Chmod(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"inert-canonical-key","tokens":{"refresh_token":"stale-other-family"},"projects":{"foreign":"never-import"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ag, _ := agents.Get("codex")
	if err := ImportNativeSignIn(context.Background(), cfg, ag.Name(), "work", staging); err != nil {
		t.Fatal(err)
	}
	first, exists, err := readNativeAccount(context.Background(), cfg, ag, "work")
	if err != nil || !exists || first.Epoch != 1 || first.Revision != 1 {
		t.Fatalf("initial account: %+v, %t, %v", first, exists, err)
	}
	if !ProfileCredentialReady(cfg, ag.Name(), "work", time.Now()) {
		t.Fatal("canonical sign-in is not ready")
	}
	next, err := renewNativeAccount(context.Background(), cfg, ag, "work", time.Now().Add(nativeRenewalLead), time.Now().Add(time.Minute))
	if err != nil || next.Revision != first.Revision {
		t.Fatalf("static key unnecessarily renewed: %+v %v", next, err)
	}
	root := filepath.Join(cfg.ConfigDir, ag.Name(), "credentials", "work")
	if _, err := os.Stat(filepath.Join(root, accountRenewalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("healthy credential wrote renewal intent")
	}
	if err := RemoveNativeAccount(context.Background(), cfg, ag.Name(), "work"); err != nil {
		t.Fatal(err)
	}
	removed, _, err := readNativeAccount(context.Background(), cfg, ag, "work")
	if err != nil || !removed.Revoked || removed.Epoch != 2 {
		t.Fatalf("removal: %+v %v", removed, err)
	}
	// A stale legacy login must not resurrect an explicitly removed account.
	legacy := cfg.AgentProfileDir(ag.Name(), "work")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"stale-key"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProfileAuthed(cfg, ag.Name(), "work") || ProfileCredentialReady(cfg, ag.Name(), "work", time.Now()) {
		t.Fatal("revoked canonical state fell back to legacy profile")
	}
	if err := ImportNativeSignIn(context.Background(), cfg, ag.Name(), "work", staging); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := readNativeAccount(context.Background(), cfg, ag, "work")
	if err != nil || fresh.Epoch != 3 || !ProfileCredentialReady(cfg, ag.Name(), "work", time.Now()) {
		t.Fatalf("fresh sign-in did not replace tombstone: %+v %v", fresh, err)
	}
}

// A grant the provider refused stays refused: the account reads as needing a new sign-in in every
// command, with no provider asked, and no renewal sends the grant again. A failure that may pass
// marks nothing, a new sign-in ends the refusal, and removal deletes it with the rest of the account.
func TestRefusedGrantNeedsANewSignInUntilOneIsMade(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("grok")
	seedCanonicalFixture(t, cfg, "grok", "default")
	asked := 0
	renew := func(answer error) error {
		_, _, err := renewAccountAuthority(t.Context(), cfg, nativeAccountSpec(ag), "default", nil,
			func(*accountAuthority, func([]byte) error) (*accountAuthority, error) {
				asked++
				return nil, answer
			})
		return err
	}
	signIn := func() agents.SignIn { return ProfileSignIn(cfg, "grok", "default", time.Now()) }

	if err := renew(agents.ErrRenewalUnavailable); !errors.Is(err, agents.ErrRenewalUnavailable) || signIn() != agents.SignedIn {
		t.Fatalf("an outage = (%v, %v), want the account still signed in", err, signIn())
	}
	if err := renew(agents.ErrRenewalRefused); !errors.Is(err, agents.ErrRenewalRefused) {
		t.Fatalf("refusal = %v", err)
	}
	if signIn() != agents.SignInAgain || ProfileCredentialReady(cfg, "grok", "default", time.Now()) || ProfileAuthed(cfg, "grok", "default") {
		t.Fatalf("a refused grant reads as %v, want SignInAgain and not ready", signIn())
	}
	asked = 0
	if err := renew(nil); !errors.Is(err, agents.ErrRenewalRefused) || asked != 0 {
		t.Fatalf("renewing a refused grant = %v after %d provider calls, want the refusal and none", err, asked)
	}
	// A launch (an editor's warm box included) refuses with the remedy coop credentials shows.
	var signInErr *agents.SignInError
	_, err := planNativeAccounts(t.Context(), cfg, runtime.Runtime{}, RunSpec{Agent: "grok", AgentCommand: true, Homes: true}, false)
	if !errors.As(err, &signInErr) || err.Error() != "Sign in again: coop login grok@default" || !errors.Is(err, agents.ErrRenewalRefused) {
		t.Fatalf("launching a refused account = %v, want the shared sign-in remedy", err)
	}

	seedCanonicalFixture(t, cfg, "grok", "default")
	if signIn() != agents.SignedIn {
		t.Fatalf("after a new sign-in the account reads as %v, want SignedIn", signIn())
	}
	if err := renew(agents.ErrRenewalRefused); !errors.Is(err, agents.ErrRenewalRefused) {
		t.Fatal(err)
	}
	if err := RemoveNativeAccount(t.Context(), cfg, "grok", "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.ConfigDir, "grok", "credentials", "default", accountRefusalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removal kept the refusal: %v", err)
	}
	if got := ProfileSignIn(cfg, "grok", "ghost", time.Now()); got != agents.NotSignedIn {
		t.Fatalf("an account with nothing saved reads as %v, want NotSignedIn", got)
	}
}

// holdAccountLock takes an account's custody lock the way another Coop process does while it renews,
// signs in or removes the account, until the returned release runs.
func holdAccountLock(t *testing.T, cfg *config.Config, provider, account string) (release func()) {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(cfg.ConfigDir, provider, "credentials", account, ".authority.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() { _ = lock.Close() }
}

// Another process holding an account's lock past a status check's wait, as a renewal does while its
// provider answers, says nothing against the sign-in: every readiness answer reads it as signed in,
// never "Sign in again", and its age still shows. A damaged record still needs a new sign-in.
func TestAccountAnotherProcessHoldsReadsAsSignedIn(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	seedCanonicalFixture(t, cfg, "grok", "default")
	release := holdAccountLock(t, cfg, "grok", "default")
	if got := ProfileSignIn(cfg, "grok", "default", time.Now()); got != agents.SignedIn {
		t.Fatalf("an account another process holds reads as %v, want SignedIn", got)
	}
	if !ProfileAuthed(cfg, "grok", "default") || !ProfileMarkerPresent(cfg, "grok", "default") {
		t.Fatal("an account another process holds reads as signed out")
	}
	if _, ok := ProfileTokenMtime(cfg, "grok", "default"); !ok {
		t.Fatal("an account another process holds lost its age")
	}
	release()

	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "grok", "credentials", "default", "authority.json"), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ProfileSignIn(cfg, "grok", "default", time.Now()); got != agents.SignInAgain {
		t.Fatalf("a damaged account reads as %v, want SignInAgain", got)
	}
}

func TestNativeAccountUnsafeAuthorityCannotFallback(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("codex")
	root := filepath.Join(cfg.ConfigDir, ag.Name(), "credentials", "work")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "authority.json"), []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := cfg.AgentProfileDir(ag.Name(), "work")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"stale-key"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProfileAuthed(cfg, ag.Name(), "work") {
		t.Fatal("invalid canonical authority fell back to old profile")
	}
}

func TestNativeHostSignInRecoversUncertainRenewal(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("codex")
	stage := t.TempDir()
	if err := os.Chmod(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"inert-fresh-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ImportNativeSignIn(t.Context(), cfg, "codex", "work", stage); err != nil {
		t.Fatal(err)
	}
	_, _, err := renewAccountAuthority(t.Context(), cfg, nativeAccountSpec(ag), "work", nil,
		func(_ *accountAuthority, retain func([]byte) error) (*accountAuthority, error) {
			return nil, errors.Join(retain([]byte("inert uncertain provider response")), errors.New("interrupted"))
		})
	if !errors.Is(err, errAccountRenewalUncertain) {
		t.Fatal("fixture did not retain uncertainty", err)
	}
	if _, _, err := readNativeAccount(t.Context(), cfg, ag, "work"); !errors.Is(err, errAccountRenewalUncertain) {
		t.Fatal("ordinary read accepted uncertain grant", err)
	}
	if err := ImportNativeSignIn(t.Context(), cfg, "codex", "work", stage); err != nil {
		t.Fatal("documented fresh sign-in recovery failed", err)
	}
	current, _, err := readNativeAccount(t.Context(), cfg, ag, "work")
	if err != nil || current.Epoch != 2 {
		t.Fatal("fresh sign-in did not advance authority", err)
	}
	archives, err := filepath.Glob(filepath.Join(cfg.ConfigDir, "codex", "credentials", "work", "recovery-*.json"))
	if err != nil || len(archives) != 1 {
		t.Fatal("uncertain response was not retained", archives, err)
	}
}

type nativeRenewalFixtureAgent struct {
	agents.Agent
	native agents.NativeCredentialSpec
}

func (a nativeRenewalFixtureAgent) NativeCredentials() agents.NativeCredentialSpec { return a.native }

func TestNativeRenewalRecoversMissingAccessDespiteFutureExpiry(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{ConfigDir: t.TempDir()}
	base, _ := agents.Get("antigravity")
	deadline := time.Now().Add(time.Minute)
	const token = "antigravity-cli/antigravity-oauth-token"
	grant := map[string]any{"refresh_token": "inert-refresh-grant", "expiry": deadline.Add(time.Hour).UTC().Format(time.RFC3339), "token_type": "Bearer"}
	signIn := func() ([]byte, error) {
		return json.Marshal(map[string]any{"token": grant, "auth_method": "consumer", "id_token_email": "inert@example.invalid"})
	}
	raw, err := signIn()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{token: raw}
	native := base.NativeCredentials()
	called := false
	native.Renew = func(_ context.Context, input map[string][]byte, _ time.Time, retain func([]byte) error) (map[string][]byte, error) {
		called = true
		if err := retain([]byte(`{"access_token":"inert-recovered-access"}`)); err != nil {
			return nil, err
		}
		grant["access_token"] = "inert-recovered-access"
		data, err := signIn()
		if err != nil {
			return nil, err
		}
		out := map[string][]byte{}
		for name, value := range input {
			out[name] = append([]byte(nil), value...)
		}
		out[token] = data
		return out, nil
	}
	ag := nativeRenewalFixtureAgent{Agent: base, native: native}
	record, err := normalizeNativeAccount(ag, files)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := replaceAccountAuthority(ctx, cfg, nativeAccountSpec(ag), "work", record); err != nil {
		t.Fatal(err)
	}
	renewed, err := renewNativeAccount(ctx, cfg, ag, "work", deadline, deadline)
	if err != nil || !called {
		t.Fatal("recoverable account was not renewed", err)
	}
	state, err := native.Inspect(renewed.Artifacts, time.Now())
	if err != nil || state.AccessToken != "inert-recovered-access" {
		t.Fatal("missing recovered access", err)
	}
}

// An access the account cannot renew stays in use until it no longer covers the deadline; coming within
// a running box's renewal lead does not end it early.
func TestNativeRenewalKeepsAnAccessItCannotRenewUntilTheDeadline(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("antigravity")
	signInInertAntigravity(t, cfg, ag, "inert-access-only", 5*time.Minute, false)
	now := time.Now()
	if _, err := renewNativeAccount(t.Context(), cfg, ag, "work", now.Add(nativeRenewalLead), now.Add(nativeRenewalDeadline)); err != nil {
		t.Fatalf("an access with 5 minutes left that cannot be renewed: %v; want it kept in use", err)
	}
	later := now.Add(4 * time.Minute)
	if _, err := renewNativeAccount(t.Context(), cfg, ag, "work", later.Add(nativeRenewalLead), later.Add(nativeRenewalDeadline)); err == nil {
		t.Fatal("an access that cannot be renewed was kept in use after it stopped covering the deadline")
	}
}

// An interrupted first setup leaves only the account folder's lock and the temporary file of a
// publication that never landed. That is no account yet: a launch reads it as missing and a sign-in
// starts it afresh. A login only builds before v11 saved is refused by name and never touched, and a
// sign-in replaces it. Anything else in the folder keeps refusing.
func TestNativeAccountInterruptedFirstSetup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
		extra  string
	}{{name: "empty"}, {name: "older login", legacy: true}, {name: "unknown file", extra: "renewal.json"}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			ag, _ := agents.Get("codex")
			root := filepath.Join(cfg.ConfigDir, ag.Name(), "credentials", "work")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{".authority.lock", ".authority-" + strings.Repeat("a", 32), tc.extra} {
				if name != "" {
					if err := os.WriteFile(filepath.Join(root, name), []byte("{}"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			oldGrant := filepath.Join(cfg.AgentProfileDir(ag.Name(), "work"), "auth.json")
			if tc.legacy {
				if err := os.MkdirAll(filepath.Dir(oldGrant), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(oldGrant, []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"inert-old-key"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			record, exists, err := readNativeAccount(t.Context(), cfg, ag, "work")
			if tc.extra != "" {
				if err == nil || !exists {
					t.Fatalf("a folder holding %s read as %v, exists %v", tc.extra, err, exists)
				}
				return
			}
			if err != nil || exists || record != nil {
				t.Fatalf("interrupted first setup = %+v, exists %v, %v; want no account yet", record, exists, err)
			}
			_, _, err = ensureNativeAccount(t.Context(), cfg, ag, "work")
			if tc.legacy != (err != nil) || tc.legacy && !strings.Contains(err.Error(), "coop login codex@work") {
				t.Fatalf("ensure = %v, want a refusal naming coop login codex@work only for an older login", err)
			}
			stage := t.TempDir()
			if err := os.Chmod(stage, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"inert-fresh-key"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ImportNativeSignIn(t.Context(), cfg, ag.Name(), "work", stage); err != nil {
				t.Fatalf("sign-in after an interrupted setup: %v", err)
			}
			record, exists, err = readNativeAccount(t.Context(), cfg, ag, "work")
			if err != nil || !exists || record == nil || !strings.Contains(string(record.Artifacts["auth.json"]), "inert-fresh-key") {
				t.Fatalf("account after sign-in = %+v, exists %v, %v", record, exists, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".authority-"+strings.Repeat("a", 32))); err != nil {
				t.Fatal("the unpublished temporary file was deleted")
			}
			if _, err := os.Stat(oldGrant); tc.legacy && err != nil {
				t.Fatal("sign-in removed the older login's file")
			}
		})
	}
}

// A real adapter completes an answer a renewal kept before it died: the next ordinary read publishes
// it through the provider's own Complete, without contacting the provider.
func TestNativeAccountCompletesAKeptAnswerThroughTheAdapter(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("antigravity")
	files := map[string][]byte{
		"antigravity-cli/antigravity-oauth-token": []byte(`{"token":{"access_token":"inert-old-access","refresh_token":"inert-refresh-grant","expiry":"2000-01-01T00:00:00Z","token_type":"Bearer"},"auth_method":"consumer","id_token_email":"inert@example.invalid"}`),
	}
	record, err := normalizeNativeAccount(ag, files)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := replaceAccountAuthority(t.Context(), cfg, nativeAccountSpec(ag), "work", record); err != nil {
		t.Fatal(err)
	}
	arrived := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	pending := writeKeptAnswer(t, cfg.NativeAuthorityConfig(), nativeAccountSpec(ag), `{"access_token":"inert-kept-access","expires_in":3600}`, arrived)
	current, exists, err := readNativeAccount(t.Context(), cfg, ag, "work")
	if err != nil || !exists || current.Renewal != pending.ID {
		t.Fatalf("read after a kept answer = %+v, %v", current, err)
	}
	state, err := ag.NativeCredentials().Inspect(current.Artifacts, time.Now())
	if err != nil || state.AccessToken != "inert-kept-access" || !state.ExpiresAt.Equal(arrived.Add(time.Hour)) {
		t.Fatalf("completed grant = %+v, %v", state, err)
	}
}
