package box

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
)

// sshAgentKeys lists the person's agent keys for the one-key rule. Tests replace it.
var sshAgentKeys = sshagent.AgentKeys

// SSHPlan is what `coop approve` resolved for box.ssh before anything is contacted: per requested
// host the client key it would use and the host keys the approval already pins, plus the approved
// hosts the file no longer lists.
type SSHPlan struct {
	Entries []SSHPlanEntry
	Removed []networkstate.SSHGrant
}

// SSHPlanEntry is one requested box.ssh host.
type SSHPlanEntry struct {
	Request networkstate.SSHGrant // the request half
	// Changed is a host that is new or asks for something else than its approval.
	Changed bool
	// Key is the client key it uses: key: as written, the approved key, or the agent's one key.
	// Held is the agent holding it now; Type and Comment are known only then.
	Key  sshagent.AgentKey
	Held bool
	// KeyProblem says why no client key could be chosen; the host stays pending.
	KeyProblem string
	// KeyNote says the approved key is gone and no single key can replace it; the approval keeps it.
	KeyNote string
	// Repick is the agent's one key, offered in place of an approved key the agent no longer holds.
	Repick *sshagent.AgentKey
	// Pinned is the host keys the approval already pins for this host and port, narrowed to
	// host_key: when it is set; empty when the server's keys must be read.
	Pinned []string
}

// Label is the host as the one-key messages name it: the name, with the port when it is not 22.
func (e SSHPlanEntry) Label() string {
	if e.Request.Port == project.DefaultSSHPort {
		return e.Request.Host
	}
	return e.Request.Address()
}

// NeedsHostKeys is a host whose server keys `coop approve` reads after the person says yes.
func (e SSHPlanEntry) NeedsHostKeys() bool { return e.KeyProblem == "" && len(e.Pinned) == 0 }

// Grant is the entry approved with this client key and these host keys.
func (e SSHPlanEntry) Grant(useKey string, hostKeys []string) networkstate.SSHGrant {
	grant := e.Request
	grant.UseKey, grant.HostKeys = useKey, slices.Clone(hostKeys)
	return grant
}

// Settled is the plan's grants that need no new decision: a chosen client key and pinned host keys.
func (p SSHPlan) Settled() []networkstate.SSHGrant {
	var out []networkstate.SSHGrant
	for _, entry := range p.Entries {
		if entry.KeyProblem == "" && len(entry.Pinned) != 0 {
			out = append(out, entry.Grant(entry.Key.Fingerprint, entry.Pinned))
		}
	}
	return out
}

// Repicks reports an approved key the agent no longer holds that one key can replace: a question
// for `coop approve` even when the file is unchanged.
func (p SSHPlan) Repicks() bool {
	return slices.ContainsFunc(p.Entries, func(e SSHPlanEntry) bool { return e.Repick != nil })
}

// planSSH resolves box.ssh against the approval it starts from and the agent's keys. It contacts
// no server: the project file, which the box can edit, chose them, so reading their keys waits for
// the person's yes. agentErr is why the agent could not be listed, nil when it was.
func planSSH(requested []project.SSHHost, prior *networkstate.Approval, keys []sshagent.AgentKey, agentErr error) SSHPlan {
	var approved []networkstate.SSHGrant
	if prior != nil {
		approved = prior.SSH
	}
	var plan SSHPlan
	for _, host := range requested {
		request := networkstate.SSHRequest(host)
		entry := SSHPlanEntry{Request: request, Changed: true}
		var was *networkstate.SSHGrant
		if i := slices.IndexFunc(approved, func(g networkstate.SSHGrant) bool { return g.Host == request.Host && g.Port == request.Port }); i >= 0 {
			was = &approved[i]
			entry.Changed = !sameJSON(was.Request(), request)
		}
		held := func(fingerprint string) (sshagent.AgentKey, bool) {
			i := slices.IndexFunc(keys, func(k sshagent.AgentKey) bool { return k.Fingerprint == fingerprint })
			if i < 0 {
				return sshagent.AgentKey{Fingerprint: fingerprint}, false
			}
			return keys[i], true
		}
		switch {
		case request.Key != "":
			entry.Key, entry.Held = held(request.Key)
		case was != nil:
			// Adding keys to the agent later never widens anything: the approved key stays the key.
			entry.Key, entry.Held = held(was.UseKey)
			if !entry.Held && agentErr == nil && len(keys) == 1 {
				entry.Repick = &keys[0]
			} else if !entry.Held {
				entry.KeyNote = oneKeyProblem("box.ssh "+entry.Label(), keys, agentErr)
			}
		case agentErr == nil && len(keys) == 1:
			entry.Key, entry.Held = keys[0], true
		default:
			entry.KeyProblem = oneKeyProblem("box.ssh "+entry.Label(), keys, agentErr)
		}
		if was != nil {
			for _, line := range was.HostKeys {
				if request.HostKey == "" || hostKeyFingerprint(line) == request.HostKey {
					entry.Pinned = append(entry.Pinned, line)
				}
			}
		}
		plan.Entries = append(plan.Entries, entry)
	}
	for _, grant := range approved {
		if !slices.ContainsFunc(requested, func(h project.SSHHost) bool { return h.Host == grant.Host && h.Port == grant.Port }) {
			plan.Removed = append(plan.Removed, grant)
		}
	}
	return plan
}

// oneKeyProblem is why the one-key rule chose no key: the agent holds none or several, or Coop could
// not reach it. subject names the request, such as "box.ssh github.com".
func oneKeyProblem(subject string, keys []sshagent.AgentKey, agentErr error) string {
	return keyProblem(subject, "add key: to "+project.File, "Choose one with key: in "+project.File, keys, agentErr)
}

// OneRunSSHKey applies the one-key rule to a --ssh host: the agent's one key, or why there is none.
// A one-run host names no key, so choosing one means listing it under box.ssh.
func OneRunSSHKey(host string, keys []sshagent.AgentKey, agentErr error) (sshagent.AgentKey, string) {
	if agentErr == nil && len(keys) == 1 {
		return keys[0], ""
	}
	remedy := "list the host under box.ssh with key:, then run coop approve"
	return sshagent.AgentKey{}, keyProblem("--ssh "+host, remedy, "To choose one, "+remedy, keys, agentErr)
}

func keyProblem(subject, remedy, choose string, keys []sshagent.AgentKey, agentErr error) string {
	if agentErr != nil {
		return fmt.Sprintf("%s names no key, and Coop could not reach your SSH agent (%s) to choose one. Start your agent and add a key with ssh-add, or %s.",
			subject, agentErr, remedy)
	}
	if len(keys) == 0 {
		return fmt.Sprintf("%s names no key, and your SSH agent holds no keys. Add one with ssh-add, or %s.", subject, remedy)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s names no key, and your SSH agent holds %d keys. %s:", subject, len(keys), choose)
	for _, key := range keys {
		fmt.Fprintf(&b, "\n  %s  %s (%s)", key.Fingerprint, key.Comment, key.Type)
	}
	return b.String()
}

func hostKeyFingerprint(line string) string {
	key, err := networkstate.ParseHostKeyLine(line)
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

func sameJSON(a, b any) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

// projectSSHPlan lists the agent only when box.ssh names a host.
func projectSSHPlan(p *project.Project, prior *networkstate.Approval) SSHPlan {
	if len(p.Box.SSH) == 0 {
		return planSSH(nil, prior, nil, nil)
	}
	keys, err := sshAgentKeys()
	return planSSH(p.Box.SSH, prior, keys, err)
}

// SSHGrants converts approved grants to the agent proxy's.
func SSHGrants(grants []networkstate.SSHGrant) []sshagent.Grant {
	out := make([]sshagent.Grant, 0, len(grants))
	for _, g := range grants {
		out = append(out, sshagent.Grant{Host: g.Host, Port: g.Port, User: g.User, UseKey: g.UseKey,
			HostKeys: slices.Clone(g.HostKeys), Always: g.Always})
	}
	return out
}
