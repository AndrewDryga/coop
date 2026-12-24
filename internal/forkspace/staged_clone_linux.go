package forkspace

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func cloneWritableFile(source *os.File, destination string) error {
	return cloneWritableFileAt(source, unix.AT_FDCWD, destination)
}

func cloneWritableFileAt(source *os.File, dir int, destination string) error {
	fd, err := unix.Openat(dir, destination, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	err = unix.IoctlFileClone(fd, int(source.Fd()))
	err = errors.Join(err, unix.Close(fd))
	if err != nil {
		if rmErr := unix.Unlinkat(dir, destination, 0); rmErr != nil {
			return rmErr
		}
	}
	return err
}
