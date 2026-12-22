//go:build windows

package ui

import "syscall"

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	procGetAsyncKeyState = user32.NewProc("GetAsyncKeyState")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
)

const (
	vkLeftButton  = 0x01
	vkRightButton = 0x02
	smSwapButton  = 0x17
)

// primaryMouseButtonVKFor returns the virtual-key code of the primary mouse
// button: SM_SWAPBUTTON swaps the physical left and right buttons for
// left-handed users.
func primaryMouseButtonVKFor(swapped bool) uintptr {
	if swapped {
		return vkRightButton
	}
	return vkLeftButton
}

func primaryMouseButtonVK() uintptr {
	swapped, _, _ := procGetSystemMetrics.Call(smSwapButton)
	return primaryMouseButtonVKFor(swapped != 0)
}

// leftMouseButtonHeld reports whether the primary mouse button is down right
// now. It is used before starting a native drag from a pending staging
// request so a drag never begins after the user already released the button.
func leftMouseButtonHeld() bool {
	state, _, _ := procGetAsyncKeyState.Call(primaryMouseButtonVK())
	return state&0x8000 != 0
}
