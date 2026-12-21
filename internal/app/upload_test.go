package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()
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
	if !slices.Contains(removes, home+"/a.txt") {
		t.Errorf("overwrite did not remove the old target first: removes=%v", removes)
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
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()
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
	// Hold the preflight Stat so the window can be removed before the prompt.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fsys.mu.Lock()
	fsys.statHook = func(ctx context.Context, p string) (remote.Entry, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return fileEntry(p, []byte("old"), time.Time{}), nil
	}
	fsys.mu.Unlock()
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
