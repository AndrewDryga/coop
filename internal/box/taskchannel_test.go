package box

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskchannel"
)

func TestPreparingTaskChannelRequiresLocalStockImageAndDefersDispatch(t *testing.T) {
	spec := RunSpec{ActivityKind: forkspace.ExecutionACP, Image: "client", TaskTools: echoServer{}}
	if !canPrepareTaskChannel(spec, "client") || canPrepareTaskChannel(spec, "another") {
		t.Fatal("only a qualified client image may start the task socket early")
	}
	spec.ActivityKind = forkspace.ExecutionLocalLoop
	if !canPrepareTaskChannel(spec, "client") {
		t.Fatal("local loop can prepare the task socket alongside the other helpers")
	}
	spec.ForkName = "worker"
	if canPrepareTaskChannel(spec, "client") {
		t.Fatal("fork loop must retain its normal registration order")
	}
	spec.ForkName = ""
	spec.ActivityKind = forkspace.ExecutionForkACP
	if canPrepareTaskChannel(spec, "client") {
		t.Fatal("fork must retain its normal registration order")
	}
	tools := &preparingTasks{server: spec.TaskTools}
	if err := tools.Serve(t.Context(), nil); err == nil {
		t.Fatal("task connection accepted before admission")
	}
	channel := &helperChannel{helper: &runtime.Helper{}, serving: make(chan error, 1)}
	channel.serving <- io.ErrUnexpectedEOF
	if err := tools.admit(channel); !errors.Is(err, io.ErrUnexpectedEOF) || tools.admitted.Load() {
		t.Fatal("dead socket accepted during setup")
	}
	if len(channel.serving) != 1 || <-channel.serving != io.ErrUnexpectedEOF {
		t.Fatal("lost the serving error before cleanup")
	}
	if err := tools.admit(channel); err != nil {
		t.Fatal(err)
	}
	if err := tools.Serve(t.Context(), new(bytes.Buffer)); err != nil {
		t.Fatalf("admitted task connection: %v", err)
	}
}

// echoServer stands in for taskmcp's server (box cannot import it: tasks imports box): it answers
// each line with {"echo":<line>} until the client hangs up, which is all the channel's lifecycle
// needs to prove; the tools themselves are proven in internal/taskmcp.
type echoServer struct{}

func (echoServer) Serve(ctx context.Context, rw io.ReadWriter) error {
	reader := bufio.NewReader(rw)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			reply, _ := json.Marshal(map[string]any{"echo": strings.TrimSpace(string(line))})
			if _, werr := rw.Write(append(reply, '\n')); werr != nil {
				return werr
			}
		}
		if err != nil {
			return nil
		}
	}
}

func TestTaskChannelVolumeIsDistinctPerRun(t *testing.T) {
	a := NewTaskChannelVolume()
	b := NewTaskChannelVolume()
	if a == b || !strings.HasPrefix(a, "coop-tasks-") || len(a) != len("coop-tasks-")+16 {
		t.Fatalf("volumes = %q %q", a, b)
	}
	if got := taskChannelMount(a); got != a+":/coop/tasks:ro" {
		t.Fatalf("mount = %q", got)
	}
}

// The box mounts the channel's volume read-only at the socket dir only when a run chose one;
// every other run's argument list is byte-identical to before.
func TestAssembleArgsMountsTheTaskChannelReadOnly(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), Egress: "open"}
	mounts := []Mount{{Kind: Bind, Source: "/repo", Target: "/workspace"}}
	t.Setenv("TZ", "America/Merida")
	plain := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/repo"}, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	withChannel := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/repo", taskVolume: "coop-tasks-0123"}, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if slices.Contains(plain, "coop-tasks-0123:/coop/tasks:ro") {
		t.Fatalf("a run without a channel mounted one: %v", plain)
	}
	at := slices.Index(withChannel, "coop-tasks-0123:/coop/tasks:ro")
	if at < 1 || withChannel[at-1] != "-v" {
		t.Fatalf("channel mount missing or malformed: %v", withChannel)
	}
	// Only the mount differs; nothing else about the box changed.
	without := slices.Delete(slices.Clone(withChannel), at-1, at+1)
	if !slices.Equal(without, plain) {
		t.Fatalf("channel changed more than its mount:\n got %v\nwant %v", without, plain)
	}
	// Under --network none too: the channel needs no network.
	offline := assembleArgs(&config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), Egress: "none"}, true, RunSpec{Image: "i", Repo: "/repo", taskVolume: "coop-tasks-0123"}, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if !slices.Contains(offline, "coop-tasks-0123:/coop/tasks:ro") || !slices.Contains(offline, "none") {
		t.Fatalf("offline args = %v", offline)
	}
}

func TestTaskChannelArgsUseOnlyTheSocketVolume(t *testing.T) {
	for _, test := range []struct {
		socket string
		gate   bool
		want   []string
	}{
		{taskchannel.BoxSocketPath, false, []string{"/coop/tasks/mcp.sock"}},
		{"-", true, []string{"-", taskchannel.GateSocketPath}},
		{taskchannel.BoxSocketPath, true, []string{"/coop/tasks/mcp.sock", taskchannel.GateSocketPath}},
	} {
		args := taskChannelArgs(runtime.Runtime{Name: "docker"}, "image", "volume", "", "", test.socket, test.gate)
		want := []string{"-v", "volume:/coop/tasks", "--entrypoint", "node", "image", "--input-type=commonjs", "-e", taskchannel.MuxScript, "--", "mux.js"}
		idx := slices.Index(args, "-v")
		if idx < 0 || slices.Contains(args, "--mount") || !slices.Equal(args[idx:], append(want, test.want...)) {
			t.Fatalf("unexpected helper command for sockets %q", test.want)
		}
	}
}

// fakeChannelRuntime is a container runtime for the channel's lifecycle: `volume create`/`volume rm` are
// recorded, and `run` executes the real multiplexer script on the host's node with the socket
// redirected to a host path — so the test proves the channel exactly as the box would use it,
// minus the container boundary the live test covers.
func fakeChannelRuntime(t *testing.T, sock string) (runtime.Runtime, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "docker")
	body := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + log + "\n" +
		"case \"$1 $2\" in\n" +
		"  'volume create'|'volume rm') exit 0 ;;\n" +
		"  'run '*)\n" +
		"    while [ \"$#\" -gt 0 ] && [ \"$1\" != '--input-type=commonjs' ]; do shift; done\n" +
		"    [ \"$#\" = 6 ] || exit 3\n" +
		"    exec " + node + " \"$1\" \"$2\" \"$3\" \"$4\" \"$5\" " + sock + "\n" +
		"    ;;\n" +
		"esac\n" +
		"echo \"fake runtime: unexpected $*\" >&2; exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: script}, log
}

func TestTaskChannelServesTheBoxAndTearsDownAfterTheRun(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "coop-chan-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "mcp.sock")
	rt, log := fakeChannelRuntime(t, sock)
	volume := NewTaskChannelVolume()
	channel, err := startTaskChannel(context.Background(), rt, "coop-box", volume, "run-1", "exec-1", "", echoServer{}, nil)
	if err != nil {
		t.Fatalf("startTaskChannel: %v", err)
	}
	t.Cleanup(func() { _ = channel.close() })
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "volume create --label coop=task-channel "+volume+"\n") {
		t.Fatalf("volume not created: %s", calls)
	}
	runLine := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "run ") {
			runLine = line
		}
	}
	for _, want := range []string{"--rm -i --network none --user root --name " + volume, "--label coop=task-channel", "--label coop.run=run-1", "--label coop.serves=exec-1",
		"--memory 512m", "--pids-limit 64", "--read-only", "--tmpfs /tmp:rw,noexec,nosuid,nodev,size=16m",
		"--no-healthcheck", "--log-driver none", "-v " + volume + ":/coop/tasks", "--entrypoint node coop-box --input-type=commonjs -e"} {
		if !strings.Contains(runLine, want) {
			t.Fatalf("helper run line lacks %q: %s", want, runLine)
		}
	}
	// The box side: two clients on the socket, each served by its own session, replies routed
	// back to the right one.
	dial := func() (net.Conn, *bufio.Reader) {
		conn, err := net.DialTimeout("unix", sock, 5*time.Second)
		if err != nil {
			t.Fatalf("dial the channel: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn, bufio.NewReader(conn)
	}
	ask := func(conn net.Conn, reader *bufio.Reader, req string) string {
		t.Helper()
		if _, err := io.WriteString(conn, req+"\n"); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err := json.Unmarshal(line, &reply); err != nil {
			t.Fatal(err)
		}
		return reply["echo"].(string)
	}
	c1, r1 := dial()
	c2, r2 := dial()
	if got := ask(c2, r2, `{"id":"peer"}`); got != `{"id":"peer"}` {
		t.Fatalf("peer reply = %s", got)
	}
	if got := ask(c1, r1, `{"id":"lead"}`); got != `{"id":"lead"}` {
		t.Fatalf("lead reply = %s", got)
	}
	c1.Close()
	c2.Close()
	// After the run: the helper is stopped, the socket is gone with it, and the volume removed.
	if err := channel.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := net.DialTimeout("unix", sock, time.Second); err == nil {
		t.Fatal("the channel still accepts after the run ended")
	}
	calls, _ = os.ReadFile(log)
	if !strings.HasSuffix(strings.TrimSpace(string(calls)), "volume rm "+volume) {
		t.Fatalf("volume not removed last: %s", calls)
	}
	if err := channel.close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestTaskChannelFailsClosedWhenTheHelperDies(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-runtime")
	body := "#!/bin/sh\ncase \"$1 $2\" in 'volume create'|'volume rm') exit 0 ;; esac\necho 'no such image' >&2; exit 125\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := startTaskChannel(context.Background(), runtime.Runtime{Name: script}, "img", "coop-tasks-dead", "", "", "", echoServer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "helper exited before its socket was ready") || !strings.Contains(err.Error(), "no such image") {
		t.Fatalf("err = %v", err)
	}
}

func TestTaskChannelClosePreservesServingError(t *testing.T) {
	sentinel := errors.New("unexpected transport read failure")
	channel := &helperChannel{
		rt: runtime.Runtime{Name: "true"}, volume: "synthetic-volume", serving: make(chan error, 1),
	}
	channel.serving <- sentinel
	for range 2 {
		if err := channel.close(); !errors.Is(err, sentinel) {
			t.Fatalf("close = %v, want original transport error", err)
		}
	}
}

func TestTaskChannelVolumeAdmission(t *testing.T) {
	own, other := NewTaskChannelVolume(), NewTaskChannelVolume()
	for _, tc := range []struct {
		arg, value string
		ok         bool
	}{
		{"-v", taskChannelMount(own), true},
		{"-v", own + ":/coop/tasks", false},
		{"-v", taskChannelMount(other), false},
		{"--mount", "type=volume,src=" + other + ",dst=/x,readonly", false},
		{"-v", "mydata:/data", true},
	} {
		plan, err := parseAuthorityMountPlan([]string{tc.arg, tc.value})
		if err != nil {
			t.Fatal(err)
		}
		if err := checkTaskChannelVolumes(plan, map[string]bool{own: true}); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.value, err)
		}
	}
	for _, doc := range []string{
		"services:\n  app:\n    image: x\nvolumes:\n  gate:\n    external: true\n    name: " + own + "\n",
		"services:\n  app:\n    image: x\n    volumes:\n      - " + other + ":/x:ro\n",
	} {
		root := t.TempDir()
		file := filepath.Join(root, "compose.yaml")
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := ValidateComposeFile(file, root, false); err == nil || !strings.Contains(err.Error(), "task channel") {
			t.Fatalf("service channel: %v", err)
		}
	}
}

func TestGateOnlyHelperUnavailable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, check := range []bool{false, true} {
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: ManagedBaseRepository + ":" + strings.Repeat("a", 32), Egress: "none"}
		record := filepath.Join(t.TempDir(), "commands")
		rt := dockerRecorder(t, record)
		// A helper for this fixture exits immediately, before reporting ready.
		spec := RunSpec{Image: cfg.BaseImage, Repo: t.TempDir(), Cmd: []string{"true"}, Cache: true, Batch: true, Quiet: true}
		if check {
			spec.Cmd = []string{GateSlotPath, "true"}
		}
		code, err := Run(cfg, rt, spec)
		if check && (err == nil || !strings.Contains(err.Error(), "helper")) || !check && (err != nil || code != 0) {
			t.Fatalf("explicit check=%t: exit %d, %v", check, code, err)
		}
		calls, err := os.ReadFile(record)
		if err != nil || !bytes.Contains(calls, []byte("/coop/tasks/gate.sock")) {
			t.Fatalf("missing relay: %v", err)
		}
		if bytes.Contains(calls, []byte(":/coop/tasks:ro")) {
			t.Fatal("dead relay was mounted")
		}
	}
}
