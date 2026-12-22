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

func secretStoreRepo(t *testing.T) string {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestSecretStoreSavesListsAndRemoves(t *testing.T) {
	cfg, repo := secretStoreConfig(t), secretStoreRepo(t)
	replaced, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"API.github.com", "github.com", "api.github.com"}, []byte("ghp_first_value_123"), false)
	if err != nil || replaced {
		t.Fatalf("first save = %v, %v", replaced, err)
	}
	if replaced, err = SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_second_value_456"), false); err != nil || !replaced {
		t.Fatalf("second save = %v, %v", replaced, err)
	}
	if _, err := SaveSecret(cfg, repo, "STRIPE_KEY", []string{"*.stripe.com"}, []byte("sk_test_abcdefgh"), false); err != nil {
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
	cfg, repo := secretStoreConfig(t), secretStoreRepo(t)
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
		_, err := SaveSecret(cfg, repo, c.name, c.hosts, []byte(c.value), false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("SaveSecret(%q, %q) = %v, want %q", c.name, c.hosts, err, c.want)
		}
	}
	if _, err := os.Stat(secretStorePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("a refused save must write nothing: %v", err)
	}
}

func TestSecretStoreRefusesAWiderFile(t *testing.T) {
	cfg, repo := secretStoreConfig(t), secretStoreRepo(t)
	if _, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_value_12345"), false); err != nil {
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

// A name holds one value per group of projects: a project's own save never changes another
// project's value, a project is on at most one value, and a value goes with its last project.
func TestSecretStoreKeepsOneValuePerProject(t *testing.T) {
	cfg := secretStoreConfig(t)
	a, b, c := secretStoreRepo(t), secretStoreRepo(t), secretStoreRepo(t)
	save := func(repo, value string, own bool) bool {
		t.Helper()
		replaced, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte(value), own)
		if err != nil {
			t.Fatal(err)
		}
		return replaced
	}
	values := func() map[string]string {
		t.Helper()
		store, err := readSecretStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, repo := range []string{a, b, c} {
			if at := store.valueOf("GH_TOKEN", repo); at >= 0 {
				out[repo] = store.Secrets["GH_TOKEN"][at].Value
			}
		}
		return out
	}
	if save(a, "value_of_a_111", false) || save(b, "value_of_b_222", false) {
		t.Fatal("a first save for a project replaced something")
	}
	if got := values(); got[a] != "value_of_a_111" || got[b] != "value_of_b_222" || got[c] != "" {
		t.Fatalf("after two saves: %v", got)
	}
	// c takes up a's value; a rotation in c then reaches a, and never b.
	if err := UseSecret(cfg, c, "GH_TOKEN", a); err != nil {
		t.Fatal(err)
	}
	if !save(c, "rotated_value_333", false) {
		t.Fatal("a save for a project with a value did not replace it")
	}
	if got := values(); got[a] != "rotated_value_333" || got[c] != "rotated_value_333" || got[b] != "value_of_b_222" {
		t.Fatalf("after a rotation: %v", got)
	}
	// --own splits c off, and leaves a's value alone.
	if save(c, "own_value_of_c_444", true) {
		t.Fatal("a value of its own reported a replacement")
	}
	if got := values(); got[a] != "rotated_value_333" || got[c] != "own_value_of_c_444" {
		t.Fatalf("after a split: %v", got)
	}
	if err := UseSecret(cfg, c, "GH_TOKEN", secretStoreRepo(t)); err == nil || !strings.Contains(err.Error(), "no value of GH_TOKEN is saved for the project in") {
		t.Fatalf("a value taken from a project with none = %v", err)
	}
	listed, err := ListSecrets(cfg)
	if err != nil || len(listed) != 3 {
		t.Fatalf("listed = %+v, %v", listed, err)
	}
	for _, repo := range []string{a, b, c} {
		if found, err := DetachSecret(cfg, repo, "GH_TOKEN"); err != nil || !found {
			t.Fatalf("detach = %v, %v", found, err)
		}
	}
	if found, err := DetachSecret(cfg, a, "GH_TOKEN"); err != nil || found {
		t.Fatalf("second detach = %v, %v", found, err)
	}
	if names := SecretNames(cfg); len(names) != 0 {
		t.Fatalf("values outlived their last project: %q", names)
	}
}

// A store that gives one project two values of a name is refused: a launch must never pick one.
func TestSecretStoreRefusesTwoValuesForOneProject(t *testing.T) {
	cfg, repo := secretStoreConfig(t), secretStoreRepo(t)
	if _, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_value_12345"), false); err != nil {
		t.Fatal(err)
	}
	store, err := readSecretStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store.Secrets["GH_TOKEN"] = append(store.Secrets["GH_TOKEN"], storedSecret{Value: "another_value_678", Hosts: []string{"api.github.com"}, Projects: []string{repo}})
	if err := writeSecretStore(secretStorePath(cfg), store); err != nil {
		t.Fatal(err)
	}
	if _, err := ListSecrets(cfg); err == nil || !strings.Contains(err.Error(), "two values for one project") {
		t.Fatalf("a project with two values = %v", err)
	}
}

// A store in a shape this version does not read is refused and left as it is. A value no project
// uses is refused too, and a use among several values has to name the project whose value it wants.
func TestSecretStoreRefusesOtherShapes(t *testing.T) {
	cfg := secretStoreConfig(t)
	if err := os.MkdirAll(cfg.BoxHome, 0o700); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("ab", 32)
	for name, file := range map[string]string{
		"one value per name":     `{"version":1,"decoy_key":"` + key + `","secrets":{"GH_TOKEN":{"value":"ghp_value_12345","hosts":["api.github.com"]}}}`,
		"a value for no project": `{"version":2,"decoy_key":"` + key + `","secrets":{"GH_TOKEN":[{"value":"ghp_value_12345","hosts":["api.github.com"],"projects":[]}]}}`,
	} {
		if err := os.WriteFile(secretStorePath(cfg), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ListSecrets(cfg); err == nil {
			t.Fatalf("%s was read", name)
		}
		if data, _ := os.ReadFile(secretStorePath(cfg)); string(data) != file {
			t.Fatalf("%s: the refused store was rewritten", name)
		}
	}
	if err := os.Remove(secretStorePath(cfg)); err != nil {
		t.Fatal(err)
	}
	a, b := secretStoreRepo(t), secretStoreRepo(t)
	for _, repo := range []string{a, b} {
		if _, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte("value_of_"+filepath.Base(repo)+"_1"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := UseSecret(cfg, secretStoreRepo(t), "GH_TOKEN", ""); err == nil || !strings.Contains(err.Error(), "name the folder") {
		t.Fatalf("a use among several values with no folder = %v", err)
	}
	if err := UseSecret(cfg, secretStoreRepo(t), "GH_TOKEN", a); err != nil {
		t.Fatal(err)
	}
}

// A fork uses the value of the project it was made from, and two spellings of a folder are one key.
func TestSecretProjectIsTheStoredFolder(t *testing.T) {
	repo := secretStoreRepo(t)
	link := filepath.Join(secretStoreRepo(t), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{repo, repo + string(filepath.Separator), link} {
		if key, err := secretProject(spelling); err != nil || key != repo {
			t.Fatalf("secretProject(%q) = %q, %v", spelling, key, err)
		}
	}
	if _, err := secretProject(filepath.Join(repo, "missing")); err == nil {
		t.Fatal("a folder that does not exist has a key")
	}
}
