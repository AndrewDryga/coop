package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// A run's MCP requests land in this machine's record under each server's name; a project's own server
// goes by its project, and a controller job's servers are not this machine's to count.
func TestMCPRunUsageCountsByServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := secretStoreRepo(t)
	project, err := SecretProject(repo)
	if err != nil {
		t.Fatal(err)
	}
	plan := &credentialPlan{mcp: []*mcpRoute{{server: "sentry"}, {server: "docs"}}}
	spec := RunSpec{Repo: repo, projectMCPNames: []string{"docs"}}
	runID := strings.Repeat("a", 32)
	usage := planMCPUsage(spec, plan, runID)
	dir, err := brokerUsageFolder(t.TempDir(), "usage")
	if err != nil {
		t.Fatal(err)
	}
	if mount := usage.start(dir); len(mount) != 2 || !strings.Contains(mount[1], networkgateway.MCPUsageDirectory) || strings.Contains(mount[1], "readonly") {
		t.Fatalf("mount = %q", mount)
	}
	data, _ := json.Marshal(networkgateway.NativeSecretUsage{Version: 1, RunID: runID, Secrets: map[string]networkgateway.SecretUsage{
		"mcp-0": {Uses: 3}, "mcp-1": {Uses: 1, Refused: 2}, "mcp-9": {Uses: 99}}})
	if err := os.WriteFile(filepath.Join(dir, networkgateway.NativeUsageFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
	usage.close()
	usage.close() // nothing new
	got := MCPUsage()
	if own := got[MCPUsageName(project, "docs")]; len(got) != 2 || got["sentry"].Uses != 3 || own.Uses != 1 || own.Refused != 2 {
		t.Fatalf("usage = %+v", got)
	}
	if len(SecretUsage()) != 0 {
		t.Fatal("MCP requests counted as secret use")
	}
	spec.ControllerJob = true
	if usage := planMCPUsage(spec, plan, runID); usage != nil || slices.Contains(usage.start(dir), "--mount") {
		t.Fatal("a controller job's servers were counted")
	}
}

// A broker's false numbers and future times cannot spoil the record.
func TestBrokerUsageRefusesFalseCounts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	runID, dir := strings.Repeat("b", 32), t.TempDir()
	usage := &brokerUsage{file: mcpUsageFile, runID: runID, dir: dir, names: map[string]string{"mcp-0": "sentry", "mcp-1": "docs"}}
	data, _ := json.Marshal(networkgateway.NativeSecretUsage{Version: 1, RunID: runID, Secrets: map[string]networkgateway.SecretUsage{
		"mcp-0": {Uses: 1<<63 - 1}, "mcp-1": {Uses: 1, LastUse: time.Now().Add(1000 * time.Hour)}}})
	if err := os.WriteFile(filepath.Join(dir, networkgateway.NativeUsageFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
	usage.merge()
	got := MCPUsage()
	if _, counted := got["sentry"]; counted || got["docs"].Uses != 1 || got["docs"].LastUse.After(time.Now()) {
		t.Fatalf("usage = %+v", got)
	}
}
