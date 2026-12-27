package sessionsvc

// /inspect is local to the worker. It sits outside the controller's /v1/
// tunnel and returns only bounded facts, never the full objects the daemon
// owns. In particular, neither manifests nor error details are safe to copy.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const inspectionPageSize = 16

var inspectionID = regexp.MustCompile(`^remote_[0-9a-f]{32}$`)

type InspectionRequest struct {
	Section string
	Session string
	After   string
}

func (q InspectionRequest) Valid() bool {
	switch q.Section {
	case "sessions":
		return q.Session == "" && (q.After == "" || inspectionID.MatchString(q.After))
	case "session", "network", "services":
		return q.After == "" && inspectionID.MatchString(q.Session)
	case "health", "storage", "capacity":
		return q.After == "" && q.Session == ""
	default:
		return false
	}
}

// WorkerInspection is also the allowlist used by the restricted CLI reader.
type WorkerInspection struct {
	Section    string                `json:"section"`
	SessionID  string                `json:"session_id,omitempty"`
	Health     *workerHealth         `json:"health,omitempty"`
	Storage    *workerStorage        `json:"storage,omitempty"`
	Capacity   *workerproto.Capacity `json:"capacity,omitempty"`
	Sessions   *[]sessionProgress    `json:"sessions,omitempty"`
	NextCursor string                `json:"next_cursor,omitempty"`
	Session    *sessionDetails       `json:"session,omitempty"`
	Services   *[]serviceStatus      `json:"services,omitempty"`
	Network    *networkStatus        `json:"network,omitempty"`
}

// Matches rejects missing, mixed or wrong-session replies at the socket
// boundary. A missing page must never appear to be an empty one.
func (r WorkerInspection) Matches(q InspectionRequest) bool {
	if r.Section != q.Section || r.SessionID != q.Session || (r.NextCursor != "" && r.Section != "sessions") {
		return false
	}
	if (r.Health != nil) != (r.Section == "health") ||
		(r.Storage != nil) != (r.Section == "storage") ||
		(r.Capacity != nil) != (r.Section == "capacity") ||
		(r.Session != nil) != (r.Section == "session") ||
		(r.Services != nil) != (r.Section == "services") ||
		(r.Network != nil) != (r.Section == "network") ||
		(r.Sessions != nil) != (r.Section == "sessions") {
		return false
	}
	if r.Session != nil && r.Session.ID != q.Session {
		return false
	}
	if r.Sessions != nil {
		rows := *r.Sessions
		for _, row := range rows {
			if !inspectionID.MatchString(row.ID) {
				return false
			}
		}
		return len(rows) <= inspectionPageSize && (r.NextCursor == "" || len(rows) > 0 && r.NextCursor == rows[len(rows)-1].ID)
	}
	return q.Valid()
}

type workerHealth struct {
	Ready          bool                   `json:"ready"`
	Protocol       string                 `json:"worker_protocol"`
	Capabilities   sessionCapabilitiesDTO `json:"capabilities"`
	LastPoll       time.Time              `json:"last_poll_completed_at,omitzero"`
	Accepted       time.Time              `json:"last_poll_accepted_at,omitzero"`
	MachineReports bool                   `json:"machine_reports"`
}

type workerStorage struct {
	Measurement *workerproto.Storage `json:"measurement"`
	Totals      StorageTotals        `json:"totals"`
	Budget      StorageBudget        `json:"budget"`
	Protected   map[string]int       `json:"protected_reasons"`
	Problems    int                  `json:"problem_count"`
}

type sessionProgress struct {
	ID         string                `json:"id"`
	State      session.SessionState  `json:"state"`
	Activity   session.ActivityState `json:"activity"`
	ActiveTurn bool                  `json:"active_turn"`
	Queued     int                   `json:"queued_turns"`
	Turns      int                   `json:"turns_used"`
	Revision   int64                 `json:"revision"`
	Sequence   int64                 `json:"last_event_sequence"`
	UpdatedAt  time.Time             `json:"updated_at"`
}

type sessionDetails struct {
	sessionProgress
	TaskBound      bool      `json:"task_bound"`
	MaxTurns       int       `json:"max_turns"`
	ReadOnly       bool      `json:"repository_read_only"`
	Quarantined    bool      `json:"quarantined"`
	Normal         bool      `json:"normal_mode"`
	Checkpoints    int       `json:"checkpoint_receipts"`
	LastCheckpoint time.Time `json:"last_checkpoint_at,omitzero"`
	RestorePending bool      `json:"restore_pending"`
}

type serviceStatus struct {
	Fingerprint string `json:"fingerprint"`
	State       string `json:"state"`
	Health      string `json:"health,omitempty"`
	Ports       int    `json:"port_count"`
}

type networkStatus struct {
	Mode            string                       `json:"mode"`
	Access          string                       `json:"access"`
	Observation     string                       `json:"observation"`
	AsOf            *time.Time                   `json:"as_of"`
	Freshness       *string                      `json:"freshness"`
	Enforcer        string                       `json:"enforcer,omitempty"`
	Gateway         string                       `json:"gateway,omitempty"`
	Collector       string                       `json:"collector,omitempty"`
	Resolver        string                       `json:"resolver,omitempty"`
	Counters        *workerproto.NetworkCounters `json:"counters"`
	Coverage        map[string]string            `json:"coverage"`
	ReceiptCoverage map[string]string            `json:"receipt_coverage"`
	Receipt         string                       `json:"receipt"`
	Completeness    *string                      `json:"completeness"`
	Total           *workerproto.NetworkCounters `json:"receipt_counters"`
}

func (h *sessionHTTPHandler) inspect(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q := InspectionRequest{Section: v.Get("section"), Session: v.Get("session"), After: v.Get("after")}
	if !q.Valid() {
		writeSessionHTTPError(w, http.StatusBadRequest, "invalid_request", "")
		return
	}
	result := WorkerInspection{Section: q.Section, SessionID: q.Session}
	ctx, s := r.Context(), h.service
	var err error
	switch q.Section {
	case "health":
		result.Health = &workerHealth{Ready: h.ready, Protocol: fmt.Sprint(workerproto.Version), Capabilities: h.capabilities()}
		if connector, ok := s.modelAccess.(interface {
			PollTimes() (time.Time, time.Time, bool)
		}); ok {
			result.Health.LastPoll, result.Health.Accepted, result.Health.MachineReports = connector.PollTimes()
		}
	case "capacity":
		capacity := s.RuntimeCapacity()
		if capacity.Machine != nil {
			capacity.Machine.Daemon = "" // host identity stays with the controller
		}
		result.Capacity = &capacity
	case "storage":
		var report StorageReport
		report, err = s.StorageReport(ctx)
		if err == nil {
			result.Storage = inspectStorage(report)
		}
	case "sessions":
		var rows []session.Session
		rows, err = s.ListSessions(ctx, q.After, inspectionPageSize+1)
		if len(rows) > inspectionPageSize {
			rows = rows[:inspectionPageSize]
			result.NextCursor = rows[len(rows)-1].ID
		}
		list := make([]sessionProgress, len(rows))
		for i, row := range rows {
			list[i] = progress(row)
		}
		result.Sessions = &list
	case "session":
		var row session.Session
		row, err = s.GetSession(ctx, q.Session)
		if err == nil {
			d := &sessionDetails{sessionProgress: progress(row), TaskBound: row.WorkspaceTask != nil,
				MaxTurns: row.MaxTurns, ReadOnly: row.RepositoryReadOnly, Quarantined: s.sessionQuarantined(row.ID), Normal: row.Mode == "normal"}
			// The one SQLite connection also serves active turns. Do not
			// let a large receipt history monopolize it for a client's full timeout.
			history, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			d.Checkpoints, d.LastCheckpoint, err = s.store.CheckpointReceipts(history, q.Session)
			if err == nil {
				d.RestorePending, err = s.store.HasPendingWorkspaceRestore(history, q.Session, "")
			}
			result.Session = d
		}
	case "services":
		var services []box.ControllerService
		services, err = s.ControllerServices(ctx, q.Session)
		list := make([]serviceStatus, len(services))
		for i, service := range services {
			list[i] = inspectService(service)
		}
		result.Services = &list
	case "network":
		var row session.Session
		row, err = s.GetSession(ctx, q.Session)
		if err == nil {
			network := s.sessionNetworkEvidence(row, time.Now().UTC())
			err = network.Validate()
			result.Network = inspectNetwork(network)
		}
	}
	switch {
	case errors.Is(err, session.ErrSessionNotFound):
		writeSessionHTTPError(w, http.StatusNotFound, "session_not_found", "")
	case errors.Is(err, &session.Error{Code: session.CodeInvalidRequest}):
		writeSessionHTTPError(w, http.StatusBadRequest, "invalid_request", "")
	case err != nil:
		writeSessionHTTPError(w, http.StatusServiceUnavailable, "unavailable", "")
	default:
		writeSessionJSON(w, http.StatusOK, result)
	}
}

func progress(row session.Session) sessionProgress {
	return sessionProgress{ID: row.ID, State: row.State, Activity: row.Activity, ActiveTurn: row.ActiveTurnID != "",
		Queued: row.QueuedTurnCount, Turns: row.TurnsUsed, Revision: row.Revision, Sequence: row.LastEventSequence, UpdatedAt: row.UpdatedAt}
}

func inspectService(service box.ControllerService) serviceStatus {
	// Compose service names are project-authored. The fingerprint lets an
	// operator correlate a failure without echoing arbitrary repository text.
	digest := sha256.Sum256([]byte(service.Name))
	return serviceStatus{Fingerprint: fmt.Sprintf("%x", digest[:6]), Ports: len(service.Ports),
		State:  knownStatus(service.State, "absent", "created", "running", "paused", "restarting", "removing", "exited", "dead"),
		Health: knownStatus(service.Health, "", "starting", "healthy", "unhealthy")}
}

func knownStatus(status string, allowed ...string) string {
	if slices.Contains(allowed, status) {
		return status
	}
	return "unknown"
}

func inspectStorage(report StorageReport) *workerStorage {
	result := &workerStorage{Budget: report.Budget, Totals: report.Totals,
		Problems: len(report.Problems), Protected: map[string]int{}}
	// The accountant reports no volume when the measurement is unavailable.
	if report.Storage.Validate() == nil {
		result.Measurement = &report.Storage
	}
	for _, fork := range report.Forks {
		if fork.Category == StorageCategoryProtected {
			result.Protected[fork.Reason]++
		}
	}
	return result
}

func inspectNetwork(n workerproto.NetworkEvidence) *networkStatus {
	o := n.Observation
	result := &networkStatus{Mode: n.Mode, Access: n.Access.Status, Observation: o.Status, Freshness: o.Freshness,
		Coverage: inspectCoverage(o.Coverage), ReceiptCoverage: inspectCoverage(n.Receipt.Coverage),
		AsOf: o.AsOf, Counters: o.Counters, Receipt: n.Receipt.Status, Completeness: n.Receipt.Completeness, Total: n.Receipt.Counters}
	if h := o.Health; h != nil {
		layer := func(l workerproto.NetworkLayerHealth) string {
			return knownStatus(l.Status, "ready", "ok", "degraded", "stopped", "unavailable")
		}
		result.Enforcer, result.Gateway, result.Collector, result.Resolver = layer(h.Enforcer), layer(h.Gateway), layer(h.Collector), layer(h.Resolver)
	}
	return result
}

// A retained count can be a lower bound. Keep the measurement status even
// though the underlying diagnostics and destination names stay private.
func inspectCoverage(c *workerproto.NetworkCoverage) map[string]string {
	if c == nil {
		return nil
	}
	return map[string]string{
		"proxy_bytes": c.ProxyBytes.Status, "connections": c.Connections.Status,
		"upstream_failures": c.UpstreamFailures.Status, "kernel_packets": c.KernelPackets.Status,
		"guard_denials": c.GuardDenials.Status, "maintenance_queries": c.MaintenanceQueries.Status,
		"maintenance_bytes": c.MaintenanceBytes.Status, "socket_inventory": c.SocketInventory.Status,
		"boundary_attribution": c.BoundaryAttribution.Status,
	}
}
