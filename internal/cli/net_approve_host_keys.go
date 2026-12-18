package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
)

// approveHostKeysJSON is coop approve --digest <digest> --host-keys: the host keys of each box.ssh
// server the review reads after the yes, read now because the digest names the review the person said
// yes to, with a digest of their own that --yes takes back with --host-keys-digest.
type approveHostKeysJSON struct {
	Version int                       `json:"version"`
	Project string                    `json:"project"`
	Review  string                    `json:"review"` // the digest of the review these keys follow
	Hosts   []approveHostKeysHostJSON `json:"hosts"`
	// KnownHostsProblem is why ~/.ssh/known_hosts could not be read. No server was contacted then, and
	// no host key can be trusted.
	KnownHostsProblem string `json:"known_hosts_problem,omitempty"`
	Digest            string `json:"digest"`
}

type approveHostKeysHostJSON struct {
	Host string               `json:"host"`
	Port int                  `json:"port"`
	Keys []approveHostKeyJSON `json:"keys"`
	// Problem is why none of its keys can be trusted: the server could not be read, or it offered no
	// key with host_key's fingerprint.
	Problem string `json:"problem,omitempty"`
}

type approveHostKeyJSON struct {
	Type        string `json:"type"` // as a terminal names it, such as ED25519
	Fingerprint string `json:"fingerprint"`
	// Known is how the key compares with ~/.ssh/known_hosts: match, new, different (trusted only by
	// --trust-changed-key), other_type or revoked (never trusted).
	Known string `json:"known"`
	// Via is the address known_hosts knows the server by, when it is not the host name.
	Via string `json:"via,omitempty"`
	// KnownFingerprint and KnownLine are the key known_hosts holds instead, for different.
	KnownFingerprint string `json:"known_fingerprint,omitempty"`
	KnownLine        int    `json:"known_line,omitempty"`
}

// approveHostKeysDigestVersion names the host keys digest's input. Change it whenever that input changes.
const approveHostKeysDigestVersion = "coop-approve-host-keys-v1"

// approveHostKeysDigest is the SHA-256 of the review's digest and each server's keys with how they
// compare with known_hosts: what a trust answer pins. The problems' words are left out, since a second
// read can word the same failure differently; a server that offers keys after one did not still
// changes the digest.
func approveHostKeysDigest(doc approveHostKeysJSON) string {
	type key struct {
		Fingerprint string `json:"fingerprint"`
		Known       string `json:"known"`
	}
	type host struct {
		Address string `json:"address"`
		Keys    []key  `json:"keys"`
	}
	hosts := []host{}
	for _, h := range doc.Hosts {
		read := host{Address: fmt.Sprintf("%s:%d", h.Host, h.Port), Keys: []key{}}
		for _, k := range h.Keys {
			read.Keys = append(read.Keys, key{k.Fingerprint, k.Known})
		}
		hosts = append(hosts, read)
	}
	data, err := json.Marshal(struct {
		Review string `json:"review"`
		Hosts  []host `json:"hosts"`
	}{doc.Review, hosts})
	if err != nil {
		panic(err) // plain strings and slices: encoding them cannot fail
	}
	sum := sha256.Sum256(append([]byte(approveHostKeysDigestVersion+"\x00"), data...))
	return hex.EncodeToString(sum[:])
}

func knownStateName(state sshagent.KnownState) string {
	switch state {
	case sshagent.KnownMatch:
		return "match"
	case sshagent.KnownFirstUse:
		return "new"
	case sshagent.KnownDifferent:
		return "different"
	case sshagent.KnownOtherType:
		return "other_type"
	}
	return "revoked"
}

// The host key reads and the known_hosts file coop approve uses; tests replace them.
var (
	sshScanHostKeys = sshagent.ScanHostKeys
	sshKnownHosts   = userKnownHosts
	sshLookupHost   = net.DefaultResolver.LookupHost
)

// sshReadEntries is the box.ssh hosts whose server keys the review reads after the yes, from the
// review document: the servers the person saw.
func sshReadEntries(doc approveReviewJSON) []box.SSHPlanEntry {
	var entries []box.SSHPlanEntry
	for _, host := range doc.SSHAfterYes {
		if host.ReadHostKeys {
			entries = append(entries, box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: host.Host, Port: host.Port,
				User: host.User, Key: host.Key, HostKey: host.HostKey}})
		}
	}
	return entries
}

// approveHostKeysDocument reads the host keys of the review's servers. Only call it once the review's
// digest matched the one the person said yes to.
func approveHostKeysDocument(ctx context.Context, review approveReviewJSON) (approveHostKeysJSON, []sshHostKeys, error) {
	entries := sshReadEntries(review)
	reader := &sshApproval{scan: sshScanHostKeys, known: sshKnownHosts, lookup: sshLookupHost}
	hosts, knownErr, err := reader.readHostKeys(ctx, entries)
	if err != nil {
		return approveHostKeysJSON{}, nil, err
	}
	doc := approveHostKeysJSON{Version: approveDocumentVersion, Project: review.Project, Review: review.Digest, Hosts: []approveHostKeysHostJSON{}}
	if knownErr != nil {
		doc.KnownHostsProblem = fmt.Sprintf("co:op could not read your %s, so no host key can be trusted: %s",
			knownHostsShown, ui.SafeInline(knownErr.Error()))
		for _, entry := range entries {
			doc.Hosts = append(doc.Hosts, approveHostKeysHostJSON{Host: entry.Request.Host, Port: entry.Request.Port, Keys: []approveHostKeyJSON{}})
		}
	}
	for _, host := range hosts {
		read := approveHostKeysHostJSON{Host: host.entry.Request.Host, Port: host.entry.Request.Port, Keys: []approveHostKeyJSON{}, Problem: host.problem}
		for _, k := range host.offered {
			key := approveHostKeyJSON{Type: sshagent.KeyTypeName(k.key.Type()), Fingerprint: ssh.FingerprintSHA256(k.key),
				Known: knownStateName(k.known.State), Via: k.known.Via}
			if k.known.State == sshagent.KnownDifferent {
				key.KnownFingerprint, key.KnownLine = k.known.Want, k.known.Line
			}
			read.Keys = append(read.Keys, key)
		}
		doc.Hosts = append(doc.Hosts, read)
	}
	doc.Digest = approveHostKeysDigest(doc)
	return doc, hosts, nil
}

// approveHostKeys is coop approve --digest <digest> --host-keys: once the review still has the digest
// the person said yes to, it reads its servers' host keys and prints them. It saves nothing.
func (a *app) approveHostKeys(ctx context.Context, repo string, caseExposure bool, digest string) (int, error) {
	shown, _, err := a.approvePreview(ctx, repo, caseExposure)
	if err != nil {
		return 1, err
	}
	if err := approveAnswerable(shown, digest, caseExposure); err != nil {
		return 1, err
	}
	if len(sshReadEntries(shown)) == 0 {
		return 1, ui.CommandFailed("This review reads no host keys", "",
			[2]string{"Approve it:", approveCommand(caseExposure) + " --digest " + digest + " --yes"})
	}
	doc, _, err := approveHostKeysDocument(ctx, shown)
	if err != nil {
		return 1, err
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 1, err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return 0, err
}

// approveSSHFlags is --yes's answers to the box.ssh questions after the yes.
type approveSSHFlags struct {
	hostKeysDigest string   // --host-keys-digest: the host keys the answers are about
	trust          bool     // --trust-host-keys
	trustChanged   []string // --trust-changed-key, as host:port
	useAgentKey    []string // --use-agent-key, as host:port
}

// approveSSHAnswers checks the answers against the review the person saw, before any server is
// contacted: host keys come with a review that reads them, and each host named was asked about.
func approveSSHAnswers(doc approveReviewJSON, flags approveSSHFlags, digest string, caseExposure bool) (sshAnswers, error) {
	command := approveCommand(caseExposure)
	reads := len(sshReadEntries(doc)) != 0
	switch {
	case reads && flags.hostKeysDigest == "":
		return sshAnswers{}, ui.CommandFailed("This review reads box.ssh host keys after the yes, so nothing was approved", "",
			[2]string{"Read them:", command + " --digest " + digest + " --host-keys"})
	case !reads && flags.hostKeysDigest != "":
		return sshAnswers{}, ui.CommandFailed("This review reads no host keys, so nothing was approved", "",
			[2]string{"See the review:", command + " --json"})
	}
	for _, address := range flags.useAgentKey {
		if !slices.ContainsFunc(doc.SSHAfterYes, func(h approveSSHAfterYesJSON) bool {
			return h.AgentKey != "" && fmt.Sprintf("%s:%d", h.Host, h.Port) == address
		}) {
			return sshAnswers{}, ui.CommandFailed(fmt.Sprintf("The review offers no other client key for SSH to %s, so nothing was approved", ui.SafeInline(address)), "",
				[2]string{"See the review:", command + " --json"})
		}
	}
	answers := sshAnswers{useAgentKey: map[string]bool{}, trust: flags.trust, trustChanged: map[string]bool{}}
	for _, address := range flags.useAgentKey {
		answers.useAgentKey[address] = true
	}
	for _, address := range flags.trustChanged {
		answers.trustChanged[address] = true
	}
	return answers, nil
}

// approveReadHostKeysAgain reads the review's host keys again for --yes and refuses unless they still
// have the digest the person answered, and each --trust-changed-key names a server whose key differs.
// A terminal asks about a changed key only after a yes to the keys that match or are new, so without
// --trust-host-keys a changed key is trusted only when no such key was offered.
func approveReadHostKeysAgain(ctx context.Context, shown approveReviewJSON, flags approveSSHFlags, digest string, caseExposure bool) ([]sshHostKeys, error) {
	keys, hosts, err := approveHostKeysDocument(ctx, shown)
	if err != nil {
		return nil, err
	}
	command := approveCommand(caseExposure)
	if keys.Digest != flags.hostKeysDigest {
		return nil, ui.CommandFailed("The host keys differ from the ones shown, so nothing was approved", "",
			[2]string{"Read them again:", command + " --digest " + digest + " --host-keys"})
	}
	general := slices.ContainsFunc(keys.Hosts, func(h approveHostKeysHostJSON) bool {
		return slices.ContainsFunc(h.Keys, func(k approveHostKeyJSON) bool { return k.Known == "match" || k.Known == "new" })
	})
	if general && !flags.trust && len(flags.trustChanged) != 0 {
		return nil, ui.CommandFailed("A changed host key is trusted only with --trust-host-keys, so nothing was approved",
			"Some keys match your "+knownHostsShown+" or are new to it, and a terminal asks about a changed key only after a yes to those.",
			[2]string{"Read them again:", command + " --digest " + digest + " --host-keys"})
	}
	for _, address := range flags.trustChanged {
		if !slices.ContainsFunc(keys.Hosts, func(h approveHostKeysHostJSON) bool {
			return fmt.Sprintf("%s:%d", h.Host, h.Port) == address &&
				slices.ContainsFunc(h.Keys, func(k approveHostKeyJSON) bool { return k.Known == "different" })
		}) {
			return nil, ui.CommandFailed(fmt.Sprintf("No host key of %s differs from your %s, so nothing was approved", ui.SafeInline(address), knownHostsShown), "",
				[2]string{"Read them again:", command + " --digest " + digest + " --host-keys"})
		}
	}
	return hosts, nil
}

func approveCommand(caseExposure bool) string {
	if caseExposure {
		return "coop approve --case-exposure"
	}
	return "coop approve"
}
