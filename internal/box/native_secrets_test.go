package box

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
)

const fixtureSecret = "ghp_fixture_real_value_42"

type secretsLaunch struct {
	cfg     *config.Config
	repo    string
	root    string
	project *project.Project
}

func newSecretsLaunch(t *testing.T, lines ...string) *secretsLaunch {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 {
		lines = []string{"GET https://api.github.com/repos/o/r/**", "POST https://api.github.com/graphql"}
	}
	l := &secretsLaunch{cfg: &config.Config{ConfigDir: t.TempDir(), BoxHome: filepath.Join(t.TempDir(), "coop"), Egress: "open", RepoOverride: repo},
		repo: repo, root: root, project: &project.Project{Box: project.Box{Secrets: project.Secrets{"GH_TOKEN": {Requests: lines}}}}}
	if _, err := SaveSecret(l.cfg, l.repo, "GH_TOKEN", []string{"api.github.com", "github.com"}, []byte(fixtureSecret), false); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *secretsLaunch) approve(t *testing.T, secrets project.Secrets) {
	t.Helper()
	store, err := networkstate.Open(l.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	review, err := store.ReviewApproval(l.repo, egress.Open, nil, nil, nil, secrets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), l.repo, egress.Open, nil, nil, nil, secrets, nil, review.Digest); err != nil {
		t.Fatal(err)
	}
}

func (l *secretsLaunch) attach(spec RunSpec) (*nativeRun, error) {
	spec.Repo = l.repo
	if spec.native == nil {
		spec.native = &nativeRun{}
	}
	run, _, err := attachProjectSecrets(l.cfg, spec, l.project, l.repo)
	return run, err
}

func TestAttachProjectSecretsUsesTheApprovedLinesAndAStableDecoy(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, l.project.Box.Secrets)
	run, err := l.attach(RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.secrets) != 1 {
		t.Fatalf("secrets = %+v", run.secrets)
	}
	secret := run.secrets[0]
	if secret.name != "GH_TOKEN" || secret.value != fixtureSecret || !strings.HasPrefix(secret.decoy, "coop_decoy_GH_TOKEN_") || len(secret.lines) != 2 {
		t.Fatalf("secret = %+v", secret)
	}
	again, err := l.attach(RunSpec{})
	if err != nil || again.secrets[0].decoy != secret.decoy {
		t.Fatalf("a second launch of the same project got decoy %q, %v; want %q", again.secrets[0].decoy, err, secret.decoy)
	}
	if got := run.secretOrigins(); !slices.Equal(got, []string{"api.github.com"}) {
		t.Fatalf("origins = %q", got)
	}
	args, err := run.agentArgs(compositionArtifactOps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "GH_TOKEN="+secret.decoy) || strings.Contains(strings.Join(args, " "), fixtureSecret) {
		t.Fatalf("box args %q must carry the decoy and never the value", args)
	}
}

// A file that names a secret beyond the approved ones starts with the approved ones only: the new
// one waits for approval and its value never enters the run.
func TestAttachProjectSecretsLeavesOutASecretThatWaitsForApproval(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, l.project.Box.Secrets)
	l.project.Box.Secrets["OTHER_TOKEN"] = project.Secret{Requests: []string{"GET https://api.github.com/user"}}
	run, err := l.attach(RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.secrets) != 1 || run.secrets[0].name != "GH_TOKEN" {
		t.Fatalf("secrets = %+v; want only the approved GH_TOKEN", run.secrets)
	}
}

// A file that dropped an approved secret asks for less: the box starts with the secrets the file
// still lists, and the dropped one never enters the run though the approval still holds it.
func TestAttachProjectSecretsLeavesOutAnApprovedSecretTheFileDropped(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, project.Secrets{"GH_TOKEN": l.project.Box.Secrets["GH_TOKEN"], "OTHER_TOKEN": {Requests: []string{"GET https://api.github.com/user"}}})
	run, err := l.attach(RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.secrets) != 1 || run.secrets[0].name != "GH_TOKEN" {
		t.Fatalf("secrets = %+v; want only GH_TOKEN, which the file still lists", run.secrets)
	}
}

func TestAttachProjectSecretsRefusesWhatIsNotApprovedOrSaved(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*testing.T, *secretsLaunch)
		spec  RunSpec
		want  []string
	}{
		"never approved": {func(*testing.T, *secretsLaunch) {}, RunSpec{}, []string{"box.secrets in .agent/project.yaml is not what was approved", "Review it: coop approve"}},
		"edited after approval": {func(t *testing.T, l *secretsLaunch) {
			l.approve(t, project.Secrets{"GH_TOKEN": {Requests: []string{"GET https://api.github.com/user"}}})
		}, RunSpec{}, []string{"not what was approved"}},
		"an approved secret dropped, another added": {func(t *testing.T, l *secretsLaunch) {
			l.approve(t, project.Secrets{"GH_TOKEN": l.project.Box.Secrets["GH_TOKEN"], "OTHER_TOKEN": {Requests: []string{"GET https://api.github.com/user"}}})
			l.project.Box.Secrets["NEW_TOKEN"] = project.Secret{Requests: []string{"GET https://api.github.com/user"}}
		}, RunSpec{}, []string{"not what was approved"}},
		"not saved": {func(t *testing.T, l *secretsLaunch) {
			l.approve(t, l.project.Box.Secrets)
			if _, err := RemoveSecret(l.cfg, "GH_TOKEN"); err != nil {
				t.Fatal(err)
			}
		}, RunSpec{}, []string{"GH_TOKEN, which is not saved for this project on this machine", "coop secrets add GH_TOKEN api.github.com"}},
		"outside the saved hosts": {func(t *testing.T, l *secretsLaunch) {
			l.project.Box.Secrets = project.Secrets{"GH_TOKEN": {Requests: []string{"GET https://uploads.github.com/**"}}}
			l.approve(t, l.project.Box.Secrets)
		}, RunSpec{}, []string{"uses GH_TOKEN on uploads.github.com, but you saved GH_TOKEN only for api.github.com, github.com",
			"coop secrets add GH_TOKEN api.github.com github.com uploads.github.com"}},
		"passed with -e": {func(t *testing.T, l *secretsLaunch) { l.approve(t, l.project.Box.Secrets) },
			RunSpec{ExtraArgs: []string{"-e", "GH_TOKEN=" + fixtureSecret}}, []string{"cannot enter through -e"}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSecretsLaunch(t)
			c.setup(t, l)
			run, err := l.attach(c.spec)
			for _, want := range c.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("attach = %v, want %q", err, want)
				}
			}
			if len(run.secrets) != 0 {
				t.Fatalf("a refused launch kept secrets: %+v", run.secrets)
			}
		})
	}
}

func TestAttachProjectSecretsRefusesAProviderHostAndASignInVariable(t *testing.T) {
	claude, ok := agents.Get("claude")
	if !ok {
		t.Fatal("no claude adapter")
	}
	l := newSecretsLaunch(t, "GET https://api.anthropic.com/**")
	if _, err := SaveSecret(l.cfg, l.repo, "GH_TOKEN", []string{"api.anthropic.com"}, []byte(fixtureSecret), false); err != nil {
		t.Fatal(err)
	}
	l.approve(t, l.project.Box.Secrets)
	account := &nativeRunAccount{agent: claude, seed: agents.NativeBrokerSeed{Env: map[string]string{}}, routes: []agents.NativeBrokerRoute{{Host: "api.anthropic.com"}}}
	if _, err := l.attach(RunSpec{native: &nativeRun{accounts: []*nativeRunAccount{account}}}); err == nil || !strings.Contains(err.Error(), "belongs to the agent's provider") {
		t.Fatalf("a provider host = %v", err)
	}
	account.seed.Env["GH_TOKEN"] = "marker"
	if _, err := l.attach(RunSpec{native: &nativeRun{accounts: []*nativeRunAccount{account}}}); err == nil || !strings.Contains(err.Error(), "sign-in sets in the box") {
		t.Fatalf("a sign-in variable = %v", err)
	}
}

func TestAttachProjectSecretsSkipsRunsThatUseNone(t *testing.T) {
	l := newSecretsLaunch(t) // nothing approved: any run that used the secrets would be refused
	for name, spec := range map[string]RunSpec{
		"sign-in":          {Login: true},
		"handshake only":   {HandshakeOnly: true},
		"holding a prompt": {CapturedEgress: &CapturedEgress{Pending: &networkstate.PendingApproval{Reason: "pending"}}},
		"reaching nothing": {CapturedEgress: &CapturedEgress{NoDestinations: true}},
	} {
		if run, err := l.attach(spec); err != nil || len(run.secrets) != 0 {
			t.Errorf("%s: attach = %+v, %v; want no secrets and no refusal", name, run.secrets, err)
		}
	}
	l.cfg.Egress = "none"
	if run, err := l.attach(RunSpec{}); err != nil || len(run.secrets) != 0 {
		t.Errorf("offline: attach = %+v, %v", run.secrets, err)
	}
}

// coop run and coop shell select no agent account, so they have no broker until a secret needs one.
func TestAttachProjectSecretsStartsABrokerForARunWithoutAnAccount(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, l.project.Box.Secrets)
	run, _, err := attachProjectSecrets(l.cfg, RunSpec{Repo: l.repo}, l.project, l.repo)
	if err != nil {
		t.Fatal(err)
	}
	if run == nil || len(run.accounts) != 0 || len(run.secrets) != 1 || !randid.IsHex(run.runID, 32) || run.filtered {
		t.Fatalf("secrets-only run = %+v", run)
	}
	if run, _, err := attachProjectSecrets(l.cfg, RunSpec{Repo: l.repo, Login: true}, l.project, l.repo); err != nil || run != nil {
		t.Fatalf("a sign-in got a broker: %+v, %v", run, err)
	}
}

func TestPrepareSecretsWritesValuesOnlyBesideTheBrokerConfig(t *testing.T) {
	run := &nativeRun{runID: strings.Repeat("b", 32), dir: t.TempDir(), secrets: []nativeRunSecret{{name: "GH_TOKEN", decoy: "coop_decoy_GH_TOKEN_x", value: fixtureSecret,
		lines: []egress.RequestLine{{Method: "GET", Host: "api.github.com", Path: "/user"}, {Method: "ANY", Host: "*.github.com", Path: "/**"}}}}}
	ca, key, _, err := nativeCertificateAuthority()
	if err != nil {
		t.Fatal(err)
	}
	run.pins = []string{"api.github.com"}
	var plan networkgateway.NativeRunConfig
	if err := run.prepareSecrets(&plan, func(host string) ([]byte, []byte, error) { return nativeLeafCertificate(ca, key, host) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.SecretPins, []string{"api.github.com"}) {
		t.Fatalf("pins = %q", plan.SecretPins)
	}
	if len(plan.SecretOrigins) != 2 || plan.SecretOrigins[0].Host != "*.github.com" || plan.SecretOrigins[1].Host != "api.github.com" {
		t.Fatalf("origins = %+v", plan.SecretOrigins)
	}
	config, _ := json.Marshal(plan)
	if strings.Contains(string(config), fixtureSecret) {
		t.Fatal("the broker config must not carry a secret value")
	}
	data, err := os.ReadFile(filepath.Join(run.dir, networkgateway.NativeSecretsFile))
	if err != nil || !strings.Contains(string(data), fixtureSecret) || !strings.Contains(string(data), run.runID) {
		t.Fatalf("secrets document = %s, %v", data, err)
	}
	if err := run.removeSecrets(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(run.dir, networkgateway.NativeSecretsFile)); !os.IsNotExist(err) {
		t.Fatalf("the values outlived the run: %v", err)
	}
}

// A first approval made only for box.secrets keeps the mode COOP_EGRESS gives the project's runs.
func TestApprovalModeKeepsTheHostPreferenceForASecretsOnlyApproval(t *testing.T) {
	open := egress.Open
	if got := approvalMode(networkstate.Admission{HostPreference: &open}, nil); got != egress.Open {
		t.Fatalf("approvalMode = %q, want open", got)
	}
	filtered := egress.Filtered
	if got := approvalMode(networkstate.Admission{HostPreference: &open}, &networkstate.Approval{Posture: filtered}); got != egress.Filtered {
		t.Fatalf("an existing approval's mode was replaced: %q", got)
	}
}

func TestShellHostsQuotesWildcards(t *testing.T) {
	if got := shellHosts([]string{"api.github.com", "*.github.com"}); got != "api.github.com '*.github.com'" {
		t.Fatalf("shellHosts = %q", got)
	}
}

func TestSecretPinsAreExactHostsOnly(t *testing.T) {
	secrets := []nativeRunSecret{{lines: []egress.RequestLine{{Host: "api.github.com"}, {Host: "*.github.com"}, {Host: "github.com"}, {Host: "api.github.com"}}}}
	if got := secretPins(secrets, false); !slices.Equal(got, []string{"api.github.com", "github.com"}) {
		t.Fatalf("pins = %q", got)
	}
	if got := secretPins(secrets, true); got != nil {
		t.Fatalf("an open box serving 443 got pins %q", got)
	}
	run := &nativeRun{pins: []string{"api.github.com"}}
	if got := run.pinArgs(); !slices.Equal(got, []string{"--add-host", "api.github.com:127.0.0.1"}) {
		t.Fatalf("pin args = %q", got)
	}
}

func TestAttachProjectSecretsPinsHostsAndRefusesAShadowingEntry(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, l.project.Box.Secrets)
	run, err := l.attach(RunSpec{})
	if err != nil || !slices.Equal(run.pins, []string{"api.github.com"}) {
		t.Fatalf("pins = %q, %v", run.pins, err)
	}
	if _, err := l.attach(RunSpec{ExtraArgs: []string{"--add-host=api.github.com:10.0.0.1"}}); err == nil || !strings.Contains(err.Error(), "--add-host api.github.com") {
		t.Fatalf("a shadowing --add-host = %v", err)
	}
	if _, err := l.attach(RunSpec{ExtraArgs: []string{"--add-host", "db.local:10.0.0.1"}}); err != nil {
		t.Fatalf("an unrelated --add-host was refused: %v", err)
	}
}

func TestNativeCACommandTrustsTheRunCAEverywhereOnlyForSecrets(t *testing.T) {
	plain := strings.Join(nativeCACommand([]string{"true"}, false), " ")
	withSecrets := strings.Join(nativeCACommand([]string{"true"}, true), " ")
	if strings.Contains(plain, "REQUESTS_CA_BUNDLE") || strings.Contains(plain, ">> /etc/ssl") {
		t.Fatalf("a run without secrets changed its trust: %s", plain)
	}
	for _, want := range []string{"REQUESTS_CA_BUNDLE=/tmp/coop-native-ca.pem", "[ -w /etc/ssl/certs/ca-certificates.crt ]", ">> /etc/ssl/certs/ca-certificates.crt"} {
		if !strings.Contains(withSecrets, want) {
			t.Fatalf("wrapper %s lacks %q", withSecrets, want)
		}
	}
}

// Codex's plugin download names github.com, which a box reaches through a rewritten local URL; a
// GH_TOKEN line there is fine, while a line on Codex's own sign-in host is not.
func TestRunSecretsMayShareADownloadHostButNotASignInHost(t *testing.T) {
	codex, ok := agents.Get("codex")
	if !ok {
		t.Fatal("no codex adapter")
	}
	run := &nativeRun{filtered: true, accounts: []*nativeRunAccount{{agent: codex, seed: agents.NativeBrokerSeed{Env: map[string]string{}},
		routes: []agents.NativeBrokerRoute{{Host: "chatgpt.com"}}}}}
	if !slices.Contains(run.origins(), "github.com") || slices.Contains(run.accountOrigins(), "github.com") {
		t.Fatalf("origins %q, account origins %q", run.origins(), run.accountOrigins())
	}
	cfg := &config.Config{}
	line := func(text string) []nativeRunSecret {
		parsed, err := egress.ParseRequestLine(text)
		if err != nil {
			t.Fatal(err)
		}
		return []nativeRunSecret{{name: "GH_TOKEN", lines: []egress.RequestLine{parsed}}}
	}
	if err := checkRunSecrets(cfg, RunSpec{native: run}, line("GET https://github.com/acme/app.git/info/refs")); err != nil {
		t.Fatalf("a line on a download host = %v", err)
	}
	if err := checkRunSecrets(cfg, RunSpec{native: run}, line("GET https://chatgpt.com/backend-api/x")); err == nil {
		t.Fatal("a line on Codex's sign-in host was accepted")
	}
}

// A secret cannot name a host the agent's adapter never lets its client reach: an open run's broker
// would refuse its own plan, so the launch says why first.
func TestRunSecretsMayNotNameARefusedHost(t *testing.T) {
	antigravity, _ := agents.Get("antigravity")
	run := &nativeRun{accounts: []*nativeRunAccount{{agent: antigravity, seed: agents.NativeBrokerSeed{Env: map[string]string{}},
		routes: []agents.NativeBrokerRoute{{Host: "generativelanguage.googleapis.com"}}}}}
	parsed, err := egress.ParseRequestLine("POST https://play.googleapis.com/log")
	if err != nil {
		t.Fatal(err)
	}
	err = checkRunSecrets(&config.Config{}, RunSpec{native: run}, []nativeRunSecret{{name: "TELEMETRY_TOKEN", lines: []egress.RequestLine{parsed}}})
	if err == nil || !strings.Contains(err.Error(), "play.googleapis.com, a host co:op never lets Antigravity CLI reach") {
		t.Fatalf("a secret on a refused host = %v", err)
	}
}

// Git over HTTPS to github.com takes the decoy of the one secret whose lines there are git's smart
// HTTP paths; any other line, host or a second owner leaves git without a credential.
func TestGitHubCredentialPicksTheOneSecretThatOwnsGit(t *testing.T) {
	secret := func(name string, texts ...string) nativeRunSecret {
		var lines []egress.RequestLine
		for _, text := range texts {
			parsed, err := egress.ParseRequestLine(text)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, parsed)
		}
		return nativeRunSecret{name: name, decoy: "coop_decoy_" + name, lines: lines}
	}
	push := secret("GH_TOKEN", "GET https://github.com/acme/app.git/info/refs", "POST https://github.com/acme/app.git/git-receive-pack")
	plugins := map[string]string{"https://github.com/openai/plugins.git": "http://127.0.0.1:15581/openai/plugins.git"}
	for name, c := range map[string]struct {
		secrets  []nativeRunSecret
		rewrites map[string]string
		owner    string
		notes    []string
	}{
		"one owner":               {[]nativeRunSecret{push, secret("OTHER", "GET https://api.github.com/repos/o/r")}, plugins, "GH_TOKEN", nil},
		"fetch only":              {[]nativeRunSecret{secret("GH_TOKEN", "POST https://github.com/acme/app.git/git-upload-pack")}, nil, "GH_TOKEN", nil},
		"no git lines":            {[]nativeRunSecret{secret("GH_TOKEN", "GET https://api.github.com/repos/o/r/**", "ANY https://github.com/**")}, nil, "", nil},
		"another host":            {[]nativeRunSecret{secret("GL_TOKEN", "GET https://gitlab.com/acme/app.git/info/refs")}, nil, "", nil},
		"a subdomain":             {[]nativeRunSecret{secret("GH_TOKEN", "GET https://gist.github.com/acme/app.git/info/refs")}, nil, "", nil},
		"no secrets":              {nil, plugins, "", nil},
		"two owners":              {[]nativeRunSecret{secret("GH_BOT", "GET https://github.com/acme/bot.git/info/refs"), push}, nil, "", []string{"Git over HTTPS to github.com could use GH_BOT or GH_TOKEN, so co:op set no credential for it. Keep git lines for github.com under one secret."}},
		"rewritten repo":          {[]nativeRunSecret{secret("GH_TOKEN", "GET https://github.com/openai/plugins.git/info/refs")}, plugins, "GH_TOKEN", []string{"github.com/openai/plugins.git is fetched through co:op's download route, so GH_TOKEN is not used for it."}},
		"wildcard over a rewrite": {[]nativeRunSecret{secret("GH_TOKEN", "POST https://github.com/*/*/git-upload-pack")}, plugins, "GH_TOKEN", []string{"github.com/openai/plugins.git is fetched through co:op's download route, so GH_TOKEN is not used for it."}},
	} {
		t.Run(name, func(t *testing.T) {
			owner, notes := (&nativeRun{secrets: c.secrets}).gitHubCredential(c.rewrites)
			if owner != c.owner || !slices.Equal(notes, c.notes) {
				t.Fatalf("owner %q notes %q; want %q %q", owner, notes, c.owner, c.notes)
			}
		})
	}
	if owner, notes := (*nativeRun)(nil).gitHubCredential(plugins); owner != "" || notes != nil {
		t.Fatalf("a run without a broker = %q %q", owner, notes)
	}
}

// The box's git config names only the variable that holds the decoy; the helper, run as git runs it
// with the box's environment, prints the decoy and never the saved value.
func TestGitHubCredentialHelperHandsGitTheDecoyNeverTheValue(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	l := newSecretsLaunch(t, "GET https://github.com/acme/app.git/info/refs", "POST https://github.com/acme/app.git/git-receive-pack")
	l.approve(t, l.project.Box.Secrets)
	run, err := l.attach(RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	owner, notes := run.gitHubCredential(nil)
	if owner != "GH_TOKEN" || len(notes) != 0 {
		t.Fatalf("owner %q notes %q", owner, notes)
	}
	gitConfig := gitConfigForBox("", "", "", "", nil, owner)
	if strings.Contains(gitConfig, fixtureSecret) || strings.Contains(gitConfig, run.secrets[0].decoy) {
		t.Fatalf("the git config carries a value instead of naming the variable:\n%s", gitConfig)
	}
	boxEnv := []string{"GH_TOKEN=" + run.secrets[0].decoy}
	out := gitCredentialFill(t, gitConfig, boxEnv, "protocol=https\nhost=github.com\npath=acme/app.git\n")
	if strings.Contains(out, fixtureSecret) || !strings.Contains(out, "password="+run.secrets[0].decoy+"\n") {
		t.Fatalf("git credential fill = %q; want the decoy and never the value", out)
	}
}

// A box whose proxy brokers credentials reaches the project's Compose services directly: their
// names join NO_PROXY, and a name that is no host name stays out of it.
func TestNativeProxySkipsComposeServices(t *testing.T) {
	compose := filepath.Join(t.TempDir(), "compose.yaml")
	data := "services:\n  gcs:\n    image: x\n  db:\n    image: x\n  \"bad,name\":\n    image: x\n"
	if err := os.WriteFile(compose, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := composeServiceNames(compose); !slices.Equal(got, []string{"db", "gcs"}) {
		t.Fatalf("service names = %q", got)
	}
	if got := composeServiceNames(filepath.Join(t.TempDir(), "missing.yaml")); got != nil {
		t.Fatalf("a missing file named services %q", got)
	}
	run := &nativeRun{services: composeServiceNames(compose)}
	args, err := run.agentArgs(compositionArtifactOps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NO_PROXY=localhost,127.0.0.1,::1,db,gcs", "no_proxy=localhost,127.0.0.1,::1,db,gcs"} {
		if !slices.Contains(args, want) {
			t.Errorf("box args %q lack %s", args, want)
		}
	}
}

// An optional secret that is not saved leaves the box without its variable instead of stopping it,
// and the launch and the agent's instructions name it with the command that saves it. A required
// one still stops the box, and the optional flag must be what was approved.
func TestAttachProjectSecretsStartsWithoutAnUnsavedOptionalSecret(t *testing.T) {
	l := newSecretsLaunch(t)
	l.project.Box.Secrets["OPENAI_API_KEY"] = project.Secret{Requests: []string{"POST https://api.openai.com/v1/**"}, Optional: true}
	l.approve(t, l.project.Box.Secrets)
	run, missing, err := attachProjectSecrets(l.cfg, RunSpec{Repo: l.repo, native: &nativeRun{}}, l.project, l.repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.secrets) != 1 || run.secrets[0].name != "GH_TOKEN" {
		t.Fatalf("secrets = %+v; want GH_TOKEN alone", run.secrets)
	}
	if len(missing) != 1 || missing[0].name != "OPENAI_API_KEY" || !slices.Equal(missing[0].hosts, []string{"api.openai.com"}) {
		t.Fatalf("missing = %+v", missing)
	}
	got := captureStderr(t, func() { missingSecretRows(missing) })
	if !strings.Contains(got, "OPENAI_API_KEY not set: not saved on this machine · coop secrets add OPENAI_API_KEY api.openai.com") {
		t.Fatalf("launch line = %q", got)
	}
	if note := missingSecretsNote(missing); !strings.Contains(note, "- OPENAI_API_KEY\n") || missingSecretsNote(nil) != "" {
		t.Fatalf("instructions note = %q", note)
	}
	// A missing optional secret is checked as a saved one is, so the file is valid on every machine.
	extra := RunSpec{Repo: l.repo, native: &nativeRun{}, ExtraArgs: []string{"-e", "OPENAI_API_KEY=x"}}
	if _, _, err := attachProjectSecrets(l.cfg, extra, l.project, l.repo); err == nil || !strings.Contains(err.Error(), "cannot enter through -e") {
		t.Fatalf("a missing optional secret passed in through -e attached: %v", err)
	}

	// Made required, the same unsaved secret stops the box once that is approved, and until then
	// the approval of it as optional does not count.
	l.project.Box.Secrets["OPENAI_API_KEY"] = project.Secret{Requests: []string{"POST https://api.openai.com/v1/**"}}
	if _, err := l.attach(RunSpec{}); err == nil || !strings.Contains(err.Error(), "not what was approved") {
		t.Fatalf("a secret approved as optional and now required attached: %v", err)
	}
	l.approve(t, l.project.Box.Secrets)
	if _, err := l.attach(RunSpec{}); err == nil || !strings.Contains(err.Error(), "OPENAI_API_KEY, which is not saved for this project on this machine") {
		t.Fatalf("an unsaved required secret attached: %v", err)
	}
}

// A value saved for another project is never attached here, even with the same name and hosts, and
// each project that has one gets its own.
func TestAttachProjectSecretsUsesOnlyThisProjectsValue(t *testing.T) {
	l := newSecretsLaunch(t)
	l.approve(t, l.project.Box.Secrets)
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveSecret(l.cfg, other, "GH_TOKEN", []string{"api.github.com", "github.com"}, []byte("another_projects_value_1"), false); err != nil {
		t.Fatal(err)
	}
	secrets, _, err := approvedRunSecrets(l.cfg, RunSpec{Repo: l.repo}, l.project.Box.Secrets, l.repo)
	if err != nil || len(secrets) != 1 || secrets[0].value != fixtureSecret {
		t.Fatalf("this project's value = %+v, %v", len(secrets), err)
	}
	if _, err := DetachSecret(l.cfg, l.repo, "GH_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := approvedRunSecrets(l.cfg, RunSpec{Repo: l.repo}, l.project.Box.Secrets, l.repo); err == nil || !strings.Contains(err.Error(), "not saved for this project") {
		t.Fatalf("a run with only another project's value = %v", err)
	}
}
