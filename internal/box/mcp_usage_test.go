package box

import (
	"context"
	"encoding/json"
	"net"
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

// An Apple box's broker counts requests in a folder that lasts as long as the box. It is in the run's
// own folder, so a killed run's goes with that; the system temp folder kept it.
func TestAppleMCPUsageFolderBelongsToTheRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tmp, parent := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	spec := RunSpec{Repo: secretStoreRepo(t)}
	plan := &credentialPlan{mcp: []*mcpRoute{{server: "sentry", upstream: "mcp.example.com", path: "/mcp",
		header: "authorization", headerKey: "Authorization", prefix: "Bearer ", bearer: true, variable: "TOKEN", token: "fixture-token"}}}
	runID := strings.Repeat("c", 32)
	open := &openBroker{plan: plan, runID: runID, epoch: strings.Repeat("d", 32), substitutes: []string{strings.Repeat("e", 64)}, usage: planMCPUsage(spec, plan, runID)}
	ctx, cancel := context.WithCancel(t.Context())
	bridge := &appleBridge{ctx: ctx, cancel: cancel, routes: map[byte]func(net.Conn){}}
	err := bridge.mcpListeners(map[string]any{}, open, nil, parent)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if filepath.Dir(open.dir) != parent {
		t.Errorf("the usage folder is %s, want it in the run folder %s", open.dir, parent)
	}
	cancel()
	bridge.workers.Wait()
	if err := open.closeUsage(); err != nil || exists(open.dir) {
		t.Fatalf("a finished run left its usage folder: %v", err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left in the temp folder: %v", left)
	}
}
