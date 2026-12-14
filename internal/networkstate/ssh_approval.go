package networkstate

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"golang.org/x/crypto/ssh"
)

// SSHGrant is one approved box.ssh host with what `coop approve` resolved for it: the client key it
// may use and the server's pinned host keys. The first five fields are the request as the file wrote
// it; a launch compares only those, so it never contacts a server.
type SSHGrant struct {
	Host     string   `json:"host"`               // canonical name
	Port     int      `json:"port"`               // always explicit
	User     string   `json:"user,omitempty"`     // "" means any user
	Key      string   `json:"key,omitempty"`      // box.ssh key: as written ("" if omitted)
	HostKey  string   `json:"host_key,omitempty"` // box.ssh host_key: as written
	UseKey   string   `json:"use_key"`            // the client key fingerprint this host may use
	HostKeys []string `json:"host_keys"`          // "ssh-ed25519 AAAA…" lines, sorted, 1..maxSSHHostKeys
}

const maxSSHHostKeys = 8

// SSHRequest is the request half of a box.ssh entry, the part a launch compares with the approval.
func SSHRequest(h project.SSHHost) SSHGrant {
	return SSHGrant{Host: h.Host, Port: h.Port, User: h.User, Key: h.Key, HostKey: h.HostKey}
}

// Request is the grant's request half: what box.ssh asked for, without what approve resolved.
func (g SSHGrant) Request() SSHGrant {
	return SSHGrant{Host: g.Host, Port: g.Port, User: g.User, Key: g.Key, HostKey: g.HostKey}
}

// Address is host:port.
func (g SSHGrant) Address() string { return fmt.Sprintf("%s:%d", g.Host, g.Port) }

// CanonicalSSH is the form an approval stores box.ssh grants in: sorted by host then port, each
// grant's host keys parsed, sorted and unique, and nil for none. A grant Coop could not enforce
// exactly is an error, so a record that is not already canonical cannot be loaded.
func CanonicalSSH(grants []SSHGrant) ([]SSHGrant, error) {
	if len(grants) == 0 {
		return nil, nil
	}
	out := make([]SSHGrant, 0, len(grants))
	for _, grant := range grants {
		canonical, err := canonicalSSHGrant(grant)
		if err != nil {
			return nil, fmt.Errorf("box.ssh %s: %w", grant.Address(), err)
		}
		out = append(out, canonical)
	}
	slices.SortFunc(out, func(a, b SSHGrant) int { return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Port, b.Port)) })
	for i := 1; i < len(out); i++ {
		if out[i].Host == out[i-1].Host && out[i].Port == out[i-1].Port {
			return nil, fmt.Errorf("box.ssh lists %s twice", out[i].Address())
		}
	}
	return out, nil
}

func canonicalSSHGrant(grant SSHGrant) (SSHGrant, error) {
	if name, err := egress.NormalizeDomain(grant.Host, false); err != nil || name != grant.Host {
		return SSHGrant{}, errors.New("host is not a canonical host name")
	}
	if grant.Port < 1 || grant.Port > 65535 {
		return SSHGrant{}, errors.New("port is not a TCP port")
	}
	if grant.User != "" && !project.ValidSSHUser(grant.User) {
		return SSHGrant{}, errors.New("user is not a user name")
	}
	if grant.Key != "" && !project.ValidSSHFingerprint(grant.Key) || grant.HostKey != "" && !project.ValidSSHFingerprint(grant.HostKey) {
		return SSHGrant{}, errors.New("key or host_key is not a fingerprint")
	}
	if !project.ValidSSHFingerprint(grant.UseKey) || grant.Key != "" && grant.UseKey != grant.Key {
		return SSHGrant{}, errors.New("the client key is not the one the entry names")
	}
	if len(grant.HostKeys) == 0 || len(grant.HostKeys) > maxSSHHostKeys {
		return SSHGrant{}, fmt.Errorf("pins %d host keys; want 1 to %d", len(grant.HostKeys), maxSSHHostKeys)
	}
	keys := make([]string, 0, len(grant.HostKeys))
	matched := grant.HostKey == ""
	for _, line := range grant.HostKeys {
		key, err := ParseHostKeyLine(line)
		if err != nil {
			return SSHGrant{}, err
		}
		matched = matched || ssh.FingerprintSHA256(key) == grant.HostKey
		keys = append(keys, HostKeyLine(key))
	}
	if !matched {
		return SSHGrant{}, errors.New("no pinned host key has the fingerprint host_key names")
	}
	slices.Sort(keys)
	grant.HostKeys = slices.Compact(keys)
	return grant, nil
}

// ParseHostKeyLine reads one pinned host key, "ssh-ed25519 AAAA…" with nothing else on the line.
// A certificate is not a host key a pin can name.
func ParseHostKeyLine(line string) (ssh.PublicKey, error) {
	key, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || comment != "" || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("a pinned host key is not one plain public key")
	}
	if _, ok := key.(*ssh.Certificate); ok {
		return nil, errors.New("a pinned host key is a certificate")
	}
	return key, nil
}

// HostKeyLine is a host key in the form a grant pins it: type, a space and base64, no comment.
func HostKeyLine(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// SSHDigest identifies the approved box.ssh grants; "" for none. A capture carries it so a
// supervisor sees a change that alters only the SSH access, which the policy fingerprint does not
// cover.
func SSHDigest(grants []SSHGrant) string {
	canonical, err := CanonicalSSH(grants)
	if err != nil || len(canonical) == 0 {
		return ""
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// pendingSSH is pending when box.ssh is not exactly what was approved, a narrowing included. Only
// the request half is compared, so a launch never needs to read a server's keys; an entry a person
// left unpinned is absent from the approval and so stays pending.
func (a Admission) pendingSSH(approval *Approval) *PendingApproval {
	if mode, err := a.resolveMode(approval); err == nil && mode == egress.None {
		return nil // an offline box reaches no SSH server
	}
	requested := make([]SSHGrant, 0, len(a.SSH))
	for _, host := range a.SSH {
		requested = append(requested, SSHRequest(host))
	}
	var approved []SSHGrant
	if approval != nil {
		for _, grant := range approval.SSH {
			approved = append(approved, grant.Request())
		}
	}
	if sameSSHRequests(requested, approved) {
		return nil
	}
	if approval == nil {
		return &PendingApproval{Reason: "the SSH servers are not approved yet", Cause: "SSH servers are not approved yet."}
	}
	return &PendingApproval{Reason: "the SSH servers changed since your last approval",
		Cause: "SSH servers changed since your last approval."}
}

// sameSSHRequests is set equality over request halves; Parse refuses a host:port twice.
func sameSSHRequests(a, b []SSHGrant) bool {
	if len(a) != len(b) {
		return false
	}
	for _, request := range a {
		if !slices.ContainsFunc(b, func(other SSHGrant) bool { return equalJSON(request, other) }) {
			return false
		}
	}
	return true
}

// pendingUse is what an online launch compares beside the network request: the secrets' lines,
// then the SSH hosts.
func (a Admission) pendingUse(approval *Approval) (*PendingApproval, error) {
	if pending, err := a.pendingSecrets(approval); pending != nil || err != nil {
		return pending, err
	}
	return a.pendingSSH(approval), nil
}
