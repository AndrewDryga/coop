package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestPlacementReservesMachineAndSharedAccounts(t *testing.T) {
	c, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.SetAccountLimit("claude@demo", 8); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Invite("host", "linux", false); err != nil {
		t.Fatal(err)
	}
	job := workerproto.JobSpec{Version: 2, Targets: []string{"claude@demo"}, Mode: "normal", Companions: []workerproto.JobCompanion{}, Egress: workerproto.JobEgress{Mode: "open", Rules: []workerproto.JobRule{}}, Environment: map[string]string{}, Check: workerproto.JobCheck{Argv: []string{}, Environment: map[string]string{}}, Limits: workerproto.JobLimits{MaxTurns: 2, MaxQueuedTurns: 1, MaxQueuedBytes: 1 << 20, TurnTimeoutMS: 60000, MaxPatchBytes: 1 << 20}}
	for _, item := range []struct {
		id  string
		cpu int
	}{{"large", 4000}, {"fits", 2000}, {"second", 1000}} {
		job.JobRef = item.id
		job.Resources = workerproto.JobResources{CPUMillis: item.cpu, MemoryBytes: 1 << 30, PIDs: 128}
		raw, err := json.Marshal(job)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Submit("linux", raw, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	job.ModelCredentials = "controller"
	raw, err := job.CanonicalDocument()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Submit("linux", raw, "hello"); err == nil || !strings.Contains(err.Error(), "Ryker") {
		t.Fatalf("submitted unsupported central model job: %v", err)
	}
	job.ModelCredentials, job.JobRef = "", "with-secrets"
	job.Secrets = map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}
	if raw, err = job.CanonicalDocument(); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Submit("linux", raw, "hello"); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Fatalf("the fleet took a job whose secret values it would keep: %v", err)
	}
	job.Secrets = nil
	w := workerproto.WorkerHello{ID: "host", WorkspaceRef: "linux", Capabilities: []workerproto.Capability{{Name: "job-setup", Version: "2"}}, Capacity: workerproto.Capacity{TurnSlotsFree: 8, TurnSlotsTotal: 8, Machine: &workerproto.MachineCapacity{Daemon: strings.Repeat("a", 64), CPUMillis: 2500, FreeCPUMillis: 2500, MemoryBytes: 2 << 30, FreeMemoryBytes: 2 << 30}}}
	placeOnce := func() {
		t.Helper()
		tx, err := c.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = place(tx, w); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	want := func(id, stage string) {
		t.Helper()
		s, err := c.Status(id)
		if err != nil || s.Stage != stage {
			t.Fatalf("%s: %s, %v", id, s.Stage, err)
		}
	}
	placeOnce()
	want("fits", "queued")
	w.AccountUsage = &workerproto.AccountUsage{Accounts: []workerproto.AccountUsageAccount{{Account: "claude@other", SignIn: workerproto.AccountSignedIn}}}
	placeOnce()
	want("fits", "queued")
	w.AccountUsage.Accounts[0].Account = "claude@demo"
	placeOnce()
	placeOnce()
	want("fits", "creating")
	want("large", "queued")
	want("second", "queued")
	tx, err := c.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	unavailable := false
	later := now.Add(time.Hour)
	if err = observeQuota(tx, &workerproto.AccountUsage{Accounts: []workerproto.AccountUsageAccount{{Account: "claude@demo", SignIn: workerproto.AccountSignedIn, CheckedAt: &now, Limits: []workerproto.AccountUsageLimit{{Available: &unavailable, ResetsAt: &later}}}}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE jobs SET stage='completed' WHERE id='fits'"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	placeOnce()
	want("second", "queued")
}

// A six-container job needs both proofs. A second offer must also count
// the pending first job's smaller services, even before its daemon reports them.
func TestPlacementReservesTheWholeServiceStack(t *testing.T) {
	c, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.SetAccountLimit("claude@demo", 8); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Invite("host", "linux", false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../testdata/protocol/job-digest-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Vectors []struct{ Job workerproto.JobSpec }
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	job := vectors.Vectors[0].Job
	job.Targets = []string{"claude@demo"}
	job.RepositoryReadOnly = false
	job.Resources = workerproto.JobResources{CPUMillis: 500, MemoryBytes: 2816 << 20, PIDs: 128}
	job.Runtime = &workerproto.JobRuntime{Version: 1, MaxServices: 5, Compose: "compose.yml", Environment: map[string]string{}, ServiceMemoryBytes: 590558003}
	for _, id := range []string{"stack", "another"} {
		job.JobRef = id
		doc, err := job.CanonicalDocument()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Submit("linux", doc, "test"); err != nil {
			t.Fatal(err)
		}
	}
	m := &workerproto.MachineCapacity{Daemon: strings.Repeat("a", 64), CPUMillis: 6000, FreeCPUMillis: 6000}
	w := workerproto.WorkerHello{ID: "host", WorkspaceRef: "linux", Capabilities: []workerproto.Capability{{Name: "job-setup", Version: "2"}, {Name: "project-runtime", Version: "1"}, {Name: "project-service-budget", Version: "1"}}, Capacity: workerproto.Capacity{TurnSlotsFree: 8, TurnSlotsTotal: 8, Machine: m}, AccountUsage: &workerproto.AccountUsage{Accounts: []workerproto.AccountUsageAccount{{Account: "claude@demo", SignIn: workerproto.AccountSignedIn}}}}
	try := func(bytes int64, id, want string) {
		t.Helper()
		m.MemoryBytes, m.FreeMemoryBytes = bytes, bytes
		tx, err := c.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = place(tx, w); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		s, err := c.Status(id)
		if err != nil || s.Stage != want {
			t.Fatalf("%s with %d bytes: got %s, want %s (%v)", id, bytes, s.Stage, want, err)
		}
	}
	const charge = (2816 << 20) + 5*590558003
	try(charge, "stack", "queued")
	w.Capabilities = append(w.Capabilities, workerproto.Capability{Name: "project-service-memory", Version: "1"})
	try(charge-1, "stack", "queued")
	try(charge, "stack", "creating")
	try(2*charge-1, "another", "queued")
	try(2*charge, "another", "creating")
}
