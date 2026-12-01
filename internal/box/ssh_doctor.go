package box

import (
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
)

// ProjectSSH is box.ssh of the project at repo against its approval, for coop doctor: nothing when
// the file asks for no SSH, else the approved grants and whether the file asks for something else,
// which stops every launch until coop approve.
func ProjectSSH(cfg *config.Config, repo string) (grants []networkstate.SSHGrant, pending bool, err error) {
	spec := RunSpec{Repo: repo}
	policyRepo := projectPolicyRepo(spec)
	p, err := project.Load(policyRepo)
	if err != nil || len(p.Box.SSH) == 0 {
		return nil, false, err
	}
	approved, matches, _, err := sshApproval(cfg, spec, p.Box.SSH, policyRepo)
	if err != nil {
		return nil, false, err
	}
	return approved, !matches, nil
}
