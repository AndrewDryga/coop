package box

import (
	"context"
	"strconv"
	"sync"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// mcpUsageFile records this machine's MCP requests beside its secrets' use, in the same shape: the
// requests co:op's broker accepted for each server, answered or not, and the ones it refused. One tool call can take
// several requests. A server the broker does not carry, such as a program in the box, has no count.
const mcpUsageFile = "mcp-usage.json"

// MCPUsage returns this machine's requests per MCP server; see SecretUsage. A shared server goes by
// its name, and one a project file declares by MCPUsageName.
func MCPUsage() map[string]SecretUse { return readUsage(mcpUsageFile) }

// MCPUsageName is the record's name for a server the project file in project declares: two projects
// may use one name for different servers. No shared server's name starts with a slash.
func MCPUsageName(project, server string) string { return project + "#" + server }

// mcpRunUsage is one run's MCP counts, from its plan until its broker stops. A nil one counts nothing.
type mcpRunUsage struct {
	brokerUsage
	cancel context.CancelFunc
	worker sync.WaitGroup
}

// planMCPUsage is what a run's MCP routes count toward. A controller job's servers are its
// controller's, so nothing is counted here.
func planMCPUsage(spec RunSpec, plan *credentialPlan, runID string) *mcpRunUsage {
	routes := plan.mcpRoutesOrNil()
	if spec.ControllerJob || len(routes) == 0 {
		return nil
	}
	ofProject := map[string]bool{}
	for _, name := range spec.projectMCPNames {
		ofProject[name] = true
	}
	names := make(map[string]string, len(routes))
	for j, route := range routes {
		name := route.server
		if ofProject[name] {
			project, err := secretProject(projectPolicyRepo(spec))
			if err != nil {
				continue
			}
			name = MCPUsageName(project, name)
		}
		names["mcp-"+strconv.Itoa(plan.mcpListener(j))] = name
	}
	return &mcpRunUsage{brokerUsage: brokerUsage{file: mcpUsageFile, runID: runID, names: names}}
}

// start follows the counts the broker writes to dir, and returns the mount that lets it.
func (u *mcpRunUsage) start(dir string) []string {
	if u == nil {
		return nil
	}
	u.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	u.cancel = cancel
	u.worker.Go(func() { u.follow(ctx) })
	return []string{"--mount", networkMount("bind", dir, networkgateway.MCPUsageDirectory, false)}
}

// close counts what the broker wrote last. A second close finds nothing new.
func (u *mcpRunUsage) close() {
	if u == nil || u.cancel == nil {
		return
	}
	u.cancel()
	u.worker.Wait()
	u.merge()
}
