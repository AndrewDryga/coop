//go:build !darwin && !linux

package forkspace

import (
	"os"
	"syscall"
)

func cloneWritableFile(source *os.File, destination string) error            { return syscall.ENOTSUP }
func cloneWritableFileAt(source *os.File, dir int, destination string) error { return syscall.ENOTSUP }
