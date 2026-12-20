package app

import (
	"linux-file-look/internal/config"
)

// Quick Access pins live in config.QuickAccess, keyed by connection profile
// ID. The sidebar shows the pins of the profile whose Quick Access is being
// displayed: the active connection's profile while connecting or connected,
// or the profile last shown after a disconnect or failed connection (rows
// stay visible but disabled while there is no session). New pins can only be
// added for the active, connected profile, so a directory is never pinned to
// another host's profile and paths never leak across profiles.

// connectedProfileID returns the ID of the active connected profile, or ""
// when there is no session that may pin directories.
func (a *App) connectedProfileID() string {
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.activeProfile == nil {
		return ""
	}
	return a.activeProfile.ID
}

// quickAccessFor returns a fresh copy of the directories pinned for profileID.
func (a *App) quickAccessFor(profileID string) []string {
	out := make([]string, 0)
	if profileID == "" {
		return out
	}
	out = append(out, a.cfg.QuickAccess[profileID]...)
	return out
}

// publishQuickAccess copies the displayed profile's pins into the reactive
// signal. Every Set receives an independent slice so no signal value aliases
// the config map or a slice a caller once read.
func (a *App) publishQuickAccess() {
	a.QuickAccessPaths.Set(a.quickAccessFor(a.quickAccessProfile))
}

// setQuickAccessProfile switches which profile's pins the sidebar displays.
func (a *App) setQuickAccessProfile(profileID string) {
	a.quickAccessProfile = profileID
	a.publishQuickAccess()
}

// storeQuickAccess replaces profileID's pins in the in-memory config with a
// new map and slice, leaving every other profile's list and any earlier
// signal value untouched. An empty list removes the key entirely.
func (a *App) storeQuickAccess(profileID string, paths []string) {
	next := make(map[string][]string, len(a.cfg.QuickAccess)+1)
	for id, list := range a.cfg.QuickAccess {
		if id != profileID {
			next[id] = list
		}
	}
	if len(paths) > 0 {
		next[profileID] = paths
	}
	a.cfg.QuickAccess = next
}

// PinQuickAccess pins raw (a canonical absolute POSIX directory path) to the
// active connected profile. It returns false without changing anything when
// there is no connected profile, the path is invalid, or it is already
// pinned. The in-memory pin list and QuickAccessPaths update immediately; a
// failed config save is logged and reported through the app's non-fatal
// warning notice while the in-memory pin stays in place.
func (a *App) PinQuickAccess(raw string) bool {
	profileID := a.connectedProfileID()
	if profileID == "" {
		return false
	}
	target, ok := config.CanonicalQuickAccessPath(raw)
	if !ok {
		return false
	}
	existing := a.cfg.QuickAccess[profileID]
	for _, p := range existing {
		if p == target {
			return false
		}
	}
	next := make([]string, 0, len(existing)+1)
	next = append(next, existing...)
	next = append(next, target)
	a.storeQuickAccess(profileID, next)
	a.quickAccessProfile = profileID
	a.publishQuickAccess()
	a.savePreference("quick_access")
	return true
}

// UnpinQuickAccess removes raw from the active connected profile's pins. It
// accepts any spelling CanonicalQuickAccessPath normalizes to a pinned path
// and returns false when nothing changed (no connected profile, invalid path
// or not pinned). Like PinQuickAccess it keeps the in-memory change if the
// config save fails.
func (a *App) UnpinQuickAccess(raw string) bool {
	profileID := a.connectedProfileID()
	if profileID == "" {
		return false
	}
	target, ok := config.CanonicalQuickAccessPath(raw)
	if !ok {
		return false
	}
	existing := a.cfg.QuickAccess[profileID]
	idx := -1
	for i, p := range existing {
		if p == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	next := make([]string, 0, len(existing)-1)
	next = append(next, existing[:idx]...)
	next = append(next, existing[idx+1:]...)
	a.storeQuickAccess(profileID, next)
	a.quickAccessProfile = profileID
	a.publishQuickAccess()
	a.savePreference("quick_access")
	return true
}

// IsQuickAccessPinned reports whether raw is pinned for the profile whose
// Quick Access is currently displayed.
func (a *App) IsQuickAccessPinned(raw string) bool {
	target, ok := config.CanonicalQuickAccessPath(raw)
	if !ok {
		return false
	}
	for _, p := range a.cfg.QuickAccess[a.quickAccessProfile] {
		if p == target {
			return true
		}
	}
	return false
}
