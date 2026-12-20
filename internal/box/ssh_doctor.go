package box

import (
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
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
