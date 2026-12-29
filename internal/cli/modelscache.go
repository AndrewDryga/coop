package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The three ages that drive `coop models`, kept apart on purpose:
//   - modelsRefreshAfter — past this a catalog is refetched on the next menu read, so upkeep is
//     coop's job and not a chore the help has to teach.
//   - modelsCacheRetention — past this a list is too old to show even as last-known, and the
//     release-bundled examples are the honest thing to print.
//   - modelsRetryAfter — how long a FAILED attempt suppresses the next one, so a provider that will
//     not answer is paid for once an hour, not on every invocation.
const (
	modelsRefreshAfter   = 24 * time.Hour
	modelsCacheRetention = 14 * 24 * time.Hour
	modelsRetryAfter     = time.Hour
)

// Native startup includes asynchronous filtered launch; a ready adapter gets a fresh catalog budget.
const modelStartupTimeout = 60 * time.Second

// modelFetchTimeout bounds the ACP handshake and the catalog request, not boxed startup.
const modelFetchTimeout = 15 * time.Second

// modelsCache retains the last good catalog separately from the most recent fetch
// attempt, so a failed refresh can back off without discarding usable model ids.
type modelsCache struct {
	Models       []agents.Model `json:"models"`
	FetchedAt    time.Time      `json:"fetchedAt"`
	AttemptedAt  time.Time      `json:"attemptedAt,omitempty"`
	AttemptError string         `json:"attemptError,omitempty"`
}

// ids are the model ids to offer a human: the catalog's own order, minus the synthetic "default"
// choice — leaving a model out of a target already selects the provider's default, so listing it
// as an id only invites someone to type a word that isn't a model.
func (mc modelsCache) ids() []string {
	out := make([]string, 0, len(mc.Models))
	for _, m := range mc.Models {
		if m.ID == "" || m.ID == "default" {
			continue
		}
		out = append(out, m.ID)
	}
	return out
}

// current reports whether the cached list still counts as this agent's catalog — a successful
// fetch inside modelsRefreshAfter. Anything older is shown as last-known, never as current.
func (mc modelsCache) current(now time.Time) bool {
	return !mc.FetchedAt.IsZero() && now.Sub(mc.FetchedAt) < modelsRefreshAfter
}

// usable reports whether the cached list is still safe to present as last-known.
func (mc modelsCache) usable(now time.Time) bool {
	return !mc.FetchedAt.IsZero() && now.Sub(mc.FetchedAt) < modelsCacheRetention
}

// due reports whether this agent's catalog should be refetched now: not current, and not inside
// the retry window a failed attempt left behind.
func (mc modelsCache) due(now time.Time) bool {
	return !mc.current(now) && now.Sub(mc.AttemptedAt) >= modelsRetryAfter
}

// modelsCachePath is <ConfigDir>/<agent>/models_cache.json — sibling to the agent's
// profiles/, since the model catalog is a per-agent fact, not a per-credential one.
func modelsCachePath(cfg *config.Config, agent string) string {
	return filepath.Join(cfg.ConfigDir, agent, "models_cache.json")
}

// loadModelsCache reads agent's cache. The bool reports only whether the file was there and
// parseable — freshness, usability and whether a refetch is due are the modelsCache methods above,
// because a caller that wants the attempt stamps needs them even when the list itself is empty.
// Anything unreadable returns a zero modelsCache. Never blocks or spawns anything.
func loadModelsCache(cfg *config.Config, agent string) (modelsCache, bool) {
	b, err := os.ReadFile(modelsCachePath(cfg, agent))
	if err != nil {
		return modelsCache{}, false
	}
	var mc modelsCache
	if json.Unmarshal(b, &mc) != nil {
		return modelsCache{}, false
	}
	return mc, true
}

// writeModelsCacheFrom atomically records a SUCCESSFUL fetch: models, stamped now as both the last
// success and the last attempt, clearing any recorded failure. An empty list is a no-op — a failed
// fetch must never clobber a good cache.
// The list was read with account.
func writeModelsCacheFrom(cfg *config.Config, agent, account string, models []agents.Model) error {
	if len(models) == 0 {
		return nil
	}
	// An inference server's account lists that server's models, which are the account record's
	// own: they never replace the provider's catalog. An account that could not be read may be one.
	if backend, known := box.AccountBackendKnown(cfg, agent, account); backend != nil || !known {
		return nil
	}
	// The account named may not be the one whose box answered: an editor can change accounts while
	// the old box still reports. A list made only of one saved server's models is that server's.
	accounts, _ := box.EffectiveProfiles(cfg, agent)
	for _, other := range accounts {
		backend := box.AccountBackend(cfg, agent, other)
		if backend != nil && !slices.ContainsFunc(models, func(m agents.Model) bool { _, held := backend.Models[m.ID]; return !held }) {
			return nil
		}
	}
	now := time.Now()
	return storeModelsCache(cfg, agent, modelsCache{Models: models, FetchedAt: now, AttemptedAt: now})
}

// recordModelsFetchFailure stamps a FAILED fetch on agent's cache without touching the models it
// already holds: the attempt time is what backs the next read off, and cause is what that read
// shows beside the agent instead of pretending the list is current.
func recordModelsFetchFailure(cfg *config.Config, agent, cause string) error {
	mc, _ := loadModelsCache(cfg, agent)
	mc.AttemptedAt, mc.AttemptError = time.Now(), cause
	return storeModelsCache(cfg, agent, mc)
}

// storeModelsCache atomically replaces agent's cache file. Best-effort: a forced refresh surfaces
// a returned error; the free opportunistic ACP path ignores it. A unique temp file plus rename
// keeps a concurrent writer (the ACP box→editor goroutine) from corrupting the file.
func storeModelsCache(cfg *config.Config, agent string, mc modelsCache) error {
	if err := os.MkdirAll(filepath.Join(cfg.ConfigDir, agent), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(mc)
	if err != nil {
		return err
	}
	return config.WriteCacheFile(modelsCachePath(cfg, agent), b)
}

// fetchModelCatalog asks the provider's ACP adapter for its catalog in a box. The ACP seam is
// deliberately app-local: unit tests can prove refresh wiring without detecting a runtime, while
// production always launches the real credential-scoped box.
func (a *app) fetchModelCatalog(agent string) (models []agents.Model, account string, err error) {
	ag, ok := agents.Get(agent)
	if !ok {
		return nil, "", fmt.Errorf("%s has no model fetcher", agent)
	}
	spec := ag.ModelCatalog()
	if spec.ParseACP == nil {
		return nil, "", fmt.Errorf("%s has no model fetcher", agent)
	}
	if a.acpModels != nil {
		models, err = a.acpModels(agent)
		return models, a.cfg.DefaultProfileOf(agent), err
	}
	account, note, err := modelCatalogAccount(a.cfg, agent)
	if err != nil {
		return nil, "", err
	}
	if note != "" {
		ui.Note("%s", note)
	}
	models, err = a.fetchACPModelCatalog(agent, account, spec)
	return models, account, err
}

// serverModelChoices are the model aliases of the inference server a run's account holds, and nil
// for an account that signs in to the provider itself. They come from the account record, so they
// are always current and never cached. Only a target that names a server makes its account active.
func serverModelChoices(cfg *config.Config, agent string) []string {
	backend := box.AccountBackend(cfg, agent, cfg.ActiveProfile(agent))
	if backend == nil {
		return nil
	}
	out := make([]string, 0, len(backend.Models))
	for alias := range backend.Models {
		out = append(out, alias)
	}
	slices.Sort(out)
	return out
}

// modelCatalogAccount picks the account a catalog is read with: the active one while it is signed
// in, else the default and then the first other signed-in account, so one dead sign-in does not freeze
// the menu while another account works. Listing models spends nothing, so a default account that holds
// a server does not stop the search here, as it stops a run's rotation (accountsFor). note names the
// account used and the dead one's remedy when it fell back. An ACP catalog comes from a session the provider has to
// authorize, so when no account can run the refresh is refused with the active account's remedy, as
// coop credentials words it, instead of paying for a container.
func modelCatalogAccount(cfg *config.Config, agent string) (account, note string, err error) {
	// An inference server's account lists its server's models, never the provider's, and an
	// account that could not be read may be one, so neither reads the provider's catalog.
	provider := func(account string) bool {
		backend, known := box.AccountBackendKnown(cfg, agent, account)
		return known && backend == nil
	}
	active := cfg.ActiveProfile(agent)
	need := box.ProfileSignIn(cfg, agent, active, time.Now())
	if need == agents.SignedIn && provider(active) {
		return active, "", nil
	}
	profiles, _ := box.EffectiveProfiles(cfg, agent) // an account a failed listing hides is only not tried
	for _, other := range append([]string{cfg.DefaultProfileOf(agent)}, profiles...) {
		if other != active && box.ProfileCredentialReady(cfg, agent, other, time.Now()) && provider(other) {
			note := fmt.Sprintf("Reading %s models with %s.", titleName(agent), agents.DisplayTarget(agent+"@"+other))
			if need != agents.SignedIn {
				note += " " + need.Remedy(agents.LoginTarget(agent, active))
			}
			return other, note, nil
		}
	}
	if need == agents.SignedIn { // the active account holds a server: only another account reads this catalog
		return "", "", modelFetchError{refused: true,
			cause: fmt.Sprintf("%s's account %q holds a server and cannot list %s's models. Accounts: coop credentials %s", titleName(agent), active, titleName(agent), agent)}
	}
	// refused: no provider was asked, so the cache has nothing to back off from. Recording it
	// kept the menu saying "Sign in" for an hour after the sign-in.
	return "", "", modelFetchError{cause: need.Remedy(agents.LoginTarget(agent, active)), refused: true}
}

// fetchACPModelCatalog launches one inner ACP box, asks for a fresh session's advertised models,
// then tears down both its process group and any container generation carrying this exact
// supervisor id. It bypasses the public supervisor: a short-lived probe needs no warm pool,
// restart replay, or editor control layer.
func (a *app) fetchACPModelCatalog(agent, account string, catalog agents.ModelCatalogSpec) ([]agents.Model, error) {
	// The probe's box mounts the project like any other.
	repo, err := box.ResolveBoxRepo(a.cfg)
	if err != nil {
		return nil, modelProbeRefusal(agents.Target{Provider: agent, Accounts: []string{account}}, err, "")
	}
	if err := a.ensureRuntime(); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	superID := newSupervisorID()
	launchCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	stderr := &tailBuffer{max: 16 << 10}
	probe, target, err := a.admitModelProbe(launchCtx, agent, account, repo, stderr)
	if err != nil {
		return nil, modelProbeRefusal(target, err, stderr.String())
	}
	defer probe.acpCapture.Close()
	ctx, cancel := context.WithCancel(launchCtx)
	defer cancel()
	child, err := probe.spawnBox(ctx, self, []string{"acp", agent}, superID, nil, target, "", true, stderr, forkspace.ExecutionRoleProbe)
	if err != nil {
		return nil, modelProbeFailure(target, err, stderr.String())
	}
	result, fetchErr := acpModelHandshake(ctx, child, repo, catalog)
	if fetchErr != nil && child.WaitDone != nil {
		// EOF can precede os/exec's stderr copy. An unresponsive child still has a bounded wait.
		select {
		case <-child.WaitDone:
		case <-time.After(250 * time.Millisecond):
		}
	}
	child.Stop()
	cleanupErr := a.cleanupModelProbe(repo, superID, probe.cfg.Egress == "filtered")
	// A failed probe reports the cleanup problem too — it may be the reason (errors.Join drops a
	// nil). A probe that ANSWERED does not: it has a real catalog, and cleanup is coop's own
	// housekeeping — ACP probes refresh concurrently, so one sweeping the execution
	// registry can momentarily see the other's record vanish mid-scan. Blaming a provider for
	// that would be a lie, and a record left behind is swept by any later run.
	if fetchErr != nil {
		return nil, modelProbeFailure(target, errors.Join(fetchErr, cleanupErr), stderr.String())
	}
	models := parseACPModelResult(agent, result)
	if len(models) == 0 {
		return nil, modelFetchError{cause: titleName(agent) + " returned no usable model catalog.", err: cleanupErr}
	}
	return models, nil
}

// cleanupModelProbe removes what one probe left: the boxes carrying its supervisor id and their
// execution records, then, for a filtered probe, the private Compose project its admitted policy's
// service grants started under that id. An open probe starts no services (autoUpServices), and a
// filtered one cannot launch without the services its policy binds, so it removes them itself
// rather than leave them running until a later loop, fork or build start sweeps them. The services
// stay when a box could not be removed, since it may still use them; a failure to remove them
// only warns, like an editor session's, and never decides whether the refresh worked.
func (a *app) cleanupModelProbe(repo, superID string, filtered bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), acpCleanupTimeout)
	_, err := a.rt.RemoveByLabel(ctx, box.LabelSupervisor, superID)
	cancel()
	if err != nil {
		return err
	}
	if authorityRepo, _, bindingErr := forkspace.ResolveProjectBinding(repo); bindingErr != nil {
		err = bindingErr
	} else {
		err = forkspace.RemoveDeadExecutionsBySource(authorityRepo, superID)
	}
	if filtered && superID != "" && a.rt.SupportsCompose() {
		ctx, cancel := context.WithTimeout(context.Background(), acpServicesCleanupTimeout)
		if stopErr := box.StopServicesForOwner(ctx, a.rt, repo, repo, superID, true); stopErr != nil {
			ui.Warn("could not remove this model refresh's services (Compose project %s): %v", box.ComposeProjectFor(repo, superID), stopErr)
		}
		cancel()
	}
	return err
}

// Each catalog has its own account, config and capture: admission mutates the resolved posture,
// and catalogs refresh concurrently. Unlike an editor, a probe never admits toolbar alternatives.
func (a *app) admitModelProbe(ctx context.Context, agent, account, repo string, stderr io.Writer) (*app, agents.Target, error) {
	probe := &app{cfg: a.cfg.Clone(), rt: a.rt, rtSet: true, network: a.network, admitNetwork: a.admitNetwork}
	probe.cfg.SetActiveProfile(agent, account)
	target := agents.Target{Provider: agent, Accounts: []string{account}}
	probe.acpNetworkTargets = []agents.Target{target}
	options := probe.network.admission()
	options.ProjectBuild = box.RefuseProjectBuild // a catalog refresh must not start a project build
	var err error
	probe.acpCapture, err = probe.admitACPNetwork(probe.cfg, box.RunSpec{
		Ctx: ctx, Repo: repo, Workdir: repo, Agent: agent, Peers: probe.acpNetworkTargets,
		NetworkClient: egress.ClientACP, Homes: probe.cfg.Homes, Network: probe.cfg.Network,
		Cache: probe.cfg.Cache, Stderr: &modelSetupOutput{Writer: stderr, agent: agent},
	}, options)
	return probe, target, err
}

// Admission writes only when it needs host qualification. Announce that stage once without
// forwarding its raw build/runtime transcript into the catalog menu.
type modelSetupOutput struct {
	io.Writer
	agent string
	once  sync.Once
}

func (w *modelSetupOutput) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.once.Do(func() { ui.Note("Preparing filtered networking for %s model discovery…", titleName(w.agent)) })
	}
	return w.Writer.Write(p)
}

// Only fixed remedies leave the private stderr collector. Provider output and RPC payloads can
// contain credentials, even when wrapped in an otherwise useful setup error.
func modelProbeFailure(target agents.Target, err error, stderr string) error {
	cause := fixedModelProbeCause(target, err, stderr)
	if cause == "" {
		cause = modelFetchCause(target.Provider, err)
	}
	return modelFetchError{cause: cause, err: err}
}

// modelProbeRefusal is a probe that Coop's own checks stopped before any provider process ran, so
// the error holds Coop's words alone, and the menu shows them, escaped like every Coop error, where
// no fixed remedy says it shorter. A failed host setup did bounded work that a retry would repeat,
// and a stopped one refused nothing, so both stay failures the cache backs off from.
func modelProbeRefusal(target agents.Target, err error, stderr string) error {
	if errors.Is(err, box.ErrNetworkSetupFailed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return modelProbeFailure(target, err, stderr)
	}
	cause := fixedModelProbeCause(target, err, stderr)
	if cause == "" {
		cause = safeErrorText(err)
	}
	return modelFetchError{cause: cause, err: err, refused: true}
}

// fixedModelProbeCause is the fixed remedy for a probe's failure, or "" when none applies.
func fixedModelProbeCause(target agents.Target, err error, stderr string) string {
	if errors.Is(err, box.ErrNetworkSetupFailed) {
		return "Filtered networking setup failed; run coop net setup for details."
	}
	return safeModelProbeCause(target, err.Error()+"\n"+stderr)
}

func safeModelProbeCause(target agents.Target, text string) string {
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "review it: coop approve"):
		return "Project access needs review: coop approve"
	case strings.Contains(text, "not built") && strings.Contains(text, "coop build"):
		return "The co:op box image is not built: coop build"
	case strings.Contains(text, "coop build --egress filtered"):
		return "The filtered project image needs rebuilding: coop build --egress filtered"
	case strings.Contains(text, "coop net setup"):
		return "Filtered networking needs host setup: coop net setup"
	case strings.Contains(text, "filtered networking needs docker"):
		return "Filtered networking needs Docker or Apple Container."
	case strings.Contains(text, "unset coop_image"):
		return "Filtered networking requires co:op's image: unset COOP_IMAGE"
	case strings.Contains(text, "no space left on device"):
		return "The container runtime has no free storage."
	case strings.Contains(text, "cannot connect to the docker daemon"), strings.Contains(text, "is the docker daemon running"):
		return "Docker is unavailable."
	case strings.Contains(text, "credential directory must be owner-private"):
		return "Credential storage failed a safety check; preserve it for host recovery."
	case strings.Contains(text, "needs host sign-in or renewal"), strings.Contains(text, "coop login"):
		// A probe starts only for an account that looked signed in, so the sign-in it hit is a saved
		// one that stopped working.
		return agents.SignInAgain.Remedy(agents.LoginTarget(target.Provider, target.Account()))
	case strings.Contains(text, "native route refused"):
		return "The credential broker refused a provider request."
	}
	return ""
}

// acpModelHandshake drives only the setup needed to make adapters advertise their model catalog.
// It still handles adapter-to-client requests so a provider cannot deadlock the probe waiting on a
// capability the non-editor client does not implement.
func acpModelHandshake(ctx context.Context, child *acpproxy.Child, cwd string, catalog agents.ModelCatalogSpec) (json.RawMessage, error) {
	return acpModelHandshakeWithin(ctx, child, cwd, catalog, modelStartupTimeout, modelFetchTimeout)
}

func acpModelHandshakeWithin(ctx context.Context, child *acpproxy.Child, cwd string, catalog agents.ModelCatalogSpec, startup, request time.Duration) (json.RawMessage, error) {
	r := bufio.NewReaderSize(child.Out, 1<<20)
	initialize := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}
	startupCtx, startupCancel := context.WithTimeout(ctx, startup)
	defer startupCancel()
	initialized, err := acpRoundTrip(startupCtx, child.In, r, 1, "initialize", initialize)
	if err != nil {
		return nil, err
	}
	nextID := 2
	if catalog.ACPAuthMethod != nil {
		method, err := catalog.ACPAuthMethod(initialized)
		if err != nil || method == "" {
			return nil, modelFetchError{cause: "The noninteractive credential broker is unavailable.", err: err}
		}
		if _, err := acpRoundTrip(startupCtx, child.In, r, nextID, "authenticate", map[string]any{"methodId": method}); err != nil {
			return nil, err
		}
		nextID++
	}
	startupCancel()
	catalogCtx, catalogCancel := context.WithTimeout(ctx, request)
	defer catalogCancel()
	return acpRoundTrip(catalogCtx, child.In, r, nextID, "session/new", map[string]any{
		"cwd": cwd, "mcpServers": []any{},
	})
}

func acpRoundTrip(ctx context.Context, w io.Writer, r *bufio.Reader, id int, method string, params any) (json.RawMessage, error) {
	request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if err := writeACPMessage(ctx, w, request); err != nil {
		return nil, err
	}
	for {
		line, err := readACPLine(ctx, r)
		if err != nil {
			return nil, err
		}
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			return nil, fmt.Errorf("decode ACP response: %w", err)
		}
		if frame.Method != "" && len(frame.ID) > 0 {
			if err := writeACPMessage(ctx, w, map[string]any{
				"jsonrpc": "2.0", "id": frame.ID,
				"error": map[string]any{"code": -32601, "message": "no capability"},
			}); err != nil {
				return nil, err
			}
			continue
		}
		if string(bytes.TrimSpace(frame.ID)) != strconv.Itoa(id) {
			continue // notification or a response to the refused adapter request
		}
		if len(frame.Error) > 0 && string(bytes.TrimSpace(frame.Error)) != "null" {
			return nil, modelFetchError{cause: "The agent rejected the model discovery request.", err: fmt.Errorf("ACP %s failed", method)}
		}
		if len(frame.Result) == 0 {
			return nil, fmt.Errorf("ACP %s returned no result", method)
		}
		return frame.Result, nil
	}
}

func writeACPMessage(ctx context.Context, w io.Writer, msg any) error {
	done := make(chan error, 1)
	go func() { done <- json.NewEncoder(w).Encode(msg) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func readACPLine(ctx context.Context, r *bufio.Reader) ([]byte, error) {
	type result struct {
		line []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := acpproxy.ReadBoxLine(r)
		done <- result{line: line, err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			return nil, got.err
		}
		return got.line, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func parseACPModelResult(name string, result json.RawMessage) []agents.Model {
	ag, ok := agents.Get(name)
	if !ok || ag.ModelCatalog().ParseACP == nil {
		return nil
	}
	return ag.ModelCatalog().ParseACP(result)
}
