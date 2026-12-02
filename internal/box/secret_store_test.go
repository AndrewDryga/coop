package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func secretStoreConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{BoxHome: filepath.Join(t.TempDir(), "coop")}
}

func TestSecretStoreSavesListsAndRemoves(t *testing.T) {
	cfg := secretStoreConfig(t)
	replaced, err := SaveSecret(cfg, "GH_TOKEN", []string{"API.github.com", "github.com", "api.github.com"}, []byte("ghp_first_value_123"))
	if err != nil || replaced {
		t.Fatalf("first save = %v, %v", replaced, err)
	}
	if replaced, err = SaveSecret(cfg, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_second_value_456")); err != nil || !replaced {
		t.Fatalf("second save = %v, %v", replaced, err)
	}
	if _, err := SaveSecret(cfg, "STRIPE_KEY", []string{"*.stripe.com"}, []byte("sk_test_abcdefgh")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(secretStorePath(cfg))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode = %v, %v; want 0600", info, err)
	}
	listed, err := ListSecrets(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Name != "GH_TOKEN" || !slices.Equal(listed[0].Hosts, []string{"api.github.com"}) ||
		listed[1].Name != "STRIPE_KEY" || !slices.Equal(listed[1].Hosts, []string{"*.stripe.com"}) {
		t.Fatalf("listed = %+v", listed)
	}
	data, _ := os.ReadFile(secretStorePath(cfg))
	if strings.Contains(string(data), "ghp_first_value_123") || !strings.Contains(string(data), "ghp_second_value_456") {
		t.Fatal("a replaced value must be gone and the new one saved")
	}
	if removed, err := RemoveSecret(cfg, "GH_TOKEN"); err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if removed, err := RemoveSecret(cfg, "GH_TOKEN"); err != nil || removed {
		t.Fatalf("second remove = %v, %v", removed, err)
	}
	if names := SecretNames(cfg); !slices.Equal(names, []string{"STRIPE_KEY"}) {
		t.Fatalf("names = %q", names)
	}
}

func TestSecretStoreRefusesBadInput(t *testing.T) {
	cfg := secretStoreConfig(t)
	for _, c := range []struct {
		name  string
		hosts []string
		value string
		want  string
	}{
		{"gh-token", []string{"api.github.com"}, "ghp_value_12345", "POSIX environment name"},
		{"COOP_X", []string{"api.github.com"}, "ghp_value_12345", "COOP_"},
		{"HTTPS_PROXY", []string{"api.github.com"}, "ghp_value_12345", "broker"},
		{"GH_TOKEN", nil, "ghp_value_12345", "at least one host"},
		{"GH_TOKEN", []string{"localhost"}, "ghp_value_12345", "not a host name"},
		{"GH_TOKEN", []string{"*.com"}, "ghp_value_12345", "not a host name"},
		{"GH_TOKEN", []string{"api.github.com"}, "", "no value"},
		{"GH_TOKEN", []string{"api.github.com"}, "short", "shorter than 8"},
		{"GH_TOKEN", []string{"api.github.com"}, "ghp_value\r\nX-Evil: 1", "line break"},
		{"GH_TOKEN", []string{"api.github.com"}, "coop_decoy_GH_TOKEN_abc", "fake value"},
		{"GH_TOKEN", []string{"api.github.com"}, strings.Repeat("x", 33<<10), "longer than 32 KiB"},
	} {
		_, err := SaveSecret(cfg, c.name, c.hosts, []byte(c.value))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("SaveSecret(%q, %q) = %v, want %q", c.name, c.hosts, err, c.want)
		}
	}
	if _, err := os.Stat(secretStorePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("a refused save must write nothing: %v", err)
	}
}

func TestSecretStoreRefusesAWiderFile(t *testing.T) {
	cfg := secretStoreConfig(t)
	if _, err := SaveSecret(cfg, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_value_12345")); err != nil {
		t.Fatal(err)
	}
	path := secretStorePath(cfg)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ListSecrets(cfg); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a readable store = %v, want the chmod advice", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "coop")
	if err := os.MkdirAll(link, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(link, secretStoreFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := ListSecrets(&config.Config{BoxHome: link}); err == nil {
		t.Fatal("a linked store must be refused")
	}
}

func TestSecretDecoyIsStablePerProjectAndName(t *testing.T) {
	store := &secretStore{DecoyKey: strings.Repeat("ab", 32)}
	first := store.secretDecoy("/work/app", "GH_TOKEN")
	if first != store.secretDecoy("/work/app", "GH_TOKEN") {
		t.Fatal("a decoy must stay the same for one project and name")
	}
	if !strings.HasPrefix(first, "coop_decoy_GH_TOKEN_") || len(first) != len("coop_decoy_GH_TOKEN_")+32 {
		t.Fatalf("decoy = %q", first)
	}
	for _, other := range []string{store.secretDecoy("/work/other", "GH_TOKEN"), store.secretDecoy("/work/app", "GH_TOKEN2"),
		(&secretStore{DecoyKey: strings.Repeat("cd", 32)}).secretDecoy("/work/app", "GH_TOKEN")} {
		if other == first || strings.Contains(other, first) || strings.Contains(first, other) {
			t.Fatalf("decoys %q and %q must differ and never contain each other", first, other)
		}
	}
}

func TestStoredSecretAllowsOnlyItsHosts(t *testing.T) {
	secret := storedSecret{Hosts: []string{"api.github.com", "*.stripe.com"}}
	for host, want := range map[string]bool{
		"api.github.com":      true,
		"github.com":          false,
		"*.github.com":        false,
		"api.stripe.com":      true,
		"*.stripe.com":        true,
		"a.b.stripe.com":      false,
		"stripe.com":          false,
		"api.github.com.evil": false,
	} {
		if got := secret.allows(host); got != want {
			t.Errorf("allows(%q) = %v, want %v", host, got, want)
		}
	}
}
