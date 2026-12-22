package box

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
)

// The secret store holds the values saved with `coop secrets add`, each locked to the hosts the owner
// typed. A project's box.secrets only asks to use a secret on requests to those hosts; it can never
// add one. The file lives in Coop's config root, which no box mounts, and a launch proves that.
const (
	secretStoreFile     = "secrets.json"
	secretStoreVersion  = 1
	maxSecretStoreBytes = 1 << 20
	maxSecretValueBytes = 32 << 10
	minSecretValueBytes = 8
	maxSecretStoreHosts = 32
	secretDecoyPrefix   = "coop_decoy_"
)

type secretStore struct {
	Version int `json:"version"`
	// DecoyKey keys every decoy, so a decoy stays the same for one project on this machine and says
	// nothing about the value.
	DecoyKey string                  `json:"decoy_key"`
	Secrets  map[string]storedSecret `json:"secrets"`
}

type storedSecret struct {
	Value string   `json:"value"`
	Hosts []string `json:"hosts"`
}

// SecretSummary is what `coop secrets` shows of a saved secret: never its value.
type SecretSummary struct {
	Name  string
	Hosts []string
	Usage SecretUse // on this machine
}

func secretStorePath(cfg *config.Config) string { return filepath.Join(cfg.BoxHome, secretStoreFile) }

// SecretStoreStamp changes when the saved secrets do: the store's time and size, or "-" with none.
// It tells a waiting session to look again and carries nothing of what the store holds.
func SecretStoreStamp(cfg *config.Config) string {
	info, err := os.Stat(secretStorePath(cfg))
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d/%d", info.ModTime().UnixNano(), info.Size())
}

// SaveSecret saves or replaces one secret and the hosts it may be sent to. It reports whether a
// secret by that name was replaced.
func SaveSecret(cfg *config.Config, name string, hosts []string, value []byte) (replaced bool, err error) {
	hosts, err = CheckSecretTarget(name, hosts)
	if err != nil {
		return false, err
	}
	if err := checkSecretValue(name, value); err != nil {
		return false, err
	}
	if err := config.EnsurePrivateDir(cfg.BoxHome); err != nil {
		return false, err
	}
	path := secretStorePath(cfg)
	err = config.WithLock(path, func() error {
		store, err := readSecretStore(path)
		if err != nil {
			return err
		}
		if store == nil {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return err
			}
			store = &secretStore{Version: secretStoreVersion, DecoyKey: hex.EncodeToString(key), Secrets: map[string]storedSecret{}}
		}
		_, replaced = store.Secrets[name]
		store.Secrets[name] = storedSecret{Value: string(value), Hosts: hosts}
		return writeSecretStore(path, store)
	})
	return replaced, err
}

// RemoveSecret deletes one saved secret and reports whether it existed.
func RemoveSecret(cfg *config.Config, name string) (bool, error) {
	path := secretStorePath(cfg)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	found := false
	err := config.WithLock(path, func() error {
		store, err := readSecretStore(path)
		if err != nil || store == nil {
			return err
		}
		if _, found = store.Secrets[name]; !found {
			return nil
		}
		delete(store.Secrets, name)
		return writeSecretStore(path, store)
	})
	if err == nil && found {
		_ = forgetSecretUsage(name) // usage is a hint: a stale record only overstates an old secret
	}
	return found, err
}

// ListSecrets returns the saved secrets' names and hosts, sorted by name.
func ListSecrets(cfg *config.Config) ([]SecretSummary, error) {
	store, err := readSecretStore(secretStorePath(cfg))
	if err != nil || store == nil {
		return nil, err
	}
	usage := SecretUsage()
	out := make([]SecretSummary, 0, len(store.Secrets))
	for _, name := range slices.Sorted(maps.Keys(store.Secrets)) {
		out = append(out, SecretSummary{Name: name, Hosts: slices.Clone(store.Secrets[name].Hosts), Usage: usage[name]})
	}
	return out, nil
}

// SecretNames is every saved secret's name, for completion. A store that cannot be read has none.
func SecretNames(cfg *config.Config) []string {
	secrets, _ := ListSecrets(cfg)
	names := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		names = append(names, secret.Name)
	}
	return names
}

// CheckSecretTarget validates a secret's name and the hosts it may be sent to, as `coop secrets add`
// reads them, and returns the hosts normalized in the order given. It runs before the value is asked
// for, so a typo never costs a pasted secret.
func CheckSecretTarget(name string, hosts []string) ([]string, error) {
	if err := project.CheckSecretName(name); err != nil {
		return nil, fmt.Errorf("%q %w", name, err)
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("name at least one host %s may be sent to, such as api.github.com", name)
	}
	if len(hosts) > maxSecretStoreHosts {
		return nil, fmt.Errorf("a secret can be sent to at most %d hosts", maxSecretStoreHosts)
	}
	var out []string
	for _, host := range hosts {
		normalized, err := egress.NormalizeDomain(host, true)
		if err != nil {
			return nil, fmt.Errorf("%q is not a host name: %w", host, err)
		}
		if !slices.Contains(out, normalized) {
			out = append(out, normalized)
		}
	}
	return out, nil
}

func checkSecretValue(name string, value []byte) error {
	switch {
	case len(value) == 0:
		return fmt.Errorf("no value was entered for %s", name)
	case len(value) < minSecretValueBytes:
		return fmt.Errorf("%s is shorter than %d characters; co:op replaces the value wherever a response repeats it, so a short one would change ordinary text", name, minSecretValueBytes)
	case len(value) > maxSecretValueBytes:
		return fmt.Errorf("%s is longer than %d KiB", name, maxSecretValueBytes>>10)
	case bytes.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }):
		return fmt.Errorf("%s contains a line break or control character, which a request header cannot carry", name)
	case bytes.Contains(value, []byte(secretDecoyPrefix)):
		return fmt.Errorf("%s holds the fake value co:op gives the box, not the secret; paste the real value", name)
	}
	return nil
}

// readSecretStore reads the store, or nil when there is none. A store that is not a private regular
// file, or that does not validate, is an error: a launch must never fall back to no secrets silently.
func readSecretStore(path string) (*secretStore, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by other users; run: chmod 600 %s", path, path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretStoreBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSecretStoreBytes {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	var store secretStore
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&store); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := store.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &store, nil
}

func (s *secretStore) validate() error {
	if s.Version != secretStoreVersion {
		return fmt.Errorf("version %d is not one this co:op reads", s.Version)
	}
	if key, err := hex.DecodeString(s.DecoyKey); err != nil || len(key) != 32 {
		return errors.New("its decoy key is invalid")
	}
	if s.Secrets == nil {
		s.Secrets = map[string]storedSecret{}
	}
	for name, secret := range s.Secrets {
		hosts, err := CheckSecretTarget(name, secret.Hosts)
		if err != nil {
			return err
		}
		if !slices.Equal(hosts, secret.Hosts) {
			return fmt.Errorf("the hosts saved for %s are not normalized", name)
		}
		if err := checkSecretValue(name, []byte(secret.Value)); err != nil {
			return err
		}
	}
	return nil
}

func writeSecretStore(path string, store *secretStore) error {
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	defer clear(data)
	return config.WriteFileAtomicMode(path, append(data, '\n'), 0o600)
}

// secretDecoy is what the box holds under a secret's name: the same for one project on this machine,
// so a value an app saved in its development data keeps working, and keyed, so it reveals nothing.
// It uses only letters, digits and underscores, which survive any header, URL or quoting.
func (s *secretStore) secretDecoy(projectDir, name string) string {
	key, _ := hex.DecodeString(s.DecoyKey)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("coop-secret-decoy-v1\x00" + projectDir + "\x00" + name))
	return secretDecoyPrefix + name + "_" + hex.EncodeToString(mac.Sum(nil))[:32]
}

// allows reports whether a host pattern from a box.secrets line is inside the hosts the owner saved
// the secret for: the same name, or a name one saved wildcard covers. A line's own wildcard needs the
// same saved wildcard, since it reaches every name under it.
func (s storedSecret) allows(host string) bool {
	for _, saved := range s.Hosts {
		if saved == host || !strings.HasPrefix(host, "*.") && egress.MatchesDomain(saved, host) {
			return true
		}
	}
	return false
}
