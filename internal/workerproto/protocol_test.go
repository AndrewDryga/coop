package workerproto

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedWorkerGoldenAcceptsOnlyTheVersionedBoundedContract(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Poll     json.RawMessage `json:"poll"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}

	poll, err := DecodePoll(fixture.Poll)
	if err != nil {
		t.Fatalf("DecodePoll: %v", err)
	}
	if poll.Worker.ID != "worker-a" || len(poll.EventBatches) != 1 {
		t.Fatalf("poll = %+v", poll)
	}

	response, err := DecodeResponse(fixture.Response)
	if err != nil {
		t.Fatalf("DecodeResponse: %v", err)
	}
	if len(response.Commands) != 1 || response.Commands[0].Kind != "api_request" {
		t.Fatalf("response = %+v", response)
	}
	if len(response.AcknowledgedResultCommandIDs) != 1 || response.AcknowledgedResultCommandIDs[0] != "command:create:1" {
		t.Fatalf("result acknowledgements = %+v", response.AcknowledgedResultCommandIDs)
	}
	if !bytes.Contains(response.Commands[0].Payload, []byte("Continue the selected episode.")) {
		t.Fatal("frozen submission prompt did not cross the worker contract")
	}

	unknown := append([]byte(nil), fixture.Poll...)
	unknown = []byte(strings.Replace(string(unknown), `"version": 2`, `"version": 2, "provider_credentials": ["forbidden"]`, 1))
	if _, err := DecodePoll(unknown); err == nil {
		t.Fatal("unknown authority field was accepted")
	}

	shell := []byte(strings.Replace(string(fixture.Response), `"kind": "api_request"`, `"kind": "shell"`, 1))
	if response, err := DecodeResponse(shell); err != nil || response.Commands[0].Validate() == nil {
		t.Fatalf("generic shell command was accepted, or held the whole response: %v", err)
	}
}

func TestWorkerProtocolRejectsOversizeAndSequenceGaps(t *testing.T) {
	if _, err := DecodePoll([]byte(strings.Repeat("x", MaxDocumentBytes+1))); err == nil {
		t.Fatal("oversized poll was accepted")
	}

	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Poll json.RawMessage `json:"poll"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	gapped := []byte(strings.Replace(string(fixture.Poll), `"sequence": 2`, `"sequence": 3`, 1))
	if _, err := DecodePoll(gapped); err == nil {
		t.Fatal("gapped event batch was accepted")
	}
}

func TestCommandResultRequiresANullInactiveField(t *testing.T) {
	for _, state := range []string{"succeeded", "failed", "uncertain"} {
		for _, inactive := range []json.RawMessage{nil, json.RawMessage("null"), json.RawMessage(" \nnull\t"),
			json.RawMessage(`"scalar"`), json.RawMessage(`[]`), json.RawMessage(`false`), json.RawMessage(`42`),
			json.RawMessage(`{"oversized":"` + strings.Repeat("x", maxPayloadBytes) + `"}`)} {
			result := CommandResult{CommandID: "command-1", OperationKey: "operation-1", State: state}
			if state == "succeeded" {
				result.Resource, result.Error = json.RawMessage(`{"answer":"ok"}`), inactive
			} else {
				result.Resource, result.Error = inactive, json.RawMessage(`{"code":"failed"}`)
			}
			valid := len(inactive) == 0 || bytes.Equal(bytes.TrimSpace(inactive), []byte("null"))
			if err := result.Validate(); (err == nil) != valid {
				t.Errorf("%s inactive field (%d bytes): err=%v, want valid=%v", state, len(inactive), err, valid)
			}
		}
	}
}

func TestWorkerProtocolCarriesOneExactPublicSessionEvent(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Poll map[string]any `json:"poll"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	event := fixture.Poll["event_batches"].([]any)[0].(map[string]any)["events"].([]any)[0].(map[string]any)
	event["kind"] = "session_event"
	event["payload"] = map[string]any{
		"id": "evt-1", "session_id": "coop-session-1", "sequence": 1,
		"turn_id": "turn-1", "type": "tool.started", "version": 1,
		"occurred_at": "2026-08-29T12:00:00Z",
		"payload":     map[string]any{"tool_call_id": "tool-1", "title": "Read repository"},
	}
	encoded, err := json.Marshal(fixture.Poll)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePoll(encoded); err != nil {
		t.Fatalf("session event rejected: %v", err)
	}

	event["payload"].(map[string]any)["sequence"] = float64(2)
	mismatched, err := json.Marshal(fixture.Poll)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePoll(mismatched); err == nil {
		t.Fatal("mismatched inner session event sequence was accepted")
	}
}

func TestWorkerProtocolRejectsDuplicateCapabilities(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Poll map[string]any `json:"poll"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	worker := fixture.Poll["worker"].(map[string]any)
	capabilities := worker["capabilities"].([]any)
	worker["capabilities"] = append(capabilities, capabilities[0])
	duplicate, err := json.Marshal(fixture.Poll)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePoll(duplicate); err == nil {
		t.Fatal("duplicate capability was accepted")
	}
}

func TestWorkerProtocolRejectsUnknownAdvertisementsAndOtherVersions(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"unknown_advertisement", "protocol_version"} {
		t.Run(field, func(t *testing.T) {
			var fixture struct {
				Poll map[string]any `json:"poll"`
			}
			if err := json.Unmarshal(document, &fixture); err != nil {
				t.Fatal(err)
			}
			worker := fixture.Poll["worker"].(map[string]any)
			worker[field] = map[string]any{}
			if field == "protocol_version" {
				worker[field] = "1"
			}
			encoded, err := json.Marshal(fixture.Poll)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodePoll(encoded); err == nil {
				t.Fatalf("worker field or version %s was accepted", field)
			}
		})
	}
}

func TestWorkerProtocolAcceptsOnlyTheAPIRequestCommand(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Response map[string]any `json:"response"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	commands := fixture.Response["commands"].([]any)
	command := commands[0].(map[string]any)
	for _, kind := range []string{"api_request", "shell"} {
		command["kind"] = kind
		encoded, err := json.Marshal(fixture.Response)
		if err != nil {
			t.Fatal(err)
		}
		response, err := DecodeResponse(encoded)
		if err != nil {
			t.Fatalf("kind %s held the whole response: %v", kind, err)
		}
		if err := response.Commands[0].Validate(); (err == nil) != (kind == "api_request") {
			t.Fatalf("kind %s: %v", kind, err)
		}
	}
}

// A worker and its controller are upgraded apart, so a refused pair says which side to update.
func TestIncompatibleWorkerAndControllerNameTheSideToUpdate(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "coop-worker-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Poll     json.RawMessage `json:"poll"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(document, &fixture); err != nil {
		t.Fatal(err)
	}
	poll := func(raw string) error { _, err := DecodePoll([]byte(raw)); return err }
	response := func(raw string) error { _, err := DecodeResponse([]byte(raw)); return err }
	command := func(raw string) error {
		response, err := DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("one command held the whole response: %v", err)
		}
		return response.Commands[0].Validate()
	}
	for name, test := range map[string]struct {
		decode   func(string) error
		document json.RawMessage
		version  string
		want     string
	}{
		"newer controller":               {response, fixture.Response, `"version": 3`, "the worker speaks worker protocol 2 and the controller speaks 3: update co:op on the worker"},
		"newer controller, new field":    {response, fixture.Response, `"version": 3, "drain": true`, "the worker speaks worker protocol 2 and the controller speaks 3: update co:op on the worker"},
		"older controller":               {response, fixture.Response, `"version": 1`, "the worker speaks worker protocol 2 and the controller speaks 1: update the controller"},
		"same version, controller field": {response, fixture.Response, `"version": 2, "drain": true`, `unknown field "drain": update co:op on the worker`},
		"newer worker, new field":        {poll, fixture.Poll, `"version": 3, "drain": true`, "the worker speaks worker protocol 3 and the controller speaks 2: update the controller"},
		"older worker":                   {poll, fixture.Poll, `"version": 1`, "the worker speaks worker protocol 1 and the controller speaks 2: update co:op on the worker"},
		"same version, worker field":     {poll, fixture.Poll, `"version": 2, "drain": true`, `unknown field "drain": update the controller`},
	} {
		t.Run(name, func(t *testing.T) {
			err := test.decode(strings.Replace(string(test.document), `"version": 2`, test.version, 1))
			if err == nil || !strings.HasSuffix(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to end with %q", err, test.want)
			}
		})
	}
	for old, test := range map[string][2]string{
		`"command_version": 2`:  {`"command_version": 3`, "update co:op on the worker"},
		`"command_version": 2,`: {`"command_version": 1,`, "update the controller"},
		`"kind": "api_request"`: {`"kind": "warm_cache"`, "unknown command kind: update co:op on the worker"},
	} {
		if err := command(strings.Replace(string(fixture.Response), old, test[0], 1)); err == nil || !strings.HasSuffix(err.Error(), test[1]) {
			t.Fatalf("command with %s = %v, want it to end with %q", test[0], err, test[1])
		}
	}
}
