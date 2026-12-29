package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/ui"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// cmdPresets is the presets view, path-grammar like credentials: bare lists every
// preset under .agent/presets/ (a broken one shows its error instead of hiding),
// `coop presets <name>` shows one — the lead and each role with its mode/model/
// credentials/routing. Presets are edited as YAML files; the one write is `coop presets init`,
// which scaffolds a new one.
func (a *app) cmdPresets(args []string) (int, error) {
	if len(args) == 2 && args[1] == "--export-job" {
		return a.exportJobPreset(args[0])
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if len(args) > 0 && args[0] == "init" {
		return a.presetsInit(repo, args[1:])
	}
	if len(args) == 1 && args[0] == "--json" {
		return 0, a.printPresetsJSON(repo)
	}
	for i, arg := range args {
		if i > 0 || strings.HasPrefix(arg, "-") { // a dash word is an option, never a preset's name
			return 2, extraArgErr(arg, "coop presets", "coop presets [init] [<preset>]", nil)
		}
	}
	if len(args) == 1 {
		if args[0] == "ls" { // rule: `ls` must lead somewhere useful, not read as a preset name
			return 2, &ui.UsageError{
				Headline: `"coop presets" already lists every preset`,
				Cause:    `Run it without "ls".`,
				Rows:     [][2]string{{"Presets:", "coop presets"}},
			}
		}
		return a.showPreset(repo, args[0])
	}
	return a.listPresets(repo)
}

// An operator exports the recipe they approved, with its prompt contents and
// concrete accounts. A receiving controller can inspect and pin the document.
func (a *app) exportJobPreset(name string) (int, error) {
	globalDir := a.cfg.GlobalPresetsDir()
	if !preset.ValidName(name) {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid preset name %q", name),
			Cause:    preset.NameRule,
			Rows:     [][2]string{{"Presets:", "coop presets"}, {"Help:", "coop help presets"}},
		}
	}
	p, err := preset.LoadGlobal(globalDir, name)
	if errors.Is(err, preset.ErrNotFound) {
		// A project preset by this name may exist; export never reads the checkout, so say that
		// rather than "no such preset".
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("No global preset named %q", name),
			Cause:    "Only global presets can be exported, from " + ui.SafeInline(tildeify(globalDir)) + ".",
			Rows: [][2]string{
				{"Presets:", "coop presets"},
				{"Help:", "coop help presets"},
			},
		}
	}
	if err != nil {
		// A preset that will not load is the shared block; any other read failure stays exit 1.
		return 1, presetLoadErr("", name, err)
	}
	targets := func(ladder []agents.Target) []string {
		var result []string
		for _, target := range ladder {
			accounts := target.Accounts
			if len(accounts) == 0 {
				accounts = []string{a.cfg.DefaultProfileOf(target.Provider)}
			}
			for _, account := range accounts {
				target.Accounts = []string{account}
				result = append(result, target.String())
			}
		}
		return result
	}
	lead := targets(p.LeadTargets)
	job := workerproto.JobPreset{Version: 1, Name: p.Name, LeadPrompt: p.LeadPromptText, Roles: []workerproto.JobPresetRole{}}
	for _, role := range p.Roles {
		if role.Subagent != "" {
			return 1, fmt.Errorf("role %s references a local subagent that cannot be frozen; use a role prompt file", role.Name)
		}
		frozen := slices.Clone(role.Targets)
		for i, t := range frozen {
			if t.Account() != "" {
				continue
			}
			for _, rung := range p.LeadTargets {
				account := a.cfg.DefaultProfileOf(t.Provider)
				if rung.Provider == t.Provider && rung.Account() != "" {
					if len(rung.Accounts) > 1 {
						return 1, fmt.Errorf("role %s inherits several lead accounts; choose one for the controller job", role.Name)
					}
					account = rung.Account()
				}
				if previous := frozen[i].Account(); previous != "" && previous != account {
					return 1, fmt.Errorf("role %s inherits different accounts across leads; choose one for the controller job", role.Name)
				}
				frozen[i].Accounts = []string{account}
			}
		}
		job.Roles = append(job.Roles, workerproto.JobPresetRole{Name: role.Name, Mode: role.Mode, Targets: targets(frozen), When: append([]string{}, role.When...), Prompt: role.PromptText})
	}
	if _, err := job.Recipe(lead, false); err != nil {
		return 1, err
	}
	document := struct {
		Targets []string              `json:"targets"`
		Preset  workerproto.JobPreset `json:"preset"`
	}{lead, job}
	if err := json.NewEncoder(os.Stdout).Encode(document); err != nil {
		return 1, err
	}
	return 0, nil
}

// listPresets compares the presets a run can name: one row each, so the reader can pick between
// them, with the lead/roles relationship said once in front (a table of targets means nothing to
// someone who has not been told what a preset is). A preset that will not load keeps its own block
// with the problem in it — it would fail every run under it, so hiding it helps nobody.
func (a *app) listPresets(repo string) (int, error) {
	globalDir := a.cfg.GlobalPresetsDir()
	names := preset.List(repo, globalDir)
	pal := ui.For(os.Stdout) // stdout view — gate color on stdout so a pipe stays clean
	if len(names) == 0 {
		fmt.Println("No presets yet.")
		fmt.Printf("\n%s\n  %s\n", pal.Bold("Create one"), pal.Cyan("coop presets init"))
		fmt.Printf("\n%s\n  %s\n", pal.Bold("Learn how presets work"), pal.Cyan("coop help presets"))
		return 0, nil
	}
	type row struct{ name, lead, roles, source string }
	var rows []row
	var broken []*preset.LoadError
	type takenPreset struct{ name, dir, why string }
	var taken []takenPreset
	for _, name := range names {
		source := "project"
		if preset.Origin(repo, globalDir, name) {
			source = "global"
		}
		p, err := preset.Load(repo, globalDir, name)
		if err != nil {
			var le *preset.LoadError
			if errors.As(err, &le) {
				broken = append(broken, le)
				continue
			}
			return -1, err
		}
		// A preset under a name Coop runs as something else is no row to pick from: offering it would
		// hand the reader a command that starts the agent or command instead.
		if why := presetNameTaken(name); why != "" {
			taken = append(taken, takenPreset{name, p.Dir, why})
			continue
		}
		// A box can name a project preset's folder and write its preset.yaml, whose model names
		// the target parser lets through as they are, so both cells are escaped; the widths below
		// count the escaped text.
		rows = append(rows, row{ui.SafeInline(name), ui.SafeInline(p.Lead().String()), presetRoleCounts(p), source})
	}
	if len(rows) > 0 {
		fmt.Println("Presets let several AI agents work together.")
		fmt.Println("One agent leads the session and can delegate tasks to others.")
		fmt.Println()
		nameW, leadW, rolesW := len("PRESET"), len("FIRST LEAD MODEL"), len("ROLES")
		for _, r := range rows {
			nameW = max(nameW, utf8.RuneCountInString(r.name))
			leadW = max(leadW, utf8.RuneCountInString(r.lead))
			rolesW = max(rolesW, utf8.RuneCountInString(r.roles))
		}
		// Pad the plain header, then bold the finished line — ANSI never counts toward a width.
		fmt.Println(pal.Bold(fmt.Sprintf("%s  %s  %s  %s",
			ui.PadRight("PRESET", nameW), ui.PadRight("FIRST LEAD MODEL", leadW), ui.PadRight("ROLES", rolesW), "SOURCE")))
		for _, r := range rows {
			fmt.Printf("%s  %s  %s  %s\n", ui.PadRight(r.name, nameW), ui.PadRight(r.lead, leadW), ui.PadRight(r.roles, rolesW), r.source)
		}
	} else {
		fmt.Println(pal.Bold("Presets"))
	}
	// A box can name a preset's folders, and the detail can quote them, so anything in them that
	// would act on the terminal is shown escaped, as presetLoadErr shows it.
	for _, le := range broken {
		fmt.Printf("\n%s\n", pal.Bold(ui.SafeInline(le.Name)))
		fmt.Printf("  %s\n\n", pal.Red("✗ Could not load this preset"))
		if le.Path != "" { // a name that cannot be a preset has no file to name
			fmt.Printf("      %s\n", ui.SafeInline(presetDisplayPath(repo, le.Path)))
		}
		for _, line := range le.Detail {
			fmt.Printf("      %s\n", ui.SafeInline(line))
		}
	}
	// A taken name is a valid folder name that loaded, so it is plain text; the folder can be global.
	for _, t := range taken {
		fmt.Printf("\n%s\n", pal.Bold(t.name))
		fmt.Printf("  %s\n\n", pal.Yellow("⚠ Rename this preset"))
		fmt.Printf("      %s\n", ui.SafeInline(presetDisplayPath(repo, t.dir)))
		fmt.Printf("      %s\n", t.why)
	}
	// The hint names a preset coop presets <name> can show: a name that cannot be a preset has no
	// more to show than its line above.
	for _, le := range broken {
		if !le.NotFound {
			fmt.Printf("\n%s\n  %s\n", pal.Bold("Show the problem"), pal.Cyan("coop presets "+ui.SafeInline(le.Name)))
			break
		}
	}
	if len(rows) > 0 {
		// The runnable example is a preset that actually loads: offering a broken one would
		// hand the reader a command that fails.
		example := rows[0].name
		fmt.Printf("\n%s\n", pal.Bold("Use a preset:"))
		w := utf8.RuneCountInString("coop presets " + example)
		fmt.Printf("  %s  %s\n", pal.Cyan(ui.PadRight("coop "+example, w)), "start the lead agent with its team")
		fmt.Printf("  %s  %s\n", pal.Cyan("coop presets "+example), "show its agents, roles, and prompts")
	}
	fmt.Printf("\n%s\n  %s\n", pal.Bold("Create a preset:"), pal.Cyan("coop presets init"))
	if len(rows) > 0 {
		fmt.Printf("\n%s\n  %s\n", pal.Bold("For more details see:"), pal.Cyan("coop help presets"))
	}
	return 0, nil
}

// presetRoleCounts says what a preset's roles DO, counted by the mode that decides it: a consult
// role advises, a delegate role edits, and a native role runs inside the lead's own session. "none"
// is a real answer here — a single-agent preset is a normal thing to have.
func presetRoleCounts(p *preset.Preset) string {
	var consult, delegate, native int
	for _, r := range p.Roles {
		switch r.Mode {
		case preset.ModeConsult:
			consult++
		case preset.ModeDelegate:
			delegate++
		case preset.ModeNative:
			native++
		}
	}
	var parts []string
	if consult > 0 {
		parts = append(parts, ui.Count(consult, "adviser"))
	}
	if delegate > 0 {
		parts = append(parts, ui.Count(delegate, "editor"))
	}
	if native > 0 {
		parts = append(parts, ui.Count(native, "in-session role"))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// presetsInit scaffolds a ready-to-edit preset from the documented frontier template
// (`coop presets init [<name>]`, name defaulting to "frontier"). The template loads
// cleanly as written, so the new preset lists and runs immediately.
func (a *app) presetsInit(repo string, args []string) (int, error) {
	for i, arg := range args {
		if i > 0 || strings.HasPrefix(arg, "-") {
			return 2, extraArgErr(arg, "coop presets init", "coop presets init [<name>]", nil)
		}
	}
	name := "frontier"
	if len(args) == 1 {
		name = args[0]
	}
	problem := preset.NameRule
	if preset.ValidName(name) {
		problem = presetNameTaken(name)
	}
	if problem != "" {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Cannot name a preset %q", name),
			Cause:    problem,
			Rows:     [][2]string{{"Example:", "coop presets init review"}, {"Help:", "coop help presets init"}},
		}
	}
	path, err := preset.Scaffold(repo, name)
	if err != nil {
		err = presetCreateErr(name, err)
		return refusalExit(err), err // an existing preset is refused input; a failed write exits 1
	}
	pal := ui.For(os.Stderr)
	ui.OK("Created preset %q", name)
	ui.Note("\nEdit the preset template: %s", presetDisplayPath(repo, path))
	ui.Note("\nTo run it, use:\n  %s", pal.Cyan("coop "+name))
	return 0, nil
}

// presetNameTaken says why a preset called name could never be used by that name, or "" when it
// can: dispatch tries Coop's own commands and then the agents before any preset, and
// `coop presets ls` answers with a pointer instead of showing one. Every name it answers for is a
// plain word, so the sentence quotes it as it is.
func presetNameTaken(name string) string {
	switch {
	case slices.Contains(topLevelCommands, name):
		return fmt.Sprintf("%q is also a co:op command, so coop %s runs that command instead.", name, name)
	case agents.Valid(name):
		return fmt.Sprintf("%q is also an agent, so coop %s starts that agent instead.", name, name)
	case name == "ls":
		return `"ls" is also a presets command word, so coop presets ls never shows this preset.`
	}
	return ""
}

// presetCreateErr refuses a create that could not publish. An existing COMPLETE preset is a
// different answer from an incomplete folder: the first one can be shown, while the second is
// somebody's half-finished work coop must never merge into or repair.
func presetCreateErr(name string, err error) error {
	var exists *preset.ExistsError
	if errors.As(err, &exists) {
		if exists.Complete {
			return &ui.UsageError{
				Headline: fmt.Sprintf("Preset %q already exists", name),
				Cause:    exists.Path,
				Rows: [][2]string{
					{"Show it:", "coop presets " + name},
					{"Help:", "coop help presets"},
				},
			}
		}
		return &ui.UsageError{
			Headline: fmt.Sprintf("Could not create preset %q", name),
			Cause:    exists.Path + " already exists but is incomplete.\nInspect that folder before creating the preset again.",
			Rows:     [][2]string{{"Help:", "coop help presets init"}},
		}
	}
	return ui.CommandFailed(fmt.Sprintf("Could not create preset %q", name), sentence(err.Error()),
		[2]string{"Help:", "coop help presets init"})
}

// showPreset prints one preset's full recipe — the path grammar's read at preset depth.
func (a *app) showPreset(repo, name string) (int, error) {
	p, err := preset.Load(repo, a.cfg.GlobalPresetsDir(), name)
	if err != nil {
		err = presetLoadErr(repo, name, err)
		return refusalExit(err), err
	}
	fmt.Print(presetDetail(p, repo, ui.For(os.Stdout)))
	return 0, nil
}

// presetLoadErr refuses a named preset: one that does not exist is rejected input pointing at the
// list (exit 2), while one that exists but will not load shows the file and the loader's own
// sentences as a run that could not start (exit 1) — calling that a typo would send its author
// hunting for the wrong mistake.
func presetLoadErr(repo, name string, err error) error {
	var le *preset.LoadError
	if !errors.As(err, &le) {
		return err
	}
	if le.NotFound {
		return &ui.UsageError{
			Headline: fmt.Sprintf("No preset named %q", name),
			Rows: [][2]string{
				{"Presets:", "coop presets"},
				{"Help:", "coop help presets"},
			},
		}
	}
	// The detail can name folders a box created, so anything in it that would act on the terminal is
	// shown escaped.
	cause := []string{ui.SafeInline(presetDisplayPath(repo, le.Path))}
	for _, line := range le.Detail {
		cause = append(cause, ui.SafeInline(line))
	}
	return ui.CommandFailed(fmt.Sprintf("Could not load preset %q", name), strings.Join(cause, "\n"),
		[2]string{"Help:", "coop help presets"})
}

// presetDisplayPath writes a preset file the way the reader can use it: relative to the project
// inside the repo, ~-shortened for a global one.
func presetDisplayPath(repo, path string) string {
	if rel, err := filepath.Rel(repo, path); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return tildeify(path)
}

// helpForPreset answers `coop help <name>` for a preset, through the same roots and
// repo-over-global precedence a run uses — files only, so it works with no container runtime.
// ok=false means no such preset FILE exists (the caller then reports an unknown command); a
// preset whose YAML is broken returns its validation error instead, because calling the name
// unknown would send its author hunting for a typo instead of the actual mistake.
func helpForPreset(name string, cfg *config.Config) (code int, ok bool) {
	if !preset.ValidName(name) {
		return 0, false
	}
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return 0, false
	}
	globalDir := cfg.GlobalPresetsDir()
	if _, err := os.Stat(preset.Path(repo, globalDir, name)); err != nil {
		return 0, false
	}
	p, err := preset.Load(repo, globalDir, name)
	if err != nil {
		err = presetLoadErr(repo, name, err)
		var usage *ui.UsageError
		if errors.As(err, &usage) {
			ui.PrintUsageError(usage)
		} else {
			ui.Error("%v", err)
		}
		return refusalExit(err), true
	}
	fmt.Print(presetDetail(p, repo, ui.For(os.Stdout)))
	return 0, true
}

// presetManualPages are this project's preset pages, appended to the complete reference in a
// terminal. A preset IS a runnable command here (`coop frontier`), so leaving it out of the manual
// would make a real command undiscoverable; it stays OUT of RenderManual because a project's
// presets are its own state, and docs/cli.md documents the tool, not this repo. A preset that no
// longer loads, or whose name Coop runs as something else, is skipped rather than reported: the
// manual answers "what can I run", and `coop presets` is where such a preset explains itself.
func presetManualPages(cfg *config.Config) string {
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return ""
	}
	globalDir := cfg.GlobalPresetsDir()
	var b strings.Builder
	for _, name := range preset.List(repo, globalDir) {
		p, err := preset.Load(repo, globalDir, name)
		if err != nil || presetNameTaken(name) != "" {
			continue
		}
		page := strings.TrimRight(presetDetail(p, repo, ui.Palette{}), "\n")
		if page == "" {
			continue
		}
		b.WriteString("\n" + manualSeparator + "\n\n" + page + "\n")
	}
	return b.String()
}

// presetDetail renders a loaded preset for a human: what it is, how to run it, the lead's
// models, one labeled block per role, and the file to edit. It is the ONE projection behind
// both `coop presets <name>` and `coop help <name>`, so the two can never drift.
//
// Every column is measured on plain text and styled afterwards, and every path is written the
// way the reader can use it — project-relative inside the repo, ~-shortened for a global preset
// (see .agent/kb/rules/no-color-in-width-fields.md, entity-blocks-with-labeled-fields.md).
func presetDetail(p *preset.Preset, repo string, pal ui.Palette) string {
	rawPath, global := presetPaths(repo, p.Dir)
	// A box can create a preset folder and write its preset.yaml, so every value printed from them
	// is escaped before it is measured or styled.
	safe := ui.SafeInline
	path := func(rel string) string { return safe(rawPath(rel)) }
	name := safe(p.Name)
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", pal.Bold(name+": "+safe(presetSummary(p))))

	fmt.Fprintf(&b, "%s\n", pal.Bold("RUN IT"))
	if why := presetNameTaken(p.Name); why != "" {
		// Under a name Coop runs as something else, the run commands would start that instead.
		fmt.Fprintf(&b, "  %s\n  Rename its folder to use this preset.\n", why)
	} else {
		fmt.Fprint(&b, presetRunRows(name, pal))
	}

	lead := "LEAD MODEL"
	if len(p.LeadTargets) > 1 { // only a ladder can fall back, so only a ladder says so
		lead = "LEAD MODELS (tried in order when one is unavailable):"
	}
	fmt.Fprintf(&b, "\n%s\n", pal.Bold(lead))
	targets := make([]string, len(p.LeadTargets))
	for i, t := range p.LeadTargets {
		targets[i] = safe(t.String())
	}
	// A long ladder wraps under its own value: the continuation lines are still the Agent field,
	// not unlabeled model rows someone has to guess the meaning of. Agent and Prompt share one
	// gutter, so their values start at the same column.
	for i, row := range wrapValues(targets, ui.TermWidth(os.Stdout)-leadFieldIndent, 1) {
		label := pal.Dim(ui.PadRight("Agent:", leadFieldIndent-3))
		if i > 0 {
			label = strings.Repeat(" ", leadFieldIndent-3)
		}
		fmt.Fprintf(&b, "  %s %s\n", label, strings.Join(row, " "))
	}
	if p.LeadPromptPath != "" {
		fmt.Fprintf(&b, "  %s %s\n", pal.Dim("Prompt:"), path(p.LeadPromptPath))
	}

	if len(p.Roles) > 0 {
		fmt.Fprintf(&b, "\n%s\n", pal.Bold("ROLES AVAILABLE TO THE LEAD"))
		// One gutter for the whole preset: Mode/Agent/When/Prompt start at the same column in
		// every block, so the labels read as a column instead of a ragged edge.
		gutter := 0
		for _, r := range p.Roles {
			if n := utf8.RuneCountInString(safe(r.Name)); n > gutter {
				gutter = n
			}
		}
		indent := strings.Repeat(" ", 2+gutter+3)
		for i, r := range p.Roles {
			if i > 0 {
				fmt.Fprintln(&b)
			}
			mode := pal.Dim("Mode:") + " " + safe(r.Mode)
			if meaning := presetModeMeaning(r.Mode); meaning != "" {
				mode += pal.Dim(" — " + meaning)
			}
			fmt.Fprintf(&b, "  %s   %s\n", pal.Bold(ui.PadRight(safe(r.Name), gutter)), mode)
			roleTargets := make([]string, len(r.Targets))
			for j, t := range r.Targets {
				roleTargets[j] = safe(t.String())
			}
			fmt.Fprintf(&b, "%s%s %s\n", indent, pal.Dim("Agent:"), strings.Join(roleTargets, ", "))
			if r.Subagent != "" {
				fmt.Fprintf(&b, "%s%s %s\n", indent, pal.Dim("Subagent:"), safe(r.Subagent))
			}
			if len(r.When) > 0 {
				fmt.Fprintf(&b, "%s%s %s\n", indent, pal.Dim("When:"), safe(presetWhen(r.When)))
			}
			if r.PromptPath != "" {
				fmt.Fprintf(&b, "%s%s %s\n", indent, pal.Dim("Prompt:"), path(r.PromptPath))
			}
		}
	}

	fmt.Fprintf(&b, "\n%s\n  %s", pal.Bold("EDIT THIS PRESET"), path("preset.yaml"))
	if global {
		b.WriteString(" " + pal.Dim("(global)"))
	}
	fmt.Fprintf(&b, "\n\nFor a guide to creating and using presets:\n  coop help presets\n")
	return b.String()
}

// presetRunRows are the commands that start the preset name (already escaped), aligned.
func presetRunRows(name string, pal ui.Palette) string {
	runs := [][2]string{
		{"coop " + name, "start an interactive session with the lead agent"},
		{"coop loop " + name, "work through tasks with this preset"},
		{"coop acp " + name, "use this preset in your editor"},
	}
	w := 0
	for _, r := range runs {
		w = max(w, utf8.RuneCountInString(r[0]))
	}
	var b strings.Builder
	for _, r := range runs {
		fmt.Fprintf(&b, "  %s  %s\n", pal.Cyan(ui.PadRight(r[0], w)), r[1])
	}
	return b.String()
}

// leadFieldIndent is the column the lead's Agent/Prompt VALUES start at — two spaces, the widest
// label ("Prompt:"), one space — so a wrapped ladder measures its width against the room it has.
const leadFieldIndent = 2 + len("Prompt:") + 1

// presetSummary says what this preset is FOR, derived from the targets it actually names —
// never from its name, which its author chose, and never a purpose nobody declared.
func presetSummary(p *preset.Preset) string {
	providers, models := map[string]bool{}, map[string]bool{}
	targets := append([]agents.Target{}, p.LeadTargets...)
	for _, r := range p.Roles {
		targets = append(targets, r.Targets...)
	}
	for _, t := range targets {
		providers[t.Provider] = true
		if t.Model != "" {
			models[t.Model] = true
		}
	}
	switch {
	case len(providers) > 1 && len(models) > 1:
		return "a preset for multiple models and providers to work together"
	case len(providers) > 1:
		return "a preset for multiple providers to work together"
	case len(models) > 1:
		return "a preset for multiple " + titleName(p.Lead().Provider) + " models"
	case len(p.Roles) > 0:
		return "a preset for " + titleName(p.Lead().Provider) + " to work with focused roles"
	default:
		return "a preset for " + titleName(p.Lead().Provider)
	}
}

// presetModeMeaning is the short human meaning printed right on a role's Mode: line — the
// editable YAML value first, then what it does. `coop help presets` carries the complete legend;
// a preset explains only the modes it uses. Delegate's meaning absorbs its two fixed invariants
// (commit: never, concurrent: never) instead of spending a row on each.
func presetModeMeaning(mode string) string {
	switch mode {
	case preset.ModeNative:
		return "runs inside the lead agent’s session"
	case preset.ModeConsult:
		return "read-only advice"
	case preset.ModeDelegate:
		return "edits files; never commits; runs one at a time"
	}
	return ""
}

// presetWhen reads a role's routing hints as a phrase: the YAML tokens with their dashes
// relaxed, joined the way a person would say them. The words stay the author's.
func presetWhen(when []string) string {
	hints := make([]string, len(when))
	for i, w := range when {
		hints[i] = strings.ReplaceAll(w, "-", " ")
	}
	if len(hints) == 2 {
		return hints[0] + " and " + hints[1]
	}
	return strings.Join(hints, ", ")
}

// presetPaths renders paths inside a preset folder the way the reader can use them: relative to
// the repo for a project preset, ~-shortened for a global one (global=true, which the caller
// labels, so an origin outside the checkout is never mistaken for a file in it).
func presetPaths(repo, dir string) (path func(rel string) string, global bool) {
	base := tildeify(dir)
	global = true
	if rel, err := filepath.Rel(repo, dir); err == nil && filepath.IsLocal(rel) {
		base, global = filepath.ToSlash(rel), false
	}
	return func(rel string) string {
		if rel == "" {
			return base
		}
		return base + "/" + filepath.ToSlash(rel)
	}, global
}
