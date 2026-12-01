package forkspace

import (
	"os"

	"golang.org/x/sys/unix"
)

func cloneWritableFile(source *os.File, destination string) error {
	return unix.Fclonefileat(int(source.Fd()), unix.AT_FDCWD, destination, unix.CLONE_NOOWNERCOPY)
}
