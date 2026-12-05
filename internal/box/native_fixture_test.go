package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/nativeauth"
)

func canonicalFixtureJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func canonicalFixtureFiles(t *testing.T, provider, account string) map[string][]byte {
	return nativeauth.Files(t, provider, account)
}

func importCanonicalFixture(t *testing.T, cfg *config.Config, provider, account string, files map[string][]byte) {
	t.Helper()
	stage := t.TempDir()
	if err := os.Chmod(stage, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		// An artifact may sit one folder down, as Antigravity's antigravity-cli/ token does.
		if err := os.MkdirAll(filepath.Dir(filepath.Join(stage, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := ImportNativeSignIn(t.Context(), cfg, provider, account, stage); err != nil {
		t.Fatal(err)
	}
}

func seedCanonicalFixture(t *testing.T, cfg *config.Config, provider, account string) {
	t.Helper()
	importCanonicalFixture(t, cfg, provider, account, canonicalFixtureFiles(t, provider, account))
}

// seedAPIKeyAccount saves an API-key account the one way Coop keeps a key for a named account: a key
// configured in another Coop's env file, moved here as coop accounts move does.
func seedAPIKeyAccount(t *testing.T, cfg *config.Config, provider, account, key string) {
	t.Helper()
	ag, ok := agents.Get(provider)
	if !ok {
		t.Fatalf("unknown provider %s", provider)
	}
	_, envKey := ag.AuthMarker()
	from := &config.Config{ConfigDir: t.TempDir()}
	if err := os.WriteFile(from.EnvFile(), []byte(envKey+"="+key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	receiver, err := NewAccountReceiver(t.Context(), cfg, provider, account)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, err := ExportAccount(t.Context(), from, provider, from.DefaultProfileOf(provider), receiver.Code, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.Import(t.Context(), cfg, provider, account, bundle); err != nil {
		t.Fatal(err)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func scopedFixtureHome(t *testing.T, cfg *config.Config, provider, repo string, acp bool) string {
	t.Helper()
	home, err := PrepareNativeHome(t.Context(), cfg, provider, cfg.ActiveProfile(provider), repo, acp)
	if err != nil {
		t.Fatal(err)
	}
	return home
}
