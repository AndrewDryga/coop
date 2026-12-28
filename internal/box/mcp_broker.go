package box

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// A run brokers at most this many provider routes, one per provider; its MCP routes, one per
// bearer server, follow them in the same listener range, bounded by the shared file's own limit of
// 64 servers (mcp.NetworkServers) — the gateway's 72.
const maxProviderRoutes = 8

// SessionMCPHandoffEnv names the host file a session child writes its final ACP mcpServers list to.
// The daemon renders session/new from it, because only the child knows the broker listeners and
// stand-ins its adapter must be handed.
const SessionMCPHandoffEnv = "COOP_SESSION_MCP_HANDOFF"

// mcpHandoffDirPrefix names the folder in the runfiles root where a coop acp editor session's child
// hands its rendered tools back. The session removes it when the child stops; one a killed session
// left goes in the daily sweep once its owner record proves that session gone (runFolderUnused).
const mcpHandoffDirPrefix = "coop-acp-mcp-"

// NewSessionMCPHandoffDir keeps the child's rendered tools under the same protected control
// home as other run artifacts, out of the shared system temp directory.
// The folder names this process as its owner first, as a run folder does.
func NewSessionMCPHandoffDir(cfg *config.Config, repo string) (string, error) {
	return newSessionDir(cfg, repo, mcpHandoffDirPrefix)
}

// sessionChildDirPrefix names the folder in the runfiles root where a coop acp editor session keeps
// what one child reports outside the protocol: its container ID, its launch marker, or why it could
// not start. The session removes it with the child, and a sweep judges a killed session's as it does
// a handoff folder.
const sessionChildDirPrefix = "coop-acp-child-"

// NewSessionChildDir makes one such folder, named for this process.
func NewSessionChildDir(cfg *config.Config, repo string) (string, error) {
	return newSessionDir(cfg, repo, sessionChildDirPrefix)
}

func newSessionDir(cfg *config.Config, repo, prefix string) (string, error) {
	base, err := config.PrivateRunfiles(cfg)
	if err != nil {
		return "", err
	}
	spec := RunSpec{Repo: repo}
	dir, err := privateTempDirUnder(base, repo, prefix, compositionArtifactExposureRoots(cfg, spec)...)
	if err != nil {
		return "", err
	}
	recordRunOwner(dir, supervisorLabelValue(supervisorScope(spec), os.Getpid()))
	return dir, nil
}

// mcpRoute is one secret-bearing MCP server a run brokers: the upstream its literal URL names, the
// header its secret rides (lower-case for the gateway, as spelled for the snapshot) after its
// literal prefix, and the secret — read on the host from the variable the box would have carried it
// in, and cleared once written into the broker's secret. The box reaches it as COOP_MCP_TOKEN_<i>
// at listener i.
type mcpRoute struct {
	server            string
	upstream          string
	path              string // as the client sends it, escaped
	header, headerKey string
	prefix            string
	bearer            bool
	controller        bool
	// sse marks the legacy transport, whose message endpoint the server names at runtime: its
	// route admits POST anywhere on the SAME host (see CredentialBrokerMCPSSE), which is wider
	// than every other MCP route and exists only until that server offers a streamable HTTP url.
	sse      bool
	variable string
	token    string
}

// planMCPRoutes adds a route for every secret-bearing server of a run's MCP snapshot: a
// bearer_token_env_var, or one header that is literal text then one ${VARIABLE}. It refuses a
// server no fixed route can carry (mcp.SecretServers, mcpRouteFor) and a missing secret. Under
// filtered networking admission already proved every definition literal, so only bearer servers
// reach this. (-e: mcpScrub.)
func planMCPRoutes(cfg *config.Config, spec RunSpec, snapshot []byte, plan *credentialPlan) (*credentialPlan, error) {
	servers, unbrokerable, err := mcp.SecretServers(snapshot)
	if err != nil {
		return nil, err
	}
	if len(unbrokerable) != 0 {
		return nil, errors.New(unbrokerable[0].Reason)
	}
	values := effectiveMCPEnv(cfg, spec)
	for _, server := range servers {
		route, reason, err := runMCPRoute(spec, server, values, cfg.EnvFile())
		if err != nil {
			return nil, err
		}
		if reason != "" {
			return nil, errors.New(reason)
		}
		if plan == nil {
			plan = &credentialPlan{}
		}
		plan.mcp = append(plan.mcp, route)
	}
	return plan, nil
}

// A filtered controller job cannot reach its private controller using
// public DNS. Its relay holds a digest of the exact binding. Only the
// worker transport can turn that digest back into an authenticated POST.
func runMCPRoute(spec RunSpec, server mcp.SecretServer, values map[string]string, envFile string) (*mcpRoute, string, error) {
	c := spec.CapturedEgress
	if server.Name != mcp.ControllerToolsServer || !spec.ControllerJob || c == nil || !c.controllerModels {
		return mcpRouteFor(server, values, envFile)
	}
	digest, err := workerproto.ControllerToolsDigest(server.URL, values[server.Variable])
	if spec.native == nil || spec.native.source == nil || c.AttemptID == "" || c.SessionID == "" ||
		c.JobDigest == "" || spec.native.source.Session != c.SessionID || spec.native.source.JobDigest != c.JobDigest ||
		!server.Bearer || server.Transport != "http" || server.Variable != mcp.ControllerToolsTokenEnv ||
		err != nil {
		return nil, "", errors.New("filtered controller tools require the active session binding")
	}
	endpoint, err := url.Parse(server.URL)
	if err != nil || endpoint.EscapedPath() != networkgateway.ControllerToolsPath || endpoint.ForceQuery {
		return nil, "", errors.New("filtered controller tools require the controller MCP endpoint")
	}
	spec.native.toolsDigest, spec.native.toolsRun = digest, c.AttemptID
	return &mcpRoute{server: server.Name, controller: true, path: networkgateway.ControllerToolsPath,
		header: server.Header, headerKey: server.HeaderKey, prefix: server.Prefix, bearer: true, variable: server.Variable, token: digest}, "", nil
}

// mcpRouteFor is the route for one secret-bearing server, or the sentence saying why no route can
// carry it: a header the broker itself controls cannot carry a secret, and the broker reaches only
// plain https on 443, at a path it would admit. A legacy SSE server gets the wider same-host route
// its transport needs (CredentialBrokerMCPSSE). A missing secret is an error its caller decides
// what to do with, naming envFile, where the operator's tokens belong: one only exported in the
// shell never reaches values.
func mcpRouteFor(server mcp.SecretServer, values map[string]string, envFile string) (*mcpRoute, string, error) {
	// The gateway holds a secret header to names it does not control, after a bounded literal
	// prefix; one it would reject is named HERE, so a filtered run refuses by server name instead
	// of failing the whole launch configuration later, and an open run keeps that server as it is.
	if !networkgateway.MCPSecretHeader(server.Header, server.Prefix) {
		return nil, fmt.Sprintf("MCP server %q's %s header cannot carry its secret through co:op: that header, or the text before the secret, is one the broker itself controls", server.Name, server.HeaderKey), nil
	}
	parsed, err := url.Parse(server.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Port() != "" && parsed.Port() != "443" {
		return nil, fmt.Sprintf("MCP server %q's URL must be plain https:// on port 443 for co:op to keep its secret outside the box", server.Name), nil
	}
	// The broker admits only a clean path; one it would refuse must fail here, by name.
	if clean := path.Clean(parsed.Path); parsed.Path != "" && clean != parsed.Path && clean+"/" != parsed.Path {
		return nil, fmt.Sprintf("MCP server %q's URL path must be plain — no dot segments or doubled slashes — for co:op to keep its secret outside the box", server.Name), nil
	}
	token := values[server.Variable]
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\x00\r\n") {
		return nil, "", fmt.Errorf("MCP server %q needs %s, which has no usable value; set it in %s, since co:op does not read MCP tokens from your shell", server.Name, server.Variable, envFile)
	}
	escaped := parsed.EscapedPath()
	if escaped == "" {
		escaped = "/"
	}
	return &mcpRoute{server: server.Name, upstream: parsed.Hostname(), path: escaped, header: server.Header, headerKey: server.HeaderKey,
		prefix: server.Prefix, bearer: server.Bearer, sse: server.Transport == "sse", variable: server.Variable, token: token}, "", nil
}

// effectiveMCPEnv is what an MCP token variable would hold in the box: project defaults, then the
// operator's env file (a session child's private one), later assignments winning.
func effectiveMCPEnv(cfg *config.Config, spec RunSpec) map[string]string {
	values := make(map[string]string, len(spec.projectEnv))
	for key, value := range spec.projectEnv {
		values[key] = value
	}
	if spec.Homes {
		for key, value := range EnvFileValues(cfg.EnvFile()) {
			values[key] = value
		}
	}
	return values
}

// mcpScrub is what a filtered or offline box keeps out of its env: every MCP token variable of the
// configured file, the chosen one and the default one (mcpScrubNames). One set through -e cannot
// enter it either, whether this box loads MCP or not.
func mcpScrub(cfg *config.Config, spec RunSpec) ([]string, error) {
	names, err := mcpScrubNames(cfg, spec)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if extraEnvAssigns(cfg.ExtraRunArgs, name) || extraEnvAssigns(spec.ExtraArgs, name) {
			return nil, fmt.Errorf("%s holds an MCP server's token, which cannot enter an agent box through -e", name)
		}
	}
	return names, nil
}

// dropEnvNames is the box's env file without names — a copy only when one of them is there; the
// input itself when none is, so there is nothing new to mount or remove.
func dropEnvNames(artifacts compositionArtifactOps, source string, names []string) (string, error) {
	if source == "" || len(names) == 0 {
		return source, nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return "", fmt.Errorf("read the box environment: %w", err)
	}
	drop := make(map[string]bool, len(names))
	for _, name := range names {
		drop[name] = true
	}
	kept := filteredEnvContent(data, drop)
	if kept == string(data) {
		return source, nil
	}
	return artifacts.writeFile(artifacts.parent, kept)
}

// mcpScrubNames are the variables an MCP file reads a secret from: the run's configured file, the
// one COOP_MCP_FILE chose even after MCP was turned off, and the default agents/mcp.json, because
// the env file beside it holds the tokens of each whichever file is active, or none. A box that
// keeps them out — filtered, or offline — never receives them whether it loads MCP or not, so they
// come from the files themselves, not from what this box mounts. A file read only for its names
// (any but the one this box loaded as its snapshot) is read leniently — a malformed file must not
// stop the box, and it may be a link — but one that is there and cannot be read stops it, since its
// tokens would get through. Its LOCATION, and its link's target's, is held to the same isolation
// rule as a file a box loads: a source inside a mounted root could be rewritten by the box it is
// being read for. Without homes there is no env file to scrub.
func mcpScrubNames(cfg *config.Config, spec RunSpec) ([]string, error) {
	var names []string
	loaded := ""
	if spec.mcpSnapshot != nil {
		active, err := mcp.CredentialReferences(spec.mcpSnapshot)
		if err != nil {
			return nil, err
		}
		names, loaded = slices.Concat(active, spec.hiddenMCPTokens), cfg.MCPFile
	}
	if !spec.Homes {
		return names, nil
	}
	for _, file := range mcpTokenFiles(cfg) {
		if file == loaded {
			continue
		}
		source, err := resolveMCPSource(file, mcpSourceRoots(cfg, spec), true)
		if err != nil {
			return nil, err
		}
		found, err := mcp.ReferencedCredentialNames(source)
		if err != nil {
			return nil, fmt.Errorf("mcp.json: %w; co:op reads this file to keep the MCP tokens it names out of the box", err)
		}
		names = append(names, found...)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// mcpTokenFiles are the MCP files whose tokens the env file may hold, whichever is active, or none.
func mcpTokenFiles(cfg *config.Config) []string {
	var files []string
	for _, file := range []string{cfg.DefaultMCPFile(), cfg.ChosenMCPFile(), cfg.MCPFile} {
		if file != "" && !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	return files
}

// writeMCPSnapshots writes the two files every projection reads — the snapshot the generators,
// nested arms and a session's ACP list take, and claude's view of it — AFTER routing a filtered
// run's bearer servers through the broker, so no rendering can see a real server URL or variable.
// written lists what it created, for the caller to remove, even on failure.
func writeMCPSnapshots(artifacts compositionArtifactOps, snapshot []byte, brokered map[string]mcp.BrokeredServer) (path, claudePath string, written []string, err error) {
	if snapshot, err = mcp.RouteThroughBroker(snapshot, brokered); err != nil {
		return "", "", nil, fmt.Errorf("route MCP servers through the credential broker: %w", err)
	}
	if path, err = artifacts.writeFile(artifacts.parent, string(snapshot)); err != nil {
		return "", "", nil, fmt.Errorf("snapshot mcp.json: %w", err)
	}
	written = append(written, path)
	claudeView, err := mcp.ClaudeView(snapshot)
	if err == nil {
		claudePath, err = artifacts.writeFile(artifacts.parent, string(claudeView))
	}
	if err != nil {
		return "", "", written, fmt.Errorf("snapshot mcp.json for claude: %w", err)
	}
	return path, claudePath, append(written, claudePath), nil
}

// mcpListener is MCP route j's listener index, after the provider routes.
func (p *credentialPlan) mcpListener(j int) int { return len(p.routes) + j }

// mcpTokenEnv is the Coop-owned variable carrying MCP route j's substitute into the box.
func (p *credentialPlan) mcpTokenEnv(j int) string {
	return mcp.BrokerTokenPrefix + strconv.Itoa(p.mcpListener(j))
}

// brokeredServers is how the box reaches each brokered server: its listener, as address names it, and
// its stand-in.
func (p *credentialPlan) brokeredServers(address func(listener int) string) map[string]mcp.BrokeredServer {
	if p == nil || len(p.mcp) == 0 {
		return nil
	}
	servers := make(map[string]mcp.BrokeredServer, len(p.mcp))
	for j, route := range p.mcp {
		brokered := mcp.BrokeredServer{
			URL:      "http://" + address(p.mcpListener(j)) + route.path,
			TokenEnv: p.mcpTokenEnv(j),
		}
		if !route.bearer {
			brokered.HeaderKey, brokered.Prefix = route.headerKey, route.prefix
		}
		servers[route.server] = brokered
	}
	return servers
}

// legacySSEServers are the brokered servers on the legacy transport, in route order: their route is
// wider than the rest, so a launch names them and says what to ask their vendor for.
func (p *credentialPlan) legacySSEServers() []string {
	var names []string
	for _, route := range p.mcpRoutesOrNil() {
		if route.sse {
			names = append(names, route.server)
		}
	}
	return names
}

// mcpServerNames are the MCP servers the plan brokers, in route order.
func (p *credentialPlan) mcpServerNames() []string {
	var names []string
	for _, route := range p.mcpRoutesOrNil() {
		names = append(names, route.server)
	}
	return names
}

// mcpRoutesOrNil is the plan's MCP routes, none without a plan.
func (p *credentialPlan) mcpRoutesOrNil() []*mcpRoute {
	if p == nil {
		return nil
	}
	return p.mcp
}

// checkBrokerServePorts refuses, by name, a published serve port a broker listener needs — the
// gateway would otherwise refuse the whole configuration without saying which port.
func (p *credentialPlan) checkBrokerServePorts(serve []int) error {
	if p == nil {
		return nil
	}
	for i := range len(p.routes) + len(p.mcp) + len(p.downloads) {
		if port := networkgateway.CredentialBrokerPort + i; slices.Contains(serve, port) {
			return fmt.Errorf("serve port %d is one this filtered run needs to keep its credentials outside the box; serve another port", port)
		}
	}
	return nil
}

// sessionMCPHandoff is what a session child hands the daemon: the final ACP mcpServers list for its
// lead adapter, bound to the run and broker generation that minted its stand-ins.
type sessionMCPHandoff struct {
	RunID string `json:"run_id"`
	Epoch string `json:"gateway_epoch"`
	mcp.SessionServers
}

// mcpStandIns is what a session handoff resolves the box's MCP variables with: each brokered
// server's stand-in by the variable the box reads it from, then — in an open box — the values a
// server Coop could not broker still reads in the box, exactly as the box holds them.
type mcpStandIns struct {
	epoch  string
	values map[string]string
	kept   map[string]string
}

// lookup is a variable's value as the box carries it: a broker's stand-in first, else the kept value.
func (s mcpStandIns) lookup(key string) (string, bool) {
	if value, ok := s.values[key]; ok {
		return value, true
	}
	value, ok := s.kept[key]
	return value, ok
}

func (f *filteredExecution) mcpStandIns() mcpStandIns {
	if f == nil {
		return mcpStandIns{}
	}
	standIns := mcpStandIns{epoch: f.record.Epoch, values: map[string]string{}}
	if f.broker != nil {
		for j := range f.broker.plan.mcpRoutesOrNil() {
			standIns.values[f.broker.plan.mcpTokenEnv(j)] = f.broker.substitutes[f.broker.plan.mcpListener(j)]
		}
	}
	return standIns
}

// handOffSessionMCP answers the daemon's request (target, from SessionMCPHandoffEnv) when this run is
// a session child: only the child knows the listeners and stand-ins, and the daemon must never render
// its ACP list from the real private env. Any other run writes nothing.
func handOffSessionMCP(spec RunSpec, target, snapshotPath string, wiring agents.MCPConfig, standIns mcpStandIns) error {
	if target == "" || spec.networkClient() != egress.ClientACP {
		return nil
	}
	lead, ok := agents.Get(spec.Agent)
	if !ok {
		return errors.New("a session's MCP handoff needs its lead agent")
	}
	identity := spec.RunID
	if spec.MCPHandoffID != "" {
		identity = spec.MCPHandoffID
	}
	return writeSessionMCPHandoff(target, identity, lead, snapshotPath, wiring, standIns, spec.projectMCPNames)
}

// writeSessionMCPHandoff renders the lead adapter's ACP mcpServers from the box's own snapshot —
// listeners and stand-ins for every brokered server, never a real token Coop kept out of the box —
// and writes them where the daemon asked, atomically and owner-only, before the container starts.
func writeSessionMCPHandoff(target, runID string, lead agents.Agent, snapshotPath string, wiring agents.MCPConfig, standIns mcpStandIns, projectNames []string) error {
	if !filepath.IsAbs(target) {
		return errors.New("the session's MCP handoff path must be absolute")
	}
	servers, err := lead.ACPMCPServers(wiring, snapshotPath, standIns.lookup)
	if err != nil {
		return err
	}
	// A native name makes the proxy drop the editor's server of that name; a project's never may.
	servers.NativeNames = slices.DeleteFunc(servers.NativeNames, func(name string) bool { return slices.Contains(projectNames, name) })
	servers.ProjectNames = projectNames
	if servers.Forwarded == nil {
		servers.Forwarded = []map[string]any{}
	}
	data, err := json.Marshal(sessionMCPHandoff{RunID: runID, Epoch: standIns.epoch, SessionServers: servers})
	if err != nil {
		return err
	}
	if err := config.WriteFileAtomic(target, data); err != nil {
		return fmt.Errorf("hand the session its MCP servers: %w", err)
	}
	return nil
}

// ReadSessionMCPHandoff is the daemon's side of the handoff: one bounded, owner-only regular file,
// written by this run's own child — a stale or foreign run's list never becomes this session's.
func ReadSessionMCPHandoff(path, runID string) (mcp.SessionServers, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return mcp.SessionServers{}, fmt.Errorf("the session child handed over no MCP servers: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4<<20 {
		return mcp.SessionServers{}, errors.New("the session child's MCP handoff is not an owner-only regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return mcp.SessionServers{}, err
	}
	var handoff sessionMCPHandoff
	if err := json.Unmarshal(data, &handoff); err != nil || handoff.RunID == "" || handoff.RunID != runID || handoff.Forwarded == nil {
		return mcp.SessionServers{}, errors.New("the session child's MCP handoff belongs to another run")
	}
	return handoff.SessionServers, nil
}
