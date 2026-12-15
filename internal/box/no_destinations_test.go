package box

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The tool check's box reaches nothing: its capture holds none of the project's approved rules, it
// never sets the host up, and it is refused for a run that would bring an agent or services.
func TestAdmitNoDestinationsGrantsNothing(t *testing.T) {
	cfg, repo, root := admissionFixture(t)
	writeCopyFixture(t, filepath.Join(repo, ".agent", "project.yaml"), projectRuleYAML)
	approveFixture(t, cfg, repo)
	spec := RunSpec{Repo: repo, Workdir: repo}
	bare, _, _, _ := qualificationInventoryFixture(t) // a Docker that answers, with no setup record
	if _, err := AdmitNoDestinations(cfg.Clone(), bare, spec); !errors.Is(err, ErrNetworkSetupRequired) {
		t.Fatalf("a host with no setup = %v, want %v", err, ErrNetworkSetupRequired)
	}
	rt := qualifiedDocker(t, root)
	approved, err := AdmitNetwork(cfg.Clone(), rt, spec, NetworkAdmission{ExistingQualification: true})
	if err != nil {
		t.Fatal(err)
	}
	defer approved.Close()
	if policy, err := approved.Policy(); err != nil || !policy.Domain("example.com", 443).Allowed || approved.NoDestinations {
		t.Fatalf("the project's own launch does not reach its approved rule: %v", err)
	}
	launch := cfg.Clone()
	capture, err := AdmitNoDestinations(launch, rt, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	policy, err := capture.Policy()
	if err != nil || !capture.NoDestinations || policy.Mode != egress.Filtered || len(policy.Grants)+len(policy.Dependencies) != 0 ||
		policy.Domain("example.com", 443).Allowed || launch.Egress != string(egress.Filtered) {
		t.Fatalf("capture = %+v, policy %+v, egress %q, err %v", capture, policy, launch.Egress, err)
	}
	for name, asks := range map[string]RunSpec{
		"an agent": {Agent: "codex"}, "agent homes": {Homes: true}, "a sign-in": {Login: true},
		"served ports": {Serve: true}, "the services network": {Network: true},
	} {
		asks.Repo, asks.Workdir = repo, repo
		if capture, err := AdmitNoDestinations(cfg.Clone(), rt, asks); err == nil {
			_ = capture.Close()
			t.Errorf("%s: admitted", name)
		}
	}
	if _, err := AdmitNoDestinations(cfg.Clone(), runtime.Runtime{Name: "container"}, spec); err == nil || !strings.Contains(err.Error(), filteredReachedRuntimePreflight) {
		t.Fatalf("a runtime with no gateway = %v", err)
	}
}

// noDestinationsLaunch is a project asking for services (box.network: true and a Compose file) and
// another project's dev server (uses:), with a filtered capture that grants nothing.
func noDestinationsLaunch(t *testing.T) (*config.Config, string, *CapturedEgress) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(repo, ".agent", "project.yaml"),
		"box:\n  egress: filtered\n  network: true\nuses:\n  server:\n    repo: github.com/example/producer\n    env:\n      API_URL: web\n")
	writeCopyFixture(t, filepath.Join(repo, ".agent", "compose.yml"), "services:\n  db:\n    image: postgres:18\n")
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Egress: "filtered", ConfigDir: t.TempDir(), RepoOverride: repo, AutoUp: true}
	return cfg, repo, &CapturedEgress{Store: store, Project: repo, Fingerprint: policy.Fingerprint}
}

// Through Run: a box that reaches nothing joins no services network whatever box.network says, and
// resolves no uses:. The same project's ordinary filtered box is refused on its services and warns
// about its uses:. Both stop later at the missing host setup, before any container.
func TestRunReachingNothingTakesNoServicesAndNoUses(t *testing.T) {
	for _, reachesNothing := range []bool{false, true} {
		t.Run(fmt.Sprintf("reaches nothing %v", reachesNothing), func(t *testing.T) {
			cfg, repo, capture := noDestinationsLaunch(t)
			capture.NoDestinations = reachesNothing
			var err error
			stderr := captureStderr(t, func() {
				_, err = Run(cfg, recorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log")),
					RunSpec{Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true, CapturedEgress: capture})
			})
			if err == nil {
				t.Fatal("the launch with no host setup started")
			}
			if errors.Is(err, errReachesSomething) {
				t.Fatalf("the box asked for a way out: %v", err) // box.network, box.ssh or secrets came through
			}
			if services := strings.Contains(err.Error(), "project services"); services == reachesNothing {
				t.Errorf("refused on project services = %v: %v", services, err)
			}
			if uses := strings.Contains(stderr, "uses:"); uses == reachesNothing {
				t.Errorf("resolved uses: = %v:\n%s", uses, stderr)
			}
		})
	}
}

// prepareFilteredExecution refuses, before Docker does anything, a box admitted to reach nothing that
// still asks for a way out. An ordinary capture is not refused for the same asks.
func TestPrepareFilteredExecutionRefusesAWayOutForABoxThatReachesNothing(t *testing.T) {
	cfg, repo, capture := noDestinationsLaunch(t)
	for name, spec := range map[string]RunSpec{
		"served ports":         {Serve: true},
		"a serve port":         {servePorts: []int{3000}},
		"the services network": {Network: true},
		"an agent account":     {Homes: true, Agent: "codex"},
		"SSH hosts":            {ssh: &sshAccess{volume: "coop-ssh-x"}},
		"secrets":              {native: &nativeRun{}},
		"a dev server":         {usesEnv: UsesEnvironment{Reach: []UsesReach{{Name: "server"}}}},
	} {
		spec.Repo, spec.Cmd = repo, []string{"true"}
		for _, reachesNothing := range []bool{false, true} {
			capture.NoDestinations = reachesNothing
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			_, err := prepareFilteredExecution(t.Context(), cfg, recorderRuntime(t, recorder), spec, capture, "", nil, nil)
			if refused := errors.Is(err, errReachesSomething); refused != reachesNothing {
				t.Errorf("%s, reaches nothing %v: %v", name, reachesNothing, err)
			}
		}
	}
	capture.NoDestinations = true
	if _, err := prepareFilteredExecution(t.Context(), cfg, recorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log")),
		RunSpec{Repo: repo, Cmd: []string{"true"}}, capture, "", nil, nil); err == nil || errors.Is(err, errReachesSomething) {
		t.Fatalf("a box that asks for nothing = %v, want it past the check", err)
	}
}

// A gateway configuration that reaches anything is refused for a box admitted to reach nothing.
func TestReachableFromSeesEveryWayOut(t *testing.T) {
	if reachableFrom(networkgateway.LaunchConfig{Policy: egress.Snapshot{Mode: egress.Filtered}}) {
		t.Fatal("an empty configuration reaches something")
	}
	for name, launch := range map[string]networkgateway.LaunchConfig{
		"a grant":          {Policy: egress.Snapshot{Grants: []egress.Grant{{}}}},
		"a dependency":     {Policy: egress.Snapshot{Dependencies: []egress.Dependency{{}}}},
		"a service":        {Services: []networkgateway.ServiceBinding{{}}},
		"a service client": {ServiceProxyClients: []networkgateway.ServiceProxyClient{{}}},
		"a served port":    {Serve: []int{3000}},
		"a broker":         {Brokers: []networkgateway.CredentialBrokerRoute{{}}},
		"a native origin":  {NativeOrigins: []string{"api.example.com"}},
		"a secret's host":  {SecretOrigins: []string{"api.example.com"}},
		"an SSH host":      {SSHDestinations: []networkgateway.SSHDestination{{}}},
		"a uses: producer": {UsesProducers: []networkgateway.UsesRoute{{}}},
		"a uses: consumer": {UsesConsumers: []networkgateway.UsesRoute{{}}},
	} {
		if !reachableFrom(launch) {
			t.Errorf("%s: not seen", name)
		}
	}
}

func TestAppleToolCheckCannotAddDestinations(t *testing.T) {
	cfg, repo, capture := noDestinationsLaunch(t)
	capture.NoDestinations = true
	spec := RunSpec{Repo: repo, Workdir: repo}
	if _, err := applePolicy(cfg, capture, spec); err != nil {
		t.Fatal(err)
	}
	spec.Serve = true
	if _, err := applePolicy(cfg, capture, spec); !errors.Is(err, errReachesSomething) {
		t.Fatalf("served port in a tool check: %v", err)
	}
}
