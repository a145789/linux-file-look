package app

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestNotifyPublishesNumberedImmutableSnapshots(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	if got := a.Notice.Peek(); got != nil {
		t.Fatalf("initial Notice = %#v, want nil", got)
	}

	a.Notify(NoticeKind("unknown"), "", "no title")
	a.Notify(NoticeKind("unknown"), "一", "")
	first := a.Notice.Peek()
	if first == nil || first.Seq != 1 || first.Kind != NoticeInfo || first.Title != "一" || first.Description != "" || first.WindowID != "" {
		t.Fatalf("first Notice = %#v, want seq 1 normalized to info", first)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("Notify touched Banner: %#v", a.Banner.Peek())
	}

	a.Notify(NoticeWarning, "二", "详细说明")
	second := a.Notice.Peek()
	if second == nil || second.Seq != first.Seq+1 || second.Kind != NoticeWarning || second.Title != "二" || second.Description != "详细说明" {
		t.Fatalf("second Notice = %#v", second)
	}
	if first.Title != "一" || first.Description != "" {
		t.Fatalf("previous notice snapshot mutated: %#v", first)
	}

	a.Notify(NoticeSuccess, "三", "")
	third := a.Notice.Peek()
	if third == nil || third.Seq != second.Seq+1 || third.Kind != NoticeSuccess || third.Title != "三" {
		t.Fatalf("third Notice = %#v", third)
	}
	// Repeating the text is still a new event with a new sequence.
	a.Notify(NoticeSuccess, "三", "")
	fourth := a.Notice.Peek()
	if fourth == nil || fourth == third || fourth.Seq != third.Seq+1 || fourth.Title != "三" {
		t.Fatalf("repeated Notice = %#v, want new seq after %d", fourth, third.Seq)
	}

	a.Notify(NoticeInfo, "", "ignored")
	if got := a.Notice.Peek(); got != fourth {
		t.Fatalf("empty-title Notify changed signal: %#v -> %#v", fourth, got)
	}

	a.Shutdown()
	a.Notify(NoticeInfo, "关闭后", "")
	if got := a.Notice.Peek(); got != fourth {
		t.Fatalf("Notify after Shutdown changed signal: %#v -> %#v", fourth, got)
	}
}

func TestPassiveConfigSaveWarningsBecomeNotices(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	// An unwritable destination makes both preference saves fail without
	// touching any real config location.
	a.cfgPath = t.TempDir()

	layout := ui.TableLayout{
		Order:  []string{"size", "name"},
		Widths: map[string]float32{"size": 100, "name": 240},
	}
	a.SaveTableLayout(layout)
	first := a.Notice.Peek()
	if first == nil || first.Kind != NoticeWarning || first.Seq == 0 || first.Title != "无法保存表格列设置。" {
		t.Fatalf("table layout save warning Notice = %#v", first)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("table layout save warning used a top banner: %#v", a.Banner.Peek())
	}

	a.SetShowHidden(true)
	second := a.Notice.Peek()
	if second == nil || second.Seq != first.Seq+1 || second.Kind != NoticeWarning || !strings.HasPrefix(second.Title, "无法保存设置：") {
		t.Fatalf("preference save warning Notice = %#v", second)
	}
	if second.Description != "" {
		t.Errorf("preference save warning description = %q, want empty", second.Description)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("preference save warning used a top banner: %#v", a.Banner.Peek())
	}
	if !a.ShowHidden.Peek() {
		t.Error("failed preference save did not keep the in-memory ShowHidden choice")
	}
}
