package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

const reviewLine = "GET https://api.github.com/repos/o/r/**"

// reviewProject is a project folder whose file lists GH_TOKEN (and OPTIONAL_KEY as optional), with
// GH_TOKEN saved for api.github.com and github.com.
func reviewProject(t *testing.T) *secretsLaunch {
	t.Helper()
	l := newSecretsLaunch(t, reviewLine)
	writeSecretsFile(t, l.repo, "GH_TOKEN:\n      - "+reviewLine+"\n    NEW_KEY:\n      - POST https://api.example.com/v1/**\n")
	old := secretReviewProjects
	secretReviewProjects = func() []string { return nil }
	t.Cleanup(func() { secretReviewProjects = old })
	return l
}

func writeSecretsFile(t *testing.T, repo, secrets string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box:\n  secrets:\n    "+secrets), 0o644); err != nil {
		t.Fatal(err)
	}
}

func reviewEntry(t *testing.T, l *secretsLaunch, name string) SecretReviewEntry {
	t.Helper()
	review, err := ReviewSecrets(l.cfg, l.repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range review.Secrets {
		if entry.Name == name {
			return entry
		}
	}
	t.Fatalf("the review has no %s: %+v", name, review.Secrets)
	return SecretReviewEntry{}
}

func TestEmptySecretReviewKeepsRequestsWithoutListingPeers(t *testing.T) {
	l := reviewProject(t)
	l.approve(t, project.Secrets{"GH_TOKEN": {Requests: []string{reviewLine}}})
	if _, err := RequestSecret(l.cfg, l.repo, "one", "NEW_KEY", "needed"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.repo, project.File), []byte("box: {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	secretReviewProjects = func() []string {
		t.Fatal("looked up other projects with no names to match")
		return nil
	}
	review, err := ReviewSecrets(l.cfg, l.repo)
	if err != nil || len(review.Secrets) != 0 || len(review.Requests) != 1 {
		t.Fatalf("review = %+v, %v", review, err)
	}
}

func TestSecretReviewSaysWhatIsSavedCoveredAndApproved(t *testing.T) {
	l := reviewProject(t)
	saved, missing := reviewEntry(t, l, "GH_TOKEN"), reviewEntry(t, l, "NEW_KEY")
	if !saved.Saved || !saved.Covered || saved.Approved || strings.Join(saved.Hosts, ",") != "api.github.com" {
		t.Fatalf("saved entry = %+v", saved)
	}
	if missing.Saved || missing.Covered || strings.Join(missing.Hosts, ",") != "api.example.com" {
		t.Fatalf("missing entry = %+v", missing)
	}
	l.approve(t, project.Secrets{"GH_TOKEN": {Requests: []string{reviewLine}}})
	approved := reviewEntry(t, l, "GH_TOKEN")
	if !approved.Approved || approved.Digest == saved.Digest {
		t.Fatalf("after the approval: %+v (digest before %s)", approved, saved.Digest)
	}
}

// The abuse case: a value saved through project A's form is used at once by project B, whose
// approval already held lines for the name. The form must name B, and the digest must cover it.
func TestSecretReviewNamesEveryOtherApprovalThatHoldsTheName(t *testing.T) {
	l := reviewProject(t)
	before := reviewEntry(t, l, "NEW_KEY")
	other := &secretsLaunch{cfg: l.cfg, root: l.root}
	var err error
	if other.repo, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	other.approve(t, project.Secrets{"NEW_KEY": {Requests: []string{"ANY https://api.example.com/**"}, Optional: true}})

	unknown := reviewEntry(t, l, "NEW_KEY")
	if unknown.OtherApprovals != 1 || len(unknown.OtherProjects) != 0 || unknown.Digest == before.Digest {
		t.Fatalf("an approval for a folder co:op does not know: %+v", unknown)
	}
	secretReviewProjects = func() []string { return []string{other.repo} }
	// Its file no longer lists the name, so its launch leaves the secret out: it is not named.
	writeSecretsFile(t, other.repo, "OTHER_KEY:\n      - GET https://api.example.com/x\n")
	if dropped := reviewEntry(t, l, "NEW_KEY"); len(dropped.OtherProjects) != 0 {
		t.Fatalf("a project whose file dropped the name: %+v", dropped)
	}
	writeSecretsFile(t, other.repo, "NEW_KEY:\n      optional: true\n      requests:\n        - ANY https://api.example.com/**\n")
	known := reviewEntry(t, l, "NEW_KEY")
	if known.OtherApprovals != 0 || len(known.OtherProjects) != 1 || known.OtherProjects[0].Path != other.repo ||
		strings.Join(known.OtherProjects[0].Lines, "|") != "ANY https://api.example.com/**" || known.Digest == unknown.Digest {
		t.Fatalf("a known project's approval: %+v", known)
	}
	// A save made with the review from before the other approval existed is refused.
	if _, err := SaveReviewedSecret(l.cfg, l.repo, before.Digest, "NEW_KEY", []string{"api.example.com"}, []byte("fixture_new_value_1"), false); err != ErrSecretReviewChanged {
		t.Fatalf("a save with the older review = %v", err)
	}
}

func TestSaveReviewedSecretSavesOnlyWhatTheReviewShowed(t *testing.T) {
	l := reviewProject(t)
	entry := reviewEntry(t, l, "NEW_KEY")
	value := []byte("fixture_new_value_1")
	for name, refused := range map[string]struct {
		digest, secret string
		hosts          []string
		want           string
	}{
		"no digest":          {"", "NEW_KEY", []string{"api.example.com"}, "changed since"},
		"another digest":     {reviewEntry(t, l, "GH_TOKEN").Digest, "NEW_KEY", []string{"api.example.com"}, "changed since"},
		"an unlisted name":   {entry.Digest, "OTHER_KEY", []string{"api.example.com"}, "changed since"},
		"a host never shown": {entry.Digest, "NEW_KEY", []string{"api.example.com", "evil.example.net"}, "the host evil.example.net is not one"},
		"a wider host":       {entry.Digest, "NEW_KEY", []string{"*.example.com"}, "is not one this project"},
	} {
		if _, err := SaveReviewedSecret(l.cfg, l.repo, refused.digest, refused.secret, refused.hosts, value, false); err == nil || !strings.Contains(err.Error(), refused.want) {
			t.Errorf("%s: %v, want %q", name, err, refused.want)
		}
	}
	if names := SecretNames(l.cfg); len(names) != 1 {
		t.Fatalf("a refused save changed the store: %q", names)
	}
	replaced, err := SaveReviewedSecret(l.cfg, l.repo, entry.Digest, "NEW_KEY", []string{"api.example.com"}, value, false)
	if err != nil || replaced {
		t.Fatalf("save = %v, %v", replaced, err)
	}
	after := reviewEntry(t, l, "NEW_KEY")
	if !after.Saved || !after.Covered {
		t.Fatalf("after the save: %+v", after)
	}
	// The same form sent twice: the review changed with the first save, so the second is refused.
	if _, err := SaveReviewedSecret(l.cfg, l.repo, entry.Digest, "NEW_KEY", []string{"api.example.com"}, value, false); err != ErrSecretReviewChanged {
		t.Fatalf("a second save with the same review = %v", err)
	}
	// A replace may keep a host the value is already saved for.
	gh := reviewEntry(t, l, "GH_TOKEN")
	if replaced, err := SaveReviewedSecret(l.cfg, l.repo, gh.Digest, "GH_TOKEN", []string{"api.github.com", "github.com"}, []byte(fixtureSecret), false); err != nil || !replaced {
		t.Fatalf("replace = %v, %v", replaced, err)
	}
}

func TestRequestSecretAsksAndTellsOnlyThePersonsAnswer(t *testing.T) {
	l := reviewProject(t)
	if _, err := RequestSecret(l.cfg, l.repo, "", "UNLISTED_KEY", "needed"); err == nil || !strings.Contains(err.Error(), "does not list UNLISTED_KEY") {
		t.Fatalf("an unlisted name = %v", err)
	}
	if _, err := RequestSecret(l.cfg, l.repo, "", "NEW_KEY", " \n\t "); err == nil {
		t.Fatal("an empty reason was accepted")
	}
	// Saved for the right hosts but not approved: the agent is told nothing about the store.
	if state, err := RequestSecret(l.cfg, l.repo, "", "GH_TOKEN", "list the repo's issues"); err != nil || state != SecretRequestWaiting {
		t.Fatalf("a saved, unapproved name = %q, %v", state, err)
	}
	state, err := RequestSecret(l.cfg, l.repo, "task-1", "NEW_KEY", "call the\u202e billing API\nSECOND LINE")
	if err != nil || state != SecretRequestWaiting {
		t.Fatalf("request = %q, %v", state, err)
	}
	if state, err := RequestSecret(l.cfg, l.repo, "task-1", "NEW_KEY", "a different reason"); err != nil || state != SecretRequestWaiting {
		t.Fatalf("asking again = %q, %v", state, err)
	}
	requests := SecretRequests(l.repo)
	if len(requests) != 2 || requests[1].Name != "NEW_KEY" || requests[1].Reason != "call the billing API SECOND LINE" || requests[1].Task != "task-1" {
		t.Fatalf("requests = %+v", requests)
	}
	// The person saves it through the review: the request is answered and the agent learns that.
	entry := reviewEntry(t, l, "NEW_KEY")
	if _, err := SaveReviewedSecret(l.cfg, l.repo, entry.Digest, "NEW_KEY", []string{"api.example.com"}, []byte("fixture_new_value_1"), false); err != nil {
		t.Fatal(err)
	}
	if state, _ := RequestSecret(l.cfg, l.repo, "task-1", "NEW_KEY", "again"); state != SecretRequestSaved {
		t.Fatalf("after the person saved it = %q", state)
	}
	if open := SecretRequests(l.repo); len(open) != 1 || open[0].Name != "GH_TOKEN" {
		t.Fatalf("open requests after the save = %+v", open)
	}
	// The agent rewrites the lines to learn which other sites the value is saved for: the answer
	// was for the old lines, so it is told "waiting" and nothing about the store.
	writeSecretsFile(t, l.repo, "GH_TOKEN:\n      - "+reviewLine+"\n    NEW_KEY:\n      - POST https://api.example.com/v2/**\n")
	if state, _ := RequestSecret(l.cfg, l.repo, "task-1", "NEW_KEY", "probe"); state != SecretRequestWaiting {
		t.Fatalf("after the lines changed = %q", state)
	}
	writeSecretsFile(t, l.repo, "GH_TOKEN:\n      - "+reviewLine+"\n    NEW_KEY:\n      - POST https://api.example.com/v1/**\n")
	if open := SecretRequests(l.repo); len(open) != 2 {
		t.Fatalf("open requests after the probe = %+v", open)
	}
	// Declined: the agent is told so and cannot open the same request again.
	if found, err := DeclineSecretRequest(SecretRequests(l.repo)[0].ID); err != nil || !found {
		t.Fatalf("decline = %v, %v", found, err)
	}
	if state, _ := RequestSecret(l.cfg, l.repo, "", "GH_TOKEN", "again"); state != SecretRequestDeclined {
		t.Fatalf("after a decline = %q", state)
	}
	if open := SecretRequests(l.repo); len(open) != 1 || open[0].Name != "NEW_KEY" {
		t.Fatalf("open requests after the decline = %+v", open)
	}
	// Approved and saved: the box gets it anyway, so the tool may say so.
	l.approve(t, project.Secrets{"GH_TOKEN": {Requests: []string{reviewLine}}, "NEW_KEY": {Requests: []string{"POST https://api.example.com/v1/**"}}})
	if state, _ := RequestSecret(l.cfg, l.repo, "", "NEW_KEY", "again"); state != SecretRequestReady {
		t.Fatalf("saved and approved = %q", state)
	}
}

func TestSecretRequestsAreBounded(t *testing.T) {
	l := reviewProject(t)
	var listed strings.Builder
	for i := range maxSecretRequestsProject + 1 {
		listed.WriteString("KEY_" + string(rune('A'+i)) + ":\n      - GET https://api.example.com/**\n    ")
	}
	writeSecretsFile(t, l.repo, listed.String())
	for i := range maxSecretRequestsProject {
		if _, err := RequestSecret(l.cfg, l.repo, "", "KEY_"+string(rune('A'+i)), "needed"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RequestSecret(l.cfg, l.repo, "", "KEY_"+string(rune('A'+maxSecretRequestsProject)), "needed"); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("one request past the cap = %v", err)
	}
	if got := len(SecretRequests(l.repo)); got != maxSecretRequestsProject {
		t.Fatalf("open requests = %d", got)
	}
}

// A damaged store names saved secrets and hosts in its errors. An agent is told none of that.
func TestRequestSecretNeverShowsAnAgentTheStoresFaults(t *testing.T) {
	l := reviewProject(t)
	if err := os.WriteFile(secretStorePath(l.cfg), []byte(`{"version":1,"secrets":{"PRIVATE_NAME":{"value":"x","hosts":["Private.Example.com"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := RequestSecret(l.cfg, l.repo, "", "NEW_KEY", "needed")
	if err == nil || strings.Contains(err.Error(), "PRIVATE") || strings.Contains(strings.ToLower(err.Error()), "private.example") || strings.Contains(err.Error(), l.cfg.BoxHome) {
		t.Fatalf("the agent was told %v", err)
	}
	// A fault in the project's own file is the agent's to fix, so it is shown.
	writeSecretsFile(t, l.repo, "NEW_KEY:\n      - not a request line\n")
	if _, err := RequestSecret(l.cfg, l.repo, "", "NEW_KEY", "needed"); err == nil || strings.Contains(err.Error(), "could not read its secret records") {
		t.Fatalf("a bad project file = %v", err)
	}
}

func TestCleanSecretReasonDropsWhatCouldHideOrCoverText(t *testing.T) {
	if got := cleanSecretReason("pay\u0301\u0301\u0301 \u202eback\x1b[31m\tnow"); got != "pay back [31m now" {
		t.Fatalf("reason = %q", got)
	}
	if got := len([]rune(cleanSecretReason(strings.Repeat("x", 500)))); got != maxSecretRequestReason {
		t.Fatalf("length = %d", got)
	}
}

// The whole path of a value saved from the app's form: a launch does not use it while its lines
// wait for approval, and after the approval the run carries the value beside the broker, with the
// approved lines, and gives the box the decoy.
func TestAValueSavedFromTheFormReachesARunOnlyAfterApproval(t *testing.T) {
	l := reviewProject(t)
	const value, line = "fixture_form_value_77", "POST https://api.example.com/v1/**"
	l.project = &project.Project{Box: project.Box{Secrets: project.Secrets{"NEW_KEY": {Requests: []string{line}, Optional: true}}}}
	entry := reviewEntry(t, l, "NEW_KEY")
	if _, err := SaveReviewedSecret(l.cfg, l.repo, entry.Digest, "NEW_KEY", []string{"api.example.com"}, []byte(value), false); err != nil {
		t.Fatal(err)
	}
	if run, err := l.attach(RunSpec{}); err == nil && len(run.secrets) != 0 {
		t.Fatalf("a saved, unapproved secret entered the run: %+v", run.secrets)
	}
	l.approve(t, l.project.Box.Secrets)
	run, err := l.attach(RunSpec{})
	if err != nil || len(run.secrets) != 1 {
		t.Fatalf("after the approval: %+v, %v", run, err)
	}
	secret := run.secrets[0]
	if secret.name != "NEW_KEY" || secret.value != value || len(secret.lines) != 1 || !strings.HasPrefix(secret.decoy, "coop_decoy_NEW_KEY_") {
		t.Fatalf("secret = name %s, %d lines, decoy %s", secret.name, len(secret.lines), secret.decoy)
	}
	args, err := run.agentArgs(compositionArtifactOps{}, false)
	if err != nil || strings.Contains(strings.Join(args, " "), value) {
		t.Fatalf("box args carry the value, or failed: %v", err)
	}
}

// The form of one secret shows every project that lists it. A save names each of them, takes hosts
// from any of them, and is refused once one of them no longer reads as shown.
func TestSaveReviewedSecretTakesHostsFromEveryProjectTheFormShowed(t *testing.T) {
	l := reviewProject(t)
	other := &secretsLaunch{cfg: l.cfg, root: l.root}
	var err error
	if other.repo, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	writeSecretsFile(t, other.repo, "NEW_KEY:\n      requests: [\"GET https://other.example.org/v1/**\"]\n")
	mine, theirs := reviewEntry(t, l, "NEW_KEY"), reviewEntry(t, other, "NEW_KEY")
	hosts, value := []string{"api.example.com", "other.example.org"}, []byte("fixture_new_value_1")
	if _, err := SaveReviewedSecret(l.cfg, l.repo, mine.Digest, "NEW_KEY", hosts, value, false); err == nil || !strings.Contains(err.Error(), "the host other.example.org is not one") {
		t.Fatalf("a host of a project the save does not name = %v", err)
	}
	if _, err := SaveReviewedSecret(l.cfg, l.repo, mine.Digest, "NEW_KEY", hosts, value, false, ReviewedProject{Repo: other.repo, Digest: mine.Digest}); err != ErrSecretReviewChanged {
		t.Fatalf("another project named with the wrong digest = %v", err)
	}
	if store, err := readSecretStore(l.cfg); err != nil || (store != nil && len(store.Secrets["NEW_KEY"]) != 0) {
		t.Fatalf("a refused save changed the store: %v", err)
	}
	if _, err := SaveReviewedSecret(l.cfg, l.repo, mine.Digest, "NEW_KEY", hosts, value, false, ReviewedProject{Repo: other.repo, Digest: theirs.Digest}); err != nil {
		t.Fatal(err)
	}
	if after := reviewEntry(t, other, "NEW_KEY"); !after.Saved || !after.Covered {
		t.Fatalf("the other project after the save: %+v", after)
	}
}

// Changing where a saved value may go keeps the value, makes the same checks as a save, and never
// creates a secret.
func TestSetReviewedSecretHostsKeepsTheValue(t *testing.T) {
	l := reviewProject(t)
	fresh := reviewEntry(t, l, "NEW_KEY")
	if err := SetReviewedSecretHosts(l.cfg, l.repo, fresh.Digest, "NEW_KEY", []string{"api.example.com"}); err == nil || !strings.Contains(err.Error(), "has no saved value") {
		t.Fatalf("hosts for a name with no value = %v", err)
	}
	gh := reviewEntry(t, l, "GH_TOKEN")
	if err := SetReviewedSecretHosts(l.cfg, l.repo, gh.Digest, "GH_TOKEN", []string{"evil.example.net"}); err == nil || !strings.Contains(err.Error(), "is not one") {
		t.Fatalf("a host never shown = %v", err)
	}
	before, err := readSecretStore(l.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetReviewedSecretHosts(l.cfg, l.repo, gh.Digest, "GH_TOKEN", gh.Hosts); err != nil {
		t.Fatal(err)
	}
	after, err := readSecretStore(l.cfg)
	if err != nil {
		t.Fatal(err)
	}
	was, now := before.Secrets["GH_TOKEN"][0], after.Secrets["GH_TOKEN"][0]
	if now.Value != was.Value || !slices.Equal(now.Hosts, gh.Hosts) || !slices.Equal(now.Projects, []string{l.repo}) {
		t.Fatalf("after the change: hosts %q, projects %q, value kept %v", now.Hosts, now.Projects, now.Value == was.Value)
	}
	if err := SetReviewedSecretHosts(l.cfg, l.repo, gh.Digest, "GH_TOKEN", gh.Hosts); err != nil && err != ErrSecretReviewChanged {
		t.Fatal(err)
	}
}

// A reviewed save puts every project it names on one value, and a value of its own leaves the
// other project's value as it was. Each review says which projects share its value.
func TestSaveReviewedSecretAttachesTheProjectsItNames(t *testing.T) {
	l, other := reviewProject(t), reviewProject(t)
	other.cfg = l.cfg
	value := []byte("fixture_new_value_1")
	mine, theirs := reviewEntry(t, l, "NEW_KEY"), reviewEntry(t, other, "NEW_KEY")
	if _, err := SaveReviewedSecret(l.cfg, l.repo, mine.Digest, "NEW_KEY", mine.Hosts, value, false, ReviewedProject{Repo: other.repo, Digest: theirs.Digest}); err != nil {
		t.Fatal(err)
	}
	mine, theirs = reviewEntry(t, l, "NEW_KEY"), reviewEntry(t, other, "NEW_KEY")
	if !mine.Saved || !theirs.Saved || !slices.Equal(mine.Shares, []string{other.repo}) || !slices.Equal(theirs.Shares, []string{l.repo}) {
		t.Fatalf("after a shared save: %+v / %+v", mine, theirs)
	}
	if _, err := SaveReviewedSecret(l.cfg, l.repo, mine.Digest, "NEW_KEY", mine.Hosts, []byte("a_value_of_its_own_2"), true); err != nil {
		t.Fatal(err)
	}
	store, err := readSecretStore(l.cfg)
	if err != nil {
		t.Fatal(err)
	}
	a, b := store.valueOf("NEW_KEY", l.repo), store.valueOf("NEW_KEY", other.repo)
	if a < 0 || b < 0 || a == b || store.Secrets["NEW_KEY"][b].Value != string(value) || store.Secrets["NEW_KEY"][a].Value != "a_value_of_its_own_2" {
		t.Fatalf("after a value of its own: %d, %d", a, b)
	}
	// Back onto the other project's value, and the other project leaves it, in one change.
	mine, theirs = reviewEntry(t, l, "NEW_KEY"), reviewEntry(t, other, "NEW_KEY")
	if err := SetReviewedSecretHosts(l.cfg, other.repo, theirs.Digest, "NEW_KEY", theirs.SavedHosts, ReviewedProject{Repo: l.repo, Digest: "stale"}); err != ErrSecretReviewChanged {
		t.Fatalf("a project added against an old review = %v", err)
	}
	if err := SetReviewedSecretHosts(l.cfg, l.repo, mine.Digest, "NEW_KEY", mine.SavedHosts, ReviewedProject{Repo: other.repo, Digest: "stale", Leave: true}); err != ErrSecretReviewChanged {
		t.Fatalf("a project taken off against an old review = %v", err)
	}
	if store, err = readSecretStore(l.cfg); err != nil || len(store.Secrets["NEW_KEY"]) != 2 {
		t.Fatalf("refused changes changed the store: %v", err)
	}
	if err := SetReviewedSecretHosts(l.cfg, l.repo, mine.Digest, "NEW_KEY", mine.SavedHosts, ReviewedProject{Repo: other.repo, Digest: theirs.Digest, Leave: true}); err != nil {
		t.Fatal(err)
	}
	if got := reviewEntry(t, other, "NEW_KEY"); got.Saved {
		t.Fatalf("a project taken off its value still has one: %+v", got)
	}
	// Deleting a value is bound to the review that named its projects.
	if _, err := DropReviewedSecret(l.cfg, l.repo, "stale", "NEW_KEY"); err != ErrSecretReviewChanged {
		t.Fatalf("a delete against an old review = %v", err)
	}
	if found, err := DropReviewedSecret(l.cfg, l.repo, reviewEntry(t, l, "NEW_KEY").Digest, "NEW_KEY"); err != nil || !found {
		t.Fatalf("delete = %v, %v", found, err)
	}
	if store, err = readSecretStore(l.cfg); err != nil || len(store.Secrets["NEW_KEY"]) != 0 {
		t.Fatalf("after the delete: %v", err)
	}
}
