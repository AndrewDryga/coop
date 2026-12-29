package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	mcpApprovePrompt   = "Run these MCP servers in this project's boxes?"
	mcpApproveApproved = "MCP servers approved"
)

// approveProjectMCP is coop approve's review of mcp:: each server's command line and environment,
// and which of them the person's own servers replace. It asks only when that differs from what was
// approved.
func approveProjectMCP(w io.Writer, repo string, cfg *config.Config, confirm func(string) bool) (int, error) {
	p, err := project.Load(repo)
	if err != nil || len(p.MCP) == 0 {
		return 0, nil // the network review reports a project.yaml that does not load
	}
	shared, native := box.ReviewMCPNames(cfg, repo)
	review, err := box.ReviewProjectMCP(repo, p, shared)
	if err != nil {
		return 1, err
	}
	if !review.Pending() {
		return 0, nil
	}
	writeProjectMCPReview(w, ui.For(os.Stderr), review, shared, native)
	if !confirm(mcpApprovePrompt) {
		ui.Note("MCP servers not approved.")
		return 1, nil
	}
	if err := review.Approve(); err != nil {
		return 1, err
	}
	ui.OK("%s", mcpApproveApproved)
	return 0, nil
}

func writeProjectMCPReview(w io.Writer, pal ui.Palette, review box.ProjectMCPReview, shared, native []string) {
	fmt.Fprintln(w, pal.Bold("MCP servers (mcp: in "+project.File+")"))
	nativeSkips := map[string]bool{}
	for _, name := range box.ClashingMCPNames(review.Servers, native) {
		nativeSkips[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(review.Servers)) {
		server := review.Servers[name]
		command := shellword.Join(append([]string{server.Command}, server.Args...))
		fmt.Fprintf(w, "  %s  %s\n", pal.Bold(ui.SafeInline(name)), ui.SafeInline(command))
		for _, variable := range slices.Sorted(maps.Keys(server.Env)) {
			fmt.Fprintf(w, "    env      %s=%s\n", variable, ui.SafeInline(server.Env[variable]))
		}
		switch {
		case slices.Contains(review.Skipped, name):
			fmt.Fprintf(w, "    skipped  your mcp.json has a server named %s\n", ui.SafeInline(name))
		case nativeSkips[name]:
			fmt.Fprintf(w, "    skipped when the selected agent already has a server named %s\n", ui.SafeInline(name))
		}
	}
	if len(shared) == 0 {
		// With no shared servers of the person's, these servers become the shared list, which
		// replaces each agent's own (see mcp-authority-projection).
		fmt.Fprintln(w, "  not used  the MCP servers in your Codex, Grok and Antigravity config, in this project's boxes")
	}
	fmt.Fprintln(w)
}
