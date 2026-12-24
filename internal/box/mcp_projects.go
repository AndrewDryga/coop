package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/mcp"
)

// The MCP projects record names the projects that get a server of the shared MCP file. A server it
// does not name goes to every project. It lives in co:op's config root, beside the secret store,
// which no box mounts; a repository can never give itself a server.
const (
	mcpProjectsFile     = "mcp-projects.json"
	mcpProjectsVersion  = 1
	maxMCPProjectsBytes = 1 << 20
	maxMCPProjects      = 256 // of one server
)

type mcpProjectsRecord struct {
	Version int `json:"version"`
	// Servers is each limited server's project folders, as secretProject spells them, sorted. An
	// empty list gives the server to no project.
	Servers map[string][]string `json:"servers"`
}

// MCPServerAccess is one server of the shared file and the projects that get it.
type MCPServerAccess struct {
	Name     string   `json:"name"`
	All      bool     `json:"all"`      // every project gets it
	Projects []string `json:"projects"` // the ones that do when All is false
}

func mcpProjectsPath(cfg *config.Config) string { return filepath.Join(cfg.BoxHome, mcpProjectsFile) }

// readMCPProjects reads the record; without a file it names no server. One that cannot be read is an
// error, so a launch never gives a project a server the person took from it.
func readMCPProjects(cfg *config.Config) (map[string][]string, error) {
	path := mcpProjectsPath(cfg)
	var record mcpProjectsRecord
	if data, err := readSharingRecord(path, maxMCPProjectsBytes, &record); err != nil || data == nil {
		return nil, err
	}
	if record.Version != mcpProjectsVersion {
		return nil, fmt.Errorf("%s: version %d is not one this co:op reads", path, record.Version)
	}
	if record.Servers == nil {
		return nil, fmt.Errorf("%s has no list of servers", path)
	}
	for name, projects := range record.Servers {
		// null would read as "no entry" to a caller that tests the list.
		if projects == nil {
			return nil, fmt.Errorf("%s: %q has no list of projects", path, name)
		}
	}
	return record.Servers, nil
}

// readSharingRecord reads a record of what the person shares between projects into v, and returns its
// bytes; without a file they are nil. Anything it does not expect is an error.
func readSharingRecord(path string, limit int64, v any) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d MiB", path, limit>>20)
	}
	if err := mcp.RejectDuplicateJSONKeys(data); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// sharedProjects is folders as records name projects: sorted, each once.
func sharedProjects(what string, folders []string) ([]string, error) {
	projects := []string{}
	for _, folder := range folders {
		project, err := secretProject(folder)
		if err != nil {
			return nil, fmt.Errorf("%s is not a folder on this computer", folder)
		}
		projects = append(projects, project)
	}
	slices.Sort(projects)
	projects = slices.Compact(projects)
	if len(projects) > maxMCPProjects {
		return nil, fmt.Errorf("%s can be given to at most %d projects by name", what, maxMCPProjects)
	}
	return projects, nil
}

// SetMCPServerProjects gives a shared server to the projects in folders and to no other, or with all
// to every project.
func SetMCPServerProjects(cfg *config.Config, name string, all bool, folders []string) error {
	known, err := mcp.ServerNames(cfg.MCPFile)
	if err != nil {
		return err
	}
	if !slices.Contains(known, name) {
		return fmt.Errorf("no MCP server named %q is in %s", name, cfg.MCPFile)
	}
	projects, err := sharedProjects("an MCP server", folders)
	if err != nil {
		return err
	}
	return changeMCPProjects(cfg, func(servers map[string][]string) {
		if all {
			delete(servers, name)
			return
		}
		servers[name] = projects
	})
}

func changeMCPProjects(cfg *config.Config, change func(map[string][]string)) error {
	if err := config.EnsurePrivateDir(cfg.BoxHome); err != nil {
		return err
	}
	path := mcpProjectsPath(cfg)
	return config.WithLock(path, func() error {
		servers, err := readMCPProjects(cfg)
		if err != nil {
			return err
		}
		if servers == nil {
			servers = map[string][]string{}
		}
		change(servers)
		data, err := json.MarshalIndent(mcpProjectsRecord{Version: mcpProjectsVersion, Servers: servers}, "", "  ")
		if err != nil {
			return err
		}
		return config.WriteFileAtomicMode(path, append(data, '\n'), 0o600)
	})
}

// MCPServersAccess is every server of the shared file with the projects that get it, by name.
func MCPServersAccess(cfg *config.Config) ([]MCPServerAccess, error) {
	names, err := mcp.ServerNames(cfg.MCPFile)
	if err != nil {
		return nil, err
	}
	limited, err := readMCPProjects(cfg)
	if err != nil {
		return nil, err
	}
	out := make([]MCPServerAccess, 0, len(names))
	for _, name := range names {
		projects, some := limited[name]
		out = append(out, MCPServerAccess{Name: name, All: !some, Projects: append([]string{}, projects...)})
	}
	return out, nil
}

// mcpLimits says which shared servers repo does not get, nil when the record limits none. A
// controller job brings its own servers, and this computer's record decides nothing for it.
func mcpLimits(cfg *config.Config, spec RunSpec, repo string) (hidden func(name string) bool, err error) {
	if spec.ControllerJob {
		return nil, nil
	}
	limited, err := readMCPProjects(cfg)
	if err != nil || len(limited) == 0 {
		return nil, err
	}
	path := mcpProjectsPath(cfg)
	for _, mount := range mountedWritables(cfg, spec) {
		if pathContains(mount.Host, path) {
			return nil, fmt.Errorf("the box mounts %s, which holds %s", mount.Host, path)
		}
	}
	project, err := secretProject(repo)
	if err != nil && !spec.Login { // a sign-in may run outside any project, and then gets no limited server
		return nil, err
	}
	return func(name string) bool {
		projects, some := limited[name]
		return some && (project == "" || !slices.Contains(projects, project))
	}, nil
}

// mcpForProject leaves out of a shared snapshot the servers repo does not get. A snapshot that loses
// every server stays a snapshot, so the agent does not fall back to servers of its own config.
func mcpForProject(cfg *config.Config, spec RunSpec, repo string, snapshot []byte) ([]byte, error) {
	if len(snapshot) == 0 {
		return snapshot, nil
	}
	hidden, err := mcpLimits(cfg, spec, repo)
	if err != nil || hidden == nil {
		return snapshot, err
	}
	return mcp.WithoutServers(snapshot, hidden)
}

// hiddenMCPTokens are the variables only servers repo does not get read, which none of its boxes may
// carry. They come from the MCP files and not from what the box loads: a repository can turn MCP off
// for its loop, and that must not bring the tokens back.
func hiddenMCPTokens(cfg *config.Config, spec RunSpec, repo string) ([]string, error) {
	if !spec.Homes {
		return nil, nil // no env file to take them from
	}
	hidden, err := mcpLimits(cfg, spec, repo)
	if err != nil || hidden == nil {
		return nil, err
	}
	var names, still []string
	for _, file := range mcpTokenFiles(cfg) {
		source, err := resolveMCPSource(file, mcpSourceRoots(cfg, spec), true)
		if err != nil {
			return nil, err
		}
		picked, others, err := mcp.SplitCredentialNames(source, hidden)
		if err != nil {
			return nil, fmt.Errorf("mcp.json: %w", err)
		}
		names, still = append(names, picked...), append(still, others...)
	}
	slices.Sort(names)
	names = slices.DeleteFunc(slices.Compact(names), func(name string) bool { return slices.Contains(still, name) })
	for _, name := range names {
		if extraEnvAssigns(cfg.ExtraRunArgs, name) || extraEnvAssigns(spec.ExtraArgs, name) {
			return nil, fmt.Errorf("%s holds the token of an MCP server this project does not get, which cannot enter its box through -e", name)
		}
	}
	return names, nil
}
