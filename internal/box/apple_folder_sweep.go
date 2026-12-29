package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	hostruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// appleSocketRoot is where Apple Container boxes get their host sockets. A macOS socket path has a
// 104-byte limit, and the usual temp folder plus a launch ID is already longer.
const appleSocketRoot = "/private/tmp"

// appleFolderPrefixes are the folders a box on Apple Container uses on the host: its bridge and SSH
// sockets, its published ports, a service's TLS proxy, and the empty folder mounted where the guest
// makes its SSH socket. The last two hold what one service start or check needs, such as the services'
// env files; a finished start removes its own even while the services run, so they do not need it.
// Each names the process that serves or made it (recordRunOwner).
const (
	appleBridgeDirPrefix = "coop-socket-"
	applePortsDirPrefix  = "coop-ports-"
	appleTLSDirPrefix    = "coop-tls-"
	appleSSHDirPrefix    = "coop-ssh-mount-"
	appleStartDirPrefix  = "coop-apple-services-"
	appleJoinDirPrefix   = "coop-apple-join-"
)

var appleFolderPrefixes = []string{appleBridgeDirPrefix, applePortsDirPrefix, appleTLSDirPrefix, appleSSHDirPrefix, appleStartDirPrefix, appleJoinDirPrefix}

// ReapAppleFolders removes the host folders killed Apple Container runs left, and reports how many.
// It asks no runtime, since the tool cannot list mounts: the owner record alone decides. Without its
// process a folder's sockets lead nowhere, whether or not the VM still runs.
func ReapAppleFolders(now time.Time) (int, error) {
	if hostruntime.GOOS != "darwin" {
		return 0, nil
	}
	host, _ := thisHost()
	boot, _ := processidentity.BootTime()
	judge := runJudge{host: host, boot: boot}
	sockets, err := reapAppleFolders(appleSocketRoot, judge, now)
	mounts, mountErr := reapAppleFolders(os.TempDir(), judge, now)
	return sockets + mounts, errors.Join(err, mountErr)
}

func reapAppleFolders(root string, judge runJudge, now time.Time) (int, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, entry := range entries {
		if !slices.ContainsFunc(appleFolderPrefixes, func(prefix string) bool { return strings.HasPrefix(entry.Name(), prefix) }) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 || now.Sub(info.ModTime()) < reapMinimumAge {
			continue
		}
		// Anyone can make a folder of this name in a shared root, with any owner record in it.
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Geteuid()) {
			continue
		}
		if !judge.runFolderUnused(path, info.ModTime()) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// ReapAppleRunFolders is ReapOrphanRunfiles for the run folders of Apple Container, which cannot list
// what its boxes mount. A box carries the same owner as its run's folder, so a folder is in use while a
// listed box names its owner. The folder must also name this Apple installation: the runfiles root is
// shared with Docker, whose boxes this listing never shows. A folder with no owner, or a box with none,
// proves nothing, so then only a reboot since does.
func ReapAppleRunFolders(ctx context.Context, rt runtime.Runtime, cfg *config.Config, now time.Time) (int, error) {
	host, _ := thisHost()
	boot, _ := processidentity.BootTime()
	return reapAppleRunFolders(ctx, rt, cfg, now, host, boot)
}

func reapAppleRunFolders(ctx context.Context, rt runtime.Runtime, cfg *config.Config, now time.Time, host string, boot time.Time) (int, error) {
	root, exists, err := config.ExistingRunfiles(cfg)
	if err != nil || !exists {
		return 0, err
	}
	// Before the listing, so a run that starts meanwhile is not judged by it.
	runs, err := filepath.Glob(filepath.Join(root, runDirPrefix+"*"))
	if err != nil || len(runs) == 0 {
		return 0, err
	}
	boxes, err := rt.ContainerLabels(ctx, LabelKey, LabelBox, LabelHost)
	if err != nil {
		return 0, err
	}
	unnamed := false
	owners := map[string]string{} // a box by its owner's process
	process := func(ref supervisorRef) string { return strconv.Itoa(ref.pid) + ":" + ref.token }
	for _, box := range boxes {
		if ref, ok := parseSupervisorLabel(box.Labels[LabelHost]); ok {
			owners[process(ref)] = box.ID
		} else {
			unnamed = true
		}
	}
	judge := runJudge{daemon: appleInstallation(ctx, rt), host: host, boot: boot}
	inUse := map[string]runtime.MountHolder{}
	for _, run := range runs {
		info, err := os.Lstat(run)
		if err != nil {
			continue
		}
		owner, _, ok := runOwner(run)
		if box := owners[process(owner)]; ok && box != "" {
			inUse[run] = runtime.MountHolder{Container: box}
		} else if rebooted := (runJudge{host: host, boot: boot}); (!ok || unnamed) && !rebooted.runFolderUnused(run, info.ModTime()) {
			inUse[run] = runtime.MountHolder{}
		}
	}
	removed, _, err := reapOrphanEntries(root, []string{runDirPrefix}, judge, inUse, now)
	return removed, err
}
