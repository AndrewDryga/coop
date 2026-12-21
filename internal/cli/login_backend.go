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
	"strings"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// backendLoginUsage is the syntax of binding a Codex account to another inference server.
const backendLoginUsage = "coop login openrouter/codex[@<account>] | local/codex[@<account>] | codex@<account> --server <url> [--key]"

var backendLoginOptions = []string{"--server", "--key", "--model"}

// localBackendServer is the one address a server on this computer is reached at.
const localBackendServer = "http://127.0.0.1:11434/v1"

// backendServers are the servers a login target can name before the agent, as in openrouter/codex. The
// name is also the account's when the target gives none. A hosted server's name is its account kind.
var backendServers = []string{agents.CodexOpenRouter, "local"}

// cutBackendServer splits openrouter/codex@work into "openrouter" and codex@work. A target that names no
// such server comes back whole.
func cutBackendServer(target string) (server, rest string) {
	if name, after, ok := strings.Cut(target, "/"); ok && slices.Contains(backendServers, name) {
		return name, after
	}
	return "", target
}

// backendLogin is what `coop login` was asked to bind an account to, when it was.
type backendLogin struct {
	// named is the server the target names before the agent: "openrouter", "local", or "".
	named  string
	server string
	key    bool
	models []string
}

// splitBackendLogin takes the inference-server options out of coop login's arguments. bound
// reports whether any was given; the rest is the target, checked as login always checks it.
func splitBackendLogin(args []string) (backendLogin, []string, bool, error) {
	var opts backendLogin
	var rest []string
	bound := false
	args = splitEqualsOptions(args, "--server", "--model")
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--":
			// Everything after it is the target, never an option.
			return opts, append(rest, args[i:]...), bound, nil
		case "--key":
			opts.key, bound = true, true
		case "--server", "--model":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return opts, nil, true, ui.MissingOptionValue(arg, "coop login", backendLoginUsage)
			}
			if arg == "--server" {
				opts.server = args[i+1]
			} else {
				opts.models = append(opts.models, args[i+1])
			}
			bound = true
			i++
		default:
			rest = append(rest, arg)
		}
	}
	return opts, rest, bound, nil
}

var (
	backendKeyIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }
	readBackendKey       = ui.ReadSecret
	listBackendModels    = fetchBackendModels
)

// loginBackend binds one named Codex account to OpenRouter or a server the person runs. The
// key is typed at the prompt and saved in the account record on this computer; no box ever holds it.
func (a *app) loginBackend(t agents.Target, opts backendLogin) (int, error) {
	refuse := func(headline, cause string) (int, error) {
		return 2, &ui.UsageError{Headline: headline, Cause: cause,
			Rows: [][2]string{{"Usage:", backendLoginUsage}, {"Help:", "coop help login"}}}
	}
	if ag, ok := agents.Get(t.Provider); !ok || ag.NativeCredentials().Broker.Backend == nil {
		return refuse("Only Codex can use another inference server", "For example: coop login openrouter/codex")
	}
	if opts.named != "" && opts.server != "" {
		return refuse("Choose one server", "Use "+opts.named+"/codex alone, or codex@<account> --server <url>.")
	}
	if opts.named == "" && opts.server == "" {
		return refuse("Name the server", "Use openrouter/codex for OpenRouter, local/codex for a server on this computer, or --server <url>.")
	}
	// A server named in the target also names the account when the target gives none.
	if len(t.Accounts) == 0 && opts.named != "" {
		t.Accounts = []string{opts.named}
	}
	if len(t.Accounts) != 1 {
		return refuse("Name the account for this server", "For example: coop login codex@lab --server https://llm.example.com/v1")
	}
	account := t.Accounts[0]
	if !validProfileName(account) {
		return refuse(fmt.Sprintf("Invalid account name %q", account), "Use one name, without \":\", \"@\", \"/\", or \"\\\".")
	}
	if opts.named == "local" {
		opts.server = localBackendServer
	}
	kind, billed, prompt := agents.CodexSelfHosted, "Your own server", ""
	endpoint, hostedName, hosted := agents.CodexHostedEndpoint(opts.named)
	if hosted {
		opts.key = true
		kind, billed, prompt = opts.named, "Billed by "+hostedName, hostedName+" API key: "
	} else {
		var err error
		if endpoint, err = agents.CodexBackendEndpoint(opts.server); err != nil {
			return refuse(fmt.Sprintf("Cannot use %q", ui.SafeInline(opts.server)), sentence(err.Error()))
		}
	}
	// Named models are checked before the key is asked for, so a typing mistake costs no paste.
	if _, err := backendModels(opts.models, nil); len(opts.models) > 0 && err != nil {
		return refuse("Cannot use these models", sentence(err.Error()))
	}
	var key []byte
	if opts.key {
		if !backendKeyIsTerminal() {
			return refuse(`"coop login" needs an interactive terminal for a key`, "Run it directly in your terminal and paste the key at the prompt.")
		}
		var err error
		if !hosted {
			prompt = "Key for " + endpoint + ": "
		}
		key, err = readBackendKey(prompt)
		if errors.Is(err, ui.ErrCancelled) {
			ui.Note("\nCancelled. Nothing was saved.")
			return interruptedStatus, nil
		}
		if err != nil {
			return -1, err
		}
		defer clear(key)
		key = []byte(strings.TrimSpace(string(key)))
		if len(key) == 0 {
			return refuse("No key was entered", "Nothing was saved.")
		}
	}
	listed, windows, listErr := listBackendModels(context.Background(), endpoint, string(key))
	offered := listed
	if kind == agents.CodexOpenRouter && len(opts.models) == 0 {
		offered = latestModels(listed)
	}
	models, err := backendModels(opts.models, offered)
	if err != nil {
		cause := sentence(err.Error())
		if listErr != nil && len(opts.models) == 0 {
			cause = "The server did not list its models: " + sentence(listErr.Error()) + "\nName each model: --model <alias>=<id>"
		}
		return -1, ui.CommandFailed("Could not choose models for "+endpoint, cause, [2]string{"Usage:", backendLoginUsage})
	}
	for id := range windows {
		if !slices.Contains(mapValuesSorted(models), id) {
			delete(windows, id)
		}
	}
	file, err := agents.CodexBackendCredential(kind, endpoint, string(key), models, windows)
	if err != nil {
		return -1, ui.CommandFailed("Could not save this account", sentence(err.Error()))
	}
	if account != a.cfg.DefaultProfileOf(t.Provider) {
		if err := box.EnsureProfilesDir(a.cfg, t.Provider); err != nil {
			return -1, err
		}
	}
	if err := box.SaveBackendAccount(context.Background(), a.cfg, t.Provider, account, map[string][]byte{"auth.json": file}); err != nil {
		return -1, ui.CommandFailed("Could not save this account", sentence(err.Error()))
	}
	ui.OK("Saved codex@%s", account)
	rows := [][2]string{{"Server:", endpoint}, {"Billing:", billed}}
	aliases := make([]string, 0, len(models))
	for alias := range models {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	for _, alias := range aliases {
		label := alias
		if models[alias] != alias {
			label += " = " + models[alias]
		}
		rows = append(rows, [2]string{"Model:", label})
	}
	rows = append(rows, [2]string{"Start:", "coop codex:" + aliases[0] + "@" + account})
	width := 0
	for _, row := range rows {
		width = max(width, utf8.RuneCountInString(row[0]))
	}
	for _, row := range rows {
		ui.Note("  %s %s", padRight(row[0], width), row[1])
	}
	return 0, nil
}

func mapValuesSorted(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, value := range m {
		out = append(out, value)
	}
	slices.Sort(out)
	return out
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
	windows := map[string]int64{}
	for _, model := range doc.Data {
		if model.ID == "" || slices.Contains(ids, model.ID) {
			continue
		}
		ids = append(ids, model.ID)
		if window := max(model.ContextLength, model.ContextWindow); window >= 1024 {
			windows[model.ID] = window
		}
	}
	slices.Sort(ids)
	return ids, windows, nil
}
