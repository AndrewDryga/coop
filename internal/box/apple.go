package box

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskchannel"
	"golang.org/x/sys/unix"
)

// An Apple volume is a disk that only one VM can attach. Bind just the
// selected project's cache so concurrent editor and agent boxes can share it.
// Leave private credential subdirectories on their usual per-run mounts.
func appleCacheRoot(cfg *config.Config, options []string) (string, error) {
	if !filepath.IsAbs(cfg.LocalDir) {
		return "", errors.New("using Apple Container requires a local co:op state directory")
	}
	root := filepath.Join(cfg.LocalDir, "apple-cache")
	for _, dir := range []string{cfg.LocalDir, root} {
		if err := config.EnsurePrivateDir(dir); err != nil {
			return "", err
		}
	}
	plan, err := parseAuthorityMountPlan(options)
	if err != nil {
		return "", err
	}
	// Another box can change a link in its cache after source resolution.
	for _, bind := range plan.binds {
		inside, err := fsidentity.AliasesAncestor(root, filepath.Dir(filepath.Clean(bind.source)))
		if err != nil {
			return "", err
		}
		if inside {
			return "", errors.New("extra mounts cannot use co:op's private Apple caches")
		}
	}
	return root, nil
}

func appleCacheDir(cfg *config.Config, volume string) (string, error) {
	if !filepath.IsAbs(cfg.LocalDir) || filepath.Base(volume) != volume || !strings.HasPrefix(volume, "coop-cache-") {
		return "", errors.New("invalid Apple cache path")
	}
	dir := filepath.Join(cfg.LocalDir, "apple-cache", volume)
	return dir, config.EnsurePrivateDir(dir)
}

// Store isolated caches under the same guarded checkout root as private
// folders so teardown can retire them only after the last VM is gone.
func appleIsolatedCacheDir(cfg *config.Config, volume, owner string) (string, error) {
	if !filepath.IsAbs(cfg.LocalDir) || !filepath.IsAbs(owner) || filepath.Base(volume) != volume || !strings.HasPrefix(volume, "coop-cache-") {
		return "", errors.New("invalid isolated Apple cache path")
	}
	base := filepath.Join(cfg.LocalDir, "apple-cache", applePrivateName(owner))
	if err := config.EnsurePrivateDir(base); err != nil {
		return "", err
	}
	recordAppleOwner(filepath.Dir(base), filepath.Base(base), owner)
	dir := filepath.Join(base, volume)
	return dir, config.EnsurePrivateDir(dir)
}

// appleCacheLabel marks every box that mounts a project's shared cache; its value is the cache.
const appleCacheLabel = "coop.apple.cache"

// appleOwnerFile ends the name of the record beside a folder of the Apple cache, which no box sees, of
// the checkout the folder belongs to: its own name has only a digest of it.
const appleOwnerFile = ".checkout"

// recordAppleOwner writes that record. Best effort: a folder without one stays when its checkout goes.
func recordAppleOwner(root, name, checkout string) {
	_ = config.WriteCacheFile(filepath.Join(root, "."+name+appleOwnerFile), []byte(canonicalWorkspace(checkout)+"\n"))
}

// projectCacheName names the cache the boxes of the project at root share.
func projectCacheName(root string) string {
	return boxAgentIdentity().volume("coop-cache-" + strings.TrimPrefix(ComposeProject(root), "coop-"))
}

// lockedDownloads are the ~/.cache subdirectories whose tools rely on file locks to keep two writers
// apart, with the name a launch shows for each. Docker's boxes share one kernel, so the locks work
// there. Each Apple Container box is its own VM, where another box's lock is not seen: two downloads at
// once could damage Cargo's registry, and Go deletes a module that another box is still unpacking.
// .agent/kb/shared-cache-locks.md has the evidence for each, and for the tools left out.
var lockedDownloads = []struct{ dir, name string }{
	{"bundle", "Bundler"},
	{"cargo", "Cargo"},
	{"go-mod", "Go"},
	{"gradle", "Gradle"},
	{"maven", "Maven"},
	{"nuget", "NuGet"},
	{"pnpm", "pnpm"},
	{"uv", "uv"},
}

// appleDownloadsLabel marks the box that has a cache's shared lockedDownloads; its value is the cache.
const appleDownloadsLabel = "coop.apple.downloads"

// leaseAppleDownloads gives the project's shared lockedDownloads to one Apple Container box at a time.
// The first box to ask has them until release, and any other gets its own, for the reason it leaves in
// ownDownloads. This process holds the lease as a lock on a host file no box sees, so the kernel ends it
// when co:op dies. A killed co:op can leave its VM running, so the box's label counts as the lease too.
// Its own downloads are always safe, so a lease that cannot be judged stops no launch.
func (spec *RunSpec) leaseAppleDownloads(ctx context.Context, rt runtime.Runtime) (release func()) {
	const busy = "another box of this project is running"
	name := filepath.Base(spec.cacheVolume)
	lease, err := filesystemControllerLock(ctx, filepath.Join(filepath.Dir(spec.cacheVolume), "."+name+".downloads"), true, false)
	if err != nil {
		spec.ownDownloads = "the shared ones could not be locked"
		if errors.Is(err, unix.EWOULDBLOCK) {
			spec.ownDownloads = busy
		}
		return func() {}
	}
	// Apple may still list a box briefly after it ends.
	deadline := time.Now().Add(2 * time.Second)
	for {
		boxes, err := rt.RunningContainersLabeled(ctx, []string{appleDownloadsLabel}, appleDownloadsLabel)
		if err != nil {
			spec.ownDownloads = "the running boxes could not be listed"
			break
		}
		if !slices.ContainsFunc(boxes, func(box runtime.ListedContainer) bool { return box.Labels[appleDownloadsLabel] == name }) {
			spec.leasedCache = name
			return func() { lease.Close() }
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			spec.ownDownloads = busy
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	lease.Close()
	return func() {}
}

// appleRunArgs are the labels and options of every box on Apple Container. The downloads label is set
// even when the box has none: an agent can write .agent/Dockerfile, and one its image bakes in must not
// make each box look like the holder.
func appleRunArgs(spec RunSpec, launch string) []string {
	return []string{"--label", appleDownloadsLabel + "=" + spec.leasedCache, "--label", appleLaunchLabel + "=" + launch, "--progress", "none"}
}

// usedDownloads names the lockedDownloads the project's shared cache already holds, which is how a
// launch knows cheaply what the project uses, whatever image it runs. A box writes the cache, so no
// link is followed out of it and nothing but a folder is opened.
func usedDownloads(cache string) []string {
	root, err := os.OpenRoot(cache)
	if err != nil {
		return nil
	}
	defer root.Close()
	var used []string
	for _, download := range lockedDownloads {
		dir, err := root.OpenFile(download.dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		if names, _ := dir.Readdirnames(1); len(names) > 0 {
			used = append(used, download.name)
		}
		dir.Close()
	}
	return used
}

func applePrivateName(checkout string) string {
	return fmt.Sprintf("private-%x", sha256.Sum256([]byte(canonicalWorkspace(checkout))))
}

// Private folders belong to a single checkout, unlike the download cache
// which can be shared with a fork. No guest sees the parent directory.
func applePrivateFolders(local, checkout string, mounts []Mount) error {
	if len(mounts) == 0 {
		return nil
	}
	root := filepath.Join(local, "apple-cache", applePrivateName(checkout))
	if err := config.EnsurePrivateDir(root); err != nil {
		return err
	}
	recordAppleOwner(filepath.Dir(root), filepath.Base(root), checkout)
	for i, m := range mounts {
		if !strings.HasPrefix(m.Source, "coop-private-") || filepath.Base(m.Source) != m.Source {
			return errors.New("invalid Apple private folder")
		}
		dir := filepath.Join(root, m.Source)
		if err := config.EnsurePrivateDir(dir); err != nil {
			return err
		}
		mounts[i].Source = dir
	}
	return nil
}

func removeApplePrivateFolders(local, checkout string) (int, error) {
	if !filepath.IsAbs(local) || !filepath.IsAbs(checkout) {
		return 0, errors.New("missing Apple private folder location")
	}
	cache := filepath.Join(local, "apple-cache")
	dir := filepath.Join(cache, applePrivateName(checkout))
	for _, path := range []string{local, cache, dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if !info.IsDir() {
			return 0, errors.New("invalid Apple private folder directory")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(cache)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	// An isolated fork's Go modules are here too.
	if err := removeReadOnlyTree(root, filepath.Base(dir)); err != nil {
		return 0, err
	}
	_ = root.Remove("." + filepath.Base(dir) + appleOwnerFile)
	return len(entries), nil
}

const appleLaunchLabel = "coop.apple.launch"

func newAppleLaunchID() string { return randid.Hex(16) }

//go:embed apple_gate.js
var appleGateScript string

//go:embed apple_bridge.js
var appleBridgeScript string

// Apple publishes a guest listener to the host. Dial it in reverse: the
// guest selects one of this launch's capabilities for each connection.
// It never selects a host address, a file, an account or a task scope.
type appleBridge struct {
	ctx        context.Context
	cancel     context.CancelFunc
	addr       *net.UnixAddr
	proxy      bool
	tasks      TaskToolServer
	routes     map[byte]func(net.Conn)
	slots      chan struct{}
	proxySlots chan struct{}
	workers    sync.WaitGroup
}

func (b *appleBridge) Addr() net.Addr { return b.addr }
func (b *appleBridge) Close() error   { b.cancel(); return nil }

// Account for streams before net/http reads even the first header. Hijacked
// CONNECT streams remain charged until their actual connection closes.
type appleProxyConn struct {
	net.Conn
	release func()
}

func (c *appleProxyConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

func (b *appleBridge) Accept() (net.Conn, error) {
	for {
		if b.ctx.Err() != nil {
			return nil, net.ErrClosed
		}
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(b.ctx, "unix", b.addr.Name)
		if err == nil {
			stop := context.AfterFunc(b.ctx, func() { _ = conn.Close() })
			var kind [1]byte
			_, err = io.ReadFull(conn, kind[:])
			stop()
			if err == nil && b.ctx.Err() == nil {
				if serve := b.routes[kind[0]]; serve != nil {
					select {
					case b.slots <- struct{}{}:
						b.workers.Go(func() {
							defer func() { <-b.slots }()
							defer conn.Close()
							stop := context.AfterFunc(b.ctx, func() { _ = conn.Close() })
							defer stop()
							serve(conn)
						})
						continue
					default:
					}
				}
				switch kind[0] {
				case 'P':
					if b.proxy {
						select {
						case b.proxySlots <- struct{}{}:
							return &appleProxyConn{conn, sync.OnceFunc(func() { <-b.proxySlots })}, nil
						default:
						}
					}
				case 'T':
					if b.tasks != nil {
						select {
						case b.slots <- struct{}{}:
							b.workers.Go(func() {
								defer func() { <-b.slots }()
								defer conn.Close()
								stop := context.AfterFunc(b.ctx, func() { _ = conn.Close() })
								defer stop()
								_ = b.tasks.Serve(b.ctx, conn)
							})
							continue
						default:
						}
					}
				}
			}
			_ = conn.Close()
		}
		// The API creates the host socket before the guest starts listening.
		select {
		case <-b.ctx.Done():
			return nil, net.ErrClosed
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Use a shell only for startup. The agent keeps stdin, stdout, signal
// handling and exit status. The bridge lives until the VM stops.
const appleStart = `set -eu
ready=$(mktemp -d)/ready
/usr/local/bin/node -e "$1" /tmp/coop-bridge.sock "$2" "$3" "$4" "$ready" </dev/null >&2 &
bridge=$!
shift 4
i=0
while [ ! -f "$ready" ]; do
 kill -0 "$bridge" && [ "$i" -lt 600 ] || { echo "co:op socket bridge did not start" >&2; exit 1; }
 i=$((i+1))
 sleep .05
done
exec "$@"`

func startAppleBridge(ctx context.Context, spec *RunSpec, policy *egress.Snapshot, open *openBroker, parent string) (string, func(), error) {
	dir, err := newOwnedTempDir(appleSocketRoot, appleBridgeDirPrefix)
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	socket := filepath.Join(dir, "run.sock")
	b := &appleBridge{ctx: ctx, cancel: cancel, addr: &net.UnixAddr{Name: socket, Net: "unix"}, tasks: spec.TaskTools, slots: make(chan struct{}, 32), proxySlots: make(chan struct{}, 128)}
	var private, usage, task, port, sshDir string
	b.routes = make(map[byte]func(net.Conn))
	routes := map[string]any{}
	b.useRoutes(routes, spec.appleUses)
	if spec.appleGateCache != "" {
		gate := newProjectGate(spec.appleGateCache)
		routes["G"] = "/tmp/coop-gate.sock"
		b.routes['G'] = func(c net.Conn) { gate.serve(ctx, c) }
	}
	if policy != nil {
		spec.ExtraArgs = append(spec.ExtraArgs, b.direct(dir, spec.appleMeter, "")...)
	}
	if spec.ssh.active() {
		if spec.ssh.server == nil {
			cancel()
			_ = os.RemoveAll(dir)
			return "", nil, errors.New("missing SSH agent proxy")
		}
		sshDir, err = newOwnedTempDir("", appleSSHDirPrefix)
		if err == nil {
			// A folder of its own inside, since the box sees what it holds.
			spec.ssh.appleSocketDir = filepath.Join(sshDir, "mount")
			err = os.Mkdir(spec.ssh.appleSocketDir, 0o700)
		}
		if err != nil {
			cancel()
			_, _ = os.RemoveAll(dir), os.RemoveAll(sshDir)
			return "", nil, err
		}
		path := filepath.Join(dir, "ssh.sock")
		spec.ExtraArgs = append(spec.ExtraArgs, "--publish-socket", path+":/.coop-ssh.sock")
		ssh := &appleBridge{ctx: ctx, cancel: cancel, addr: &net.UnixAddr{Net: "unix", Name: path}, slots: make(chan struct{}, 32), routes: map[byte]func(net.Conn){
			'S': func(c net.Conn) { _ = spec.ssh.server.Serve(ctx, c) },
		}}
		b.workers.Go(func() { _, _ = ssh.Accept(); ssh.workers.Wait() })
		if hosts := spec.ssh.destinations(); len(hosts) > 0 {
			routes["H"] = networkgateway.SSHProxyPort
			b.routes['H'] = func(c net.Conn) { networkgateway.ServeAppleSSH(ctx, c, hosts, spec.appleMeter) }
		}
	}
	channels := networkgateway.AppleChannels{Meter: spec.appleMeter}
	if spec.native != nil {
		if len(spec.native.pins) > 0 {
			channels.Direct = b.listener(routes, 1, 443)
		}
		if spec.native.appleRelay != nil {
			channels.Relay = spec.native.appleRelay.dial
		}
		if spec.native.appleLocal != nil {
			channels.Local = spec.native.appleLocal.dial
		}
	}
	if err := b.mcpListeners(routes, open, spec.appleMeter, parent); err != nil {
		if spec.ssh.active() {
			_ = os.RemoveAll(sshDir)
		}
		cancel()
		b.workers.Wait()
		_ = open.closeUsage()
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	routeJSON, _ := json.Marshal(routes)
	if spec.native != nil {
		private = spec.native.dir
		if spec.native.usage != nil {
			usage = spec.native.usage.dir
		}
	}
	if spec.native != nil || policy != nil {
		b.proxy = true
		_, port, _ = net.SplitHostPort(networkgateway.NativeProxyAddress)
	}
	if b.tasks != nil {
		task = taskchannel.BoxSocketPath
		spec.taskVolume = ""
		spec.ExtraArgs = append(spec.ExtraArgs, "--tmpfs", taskchannel.BoxSocketDir)
	}
	spec.ExtraArgs = append(spec.ExtraArgs, "--publish-socket", socket+":/tmp/coop-bridge.sock")
	if spec.SuperviseDescendants {
		// Run the bridge before coop-entry execs the supervisor. This keeps
		// the socket listener its direct child, like the stock forwarders,
		// while the provider and its descendants stay in their own session.
		spec.Cmd = append([]string{"/usr/local/bin/coop-entry"}, spec.Cmd...)
	}
	spec.Cmd = append([]string{"/bin/sh", "-c", appleStart, "coop-bridge", appleBridgeScript, task, port, string(routeJSON)}, spec.Cmd...)
	ready := make(chan struct{})
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		serveErr = networkgateway.ServeAppleProxy(ctx, b, private, usage, policy, channels, func() { close(ready) })
	}()
	cleanup := func() {
		cancel()
		<-done
		b.workers.Wait()
		_ = open.closeUsage()
		if spec.ssh.active() {
			_ = os.RemoveAll(sshDir)
		}
		_ = os.RemoveAll(dir)
	}
	select {
	case <-ready:
		return dir, cleanup, nil
	case <-done:
		cleanup()
		return "", nil, fmt.Errorf("start Apple Container bridge: %w", errors.Join(serveErr, ctx.Err()))
	}
}

// Bind the private kernel and host proxy to one authenticated snapshot.
func applePolicy(cfg *config.Config, capture *CapturedEgress, spec RunSpec) (*egress.Snapshot, error) {
	if capture == nil || capture.Store == nil || capture.HoldsOnly() && !spec.HandshakeOnly {
		return nil, errors.New("this Apple Container launch needs an admitted policy")
	}
	if cfg.Egress != "open" && cfg.Egress != "filtered" {
		return nil, errors.New("networking is offline, cannot apply a filtered policy")
	}
	project, err := canonicalProjectDir(projectPolicyRepo(spec))
	if err != nil || project != capture.Project && !capturedSessionWorkspace(capture, spec, project) {
		return nil, errors.New("these rules were approved for a different project directory")
	}
	if spec.ControllerJob != (capture.JobDigest != "") {
		return nil, errors.New("controller job and network capture do not match")
	}
	policy, err := capture.Policy()
	if err != nil {
		return nil, err
	}
	if capture.reachesNothing() && asksToReach(cfg, spec, policy) {
		return nil, errReachesSomething
	}
	if err := checkApplePolicy(policy); err != nil {
		return nil, err
	}
	exposed := append([]string{spec.Repo, project}, ConfigExposureRoots(cfg)...)
	for _, companion := range spec.CompanionRepositories {
		exposed = append(exposed, companion.HostPath)
	}
	for _, m := range mountedWritables(cfg, spec) {
		exposed = append(exposed, m.Host)
	}
	if err := capture.Store.CheckExposure(exposed); err != nil {
		return nil, err
	}
	return &policy, nil
}

func checkApplePolicy(p egress.Snapshot) error {
	if p.Mode != egress.Filtered {
		return errors.New("the Apple Container proxy requires a filtered policy")
	}
	if err := p.RequireSupported(); err != nil {
		return err
	}
	return nil
}

const appleSmokeScript = `set -eu
test "$COOP_BOX" = 1
curl -q --noproxy '*' -fsS --max-time 20 https://` + SmokeDomain + ` -o /tmp/direct.html || exit 31
 test -s /tmp/direct.html || exit 32
curl -q -fsS --max-time 20 https://` + SmokeDomain + ` -o /tmp/allowed.html || exit 31
test -s /tmp/allowed.html || exit 32
test "$(curl -q -s -w '%{http_connect}' --max-time 5 https://example.org -o /dev/null || true)" = 403 || exit 33
if curl -q --noproxy '*' -sk --max-time 5 https://1.1.1.1 -o /dev/null; then exit 34; fi
if curl -q --noproxy '*' -s --max-time 3 http://169.254.169.254/ -o /dev/null; then exit 35; fi
if getent hosts example.org >/dev/null 2>&1; then exit 36; fi
`

func setupAppleNetwork(ctx context.Context, cfg *config.Config, rt runtime.Runtime, store *networkstate.Store, project string, out io.Writer) error {
	clean := &config.Config{ConfigDir: cfg.ConfigDir, BoxHome: cfg.BoxHome, LocalDir: cfg.LocalDir, HomeInBox: "/home/node",
		BaseImage: ManagedBaseRepository, Egress: string(egress.Filtered), Memory: cfg.Memory, CPUs: cfg.CPUs, Pids: cfg.Pids, NoNewPrivileges: true}
	ResolveBaseImage(clean)
	if appleStockID(ctx, rt, store) == "" {
		if err := BuildManagedBase(ctx, rt, clean, "", out); err != nil {
			return err
		}
	}
	baseID := appleStockID(ctx, rt, store)
	if baseID == "" {
		return errors.New("cannot verify co:op's managed image in Apple Container")
	}
	if _, err := applevm.Ensure(ctx, rt, cfg.LocalDir, out); err != nil {
		return err
	}
	policy, err := admitSetupSmoke(store, project)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Checking Apple Container DNS, direct TLS and the private HTTPS proxy")
	run, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	code, err := Run(clean, rt, RunSpec{
		Repo: project, Workdir: "/workspace", Image: clean.BaseImage, Batch: true, Quiet: true, Ctx: run, Stdout: out, Stderr: out,
		Cmd:            []string{"sh", "-c", appleSmokeScript},
		CapturedEgress: &CapturedEgress{Store: store, Project: project, Fingerprint: policy.Fingerprint, appleSmoke: true, QualificationID: appleQualification + baseID},
	})
	if stopped := setupStopped(ctx, code, err); stopped != nil {
		return stopped
	}
	if code == 31 && err == nil {
		err = errors.New("the approved HTTPS request through the Apple proxy failed")
	}
	if code == 0 && err == nil {
		err = store.ApproveProjectBuild("apple-smoke-"+appleBase(), baseDefHash(), baseID)
	}
	return writeSetupChecks(out, setupPalette(out), code, err)
}

func (b *appleBridge) direct(dir string, meter *networkgateway.AppleMeter, service string) []string {
	path := filepath.Join(dir, "direct.sock")
	l := &appleBridge{ctx: b.ctx, cancel: b.cancel, addr: &net.UnixAddr{Net: "unix", Name: path}, slots: make(chan struct{}, 128), routes: map[byte]func(net.Conn){
		'D': func(c net.Conn) { meter.ServeAppleDirect(b.ctx, c, service) },
	}}
	b.workers.Go(func() { _, _ = l.Accept(); l.workers.Wait() })
	return []string{"--publish-socket", path + ":/.coop-direct.sock"}
}
