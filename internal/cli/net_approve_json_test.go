package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"golang.org/x/crypto/ssh/agent"
)

// approveJSONRun is coop approve --json: the document, and what it printed on stderr.
func approveJSONRun(t *testing.T, a *app, args ...string) (approveReviewJSON, map[string]any) {
	t.Helper()
	var code int
	var err error
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, err = a.cmdApprove(append([]string{"--json"}, args...)) })
	})
	if code != 0 || err != nil || stderr != "" {
		t.Fatalf("coop approve --json: code=%d err=%v stderr=%s", code, err, stderr)
	}
	var doc approveReviewJSON
	var fields map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}
	if err := json.Unmarshal([]byte(stdout), &fields); err != nil {
		t.Fatal(err)
	}
	return doc, fields
}

// approveYes is coop approve --digest <digest> --yes, with what it printed on stderr.
func approveYes(t *testing.T, a *app, digest string, args ...string) (int, string, error) {
	t.Helper()
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdApprove(append([]string{"--digest", digest, "--yes"}, args...)) })
	return code, out, err
}

func networkRoot(t *testing.T) string {
	t.Helper()
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func writeProjectFile(t *testing.T, repo, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// --json prints the review a terminal would ask about as values, with a digest, and creates nothing:
// no store, no owner key, no marker, not even on a first approval.
func TestApproveJSONPrintsTheReviewAndSavesNothing(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, "")
	before := directoryListing(t, networkRoot(t), repo)
	doc, fields := approveJSONRun(t, a)
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("--json wrote something:\n%s\nwas\n%s", after, before)
	}
	keys := slices.Sorted(maps.Keys(fields))
	if want := []string{"approve", "digest", "pending", "project", "version", "why"}; !slices.Equal(keys, want) {
		t.Errorf("fields %q, want %q", keys, want)
	}
	want := &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{
		{To: egress.Destination{Domain: "docs.example.com"}, Protocol: "tls", Ports: []int{443}}}}
	if doc.Version != approveDocumentVersion || doc.Project != repo || !doc.Pending || doc.Why == "" || doc.Approved != nil ||
		!reflect.DeepEqual(doc.Approve, want) || !validApproveDigest(doc.Digest) {
		t.Fatalf("document %+v, approve %+v", doc, doc.Approve)
	}
	// The same request prints the same digest.
	if again, _ := approveJSONRun(t, a); again.Digest != doc.Digest {
		t.Fatalf("digest moved with nothing changed: %s then %s", doc.Digest, again.Digest)
	}

	// With an approval saved, a new request shows it as what the yes replaces, and still writes nothing.
	if code, out, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("--yes: code=%d err=%v out=%s", code, err, out)
	}
	writeProjectFile(t, repo, approveOtherRule+"    - to: {domain: api.example.com}\n      protocol: tls\n      ports: [443]\n")
	before = directoryListing(t, networkRoot(t), repo)
	doc, _ = approveJSONRun(t, a)
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("--json wrote something:\n%s\nwas\n%s", after, before)
	}
	if !doc.Pending || !reflect.DeepEqual(doc.Approved, want) || len(doc.Approve.Rules) != 2 {
		t.Fatalf("approved %+v approve %+v", doc.Approved, doc.Approve)
	}
}

// --yes with the digest --json printed saves that review: the first approval included, though the real
// review creates the project's marker the read-only one did not. --json then has nothing pending.
func TestApproveYesSavesTheReviewItsDigestNames(t *testing.T) {
	a, repo := servicesProject(t, approveServiceRule, approveCompose)
	doc, _ := approveJSONRun(t, a)
	if len(doc.Approve.Services) != 1 || doc.Approve.Services["db"] == "" {
		t.Fatalf("the reviewed service definition is not in the review: %+v", doc.Approve)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n" {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil || !reflect.DeepEqual(approveAccess(access.Approval), doc.Approve) {
		t.Fatalf("saved %+v pending %v err %v, want %+v", access.Approval, access.Pending, err, doc.Approve)
	}
	if after, _ := approveJSONRun(t, a); after.Pending || after.Digest != "" || after.Approve != nil {
		t.Fatalf("after the yes: %+v", after)
	}
	// The digest of a review already saved names nothing pending.
	if code, _, err := approveYes(t, a, doc.Digest); code != 1 || err == nil || !strings.Contains(err.Error(), approveNothingPending) {
		t.Fatalf("a used digest: code=%d err=%v", code, err)
	}
}

const (
	approveNothingPending = "Nothing is pending for this project, so nothing was approved"
	approveOtherDigest    = "The pending review has another digest, so nothing was approved"
)

// A digest of an older review is refused before anything is created, and saves nothing.
func TestApproveYesRefusesAStaleDigest(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, "")
	doc, _ := approveJSONRun(t, a)
	writeProjectFile(t, repo, strings.Replace(approveOtherRule, "443", "8443", 1))
	before := directoryListing(t, networkRoot(t), repo)
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || out != "" {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if block := usageBlock(t, err); !strings.Contains(block, approveOtherDigest) || !strings.Contains(block, "See the review: coop approve --json") {
		t.Fatalf("refusal:\n%s", block)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused --yes wrote something:\n%s\nwas\n%s", after, before)
	}
}

// The project can change between the read-only check and the real review; the real review is checked
// against the digest too, so --yes saves nothing it did not show: no first-review marker is left, and an
// approval already saved stays as it was.
func TestApproveYesRefusesAReviewThatChangedWhileItLooked(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, "")
	doc, _ := approveJSONRun(t, a)
	afterApprovePreview = func() { writeProjectFile(t, repo, strings.Replace(approveOtherRule, "443", "8443", 1)) }
	t.Cleanup(func() { afterApprovePreview = nil })
	code, _, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || !strings.Contains(err.Error(), approveOtherDigest) {
		t.Fatalf("code=%d err=%v", code, err)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Approval != nil || access.Pending == nil {
		t.Fatalf("approval=%+v pending=%v err=%v, want nothing approved", access.Approval, access.Pending, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, networkstate.ProjectApprovalMarker)); !os.IsNotExist(err) {
		t.Fatalf("the declined first review left its marker: %v", err)
	}

	// With an approval saved, the same change leaves that approval as it was.
	afterApprovePreview = nil
	writeProjectFile(t, repo, approveOtherRule)
	doc, _ = approveJSONRun(t, a)
	if code, out, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("first approval: code=%d err=%v out=%s", code, err, out)
	}
	saved, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || saved.Approval == nil {
		t.Fatalf("first approval not saved: %v", err)
	}
	writeProjectFile(t, repo, approveOtherRule+"    - to: {domain: api.example.com}\n      protocol: tls\n      ports: [443]\n")
	doc, _ = approveJSONRun(t, a)
	afterApprovePreview = func() {
		writeProjectFile(t, repo, approveOtherRule+"    - to: {domain: evil.example.com}\n      protocol: tls\n      ports: [443]\n")
	}
	if code, _, err := approveYes(t, a, doc.Digest); code != 1 || err == nil || !strings.Contains(err.Error(), approveOtherDigest) {
		t.Fatalf("second change: code=%d err=%v", code, err)
	}
	access, err = box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || !reflect.DeepEqual(access.Approval, saved.Approval) {
		t.Fatalf("the saved approval moved: %+v, was %+v, err %v", access.Approval, saved.Approval, err)
	}
}

// With nothing pending, --json says so and has no digest, and --yes has nothing to save.
func TestApproveJSONWithNothingPending(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	before := directoryListing(t, networkRoot(t), repo)
	doc, fields := approveJSONRun(t, a)
	if len(fields) != 3 || doc.Version != approveDocumentVersion || doc.Project != repo || doc.Pending || doc.Digest != "" {
		t.Fatalf("nothing pending printed %v", fields)
	}
	code, _, err := approveYes(t, a, strings.Repeat("0", 64))
	if code != 1 || err == nil || !strings.Contains(err.Error(), approveNothingPending) {
		t.Fatalf("--yes with nothing pending: code=%d err=%v", code, err)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("it wrote something:\n%s\nwas\n%s", after, before)
	}
	// A network no filtered box joins has no rule to offer: what to change instead, and nothing pending.
	a, _ = servicesProject(t, "", "")
	a.cfg.ServicesNet = "shared"
	if doc, _ := approveJSONRun(t, a); doc.Pending || doc.Digest != "" || doc.ServiceRules == nil || len(doc.ServiceRules.Add) != 0 ||
		len(doc.ServiceRules.Paste) != 0 || doc.ServiceRules.TurnOff != "Unset COOP_SERVICES_NET, or set box.network: false in .agent/project.yaml" ||
		!strings.Contains(doc.ServicesNeedRules, "does not join the network COOP_SERVICES_NET names") {
		t.Fatalf("services network: %+v", doc)
	}
}

// With no access review pending, the rules coop approve offers for services that have none are the
// review: --json lists them with the definitions they pin and a digest, and writes nothing.
func TestApproveJSONOffersTheServiceRules(t *testing.T) {
	a, repo := servicesProject(t, "", "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n  api:\n    image: example/api:1\n    expose: [\"3000\", \"9229\"]\n")
	before := directoryListing(t, networkRoot(t), repo)
	doc, fields := approveJSONRun(t, a)
	want := []approveServiceRuleJSON{{Service: "api", Ports: []int{3000, 9229}}, {Service: "db", Ports: []int{5432}}}
	if !doc.Pending || doc.Approve != nil || doc.ServiceRules == nil || !reflect.DeepEqual(doc.ServiceRules.Add, want) ||
		len(doc.ServiceRules.Paste) != 0 || !validApproveDigest(doc.Digest) ||
		doc.ServiceRules.TurnOff != "To start without project services, set box.network: false." ||
		!strings.Contains(doc.ServicesNeedRules, "cannot start because filtered boxes reach project services") {
		t.Fatalf("printed %v", fields)
	}
	if got := slices.Sorted(maps.Keys(doc.ServiceRules.Services)); !slices.Equal(got, []string{"api", "db"}) {
		t.Fatalf("pinned definitions %v, want api and db", got)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("--json wrote something:\n%s\nwas\n%s", after, before)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agent", "project.yaml")); !os.IsNotExist(err) {
		t.Fatalf("--json wrote project.yaml: %v", err)
	}
	// The digest covers what a yes adds and the definitions it pins, and nothing a yes leaves alone.
	for name, change := range map[string]func(*approveReviewJSON){
		"port":       func(d *approveReviewJSON) { d.ServiceRules.Add[1].Ports = []int{5433} },
		"service":    func(d *approveReviewJSON) { d.ServiceRules.Add = d.ServiceRules.Add[:1] },
		"definition": func(d *approveReviewJSON) { d.ServiceRules.Services["db"] = strings.Repeat("3", 64) },
	} {
		again, _ := approveJSONRun(t, a)
		change(&again)
		if approveReviewDigest(again) == doc.Digest {
			t.Errorf("%s: the digest did not change", name)
		}
	}
	again, _ := approveJSONRun(t, a)
	again.ServiceRules.Paste = []approveServiceRuleJSON{{Service: "worker", Rule: "x"}}
	again.ServicesNeedRules, again.ServiceRules.TurnOff = "something else", "something else"
	if approveReviewDigest(again) != doc.Digest {
		t.Error("the digest moved, though a yes adds nothing for a service to paste")
	}
}

// --yes with the offer's digest does what yes at a terminal does: writes the offered rules and
// approves them, so the box starts, and nothing is left to review.
func TestApproveYesAddsTheOfferedServiceRules(t *testing.T) {
	a, repo := servicesProject(t, approveWithHistory, approveCompose)
	doc, _ := approveJSONRun(t, a)
	if doc.ServiceRules != nil {
		t.Fatalf("a pending rule is reviewed first, before any offer: %+v", doc.ServiceRules)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("approving the pending rule: code=%d err=%v", code, err)
	}
	doc, _ = approveJSONRun(t, a)
	if doc.ServiceRules == nil || !doc.Pending {
		t.Fatalf("the offer is the next review: %+v", doc)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || out != "✓ "+serviceRulesApproved+"\n" {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	const want = "# Why this project looks like this.\nbox:\n  # Reach the docs.\n  egress_rules:\n    - to: {domain: docs.example.com} # for the guide\n      protocol: tls\n      ports: [443]\n" +
		"    - to: {service: \"db\"}\n      protocol: tcp\n      ports: [5432]\n\n  # Limits.\n  memory: 4g\n"
	if got, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); string(got) != want {
		t.Errorf("project.yaml =\n%s\nwant\n%s", got, want)
	}
	if refusal, err := box.ProjectServicesRefusal(t.Context(), a.cfg, repo); err != nil || refusal != nil {
		t.Fatalf("the box is still refused: %v, %v", refusal, err)
	}
	if doc, fields := approveJSONRun(t, a); doc.Pending || doc.Digest != "" {
		t.Fatalf("something is still pending: %v", fields)
	}
}

// An offer that changed after --json, here a definition, refuses the old digest and writes nothing.
func TestApproveYesRefusesAChangedServiceRulesOffer(t *testing.T) {
	a, repo := servicesProject(t, "", approveCompose)
	doc, _ := approveJSONRun(t, a)
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  db:\n    image: postgres:19\n    expose: [\"5432\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := directoryListing(t, networkRoot(t), repo)
	code, _, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "another digest") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agent", "project.yaml")); !os.IsNotExist(err) {
		t.Fatalf("a refused yes wrote project.yaml: %v", err)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused yes saved something:\n%s\nwas\n%s", after, before)
	}
}

// A project.yaml edit made after the digest was checked is never approved with the offered rules: the
// yes refuses, as at a terminal, and the added rules wait for their own review.
func TestApproveYesNeverSavesAnEditBeyondTheOffer(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", approveCompose)
	doc, _ := approveJSONRun(t, a)
	afterApprovePreview = func() {
		writeProjectFile(t, repo, "box:\n  egress: filtered\n  secrets:\n    GH_TOKEN:\n      - GET https://api.github.com/user\n")
	}
	t.Cleanup(func() { afterApprovePreview = nil })
	code, _, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "box.secrets changed after that question, so nothing was approved") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Approval != nil {
		t.Fatalf("approval = %+v, %v; want none", access.Approval, err)
	}
}

// A Compose edit after the digest was checked, here a new port, is never approved with the offer: the
// definition the yes would save is not the one the offer pinned.
func TestApproveYesNeverSavesAComposeEditBeyondTheOffer(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", approveCompose)
	doc, _ := approveJSONRun(t, a)
	afterApprovePreview = func() {
		if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  db:\n    image: postgres:18\n    expose: [\"5432\", \"6432\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { afterApprovePreview = nil })
	code, _, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || !strings.Contains(err.Error(), `Compose service "db" changed after that question, so nothing was approved`) {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Approval != nil {
		t.Fatalf("approval = %+v, %v; want none", access.Approval, err)
	}
}

// The offer carries the approval its yes adds the rules to, so the digest covers it, and it works the
// same with --case-exposure when no file access is pending.
func TestApproveOfferCoversTheApprovalItExtends(t *testing.T) {
	a, _ := servicesProject(t, approveOtherRule, approveCompose)
	doc, _ := approveJSONRun(t, a)
	if code, _, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("approving the domain rule: code=%d err=%v", code, err)
	}
	doc, _ = approveJSONRun(t, a, "--case-exposure")
	if doc.ServiceRules == nil || doc.Approved == nil || len(doc.Approved.Rules) != 1 || doc.Approved.Rules[0].To.Domain != "docs.example.com" {
		t.Fatalf("the offer does not name the approval it extends: %+v", doc.Approved)
	}
	changed := doc
	changed.Approved = &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{}}
	if approveReviewDigest(changed) == doc.Digest {
		t.Fatal("the digest does not cover the approval the rules are added to")
	}
	if code, out, err := approveYes(t, a, doc.Digest, "--case-exposure"); code != 0 || err != nil || out != "✓ "+serviceRulesApproved+"\n" {
		t.Fatalf("--case-exposure: code=%d err=%v printed\n%s", code, err, out)
	}
}

// A project path JSON cannot carry exactly makes the offer a terminal's, as it does an access review.
func TestApproveOfferForAProjectPathThatIsNotUTF8NeedsATerminal(t *testing.T) {
	a, repo := servicesProject(t, "", approveCompose)
	services, err := box.ProjectServicesRefusal(t.Context(), a.cfg, repo)
	if err != nil || services == nil {
		t.Fatalf("no offer: %v, %v", services, err)
	}
	doc := approveReviewJSON{Version: approveDocumentVersion, Project: "/src/\xffshop"}
	offerServiceRulesDocument(&doc, services, nil)
	if !doc.Pending || !strings.Contains(doc.NeedsTerminal, "is not valid UTF-8") || approveAnswerable(doc, doc.Digest, false) == nil {
		t.Fatalf("pending=%v needs_terminal=%q", doc.Pending, doc.NeedsTerminal)
	}
}

// A service whose port Coop cannot tell gets no rule: the offer names it with the rule to paste, and
// with nothing to add there is no review to answer.
func TestApproveJSONLeavesAServiceWithNoPortToAPerson(t *testing.T) {
	a, _ := servicesProject(t, "", "services:\n  worker:\n    image: example/worker:1\n")
	doc, fields := approveJSONRun(t, a)
	if doc.Pending || doc.Digest != "" || doc.ServiceRules == nil || len(doc.ServiceRules.Add) != 0 || doc.ServiceRules.Services != nil ||
		len(doc.ServiceRules.Paste) != 1 || doc.ServiceRules.Paste[0].Service != "worker" ||
		doc.ServiceRules.Paste[0].Rule != "    - to: {service: \"worker\"}\n      protocol: tcp\n      ports: [<port>]" {
		t.Fatalf("printed %v", fields)
	}
	if code, _, err := approveYes(t, a, strings.Repeat("0", 64)); code != 1 || err == nil || !strings.Contains(err.Error(), approveNothingPending) {
		t.Fatalf("--yes with only a rule to paste: code=%d err=%v", code, err)
	}
}

func TestApproveDigestOptionsAreUsageErrors(t *testing.T) {
	a := &app{}
	digest := strings.Repeat("a", 64)
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--yes"}, `Option "--yes" needs "--digest" in "coop approve"`},
		{[]string{"--digest", digest}, `Option "--digest" needs "--yes" in "coop approve"`},
		{[]string{"--digest=" + digest}, `Option "--digest" needs "--yes" in "coop approve"`},
		{[]string{"--json", "--yes"}, `Cannot combine "--json" and "--yes"`},
		{[]string{"--json", "--digest", digest}, `Cannot combine "--json" and "--digest"`},
		{[]string{"--digest"}, `Missing value for "--digest"`},
		{[]string{"--digest", "--yes"}, `Missing value for "--digest"`},
		{[]string{"--digest", "ABC", "--yes"}, `Invalid value "ABC" for "--digest"`},
		{[]string{"--digest", strings.Repeat("A", 64), "--yes"}, `Invalid value`},
		{[]string{"--json", "--json"}, `Option "--json" can only be used once`},
		{[]string{"--yes", "--yes", "--digest", digest}, `Option "--yes" can only be used once`},
		{[]string{"--digest", digest, "--digest", digest, "--yes"}, `Option "--digest" can only be used once`},
		{[]string{"--json=true"}, `Unknown option`},
	} {
		code, err := a.cmdApprove(test.args)
		if code != 2 || err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("cmdApprove(%q) = (%d, %v), want exit 2 with %q", test.args, code, err, test.want)
		}
	}
}

// One review has one digest whatever order its maps were built in, and a change to anything a yes
// saves gives another. What only explains the review does not move it.
func TestApproveDigestCoversEverythingAYesSaves(t *testing.T) {
	hostKey := networkstate.HostKeyLine(newHostKey(t))
	base := func() approveReviewJSON {
		return approveReviewJSON{Version: 1, Project: "/src/shop", Pending: true,
			Approved: &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{}},
			Approve: &approveAccessJSON{Mode: egress.Filtered,
				Rules:    []egress.Rule{{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}},
				Services: map[string]string{"db": strings.Repeat("1", 64), "cache": strings.Repeat("2", 64)},
				Secrets:  map[string][]string{"GITHUB_TOKEN": {"GET https://api.github.com/repos/**"}, "NPM": {"GET https://registry.npmjs.org/**"}},
				SSH: []networkstate.SSHGrant{{Host: "github.com", Port: 22, User: "git", UseKey: testSSHKeyA.Fingerprint,
					HostKeys: []string{hostKey}}}},
			FileAccess: []string{"credentials.json"}}
	}
	digest := approveReviewDigest(base())
	if !validApproveDigest(digest) || approveReviewDigest(base()) != digest {
		t.Fatalf("not one stable digest: %s", digest)
	}
	for name, change := range map[string]func(*approveReviewJSON){
		"project":            func(d *approveReviewJSON) { d.Project = "/src/other" },
		"no approval before": func(d *approveReviewJSON) { d.Approved = nil },
		"approved mode":      func(d *approveReviewJSON) { d.Approved.Mode = egress.Open },
		"approved rule": func(d *approveReviewJSON) {
			d.Approved.Rules = []egress.Rule{{To: egress.Destination{Domain: "a.example.com"}, Protocol: "tls", Ports: []int{443}}}
		},
		"mode":          func(d *approveReviewJSON) { d.Approve.Mode = egress.Open },
		"rule port":     func(d *approveReviewJSON) { d.Approve.Rules[0].Ports = []int{5433} },
		"rule protocol": func(d *approveReviewJSON) { d.Approve.Rules[0].Protocol = "tls" },
		"service":       func(d *approveReviewJSON) { d.Approve.Services["db"] = strings.Repeat("3", 64) },
		"dependency":    func(d *approveReviewJSON) { delete(d.Approve.Services, "cache") },
		"secret line":   func(d *approveReviewJSON) { d.Approve.Secrets["NPM"] = []string{"PUT https://registry.npmjs.org/**"} },
		"secret name": func(d *approveReviewJSON) {
			d.Approve.Secrets["NPM_TOKEN"] = d.Approve.Secrets["NPM"]
			delete(d.Approve.Secrets, "NPM")
		},
		"secret optional": func(d *approveReviewJSON) { d.Approve.Optional = []string{"NPM"} },
		"ssh user":        func(d *approveReviewJSON) { d.Approve.SSH[0].User = "deploy" },
		"ssh port":        func(d *approveReviewJSON) { d.Approve.SSH[0].Port = 2222 },
		"ssh client key":  func(d *approveReviewJSON) { d.Approve.SSH[0].UseKey = testSSHKeyB.Fingerprint },
		"ssh host keys": func(d *approveReviewJSON) {
			d.Approve.SSH[0].HostKeys = []string{networkstate.HostKeyLine(newHostKey(t))}
		},
		"ssh host gone":  func(d *approveReviewJSON) { d.Approve.SSH = nil },
		"no network":     func(d *approveReviewJSON) { d.Approve = nil },
		"file access":    func(d *approveReviewJSON) { d.FileAccess = append(d.FileAccess, ".env") },
		"no file access": func(d *approveReviewJSON) { d.FileAccess = nil },
	} {
		doc := base()
		change(&doc)
		if approveReviewDigest(doc) == digest {
			t.Errorf("%s: the digest did not change", name)
		}
	}
	for name, change := range map[string]func(*approveReviewJSON){
		"why":            func(d *approveReviewJSON) { d.Why = "Something else." },
		"needs terminal": func(d *approveReviewJSON) { d.NeedsTerminal = "coop approve reads the host keys." },
		"not approved":   func(d *approveReviewJSON) { d.SSHNotApproved = []approveSSHHostJSON{{Host: "x.example.com", Port: 22}} },
	} {
		doc := base()
		change(&doc)
		if approveReviewDigest(doc) != digest {
			t.Errorf("%s: the digest moved, though a yes saves nothing of it", name)
		}
	}
}

// A review's digest is the value it had before the service rules offer was added to the document: a
// program holding a digest from an earlier coop still saves the same review. The value was computed
// with the code at 8b16de5c0.
func TestApproveDigestOfAnAccessReviewIsUnchanged(t *testing.T) {
	doc := approveReviewJSON{Version: approveDocumentVersion, Project: "/src/shop", Pending: true,
		Approved: &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{}},
		Approve: &approveAccessJSON{Mode: egress.Filtered,
			Rules:    []egress.Rule{{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}},
			Services: map[string]string{"db": strings.Repeat("1", 64)},
			Secrets:  map[string][]string{"NPM": {"GET https://registry.npmjs.org/**"}},
			SSH: []networkstate.SSHGrant{{Host: "github.com", Port: 22, User: "git", UseKey: "SHA256:abc",
				HostKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGolden"}}}},
		FileAccess: []string{"credentials.json"}}
	if got := approveReviewDigest(doc); got != "0e7f015b6f679e0d95058d6ed9e5271c62c0dc1c2a9a4c3be3ea301b40a920c7" {
		t.Fatalf("digest %s; an access review's digest changed value", got)
	}
}

// Every field of a saved network approval is either in the reviewed document, and so in its digest, or
// identity Coop fills in itself; features come from provider rules, which coop approve refuses, so they
// are always empty there. A new field fails here until the document carries it.
func TestApproveDocumentCarriesEveryApprovalField(t *testing.T) {
	identity := map[string]bool{"version": true, "project_id": true, "project_anchor": true, "features": true}
	document := map[string]string{"posture": "mode", "envelope": "rules", "services": "services", "secrets": "secrets", "optional_secrets": "optional_secrets", "ssh": "ssh"}
	carried := map[string]bool{}
	access := reflect.TypeFor[approveAccessJSON]()
	for i := range access.NumField() {
		carried[strings.Split(access.Field(i).Tag.Get("json"), ",")[0]] = true
	}
	approval := reflect.TypeFor[networkstate.Approval]()
	for i := range approval.NumField() {
		name := strings.Split(approval.Field(i).Tag.Get("json"), ",")[0]
		if identity[name] {
			continue
		}
		if field, ok := document[name]; !ok || !carried[field] {
			t.Errorf("networkstate.Approval.%s (%q) is saved by a yes but not in coop approve --json", approval.Field(i).Name, name)
		}
	}
}

// A new box.ssh host's keys are read from the server only after the yes, so no digest covers them:
// --json says a terminal is needed, and --yes refuses that review and saves nothing.
func TestApproveYesRefusesSSHQuestionsAfterTheYes(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	a, repo := servicesProject(t, "box:\n  ssh:\n    - host: git.example.com\n      key: "+testSSHKeyA.Fingerprint+"\n", "")
	before := directoryListing(t, networkRoot(t), repo)
	doc, _ := approveJSONRun(t, a)
	const want = "coop approve reads the host keys of git.example.com:22 from the server after the yes and asks you to trust them."
	if !doc.Pending || doc.NeedsTerminal != want || !validApproveDigest(doc.Digest) || len(doc.Approve.SSH) != 0 {
		t.Fatalf("document %+v", doc)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 1 || err == nil || out != "" {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if block := usageBlock(t, err); !strings.Contains(block, "This review needs a terminal, so nothing was approved") ||
		!strings.Contains(block, want) || !strings.Contains(block, "coop approve") {
		t.Fatalf("refusal:\n%s", block)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused --yes wrote something:\n%s\nwas\n%s", after, before)
	}
}

// A box.ssh host with no client key asks nothing after the yes: it stays out of the approval, as at a
// terminal, and --json and the closing line both name it.
func TestApproveYesLeavesOutAnSSHHostWithNoKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	a, repo := servicesProject(t, approveOtherRule+"  ssh:\n    - host: git.example.com\n", "")
	doc, _ := approveJSONRun(t, a)
	if doc.NeedsTerminal != "" || len(doc.SSHNotApproved) != 1 || doc.SSHNotApproved[0].Host != "git.example.com" ||
		doc.SSHNotApproved[0].Port != 22 || !strings.Contains(doc.SSHNotApproved[0].Reason, "names no key") {
		t.Fatalf("document %+v", doc)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if want := "⚠ Approved, except SSH to git.example.com:22, which needs key: in .agent/project.yaml. Runs stop until you approve it.\n"; code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Approval == nil || len(access.Approval.SSH) != 0 || len(access.Approval.Envelope) != 1 {
		t.Fatalf("saved %+v err %v", access.Approval, err)
	}
}

// A box.ssh host whose host keys the approval already pins asks nothing after the yes, so its grant is
// in the review and its digest, and --yes saves it as shown.
func TestApproveYesSavesAnSSHHostAlreadyPinned(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	sshEntry := "  ssh:\n    - host: git.example.com\n      key: " + testSSHKeyA.Fingerprint + "\n"
	a, repo := servicesProject(t, "box:\n"+sshEntry, "")
	store, err := networkstate.Open(networkRoot(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	grant := networkstate.SSHGrant{Host: "git.example.com", Port: 22, Key: testSSHKeyA.Fingerprint, UseKey: testSSHKeyA.Fingerprint,
		HostKeys: []string{networkstate.HostKeyLine(newHostKey(t))}}
	review, err := store.ReviewApproval(repo, egress.Filtered, nil, nil, nil, nil, []networkstate.SSHGrant{grant})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), repo, egress.Filtered, nil, nil, nil, nil, []networkstate.SSHGrant{grant}, review.Digest); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, repo, approveOtherRule+sshEntry)
	doc, _ := approveJSONRun(t, a)
	if doc.NeedsTerminal != "" || len(doc.Approve.SSH) != 1 || !reflect.DeepEqual(doc.Approve.SSH[0], grant) {
		t.Fatalf("document %+v", doc.Approve)
	}
	if code, out, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil || !reflect.DeepEqual(access.Approval.SSH, []networkstate.SSHGrant{grant}) {
		t.Fatalf("saved %+v pending %v err %v", access.Approval, access.Pending, err)
	}
}

// File access is part of the review with --case-exposure, and its digest: a digest printed without it
// does not approve file access, and the right one saves exactly the paths shown.
func TestApproveYesCoversFileAccess(t *testing.T) {
	netHostFixture(t)
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := netFixtureProject(t)
	if err := os.WriteFile(filepath.Join(repo, "credentials.json"), []byte("inert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
		t.Skip("requires a disk that folds case")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	doc, _ := approveJSONRun(t, a, "--case-exposure")
	if !doc.Pending || doc.Approve != nil || !slices.Equal(doc.FileAccess, []string{"credentials.json"}) ||
		!slices.Equal(doc.FileAccessDisplay, doc.FileAccess) {
		t.Fatalf("document %+v", doc)
	}
	if plain, _ := approveJSONRun(t, a); plain.Pending {
		t.Fatalf("plain --json reviews file access: %+v", plain)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code != 1 || err == nil {
		t.Fatalf("a file access digest without --case-exposure: code=%d err=%v", code, err)
	}
	if pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json"}); len(pending) != 1 {
		t.Fatal("file access saved without --case-exposure")
	}
	code, out, err := approveYes(t, a, doc.Digest, "--case-exposure")
	if code != 0 || err != nil || out != "✓ "+netCaseExposureApproved+"\n" {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json"}); len(pending) != 0 {
		t.Fatal(pending)
	}

	// Network access and a new path in one review: one digest covers both, and one yes saves both.
	if err := os.WriteFile(filepath.Join(repo, "production-secret.pem"), []byte("inert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, repo, approveOtherRule)
	doc, _ = approveJSONRun(t, a, "--case-exposure")
	if doc.Approve == nil || !slices.Equal(doc.FileAccess, []string{"credentials.json", "production-secret.pem"}) {
		t.Fatalf("document %+v", doc)
	}
	if plain, _ := approveJSONRun(t, a); plain.Digest == doc.Digest || plain.FileAccess != nil {
		t.Fatalf("plain --json has the file access review's digest: %+v", plain)
	}
	if code, _, err := approveYes(t, a, strings.Repeat("0", 64), "--case-exposure"); code != 1 ||
		!strings.Contains(usageBlock(t, err), "See the review: coop approve --case-exposure --json") {
		t.Fatalf("a stale digest with --case-exposure: code=%d err=%v", code, err)
	}
	if code, out, err := approveYes(t, a, doc.Digest, "--case-exposure"); code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n" {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if pending := box.UnapprovedCaseExposures(repo, doc.FileAccess); len(pending) != 0 {
		t.Fatal(pending)
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Pending != nil || access.Approval == nil {
		t.Fatalf("network access not saved: pending %v err %v", access.Pending, err)
	}
}

// fileAccessReview is the document of a project with no network request and these file access paths
// pending. The paths are handed in, since a disk that folds case may refuse to name a file this way.
func fileAccessReview(t *testing.T, paths ...string) approveReviewJSON {
	t.Helper()
	a, repo := servicesProject(t, "", "")
	review, err := box.PreviewProjectNetwork(a.cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	return approveReviewDocument(review, &box.CaseExposureReview{Paths: paths, Pending: paths}, approveProjectReviews{})
}

// file_access is the paths as a yes saves them; file_access_display is what the terminal prints, with
// the characters that hide or reorder text written as codes, for a program to show instead.
func TestApproveJSONShowsFileAccessAsTheTerminalDoes(t *testing.T) {
	paths := []string{"\u202Evne.env", "w\u200Beb.env"}
	doc := fileAccessReview(t, paths...)
	if want := []string{`\u202Evne.env`, `w\u200Beb.env`}; !slices.Equal(doc.FileAccess, paths) || !slices.Equal(doc.FileAccessDisplay, want) {
		t.Fatalf("file_access %q, file_access_display %q, want %q", doc.FileAccess, doc.FileAccessDisplay, want)
	}
	if doc.NeedsTerminal != "" || approveAnswerable(doc, doc.Digest, true) != nil {
		t.Fatalf("a valid UTF-8 path needs a terminal: %+v", doc)
	}
	shown := doc
	shown.FileAccessDisplay = []string{"other.env"}
	if approveReviewDigest(shown) != doc.Digest {
		t.Fatal("file_access_display moved the digest, though a yes saves file_access")
	}
}

// JSON writes every invalid UTF-8 byte as U+FFFD, so "\xff.env" and "\xfe.env" print alike and share a
// digest while a yes would save different bytes. --json says so, and --yes refuses either review.
func TestApproveYesRefusesAPathThatIsNotUTF8(t *testing.T) {
	ff, fe := fileAccessReview(t, "\xff.env"), fileAccessReview(t, "\xfe.env")
	const want = `The path "\xff.env" is not valid UTF-8, so JSON cannot carry it exactly.`
	if !ff.Pending || ff.NeedsTerminal != want {
		t.Fatalf("needs_terminal %q, want %q", ff.NeedsTerminal, want)
	}
	for _, doc := range []approveReviewJSON{ff, fe} {
		err := approveAnswerable(doc, doc.Digest, true)
		if block := usageBlock(t, err); !strings.Contains(block, "This review needs a terminal, so nothing was approved") ||
			!strings.Contains(block, "Approve it: coop approve --case-exposure") {
			t.Fatalf("refusal:\n%s", block)
		}
	}
	two := fileAccessReview(t, "ok.env", "\xff.env", "\xfe.env")
	if want := `The paths "\xff.env" and "\xfe.env" are not valid UTF-8, so JSON cannot carry them exactly.`; two.NeedsTerminal != want {
		t.Fatalf("needs_terminal %q, want %q", two.NeedsTerminal, want)
	}
}

// --yes saves only the access it reviewed, so a box still stuck on service rules gets the terminal's
// warning; the offer to add them is a review of its own (TestApproveYesAddsTheOfferedServiceRules).
func TestApproveYesSavesOnlyTheReviewBeforeTheServiceRulesOffer(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, approveCompose)
	doc, _ := approveJSONRun(t, a)
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 0 || err != nil || !strings.HasPrefix(out, "✓ "+netApproveApproved+"\n\n⚠ This project's box cannot start because filtered boxes reach project services") ||
		!strings.Contains(out, "Or run coop approve in a terminal, which offers to add them for you.") {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); string(got) != approveOtherRule {
		t.Fatalf("--yes wrote project.yaml:\n%s", got)
	}
}

// An approved client key the SSH agent no longer holds, with one other key in the agent, is a question
// the terminal asks after the yes: --yes refuses it and saves nothing.
func TestApproveYesRefusesAClientKeyToReplace(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "coop-approve-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	keyring := agent.NewKeyring()
	_, held, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyring.Add(agent.AddedKey{PrivateKey: held, Comment: "new-laptop"}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(sockDir, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn); _ = conn.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", listener.Addr().String())

	a, repo := servicesProject(t, "box:\n  ssh:\n    - host: git.example.com\n", "")
	store, err := networkstate.Open(networkRoot(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gone := []networkstate.SSHGrant{{Host: "git.example.com", Port: 22, UseKey: testSSHKeyA.Fingerprint,
		HostKeys: []string{networkstate.HostKeyLine(newHostKey(t))}}}
	review, err := store.ReviewApproval(repo, egress.Filtered, nil, nil, nil, nil, gone)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), repo, egress.Filtered, nil, nil, nil, nil, gone, review.Digest); err != nil {
		t.Fatal(err)
	}
	before := directoryListing(t, networkRoot(t), repo)
	doc, _ := approveJSONRun(t, a)
	const want = "coop approve asks whether SSH to git.example.com:22 should use the one key your SSH agent holds now."
	if !doc.Pending || doc.NeedsTerminal != want {
		t.Fatalf("document %+v", doc)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code != 1 || err == nil || !strings.Contains(usageBlock(t, err), want) {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused --yes wrote something:\n%s\nwas\n%s", after, before)
	}
}

func TestApproveCompletionOffersTheProgramPath(t *testing.T) {
	a := &app{cfg: &config.Config{}}
	for _, flag := range []string{"--case-exposure", "--json", "--digest", "--yes"} {
		if !slices.Contains(a.completionCandidates([]string{"approve"}), flag) ||
			!slices.Contains(a.completionCandidates([]string{"approve", "--case-exposure"}), flag) {
			t.Errorf("no %s after coop approve", flag)
		}
	}
	if got := a.completionCandidates([]string{"approve", "--digest"}); len(got) != 0 {
		t.Errorf("offered %q for the digest itself", got)
	}
}
