package cli

import "golang.org/x/sys/unix"

// Darwin reports normal (1), warning (2) or critical (4) pressure.
// Memory already swapped out can stay high long after pressure subsides.
func desktopPressure() bool {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return err == nil && level > 1
}
