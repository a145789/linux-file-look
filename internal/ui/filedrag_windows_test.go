//go:build windows

package ui

import "testing"

func TestPrimaryMouseButtonFollowsSwapSetting(t *testing.T) {
	if got := primaryMouseButtonVKFor(false); got != vkLeftButton {
		t.Errorf("right-handed primary button VK = %#x, want VK_LBUTTON (%#x)", got, vkLeftButton)
	}
	if got := primaryMouseButtonVKFor(true); got != vkRightButton {
		t.Errorf("swapped primary button VK = %#x, want VK_RBUTTON (%#x)", got, vkRightButton)
	}
}
