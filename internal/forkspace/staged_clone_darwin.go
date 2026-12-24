package forkspace

import (
	"os"

	"golang.org/x/sys/unix"
)

func cloneWritableFile(source *os.File, destination string) error {
	return cloneWritableFileAt(source, unix.AT_FDCWD, destination)
}

func cloneWritableFileAt(source *os.File, dir int, destination string) error {
	return unix.Fclonefileat(int(source.Fd()), dir, destination, unix.CLONE_NOOWNERCOPY)
}
