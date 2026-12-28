//go:build linux

// vmexec is the last trusted step before Apple's runtime enters the workload.
// A private virtiofs share carries a one-shot policy and startup barrier.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const control = "/run/coop-admission"

func main() {
	if err := run(); err != nil {
		if console, e := os.OpenFile("/dev/console", os.O_WRONLY, 0); e == nil {
			fmt.Fprintln(console, "co:op admission failed", err)
		}
		fmt.Fprintln(os.Stderr, "co:op admission failed", err)
		os.Exit(125)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("missing vmexec operation")
	}
	if os.Args[1] == "service" && len(os.Args) >= 4 {
		os.Exit(supervise(os.Args[2], os.Args[3:]))
	}
	if os.Args[1] == "direct" {
		return forwardDirect()
	}
	if os.Args[1] == "observe" && len(os.Args) == 3 {
		return observe(os.Args[2])
	}
	if os.Args[1] == "proxy" && len(os.Args) == 3 {
		return serviceProxy(os.Args[2])
	}
	if os.Args[1] == "publish" {
		return forwardPorts(os.Args[2:])
	}
	if os.Args[1] == "run" {
		i := slices.Index(os.Args, "--bundle-path")
		if i < 0 || i+1 >= len(os.Args) {
			return errors.New("missing workload bundle")
		}
		if err := admit(filepath.Join(os.Args[i+1], "config.json")); err != nil {
			return err
		}
	}
	return syscall.Exec("/sbin/vmexec.real", os.Args, os.Environ())
}

func admit(config string) error {
	raw, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	var spec struct {
		Root   struct{ Path string }
		Linux  struct{ CgroupsPath string }
		Mounts []struct{ Destination, Source, Type string }
	}
	if err = json.Unmarshal(raw, &spec); err != nil {
		return err
	}
	name := filepath.Base(spec.Linux.CgroupsPath)
	if name == "." || name == ".." || name == "/" || spec.Linux.CgroupsPath != "/container/"+name {
		return errors.New("invalid workload cgroup")
	}
	shares := map[string]string{}
	for _, m := range spec.Mounts {
		if m.Type != "none" || filepath.Dir(m.Source) != "/run/virtiofs" {
			continue
		}
		if _, exists := shares[m.Destination]; exists {
			return errors.New("ambiguous share")
		}
		shares[m.Destination] = m.Source
	}
	dir := shares[control]
	if dir == "" {
		return errors.New("missing admission share")
	}
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	policy, err := os.ReadFile(dir + "/policy")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(cmdline)), fmt.Sprintf("coop.policy=%x", sha256.Sum256(policy))) {
		return errors.New("wrong admission policy")
	}
	var request struct {
		Restart                string
		Targets                []string
		Ports                  []int
		Covers, PrivateFolders []string
		Filter                 []byte
		Pids                   string
		Memory, CPU            string
		Rules                  string
		Subpaths               []subpath
		Observe                bool
		Direct                 bool
		ProxyPort              int
		SSH                    bool
	}
	if err = json.Unmarshal(policy, &request); err != nil {
		return err
	}
	for _, m := range [][2]string{{"securityfs", "/sys/kernel/security"}, {"cgroup2", "/host-cgroup"}, {"bpf", "/host-bpf"}, {"tmpfs", "/state"}} {
		if err = syscall.Mount(m[0], m[1], m[0], 0, ""); err != nil {
			return fmt.Errorf("mount %s: %w", m[0], err)
		}
	}
	lsm, err := os.ReadFile("/sys/kernel/security/lsm")
	if err != nil || !slices.Contains(strings.Split(strings.TrimSpace(string(lsm)), ","), "bpf") {
		return errors.New("BPF LSM unavailable")
	}
	for i, dest := range request.Targets {
		src := shares[dest]
		if src == "" || src == dir {
			return errors.New("missing protected source")
		}
		target := fmt.Sprintf("/state/%d", i+1)
		if err = os.Mkdir(target, 0700); err != nil {
			return err
		}
		if err = syscall.Mount(src, target, "", syscall.MS_BIND, ""); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{"cpu": request.CPU, "memory": request.Memory} {
		if value == "" {
			continue
		}
		path := "/host-cgroup" + spec.Linux.CgroupsPath + "/" + name + ".max"
		if _, err = os.Stat(path); os.IsNotExist(err) {
			for _, prefix := range []string{"/host-cgroup", "/host-cgroup/container"} {
				if err = os.WriteFile(prefix+"/cgroup.subtree_control", []byte("+"+name), 0600); err != nil {
					return fmt.Errorf("enable %s: %w", name, err)
				}
			}
		}
		if err = os.WriteFile(path, []byte(value), 0600); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	if request.Pids != "" {
		if err = os.WriteFile("/host-cgroup"+spec.Linux.CgroupsPath+"/pids.max", []byte(request.Pids), 0600); err != nil {
			return err
		}
	}
	for _, m := range spec.Mounts {
		if m.Type == "ext4" {
			if err = populate(spec.Root.Path, m.Destination, m.Source); err != nil {
				return fmt.Errorf("initialize volume: %w", err)
			}
		}
	}
	if request.Rules != "" {
		if err = installFirewall(request.Rules); err != nil {
			return err
		}
	}
	if len(request.Subpaths) > 0 {
		if len(request.Covers)+len(request.PrivateFolders) != 0 {
			return errors.New("unexpected agent covers in service")
		}
		if err = serviceMounts(config, raw, shares, request.Subpaths); err != nil {
			_ = os.WriteFile(dir+"/refusal", []byte("service_subpath"), 0600)
			return err
		}
	}
	if len(request.Targets) > 0 {
		// The runtime has opened both images. The host can drop their temporary
		// tags while the kernel loads the guards. Only "ready" permits admission.
		if err = os.WriteFile(dir+"/booted", nil, 0600); err != nil {
			return err
		}
		if err = guard(name, request.Filter); err != nil {
			return err
		}
	}
	if len(request.Covers)+len(request.PrivateFolders) > 0 {
		if err = installCovers(config, raw, shares, request.Targets, request.Covers, request.PrivateFolders); err != nil {
			return err
		}
	}
	if err = workloadLimits(config, request.Memory, request.CPU, request.Pids, request.Restart); err != nil {
		return err
	}
	if request.Direct {
		if request.Rules == "" {
			return errors.New("direct traffic requires early packet filtering")
		}
		if err = startDirect(spec.Root.Path); err != nil {
			return err
		}
	}
	if request.ProxyPort != 0 {
		if request.Rules == "" || request.ProxyPort < 1 || request.ProxyPort > 65535 {
			return errors.New("invalid service proxy")
		}
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: request.ProxyPort})
		if err != nil {
			return err
		}
		f, err := listener.File()
		listener.Close()
		if err != nil {
			return err
		}
		defer f.Close()
		if err = startBridge(spec.Root.Path, ".coop-filtered.sock", "P", f); err != nil {
			return err
		}
	}
	if request.SSH {
		// Create the protected endpoint before handing control to the agent.
		dir := shares["/coop/ssh"]
		if dir == "" {
			return errors.New("no SSH mount")
		}
		if err = syscall.Mount("tmpfs", dir, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "mode=0755,size=128k"); err != nil {
			return err
		}
		path := filepath.Join(dir, "agent.sock")
		l, e := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
		if e != nil {
			return e
		}
		l.SetUnlinkOnClose(false)
		defer l.Close()
		if err = os.Chmod(path, 0666); err != nil {
			return err
		}
		f, e := l.File()
		if e != nil {
			return e
		}
		defer f.Close()
		if err = startBridge(spec.Root.Path, ".coop-ssh.sock", "S", f); err != nil {
			return err
		}
	}
	if request.Observe {
		if err = sample(dir, false); err != nil {
			return fmt.Errorf("initial VM observation: %w", err)
		}
		share, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer share.Close()
		cmd := exec.Command("/sbin/vmexec", "observe", "/host-cgroup"+spec.Linux.CgroupsPath+"/cgroup.events")
		cmd.ExtraFiles = []*os.File{share}
		if err = startHelper(cmd); err != nil {
			return err
		}
	}
	if err = os.WriteFile(dir+"/ready", nil, 0600); err != nil {
		return err
	}
	// Host admission releases up to two temporary image tags before
	// revalidating the files. Each release can take 60s plus 10s to confirm.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if _, err = os.Stat(dir + "/cancel"); !os.IsNotExist(err) {
			return errors.New("host cancelled admission")
		}
		if _, err = os.Stat(dir + "/admit"); err == nil {
			break
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			return errors.New("host withheld admission")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Hide the control share from the later bind into the container.
	return publish(dir, spec.Root.Path, request.Ports)
}

func guard(name string, filter []byte) error {
	cmd := exec.Command("/usr/local/libexec/coop-fs-kernel", "vm", name)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(filter)
	console, err := os.OpenFile("/dev/console", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer console.Close()
	cmd.Stderr = console
	// vmexec owns the three synchronization pipes. If the persistent owner
	// inherits even one of them Apple's runtime can wait forever for EOF.
	if err = startHelper(cmd); err != nil {
		return err
	}
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil || line != "ready\n" {
		return errors.New("kernel refused filesystem policy")
	}
	return nil
}
func installFirewall(rules string) error {
	for _, args := range [][]string{{"-f", "-"}, {"list", "table", "inet", "coop_net"}} {
		cmd := exec.Command("/usr/sbin/nft", args...)
		cmd.Stdin = strings.NewReader(rules)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("install VM firewall: %w: %.512s", err, out)
		}
	}
	return nil
}

// Apple presents a named volume to vmexec as a new block device. Give a
// fresh filesystem the image directory's data and metadata before it hides
// that directory. Neither image symlinks nor volume entries may direct the
// trusted process outside their respective trees.
func populate(rootPath, dest, device string) (result error) {
	suffix, ok := strings.CutPrefix(device, "/dev/vd")
	if !ok || len(suffix) != 1 || suffix[0] < 'c' || suffix[0] > 'z' {
		return errors.New("invalid volume device")
	}
	const scratch = "/state/populate"
	if err := os.MkdirAll(scratch, 0700); err != nil {
		return err
	}
	if err := syscall.Mount(device, scratch, "ext4", syscall.MS_NODEV|syscall.MS_NOSUID|syscall.MS_NOEXEC, ""); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, syscall.Unmount(scratch, 0)) }()
	entries, err := os.ReadDir(scratch)
	if err != nil {
		return err
	}
	if len(entries) > 1 || len(entries) == 1 && (entries[0].Name() != "lost+found" || !entries[0].IsDir()) {
		return nil
	}
	image, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer image.Close()
	src, err := image.OpenRoot(strings.TrimPrefix(dest, "/"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(scratch)
	if err != nil {
		return err
	}
	defer dst.Close()
	return fs.WalkDir(src.FS(), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := src.Lstat(name)
		if err != nil {
			return err
		}
		owner := st.Sys().(*syscall.Stat_t)
		switch {
		case st.IsDir():
			if name != "." {
				if err = dst.Mkdir(name, 0700); err != nil {
					return err
				}
			}
		case st.Mode().IsRegular():
			in, err := src.Open(name)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := dst.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, in)
			if err = errors.Join(err, out.Close()); err != nil {
				return err
			}
		case st.Mode()&os.ModeSymlink != 0:
			target, err := src.Readlink(name)
			if err != nil {
				return err
			}
			if err = dst.Symlink(target, name); err != nil {
				return err
			}
			return dst.Lchown(name, int(owner.Uid), int(owner.Gid))
		default:
			return errors.New("unexpected special file in volume source")
		}
		if err = dst.Chown(name, int(owner.Uid), int(owner.Gid)); err != nil {
			return err
		}
		return dst.Chmod(name, st.Mode().Perm()|st.Mode()&(os.ModeSticky|os.ModeSetgid))
	})
}

// Apple resolves nested mounts in the guarded workload cgroup. Install
// the same read-only cover on the VM's source first, after pinning the real
// inode. A recursive bind carries that cover into vmexec's namespace, where
// its original OCI mount must still succeed. Never write the host tree.
func cover(root, relative, source string, private bool) error {
	if !filepath.IsLocal(relative) || relative == "." {
		return errors.New("invalid protected source")
	}
	file, err := openServicePath(root, relative)
	if err != nil {
		return err
	}
	defer file.Close()
	old, err := file.Stat()
	if err != nil {
		return err
	}
	if private {
		// The real private share stays in the OCI plan with its original
		// permissions. Hide the ignored host directory behind an empty,
		// read-only VM directory until the runtime mounts that share.
		if !old.IsDir() {
			return errors.New("expected a private directory to cover")
		}
		source, err = os.MkdirTemp("/state", "private-")
		if err != nil {
			return err
		}
	} else if !old.Mode().IsRegular() || filepath.Dir(filepath.Dir(source)) != "/run/virtiofs" {
		return errors.New("expected a regular file to cover")
	}
	empty, err := os.Lstat(source)
	if err != nil || private && !empty.IsDir() || !private && (!empty.Mode().IsRegular() || empty.Size() != 0) {
		return errors.New("invalid VM cover")
	}
	fdPath := func(f *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", f.Fd()) }
	if err = syscall.Mount(source, fdPath(file), "", syscall.MS_BIND, ""); err != nil {
		return err
	}
	bound, err := openServicePath(root, relative)
	if err != nil {
		return err
	}
	defer bound.Close()
	check, err := bound.Stat()
	if err != nil || !os.SameFile(empty, check) {
		return errors.New("unverified VM cover")
	}
	if err := syscall.Mount("", fdPath(bound), "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		return err
	}
	var fs syscall.Statfs_t
	const stReadonly = 1
	if err := syscall.Fstatfs(int(bound.Fd()), &fs); err != nil || fs.Flags&stReadonly == 0 {
		return errors.New("VM cover is writable")
	}
	return nil
}

func installCovers(config string, raw []byte, shares map[string]string, targets, covers, privateFolders []string) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	var mounts []map[string]json.RawMessage
	if err := json.Unmarshal(doc["mounts"], &mounts); err != nil {
		return err
	}
	var count int
	for _, m := range mounts {
		var dest, src string
		var opts []string
		if err := json.Unmarshal(m["destination"], &dest); err != nil {
			return err
		}
		private := slices.Contains(privateFolders, dest)
		if !private && !slices.Contains(covers, dest) && !slices.Contains(targets, dest) {
			continue
		}
		if err := json.Unmarshal(m["source"], &src); err != nil {
			return err
		}
		if err := json.Unmarshal(m["options"], &opts); err != nil {
			return err
		}
		if slices.Contains(targets, dest) {
			i := slices.Index(opts, "bind")
			if i < 0 || src != shares[dest] {
				return errors.New("invalid VM source binding")
			}
			opts[i] = "rbind"
			value, err := json.Marshal(opts)
			if err != nil {
				return err
			}
			m["options"] = value
			continue
		}
		if private {
			if src == "" || src != shares[dest] || !slices.Contains(opts, "bind") || slices.Contains(covers, dest) {
				return errors.New("invalid VM private folder binding")
			}
		} else if !slices.Contains(opts, "ro") {
			return errors.New("VM cover must be read-only")
		}
		for _, target := range targets {
			rel, err := filepath.Rel(target, dest)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			if err = cover(shares[target], rel, src, private); err != nil {
				return fmt.Errorf("protect VM mount point: %w", err)
			}
			count++
		}
	}
	if count != len(covers)+len(privateFolders) {
		return errors.New("missing VM covers")
	}
	body, err := json.Marshal(mounts)
	if err != nil {
		return err
	}
	doc["mounts"] = body
	body, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(config, body, 0600)
}

// Each listener has exactly one loopback destination supplied by the host.
// No bytes received on a guest stream influence its destination.
func publish(dir, root string, ports []int) error {
	if len(ports) > 128 {
		return errors.New("too many published ports")
	}
	if err := syscall.Mount("tmpfs", dir, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "size=256k"); err != nil {
		return err
	}
	if len(ports) > 0 {
		cmd := exec.Command("/sbin/vmexec", "publish")
		for _, port := range ports {
			if port < 1 || port > 65535 {
				return errors.New("invalid guest port")
			}
			name := strconv.Itoa(port)
			l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: filepath.Join(root, ".coop-"+name)})
			if err != nil {
				return err
			}
			l.SetUnlinkOnClose(false)
			f, err := l.File()
			l.Close()
			if err != nil {
				return err
			}
			defer f.Close()
			cmd.ExtraFiles = append(cmd.ExtraFiles, f)
			cmd.Args = append(cmd.Args, name)
		}
		if err := startHelper(cmd); err != nil {
			return err
		}
	}
	return syscall.Mount("", dir, "", syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "")
}

func startHelper(cmd *exec.Cmd) error {
	for fd := 3; fd <= 5; fd++ {
		syscall.CloseOnExec(fd)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for fd := 3; fd <= 5; fd++ {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, 0); errno != 0 {
			return errno
		}
	}
	return nil
}

func forwardPorts(ports []string) error {
	slots := make(chan struct{}, 256)
	done := make(chan error, 1)
	for i, name := range ports {
		f := os.NewFile(uintptr(i+3), name)
		l, err := net.FileListener(f)
		f.Close()
		if err != nil {
			return err
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					done <- err
					return
				}
				select {
				case slots <- struct{}{}:
				default:
					c.Close()
					continue
				}
				go func() {
					defer func() { <-slots }()
					defer c.Close()
					target, err := net.DialTimeout("tcp4", "127.0.0.1:"+name, 3*time.Second)
					if err != nil {
						return
					}
					defer target.Close()
					go func() { _, _ = io.Copy(target, c); _ = target.(interface{ CloseWrite() error }).CloseWrite() }()
					_, _ = io.Copy(c, target)
				}()
			}
		}()
	}
	return <-done
}

// Only this trusted helper retains an fd for the masked share. Publish a
// complete sample atomically. No guest path, address or payload is a command.
func observe(events string) error {
	syscall.CloseOnExec(3)
	// Wake on the cgroup transition itself. Short commands can finish
	// between even two adjacent inventory samples.
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return err
	}
	if _, err = syscall.InotifyAddWatch(fd, events, syscall.IN_MODIFY|syscall.IN_DELETE_SELF); err != nil {
		return err
	}
	changes := os.NewFile(uintptr(fd), "cgroup")
	defer changes.Close()
	var buf [4096]byte
	seen := false
	next := time.Now()
	for {
		state, err := os.ReadFile(events)
		if err != nil {
			return err
		}
		live := bytes.Contains(state, []byte("populated 1"))
		end := seen && !live
		seen = seen || live
		if end || time.Now().After(next) {
			if err = sample("/proc/self/fd/3", end); err != nil {
				return err
			}
			if end {
				return nil
			}
			next = time.Now().Add(300 * time.Millisecond)
		}
		if err = changes.SetReadDeadline(next); err != nil {
			return err
		}
		if _, err = changes.Read(buf[:]); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
	}
}

// liveSockets is a /proc/net/tcp table without its TIME_WAIT rows, or nil when the table was cut short
// or the rest is over 1 MiB. The host ignores those rows, and a test suite that opens many short
// connections leaves them by the ten thousand, which cost the run its whole socket record. 64 MiB
// holds the kernel's usual ceiling of them.
func liveSockets(table io.Reader) []byte {
	limited := &io.LimitedReader{R: table, N: 64<<20 + 1}
	reader := bufio.NewReader(limited)
	var kept []byte
	for {
		row, err := reader.ReadSlice('\n')
		if err == io.EOF && len(row) == 0 && limited.N > 0 {
			return kept
		}
		if err != nil {
			return nil
		}
		if fields := bytes.Fields(row); len(fields) > 3 && string(fields[3]) == "06" {
			continue
		}
		if kept = append(kept, row...); len(kept) > 1<<20 {
			return nil
		}
	}
}

func sample(dir string, end bool) error {
	var data struct {
		Counters  json.RawMessage
		TCP, TCP6 []byte
		End       bool
	}
	data.End = end
	raw, err := exec.Command("/usr/sbin/nft", "-j", "list", "counters", "inet").Output()
	if err != nil || len(raw) > 1<<20 {
		return errors.New("cannot read VM packet counters")
	}
	data.Counters = raw
	for name, dst := range map[string]*[]byte{"tcp": &data.TCP, "tcp6": &data.TCP6} {
		f, err := os.Open("/proc/net/" + name)
		if err != nil {
			continue
		}
		*dst = liveSockets(f)
		f.Close()
	}
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err = os.WriteFile(dir+"/next", body, 0600); err != nil {
		return err
	}
	return os.Rename(dir+"/next", dir+"/sample")
}

// Resolve each service bind inside its admitted share. Keep the host
// read-only inputs separate from the private writable checkout.
// A host-side rename can never redirect the runtime's later mount lookup.
type subpath struct {
	Path, Target      string
	ReadOnly, Private bool
}

func serviceMounts(config string, raw []byte, shares map[string]string, entries []subpath) error {
	var err error
	var doc map[string]json.RawMessage
	if err = json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	var mounts []map[string]any
	if err = json.Unmarshal(doc["mounts"], &mounts); err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(mounts)+len(entries))
	const host, private = "/run/coop-workspace", "/run/coop-service-source"
	roots := map[bool]string{}
	for _, m := range mounts {
		target, _ := m["destination"].(string)
		if target != host && target != private {
			out = append(out, m)
			continue
		}
		root := shares[target]
		if root == "" || roots[target == private] != "" || m["source"] != root {
			return errors.New("invalid workspace share")
		}
		roots[target == private] = root
	}
	for i, e := range entries {
		root := roots[e.Private]
		if root == "" || (!e.Private && !e.ReadOnly && roots[true] != "") {
			return errors.New("missing or inconsistent service workspace")
		}
		if !filepath.IsLocal(e.Path) || !filepath.IsAbs(e.Target) || filepath.Clean(e.Target) != e.Target || e.Target == control || e.Target == host || e.Target == private {
			return errors.New("invalid service subpath")
		}
		file, err := openServicePath(root, e.Path)
		if err != nil {
			return fmt.Errorf("service path escapes its workspace or disappeared: %w", err)
		}
		destination := fmt.Sprintf("/state/mount-%d", i)
		if err = pinSubpath(file, destination, e.ReadOnly); err != nil {
			file.Close()
			return err
		}
		file.Close()
		opts := []string{"bind", "nosuid", "nodev"}
		if e.ReadOnly {
			opts = append(opts, "ro")
		}
		out = addServiceMount(out, map[string]any{"source": destination, "destination": e.Target, "type": "none", "options": opts})
	}
	doc["mounts"], err = json.Marshal(out)
	if err != nil {
		return err
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(config, body, 0600)
}

// Installing a parent after a nested mount would hide the child.
// Preserve the original order of unrelated image and data mounts.
func addServiceMount(mounts []map[string]any, entry map[string]any) []map[string]any {
	prefix := entry["destination"].(string) + "/"
	for i, m := range mounts {
		target, _ := m["destination"].(string)
		if strings.HasPrefix(target, prefix) {
			return slices.Insert(mounts, i, entry)
		}
	}
	return append(mounts, entry)
}

func openServicePath(root, path string) (*os.File, error) {
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(filepath.Clean(path), "/") {
		fd, err := syscall.Openat(int(dir.Fd()), component, 0x200000|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = os.NewFile(uintptr(fd), component)
	}
	return dir, nil
}

func pinSubpath(file *os.File, destination string, ro bool) error {
	old, err := file.Stat()
	if err != nil {
		return err
	}
	switch {
	case old.IsDir():
		err = os.Mkdir(destination, 0700)
	case old.Mode().IsRegular():
		err = os.WriteFile(destination, nil, 0600)
	default:
		return errors.New("service path escapes its workspace or changed type")
	}
	if err != nil {
		return err
	}
	if err = syscall.Mount(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), destination, "", syscall.MS_BIND, ""); err != nil {
		return err
	}
	if ro {
		if err = syscall.Mount("", destination, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_RDONLY, ""); err != nil {
			return err
		}
	}
	next, err := os.Lstat(destination)
	if err != nil || !os.SameFile(old, next) {
		return errors.New("service source changed during staging")
	}
	return nil
}

// Apple connects host to guest. Pair one pending host stream with
// each loopback client before passing CONNECT to the host policy.
func serviceProxy(kind string) error {
	listener := func(fd uintptr) (net.Listener, error) {
		f := os.NewFile(fd, "proxy")
		defer f.Close()
		return net.FileListener(f)
	}
	clients, err := listener(3)
	if err != nil {
		return err
	}
	hosts, err := listener(4)
	if err != nil {
		return err
	}
	slots := make(chan struct{}, 128)
	for {
		c, err := clients.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		h, err := hosts.Accept()
		if err != nil {
			c.Close()
			return err
		}
		go func() {
			defer func() { <-slots }()
			defer c.Close()
			defer h.Close()
			if _, err := h.Write([]byte(kind)); err != nil {
				return
			}
			go func() { _, _ = io.Copy(h, c); _ = h.(*net.UnixConn).CloseWrite() }()
			_, _ = io.Copy(c, h)
		}()
	}
}

func startBridge(root, name, kind string, f *os.File) error {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: filepath.Join(root, name)})
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(false)
	socket, err := l.File()
	l.Close()
	if err != nil {
		return err
	}
	defer socket.Close()
	cmd := exec.Command("/sbin/vmexec", "proxy", kind)
	cmd.ExtraFiles = []*os.File{f, socket}
	return startHelper(cmd)
}

// vmexec applies the OCI resource values after the mount barrier. Keep
// them consistent with the caps we installed before admission, even when
// the VM itself needs more memory or a whole number of virtual CPUs.
func workloadLimits(path, memory, cpu, pids, restart string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	if err = decoder.Decode(&doc); err != nil {
		return err
	}
	linux, ok := doc["linux"].(map[string]any)
	if !ok {
		return errors.New("missing Linux settings")
	}
	object := func(parent map[string]any, key string) map[string]any {
		if v, ok := parent[key].(map[string]any); ok {
			return v
		}
		val := map[string]any{}
		parent[key] = val
		return val
	}
	if restart != "" {
		const path = "/.coop-service-init"
		process := object(doc, "process")
		args, ok := process["args"].([]any)
		if !ok || len(args) == 0 {
			return errors.New("missing service command")
		}
		mounts, ok := doc["mounts"].([]any)
		if !ok {
			return errors.New("missing service mounts")
		}
		doc["mounts"] = append(mounts, map[string]any{"source": "/sbin/vmexec", "destination": path, "type": "none", "options": []string{"bind", "ro", "nosuid", "nodev"}})
		process["args"] = append([]any{path, "service", restart}, args...)
	}
	limits := object(linux, "resources")
	if memory != "" {
		object(limits, "memory")["limit"] = json.Number(memory)
	}
	if pids != "" {
		object(limits, "pids")["limit"] = json.Number(pids)
	}
	if cpu != "" {
		quota, period, ok := strings.Cut(cpu, " ")
		if !ok {
			return errors.New("invalid CPU allowance")
		}
		v := object(limits, "cpu")
		v["quota"], v["period"] = json.Number(quota), json.Number(period)
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, body, 0600)
}

// Apple stops the VM when its entrypoint exits. Keep restart attempts
// inside the same mount and network namespaces, with no second host lookup.
func supervise(policy string, argv []string) int {
	// Adopt daemonized descendants too. A process in a new session
	// cannot be allowed to keep its listener across a retry.
	const childSubreaper = 36
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, childSubreaper, 1, 0, 0, 0, 0); errno != 0 {
		return 125
	}
	mode, raw, _ := strings.Cut(policy, ":")
	limit, _ := strconv.Atoi(raw)
	events := make(chan os.Signal, 16)
	signal.Notify(events, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	delay := 100 * time.Millisecond
	for attempt := 0; ; attempt++ {
		start := time.Now()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 127
		}
		pid := cmd.Process.Pid
		_ = cmd.Process.Release()
		status, stop := waitService(pid, events)
		if stop || mode == "on-failure" && (status == 0 || limit > 0 && attempt >= limit) {
			return status
		}
		until := time.Now().Add(time.Second)
		for {
			if _, empty := reapChildren(0); empty {
				break
			}
			if time.Now().After(until) {
				fmt.Fprintln(os.Stderr, "refusing to restart over surviving service children")
				return 125
			}
			time.Sleep(10 * time.Millisecond)
		}
		if time.Since(start) > 10*time.Second {
			delay = 100 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		for waiting := true; waiting; {
			select {
			case s := <-events:
				if s == syscall.SIGCHLD {
					reapChildren(0)
					continue
				}
				if stopping(s) {
					timer.Stop()
					return status
				}
			case <-timer.C:
				waiting = false
			}
		}
		delay = min(2*delay, time.Minute)
	}
}

func stopping(s os.Signal) bool {
	return s == syscall.SIGINT || s == syscall.SIGTERM || s == syscall.SIGQUIT
}

func waitService(pid int, events <-chan os.Signal) (int, bool) {
	var stop bool
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		var event os.Signal
		select {
		case event = <-events:
		case <-tick.C:
			event = syscall.SIGCHLD
		}
		if event != syscall.SIGCHLD {
			stop = stop || stopping(event)
			_ = syscall.Kill(-pid, event.(syscall.Signal))
			continue
		}
		if status, done := reapChildren(pid); done {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			return status, stop
		}
	}
}

func reapChildren(pid int) (int, bool) {
	for {
		var status syscall.WaitStatus
		id, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if id <= 0 {
			return 0, pid == 0 && err == syscall.ECHILD
		}
		if id == pid {
			if status.Signaled() {
				return 128 + int(status.Signal()), true
			}
			return status.ExitStatus(), true
		}
	}
}

// Bind inside the VM before the entrypoint starts. The Mac connects
// through a private published socket, never a public listening port.
func startDirect(root string) error {
	hosts, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: filepath.Join(root, ".coop-direct.sock")})
	if err != nil {
		return err
	}
	hosts.SetUnlinkOnClose(false)
	defer hosts.Close()
	tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 53), Port: 53})
	if err != nil {
		return err
	}
	defer tcp.Close()
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 53), Port: 53})
	if err != nil {
		return err
	}
	defer udp.Close()
	tls, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 53), Port: 41441})
	if err != nil {
		return err
	}
	defer tls.Close()
	cmd := exec.Command("/sbin/vmexec", "direct")
	for _, l := range []interface{ File() (*os.File, error) }{hosts, tcp, udp, tls} {
		file, e := l.File()
		if e != nil {
			return e
		}
		defer file.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, file)
	}
	return startHelper(cmd)
}

func forwardDirect() error {
	listener := func(fd uintptr) (net.Listener, error) {
		file := os.NewFile(fd, "direct")
		defer file.Close()
		return net.FileListener(file)
	}
	hosts, err := listener(3)
	if err != nil {
		return err
	}
	tcp, err := listener(4)
	if err != nil {
		return err
	}
	udp, err := net.FilePacketConn(os.NewFile(5, "udp"))
	if err != nil {
		return err
	}
	tls, err := listener(6)
	if err != nil {
		return err
	}
	slots := make(chan struct{}, 128)
	pair := func(port uint16, fn func(net.Conn)) {
		defer func() { <-slots }()
		h, err := hosts.Accept()
		if err != nil {
			return
		}
		defer h.Close()
		header := []byte{'D', 0, 0}
		binary.BigEndian.PutUint16(header[1:], port)
		if _, err = h.Write(header); err != nil {
			return
		}
		fn(h)
	}
	for _, l := range []net.Listener{tcp, tls} {
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				var port uint16
				if l == tls {
					port = redirectPort(c.(*net.TCPConn))
					if port == 0 {
						c.Close()
						continue
					}
				}
				select {
				case slots <- struct{}{}:
					go func() {
						defer c.Close()
						pair(port, func(h net.Conn) {
							go func() { _, _ = io.Copy(h, c); _ = h.(*net.UnixConn).CloseWrite() }()
							_, _ = io.Copy(c, h)
						})
					}()
				default:
					c.Close()
				}
			}
		}()
	}
	for {
		query := make([]byte, 4098)
		n, client, err := udp.ReadFrom(query[2:])
		if err != nil {
			return err
		}
		if n < 12 {
			continue
		}
		binary.BigEndian.PutUint16(query, uint16(n))
		select {
		case slots <- struct{}{}:
			go pair(0, func(h net.Conn) {
				_ = h.SetDeadline(time.Now().Add(8 * time.Second))
				if _, err := h.Write(query[:n+2]); err != nil {
					return
				}
				if _, err := io.ReadFull(h, query[:2]); err != nil {
					return
				}
				size := int(binary.BigEndian.Uint16(query))
				if size > len(query) {
					return
				}
				if _, err := io.ReadFull(h, query[:size]); err == nil {
					_, _ = udp.WriteTo(query[:size], client)
				}
			})
		default:
		}
	}
}

func redirectPort(c *net.TCPConn) uint16 {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	var port uint16
	_ = raw.Control(func(fd uintptr) {
		// SO_ORIGINAL_DST returns a sockaddr_in in network byte order.
		addr, err := syscall.GetsockoptIPv6Mreq(int(fd), syscall.SOL_IP, 80)
		if err == nil && binary.NativeEndian.Uint16(addr.Multiaddr[:2]) == syscall.AF_INET && addr.Multiaddr[4] != 127 {
			port = binary.BigEndian.Uint16(addr.Multiaddr[2:4])
		}
	})
	return port
}
