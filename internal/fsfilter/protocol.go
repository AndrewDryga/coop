package fsfilter

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

const ControlPath = "/.coop-fs"

type Admission struct {
	Roots []Policy `json:"roots"`
}

type ExecutionManifest struct {
	BootID      string   `json:"boot_id"`
	Command     []string `json:"command"`
	Healthcheck []string `json:"healthcheck"`
}

type Link struct {
	Name    string `json:"name"`
	ID      uint32 `json:"id"`
	Program uint32 `json:"program"`
}

type Ready struct {
	Controller  string         `json:"controller,omitempty"`
	Token       uint64         `json:"token,omitempty"`
	Maps        []KernelObject `json:"maps,omitempty"`
	Status      string         `json:"status"`
	Parent      string         `json:"parent"`
	BootID      string         `json:"boot_id"`
	CgroupInode uint64         `json:"cgroup_inode"`
	Programs    int            `json:"programs"`
	Pins        int            `json:"pins"`
	Links       []Link         `json:"links"`
}

var parentName = regexp.MustCompile(`^coop-fs-[0-9a-f]{32}$`)
var bootID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func ValidParent(name string) bool { return parentName.MatchString(name) }
func ValidBootID(id string) bool   { return bootID.MatchString(id) }

var hookNames = []string{
	"file_open", "file_permission", "file_truncate", "file_receive", "mmap_file", "file_mprotect",
	"inode_setattr", "inode_unlink", "inode_rmdir", "inode_link", "inode_rename", "inode_create",
	"inode_mkdir", "inode_symlink", "inode_mknod", "inode_follow_link", "inode_readlink", "inode_getattr",
	"inode_getxattr", "inode_listxattr", "inode_setxattr", "inode_removexattr", "inode_get_acl",
	"inode_set_acl", "inode_remove_acl", "inode_file_setattr", "inode_file_getattr", "unix_stream_connect",
	"unix_may_send", "inode_permission",
}

// HookNames are the kernel's BPF LSM hooks the filter attaches to, without their bpf_lsm_ prefix.
func HookNames() []string { return slices.Clone(hookNames) }

// IoctlHookNames replaces both attribute hooks on the Linux 6.12 ABI.
// Never accept a partial pair or silently drop an operation.
func IoctlHookNames() []string {
	names := HookNames()
	for i, name := range names {
		switch name {
		case "inode_file_getattr":
			names[i] = "file_ioctl"
		case "inode_file_setattr":
			names[i] = "file_ioctl_compat"
		}
	}
	return names
}

// guards returns one exact profile, including the untruncated program names.
func guards(ioctl bool) map[string]bool {
	names := hookNames
	if ioctl {
		names = IoctlHookNames()
	}
	guards := make(map[string]bool, len(names))
	for _, name := range names {
		guards["guard_"+name] = true
	}
	return guards
}

func (r Ready) Validate(parent string) error {
	if r.Controller != "" {
		if r.Status != "ready" || r.Parent != "/"+parent || !ValidParent(parent) || !ValidController(r.Controller) || !ValidBootID(r.BootID) || r.CgroupInode == 0 || r.Token == 0 || r.Pins < 1 || r.Pins > MaxPaths || r.Programs != 0 || len(r.Links) != 0 || !exactKernelObjects(r.Maps, []string{"objects", "paths", "devices", "config"}) {
			return errors.New("invalid shared filesystem admission receipt")
		}
		return nil
	}
	if r.Token != 0 || len(r.Maps) != 0 {
		return errors.New("unexpected shared admission objects")
	}
	if r.Status != "ready" || r.Parent != "/"+parent || !ValidParent(parent) || !ValidBootID(r.BootID) || r.CgroupInode == 0 || r.Programs != len(r.Links) || r.Pins < 1 || r.Pins > MaxPaths {
		return errors.New("invalid filesystem admission receipt")
	}
	// Only cleanup reads unshared receipts. They predate the shared
	// controller and must retain their exact original attachment set.
	wanted := (ControllerBirth{Version: 1}).guards()
	if len(r.Links) != len(wanted) {
		return errors.New("invalid filesystem admission receipt")
	}
	seenIDs := make(map[uint32]bool, len(r.Links))
	for _, link := range r.Links {
		if !wanted[link.Name] || seenIDs[link.ID] || link.ID == 0 || link.Program == 0 || strings.ContainsAny(link.Name, "/:") {
			return errors.New("invalid filesystem attachment receipt")
		}
		delete(wanted, link.Name)
		seenIDs[link.ID] = true
	}
	return nil
}
