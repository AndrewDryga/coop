package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskchannel"
)

// TaskToolServer serves one MCP session per client connection on the task channel. It is
// internal/taskmcp's Server, built by the caller that owns the queue — box only carries it.
type TaskToolServer interface {
	Serve(ctx context.Context, rw io.ReadWriter) error
}

func canPrepareTaskChannel(spec RunSpec, clientImage string) bool {
	return spec.ActivityKind == forkspace.ExecutionACP && spec.TaskTools != nil && !spec.HandshakeOnly &&
		!spec.ssh.active() && clientImage != "" && spec.Image == clientImage
}

// A socket can be ready before the host has finished admitting this box.
// Reject any premature connection rather than queuing a request for later.
type preparingTasks struct {
	server   TaskToolServer
	admitted atomic.Bool
}

func (s *preparingTasks) Serve(ctx context.Context, rw io.ReadWriter) error {
	if !s.admitted.Load() {
		return errors.New("task channel is still starting")
	}
	return s.server.Serve(ctx, rw)
}

// The socket may have disappeared while another helper was starting. Leave
// the serving result for close, which also owns the final helper diagnostics.
func (s *preparingTasks) admit(c *helperChannel) error {
	select {
	case <-c.helper.Exited():
		return errors.New("task channel: helper exited during box setup")
	case err := <-c.serving:
		c.serving <- err
		return errors.Join(errors.New("task channel: socket closed during box setup"), err)
	default:
		s.admitted.Store(true)
		return nil
	}
}

// LabelTaskChannel is the LabelKey value on the task channel's helper container and volume, so
// neither is ever mistaken for an agent box by the sweeps that reap coop=box.
const LabelTaskChannel = "task-channel"

// taskChannelReadyTimeout bounds a channel helper's start: a cold image start takes seconds, never
// a minute — past that the runtime is wedged and the iteration must not launch a box that was
// promised a socket it cannot reach.
const taskChannelReadyTimeout = 60 * time.Second

// The task channel is the run-private channel a box reaches its task queue through.
//
// A unix socket created on the host is useless to the box: a bind-mounted socket crosses the
// VM boundary as an inode, not an endpoint (connect() is refused on OrbStack; see the KB card
// in-box-task-channel). So the listener runs where the box's kernel is — a helper container from
// the box's own image, --network none, root only inside its own namespace, holding nothing but a
// run-private named volume and the read-only multiplexer script. The box mounts that volume
// read-only and its MCP clients connect with `socat STDIO UNIX-CONNECT:`. The helper's stdio is
// coop's end: taskmcp multiplexes every client connection over it, and coop serves each one.
// The helper lives in its own pid namespace, so coop-entry's descendant drain never sees it.
// The SSH agent channel (ssh_channel.go) has the same shape.

// helperChannel is a helper container serving a socket on a run-private volume, with coop's end on
// the helper's stdio.
type helperChannel struct {
	what     string // "task channel", for errors
	rt       runtime.Runtime
	volume   string
	helper   *runtime.Helper
	stderr   *tailBuffer
	cancel   context.CancelFunc
	serving  chan error
	once     sync.Once
	closeErr error
}

// taskToolsInstructionNote joins the box briefing whenever the box serves task tools, so its agent
// finds them before it moves a task folder by hand or asks a person to run coop on the host.
const taskToolsInstructionNote = "\n# Tasks (coop task tools)\n" +
	"This box serves coop's task tools (the coop-tasks MCP server). Change the state of this\n" +
	"project's tasks only through them: the coop CLI is not installed here, and task folders are\n" +
	"never moved by hand.\n"

// NewTaskChannelVolume names a run-private channel volume; the same nonce names the helper container.
func NewTaskChannelVolume() string { return taskChannelVolumePrefix + randid.Hex(8) }

const taskChannelVolumePrefix = "coop-tasks-"

// ValidTaskChannelVolume reports whether name is one NewTaskChannelVolume could have made, so a name
// handed in from outside the run can only ever select coop's own channel volume.
func ValidTaskChannelVolume(name string) bool {
	nonce, ok := strings.CutPrefix(name, taskChannelVolumePrefix)
	return ok && len(nonce) == 16 && strings.Trim(nonce, "0123456789abcdef") == ""
}

// A helper volume is private to one launch. A gate-only helper carries no
// task authority, but another workload still must not take its place in line.
func checkTaskChannelVolumes(plan authorityMountPlan, own map[string]bool) error {
	for _, name := range plan.writableVolumes {
		if strings.HasPrefix(name, taskChannelVolumePrefix) {
			return fmt.Errorf("task channel volume %q must be mounted read-only", name)
		}
	}
	for _, name := range plan.readonlyVolumes {
		if strings.HasPrefix(name, taskChannelVolumePrefix) && (!own[name] || !ValidTaskChannelVolume(name)) {
			return fmt.Errorf("a box cannot mount %s: it is another run's task channel", name)
		}
	}
	return nil
}

// taskChannelMount is the box-side bind: the channel volume, read-only, at the socket's directory.
func taskChannelMount(volume string) string {
	return volume + ":" + taskchannel.BoxSocketDir + ":ro"
}

// ReapOrphanChannels removes the task, SSH and inference channel volumes of workspace whose
// supervising host process is provably gone, judged as ReapOrphanBoxes judges a box
// (supervisorProvablyDead). A run closes its own channels on the way out; one whose coop was killed
// first — a replaced editor child, a closed terminal, a SIGKILL — leaves the volumes behind, while
// their helpers exit with their client. A volume something still mounts is refused by the runtime
// and left for a later sweep, and a volume with no owner label (its coop could not name itself, or
// came before the label) is never touched.
func ReapOrphanChannels(ctx context.Context, rt runtime.Runtime, workspace string) (int, error) {
	host, _ := thisHost()
	scope := workspaceScope(workspace)
	removed := 0
	// One listing covers both channel kinds: every loop and fork start runs this sweep.
	volumes, err := rt.VolumeLabels(ctx, LabelKey, "", LabelKey, LabelHost)
	if err != nil {
		return removed, err
	}
	for _, volume := range volumes {
		if kind := volume.Labels[LabelKey]; kind != LabelTaskChannel && kind != LabelSSHChannel && kind != LabelInferenceChannel {
			continue
		}
		ref, ok := parseSupervisorLabel(volume.Labels[LabelHost])
		if !ok || ref.scope != scope || !supervisorProvablyDead(ref, host) {
			continue
		}
		// A refusal is a volume still mounted, or one another sweep just took: either way it
		// is not this sweep's to report, and the next one judges it again.
		if rt.RemoveVolume(ctx, volume.Name) == nil {
			removed++
		}
	}
	return removed, nil
}

// startTaskChannel creates the volume, launches the helper on it, and serves task tools over the
// helper's stdio until close. It returns once the helper reports its socket bound, so the box
// launched next finds the socket already listening. serves is the execution ID of the box the helper
// serves, as its LabelServes value; "" for a box with no execution record. owner is the volume's LabelHost value, the host
// process whose death makes it an orphan (ReapOrphanChannels); "" leaves it unlabeled, and so
// never swept, as a box with no provable supervisor is.
func startTaskChannel(ctx context.Context, rt runtime.Runtime, image, volume, runID, serves, owner string, server TaskToolServer, script string, gate *projectGate) (*helperChannel, error) {
	var tasks, leases taskchannel.SessionHandler
	socket := "-"
	if server != nil {
		socket = taskchannel.BoxSocketPath
		tasks = server.Serve
	}
	if gate != nil {
		leases = gate.serveStream
	}
	if tasks == nil && leases == nil {
		return nil, errors.New("channel needs a task or gate handler")
	}
	args := []string{"run", "--rm", "-i", "--network", "none", "--user", "root",
		"--name", volume, "--label", LabelKey + "=" + LabelTaskChannel}
	if runID != "" {
		// The loop's cancel backstop removes everything carrying its run id.
		args = append(args, "--label", LabelRun+"="+runID)
	}
	if serves != "" {
		args = append(args, "--label", LabelServes+"="+serves)
	}
	if rt.SupportsRunLimits() {
		// Only the socket volume needs persistent writes. A client can send
		// 4 MiB frames, and several clients can share one relay. Bound that
		// work separately from the build and keep frames out of Docker logs.
		args = append(args, "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
			"--memory", "512m", "--pids-limit", "64", "--no-healthcheck", "--log-driver", "none")
	}
	if rt.SupportsRestrictedFilesystem() {
		args = append(args, "--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=16m")
	}
	args = append(args, "-v", volume+":"+taskchannel.BoxSocketDir, "-v", script+":/coop/mux.js:ro",
		"--entrypoint", "node", image, "/coop/mux.js", socket)
	if gate != nil {
		args = append(args, taskchannel.GateSocketPath)
	}
	return startHelperChannel(ctx, rt, "task channel", volume, channelVolumeLabels(LabelTaskChannel, "", owner), args,
		func(ctx context.Context, helper *runtime.Helper, ready func()) error {
			return taskchannel.ServeWithGate(ctx, helper.Stdout, helper.Stdin, ready, tasks, leases)
		})
}

// channelVolumeLabels are a channel volume's create flags: its kind, then its run and its owner
// when known.
func channelVolumeLabels(kind, runID, owner string) []string {
	labels := []string{"--label", LabelKey + "=" + kind}
	if runID != "" {
		labels = append(labels, "--label", LabelRun+"="+runID)
	}
	if owner != "" {
		labels = append(labels, "--label", LabelHost+"="+owner)
	}
	return labels
}

// startHelperChannel creates volume with labels, starts the helper with the runtime arguments run,
// and serves the helper's stdio with serve until close. It returns once serve calls ready, when the
// helper's socket listens.
func startHelperChannel(ctx context.Context, rt runtime.Runtime, what, volume string, labels, run []string, serve func(context.Context, *runtime.Helper, func()) error) (*helperChannel, error) {
	if !rt.SilentContext(ctx, append(append([]string{"volume", "create"}, labels...), volume)...) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s: could not create volume %s", what, volume)
	}
	c := &helperChannel{what: what, rt: rt, volume: volume, stderr: &tailBuffer{max: 8 << 10}, serving: make(chan error, 1)}
	helper, err := rt.StartHelper(c.stderr, run...)
	if err != nil {
		_ = rt.Silent("volume", "rm", volume)
		return nil, fmt.Errorf("%s: start helper: %w", what, err)
	}
	c.helper = helper
	serveCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	ready := make(chan struct{})
	var readyOnce sync.Once
	go func() {
		c.serving <- serve(serveCtx, helper, func() { readyOnce.Do(func() { close(ready) }) })
	}()
	timer := time.NewTimer(taskChannelReadyTimeout)
	defer timer.Stop()
	select {
	case <-ready:
		return c, nil
	case err := <-c.serving:
		c.serving <- err
		// The stream ended, so the helper is exiting — but its stderr is copied by the process
		// wait, which may not have run yet; the detail is worth a moment's patience.
		select {
		case <-helper.Exited():
		case <-time.After(2 * time.Second):
		}
		return nil, errors.Join(fmt.Errorf("%s: helper exited before its socket was ready%s", what, c.stderr.detail()), c.close())
	case <-timer.C:
		return nil, errors.Join(fmt.Errorf("%s: helper did not report ready within %s%s", what, taskChannelReadyTimeout, c.stderr.detail()), c.close())
	case <-ctx.Done():
		return nil, errors.Join(ctx.Err(), c.close())
	}
}

// close stops serving, stops the helper (EOF on its stdin, then the interruptible teardown),
// and removes the volume. Idempotent; the box that mounted the volume must be gone by now or the
// runtime refuses the removal and says so.
func (c *helperChannel) close() error {
	c.once.Do(func() {
		var errs []error
		if c.helper != nil {
			defer c.helper.Stdout.Close() // after the serving join, including its bounded timeout
			errs = append(errs, c.helper.Close())
		}
		if c.cancel != nil {
			c.cancel()
		}
		select {
		case err := <-c.serving:
			if err != nil && !errors.Is(err, context.Canceled) {
				errs = append(errs, err)
			}
		case <-time.After(5 * time.Second):
			errs = append(errs, fmt.Errorf("%s: serving loop did not stop", c.what))
		}
		// The helper is gone, but the runtime may still be tearing down the box that mounted
		// the volume; a short retry covers that ordinary overlap.
		removed := false
		for attempt := 0; attempt < 20 && !removed; attempt++ {
			if removed = c.rt.Silent("volume", "rm", c.volume); !removed {
				time.Sleep(250 * time.Millisecond)
			}
		}
		if !removed {
			errs = append(errs, fmt.Errorf("%s: volume %s was not removed — remove it by hand: %s volume rm %s", c.what, c.volume, c.rt.Name, c.volume))
		}
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

// tailBuffer keeps the last max bytes written to it: enough of a helper's stderr to explain a
// failure, never the whole stream.
type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if t.buf.Len() > t.max {
		excess := t.buf.Len() - t.max
		t.buf.Next(excess)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

// detail is the trimmed tail as an error suffix, or "" when nothing was written.
func (t *tailBuffer) detail() string {
	if t == nil {
		return ""
	}
	if text := strings.TrimSpace(t.String()); text != "" {
		return ": " + text
	}
	return ""
}

// writeTaskChannelScript writes the multiplexer for the helper to run, world-readable: the helper
// reads it as a uid that does not own the host file.
func writeTaskChannelScript(artifacts compositionArtifactOps) (string, error) {
	path, err := artifacts.writeFile(artifacts.parent, taskchannel.MuxScript)
	if err != nil {
		return "", fmt.Errorf("task channel: write helper script: %w", err)
	}
	if err := artifacts.chmod(path, 0o644); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("task channel: make helper script readable: %w", err)
	}
	return path, nil
}
