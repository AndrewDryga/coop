package forkspace

import (
	"syscall"
	"time"
)

// Created is when the file or folder at path was made, or zero where the disk
// does not say. It does not follow a link.
func Created(path string) time.Time {
	var stat syscall.Stat_t
	if syscall.Lstat(path, &stat) != nil || stat.Birthtimespec.Sec <= 0 {
		return time.Time{}
	}
	return time.Unix(stat.Birthtimespec.Unix()).UTC()
}
