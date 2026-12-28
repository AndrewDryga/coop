package sessionsvc

import (
	"context"
	"io"
	"mime"
	"net/http"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

type controllerToolsTransport interface {
	ForwardControllerTools(ctx context.Context, endpoint, token string, body []byte) (*http.Response, error)
}

// modelAccess has already checked the job digest, controller model authority,
// fork ownership and runtime reservation. This route is local to the daemon.
// It accepts proof of the projected tools, never an endpoint or a bearer.
func (h *sessionHTTPHandler) relayControllerTools(w http.ResponseWriter, r *http.Request, bound session.Session, job workerproto.JobSpec) {
	refuse := func() { http.Error(w, "controller tools refused", http.StatusForbidden) }
	transport, ok := h.service.modelAccess.(controllerToolsTransport)
	if !ok || bound.NetworkMode != string(egress.Filtered) || job.Egress.Mode != bound.NetworkMode ||
		bound.State != session.SessionOpen || bound.ActiveTurnID == "" ||
		r.Method != http.MethodPost || r.RequestURI != "/v1/model-access/"+bound.ID+"/controller-tools" ||
		len(r.Header.Values("X-Coop-Controller-Tools-Digest")) != 1 || len(r.Header.Values("X-Coop-Controller-Tools-Run")) != 1 {
		refuse()
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
		http.Error(w, "expected JSON", http.StatusUnsupportedMediaType)
		return
	}
	// The controller accepts at most one MiB. Read it before checking the
	// live turn, so a slow upload cannot retain a superseded turn's authority.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "invalid tools request body", http.StatusBadRequest)
		return
	}
	turn, err := h.service.store.GetTurn(r.Context(), bound.ID, bound.ActiveTurnID)
	if err != nil || (turn.State != session.TurnStarting && turn.State != session.TurnRunning) ||
		turn.RuntimeRunID != r.Header.Get("X-Coop-Controller-Tools-Run") ||
		(turn.RuntimeRunID != sessionTurnRunID(bound.ID, turn.ID) && turn.RuntimeRunID != sessionWarmRunID(bound.ID)) {
		refuse()
		return
	}
	// Match the effective binding used for MCP projection, including turn
	// overrides. A warm session can outlive more than one turn's capability.
	tools := turn.ControllerTools
	if tools == nil {
		tools = bound.ControllerTools
	}
	if tools == nil || session.ValidateControllerTools(tools) != nil || session.ControllerToolsDigest(tools) != r.Header.Get("X-Coop-Controller-Tools-Digest") {
		refuse()
		return
	}
	h.service.mu.Lock()
	active := h.service.active[turn.ID]
	live := active != nil && !active.requested
	h.service.mu.Unlock()
	if !live {
		refuse()
		return
	}
	resp, err := transport.ForwardControllerTools(r.Context(), tools.Endpoint, tools.Token, body)
	if err != nil {
		http.Error(w, "controller tools unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
