package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

var secretsCommands = []string{"find", "ls", "add", "rm"}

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
	case "rm":
		return a.removeSecret(rest)
	default:
		return 2, unknownSubcommandErr("secrets", verb, secretsCommands)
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
	nameWidth, hostWidth, capped := 0, 0, false
	for _, secret := range secrets {
		nameWidth = max(nameWidth, len(secret.Name))
		hostWidth = max(hostWidth, len(secretHosts(secret.Hosts)))
		capped = capped || len(secret.Hosts) > secretHostsShown
	}
	fmt.Println("Secrets")
	for _, secret := range secrets {
		fmt.Printf("  %s  %s  %s\n", padRight(secret.Name, nameWidth), padRight(secretHosts(secret.Hosts), hostWidth), usageText(secret.Usage))
	}
	if capped {
		fmt.Println("\nEvery host: coop secrets ls --json")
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

// secretsJSON is coop secrets ls --json: every saved secret with every host it may be sent to and
// its use on this machine. Never a value.
type secretsJSON struct {
	Version int                `json:"version"`
	Secrets []secretJSONRecord `json:"secrets"`
}

type secretJSONRecord struct {
	Name  string        `json:"name"`
	Hosts []string      `json:"hosts"`
	Usage box.SecretUse `json:"usage"`
}

func printSecretsJSON(secrets []box.SecretSummary) error {
	doc := secretsJSON{Version: 1, Secrets: []secretJSONRecord{}}
	for _, secret := range secrets {
		doc.Secrets = append(doc.Secrets, secretJSONRecord{Name: secret.Name, Hosts: secret.Hosts, Usage: secret.Usage})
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
	const usage = "coop secrets add <NAME> <host>..."
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return 2, unknownOptionErr(arg, "coop secrets add", nil)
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
	replaced, err := box.SaveSecret(a.cfg, name, hosts, value)
	if err != nil {
		return -1, err
	}
	verb := "Saved"
	if replaced {
		verb = "Replaced"
	}
	ui.OK("%s %s for %s", verb, name, strings.Join(hosts, ", "))
	ui.Note("\nList the requests it may be used for in .agent/project.yaml, then run coop approve:\n"+
		"  box:\n    secrets:\n      %s:\n        - GET https://%s/**", name, strings.TrimPrefix(hosts[0], "*."))
	return 0, nil
}

func (a *app) removeSecret(args []string) (int, error) {
	const command, usage = "coop secrets rm", "coop secrets rm <NAME> [--yes]"
	name, yes := "", false
	for _, arg := range args {
		switch {
		case arg == "-y" || arg == "--yes":
			yes = true
		case strings.HasPrefix(arg, "-"):
			return 2, unknownOptionErr(arg, command, []string{"--yes"})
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
	removed, err := box.RemoveSecret(a.cfg, name)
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
