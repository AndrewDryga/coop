package forkspace

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func cloneWritableFile(source *os.File, destination string) error {
	f, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = unix.IoctlFileClone(int(f.Fd()), int(source.Fd()))
	err = errors.Join(err, f.Close())
	if err != nil {
		if rmErr := os.Remove(destination); rmErr != nil {
			return rmErr
		}
	}
	return err
}
