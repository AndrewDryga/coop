package preset

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// writePreset lays down .agent/presets/<name>/preset.yaml (plus extra files) in a
// temp repo and returns the repo root.
func writePreset(t *testing.T, name, yaml string, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

const frontierYAML = `
lead:
  agent: [claude:claude-fable-5, claude:claude-opus-4-8@work]
  prompt: lead.md

roles:
  thinker:
    mode: native
    agent: claude:claude-opus-4-8
    subagent: deep-reasoner
    when: [architecture, debugging]
    prompt: roles/thinker.md

  critic:
    mode: consult
    agent: codex:gpt-5.5
    when: [plan-review, security]

  fast:
    mode: delegate
    agent: antigravity:gemini-3.5-flash
    when: [boilerplate, bulk-edits]
    commit: never
    concurrent: never
`

var frontierFiles = map[string]string{
	"lead.md":          "LEAD EXTRA",
	"roles/thinker.md": "THINKER EXTRA",
}

func TestLoadFrontier(t *testing.T) {
	repo := writePreset(t, "frontier", frontierYAML, frontierFiles)
	p, err := Load(repo, "", "frontier")
	if err != nil {
		t.Fatal(err)
	}
	if p.Lead().Provider != "claude" || p.Lead().Model != "claude-fable-5" {
		t.Errorf("lead = %s/%s", p.Lead().Provider, p.Lead().Model)
	}
	if len(p.LeadTargets) != 2 || p.LeadTargets[0].String() != "claude:claude-fable-5" || p.LeadTargets[1].String() != "claude:claude-opus-4-8@work" {
		t.Errorf("lead targets = %v", p.LeadTargets)
	}
	if p.LeadPromptText != "LEAD EXTRA" {
		t.Errorf("lead prompt = %q", p.LeadPromptText)
	}
	// Roles come back in the FILE's order — the author decides what the lead reads first, and the
	// approved `coop presets <name>` projection shows that order.
	if len(p.Roles) != 3 || p.Roles[0].Name != "thinker" || p.Roles[1].Name != "critic" || p.Roles[2].Name != "fast" {
		t.Fatalf("roles = %+v", p.Roles)
	}
	if len(p.ConsultRoles()) == 0 || len(p.Delegates()) == 0 {
		t.Error("frontier has a consult and a delegate role")
	}
	if got := p.RunnableRoleAgents(); len(got) != 2 || got[0] != "codex" || got[1] != "antigravity" {
		t.Errorf("RunnableRoleAgents = %v (native thinker must not add claude)", got)
	}
	th := p.Roles[0]
	if th.Subagent != "deep-reasoner" || th.PromptText != "THINKER EXTRA" {
		t.Errorf("thinker = %+v", th)
	}
	if d := p.Delegates(); len(d) != 1 || d[0].Name != "fast" || d[0].Primary().Provider != "antigravity" {
		t.Errorf("Delegates = %+v", d)
	}
}

// Every rejected shape gets a clear, named error.
func TestLoadValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		files   map[string]string
		wantErr string
	}{
		{"malformed yaml", "lead: [not\n  a: map", nil, "could not read this file as YAML"},
		{"missing lead agent", "roles: {}", nil, "The lead needs an agent."},
		{"empty file", "", nil, "The lead needs an agent."},
		{"comments only", "# nothing yet\n", nil, "The lead needs an agent."},
		{"second document", "lead: {agent: claude}\n---\nlead: {agent: codex}\n", nil, "more than one YAML document"},
		{"unknown lead agent", "lead: {agent: gpt4}", nil, `The lead's agent "gpt4" is not a valid target.`},
		{"unknown role agent", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: wat}}", nil, `Role "r" agent "wat" is not a valid target.`},
		{"missing mode", "lead: {agent: claude}\nroles: {r: {agent: codex}}", nil, `Role "r" needs a mode.`},
		{"bad mode", "lead: {agent: claude}\nroles: {r: {mode: boss, agent: codex}}", nil, `has an unknown mode "boss"`},
		{"missing prompt file", "lead: {agent: claude, prompt: lead.md}", nil, `Prompt file "lead.md" was not found.`},
		{"missing role prompt file", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: codex, prompt: roles/r.md}}", nil, `Prompt file "roles/r.md" was not found.`},
		{"lead model unknown", "lead: {agent: claude, model: opus}", nil, "could not read this file as YAML"},
		{"lead models unknown", "lead: {agent: claude, models: [x]}", nil, "could not read this file as YAML"},
		{"lead credentials unknown", "lead: {agent: claude, credentials: [work]}", nil, "could not read this file as YAML"},
		{"empty lead agent list", "lead: {agent: []}", nil, "agent list is empty"},
		{"empty model in lead target", "lead: {agent: \"claude:\"}", nil, `Add a model after ":"`},
		{"bad account in lead target", "lead: {agent: \"claude:opus@../x\"}", nil, "Use one name, without"},
		{"empty account after at", "lead: {agent: \"claude:opus@\"}", nil, `Add an account after "@"`},
		{"role model unknown", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: codex, model: opus}}", nil, "could not read this file as YAML"},
		{"empty role ladder", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: []}}", nil, "has an empty agent list"},
		{"native role ladder rejected", "lead: {agent: claude}\nroles: {r: {mode: native, agent: [claude:sonnet, claude:opus]}}", nil, "Native subagents have no fallback"},
		{"role ladder map entry rejected", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: [codex, {p: antigravity}]}}", nil, "agent[1] must be a target"},
		{"role agent map rejected", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: {p: codex}}}", nil, "not a map"},
		{"role account rejected", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: grok@work}}", nil, "default account"},
		{"role credentials unknown", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: codex, credentials: [work]}}", nil, "could not read this file as YAML"},
		{"native under another provider's lead", "lead: {agent: claude}\nroles: {r: {mode: native, agent: codex}}", nil,
			"r is a native codex subagent, but claude can lead this preset too, and a claude session cannot run a codex subagent. Make r mode: consult (it advises) or delegate (it edits files), or lead only with codex."},
		{"native under a fallback lead of another provider", "lead: {agent: [claude, codex]}\nroles: {r: {mode: native, agent: claude}}", nil,
			"r is a native claude subagent, but codex can lead this preset too"},
		{"native effort the format cannot carry", "lead: {agent: antigravity}\nroles: {r: {mode: native, agent: antigravity/high}}", nil,
			"antigravity subagents cannot set their own effort. Drop /high from its agent"},
		{"native model the format cannot carry", "lead: {agent: antigravity}\nroles: {r: {mode: native, agent: antigravity:gemini-3.8-flash}}", nil,
			"antigravity subagents cannot name their own model. Drop :gemini-3.8-flash from its agent"},
		{"native model and effort the format cannot carry", "lead: {agent: antigravity}\nroles: {r: {mode: native, agent: antigravity:gemini-3.8-flash/high}}", nil,
			"Drop :gemini-3.8-flash/high from its agent"},
		{"native effort the client would drop", "lead: {agent: grok}\nroles: {r: {mode: native, agent: grok:grok-4.5/minimal}}", nil,
			`a Grok subagent's effort is low, medium, high, xhigh or max, not "minimal"`},
		{"subagent on consult", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: codex, subagent: x}}", nil, "only applies to mode: native"},
		{"commit allow rejected", "lead: {agent: claude}\nroles: {r: {mode: delegate, agent: antigravity, commit: allow}}", nil, `Only "never" is supported`},
		{"concurrent group rejected", "lead: {agent: claude}\nroles: {r: {mode: delegate, agent: antigravity, concurrent: \"group:a\"}}", nil, `Only "never" is supported`},
		{"commit on consult", "lead: {agent: claude}\nroles: {r: {mode: consult, agent: codex, commit: never}}", nil, "only apply to mode: delegate"},
		{"bad role name", "lead: {agent: claude}\nroles: {Fast Role: {mode: consult, agent: codex}}", nil, "Role name"},
		{"unknown field", "lead: {agent: claude, sidekick: yes}", nil, "could not read this file as YAML"},
		{"unknown role key named plainly", "lead: {agent: claude}\nroles: {r: {mode: delegate, agent: antigravity, permissions: rw}}", nil, `line 2: unknown setting "permissions"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := writePreset(t, "p", c.yaml, c.files)
			_, err := Load(repo, "", "p")
			if err == nil {
				t.Fatalf("want error containing %q, got nil", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestLoadRoleFallbackLadder(t *testing.T) {
	repo := writePreset(t, "ladder", `
lead: {agent: claude}
roles:
  critic:
    mode: consult
    agent: [codex:gpt-5.6-sol/xhigh, grok:grok-4.5/high, antigravity]
`, nil)
	p, err := Load(repo, "", "ladder")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Roles) != 1 {
		t.Fatalf("roles = %+v, want one", p.Roles)
	}
	r := p.Roles[0]
	want := []string{"codex:gpt-5.6-sol/xhigh", "grok:grok-4.5/high", "antigravity"}
	if len(r.Targets) != len(want) {
		t.Fatalf("role targets = %v, want %v", r.Targets, want)
	}
	for i, target := range r.Targets {
		if got := target.String(); got != want[i] {
			t.Errorf("role ladder[%d] = %q, want %q", i, got, want[i])
		}
	}
	if primary := r.Primary(); primary.Provider != "codex" || primary.Model != "gpt-5.6-sol" || primary.Effort != "xhigh" {
		t.Errorf("primary target = %s, want first target", primary.String())
	}
	if got := p.RunnableRoleAgents(); !slices.Equal(got, []string{"codex", "grok", "antigravity"}) {
		t.Errorf("RunnableRoleAgents = %v, want every fallback provider", got)
	}
}

func TestLoadBareLeadKeepsTarget(t *testing.T) {
	repo := writePreset(t, "bare", "lead: {agent: claude}\n", nil)
	p, err := Load(repo, "", "bare")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.LeadTargets) != 1 || p.LeadTargets[0].String() != "claude" {
		t.Fatalf("bare lead targets = %v, want [claude]", p.LeadTargets)
	}
	if got := p.Lead(); got.Provider != "claude" || got.Model != "" || got.Effort != "" || len(got.Accounts) != 0 {
		t.Fatalf("bare primary lead = %+v, want provider defaults and account fan-out", got)
	}
}

// A lead agent: ladder MAY be cross-provider — the loop rotates across agents. The lead is the
// first rung's provider; every rung is the whole parsed target (one type, one grammar), so a
// cross-provider rung simply carries its own Provider and rotation swaps the agent on it.
func TestLoadCrossProviderLead(t *testing.T) {
	repo := writePreset(t, "x", "lead: {agent: [claude:opus, codex:gpt-5.5@work]}\n", nil)
	p, err := Load(repo, "", "x")
	if err != nil {
		t.Fatal(err)
	}
	if p.Lead().Provider != "claude" {
		t.Errorf("lead provider = %q, want claude (the first target)", p.Lead().Provider)
	}
	if len(p.LeadTargets) != 2 {
		t.Fatalf("LeadTargets = %+v, want 2 targets", p.LeadTargets)
	}
	if got := p.LeadTargets[0].String(); got != "claude:opus" {
		t.Errorf("rung 0 = %q, want claude:opus", got)
	}
	if got := p.LeadTargets[1].String(); got != "codex:gpt-5.5@work" {
		t.Errorf("rung 1 = %q, want codex:gpt-5.5@work", got)
	}
}

func TestLoadMissingPreset(t *testing.T) {
	if _, err := Load(t.TempDir(), "", "ghost"); err == nil || !errors.Is(err, ErrNotFound) ||
		!strings.Contains(err.Error(), `No preset "ghost" exists.`) {
		t.Errorf("missing preset: err = %v", err)
	}
	if _, err := Load(t.TempDir(), "", "../evil"); err == nil || !errors.Is(err, ErrNotFound) ||
		!strings.Contains(err.Error(), "is not a usable preset name") {
		t.Errorf("traversal name: err = %v", err)
	}
}

// The generated lead contract carries the routing table and the EXACT invocations,
// with Markdown appended after (never replacing) the generated text.
func TestLeadContract(t *testing.T) {
	repo := writePreset(t, "frontier", frontierYAML, frontierFiles)
	p, err := Load(repo, "", "frontier")
	if err != nil {
		t.Fatal(err)
	}
	c := LeadContract(p, "claude")
	for _, want := range []string{
		`preset "frontier" — you are the lead (claude)`,
		"the deep-reasoner subagent in your own session", // native invocation
		"coop-consult critic --fresh",                    // consult invocation — role-addressed, like every role
		"coop-delegate fast <<'EOF'",                     // delegate invocation
		"NEVER commit",                                   // delegate safety text
		"review its `git diff`",                          // lead owns review
		"Use for: architecture, debugging",
		"one-line status is not the reply",
		"poll that same session to terminal exit",
		"complete accumulated output",
		"claude-opus-4-8", "gpt-5.5", "gemini-3.5-flash",
		"THINKER EXTRA", "LEAD EXTRA",
	} {
		if !strings.Contains(c, want) {
			t.Errorf("lead contract missing %q:\n%s", want, c)
		}
	}
	// A consult role is addressed by ROLE name (the wrapper resolves its agent/model/persona
	// from COOP_CONSULT_<ROLE>_*), never by its agent.
	if strings.Contains(c, "coop-consult codex") {
		t.Errorf("consult roles are role-addressed, not agent-addressed:\n%s", c)
	}
	// Markdown appends AFTER the generated role text, never replaces it.
	if strings.Index(c, "the deep-reasoner subagent") > strings.Index(c, "THINKER EXTRA") {
		t.Error("role prompt must append after the generated role contract")
	}
	if strings.Index(c, "LEAD EXTRA") < strings.Index(c, "coop-delegate fast") {
		t.Error("lead.md must append after the generated block")
	}
}

func TestEnvKey(t *testing.T) {
	if got := EnvKey("fast-writer"); got != "FAST_WRITER" {
		t.Errorf("EnvKey = %q, want FAST_WRITER", got)
	}
}

// Scaffold writes the documented frontier template, which must LOAD as written — real
// model ids, all three role modes, and ACTIVE prompt: lines resolved by the starter
// prompt files Scaffold writes alongside preset.yaml — so a scaffolded preset lists and
// runs immediately. It never clobbers, and rejects names that could never round-trip
// (the presets command's own verbs included).
func TestScaffold(t *testing.T) {
	repo := t.TempDir()
	path, err := Scaffold(repo, "frontier")
	if err != nil {
		t.Fatal(err)
	}
	if path != Path(repo, "", "frontier") {
		t.Errorf("path = %q, want %q", path, Path(repo, "", "frontier"))
	}
	p, err := Load(repo, "", "frontier")
	if err != nil {
		t.Fatalf("the scaffolded template must load cleanly: %v", err)
	}
	if p.Lead().Provider != "claude" || p.Lead().Model != "claude-opus-5-6" {
		t.Errorf("template lead = %s/%s", p.Lead().Provider, p.Lead().Model)
	}
	wantLadder := []string{"claude:claude-opus-5-6/xhigh", "codex:gpt-6-astra/xhigh"}
	if len(p.LeadTargets) != len(wantLadder) {
		t.Fatalf("template lead targets = %v, want %v", p.LeadTargets, wantLadder)
	}
	for i, want := range wantLadder {
		if got := p.LeadTargets[i].String(); got != want {
			t.Errorf("template lead ladder[%d] = %q, want %q", i, got, want)
		}
	}
	// The template's lead falls back to another provider, so it has no native role: each role is
	// what it says under either lead.
	if len(p.Roles) != 3 || len(p.ConsultRoles()) != 2 || len(p.Delegates()) != 1 {
		t.Errorf("template should carry two consult roles and a delegate: %+v", p.Roles)
	}
	wantRoles := map[string]struct{ agent, model, effort string }{
		"thinker": {"claude", "claude-fable-5-2", "max"},
		"critic":  {"codex", "gpt-6-astra", "xhigh"},
		"fast":    {"antigravity", "gemini-4-hydrogen", ""},
	}
	for _, role := range p.Roles {
		want, ok := wantRoles[role.Name]
		if !ok {
			t.Errorf("unexpected scaffolded role %q", role.Name)
			continue
		}
		primary := role.Primary()
		if primary.Provider != want.agent || primary.Model != want.model || primary.Effort != want.effort {
			t.Errorf("template role %s target = %s:%s/%s, want %s:%s/%s",
				role.Name, primary.Provider, primary.Model, primary.Effort, want.agent, want.model, want.effort)
		}
	}
	// The active prompt: lines must resolve — every file the template references is
	// written by Scaffold, and its text is appended to the contract.
	if p.LeadPromptText == "" {
		t.Error("scaffolded lead.md should load (LeadPromptText is empty)")
	}
	for _, r := range p.Roles {
		if r.Mode == ModeDelegate && r.PromptText == "" {
			t.Errorf("scaffolded roles/%s.md should load (PromptText is empty)", r.Name)
		}
	}
	for _, rel := range []string{"roles/lead.md", "roles/fast.md"} {
		if _, err := os.Stat(filepath.Join(repo, Dir, "frontier", filepath.FromSlash(rel))); err != nil {
			t.Errorf("Scaffold should write %s: %v", rel, err)
		}
	}
	// The header names the chosen preset so its run and inspect hints are copy-pasteable.
	data, _ := os.ReadFile(path)
	for _, hint := range []string{"# Run: coop frontier", "# Inspect: coop presets frontier"} {
		if !strings.Contains(string(data), hint) {
			t.Errorf("template header should name the preset (%q):\n%s", hint, data)
		}
	}
	// Never clobbers; validates the name. Names Coop runs as something else (its commands, the
	// agents, `coop presets ls`) are the CLI's to refuse: TestCmdPresetsInitRefusesNamesThatCanNeverRun.
	if _, err := Scaffold(repo, "frontier"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("re-scaffold should refuse: %v", err)
	}
	for _, bad := range []string{"", "../evil", "-x", "Frontier", "bad name"} {
		if _, err := Scaffold(t.TempDir(), bad); err == nil || !strings.Contains(err.Error(), NameRule) {
			t.Errorf("Scaffold(%q) = %v, want the name rule", bad, err)
		}
	}
}

// A native role with no subagent generates a coop-<role> subagent from itself (model from
// the role, description from when, body from the prompt); one WITH subagent references it,
// and the generated role's prompt lives in the subagent, not the lead contract.
func TestNativeSubagentGeneration(t *testing.T) {
	gen := Role{Name: "thinker", Mode: ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "opus"}},
		When: []string{"architecture", "debugging"}, PromptText: "Think hard."}
	ref := Role{Name: "critic", Mode: ModeNative, Targets: []agents.Target{{Provider: "claude"}}, Subagent: "deep-reasoner"}

	if got := SubagentName(&gen); got != "coop-thinker" {
		t.Errorf("generated name = %q, want coop-thinker", got)
	}
	if got := SubagentName(&ref); got != "deep-reasoner" {
		t.Errorf("referenced name = %q, want deep-reasoner", got)
	}

	p := &Preset{Roles: []Role{gen, ref, {Name: "fast", Mode: ModeDelegate, Targets: []agents.Target{{Provider: "antigravity"}}}}}
	if nr := p.GeneratedNativeRoles(); len(nr) != 1 || nr[0].Name != "thinker" {
		t.Fatalf("GeneratedNativeRoles = %+v, want only the generated native role", nr)
	}

	if got := NativeDescription(&gen); got != "Use for: architecture, debugging." {
		t.Errorf("native description = %q", got)
	}
	if body := NativeBody(&Role{Name: "x", Mode: ModeNative, Targets: []agents.Target{{Provider: "claude"}}}); !strings.Contains(body, "You are the x subagent") {
		t.Errorf("empty prompt should get a default body:\n%s", body)
	}

	// The lead contract names coop-thinker (generated) and deep-reasoner (referenced), and doesn't
	// dump the generated role's prompt into the contract.
	c := LeadContract(&Preset{Name: "t", LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []Role{gen, ref}}, "claude")
	if !strings.Contains(c, "the coop-thinker subagent") || !strings.Contains(c, "the deep-reasoner subagent") {
		t.Errorf("contract invocations wrong:\n%s", c)
	}
	if strings.Contains(c, "Think hard.") {
		t.Errorf("generated role's prompt belongs in its subagent, not the lead contract:\n%s", c)
	}
}

// ConsultRoles lists the role-addressed read-only runners and ConsultBody gives each its persona: an
// explicit consult's own prompt, or none. A native role is never one of them — it runs natively
// under every lead that may run its preset, or the preset does not run.
func TestConsultWiredRoles(t *testing.T) {
	p := &Preset{Roles: []Role{
		{Name: "thinker", Mode: ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "opus"}}, PromptText: "Think hard."},
		{Name: "critic", Mode: ModeConsult, Targets: []agents.Target{{Provider: "codex"}}, PromptText: "Be ruthless."},
		{Name: "scout", Mode: ModeConsult, Targets: []agents.Target{{Provider: "codex"}}}, // two consult roles on ONE agent — distinct wirings
	}}
	cs := p.ConsultRoles()
	if len(cs) != 2 || cs[0].Name != "critic" || cs[1].Name != "scout" {
		t.Fatalf("Consults = %+v, want [critic scout]", cs)
	}
	if ConsultBody(&cs[0]) != "Be ruthless." {
		t.Errorf("an explicit consult's persona is its prompt, got %q", ConsultBody(&cs[0]))
	}
	if ConsultBody(&cs[1]) != "" {
		t.Errorf("a promptless consult has no persona (the peer answers as itself), got %q", ConsultBody(&cs[1]))
	}
	if got := p.RunnableRoleAgents(); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("RunnableRoleAgents = %v, want [codex]: a native role runs on the lead's login", got)
	}
}

// A native role runs inside the lead's own session, so a lead of another provider cannot host it.
// Such a lead is refused by name, with the way out — never run with the role silently turned into
// a read-only consult — and the contract always renders the role as the preset declares it.
func TestCheckLeadsRefusesALeadThatCannotHostANativeRole(t *testing.T) {
	p := &Preset{Name: "t", Dir: "/presets/t", Roles: []Role{{
		Name: "reviewer", Mode: ModeNative, Targets: []agents.Target{{Provider: "codex", Model: "gpt-5.6"}},
		PromptText: "Review the boundary.",
	}}}
	if err := p.CheckLeads("codex"); err != nil {
		t.Fatalf("its own provider cannot host a native role: %v", err)
	}
	err := p.CheckLeads("codex", "claude")
	var loadErr *LoadError
	if !errors.As(err, &loadErr) || loadErr.Path != filepath.Join("/presets/t", "preset.yaml") || !slices.Equal(loadErr.Detail, []string{
		"reviewer is a native codex subagent, but claude can lead this preset too, and a claude session cannot run a codex subagent.",
		"Make reviewer mode: consult (it advises) or delegate (it edits files), or lead only with codex.",
	}) {
		t.Fatalf("a lead that cannot host the role = %#v", err)
	}
	if err := p.CheckLeads(""); err == nil || !strings.Contains(err.Error(), "reviewer is a native codex subagent, but nothing leads this box to run it in.") {
		t.Fatalf("a box with no lead = %v", err)
	}
	if got := p.GeneratedNativeRoles(); len(got) != 1 || got[0].Name != "reviewer" {
		t.Fatalf("GeneratedNativeRoles = %+v, want the native role", got)
	}
	if got := p.ConsultRoles(); got != nil {
		t.Fatalf("a native role became a consult: %+v", got)
	}
	if contract := LeadContract(p, "codex"); !strings.Contains(contract, "the coop-reviewer subagent") || strings.Contains(contract, "coop-consult reviewer") {
		t.Fatalf("the contract did not render the native role as native:\n%s", contract)
	}
}

// writePresetIn lays down <root>/<name>/preset.yaml (plus extra files) under an
// arbitrary root — used to populate a global presets dir that is NOT <repo>/.agent/presets.
func writePresetIn(t *testing.T, root, name, yaml string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A minimal valid preset body, parameterized by the lead prompt so a global and a repo
// copy of the same name are distinguishable after Load.
func soloYAML(prompt string) string {
	y := "lead:\n  agent: claude\n"
	if prompt != "" {
		y += "  prompt: " + prompt + "\n"
	}
	return y
}

// Global presets: a preset loads from a second, global root; a same-named repo preset
// SHADOWS it (repo wins); List unions + dedups + sorts; Path/Origin resolve the winning
// root; a global preset's prompt files resolve under the global folder; a name in neither
// root errors and names both searched locations.
func TestGlobalPresets(t *testing.T) {
	repo := t.TempDir()
	global := t.TempDir()

	// global-only preset, with a prompt file that must resolve UNDER the global folder.
	writePresetIn(t, global, "orch", soloYAML("lead.md"), map[string]string{"lead.md": "GLOBAL LEAD"})
	// a name present in BOTH roots — repo must win.
	writePresetIn(t, global, "shared", soloYAML("lead.md"), map[string]string{"lead.md": "GLOBAL SHARED"})
	repoDir := filepath.Join(repo, ".agent", "presets")
	writePresetIn(t, repoDir, "shared", soloYAML("lead.md"), map[string]string{"lead.md": "REPO SHARED"})
	// a repo-only preset.
	writePresetIn(t, repoDir, "local", soloYAML(""), nil)

	// Load: a global-only preset loads, and its prompt file resolves under the global folder.
	p, err := Load(repo, global, "orch")
	if err != nil {
		t.Fatalf("global-only preset should load: %v", err)
	}
	if p.LeadPromptText != "GLOBAL LEAD" {
		t.Errorf("global preset prompt = %q, want the file under the global folder", p.LeadPromptText)
	}
	if p.Dir != filepath.Join(global, "orch") {
		t.Errorf("global preset Dir = %q, want it under the global root", p.Dir)
	}

	// Repo shadows a same-named global preset (repo wins wholesale).
	sh, err := Load(repo, global, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if sh.LeadPromptText != "REPO SHARED" {
		t.Errorf("shared should resolve to the REPO copy, got %q", sh.LeadPromptText)
	}

	// List: union across roots, deduped (one "shared"), sorted.
	got := List(repo, global)
	want := []string{"local", "orch", "shared"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", got, want)
	}

	// Path resolves to the winning root; Origin marks a global-sourced name only.
	if Path(repo, global, "orch") != filepath.Join(global, "orch", "preset.yaml") {
		t.Errorf("Path(orch) = %q, want the global path", Path(repo, global, "orch"))
	}
	if Path(repo, global, "shared") != filepath.Join(repoDir, "shared", "preset.yaml") {
		t.Errorf("Path(shared) = %q, want the repo path (repo wins)", Path(repo, global, "shared"))
	}
	if !Origin(repo, global, "orch") {
		t.Error("orch is global-sourced — Origin should be true")
	}
	if Origin(repo, global, "shared") {
		t.Error("shared is shadowed by the repo — Origin should be false (repo wins)")
	}
	if Origin(repo, global, "local") {
		t.Error("local is repo-only — Origin should be false")
	}

	// A name in NEITHER root errors and names both searched locations.
	_, err = Load(repo, global, "ghost")
	if err == nil {
		t.Fatal("a name in neither root should error")
	}
	for _, loc := range []string{repoDir, global} {
		if !strings.Contains(err.Error(), loc) {
			t.Errorf("missing-preset error should name %q:\n%v", loc, err)
		}
	}

	// globalDir == "" is repo-only: the global-only preset is invisible, single-repo unchanged.
	if names := List(repo, ""); strings.Join(names, ",") != "local,shared" {
		t.Errorf("repo-only List = %v, want [local shared]", names)
	}
	if _, err := Load(repo, "", "orch"); err == nil {
		t.Error("repo-only Load must not find a global preset")
	}
}

// A preset runs as `coop <name>`, so its name is a word a shell passes through unquoted and the
// who-runs slot never reads as a target or an option. It is also a folder name a box can create,
// so a control character never makes one: shown as a preset, it would reach the person's terminal.
func TestValidNameIsTheDocumentedCharacterSet(t *testing.T) {
	for name, want := range map[string]bool{
		"frontier":      true,
		"my-team":       true,
		"team_2":        true,
		"v2.review":     true,
		"9lives":        true,
		"":              false,
		".":             false,
		"..":            false,
		".hidden":       false,
		"_private":      false,
		"-flag":         false,
		"Frontier":      false,
		"bad name!":     false,
		"café-team":     false,
		"codex:fast":    false, // target syntax: the who-runs slot reads it as a model
		"team@work":     false, // target syntax: an account
		"a/b":           false,
		`a\b`:           false,
		"team\x1b[2J":   false,
		"team\x07":      false,
		"team\nfake":    false,
		"team\u0085bad": false, // a C1 control
		"team\x7f":      false,
		"team\x9b2J":    false, // a raw C1 byte, not valid UTF-8
	} {
		if got := ValidName(name); got != want {
			t.Errorf("ValidName(%q) = %t, want %t", name, got, want)
		}
	}
	// The refusal states the rule ValidName enforces: every character class it accepts is named.
	for _, part := range []string{"lowercase letters", "digits", "'.'", "'_'", "'-'", "start with a letter or digit"} {
		if !strings.Contains(NameRule, part) {
			t.Errorf("NameRule %q does not mention %s", NameRule, part)
		}
	}
}

// A box can write a preset's preset.yaml, and banners print its targets: a model name with a
// control or invisible character fails the load instead.
func TestLoadRefusesAnUnprintableModelName(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "presets", "odd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: \"claude:op\\e[2Jus\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(repo, "", "odd"); err == nil || !strings.Contains(err.Error(), "control or invisible characters") {
		t.Fatalf("Load = %v, want the model-name refusal", err)
	}
}

func TestHelperServer(t *testing.T) {
	agents.SetServerAccounts(func(account string) string {
		switch account {
		case "openrouter":
			return agents.CodexOpenRouter
		case "lab":
			return agents.CodexSelfHosted
		}
		return ""
	})
	t.Cleanup(func() { agents.SetServerAccounts(nil) })
	for _, tc := range []struct {
		lead, helper, other string
		ok                  bool
	}{
		{"claude", "openrouter:coder", "codex:mini@openrouter", true},
		{"claude", "lab:coder", "grok", true},
		{"openrouter:coder", "openrouter:mini", "grok", true},
		{"[claude, codex]", "openrouter:coder", "grok", true},
		{"codex@work", "openrouter:coder", "grok", true},
		{"claude", "openrouter:coder", "lab:coder", true},
		{"claude", "openrouter:coder", "codex", true},
		{"claude", "openrouter", "grok", false},
		{"claude", "codex:coder@work", "grok", true},
	} {
		repo := writePreset(t, "team", "lead: {agent: "+tc.lead+"}\nroles:\n  writer: {mode: delegate, agent: "+tc.helper+"}\n  reader: {mode: consult, agent: "+tc.other+"}\n", nil)
		p, err := Load(repo, "", "team")
		if (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		} else if tc.ok && !slices.Contains(p.RoleAccounts("codex", "personal", p.Lead()), p.Roles[0].Primary().Account()) {
			t.Errorf("wrong account for %+v", tc)
		}
	}
}
