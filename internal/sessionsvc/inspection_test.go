package sessionsvc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestWorkerInspectionAccessAndSessionEvidence(t *testing.T) {
	service, _ := newHTTPTestSessionService(t)
	defer service.Stop()
	ctx := context.Background()
	s, err := service.CreateRemoteSession(ctx, "create", service.request(t, "private-task"))
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHTTPHandler(service.Service)
	read := func(query string) WorkerInspection {
		t.Helper()
		response := sessionHTTPTestRequest(t, handler, "GET", "/inspect?"+query, "", "", "")
		var result WorkerInspection
		if response.Code != http.StatusOK || response.Body.Len() >= 8192 || json.Unmarshal(response.Body.Bytes(), &result) != nil || strings.Contains(response.Body.String(), "private-task") || strings.Contains(response.Body.String(), s.Workspace) {
			t.Fatalf("%s: %d %s", query, response.Code, response.Body)
		}
		return result
	}
	if health := read("section=health").Health; !health.Ready || health.Capabilities.JobSpecVersions[0] != 2 || !health.Accepted.IsZero() {
		t.Fatalf("health = %+v", health)
	}
	if c := read("section=capacity").Capacity; c.SessionSlotsTotal == 0 || c.SessionSlotsTotal != c.TurnSlotsTotal {
		t.Fatalf("capacity = %+v", c)
	}
	if disk := read("section=storage").Storage; disk == nil {
		t.Fatal("missing storage")
	}
	services := read("section=services&session=" + s.ID)
	if !services.Matches(InspectionRequest{Section: "services", Session: s.ID}) || services.Matches(InspectionRequest{Section: "services", Session: "remote_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}) {
		t.Fatal("service status was not bound to the requested session")
	}
	if items := services.Services; items == nil || len(*items) != 0 {
		t.Fatalf("services = %+v", items)
	}
	if n := read("section=network&session=" + s.ID).Network; n.Mode != "open" || n.Counters != nil || n.Observation != "not_filtered" {
		t.Fatalf("network = %+v", n)
	}
	receipt, err := json.Marshal(map[string]any{"session_id": s.ID, "payload": "private-task"})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"CheckpointWorkspace", "RestoreWorkspaceCheckpoint"} {
		op, _, err := service.store.ReserveOperation(ctx, method, method+"-test", receipt)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.store.MarkOperationRunning(ctx, op.ID, receipt); err != nil {
			t.Fatal(err)
		}
		if method == "CheckpointWorkspace" {
			if err := service.store.CompleteOperation(ctx, op.ID, "workspace_checkpoint", "checkpoint", receipt); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := read("section=session&session=" + s.ID).Session
	if d.ID != s.ID || !d.RestorePending || d.Checkpoints != 1 || d.LastCheckpoint.IsZero() || d.Revision != s.Revision {
		t.Fatalf("details = %+v", d)
	}
	for _, bad := range []string{"section=storage&path=/tmp", "section=session&session=../x", "section=session&session=" + s.ID + "&after=" + s.ID, "section=sessions&section=health", "section=loop"} {
		if res := sessionHTTPTestRequest(t, handler, "GET", "/inspect?"+bad, "", "", ""); res.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d", bad, res.Code)
		}
	}
	if res := sessionHTTPTestRequest(t, handler, "POST", "/inspect?section=health", "", "", ""); res.Code != http.StatusMethodNotAllowed {
		t.Fatalf("write = %d", res.Code)
	}
	if err := (workerproto.APIRequest{Method: "GET", Path: "/inspect?section=health"}).Validate(); err == nil {
		t.Fatal("controller tunnel accepted worker-local inspection")
	}
	for i := range inspectionPageSize {
		id := fmt.Sprintf("remote_%032x", i)
		_, err := service.store.CreateSession(ctx, id, session.CreateSessionRequest{ID: id, Target: "private-task", JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest})
		if err != nil {
			t.Fatal(err)
		}
	}
	page := read("section=sessions")
	if len(*page.Sessions) != inspectionPageSize || page.NextCursor == "" || (*page.Sessions)[0].ID != s.ID {
		t.Fatalf("first page = %+v", page)
	}
	last := read("section=sessions&after=" + page.NextCursor)
	if len(*last.Sessions) != 1 || last.NextCursor != "" || (*last.Sessions)[0].ID == page.NextCursor {
		t.Fatalf("last page = %+v", last)
	}
}

func TestWorkerInspectionOmitsPrivateNamesAndKeepsUnknownCounters(t *testing.T) {
	disk := inspectStorage(StorageReport{Problems: []string{"private-problem"}, Roots: []StorageRoot{{Path: "private-volume"}}, Forks: []StorageFork{
		{Category: StorageCategoryProtected, Name: "private-fork", Reason: "it holds uncommitted work"},
		{Category: StorageCategoryProtected, Repository: "private-repo", Reason: "it holds uncommitted work"},
	}})
	if disk.Measurement != nil || disk.Problems != 1 || disk.Protected["it holds uncommitted work"] != 2 {
		t.Fatalf("storage = %+v", disk)
	}
	n := inspectNetwork(networkEvidenceFromReads(filteredSessionFixture(), filteredReadsFixture(true)))
	if n.Coverage["kernel_packets"] != "lower-bound" || n.ReceiptCoverage["socket_inventory"] != "unavailable" {
		t.Fatalf("observation and receipt coverage: %v/%v", n.Coverage, n.ReceiptCoverage)
	}
	if n.Counters.MaintenanceSentBytes != nil || *n.Counters.DeniedPackets != "18446744073709551615" || n.Collector != "degraded" {
		t.Fatalf("network = %+v", n)
	}
	items := make([]serviceStatus, 64)
	for i := range items {
		items[i] = inspectService(box.ControllerService{Name: "private-service", State: "restarting", Health: "unhealthy", ContainerID: "private-container", Ports: make([]int, 512)})
	}
	if items[0].State != "restarting" || items[0].Health != "unhealthy" || items[0].Ports != 512 {
		t.Fatalf("service = %+v", items[0])
	}
	for _, value := range []any{disk, n, WorkerInspection{Section: "services", Services: &items}} {
		encoded, err := json.Marshal(value)
		if err != nil || len(encoded) >= 8191 || strings.Contains(string(encoded), "private-") || strings.Contains(string(encoded), "destination") || strings.Contains(string(encoded), "rule") || strings.Contains(string(encoded), "run-7f3a") {
			t.Fatalf("unsafe output: %v %s", err, encoded)
		}
	}
}
