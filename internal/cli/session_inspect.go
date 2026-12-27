package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/ui"
)

var inspectSections = []string{"health", "capacity", "storage", "sessions", "session", "services", "network", "quiescence", "compatibility"}

const (
	inspectMaxRequest  = 1024
	inspectMaxResponse = (8 << 10) - 1
)

type inspectOptions struct {
	state   string
	stdio   bool
	request sessionsvc.InspectionRequest
}

func parseInspectFlags(args []string) (inspectOptions, error) {
	s := sessionSyntax{"coop sessions inspect", "coop sessions inspect --section <name> [<options>]",
		"coop sessions inspect --section health"}
	var opts inspectOptions
	q := &opts.request
	for i := 0; i < len(args); i++ {
		var field *string
		switch args[i] {
		case "--section":
			field = &q.Section
		case "--session":
			field = &q.Session
		case "--after":
			field = &q.After
		case "--state":
			field = &opts.state
		case "--stdio":
			if opts.stdio {
				return opts, ui.RepeatedOption("--stdio", s.command)
			}
			opts.stdio = true
			continue
		default:
			return opts, s.refuse(args[i])
		}
		value, err := s.value(args, i, *field)
		if err != nil {
			return opts, err
		}
		*field = value
		i++
	}
	if opts.stdio {
		if *q != (sessionsvc.InspectionRequest{}) {
			return opts, &ui.UsageError{Headline: "Use only --state with --stdio", Cause: "Read the section and session options from standard input."}
		}
		return opts, nil
	}
	if q.Section == "" {
		return opts, ui.MissingArgument("--section", s.command, s.usage)
	}
	if !validInspection(*q) {
		return opts, &ui.UsageError{Headline: "Invalid session inspection request", Cause: "Use --session with session, services or network. Only sessions accepts --after. Copy the full session ID from the sessions list.", Rows: [][2]string{{"Help:", ui.HelpCommand(s.command)}}}
	}
	return opts, nil
}

func validInspection(q sessionsvc.InspectionRequest) bool {
	if q.Section == "quiescence" || q.Section == "compatibility" {
		return q.Session == "" && q.After == ""
	}
	return q.Valid()
}

// A socket-activated process serves exactly one line. A connected client may
// keep its write side open while awaiting the answer. Never wait for EOF,
// accept paths from the wire, or pass caller-supplied strings to CLI parsing.
func readInspection(in io.Reader) (sessionsvc.InspectionRequest, bool) {
	var q sessionsvc.InspectionRequest
	line, err := bufio.NewReaderSize(in, inspectMaxRequest+1).ReadSlice('\n')
	if err != nil || mcp.RejectDuplicateJSONKeys(line) != nil {
		return q, false
	}
	var values map[string]string
	if json.Unmarshal(line, &values) != nil {
		return q, false
	}
	for name, value := range values {
		if value == "" {
			return q, false
		}
		switch name {
		case "section":
			q.Section = value
		case "session":
			q.Session = value
		case "after":
			q.After = value
		default:
			return q, false
		}
	}
	return q, validInspection(q)
}

func runInspect(opts inspectOptions, in io.Reader, out io.Writer) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	q := opts.request
	if opts.stdio {
		var ok bool
		q, ok = readInspection(in)
		if !ok {
			return writeInspection(out, nil, "invalid_request")
		}
	}
	state, err := sessionStatePath(opts.state)
	if err != nil {
		return writeInspection(out, nil, "unavailable")
	}
	result, code := inspectWorker(ctx, state, q)
	if ctx.Err() != nil {
		code = "timeout"
	}
	return writeInspection(out, result, code)
}

func writeInspection(out io.Writer, result any, code string) (int, error) {
	status := 0
	var data []byte
	if code == "" {
		var err error
		data, err = json.Marshal(result)
		if err != nil || len(data)+1 > inspectMaxResponse {
			code = "invalid_response"
		}
	}
	if code != "" {
		status = 1
		if code == "invalid_request" {
			status = 2
		}
		data, _ = json.Marshal(map[string]string{"error": code})
	}
	if _, err := out.Write(append(data, '\n')); err != nil {
		return 1, err
	}
	return status, nil
}

func inspectWorker(ctx context.Context, state string, q sessionsvc.InspectionRequest) (any, string) {
	switch q.Section {
	case "compatibility":
		check, err := checkSessionData(state)
		if errors.Is(err, session.ErrStoreInUse) {
			return nil, "busy"
		}
		if err != nil {
			return nil, "unavailable"
		}
		var damaged, older, newer int
		for _, entry := range check.records {
			damaged += len(entry.Damaged)
			older += entry.Older
			newer += entry.Newer
		}
		return map[string]any{"section": q.Section, "compatible": check.store.Refusal == nil && damaged+older+newer == 0,
			"schema": check.store.Version, "expected_schema": session.SchemaVersion, "older_records": older, "newer_records": newer, "damaged_records": damaged,
			"rebuildable_caches": check.rebuildable, "held_caches": check.heldCaches, "held_workspaces": check.heldPrimaries}, ""
	case "quiescence":
		work, err := session.ReadQuiescence(ctx, state)
		if err != nil {
			return nil, "unavailable"
		}
		return struct {
			Section string `json:"section"`
			session.Quiescence
		}{q.Section, work}, ""
	}
	client := sessionUnixHTTPClient(filepath.Join(state, "control.sock"))
	defer client.CloseIdleConnections()
	client.Timeout = 0 // the request context also covers slow service and volume reads
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	query := url.Values{"section": {q.Section}}
	if q.Session != "" {
		query.Set("session", q.Session)
	}
	if q.After != "" {
		query.Set("after", q.After)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/inspect?"+query.Encode(), nil)
	if err != nil {
		return nil, "invalid_request"
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, "unavailable"
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return nil, "invalid_request"
	case http.StatusNotFound:
		return nil, "not_found"
	default:
		return nil, "unavailable"
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, inspectMaxResponse+1))
	var result sessionsvc.WorkerInspection
	if err != nil || len(raw) > inspectMaxResponse || json.Unmarshal(raw, &result) != nil || !result.Matches(q) {
		return nil, "invalid_response"
	}
	return result, ""
}
