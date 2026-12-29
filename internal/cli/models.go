package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/ui"
)

// modelSep joins the ids in one wrapped row; modelIndent indents every line inside an agent block.
const (
	modelSep    = " · "
	modelIndent = "  "
)

// modelMenuWidth is the terminal width the menu wraps ids to. Where a row breaks is terminal DATA,
// not approved copy, so it is a seam: a fixture test pins the width it was captured at and reads
// the same bytes on any terminal.
var modelMenuWidth = func() int { return ui.TermWidth(os.Stdout) }

// modelsOptions and modelsUsage are this command's own grammar: the options a correction may
// suggest, and the syntax a rejected argument is measured against.
var modelsOptions = []string{"--refresh", "--json"}

const modelsUsage = "coop models [<agent>] [--refresh] [--json]"

// cmdModels is the model MENU: one title-cased block per agent listing the ids you can put in a
// target, then how to start that agent with a model and where models are configured to stay. coop
// never validates a model id against this list — any id the agent's CLI accepts works — so the
// menu is a memory aid, not a contract.
//
// Keeping it current is coop's job, not a chore it teaches the user: every invocation refreshes,
// in parallel, only the catalogs it is about to render that are missing or older than
// modelsRefreshAfter, and announces any fetch before waiting. `--refresh` forces the same fetch now,
// ignoring both freshness and the failure backoff. `--json` prints the same blocks for a program.
func (a *app) cmdModels(args []string) (int, error) {
	refresh, asJSON := false, false
	var rest []string
	for _, arg := range args {
		switch {
		case arg == "--refresh":
			refresh = true
		case arg == "--json":
			asJSON = true
		case strings.HasPrefix(arg, "-"):
			// A dash-led token is an OPTION this command doesn't have, not an agent name —
			// classifying it here is what makes the correction point at --refresh.
			return 2, ui.UnknownOptionAmong(arg, "coop models", modelsOptions)
		default:
			rest = append(rest, arg)
		}
	}
	var names []string
	var servers []modelsServerJS
	switch {
	case len(rest) > 1:
		return 2, ui.UnexpectedArgument(rest[1], "coop models", modelsUsage)
	case len(rest) == 0:
		names, servers = agents.Names(), a.modelServers()
	case agents.Valid(rest[0]):
		names = rest
	default:
		// A signed-in server's name lists that server alone, every model of it.
		servers = a.modelServers()
		at := slices.IndexFunc(servers, func(s modelsServerJS) bool { return s.Name == rest[0] })
		if at < 0 {
			return 2, unknownAgentErr(rest[0], "coop models")
		}
		if asJSON {
			return 0, a.printModelsJSON(nil, nil, servers[at:at+1])
		}
		printServerModels(servers[at], true)
		return 0, nil
	}
	causes := a.refreshDueCatalogs(names, refresh)
	if asJSON {
		return 0, a.printModelsJSON(names, causes, servers)
	}
	p := ui.For(os.Stdout) // stdout view — gate color on stdout so a pipe stays clean
	width := modelMenuWidth() - utf8.RuneCountInString(modelIndent)
	example := ""
	for _, agent := range names {
		ag, _ := agents.Get(agent)
		cause, failed := causes[agent]
		menu := a.modelMenuEntry(agent, ag, cause, failed)
		ids, issue, why := menu.ids, menu.issue, menu.why
		fmt.Println(p.Bold(titleName(agent)))
		// Wrap the PLAIN ids, then style the separator — ANSI must never count toward a width.
		for _, row := range wrapModelIDs(ids, width) {
			fmt.Println(modelIndent + strings.Join(row, p.Dim(modelSep)))
		}
		def := a.cfg.AgentModelDefault(agent)
		if agent == names[0] {
			// The example is a model the reader can SEE on this screen: the standing default when
			// there is one, else the first id of the list actually shown.
			example = def
			if example == "" && len(ids) > 0 {
				example = ids[0]
			}
		}
		// A standing COOP_<AGENT>_MODEL is configuration, not a catalog entry — say it as a fact.
		if def != "" {
			fmt.Printf("%sDefault for %s runs: %s\n", modelIndent, titleName(agent), def)
		}
		if issue != "" {
			fmt.Println(modelIndent + p.Yellow("⚠ "+issue))
			if why != "" { // the reason in the shared cause block, every line six spaces in, on its own
				fmt.Printf("\n      %s\n", strings.ReplaceAll(why, "\n", "\n      "))
			}
		}
		fmt.Println()
	}
	for _, server := range servers {
		printServerModels(server, false)
	}
	// The example agent is the one that was asked for, else the first block rendered.
	if example == "" { // a provider with no catalog at all still gets a copyable line
		ex, _ := agents.Get(names[0])
		example = ex.Models()[0]
	}
	fmt.Printf("Start %s with a model\n", titleName(names[0]))
	fmt.Printf("%s%s coop %s:%s\n\n", modelIndent, p.Cyan("→"), names[0], example)
	fmt.Println("Set models for presets and loops")
	fmt.Printf("%s%s coop help models\n", modelIndent, p.Cyan("→"))
	return 0, nil
}

// serverModelsShown is the most models a server's block lists beside the agents' blocks.
const serverModelsShown = 24

// printServerModels prints one inference server's block. Beside the agents it lists the moving
// names of a long list and says how many there are; alone it lists every model.
func printServerModels(server modelsServerJS, whole bool) {
	p := ui.For(os.Stdout)
	width := modelMenuWidth() - utf8.RuneCountInString(modelIndent)
	ids := server.Models
	if !whole && len(ids) > serverModelsShown {
		var moving []string
		for _, id := range ids {
			if strings.HasSuffix(id, "-latest") {
				moving = append(moving, id)
			}
		}
		if len(moving) == 0 || len(moving) > serverModelsShown {
			moving = ids[:serverModelsShown]
		}
		ids = moving
	}
	title := titleName(server.Name)
	if base, account, _ := strings.Cut(server.Name, "@"); agents.HostedServer(base) {
		_, title, _ = agents.CodexHostedEndpoint(base)
		if account != "" {
			title += " @" + account
		}
	}
	fmt.Println(p.Bold(title))
	for _, row := range wrapModelIDs(ids, width) {
		fmt.Println(modelIndent + strings.Join(row, p.Dim(modelSep)))
	}
	if len(ids) < len(server.Models) {
		fmt.Printf("%sAll %d: %s\n", modelIndent, len(server.Models), p.Cyan("coop models "+server.Name))
	}
	if len(ids) > 0 {
		name, account, _ := strings.Cut(server.Name, "@")
		if account != "" {
			account = "@" + account
		}
		fmt.Printf("%sStart: %s\n", modelIndent, p.Cyan("coop "+name+":"+ids[0]+account))
	}
	fmt.Println()
}

// wrapModelIDs packs model ids into rows at most width visible columns wide, joined by modelSep.
func wrapModelIDs(ids []string, width int) [][]string {
	return wrapValues(ids, width, utf8.RuneCountInString(modelSep))
}

// wrapValues packs values into rows at most width visible columns wide, allowing sep columns
// between two of them, never splitting one (an id or a target you cannot copy whole is worse than
// a short row). It measures plain text and returns the rows unjoined, so the caller can style the
// separator afterwards.
func wrapValues(ids []string, width, sep int) [][]string {
	var rows [][]string
	var row []string
	used := 0
	for _, id := range ids {
		n := utf8.RuneCountInString(id)
		switch {
		case len(row) == 0:
			row, used = []string{id}, n
		case used+sep+n <= width:
			row, used = append(row, id), used+sep+n
		default:
			rows = append(rows, row)
			row, used = []string{id}, n
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// titleName renders an agent id as its block header — "claude" → "Claude" (ids are ASCII).
func titleName(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// modelChoices are the ids to offer for a cached catalog, and whether they came from it: the
// fetched list while it is still safe to present as this agent's own (by the aliases people type,
// where the agent has them), else the release-bundled examples. Pure, so the caller can reuse the
// cache it already read.
func modelChoices(mc modelsCache, ag agents.Agent, now time.Time) ([]string, bool) {
	if ids := mc.ids(); len(ids) > 0 && mc.usable(now) {
		return ag.ModelCatalog().Listed(ids), true
	}
	return ag.Models(), false
}

// agentModels are the ids to offer for an agent, cache-only — it never fetches, so shell
// completion stays instant and runtime-free.
func (a *app) agentModels(agent string, ag agents.Agent) ([]string, bool) {
	if ids := serverModelChoices(a.cfg, agent); ids != nil {
		return ids, true
	}
	mc, _ := loadModelsCache(a.cfg, agent)
	return modelChoices(mc, ag, time.Now())
}

// modelMenuEntry picks the ids to show for an agent and, when they are not a current catalog, the
// honest warning: a headline saying WHICH kind of list is on screen, and the reason it could not
// be made current when there is one worth printing. failed reports that THIS invocation tried and
// could not (cause is its reason, "" when the error says nothing useful) — so a forced refresh
// that fails is never silent, even over a list still inside its refresh age. A catalog that is
// current and was not just refused says nothing: upkeep that worked is not news.
func (a *app) modelMenuEntry(agent string, ag agents.Agent, cause string, failed bool) modelMenu {
	mc, _ := loadModelsCache(a.cfg, agent)
	now := time.Now()
	ids, cached := modelChoices(mc, ag, now)
	menu := modelMenu{ids: ids, list: "examples"}
	if cached {
		menu.list, menu.fetchedAt = "saved", mc.FetchedAt
	}
	if !failed && mc.current(now) {
		menu.list = "catalog"
		return menu
	}
	menu.issue = "Could not refresh. Showing example models"
	if cached {
		menu.issue = "Could not refresh. Showing the list saved " + ui.Ago(mc.FetchedAt)
	}
	if cause == "" {
		cause = mc.AttemptError // an earlier failure, still inside its retry window
	}
	menu.why = cause
	return menu
}

// modelMenu is one agent's block as data, which the menu and --json both render. list names the
// kind of ids: "catalog" (fetched and current), "saved" (an older fetched list, fetchedAt) or
// "examples" (the ids bundled with this release). issue and why are the menu's warning, if any.
type modelMenu struct {
	ids        []string
	list       string
	fetchedAt  time.Time
	issue, why string
}

// refreshDueCatalogs brings the catalogs cmdModels is about to render up to date, and returns the
// human cause for each agent it could not refresh (success is silent). Only DUE agents are fetched
// — missing or older than modelsRefreshAfter — unless forced, which also ignores the backoff a
// failed attempt left behind. The fetches run in parallel: each writes its own agent's cache, so
// one slow provider never gates the others.
func (a *app) refreshDueCatalogs(names []string, forced bool) map[string]string {
	var due []string
	for _, agent := range names {
		mc, _ := loadModelsCache(a.cfg, agent)
		if forced || mc.due(time.Now()) {
			due = append(due, agent)
		}
	}
	if len(due) == 0 {
		return nil
	}
	labels := make([]string, len(due))
	for i, agent := range due {
		labels[i] = titleName(agent)
	}
	ui.Note("Refreshing model lists for %s…", ui.List(labels, "and"))
	// Every catalog comes from a box. Detect the container runtime ONCE, before the fan-out: a.rt
	// is a plain field, so two probes racing ensureRuntime would be a data race — and a runtime that
	// is down is one cause for every provider, not one bounded timeout each. The test seam that
	// replaces the fetch needs no runtime.
	var boxDown error
	if a.acpModels == nil {
		boxDown = a.probeBoxRuntime()
	}
	causes, failed := make([]string, len(due)), make([]bool, len(due))
	var wg sync.WaitGroup
	for i, agent := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			causes[i], failed[i] = a.refreshCatalog(agent, boxDown)
		}()
	}
	wg.Wait()
	out := make(map[string]string, len(due))
	for i, agent := range due {
		if failed[i] {
			out[agent] = causes[i] // present-but-empty: it failed, with nothing nameable to say
		}
	}
	return out
}

// refreshCatalog fetches one agent's catalog and persists the outcome: the models on success, the
// attempt and its cause on failure — so the next menu read backs off instead of paying the same
// bounded timeout again. blocked short-circuits the fetch with a cause already known: no usable
// runtime. It reports whether the fetch failed and the human cause when there is one.
func (a *app) refreshCatalog(agent string, blocked error) (string, bool) {
	var models []agents.Model
	var account string
	err := blocked
	if err == nil {
		models, account, err = a.fetchModelCatalog(agent)
		if err == nil && len(models) == 0 {
			err = modelFetchError{cause: titleName(agent) + " returned no usable model catalog."}
		}
	}
	if err == nil {
		if writeErr := writeModelsCacheFrom(a.cfg, agent, account, models); writeErr != nil {
			err = modelFetchError{cause: "The saved model list could not be written.", err: writeErr}
		} else {
			return "", false
		}
	}
	cause := modelFetchCause(agent, err)
	// A refusal is about this folder and its settings, but the cache is the agent's and every folder
	// reads it. No provider was asked, so there is nothing to back off from either, and none was with
	// a stopped runtime: recorded, the menu would go on saying so for an hour after it was started.
	var refusal modelFetchError
	if blocked != nil || errors.As(err, &refusal) && refusal.refused {
		return cause, true
	}
	_ = recordModelsFetchFailure(a.cfg, agent, cause) // best-effort: a lost note costs one refetch
	return cause, true
}

// probeBoxRuntime resolves the container runtime a boxed catalog fetch needs, naming what is
// missing so the menu can say it in one line instead of surfacing a paragraph of remedy.
func (a *app) probeBoxRuntime() error {
	if err := a.ensureRuntime(); err != nil {
		return modelFetchError{cause: sentence(firstLine(err)), err: err} // none installed, or a wrong COOP_RUNTIME
	}
	if err := a.rt.EnsureDaemon(); err != nil {
		return modelFetchError{cause: runtimeTitle(a.rt.Name) + " is unavailable.", err: err}
	}
	return nil
}

// modelFetchError carries a fetch failure the menu can explain in a few words. The wrapped error
// keeps the full detail for anything that logs it. refused marks a fetch Coop's own checks stopped
// before any provider ran (modelProbeRefusal).
type modelFetchError struct {
	cause   string
	err     error
	refused bool
}

func (e modelFetchError) Error() string {
	if e.err == nil {
		return e.cause
	}
	return e.cause + ": " + e.err.Error()
}

func (e modelFetchError) Unwrap() error { return e.err }

// modelFetchCause renders only trusted causes; unknown failures still explain the failed request
// without exposing provider output or guessing which account/network prerequisite was missing.
func modelFetchCause(agent string, err error) string {
	var named modelFetchError
	switch {
	case errors.As(err, &named):
		return named.cause
	case errors.Is(err, context.DeadlineExceeded):
		return "The model request timed out."
	case errors.Is(err, context.Canceled):
		return "The model request was cancelled."
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "The model probe closed before answering."
	case errors.As(err, new(*json.SyntaxError)), errors.As(err, new(*json.UnmarshalTypeError)):
		return "The agent returned a model list co:op could not read."
	}
	return "The model request failed."
}
