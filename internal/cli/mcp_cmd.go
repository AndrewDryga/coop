package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

var mcpCommands = []string{"ls", "projects"}

// cmdMCP shows which projects get each server of the person's shared MCP file, and changes it. The
// servers themselves are the file's: this decides only who gets them.
func (a *app) cmdMCP(args []string) (int, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "ls":
		asJSON := len(rest) == 1 && rest[0] == "--json"
		if !asJSON && len(rest) != 0 {
			return 2, extraArgErr(rest[0], "coop mcp ls", "coop mcp ls [--json]", []string{"--json"})
		}
		return a.listMCP(asJSON)
	case "projects":
		return a.setMCPProjects(rest)
	default:
		return 2, ui.UnknownSubcommand("mcp", verb, mcpCommands)
	}
}

func (a *app) listMCP(asJSON bool) (int, error) {
	servers, err := box.MCPServersAccess(a.cfg)
	if err != nil {
		return -1, err
	}
	if asJSON {
		body, err := json.MarshalIndent(struct {
			Version int                   `json:"version"`
			Servers []box.MCPServerAccess `json:"servers"`
		}{1, servers}, "", "  ")
		if err != nil {
			return -1, err
		}
		fmt.Println(string(body))
		return 0, nil
	}
	if len(servers) == 0 {
		ui.Note("No shared MCP servers.\n\nAdd them to:\n  %s", ui.SafeInline(a.cfg.MCPFile))
		return 0, nil
	}
	width := 0
	for _, server := range servers {
		width = max(width, len(ui.SafeInline(server.Name)))
	}
	fmt.Println("MCP servers")
	for _, server := range servers {
		projects := "every project"
		if !server.All {
			projects = secretProjects(server.Projects)
		}
		fmt.Printf("  %s  %s\n", ui.PadRight(ui.SafeInline(server.Name), width), projects)
	}
	return 0, nil
}

func (a *app) setMCPProjects(args []string) (int, error) {
	const command, usage = "coop mcp projects", "coop mcp projects <server> (--all | --none | <folder>...)"
	options := []string{"--all", "--none"}
	name, all, none := "", false, false
	var folders []string
	for _, arg := range args {
		switch {
		case arg == "--all":
			all = true
		case arg == "--none":
			none = true
		case strings.HasPrefix(arg, "-"):
			return 2, ui.UnknownOptionAmong(arg, command, options)
		case name == "":
			name = arg
		default:
			folders = append(folders, arg)
		}
	}
	switch {
	case name == "":
		return 2, ui.MissingArgument("server name", command, usage)
	case !all && !none && len(folders) == 0:
		return 2, ui.MissingArgument("project folder", command, usage)
	case all && none || (all || none) && len(folders) != 0:
		return 2, &ui.UsageError{Headline: "Choose --all, --none or project folders", Rows: [][2]string{{"Usage:", usage}, {"Help:", "coop help mcp projects"}}}
	}
	projects := make([]string, 0, len(folders))
	for _, folder := range folders {
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			return 1, ui.CommandFailed("Cannot change who gets "+ui.SafeInline(name), ui.SafeInline(folder)+" is not a folder on this computer.", [2]string{"Servers:", "coop mcp"})
		}
		// A subfolder names the project it is in, as running coop there would.
		repo, ok, err := forkspace.RepositoryRoot(folder)
		if err != nil {
			return -1, err
		}
		if !ok {
			repo = folder
		}
		if repo, err = box.ResolveRepo(repo); err != nil {
			return -1, err
		}
		projects = append(projects, repo)
	}
	if err := box.SetMCPServerProjects(a.cfg, name, all, projects); err != nil {
		return 1, ui.CommandFailed("Cannot change who gets "+ui.SafeInline(name), sentence(err.Error()), [2]string{"Servers:", "coop mcp"})
	}
	names := make([]string, len(projects))
	for i, project := range projects {
		names[i] = ui.SafeInline(filepath.Base(project))
	}
	switch {
	case all:
		ui.OK("Every project gets %s", ui.SafeInline(name))
	case none:
		ui.OK("No project gets %s", ui.SafeInline(name))
	default:
		ui.OK("Only %s: %s", ui.Count(len(names), "project"), strings.Join(names, ", "))
	}
	ui.Note("\nRunning boxes keep their servers until they restart.")
	return 0, nil
}
