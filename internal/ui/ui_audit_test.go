package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mygo "github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/thumbhelper"
)

// ---------------------------------------------------------------------------
// P1-3: batch tokenizer emits exact contiguous token ranges
// ---------------------------------------------------------------------------

func TestTokenizeBatchExactTokenRanges(t *testing.T) {
	cases := []struct {
		line string
		want []editor.Token
	}{
		{"", nil},
		{
			`echo hello "world"`,
			[]editor.Token{
				{End: 4, Kind: editor.TokenKeyword},
				{End: 11, Kind: editor.TokenText},
				{End: 18, Kind: editor.TokenString},
			},
		},
		{
			"set FOO=bar :: note",
			[]editor.Token{
				{End: 3, Kind: editor.TokenKeyword},
				{End: 7, Kind: editor.TokenText},
				{End: 8, Kind: editor.TokenOperator},
				{End: 19, Kind: editor.TokenText},
			},
		},
		{
			"echo rem",
			[]editor.Token{
				{End: 4, Kind: editor.TokenKeyword},
				{End: 8, Kind: editor.TokenText},
			},
		},
		{
			"  rem finished",
			[]editor.Token{
				{End: 2, Kind: editor.TokenText},
				{End: 14, Kind: editor.TokenComment},
			},
		},
		{
			"  :: note",
			[]editor.Token{
				{End: 2, Kind: editor.TokenText},
				{End: 9, Kind: editor.TokenComment},
			},
		},
		{
			"@echo off & rem note",
			[]editor.Token{
				{End: 1, Kind: editor.TokenPunctuation},
				{End: 5, Kind: editor.TokenKeyword},
				{End: 6, Kind: editor.TokenText},
				{End: 9, Kind: editor.TokenConstant},
				{End: 10, Kind: editor.TokenText},
				{End: 11, Kind: editor.TokenOperator},
				{End: 12, Kind: editor.TokenText},
				{End: 20, Kind: editor.TokenComment},
			},
		},
		{
			"echo hi & rem done",
			[]editor.Token{
				{End: 4, Kind: editor.TokenKeyword},
				{End: 8, Kind: editor.TokenText},
				{End: 9, Kind: editor.TokenOperator},
				{End: 10, Kind: editor.TokenText},
				{End: 18, Kind: editor.TokenComment},
			},
		},
		{
			":build",
			[]editor.Token{{End: 6, Kind: editor.TokenProperty}},
		},
		{
			"  :build x",
			[]editor.Token{
				{End: 2, Kind: editor.TokenText},
				{End: 10, Kind: editor.TokenProperty},
			},
		},
		{
			"echo a::b",
			[]editor.Token{
				{End: 4, Kind: editor.TokenKeyword},
				{End: 9, Kind: editor.TokenText},
			},
		},
		{
			`if "%NAME%"=="world" (echo rem)`,
			[]editor.Token{
				{End: 2, Kind: editor.TokenKeyword},
				{End: 3, Kind: editor.TokenText},
				{End: 11, Kind: editor.TokenString},
				{End: 13, Kind: editor.TokenOperator},
				{End: 20, Kind: editor.TokenString},
				{End: 21, Kind: editor.TokenText},
				{End: 22, Kind: editor.TokenPunctuation},
				{End: 26, Kind: editor.TokenKeyword},
				{End: 30, Kind: editor.TokenText},
				{End: 31, Kind: editor.TokenPunctuation},
			},
		},
		{
			"echo %NAME% !COUNT!",
			[]editor.Token{
				{End: 4, Kind: editor.TokenKeyword},
				{End: 5, Kind: editor.TokenText},
				{End: 11, Kind: editor.TokenVariable},
				{End: 12, Kind: editor.TokenText},
				{End: 19, Kind: editor.TokenVariable},
			},
		},
		{
			`set "X=a b"`,
			[]editor.Token{
				{End: 3, Kind: editor.TokenKeyword},
				{End: 4, Kind: editor.TokenText},
				{End: 11, Kind: editor.TokenString},
			},
		},
	}
	for _, tc := range cases {
		got, state := tokenizeBatch(tc.line, 0, nil)
		if state != 0 {
			t.Errorf("%q: state = %d, want 0", tc.line, state)
		}
		if len(got) != len(tc.want) {
			t.Errorf("%q: tokens = %+v, want %+v", tc.line, got, tc.want)
			continue
		}
		prev := 0
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%q: token[%d] = %+v, want %+v (all: %+v)", tc.line, i, got[i], tc.want[i], got)
				break
			}
			if got[i].End <= prev || got[i].End > len(tc.line) {
				t.Errorf("%q: token[%d] End=%d out of order for line length %d", tc.line, i, got[i].End, len(tc.line))
			}
			prev = got[i].End
		}
		if len(tc.line) > 0 && (len(got) == 0 || got[len(got)-1].End != len(tc.line)) {
			t.Errorf("%q: tokens do not cover the whole line: %+v", tc.line, got)
		}
	}
}

// ---------------------------------------------------------------------------
// P3-3 / P3-11 small pure fixes
// ---------------------------------------------------------------------------

func TestShellByteAmountZeroAndUnknown(t *testing.T) {
	cases := []struct {
		written, total int64
		unknown        bool
		want           string
	}{
		{0, 0, false, "0 B / 0 B"},
		{0, -1, false, "0 B / 未知大小"},
		{5000, 0, true, "4.88 KB / 未知大小"},
		{3 << 20, 12 << 20, false, "3.00 MB / 12.0 MB"},
	}
	for _, tc := range cases {
		if got := shellByteAmount(tc.written, tc.total, tc.unknown); got != tc.want {
			t.Errorf("shellByteAmount(%d, %d, %v) = %q, want %q", tc.written, tc.total, tc.unknown, got, tc.want)
		}
	}
}

func TestDetachedPositionKeepsNegativeCoordinates(t *testing.T) {
	if got := detachedPosition(100, 80, mgo.Point{X: 20, Y: 10}); got.X != 56 || got.Y != 74 {
		t.Errorf("detachedPosition on primary monitor = %+v, want (56, 74)", got)
	}
	// A monitor left of and above the primary has negative screen coordinates;
	// the detached window must land there rather than clamp to (0, 0).
	got := detachedPosition(-1920, -200, mgo.Point{X: 30, Y: 12})
	if got.X != -1954 || got.Y != -204 {
		t.Errorf("detachedPosition on negative monitor = %+v, want (-1954, -204)", got)
	}
	if got.X >= 0 || got.Y >= 0 {
		t.Errorf("negative coordinates were clamped: %+v", got)
	}
}

// ---------------------------------------------------------------------------
// P1-2: sidebar saved connection opens the manager with that draft
// ---------------------------------------------------------------------------

func TestSidebarSavedConnectionOpensDraftAndBlocksWhileConnected(t *testing.T) {
	fs := shellTestNewFS()
	cfg := config.Default()
	cfg.LastConnectionID = "alpha"
	cfg.Connections = []config.Connection{
		{ID: "alpha", Name: "alpha", Host: "a.example", Port: 22, Username: "alice", AuthMethod: config.AuthPassword, RememberSecret: true},
		{ID: "beta", Name: "beta", Host: "b.example", Port: 2222, Username: "bob", AuthMethod: config.AuthPassword, RememberSecret: false},
	}
	h := shellTestMount(t, fs, cfg, 1000, 700)
	tt := h.tt

	// Clicking a saved connection in the sidebar opens the manager on that
	// connection's draft instead of doing nothing (or resetting to the last
	// used connection).
	if err := tt.Click("beta"); err != nil {
		t.Fatalf("click sidebar beta: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("连接管理") {
		t.Fatalf("sidebar saved connection did not open the manager; texts: %q", tt.Texts())
	}
	fieldValue := func(name string) string {
		t.Helper()
		info, ok := tt.AccessByRole(mgo.RoleTextField, name)
		if !ok {
			t.Fatalf("field %q not found; access: %s", name, shellTestAccessSummary(tt))
		}
		return info.Value
	}
	if got := fieldValue("名称"); got != "beta" {
		t.Errorf("name = %q, want beta", got)
	}
	if got := fieldValue("主机"); got != "b.example" {
		t.Errorf("host = %q, want b.example", got)
	}
	if got := fieldValue("端口"); got != "2222" {
		t.Errorf("port = %q, want 2222", got)
	}
	if got := fieldValue("用户名"); got != "bob" {
		t.Errorf("username = %q, want bob", got)
	}
	if h.connector.calls != 0 {
		t.Errorf("opening the saved draft connected without pressing 连接")
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if tt.HasExactText("连接管理") {
		t.Fatalf("Escape did not close the manager")
	}

	// The pending profile was consumed: the ordinary 管理连接… entry resets to
	// the last used connection (alpha), not the previously clicked beta.
	if err := tt.Click("管理连接…"); err != nil {
		t.Fatalf("click 管理连接…: %v", err)
	}
	tt.Frame()
	if got := fieldValue("主机"); got != "a.example" {
		t.Errorf("reopened via 管理连接… host = %q, want last-used a.example", got)
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()

	// While connected to another profile, saved rows stay clickable to offer
	// one-click switch-host confirmation instead of forcing manual disconnect.
	h.connect("h.example", "u", 22)
	tt.Frame()
	for _, name := range []string{"alpha", "beta"} {
		info := shellTestButton(t, tt, name)
		if info.Disabled {
			t.Errorf("saved connection %q should be enabled for host switching while connected", name)
		}
		if !strings.Contains(info.Description, "点击切换到") {
			t.Errorf("saved connection %q tooltip = %q, want switch hint", name, info.Description)
		}
	}
	if err := tt.Click("beta"); err != nil {
		t.Fatalf("click beta while connected: %v", err)
	}
	tt.Frame()
	if !tt.HasText("切换到连接“beta”？") {
		t.Fatalf("clicking another saved connection while connected did not show switch confirmation; texts=%q", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("cancel switch dialog: %v", err)
	}
	tt.Frame()
	// After disconnecting the rows open their own draft again when no password is saved.
	if err := tt.Click("断开"); err != nil {
		t.Fatalf("click 断开: %v", err)
	}
	h.waitFor("disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	tt.Frame()
	if info := shellTestButton(t, tt, "beta"); info.Disabled {
		t.Errorf("saved connection remained disabled after disconnect")
	}
	if err := tt.Click("beta"); err != nil {
		t.Fatalf("click beta after disconnect: %v", err)
	}
	tt.Frame()
	if got := fieldValue("主机"); got != "b.example" {
		t.Errorf("host after reconnect click = %q, want b.example", got)
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	shellTestCheckDiagnostics(t, tt)
}

func TestOpenProfileRefusesWhileNotDisconnected(t *testing.T) {
	cfg := config.Default()
	profile := connTestProfile("a", "server-a", "a.example", 22, "viewer")
	cfg.Connections = []config.Connection{profile}
	h := connTestMount(t, cfg, newConnTestSecrets(), nil)
	h.a.Phase.Set(app.PhaseConnected)
	h.tt.Frame()
	h.conn.openProfile(profile)
	h.tt.Frame()
	if h.conn.Open.Peek() {
		t.Errorf("openProfile opened the manager while connected")
	}
	if h.conn.formError.Peek() != connNeedDisconnectMsg {
		t.Errorf("openProfile refusal error = %q, want %q", h.conn.formError.Peek(), connNeedDisconnectMsg)
	}
	h.a.Phase.Set(app.PhaseDisconnected)
	h.tt.Frame()
	h.conn.openProfile(profile)
	h.tt.Frame()
	if !h.conn.Open.Peek() {
		t.Errorf("openProfile did not open the manager while disconnected")
	}
	if got := h.field("主机").Value; got != "a.example" {
		t.Errorf("openProfile draft host = %q, want a.example", got)
	}
}

// ---------------------------------------------------------------------------
// P1-13: download dialog captures the session generation and does not stack
// ---------------------------------------------------------------------------

type downloadDialogReply struct {
	path string
	err  error
}

func TestDownloadDialogGenerationAndSingleFlight(t *testing.T) {
	oldSave := saveDownloadDialog
	t.Cleanup(func() {
		saveDownloadDialog = oldSave
		downloadDialogOpen.Store(false)
	})
	responses := make(chan downloadDialogReply, 8)
	started := make(chan struct{}, 8)
	var calls atomic.Int32
	saveDownloadDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		calls.Add(1)
		started <- struct{}{}
		r := <-responses
		return r.path, r.err
	}

	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	h.connect("h.example", "u", 22)
	h.a.Selected.Replace("/home/u/app.log")
	tt.Frame()
	waitCall := func(n int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for calls.Load() < n {
			tt.Frame()
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for save dialog call %d (calls=%d)", n, calls.Load())
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFlagReset := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for downloadDialogOpen.Load() {
			tt.Frame()
			if time.Now().After(deadline) {
				t.Fatalf("download dialog guard was not reset")
			}
			time.Sleep(time.Millisecond)
		}
		tt.Frame()
	}

	// A second click while the dialog is open does not open another dialog.
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载: %v", err)
	}
	waitCall(1)
	if !downloadDialogOpen.Load() {
		t.Fatalf("download dialog guard should be held while the save dialog is open")
	}
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("second click 下载: %v", err)
	}
	tt.Frame()
	time.Sleep(15 * time.Millisecond)
	tt.Frame()
	if got := calls.Load(); got != 1 {
		t.Fatalf("save dialog opened %d times, want 1 while first is still open", got)
	}
	// Canceling changes nothing and releases the guard for the next attempt.
	responses <- downloadDialogReply{path: ""}
	waitFlagReset()
	if h.a.Download.Peek() != nil || h.a.Banner.Peek() != nil {
		t.Errorf("canceled download dialog changed state: download=%+v banner=%+v", h.a.Download.Peek(), h.a.Banner.Peek())
	}

	// Stale generation: the dialog was opened under host A, the app
	// disconnected (and would reconnect to host B) before the user answered.
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载 for stale test: %v", err)
	}
	waitCall(2)
	h.a.Disconnect()
	h.waitFor("disconnected while dialog open", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	staleDest := filepath.Join(t.TempDir(), "stale.log")
	responses <- downloadDialogReply{path: staleDest}
	waitFlagReset()
	if _, err := os.Stat(staleDest); !os.IsNotExist(err) {
		t.Errorf("stale-generation dialog created destination file: err=%v", err)
	}
	if _, err := os.Stat(staleDest + ".part"); !os.IsNotExist(err) {
		t.Errorf("stale-generation dialog created .part file: err=%v", err)
	}
	if h.a.Download.Peek() != nil {
		t.Errorf("stale-generation dialog started a download: %+v", h.a.Download.Peek())
	}
	if b := h.a.Banner.Peek(); b != nil {
		t.Errorf("stale-generation dialog should be dropped silently, banner=%+v", b)
	}

	// Live generation: the download starts and completes at the chosen path.
	h.connect("h.example", "u", 22)
	h.a.Selected.Replace("/home/u/app.log")
	tt.Frame()
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载 for live test: %v", err)
	}
	waitCall(3)
	dest := filepath.Join(t.TempDir(), "app.log")
	responses <- downloadDialogReply{path: dest}
	waitFlagReset()
	h.waitFor("download completed", func() bool {
		if h.a.Download.Peek() != nil {
			return false
		}
		got, err := os.ReadFile(dest)
		return err == nil && string(got) == "hello log\nsecond line\n"
	})
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Errorf("completed download left a .part file: err=%v", err)
	}

	// Error path also releases the guard.
	saveDownloadDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		calls.Add(1)
		started <- struct{}{}
		return "", errors.New("dialog unavailable")
	}
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载 for error test: %v", err)
	}
	waitCall(4)
	waitFlagReset()
	if b := h.a.Banner.Peek(); b == nil || !strings.Contains(b.Message, "无法打开保存对话框") || !strings.Contains(b.Message, "dialog unavailable") {
		t.Errorf("save dialog failure banner = %+v, want dialog error", b)
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P1-14: connection UI and host-key dialogs are bound to their window
// ---------------------------------------------------------------------------

func TestConnectionUIWindowScopedHostKeyAndSubmit(t *testing.T) {
	results := make(chan connTestHostResult, 8)
	h := connTestMount(t, config.Default(), newConnTestSecrets(), connTestPromptConnector(results))
	var other *connectionUI
	ttOther := mgo.NewTester(func() {
		other = newConnectionUI(h.a, "window-b")
		other.Dialogs()
	}, 900, 560)
	t.Cleanup(ttOther.Close)
	if other == nil {
		t.Fatal("second connectionUI was not created")
	}
	pump := func() {
		h.tt.Frame()
		ttOther.Frame()
	}
	waitPrompt := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for h.a.PendingHostKey.Peek() == nil {
			pump()
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for PendingHostKey")
			}
			time.Sleep(time.Millisecond)
		}
		pump()
	}
	submit := func(windowID string) {
		t.Helper()
		_, err := h.a.SubmitConnectionForWindow(windowID, app.ConnectionInput{
			Host: "node.example.test", Port: 2222, Username: "tester",
			AuthMethod: config.AuthPassword, Password: "prompt-pw", RememberSecret: false,
		})
		if err != nil {
			t.Fatalf("SubmitConnectionForWindow(%q): %v", windowID, err)
		}
	}

	// Request initiated by window-b: only window-b's connection UI opens the
	// host-key dialog; closing the unrelated first window's UI must not answer
	// window-b's request.
	submit("window-b")
	waitPrompt()
	req := h.a.PendingHostKey.Peek()
	if req == nil || req.WindowID != "window-b" {
		t.Fatalf("PendingHostKey = %+v, want WindowID window-b", req)
	}
	if !other.hostOpen.Peek() || h.conn.hostOpen.Peek() {
		t.Fatalf("hostOpen other=%v first=%v, want true/false", other.hostOpen.Peek(), h.conn.hostOpen.Peek())
	}
	if !ttOther.HasExactText("首次连接此主机") {
		t.Errorf("window-b's dialog missing the host-key prompt")
	}
	if h.tt.HasExactText("首次连接此主机") || h.tt.HasText("信任并连接") {
		t.Errorf("first window showed another window's host-key dialog; texts: %q", h.tt.Texts())
	}
	h.conn.close()
	pump()
	if len(results) != 0 || h.a.PendingHostKey.Peek() != req || !other.hostOpen.Peek() {
		t.Fatalf("closing an unrelated window answered the prompt: results=%d pending=%v otherOpen=%v",
			len(results), h.a.PendingHostKey.Peek(), other.hostOpen.Peek())
	}
	// Answer from the owning window.
	if err := ttOther.Click("取消"); err != nil {
		t.Fatalf("click 取消 in owning window: %v", err)
	}
	pump()
	res := connTestRecvResult(t, results)
	if res.trusted || res.err != nil {
		t.Errorf("owning window 取消 decision = %+v, want false,nil", res)
	}
	if h.a.PendingHostKey.Peek() != nil || other.hostOpen.Peek() {
		t.Errorf("pending/open not cleared after owning window answered")
	}
	h.waitFor("disconnected after cancel", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })

	// The first window's own connection request opens only its own dialog;
	// closing the other window's UI must leave it pending.
	_, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "node.example.test", Port: 2222, Username: "tester",
		AuthMethod: config.AuthPassword, Password: "prompt-pw", RememberSecret: false,
	})
	if err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	waitPrompt()
	req = h.a.PendingHostKey.Peek()
	firstID := ""
	if wins := h.a.BrowserWindows(); len(wins) > 0 {
		firstID = wins[0].ID
	}
	if req == nil || req.WindowID != firstID {
		t.Fatalf("PendingHostKey.WindowID = %v, want first window %q", req, firstID)
	}
	if !h.conn.hostOpen.Peek() || other.hostOpen.Peek() {
		t.Fatalf("hostOpen first=%v other=%v, want true/false", h.conn.hostOpen.Peek(), other.hostOpen.Peek())
	}
	if !h.tt.HasExactText("首次连接此主机") {
		t.Errorf("first window's dialog missing the host-key prompt")
	}
	other.close()
	pump()
	if len(results) != 0 || h.a.PendingHostKey.Peek() != req || !h.conn.hostOpen.Peek() {
		t.Fatalf("closing window-b answered the first window's prompt: results=%d pending=%v firstOpen=%v",
			len(results), h.a.PendingHostKey.Peek(), h.conn.hostOpen.Peek())
	}
	// Closing the owning connectionUI declines only its own request.
	h.conn.close()
	pump()
	res = connTestRecvResult(t, results)
	if res.trusted || res.err != nil {
		t.Errorf("close decision = %+v, want false,nil", res)
	}
	if h.a.PendingHostKey.Peek() != nil || h.conn.hostOpen.Peek() {
		t.Errorf("closing owning connectionUI did not clear its prompt")
	}
}

// Closing a browser window declines the host-key request that window is
// showing (connUI.close from the root cleanup), releasing the dial goroutine.
func TestBrowserWindowCloseDeclinesOwnPendingHostKey(t *testing.T) {
	fs := shellTestNewFS()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, config.Default()); err != nil {
		t.Fatalf("save config: %v", err)
	}
	results := make(chan bool, 2)
	connector := &connTestConnector{fn: func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{
			Host: "node.example.test", Port: 2222,
			Algorithm: "ssh-ed25519", Fingerprint: "SHA256:window-close-test",
		})
		results <- trusted
		if err != nil {
			return nil, nil, "", err
		}
		if !trusted {
			return nil, nil, "", remote.Wrap(remote.KindHostKeyUnknown, "hostkey", errors.New("host key rejected"))
		}
		return fs, shellTestCloser{}, "", nil
	}}
	a, err := app.New(app.Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        newShellTestSecrets(),
		Connector:      connector,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	tt := mgo.NewTester(Root(a), 1000, 640)
	closed := false
	t.Cleanup(func() {
		if !closed {
			tt.Close()
		}
		a.Shutdown()
	})
	tt.Frame()
	if _, err := a.SubmitConnection(app.ConnectionInput{
		Host: "node.example.test", Port: 2222, Username: "u",
		AuthMethod: config.AuthPassword, Password: "pw", RememberSecret: false,
	}); err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !tt.HasExactText("首次连接此主机") {
		tt.Frame()
		if time.Now().After(deadline) {
			t.Fatalf("host-key dialog did not appear; texts: %q", tt.Texts())
		}
		time.Sleep(time.Millisecond)
	}
	req := a.PendingHostKey.Peek()
	if req == nil {
		t.Fatalf("PendingHostKey is nil while the dialog is shown")
	}
	wins := a.BrowserWindows()
	if len(wins) == 0 || req.WindowID != wins[0].ID {
		t.Fatalf("request WindowID = %q, want startup window %v", req.WindowID, wins)
	}

	tt.Close()
	closed = true
	select {
	case trusted := <-results:
		if trusted {
			t.Errorf("closing the window trusted the host key")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("closing the window left the host-key prompt waiting")
	}
	if a.PendingHostKey.Peek() != nil {
		t.Errorf("PendingHostKey still set after window cleanup")
	}
}

// ---------------------------------------------------------------------------
// P2-14: key-file picker ignores stale drafts and does not stack
// ---------------------------------------------------------------------------

func TestBrowseKeyFileDropsStaleResultAndPreventsReentry(t *testing.T) {
	oldOpen := openKeyFileDialog
	t.Cleanup(func() { openKeyFileDialog = oldOpen })
	calls := make(chan struct{}, 8)
	responses := make(chan []string, 8)
	var count atomic.Int32
	openKeyFileDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		count.Add(1)
		calls <- struct{}{}
		return <-responses, nil
	}
	h := connTestMount(t, config.Default(), newConnTestSecrets(), nil)
	h.openManager()
	h.tt.Click("私钥文件")
	h.tt.Frame()
	if _, ok := h.button("浏览…"); !ok {
		t.Fatalf("浏览… button missing in key auth mode")
	}
	waitCall := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for count.Load() < want {
			h.tt.Frame()
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for key picker call %d", want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for h.conn.browsingKey {
			h.tt.Frame()
			if time.Now().After(deadline) {
				t.Fatalf("key picker guard was not released")
			}
			time.Sleep(time.Millisecond)
		}
		h.tt.Frame()
	}

	// Start a picker, then replace the draft (新建连接) before it returns.
	if err := h.tt.Click("浏览…"); err != nil {
		t.Fatalf("click 浏览…: %v", err)
	}
	waitCall(1)
	if !h.conn.browsingKey {
		t.Fatalf("key picker guard should be held while the dialog is open")
	}
	if err := h.tt.Click("新建连接"); err != nil {
		t.Fatalf("click 新建连接 while picker open: %v", err)
	}
	h.tt.Frame()
	responses <- []string{"/keys/stale"}
	waitIdle()
	if got := h.conn.keyPath.Peek(); got != "" {
		t.Errorf("stale key picker result overwrote the new draft: keyPath=%q", got)
	}

	// Select key auth again, start a picker, and try to open another one.
	h.tt.Click("私钥文件")
	h.tt.Frame()
	if err := h.tt.Click("浏览…"); err != nil {
		t.Fatalf("click 浏览… second round: %v", err)
	}
	waitCall(2)
	if err := h.tt.Click("浏览…"); err != nil && count.Load() == 2 {
		// The second click may be swallowed by the button while a dialog is
		// pending; either way no new picker may start.
	}
	h.tt.Frame()
	time.Sleep(15 * time.Millisecond)
	h.tt.Frame()
	if got := count.Load(); got != 2 {
		t.Fatalf("key picker opened %d times, want 2 total (re-entry blocked)", got)
	}
	responses <- []string{"/keys/current"}
	waitIdle()
	if got := h.conn.keyPath.Peek(); got != "/keys/current" {
		t.Errorf("fresh key picker result = %q, want /keys/current", got)
	}
	if got := h.conn.draftSeq; got == 0 {
		t.Errorf("draft sequence should advance when the draft is replaced")
	}
}

// ---------------------------------------------------------------------------
// P1-15: navigation shortcuts
// ---------------------------------------------------------------------------

func TestBrowserNavigationShortcuts(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	tab.NavigateTo("/home/u/docs")
	h.waitFor("/home/u/docs ready", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
	})
	// Alt+Left goes back to /home/u.
	tt.Key(mgo.Alt, mgo.KeyLeft)
	h.waitFor("Alt+Left back to /home/u", func() bool {
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	// Alt+Right returns to /home/u/docs.
	tt.Key(mgo.Alt, mgo.KeyRight)
	h.waitFor("Alt+Right forward to /home/u/docs", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
	})
	// Alt+Up goes to the parent directory.
	tt.Key(mgo.Alt, mgo.KeyUp)
	h.waitFor("Alt+Up to /home/u", func() bool {
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	// F5 reloads the current directory.
	before := fs.listCount()
	tt.Key(0, mgo.KeyF5)
	h.waitFor("F5 refresh", func() bool {
		return fs.listCount() > before && tab.NavPhase.Peek() == app.NavReady
	})
	if tab.CurrentPath.Peek() != "/home/u" {
		t.Errorf("F5 changed path to %q", tab.CurrentPath.Peek())
	}

	// Disconnected: none of the shortcuts touches the tab or remote.
	if err := tt.Click("断开"); err != nil {
		t.Fatalf("click 断开: %v", err)
	}
	h.waitFor("disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	before = fs.listCount()
	tt.Key(mgo.Alt, mgo.KeyLeft)
	tt.Key(mgo.Alt, mgo.KeyRight)
	tt.Key(mgo.Alt, mgo.KeyUp)
	tt.Key(0, mgo.KeyF5)
	tt.Frame()
	time.Sleep(10 * time.Millisecond)
	tt.Frame()
	if got := fs.listCount(); got != before {
		t.Errorf("navigation shortcuts hit the remote while disconnected: list calls %d -> %d", before, got)
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P2-13: drop overlay filters own staged paths, resets on tab/phase change
// ---------------------------------------------------------------------------

func TestAcceptsUploadDragFiltersStagedPathsAndState(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	// Hold the first directory listing open so the connected-but-not-ready
	// state can be observed before the tab becomes NavReady.
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	fs.mu.Lock()
	fs.blockListDir, fs.blockListCh, fs.listStarted = "/home/u", block, started
	fs.mu.Unlock()
	if _, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "h.example", Port: 22, Username: "u",
		AuthMethod: config.AuthPassword, Password: "pw",
	}); err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	h.waitFor("connected while listing is held", func() bool {
		return h.a.Phase.Peek() == app.PhaseConnected
	})
	win := h.a.BrowserWindows()[0]
	tab := win.ActiveTabPeek()
	if acceptsUploadDrag(h.a, win, nil, true) {
		t.Errorf("overlay accepted while the active tab is still loading")
	}
	if acceptsUploadDrag(h.a, win, nil, false) {
		t.Errorf("over=false must hide the overlay")
	}
	close(block)
	h.waitFor("directory ready", func() bool {
		return h.a.Phase.Peek() == app.PhaseConnected && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	if !acceptsUploadDrag(h.a, win, nil, true) {
		t.Fatalf("connected ready browser should accept an external file hover")
	}

	// Start a virtual drag-out (and observe that our own in-flight drag with
	// no hover path list is not treated as an upload), and obtain a real
	// app-staged path through StartCopyFiles.
	var mu sync.Mutex
	var virtualDone func(error)
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, _ *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		virtualDone = done
		mu.Unlock()
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatalf("drag gesture did not start; texts: %q", tt.Texts())
	}
	if acceptsUploadDrag(h.a, win, nil, true) {
		t.Errorf("overlay accepted while this app's own drag-out is in flight")
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	h.waitFor("virtual drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return virtualDone != nil
	})
	if acceptsUploadDrag(h.a, win, nil, true) {
		t.Errorf("overlay accepted while virtual drag-out is in flight")
	}
	mu.Lock()
	vd := virtualDone
	mu.Unlock()
	vd(nil)
	tt.Release(mgo.Point{X: 600, Y: 400})

	var entry remote.Entry
	for _, e := range h.a.Entries.Peek() {
		if e.Name == "app.log" {
			entry = e
			break
		}
	}
	var stagedPaths []string
	copyDone := 0
	if err := h.a.StartCopyFiles([]remote.Entry{entry}, func(files []app.DragOutFile, err error) {
		if err != nil {
			t.Errorf("StartCopyFiles: %v", err)
		}
		stagedPaths = dragOutPaths(files)
		copyDone++
	}); err != nil {
		t.Fatalf("StartCopyFiles: %v", err)
	}
	h.waitFor("staged path ready", func() bool { return copyDone == 1 })
	staged := stagedPaths[0]
	if !h.a.IsStagedDragPath(staged) {
		t.Fatalf("drag-out path %q is not recognized as app-staged", staged)
	}
	if acceptsUploadDrag(h.a, win, []string{staged}, true) {
		t.Errorf("overlay accepted a hover carrying only app-staged paths")
	}
	if acceptsUploadDrag(h.a, win, []string{staged, ""}, true) {
		t.Errorf("overlay accepted a hover with only a staged path and an empty entry")
	}
	normal := filepath.Join(t.TempDir(), "dropped.txt")
	if err := os.WriteFile(normal, []byte("x"), 0o600); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	if !acceptsUploadDrag(h.a, win, []string{normal}, true) {
		t.Errorf("overlay rejected an external file hover")
	}
	if !acceptsUploadDrag(h.a, win, []string{staged, normal}, true) {
		t.Errorf("overlay rejected a hover with one staged and one external file")
	}
	// After the drag finished, a path-less external drag (legacy/other OS) is
	// accepted again.
	if !acceptsUploadDrag(h.a, win, nil, true) {
		t.Errorf("overlay stayed blocked after the drag-out completed")
	}
	// Disconnected: no overlay.
	h.a.Disconnect()
	h.waitFor("disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	if acceptsUploadDrag(h.a, win, []string{normal}, true) {
		t.Errorf("overlay accepted while disconnected")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestDropOverlayResetsOnTabAndPhaseChange(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 700)
	tt := h.tt
	h.connect("h.example", "u", 22)
	win := h.a.BrowserWindows()[0]

	local := writeDropFile(t, filepath.Join(t.TempDir(), "drop.txt"), []byte("drop"))
	data, err := transfer.FileData(local)
	if err != nil {
		t.Fatalf("FileData: %v", err)
	}
	center := mgo.Point{X: 520, Y: 360}
	if !tt.DragData(center, data, transfer.Copy) {
		t.Fatalf("window did not accept data drag")
	}
	tt.Frame()
	if !tt.HasText("松开以上传到当前目录") {
		t.Fatalf("drop overlay not shown on hover; texts: %q", tt.Texts())
	}
	// Switching the active tab clears the overlay without needing a dragleave.
	win.AddTab()
	tt.Frame()
	if tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay stayed after the active tab changed; texts: %q", tt.Texts())
	}
	h.waitFor("new tab ready", func() bool {
		t := win.ActiveTabPeek()
		return t != nil && t.NavPhase.Peek() == app.NavReady
	})
	tt.DragDataOut()
	tt.Frame()

	// Disconnect while hovering clears it as well.
	if !tt.DragData(center, data, transfer.Copy) {
		t.Fatalf("window did not accept second data drag")
	}
	tt.Frame()
	if !tt.HasText("松开以上传到当前目录") {
		t.Fatalf("drop overlay not shown on second hover; texts: %q", tt.Texts())
	}
	h.a.Disconnect()
	h.waitFor("disconnected while hovering", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	tt.Frame()
	if tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay stayed after disconnect; texts: %q", tt.Texts())
	}
	tt.DragDataOut()
	tt.Frame()
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P2-13: sequential Done callbacks for drag-out attempts
// ---------------------------------------------------------------------------

func TestDragOutLateEmptyDoneDoesNotStealStagedDrag(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)
	var beforeSeq uint64
	if n := h.a.Notice.Peek(); n != nil {
		beforeSeq = n.Seq
	}

	var mu sync.Mutex
	var virtualDone func(error)
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, _ *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		virtualDone = done
		mu.Unlock()
		// Hold Done: the virtual drag stays in flight while the immediate empty
		// drag's Done arrives late.
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatalf("drag gesture did not start; texts: %q", tt.Texts())
	}
	h.waitFor("virtual drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return virtualDone != nil
	})

	// The immediate placeholder drag reports the expected "no representations"
	// error AFTER the virtual drag already started. It must be ignored: the
	// real drag is still pending, so no warning notice may appear.
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	tt.Frame()
	if n := h.a.Notice.Peek(); n != nil && n.Seq != beforeSeq {
		t.Fatalf("late placeholder Done leaked a notice: %#v", n)
	}
	// The virtual drag's own Done (bound to its seq) reports its error once.
	mu.Lock()
	done := virtualDone
	mu.Unlock()
	done(errors.New("destination refused"))
	tt.Frame()
	n := h.a.Notice.Peek()
	wantDesc := remote.Friendly(errors.New("destination refused"))
	if n == nil || n.Seq != beforeSeq+1 || n.Title != "无法拖出文件" || n.Description != wantDesc {
		t.Fatalf("virtual drag Done notice = %#v, want one 无法拖出文件/%s", n, wantDesc)
	}
	// Replaying the placeholder Done (should never happen twice) changes
	// nothing either.
	tt.Release(mgo.Point{X: 400, Y: 400})
	tt.Frame()
	if got := h.a.Notice.Peek(); got != nil && got.Seq != n.Seq {
		t.Errorf("unexpected additional notice after drag release: %#v", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P2-14: address bar and breadcrumb click targets
// ---------------------------------------------------------------------------

func TestAddressBreadcrumbClickNavigatesWithoutEnteringEdit(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	tt := h.tt
	h.connect("h.example", "u", 22)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	tab.NavigateTo("/home/u/docs")
	h.waitFor("/home/u/docs ready", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	info, ok := tt.AccessByRole(mgo.RoleButton, "home")
	if !ok {
		t.Fatalf("home breadcrumb button missing; access: %s", shellTestAccessSummary(tt))
	}
	tt.ClickAt(info.Bounds.Center())
	h.waitFor("navigated to /home via crumb", func() bool {
		return tab.CurrentPath.Peek() == "/home" && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	if tt.HasExactText("远程路径") {
		t.Errorf("clicking a breadcrumb button also entered address editing; texts: %q", tt.Texts())
	}
	// Clicking the blank tail of the breadcrumb row still enters editing.
	r, ok := tt.Find("地址栏")
	if !ok {
		t.Fatal("address bar not found")
	}
	tt.ClickAt(mgo.Point{X: r.X + r.W - 8, Y: r.Y + r.H/2})
	tt.Frame()
	if !tt.HasExactText("远程路径") {
		t.Errorf("clicking the breadcrumb row's blank area did not start editing")
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P2-14: settings status/cache panels update in place and disable when idle
// ---------------------------------------------------------------------------

func TestSettingsCachePanelsKeepIdentityAndDisableWhenInactive(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"], uiFileEntry("/home/u/photo.png", 100, now))...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1000, 900)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper on: %v", err)
	}
	if err := tt.Click("同意并启用"); err != nil {
		t.Fatalf("agree: %v", err)
	}
	h.waitFor("thumbnail helper active", func() bool {
		st := h.a.ThumbnailState.Peek()
		return st.Active && st.CacheKnown
	})
	tt.Frame()
	refresh := shellTestButton(t, tt, "刷新用量")
	if refresh.Disabled {
		t.Fatalf("刷新用量 disabled while the helper is active")
	}
	if shellTestButton(t, tt, "清空缓存").Disabled {
		t.Fatalf("清空缓存 disabled while the helper is active")
	}
	if err := tt.Focus("刷新用量"); err != nil {
		t.Fatalf("focus 刷新用量: %v", err)
	}
	if !tt.Focused("刷新用量") {
		t.Fatalf("刷新用量 did not take focus")
	}
	before := h.a.ThumbnailState.Peek()
	next := before
	next.Cache.Hits += 7
	next.Cache.Misses += 3
	next.Cache.UsedBytes += 4096
	next.Cache.Entries++
	h.a.ThumbnailState.Set(next)
	tt.Frame()
	// A cache-count refresh updates the text bindings in place: the focused
	// button is the same element and keeps keyboard focus.
	if !tt.Focused("刷新用量") {
		t.Errorf("cache update rebuilt the settings subtree and dropped focus")
	}
	wantUsage := fmt.Sprintf("已用 %s / %s · %d 项 · 可用",
		app.FormatSize(int64(next.Cache.UsedBytes), false),
		app.FormatSize(int64(next.Cache.MaxBytes), false), next.Cache.Entries)
	if !tt.HasText(wantUsage) {
		t.Errorf("updated cache usage %q not shown; texts: %q", wantUsage, tt.Texts())
	}
	wantCounters := fmt.Sprintf("命中 %d · 未命中 %d · 淘汰 %d · 写入 %d · 错误 %d",
		next.Cache.Hits, next.Cache.Misses, next.Cache.Evictions, next.Cache.Writes, next.Cache.Errors)
	if !tt.HasText(wantCounters) {
		t.Errorf("updated cache counters %q not shown; texts: %q", wantCounters, tt.Texts())
	}

	// When the helper is not active, refresh/clear (and confirming a clear)
	// are disabled and the retry row appears.
	off := next
	off.Active = false
	off.Starting = false
	h.a.ThumbnailState.Set(off)
	tt.Frame()
	if !shellTestButton(t, tt, "刷新用量").Disabled {
		t.Errorf("刷新用量 should be disabled while the helper is not active")
	}
	if !shellTestButton(t, tt, "清空缓存").Disabled {
		t.Errorf("清空缓存 should be disabled while the helper is not active")
	}
	if !tt.HasExactText("重试启用") {
		t.Errorf("重试启用 missing while the helper is not active; texts: %q", tt.Texts())
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestSettingsEmptyHintPointsToSidebarConnect(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 900, 560)
	tt := h.tt
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	want := "还没有保存的连接。请先通过左侧栏底部的“连接”创建并保存连接。"
	if !tt.HasExactText(want) {
		t.Errorf("empty settings hint missing; want %q; texts: %q", want, tt.Texts())
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P3-3: upload card shows 0-byte size correctly and Index/Count for batches
// ---------------------------------------------------------------------------

func TestStatusBarUploadBatchIndexAndZeroByteSize(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	tt := h.tt
	h.connect("h.example", "u", 22)
	h.a.Upload.Set(&app.UploadState{
		Name: "empty.txt", Dest: "/home/u/empty.txt", Dir: "/home/u",
		Written: 0, Total: 0, Index: 2, Count: 3,
	})
	tt.Frame()
	if !tt.HasText("0 B / 0 B") {
		t.Errorf("zero-byte upload should show 0 B / 0 B, not 未知大小; texts: %q", tt.Texts())
	}
	if tt.HasText("未知大小") {
		t.Errorf("zero-byte upload wrongly showed 未知大小; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("2/3") {
		t.Errorf("multi-file upload batch index/count 2/3 missing; texts: %q", tt.Texts())
	}
	h.a.Upload.Set(&app.UploadState{Name: "solo.txt", Dest: "/home/u/solo.txt", Dir: "/home/u", Written: 5, Total: 5, Index: 1, Count: 1})
	tt.Frame()
	if tt.HasExactText("1/1") {
		t.Errorf("single-file upload should not show a batch counter")
	}
	h.a.Upload.Set(nil)
	tt.Frame()
	h.a.Download.Set(&app.DownloadState{Name: "empty.bin", Dest: `C:\tmp\empty.bin`, Written: 0, Total: 0})
	tt.Frame()
	if !tt.HasText("0 B / 0 B") {
		t.Errorf("zero-byte download should show 0 B / 0 B; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

// ---------------------------------------------------------------------------
// P3-9: video seek timers are replaced and cleaned up
// ---------------------------------------------------------------------------

func TestPreviewVideoSeekTimersReplacedAndCleanedUp(t *testing.T) {
	inner := newPreviewTestDecoder(20, 100*time.Millisecond) // 2 s
	p := newPreviewTestPlayer(t, inner)
	inner2 := newPreviewTestDecoder(20, 100*time.Millisecond)
	p2 := newPreviewTestPlayer(t, inner2)
	h := newPreviewHarness(t, 460, 460, func(c *previewController) {
		c.openURL = func(url string) (*mgo.VideoPlayer, error) {
			if strings.HasSuffix(url, "/v/tok-timers-2") {
				return p2, nil
			}
			return p, nil
		}
	})
	tt := h.tt
	h.v.Preview.Set(videoModel("tok-timers", "clip.mp4"))
	tt.Frame()
	if err := tt.Focus("播放进度"); err != nil {
		t.Fatalf("focus progress slider: %v", err)
	}
	tt.Key(0, mgo.KeyRight)
	first := tt.Timers()
	if first == 0 {
		t.Fatalf("a keyboard seek should schedule the grace timer")
	}
	// Another key press cancels the previous timer rather than stacking one.
	tt.Key(0, mgo.KeyRight)
	if second := tt.Timers(); second != first {
		t.Errorf("seek timer count after repeated key = %d, want %d (old timer canceled)", second, first)
	}
	// Replacing the video model disposes the controls and cancels the timer.
	h.v.Preview.Set(previewTextModel("next.txt", "done"))
	tt.Frame()
	if got := tt.Timers(); got != 0 {
		t.Errorf("seek timer survived player replacement: %d timers pending", got)
	}
	// A release timer is cancelled by root cleanup too.
	h.v.Preview.Set(videoModel("tok-timers-2", "clip.mp4"))
	tt.Frame()
	if err := tt.Focus("播放进度"); err != nil {
		t.Fatalf("focus progress slider again: %v", err)
	}
	tt.Key(0, mgo.KeyRight)
	if tt.Timers() == 0 {
		t.Fatalf("expected a pending timer before closing the viewer")
	}
	tt.Close()
	if got := tt.Timers(); got != 0 {
		t.Errorf("viewer cleanup left %d seek timers pending", got)
	}
}

// ---------------------------------------------------------------------------
// Architecture: the sidebar survives tab switches
// ---------------------------------------------------------------------------

func TestSidebarSurvivesActiveTabSwitch(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 700)
	tt := h.tt
	h.connect("h.example", "u", 22)
	tt.Frame()
	if err := tt.Focus("设置"); err != nil {
		t.Fatalf("focus sidebar 设置: %v", err)
	}
	if !tt.Focused("设置") {
		t.Fatalf("sidebar 设置 did not take focus")
	}
	win := h.a.BrowserWindows()[0]
	win.AddTab()
	h.waitFor("new tab ready", func() bool {
		t := win.ActiveTabPeek()
		return t != nil && t.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	if !tt.Focused("设置") {
		t.Errorf("switching the active tab rebuilt the sidebar and dropped its focus")
	}
	if !tt.HasExactText("已保存的连接") && !tt.HasText("还没有保存的连接") {
		// Sidebar's saved connections section must still be present.
		t.Errorf("sidebar content missing after tab switch; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}
