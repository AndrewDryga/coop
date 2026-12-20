package box

import (
	"os"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Removing a key's lines keeps every other line, comment and the file's private mode, and takes a
// bare KEY line, which passes the host's value through, as well as KEY=value.
func TestRemoveEnvFileKeysKeepsEverythingElse(t *testing.T) {
	path := t.TempDir() + "/env"
	before := "# my keys\nGEMINI_API_KEY=old\nOPENAI_API_KEY=keep\n# GEMINI_API_KEY=commented\n  GEMINI_API_KEY\nCOOP_DELEGATE_TIMEOUT=60"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEnvFileKeys(path, []string{"GEMINI_API_KEY"}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if want := "# my keys\nOPENAI_API_KEY=keep\n# GEMINI_API_KEY=commented\nCOOP_DELEGATE_TIMEOUT=60"; string(after) != want {
		t.Errorf("env file = %q, want %q", after, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("env file mode = %v, %v; want 0600", info, err)
	}
}

// An account that is only the env file's key: removing it deletes the key line with it, so nothing
// is left that cannot run; a key added back afterwards is a new credential the account runs on.
func TestRemovingAnEnvKeyAccountTakesItsKeyLine(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("antigravity")
	writeEnv := func(body string) {
		t.Helper()
		if err := os.WriteFile(cfg.EnvFile(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeEnv("GEMINI_API_KEY=first-key\nOTHER=kept\n")
	if !ProfileCredentialReady(cfg, "antigravity", "default", time.Now()) {
		t.Fatal("the env key account is not ready")
	}
	if err := RemoveNativeAccount(t.Context(), cfg, "antigravity", "default"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfg.EnvFile()); string(got) != "OTHER=kept\n" {
		t.Errorf("env file after removal = %q, want the key line gone", got)
	}
	if ProfileCredentialReady(cfg, "antigravity", "default", time.Now()) || !NativeAccountRemoved(cfg, "antigravity", "default") {
		t.Error("the removed account still counts as signed in")
	}
	writeEnv("OTHER=kept\nGEMINI_API_KEY=second-key\n")
	if !ProfileCredentialReady(cfg, "antigravity", "default", time.Now()) || NativeAccountRemoved(cfg, "antigravity", "default") {
		t.Error("a key added after the removal does not count")
	}
	if _, selected, err := previewNativeAuthority(t.Context(), cfg, ag, "default"); err != nil || !selected {
		t.Errorf("a key added after the removal is not selected: %v, %v", selected, err)
	}
	if profiles, err := EffectiveProfiles(cfg, "antigravity"); err != nil || len(profiles) != 1 || profiles[0] != "default" {
		t.Errorf("accounts = %v, %v; want the default account back", profiles, err)
	}
}

// A removal made while the account was not the default deleted no key line and does not say a key
// went with it, so a key line found once it is the default stays ignored and the refusal names the
// line and the command that finishes the removal; that command deletes the line, after which an
// added key runs.
func TestARemovalThatDeletedNoKeyNamesTheWayOut(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ag, _ := agents.Get("antigravity")
	spec := nativeAccountSpec(ag)
	root, lock, current, err := lockAccountAuthorityState(t.Context(), cfg, spec, "default")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = root.publish(spec, "default", current, &accountAuthority{Epoch: 1, Revoked: true})
	root.close()
	lock.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=left-behind\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProfileCredentialReady(cfg, "antigravity", "default", time.Now()) {
		t.Fatal("a key beside a removal that deleted none counts as a sign-in")
	}
	_, _, err = previewNativeAuthority(t.Context(), cfg, ag, "default")
	if err == nil || !strings.Contains(err.Error(), "GEMINI_API_KEY in "+cfg.EnvFile()) || !strings.Contains(err.Error(), "coop credentials antigravity default rm") {
		t.Fatalf("refusal = %v, want the key line and the command that finishes the removal", err)
	}
	if err := RemoveNativeAccount(t.Context(), cfg, "antigravity", "default"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfg.EnvFile()); len(got) != 0 {
		t.Errorf("env file after finishing the removal = %q, want empty", got)
	}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=added\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !ProfileCredentialReady(cfg, "antigravity", "default", time.Now()) {
		t.Error("a key added after finishing the removal does not count")
	}
}

// Every line that names one of the provider's keys goes with the default account, whatever its value:
// a bare line passing the host's value through, an empty one and a repeat. A line the removal left
// would otherwise read as one added after it.
func TestRemovingTheDefaultAccountTakesEveryLineNamingItsKey(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=real\nGEMINI_API_KEY=\n  GEMINI_API_KEY\nOTHER=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveNativeAccount(t.Context(), cfg, "antigravity", "default"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfg.EnvFile()); string(got) != "OTHER=1\n" {
		t.Errorf("env file = %q, want only OTHER", got)
	}
}

// A named account never read the env file's key, so removing it leaves the file alone, and the key
// does not bring it back if it becomes the default later.
func TestRemovingANamedAccountLeavesTheEnvKeyAlone(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	seedAPIKeyAccount(t, cfg, "antigravity", "work", "work-key")
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=default-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveNativeAccount(t.Context(), cfg, "antigravity", "work"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfg.EnvFile()); string(got) != "GEMINI_API_KEY=default-key\n" {
		t.Errorf("removing a named account changed the env file: %q", got)
	}
	if err := cfg.SetDefaultProfile("antigravity", "work"); err != nil {
		t.Fatal(err)
	}
	if ProfileCredentialReady(cfg, "antigravity", "work", time.Now()) || !NativeAccountRemoved(cfg, "antigravity", "work") {
		t.Error("a key that predates a named account's removal brought it back")
	}
}

// A run on the env file's key keeps it only while the file holds that same key: a removal, or another
// key in its place, ends the run's access.
func TestAnEnvKeyRunEndsWhenItsKeyChanges(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), Egress: "open"}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=first-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := planNativeAccounts(t.Context(), cfg, runtime.Runtime{}, RunSpec{Agent: "antigravity", Homes: true}, false)
	if err != nil || run == nil || run.accounts[0].ephemeral == nil {
		t.Fatal("env key run not planned", err)
	}
	if _, err := run.refresh(t.Context(), run.accounts[0], time.Now(), false, nativeRenewalLead); err != nil {
		t.Fatalf("an unchanged key ended the run: %v", err)
	}
	if err := os.WriteFile(cfg.EnvFile(), []byte("GEMINI_API_KEY=second-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run.refresh(t.Context(), run.accounts[0], time.Now(), false, nativeRenewalLead); err == nil {
		t.Error("a replaced key kept the run going on the old one")
	}
}
