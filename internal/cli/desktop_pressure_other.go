//go:build !linux && !darwin

package cli

func desktopPressure() bool { return false }
