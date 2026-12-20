package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

func quickAccessTestFS() *fakeFS {
	mod := time.Date(2026, 8, 2, 9, 0, 0, 0, time.UTC)
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester",
		dirEntry("/home/tester/docs", mod),
		fileEntry("/home/tester/notes.txt", []byte("hi"), mod),
	)
	fsys.setDir("/home/tester/docs", fileEntry("/home/tester/docs/report.txt", []byte("r"), mod))
	fsys.setDir("/var/log", dirEntry("/var/log/app", mod))
	fsys.setDir("/var/log/app")
	return fsys
}

func quickAccessInput(id, host string) ConnectionInput {
	return ConnectionInput{
		ID: id, Name: "server " + id, Host: host, Port: 22, Username: "alice",
		AuthMethod: config.AuthPassword, Password: "pw",
	}
}

// connectProfile saves the profile with the given ID and waits until its
// session is connected and the primary tab has loaded the home directory.
func (e *testEnv) connectProfile(id, host string) {
	e.t.Helper()
	e.submitOK(quickAccessInput(id, host))
	e.pumpUntil("connected profile "+id, func() bool {
		ap := e.app.ActiveProfile.Peek()
		return e.app.Phase.Peek() == PhaseConnected && ap != nil && ap.ID == id &&
			e.app.NavPhase.Peek() == NavReady
	})
}

func TestPinUnpinQuickAccessNormalizesDedupesAndPersists(t *testing.T) {
	fsys := quickAccessTestFS()
	env := newTestEnv(t, fsys)
	a := env.app

	// Without a connected profile nothing can be pinned or unpinned, and no
	// config file is written just by asking.
	if a.PinQuickAccess("/home/tester/docs") {
		t.Error("PinQuickAccess succeeded without a connected profile")
	}
	if a.UnpinQuickAccess("/home/tester/docs") {
		t.Error("UnpinQuickAccess succeeded without a connected profile")
	}
	if a.IsQuickAccessPinned("/home/tester/docs") {
		t.Error("IsQuickAccessPinned reported a pin without a connected profile")
	}
	if got := a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths before connecting = %v, want empty", got)
	}
	if _, err := os.Stat(env.cfgPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Pin attempts without a connection created the config file: %v", err)
	}

	env.connectProfile("p1", "one.example")

	// A non-canonical spelling is stored in canonical form.
	if !a.PinQuickAccess("/home/tester/docs/") {
		t.Fatal("PinQuickAccess(/home/tester/docs/) = false, want true")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after first pin = %#v, want %#v", got, want)
	}
	if !a.IsQuickAccessPinned("/home/tester/docs") || !a.IsQuickAccessPinned(" /home/tester/docs/ ") {
		t.Error("IsQuickAccessPinned should accept canonical and non-canonical spellings")
	}
	if got := env.savedConfig().QuickAccess; !reflect.DeepEqual(got, map[string][]string{"p1": {"/home/tester/docs"}}) {
		t.Errorf("saved QuickAccess = %#v, want p1 -> [/home/tester/docs]", got)
	}

	// Duplicates (also after canonicalization) are rejected without a write.
	firstSignal := a.QuickAccessPaths.Peek()
	firstRaw := env.configRaw()
	for _, dup := range []string{"/home/tester/docs", " /home/tester/docs/ ", "/home/tester/docs/."} {
		if a.PinQuickAccess(dup) {
			t.Errorf("PinQuickAccess(%q) succeeded for an already pinned directory", dup)
		}
	}
	if got := a.QuickAccessPaths.Peek(); !reflect.DeepEqual(got, []string{"/home/tester/docs"}) {
		t.Errorf("duplicate pins changed QuickAccessPaths: %#v", got)
	}
	if env.configRaw() != firstRaw {
		t.Error("duplicate pin attempt rewrote config.json")
	}

	// Invalid and relative paths are ignored.
	for _, bad := range []string{"", "   ", "relative/path", "home/tester", "~/docs", "file:///home/tester", "/bad\x00path"} {
		if a.PinQuickAccess(bad) {
			t.Errorf("PinQuickAccess(%q) succeeded for an invalid path", bad)
		}
	}
	if got := a.QuickAccessPaths.Peek(); !reflect.DeepEqual(got, []string{"/home/tester/docs"}) {
		t.Errorf("invalid pin attempts changed QuickAccessPaths: %#v", got)
	}

	// Pin order is preserved, and adding a pin never rewrites a slice already
	// published to the signal.
	if !a.PinQuickAccess("/var/log") {
		t.Fatal("PinQuickAccess(/var/log) = false, want true")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after second pin = %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(firstSignal, []string{"/home/tester/docs"}) {
		t.Errorf("an earlier QuickAccessPaths value was mutated in place: %#v", firstSignal)
	}
	if a.PinQuickAccess("/home/../var/log") {
		t.Error("duplicate pin using a non-canonical spelling succeeded")
	}

	saved := env.savedConfig()
	if got, want := saved.QuickAccess["p1"], []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess[p1] = %#v, want %#v", got, want)
	}
	if saved.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", saved.SchemaVersion)
	}
	// Pins are navigation state only: no credential value or secret key may
	// sneak into the saved file.
	raw := env.configRaw()
	if strings.Contains(raw, `"pw"`) || strings.Contains(raw, `"password":`) || strings.Contains(raw, `"passphrase":`) {
		t.Errorf("saved config contains credentials: %s", raw)
	}

	// Unpin accepts non-canonical spellings of a pinned path.
	if !a.UnpinQuickAccess("/var/log/") {
		t.Fatal("UnpinQuickAccess(/var/log/) = false, want true")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after unpin = %#v, want %#v", got, want)
	}
	if got, want := env.savedConfig().QuickAccess["p1"], []string{"/home/tester/docs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess[p1] after unpin = %#v, want %#v", got, want)
	}
	if a.UnpinQuickAccess("/var/log") {
		t.Error("UnpinQuickAccess succeeded for a path that is not pinned")
	}

	if !a.UnpinQuickAccess("/home/tester/docs") {
		t.Fatal("UnpinQuickAccess(/home/tester/docs) = false, want true")
	}
	if got := a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after unpinning everything = %#v, want empty", got)
	}
	if got := env.savedConfig().QuickAccess; len(got) != 0 {
		t.Errorf("saved QuickAccess after unpinning everything = %#v, want no keys", got)
	}
	if a.IsQuickAccessPinned("/home/tester/docs") {
		t.Error("IsQuickAccessPinned still true after unpin")
	}
}

func TestQuickAccessIsIsolatedPerProfileAndSurvivesDisconnect(t *testing.T) {
	fsys := quickAccessTestFS()
	env := newTestEnv(t, fsys)
	a := env.app

	env.connectProfile("p1", "one.example")
	if !a.PinQuickAccess("/home/tester/docs") || !a.PinQuickAccess("/var/log") {
		t.Fatal("pinning directories for p1 failed")
	}

	// Disconnect keeps the last shown profile's pins in the signal (the UI
	// shows them disabled) but refuses to change them without a session.
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase after Disconnect = %v, want disconnected", a.Phase.Peek())
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after disconnect = %#v, want %#v", got, want)
	}
	if a.PinQuickAccess("/etc") {
		t.Error("PinQuickAccess succeeded while disconnected")
	}
	if a.UnpinQuickAccess("/var/log") {
		t.Error("UnpinQuickAccess succeeded while disconnected")
	}
	if a.ActiveProfile.Peek() != nil {
		t.Errorf("ActiveProfile after disconnect = %+v, want nil", a.ActiveProfile.Peek())
	}
	if !a.IsQuickAccessPinned("/var/log") {
		t.Error("the displayed profile's pins should still be reported while disconnected")
	}

	// Connecting to another profile shows only that profile's pins.
	env.connectProfile("p2", "two.example")
	if got := a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Fatalf("QuickAccessPaths for p2 = %#v, want empty (p1 pins must not leak)", got)
	}
	if a.IsQuickAccessPinned("/home/tester/docs") || a.IsQuickAccessPinned("/var/log") {
		t.Error("p1's pins reported as pinned while p2 is active")
	}
	if !a.PinQuickAccess("/var/log") || !a.PinQuickAccess("/srv/p2-only") {
		t.Fatal("pinning directories for p2 failed")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/var/log", "/srv/p2-only"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths for p2 = %#v, want %#v", got, want)
	}
	saved := env.savedConfig()
	wantP1 := []string{"/home/tester/docs", "/var/log"}
	wantP2 := []string{"/var/log", "/srv/p2-only"}
	if !reflect.DeepEqual(saved.QuickAccess["p1"], wantP1) || !reflect.DeepEqual(saved.QuickAccess["p2"], wantP2) {
		t.Errorf("saved QuickAccess = %#v, want p1=%#v p2=%#v", saved.QuickAccess, wantP1, wantP2)
	}

	// Switching back to p1 restores exactly p1's pins.
	a.Disconnect()
	env.connectProfile("p1", "one.example")
	if got, want := a.QuickAccessPaths.Peek(), wantP1; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after switching back to p1 = %#v, want %#v", got, want)
	}
	if a.IsQuickAccessPinned("/srv/p2-only") {
		t.Error("p2's pin leaked into p1")
	}
	saved = env.savedConfig()
	if !reflect.DeepEqual(saved.QuickAccess["p1"], wantP1) || !reflect.DeepEqual(saved.QuickAccess["p2"], wantP2) {
		t.Errorf("saved QuickAccess after switching back = %#v, want p1=%#v p2=%#v", saved.QuickAccess, wantP1, wantP2)
	}
}

func TestNewLoadsLastProfilesQuickAccessAndReloadRestoresIt(t *testing.T) {
	fsys := quickAccessTestFS()
	env := newTestEnv(t, fsys)
	env.connectProfile("p1", "one.example")
	a := env.app
	if !a.PinQuickAccess("/home/tester/docs") || !a.PinQuickAccess("/var/log") {
		t.Fatal("pinning directories failed")
	}
	raw := env.configRaw()
	a.Shutdown()

	// Reloading the saved file in a fresh App exposes the last used profile's
	// pins immediately (the sidebar shows them disabled until connected).
	env2 := newTestEnvWithRawConfig(t, fsys, raw)
	a2 := env2.app
	if got, want := a2.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after reload = %#v, want %#v", got, want)
	}
	if !a2.IsQuickAccessPinned("/var/log") {
		t.Error("reloaded pins are not reported by IsQuickAccessPinned")
	}
	if a2.PinQuickAccess("/etc") {
		t.Error("PinQuickAccess succeeded before the reloaded app connected")
	}
	if env2.configRaw() != raw {
		t.Error("loading the config rewrote config.json")
	}

	// Reconnecting the saved profile restores the pins and allows changes.
	env2.connectProfile("p1", "one.example")
	if got, want := a2.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after reconnect = %#v, want %#v", got, want)
	}
	if !a2.PinQuickAccess("/etc") {
		t.Fatal("PinQuickAccess after reload/reconnect = false, want true")
	}
	if got, want := env2.savedConfig().QuickAccess["p1"], []string{"/home/tester/docs", "/var/log", "/etc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess[p1] after reload pin = %#v, want %#v", got, want)
	}

	// A dropped transport keeps the pins on display, refuses mutations while
	// disconnected, and Restore via Reconnect returns to the same profile.
	fsys.setListError("/home/tester", remote.Wrap(remote.KindDisconnected, "list", errors.New("link lost")))
	a2.Refresh()
	env2.pumpUntil("transport drop", func() bool {
		return a2.Phase.Peek() == PhaseDisconnected && a2.RetryAvailable.Peek() && a2.Dropped.Peek()
	})
	if got, want := a2.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log", "/etc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after transport drop = %#v, want %#v", got, want)
	}
	if a2.PinQuickAccess("/srv/while-down") || a2.UnpinQuickAccess("/etc") {
		t.Error("pins could be changed while the transport was down")
	}
	fsys.setListError("/home/tester", nil)
	if err := a2.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	env2.pumpUntil("reconnected", func() bool {
		ap := a2.ActiveProfile.Peek()
		return a2.Phase.Peek() == PhaseConnected && ap != nil && ap.ID == "p1" && a2.NavPhase.Peek() == NavReady
	})
	if got, want := a2.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log", "/etc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after Reconnect = %#v, want %#v", got, want)
	}
	if !a2.UnpinQuickAccess("/var/log") {
		t.Fatal("UnpinQuickAccess after Reconnect = false, want true")
	}
	if got, want := env2.savedConfig().QuickAccess["p1"], []string{"/home/tester/docs", "/etc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess[p1] after reconnect unpin = %#v, want %#v", got, want)
	}
}

func TestNewShowsOnlySelectedProfilesQuickAccess(t *testing.T) {
	base := config.Default()
	base.Connections = []config.Connection{
		{ID: "p1", Name: "alpha", Host: "a.example", Port: 22, Username: "alice", AuthMethod: config.AuthPassword},
		{ID: "p2", Name: "beta", Host: "b.example", Port: 22, Username: "bob", AuthMethod: config.AuthPassword},
	}
	base.QuickAccess = map[string][]string{
		"p1": {"/home/tester/docs"},
		"p2": {"/var/log/", "/var/log", "relative", "/etc"},
	}

	t.Run("last connection profile", func(t *testing.T) {
		cfg := base
		cfg.LastConnectionID = "p2"
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		env := newTestEnvWithRawConfig(t, nil, string(raw))
		if got, want := env.app.QuickAccessPaths.Peek(), []string{"/var/log", "/etc"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("QuickAccessPaths = %#v, want p2 pins %#v", got, want)
		}
		if env.app.IsQuickAccessPinned("/home/tester/docs") {
			t.Error("p1's pin leaked into the startup list for p2")
		}
		if env.configRaw() != string(raw) {
			t.Error("New rewrote config.json while loading")
		}
	})

	t.Run("no last connection shows nothing", func(t *testing.T) {
		cfg := base
		cfg.LastConnectionID = ""
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		env := newTestEnvWithRawConfig(t, nil, string(raw))
		if got := env.app.QuickAccessPaths.Peek(); len(got) != 0 {
			t.Errorf("QuickAccessPaths with no last connection = %#v, want empty", got)
		}
		if env.app.IsQuickAccessPinned("/var/log") {
			t.Error("IsQuickAccessPinned true although no profile is displayed")
		}
		if env.app.PinQuickAccess("/var/log") {
			t.Error("PinQuickAccess succeeded although no profile is connected")
		}
	})

	t.Run("unknown last connection shows nothing", func(t *testing.T) {
		cfg := base
		cfg.LastConnectionID = "ghost"
		cfg.QuickAccess["ghost"] = []string{"/srv/ghost"}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		env := newTestEnvWithRawConfig(t, nil, string(raw))
		if got := env.app.QuickAccessPaths.Peek(); len(got) != 0 {
			t.Errorf("QuickAccessPaths for unknown last connection = %#v, want empty", got)
		}
	})
}

func TestQuickAccessSaveFailureKeepsMemoryStateAndWarns(t *testing.T) {
	fsys := quickAccessTestFS()
	env := newTestEnv(t, fsys)
	env.connectProfile("p1", "one.example")
	a := env.app
	if !a.PinQuickAccess("/home/tester/docs") {
		t.Fatal("initial PinQuickAccess failed")
	}

	// Make config saving fail: config.json becomes a directory, so the atomic
	// rename cannot replace it.
	if err := os.Remove(env.cfgPath); err != nil {
		t.Fatalf("remove config for failure injection: %v", err)
	}
	if err := os.Mkdir(env.cfgPath, 0o700); err != nil {
		t.Fatalf("create blocking directory: %v", err)
	}

	if !a.PinQuickAccess("/var/log") {
		t.Fatal("PinQuickAccess returned false when only saving failed")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs", "/var/log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("in-memory pins after failed save = %#v, want %#v", got, want)
	}
	if !a.IsQuickAccessPinned("/var/log") {
		t.Error("the new pin is not reported after a failed save")
	}
	notice := a.Notice.Peek()
	if notice == nil || notice.Kind != NoticeWarning || !strings.Contains(notice.Title, "无法保存设置") {
		t.Errorf("Notice after failed save = %#v, want a non-fatal warning notification", notice)
	}
	if logs := env.logs.String(); !strings.Contains(logs, "save config (quick_access)") {
		t.Errorf("save failure was not logged with its context; logs: %s", logs)
	}

	if !a.UnpinQuickAccess("/home/tester/docs") {
		t.Fatal("UnpinQuickAccess returned false when only saving failed")
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/var/log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("in-memory pins after failed-save unpin = %#v, want %#v", got, want)
	}

	// Once saving works again, the full in-memory state (including the change
	// whose save failed) is persisted.
	if err := os.Remove(env.cfgPath); err != nil {
		t.Fatalf("remove blocking directory: %v", err)
	}
	if !a.PinQuickAccess("/etc") {
		t.Fatal("PinQuickAccess after storage recovered failed")
	}
	if got, want := env.savedConfig().QuickAccess["p1"], []string{"/var/log", "/etc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess after recovery = %#v, want %#v", got, want)
	}
}

func TestDeleteConnectionRemovesQuickAccessAndKeepsItOnSaveFailure(t *testing.T) {
	fsys := quickAccessTestFS()
	env := newTestEnv(t, fsys)
	env.connectProfile("p1", "one.example")
	a := env.app
	if !a.PinQuickAccess("/home/tester/docs") {
		t.Fatal("PinQuickAccess failed")
	}
	a.Disconnect()
	raw := env.configRaw()

	// A failed delete must not drop the pins from memory.
	if err := os.Remove(env.cfgPath); err != nil {
		t.Fatalf("remove config for failure injection: %v", err)
	}
	if err := os.Mkdir(env.cfgPath, 0o700); err != nil {
		t.Fatalf("create blocking directory: %v", err)
	}
	if err := a.DeleteConnection("p1"); err == nil {
		t.Fatal("DeleteConnection succeeded although config saving failed")
	}
	if got, want := a.cfg.QuickAccess["p1"], []string{"/home/tester/docs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("in-memory QuickAccess after failed delete = %#v, want %#v", got, want)
	}
	if got, want := a.QuickAccessPaths.Peek(), []string{"/home/tester/docs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after failed delete = %#v, want %#v", got, want)
	}

	// Restore the saved file and delete for real: the profile's pins go away
	// with the profile and the displayed list clears.
	if err := os.Remove(env.cfgPath); err != nil {
		t.Fatalf("remove blocking directory: %v", err)
	}
	if err := os.WriteFile(env.cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("restore config: %v", err)
	}
	if err := a.DeleteConnection("p1"); err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	if got := env.savedConfig().QuickAccess; len(got) != 0 {
		t.Errorf("saved QuickAccess after deleting the profile = %#v, want empty", got)
	}
	if got := a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after deleting the displayed profile = %#v, want empty", got)
	}
	if a.IsQuickAccessPinned("/home/tester/docs") {
		t.Error("deleted profile's pin still reported")
	}

	// The config directory still holds only the rewritten config file.
	entries, err := os.ReadDir(filepath.Dir(env.cfgPath))
	if err != nil {
		t.Fatalf("read config dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Errorf("config dir after delete = %v, want only config.json", entries)
	}
}
