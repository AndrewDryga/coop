package box

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func useDirectoryListings(root string) bool { return filesystemProfileCandidate(root) }

// getattrlist(2) packs attributes in bit order, on four-byte boundaries.
// A nonzero generation describes the data of this directory only. Check
// each descendant separately, including directories under hidden names.
type directoryStamp struct {
	length                         uint32
	returned                       [5]uint32
	device, kind                   uint32
	changed                        unix.Timespec
	owner, group, mode, generation uint32
	acl                            [2]uint32
	inode                          uint64
}

func readDirectoryStamp(name string, id fileIdentity) directoryStamp {
	p, err := unix.BytePtrFromString(name)
	if err != nil {
		return directoryStamp{}
	}
	const noFollowAny = 0x800 // FSOPT_NOFOLLOW_ANY in sys/attr.h
	const directory = 2       // VDIR in sys/vnode.h
	attr := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS |
		unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE | unix.ATTR_CMN_CHGTIME |
		unix.ATTR_CMN_OWNERID | unix.ATTR_CMN_GRPID | unix.ATTR_CMN_ACCESSMASK |
		unix.ATTR_CMN_GEN_COUNT | unix.ATTR_CMN_EXTENDED_SECURITY | unix.ATTR_CMN_FILEID}
	var stamp directoryStamp
	// x/sys has no getattrlist wrapper and co:op ships without cgo.
	// An unavailable call or unfamiliar result requires a full scan.
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&attr)), uintptr(unsafe.Pointer(&stamp)), unsafe.Sizeof(stamp),
		unix.FSOPT_ATTR_CMN_EXTENDED|unix.FSOPT_PACK_INVAL_ATTRS|noFollowAny, 0)
	// Only the owner with read/search permission and no ACL takes this path.
	// PACK_INVAL_ATTRS reserves the ACL slot even when the directory has none.
	if errno != 0 || uintptr(stamp.length) != unsafe.Sizeof(stamp) || stamp.returned[0] != attr.Commonattr&^unix.ATTR_CMN_EXTENDED_SECURITY ||
		stamp.kind != directory || uint64(stamp.device) != id.dev || stamp.inode != id.ino ||
		stamp.generation == 0 || int(stamp.owner) != syscall.Geteuid() || stamp.mode&0500 != 0500 {
		return directoryStamp{}
	}
	return stamp
}
