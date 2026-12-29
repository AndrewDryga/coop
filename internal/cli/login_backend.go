package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// serverLoginUsage is the syntax of signing in to an inference server that is not an agent's own.
const serverLoginUsage = "coop login openrouter[@<account>] | local | <name> [<url>]"

var serverLoginOptions = []string{"--model"}

// useServerAccounts lets a target name a signed-in inference server in an agent's place. The kind
// is read from the saved account each time, so a sign-in or a removal shows at once. An account
// that could not be read holds no server here; the launch reads it again and refuses by itself.
func useServerAccounts(cfg *config.Config) {
	agents.SetServerAccounts(func(account string) string {
		if !validProfileName(account) {
			return ""
		}
		if backend := box.AccountBackend(cfg, agents.ServerProvider, account); backend != nil {
			return agents.ServerKindOf(*backend)
		}
		return ""
	})
}

// serverLogin is an inference server coop login was asked to sign in to.
type serverLogin struct {
	name   string // openrouter, local, or the person's own name for a server
	label  string // a second key of a hosted server, as in openrouter@work
	url    string // the address typed for a server of the person's own; "" keeps the saved one
	models []string
	form   bool   // from the desktop app's form, which brings the key with it
	key    []byte // what that form holds; "" for a server that needs none
}

// splitServerLogin reads coop login's arguments as a server sign-in. ok is false when they name an
// agent, which signs in its own way.
func splitServerLogin(args []string) (login serverLogin, ok bool, err error) {
	var rest []string
	args = splitEqualsOptions(args, "--model")
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--model":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return login, true, ui.MissingOptionValue(arg, "coop login", serverLoginUsage)
			}
			login.models = append(login.models, args[i+1])
			i++
		case strings.HasPrefix(arg, "-"):
			return login, false, nil // cmdLogin words the unknown option
		default:
			rest = append(rest, arg)
		}
	}
	if len(rest) == 0 {
		return login, false, nil
	}
	login.name, login.label, _ = strings.Cut(rest[0], "@")
	// A second word is a new server's address; a signed-in server or a built-in one needs none.
	if agents.Valid(login.name) || strings.ContainsAny(login.name, ":/+") ||
		(len(rest) == 1 && !agents.IsServer(login.name)) {
		return serverLogin{}, false, nil
	}
	switch {
	case len(rest) == 2:
		login.url = rest[1]
	case len(rest) > 2:
		return login, true, ui.UnexpectedArgument(rest[2], "coop login", serverLoginUsage)
	}
	return login, true, nil
}

// localBackendServer is the one address a server on this computer is reached at.
const localBackendServer = "http://127.0.0.1:11434/v1"

const serverNameRule = "Use lowercase letters, digits, \".\", \"_\" and \"-\", starting with a letter or digit."

// isTopLevelCommand reports a word coop reads as one of its own commands.
func isTopLevelCommand(word string) bool { return slices.Contains(topLevelCommands, word) }

var (
	backendKeyIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }
	readBackendKey       = ui.ReadSecret
	listBackendModels    = fetchBackendModels
)

// loginServer signs in to OpenRouter, the server on this computer, or one the person runs. The key
// is typed at the prompt and saved in the server's account on this computer; no box ever holds it.
func (a *app) loginServer(login serverLogin) (int, error) {
	refuse := func(headline, cause string) (int, error) {
		return 2, &ui.UsageError{Headline: headline, Cause: cause,
			Rows: [][2]string{{"Usage:", serverLoginUsage}, {"Help:", "coop help login"}}}
	}
	if login.name == "" {
		return refuse("Name the server", "For example: coop login openrouter")
	}
	provider := agents.ServerProvider
	target := login.name
	if login.label != "" {
		target += "@" + login.label
	}
	account := agents.ServerAccount(login.name, login.label)
	var saved *agents.NativeBackend
	known := true
	if agents.ValidServerName(account) {
		saved, known = box.AccountBackendKnown(a.cfg, provider, account)
	}
	endpoint, hostedName, hosted := agents.CodexHostedEndpoint(login.name)
	kind, billed, prompt := agents.CodexSelfHosted, "Your own server", ""
	askKey := true
	switch {
	case hosted:
		if login.url != "" {
			return refuse(hostedName+" has one address", "Use coop login "+login.name+" alone.")
		}
		if login.label != "" && !agents.ValidServerName(login.label) {
			return refuse(fmt.Sprintf("Invalid account name %q", ui.SafeInline(login.label)), serverNameRule)
		}
		kind, billed, prompt = login.name, "Billed by "+hostedName, hostedName+" API key: "
	case login.label != "":
		return refuse(fmt.Sprintf("%q has one account", ui.SafeInline(login.name)), "Remove the account after \"@\".")
	case login.name == agents.ServerLocal:
		if login.url != "" {
			return refuse("The local server has one address", "It is "+localBackendServer+". Use coop login local alone.")
		}
		login.url, askKey = localBackendServer, false
	default:
		if !agents.ValidServerName(login.name) {
			return refuse(fmt.Sprintf("Cannot name a server %q", ui.SafeInline(login.name)), serverNameRule)
		}
		if agents.ReservedServerName(login.name) || isTopLevelCommand(login.name) || slices.Contains(a.presetCandidates(), login.name) {
			return refuse(fmt.Sprintf("Cannot name a server %q", login.name), "Choose a name that is not an agent, a command, a preset or a built-in server.")
		}
		if login.url == "" {
			if saved == nil {
				return refuse("Give the server's address", "For example: coop login "+login.name+" https://llm.example.com/v1")
			}
			login.url = saved.Endpoint
		}
	}
	// The name is checked before anything is asked or sent. It never replaces an agent's own
	// sign-in, the account a bare run uses, or an account that could not be read. A server that is
	// already the default signs in again under its own name.
	if saved == nil && account == a.cfg.DefaultProfileOf(provider) {
		return refuse(fmt.Sprintf("Cannot name a server %q", account), "It is the name of Codex's default account.")
	}
	if !known || (saved == nil && box.ProfileSignIn(a.cfg, provider, account, time.Now()) != agents.NotSignedIn) {
		return refuse(fmt.Sprintf("Cannot name a server %q", account), "A Codex account already has this name.")
	}
	if saved != nil && agents.ServerName(account) != target {
		return refuse(fmt.Sprintf("Cannot name a server %q", account), "Another kind of server is saved under this name. Remove it first: "+agents.CredentialsCommand(provider, account, "rm"))
	}
	if !hosted {
		var err error
		if endpoint, err = agents.CodexBackendEndpoint(login.url); err != nil {
			return refuse(fmt.Sprintf("Cannot use %q", ui.SafeInline(login.url)), sentence(err.Error()))
		}
		if endpoint == localBackendServer && login.name != agents.ServerLocal {
			return refuse("That address is the local server", "Use coop login local.")
		}
		// A saved server changes only where a person can see it and type its key: a script with
		// no terminal can neither move it to another address nor drop its key.
		if login.form && saved != nil {
			return refuse(fmt.Sprintf("A server named %q is saved already", login.name), "Choose another name, or remove that server first.")
		}
		if saved != nil && askKey && !login.form && !backendKeyIsTerminal() {
			return refuse(`"coop login" needs an interactive terminal to change a saved server`, "Run it directly in your terminal.")
		}
		if saved != nil && saved.Endpoint != endpoint {
			ui.Note("Address: %s → %s", saved.Endpoint, endpoint)
		}
	}
	// Named models are checked before the key is asked for, so a typing mistake costs no paste.
	if _, err := backendModels(login.models, nil); len(login.models) > 0 && err != nil {
		return refuse("Cannot use these models", sentence(err.Error()))
	}
	var key []byte
	// A key is only ever typed. A server of the person's own that needs none gets an empty answer,
	// and a sign-in with no terminal saves none.
	if askKey && (login.form || hosted || backendKeyIsTerminal()) {
		if !login.form && !backendKeyIsTerminal() {
			return refuse(`"coop login" needs an interactive terminal for a key`, "Run it directly in your terminal and paste the key at the prompt.")
		}
		if !hosted {
			prompt = "Key for " + endpoint + " (empty for none): "
		}
		var err error
		if login.form {
			key = login.key
		} else {
			key, err = readBackendKey(prompt)
		}
		if errors.Is(err, ui.ErrCancelled) {
			ui.Note("\nCancelled. Nothing was saved.")
			return interruptedStatus, nil
		}
		if err != nil {
			return -1, err
		}
		defer clear(key)
		key = []byte(strings.TrimSpace(string(key)))
		if len(key) == 0 && hosted {
			return refuse("No key was entered", "Nothing was saved.")
		}
	}
	listed, windows, listErr := listBackendModels(context.Background(), endpoint, string(key))
	var models map[string]string
	var err error
	if kind == agents.CodexOpenRouter && len(login.models) == 0 && len(listed) > 0 {
		// OpenRouter's whole list: the person picks any of them where a run starts.
		models = everyBackendModel(listed)
	} else {
		models, err = backendModels(login.models, listed)
	}
	if err != nil {
		cause := sentence(err.Error())
		if listErr != nil && len(login.models) == 0 {
			cause = "The server did not list its models: " + sentence(listErr.Error()) + "\nName each model: --model <alias>=<id>"
		}
		return -1, ui.CommandFailed("Could not choose models for "+endpoint, cause, [2]string{"Usage:", serverLoginUsage})
	}
	selected := make(map[string]int64, len(models))
	for _, id := range models {
		if window, ok := windows[id]; ok {
			selected[id] = window
		}
	}
	file, err := agents.CodexBackendCredential(kind, endpoint, string(key), models, selected)
	if err != nil {
		return -1, ui.CommandFailed("Could not save this server", sentence(err.Error()))
	}
	if err := box.EnsureProfilesDir(a.cfg, provider); err != nil {
		return -1, err
	}
	if err := box.SaveBackendAccount(context.Background(), a.cfg, provider, account, map[string][]byte{"auth.json": file}); err != nil {
		return -1, ui.CommandFailed("Could not save this server", sentence(err.Error()))
	}
	ui.OK("Signed in to %s", target)
	rows := [][2]string{{"Server:", endpoint}, {"Billing:", billed}}
	aliases := make([]string, 0, len(models))
	for alias := range models {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	if len(aliases) > 12 {
		rows = append(rows, [2]string{"Models:", strconv.Itoa(len(aliases))})
	} else {
		for _, alias := range aliases {
			label := alias
			if models[alias] != alias {
				label += " = " + models[alias]
			}
			rows = append(rows, [2]string{"Model:", label})
		}
	}
	start := aliases[0]
	if latest := slices.IndexFunc(aliases, func(alias string) bool { return strings.HasSuffix(alias, "-latest") }); latest >= 0 {
		start = aliases[latest]
	}
	rows = append(rows, [2]string{"Start:", "coop " + login.name + ":" + start + strings.TrimPrefix(target, login.name)})
	width := 0
	for _, row := range rows {
		width = max(width, utf8.RuneCountInString(row[0]))
	}
	for _, row := range rows {
		ui.Note("  %s %s", ui.PadRight(row[0], width), row[1])
	}
	return 0, nil
}

// backendModels turns the models a person named, or else every model the server listed, into the
// account's alias table. A named model is <alias>=<id>, or an id alone, whose alias is derived.
func backendModels(named, listed []string) (map[string]string, error) {
	out := map[string]string{}
	add := func(alias, id string, explicit bool) error {
		if alias == "" || id == "" {
			return fmt.Errorf("write a model as <alias>=<id>, not %q", ui.SafeInline(alias+"="+id))
		}
		if have, taken := out[alias]; taken && have != id {
			if !explicit {
				return nil // the first of two listed models that shorten alike keeps the alias
			}
			return fmt.Errorf("the alias %q names both %s and %s", alias, have, id)
		}
		out[alias] = id
		return nil
	}
	for _, spec := range named {
		alias, id, pair := strings.Cut(spec, "=")
		if !pair {
			alias, id = agents.CodexBackendAlias(spec), spec
		}
		alias, id = strings.TrimSpace(alias), strings.TrimSpace(id)
		if len(listed) > 0 && !slices.Contains(listed, id) {
			return nil, fmt.Errorf("the server does not list the model %q", ui.SafeInline(id))
		}
		if err := add(alias, id, true); err != nil {
			return nil, err
		}
	}
	if len(named) == 0 {
		if len(listed) > maxBackendListed {
			return nil, fmt.Errorf("the server lists %d models; name the ones to use with --model <alias>=<id>", len(listed))
		}
		for _, id := range listed {
			_ = add(agents.CodexBackendAlias(id), id, false)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the server lists no models; name one with --model <alias>=<id>")
	}
	return out, nil
}

const maxBackendListed = 32

// everyBackendModel gives each listed model an alias, up to the most an account holds. The moving
// names come first, so each keeps the short alias of its family; a model whose short alias is
// taken goes by its whole ID with "/" as "-".
func everyBackendModel(listed []string) map[string]string {
	n := min(len(listed), agents.MaxCodexBackendModels)
	out, held := make(map[string]string, n), make(map[string]bool, n)
	for _, id := range append(latestModels(listed), listed...) {
		if len(out) >= agents.MaxCodexBackendModels {
			break
		}
		if held[id] {
			continue
		}
		alias := agents.CodexBackendAlias(id)
		if _, taken := out[alias]; taken || !agents.CodexBackendModelOK(alias, id) {
			alias = agents.CodexBackendAlias(strings.ReplaceAll(id, "/", "-"))
			if _, taken := out[alias]; taken || !agents.CodexBackendModelOK(alias, id) {
				continue
			}
		}
		out[alias], held[id] = id, true
	}
	return out
}

// latestModels are the moving names in OpenRouter's list, such as ~openai/gpt-mini-latest: one per
// model family, each following that family's newest model. OpenRouter lists several hundred models,
// so an account that names none gets these. A name with a variant after ":" is left out.
func latestModels(listed []string) []string {
	var out []string
	for _, id := range listed {
		if strings.HasPrefix(id, "~") && strings.HasSuffix(id, "-latest") && !strings.Contains(id, ":") {
			out = append(out, id)
		}
	}
	return out
}

// fetchBackendModels asks the server for its model list from this computer, with the account's own
// key and nothing else. It follows no redirect, so the key reaches only the endpoint it was typed for.
func fetchBackendModels(ctx context.Context, endpoint, key string) ([]string, map[string]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/models", nil)
	if err != nil {
		return nil, nil, err
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		var urlErr interface{ Unwrap() error }
		if errors.As(err, &urlErr) && urlErr.Unwrap() != nil {
			err = urlErr.Unwrap() // the URL error repeats the address, which the caller already names
		}
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("the server answered %d", response.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int64  `json:"context_length"`
			ContextWindow int64  `json:"context_window"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&doc); err != nil {
		return nil, nil, errors.New("the server's model list is not JSON")
	}
	var ids []string
	seen := map[string]bool{}
	windows := map[string]int64{}
	for _, model := range doc.Data {
		if model.ID == "" || seen[model.ID] {
			continue
		}
		seen[model.ID] = true
		ids = append(ids, model.ID)
		if window := max(model.ContextLength, model.ContextWindow); window >= 1024 {
			windows[model.ID] = window
		}
	}
	slices.Sort(ids)
	return ids, windows, nil
}
