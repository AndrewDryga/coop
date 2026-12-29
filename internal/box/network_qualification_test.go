package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/gatewayimage"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestNetworkQualificationBindsCurrentDefinitionAndEntireRuntime(t *testing.T) {
	platform := agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"}
	definition, _, closure, err := lockedImageDefinition(platform)
	if err != nil {
		t.Fatal(err)
	}
	binding := networkstate.RuntimeBinding{HostFamily: "darwin", Endpoint: "unix:///fixture.sock", DaemonID: "fixture", OS: "linux", Architecture: "arm64",
		ServerVersion: "29.4.0", KernelVersion: "fixture", SecurityOptions: []string{"name=seccomp,profile=builtin"}}
	candidate := networkstate.CandidateSpec{
		Runtime: binding, ClientImage: "sha256:" + strings.Repeat("b", 64), GatewayImage: "sha256:" + strings.Repeat("c", 64),
		ClientDefinition: definition.Labels["coop.clients.definition"], ClientClosure: closure.Digest, GatewaySource: gatewayimage.Fingerprint(),
		Libc: "glibc", NodeBase: pinnedNodeImage, GoBase: gatewayimage.GoBase()}
	for _, override := range []string{"", candidate.ClientImage} {
		if err := verifyNetworkCandidate(candidate, binding, override); err != nil {
			t.Fatal("current exact binding rejected", err)
		}
	}
	for _, override := range []string{"coop-clients:latest", "sha256:" + strings.Repeat("f", 64), candidate.GatewayImage} {
		if err := verifyNetworkCandidate(candidate, binding, override); err == nil {
			t.Fatal("foreign image override accepted")
		}
	}
	for name, change := range map[string]func(*networkstate.RuntimeBinding){
		"host":     func(b *networkstate.RuntimeBinding) { b.HostFamily = "linux" },
		"endpoint": func(b *networkstate.RuntimeBinding) { b.Endpoint = "unix:///changed.sock" },
		"daemon":   func(b *networkstate.RuntimeBinding) { b.DaemonID = "changed" },
		"arch":     func(b *networkstate.RuntimeBinding) { b.Architecture = "amd64" },
		"engine":   func(b *networkstate.RuntimeBinding) { b.ServerVersion = "29.4.1" },
		"kernel":   func(b *networkstate.RuntimeBinding) { b.KernelVersion = "changed" },
		"security": func(b *networkstate.RuntimeBinding) { b.SecurityOptions = nil },
	} {
		t.Run(name, func(t *testing.T) {
			changed := binding
			change(&changed)
			if err := verifyNetworkCandidate(candidate, changed, ""); err == nil {
				t.Fatal("changed runtime inherited qualification")
			}
		})
	}
	for name, change := range map[string]func(*networkstate.CandidateSpec){
		"definition": func(c *networkstate.CandidateSpec) { c.ClientDefinition = strings.Repeat("f", 64) },
		"closure":    func(c *networkstate.CandidateSpec) { c.ClientClosure = strings.Repeat("f", 64) },
		"gateway":    func(c *networkstate.CandidateSpec) { c.GatewaySource = strings.Repeat("f", 64) },
		"node":       func(c *networkstate.CandidateSpec) { c.NodeBase = "node:latest" },
		"go":         func(c *networkstate.CandidateSpec) { c.GoBase = "golang:latest" },
		"libc":       func(c *networkstate.CandidateSpec) { c.Libc = "musl" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := candidate
			change(&changed)
			if err := verifyNetworkCandidate(changed, binding, ""); err == nil {
				t.Fatal("stale definition inherited qualification")
			}
		})
	}
}

func TestSetupClientCandidateRequiresOnlyTheGatewayToHaveChanged(t *testing.T) {
	_, _, current, _ := qualificationInventoryFixture(t)
	spec, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: current.Runtime.OS, Architecture: current.Runtime.Architecture, Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	old := current
	old.GatewaySource = strings.Repeat("f", 64)
	choose := func(candidate networkstate.CandidateSpec) string {
		return setupClientCandidate([]networkstate.Qualification{{Candidate: candidate}}, current.Runtime, spec, current.ClientImage, networkstate.CandidateSpec{}).ClientImage
	}
	if choose(old) != current.ClientImage || choose(current) != "" {
		t.Fatal("reuse is limited to a gateway change")
	}
	records := []networkstate.Qualification{{Candidate: current}, {Candidate: old}}
	if setupClientCandidate(records, current.Runtime, spec, current.ClientImage, current).ClientImage != "" {
		t.Fatal("an older gateway overrode the latest successful setup")
	}
	for name, change := range map[string]func(*networkstate.CandidateSpec){
		"retagged":   func(c *networkstate.CandidateSpec) { c.ClientImage = c.GatewayImage },
		"daemon":     func(c *networkstate.CandidateSpec) { c.Runtime.DaemonID = "other" },
		"definition": func(c *networkstate.CandidateSpec) { c.ClientDefinition = "" },
		"closure":    func(c *networkstate.CandidateSpec) { c.ClientClosure = "" },
		"libc":       func(c *networkstate.CandidateSpec) { c.Libc = "musl" },
		"node":       func(c *networkstate.CandidateSpec) { c.NodeBase = "" },
		"go":         func(c *networkstate.CandidateSpec) { c.GoBase = "" },
	} {
		changed := old
		change(&changed)
		if choose(changed) != "" {
			t.Errorf("reused client despite changed %s", name)
		}
	}
}

func TestNetworkSmokeCannotFallThroughToOpenRun(t *testing.T) {
	code, err := runWithNetworkSmoke(&config.Config{}, runtime.Runtime{}, RunSpec{Ctx: context.Background()}, defaultCompositionArtifactOps(), &networkSmokeLaunch{})
	if code != -1 || err == nil || !strings.Contains(err.Error(), "requires a filtered capture") {
		t.Fatal("preflight reached ordinary host work", code, err)
	}
	for _, name := range []string{"AllowUnqualified", "Smoke", "SmokePurpose"} {
		if _, found := reflect.TypeFor[RunSpec]().FieldByName(name); found {
			t.Fatal("public run spec contains a preflight bypass")
		}
	}
}

// A built image pair is construction, not proof. Only a completed host record
// can hand a workload an image, and a missing or forged reference fails.
func TestNetworkCaptureRequiresACompletedQualification(t *testing.T) {
	f, d := filteredFixture(t)
	capture := &CapturedEgress{Store: f.store, Project: f.record.Project, Fingerprint: f.policy.Fingerprint}
	for _, id := range []string{"", strings.Repeat("f", 64)} {
		capture.QualificationID = id
		if got, err := capturedNetworkCandidate(capture, f.policy, nil); err == nil || got.ClientImage != "" {
			t.Fatal("missing or forged reference became qualification")
		}
	}
	// A preflight launch carries its own unproven candidate, and only when the
	// capture claims no completed record of its own.
	smoke := &networkSmokeLaunch{authority: d.smoke}
	got, err := capturedNetworkCandidate(&CapturedEgress{Store: f.store}, f.policy, smoke)
	if err != nil || got.ClientImage != f.image {
		t.Fatal("preflight permit lost its candidate", got, err)
	}
	if _, err := capturedNetworkCandidate(capture, f.policy, smoke); err == nil {
		t.Fatal("preflight permit reused a workload record reference")
	}
}

func qualificationInventoryFixture(t *testing.T) (runtime.Runtime, *runtime.Docker, networkstate.CandidateSpec, string) {
	t.Helper()
	t.Setenv("DOCKER_CONTEXT", "")
	images := t.TempDir()
	t.Setenv("DOCKER_HOST", dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/networks" {
			_, _ = w.Write([]byte(`[{"Id":"fixture","Name":"bridge","Scope":"local","IPAM":{"Config":[{"Subnet":"192.0.2.0/24","Gateway":"192.0.2.1"}]}}]`))
			return
		}
		if r.URL.Path == "/info" {
			_ = json.NewEncoder(w).Encode(dockersock.Info{ID: "fixture-daemon", ServerVersion: "29.4.0", KernelVersion: "fixture", OSType: "linux", Architecture: "aarch64"})
			return
		}
		name := strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json"), "sha256:")
		if strings.Contains(name, "/") {
			http.NotFound(w, r)
			return
		}
		data, err := os.ReadFile(filepath.Join(images, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})))
	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 91\n"), 0700); err != nil {
		t.Fatal(err)
	}
	rt := runtime.Runtime{Name: shim}
	docker, err := runtime.InspectDocker(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	binding := networkRuntimeBinding(docker.Info(), docker.Endpoint())
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{OS: binding.OS, Architecture: binding.Architecture, Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	candidate := networkstate.CandidateSpec{Runtime: binding, ClientImage: "sha256:" + strings.Repeat("b", 64), GatewayImage: "sha256:" + strings.Repeat("a", 64), ClientDefinition: definition.Labels["coop.clients.definition"], ClientClosure: closure.Digest, GatewaySource: gatewayimage.Fingerprint(), Libc: "glibc", NodeBase: pinnedNodeImage, GoBase: gatewayimage.GoBase()}
	return rt, docker, candidate, images
}

func writeQualificationImageFixture(t *testing.T, dir, requested, actual string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"Id": actual, "Config": map[string]any{"Labels": map[string]string{}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strings.TrimPrefix(requested, "sha256:")), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// Synthetic persisted record for selection/admission tests, not runtime smoke proof.
func writeQualificationFixture(t *testing.T, store *networkstate.Store, candidate networkstate.CandidateSpec, client egress.Client, at time.Time) networkstate.Qualification {
	t.Helper()
	q := networkstate.Qualification{Version: 2, Contract: networkstate.QualificationContract, Candidate: candidate, Clients: []networkstate.QualifiedClient{{Provider: "claude", Client: client, Version: "fixture"}}, SmokeRun: strings.Repeat("1", 32), CompletedAt: at.UTC()}
	data, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(append([]byte("network-qualification-v2\x00"), data...))
	q.ID = hex.EncodeToString(sum[:])
	data, err = json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Path(), "qualification-"+q.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Qualification(q.ID)
	if err != nil {
		t.Fatal("invalid synthetic qualification fixture", err)
	}
	return got
}

func TestProjectBuildRequiresQualifiedTaggedClient(t *testing.T) {
	_, docker, base, images := qualificationInventoryFixture(t)
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tag := clientImageTag(base.ClientDefinition)
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, id := range []string{base.ClientImage, base.GatewayImage} {
		writeQualificationImageFixture(t, images, id, id)
	}
	first := writeQualificationFixture(t, store, base, egress.ClientACP, stamp)
	current := func() (*networkstate.Qualification, error) {
		return projectBuildQualification(t.Context(), docker, store, egress.Snapshot{Mode: egress.Filtered})
	}
	if got, err := current(); err != nil || got != nil {
		t.Fatal("missing build tag must trigger setup", got, err)
	}
	newer := base
	newer.ClientImage = "sha256:" + strings.Repeat("c", 64)
	writeQualificationImageFixture(t, images, newer.ClientImage, newer.ClientImage)
	writeQualificationImageFixture(t, images, tag, newer.ClientImage)
	if err := store.ApproveProjectBuild("docker-stock-"+tag, base.ClientDefinition, newer.ClientImage); err != nil {
		t.Fatal(err)
	}
	stock := func() (*networkstate.Qualification, error) {
		return currentQualification(t.Context(), docker, store, egress.Snapshot{Mode: egress.Filtered}, "")
	}
	if got, err := stock(); err != nil || got != nil {
		t.Fatal("a new stock launch used the superseded client", got, err)
	}
	if _, err := store.HoldQualification(t.Context(), first.ID); err != nil {
		t.Fatal("an existing capture lost its proof", err)
	}
	setups := 0
	got, err := ensureNetworkQualification(t.Context(), current, func(context.Context) error {
		setups++
		writeQualificationFixture(t, store, newer, egress.ClientACP, stamp.Add(time.Hour))
		return nil
	})
	if err != nil || setups != 1 || got == nil || got.Candidate.ClientImage != newer.ClientImage {
		t.Fatal("stale pair despite setup", got, err, setups)
	}
	if got, err := stock(); err != nil || got == nil || got.Candidate.ClientImage != newer.ClientImage {
		t.Fatal("new proof unavailable", got, err)
	}
	writeQualificationImageFixture(t, images, tag, base.ClientImage)
	if got, err := current(); err != nil || got == nil || got.ID != first.ID {
		t.Fatal("expected the matching older pair", got, err)
	}
	if err := os.WriteFile(filepath.Join(images, tag), []byte("bad response"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := current(); err == nil {
		t.Fatal("an inspection error must not trigger a rebuild")
	}
}

func TestCurrentQualificationSelectsNewestCompatiblePresentImagePair(t *testing.T) {
	for _, name := range []string{"newest", "stale definition", "other daemon", "missing client", "missing gateway", "replaced client", "wrong client kind", "none compatible"} {
		t.Run(name, func(t *testing.T) {
			_, docker, base, images := qualificationInventoryFixture(t)
			store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			older := writeQualificationFixture(t, store, base, egress.ClientACP, stamp)
			for _, id := range []string{base.ClientImage, base.GatewayImage} {
				writeQualificationImageFixture(t, images, id, id)
			}
			candidate := base
			candidate.ClientImage = "sha256:" + strings.Repeat("c", 64)
			candidate.GatewayImage = "sha256:" + strings.Repeat("d", 64)
			client := egress.ClientACP
			switch name {
			case "stale definition", "none compatible":
				candidate.ClientDefinition = strings.Repeat("f", 64)
			case "other daemon":
				candidate.Runtime.DaemonID = "another-daemon"
			case "wrong client kind":
				client = egress.ClientCLI
			}
			newer := writeQualificationFixture(t, store, candidate, client, stamp.Add(time.Hour))
			if name != "missing client" {
				actual := candidate.ClientImage
				if name == "replaced client" {
					actual = "sha256:" + strings.Repeat("e", 64)
				}
				writeQualificationImageFixture(t, images, candidate.ClientImage, actual)
			}
			if name != "missing gateway" {
				writeQualificationImageFixture(t, images, candidate.GatewayImage, candidate.GatewayImage)
			}
			if name == "none compatible" {
				if err := os.Remove(filepath.Join(store.Path(), "qualification-"+older.ID+".json")); err != nil {
					t.Fatal(err)
				}
			}
			policy := egress.Snapshot{Mode: egress.Filtered, Dependencies: []egress.Dependency{{Provider: "claude", Client: egress.ClientACP}}}
			got, err := currentQualification(t.Context(), docker, store, policy, "")
			if err != nil {
				t.Fatal(err)
			}
			if name == "none compatible" {
				if got != nil {
					t.Fatalf("unqualified candidate selected: %+v", got)
				}
				return
			}
			want := older.ID
			if name == "newest" {
				want = newer.ID
			}
			if got == nil || got.ID != want {
				t.Fatalf("selected %+v, want %s", got, want)
			}
		})
	}
}

// A policy the runtime cannot enforce fails every record alike, and no setup changes the policy.
// Read as a missing proof, it set the host up again on every launch only to fail with "does not
// cover this run"; it is refused as itself, with a current record right there.
func TestCurrentQualificationRefusesAPolicyNoSetupCanCover(t *testing.T) {
	_, docker, candidate, images := qualificationInventoryFixture(t)
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record := writeQualificationFixture(t, store, candidate, egress.ClientACP, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	for _, id := range []string{candidate.ClientImage, candidate.GatewayImage} {
		writeQualificationImageFixture(t, images, id, id)
	}
	dependencies := []egress.Dependency{{Provider: "claude", Client: egress.ClientACP}}
	supported := egress.Snapshot{Mode: egress.Filtered, Dependencies: dependencies, Grants: []egress.Grant{
		{Rule: egress.Rule{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{8443}}}}}
	if got, err := currentQualification(t.Context(), docker, store, supported, ""); err != nil || got == nil || got.ID != record.ID {
		t.Fatalf("a supported policy = %+v, %v; want the current record", got, err)
	}
	clash := supported
	clash.Grants = append(clash.Grants, egress.Grant{Rule: egress.Rule{To: egress.Destination{CIDR: "1.1.1.1/32"}, Protocol: "tcp", Ports: []int{8443}}})
	got, err := currentQualification(t.Context(), docker, store, clash, "")
	if got != nil || err == nil || !strings.Contains(err.Error(), "raw tcp to 1.1.1.1/32 on port 8443 clashes with a TLS rule") {
		t.Fatalf("a clash = %+v, %v; want it refused as itself", got, err)
	}
}

// Moving a worker to another kernel stranded every filtered conversation, even
// after explicit net setup succeeded. Future runs need fresh proof, not rewritten history.
func TestSessionContinuesWithFreshProofAndKeepsItsFrozenAuthority(t *testing.T) {
	for _, name := range []string{"qualified", "no fresh proof", "wrong client kind", "missing image", "changed daemon"} {
		t.Run(name, func(t *testing.T) {
			_, docker, candidate, images := qualificationInventoryFixture(t)
			store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			old := candidate
			old.Runtime.KernelVersion = "previous-kernel"
			if name == "changed daemon" {
				old.Runtime.DaemonID = "previous-daemon"
			}
			prior := writeQualificationFixture(t, store, old, egress.ClientACP, stamp)
			oldPath := filepath.Join(store.Path(), "qualification-"+prior.ID+".json")
			before, err := os.ReadFile(oldPath)
			if err != nil {
				t.Fatal(err)
			}
			var fresh networkstate.Qualification
			if name != "no fresh proof" {
				client := egress.ClientACP
				if name == "wrong client kind" {
					client = egress.ClientCLI
				}
				fresh = writeQualificationFixture(t, store, candidate, client, stamp.Add(time.Hour))
			}
			for _, id := range []string{candidate.ClientImage, candidate.GatewayImage} {
				if name != "missing image" {
					writeQualificationImageFixture(t, images, id, id)
				}
			}
			capture := &CapturedEgress{Store: store, QualificationID: prior.ID, SessionID: "remote_continuity", Fingerprint: strings.Repeat("e", 64)}
			policy := egress.Snapshot{Mode: egress.Filtered, Dependencies: []egress.Dependency{{Provider: "claude", Client: egress.ClientACP}}}
			frozenPolicy, err := json.Marshal(policy)
			if err != nil {
				t.Fatal(err)
			}
			selected, id, err := sessionLaunchQualification(t.Context(), docker, capture, policy, prior.Candidate, "")
			if name == "qualified" {
				if err != nil || id != fresh.ID || !reflect.DeepEqual(selected, candidate) {
					t.Fatalf("fresh explicit setup did not restore the existing session: id=%s err=%v", id, err)
				}
			} else if err == nil {
				t.Fatal("session launched without a compatible completed proof")
			}
			after, readErr := os.ReadFile(oldPath)
			if readErr != nil || string(before) != string(after) {
				t.Fatal("historical qualification changed", readErr)
			}
			afterPolicy, _ := json.Marshal(policy)
			if capture.QualificationID != prior.ID || capture.Fingerprint != strings.Repeat("e", 64) || string(afterPolicy) != string(frozenPolicy) {
				t.Fatal("frozen session authority changed")
			}
		})
	}
}

func TestSessionImageIdentityUsesFreshProofWhenTheOldPairIsGone(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprint(fresh), func(t *testing.T) {
			rt, _, candidate, images := qualificationInventoryFixture(t)
			store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			old := candidate
			old.Runtime.KernelVersion = "previous-kernel"
			stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			prior := writeQualificationFixture(t, store, old, egress.ClientACP, stamp)
			ref := networkstate.JobSnapshotRef{JobDigest: strings.Repeat("d", 64), SessionID: "remote_continuity"}
			policy, err := store.CaptureJob(ref, nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			capture := &CapturedEgress{Store: store, QualificationID: prior.ID, SessionID: ref.SessionID, JobDigest: ref.JobDigest, Fingerprint: policy.Fingerprint}
			candidate.ClientImage = "sha256:" + strings.Repeat("e", 64)
			candidate.GatewayImage = "sha256:" + strings.Repeat("f", 64)
			if fresh {
				writeQualificationFixture(t, store, candidate, egress.ClientACP, stamp.Add(time.Hour))
			}
			for _, id := range []string{candidate.ClientImage, candidate.GatewayImage} {
				writeQualificationImageFixture(t, images, id, id)
			}
			image, err := FilteredImageIdentity(t.Context(), rt, capture)
			if fresh {
				if err != nil || image != candidate.ClientImage {
					t.Fatalf("fresh qualified image unavailable after old pair removal: image=%s err=%v", image, err)
				}
			} else if err == nil {
				t.Fatal("unqualified replacement image accepted")
			}
			if capture.QualificationID != prior.ID {
				t.Fatal("frozen qualification changed")
			}
		})
	}
}

// A setup prunes the records newer equal ones replaced, but never one a holder still uses: a box
// start marks its capture's record used, and an unsealed run names its own. A record nothing used
// for ExecutionRetention goes; the newest of its kind always stays.
func TestSetupPrunesSupersededRecordsButSparesHeldAndRunning(t *testing.T) {
	_, _, candidate, _ := qualificationInventoryFixture(t)
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-networkstate.ExecutionRetention - 30*24*time.Hour)
	unused := writeQualificationFixture(t, store, candidate, egress.ClientACP, old)
	held := writeQualificationFixture(t, store, candidate, egress.ClientACP, old.Add(time.Hour))
	running := writeQualificationFixture(t, store, candidate, egress.ClientACP, old.Add(2*time.Hour))
	newest := writeQualificationFixture(t, store, candidate, egress.ClientACP, now)

	// A loop or an editor holding the old record starts a box on it.
	mode := egress.Filtered
	project := t.TempDir()
	policy, err := store.Admit(project, networkstate.Admission{InvocationMode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	capture := &CapturedEgress{Store: store, Project: project, Fingerprint: policy.Fingerprint, QualificationID: held.ID}
	if _, err := capturedNetworkCandidate(capture, policy, nil); err != nil {
		t.Fatal(err)
	}
	// A run launched on another old record has not sealed yet.
	if _, err := store.CreateExecution(t.Context(), networkstate.ExecutionSpec{Project: project, PolicyFingerprint: policy.Fingerprint,
		Runtime: "docker", DaemonID: candidate.Runtime.DaemonID, Endpoint: candidate.Runtime.Endpoint, QualificationID: running.ID,
		ClientImage: candidate.ClientImage, GatewayImage: candidate.GatewayImage}); err != nil {
		t.Fatal(err)
	}

	if removed := pruneSetupRecords(t.Context(), store, now); removed != 1 {
		t.Fatalf("pruned %d records, want only the unused one", removed)
	}
	if _, err := store.Qualification(unused.ID); err == nil {
		t.Fatal("a superseded record nothing used survived")
	}
	for name, id := range map[string]string{"held": held.ID, "running": running.ID, "newest": newest.ID} {
		if _, err := store.Qualification(id); err != nil {
			t.Fatalf("the %s record was pruned: %v", name, err)
		}
	}
}

func TestStockClientReuseRequiresRecordedPinnedBuild(t *testing.T) {
	_, _, current, _ := qualificationInventoryFixture(t)
	spec, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: current.Runtime.OS, Architecture: current.Runtime.Architecture, Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(filepath.Join(t.TempDir(), "network"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	choose := func(id string) networkstate.CandidateSpec {
		return stockClientCandidate(store, current.Runtime, spec, id)
	}
	if choose(current.ClientImage).ClientImage != "" {
		t.Fatal("unrecorded tag accepted")
	}
	if err := store.ApproveProjectBuild("docker-stock-"+spec.Tag, baseDefHash(), current.ClientImage); err != nil {
		t.Fatal(err)
	}
	if got := choose(current.ClientImage); got.ClientImage != current.ClientImage || got.ClientClosure != current.ClientClosure || got.GatewayImage != "" {
		t.Fatal("build proof must provide only the pinned client", got)
	}
	if choose(current.GatewayImage).ClientImage != "" {
		t.Fatal("a retagged image inherited the proof")
	}
	spec.Labels["coop.clients.definition"] = strings.Repeat("0", 64)
	if choose(current.ClientImage).ClientImage != "" {
		t.Fatal("a changed definition inherited the proof")
	}
}
