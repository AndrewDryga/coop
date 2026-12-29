package box

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/secretname"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/sys/unix"
)

const serviceSourceVolume = "private_" + serviceWorkspaceVolume
const ServiceRelayCommand = "__service-files"

type serviceRelay struct {
	Project, Repo, Endpoint, Daemon, Runtime string
	Identity, Definition, Policy             string
	Sources                                  serviceSources
	Private                                  []string
}

func (r serviceRelay) key() string {
	data, _ := json.Marshal(r)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func (r serviceRelay) volume() string {
	return r.Project + "-" + r.key()[:32] + "_" + legacyWorkspaceVolume
}
func privateSourceVolume(project, name string) bool {
	key, ok := strings.CutPrefix(name, project+"-")
	key, end := strings.CutSuffix(key, "_"+legacyWorkspaceVolume)
	return ok && end && len(key) == 32 && lowerHex(key)
}

type serviceView struct {
	serviceRelay
	shares       checkShares
	dir          string
	launch       *os.File
	legacyVolume bool
	// opened are the project folders that services get themselves. No copy has
	// them (shadowPlans.opened).
	opened map[string][]string
}

func (v *serviceView) close() {
	if v != nil && v.launch != nil {
		v.launch.Close()
	}
}
func (v *serviceView) workspace() string { return filepath.Join(v.dir, "tree") }

// The launch lock spans planning, creation and start. A second up joins
// the running watcher. A stopped watcher cannot retire during this span.
func prepareServiceView(ctx context.Context, rt runtime.Runtime, repo, file, owner string, data []byte, selected []string) (_ *serviceView, err error) {
	scope, _ := ctx.Value(isolatedServiceParentKey{}).(gateMountScope)
	if (!rt.IsDocker() && !rt.AppleReady()) || scope.disposable || ctx.Value(gateServiceKey{}) != nil {
		return nil, nil
	}
	sources, err := writableServiceSources(repo, file, data, selected)
	if err != nil {
		return nil, err
	}
	opened, err := shadowPlansFrom(ctx).opened(repo, file, data)
	if err != nil {
		return nil, err
	}
	sources = sources.without(opened)
	if sources.empty() {
		if len(sources.Sockets) > 0 {
			return &serviceView{serviceRelay: serviceRelay{Sources: sources}}, nil
		}
		return nil, nil
	}
	project := ComposeProjectFor(repo, owner)
	_, host, err := workspaceRoots(repo)
	if err != nil {
		return nil, err
	}
	checkout, err := identifyServiceCheckout(host)
	if err != nil {
		return nil, err
	}
	private, err := serviceExclusions(host)
	if err != nil {
		return nil, err
	}
	snap, err := captureSourceSnapshot(ctx, host, ignoredProfile(host))
	if err != nil {
		return nil, err
	}
	rules, err := sourceRules(snap, private)
	if err != nil {
		return nil, err
	}
	endpoint, daemon := rt.ComposeBinding()
	if rt.IsDocker() && endpoint == "" || daemon == "" {
		return nil, errors.New("missing service runtime binding")
	}
	bin, err := exec.LookPath(rt.Name)
	if err != nil || !filepath.IsAbs(bin) {
		return nil, errors.Join(err, errors.New("missing service runtime executable"))
	}
	r := serviceRelay{Project: project, Repo: host, Endpoint: endpoint, Daemon: daemon, Runtime: bin, Sources: sources, Private: private,
		Identity: checkout.definition(data, selected), Definition: file, Policy: sourceAuthority(snap, rules)}
	root, err := forkspace.OpenStateRoot(host, filepath.Join("service-views", r.key()), true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return nil, err
	}
	if inside, _, err := authorityContains(host, dir); err != nil || inside {
		return nil, errors.Join(err, errors.New("service files must be outside the project"))
	}
	lock, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	v := &serviceView{serviceRelay: r, dir: dir, launch: lock, opened: opened}
	v.shares = checkShares{source: host, dir: v.workspace(), paths: snap.shared}
	defer func() {
		if err != nil {
			v.close()
		}
	}()
	if err := flockWait(ctx, lock, unix.LOCK_SH); err != nil {
		return nil, err
	}
	if rt.IsDocker() {
		docker, err := runtime.InspectDocker(ctx, rt)
		if err != nil {
			return nil, err
		}
		defer docker.Close()
		v.legacyVolume, err = docker.VerifyServiceSource(ctx, v.volume(), v.workspace())
		if err != nil {
			return nil, err
		}
	}
	if err := v.start(ctx, root, snap); err != nil {
		return nil, fmt.Errorf("prepare private service sources: %w", err)
	}
	if _, e := root.Stat("unsynced"); e == nil {
		ui.Warn("Service file changes need review. The private files are in %s. Treat them as untrusted.", ui.SafeInline(v.workspace()))
	}
	if err := checkout.check(host); err != nil {
		return nil, err
	}
	return v, nil
}

// Populate only empty stand-ins for ordinary secret filenames.
// Kernel admission can then guard these names across service restart
// and helper loss without ever copying a secret into the shared tree.
func serviceSecretDecoys(snap *filesystemSnapshot, work *os.File) error {
	for rel := range snap.secretPaths() {
		if !snap.objects[rel].mode.IsRegular() || !secretname.Hidden(filepath.Base(rel)) {
			continue
		}
		dir, leaf, err := openParentAt(work, rel, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		fd, err := unix.Openat(int(dir.Fd()), leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_EXCL|unix.O_CLOEXEC, 0600)
		dir.Close()
		if err != nil {
			return err
		}
		if err := unix.Close(fd); err != nil {
			return err
		}
	}
	return nil
}

// A running watcher can still be finishing the last consumer's saves.
// Wait for a scan begun after this request before reusing its mounts.
// The launch lock serializes requesters. Acknowledge only the nonce
// seen before the scan, even when an earlier requester was canceled.
func refreshServiceFiles(ctx context.Context, root *os.Root, lease *os.File) error {
	const request = "state/refresh"
	if err := root.Remove(request); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	id := randid.Hex(16)
	if err := root.WriteFile(request, []byte(id), 0600); err != nil {
		return err
	}
	defer root.Remove(request)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := root.Stat("state/running"); err != nil || !errors.Is(unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK) {
			return errors.New("the previous service file transfer stopped. Retry the start to resume")
		}
		if ack, err := root.ReadFile("state/scanned"); err == nil && string(ack) == id {
			return nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (v *serviceView) start(ctx context.Context, root *os.Root, snap *filesystemSnapshot) error {
	if err := root.Mkdir("writer", 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	setup, err := root.OpenFile("launch", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer setup.Close()
	if err := flockWait(ctx, setup, unix.LOCK_EX); err != nil {
		return err
	}
	lease, err := root.Open("writer")
	if err != nil {
		return err
	}
	defer lease.Close()
	if err := unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return refreshServiceFiles(ctx, root, lease)
	} else if err != nil {
		return err
	}
	if err := root.Remove("state/running"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = root.Stat("state/initialized")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil {
		// Never adopt a half-copied tree after a crash.
		for _, leaf := range []string{"tree", "state"} {
			if _, e := root.Stat(leaf); e == nil {
				if e := root.Rename(leaf, fmt.Sprintf("interrupted-%d-%s", time.Now().UnixNano(), leaf)); e != nil {
					return e
				}
			} else if !errors.Is(e, os.ErrNotExist) {
				return e
			}
		}
		edits, err := v.Sources.open(ctx, v.Repo, v.dir, v.Private, false)
		if err != nil {
			return err
		}
		err = serviceSecretDecoys(snap, edits.roots[1])
		if err == nil {
			err = serviceDirectoryModes(edits.roots[0], edits.roots[1], snap)
		}
		edits.close()
		if err != nil {
			return err
		}
		if edits.Policy != v.Policy {
			return ErrHostFilesChanged
		}
		if err := root.WriteFile("state/initialized", nil, 0600); err != nil {
			return err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	cmd := exec.Command(exe, ServiceRelayCommand)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{lease, write}
	data, err := json.Marshal(v.serviceRelay)
	if err != nil {
		write.Close()
		return err
	}
	cmd.Stdin = strings.NewReader(string(data))
	err = cmd.Start()
	write.Close()
	if err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	if err := read.SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		return err
	}
	answer, err := io.ReadAll(io.LimitReader(read, 4096))
	if err != nil {
		return err
	}
	if string(answer) != "ready" {
		return fmt.Errorf("service file synchronization did not start: %s", answer)
	}
	return nil
}

// An existing VM, even a stopped one, can restart on its original share.
// Only follow the runtime and checkout the launching host pinned.
func (r serviceRelay) observe(ctx context.Context, tree string) (func(context.Context) (bool, error), func(), error) {
	rt := runtime.Runtime{Name: r.Runtime}
	if rt.IsDocker() {
		d, err := runtime.BindDocker(ctx, rt, r.Endpoint, r.Daemon)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context) (bool, error) {
			return d.ServiceSourceInUse(ctx, r.Project, r.volume())
		}, func() { d.Close() }, nil
	}
	if !rt.IsApple() {
		return nil, nil, errors.New("unknown service runtime")
	}
	rt, err := runtime.DetectContext(ctx, r.Runtime)
	if err != nil {
		return nil, nil, err
	}
	bound, err := rt.FreezeCompose(ctx)
	endpoint, daemon := bound.ComposeBinding()
	if err != nil || !bound.AppleReady() || daemon == "" || daemon != r.Daemon || endpoint != r.Endpoint {
		return nil, nil, errors.Join(err, errors.New("the Apple service runtime changed"))
	}
	return func(ctx context.Context) (bool, error) {
		rows, err := bound.AppleResources(ctx, "container", true, map[string]string{composeProjectLabel: r.Project})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			for _, m := range row.Configuration.Mounts {
				if _, share := m.Type["virtiofs"]; share && m.Destination == runtime.AppleServiceSource && m.Source == tree {
					return true, nil
				}
			}
		}
		return false, nil
	}, func() {}, nil
}

// RunServiceRelay serves one frozen development stack. It has no network
// listener and no authority to create containers or publish Git changes.
func RunServiceRelay() (result error) {
	lease, ready := os.NewFile(3, "writer"), os.NewFile(4, "ready")
	if lease == nil || ready == nil {
		return errors.New("missing service lease")
	}
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	var launch *os.File
	defer func() {
		lease.Close()
		if launch != nil {
			launch.Close()
		}
	}()
	defer func() {
		if result != nil {
			_, _ = ready.WriteString(result.Error())
		}
		ready.Close()
	}()
	var r serviceRelay
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 8<<20)).Decode(&r); err != nil {
		return err
	}
	root, err := forkspace.OpenStateRoot(r.Repo, filepath.Join("service-views", r.key()), false)
	if err != nil {
		return err
	}
	defer root.Close()
	other, err := root.Open("writer")
	if err != nil {
		return err
	}
	defer other.Close()
	if !ownsEditorLease(other, lease, unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB)) {
		return ErrHostFilesChanged
	}
	dir, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return err
	}
	launch, err = safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	inUse, release, err := r.observe(ctx, filepath.Join(dir, "tree"))
	if err != nil {
		return err
	}
	defer release()
	edits, err := r.Sources.open(ctx, r.Repo, dir, r.Private, true)
	if err != nil {
		return err
	}
	defer edits.close()
	if edits.Policy != r.Policy {
		return ErrHostFilesChanged
	}
	ended := make(chan struct{})
	stop, err := edits.watchUntil(ctx, ended)
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, stop())
		if result != nil || len(edits.conflicts) != 0 || len(edits.pending) != 0 {
			if f, e := root.OpenFile("unsynced", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); e == nil {
				f.Close()
			}
		} else {
			_ = root.Remove("unsynced")
		}
	}()
	if err := root.WriteFile("state/running", nil, 0600); err != nil {
		return err
	}
	defer root.Remove("state/running")
	if _, err := ready.WriteString("ready"); err != nil {
		return err
	}
	ready.Close()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ended:
			return errors.New("service file synchronization stopped")
		case <-ticker.C:
		}
		if !gateDirectoryMatches(dir, launch) {
			return ErrHostFilesChanged
		}
		if err := unix.Flock(int(launch.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
			continue
		} else if err != nil {
			return err
		}
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		busy, err := inUse(check)
		cancel()
		if err != nil {
			failures++
			if failures >= 3 {
				return err
			}
		} else if !busy {
			return nil
		} else {
			failures = 0
		}
		if err := unix.Flock(int(launch.Fd()), unix.LOCK_UN); err != nil {
			return err
		}
	}
}
