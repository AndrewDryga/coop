package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

var secretsCommands = []string{"find", "ls", "add", "use", "rm"}

var (
	readSecretValue       = ui.ReadSecret
	secretInputIsTerminal = loginInputIsTerminal
)

// cmdSecrets manages the secrets a project's box.secrets can ask to use, and finds secrets left in
// project files: a bare `coop secrets` lists the saved ones, since there is nothing else to show first.
func (a *app) cmdSecrets(args []string) (int, error) {
	if len(args) == 0 {
		return a.listSecrets(false)
	}
	if strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...) // a leading flag is the default listing's
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "find":
		return a.findSecrets(rest)
	case "ls":
		asJSON := len(rest) == 1 && rest[0] == "--json"
		if !asJSON && len(rest) != 0 {
			return 2, extraArgErr(rest[0], "coop secrets ls", "coop secrets ls [--json]", []string{"--json"})
		}
		return a.listSecrets(asJSON)
	case "add":
		return a.addSecret(rest)
	case "use":
		return a.useSecret(rest)
	case "rm":
		return a.removeSecret(rest)
	default:
		return 2, ui.UnknownSubcommand("secrets", verb, secretsCommands)
	}
}

// secretHostsShown is how many of a secret's hosts its row names: one secret with many hosts would
// otherwise widen every row past the terminal.
const secretHostsShown = 2

func (a *app) listSecrets(asJSON bool) (int, error) {
	secrets, err := box.ListSecrets(a.cfg)
	if err != nil {
		return -1, err
	}
	if asJSON {
		return 0, printSecretsJSON(secrets)
	}
	if len(secrets) == 0 {
		ui.Note("No secrets saved.\n\nSave one:\n  coop secrets add GH_TOKEN api.github.com")
		return 0, nil
	}
	nameWidth, hostWidth, projectWidth, capped := 0, 0, 0, false
	for _, secret := range secrets {
		nameWidth = max(nameWidth, len(secret.Name))
		hostWidth = max(hostWidth, len(secretHosts(secret.Hosts)))
		projectWidth = max(projectWidth, len(secretProjects(secret.Projects)))
		capped = capped || len(secret.Hosts) > secretHostsShown || len(secret.Projects) > secretHostsShown
	}
	// One row per saved value: a name with two values has two rows, each with its projects.
	fmt.Println("Secrets")
	for _, secret := range secrets {
		fmt.Printf("  %s  %s  %s  %s\n", ui.PadRight(secret.Name, nameWidth), ui.PadRight(secretHosts(secret.Hosts), hostWidth),
			ui.PadRight(secretProjects(secret.Projects), projectWidth), usageText(secret.Usage))
	}
	if capped {
		fmt.Println("\nEvery host and project: coop secrets ls --json")
	}
	return 0, nil
}

// secretHosts is a row's hosts column: the first secretHostsShown, then how many more there are.
func secretHosts(hosts []string) string {
	if len(hosts) <= secretHostsShown {
		return strings.Join(hosts, ", ")
	}
	return strings.Join(hosts[:secretHostsShown], ", ") + " +" + strconv.Itoa(len(hosts)-secretHostsShown) + " more"
}

// secretProjects is a row's projects column: the folder names of the first secretHostsShown, then
// how many more there are.
func secretProjects(projects []string) string {
	if len(projects) == 0 {
		return "no project"
	}
	names := make([]string, len(projects))
	for i, project := range projects {
		names[i] = filepath.Base(project)
	}
	return secretHosts(names)
}

// secretsJSON is coop secrets ls --json: every saved value with every host it may be sent to, the
// folders of the projects that use it, and the name's use on this machine. Never a value.
type secretsJSON struct {
	Version int                `json:"version"`
	Secrets []secretJSONRecord `json:"secrets"`
}

type secretJSONRecord struct {
	Name     string        `json:"name"`
	Hosts    []string      `json:"hosts"`
	Projects []string      `json:"projects"`
	Usage    box.SecretUse `json:"usage"`
}

func printSecretsJSON(secrets []box.SecretSummary) error {
	doc := secretsJSON{Version: 2, Secrets: []secretJSONRecord{}}
	for _, secret := range secrets {
		doc.Secrets = append(doc.Secrets, secretJSONRecord{Name: secret.Name, Hosts: secret.Hosts, Projects: append([]string{}, secret.Projects...), Usage: secret.Usage})
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Println(string(body))
	return err
}

// usageText is a secret's use on this machine in a few words: how often its value went out, when it
// last did, and any refused decoy, which is what a person checks before removing or widening one.
func usageText(usage box.SecretUse) string {
	if usage.Uses == 0 && usage.Refused == 0 {
		return "never used"
	}
	text := "never used"
	if usage.Uses > 0 {
		text = ui.Count(int(usage.Uses), "use") + " · last " + ui.Ago(usage.LastUse)
	}
	if usage.Refused > 0 {
		text += " · " + strconv.FormatInt(usage.Refused, 10) + " refused, last " + ui.Ago(usage.LastRefused)
	}
	return text
}

func (a *app) addSecret(args []string) (int, error) {
	const usage = "coop secrets add <NAME> <host>... [--own]"
	own := false
	args = slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		if arg == "--own" {
			own = true
		}
		return arg == "--own"
	})
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return 2, ui.UnknownOptionAmong(arg, "coop secrets add", []string{"--own"})
		}
	}
	switch len(args) {
	case 0:
		return 2, ui.MissingArgument("secret name", "coop secrets add", usage)
	case 1:
		return 2, ui.MissingArgument("host", "coop secrets add", usage)
	}
	name := args[0]
	hosts, err := box.CheckSecretTarget(name, args[1:])
	if err != nil {
		return 2, &ui.UsageError{Headline: "Cannot save this secret", Cause: sentence(err.Error()),
			Rows: [][2]string{{"Usage:", usage}, {"Help:", "coop help secrets add"}}}
	}
	// A value belongs to projects: this one is saved for the project the command runs in.
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// The value is typed, never piped: a pipe or an argument would leave it in shell history or in
	// another process's reach.
	if !secretInputIsTerminal() {
		return 2, &ui.UsageError{
			Headline: `"coop secrets add" needs an interactive terminal`,
			Cause:    "Run it directly in your terminal and type or paste the value at the prompt.",
			Rows:     [][2]string{{"Help:", "coop help secrets add"}},
		}
	}
	value, err := readSecretValue(name + ": ")
	if errors.Is(err, ui.ErrCancelled) {
		ui.Note("\nCancelled. Nothing was saved.")
		return interruptedStatus, nil
	}
	if err != nil {
		return -1, err
	}
	defer clear(value)
	replaced, err := box.SaveSecret(a.cfg, repo, name, hosts, value, own)
	if err != nil {
		return -1, err
	}
	verb := "Saved"
	if replaced {
		verb = "Replaced"
	}
	ui.OK("%s %s for %s in %s", verb, name, strings.Join(hosts, ", "), filepath.Base(repo))
	// A replaced value is every sharing project's: say so, since the command named only this one.
	if key, keyErr := box.SecretProject(repo); replaced && keyErr == nil {
		if secrets, listErr := box.ListSecrets(a.cfg); listErr == nil {
			for _, secret := range secrets {
				if secret.Name == name && slices.Contains(secret.Projects, key) && len(secret.Projects) > 1 {
					ui.Note("\nAlso replaced for %s.\nOnly this project:\n  coop secrets add %s %s --own",
						ui.Count(len(secret.Projects)-1, "more project"), name, strings.Join(hosts, " "))
				}
			}
		}
	}
	ui.Note("\nList the requests it may be used for in .agent/project.yaml, then run coop approve:\n"+
		"  box:\n    secrets:\n      %s:\n        - GET https://%s/**", name, strings.TrimPrefix(hosts[0], "*."))
	return 0, nil
}

// useSecret makes this project use a value another project already has, with no value typed.
func (a *app) useSecret(args []string) (int, error) {
	const command, usage = "coop secrets use", "coop secrets use <NAME> [<project folder>]"
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return 2, ui.UnknownOptionAmong(arg, command, nil)
		}
	}
	switch {
	case len(args) == 0:
		return 2, ui.MissingArgument("secret name", command, usage)
	case len(args) > 2:
		return 2, extraArgErr(args[2], command, usage, nil)
	}
	// Like add, this gives a project a secret, so only a person at a terminal runs it.
	if !secretInputIsTerminal() {
		return 2, &ui.UsageError{
			Headline: `"coop secrets use" needs an interactive terminal`,
			Rows:     [][2]string{{"Help:", "coop help secrets use"}},
		}
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	from := ""
	if len(args) == 2 {
		from = args[1]
	}
	if err := box.UseSecret(a.cfg, repo, args[0], from); err != nil {
		return 1, ui.CommandFailed(fmt.Sprintf("Cannot use %s here", ui.SafeInline(args[0])), sentence(err.Error()), [2]string{"Saved secrets:", "coop secrets"})
	}
	ui.OK("%s now uses the saved value of %s", filepath.Base(repo), args[0])
	return 0, nil
}

func (a *app) removeSecret(args []string) (int, error) {
	const command, usage = "coop secrets rm", "coop secrets rm <NAME> [--all] [--yes]"
	name, yes, all := "", false, false
	for _, arg := range args {
		switch {
		case arg == "-y" || arg == "--yes":
			yes = true
		case arg == "--all":
			all = true
		case strings.HasPrefix(arg, "-"):
			return 2, ui.UnknownOptionAmong(arg, command, []string{"--all", "--yes"})
		case name != "":
			return 2, extraArgErr(arg, command, usage, nil)
		default:
			name = arg
		}
	}
	if name == "" {
		return 2, ui.MissingArgument("secret name", command, usage)
	}
	// Name the secret before asking: a typo is refused, never confirmed and then reported missing.
	secrets, err := box.ListSecrets(a.cfg)
	if err != nil {
		return -1, err
	}
	if !slices.ContainsFunc(secrets, func(s box.SecretSummary) bool { return s.Name == name }) {
		return 1, noSecretErr(name)
	}
	// Without --all the command is about this project's value: the project stops using it, and the
	// value is deleted once no project uses it.
	repo := ""
	if !all {
		if repo, err = box.ResolveRepo(a.cfg.RepoOverride); err != nil {
			return -1, err
		}
		canonical, err := box.SecretProject(repo)
		if err != nil {
			return -1, err
		}
		at := slices.IndexFunc(secrets, func(s box.SecretSummary) bool { return s.Name == name && slices.Contains(s.Projects, canonical) })
		if at < 0 {
			return 1, ui.CommandFailed(fmt.Sprintf("%s has no saved value of %s", filepath.Base(repo), ui.SafeInline(name)), "",
				[2]string{"Saved secrets:", "coop secrets"}, [2]string{"Every value:", "coop secrets rm " + name + " --all"})
		}
		if len(secrets[at].Projects) > 1 {
			if _, err := box.DetachSecret(a.cfg, repo, name); err != nil {
				return -1, err
			}
			ui.OK("%s no longer uses %s", filepath.Base(repo), name)
			verb := "use"
			if len(secrets[at].Projects) == 2 {
				verb = "uses"
			}
			ui.Note("\n%s still %s the value.", ui.Count(len(secrets[at].Projects)-1, "project"), verb)
			return 0, nil
		}
	}
	// Coop never shows a saved value, so getting it back means finding the value again. --yes has
	// already answered, so it prints no question.
	if !yes {
		ui.Note("Permanently delete the saved secret %s? co:op cannot show or restore its value.\n", ui.SafeInline(name))
	}
	if err := ui.DestroyGate("Continue", yes); err != nil {
		if errors.Is(err, ui.ErrNeedsConfirmation) {
			return 2, ui.ConfirmationRequired(command)
		}
		removalCancelled()
		return ui.DeclineExit(err), ui.ErrReported
	}
	if !yes {
		ui.Note("") // the Enter that answered the prompt ended its line; keep the result a paragraph
	}
	var removed bool
	if all {
		removed, err = box.RemoveSecret(a.cfg, name)
	} else {
		removed, err = box.DetachSecret(a.cfg, repo, name)
	}
	if err != nil {
		return -1, err
	}
	if !removed { // removed by another coop since the listing
		return 1, noSecretErr(name)
	}
	ui.OK("Removed %s", name)
	return 0, nil
}

// noSecretErr refuses a secret name nothing is saved under, pointing at the list of saved ones.
func noSecretErr(name string) error {
	return ui.CommandFailed(fmt.Sprintf("No secret named %q is saved", name), "",
		[2]string{"Saved secrets:", "coop secrets"})
}
