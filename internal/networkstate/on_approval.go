package networkstate

import (
	"slices"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
)

// addsOnly says the request keeps everything the approval holds and only asks for more: extra
// rules, unrestricted instead of filtered access, extra secrets, extra SSH hosts. A launch may then
// run on the approval while the request waits (OnApproval). Anything approved that the request
// dropped or changed is not an addition: a rule or host that reads differently, a secret with other
// lines or another optional mark, a Compose service whose definition changed, a narrower mode.
// Entries are compared whole, never by what they cover, so `*.example.com` in place of
// `api.example.com` is a change.
func (a Admission) addsOnly(approval *Approval) bool {
	if approval == nil {
		return false
	}
	// A one-off --egress open or offline sets the rules, the mode and the services aside
	// (pendingApproval), so only the secrets and the SSH hosts are compared under one.
	if a.InvocationMode == nil || *a.InvocationMode == egress.Filtered {
		rules, err := egress.NormalizeRules(a.Requests)
		if err != nil {
			return false
		}
		mode := approval.Posture
		switch {
		case a.InvocationMode != nil:
		case a.ProjectMode != nil:
			mode = *a.ProjectMode
		case len(rules) != 0:
			mode = egress.Filtered
		}
		if mode != approval.Posture && !(approval.Posture == egress.Filtered && mode == egress.Open) {
			return false
		}
		for _, approved := range approval.Envelope {
			if !slices.ContainsFunc(rules, func(rule egress.Rule) bool { return equalJSON(rule, approved) }) {
				return false
			}
		}
		for name, digest := range approval.Services {
			if a.Services[name] != digest {
				return false
			}
		}
	}
	return approval.KeepsSecrets(a.Secrets) && approval.KeepsSSH(a.SSH)
}

// KeepsSecrets says box.secrets still holds every approved secret with its approved lines and its
// approved optional mark. Secrets it names beyond those are not looked at.
func (a *Approval) KeepsSecrets(secrets project.Secrets) bool {
	if a == nil {
		return false
	}
	requested, err := CanonicalSecrets(secrets.Requests())
	if err != nil {
		return false
	}
	for name, lines := range a.Secrets {
		got, ok := requested[name]
		if !ok || !equalJSON(got, lines) || secrets[name].Optional != slices.Contains(a.OptionalSecrets, name) {
			return false
		}
	}
	return true
}

// CoversSecrets says every secret box.secrets names was approved with the same lines and the same
// optional mark. Approved secrets the file dropped are not looked at: dropping one asks for less.
func (a *Approval) CoversSecrets(secrets project.Secrets) bool {
	if a == nil {
		return false
	}
	requested, err := CanonicalSecrets(secrets.Requests())
	if err != nil {
		return false
	}
	for name, lines := range requested {
		approved, ok := a.Secrets[name]
		if !ok || !equalJSON(approved, lines) || secrets[name].Optional != slices.Contains(a.OptionalSecrets, name) {
			return false
		}
	}
	return true
}

// KeepsSSH says box.ssh still holds every approved host as it was approved. Hosts it names beyond
// those are not looked at.
func (a *Approval) KeepsSSH(hosts []project.SSHHost) bool {
	if a == nil {
		return false
	}
	for _, grant := range a.SSH {
		if !slices.ContainsFunc(hosts, func(host project.SSHHost) bool { return equalJSON(SSHRequest(host), grant.Request()) }) {
			return false
		}
	}
	return true
}

// ApprovedSecrets is the approval's box.secrets as a launch reads them.
func (a *Approval) ApprovedSecrets() project.Secrets {
	if a == nil || len(a.Secrets) == 0 {
		return nil
	}
	out := make(project.Secrets, len(a.Secrets))
	for name, lines := range a.Secrets {
		out[name] = project.Secret{Requests: slices.Clone(lines), Optional: slices.Contains(a.OptionalSecrets, name)}
	}
	return out
}

// OnApproval is the admission with the project's request replaced by what was approved: the rules,
// the services, the secrets and the SSH hosts, and no mode of the file's, so the approved one
// decides. Nothing of the pending request is left in it. The caller previews it again and must
// find nothing pending.
func (a Admission) OnApproval(approval *Approval) Admission {
	a.ProjectMode = nil
	a.Requests = slices.Clone(approval.Envelope)
	a.Services = approval.Services
	a.Secrets = approval.ApprovedSecrets()
	a.SSH = nil
	for _, grant := range approval.SSH {
		a.SSH = append(a.SSH, project.SSHHost{Host: grant.Host, Port: grant.Port, User: grant.User, Key: grant.Key, HostKey: grant.HostKey})
	}
	return a
}
