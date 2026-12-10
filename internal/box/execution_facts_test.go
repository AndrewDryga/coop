package box

import (
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/preset"
)

// A box's facts name the lead as it runs (agent:model/effort@account), its stage, and each role
// with the mode coop gives it: a preset's roles, or the --peer agents as consult peers.
func TestExecutionFactsNameTheLeadAndItsRoles(t *testing.T) {
	cfg := &config.Config{}
	cfg.SetActiveProfile("codex", "work")
	cfg.SetActiveModel("codex", "gpt-6")
	cfg.SetActiveEffort("codex", "high")
	p := &preset.Preset{Roles: []preset.Role{
		{Name: "reader", Mode: "consult", Targets: []agents.Target{{Provider: "claude", Model: "fable-5.2", Effort: "xhigh"}}},
		{Name: "typist", Mode: "delegate", Targets: []agents.Target{{Provider: "codex", Model: "gpt-6-luna"}}},
	}}
	facts := executionFacts(cfg, RunSpec{Agent: "codex", Preset: p, ActivityStage: "review"}, "id")
	if facts.Agent != "codex" || facts.Target != "codex:gpt-6/high@work" || facts.Stage != "review" {
		t.Errorf("lead facts = %+v", facts)
	}
	if len(facts.Roles) != 2 || facts.Roles[0].Name != "reader" || facts.Roles[0].Mode != "consult" || facts.Roles[0].Target != "claude:fable-5.2/xhigh" ||
		facts.Roles[1].Mode != "delegate" || facts.Roles[1].Name != "typist" {
		t.Errorf("roles = %+v", facts.Roles)
	}
	facts = executionFacts(cfg, RunSpec{Agent: "codex", Peers: []agents.Target{{Provider: "claude"}}}, "id")
	if len(facts.Roles) != 1 || facts.Roles[0].Name != "claude" || facts.Roles[0].Mode != "consult" {
		t.Errorf("peer roles = %+v", facts.Roles)
	}
}
