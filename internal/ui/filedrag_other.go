//go:build !windows

package ui

// leftMouseButtonHeld is only meaningful on Windows, the supported platform.
func leftMouseButtonHeld() bool { return true }
