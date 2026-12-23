package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

// approveGoldenDocument is a review with every section that existed before host files were added.
func approveGoldenDocument() approveReviewJSON {
	access := &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{{To: egress.Destination{Domain: "docs.example.com"}, Protocol: "tls", Ports: []int{443}}},
		Services: map[string]string{"db": "sha256:1"}, Secrets: map[string][]string{"TOKEN": {"GET api.example.com/v1"}}, Optional: []string{"TOKEN"},
		SSH: []networkstate.SSHGrant{{Host: "git.example.com", Port: 22}}}
	return approveReviewJSON{Version: approveDocumentVersion, Project: "/src/project", Pending: true, Why: "The request changed.",
		Approved: &approveAccessJSON{Mode: egress.None, Rules: []egress.Rule{}}, Approve: access,
		FileAccess: []string{"config/.ENV"}, FileAccessDisplay: []string{"config/.ENV"},
		Uses:         []approveUseJSON{{Name: "api", Repo: "github.com/acme/api", Location: "/src/api", LocationDisplay: "/src/api", Start: "never", InLoops: "shared", Ports: []approveUsePortJSON{{HostPort: 41000, Port: 5173}}}},
		MCP:          &approveMCPJSON{Servers: []approveMCPServerJSON{{Name: "docs", Command: "docs-mcp", Args: []string{"--stdio"}, Env: map[string]string{"A": "b"}, CommandLine: "docs-mcp --stdio", EnvDisplay: []string{"A=b"}}}, ReplacesAgentServers: true},
		SSHAfterYes:  []approveSSHAfterYesJSON{{Host: "git.example.com", Port: 22, UseKey: "SHA256:x", UseKeyDisplay: "SHA256:x", ReadHostKeys: true}},
		ServiceRules: &approveServiceRulesJSON{Add: []approveServiceRuleJSON{{Service: "db", Ports: []int{5432}}}, Services: map[string]string{"db": "sha256:1"}, TurnOff: "COOP_SERVICES=0"},
	}
}

// A review with no proposed host file is the document, byte for byte, and the digest it was before
// host files could be proposed: the file and the two digests below were made by the code before
// that change. A program that reads coop approve --json sees nothing new until a file waits.
func TestApproveReviewWithoutHostFilesIsUnchanged(t *testing.T) {
	doc := approveGoldenDocument()
	doc.Digest = approveReviewDigest(doc)
	if want := "e195b2de3343d7c22770c85f3ac00eaf255116867519571674806bbf8273192d"; doc.Digest != want {
		t.Errorf("digest = %s, want %s", doc.Digest, want)
	}
	if got, want := approveReviewDigest(approveReviewJSON{Project: "/src/project"}), "8e66fb822adfb6b090a9baa72579c5e1b47887d0e1907688bdf1a5e5fa486646"; got != want {
		t.Errorf("digest of an empty review = %s, want %s", got, want)
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/approve_review_before_host_files.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(body)+"\n" != string(want) {
		t.Errorf("document =\n%s\nwant\n%s", body, want)
	}
	// Proposed files are a review of their own: they are in the document and not in its digest.
	doc.HostFiles = &approveHostFilesJSON{Digest: "1", Changes: []approveHostFileJSON{{Path: ".claude/settings.json"}}}
	if approveReviewDigest(doc) != doc.Digest {
		t.Error("a proposed host file changed the digest of the access review")
	}
	if with, err := json.Marshal(doc); err != nil || !strings.Contains(string(with), `"host_files":{"digest":"1"`) {
		t.Errorf("the document lacks the host files: %s, %v", with, err)
	}
}
