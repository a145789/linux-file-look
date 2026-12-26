package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func uploadWaitIdle(env *testEnv, what string) {
	env.t.Helper()
	env.pumpUntil(what, func() bool {
		return env.app.Upload.Peek() == nil && env.app.UploadPrompt.Peek() == nil
	})
}

func writeLocalFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %q: %v", p, err)
	}
}

func TestUploadDropFilesAndFolders(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()
	listsBefore := fsys.listCount(home)

	local := t.TempDir()
	fileA := filepath.Join(local, "a.txt")
	fileB := filepath.Join(local, "b.bin")
	dataA := []byte("hello upload")
	dataB := bytes.Repeat([]byte("B"), 300<<10)
	writeLocalFile(t, fileA, dataA)
	writeLocalFile(t, fileB, dataB)
	folder := filepath.Join(local, "folder")
	inner := filepath.Join(folder, "inner.txt")
	nested := filepath.Join(folder, "nested", "sub.txt")
	writeLocalFile(t, inner, []byte("inner"))
	writeLocalFile(t, nested, []byte("sub"))

	if err := a.StartUploadDrop(tab, []string{fileA, fileB, folder}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	if a.Upload.Peek() == nil {
		t.Fatal("Upload state must be visible while the batch runs")
	}
	uploadWaitIdle(env, "upload batch finished")
	env.pumpUntil("tab refreshed after upload", func() bool {
		return tab.NavPhase.Peek() == NavReady && slices.Contains(fsys.dirEntryNames(home), "a.txt")
	})
	if got, ok := fsys.fileContent(home + "/a.txt"); !ok || !bytes.Equal(got, dataA) {
		t.Fatalf("a.txt content = %q ok=%v", got, ok)
	}
	if got, ok := fsys.fileContent(home + "/b.bin"); !ok || !bytes.Equal(got, dataB) {
		t.Fatalf("b.bin content len=%d ok=%v", len(got), ok)
	}
	if got, ok := fsys.fileContent(home + "/folder/inner.txt"); !ok || string(got) != "inner" {
		t.Fatalf("folder/inner.txt = %q ok=%v", got, ok)
	}
	if got, ok := fsys.fileContent(home + "/folder/nested/sub.txt"); !ok || string(got) != "sub" {
		t.Fatalf("folder/nested/sub.txt = %q ok=%v", got, ok)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("temporary upload files left behind: %v", temps)
	}
	mkdirs, creates, removes, renames := fsys.uploadSnapshot()
	if !slices.Contains(mkdirs, home+"/folder") || !slices.Contains(mkdirs, home+"/folder/nested") {
		t.Errorf("mkdir calls = %v", mkdirs)
	}
	if len(renames) != 4 {
		t.Errorf("rename calls = %v, want 4", renames)
	}
	if len(removes) != 0 {
		t.Errorf("unexpected removes for new files: %v", removes)
	}
	for _, c := range creates {
		if !strings.Contains(filepath.Base(c), ".lfl-upload-") {
			t.Errorf("file was not written through a temporary name: %q", c)
		}
	}
	if n := fsys.listCount(home); n <= listsBefore {
		t.Errorf("tab was not refreshed after upload: list calls %d -> %d", listsBefore, n)
	}
	notice := a.Notice.Peek()
	if notice == nil || notice.Kind != NoticeSuccess || notice.Title != "上传完成" || !strings.Contains(notice.Description, "4 个文件") {
		t.Errorf("completion notice = %#v", notice)
	}
	if got := fileText(t, fileA); got != string(dataA) {
		t.Errorf("local source file changed: %q", got)
	}
}

func TestUploadConflictPromptOverwriteAndCancel(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", []byte("old"))
	fsys.setDir(home, fileEntry(home+"/a.txt", []byte("old"), time.Time{}))
	env, a, tab, _ := newUploadScriptEnv(t, fsys)
	win, _ := a.tabWindow(tab)

	local := t.TempDir()
	fileA := filepath.Join(local, "a.txt")
	writeLocalFile(t, fileA, []byte("new content"))

	if err := a.StartUploadDrop(tab, []string{fileA}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	prompt := a.UploadPrompt.Peek()
	if prompt.Dir != home || prompt.WindowID != win.ID || prompt.Files != 1 {
		t.Errorf("prompt = %#v", prompt)
	}
	if !slices.Contains(prompt.Conflicts, "a.txt") {
		t.Errorf("conflicts = %v, want a.txt", prompt.Conflicts)
	}
	// Nothing may be written before the user confirms.
	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "old" {
		t.Fatalf("remote target changed before confirmation: %q", got)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Fatalf("temporary file created before confirmation: %v", temps)
	}
	if _, creates, _, _ := fsys.uploadSnapshot(); len(creates) != 0 {
		t.Fatalf("Create called before confirmation: %v", creates)
	}

	a.AnswerUploadPrompt(true)
	uploadWaitIdle(env, "overwrite upload finished")
	env.pumpUntil("tab refreshed", func() bool { return tab.NavPhase.Peek() == NavReady })
	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "new content" {
		t.Fatalf("remote target after overwrite = %q", got)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("temporary upload files left behind: %v", temps)
	}
	_, _, removes, _ := fsys.uploadSnapshot()
	if slices.Contains(removes, home+"/a.txt") {
		t.Errorf("atomic overwrite removed the old target first: removes=%v", removes)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeSuccess || n.Title != "上传完成" {
		t.Errorf("notice after overwrite = %#v", n)
	}

	// Declining the prompt cancels the batch and leaves the remote file alone.
	writeLocalFile(t, fileA, []byte("newer"))
	if err := a.StartUploadDrop(tab, []string{fileA}); err != nil {
		t.Fatalf("second StartUploadDrop: %v", err)
	}
	env.pumpUntil("second conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	a.AnswerUploadPrompt(false)
	uploadWaitIdle(env, "declined upload finished")
	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "new content" {
		t.Fatalf("declined upload changed remote file: %q", got)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeInfo || n.Title != "上传已取消" {
		t.Errorf("notice after decline = %#v", n)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("declined upload left temp files: %v", temps)
	}
}

func TestUploadCancelMidWriteCleansTempAndKeepsTarget(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setFile(home+"/keep.bin", []byte("keep"))
	fsys.setDir(home, fileEntry(home+"/keep.bin", []byte("keep"), time.Time{}))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()

	local := t.TempDir()
	file := filepath.Join(local, "keep.bin")
	writeLocalFile(t, file, bytes.Repeat([]byte("N"), 256<<10))
	entered := make(chan struct{}, 1)
	fsys.setUploadWriteHook(func(ctx context.Context, p string, b []byte) (int, error) {
		if strings.Contains(filepath.Base(p), ".lfl-upload-") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return 0, remote.Wrap(remote.KindCanceled, "write", ctx.Err())
		}
		return len(b), nil
	})

	if err := a.StartUploadDrop(tab, []string{file}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	a.AnswerUploadPrompt(true)
	env.pumpUntil("upload write entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	a.CancelUpload()
	if st := a.Upload.Peek(); st == nil || !st.Canceling {
		t.Fatalf("Upload state after cancel = %#v", st)
	}
	uploadWaitIdle(env, "canceled upload finished")
	if got, _ := fsys.fileContent(home + "/keep.bin"); string(got) != "keep" {
		t.Fatalf("canceled upload changed the existing target: %q", got)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("canceled upload left temp files: %v", temps)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeInfo || n.Title != "上传已取消" {
		t.Errorf("notice after cancel = %#v", n)
	}
}

func TestUploadWriteFailureCleansTempAndReports(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()
	local := t.TempDir()
	file := filepath.Join(local, "fail.bin")
	writeLocalFile(t, file, []byte("payload"))
	fsys.setUploadWriteHook(func(ctx context.Context, p string, b []byte) (int, error) {
		return 0, remote.Wrap(remote.KindPermission, "write", os.ErrPermission)
	})
	if err := a.StartUploadDrop(tab, []string{file}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	uploadWaitIdle(env, "failed upload finished")
	if _, ok := fsys.fileContent(home + "/fail.bin"); ok {
		t.Fatal("failed upload must not create the target")
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("failed upload left temp files: %v", temps)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || n.Title != "上传失败" || !strings.Contains(n.Description, "没有写入权限") {
		t.Errorf("failure notice = %#v", n)
	}
}

func TestUploadQueueAndGuards(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	tab := a.primaryTab()

	local := t.TempDir()
	first := filepath.Join(local, "first.txt")
	second := filepath.Join(local, "second.txt")
	writeLocalFile(t, first, []byte("first"))
	writeLocalFile(t, second, []byte("second"))

	// Disconnected drop is rejected with a notice.
	if err := a.StartUploadDrop(tab, []string{first}); err == nil {
		t.Fatal("StartUploadDrop succeeded while disconnected")
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeWarning || !strings.Contains(n.Title, "未连接") {
		t.Errorf("disconnected notice = %#v", n)
	}
	if err := a.StartUploadDrop(nil, []string{first}); err == nil {
		t.Fatal("StartUploadDrop with nil tab must fail")
	}

	env.connectOK()
	// Empty paths are rejected without starting a batch.
	if err := a.StartUploadDrop(tab, nil); err == nil {
		t.Fatal("StartUploadDrop with no paths must fail")
	}

	// Block the first batch in its write, queue a second batch, then release.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fsys.setUploadWriteHook(func(ctx context.Context, p string, b []byte) (int, error) {
		if strings.Contains(filepath.Base(p), ".lfl-upload-") {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return 0, remote.Wrap(remote.KindCanceled, "write", ctx.Err())
			}
		}
		return len(b), nil
	})
	if err := a.StartUploadDrop(tab, []string{first}); err != nil {
		t.Fatalf("first drop: %v", err)
	}
	if err := a.StartUploadDrop(tab, []string{second}); err != nil {
		t.Fatalf("second drop: %v", err)
	}
	env.pumpUntil("first batch writing", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	if _, ok := fsys.fileContent(home + "/second.txt"); ok {
		t.Fatal("queued batch started before the active batch finished")
	}
	close(release)
	uploadWaitIdle(env, "queued uploads finished")
	if got, ok := fsys.fileContent(home + "/first.txt"); !ok || string(got) != "first" {
		t.Fatalf("first.txt = %q ok=%v", got, ok)
	}
	if got, ok := fsys.fileContent(home + "/second.txt"); !ok || string(got) != "second" {
		t.Fatalf("second.txt = %q ok=%v", got, ok)
	}
}

func TestUploadPromptCanceledWhenDroppingWindowClosed(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", []byte("old"))
	fsys.setDir(home, fileEntry(home+"/a.txt", []byte("old"), time.Time{}))
	env, a, tab, script := newUploadScriptEnv(t, fsys)
	win, _ := a.tabWindow(tab)
	// Open a peer window so removing the dropping window does not shut the
	// app down; the upload belongs to the app, not to that window.
	peer := a.OpenDirectoryInNewWindow(home)
	if peer == nil {
		t.Fatal("OpenDirectoryInNewWindow failed")
	}
	env.pumpUntil("peer window ready", func() bool {
		t := peer.ActiveTabPeek()
		return t != nil && t.NavPhase.Peek() == NavReady
	})

	local := t.TempDir()
	file := filepath.Join(local, "a.txt")
	writeLocalFile(t, file, []byte("new"))
	// Hold the preflight Lstat so the window can be removed before the prompt.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	script.scriptMu.Lock()
	script.lstatHook = func(ctx context.Context, p string) (remote.Entry, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return fileEntry(p, []byte("old"), time.Time{}), nil
	}
	script.scriptMu.Unlock()
	if err := a.StartUploadDrop(tab, []string{file}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("preflight stat entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	a.RemoveBrowserWindow(win)
	close(release)
	uploadWaitIdle(env, "upload canceled after window removal")
	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "old" {
		t.Fatalf("remote file changed without confirmation: %q", got)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeInfo || n.Title != "上传已取消" {
		t.Errorf("notice after window removal = %#v", n)
	}
}

func newUploadScriptEnv(t *testing.T, fsys *fakeFS) (*testEnv, *App, *BrowserTab, *uploadScriptFS) {
	t.Helper()
	env := newTestEnv(t, fsys)
	script := &uploadScriptFS{fakeFS: fsys}
	connectEnvWithFS(env, script)
	return env, env.app, env.app.primaryTab(), script
}

func TestUploadOverwriteAtomicReplaceFailureKeepsOriginal(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", []byte("old"))
	fsys.setDir(home, fileEntry(home+"/a.txt", []byte("old"), time.Time{}))
	env, a, tab, script := newUploadScriptEnv(t, fsys)

	local := t.TempDir()
	file := filepath.Join(local, "a.txt")
	writeLocalFile(t, file, []byte("new"))
	script.scriptMu.Lock()
	script.replaceErr = remote.Wrap(remote.KindPermission, "replace", os.ErrPermission)
	script.scriptMu.Unlock()

	if err := a.StartUploadDrop(tab, []string{file}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	a.AnswerUploadPrompt(true)
	uploadWaitIdle(env, "failed atomic replacement finished")

	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "old" {
		t.Fatalf("failed replacement changed target to %q", got)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("failed replacement left temp files: %v", temps)
	}
	_, _, removes, renames := fsys.uploadSnapshot()
	if slices.Contains(removes, home+"/a.txt") {
		t.Errorf("failed replacement removed original target: removes=%v", removes)
	}
	if len(renames) != 0 {
		t.Errorf("unexpected fallback rename after non-unsupported replace failure: %v", renames)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || n.Title != "上传失败" || !strings.Contains(n.Description, "没有写入权限") {
		t.Errorf("failure notice = %#v", n)
	}

	script.scriptMu.Lock()
	script.replaceErr = nil
	script.scriptMu.Unlock()
	if err := a.StartUploadDrop(tab, []string{file}); err != nil {
		t.Fatalf("second StartUploadDrop: %v", err)
	}
	env.pumpUntil("second conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	a.AnswerUploadPrompt(true)
	uploadWaitIdle(env, "atomic overwrite finished")
	if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "new" {
		t.Fatalf("atomic overwrite target = %q, want new", got)
	}
	_, _, removes, _ = fsys.uploadSnapshot()
	if slices.Contains(removes, home+"/a.txt") {
		t.Errorf("successful atomic overwrite removed target first: removes=%v", removes)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("atomic overwrite left temp files: %v", temps)
	}
	hasReplace := false
	for _, op := range script.operations() {
		if strings.HasPrefix(op, "replace ") {
			hasReplace = true
		}
	}
	if !hasReplace {
		t.Errorf("confirmed overwrite did not call Replace: %v", script.operations())
	}
}

func TestUploadNewFileDoesNotReplaceTargetAppearingAfterPreflight(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env, a, tab, _ := newUploadScriptEnv(t, fsys)
	local := filepath.Join(t.TempDir(), "race.txt")
	writeLocalFile(t, local, []byte("uploaded content"))

	var appeared atomic.Bool
	fsys.setUploadWriteHook(func(ctx context.Context, p string, b []byte) (int, error) {
		if strings.Contains(path.Base(p), ".lfl-upload-") && appeared.CompareAndSwap(false, true) {
			fsys.setFile(home+"/race.txt", []byte("newcomer"))
			fsys.mu.Lock()
			fsys.dirs[home] = append(fsys.dirs[home], fileEntry(home+"/race.txt", []byte("newcomer"), time.Time{}))
			fsys.mu.Unlock()
		}
		return len(b), nil
	})

	if err := a.StartUploadDrop(tab, []string{local}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	uploadWaitIdle(env, "raced upload finished")
	if !appeared.Load() {
		t.Fatal("test did not create the competing target before rename")
	}
	if got, _ := fsys.fileContent(home + "/race.txt"); string(got) != "newcomer" {
		t.Fatalf("new file without overwrite confirmation replaced target: %q", got)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("raced upload left temp files: %v", temps)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeWarning || n.Title != "上传失败" {
		t.Errorf("raced upload notice = %#v", n)
	}
}

func TestUploadOverwriteFallbackWithoutPosixRename(t *testing.T) {
	setup := func(t *testing.T) (*testEnv, *App, *BrowserTab, *uploadScriptFS, *fakeFS, string) {
		t.Helper()
		home := "/home/tester"
		fsys := newFakeFS(home)
		fsys.setFile(home+"/a.txt", []byte("old"))
		fsys.setDir(home, fileEntry(home+"/a.txt", []byte("old"), time.Time{}))
		env, a, tab, script := newUploadScriptEnv(t, fsys)
		script.scriptMu.Lock()
		script.replaceUnsupported = true
		script.scriptMu.Unlock()
		file := filepath.Join(t.TempDir(), "a.txt")
		writeLocalFile(t, file, []byte("new"))
		return env, a, tab, script, fsys, file
	}
	beginOverwrite := func(t *testing.T, env *testEnv, a *App, tab *BrowserTab, file string) {
		t.Helper()
		if err := a.StartUploadDrop(tab, []string{file}); err != nil {
			t.Fatalf("StartUploadDrop: %v", err)
		}
		env.pumpUntil("conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
		a.AnswerUploadPrompt(true)
	}

	t.Run("backup then install and remove backup", func(t *testing.T) {
		home := "/home/tester"
		env, a, tab, _, fsys, file := setup(t)
		beginOverwrite(t, env, a, tab, file)
		uploadWaitIdle(env, "fallback overwrite finished")
		if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "new" {
			t.Fatalf("fallback target = %q, want new", got)
		}
		if temps := fsys.tempUploadFiles(); len(temps) != 0 {
			t.Errorf("fallback left temp/backup files: %v", temps)
		}
		_, _, removes, renames := fsys.uploadSnapshot()
		if slices.Contains(removes, home+"/a.txt") {
			t.Errorf("fallback removed original target directly: removes=%v", removes)
		}
		if len(renames) != 2 {
			t.Fatalf("fallback renames = %v, want target->backup then temp->target", renames)
		}
		if renames[0][0] != home+"/a.txt" || renames[1][1] != home+"/a.txt" ||
			!strings.Contains(path.Base(renames[0][1]), ".lfl-upload-") ||
			!strings.Contains(path.Base(renames[1][0]), ".lfl-upload-") {
			t.Errorf("unexpected fallback rename sequence: %v", renames)
		}
		if !slices.Contains(removes, renames[0][1]) {
			t.Errorf("backup %q was not cleaned up: removes=%v", renames[0][1], removes)
		}
		if n := a.Notice.Peek(); n == nil || n.Kind != NoticeSuccess || n.Title != "上传完成" {
			t.Errorf("fallback completion notice = %#v", n)
		}
	})

	t.Run("install failure restores original", func(t *testing.T) {
		home := "/home/tester"
		env, a, tab, script, fsys, file := setup(t)
		var installAttempt int
		script.scriptMu.Lock()
		script.renameHook = func(ctx context.Context, oldPath, newPath string) (bool, error) {
			if oldPath == home+"/a.txt" {
				return false, nil // target -> backup
			}
			if newPath == home+"/a.txt" {
				installAttempt++
				if installAttempt == 1 {
					return true, remote.Wrap(remote.KindPermission, "rename", os.ErrPermission)
				}
			}
			return false, nil
		}
		script.scriptMu.Unlock()
		beginOverwrite(t, env, a, tab, file)
		uploadWaitIdle(env, "failed fallback finished")

		if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "old" {
			t.Fatalf("failed fallback target = %q, want restored old content", got)
		}
		if temps := fsys.tempUploadFiles(); len(temps) != 0 {
			t.Errorf("failed fallback left temp/backup files: %v", temps)
		}
		_, _, removes, _ := fsys.uploadSnapshot()
		if slices.Contains(removes, home+"/a.txt") {
			t.Errorf("fallback failure removed original target: removes=%v", removes)
		}
		if n := a.Notice.Peek(); n == nil || n.Kind != NoticeWarning || n.Title != "上传失败" || !strings.Contains(n.Description, "没有写入权限") {
			t.Errorf("failed fallback notice = %#v", n)
		}
	})

	t.Run("cancel during install restores original", func(t *testing.T) {
		home := "/home/tester"
		env, a, tab, script, fsys, file := setup(t)
		entered := make(chan struct{}, 1)
		var mu sync.Mutex
		installAttempts := 0
		script.scriptMu.Lock()
		script.renameHook = func(ctx context.Context, oldPath, newPath string) (bool, error) {
			if oldPath == home+"/a.txt" {
				return false, nil
			}
			if newPath != home+"/a.txt" {
				return false, nil
			}
			mu.Lock()
			installAttempts++
			attempt := installAttempts
			mu.Unlock()
			if attempt == 1 {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return true, remote.Wrap(remote.KindCanceled, "rename", ctx.Err())
			}
			return false, nil // restore uses the independent cleanup context
		}
		script.scriptMu.Unlock()
		beginOverwrite(t, env, a, tab, file)
		env.pumpUntil("fallback install entered", func() bool {
			select {
			case <-entered:
				return true
			default:
				return false
			}
		})
		a.CancelUpload()
		uploadWaitIdle(env, "canceled fallback finished")
		if got, _ := fsys.fileContent(home + "/a.txt"); string(got) != "old" {
			t.Fatalf("canceled fallback target = %q, want restored old content", got)
		}
		if temps := fsys.tempUploadFiles(); len(temps) != 0 {
			t.Errorf("canceled fallback left temp/backup files: %v", temps)
		}
		if n := a.Notice.Peek(); n == nil || n.Kind != NoticeInfo || n.Title != "上传已取消" {
			t.Errorf("canceled fallback notice = %#v", n)
		}
	})
}

func TestUploadDirectoryOverFileAndEarlyExitOnCancelOrDisconnect(t *testing.T) {
	home := "/home/tester"
	setup := func(t *testing.T) (*testEnv, *App, *BrowserTab, *uploadScriptFS, *fakeFS, string) {
		t.Helper()
		fsys := newFakeFS(home)
		fsys.setFile(home+"/folder", []byte("old file"))
		fsys.setDir(home, fileEntry(home+"/folder", []byte("old file"), time.Time{}))
		env, a, tab, script := newUploadScriptEnv(t, fsys)
		local := t.TempDir()
		folder := filepath.Join(local, "folder")
		writeLocalFile(t, filepath.Join(folder, "child.txt"), []byte("child"))
		return env, a, tab, script, fsys, folder
	}
	begin := func(t *testing.T, env *testEnv, a *App, tab *BrowserTab, folder string) {
		t.Helper()
		if err := a.StartUploadDrop(tab, []string{folder}); err != nil {
			t.Fatalf("StartUploadDrop: %v", err)
		}
		env.pumpUntil("folder conflict prompt", func() bool { return a.UploadPrompt.Peek() != nil })
		if p := a.UploadPrompt.Peek(); p == nil || !slices.Contains(p.Conflicts, "folder") {
			t.Fatalf("prompt conflicts = %#v, want folder", p)
		}
		a.AnswerUploadPrompt(true)
	}

	t.Run("confirmed overwrite removes conflicting file then creates directory", func(t *testing.T) {
		env, a, tab, _, fsys, folder := setup(t)
		begin(t, env, a, tab, folder)
		uploadWaitIdle(env, "folder over file upload")
		if _, exists := fsys.fileContent(home + "/folder"); exists {
			t.Fatal("conflicting file still exists at directory path")
		}
		if got, ok := fsys.fileContent(home + "/folder/child.txt"); !ok || string(got) != "child" {
			t.Fatalf("folder/child.txt = %q ok=%v", got, ok)
		}
		_, _, removes, _ := fsys.uploadSnapshot()
		if !slices.Contains(removes, home+"/folder") {
			t.Errorf("conflicting file was not removed: removes=%v", removes)
		}
		if n := a.Notice.Peek(); n == nil || n.Kind != NoticeSuccess || n.Title != "上传完成" {
			t.Errorf("notice = %#v", n)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled classification", remote.Wrap(remote.KindCanceled, "remove", context.Canceled)},
		{"disconnect classification", remote.Wrap(remote.KindDisconnected, "remove", io.EOF)},
	} {
		t.Run("remove failure stops batch on "+tc.name, func(t *testing.T) {
			env, a, tab, script, fsys, folder := setup(t)
			script.scriptMu.Lock()
			script.removeHook = func(ctx context.Context, p string) (bool, error) {
				if p == home+"/folder" {
					return true, tc.err
				}
				return false, nil
			}
			script.scriptMu.Unlock()
			begin(t, env, a, tab, folder)
			uploadWaitIdle(env, "aborted folder upload")
			mkdirs, _, _, _ := fsys.uploadSnapshot()
			if slices.Contains(mkdirs, home+"/folder") {
				t.Errorf("MkdirAll ran after failed conflict removal: mkdirs=%v", mkdirs)
			}
			if _, ok := fsys.fileContent(home + "/folder"); !ok {
				t.Error("original conflicting file disappeared despite failed removal")
			}
			if temps := fsys.tempUploadFiles(); len(temps) != 0 {
				t.Errorf("aborted batch left temp files: %v", temps)
			}
			if tc.name == "disconnect classification" {
				if a.Phase.Peek() == PhaseConnected {
					t.Error("disconnect classification left app connected")
				}
			} else if n := a.Notice.Peek(); n == nil || n.Kind != NoticeInfo || n.Title != "上传已取消" {
				t.Errorf("canceled batch notice = %#v", n)
			}
		})
	}
}

func TestUploadFileOverExistingDirectoryIsRejected(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home + "/same")
	fsys.setDir(home, dirEntry(home+"/same", time.Time{}))
	env, a, tab, _ := newUploadScriptEnv(t, fsys)
	local := filepath.Join(t.TempDir(), "same")
	writeLocalFile(t, local, []byte("file content"))

	if err := a.StartUploadDrop(tab, []string{local}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("file over directory prompt", func() bool { return a.UploadPrompt.Peek() != nil })
	if p := a.UploadPrompt.Peek(); p == nil || !slices.Contains(p.Conflicts, "same") {
		t.Fatalf("prompt = %#v, want same conflict", p)
	}
	a.AnswerUploadPrompt(true)
	uploadWaitIdle(env, "rejected file-over-directory upload")

	if _, ok := fsys.dirEntryExists(home + "/same"); !ok {
		t.Fatal("existing directory was removed or replaced")
	}
	if _, ok := fsys.fileContent(home + "/same"); ok {
		t.Fatal("file replaced directory target")
	}
	_, creates, removes, renames := fsys.uploadSnapshot()
	if len(creates) != 0 {
		t.Errorf("file-over-directory wrote a temp file before rejecting: %v", creates)
	}
	if slices.Contains(removes, home+"/same") || len(renames) != 0 {
		t.Errorf("file-over-directory touched target: removes=%v renames=%v", removes, renames)
	}
	if temps := fsys.tempUploadFiles(); len(temps) != 0 {
		t.Errorf("rejected upload left temp files: %v", temps)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || n.Title != "上传失败" || !strings.Contains(n.Description, "不能用文件覆盖") {
		t.Errorf("notice = %#v, want explicit directory-overwrite rejection", n)
	}
}

func TestUploadSymlinkPreflightUsesLstatAndNeverFollows(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home, symlinkEntry(home+"/dir-link", time.Time{}), symlinkEntry(home+"/broken", time.Time{}))
	env, a, tab, _ := newUploadScriptEnv(t, fsys)
	fsys.setStat(home+"/dir-link", symlinkEntry(home+"/dir-link", time.Time{}))
	fsys.setStat(home+"/broken", symlinkEntry(home+"/broken", time.Time{}))
	// Simulate a server Stat that follows links: dir-link looks like a real
	// directory and the dangling link looks absent. Lstat must still see both.
	fsys.mu.Lock()
	fsys.statHook = func(ctx context.Context, p string) (remote.Entry, error) {
		switch p {
		case home + "/dir-link":
			return dirEntry(p, time.Time{}), nil
		case home + "/broken":
			return remote.Entry{}, remote.Wrap(remote.KindNotExist, "stat", os.ErrNotExist)
		default:
			return remote.Entry{}, remote.Wrap(remote.KindNotExist, "stat", os.ErrNotExist)
		}
	}
	fsys.mu.Unlock()

	local := t.TempDir()
	folder := filepath.Join(local, "dir-link")
	writeLocalFile(t, filepath.Join(folder, "payload.txt"), []byte("payload"))
	brokenFile := filepath.Join(local, "broken")
	writeLocalFile(t, filepath.Join(local, "broken"), []byte("replacement"))

	if err := a.StartUploadDrop(tab, []string{folder, brokenFile}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("symlink conflicts prompt", func() bool { return a.UploadPrompt.Peek() != nil })
	prompt := a.UploadPrompt.Peek()
	for _, rel := range []string{"dir-link", "broken"} {
		if !slices.Contains(prompt.Conflicts, rel) {
			t.Errorf("symlink conflict %q missing from prompt: %v", rel, prompt.Conflicts)
		}
	}
	if mkdirs, creates, _, _ := fsys.uploadSnapshot(); len(creates) != 0 || len(mkdirs) != 0 {
		t.Fatalf("symlink targets touched before confirmation: creates=%v mkdirs=%v", creates, mkdirs)
	}
	a.AnswerUploadPrompt(false)
	uploadWaitIdle(env, "declined symlink overwrite")
	if _, ok := fsys.fileContent(home + "/broken"); ok {
		t.Fatal("dangling symlink was replaced without confirmation")
	}
	if _, ok := fsys.dirEntryExists(home + "/dir-link"); ok {
		t.Fatal("symlink to directory was merged without confirmation")
	}

	// Confirming the directory conflict removes the symlink entry itself and
	// creates a real directory; it must not write through the link.
	if err := a.StartUploadDrop(tab, []string{folder}); err != nil {
		t.Fatalf("second StartUploadDrop: %v", err)
	}
	env.pumpUntil("directory symlink prompt", func() bool { return a.UploadPrompt.Peek() != nil })
	a.AnswerUploadPrompt(true)
	uploadWaitIdle(env, "confirmed symlink replacement")
	if got, ok := fsys.fileContent(home + "/dir-link/payload.txt"); !ok || string(got) != "payload" {
		t.Fatalf("dir-link/payload.txt = %q ok=%v", got, ok)
	}
	if entry, err := fsys.Lstat(context.Background(), home+"/dir-link"); err != nil || entry.IsSymlink || !entry.IsDir {
		t.Fatalf("confirmed replacement did not produce a real directory: %+v err=%v", entry, err)
	}
}

func (f *fakeFS) dirEntryExists(p string) ([]remote.Entry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	entries, ok := f.dirs[p]
	return append([]remote.Entry(nil), entries...), ok
}

func TestUploadPlanRejectsDuplicateRelativePaths(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first", "same.txt")
	second := filepath.Join(root, "second", "same.txt")
	writeLocalFile(t, first, []byte("first"))
	writeLocalFile(t, second, []byte("second"))
	plan, err := buildUploadPlan(context.Background(), []string{first, second})
	if err != nil {
		t.Fatalf("buildUploadPlan: %v", err)
	}
	if len(plan.files) != 1 || plan.files[0].localPath != first {
		t.Fatalf("plan.files = %+v, want only the first same.txt", plan.files)
	}
	if plan.failed != 1 || !strings.Contains(plan.firstErr, "重名") {
		t.Fatalf("duplicate accounting failed=%d firstErr=%q", plan.failed, plan.firstErr)
	}

	dir := filepath.Join(root, "third", "same.txt")
	writeLocalFile(t, filepath.Join(dir, "inside.txt"), []byte("inside"))
	plan, err = buildUploadPlan(context.Background(), []string{first, dir})
	if err != nil {
		t.Fatalf("buildUploadPlan dir/file collision: %v", err)
	}
	if len(plan.files) != 1 || len(plan.dirs) != 0 || plan.failed != 1 {
		t.Fatalf("dir/file collision plan files=%+v dirs=%v failed=%d", plan.files, plan.dirs, plan.failed)
	}
}

func TestValidUploadNameRejectsSeparatorsNULAndRoots(t *testing.T) {
	for _, name := range []string{"", ".", "..", "/", "\\", "C:\\", "a/b", "a\\b", "nul\x00name", "x\x00"} {
		if validUploadName(name) {
			t.Errorf("validUploadName(%q) = true, want false", name)
		}
	}
	for _, name := range []string{"a.txt", "...", "..a", "space name", "中文.txt", ".hidden"} {
		if !validUploadName(name) {
			t.Errorf("validUploadName(%q) = false, want true", name)
		}
	}
}

func TestUnsupportedUploadModeSkipsIrregularAndSymlink(t *testing.T) {
	if !unsupportedUploadMode(os.ModeDir | os.ModeIrregular) {
		t.Error("directory with ModeIrregular (junction/mount point) was not rejected")
	}
	if !unsupportedUploadMode(os.ModeSymlink | 0o777) {
		t.Error("symlink was not rejected")
	}
	if unsupportedUploadMode(os.ModeDir | 0o755) {
		t.Error("regular directory was rejected")
	}
	if unsupportedUploadMode(0o644) {
		t.Error("regular file was rejected")
	}
}

func TestUploadSkipsWindowsDirectoryJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows junction test")
	}
	root := t.TempDir()
	target := filepath.Join(root, "real-target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, filepath.Join(target, "secret.txt"), []byte("must not upload"))
	outside := filepath.Join(root, "drop")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, filepath.Join(outside, "normal.txt"), []byte("normal"))
	junction := filepath.Join(outside, "junction")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junction, target)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create NTFS junction in this environment: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	t.Cleanup(func() { _ = os.Remove(junction) })
	info, err := os.Lstat(junction)
	if err != nil {
		t.Fatalf("Lstat junction: %v", err)
	}
	if info.Mode()&os.ModeIrregular == 0 {
		t.Skipf("os.Lstat did not mark the junction ModeIrregular: %v", info.Mode())
	}
	plan, err := buildUploadPlan(context.Background(), []string{outside})
	if err != nil {
		t.Fatalf("buildUploadPlan: %v", err)
	}
	if plan.skipped < 1 {
		t.Fatalf("junction was not counted as skipped: plan=%+v", plan)
	}
	for _, f := range plan.files {
		if strings.Contains(f.rel, "junction") {
			t.Fatalf("junction contents were scheduled for upload: %+v", plan.files)
		}
	}
	if len(plan.files) != 1 || plan.files[0].rel != "drop\\normal.txt" && plan.files[0].rel != "drop/normal.txt" {
		t.Fatalf("normal file missing or unexpected plan.files=%+v", plan.files)
	}
}

func TestStartUploadDropFiltersStagedCopiesAndDeduplicates(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()

	stageRoot := filepath.Join(t.TempDir(), "stage")
	staged := filepath.Join(stageRoot, "f1", "staged.txt")
	writeLocalFile(t, staged, []byte("must be ignored"))
	a.dragStage.mu.Lock()
	a.dragStage.root = stageRoot
	a.dragStage.mu.Unlock()

	if err := a.StartUploadDrop(tab, []string{staged}); err == nil {
		t.Fatal("all-staged drop should report no uploadable files")
	}
	if a.Upload.Peek() != nil || a.uploadActive != nil {
		t.Fatal("all-staged drop started a batch")
	}
	if _, ok := fsys.fileContent(home + "/staged.txt"); ok {
		t.Fatal("staged copy was uploaded")
	}

	localDir := t.TempDir()
	realFile := filepath.Join(localDir, "real.txt")
	writeLocalFile(t, realFile, []byte("real content"))
	alias := filepath.Join(localDir, "unused", "..", "real.txt")
	if err := a.StartUploadDrop(tab, []string{staged, realFile, realFile, alias}); err != nil {
		t.Fatalf("mixed StartUploadDrop: %v", err)
	}
	uploadWaitIdle(env, "deduplicated upload")
	if got, ok := fsys.fileContent(home + "/real.txt"); !ok || string(got) != "real content" {
		t.Fatalf("real.txt = %q ok=%v", got, ok)
	}
	if _, ok := fsys.fileContent(home + "/staged.txt"); ok {
		t.Fatal("staged copy was uploaded in mixed drop")
	}
	_, creates, _, _ := fsys.uploadSnapshot()
	if len(creates) != 1 {
		t.Errorf("deduplicated drop created %d temp files, want 1: %v", len(creates), creates)
	}
}

func TestUploadSkipFiltersDescendantsOfSymlinkAndFileConflicts(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setFile(home+"/regfile", []byte("existing regular file"))
	fsys.setDir(home,
		symlinkEntry(home+"/dir-link", time.Time{}),
		fileEntry(home+"/regfile", []byte("existing regular file"), time.Time{}),
	)
	env, a, tab, script := newUploadScriptEnv(t, fsys)
	fsys.setStat(home+"/dir-link", symlinkEntry(home+"/dir-link", time.Time{}))

	var mu sync.Mutex
	var lstats []string
	script.scriptMu.Lock()
	script.lstatHook = func(ctx context.Context, p string) (remote.Entry, error) {
		mu.Lock()
		lstats = append(lstats, p)
		mu.Unlock()
		return fsys.Lstat(ctx, p)
	}
	script.scriptMu.Unlock()

	local := t.TempDir()
	// Local dir colliding with remote symlink dir.
	writeLocalFile(t, filepath.Join(local, "dir-link", "sub", "nested.txt"), []byte("inside link"))
	// Local dir colliding with remote regular file.
	writeLocalFile(t, filepath.Join(local, "regfile", "child.txt"), []byte("inside file"))

	if err := a.StartUploadDrop(tab, []string{filepath.Join(local, "dir-link"), filepath.Join(local, "regfile")}); err != nil {
		t.Fatalf("StartUploadDrop: %v", err)
	}
	env.pumpUntil("conflict prompt shown", func() bool { return a.UploadPrompt.Peek() != nil })
	prompt := a.UploadPrompt.Peek()
	if !slices.Contains(prompt.Conflicts, "dir-link") || !slices.Contains(prompt.Conflicts, "regfile") {
		t.Fatalf("prompt conflicts = %v, want dir-link and regfile", prompt.Conflicts)
	}
	sawSymlink := false
	for _, c := range prompt.ConflictDetails {
		if c.RelPath == "dir-link" {
			sawSymlink = c.RemoteIsSymlink
		}
		if strings.HasPrefix(c.RelPath, "dir-link/") || strings.HasPrefix(c.RelPath, "regfile/") {
			t.Fatalf("descendant unexpectedly reported as conflict: %+v", c)
		}
	}
	if !sawSymlink {
		t.Fatalf("dir-link ConflictDetail did not set RemoteIsSymlink=true: %+v", prompt.ConflictDetails)
	}

	mu.Lock()
	for _, p := range lstats {
		if strings.HasPrefix(p, home+"/dir-link/") || strings.HasPrefix(p, home+"/regfile/") {
			t.Errorf("preflight called Lstat inside conflicting target: %q", p)
		}
	}
	mu.Unlock()

	a.AnswerUploadDecision(UploadDecisionSkip)
	uploadWaitIdle(env, "skip conflicting upload finished")

	mkdirs, creates, _, _ := fsys.uploadSnapshot()
	if len(mkdirs) != 0 || len(creates) != 0 {
		t.Fatalf("skipped conflicts still touched remote: mkdirs=%v creates=%v", mkdirs, creates)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeInfo || n.Title != "已跳过全部冲突项" {
		t.Fatalf("skip-all notice = %#v, want NoticeInfo 已跳过全部冲突项", n)
	}
	if strings.Contains(n.Description, "不支持的本地项目") {
		t.Fatalf("conflict skip notice mislabeled items as unsupported local entries: %q", n.Description)
	}
	if !strings.Contains(n.Description, "跳过 5 个") {
		t.Fatalf("skip-all description = %q, want count 5 (2 dirs + 1 sub dir + 2 files)", n.Description)
	}
}

func TestCancelUploadZeroesQueuedBatches(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()

	local := t.TempDir()
	first := filepath.Join(local, "first.txt")
	second := filepath.Join(local, "second.txt")
	writeLocalFile(t, first, []byte("first"))
	writeLocalFile(t, second, []byte("second"))

	entered := make(chan struct{}, 1)
	fsys.setUploadWriteHook(func(ctx context.Context, p string, b []byte) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return 0, remote.Wrap(remote.KindCanceled, "write", ctx.Err())
	})
	if err := a.StartUploadDrop(tab, []string{first}); err != nil {
		t.Fatalf("first StartUploadDrop: %v", err)
	}
	if err := a.StartUploadDrop(tab, []string{second}); err != nil {
		t.Fatalf("second StartUploadDrop: %v", err)
	}
	if st := a.Upload.Peek(); st == nil || st.QueuedBatches != 1 {
		t.Fatalf("Upload state before cancel = %#v, want QueuedBatches=1", st)
	}
	env.pumpUntil("first upload entered write", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	a.CancelUpload()
	if st := a.Upload.Peek(); st == nil || !st.Canceling || st.QueuedBatches != 0 {
		t.Fatalf("Upload state after CancelUpload = %#v, want Canceling=true QueuedBatches=0", st)
	}
	uploadWaitIdle(env, "canceled queued uploads")
}
