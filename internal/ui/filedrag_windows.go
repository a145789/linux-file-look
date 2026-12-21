//go:build windows

package ui

import "syscall"

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	procGetAsyncKeyState = user32.NewProc("GetAsyncKeyState")
)

const vkLeftButton = 0x01

// leftMouseButtonHeld reports whether the primary mouse button is down right
// now. It is used before starting a native drag from a pending staging
// request so a drag never begins after the user already released the button.
func leftMouseButtonHeld() bool {
	state, _, _ := procGetAsyncKeyState.Call(vkLeftButton)
	return state&0x8000 != 0
}
