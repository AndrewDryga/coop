package procharness

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openTerminal opens a pseudo-terminal: the harness's side, and the terminal a command reads as its
// input.
func openTerminal() (*os.File, *os.File, error) {
	master, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	err = unix.IoctlSetInt(master, unix.TIOCPTYGRANT, 0) // grantpt
	if err == nil {
		err = unix.IoctlSetInt(master, unix.TIOCPTYUNLK, 0) // unlockpt
	}
	// ptsname: the kernel names the terminal after the master's minor number.
	var device unix.Stat_t
	if err == nil {
		err = unix.Fstat(master, &device)
	}
	var tty *os.File
	if err == nil {
		tty, err = os.OpenFile(fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(device.Rdev))), os.O_RDWR|unix.O_NOCTTY, 0)
	}
	if err != nil {
		_ = unix.Close(master)
		return nil, nil, err
	}
	return os.NewFile(uintptr(master), "/dev/ptmx"), tty, nil
}
