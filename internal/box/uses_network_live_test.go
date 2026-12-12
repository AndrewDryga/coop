//go:build networkruntimee2e

package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A filtered consumer reaches a filtered producer's dev server over the pair's private network, at
// the localhost URL the host browser uses, and nothing else of it. The producer answers there only
// on the port uses: maps, and can open no connection into that network: not to the consumer, not
// to another box on it. An open box on the network stands in for an open consumer.
func TestRestrictedNetworkUsesReach(t *testing.T) {
	root := os.Getenv("COOP_NETWORK_TRIAL_STATE")
	if root == "" {
		t.Skip("requires COOP_NETWORK_TRIAL_STATE and a local Docker daemon")
	}
	// The approval below goes to Coop's state folder, which this test binary keeps in its own
	// temporary folder (testutil/teststate).
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	build, cancelBuild := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancelBuild()
	docker, err := runtime.BindDocker(build, runtime.Runtime{Name: "docker"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	candidate, err := BuildNetworkCandidate(build, docker, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	clients := qualifiedClients(t, candidate)

	producer := usesLiveRepo(t, "serve:\n  ports:\n    - {port: 8000, name: web}\n")
	consumer := usesLiveRepo(t, "uses:\n  server:\n    repo: github.com/example/producer\n    env:\n      API_URL: web\n")
	if err := SetUsesOverride(consumer, "server", "", producer); err != nil {
		t.Fatal(err)
	}
	p, err := project.Load(consumer)
	if err != nil {
		t.Fatal(err)
	}
	review, err := ReviewUses(build, consumer, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	pair := usesNetworkName(consumer, producer)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := docker.RemoveNetwork(ctx, pair); err != nil {
			t.Errorf("the pair network was not removed: %v", err)
		}
	}()
	hostPort := project.HostPort(producer, 8000)

	// Fail closed: with another container on the producer's fixed address, the filtered producer's
	// controller cannot join the pair network its gateway admits, so the launch ends before the
	// agent's box exists.
	planned, err := ensureUsesNetwork(build, docker, consumer, producer)
	if err != nil {
		t.Fatal(err)
	}
	squatter := runtime.DockerRef{Name: "coop-net-e2e-uses-squatter", Labels: map[string]string{"coop.network.test": "uses"}}
	_ = docker.RemoveContainer(build, squatter)
	if squatter.ID, err = docker.CreateContainer(build, runtime.DockerCreate{Ref: squatter, Image: candidate.ClientImage,
		Options: []string{"--entrypoint", "python3", "--user", "0:0"}, Command: []string{"-c", "import time; time.sleep(600)"}}); err != nil {
		t.Fatal(err)
	}
	if err := docker.ConnectNetworkAt(build, pair, squatter, planned.producer()); err != nil {
		_ = docker.RemoveContainer(build, squatter)
		t.Fatal(err)
	}
	if err := docker.StartContainer(build, squatter); err != nil {
		_ = docker.RemoveContainer(build, squatter)
		t.Fatal(err)
	}
	refused := runUsesLiveBox(store, candidate, clients, producer, t.TempDir(), "touch /workspace/.started", true)
	if err := docker.RemoveContainer(build, squatter); err != nil {
		t.Fatalf("the container on the producer's address was not removed: %v", err)
	}
	if _, started := os.Stat(filepath.Join(producer, ".started")); refused.err == nil || !strings.Contains(refused.err.Error(), "could not join them") || started == nil {
		t.Fatalf("a producer that could not join its pair network: exit %d, %v, started: %v\n%s", refused.code, refused.err, started == nil, refused.output)
	}
	t.Logf("a producer that could not join its pair network: %v", refused.err)

	// The producer serves 8000, which uses: maps, and 8001, which nothing maps, on every address.
	// It probes the targets the test hands it, then waits to be stopped.
	producerScript := transportProbe + `
mkdir -p /tmp/a /tmp/b && echo coop-producer > /tmp/a/index.html && echo coop-other > /tmp/b/index.html
python3 -m http.server 8000 --bind 0.0.0.0 --directory /tmp/a >/dev/null 2>&1 &
python3 -m http.server 8001 --bind 0.0.0.0 --directory /tmp/b >/dev/null 2>&1 &
await() { i=0; until [ -f "/workspace/$1" ]; do i=$((i+1)); [ $i -lt 1200 ] || { echo "FAIL waiting for $1"; exit 1; }; sleep 0.2; done; }
until [ "$(probe tcp 127.0.0.1 8000)$(probe tcp 127.0.0.1 8001)" = ALLOWEDALLOWED ]; do sleep 0.2; done
touch /workspace/.ready
await .targets
read consumer sibling < /workspace/.targets
expect REFUSED "the producer opens a connection to the consumer" "$(probe tcp "$consumer" 7000)"
expect REFUSED "the producer opens a connection to an open box"  "$(probe tcp "$sibling" 7000)"
touch /workspace/.probed
await .stop
exit $failed
`
	producerDone := make(chan usesLiveResult, 1)
	producerConfig := t.TempDir()
	go func() {
		producerDone <- runUsesLiveBox(store, candidate, clients, producer, producerConfig, producerScript, true)
	}()
	if err := usesLiveAwait(producer, ".ready", producerDone); err != nil {
		t.Fatal(err)
	}
	networks, err := docker.Networks(build)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(networks, func(n runtime.DockerNetwork) bool { return n.Name == pair })
	if i < 0 {
		t.Fatalf("the producer made no network %s for its consumer", pair)
	}
	network, err := readUsesNetwork(networks[i], usesLabels(consumer, producer))
	if err != nil {
		t.Fatal(err)
	}
	producerAddress := network.producer()

	// An open box on the network: it reaches the mapped port and nothing else of the producer.
	sibling := runtime.DockerRef{Name: "coop-net-e2e-uses-open", Labels: map[string]string{"coop.network.test": "uses"}}
	_ = docker.RemoveContainer(build, sibling)
	id, err := docker.CreateContainer(build, runtime.DockerCreate{Ref: sibling, Image: candidate.ClientImage,
		Options: []string{"--network", pair, "--entrypoint", "python3", "--user", "0:0"}, Command: []string{"-m", "http.server", "7000"}})
	if err != nil {
		t.Fatal(err)
	}
	sibling.ID = id
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := docker.RemoveContainer(ctx, sibling); err != nil {
			t.Errorf("the open box was not removed: %v", err)
		}
	}()
	if err := docker.StartContainer(build, sibling); err != nil {
		t.Fatal(err)
	}
	// Its own listener answers (once it is up), so the producer's refusals below are its rules.
	for _, probe := range []struct{ address, port, want string }{
		{"127.0.0.1", "7000", "ALLOWED"}, {producerAddress.String(), "8000", "ALLOWED"}, {producerAddress.String(), "8001", "REFUSED"},
	} {
		var got []byte
		var err error
		for range 50 {
			got, err = docker.ExecRead(build, sibling, 4096, "python3", "-c", usesLiveProbe, probe.address, probe.port)
			if probe.want != "ALLOWED" || err == nil && strings.TrimSpace(string(got)) == probe.want {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil || strings.TrimSpace(string(got)) != probe.want {
			t.Errorf("an open box on the network reaching %s:%s: %q %v, want %s", probe.address, probe.port, got, err, probe.want)
		}
	}

	members, err := docker.NetworkMembers(build, pair)
	if err != nil {
		t.Fatal(err)
	}
	siblingAddress := members[id]
	if !siblingAddress.IsValid() {
		t.Fatal("the open box has no address on the pair network")
	}

	consumerScript := transportProbe + fmt.Sprintf(`
get() { python3 -c 'import sys, urllib.request; print(urllib.request.urlopen(sys.argv[1], timeout=8).read().decode().strip())' "$1" 2>/dev/null || echo REFUSED; }
python3 -m http.server 7000 --bind 0.0.0.0 >/dev/null 2>&1 &
until [ "$(probe tcp 127.0.0.1 7000)" = ALLOWED ]; do sleep 0.2; done
touch /workspace/.ready
i=0; until [ -f /workspace/.go ]; do i=$((i+1)); [ $i -lt 1200 ] || { echo "FAIL waiting for .go"; exit 1; }; sleep 0.2; done
expect "API_URL=http://localhost:%[1]d" "the variable names the browser's URL"  "API_URL=$API_URL"
expect coop-producer "the producer's mapped port at localhost:%[1]d"           "$(get http://localhost:%[1]d/)"
expect coop-producer "the producer's mapped port at its address"               "$(get http://%[2]s:8000/)"
expect REFUSED       "the producer's port nothing maps"                        "$(probe tcp %[2]s 8001)"
expect REFUSED       "the open box on the network"                             "$(probe tcp %[3]s 7000)"
exit $failed
`, hostPort, producerAddress, siblingAddress)
	consumerDone := make(chan usesLiveResult, 1)
	consumerConfig := t.TempDir()
	go func() {
		consumerDone <- runUsesLiveBox(store, candidate, clients, consumer, consumerConfig, consumerScript, false)
	}()
	if err := usesLiveAwait(consumer, ".ready", consumerDone); err != nil {
		t.Fatal(err)
	}
	if members, err = docker.NetworkMembers(build, pair); err != nil {
		t.Fatal(err)
	}
	var consumerAddress netip.Addr
	for member, address := range members {
		if member != id && address != producerAddress {
			consumerAddress = address
		}
	}
	if !consumerAddress.IsValid() || len(members) != 3 {
		t.Fatalf("the pair network holds %v, not the producer, the consumer and the open box", members)
	}
	if err := os.WriteFile(filepath.Join(producer, ".targets"), []byte(consumerAddress.String()+" "+siblingAddress.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := usesLiveAwait(producer, ".probed", producerDone); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumer, ".go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	consumerResult := <-consumerDone
	if err := os.WriteFile(filepath.Join(producer, ".stop"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	producerResult := <-producerDone
	t.Logf("producer:\n%s", producerResult.output)
	t.Logf("consumer:\n%s", consumerResult.output)
	for name, result := range map[string]usesLiveResult{"producer": producerResult, "consumer": consumerResult} {
		if result.err != nil || result.code != 0 || strings.Contains(result.output, "FAIL") {
			t.Errorf("the %s's case failed: exit %d, %v", name, result.code, result.err)
		}
	}
}

// usesLiveProbe connects once and says whether it got through.
const usesLiveProbe = `
import socket, sys
try:
    socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=5).close()
    print("ALLOWED")
except Exception:
    print("REFUSED")
`

type usesLiveResult struct {
	code   int
	err    error
	output string
}

func usesLiveRepo(t *testing.T, policy string) string {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err == nil {
		err = os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(policy), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// runUsesLiveBox runs one filtered box through the private smoke seam, as runTransportCase does,
// with no rule of its own: everything it reaches, it reaches through uses:.
func runUsesLiveBox(store *networkstate.Store, candidate networkstate.CandidateSpec, clients []networkstate.QualifiedClient, repo, configDir, script string, serve bool) usesLiveResult {
	smoke, err := store.BeginQualification(candidate, clients)
	if err != nil {
		return usesLiveResult{code: -1, err: err}
	}
	cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", Egress: "filtered", Memory: "256m", Pids: "128", CPUs: "1", NoNewPrivileges: true}
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		return usesLiveResult{code: -1, err: err}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	var output bytes.Buffer
	spec := RunSpec{Repo: repo, Workdir: "/workspace", Batch: true, Quiet: true, Ctx: ctx, Stdout: &output, Stderr: &output, Serve: serve,
		CapturedEgress: &CapturedEgress{Store: store, Project: repo, Fingerprint: policy.Fingerprint}, Cmd: []string{"sh", "-c", script}}
	code, err := runWithNetworkSmoke(cfg, runtime.Runtime{Name: "docker"}, spec, defaultCompositionArtifactOps(), &networkSmokeLaunch{authority: smoke})
	return usesLiveResult{code: code, err: err, output: output.String()}
}

// usesLiveAwait waits for a box to touch name in its workspace, or to end first.
func usesLiveAwait(repo, name string, done chan usesLiveResult) error {
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(repo, name)); err == nil {
			return nil
		}
		select {
		case result := <-done:
			done <- result
			return fmt.Errorf("the box ended before %s: exit %d, %v\n%s", name, result.code, result.err, result.output)
		case <-time.After(200 * time.Millisecond):
		}
	}
	return errors.New("the box did not reach " + name + " in time")
}
