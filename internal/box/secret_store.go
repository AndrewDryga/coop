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
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/project"
)

// The secret store holds the values saved with `coop secrets add`, each locked to the hosts the owner
// typed and to the projects it was saved for. A name can have several values; a project uses at most
// one of them. A project's box.secrets only asks to use its value on requests to those hosts; it can
// never add one. The file lives in Coop's config root, which no box mounts, and a launch proves that.
const (
	secretStoreFile     = "secrets.json"
	secretStoreVersion  = 2
	maxSecretStoreBytes = 1 << 20
	maxSecretValueBytes = 32 << 10
	minSecretValueBytes = 8
	maxSecretStoreHosts = 32
	maxSecretValues     = 32  // of one name
	maxSecretProjects   = 256 // of one value
	secretDecoyPrefix   = "coop_decoy_"
)

type secretStore struct {
	Version int `json:"version"`
	// DecoyKey keys every decoy, so a decoy stays the same for one project on this machine and says
	// nothing about the value.
	DecoyKey string                    `json:"decoy_key"`
	Secrets  map[string][]storedSecret `json:"secrets"`
}

// storedSecret is one value of a name. Projects is the canonical folders of the projects that use
// it, sorted; within a name a folder is in at most one value. A value with no project is used by
// none: only the conversion of a single-value store leaves one, for a project to take up.
type storedSecret struct {
	Value    string   `json:"value"`
	Hosts    []string `json:"hosts"`
	Projects []string `json:"projects"`
}

// SecretSummary is what `coop secrets` shows of one saved value: never the value.
type SecretSummary struct {
	Name     string
	Hosts    []string
	Projects []string  // the folders of the projects that use this value
	Usage    SecretUse // of the name, on this machine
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

func newSecretStore() (*secretStore, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &secretStore{Version: secretStoreVersion, DecoyKey: hex.EncodeToString(key), Secrets: map[string][]storedSecret{}}, nil
}

// changeSecretStore reads the store under its lock, creating an empty one when asked, lets change
// edit it, and writes it back when change reports no error.
func changeSecretStore(cfg *config.Config, create bool, change func(*secretStore) error) error {
	if create {
		if err := config.EnsurePrivateDir(cfg.BoxHome); err != nil {
			return err
		}
	}
	path := secretStorePath(cfg)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && !create {
		return change(nil)
	}
	return config.WithLock(path, func() error {
		store, err := readSecretStore(cfg)
		if err != nil {
			return err
		}
		if store == nil {
			if !create {
				return change(nil)
			}
			if store, err = newSecretStore(); err != nil {
				return err
			}
		}
		if err := change(store); err != nil {
			return err
		}
		if err := store.validate(); err != nil {
			return err
		}
		return writeSecretStore(path, store)
	})
}

// valueOf is the index of the value a project uses under name, or -1.
func (s *secretStore) valueOf(name, project string) int {
	return slices.IndexFunc(s.Secrets[name], func(v storedSecret) bool { return slices.Contains(v.Projects, project) })
}

// put makes projects use one value of name and nothing else of that name: the value at index at, or
// a new one built by fresh when at is -1. A value left with no project is dropped.
func (s *secretStore) put(name string, at int, projects []string, edit func(*storedSecret)) {
	values := s.Secrets[name]
	target := storedSecret{}
	if at >= 0 {
		target = values[at]
	}
	var kept []storedSecret
	for i, value := range values {
		if i == at {
			continue
		}
		value.Projects = slices.DeleteFunc(slices.Clone(value.Projects), func(p string) bool { return slices.Contains(projects, p) })
		if len(value.Projects) > 0 {
			kept = append(kept, value)
		}
	}
	for _, project := range projects {
		if !slices.Contains(target.Projects, project) {
			target.Projects = append(slices.Clone(target.Projects), project)
		}
	}
	slices.Sort(target.Projects)
	edit(&target)
	s.Secrets[name] = append(kept, target)
}

// detach takes project off its value of name and reports whether it had one. The value goes with
// its last project.
func (s *secretStore) detach(name, project string) bool {
	at := s.valueOf(name, project)
	if at < 0 {
		return false
	}
	values := slices.Clone(s.Secrets[name])
	values[at].Projects = slices.DeleteFunc(slices.Clone(values[at].Projects), func(p string) bool { return p == project })
	if len(values[at].Projects) == 0 {
		values = slices.Delete(values, at, at+1)
	}
	if len(values) == 0 {
		delete(s.Secrets, name)
	} else {
		s.Secrets[name] = values
	}
	return true
}

// SaveSecret saves a value of name for the project in repo, with the hosts it may be sent to. The
// project's own value is replaced, for every project that uses it; own gives this project a value
// of its own instead, and a project with none gets a new one. It reports whether a value was replaced.
func SaveSecret(cfg *config.Config, repo, name string, hosts []string, value []byte, own bool) (replaced bool, err error) {
	hosts, err = CheckSecretTarget(name, hosts)
	if err != nil {
		return false, err
	}
	if err := checkSecretValue(name, value); err != nil {
		return false, err
	}
	project, err := secretProject(repo)
	if err != nil {
		return false, errors.New("run this in the folder of the project the secret is for")
	}
	err = changeSecretStore(cfg, true, func(store *secretStore) error {
		at := store.valueOf(name, project)
		replaced = at >= 0 && !own
		if !replaced {
			at = -1
		}
		store.put(name, at, []string{project}, func(v *storedSecret) { v.Value, v.Hosts = string(value), hosts })
		return nil
	})
	return replaced, err
}

// UseSecret makes the project in repo use a value of name that is already saved: the one the
// project in from uses, or with no from the only value there is.
func UseSecret(cfg *config.Config, repo, name, from string) error {
	project, err := secretProject(repo)
	if err != nil {
		return errors.New("run this in the folder of the project the secret is for")
	}
	return changeSecretStore(cfg, false, func(store *secretStore) error {
		if store == nil || len(store.Secrets[name]) == 0 {
			return fmt.Errorf("no value of %s is saved", name)
		}
		at := -1
		switch {
		case from != "":
			source, err := secretProject(from)
			if err != nil {
				return fmt.Errorf("%s is not a folder on this computer", from)
			}
			if at = store.valueOf(name, source); at < 0 {
				return fmt.Errorf("no value of %s is saved for the project in %s", name, from)
			}
		case len(store.Secrets[name]) == 1:
			at = 0
		default:
			return fmt.Errorf("%s has %d saved values; name the folder of a project that uses the one you want", name, len(store.Secrets[name]))
		}
		store.put(name, at, []string{project}, func(*storedSecret) {})
		return nil
	})
}

// SecretProject is the folder the store lists for the project in repo, as ListSecrets reports it.
func SecretProject(repo string) (string, error) { return secretProject(repo) }

// secretProject is the folder a project's secret values are saved under: the project's stored
// spelling, so two spellings of one folder are one key, and for a fork the project it was made
// from, so a fork uses its project's value and never one of its own.
func secretProject(repo string) (string, error) {
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return "", err
	}
	if authority, identity, err := forkspace.ResolveProjectBinding(canonical); err != nil {
		return "", err
	} else if identity != nil {
		canonical = authority
	}
	return fsidentity.StoredPath(canonical)
}

// DetachSecret takes the project in repo off its value of name and reports whether it had one. A
// value no project uses any more is deleted.
func DetachSecret(cfg *config.Config, repo, name string) (found bool, err error) {
	project, err := secretProject(repo)
	if err != nil {
		return false, errors.New("run this in the folder of the project the secret is for")
	}
	err = changeSecretStore(cfg, false, func(store *secretStore) error {
		if store != nil {
			found = store.detach(name, project)
		}
		if !found {
			return errSecretStoreUnchanged
		}
		return nil
	})
	if errors.Is(err, errSecretStoreUnchanged) {
		err = nil
	}
	return found, err
}

// errSecretStoreUnchanged ends a change that has nothing to write.
var errSecretStoreUnchanged = errors.New("nothing to change")

// RemoveSecret deletes every saved value of one name and reports whether there was one.
func RemoveSecret(cfg *config.Config, name string) (found bool, err error) {
	err = changeSecretStore(cfg, false, func(store *secretStore) error {
		if store != nil {
			_, found = store.Secrets[name]
		}
		if !found {
			return errSecretStoreUnchanged
		}
		delete(store.Secrets, name)
		return nil
	})
	if errors.Is(err, errSecretStoreUnchanged) {
		err = nil
	}
	if err == nil && found {
		_ = forgetSecretUsage(name) // usage is a hint: a stale record only overstates an old secret
	}
	return found, err
}

// ListSecrets returns every saved value's name, hosts and projects, sorted by name and then by the
// first project.
func ListSecrets(cfg *config.Config) ([]SecretSummary, error) {
	store, err := readSecretStore(cfg)
	if err != nil || store == nil {
		return nil, err
	}
	usage := SecretUsage()
	var out []SecretSummary
	for _, name := range slices.Sorted(maps.Keys(store.Secrets)) {
		values := slices.Clone(store.Secrets[name])
		slices.SortStableFunc(values, func(a, b storedSecret) int { return slices.Compare(a.Projects, b.Projects) })
		for _, value := range values {
			out = append(out, SecretSummary{Name: name, Hosts: slices.Clone(value.Hosts), Projects: slices.Clone(value.Projects), Usage: usage[name]})
		}
	}
	return out, nil
}

// SecretNames is every saved secret's name, for completion. A store that cannot be read has none.
func SecretNames(cfg *config.Config) []string {
	secrets, _ := ListSecrets(cfg)
	names := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if !slices.Contains(names, secret.Name) {
			names = append(names, secret.Name)
		}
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
func readSecretStore(cfg *config.Config) (*secretStore, error) {
	path := secretStorePath(cfg)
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
	defer clear(data)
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
		s.Secrets = map[string][]storedSecret{}
	}
	for name, values := range s.Secrets {
		if len(values) == 0 {
			return fmt.Errorf("%s has no value", name)
		}
		if len(values) > maxSecretValues {
			return fmt.Errorf("%s has more than %d values", name, maxSecretValues)
		}
		seen := map[string]bool{}
		for _, secret := range values {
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
			if len(secret.Projects) > maxSecretProjects {
				return fmt.Errorf("a value of %s is used by more than %d projects", name, maxSecretProjects)
			}
			if len(secret.Projects) == 0 {
				return fmt.Errorf("a value of %s is used by no project", name)
			}
			if !slices.IsSorted(secret.Projects) {
				return fmt.Errorf("the projects of %s are not sorted", name)
			}
			for _, project := range secret.Projects {
				if !filepath.IsAbs(project) || filepath.Clean(project) != project {
					return fmt.Errorf("a project of %s is not a clean absolute folder", name)
				}
				if seen[project] {
					return fmt.Errorf("%s has two values for one project", name)
				}
				seen[project] = true
			}
		}
	}
	return nil
}

func writeSecretStore(path string, store *secretStore) error {
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	defer clear(data)
	return config.WriteFileAtomicMode(path, data, 0o600)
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
