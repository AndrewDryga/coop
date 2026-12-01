package project

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/egress"
	"go.yaml.in/yaml/v3"
)

// SSHHost is one box.ssh entry: a server the box may sign in to with a key from the person's SSH
// agent. It is a request until `coop approve` records it with the client key and the server's host
// keys it resolved.
type SSHHost struct {
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`     // 0 in the file means 22; Parse fills 22
	User    string `yaml:"user"`     // "" means any user
	Key     string `yaml:"key"`      // SHA256:<43 base64 chars>, as ssh-add -l prints
	HostKey string `yaml:"host_key"` // SHA256:<43 base64 chars>, as ssh-keygen -lf prints
}

// Address is host:port, as the approval screen and the refusals name an entry.
func (h SSHHost) Address() string { return fmt.Sprintf("%s:%d", h.Host, h.Port) }

const (
	maxSSHHosts = 16
	maxSSHUser  = 64
	sshField    = "box.ssh"
	// DefaultSSHPort is the port an entry without port: uses.
	DefaultSSHPort = 22
)

// removedSSHSettings refuses a box.ssh setting that was removed with a sentence saying what to do,
// rather than the bare "unknown setting" the strict decode would give. It reads the file leniently,
// so a file that does not parse is left for that decode to report.
func removedSSHSettings(data []byte) error {
	var doc struct {
		Box struct {
			SSH []struct {
				Approve yaml.Node `yaml:"approve"`
			} `yaml:"ssh"`
		} `yaml:"box"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	for i, h := range doc.Box.SSH {
		if h.Approve.Kind != 0 {
			return fmt.Errorf("%s: %s entry %d approve: was removed; an approved host is always available to runs, so delete the line", File, sshField, i+1)
		}
	}
	return nil
}

// normalizeSSH lowercases each box.ssh host, fills port 22 and refuses an entry Coop could not
// enforce exactly as written. data is the file itself: an empty user: or a port: 0 decode like an
// omitted one, and both must refuse rather than mean "any user" or "22".
func normalizeSSH(hosts []SSHHost, data []byte) error {
	if len(hosts) == 0 {
		return nil
	}
	if len(hosts) > maxSSHHosts {
		return fmt.Errorf("%s: %s lists more than %d hosts", File, sshField, maxSSHHosts)
	}
	var present struct {
		Box struct {
			SSH []struct {
				User *string `yaml:"user"`
				Port *int    `yaml:"port"`
			} `yaml:"ssh"`
		} `yaml:"box"`
	}
	if err := yaml.Unmarshal(data, &present); err != nil || len(present.Box.SSH) != len(hosts) {
		return fmt.Errorf("%s: %s could not be read", File, sshField)
	}
	seen := map[string]bool{}
	for i := range hosts {
		h := &hosts[i]
		entry := fmt.Sprintf("%s: %s entry %d", File, sshField, i+1)
		host, err := sshHostName(h.Host)
		if err != nil {
			return fmt.Errorf("%s %w", entry, err)
		}
		h.Host = host
		if present.Box.SSH[i].Port == nil {
			h.Port = DefaultSSHPort
		}
		if h.Port < 1 || h.Port > 65535 {
			return fmt.Errorf("%s port %d is not a TCP port; use 1 to 65535, or leave it out for 22", entry, h.Port)
		}
		if present.Box.SSH[i].User != nil && !ValidSSHUser(h.User) {
			return fmt.Errorf("%s user %q is not a user name; use the name you sign in as, such as git", entry, h.User)
		}
		if h.Key != "" && !ValidSSHFingerprint(h.Key) {
			return fmt.Errorf("%s key %q is not a key fingerprint; use the SHA256:… form that ssh-add -l prints", entry, h.Key)
		}
		if h.HostKey != "" && !ValidSSHFingerprint(h.HostKey) {
			return fmt.Errorf("%s host_key %q is not a host key fingerprint; use the SHA256:… form that ssh-keygen -lf prints", entry, h.HostKey)
		}
		if seen[h.Address()] {
			return fmt.Errorf("%s: %s lists %s twice", File, sshField, h.Address())
		}
		seen[h.Address()] = true
	}
	return nil
}

// sshHostName is the canonical form of an entry's host, or the reason it is not one exact name.
func sshHostName(host string) (string, error) {
	switch {
	case host == "":
		return "", errors.New("names no host; add host:, such as github.com")
	case strings.Contains(host, "*"):
		return "", fmt.Errorf("host %q is not one exact name; SSH access is pinned to one server's host key", host)
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return "", fmt.Errorf("host %q is an address; use the server's host name", host)
	}
	name, err := egress.NormalizeDomain(host, false)
	if err != nil {
		return "", fmt.Errorf("host %q is not a valid host name", host)
	}
	return name, nil
}

// ValidSSHUser is a user name a box.ssh entry may limit sign-ins to: 1 to 64 bytes of printable
// UTF-8 with no space.
func ValidSSHUser(user string) bool {
	if user == "" || len(user) > maxSSHUser || !utf8.ValidString(user) {
		return false
	}
	for _, r := range user {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// ValidSSHFingerprint is the SHA256:<43 unpadded base64 characters> form ssh-add -l and
// ssh-keygen -lf print.
func ValidSSHFingerprint(value string) bool {
	digest, ok := strings.CutPrefix(value, "SHA256:")
	if !ok || len(digest) != 43 {
		return false
	}
	for _, c := range digest {
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// ParseSSHTarget reads a one-run --ssh value, host or host:port, with box.ssh's rules for the host
// and the port. The reason it returns names no flag, so the caller can.
func ParseSSHTarget(value string) (SSHHost, error) {
	host, port := value, DefaultSSHPort
	if i := strings.LastIndexByte(value, ':'); i >= 0 && !strings.HasSuffix(value, "]") && strings.Count(value, ":") == 1 {
		host = value[:i]
		n, err := strconv.Atoi(value[i+1:])
		if err != nil || n < 1 || n > 65535 || value[i+1:] != strconv.Itoa(n) {
			return SSHHost{}, fmt.Errorf("port %q is not a TCP port; use 1 to 65535, or leave it out for 22", value[i+1:])
		}
		port = n
	}
	name, err := sshHostName(host)
	if err != nil {
		return SSHHost{}, err
	}
	return SSHHost{Host: name, Port: port}, nil
}
