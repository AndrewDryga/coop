package workerconnector

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

type BodyTransport interface {
	FetchRequestBody(context.Context, string, workerproto.BodyReference, io.Writer) error
	UploadResponseBody(context.Context, string, workerproto.BodyReference, io.Reader) error
}

type BodyStatusError struct{ Status int }

func (e *BodyStatusError) Error() string {
	return fmt.Sprintf("controller body request returned HTTP %d", e.Status)
}

func (e *Executor) forwardRequest(ctx context.Context, entry journalEntry, command workerproto.Command, request workerproto.APIRequest, expiresAt func() time.Time) (json.RawMessage, error) {
	if entry.Response != nil {
		return e.uploadSavedResponse(ctx, command.CommandID, *entry.Response)
	}
	api, ok := e.api.(streamingAPI)
	if !ok {
		return nil, fmt.Errorf("%w: private API does not support request forwarding", ErrRequestRejected)
	}
	var body io.Reader = bytes.NewReader(request.Body)
	bodyBytes := int64(len(request.Body))
	if request.BodyRef != nil {
		if e.bodyTransport == nil {
			return nil, fmt.Errorf("%w: request body transport is unavailable", ErrRequestRejected)
		}
		file, cleanup, err := e.temporaryBody()
		if err != nil {
			return nil, err
		}
		defer cleanup()
		if err := e.bodyTransport.FetchRequestBody(ctx, command.CommandID, *request.BodyRef, file); err != nil {
			return nil, classifyArtifactFetch(err, "fetch request body")
		}
		if err := verifyBodyFile(file, *request.BodyRef); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRequestRejected, err)
		}
		body = file
		bodyBytes = request.BodyRef.ByteSize
	}
	if isCreateRequest(command) {
		document, err := io.ReadAll(io.LimitReader(body, 256<<10+1))
		if err != nil || len(document) > 256<<10 {
			return nil, fmt.Errorf("%w: create body exceeds its limit", ErrRequestRejected)
		}
		if err := e.stageCreateJobSources(ctx, document); err != nil {
			return nil, err
		}
		body = bytes.NewReader(document)
	}
	key := ""
	if request.Method != "GET" && request.Method != "HEAD" {
		key = command.IdempotencyKey
	}
	if !e.now().Before(expiresAt()) {
		return nil, ErrLeaseExpired
	}
	if err := e.checkPlacement(command, request); err != nil {
		return nil, err
	}
	response, err := api.Forward(ctx, Request{Method: request.Method, Path: request.Path, Headers: request.Headers, IdempotencyKey: key, BodyBytes: bodyBytes}, body)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var responseBody io.Reader = response.Body
	if project := tunnelProjection(request); project != nil && response.StatusCode == http.StatusOK {
		raw, err := io.ReadAll(io.LimitReader(response.Body, maxPrivateResponseBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxPrivateResponseBytes {
			return nil, errors.New("private co:op response is too large to filter")
		}
		projected, err := project(raw)
		if err != nil {
			return nil, err
		}
		responseBody = bytes.NewReader(projected)
	}
	envelope := workerproto.APIResponse{Status: response.StatusCode, Headers: map[string]string{}}
	for _, name := range []string{"Content-Type", "Content-Disposition", "ETag", "X-Coop-Workspace-Checkpoint"} {
		if value := response.Header.Get(name); value != "" {
			envelope.Headers[http.CanonicalHeaderKey(name)] = value
		}
	}
	const inlineLimit = 256 << 10
	prefix, err := io.ReadAll(io.LimitReader(responseBody, inlineLimit+1))
	if err != nil {
		return nil, err
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if len(prefix) == 0 {
		return encodeWireJSON(envelope)
	}
	// A Compose service controls its output. Keep it in encrypted body custody on
	// the controller, including small pages that would otherwise enter the command row.
	serviceLog := request.Method == http.MethodGet && serviceLogRequest(request.Path)
	if !serviceLog && len(prefix) <= inlineLimit && mediaType == "application/json" && json.Valid(prefix) {
		envelope.Body = prefix
		return encodeWireJSON(envelope)
	}
	if e.bodyTransport == nil {
		return nil, errors.New("response body transport is unavailable")
	}
	file, cleanup, err := e.temporaryBody()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	sum := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, sum), io.MultiReader(bytes.NewReader(prefix), responseBody))
	if err != nil {
		return nil, err
	}
	ref := workerproto.BodyReference{SHA256: hex.EncodeToString(sum.Sum(nil)), ByteSize: count}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	if err := os.Rename(file.Name(), e.journal.path(command.CommandID)+".body"); err != nil {
		return nil, err
	}
	envelope.BodyRef = &ref
	entry.Response = &envelope
	if _, err := e.journal.save(entry); err != nil {
		return nil, err
	}
	return e.uploadSavedResponse(ctx, command.CommandID, envelope)
}

func serviceLogRequest(path string) bool {
	parsed, err := url.ParseRequestURI(path)
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	return len(parts) == 6 && parts[0] == "v1" && parts[1] == "sessions" && parts[3] == "services" && parts[5] == "logs"
}

// tunnelProjection returns the filter a forwarded read must pass before it leaves the worker, or nil.
// The tunnel is otherwise generic, but two reads would undo what the connector keeps local when it
// narrates: a session's raw events carry the host checkout root and unscanned tool fields, and the
// storage report carries the per-fork inventory, which names local paths. Both cross in the shape
// the connector already narrates.
func tunnelProjection(request workerproto.APIRequest) func([]byte) ([]byte, error) {
	if request.Method != http.MethodGet {
		return nil
	}
	parsed, err := url.ParseRequestURI(request.Path)
	if err != nil {
		return nil
	}
	if parsed.Path == "/v1/storage" {
		return publicStorageReport
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, "/v1/sessions/"), "/")
	if strings.HasPrefix(parsed.Path, "/v1/sessions/") && len(parts) == 2 && parts[0] != "" && parts[1] == "events" {
		return publicEventPage
	}
	return nil
}

// publicEventPage gives each event the payload the connector would narrate: an activity event's
// filtered payload, and none for a lifecycle event.
func publicEventPage(raw []byte) ([]byte, error) {
	var events []workerproto.SessionEvent
	if err := json.Unmarshal(raw, &events); err != nil || events == nil {
		return nil, errors.New("private co:op session events are malformed")
	}
	for i := range events {
		payload, ok := json.RawMessage(nil), false
		if operatorActivityEvent(events[i].Type) {
			payload, ok = publicActivityPayload(events[i].Type, events[i].Payload)
		}
		if !ok {
			payload = nil
		}
		events[i].Payload = payload
	}
	return json.Marshal(events)
}

// publicStorageReport keeps only the storage object the hello already carries.
func publicStorageReport(raw []byte) ([]byte, error) {
	var report storageReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, errors.New("private co:op storage report is malformed")
	}
	if len(report.Storage) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(report)
}

func (e *Executor) uploadSavedResponse(ctx context.Context, commandID string, response workerproto.APIResponse) (json.RawMessage, error) {
	if e.bodyTransport == nil || response.BodyRef == nil || response.BodyRef.Validate() != nil {
		return nil, fmt.Errorf("%w: saved response transport or identity is unavailable", errArtifactTransfer)
	}
	file, err := os.Open(e.journal.path(commandID) + ".body")
	if err != nil {
		return nil, fmt.Errorf("%w: open saved response: %v", errArtifactTransfer, err)
	}
	defer file.Close()
	if err := verifyBodyFile(file, *response.BodyRef); err != nil {
		return nil, fmt.Errorf("%w: %v", errArtifactTransfer, err)
	}
	if err := e.bodyTransport.UploadResponseBody(ctx, commandID, *response.BodyRef, file); err != nil {
		return nil, classifyResponseUpload(err)
	}
	return encodeWireJSON(response)
}

func (e *Executor) temporaryBody() (*os.File, func(), error) {
	directory := filepath.Join(filepath.Dir(e.journal.dir), "body-tmp")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, nil, err
	}
	if err := requirePrivateDirectory(directory); err != nil {
		return nil, nil, err
	}
	file, err := os.CreateTemp(directory, "transfer-")
	if err != nil {
		return nil, nil, err
	}
	return file, func() { _ = file.Close(); _ = os.Remove(file.Name()) }, nil
}

func verifyBodyFile(file *os.File, expected workerproto.BodyReference) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sum := sha256.New()
	count, err := io.Copy(sum, file)
	if err != nil {
		return err
	}
	if count != expected.ByteSize || hex.EncodeToString(sum.Sum(nil)) != expected.SHA256 {
		return errors.New("transferred body identity does not match")
	}
	_, err = file.Seek(0, io.SeekStart)
	return err
}

func (t *HTTPTransport) FetchRequestBody(ctx context.Context, id string, ref workerproto.BodyReference, destination io.Writer) error {
	if !reference(id, 256) || ref.Validate() != nil {
		return errors.New("invalid request body reference")
	}
	endpoint := t.baseURL.ResolveReference(&url.URL{Path: "/v1/coop-workers/commands/" + url.PathEscape(id) + "/request-body"})
	return t.fetchBoundBody(ctx, endpoint, ref, destination)
}

func (t *HTTPTransport) FetchWorkspaceInput(ctx context.Context, jobRef string, ref workerproto.BodyReference, destination io.Writer) error {
	if !reference(jobRef, 256) || ref.Validate() != nil {
		return errors.New("invalid fleet workspace input reference")
	}
	endpoint := t.baseURL.ResolveReference(&url.URL{Path: "/v1/coop-workers/jobs/" + url.PathEscape(jobRef) + "/workspace-input"})
	return t.fetchBoundBody(ctx, endpoint, ref, destination)
}

// errBodyStalled ends a transfer that stopped moving. Its lease cannot: the controller renews that on
// every poll, so a dead transfer would hold the one mutation lane for good.
var errBodyStalled = errors.New("the body transfer stopped moving")

// stallReader cancels a transfer when limit passes without a byte read. The end of the body stops the
// watch: an upload then waits for its answer under the transport's own response limit.
type stallReader struct {
	io.Reader
	timer *time.Timer
	limit time.Duration
}

func watchStall(client *http.Client, cancel context.CancelCauseFunc) *stallReader {
	limit := cmp.Or(client.Timeout, time.Minute)
	return &stallReader{limit: limit, timer: time.AfterFunc(limit, func() {
		cancel(fmt.Errorf("%w for %s", errBodyStalled, limit))
	})}
}

func (r *stallReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		r.timer.Stop()
	} else if n > 0 {
		r.timer.Reset(r.limit)
	}
	return n, err
}

// stalled prefers the reason a transfer was cut over the cancellation it caused.
func stalled(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); errors.Is(cause, errBodyStalled) {
		return cause
	}
	return err
}

func (t *HTTPTransport) fetchBoundBody(ctx context.Context, endpoint *url.URL, ref workerproto.BodyReference, destination io.Writer) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	request, err := http.NewRequestWithContext(ctx, "GET", endpoint.String(), nil)
	if err != nil {
		return err
	}
	client, err := t.clientFor(ctx)
	if err != nil {
		return err
	}
	streamingClient := *client
	streamingClient.Timeout = 0 // Bound setup and stalls, not the cumulative size of valid work.
	response, err := streamingClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &BodyStatusError{Status: response.StatusCode}
	}
	body := watchStall(client, cancel)
	defer body.timer.Stop()
	body.Reader = io.LimitReader(response.Body, ref.ByteSize+1)
	written, err := io.Copy(destination, body)
	if err != nil {
		return stalled(ctx, err)
	}
	if written != ref.ByteSize {
		return errors.New("request body length does not match")
	}
	return nil
}

func (t *HTTPTransport) UploadResponseBody(ctx context.Context, id string, ref workerproto.BodyReference, body io.Reader) error {
	if !reference(id, 256) || ref.Validate() != nil {
		return errors.New("invalid response body reference")
	}
	client, err := t.clientFor(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watched := watchStall(client, cancel)
	defer watched.timer.Stop()
	watched.Reader = body
	endpoint := t.baseURL.ResolveReference(&url.URL{Path: "/v1/coop-workers/commands/" + url.PathEscape(id) + "/response-body"})
	request, err := http.NewRequestWithContext(ctx, "PUT", endpoint.String(), watched)
	if err != nil {
		return err
	}
	request.ContentLength = ref.ByteSize
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("X-Coop-Body-SHA256", ref.SHA256)
	streamingClient := *client
	streamingClient.Timeout = 0
	response, err := streamingClient.Do(request)
	if err != nil {
		return stalled(ctx, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return &BodyStatusError{Status: response.StatusCode}
	}
	watched.timer.Reset(watched.limit) // the receipt must arrive too
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(raw) > 4096 {
		return stalled(ctx, errors.New("invalid response body receipt"))
	}
	var receipt workerproto.BodyReference
	if decodePayload(raw, &receipt) != nil || receipt != ref {
		return errors.New("response body receipt does not match")
	}
	return nil
}
