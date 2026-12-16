package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// usesAndMCPProject is a consumer with an uses: dependency and mcp: servers, none approved, and a
// person whose shared MCP file has a server named playwright and whose Codex config has one named docs.
func usesAndMCPProject(t *testing.T) (a *app, consumer, producer string) {
	t.Helper()
	consumer, producer = usesPair(t, webUsesAPI+projectMCPYAML+"  docs:\n    command: docs-mcp\n")
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: consumer}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	if err := os.WriteFile(cfg.MCPFile, []byte(`{"mcpServers":{"playwright":{"command":"mine"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	codex := cfg.AgentProfileDir("codex", "")
	if err := os.MkdirAll(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte("[mcp_servers.Docs]\ncommand = \"mine\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &app{cfg: cfg}, consumer, producer
}

// dependenciesPending is what still waits for approval in coop approve's uses: and mcp: reviews.
func dependenciesPending(t *testing.T, a *app, repo string) []string {
	t.Helper()
	reviews, err := a.reviewProjectDependencies(context.Background(), repo)
	if err != nil || reviews.usesErr != nil {
		t.Fatal(err, reviews.usesErr)
	}
	return reviews.pending()
}

// --json shows the uses: and mcp: reviews a terminal asks before the network one, as values with what
// a terminal prints, and --yes saves both with a terminal's line for each.
func TestApproveJSONShowsAndYesSavesUsesAndMCP(t *testing.T) {
	a, consumer, producer := usesAndMCPProject(t)
	doc, fields := approveJSONRun(t, a)
	if fields["approve"] != nil || !doc.Pending || !validApproveDigest(doc.Digest) || doc.NeedsTerminal != "" {
		t.Fatalf("document %+v", doc)
	}
	host := project.HostPort(producer, 5173)
	wantUses := []approveUseJSON{{Name: "api", Repo: "github.com/acme/api", Location: producer, LocationDisplay: producer,
		Start: "never", InLoops: "shared", Ports: []approveUsePortJSON{{HostPort: host, Port: 5173}, {HostPort: project.HostPort(producer, 9000), Port: 9000}}}}
	if !reflect.DeepEqual(doc.Uses, wantUses) {
		t.Errorf("uses\n%+v\nwant\n%+v", doc.Uses, wantUses)
	}
	wantMCP := &approveMCPJSON{Servers: []approveMCPServerJSON{
		{Name: "db", Command: "db-mcp", Args: []string{"a b"}, CommandLine: "db-mcp 'a b'"},
		{Name: "docs", Command: "docs-mcp", CommandLine: "docs-mcp", Skipped: "agent"},
		{Name: "playwright", Command: "npx", Args: []string{"--no-install", "@playwright/mcp", "--headless"},
			Env: map[string]string{"PLAYWRIGHT_BROWSERS_PATH": "/ms-playwright"}, CommandLine: "npx --no-install @playwright/mcp --headless",
			EnvDisplay: []string{"PLAYWRIGHT_BROWSERS_PATH=/ms-playwright"}, Skipped: "shared"},
	}}
	if !reflect.DeepEqual(doc.MCP, wantMCP) {
		t.Errorf("mcp\n%+v\nwant\n%+v", doc.MCP, wantMCP)
	}

	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || out != "✓ "+usesApproveApproved+"\n✓ "+mcpApproveApproved+"\n" {
		t.Fatalf("--yes: code=%d err=%v printed\n%s", code, err, out)
	}
	if pending := dependenciesPending(t, a, consumer); len(pending) != 0 {
		t.Errorf("still pending after the yes: %q", pending)
	}
	if again, _ := approveJSONRun(t, a); again.Pending || again.Uses != nil || again.MCP != nil {
		t.Errorf("a saved review is still shown: %+v", again)
	}
}

// With no shared MCP servers, the project's replace each agent's own, and the review says so.
func TestApproveJSONSaysProjectServersReplaceTheAgentsOwn(t *testing.T) {
	repo := projectMCPRepo(t, projectMCPYAML)
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: repo}}
	if doc, _ := approveJSONRun(t, a); doc.MCP == nil || !doc.MCP.ReplacesAgentServers {
		t.Fatalf("mcp %+v", doc.MCP)
	}
}

// The digest covers the dependencies and servers: an edit after --json, or between --yes's own two
// reads, saves nothing.
func TestApproveYesRefusesAChangedUsesOrMCPReview(t *testing.T) {
	for _, tc := range []struct {
		name, edit string
		between    bool
	}{
		{"a server's variable", webUsesAPI + strings.Replace(projectMCPYAML, "/ms-playwright", "/opt/browsers", 1), false},
		{"a dependency's start policy", webUsesAPI + "    start: auto\n" + projectMCPYAML, false},
		{"a server added during --yes", webUsesAPI + projectMCPYAML + "  more:\n    command: more-mcp\n", true},
		{"a dependency's port during --yes", strings.Replace(webUsesAPI, "{9000.port}", "{api.port}", 1) + projectMCPYAML, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, consumer, _ := usesAndMCPProject(t)
			writeProjectYAML(t, consumer, webUsesAPI+projectMCPYAML)
			doc, _ := approveJSONRun(t, a)
			edit := func() { writeProjectYAML(t, consumer, tc.edit) }
			if tc.between {
				afterApprovePreview = edit
				t.Cleanup(func() { afterApprovePreview = nil })
			} else {
				edit()
			}
			code, out, err := approveYes(t, a, doc.Digest)
			if code != 1 || err == nil || !strings.Contains(err.Error(), "another digest") {
				t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
			}
			if pending := dependenciesPending(t, a, consumer); !reflect.DeepEqual(pending, []string{"uses", "mcp"}) {
				t.Errorf("pending after a refused yes: %q", pending)
			}
		})
	}
}

// One yes answers the network review and the mcp: one together.
func TestApproveYesSavesTheNetworkAndMCPReviewsTogether(t *testing.T) {
	a, _ := servicesProject(t, approveOtherRule+projectMCPYAML, "")
	doc, _ := approveJSONRun(t, a)
	if doc.Approve == nil || doc.MCP == nil {
		t.Fatalf("document %+v", doc)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n✓ "+mcpApproveApproved+"\n" {
		t.Fatalf("--yes: code=%d err=%v printed\n%s", code, err, out)
	}
	if again, _ := approveJSONRun(t, a); again.Pending {
		t.Errorf("still pending: %+v", again)
	}
}

// An access review keeps its digest when the project has no uses: or mcp: waiting.
func TestApproveDigestLeavesOutDependenciesWithNoneWaiting(t *testing.T) {
	doc := approveReviewJSON{Project: "/p", Approve: &approveAccessJSON{Mode: "filtered"}}
	before := approveReviewDigest(doc)
	doc.Uses, doc.MCP = approveProjectReviews{}.document()
	if after := approveReviewDigest(doc); after != before {
		t.Errorf("digest moved: %s, then %s", before, after)
	}
	doc.Uses = []approveUseJSON{{Name: "api"}}
	if approveReviewDigest(doc) == before {
		t.Error("the digest does not cover uses")
	}
}

// JSON cannot carry a location that is not valid UTF-8 exactly, so only a terminal answers it.
func TestApproveUsesLocationThatIsNotUTF8NeedsATerminal(t *testing.T) {
	doc := approveReviewJSON{Project: "/p", Uses: []approveUseJSON{{Name: "api", Location: "/src/\xffapi"}}, Pending: true}
	sealApproveReview(&doc)
	if !strings.Contains(doc.NeedsTerminal, "not valid UTF-8") {
		t.Errorf("needs_terminal %q", doc.NeedsTerminal)
	}
}

// coop status --json names the reviews that wait, and drops each once it is approved.
func TestStatusNamesUnapprovedUsesAndMCP(t *testing.T) {
	a, consumer, _ := usesAndMCPProject(t)
	a.rt, a.rtSet = runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, true
	if got := a.statusDocument(consumer).Unapproved; !reflect.DeepEqual(got, []string{"uses", "mcp"}) {
		t.Fatalf("unapproved = %q", got)
	}
	doc, _ := approveJSONRun(t, a)
	if code, out, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("--yes: code=%d err=%v printed\n%s", code, err, out)
	}
	if got := a.statusDocument(consumer).Unapproved; got != nil {
		t.Errorf("unapproved after the yes = %q", got)
	}
}

// A dependency that does not resolve is no approval, so it holds no other review up. --json, --yes and
// coop status --json each say it, as a terminal does after its questions.
func TestApproveReportsADependencyThatDoesNotResolve(t *testing.T) {
	a, consumer, _ := usesAndMCPProject(t)
	writeProjectYAML(t, consumer, strings.Replace(webUsesAPI, "../api", "../gone", 1)+"    start: auto\n"+projectMCPYAML)
	doc, _ := approveJSONRun(t, a)
	if doc.Uses != nil || doc.MCP == nil || !strings.Contains(doc.UsesProblem, "uses.api") {
		t.Fatalf("uses %+v, mcp %+v, uses_problem %q", doc.Uses, doc.MCP, doc.UsesProblem)
	}
	a.rt, a.rtSet = runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, true
	status := a.statusDocument(consumer)
	if !status.AutoServices || !reflect.DeepEqual(status.Unapproved, []string{"mcp"}) || !slices.ContainsFunc(status.Problems, func(p string) bool { return strings.HasPrefix(p, "uses: uses.api") }) {
		t.Fatalf("unapproved %q, problems %q", status.Unapproved, status.Problems)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || !strings.HasPrefix(out, "✓ "+mcpApproveApproved+"\n⚠ uses.api") {
		t.Fatalf("--yes: code=%d err=%v printed\n%s", code, err, out)
	}
}

func TestStatusShowsAutomaticStartsEvenAfterApproval(t *testing.T) {
	consumer, producer := approvedPair(t, "    start: auto\n")
	a := &app{cfg: &config.Config{RepoOverride: consumer}, rt: runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, rtSet: true}
	if status := a.statusDocument(consumer); status.DevServer || !status.AutoServices || !slices.Equal(status.AutoServiceProjects, []string{producer}) {
		t.Fatalf("approved dependency: auto=%t, projects=%v", status.AutoServices, status.AutoServiceProjects)
	}
	writeProjectYAML(t, consumer, webUsesAPI+"    start: auto\nserve:\n  command: sh .agent/web-dev.sh\n  ports: [{port: 3000, name: web}]\n")
	want := statusServePort{Host: project.HostPort(consumer, 3000), Port: 3000, Name: "web", Scheme: "http"}
	if status := a.statusDocument(consumer); !status.DevServer || !status.AutoServices || !slices.Equal(status.ServePorts, []statusServePort{want}) {
		t.Fatalf("dev server=%t, auto=%t, ports=%v", status.DevServer, status.AutoServices, status.ServePorts)
	}
	if err := box.SetUsesOverride(consumer, "api", "", "https://api.example.test"); err != nil {
		t.Fatal(err)
	}
	if a.statusDocument(consumer).AutoServices {
		t.Fatal("offered to start a remote service")
	}
	if err := box.SetUsesOverride(consumer, "api", "", ""); err != nil {
		t.Fatal(err)
	}
	writeProjectYAML(t, consumer, webUsesAPI+"    start: never\n")
	if a.statusDocument(consumer).AutoServices {
		t.Fatal("offered to start a manual dependency")
	}
}
