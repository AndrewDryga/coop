package box

import (
	"context"
	"errors"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
)

// ProjectSSH is box.ssh of the project at repo against its approval, for coop doctor: nothing when
// the file asks for no SSH, else the approved grants, whether the file asks for something else
// (pending), and whether launches still start, with the approved hosts, because it only asks for
// more (runs).
func ProjectSSH(cfg *config.Config, repo string) (grants []networkstate.SSHGrant, pending, runs bool, err error) {
	spec := RunSpec{Repo: repo}
	policyRepo := projectPolicyRepo(spec)
	p, err := project.Load(policyRepo)
	if err != nil || len(p.Box.SSH) == 0 {
		return nil, false, false, err
	}
	approved, matches, _, err := sshApproval(cfg, spec, p.Box.SSH, policyRepo)
	if err != nil {
		return nil, false, false, err
	}
	// Every approved host is still asked for, so the file is the approval only when it asks for no more.
	return approved, !matches || len(approved) != len(p.Box.SSH), matches, nil
}

// SSHHostApproval is one box.ssh entry of a project with what its approval holds for it.
type SSHHostApproval struct {
	project.SSHHost
	Approved bool   // as the file asks for it now
	UseKey   string // the approved client key's fingerprint
	Identity []string
	pinned   []string
}

// ProjectSSHHosts lists the entries hosts of the project at repo against its approval.
func ProjectSSHHosts(cfg *config.Config, repo string, hosts []project.SSHHost) ([]SSHHostApproval, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	spec := RunSpec{Repo: repo}
	approved, _, _, err := sshApproval(cfg, spec, hosts, projectPolicyRepo(spec))
	if err != nil {
		return nil, err
	}
	out := make([]SSHHostApproval, 0, len(hosts))
	for _, host := range hosts {
		entry := SSHHostApproval{SSHHost: host}
		for _, grant := range approved {
			if grant.Host != host.Host || grant.Port != host.Port {
				continue
			}
			entry.Approved = sameJSON(grant.Request(), networkstate.SSHRequest(host))
			entry.UseKey, entry.pinned = grant.UseKey, grant.HostKeys
			for _, line := range grant.HostKeys {
				entry.Identity = append(entry.Identity, hostKeyFingerprint(line))
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// SignIn tests an approved entry: one sign-in with the approved key to the approved server.
func (h SSHHostApproval) SignIn(ctx context.Context) error {
	switch {
	case !h.Approved:
		return errors.New("approve the server first")
	case h.User == "":
		return errors.New("the project names no user to sign in as")
	}
	var pinned []ssh.PublicKey
	for _, line := range h.pinned {
		key, err := networkstate.ParseHostKeyLine(line)
		if err != nil {
			return err
		}
		pinned = append(pinned, key)
	}
	return sshagent.SignIn(ctx, h.Host, h.Port, h.User, h.UseKey, pinned)
}
