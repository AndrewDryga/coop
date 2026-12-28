package box

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A rule this runtime cannot enforce must fail the launch by name, before any
// approval is read or written. Silently dropping the constraint — or accepting
// it and letting the gateway ignore it — is the one outcome the design forbids.
func TestUnsupportedRequestsAreRefusedBeforeAdmission(t *testing.T) {
	cases := map[string]struct {
		rule egress.Rule
		want string
	}{
		"tls on the DNS port": {egress.Rule{To: egress.Destination{Domain: "api.example.com"}, Protocol: "tls", Ports: []int{53}},
			"TLS on port 53 is not allowed here"},
		"ipv6 destination": {egress.Rule{To: egress.Destination{IP: "2606:4700:4700::1111"}, Protocol: "tcp", Ports: []int{5432}},
			"IPv6 destinations are not supported yet"},
		"icmpv6": {egress.Rule{To: egress.Destination{CIDR: "2001:db8::/32"}, Protocol: "icmpv6", Types: []string{"echo-request"}},
			"IPv6 destinations are not supported yet"},
		"captured tcp port": {egress.Rule{To: egress.Destination{IP: "10.0.0.1"}, Protocol: "tcp", Ports: []int{443}},
			"the gateway takes 443 for TLS; use another port"},
		"captured udp port": {egress.Rule{To: egress.Destination{IP: "10.0.0.1"}, Protocol: "udp", Ports: []int{53}},
			"the gateway takes 53 for DNS; use another port"},
		"protected range": {egress.Rule{To: egress.Destination{CIDR: "169.254.0.0/16"}, Protocol: "tcp", Ports: []int{80}},
			"is a protected range"},
		"icmp beyond echo": {egress.Rule{To: egress.Destination{IP: "10.0.0.1"}, Protocol: "icmp", Types: []string{"3"}},
			"only echo-request is"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			project := networkstate.Admission{Requests: []egress.Rule{c.rule}}
			operator := networkstate.Admission{Operator: []egress.Input{{Origin: egress.Origin{Kind: "operator"}, Rules: []egress.Rule{c.rule}}}}
			for label, input := range map[string]networkstate.Admission{"project request": project, "operator grant": operator} {
				err := checkSupportedRequests(input)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%s: got %v, want a refusal naming %q", label, err, c.want)
				}
				if !strings.Contains(err.Error(), NetworkRuleText(mustNormalize(t, c.rule))) {
					t.Errorf("%s: the refusal does not name the rule: %v", label, err)
				}
			}
		})
	}
	supported := networkstate.Admission{Requests: []egress.Rule{
		{To: egress.Destination{Domain: "*.example.com"}, Protocol: "tls", Ports: []int{443}},
		{To: egress.Destination{Domain: "dot.example.com"}, Protocol: "tls", Ports: []int{853, 8443}},
		{To: egress.Destination{CIDR: "10.42.9.0/24"}, Protocol: "udp", Ports: []int{123}},
		{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}},
	}}
	if err := checkSupportedRequests(supported); err != nil {
		t.Fatal("a supported request set was refused:", err)
	}
	// Two rules that are each fine can clash, whichever sources they come from: the launch checks
	// what the box would get, and coop approve checks the project's own rules the same way.
	tls := egress.Rule{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{8443}}
	raw := egress.Rule{To: egress.Destination{IP: "1.1.1.1"}, Protocol: "tcp", Ports: []int{8443}}
	for label, input := range map[string]networkstate.Admission{
		"project":             {Requests: []egress.Rule{tls, raw}},
		"project beside flag": {Requests: []egress.Rule{raw}, Operator: []egress.Input{{Origin: egress.Origin{Kind: "operator"}, Rules: []egress.Rule{tls}}}},
	} {
		err := checkSupportedRequests(input)
		if err == nil || err.Error() != "raw tcp to 1.1.1.1/32 on port 8443 clashes with a TLS rule on the same port — the gateway takes that port for TLS; use another port" {
			t.Errorf("%s: a clash = %v", label, err)
		}
	}
}

func mustNormalize(t *testing.T, rule egress.Rule) egress.Rule {
	t.Helper()
	normalized, err := egress.NormalizeRules([]egress.Rule{rule})
	if err != nil || len(normalized) != 1 {
		t.Fatal(err)
	}
	return normalized[0]
}

// The gateway captures DNS 53, TLS 443 and every other port this policy grants
// TLS on, so a project that serves on one of them is told before anything is
// created.
func TestFilteredServePortsCannotCollideWithTheCapture(t *testing.T) {
	if err := checkFilteredServePorts([]int{3000, 8080}, []int{443}); err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{443, 53, 8443} {
		err := checkFilteredServePorts([]int{3000, port}, []int{443, 8443})
		if err == nil || !strings.Contains(err.Error(), "the gateway uses for TLS and DNS") {
			t.Errorf("serve port %d was accepted: %v", port, err)
		}
	}
}

// A serve port publishes on the gateway container, which owns the namespace,
// and the agent still learns its URL.
func TestFilteredPublishTargetsTheGatewayAndKeepsTheURL(t *testing.T) {
	spec := RunSpec{Repo: t.TempDir(), Serve: true, servePorts: []int{3000}}
	options, plan, env := filteredPublish(&config.Config{}, spec, func(int) bool { return true })
	if len(options) != 2 || options[0] != "-p" || !strings.HasSuffix(options[1], ":3000") || !strings.HasPrefix(options[1], "127.0.0.1:") {
		t.Fatalf("publish options bind the wrong interface or port: %v", options)
	}
	if published := publishedServePorts(plan); len(published) != 1 || published[0] != 3000 {
		t.Fatalf("the published port list is wrong: %v", published)
	}
	if len(env) != 2 || !strings.HasPrefix(env[1], "COOP_SERVE_URL_3000=http://localhost:") {
		t.Fatalf("the box was not told its own URL: %v", env)
	}
	// A taken host port skips publication without failing the launch, and the
	// discovery URL still names the workspace's assigned port.
	options, plan, env = filteredPublish(&config.Config{}, spec, func(int) bool { return false })
	if len(options) != 0 || len(publishedServePorts(plan)) != 0 || len(env) != 2 {
		t.Fatalf("a taken host port changed more than the publication: %v %+v %v", options, plan, env)
	}
	if options, plan, env := filteredPublish(&config.Config{}, RunSpec{Repo: t.TempDir()}, func(int) bool { return true }); options != nil || plan != nil || env != nil {
		t.Fatal("a run without serve ports published something")
	}
	if options, plan, env := filteredPublish(&config.Config{}, RunSpec{Repo: t.TempDir(), servePorts: []int{3000}}, func(int) bool {
		t.Fatal("a run that did not request Serve must not inspect host ports")
		return true
	}); options != nil || plan != nil || env != nil {
		t.Fatal("a run without Serve published a configured project port")
	}
}

// Two boxes started together in one workspace both find its host ports free, and Docker binds them
// only later, when a gateway starts. The first to ask takes the workspace's claim and publishes; the
// other publishes nothing and still starts. The claim is given up once, and the next box is judged
// by the port alone. No host port is bound here: the probe and the claim are both injected.
func TestFilteredPublishGivesAWorkspacesPortsToOneBoxAtATime(t *testing.T) {
	spec := RunSpec{Repo: t.TempDir(), Serve: true, servePorts: []int{3000, 4000}}
	holder, claims, releases := "", 0, 0
	claim := func(box string) func(string) (func(), bool, error) {
		return func(repo string) (func(), bool, error) {
			if claims++; repo != spec.Repo {
				t.Fatalf("claimed %q, want the workspace", repo)
			}
			if holder != "" {
				return nil, false, nil
			}
			holder = box
			return func() { holder, releases = "", releases+1 }, true, nil
		}
	}
	always := func(int) bool { return true }
	firstFree, firstRelease := claimedPortFree(spec, always, claim("first"))
	options, plan, _ := filteredPublish(&config.Config{}, spec, firstFree)
	if len(options) != 4 || len(publishedServePorts(plan)) != 2 || holder != "first" || claims != 1 {
		t.Fatalf("the first box published %v with %d claims held by %q", options, claims, holder)
	}
	secondFree, secondRelease := claimedPortFree(spec, always, claim("second"))
	options, plan, env := filteredPublish(&config.Config{}, spec, secondFree)
	if len(options) != 0 || len(publishedServePorts(plan)) != 0 || len(plan) != 2 || len(env) != 4 {
		t.Fatalf("a box started beside the first published %v (plan %+v, env %v)", options, plan, env)
	}
	secondRelease()
	if holder != "first" || releases != 0 {
		t.Fatal("the box that lost the claim released the winner's")
	}
	firstRelease()
	firstRelease()
	if holder != "" || releases != 1 {
		t.Fatalf("the claim was released %d times, holder %q", releases, holder)
	}
	// Later the claim is free again, and a port the first box's gateway still holds is simply taken.
	thirdFree, thirdRelease := claimedPortFree(spec, func(port int) bool { return port != project.HostPort(spec.Repo, 3000) }, claim("third"))
	defer thirdRelease()
	if _, plan, _ = filteredPublish(&config.Config{}, spec, thirdFree); !slices.Equal(publishedServePorts(plan), []int{4000}) {
		t.Fatalf("a later box published %v, want only the port that is free", publishedServePorts(plan))
	}
	// An editor session gave each of its boxes private ports, so they claim nothing.
	private := spec
	private.ServeBinds = map[int]int{3000: 41000, 4000: 41001}
	sessionFree, _ := claimedPortFree(private, always, func(string) (func(), bool, error) {
		t.Fatal("an editor session's box asked for the workspace's claim")
		return nil, false, nil
	})
	if _, plan, _ = filteredPublish(&config.Config{}, private, sessionFree); len(publishedServePorts(plan)) != 2 {
		t.Fatalf("an editor session's box published %v", publishedServePorts(plan))
	}
	// A claim that cannot be asked for leaves the probe to decide, as before.
	brokenFree, _ := claimedPortFree(spec, always, func(string) (func(), bool, error) { return nil, false, errors.New("no state folder") })
	if !brokenFree(1) {
		t.Fatal("a claim that failed took the port away")
	}
}

// An open box binds its host ports when its container starts, so two started together both found
// them free and Docker refused the second. The launch plan takes the same claim as a filtered box:
// one publishes, the other starts without the host link, and neither waits. A box that publishes
// nothing gives the claim up at once, and a filtered launch's plan was decided with its own claim.
func TestOpenLaunchPlanGivesAWorkspacesPortsToOneBoxAtATime(t *testing.T) {
	cfg := &config.Config{Egress: "open"}
	spec := RunSpec{Repo: t.TempDir(), Serve: true, servePorts: []int{3000}}
	holder, releases := "", 0
	claim := func(box string) func(string) (func(), bool, error) {
		return func(string) (func(), bool, error) {
			if holder != "" {
				return nil, false, nil
			}
			holder = box
			return func() { holder, releases = "", releases+1 }, true, nil
		}
	}
	always := func(int) bool { return true }
	first, firstRelease := claimedLaunchServePlan(cfg, spec, nil, always, claim("first"))
	if len(publishedServePorts(first)) != 1 || holder != "first" {
		t.Fatalf("the first box published %v, claim held by %q", publishedServePorts(first), holder)
	}
	second, secondRelease := claimedLaunchServePlan(cfg, spec, nil, always, claim("second"))
	if len(second) != 1 || len(publishedServePorts(second)) != 0 {
		t.Fatalf("a box started beside the first got the plan %+v", second)
	}
	secondRelease()
	if holder != "first" || releases != 0 {
		t.Fatal("the box that lost the claim released the winner's")
	}
	firstRelease()
	if holder != "" || releases != 1 {
		t.Fatalf("the claim was released %d times, holder %q", releases, holder)
	}
	// The port is taken by something else: this box publishes nothing and keeps no claim.
	none, _ := claimedLaunchServePlan(cfg, spec, nil, func(int) bool { return false }, claim("third"))
	if len(publishedServePorts(none)) != 0 || holder != "" || releases != 2 {
		t.Fatalf("a box that published nothing kept the claim (holder %q, %d releases)", holder, releases)
	}
	// A launch that did not ask to publish probes and claims nothing.
	quiet := spec
	quiet.Serve = false
	refuse := func(string) (func(), bool, error) {
		t.Fatal("a launch with nothing to publish asked for the workspace's claim")
		return nil, false, nil
	}
	if plan, _ := claimedLaunchServePlan(cfg, quiet, nil, always, refuse); plan != nil {
		t.Fatalf("a launch without serve got the plan %+v", plan)
	}
	// A filtered launch keeps the plan it prepared.
	prepared := &filteredExecution{servePlan: []servePublication{{Port: 3000, Published: true}}}
	if plan, _ := claimedLaunchServePlan(cfg, spec, prepared, always, refuse); len(plan) != 1 || !plan[0].Published {
		t.Fatalf("a filtered launch's plan changed to %+v", plan)
	}
}

// A service grant needs this project's Compose file; without one the launch
// says which services it could not resolve rather than dropping the grant.
func TestServiceGrantsWithoutAComposeFileRefuseTheLaunch(t *testing.T) {
	policy := servicePolicy(t, "web", "cache")
	grants := serviceGrants(policy)
	if len(grants) != 2 {
		t.Fatalf("expected both service grants, got %d", len(grants))
	}
	_, _, _, _, err := resolveServiceBindings(context.Background(), nil, runtime.Runtime{Name: "docker"}, RunSpec{Repo: t.TempDir()}, "", nil, grants, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "cache") || !strings.Contains(err.Error(), "web") {
		t.Fatalf("missing Compose file did not name the unresolved services: %v", err)
	}
}

func servicePolicy(t *testing.T, names ...string) egress.Snapshot {
	t.Helper()
	var rules []egress.Rule
	for _, name := range names {
		rules = append(rules, egress.Rule{To: egress.Destination{Service: name}, Protocol: "tcp", Ports: []int{80}})
	}
	policy, err := egress.Compile("test", egress.Filtered,
		[]egress.Input{{Rules: rules, Origin: egress.Origin{Kind: "operator"}}}, nil, false, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// A `service:` grant is bound to a name, and the repository decides what that
// name runs. The approval carries the digest of the definition a human saw, so
// rewriting the service — into a proxy image with ordinary egress, say — is
// refused at the next launch instead of quietly inheriting the tunnel.
func TestApprovedServiceDefinitionChangeRefusesTheLaunch(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	write := func(image string) {
		body := "services:\n  db:\n    image: " + image + "\n    expose: [5432]\n  web:\n    image: nginx:1\n"
		if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("postgres:16")
	approved, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	approval := &networkstate.Approval{Services: approved}
	if err := checkApprovedServices(approval, compose, repo, false); err != nil {
		t.Fatal("the reviewed definition was refused:", err)
	}
	// An unrelated service may change freely: it is not what was granted.
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres:16\n    expose: [5432]\n  web:\n    image: nginx:2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkApprovedServices(approval, compose, repo, false); err != nil {
		t.Fatal("an unrelated service edit tripped the approved service:", err)
	}
	write("socat-proxy:latest")
	err = checkApprovedServices(approval, compose, repo, false)
	if err == nil || !strings.Contains(err.Error(), `Compose service "db" changed since it was approved`) {
		t.Fatalf("a rewritten service kept its grant: %v", err)
	}
	// The same refusal is what a launch gets, before anything is started or even asked of Docker:
	// with no Docker on PATH at all, the launch still names the changed service.
	t.Setenv("PATH", t.TempDir())
	_, _, _, _, launchErr := resolveServiceBindings(context.Background(), nil, runtime.Runtime{Name: "docker"}, RunSpec{Repo: repo}, compose, approval, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if launchErr == nil || !strings.Contains(launchErr.Error(), "changed since it was approved") {
		t.Fatalf("the launch ran a rewritten service: %v", launchErr)
	}
	// A service the file no longer declares at all is named, not skipped.
	if err := os.WriteFile(compose, []byte("services:\n  web:\n    image: nginx:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkApprovedServices(approval, compose, repo, false); err == nil || !strings.Contains(err.Error(), `no service "db"`) {
		t.Fatalf("a removed service was not reported: %v", err)
	}
}

func TestFilteredStartupScopesComposeToGrantedServices(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := `services:
  db:
    image: app:1
    depends_on: [cache]
  cache:
    image: redis:8
    depends_on:
      queue:
        condition: service_started
  queue:
    image: queue:1
  admin:
    image: admin:1
`
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != 3 || digests["db"] == "" || digests["cache"] == "" || digests["queue"] == "" {
		t.Fatalf("approved service digests = %v, want db and its transitive dependencies", digests)
	}
	id := strings.Repeat("a", 64)
	docker := &filteredDaemonFixture{
		networkMembers:  map[string]netip.Addr{id: netip.MustParseAddr("172.31.0.2")},
		composeServices: map[string]string{"db": id},
		extraNetworks: []runtime.DockerNetwork{{Name: ComposeProject(repo) + "_filtered", Internal: true, IsolatedGateway: true,
			Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}},
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	_, _, clients, prepared, err := resolveServiceBindings(t.Context(), docker, recorderRuntime(t, recorder), RunSpec{Repo: repo}, compose,
		&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.cleanup)
	gotClients := map[string]netip.Addr{}
	for _, client := range clients {
		gotClients[client.Name] = client.Address
	}
	for _, name := range []string{"db", "cache", "queue"} {
		if !gotClients[name].Is4() {
			t.Fatalf("service proxy clients = %v, want named dependency closure", clients)
		}
	}
	t.Run("checkout replaced before final start", func(t *testing.T) {
		replaceServiceCheckout(t, repo, compose)
		if err := prepared.start(t.Context()); err == nil || !strings.Contains(err.Error(), "checkout changed") {
			t.Fatalf("start after checkout replacement: %v", err)
		}
	})
	if err := prepared.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	var up string
	for _, call := range strings.Split(string(data), "\n") {
		if strings.Contains(call, " up ") {
			up = call
		}
	}
	if !strings.HasSuffix(up, " up -d --wait db --wait-timeout 900") {
		t.Fatalf("filtered startup was not scoped to the directly granted service: %q", up)
	}
	changed := strings.Replace(body, "redis:8", "redis:9", 1)
	if err := os.WriteFile(compose, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkApprovedServices(&networkstate.Approval{Services: digests}, compose, repo, false); err == nil || !strings.Contains(err.Error(), `service "cache" changed`) {
		t.Fatalf("changed dependency kept the parent service approval: %v", err)
	}
}

func TestFilteredFinalServiceStartRechecksBindsAndNewSecrets(t *testing.T) {
	for _, changed := range []string{"escaped bind", "new secret"} {
		t.Run(changed, func(t *testing.T) {
			repo := t.TempDir()
			shared := filepath.Join(repo, "shared")
			if err := os.Mkdir(shared, 0o700); err != nil {
				t.Fatal(err)
			}
			compose := filepath.Join(repo, "compose.yml")
			data := []byte("services:\n  db:\n    image: postgres:18\n    volumes: [\"./shared:/data:ro\"]\n")
			if err := os.WriteFile(compose, data, 0o644); err != nil {
				t.Fatal(err)
			}
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			prepared := &preparedFilteredServices{checkout: testServiceCheckout(t, repo), runtime: recorderRuntime(t, recorder), repo: repo, file: compose, data: data,
				selected: []string{"db"}}
			prepared.owner = "supervisor-one"
			prepared.addresses = map[string]netip.Addr{"db": netip.MustParseAddr("172.31.0.2")}
			prepared.definition = testDockerDefinition(t, repo, compose, data, prepared.selected)
			if changed == "escaped bind" {
				if err := os.Remove(shared); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/", shared); err != nil {
					t.Fatal(err)
				}
				if err := prepared.start(t.Context()); err == nil || !strings.Contains(err.Error(), "outside the repo") {
					t.Fatalf("escaped bind was launched: %v", err)
				}
				if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), " up ") {
					t.Fatalf("Compose started after bind escaped: %s", calls)
				}
				return
			}
			if err := os.WriteFile(filepath.Join(shared, ".env"), []byte("TOKEN=private\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := prepared.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls, err := os.ReadFile(recorder)
			if err != nil || !strings.Contains(string(calls), "coop-compose-override-shadow.yml") || !strings.Contains(string(calls), "coop-compose-override-labels.yml") {
				t.Fatalf("new secret was not shadowed at final launch: %v\n%s", err, calls)
			}
		})
	}
}

func TestFilteredServiceOverrideIsInternalAndKeepsPeerTrafficDirect(t *testing.T) {
	services := []string{"app", "db"}
	addresses := map[string]netip.Addr{
		"app": netip.MustParseAddr("192.168.40.16"),
		"db":  netip.MustParseAddr("192.168.40.17"),
	}
	data, err := filteredServiceOverride("coop-example_filtered", services, netip.MustParsePrefix("192.168.40.0/24"), addresses, nil)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"networks: !override",
		"internal: true",
		"com.docker.network.bridge.gateway_mode_ipv4: isolated",
		"HTTPS_PROXY: \"http://coop-gateway:15444\"",
		"https_proxy: \"http://coop-gateway:15444\"",
		"NO_PROXY: \"localhost,127.0.0.1,app,db\"",
		"ipv4_address: 192.168.40.16",
		"subnet: 192.168.40.0/24",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("filtered override missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "admin:") {
		t.Fatal("filtered override changed an unrelated service")
	}
}

func TestFilteredLaunchStartsServicesAfterTheGateway(t *testing.T) {
	f, docker := filteredFixture(t)
	ready := filepath.Join(t.TempDir(), "gateway-ready")
	docker.onStart = func(role string) {
		if role == "guard" {
			if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	runtimePath := filepath.Join(t.TempDir(), "compose")
	script := "#!/bin/sh\n" +
		"case \"$*\" in *'up -d --wait db'*) test -f " + strconv.Quote(ready) + " || exit 41 ;; esac\n"
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddr("172.31.0.16")
	compose := filepath.Join(f.record.Project, "compose.yml")
	data := []byte("services:\n  db:\n    image: postgres:18\n")
	if err := os.WriteFile(compose, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f.servicesNet = ComposeProject(f.record.Project) + "_filtered"
	f.preparedServices = &preparedFilteredServices{checkout: testServiceCheckout(t, f.record.Project), runtime: runtime.Runtime{Name: runtimePath}, repo: f.record.Project, file: compose, data: data,
		selected: []string{"db"}, addresses: map[string]netip.Addr{"db": address}, cleanup: func() {}}
	docker.networkMembers = map[string]netip.Addr{strings.Repeat("a", 64): address}
	docker.composeServices = map[string]string{"db": strings.Repeat("a", 64)}
	code, err := f.launch(t.Context(), RunSpec{Repo: f.record.Project}, nil, nil, io.Discard, io.Discard)
	if err != nil || code != 7 {
		t.Fatalf("filtered launch = (%d, %v)", code, err)
	}
	if len(docker.connected) != 1 || !strings.HasSuffix(docker.connected[0], "/"+filteredServiceProxyAlias) {
		t.Fatalf("controller network attachment = %v", docker.connected)
	}
	// The alias is the prepared services' only route to approved TLS, so it exists before the
	// controller runs — even with the guard's creation overlapping the controller's start.
	if attach, start := slices.Index(docker.log, "connect:controller"), slices.Index(docker.log, "start:controller"); attach < 0 || attach > start {
		t.Fatalf("the services network was attached after the controller started: %v", docker.log)
	}
}

func TestApprovedServiceBindsExternalVolumeIdentity(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := func(volume string) string {
		return "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data:ro]\nvolumes:\n  customer:\n    external: true\n    name: " + volume + "\n"
	}
	if err := os.WriteFile(compose, []byte(body("customer-a")), 0o644); err != nil {
		t.Fatal(err)
	}
	approved, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte(body("customer-b")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkApprovedServices(&networkstate.Approval{Services: approved}, compose, repo, false); err == nil || !strings.Contains(err.Error(), `service "db" changed`) {
		t.Fatalf("external volume retarget kept the service approval: %v", err)
	}
	writable := strings.Replace(body("customer-a"), ":ro]", ":rw]", 1)
	if err := os.WriteFile(compose, []byte(writable), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkApprovedServices(&networkstate.Approval{Services: approved}, compose, repo, false); err == nil {
		t.Fatal("external volume read/write increase kept the service approval")
	}
}

func TestFilteredServiceStartUsesPrivateOwnershipBesideAnotherBox(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, other) })

	recorder := filepath.Join(t.TempDir(), "runtime.log")
	owner := "run-two"
	docker := &filteredDaemonFixture{extraNetworks: []runtime.DockerNetwork{{
		Name: ComposeProjectFor(repo, owner) + "_filtered", Internal: true, IsolatedGateway: true,
		Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")},
	}}}
	_, _, _, prepared, err := resolveServiceBindings(t.Context(), docker, recorderRuntime(t, recorder), RunSpec{Repo: repo, RunID: owner}, compose,
		&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if err != nil {
		t.Fatalf("private filtered service preparation beside another box: %v", err)
	}
	t.Cleanup(prepared.cleanup)
	data, readErr := os.ReadFile(recorder)
	if readErr != nil || !strings.Contains(string(data), "compose -p "+ComposeProjectFor(repo, owner)) {
		t.Fatalf("filtered launch did not use its private Compose project: %v\n%s", readErr, data)
	}
}

// A later box of an editor session uses the services its session already runs: it starts nothing, so it
// needs no exclusive lock while the boxes already running hold the shared side, and it cannot recreate
// a service under them. Anything that does not match goes the whole way and stays visible there.
func TestSessionBoxJoinsTheServicesItsSessionRuns(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := []byte("services:\n  db:\n    image: app:1\n    depends_on: [cache]\n  cache:\n    image: redis:8\n")
	if err := os.WriteFile(compose, body, 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	const owner = "supervisor-one"
	session := RunSpec{Repo: repo, ActivitySource: owner, SupervisorID: owner}
	running := testDockerDefinition(t, repo, compose, body, []string{"cache", "db"})
	fixture := func() *filteredDaemonFixture {
		return &filteredDaemonFixture{serviceDefinition: running,
			composeServices: map[string]string{"db": strings.Repeat("a", 64), "cache": strings.Repeat("b", 64)},
			extraNetworks: []runtime.DockerNetwork{{Name: ComposeProjectFor(repo, owner) + "_filtered", Internal: true, IsolatedGateway: true,
				Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}}}
	}
	resolve := func(t *testing.T, ctx context.Context, docker filteredDocker, spec RunSpec) (*preparedFilteredServices, string, error) {
		t.Helper()
		recorder := filepath.Join(t.TempDir(), "runtime.log")
		_, bindings, clients, prepared, err := resolveServiceBindings(ctx, docker, overrideRecorderRuntime(t, recorder), spec, compose,
			&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
		if err == nil && (len(bindings) != 1 || len(clients) != 2) {
			t.Fatalf("bindings=%v clients=%v, want db bound and both services allowed to the proxy", bindings, clients)
		}
		data, _ := os.ReadFile(recorder)
		return prepared, string(data), err
	}

	t.Run("replaced service at the same address", func(t *testing.T) {
		docker := fixture()
		prepared, _, err := resolve(t, t.Context(), docker, session)
		if err != nil || prepared.joinedIDs == nil {
			t.Fatalf("could not join the initial services: %v", err)
		}
		docker.networkMembers = map[string]netip.Addr{}
		for name, id := range docker.composeServices {
			docker.networkMembers[id] = prepared.addresses[name]
		}
		if err := prepared.check(t.Context(), docker, "", ""); err != nil {
			t.Fatal(err)
		}
		delete(docker.networkMembers, docker.composeServices["db"])
		replacement := strings.Repeat("c", 64)
		docker.composeServices["db"] = replacement
		docker.networkMembers[replacement] = prepared.addresses["db"]
		if err := prepared.check(t.Context(), docker, "", ""); err == nil {
			t.Fatal("joined a different container at the same address")
		}
	})

	t.Run("replaced checkout", func(t *testing.T) {
		docker := fixture()
		prepared, _, err := resolve(t, t.Context(), docker, session)
		if err != nil || prepared.joinedIDs == nil {
			t.Fatalf("could not join the initial checkout: %v", err)
		}
		replaceServiceCheckout(t, repo, compose)
		rt := overrideRecorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log"))
		if sessionServicesRunning(t.Context(), docker, rt, session, compose,
			&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db"))) != nil {
			t.Error("joined services of the previous checkout")
		}
		if err := prepared.check(t.Context(), docker, "", ""); err == nil || !strings.Contains(err.Error(), "checkout changed") {
			t.Fatalf("joined check after checkout replacement: %v", err)
		}
	})

	t.Run("joins beside a running box and starts nothing", func(t *testing.T) {
		unlock, err := forkspace.LockServiceLaunch(t.Context(), repo, false)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		prepared, calls, err := resolve(t, ctx, fixture(), session)
		if err != nil {
			t.Fatalf("a later box waited on, or failed at, what the running box holds: %v", err)
		}
		if prepared.joinedIDs == nil || strings.Contains(calls, " up ") {
			t.Fatalf("joined=%v, and Compose was called:\n%s", prepared.joinedIDs != nil, calls)
		}
	})

	t.Run("a session asks the same before it starts a box", func(t *testing.T) {
		recordHolder(t, repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionACP, SourceID: "another session", Role: forkspace.ExecutionRoleActive})
		unlock, err := forkspace.LockServiceLaunch(t.Context(), repo, false)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ready := func(docker filteredDocker) error {
			return editorFilteredLaunchBusy(t.Context(), docker, overrideRecorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log")), RunSpec{Repo: repo, SupervisorID: owner}, compose,
				&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")))
		}
		if err := ready(fixture()); err != nil {
			t.Fatalf("a box that would join was put on hold: %v", err)
		}
		other := fixture()
		other.serviceDefinition = "another"
		var busy *ServiceLaunchBusy
		if err := ready(other); !errors.As(err, &busy) {
			t.Fatalf("a box that cannot join was told %v", err)
		}
	})

	for _, tc := range []struct {
		name   string
		spec   RunSpec
		change func(*filteredDaemonFixture)
	}{
		{name: "services started from other bytes", spec: session, change: func(d *filteredDaemonFixture) { d.serviceDefinition = "another" }},
		{name: "a service stopped", spec: session, change: func(d *filteredDaemonFixture) { delete(d.composeServices, "cache") }},
		{name: "no supervisor", spec: RunSpec{Repo: repo, ActivitySource: owner}},
		{name: "another session's project", spec: RunSpec{Repo: repo, ActivitySource: "supervisor-two", SupervisorID: "supervisor-two"},
			change: func(d *filteredDaemonFixture) { d.extraNetworks = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docker := fixture()
			if tc.change != nil {
				tc.change(docker)
			}
			prepared, calls, err := resolve(t, t.Context(), docker, tc.spec)
			if prepared != nil && prepared.joinedIDs != nil {
				t.Fatal("joined services it does not match")
			}
			if strings.Count(calls, " up --no-start ") == 0 && err == nil {
				t.Fatalf("neither a launch nor a refusal:\n%s", calls)
			}
			if prepared != nil {
				prepared.cleanup()
			}
		})
	}
}

// A joined box goes straight to the shared side of the lock, so the box already running cannot hold it
// up, and it never runs Compose.
func TestFilteredLaunchOfAJoinedBoxTakesNoExclusiveLock(t *testing.T) {
	f, docker := filteredFixture(t)
	address := netip.MustParseAddr("172.31.0.16")
	f.servicesNet = ComposeProject(f.record.Project) + "_filtered"
	f.preparedServices = &preparedFilteredServices{joinedIDs: map[string]string{"db": strings.Repeat("a", 64)}, repo: f.record.Project, checkout: testServiceCheckout(t, f.record.Project), addresses: map[string]netip.Addr{"db": address}}
	docker.networkMembers = map[string]netip.Addr{strings.Repeat("a", 64): address}
	docker.composeServices = map[string]string{"db": strings.Repeat("a", 64)}
	unlock, err := forkspace.LockServiceLaunch(t.Context(), f.record.Project, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if code, err := f.launch(ctx, RunSpec{Repo: f.record.Project}, nil, nil, io.Discard, io.Discard); err != nil || code != 7 {
		t.Fatalf("filtered launch = (%d, %v)", code, err)
	}
}

// A loop's filtered services carry the run's labels in the seed and the final override alike, so a
// killed filtered run is swept like an open one.
func TestFilteredRunServicesCarryTheRunLabels(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: app:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Repo: repo, RunID: "run-one"}
	host := serviceSupervisor(spec)
	if host == "" {
		t.Skip("this host has no stable process identity, so no service can be labeled")
	}
	docker := &filteredDaemonFixture{extraNetworks: []runtime.DockerNetwork{{
		Name: ComposeProjectFor(repo, spec.RunID) + "_filtered", Internal: true, IsolatedGateway: true,
		Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")},
	}}}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	_, _, _, prepared, err := resolveServiceBindings(t.Context(), docker, overrideRecorderRuntime(t, recorder), spec, compose,
		&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.cleanup)
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	creates := 0
	for _, call := range strings.Split(string(data), "CALL ")[1:] {
		if !strings.Contains(call, " up --no-start ") {
			continue
		}
		creates++
		if !strings.Contains(call, `"coop": "service"`) || !strings.Contains(call, `"coop.host": "`+host+`"`) {
			t.Errorf("a filtered create lacks the run's labels:\n%s", call)
		}
	}
	if creates != 1 {
		t.Fatalf("Compose creates = %d, want only the final one on the existing network:\n%s", creates, data)
	}
}

// A filtered launch never removes service containers: a removed container's anonymous volumes are
// orphaned and its replacement starts empty. Once the filtered network exists the seed declares the
// subnet the final override pins, so Compose recreates only the containers (keeping their anonymous
// volumes) instead of the network, whose disconnect fails for a service `coop up` moved off it.
// An existing internal, isolated network already answers the addresses, so its launch skips the
// seed run; a missing one is seeded.
func TestFilteredLaunchSeedsOntoTheExistingSubnet(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstSeen bool // the network does not exist until the seed creates it
		creates   int
	}{
		{name: "network exists", creates: 1},
		{name: "first launch", firstSeen: true, creates: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			compose := filepath.Join(repo, "compose.yml")
			body := "services:\n  db:\n    image: app:1\n    depends_on: [cache]\n  cache:\n    image: redis:8\n    volumes: [\"/data\"]\n"
			if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
			if err != nil {
				t.Fatal(err)
			}
			id := strings.Repeat("b", 64)
			fixture := &filteredDaemonFixture{
				networkMembers:  map[string]netip.Addr{id: netip.MustParseAddr("172.31.0.2")},
				composeServices: map[string]string{"db": id},
				extraNetworks: []runtime.DockerNetwork{{Name: ComposeProject(repo) + "_filtered", Internal: true, IsolatedGateway: true,
					Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}},
			}
			var docker filteredDocker = fixture
			if tc.firstSeen {
				docker = &networkAfterSeed{filteredDaemonFixture: fixture}
			}
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			_, _, _, prepared, err := resolveServiceBindings(t.Context(), docker, overrideRecorderRuntime(t, recorder), RunSpec{Repo: repo}, compose,
				&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(prepared.cleanup)
			checkCreates(t, recorder, tc.creates)
		})
	}
}

// checkCreates reads the recorded Compose calls: want creates, the last one the final override
// pinning the subnet and the addresses, and a first launch's seed before it, which declares no
// subnet and no fixed address.
func checkCreates(t *testing.T, recorder string, want int) {
	t.Helper()
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	var creates []string
	for _, call := range strings.Split(string(data), "CALL ")[1:] {
		if strings.Contains(call, " rm ") && !strings.Contains(call, "network rm ") {
			t.Fatalf("a filtered launch removed service containers: %q", call)
		}
		if strings.Contains(call, " up --no-start ") {
			creates = append(creates, call)
		}
	}
	if len(creates) != want {
		t.Fatalf("Compose creates = %d, want %d:\n%s", len(creates), want, data)
	}
	final := creates[len(creates)-1]
	if !strings.Contains(final, "subnet: 172.31.0.0/16") || !strings.Contains(final, "ipv4_address: 172.31.0.17") {
		t.Fatalf("final override does not pin the subnet and the addresses:\n%s", final)
	}
	if want == 2 {
		seed := creates[0]
		if strings.Contains(seed, "subnet: 172.31.0.0/16") || strings.Contains(seed, "ipv4_address") {
			t.Fatalf("a first launch's seed declares a subnet or a fixed address:\n%s", seed)
		}
	}
}

// networkAfterSeed is a daemon whose filtered network appears only once the seed has created it.
type networkAfterSeed struct {
	*filteredDaemonFixture
	looked bool
}

func (d *networkAfterSeed) Networks(ctx context.Context) ([]runtime.DockerNetwork, error) {
	networks, err := d.filteredDaemonFixture.Networks(ctx)
	if d.looked || err != nil {
		return networks, err
	}
	d.looked = true
	return slices.DeleteFunc(networks, func(n runtime.DockerNetwork) bool { return strings.HasSuffix(n.Name, "_filtered") }), nil
}

// overrideRecorderRuntime records each Compose call after "CALL ", followed by the filtered-services
// override files it was given: they are written and removed around the call.
func overrideRecorderRuntime(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "rt")
	script := "#!/bin/sh\n" +
		"printf 'CALL %s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"prev=\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$prev:$arg\" in -f:*coop-filtered-services-*) cat \"$arg\" >> " + strconv.Quote(recorder) + " ;; esac\n" +
		"  prev=$arg\n" +
		"done\n" +
		"case \"$*\" in *\"config --services\"*) printf '%s\\n' db ;; esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

// The last Compose step, starting the services, says why it failed too: an unhealthy service or a
// taken port is otherwise only an exit status.
func TestFilteredServicesStartNamesComposesReason(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: app:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("c", 64)
	docker := &filteredDaemonFixture{
		networkMembers:  map[string]netip.Addr{id: netip.MustParseAddr("172.31.0.2")},
		composeServices: map[string]string{"db": id},
		extraNetworks: []runtime.DockerNetwork{{Name: ComposeProject(repo) + "_filtered", Internal: true, IsolatedGateway: true,
			Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}},
	}
	shim := filepath.Join(t.TempDir(), "rt")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *\"config --services\"*) printf '%s\\n' db ;;\n" +
		"  *\"up -d --wait\"*) echo ' Container app-db-1 Starting' >&2; echo 'Error response from daemon: port 5432 is already allocated' >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _, prepared, err := resolveServiceBindings(t.Context(), docker, runtime.Runtime{Name: shim}, RunSpec{Repo: repo}, compose,
		&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prepared.cleanup)
	err = prepared.start(t.Context())
	if err == nil || !strings.HasSuffix(err.Error(), "Error response from daemon: port 5432 is already allocated (run 'coop up' to retry)") ||
		!strings.Contains(err.Error(), "starting them failed") {
		t.Fatalf("start error = %v, want Compose's own reason and the next step", err)
	}
}

func TestComposeFailureNamesComposesOwnReason(t *testing.T) {
	err := composeFailure("prepare filtered services", errors.New("compose up --no-start exited with status 1"),
		" Container app-db-1 Stopping\n Container app-db-1 Stopped\nError response from daemon: container 7dff is not connected to the network app_filtered\n")
	want := "prepare filtered services: compose up --no-start exited with status 1: Container app-db-1 Stopped\n" +
		"Error response from daemon: container 7dff is not connected to the network app_filtered"
	if err == nil || err.Error() != want {
		t.Fatalf("composeFailure = %q, want %q", err, want)
	}
	if err := composeFailure("prepare filtered services", errors.New("exited with status 1"), "  \n"); err.Error() != "prepare filtered services: exited with status 1" {
		t.Fatalf("an empty stderr added noise: %q", err)
	}
}

// A network that is gone is called missing: "not internal" sent a supervisor looking for a wrong setting
// on a network another start's sweep had removed (2026-11-05). One that exists but is not internal
// still says so.
func TestAMissingFilteredServiceNetworkIsCalledMissing(t *testing.T) {
	if _, _, err := filteredServiceAddresses(runtime.DockerNetwork{}, []string{"db"}); err == nil || err.Error() != "filtered service network is missing" {
		t.Fatalf("a missing network = %v", err)
	}
	if _, _, err := filteredServiceAddresses(runtime.DockerNetwork{Name: "app_filtered"}, []string{"db"}); err == nil || err.Error() != "filtered service network is not internal" {
		t.Fatalf("a network that is not internal = %v", err)
	}
}

// With no Compose file there is nothing to draft: the network COOP_SERVICES_NET names is the whole
// problem, so the refusal has no rules, and no approval could settle it.
func TestFilteredEmptyComposeNeedsNoServiceRules(t *testing.T) {
	repo := t.TempDir()
	file := filepath.Join(repo, "compose.yml")
	for _, tc := range []struct {
		data, network string
		refuse        bool
	}{
		{"services: {}\n", "", false},
		{"services: {}\n", "shared", true},
		{"services: {db: {image: postgres}}\n", "", true},
		{"services: {Bad_Name: {image: example}}\n", "", true},
		{"services: [", "", true},
		{"services: {}\nprivileged: true\n", "", true},
		{"services: null\n", "", true},
	} {
		if err := os.WriteFile(file, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		err := checkServicesHaveRules(&config.Config{ServicesNet: tc.network}, RunSpec{Repo: repo, Network: true}, file, nil)
		var refusal *ServicesNeedRules
		if errors.As(err, &refusal) != tc.refuse || !tc.refuse && err != nil {
			t.Errorf("compose %q, network %q: %v", tc.data, tc.network, err)
		}
	}
}

func TestServicesNetRefusalHasNoRulesToDraft(t *testing.T) {
	err := checkServicesHaveRules(&config.Config{ServicesNet: "shared"}, RunSpec{Network: true}, "", nil)
	const want = "This box cannot start because a filtered box does not join the network COOP_SERVICES_NET names\n\n" +
		"  Unset COOP_SERVICES_NET, or set box.network: false in .agent/project.yaml"
	var refused *ServicesNeedRules
	if !errors.As(err, &refused) {
		t.Fatalf("the refusal is a %T: %v", err, err)
	}
	if err.Error() != want || refused.Rules != "" || refused.Ask != "" {
		t.Fatalf("refusal =\n%v\nwant:\n%s\nrules=%q ask=%q", err, want, refused.Rules, refused.Ask)
	}
}

// A fork's approvals are its own, and a fork loop starts from its parent, where plain `coop approve`
// reviews the parent. So the refusal of a box whose policy is another checkout's names that checkout in
// the command that reviews its service rules, as the refusal of unapproved network access does; in the
// person's own project it stays plain.
func TestServicesRefusalNamesTheCheckoutToReview(t *testing.T) {
	fork, compose := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n")
	fork, err := filepath.EvalSymlinks(fork) // by its real path, as Coop names a checkout, and the file with it
	if err != nil {
		t.Fatal(err)
	}
	compose = filepath.Join(fork, filepath.FromSlash(project.DefaultCompose))
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	refusal := func(here, policyRepo string) *ServicesNeedRules {
		t.Helper()
		err := checkServicesHaveRules(&config.Config{RepoOverride: here}, RunSpec{Repo: fork, PolicyRepo: policyRepo, Network: true}, compose, nil)
		var refused *ServicesNeedRules
		if !errors.As(err, &refused) {
			t.Fatalf("the refusal is a %T: %v", err, err)
		}
		return refused
	}
	named := "cd " + fork + " && coop approve"
	for _, tc := range []struct {
		name, here, policy string
		want               string // the command that reviews the rules
	}{
		{"a plain checkout", fork, "", "coop approve"},
		{"a fork loop started from its parent", parent, "", named},
		{"a gate in the fork, which the parent's policy governs", parent, parent, "coop approve"},
	} {
		refused := refusal(tc.here, tc.policy)
		for name, text := range map[string]string{"terminal": refused.TerminalRemedy(), "paste": refused.PasteRemedy()} {
			if !strings.Contains(text, "Then review it: "+tc.want+"\n") {
				t.Errorf("%s, %s remedy lacks %q:\n%s", tc.name, name, "Then review it: "+tc.want, text)
			}
			if tc.want == "coop approve" && strings.Contains(text, " && coop approve") {
				t.Errorf("%s, %s remedy names a checkout it should not:\n%s", tc.name, name, text)
			}
		}
		if offer := "Or run " + tc.want + " in a terminal"; !strings.Contains(refused.TerminalRemedy(), offer) {
			t.Errorf("%s: the terminal remedy lacks %q:\n%s", tc.name, offer, refused.TerminalRemedy())
		}
	}
}

// A filtered box never joins the shared services network, so a project with services and no
// approved service grant is refused before the runtime is touched, and the refusal carries the
// rules to ask for: whole, drafted from the Compose file, with the port wherever the file says it.
func TestFilteredServicesRefusalDraftsCompleteRules(t *testing.T) {
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	// db declares nothing (coop's own Postgres), api publishes 3000 on loopback, cache exposes two
	// ports and a UDP one, and Bad_Name is no DNS label, so no rule can name it.
	if err := os.WriteFile(compose, []byte(`services:
  db:
    image: postgres:18
  api:
    image: example/api:1
    ports: ["127.0.0.1:8080:3000", {target: 9229, host_ip: 127.0.0.1}]
  cache:
    image: example/cache:1
    expose: ["6379", 6380, "6381/udp"]
  Bad_Name:
    image: example/other:1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	capture := &CapturedEgress{Store: store, Project: repo, Fingerprint: policy.Fingerprint}
	// The person's own project is the one refused, so the remedy is plain coop approve.
	cfg := &config.Config{Egress: "filtered", ConfigDir: t.TempDir(), RepoOverride: repo}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	_, err = prepareFilteredExecution(t.Context(), cfg, recorderRuntime(t, recorder),
		RunSpec{Repo: repo, Cmd: []string{"true"}, Network: true}, capture, compose, nil, nil)
	const want = `This box cannot start because filtered boxes reach project services only through approved network rules

  Ask for each service it uses under box.egress_rules in .agent/project.yaml:
    - to: {service: "api"}
      protocol: tcp
      ports: [3000, 9229]
    - to: {service: "cache"}
      protocol: tcp
      ports: [6379, 6380]
    - to: {service: "db"}
      protocol: tcp
      ports: [<port>]
  Replace <port> with the port the service listens on.
  Then review it: coop approve
  Or run coop approve in a terminal, which offers to add them for you.
  To start without project services, set box.network: false.`
	if err == nil || err.Error() != want {
		t.Fatalf("refusal =\n%v\nwant:\n%s", err, want)
	}
	if _, err := os.Stat(recorder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused launch reached the runtime")
	}
	// Every drafted rule is one the project file accepts once its ports are filled in.
	draft := want[strings.Index(want, "    - to:"):strings.Index(want, "  Replace")]
	if _, err := project.Parse([]byte("box:\n  egress: filtered\n  egress_rules:\n" + strings.ReplaceAll(draft, "<port>", "5432"))); err != nil {
		t.Errorf("the drafted rules do not parse: %v\n%s", err, draft)
	}
	// A thread shows the parts apart, so the rules are the rules and nothing else.
	var refused *ServicesNeedRules
	if !errors.As(err, &refused) {
		t.Fatalf("the refusal is a %T", err)
	}
	if refused.Rules+"\n" != draft {
		t.Errorf("the refusal's rules =\n%s\nwant only\n%s", refused.Rules, draft)
	}
	// box.network: false starts without the services, and so without this refusal.
	_, err = prepareFilteredExecution(t.Context(), cfg, recorderRuntime(t, recorder),
		RunSpec{Repo: repo, Cmd: []string{"true"}}, capture, compose, nil, nil)
	if err != nil && strings.Contains(err.Error(), "project services") {
		t.Errorf("box.network: false still refused on services: %v", err)
	}
}

// A file a granted service binds and the host lacks stops a filtered launch before the runtime is
// touched: no image is selected and no port is announced for a box that cannot start. The refusal names
// each service and file. Creating the files on the host is the whole remedy: the same launch then goes
// on past this check. A launch whose rules grant no service starts none, so a missing source does not
// stop it, and neither does one of a service no rule grants.
func TestFilteredLaunchNamesMissingServiceFilesBeforeDocker(t *testing.T) {
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte(`services:
  keycloak:
    image: example/keycloak:1
    expose: ["8443"]
    volumes:
      - "../dev/certs/tls.crt:/certs/tls.crt:ro"
      - "../dev/certs/tls.key:/certs/tls.key:ro"
  other:
    image: alpine
    volumes: ["../dev/other:/other"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	rules := []egress.Rule{{To: egress.Destination{Service: "keycloak"}, Protocol: "tcp", Ports: []int{8443}}}
	services := map[string]string{"keycloak": strings.Repeat("a", 64)}
	review, err := store.ReviewApproval(repo, egress.Filtered, rules, nil, services, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), repo, egress.Filtered, rules, nil, services, nil, nil, review.Digest); err != nil {
		t.Fatal(err)
	}
	granted, err := store.Admit(repo, networkstate.Admission{Requests: rules, Services: services})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Egress: "filtered", ConfigDir: t.TempDir(), RepoOverride: repo, AutoUp: true}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	launch := func(fingerprint string) error {
		capture := &CapturedEgress{Store: store, Project: repo, Fingerprint: fingerprint}
		_, err := prepareFilteredExecution(t.Context(), cfg, recorderRuntime(t, recorder),
			RunSpec{Repo: repo, Cmd: []string{"true"}, Network: true}, capture, compose, nil, nil)
		return err
	}
	const want = "Service keycloak needs dev/certs/tls.crt, which does not exist.\n" +
		"Service keycloak needs dev/certs/tls.key, which does not exist.\n" +
		"Create them on the host, then run the command again."
	err = launch(granted.Fingerprint)
	var missing *ServiceFilesMissing
	if !errors.As(err, &missing) || err.Error() != want {
		t.Fatalf("launch =\n%v\nwant:\n%s", err, want)
	}
	if _, err := os.Stat(recorder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused launch reached the runtime")
	}
	// A box that only holds prompts starts no service, so it is not kept out.
	if err := checkServiceFilesExist(RunSpec{Repo: repo, HandshakeOnly: true}, compose, serviceGrants(granted)); err != nil {
		t.Fatalf("a holding box was refused for a service file: %v", err)
	}
	// The public certificate alone is not enough: the key is still named, and only the key.
	if err := os.MkdirAll(filepath.Join(repo, "dev", "certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dev", "certs", "tls.crt"), []byte("certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := launch(granted.Fingerprint); err == nil || err.Error() != "Service keycloak needs dev/certs/tls.key, which does not exist.\nCreate it on the host, then run the command again." {
		t.Fatalf("launch with the certificate only = %v", err)
	}
	// With both files the launch goes on past this check, whatever stops this fixture later.
	if err := os.WriteFile(filepath.Join(repo, "dev", "certs", "tls.key"), []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := launch(granted.Fingerprint); errors.As(err, &missing) {
		t.Fatalf("launch once the files exist = %v", err)
	}
	if err := checkServiceFilesExist(RunSpec{Repo: repo}, compose, serviceGrants(granted)); err != nil {
		t.Fatalf("the check once the files exist = %v", err)
	}
}

// A launch whose rules grant no service starts none, so a source its Compose file binds may be missing.
func TestFilteredLaunchWithoutServiceGrantsNeedsNoServiceFile(t *testing.T) {
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  keycloak:\n    image: example/keycloak:1\n    volumes: [\"../dev/tls.crt:/tls.crt:ro\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	capture := &CapturedEgress{Store: store, Project: repo, Fingerprint: policy.Fingerprint}
	// box.network: false, as a command that needs no service runs.
	_, err = prepareFilteredExecution(t.Context(), &config.Config{Egress: "filtered", ConfigDir: t.TempDir(), RepoOverride: repo},
		recorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log")), RunSpec{Repo: repo, Cmd: []string{"true"}}, capture, compose, nil, nil)
	var missing *ServiceFilesMissing
	if errors.As(err, &missing) || (err != nil && strings.Contains(err.Error(), "does not exist")) {
		t.Fatalf("a launch that starts no service was refused for a service file: %v", err)
	}
	if err := checkServiceFilesExist(RunSpec{Repo: repo}, compose, nil); err != nil {
		t.Fatalf("no grant, and the check = %v", err)
	}
}

// A filtered box reaches a service only through its rule, at its Compose name, so it gets the URL
// of each exposed port its rule allows there, with the scheme the service's label names. An open
// box's localhost URL is never offered: nothing forwards it in a filtered box.
func TestFilteredServiceEnvNamesTheServicesTheRulesAllow(t *testing.T) {
	body := "services:\n" +
		"  web:\n    image: a\n    expose: [\"8443\", \"9000\"]\n    labels: {coop.service.scheme: https}\n" +
		"  auth-db:\n    image: b\n    expose: [5432]\n    labels: [\"coop.service.scheme=postgresql\"]\n" +
		"  cache:\n    image: c\n    expose: [\"6379\"]\n" +
		"  queue:\n    image: d\n    ports: [\"127.0.0.1:5672:5672\"]\n" +
		"  unasked:\n    image: e\n    expose: [\"80\"]\n"
	repo, path := writeCompose(t, body)
	grant := func(service, protocol string, ports ...int) egress.Grant {
		return egress.Grant{Rule: egress.Rule{To: egress.Destination{Service: service}, Protocol: protocol, Ports: ports}}
	}
	grants := []egress.Grant{
		grant("web", "tcp", 8443), // 9000 is exposed but not allowed
		grant("auth-db", "tcp", 5432),
		grant("cache", "udp", 6379), // a udp rule carries no TCP URL
		grant("queue", "tcp", 5672), // published with ports:, not exposed
	}
	got := filteredServiceEnv(path, RunSpec{Repo: repo}, grants)
	want := []string{"-e", "COOP_SERVICE_AUTH_DB_URL=postgresql://auth-db:5432", "-e", "COOP_SERVICE_WEB_URL=https://web:8443"}
	if !slices.Equal(got, want) {
		t.Fatalf("filtered service env = %q, want %q", got, want)
	}
	if got := filteredServiceEnv(filepath.Join(repo, "missing.yml"), RunSpec{Repo: repo}, grants); got != nil {
		t.Fatalf("a Compose file co:op cannot read gave %q", got)
	}
}

// One variable names one port in a filtered box too: the first exposed port the rule allows, or the
// one the coop.service.port label picks. It used to name whichever allowed port was listed last.
func TestFilteredServiceEnvNamesOnePortPerService(t *testing.T) {
	grant := func(service string, ports ...int) egress.Grant {
		return egress.Grant{Rule: egress.Rule{To: egress.Destination{Service: service}, Protocol: "tcp", Ports: ports}}
	}
	for _, tc := range []struct {
		name, label string
		allowed     []int
		want        []string
	}{
		{"first allowed port", "", []int{5432, 8080}, []string{"-e", "COOP_SERVICE_DB_URL=http://db:5432"}},
		{"first port not allowed", "", []int{8080}, []string{"-e", "COOP_SERVICE_DB_URL=http://db:8080"}},
		{"label picks the port", "    labels: {coop.service.port: 8080}\n", []int{5432, 8080}, []string{"-e", "COOP_SERVICE_DB_URL=http://db:8080"}},
		{"label in the list form", "    labels: [\"coop.service.port=8080\"]\n", []int{5432, 8080}, []string{"-e", "COOP_SERVICE_DB_URL=http://db:8080"}},
		{"labelled port not allowed", "    labels: {coop.service.port: \"8080\"}\n", []int{5432}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, path := writeCompose(t, "services:\n  db:\n    image: a\n    expose: [5432, \"8080\"]\n"+tc.label)
			if err := ValidateComposeFile(path, repo, false); err != nil {
				t.Fatal(err)
			}
			if got := filteredServiceEnv(path, RunSpec{Repo: repo}, []egress.Grant{grant("db", tc.allowed...)}); !slices.Equal(got, tc.want) {
				t.Fatalf("filtered service env = %q, want %q", got, tc.want)
			}
		})
	}
}

// The URL carries the scheme the service speaks. Nothing wraps a filtered box's traffic in TLS (it
// reaches the service's own address, raw), so a database is postgres:// or redis:// with no label, a
// label always wins, and https appears only where a label puts it: the docs' https://keycloak:8443 is
// that label's word, not a scheme every filtered URL has (QA B-42 retest, 2026-11-06).
func TestFilteredServiceEnvSpeaksWhatTheServiceSpeaks(t *testing.T) {
	body := "services:\n" +
		"  db:\n    image: postgres:18\n    expose: [5432]\n" +
		"  cache:\n    image: docker.io/library/redis:8@sha256:" + strings.Repeat("a", 64) + "\n    expose: [\"6379\"]\n" +
		"  auth-db:\n    image: postgres:18\n    expose: [5432]\n    labels: {coop.service.scheme: postgresql}\n" +
		"  sso:\n    image: quay.io/keycloak/keycloak\n    expose: [\"8443\"]\n    labels: [\"coop.service.scheme=https\"]\n" +
		"  web:\n    image: nginx:1\n    expose: [\"8080\"]\n" +
		"  fork:\n    image: registry.example:5000/team/postgres-extras:1\n    expose: [5432]\n"
	repo, path := writeCompose(t, body)
	var grants []egress.Grant
	for service, port := range map[string]int{"db": 5432, "cache": 6379, "auth-db": 5432, "sso": 8443, "web": 8080, "fork": 5432} {
		grants = append(grants, egress.Grant{Rule: egress.Rule{To: egress.Destination{Service: service}, Protocol: "tcp", Ports: []int{port}}})
	}
	got := filteredServiceEnv(path, RunSpec{Repo: repo}, grants)
	want := []string{
		"-e", "COOP_SERVICE_AUTH_DB_URL=postgresql://auth-db:5432",
		"-e", "COOP_SERVICE_CACHE_URL=redis://cache:6379",
		"-e", "COOP_SERVICE_DB_URL=postgres://db:5432",
		"-e", "COOP_SERVICE_FORK_URL=http://fork:5432", // another image, whatever its name starts with
		"-e", "COOP_SERVICE_SSO_URL=https://sso:8443",
		"-e", "COOP_SERVICE_WEB_URL=http://web:8080",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("filtered service env =\n%q\nwant\n%q", got, want)
	}
}

// A filtered box whose approved rules name services starts them itself, so turning that off, with
// COOP_AUTO_UP=0 or box.auto_up: false, refuses the box and names the setting that did it.
func TestFilteredBoxWithServiceRulesHonorsAutoUpOff(t *testing.T) {
	grants := []egress.Grant{{Rule: egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}}}
	if err := checkFilteredAutoUp(&config.Config{AutoUp: true}, grants); err != nil {
		t.Fatalf("auto-up on refused the box: %v", err)
	}
	if err := checkFilteredAutoUp(&config.Config{AutoUp: false}, nil); err != nil {
		t.Fatalf("a box with no service rules was refused: %v", err)
	}
	off := false
	fromProject := applyProjectPolicy(&config.Config{AutoUp: true}, &project.Project{Box: project.Box{AutoUp: &off}}, &RunSpec{})
	err := checkFilteredAutoUp(fromProject, grants)
	if err == nil || !strings.Contains(err.Error(), "box.auto_up: false in "+project.File) || !strings.Contains(err.Error(), "remove box.auto_up") ||
		strings.Contains(err.Error(), "COOP_AUTO_UP") {
		t.Fatalf("box.auto_up: false = %v", err)
	}
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	t.Setenv("COOP_AUTO_UP", "0")
	explicit, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	err = checkFilteredAutoUp(applyProjectPolicy(explicit, &project.Project{}, &RunSpec{}), grants)
	if err == nil || !strings.Contains(err.Error(), "COOP_AUTO_UP=0") || !strings.Contains(err.Error(), "unset COOP_AUTO_UP") ||
		!strings.Contains(err.Error(), "run coop approve") {
		t.Fatalf("COOP_AUTO_UP=0 = %v", err)
	}
}

// Isolated gateway mode is Docker 28's. An older bridge driver keeps the option without honoring it, so
// its services would still reach the host: refuse it, and refuse a version Coop cannot read.
func TestFilteredServicesNeedADockerThatIsolatesTheHost(t *testing.T) {
	for version, ok := range map[string]bool{"28.0.0": true, "29.8.2": true, "100.1": true, "27.5.1": false, "26.1.4": false, "dev": false, "": false} {
		if err := filteredServicesDocker(version); (err == nil) != ok {
			t.Errorf("Docker %q: %v, want allowed %v", version, err, ok)
		}
	}
}

// A services network whose bridge gives the host an address is refused before any service starts on
// it: Compose kept the option off, or the daemon did not apply it.
func TestFilteredServicesRefuseANetworkThatReachesTheHost(t *testing.T) {
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	docker := &filteredDaemonFixture{
		networkMembers:  map[string]netip.Addr{id: netip.MustParseAddr("172.31.0.2")},
		composeServices: map[string]string{"db": id},
		extraNetworks: []runtime.DockerNetwork{{Name: ComposeProject(repo) + "_filtered", Internal: true,
			Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}},
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	_, _, _, _, err = resolveServiceBindings(t.Context(), docker, recorderRuntime(t, recorder), RunSpec{Repo: repo}, compose,
		&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
	if !errors.Is(err, errFilteredServicesReachHost) {
		t.Fatalf("services network open to the host: %v", err)
	}
	if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), " up -d") || strings.Contains(string(calls), " start") {
		t.Fatalf("a service started on a network that reaches the host:\n%s", calls)
	}
}

// A direct filtered run recreates the development stack on its private network, which takes away
// the host port `coop up` published. The run says which URL stops working, and says nothing when
// no URL is live: a service the run leaves alone, or one an earlier filtered run already moved.
func TestFilteredRunNamesTheServiceURLItTurnsOff(t *testing.T) {
	repo := t.TempDir()
	file := filepath.Join(repo, ".agent", "compose.yml")
	config := []byte(`{"services":{"web":{"expose":["8000"]},"db":{"image":"postgres"}}}`)
	ports := parseServicePorts(config, servicePortScope(repo, ""))
	if len(ports) != 1 {
		t.Fatalf("ports = %+v", ports)
	}
	id := strings.Repeat("a", 64)
	inspect := func(hostPort int) string {
		return `{"ID":"` + id + `","Labels":{"com.docker.compose.project":"` + ComposeProjectFor(repo, "") +
			`","com.docker.compose.project.working_dir":"` + filepath.Dir(file) + `","com.docker.compose.service":"web","com.docker.compose.oneoff":"False"},` +
			`"Status":"running","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{"8000/tcp":[{"HostIp":"127.0.0.1","HostPort":"` +
			strconv.Itoa(hostPort) + `"}]},"Networks":{}}`
	}
	shim := filepath.Join(t.TempDir(), "rt")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
case "$*" in
  *"config --format json"*) printf '%s\n' "$COOP_TEST_CONFIG" ;;
  ps\ *) printf '%s\n' "$COOP_TEST_ID" ;;
  inspect\ *) printf '%s\n' "$COOP_TEST_INSPECT" ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_CONFIG", string(config))
	t.Setenv("COOP_TEST_ID", id)
	rt := runtime.Runtime{Name: shim}
	services := map[string]serviceSpec{"web": {Expose: []any{"8000"}}, "db": {}}
	warn := func(closure []string) string {
		return captureStderr(t, func() { warnPublishedServicesMove(context.Background(), rt, repo, file, services, closure, nil) })
	}

	t.Setenv("COOP_TEST_INSPECT", inspect(ports[0].HostPort))
	url := "http://localhost:" + strconv.Itoa(ports[0].HostPort)
	if out := warn([]string{"web"}); !strings.Contains(out, "This filtered run turns off "+url+" until you run coop up again") ||
		!strings.Contains(out, "reaches web on a private network") {
		t.Fatalf("warning = %q", out)
	}
	if out := warn([]string{"db"}); out != "" {
		t.Fatalf("a run that leaves web alone warned: %q", out)
	}
	t.Setenv("COOP_TEST_INSPECT", inspect(ports[0].HostPort+1))
	if out := warn([]string{"web"}); out != "" {
		t.Fatalf("a service without its coop up port warned: %q", out)
	}
}
