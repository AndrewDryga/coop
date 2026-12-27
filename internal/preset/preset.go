// Package preset loads YAML orchestration presets: a runtime recipe naming the lead
// target and a set of roles (native subagent / read-only consult / write-capable
// delegate), each with a target selection, routing hints, and optional Markdown prompt
// material. Consult/delegate roles may carry target/model fallback ladders; a native
// role has one target. A preset is distinct from a credential: credentials are
// host-stored accounts. Separate Codex processes can each select one. The cli
// applies a preset's selections and box.Run mounts the generated contracts and wrappers.
package preset

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/yamltext"
	"go.yaml.in/yaml/v3"
)

// Dir is the repo-relative home of presets: .agent/presets/<name>/preset.yaml.
const Dir = ".agent/presets"

const presetFileLimit = 1 << 20

// Role modes: how the lead reaches a role.
const (
	ModeNative   = "native"   // a provider-native subagent in the lead's session
	ModeConsult  = "consult"  // a read-only peer via coop-consult
	ModeDelegate = "delegate" // a write-capable delegate via coop-delegate
)

// Role is one named role in a preset. Consult and delegate roles may carry ordered
// fallback targets. An unpinned target inherits the run's account for that provider.
type Role struct {
	Name       string
	Mode       string // native | consult | delegate
	Targets    []agents.Target
	When       []string // routing hints injected into the lead contract
	Subagent   string   // native only, OPTIONAL: reference an existing subagent; empty ⇒ coop generates coop-<Name>
	PromptText string   // roles/<name>.md content, appended to the generated contract
	// PromptPath is the configured prompt: as written, set only once its file loaded — so
	// `coop presets <name>` can show the exact file execution appends and never a path it
	// didn't read. An empty prompt: stays empty (the role uses the generated contract alone).
	PromptPath string
}

// Preset is a loaded, validated orchestration preset.
type Preset struct {
	Name string
	Dir  string // the preset folder on the host (for docs/errors)

	// LeadTargets is the lead's fallback ladder: whole targets, in order. A rung with no
	// accounts fans out across all signed-in accounts at loop start; a pinned one runs those
	// accounts only. The ladder MAY be cross-provider — the loop rotates across agents. The
	// loop rotates the expansion (expandLadder) on rate limits; a single non-loop run uses the
	// first entry. Load always returns at least one target; a bare provider means its default
	// model across all accounts.
	LeadTargets    []agents.Target
	LeadPromptText string // lead.md content, appended after the generated block
	LeadPromptPath string // the configured lead prompt:, set only once its file loaded (see Role.PromptPath)

	Roles []Role // in the order preset.yaml declares them (see roleOrder)
}

// Lead returns the preset's primary target. Loaded presets always have one; the zero value keeps
// hand-built internal values safe to inspect without creating a second stored representation.
func (p *Preset) Lead() agents.Target {
	if p == nil || len(p.LeadTargets) == 0 {
		return agents.Target{}
	}
	return p.LeadTargets[0]
}

// leadTargets parses the lead's agent: node — a TARGET (scalar "claude:opus@work") or a target
// LADDER (sequence [claude:fable, claude:opus@work]) — into whole targets. expandLadder fans a
// target's account list out at run time against what's actually signed in. The ladder MAY be
// cross-provider
// ([claude:opus, codex:gpt-5]) — the loop rotates across agents. A bare provider remains a real
// target whose empty model/effort and accounts mean provider defaults and account fan-out.
func leadTargets(node *yaml.Node) ([]agents.Target, []string) {
	var raw []string
	switch node.Kind {
	case yaml.ScalarNode:
		raw = []string{node.Value}
	case yaml.SequenceNode:
		if len(node.Content) == 0 {
			return nil, []string{"The lead's agent list is empty.", "Name at least one target, or write a single one."}
		}
		for _, c := range node.Content {
			raw = append(raw, c.Value)
		}
	case 0: // absent
		return nil, []string{"The lead needs an agent.", fmt.Sprintf("Write agent: %s, optionally %s:<model>.", agents.Names()[0], agents.Names()[0])}
	default:
		return nil, []string{"The lead's agent must be one target or a list of targets, not a map."}
	}
	targets := make([]agents.Target, 0, len(raw))
	for _, s := range raw {
		t, perr := agents.ParseTarget(s)
		if perr != nil {
			return nil, targetDetail("The lead's agent", s, perr)
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// targetDetail turns a rejected target inside a preset into the loader's own sentences: what the
// file says, then the parser's constraint — which internal/agent already states as a sentence.
func targetDetail(what, raw string, err error) []string {
	detail := []string{fmt.Sprintf("%s %q is not a valid target.", what, raw)}
	var te *agents.TargetError
	if errors.As(err, &te) && te.Cause != "" {
		return append(detail, strings.Split(te.Cause, "\n")...)
	}
	return append(detail, err.Error())
}

// roleName limits role names to env-safe tokens: the delegate wrapper turns a role
// name into COOP_DELEGATE_<NAME>_* environment variables.
var roleName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// yaml decode targets. Model fields are pointers so an explicitly-empty value
// ("model: ") is distinguishable from an absent one and can error clearly.
type yamlPreset struct {
	Lead  yamlLead            `yaml:"lead"`
	Roles map[string]yamlRole `yaml:"roles"`
}

type yamlLead struct {
	Agent  yaml.Node `yaml:"agent"` // a TARGET or a target-LADDER, cross-provider ok
	Prompt string    `yaml:"prompt"`
}

type yamlRole struct {
	Mode string `yaml:"mode"`
	// Agent is a TARGET or, for consult/delegate, a fallback ladder. Accounts are not allowed.
	Agent      yaml.Node `yaml:"agent"`
	When       []string  `yaml:"when"`
	Prompt     string    `yaml:"prompt"`
	Subagent   string    `yaml:"subagent"`
	Commit     string    `yaml:"commit"`
	Concurrent string    `yaml:"concurrent"`
}

// roots returns the preset search roots in precedence order: the repo's
// .agent/presets/ first, then the per-user global dir when non-empty. globalDir
// == "" means repo-only.
func roots(repo, globalDir string) []string {
	rs := []string{filepath.Join(repo, filepath.FromSlash(Dir))}
	if globalDir != "" {
		rs = append(rs, globalDir)
	}
	return rs
}

// Path returns the resolved preset.yaml for name: the first search root that holds
// it (repo wins over global), else the repo path — so an absent-preset message still
// points at the conventional .agent/presets/ spot.
func Path(repo, globalDir, name string) string {
	rs := roots(repo, globalDir)
	for _, root := range rs {
		p := filepath.Join(root, name, "preset.yaml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(rs[0], name, "preset.yaml")
}

// Origin reports whether name resolves to the global root (true) rather than the
// repo (false) — the lister marks a global-sourced preset. A repo preset shadowing a
// same-named global one is "repo" (repo wins), so it goes unmarked.
func Origin(repo, globalDir, name string) (global bool) {
	repoPath := filepath.Join(roots(repo, "")[0], name, "preset.yaml")
	if _, err := os.Stat(repoPath); err == nil {
		return false
	}
	return globalDir != ""
}

// List returns the names of every preset folder across the search roots (a directory
// holding a preset.yaml), deduped with the repo winning a name collision, sorted. It
// doesn't validate them — the lister must show a broken preset so it can be fixed, not
// hide it.
func List(repo, globalDir string) []string {
	return listIn(roots(repo, globalDir))
}

// ListGlobal returns the names of the presets in the person's own folder alone.
func ListGlobal(globalDir string) []string { return listIn([]string{globalDir}) }

func listIn(searched []string) []string {
	seen := map[string]bool{}
	var names []string
	for _, root := range searched {
		dir, err := os.Open(root)
		if err != nil {
			continue
		}
		for {
			entries, readErr := dir.ReadDir(128)
			for _, e := range entries {
				if !e.IsDir() || seen[e.Name()] {
					continue // repo iterated first, so a repo name shadows the global one
				}
				if _, err := os.Stat(filepath.Join(root, e.Name(), "preset.yaml")); err == nil {
					seen[e.Name()] = true
					names = append(names, e.Name())
				}
			}
			if readErr != nil {
				break
			}
		}
		_ = dir.Close()
	}
	sort.Strings(names)
	return names
}

// ErrNotFound marks a name with no preset.yaml under any search root — a different answer from a
// preset that exists but will not load, which a caller shows the problem for instead of a typo.
var ErrNotFound = errors.New("no such preset")

// LoadError is a preset that would not load, as DATA: the file a reader must open, and the problem
// as complete sentences — the first says what is wrong, a following one says how to fix it. The
// surface that owns the terminal prints them under its own headline (internal/preset renders
// nothing itself); Error() flattens the same facts onto one line for a log.
type LoadError struct {
	Name     string
	Path     string   // the preset.yaml this is about
	Detail   []string // sentences, first one first
	NotFound bool     // no such preset, rather than a broken one
}

func (e *LoadError) Error() string {
	return "preset " + e.Name + ": " + strings.Join(e.Detail, " ")
}

func (e *LoadError) Is(target error) bool { return target == ErrNotFound && e.NotFound }

// NameRule is the rule ValidName enforces, as the sentence a refusal shows.
const NameRule = "A preset name uses lowercase letters, digits, '.', '_' and '-', and must start with a letter or digit."

// ValidName reports whether name follows NameRule. A preset runs as `coop <name>`, so its name is
// a word a shell passes through unquoted and the who-runs slot never reads as a target (':', '/',
// '@') or an option. It is also a folder a box can create, so a control character never passes.
// The CLI also refuses Coop's command and agent names, which dispatch tries before any preset.
func ValidName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// Load reads and validates a named preset's preset.yaml — the repo's .agent/presets/
// first, then the global dir (globalDir == "" = repo-only) — loading any referenced
// Markdown prompt files (they resolve relative to the folder that won, so a global
// preset's roles/*.md resolve under the global folder). Every error names the preset
// and what to fix.
func Load(repo, globalDir, name string) (*Preset, error) {
	return loadFrom(repo, globalDir, name, false)
}

// LoadGlobal reads an operator-owned recipe without consulting the current checkout.
func LoadGlobal(globalDir, name string) (*Preset, error) {
	if !filepath.IsAbs(globalDir) {
		return nil, errors.New("the global preset directory must be absolute")
	}
	return loadFrom("", globalDir, name, true)
}

func loadFrom(repo, globalDir, name string, globalOnly bool) (*Preset, error) {
	if !ValidName(name) {
		return nil, &LoadError{Name: name, NotFound: true, Detail: []string{
			fmt.Sprintf("%q is not a usable preset name.", name),
			NameRule,
			"Rename its folder to use this preset.",
		}}
	}
	source, err := openPresetSource(repo, globalDir, name, globalOnly)
	if err != nil {
		return nil, err
	}
	defer source.dir.Close()
	return loadPreset(name, source.path, source.data, source.read)
}

// read returns one file of the preset's folder, as the repository's secret policy allows.
func (s *presetSource) read(rel string) ([]byte, error) {
	if s.policy == nil {
		return safefile.ReadRegular(s.dir, filepath.FromSlash(rel), presetFileLimit)
	}
	data, err := s.policy.ReadRegular(s.dir, s.repoRelative, filepath.FromSlash(rel), presetFileLimit)
	if errors.Is(err, shadowpath.ErrProtected) {
		return nil, fmt.Errorf("%w: %s", errProtectedPresetPath,
			filepath.ToSlash(filepath.Join(s.repoRelative, filepath.FromSlash(rel))))
	}
	return data, err
}

var errProtectedPresetPath = errors.New("preset path is protected by the repository secret policy")

type presetSource struct {
	dir          *os.File
	path         string
	data         []byte
	repoRelative string
	policy       *shadowpath.Snapshot
}

func openPresetSource(repo, globalDir, name string, globalOnly bool) (*presetSource, error) {
	type candidate struct {
		base, rel, path, repoRel string
	}
	var candidates []candidate
	if !globalOnly {
		candidates = append(candidates, candidate{
			base: repo, rel: filepath.Join(filepath.FromSlash(Dir), name),
			path:    filepath.Join(repo, filepath.FromSlash(Dir), name),
			repoRel: filepath.ToSlash(filepath.Join(filepath.FromSlash(Dir), name)),
		})
	}
	if globalDir != "" {
		candidates = append(candidates, candidate{base: globalDir, rel: name, path: filepath.Join(globalDir, name)})
	}
	for _, candidate := range candidates {
		canonical, err := filepath.EvalSymlinks(candidate.base)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, brokenPresetError(name, filepath.Join(candidate.path, "preset.yaml"))
		}
		root, err := safefile.OpenRoot(canonical)
		if err != nil {
			return nil, brokenPresetError(name, filepath.Join(candidate.path, "preset.yaml"))
		}
		var dir *os.File
		var policy *shadowpath.Snapshot
		if candidate.repoRel != "" {
			dir, policy, err = shadowpath.OpenTree(root, canonical, candidate.rel)
		} else {
			dir, err = safefile.OpenDir(root, candidate.rel)
		}
		_ = root.Close()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if detail := unreadablePolicyDetail(err); detail != nil {
				return nil, &LoadError{Name: name, Path: filepath.Join(candidate.path, "preset.yaml"), Detail: detail}
			}
			return nil, brokenPresetError(name, filepath.Join(candidate.path, "preset.yaml"))
		}
		if candidate.repoRel != "" {
			if full := candidate.repoRel + "/preset.yaml"; policy.Shadowed(full) {
				_ = dir.Close()
				return nil, protectedPresetError(name, filepath.Join(candidate.path, "preset.yaml"), full)
			}
		}
		data, err := safefile.ReadRegular(dir, "preset.yaml", presetFileLimit)
		if err != nil {
			_ = dir.Close()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, brokenPresetError(name, filepath.Join(candidate.path, "preset.yaml"))
		}
		return &presetSource{dir: dir, path: candidate.path, data: data,
			repoRelative: candidate.repoRel, policy: policy}, nil
	}
	if globalOnly {
		return nil, &LoadError{Name: name, Path: filepath.Join(globalDir, name, "preset.yaml"), NotFound: true, Detail: []string{"No preset with this name exists in the global preset directory."}}
	}
	return nil, &LoadError{Name: name, Path: filepath.Join(repo, filepath.FromSlash(Dir), name, "preset.yaml"), NotFound: true, Detail: []string{
		fmt.Sprintf("No preset %q exists.", name),
		fmt.Sprintf("co:op looked under %s.", strings.Join(roots(repo, globalDir), " and ")),
	}}
}

func brokenPresetError(name, path string) error {
	return &LoadError{Name: name, Path: path, Detail: []string{
		"co:op could not safely read this preset.",
		"Use regular files no larger than 1 MiB inside the preset folder.",
	}}
}

// unreadablePolicyDetail names the .coopignore on the way to a preset file that coop cannot read,
// and how to fix it, so the refusal does not blame the preset; nil for any other error.
func unreadablePolicyDetail(err error) []string {
	var unreadable shadowpath.UnreadableCoopignore
	if !errors.As(err, &unreadable) {
		return nil
	}
	// The same sentences every command shows for it; the CLI escapes them before printing.
	return []string{
		fmt.Sprintf("co:op cannot tell what %s hides, because it %s.", unreadable.File, unreadable.Reason),
		fmt.Sprintf("Remove %s if you did not create it; otherwise make it a readable regular file of at most 1 MiB.", unreadable.File),
	}
}

func protectedPresetError(name, path, rel string) error {
	return &LoadError{Name: name, Path: path, Detail: []string{
		fmt.Sprintf("Repository path %q is hidden by co:op's secret policy and cannot be used as model prompt material.", rel),
		"Move public prompt text to an ordinary Markdown file, or correct the matching .coopignore rule.",
	}}
}

// loadPreset is the one parser: Load reads prompts from the preset folder, Scaffold from the files
// it has rendered but not yet written.
func loadPreset(name, dir string, data []byte, readFile func(string) ([]byte, error)) (*Preset, error) {
	bad := func(detail ...string) (*Preset, error) {
		return nil, &LoadError{Name: name, Path: filepath.Join(dir, "preset.yaml"), Detail: detail}
	}
	var y yamlPreset
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&y); err != nil && !errors.Is(err, io.EOF) { // EOF = an empty or all-comments file
		var problems *yaml.TypeError
		if errors.As(yamltext.Plain(err), &problems) {
			return bad(append([]string{"co:op could not read this file as YAML."}, problems.Errors...)...)
		}
		return bad("co:op could not read this file as YAML.", strings.TrimSpace(err.Error()))
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return bad("This file holds more than one YAML document.", "Keep one document: remove the second --- and what follows it.")
	}

	p := &Preset{Name: name, Dir: dir}

	// Lead. agent: is a TARGET or a target ladder; its model+account stay on the target.
	targets, detail := leadTargets(&y.Lead.Agent)
	if detail != nil {
		return bad(detail...)
	}
	p.LeadTargets = targets
	text, detail := promptText(y.Lead.Prompt, readFile)
	if detail != nil {
		return bad(detail...)
	}
	p.LeadPromptText = text
	p.LeadPromptPath = y.Lead.Prompt

	// Roles in the order the file declares them — deterministic, and the order its author chose.
	for _, n := range roleOrder(data, y.Roles) {
		r, detail := loadRole(n, y.Roles[n], readFile)
		if detail != nil {
			return bad(detail...)
		}
		p.Roles = append(p.Roles, r)
	}
	leads := make([]string, 0, len(p.LeadTargets))
	for _, target := range p.LeadTargets {
		leads = append(leads, target.Provider)
	}
	for _, target := range p.LeadTargets {
		if err := p.CheckAccount(target); err != nil {
			return bad(err.Error(), "Use an unpinned native helper to inherit the lead's account, or choose consult or delegate.")
		}
	}
	if err := p.CheckLeads(leads...); err != nil {
		return nil, err
	}
	return p, nil
}

// CheckAccount keeps native helpers on every possible lead's login.
func (p *Preset) CheckAccount(lead agents.Target) error {
	for _, r := range p.Roles {
		t := r.Primary()
		if r.Mode == ModeNative && t.Account() != "" && (t.Provider != lead.Provider || !slices.Equal(t.Accounts, lead.Accounts)) {
			return fmt.Errorf("native helper %s must share the lead's account", r.Name)
		}
	}
	return nil
}

// RoleAccounts lists only the accounts needed by separate clients. An
// unpinned helper inherits the lead or, for another provider, the default.
// Put that account first so a pinned sibling cannot change its selection.
func (p *Preset) RoleAccounts(provider, fallback string, lead agents.Target) []string {
	if provider == lead.Provider && lead.Account() != "" {
		fallback = lead.Account()
	}
	var pins []string
	inherit := false
	for _, r := range p.Roles {
		if r.Mode == ModeNative {
			continue
		}
		for _, t := range r.Targets {
			if t.Provider != provider {
				continue
			}
			if t.Account() == "" {
				inherit = true
				continue
			}
			if !slices.Contains(pins, t.Account()) {
				pins = append(pins, t.Account())
			}
		}
	}
	if inherit {
		return append([]string{fallback}, slices.DeleteFunc(pins, func(s string) bool { return s == fallback })...)
	}
	return pins
}

func (p *Preset) HelperPins() []agents.Target {
	var pins []agents.Target
	if p != nil {
		for _, r := range p.Roles {
			for _, t := range r.Targets {
				if t.Account() != "" {
					pins = append(pins, t)
				}
			}
		}
	}
	return pins
}

// CheckLeads refuses a preset that a lead in leads could not run as written. A native role runs
// inside the lead's own session, so only a lead of that role's provider can host it; under any
// other lead the role would have to become something else, and a role's mode and write authority
// never change behind its preset's back. The error names the role, the lead and the way out.
func (p *Preset) CheckLeads(leads ...string) error {
	for _, r := range p.Roles {
		for _, lead := range leads {
			if r.Mode != ModeNative || nativeRoleUsable(&r, lead) {
				continue
			}
			provider := r.Primary().Provider
			problem := fmt.Sprintf("%s is a native %s subagent, but %s can lead this preset too, and a %s session cannot run a %s subagent.",
				r.Name, provider, lead, lead, provider)
			if lead == "" {
				problem = fmt.Sprintf("%s is a native %s subagent, but nothing leads this box to run it in.", r.Name, provider)
			}
			return &LoadError{Name: p.Name, Path: filepath.Join(p.Dir, "preset.yaml"), Detail: []string{
				problem,
				fmt.Sprintf("Make %s mode: consult (it advises) or delegate (it edits files), or lead only with %s.", r.Name, provider),
			}}
		}
	}
	return nil
}

// roleOrder lists a preset's roles in the order its preset.yaml declares them. A person reads back
// the file they wrote — the role they put first is the one they reach for most — so the detail page
// and the lead's contract keep that order instead of alphabetising it away. A Go map cannot hold
// it, and yaml.Node.Decode would drop the strict decode's KnownFields check, so the order comes
// from a second parse of the same bytes the first one already proved well-formed; an unrecognized
// shape falls back to sorted names, because the one thing this must never be is arbitrary.
func roleOrder(data []byte, roles map[string]yamlRole) []string {
	names := make([]string, 0, len(roles))
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err == nil && len(doc.Content) == 1 {
		root := doc.Content[0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value != "roles" {
				continue
			}
			declared := root.Content[i+1].Content
			for j := 0; j+1 < len(declared); j += 2 {
				if _, ok := roles[declared[j].Value]; ok {
					names = append(names, declared[j].Value)
				}
			}
		}
	}
	if len(names) != len(roles) {
		names = names[:0]
		for n := range roles {
			names = append(names, n)
		}
		sort.Strings(names)
	}
	return names
}

func loadRole(name string, y yamlRole, readFile func(string) ([]byte, error)) (Role, []string) {
	r := Role{Name: name, When: y.When}
	role := fmt.Sprintf("Role %q", name)
	bad := func(detail ...string) (Role, []string) { return r, detail }
	if !roleName.MatchString(name) {
		return bad(fmt.Sprintf("Role name %q is not usable.", name),
			"Use lowercase letters, digits, and dashes: the name becomes a coop-delegate argument and an environment variable.")
	}
	modes := "Choose native, consult, or delegate."
	switch y.Mode {
	case ModeNative, ModeConsult, ModeDelegate:
		r.Mode = y.Mode
	case "":
		return bad(role+" needs a mode.", modes)
	default:
		return bad(fmt.Sprintf("%s has an unknown mode %q.", role, y.Mode), modes)
	}
	var rawTargets []string
	switch y.Agent.Kind {
	case yaml.ScalarNode:
		rawTargets = []string{y.Agent.Value}
	case 0:
		return bad(role+" needs an agent.", fmt.Sprintf("Write agent: %s, optionally %s:<model>.", agents.Names()[0], agents.Names()[0]))
	case yaml.SequenceNode:
		if len(y.Agent.Content) == 0 {
			return bad(role+" has an empty agent list.", "Name at least one target, or write a single one.")
		}
		if r.Mode == ModeNative {
			return bad(role+" is native, so it takes one agent.",
				"Native subagents have no fallback; use mode: consult or delegate for a ladder.")
		}
		for i, node := range y.Agent.Content {
			if node.Kind != yaml.ScalarNode {
				return bad(fmt.Sprintf("%s agent[%d] must be a target, not a map or list.", role, i))
			}
			rawTargets = append(rawTargets, node.Value)
		}
	default:
		return bad(role + " agent must be one target or a list of targets, not a map.")
	}
	for _, raw := range rawTargets {
		t, terr := agents.ParseTarget(raw)
		if terr != nil {
			return bad(targetDetail(role+" agent", raw, terr)...)
		}
		if t.Fast && r.Mode != ModeNative {
			return bad(role+" cannot select fast mode.", "Remove +fast from the helper target.")
		}
		if len(t.Accounts) > 0 {
			if t.Provider != agents.ServerProvider || len(t.Accounts) != 1 {
				return bad(fmt.Sprintf("%s pins the account %q.", role, "@"+strings.Join(t.Accounts, ",")),
					"Use the default account or choose a single Codex account for each target.")
			}
			if agents.ServerName(t.Account()) != "" && (t.Model == "" || t.Fast) {
				return bad(role+" needs a server model without fast mode.", "Choose a model listed for the server.")
			}
		}
		r.Targets = append(r.Targets, t)
	}
	// Mode-specific shape.
	switch r.Mode {
	case ModeNative:
		ag, _ := agents.Get(r.Primary().Provider)
		support := ag.NativeSubagents()
		if support.HomeDir == "" || support.Render == nil {
			return bad(fmt.Sprintf("%s is native, but %s has no in-session subagents.", role, r.Primary().Provider),
				"Use mode: consult or delegate.")
		}
		if model := r.Primary().Model; model != "" && support.NoModel {
			// Name the effort too when the format cannot carry it either, so one edit fixes the role.
			drop := ":" + model
			if effort := r.Primary().Effort; effort != "" && support.Effort == nil {
				drop += "/" + effort
			}
			return bad(fmt.Sprintf("%s is native with the model %s, but %s subagents cannot name their own model.", role, model, r.Primary().Provider),
				"Drop "+drop+" from its agent, or use mode: consult or delegate.")
		}
		if effort := r.Primary().Effort; effort != "" {
			if support.Effort == nil {
				return bad(fmt.Sprintf("%s is native with effort %s, but %s subagents cannot set their own effort.", role, effort, r.Primary().Provider),
					"Drop /"+effort+" from its agent, or use mode: consult or delegate.")
			}
			if err := support.Effort(effort); err != nil {
				return bad(fmt.Sprintf("%s is native, but %s.", role, err.Error()), "Change the effort, or use mode: consult or delegate.")
			}
		}
		// subagent is OPTIONAL: set = reference an adapter-native subagent; empty = coop
		// generates coop-<role> in the box from this role (model/when/prompt).
		r.Subagent = y.Subagent
	default:
		if y.Subagent != "" {
			return bad(role + " sets subagent, which only applies to mode: native.")
		}
	}
	switch r.Mode {
	case ModeDelegate:
		if y.Commit != "" && y.Commit != "never" {
			return bad(fmt.Sprintf("%s sets commit: %q.", role, y.Commit),
				`Only "never" is supported: the delegate edits, the lead commits.`)
		}
		if y.Concurrent != "" && y.Concurrent != "never" {
			return bad(fmt.Sprintf("%s sets concurrent: %q.", role, y.Concurrent),
				`Only "never" is supported: delegate runs are serialized.`)
		}
	default:
		if y.Commit != "" || y.Concurrent != "" {
			return bad(role + " sets commit or concurrent, which only apply to mode: delegate.")
		}
	}

	text, detail := promptText(y.Prompt, readFile)
	if detail != nil {
		return bad(detail...)
	}
	r.PromptText = text
	r.PromptPath = y.Prompt
	return r, nil
}

// promptText loads an optional Markdown prompt file (relative to the preset folder).
// A declared file that doesn't exist is an error — a silent skip would quietly drop
// the user's prompt material.
func promptText(rel string, readFile func(string) ([]byte, error)) (string, []string) {
	if rel == "" {
		return "", nil
	}
	if filepath.IsAbs(rel) || strings.Contains(rel, "..") {
		return "", []string{fmt.Sprintf("Prompt file %q must be inside the preset folder.", rel)}
	}
	data, err := readFile(filepath.FromSlash(rel))
	if err != nil {
		if errors.Is(err, errProtectedPresetPath) {
			return "", []string{
				fmt.Sprintf("Prompt file %q is hidden by co:op's secret policy and cannot be sent to a model.", rel),
				"Move public prompt text to an ordinary Markdown file, or correct the matching .coopignore rule.",
			}
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", []string{fmt.Sprintf("Prompt file %q was not found.", rel)}
		}
		if detail := unreadablePolicyDetail(err); detail != nil {
			return "", detail
		}
		return "", []string{
			fmt.Sprintf("Prompt file %q could not be read safely.", rel),
			"Use a regular file no larger than 1 MiB inside the preset folder.",
		}
	}
	return strings.TrimSpace(string(data)), nil
}

// Delegates returns the delegate roles, in preset order.
func (p *Preset) Delegates() []Role {
	var out []Role
	for _, r := range p.Roles {
		if r.Mode == ModeDelegate {
			out = append(out, r)
		}
	}
	return out
}

// ConsultRoles returns the roles the lead invokes through coop-consult, in preset order: the
// consult roles. A native role runs in the lead's session under every lead that may run the preset
// (CheckLeads), so it is never one of them.
func (p *Preset) ConsultRoles() []Role {
	var out []Role
	for _, r := range p.Roles {
		if r.Mode == ModeConsult {
			out = append(out, r)
		}
	}
	return out
}

// RunnableRoleAgents returns the distinct providers whose credentials the lead needs for consult
// and delegate roles. A native role runs on the lead's own login.
func (p *Preset) RunnableRoleAgents() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range p.Roles {
		if r.Mode != ModeConsult && r.Mode != ModeDelegate {
			continue
		}
		for _, target := range r.Targets {
			if seen[target.Provider] {
				continue
			}
			seen[target.Provider] = true
			out = append(out, target.Provider)
		}
	}
	return out
}

// Primary returns the role's first target. Loaded roles always have one; the zero value keeps
// hand-built internal values safe to inspect without a compatibility representation.
func (r Role) Primary() agents.Target {
	if len(r.Targets) == 0 {
		return agents.Target{}
	}
	return r.Targets[0]
}
