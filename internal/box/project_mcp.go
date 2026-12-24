package box

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ProjectMCPReview compares a project's mcp: servers with what a person approved on this computer.
// The record sits with the uses: one, outside the repository, so a box cannot approve its own.
type ProjectMCPReview struct {
	Repo    string
	Servers map[string]project.MCPServer
	// Skipped are the servers the person's shared MCP file also names, whose own server runs instead.
	// They are part of what is approved: removing the person's server asks again.
	Skipped  []string
	Approved string // the approved digest, "" when never approved
}

// ReviewProjectMCP reads what was approved for repo's mcp: servers. shared is the names the person's
// shared MCP file defines.
func ReviewProjectMCP(repo string, p *project.Project, shared []string) (ProjectMCPReview, error) {
	state, err := loadUsesState(repo)
	if err != nil {
		return ProjectMCPReview{}, err
	}
	return ProjectMCPReview{Repo: repo, Servers: p.MCP, Skipped: ClashingMCPNames(p.MCP, shared), Approved: state.MCP}, nil
}

// Digest covers every server whole (its name, command, args and each env name and value) and which
// of them the person's own servers replace.
func (r ProjectMCPReview) Digest() string {
	body, _ := json.Marshal(struct { // map keys marshal sorted
		Servers map[string]project.MCPServer `json:"servers"`
		Skipped []string                     `json:"skipped"`
	}{r.Servers, r.Skipped})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Pending is whether the servers differ from the approved ones. A project with no mcp: asks for
// nothing.
func (r ProjectMCPReview) Pending() bool {
	return len(r.Servers) > 0 && r.Approved != r.Digest()
}

// Approve records the reviewed servers.
func (r ProjectMCPReview) Approve() error {
	state, err := loadUsesState(r.Repo)
	if err != nil {
		return err
	}
	state.MCP = r.Digest()
	return saveUsesState(state)
}

// PersonalMCPNames is the MCP server names the person configured: shared, in the shared MCP file,
// and native, in the own config of each agent that keeps one. A project server never takes one.
func PersonalMCPNames(cfg *config.Config) (shared, native []string) {
	return personalMCPNames(cfg, nil)
}

// ReviewMCPNames describes possible name conflicts for the current account
// and editor. The actual launch uses only the homes it selected.
func ReviewMCPNames(cfg *config.Config, repo string) (shared, native []string) {
	d, err := resolveHistory(repo)
	if err != nil {
		shared, _ = mcp.ServerNames(cfg.MCPFile)
		return shared, nil
	}
	return personalMCPNames(cfg, &d)
}

func personalMCPNames(cfg *config.Config, review *historyDomain) (shared, native []string) {
	shared, _ = mcp.ServerNames(cfg.MCPFile) // an unreadable shared file refuses the launch anyway
	for _, name := range agents.Names() {
		a, _ := agents.Get(name)
		filer, ok := a.(agents.NativeMCPFiler)
		if !ok {
			continue
		}
		if _, reviewed := a.(agents.ReviewedSettings); review != nil && reviewed {
			account := cfg.ActiveProfile(name)
			if !accountNameValid(account) {
				continue
			}
			for _, editor := range []bool{false, true} {
				h := personalRoleFolder(cfg, *review, name, account, editor).settings()
				if snapshot, err := h.read(); err == nil {
					path := filer.NativeMCPFile()
					native = append(native, mcp.NativeServerNamesFromBytes(path, snapshot.Files[filepath.Base(path)].Data)...)
				}
			}
			continue
		}
		if dir, err := cfg.AgentSettingsDir(name); err == nil && filepath.IsAbs(dir) {
			path := filepath.Join(dir, filer.NativeMCPFile())
			if body, selected := cfg.NativeSettings(name); selected {
				native = append(native, mcp.NativeServerNamesFromBytes(path, []byte(body))...)
			} else {
				native = append(native, mcp.NativeServerNames(path)...)
			}
		}
	}
	slices.Sort(native)
	return shared, slices.Compact(native)
}

// ClashingMCPNames is the project servers a name in names takes, compared as clients compare them.
func ClashingMCPNames(servers map[string]project.MCPServer, names []string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		if slices.ContainsFunc(names, func(other string) bool { return mcp.ClientName(other) == mcp.ClientName(name) }) {
			out = append(out, name)
		}
	}
	return out
}

// projectMCPForRun adds repo's approved mcp: servers to the run's snapshot, and names the ones it
// added. Like uses:, servers nobody approved are a warning, never a refused run: the box starts with
// the person's own servers. A run with MCP turned off (--no-mcp, loop.yaml mcp: false), a controller
// job and a handshake get none.
func projectMCPForRun(cfg *config.Config, spec RunSpec, repo string, p *project.Project, snapshot []byte) ([]byte, []string, error) {
	if len(p.MCP) == 0 || cfg.MCPFile == "" || spec.ControllerJob || spec.HandshakeOnly {
		return snapshot, nil, nil
	}
	shared, native := PersonalMCPNames(cfg)
	review, err := ReviewProjectMCP(repo, p, shared)
	switch {
	case err != nil:
		ui.Warn("mcp: %s; this run starts without the servers in %s", ui.SafeInline(firstErrorLine(err)), project.File)
		return snapshot, nil, nil
	case review.Pending():
		ui.Warn("mcp: the servers in %s are not approved for this checkout; this run starts without them. Review them: coop approve", project.File)
		return snapshot, nil, nil
	}
	servers := make(map[string]any, len(p.MCP))
	for name, server := range p.MCP {
		servers[name] = server
	}
	// The snapshot may lack a shared server this project does not get; its name still stays the person's.
	merged, skipped, err := mcp.AddProjectServers(snapshot, servers, slices.Concat(shared, native))
	if err != nil {
		return nil, nil, err
	}
	var added []string
	for _, name := range slices.Sorted(maps.Keys(p.MCP)) {
		if !slices.Contains(skipped, name) {
			added = append(added, name)
		}
	}
	return merged, added, nil
}
