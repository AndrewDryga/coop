package forkspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Bounds on one measurement. The shared-inode set is the only thing a scan has to remember, and a
// fork root with more entries than a worker could plausibly own is reported as unknown rather than
// walked until the process runs out of memory.
const (
	maxUsageSharedInodes = 1 << 20
	maxUsageEntries      = 1 << 22
	usageBlockBytes      = 512 // stat(2) st_blocks is 512-byte units on both Linux and Darwin
)

// Usage measures allocated blocks charged to a directory tree. Sparse holes
// carry no charge. Multiply-linked non-directory inodes are counted once per
// scan in SharedBytes. Filesystem clones have separate inodes, and Lstat
// cannot identify the extents they share. SingleLinkFileBytes bounds that
// uncertainty where a caller materialized regular files by copy-on-write.
//
// Unknown marks a measurement that could not see everything: an unreadable directory, an inode
// whose identity the kernel would not give up, a tree past the bounds above. The totals then read
// as a FLOOR. Unknown is never zero.
//
// Nothing here opens a file. The measurement is Lstat only, so it can run over credential-bearing
// private state (an agent's ACP home) without reading a byte of it.
type Usage struct {
	AllocatedBytes      int64
	SingleLinkFileBytes int64
	SharedBytes         int64
	Entries             int64
	Unknown             bool
}

// ExclusiveBytes is the allocation charge after known hardlinks are excluded.
// A filesystem clone can share extents within this upper bound.
func (u Usage) ExclusiveBytes() int64 { return u.AllocatedBytes - u.SharedBytes }

// Filesystem is the volume a path lives on. FreeBytes is what an unprivileged writer may still
// use, not the kernel's reserved remainder, because that is the space a new fork can actually take.
type Filesystem struct {
	CapacityBytes int64
	FreeBytes     int64
}

// UsageScan measures several trees under ONE accounting. A fork's git objects are hardlinked from
// the checkout it was cloned from and from every sibling fork, so measuring each tree in isolation
// would charge the same baseline to all of them and report a fork root far larger than the volume
// holds. Inside one scan a shared inode is charged exactly once, to whichever tree reaches it
// first. The single-link charge is independent of that order.
type UsageScan struct {
	shared  map[[2]uint64]struct{}
	entries int64
}

func NewUsageScan() *UsageScan { return &UsageScan{shared: make(map[[2]uint64]struct{})} }

// Measure walks one tree and reports what it physically holds. It never follows a symlink —
// neither as the root nor inside — so a link planted in a workspace cannot charge an unrelated
// volume to this fork or send the scan out of the fork root.
func (s *UsageScan) Measure(path string) (Usage, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Usage{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return Usage{}, fmt.Errorf("measurement root %q is not a real directory", path)
	}
	usage := Usage{}
	shared := s.shared
	walkErr := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A directory coop cannot read still holds bytes. Skip it, keep the rest, and say so.
			usage.Unknown = true
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if s.entries >= maxUsageEntries {
			usage.Unknown = true
			return fs.SkipAll
		}
		s.entries++
		usage.Entries++
		stat, ok := entryStat(entry)
		if !ok {
			usage.Unknown = true
			return nil
		}
		blocks := int64(stat.Blocks) * usageBlockBytes
		if blocks < 0 {
			usage.Unknown = true
			return nil
		}
		// A directory's st_nlink is 2 plus its immediate subdirectories on ordinary Unix
		// filesystems. It is not a hardlink count for storage accounting: removing this tree does
		// reclaim the directory blocks, even when another measured tree happens to reuse its inode
		// number after deletion.
		if entry.IsDir() || stat.Nlink <= 1 {
			if entry.Type().IsRegular() {
				usage.SingleLinkFileBytes += blocks
			}
			usage.AllocatedBytes += blocks
			return nil
		}
		key := [2]uint64{uint64(stat.Dev), stat.Ino}
		if _, seen := shared[key]; seen {
			return nil
		}
		if len(shared) >= maxUsageSharedInodes {
			// Past this point the same inode may be counted twice. Keep measuring — a floor that
			// is too high is still information — but never call the answer exact.
			usage.Unknown = true
		} else {
			shared[key] = struct{}{}
		}
		usage.AllocatedBytes += blocks
		usage.SharedBytes += blocks
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return usage, walkErr
	}
	return usage, nil
}

func entryStat(entry fs.DirEntry) (*syscall.Stat_t, bool) {
	info, err := entry.Info()
	if err != nil {
		return nil, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return stat, ok && stat != nil
}

// MeasureFilesystem reports the volume behind path. It is the cheap half of storage accounting —
// statfs and any kernel quota counters, no walk — so pre-allocation checks can re-read it
// every time instead of trusting a cached tree scan.
func MeasureFilesystem(path string) (Filesystem, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return Filesystem{}, fmt.Errorf("read filesystem for %q: %w", path, err)
	}
	block := int64(stat.Bsize)
	if block <= 0 {
		return Filesystem{}, fmt.Errorf("filesystem for %q reports an invalid block size", path)
	}
	capacity := int64(stat.Blocks) * block
	free := int64(stat.Bavail) * block
	if capacity <= 0 || free < 0 {
		return Filesystem{}, fmt.Errorf("filesystem for %q reports an invalid capacity", path)
	}
	if free > capacity {
		free = capacity
	}
	return filesystemWithQuota(path, &stat, Filesystem{CapacityBytes: capacity, FreeBytes: free})
}
