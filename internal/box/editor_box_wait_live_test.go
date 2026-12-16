//go:build networkruntimee2e

package box

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
)

// The editor box wait on a real Docker: a real coop acp, driven over stdio as an editor drives it, through
// a project box that cannot start yet. These sign in with the developer's real Claude account, so they
// are live, but a prompt is cancelled the moment it reaches the box and spends almost nothing. The
// runs are recorded in the developer's own Coop state like any run: a filtered launch needs this
// host's network setup. Each scenario uses a new path, because approval is keyed by path and bytes.

var (
	liveCoopOnce sync.Once
	liveCoopPath string
	liveCoopErr  error
)

func liveCoop(t *testing.T) string {
	t.Helper()
	liveCoopOnce.Do(func() {
		dir, err := os.MkdirTemp(teststate.Dir(), "coop-box-wait-")
		if err != nil {
			liveCoopErr = err
			return
		}
		liveCoopPath = filepath.Join(dir, "coop")
		build := exec.Command("go", "build", "-o", liveCoopPath, "github.com/AndrewDryga/coop")
		build.Dir = "../.."
		if out, err := build.CombinedOutput(); err != nil {
			liveCoopErr = fmt.Errorf("go build: %w\n%s", err, out)
		}
	})
	if liveCoopErr != nil {
		t.Fatal(liveCoopErr)
	}
	return liveCoopPath
}

// liveCoopEnv is the environment a person's coop sees: their home and folders, not this test binary's.
func liveCoopEnv() []string {
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if key == "HOME" || key == "XDG_CONFIG_HOME" || key == "XDG_STATE_HOME" || (strings.HasPrefix(key, "COOP_") && key != "COOP_RUNTIME") {
			continue
		}
		env = append(env, item)
	}
	return append(env, "HOME="+teststate.DeveloperHome(), "XDG_CONFIG_HOME="+teststate.DeveloperConfigHome(),
		"XDG_STATE_HOME="+teststate.DeveloperStateHome(), teststate.LiveEnv+"=1", "COOP_ACP_TRACE=1", "NO_COLOR=1")
}

// waitEditor is the editor's side of one session.
type waitEditor struct {
	t       *testing.T
	repo    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  string
	lines   chan map[string]any
	answers map[float64]map[string]any
	said    []string
	asked   []string // what the session asked the editor for, other than showing it something
}

func startWaitEditor(t *testing.T, repo string) *waitEditor {
	t.Helper()
	return startEditor(t, repo, "claude")
}

func startEditor(t *testing.T, repo string, args ...string) *waitEditor {
	t.Helper()
	e := &waitEditor{t: t, repo: repo, lines: make(chan map[string]any, 1024), answers: map[float64]map[string]any{},
		stderr: filepath.Join(t.TempDir(), "stderr.log")}
	e.cmd = exec.Command(liveCoop(t), append([]string{"acp"}, args...)...)
	e.cmd.Dir, e.cmd.Env = repo, liveCoopEnv()
	logFile, err := os.Create(e.stderr)
	if err != nil {
		t.Fatal(err)
	}
	e.cmd.Stderr = logFile
	if e.stdin, err = e.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := e.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go e.readMessages(stdout)
	t.Cleanup(func() {
		_ = e.stdin.Close()
		done := make(chan error, 1)
		go func() {
			for range e.lines {
			}
			done <- e.cmd.Wait()
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the session did not end cleanly: %v\n%s", err, e.log())
			}
		case <-time.After(2 * time.Minute):
			_ = e.cmd.Process.Kill()
			_ = stdout.Close()
			<-done
			t.Error("the session did not end within two minutes")
		}
		_ = logFile.Close()
	})
	return e
}

func (e *waitEditor) send(message map[string]any) {
	e.t.Helper()
	message["jsonrpc"] = "2.0"
	data, err := json.Marshal(message)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.stdin.Write(append(data, '\n')); err != nil {
		e.t.Fatalf("write to the session: %v\n%s", err, e.log())
	}
}

// take reads one message and records what it says, or reports that the time ran out.
func (e *waitEditor) take(until time.Time) (map[string]any, bool) {
	select {
	case message, open := <-e.lines:
		e.record(message, open)
		return message, true
	case <-time.After(time.Until(until)):
		return nil, false
	}
}

// Log waits must preserve early replies, including a prompt answered
// while the project is still waiting for a build.
func (e *waitEditor) record(message map[string]any, open bool) {
	if !open {
		e.t.Fatalf("the session ended early:\n%s", e.log())
	}
	if id, ok := message["id"].(float64); ok {
		if _, isResult := message["method"]; !isResult {
			e.answers[id] = message
		}
	}
	if method, ok := message["method"].(string); ok && method != "session/update" {
		e.asked = append(e.asked, method)
	}
	if params, ok := message["params"].(map[string]any); ok {
		if update, ok := params["update"].(map[string]any); ok && update["sessionUpdate"] == "agent_message_chunk" {
			if content, ok := update["content"].(map[string]any); ok {
				if text, ok := content["text"].(string); ok {
					e.said = append(e.said, text)
				}
			}
		}
	}
}

func (e *waitEditor) answer(id float64, within time.Duration) map[string]any {
	e.t.Helper()
	for until := time.Now().Add(within); ; {
		if answer, ok := e.answers[id]; ok {
			return answer
		}
		if _, ok := e.take(until); !ok {
			e.t.Fatalf("no answer to request %v within %s:\n%s", id, within, e.log())
		}
	}
}

func (e *waitEditor) hear(text string, within time.Duration) {
	e.t.Helper()
	for until := time.Now().Add(within); ; {
		if slices.ContainsFunc(e.said, func(s string) bool { return strings.Contains(s, text) }) {
			return
		}
		if _, ok := e.take(until); !ok {
			e.t.Fatalf("the thread never said %q within %s; it said %q:\n%s", text, within, e.said, e.log())
		}
	}
}

// log is the session's stderr and the trace it names there.
func (e *waitEditor) log() string {
	data, _ := os.ReadFile(e.stderr)
	text := string(data)
	if path := regexp.MustCompile(`Recording an ACP trace\n\s*(\S+)`).FindStringSubmatch(text); path != nil {
		if trace, err := os.ReadFile(path[1]); err == nil {
			text += string(trace)
		}
	}
	return text
}

func (e *waitEditor) waitLog(text string, within time.Duration) {
	e.t.Helper()
	for until := time.Now().Add(within); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
		if strings.Contains(e.log(), text) {
			return
		}
		e.drain()
	}
	e.t.Fatalf("the session never logged %q within %s:\n%s", text, within, e.log())
}

func (e *waitEditor) drain() {
	for {
		select {
		case message, open := <-e.lines:
			e.record(message, open)
		default:
			return
		}
	}
}

func TestEditorBoxWaitRemembersAnEarlyReply(t *testing.T) {
	e := waitEditor{t: t, lines: make(chan map[string]any, 1), answers: make(map[float64]map[string]any)}
	e.lines <- map[string]any{"id": float64(10), "result": "early"}
	e.drain()
	if got := e.answer(10, time.Second)["result"]; got != "early" {
		t.Fatalf("lost early answer: %v", got)
	}
}

func (e *waitEditor) connect() string {
	e.t.Helper()
	return e.connectOffering(false)
}

// connectOffering opens a session, offering it the editor's computer or not.
func (e *waitEditor) connectOffering(host bool) string {
	e.t.Helper()
	e.send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": host, "writeTextFile": host}, "terminal": host}}})
	e.answer(1, 5*time.Minute)
	e.send(map[string]any{"id": 2, "method": "session/new", "params": map[string]any{"cwd": e.repo, "mcpServers": []any{}}})
	answer := e.answer(2, 5*time.Minute)
	result, _ := answer["result"].(map[string]any)
	id, _ := result["sessionId"].(string)
	if id == "" {
		e.t.Fatalf("session/new = %v", answer)
	}
	return id
}

func (e *waitEditor) prompt(session string) {
	e.t.Helper()
	e.send(map[string]any{"id": 10, "method": "session/prompt", "params": map[string]any{"sessionId": session,
		"prompt": []any{map[string]any{"type": "text", "text": "Reply with the single word ok."}}}})
}

func (e *waitEditor) cancel(session string) string {
	e.t.Helper()
	e.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": session}})
	return e.stopReason(10, 4*time.Minute)
}

// reachedTheBox waits for the move off the holding child and for the held prompt to be forwarded, then
// cancels it so the turn costs almost nothing.
func (e *waitEditor) reachedTheBox(session string) {
	e.t.Helper()
	e.waitLog("moving off the child", 4*time.Minute)
	for until := time.Now().Add(4 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		log := e.log()
		if moved := strings.Index(log, "moving off the child"); moved >= 0 && strings.Contains(log[moved:], "session/prompt") {
			break
		}
		if time.Now().After(until) {
			e.t.Fatalf("the held prompt never reached the replacement box:\n%s", log)
		}
		e.drain()
	}
	if reason := e.cancel(session); reason != "cancelled" && reason != "end_turn" {
		e.t.Fatalf("the held prompt ended with %q, want it answered:\n%s", reason, e.log())
	}
}

// waitRepo is a new project at a new path with the given files, committed.
func waitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "fixture")
	// Apple tags the project image by checkout basename. TempDir's
	// numeric name could otherwise alias another checkout's image.
	unique := filepath.Join(filepath.Dir(repo), "wait-"+randid.Hex(12))
	if err := os.Rename(repo, unique); err != nil {
		t.Fatal(err)
	}
	return unique
}

func waitRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, liveCoopEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func editorRuntime(t *testing.T) runtime.Runtime {
	t.Helper()
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func editorImageTags(t *testing.T, ctx context.Context, rt runtime.Runtime, repo string) []string {
	t.Helper()
	name := ComposeProject(repo) + "-filtered"
	if rt.AppleReady() {
		name = ImageForRepo(repo, appleBase(), "")
	}
	tags, err := rt.ImageTags(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return tags
}

// Compare IDs because a rebuild can replace a tag in place.
func projectImages(t *testing.T, repo string) []string {
	t.Helper()
	rt := editorRuntime(t)
	var ids []string
	for _, tag := range editorImageTags(t, t.Context(), rt, repo) {
		id := rt.ImageIDContext(t.Context(), tag)
		if id == "" {
			t.Fatalf("no image identity for %s", tag)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		t.Fatal("the approved build produced no project image")
	}
	slices.Sort(ids)
	return ids
}

func removeProjectImages(t *testing.T, repo string) {
	rt := editorRuntime(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, tag := range editorImageTags(t, ctx, rt, repo) {
			if err := rt.RemoveImage(ctx, tag); err != nil {
				t.Error(err)
			}
		}
	})
}

func waitDockerfile() string {
	return "ARG COOP_BASE_IMAGE\nFROM ${COOP_BASE_IMAGE}\nUSER root\nRUN echo " + randid.Hex(8) + " > /coop-box-wait\nUSER node\n"
}

func requireLiveBoxWait(t *testing.T) {
	t.Helper()
	if os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		t.Skip("requires make network-runtime-e2e: a running container runtime, this host's network setup and a signed-in Claude")
	}
	// Keep the test and the child on the same runtime even on a dual-engine host.
	t.Setenv("COOP_RUNTIME", editorRuntime(t).Name)
	// The plain listing prints a Claude heading with no accounts too, so read the JSON.
	cmd := exec.Command(liveCoop(t), "credentials", "--json")
	cmd.Env = liveCoopEnv()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("coop credentials --json: %v", err)
	}
	var listed struct {
		Agents []struct {
			Agent    string            `json:"agent"`
			Accounts []json.RawMessage `json:"accounts"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatalf("coop credentials --json: %v\n%s", err, out)
	}
	for _, agent := range listed.Agents {
		if agent.Agent == "claude" && len(agent.Accounts) > 0 {
			return
		}
	}
	t.Skip("this suite's editor box wait needs a signed-in Claude on this host")
}

// New build files: the thread says what to run, a prompt waits with no answer, coop build lets it move.
func TestEditorBoxWaitHoldsAPromptUntilTheProjectIsBuilt(t *testing.T) {
	requireLiveBoxWait(t)
	repo := waitRepo(t, map[string]string{".agent/Dockerfile": waitDockerfile()})
	removeProjectImages(t, repo)
	editor := startWaitEditor(t, repo)
	session := editor.connect()
	editor.hear("needs a build", time.Minute)
	editor.prompt(session)
	editor.waitLog("holding editor prompt", time.Minute)
	if _, answered := editor.answers[10]; answered {
		t.Fatal("the held prompt was answered while the box could not start")
	}
	waitRun(t, repo, liveCoop(t), "build", "--egress", "filtered")
	editor.reachedTheBox(session)
}

// Changed build files after an approved build: a prompt waits, Coop builds nothing by itself, and
// cancelling the prompt ends it.
func TestEditorBoxWaitBuildsNothingForChangedFiles(t *testing.T) {
	requireLiveBoxWait(t)
	repo := waitRepo(t, map[string]string{".agent/Dockerfile": waitDockerfile()})
	removeProjectImages(t, repo)
	waitRun(t, repo, liveCoop(t), "build", "--egress", "filtered")
	before := projectImages(t, repo)
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte(waitDockerfile()), 0o644); err != nil {
		t.Fatal(err)
	}
	editor := startWaitEditor(t, repo)
	session := editor.connect()
	editor.hear("needs a build", time.Minute)
	editor.prompt(session)
	editor.waitLog("holding editor prompt", time.Minute)
	time.Sleep(35 * time.Second) // past the wait's recheck
	if after := projectImages(t, repo); !slices.Equal(after, before) {
		t.Fatalf("an image was built for changed files: %v, was %v", after, before)
	}
	if strings.Contains(editor.log(), "Rebuilding") {
		t.Fatalf("the session tried to rebuild changed files:\n%s", editor.log())
	}
	if reason := editor.cancel(session); reason != "cancelled" {
		t.Fatalf("cancelling the held prompt ended it with %q", reason)
	}
}

// Project services with no rules: the thread names the remedies, a prompt waits, and turning the
// service network off lets it move.
func TestEditorBoxWaitHoldsAPromptUntilServicesAreSettled(t *testing.T) {
	requireLiveBoxWait(t)
	repo := waitRepo(t, map[string]string{
		".agent/compose.yml":  "services:\n  db:\n    image: postgres:17-alpine\n    ports:\n      - \"5432\"\n",
		".agent/project.yaml": "box:\n",
	})
	editor := startWaitEditor(t, repo)
	session := editor.connect()
	editor.hear("cannot start yet", time.Minute)
	editor.hear("coop approve", time.Minute)
	editor.prompt(session)
	editor.waitLog("holding editor prompt", time.Minute)
	file, err := os.OpenFile(filepath.Join(repo, ".agent", "project.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("  network: false\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	editor.reachedTheBox(session)
}

// A box that starts and never answers: every node process in this image blocks at startup, the adapter
// included, and the clients stay byte-identical, so the image's proofs accept it. The editor's first
// request is answered by a holding child in about a minute, the thread says why, a message waits, and a
// fixed Dockerfile moves the session onto a box that answers. Nothing ever reaches a model.
func TestEditorBoxWaitMovesOffABoxThatNeverAnswers(t *testing.T) {
	requireLiveBoxWait(t)
	hung := "ARG COOP_BASE_IMAGE\nFROM ${COOP_BASE_IMAGE}\nUSER root\nRUN echo " + randid.Hex(8) + " > /coop-box-wait\n" +
		"RUN printf 'Atomics.wait(new Int32Array(new SharedArrayBuffer(4)),0,0);\\n' > /opt/hang.js\nENV NODE_OPTIONS=--require=/opt/hang.js\nUSER node\n"
	repo := waitRepo(t, map[string]string{".agent/Dockerfile": hung})
	removeProjectImages(t, repo)
	waitRun(t, repo, liveCoop(t), "build", "--egress", "filtered")
	editor := startWaitEditor(t, repo)
	connecting := time.Now()
	session := editor.connect()
	if took := time.Since(connecting); took < time.Minute || took > 3*time.Minute {
		t.Fatalf("the editor was answered %s after connecting, want about a minute:\n%s", took, editor.log())
	}
	editor.hear("did not answer", time.Minute)
	if !strings.Contains(editor.log(), "so the proxy stopped it") {
		t.Fatalf("the trace does not say the box was stopped:\n%s", editor.log())
	}
	editor.prompt(session)
	editor.waitLog("holding editor prompt", time.Minute)
	if reason := editor.cancel(session); reason != "cancelled" {
		t.Fatalf("cancelling the held prompt ended it with %q", reason)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte(waitDockerfile()), 0o644); err != nil {
		t.Fatal(err)
	}
	waitRun(t, repo, liveCoop(t), "build", "--egress", "filtered")
	// The notice goes out with the next session update, and a new thread is one. A thread opened while a
	// box is being tried is refused and can ask again, as an editor's person can.
	heard := func() bool {
		return slices.ContainsFunc(editor.said, func(s string) bool { return strings.Contains(s, "is ready") })
	}
	for id, until := 20.0, time.Now().Add(5*time.Minute); !heard(); id++ {
		if time.Now().After(until) {
			t.Fatalf("the session never said its box is ready; it said %q:\n%s", editor.said, editor.log())
		}
		editor.send(map[string]any{"id": id, "method": "session/new", "params": map[string]any{"cwd": repo, "mcpServers": []any{}}})
		editor.answer(id, 3*time.Minute)
		for wait := time.Now().Add(5 * time.Second); !heard(); {
			if _, ok := editor.take(wait); !ok {
				break
			}
		}
	}
}

// A project file that does not load: the editor connects, the thread says what is wrong and where, a prompt
// waits, and the fixed file lets it move with nothing else to do. The session then publishes the port the
// file names, which it could not read when it connected.
func TestEditorBoxWaitHoldsAPromptUntilTheProjectFileIsFixed(t *testing.T) {
	requireLiveBoxWait(t)
	repo := waitRepo(t, map[string]string{".agent/project.yaml": "box: [broken\n"})
	editor := startWaitEditor(t, repo)
	session := editor.connect()
	editor.hear("has a problem", time.Minute)
	editor.hear("line 1", time.Minute)
	editor.prompt(session)
	editor.waitLog("holding editor prompt", time.Minute)
	if _, answered := editor.answers[10]; answered {
		t.Fatal("the held prompt was answered while the file did not load")
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("serve:\n  ports: [4173]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	editor.reachedTheBox(session)
	// The editor only holds a stable port while the box serves it. The
	// recovery notice requires an actual collision followed by a release.
	address := fmt.Sprintf("127.0.0.1:%d", project.HostPort(repo, 4173))
	occupied, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	rt := editorRuntime(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	marker := randid.Hex(16)
	const serve = `node -e 'require("node:http").createServer((req,res)=>res.end(process.argv[1])).listen(4173,"0.0.0.0");setTimeout(()=>process.exit(),120000)' "$1" </dev/null >/dev/null 2>&1 &`
	// A parked box may also mount the checkout. Only the live one has
	// the editor's watcher and can answer through its stable port.
	for _, name := range editorProjectBoxes(t, ctx, rt, repo) {
		cmd := rt.ExecCommand(ctx, name, "sh", "-c", serve, "serve", marker)
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	editor.waitLog("serve watch: Port 4173 is up", time.Minute)
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{DisableKeepAlives: true}
	// The router retries a taken port periodically.
	res, err := transport.RoundTrip(req)
	for until := time.Now().Add(time.Minute); err != nil && time.Now().Before(until); {
		time.Sleep(200 * time.Millisecond)
		res, err = transport.RoundTrip(req)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 128))
	if err != nil || res.StatusCode != 200 || string(data) != marker {
		t.Fatal("the stable port did not reach the repaired project")
	}
	// The control queues notices until the next session update. The
	// original prompt has already been cancelled.
	editor.send(map[string]any{"id": 11, "method": "session/prompt", "params": map[string]any{"sessionId": session,
		"prompt": []any{map[string]any{"type": "text", "text": "Reply with the single word ok."}}}})
	editor.hear("Port 4173 now reaches this box", time.Minute)
}

func editorProjectBoxes(t *testing.T, ctx context.Context, rt runtime.Runtime, repo string) []string {
	t.Helper()
	labels := map[string]string{LabelKey: LabelBox}
	var ids []string
	if rt.AppleReady() {
		binds, err := rt.BindMountsByLabels(ctx, labels, false, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, bind := range binds {
			if bind.Source == repo && !slices.Contains(ids, bind.Container) {
				ids = append(ids, bind.Container)
			}
		}
	} else {
		boxes, err := rt.LabelledContainerBinds(ctx, labels)
		if err != nil {
			t.Fatal(err)
		}
		running, err := rt.RunningContainerIDsByLabel(ctx, LabelKey, LabelBox)
		if err != nil {
			t.Fatal(err)
		}
		for _, box := range boxes {
			if slices.Contains(box.Binds, repo) && slices.ContainsFunc(running, func(id string) bool {
				return strings.HasPrefix(box.ID, id)
			}) {
				ids = append(ids, box.ID)
			}
		}
	}
	if len(ids) == 0 {
		t.Fatal("no editor box mounts the repaired project")
	}
	return ids
}

func (e *waitEditor) readMessages(stdout io.Reader) {
	defer close(e.lines)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	for scanner.Scan() {
		var message map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			e.t.Errorf("invalid editor frame: %v", err)
			continue
		}
		e.lines <- message
	}
	if err := scanner.Err(); err != nil {
		e.t.Errorf("read editor stream: %v", err)
	}
}

func (e *waitEditor) stopReason(id float64, within time.Duration) string {
	answer := e.answer(id, within)
	result, _ := answer["result"].(map[string]any)
	reason, _ := result["stopReason"].(string)
	return reason
}

// Send synthetic ACP requests over a dedicated test adapter's own pipes.
// A process name does not identify which stream reaches the editor. In
// particular, a successful write in a filtered box proved no delivery.
func checkEditorProtocol(t *testing.T, repo, mode string) {
	t.Helper()
	const adapter = `import json, os, sys
assert os.environ['COOP_BOX']=='1'
def read(): return json.loads(sys.stdin.readline())
def send(**msg): print(json.dumps(dict(jsonrpc='2.0',**msg)),flush=True)
init=read()
assert init['method']=='initialize'
caps=init['params'].get('clientCapabilities',{})
assert not caps.get('terminal') and not any(caps.get('fs',{}).values())
send(id=init['id'],result={'protocolVersion':1})
session=read()
assert session['method']=='session/new'
send(id=session['id'],result={'sessionId':'fixture'})
turn=read()
assert turn['method']=='session/prompt'
for method in ('terminal/create','fs/write_text_file','fs/read_text_file'):
 send(id=method,method=method,params={'sessionId':'fixture'})
 reply=read()
 assert reply['id']==method and reply['error']['code']==-32601
send(method='session/update',params={'sessionId':'fixture','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':sys.argv[1]}}})
send(id=turn['id'],result={'stopReason':'end_turn'})
for line in sys.stdin: pass`
	marker := "refusals-confirmed-" + randid.Hex(8)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, liveCoop(t), "run", "--egress", mode, "--", "python3", "-u", "-c", adapter, marker)
	cmd.Dir, cmd.Env = repo, liveCoopEnv()
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	client, writer := io.Pipe()
	reader, dest := io.Pipe()
	defer reader.Close()
	defer client.Close()
	proxy := make(chan error, 1)
	go func() {
		started := false
		factory := func(context.Context) (*acpproxy.Child, error) {
			if started {
				return nil, fmt.Errorf("unexpected adapter restart")
			}
			started = true
			return &acpproxy.Child{Provider: "claude", In: in, Out: out, Stop: func() { _ = in.Close() }}, nil
		}
		proxy <- acpproxy.RunWith(ctx, client, dest, factory, nil, acpproxy.RunOpts{NoEditorHostAccess: true, RestrictedNetwork: mode == "filtered"})
		dest.Close()
	}()
	e := &waitEditor{t: t, repo: repo, stdin: writer, lines: make(chan map[string]any, 16), answers: map[float64]map[string]any{}}
	go e.readMessages(reader)
	defer func() {
		writer.Close()
		defer func() {
			for range e.lines {
			}
		}()
		select {
		case err := <-proxy:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			reader.Close()
			client.Close()
			dest.Close()
			t.Error(ctx.Err())
		}
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	session := e.connectOffering(true)
	e.prompt(session)
	e.hear(marker, time.Minute)
	if e.stopReason(10, time.Minute) != "end_turn" || len(e.asked) != 0 {
		t.Fatalf("editor received unexpected requests: %v", e.asked)
	}
	t.Log("test adapter confirmed all three refusal replies and delivered the marker")
}

func TestRestrictedNetworkEditorProtocol(t *testing.T) {
	if os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		t.Skip("requires a qualified host")
	}
	rt := editorRuntime(t)
	t.Setenv("COOP_RUNTIME", rt.Name)
	for _, mode := range []string{"filtered", "open"} {
		t.Run(mode, func(t *testing.T) {
			repo := waitRepo(t, map[string]string{"README.md": "# Editor fixture\n"})
			// A fresh Docker host has neither image. Keep the cold builds outside
			// the editor deadline. Open runs use a different image from filtered runs.
			if rt.IsDocker() {
				switch mode {
				case "filtered":
					waitRun(t, repo, liveCoop(t), "net", "setup")
				case "open":
					cfg := &config.Config{BaseImage: ManagedBaseRepository}
					ResolveBaseImage(cfg)
					if rt.ImageIDContext(t.Context(), cfg.BaseImage) == "" {
						waitRun(t, repo, liveCoop(t), "build", "--egress", "open")
					}
				}
			}
			checkEditorProtocol(t, repo, mode)
		})
	}
}

// Also run the installed provider through coop acp with the same editor
// capabilities. A real turn proves delivery in both modes, including
// the filtered session's ability to edit files without the editor's help.
func TestRestrictedNetworkBoxCannotReachTheHostThroughTheEditor(t *testing.T) {
	requireLiveBoxWait(t)
	for _, mode := range []string{"filtered", "open"} {
		t.Run(mode, func(t *testing.T) {
			repo := waitRepo(t, map[string]string{"README.md": "# A small project\n"})
			editor := startEditor(t, repo, "claude:haiku", "--egress", mode)
			session := editor.connectOffering(true)
			marker := "confirmed-" + randid.Hex(6)
			prompt := "Reply with exactly " + marker + " and nothing else."
			if mode == "filtered" {
				prompt = "Create notes.txt in this project containing the single word done. Then " + prompt
			}
			editor.send(map[string]any{"id": 10, "method": "session/prompt", "params": map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": prompt}}}})
			if editor.stopReason(10, 4*time.Minute) != "end_turn" || !strings.Contains(strings.Join(editor.said, ""), marker) {
				t.Fatal("the provider did not finish and deliver its marker")
			}
			trace := editor.log()
			if !strings.Contains(trace, "box→editor") {
				t.Fatal("missing ACP trace for provider turn")
			}
			if len(editor.asked) != 0 || regexp.MustCompile(`refused "(fs|terminal)/`).MatchString(trace) {
				t.Fatalf("unexpected editor host request: %v", editor.asked)
			}
			if mode == "filtered" {
				body, err := os.ReadFile(filepath.Join(repo, "notes.txt"))
				if err != nil || strings.TrimSpace(string(body)) != "done" {
					t.Fatalf("filtered project edit: %q %v", body, err)
				}
			}
			t.Log("provider completed its turn without asking for host access")
		})
	}
}
