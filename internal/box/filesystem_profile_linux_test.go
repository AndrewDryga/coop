package box

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"golang.org/x/sys/unix"
)

func TestFilesystemProfileCandidateIsExt4OrXfs(t *testing.T) {
	dir := t.TempDir()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	want := fs.Type == unix.EXT4_SUPER_MAGIC || fs.Type == unix.XFS_SUPER_MAGIC
	if filesystemProfileCandidate(dir) != want {
		t.Fatalf("candidate(%s) on filesystem %#x = %v", dir, fs.Type, !want)
	}
	if filesystemProfileCandidate("/proc") || filesystemProfileCandidate(dir+"/missing") {
		t.Fatal("procfs or a missing folder qualified")
	}
}

// The probe leaves nothing behind and never errors where casefolding is unsupported.
func TestFilesystemMayFoldLeavesNoTrace(t *testing.T) {
	dir := t.TempDir()
	if _, err := filesystemMayFold(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("probe left %v", entries)
	}
}

func TestFilesystemKernelReadyFollowsTheSecurityModules(t *testing.T) {
	data, err := os.ReadFile("/sys/kernel/security/lsm")
	if err != nil {
		if filesystemKernelReady() == nil {
			t.Fatal("ready without a readable module list")
		}
		return
	}
	ready := slices.Contains(strings.Split(strings.TrimSpace(string(data)), ","), "bpf")
	btf, btfErr := os.ReadFile("/sys/kernel/btf/vmlinux")
	var u unix.Utsname
	ready = ready && btfErr == nil && unix.Uname(&u) == nil && filesystemKernelHooks(btf, unix.ByteSliceToString(u.Release[:]), unix.ByteSliceToString(u.Machine[:])) == nil
	if err := filesystemKernelReady(); (err == nil) != ready {
		t.Fatalf("modules %q, all hooks %v: %v", data, ready, err)
	}
}

func TestFilesystemKernelHooksProfiles(t *testing.T) {
	table := func(names []string, extra ...string) []byte {
		var b strings.Builder
		for _, n := range names {
			b.WriteString("\x00bpf_lsm_" + n + "\x00")
		}
		for _, n := range extra {
			b.WriteString("\x00" + n + "\x00")
		}
		return []byte(b.String())
	}
	native, legacy := fsfilter.HookNames(), fsfilter.IoctlHookNames()
	for _, tc := range []struct {
		name, release, machine string
		btf                    []byte
		want                   bool
	}{
		{"native", "7.3.8", "aarch64", table(native), true},
		{"backported pair", "6.12.3", "x86_64", table(native), true},
		{"both available", "6.12.3", "x86_64", table(append(native, legacy...)), true},
		{"arm", "6.12.122+deb13-arm64", "aarch64", table(legacy, "__arm64_sys_ioctl"), true},
		{"x86", "6.12.0-1", "x86_64", table(legacy, "__x64_sys_ioctl"), true},
		{"missing common", "6.12.0", "x86_64", table(legacy[1:], "__x64_sys_ioctl"), false},
		{"missing compat", "6.12.0", "x86_64", table(slices.DeleteFunc(slices.Clone(legacy), func(s string) bool { return s == "file_ioctl_compat" }), "__x64_sys_ioctl"), false},
		{"partial native", "6.12.0", "x86_64", table(legacy, "__x64_sys_ioctl", "bpf_lsm_inode_file_getattr"), false},
		{"new kernel", "6.17.0", "x86_64", table(legacy, "__x64_sys_ioctl"), false},
		{"unknown architecture", "6.12.0", "s390x", table(legacy, "__x64_sys_ioctl"), false},
		{"missing syscalls", "6.12.0", "aarch64", table(legacy), false},
		{"new getter", "6.12.0", "aarch64", table(legacy, "__arm64_sys_ioctl", "__arm64_sys_file_getattr"), false},
		{"new setter", "6.12.0", "x86_64", table(legacy, "__x64_sys_ioctl", "__x64_sys_file_setattr"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := filesystemKernelHooks(tc.btf, tc.release, tc.machine); (err == nil) != tc.want {
				t.Fatalf("expected ready=%v, got %v", tc.want, err)
			}
		})
	}
}
