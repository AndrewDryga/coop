package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

type consultTrace struct {
	Step        int    `json:"step"`
	Provider    string `json:"provider"`
	Delivery    string `json:"delivery"`
	Result      string `json:"result"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	SessionHash string `json:"session_hash,omitempty"`
	PromptHash  string `json:"prompt_hash,omitempty"`
}

type consultScenario struct {
	Calls     []consultCall `json:"calls"`
	Steps     []consultStep `json:"steps"`
	BlockTask string        `json:"block_task,omitempty"`
}

type consultCall struct {
	Target     string `json:"target"`
	Mode       string `json:"mode"`
	Prompt     string `json:"prompt"`
	PromptKind string `json:"prompt_kind,omitempty"`
	ExitCode   int    `json:"exit_code"`
	DropID     bool   `json:"drop_id,omitempty"`
}

type consultStep struct {
	Provider    string `json:"provider"`
	Delivery    string `json:"delivery"`
	Result      string `json:"result"`
	Prompt      string `json:"prompt"`
	PromptKind  string `json:"prompt_kind,omitempty"`
	Reply       string `json:"reply,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Diagnostics string `json:"diagnostics,omitempty"`
	ExitCode    int    `json:"exit_code,omitempty"`
	UsageIn     int    `json:"usage_in,omitempty"`
	UsageOut    int    `json:"usage_out,omitempty"`
}

type consultCursor struct {
	Index    int               `json:"index"`
	Sessions map[string]string `json:"sessions,omitempty"`
}

func validateConsultWrapperMount(root string, m mount) error {
	return validateGeneratedWrapperMount(root, m, consult.ConsultWrapperPath, consult.ConsultWrapper(), "consult")
}

func validateGeneratedWrapperMount(root string, m mount, target, want, label string) error {
	if !m.ReadOnly || m.Named || m.Target != target {
		return fmt.Errorf("%s wrapper must be an exact read-only bind mount", label)
	}
	f, err := procharness.OpenRegularFile(root, m.Source, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("%s wrapper source: %w", label, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o755 {
		return fmt.Errorf("%s wrapper mode is %04o, want 0755", label, info.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(want))+1))
	if err != nil {
		return err
	}
	if string(data) != want {
		return fmt.Errorf("%s wrapper bytes do not match the generated wrapper", label)
	}
	return nil
}

func validateWrapperMountCardinality(run runCommand, target string, wantMount bool) error {
	count := 0
	for _, m := range run.Mounts {
		if m.Target == target {
			count++
		}
	}
	want := 0
	if wantMount {
		want = 1
	}
	if count != want {
		return fmt.Errorf("run has %d wrapper mounts at %s, want %d", count, target, want)
	}
	return nil
}

func peerContractTarget(target string) bool {
	dir, base := filepath.Split(filepath.Clean(target))
	contractDir := strings.TrimRight(dir, string(filepath.Separator))
	if (contractDir != "/home/node/.coop/consult" && contractDir != "/home/node/.coop/delegate") || !strings.HasSuffix(base, ".md") {
		return false
	}
	_, err := providerToken(strings.TrimSuffix(base, ".md"))
	return err == nil
}

func serveConsultRuntime(root, image, trace, scenarioPath string, run runCommand, s scenario) (int, error) {
	wrapper := ""
	for _, m := range run.Mounts {
		if m.Target != consult.ConsultWrapperPath {
			continue
		}
		if wrapper != "" {
			return 1, errors.New("run has more than one consult wrapper mount")
		}
		if err := validateConsultWrapperMount(root, m); err != nil {
			return 1, err
		}
		wrapper = m.Source
	}
	if wrapper == "" {
		return 1, errors.New("consult scenario requires the generated consult wrapper mount")
	}
	if err := resetConsultCursor(root); err != nil {
		return 1, err
	}

	lastExit := 0
	for index, call := range s.Consult.Calls {
		if call.DropID {
			if err := dropConsultID(root, call.Target); err != nil {
				return 1, err
			}
		}
		prompt := consultCallPrompt(call)
		argv := []string{call.Target, "--" + call.Mode}
		if call.PromptKind == "" {
			argv = append(argv, prompt)
		}
		callTrace := &consultTrace{Step: index, Provider: call.Target, Delivery: call.Mode, PromptHash: traceValue(prompt)}
		if err := record(root, trace, traceRecord{Source: "consult", Event: "start", PID: os.Getpid(), Argv: traceProviderArgv(append([]string{"coop-consult"}, argv...)), Consult: callTrace}); err != nil {
			return 1, err
		}
		cmd := exec.Command(wrapper, argv...)
		cmd.Dir = run.HostWorkdir
		env, err := consultEnvironment(root, image, trace, scenarioPath, run)
		if err != nil {
			return 1, err
		}
		cmd.Env = env
		if call.PromptKind != "" {
			cmd.Stdin = strings.NewReader(prompt)
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		err = cmd.Run()
		var signal string
		lastExit, signal = commandExit(err)
		if lastExit < 0 {
			lastExit = 1
		}
		if err := record(root, trace, traceRecord{Source: "consult", Event: "exit", PID: os.Getpid(), ExitCode: &lastExit, Signal: signal, Consult: callTrace}); err != nil {
			return 1, err
		}
		if lastExit != call.ExitCode {
			return lastExit, fmt.Errorf("consult call %d exit %d, want %d", index, lastExit, call.ExitCode)
		}
	}
	cursor, err := readConsultCursor(root)
	if err != nil {
		return 1, err
	}
	if cursor.Index != len(s.Consult.Steps) {
		return 1, fmt.Errorf("consult consumed %d of %d planned peer steps", cursor.Index, len(s.Consult.Steps))
	}
	if s.Consult.BlockTask != "" {
		if err := blockConsultTask(root, run.HostWorkdir, s.Consult.BlockTask); err != nil {
			return 1, err
		}
	}
	if lastExit != 0 {
		return lastExit, fmt.Errorf("final consult call exited %d", lastExit)
	}
	return 0, nil
}

func blockConsultTask(root, workdir, id string) error {
	if !safeTaskID(id) {
		return errors.New("consult block task id is invalid")
	}
	tasks, err := loopTaskQueue(root, workdir, id)
	if err != nil {
		return err
	}
	source := filepath.Join(tasks, "10_in_progress", id)
	destinationDir := filepath.Join(tasks, "50_blocked")
	destination := filepath.Join(destinationDir, id)
	if err := os.MkdirAll(destinationDir, 0o755); err != nil {
		return err
	}
	for label, path := range map[string]string{"task": source, "blocked state": destinationDir} {
		canonical, err := procharness.CanonicalUnderRoot(root, path)
		if err != nil || canonical != path {
			return fmt.Errorf("consult %s path is unsafe", label)
		}
	}
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("consult task to block is not one regular in-progress directory")
	}
	decision, err := os.OpenFile(filepath.Join(source, "decision.md"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("consult task to block cannot publish its fixed decision")
	}
	decisionBody := "# Decision: deterministic fixture stop\n\n**Resolution:** <!-- intentionally unresolved -->\n"
	if _, err := io.WriteString(decision, decisionBody); err != nil {
		decision.Close()
		return err
	}
	if err := decision.Close(); err != nil {
		return err
	}
	blockedInfo, err := os.Lstat(destinationDir)
	if err != nil || !blockedInfo.IsDir() || blockedInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("consult blocked state is not a regular directory")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		return errors.New("consult blocked task destination already exists")
	}
	return os.Rename(source, destination)
}

func safeTaskID(id string) bool {
	if id == "" || len(id) > 160 || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func dropConsultID(root, target string) error {
	key := strings.ToUpper(strings.ReplaceAll(target, "-", "_"))
	path := filepath.Join(root, "tmp", "coop-consult-state", key+".state")
	f, err := procharness.OpenRegularFile(root, path, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("drop consult id: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, (512<<10)+2049))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	parts := bytes.SplitN(data, []byte("\n"), 6)
	if len(parts) != 6 || string(parts[0]) != "COOP-CONSULT-STATE 1" || !bytes.HasPrefix(parts[3], []byte("id=")) || len(parts[4]) != 0 {
		return errors.New("drop consult id: continuation record is invalid")
	}
	parts[3] = []byte("id=")
	tmp := path + ".fixture"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	remove := true
	defer func() {
		_ = out.Close()
		if remove {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := out.Write(bytes.Join(parts, []byte("\n"))); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	remove = false
	return nil
}

func consultCallPrompt(call consultCall) string {
	switch call.PromptKind {
	case "oversized-input":
		return strings.Repeat("q", (512<<10)+1)
	case longConsultPromptKind:
		return longConsultPrompt()
	}
	return call.Prompt
}

func consultStepPrompt(step consultStep) string {
	if step.PromptKind == longConsultPromptKind {
		return longConsultPrompt()
	}
	return step.Prompt
}

// A long-input prompt is one Linux refuses as an argument and every provider takes whole.
const longConsultPromptKind = "long-input"

func longConsultPrompt() string { return strings.Repeat("long 'q' \"d\"\n", 11<<10) + "end" }

func serveConsultPeer(root, trace, scenarioPath, provider string, args []string) error {
	if _, err := providerToken(provider); err != nil {
		return err
	}
	s, err := readScenario(root, scenarioPath)
	if err != nil {
		return err
	}
	if s.Consult == nil {
		if s.Delegate != nil {
			return serveDelegatePeer(root, trace, provider, args, *s.Delegate)
		}
		return errors.New("provider alias requires a consult or delegate scenario")
	}
	return serveConsultPeerPlan(root, trace, provider, args, s.Consult.Steps)
}

func serveConsultPeerPlan(root, trace, provider string, args []string, steps []consultStep) error {
	stepIndex, step, invocation, err := consumeConsultStep(root, provider, args, steps)
	if err != nil {
		return err
	}
	meta := &consultTrace{
		Step: stepIndex, Provider: provider, Delivery: invocation.Delivery, Result: step.Result,
		Model: invocation.Model, Effort: invocation.Effort, PromptHash: traceValue(invocation.Prompt),
	}
	if invocation.Session != "" {
		meta.SessionHash = traceValue(invocation.Session)
	} else if session := fixtureChosenSession(provider, stepIndex); session != "" && (step.Result == "usable" || step.Result == "large-reply") && step.Delivery == "fresh" {
		meta.SessionHash = traceValue(session)
	}
	if err := record(root, trace, traceRecord{Source: "peer", Event: "start", PID: os.Getpid(), ParentPID: os.Getppid(), Argv: traceConsultPeerArgv(provider, args), Environment: traceEnvironment(environmentMap(os.Environ())), Consult: meta}); err != nil {
		return err
	}
	if step.Result == "timeout" {
		if err := record(root, trace, traceRecord{Source: "peer", Event: "ready", PID: os.Getpid(), Consult: meta}); err != nil {
			return err
		}
	}
	exitCode, signal, err := renderConsultStep(stepIndex, step, invocation.Session)
	if err != nil {
		return err
	}
	if err := record(root, trace, traceRecord{Source: "peer", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode, Signal: signal, Consult: meta}); err != nil {
		return err
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

type consultInvocation struct {
	Delivery string
	Prompt   string
	Session  string
	Model    string
	Effort   string
}

func consumeConsultStep(root, provider string, args []string, steps []consultStep) (int, consultStep, consultInvocation, error) {
	path := filepath.Join(root, "state", consultCursorFileName)
	f, err := procharness.OpenRegularFile(root, path, os.O_RDWR)
	if err != nil {
		return 0, consultStep{}, consultInvocation{}, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return 0, consultStep{}, consultInvocation{}, err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	cursor, err := decodeConsultCursor(f)
	if err != nil {
		return 0, consultStep{}, consultInvocation{}, err
	}
	if cursor.Index >= len(steps) {
		return 0, consultStep{}, consultInvocation{}, errors.New("consult provider invoked after the planned steps were exhausted")
	}
	stepIndex := cursor.Index
	step := steps[stepIndex]
	if step.Provider != provider {
		return 0, consultStep{}, consultInvocation{}, fmt.Errorf("consult step %d expected provider %q, got %q", stepIndex, step.Provider, provider)
	}
	invocation, err := readConsultInvocation(provider, args, os.Stdin)
	if err != nil {
		return 0, consultStep{}, consultInvocation{}, err
	}
	if invocation.Delivery != step.Delivery || invocation.Prompt != consultStepPrompt(step) || invocation.Model != step.Model || invocation.Effort != step.Effort {
		return 0, consultStep{}, consultInvocation{}, fmt.Errorf("consult step %d invocation does not match the closed scenario", stepIndex)
	}
	if cursor.Sessions == nil {
		cursor.Sessions = map[string]string{}
	}
	key := consultSessionKey(provider, invocation.Model, invocation.Effort)
	if invocation.Delivery == "resume" {
		if invocation.Session == "" || cursor.Sessions[key] != invocation.Session {
			return 0, consultStep{}, consultInvocation{}, fmt.Errorf("consult step %d resumed an unknown %s session", stepIndex, provider)
		}
		if step.Result != "usable" {
			delete(cursor.Sessions, key)
		}
	} else if step.Result == "usable" || step.Result == "large-reply" {
		cursor.Sessions[key] = invocation.Session
		if session := fixtureChosenSession(provider, stepIndex); session != "" {
			cursor.Sessions[key] = session
		}
	}
	cursor.Index++
	if err := encodeConsultCursor(f, cursor); err != nil {
		return 0, consultStep{}, consultInvocation{}, err
	}
	return stepIndex, step, invocation, nil
}

// traceConsultPeerArgv is the peer's traced argv, with the per-run path of a prompt file named.
func traceConsultPeerArgv(provider string, args []string) []string {
	argv := traceProviderArgv(append([]string{providerExecutable(provider)}, args...))
	if i := slices.Index(argv, "--prompt-file"); i >= 0 && i+1 < len(argv) {
		argv[i+1] = "<prompt-file>"
	}
	return argv
}

// consultArgumentLimit is the size at which Linux refuses one argument.
const consultArgumentLimit = 128 << 10

// readConsultInvocation accepts a prompt as an argument when Linux takes it as one, and on stdin or in
// a file only when it does not. The rest of the argv is the same in both forms.
func readConsultInvocation(provider string, args []string, stdin io.Reader) (consultInvocation, error) {
	argv, long, err := consultArgvWithPrompt(provider, args, stdin)
	if err != nil {
		return consultInvocation{}, err
	}
	invocation, err := parseConsultInvocation(provider, argv)
	if err != nil {
		return consultInvocation{}, err
	}
	if long != (len(invocation.Prompt) >= consultArgumentLimit) {
		return consultInvocation{}, fmt.Errorf("consult prompt of %d bytes came the wrong way (stdin or file: %t)", len(invocation.Prompt), long)
	}
	return invocation, nil
}

// consultArgvWithPrompt turns the long form of a peer's argv into its argument form, reading the prompt
// from where that CLI does, and reports whether it was the long form.
func consultArgvWithPrompt(provider string, args []string, stdin io.Reader) ([]string, bool, error) {
	n := len(args)
	var head, promptFlag []string
	switch {
	case provider == "claude" && !slices.Contains(args, "--"):
		head, promptFlag = args, []string{"--"}
	case provider == "codex" && n >= 2 && args[n-2] == "--" && args[n-1] == "-":
		head, promptFlag = args[:n-2], []string{"--"}
	case provider == "grok" && n >= 2 && args[n-2] == "--prompt-file":
		f, err := os.Open(args[n-1])
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		head, promptFlag, stdin = args[:n-2], []string{"-p"}, f
	case provider == "antigravity" && n >= 4 && slices.Equal(args[n-4:], []string{"--input-format", "stream-json", "--output-format", "stream-json"}):
		head, promptFlag = args[:n-4], []string{"--output-format", "stream-json", "-p"}
	default:
		return args, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return nil, false, err
	}
	prompt := string(data)
	if provider == "antigravity" {
		var message struct {
			Event   string `json:"event"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(data, &message); err != nil || message.Event != "user" || message.Message.Role != "user" {
			return nil, false, errors.New("antigravity consult stdin is not one user message")
		}
		prompt = message.Message.Content
	}
	return slices.Concat(head, promptFlag, []string{prompt}), true, nil
}

func parseConsultInvocation(provider string, args []string) (consultInvocation, error) {
	switch provider {
	case "claude":
		if len(args) < 8 || args[5] != "--output-format" || args[6] != "json" {
			return consultInvocation{}, errors.New("claude consult requires exact JSON output after its session id")
		}
		plainArgs := append(append([]string{}, args[:5]...), args[7:]...)
		return parsePlainConsultArgs(plainArgs, []string{"-p", "--permission-mode", "plan"}, "--session-id", "--resume", "--effort", "--")
	case "antigravity":
		return parseAntigravityConsultArgs(args)
	case "grok":
		if len(args) < 2 || args[0] != "--tools" || args[1] == "" {
			return consultInvocation{}, errors.New("grok consult is missing its read-only tool set")
		}
		if len(args) < 8 || args[4] != "--output-format" || args[5] != "streaming-json" {
			return consultInvocation{}, errors.New("grok consult requires exact streaming-json output after its session id")
		}
		plainArgs := append(append([]string{}, args[2:4]...), args[6:]...)
		return parsePlainConsultArgs(plainArgs, nil, "--session-id", "--resume", "--reasoning-effort", "-p")
	case "codex":
		return parseCodexConsultArgs(args)
	default:
		return consultInvocation{}, fmt.Errorf("unsupported consult provider %q", provider)
	}
}

// parseAntigravityConsultArgs reads agy's read-only consult: plan mode, the conversation agy chose
// when it continues one (a fresh call names none), then the selection and the stream-json prompt.
func parseAntigravityConsultArgs(args []string) (consultInvocation, error) {
	if len(args) < 2 || args[0] != "--mode" || args[1] != "plan" {
		return consultInvocation{}, errors.New("antigravity consult is not in plan mode")
	}
	invocation, rest := consultInvocation{Delivery: "fresh"}, args[2:]
	if len(rest) >= 2 && rest[0] == "--conversation" {
		if rest[1] == "" || !safeConsultValue(rest[1], 256) {
			return consultInvocation{}, errors.New("antigravity consult argv has an invalid conversation id")
		}
		invocation.Delivery, invocation.Session, rest = "resume", rest[1], rest[2:]
	}
	if len(rest) >= 2 && rest[0] == "--model" {
		invocation.Model, rest = rest[1], rest[2:]
	}
	if len(rest) >= 2 && rest[0] == "--effort" {
		invocation.Effort, rest = rest[1], rest[2:]
	}
	if len(rest) != 4 || rest[0] != "--output-format" || rest[1] != "stream-json" || rest[2] != "-p" ||
		!safeConsultValue(rest[3], 512<<10) || !safeConsultValue(invocation.Model, 256) || !safeConsultValue(invocation.Effort, 64) {
		return consultInvocation{}, errors.New("antigravity consult argv has no exact stream-json prompt tail")
	}
	invocation.Prompt = rest[3]
	return invocation, nil
}

func parsePlainConsultArgs(args, prefix []string, freshFlag, resumeFlag, effortFlag, promptFlag string) (consultInvocation, error) {
	if len(args) < len(prefix)+3 || !slices.Equal(args[:len(prefix)], prefix) {
		return consultInvocation{}, errors.New("plain consult argv has an unexpected prefix")
	}
	args = args[len(prefix):]
	var invocation consultInvocation
	switch args[0] {
	case freshFlag:
		invocation.Delivery = "fresh"
	case resumeFlag:
		invocation.Delivery = "resume"
	default:
		return consultInvocation{}, errors.New("plain consult argv has no exact fresh/resume flag")
	}
	if len(args) < 2 || !safeConsultValue(args[1], 256) {
		return consultInvocation{}, errors.New("plain consult argv has an invalid session id")
	}
	invocation.Session = args[1]
	args = args[2:]
	if len(args) >= 2 && args[0] == "--model" {
		invocation.Model, args = args[1], args[2:]
	}
	if effortFlag != "" && len(args) >= 2 && args[0] == effortFlag {
		invocation.Effort, args = args[1], args[2:]
	}
	if promptFlag != "" {
		if len(args) < 1 || args[0] != promptFlag {
			return consultInvocation{}, errors.New("plain consult argv has no exact prompt flag")
		}
		args = args[1:]
	}
	if len(args) != 1 || !safeConsultValue(args[0], 512<<10) || !safeConsultValue(invocation.Model, 256) || !safeConsultValue(invocation.Effort, 64) {
		return consultInvocation{}, errors.New("plain consult argv has unexpected trailing values")
	}
	invocation.Prompt = args[0]
	return invocation, nil
}

func parseCodexConsultArgs(args []string) (consultInvocation, error) {
	var invocation consultInvocation
	switch {
	case len(args) >= 5 && slices.Equal(args[:5], []string{"exec", "--enable", "use_legacy_landlock", "-s", "read-only"}):
		invocation.Delivery = "fresh"
		args = args[5:]
	case len(args) >= 7 && slices.Equal(args[:4], []string{"exec", "resume", "--enable", "use_legacy_landlock"}) && safeConsultValue(args[4], 256) && args[5] == "-c" && args[6] == "sandbox_mode=read-only":
		invocation.Delivery, invocation.Session = "resume", args[4]
		args = args[7:]
	default:
		return consultInvocation{}, errors.New("codex consult argv has no exact read-only fresh/resume prefix")
	}
	if len(args) >= 2 && args[0] == "--model" {
		invocation.Model, args = args[1], args[2:]
	}
	if len(args) >= 2 && args[0] == "-c" && strings.HasPrefix(args[1], "model_reasoning_effort=") {
		invocation.Effort = strings.TrimPrefix(args[1], "model_reasoning_effort=")
		args = args[2:]
	}
	if len(args) != 3 || args[0] != "--json" || args[1] != "--" || !safeConsultValue(args[2], 512<<10) || !safeConsultValue(invocation.Model, 256) || !safeConsultValue(invocation.Effort, 64) {
		return consultInvocation{}, errors.New("codex consult argv has unexpected trailing values")
	}
	invocation.Prompt = args[2]
	return invocation, nil
}

// renderConsultStep plays one planned step. session is the one the call continues, if any.
func renderConsultStep(stepIndex int, step consultStep, session string) (int, string, error) {
	if step.Result == "timeout" {
		return waitForConsultSignal()
	}
	if step.Diagnostics != "" {
		fmt.Fprintln(os.Stderr, step.Diagnostics)
	}
	if step.Result == "diagnostic-overflow" {
		_, err := io.WriteString(os.Stderr, strings.Repeat("d", consultOverflowBytes))
		return 0, "", err
	}
	if step.Provider == "codex" {
		return renderCodexConsultStep(stepIndex, step)
	}
	if step.Result == "usable" || step.Result == "large-reply" {
		reply := step.Reply
		if step.Result == "large-reply" {
			reply = strings.Repeat("r", largeConsultReplyBytes)
		}
		encoder := json.NewEncoder(os.Stdout)
		switch step.Provider {
		case "claude":
			return 0, "", encoder.Encode(map[string]any{
				"type": "result", "subtype": "success", "is_error": false, "result": reply,
			})
		case "antigravity":
			if session == "" {
				session = antigravityFixtureConversation(stepIndex)
			}
			return 0, "", encodeAntigravityTurn(encoder, session, reply, step.UsageIn, step.UsageOut)
		case "grok":
			if err := encoder.Encode(map[string]any{"type": "text", "data": reply}); err != nil {
				return 1, "", err
			}
			return 0, "", encoder.Encode(map[string]any{"type": "end", "num_turns": 1})
		}
	}
	switch step.Result {
	case "empty", "stderr-only":
		return 0, "", nil
	case "ordinary":
		return defaultConsultExit(step.ExitCode, 23), "", nil
	case "failed-resume":
		return defaultConsultExit(step.ExitCode, 42), "", nil
	case "limited":
		if step.Diagnostics == "" && step.Provider == "antigravity" {
			writeLimitNotice(step.Provider)
		} else if step.Diagnostics == "" {
			fmt.Fprintln(os.Stderr, "You've hit your weekly limit")
		}
		return defaultConsultExit(step.ExitCode, 75), "", nil
	case "overflow":
		_, err := io.WriteString(os.Stdout, strings.Repeat("x", consultOverflowBytes))
		return 0, "", err
	}
	return 1, "", fmt.Errorf("unsupported consult result %q", step.Result)
}

func renderCodexConsultStep(stepIndex int, step consultStep) (int, string, error) {
	encoder := json.NewEncoder(os.Stdout)
	switch step.Result {
	case "usable":
		if step.Delivery == "fresh" {
			if err := encoder.Encode(map[string]any{"type": "thread.started", "thread_id": codexFixtureSession(stepIndex)}); err != nil {
				return 1, "", err
			}
		}
		if err := encoder.Encode(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": step.Reply}}); err != nil {
			return 1, "", err
		}
		if step.UsageIn != 0 || step.UsageOut != 0 {
			if err := encoder.Encode(map[string]any{"type": "turn.completed", "usage": map[string]int{"input_tokens": step.UsageIn, "output_tokens": step.UsageOut}}); err != nil {
				return 1, "", err
			}
		}
		return 0, "", nil
	case "large-reply":
		if step.Delivery == "fresh" {
			if err := encoder.Encode(map[string]any{"type": "thread.started", "thread_id": codexFixtureSession(stepIndex)}); err != nil {
				return 1, "", err
			}
		}
		return 0, "", encoder.Encode(map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": strings.Repeat("r", largeConsultReplyBytes)}})
	case "empty", "stderr-only":
		return 0, "", nil
	case "malformed":
		_, err := fmt.Fprintln(os.Stdout, "{not-json}")
		return 0, "", err
	case "ordinary", "failed-resume", "limited":
		message := "fixture ordinary failure"
		fallback := 23
		if step.Result == "failed-resume" {
			message, fallback = "fixture native session is missing", 42
		} else if step.Result == "limited" {
			message, fallback = "You've hit your weekly limit", 75
		}
		if err := encoder.Encode(map[string]any{"type": "error", "message": message}); err != nil {
			return 1, "", err
		}
		return defaultConsultExit(step.ExitCode, fallback), "", nil
	case "overflow":
		_, err := io.WriteString(os.Stdout, strings.Repeat("x", consultOverflowBytes))
		return 0, "", err
	}
	return 1, "", fmt.Errorf("unsupported Codex consult result %q", step.Result)
}

func defaultConsultExit(got, fallback int) int {
	if got != 0 {
		return got
	}
	return fallback
}

func codexFixtureSession(step int) string {
	return fmt.Sprintf("fixture-codex-session-%d", step)
}

// fixtureChosenSession is the session a provider that names its own sessions reports for a fresh
// consult step; a provider that takes the session Coop chose has none.
func fixtureChosenSession(provider string, step int) string {
	switch provider {
	case "codex":
		return codexFixtureSession(step)
	case "antigravity":
		return antigravityFixtureConversation(step)
	}
	return ""
}

// antigravityFixtureConversation is a UUID, the form agy gives a conversation, unique to the step.
func antigravityFixtureConversation(step int) string {
	return fmt.Sprintf("33333333-4444-4555-8666-%012d", step)
}

// encodeAntigravityTurn writes one agy stream-json turn: the init event naming the conversation, the
// reply as an agent_response step, and the result that closes the run with the whole reply. Usage
// rides the result only when the step sets it.
func encodeAntigravityTurn(encoder *json.Encoder, conversation, reply string, usageIn, usageOut int) error {
	if err := encoder.Encode(map[string]any{"event": "init", "conversation_id": conversation, "init": map[string]any{"model": "fixture-model"}}); err != nil {
		return err
	}
	if err := encoder.Encode(map[string]any{"event": "step_update", "step_update": map[string]any{
		"conversation_id": conversation, "step_index": 1, "state": "DONE", "step_type": "agent_response", "text_delta": reply,
	}}); err != nil {
		return err
	}
	result := map[string]any{"conversation_id": conversation, "status": "SUCCESS", "response": reply, "duration_seconds": 0.1, "num_turns": 1}
	if usageIn != 0 || usageOut != 0 {
		result["usage"] = map[string]int{"input_tokens": usageIn, "output_tokens": usageOut, "cache_read_tokens": 0, "total_tokens": usageIn + usageOut}
	}
	return encoder.Encode(map[string]any{"event": "result", "result": result})
}

func consultSessionKey(provider, model, effort string) string {
	digest := sha256.Sum256([]byte(provider + "\x00" + model + "\x00" + effort))
	return fmt.Sprintf("%x", digest[:])
}

func resetConsultCursor(root string) error {
	path := filepath.Join(root, "state", consultCursorFileName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(consultCursor{Sessions: map[string]string{}})
}

func readConsultCursor(root string) (consultCursor, error) {
	f, err := procharness.OpenRegularFile(root, filepath.Join(root, "state", consultCursorFileName), os.O_RDONLY)
	if err != nil {
		return consultCursor{}, err
	}
	defer f.Close()
	return decodeConsultCursor(f)
}

func decodeConsultCursor(r io.Reader) (consultCursor, error) {
	var cursor consultCursor
	decoder := json.NewDecoder(io.LimitReader(r, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return consultCursor{}, err
	}
	if cursor.Index < 0 || cursor.Index > maxConsultSteps || len(cursor.Sessions) > maxConsultSteps {
		return consultCursor{}, errors.New("consult cursor is outside its bounds")
	}
	return cursor, nil
}

func encodeConsultCursor(f *os.File, cursor consultCursor) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := json.NewEncoder(f).Encode(cursor); err != nil {
		return err
	}
	return f.Sync()
}

func safeConsultValue(value string, max int) bool {
	if len(value) > max || !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
		return false
	}
	for _, r := range value {
		if r == 0x7f || (r < 0x20 && r != '\n' && r != '\t') {
			return false
		}
	}
	return true
}

func validateConsultScenario(lead string, homes map[string]bool, consult consultScenario) error {
	if len(consult.Calls) == 0 || len(consult.Calls) > maxConsultCalls {
		return fmt.Errorf("consult scenario has %d calls, want 1..%d", len(consult.Calls), maxConsultCalls)
	}
	if len(consult.Steps) > maxConsultSteps {
		return fmt.Errorf("consult scenario has %d steps, max %d", len(consult.Steps), maxConsultSteps)
	}
	if !homes[lead] {
		return fmt.Errorf("consult lead %q is missing from provider_homes", lead)
	}
	if consult.BlockTask != "" && !safeTaskID(consult.BlockTask) {
		return errors.New("consult block_task is not a safe task id")
	}
	for i, call := range consult.Calls {
		if _, err := providerToken(call.Target); err != nil {
			return fmt.Errorf("consult call %d target: %w", i, err)
		}
		if call.Mode != "fresh" && call.Mode != "continue" {
			return fmt.Errorf("consult call %d mode %q is unsupported", i, call.Mode)
		}
		if call.DropID && (call.Mode != "continue" || i == 0) {
			return fmt.Errorf("consult call %d can drop an id only on a later continue", i)
		}
		switch call.PromptKind {
		case "":
			if !safeConsultValue(call.Prompt, 32<<10) {
				return fmt.Errorf("consult call %d prompt is invalid or exceeds 32 KiB", i)
			}
		case "oversized-input", longConsultPromptKind:
			if call.Prompt != "" {
				return fmt.Errorf("consult call %d generated prompt must be generated, not supplied", i)
			}
		default:
			return fmt.Errorf("consult call %d prompt kind %q is unsupported", i, call.PromptKind)
		}
		if call.ExitCode < 0 || call.ExitCode > 255 {
			return fmt.Errorf("consult call %d exit code %d is outside 0..255", i, call.ExitCode)
		}
	}
	return validateConsultSteps(homes, consult.Steps)
}

func validateConsultSteps(homes map[string]bool, steps []consultStep) error {
	for i, step := range steps {
		if !slices.Contains(agents.Names(), step.Provider) {
			return fmt.Errorf("consult step %d provider %q is not registered", i, step.Provider)
		}
		if !homes[step.Provider] {
			return fmt.Errorf("consult step %d provider %q is missing from provider_homes", i, step.Provider)
		}
		if step.Delivery != "fresh" && step.Delivery != "resume" {
			return fmt.Errorf("consult step %d delivery %q is unsupported", i, step.Delivery)
		}
		if step.PromptKind != "" && (step.PromptKind != longConsultPromptKind || step.Prompt != "") {
			return fmt.Errorf("consult step %d prompt kind %q is unsupported", i, step.PromptKind)
		}
		if !safeConsultValue(step.Prompt, 32<<10) || !safeConsultValue(step.Reply, 4<<10) || !safeConsultValue(step.Diagnostics, 4<<10) ||
			!safeConsultValue(step.Model, 256) || !safeConsultValue(step.Effort, 64) {
			return fmt.Errorf("consult step %d contains invalid or oversized text", i)
		}
		if step.ExitCode < 0 || step.ExitCode > 255 || step.UsageIn < 0 || step.UsageOut < 0 || step.UsageIn > 1_000_000_000 || step.UsageOut > 1_000_000_000 {
			return fmt.Errorf("consult step %d contains an out-of-range number", i)
		}
		if step.Provider != "codex" && (step.UsageIn != 0 || step.UsageOut != 0) {
			return fmt.Errorf("consult step %d requests usage outside the fixture's Codex telemetry scenario: %q", i, step.Provider)
		}
		if err := validateConsultResult(i, step); err != nil {
			return err
		}
	}
	return nil
}

func validateConsultResult(index int, step consultStep) error {
	blankReply := strings.TrimSpace(step.Reply) == ""
	switch step.Result {
	case "usable":
		if blankReply || step.ExitCode != 0 {
			return fmt.Errorf("consult step %d usable result requires a reply and zero exit code", index)
		}
	case "empty":
		if !blankReply || step.Diagnostics != "" || step.ExitCode != 0 || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d empty result has incompatible fields", index)
		}
	case "stderr-only":
		if !blankReply || strings.TrimSpace(step.Diagnostics) == "" || step.ExitCode != 0 || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d stderr-only result has incompatible fields", index)
		}
	case "ordinary", "limited":
		if !blankReply || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d failure result has incompatible fields", index)
		}
	case "failed-resume":
		if step.Delivery != "resume" || !blankReply || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d failed-resume result requires resume delivery", index)
		}
	case "timeout", "overflow", "diagnostic-overflow", "large-reply":
		if !blankReply || step.Diagnostics != "" || step.ExitCode != 0 || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d %s result has incompatible fields", index, step.Result)
		}
	case "malformed":
		if step.Provider != "codex" || !blankReply || step.Diagnostics != "" || step.ExitCode != 0 || step.UsageIn != 0 || step.UsageOut != 0 {
			return fmt.Errorf("consult step %d malformed result is Codex-only", index)
		}
	default:
		return fmt.Errorf("consult step %d result %q is unsupported", index, step.Result)
	}
	return nil
}

func consultEnvironment(root, image, trace, scenarioPath string, run runCommand) ([]string, error) {
	values := cloneMap(run.Env)
	for key, value := range values {
		if !strings.HasPrefix(key, "COOP_CONSULT_") || !strings.HasSuffix(key, "_CONTRACT") {
			continue
		}
		matches := 0
		for _, m := range run.Mounts {
			if m.Target == value && m.ReadOnly && !m.Named {
				values[key] = m.Source
				matches++
			}
		}
		if matches != 1 {
			return nil, fmt.Errorf("consult contract %s has %d exact read-only mounts", key, matches)
		}
	}
	return providerEnvironment(root, image, trace, scenarioPath, values), nil
}
