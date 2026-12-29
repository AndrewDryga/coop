package box

import (
	"errors"
	"os"
	"path/filepath"
	hostruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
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
