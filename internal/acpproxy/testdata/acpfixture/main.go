package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

type plan struct {
	Providers map[string][][]step `json:"providers"`
}

type step struct {
	Method             string            `json:"method"`
	Params             json.RawMessage   `json:"params,omitempty"`
	Result             json.RawMessage   `json:"result,omitempty"`
	Error              json.RawMessage   `json:"error,omitempty"`
	Events             []json.RawMessage `json:"events,omitempty"`
	EditFixtureFile    bool              `json:"edit_fixture_file,omitempty"`
	FailedConsultRoles []string          `json:"failed_consult_roles,omitempty"`
	ConsultRoles       []string          `json:"consult_roles,omitempty"`
	EchoPrompt         bool              `json:"echo_prompt,omitempty"`
	DeferResponse      bool              `json:"defer_response,omitempty"`
	CompleteDeferred   bool              `json:"complete_deferred,omitempty"`
	// Exit ends the adapter before it reads this step's request, as one that dies in its box does.
	Exit bool `json:"exit,omitempty"`
}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func main() {
	if len(os.Args) < 2 {
		fatalf("usage: acpfixture runtime-args | provider NAME")
	}
	if os.Args[1] == "provider" {
		if len(os.Args) != 3 {
			fatalf("provider name required")
		}
		if err := serveProvider(os.Args[2]); err != nil {
			fatalf("provider %s: %v", os.Args[2], err)
		}
		return
	}
	if err := serveRuntime(os.Args[1:]); err != nil {
		fatalf("runtime: %v", err)
	}
}

func serveRuntime(args []string) error {
	if err := recordRuntime(args); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("coop-acp-fixture 1")
		return nil
	}
	if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		// One image that never changes: what the supervisor records for a warm box and checks again
		// before reusing it.
		if slices.Contains(args, "{{.Id}}") {
			fmt.Println("sha256:" + strings.Repeat("0", 64))
		}
		return nil
	}
	// Planted service containers have labels but no project binds.
	// Editor retirement inspects even unrelated surviving consumers.
	if len(args) == 4 && args[0] == "inspect" && args[1] == "--format" && strings.Contains(args[2], ".Mounts") {
		dir := os.Getenv("COOP_ACP_FIXTURE_CONTAINERS")
		if dir != "" && filepath.Base(args[3]) == args[3] {
			if _, err := os.Stat(filepath.Join(dir, args[3])); err != nil {
				return err
			}
			fmt.Println(`{"Mounts":[],"Requested":[]}`)
			return nil
		}
	}
	if len(args) >= 1 && args[0] == "ps" {
		return listContainers(args[1:])
	}
	if len(args) >= 1 && args[0] == "rm" {
		return removeContainers(args[1:])
	}
	if len(args) >= 1 && args[0] == "kill" {
		return nil
	}
	if len(args) >= 2 && (args[0] == "network" || args[0] == "volume") && args[1] == "ls" {
		return nil // no session ever starts services here, so none has a network or volume
	}
	if len(args) == 0 || args[0] != "run" {
		return fmt.Errorf("unsupported command %q", strings.Join(args, " "))
	}

	image := os.Getenv("COOP_IMAGE")
	imageAt := -1
	for i, arg := range args {
		if arg == image {
			imageAt = i
			break
		}
	}
	if imageAt < 0 || imageAt+1 >= len(args) {
		return fmt.Errorf("run command has no %q image/adapter tail: %q", image, strings.Join(args, " "))
	}
	env := append([]string(nil), os.Environ()...)
	for i := 1; i < imageAt; i++ {
		switch args[i] {
		case "-e":
			if i+1 < imageAt {
				i++
				if strings.Contains(args[i], "=") {
					env = setEnv(env, args[i])
				}
			}
		case "--env-file":
			if i+1 < imageAt {
				i++
				data, err := os.ReadFile(args[i])
				if err != nil {
					return err
				}
				for _, line := range strings.Split(string(data), "\n") {
					line = strings.TrimSpace(line)
					if line != "" && !strings.HasPrefix(line, "#") && strings.Contains(line, "=") {
						env = setEnv(env, line)
					}
				}
			}
		}
	}
	// A scripted lead can invoke the same read-only consult wrapper and role
	// instructions the runtime would mount inside its box.
	mounts := map[string]string{}
	for i := 1; i+1 < imageAt; i++ {
		if args[i] != "-v" {
			continue
		}
		parts := strings.Split(args[i+1], ":")
		if (len(parts) == 2 || len(parts) == 3 && parts[2] == "rw") && parts[1] == "/workspace" {
			env = setEnv(env, "COOP_ACP_FIXTURE_WRITER_WORKSPACE="+parts[0])
		}
		if (len(parts) == 2 || len(parts) == 3 && parts[2] == "rw") && parts[1] == "/workspace/.coop-output" {
			for j, val := range env {
				if val == "COOP_PRESET_REPORT_ROOT=/workspace/.coop-output" {
					env[j] = "COOP_PRESET_REPORT_ROOT=" + parts[0]
				}
			}
		}
		if len(parts) == 3 && parts[2] == "ro" {
			mounts[parts[1]] = parts[0]
		}
	}
	if wrapper := mounts["/usr/local/bin/coop-consult"]; wrapper != "" {
		env = setEnv(env, "COOP_ACP_FIXTURE_CONSULT="+wrapper)
		for i, item := range env {
			key, value, _ := strings.Cut(item, "=")
			if strings.HasPrefix(key, "COOP_CONSULT_") && strings.HasSuffix(key, "_CONTRACT") && mounts[value] != "" {
				env[i] = key + "=" + mounts[value]
			}
		}
	}
	adapterArgs := args[imageAt+1:]
	if len(adapterArgs) > 0 && filepath.Base(adapterArgs[0]) == "env" {
		adapterArgs = adapterArgs[1:]
		for len(adapterArgs) > 0 && strings.Contains(adapterArgs[0], "=") {
			env = setEnv(env, adapterArgs[0])
			adapterArgs = adapterArgs[1:]
		}
	}
	provider, err := adapterProvider(adapterArgs)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "provider", provider)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// labelInFormat finds each label a --format listing names.
var labelInFormat = regexp.MustCompile(`\.Label "([^"]+)"`)

// listContainers answers ps from the containers a test planted: one JSON file of labels per id in
// COOP_ACP_FIXTURE_CONTAINERS, none without it. As the runtime does, it applies every label filter and
// prints ids, or for a --format listing one JSON array per container: the id, then each label named.
func listContainers(args []string) error {
	dir := os.Getenv("COOP_ACP_FIXTURE_CONTAINERS")
	if dir == "" {
		return nil
	}
	var filters []string
	format := ""
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--filter":
			filters = append(filters, args[i+1])
		case "--format":
			format = args[i+1]
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // removed since the listing began
		}
		if err != nil {
			return err
		}
		var labels map[string]string
		if err := json.Unmarshal(data, &labels); err != nil {
			return err
		}
		if !slices.ContainsFunc(filters, func(filter string) bool { return !matchesFilter(labels, filter) }) {
			line := entry.Name()
			if format != "" {
				row := []string{entry.Name()}
				for _, name := range labelInFormat.FindAllStringSubmatch(format, -1) {
					row = append(row, labels[name[1]])
				}
				encoded, err := json.Marshal(row)
				if err != nil {
					return err
				}
				line = string(encoded)
			}
			fmt.Println(line)
		}
	}
	return nil
}

// matchesFilter is one ps filter: label=key, or label=key=value. No planted container matches any
// other kind.
func matchesFilter(labels map[string]string, filter string) bool {
	pair, isLabel := strings.CutPrefix(filter, "label=")
	key, want, hasValue := strings.Cut(pair, "=")
	got, present := labels[key]
	return isLabel && present && (!hasValue || got == want)
}

// removeContainers removes the planted containers an rm names.
func removeContainers(args []string) error {
	dir := os.Getenv("COOP_ACP_FIXTURE_CONTAINERS")
	if dir == "" {
		return nil
	}
	for _, id := range args {
		if strings.HasPrefix(id, "-") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, filepath.Base(id))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// recordRuntime appends one runtime call, as a JSON array, to the state's runtime.jsonl, so a test
// can read what Coop asked of the runtime and in what order. Each call is one O_APPEND write.
func recordRuntime(args []string) error {
	state := os.Getenv("COOP_ACP_FIXTURE_STATE")
	if state == "" {
		return nil
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return err
	}
	line, err := json.Marshal(args)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(state, "runtime.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func adapterProvider(args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("adapter command is empty")
	}
	switch filepath.Base(args[0]) {
	case "claude-agent-acp":
		return "claude", nil
	case "codex-acp":
		return "codex", nil
	case "agy":
		return "antigravity", nil
	case "grok":
		return "grok", nil
	default:
		return "", fmt.Errorf("unknown adapter command %q", strings.Join(args, " "))
	}
}

func serveProvider(provider string) error {
	data, err := os.ReadFile(os.Getenv("COOP_ACP_FIXTURE_PLAN"))
	if err != nil {
		return err
	}
	var p plan
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	gen, transcript, err := claimGeneration(provider)
	if err != nil {
		return err
	}
	defer transcript.Close()
	generations := p.Providers[provider]
	if gen >= len(generations) {
		return fmt.Errorf("generation %d has no script", gen)
	}
	steps := generations[gen]
	scanner := bufio.NewScanner(os.Stdin)
	buf := make([]byte, 64<<10)
	scanner.Buffer(buf, 1<<20)
	var deferredID json.RawMessage
	for i, expected := range steps {
		if expected.Exit {
			return fmt.Errorf("step %d ends this adapter", i+1)
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return err
			}
			return fmt.Errorf("step %d expected %s, got EOF", i+1, expected.Method)
		}
		line := append([]byte(nil), scanner.Bytes()...)
		record(transcript, "in", line)
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			return fmt.Errorf("step %d invalid JSON: %w", i+1, err)
		}
		if req.Method != expected.Method {
			return fmt.Errorf("step %d method = %q, want %q", i+1, req.Method, expected.Method)
		}
		if len(expected.Params) > 0 && !sameJSON(req.Params, expected.Params) {
			return fmt.Errorf("step %d %s params = %s, want %s", i+1, req.Method, req.Params, expected.Params)
		}
		if expected.EditFixtureFile {
			workspace := os.Getenv("COOP_ACP_FIXTURE_WRITER_WORKSPACE")
			if req.Method != "session/prompt" || workspace == "" {
				return errors.New("no writable workspace for the contributor")
			}
			if err := os.WriteFile(filepath.Join(workspace, "message.txt"), []byte("updated message\n"), 0600); err != nil {
				return err
			}
		}
		if len(expected.ConsultRoles)+len(expected.FailedConsultRoles) != 0 {
			var input struct {
				SessionID string `json:"sessionId"`
			}
			if req.Method != "session/prompt" || json.Unmarshal(req.Params, &input) != nil || input.SessionID == "" {
				return errors.New("consult roles require a session prompt")
			}
			for _, role := range append(expected.ConsultRoles, expected.FailedConsultRoles...) {
				wrapper := os.Getenv("COOP_ACP_FIXTURE_CONSULT")
				if wrapper == "" {
					return errors.New("missing read-only consult wrapper mount")
				}
				cmd := exec.Command(wrapper, role, "--fresh", "Review the requested revision.")
				fail := slices.Contains(expected.FailedConsultRoles, role)
				if fail {
					cmd.Env = append(os.Environ(), "COOP_ACP_FIXTURE_FAIL_THIS_PEER=1")
				}
				out, err := cmd.CombinedOutput()
				if fail {
					if err == nil {
						return fmt.Errorf("consult %s unexpectedly succeeded", role)
					}
					continue
				}
				if err != nil {
					return fmt.Errorf("consult %s: %w: %s", role, err, out)
				}
				update, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": input.SessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": string(out)}}}})
				if err != nil {
					return err
				}
				if err := emit(transcript, update); err != nil {
					return err
				}
			}
		}
		if expected.EchoPrompt {
			echo, err := promptEcho(req.Params, provider)
			if err != nil {
				return fmt.Errorf("step %d echo prompt: %w", i+1, err)
			}
			if err := emit(transcript, echo); err != nil {
				return err
			}
		}
		for _, event := range expected.Events {
			if err := emit(transcript, event); err != nil {
				return err
			}
		}
		if expected.DeferResponse {
			if len(deferredID) != 0 || len(req.ID) == 0 {
				return fmt.Errorf("step %d cannot defer this request", i+1)
			}
			deferredID = req.ID
			continue
		}
		id := req.ID
		if expected.CompleteDeferred {
			if len(deferredID) == 0 {
				return fmt.Errorf("step %d has no deferred request", i+1)
			}
			id, deferredID = deferredID, nil
		}
		if len(id) == 0 {
			continue // notifications do not have JSON-RPC responses
		}
		response := map[string]any{"jsonrpc": "2.0", "id": id}
		if len(expected.Error) > 0 {
			response["error"] = expected.Error
		} else if len(expected.Result) > 0 {
			response["result"] = expected.Result
		} else {
			response["result"] = map[string]any{}
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			return err
		}
		if err := emit(transcript, encoded); err != nil {
			return err
		}
	}
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		record(transcript, "in", line)
		return fmt.Errorf("unexpected frame after script: %s", line)
	}
	return scanner.Err()
}

func promptEcho(raw json.RawMessage, provider string) ([]byte, error) {
	var params struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	var text strings.Builder
	for _, block := range params.Prompt {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	if provider == "grok" {
		return json.Marshal(map[string]any{
			"jsonrpc": "2.0", "method": "_x.ai/queue/changed",
			"params": map[string]any{"sessionId": params.SessionID, "entries": []any{}, "runningText": text.String(), "version": 1},
		})
	}
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": params.SessionID, "update": map[string]any{
			"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": text.String()},
		}},
	})
}

func sameJSON(left, right []byte) bool {
	var l, r any
	return json.Unmarshal(left, &l) == nil && json.Unmarshal(right, &r) == nil && reflect.DeepEqual(l, r)
}

func claimGeneration(provider string) (int, *os.File, error) {
	state := os.Getenv("COOP_ACP_FIXTURE_STATE")
	if state == "" {
		return 0, nil, errors.New("COOP_ACP_FIXTURE_STATE is empty")
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return 0, nil, err
	}
	for gen := 0; ; gen++ {
		dir := filepath.Join(state, fmt.Sprintf("%s-%d", provider, gen))
		if err := os.Mkdir(dir, 0o755); err == nil {
			if err := os.WriteFile(filepath.Join(dir, "target.txt"), []byte(os.Getenv("COOP_ACP_TARGET")), 0o600); err != nil {
				return 0, nil, err
			}
			f, err := os.Create(filepath.Join(dir, "wire.jsonl"))
			return gen, f, err
		} else if !os.IsExist(err) {
			return 0, nil, err
		}
	}
}

func emit(transcript io.Writer, raw []byte) error {
	record(transcript, "out", raw)
	_, err := os.Stdout.Write(append(append([]byte(nil), raw...), '\n'))
	return err
}

func record(w io.Writer, direction string, raw []byte) {
	entry, _ := json.Marshal(map[string]any{"direction": direction, "frame": json.RawMessage(raw)})
	fmt.Fprintf(w, "%s\n", entry)
}

func setEnv(env []string, item string) []string {
	key, _, _ := strings.Cut(item, "=")
	prefix := key + "="
	for i := range env {
		if strings.HasPrefix(env[i], prefix) {
			env[i] = item
			return env
		}
	}
	return append(env, item)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "acpfixture: "+format+"\n", args...)
	os.Exit(1)
}
