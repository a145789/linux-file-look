package ui

import (
	"fmt"
	"time"

	mygo "github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// revealFile opens the OS file manager highlighting path. Tests replace it.
var revealFile = mygo.Shell.RevealItem

const (
	// noticeToastTimeout is deliberately longer than MyGo's four-second
	// default: a saved path or warning needs time to be read.
	noticeToastTimeout = 5 * time.Second
	noticeToastInset   = 20
	noticeToastWidth   = 340
)

// installNotices gives this window the app's shared bottom-right toast layer
// and subscribes it to the App's notice stream. Every window has its own
// subscription and remembers the last sequence it showed, so one notice is
// added at most once per window. New windows start after the current notice
// instead of replaying old ones; only the startup window replays the startup
// notice (such as a corrupt config warning) published before its view existed.
// windowID is this browser window's ID; a notice with a non-empty WindowID is
// shown only by the matching window. Viewer windows and harnesses without a
// browser window pass "" and receive app-wide notices only.
//
// Call from the window's root view. The layer uses MyGo's window clock, so
// tt.Advance drives the five-second timeout; MyGo also pauses it while the
// pointer rests on the viewport or focus is on the close button.
func installNotices(a *app.App, windowID string, replayCurrent bool) {
	if a == nil || a.Notice == nil {
		return
	}
	c := mgo.Current()
	mgo.ToastViewportBase(func(v mgo.Element) {
		v.Style(
			s.Position(s.Absolute),
			s.Right(noticeToastInset), s.Bottom(noticeToastInset),
			s.Gap(10), s.Align(s.End),
		)
	}, noticeToast)

	var seen uint64
	if !replayCurrent {
		if cur := a.Notice.Peek(); cur != nil {
			seen = cur.Seq
		}
	}
	mgo.Watch(func() *app.Notice {
		return a.Notice.Get()
	}, func(n, _ *app.Notice) {
		if n == nil || n.Seq <= seen {
			return
		}
		seen = n.Seq
		if n.WindowID != "" && n.WindowID != windowID {
			return
		}
		var onAction func()
		if n.ActionLabel != "" && n.RevealPath != "" {
			revealPath := n.RevealPath
			onAction = func() {
				go func() {
					if err := revealFile(revealPath); err != nil {
						errMsg := err.Error()
						c.Post(func() {
							a.Notify(app.NoticeWarning, "无法打开所在文件夹", errMsg)
						})
					}
				}()
			}
		}
		c.AddToast(mgo.Toast{
			// Identical text shown again replaces its card and restarts the
			// five seconds instead of stacking duplicate cards. Seq still
			// guarantees one AddToast per event per window.
			ID:          fmt.Sprintf("notice:%s\x00%s\x00%s", n.Kind, n.Title, n.Description),
			Title:       n.Title,
			Description: n.Description,
			Type:        string(n.Kind),
			Timeout:     noticeToastTimeout,
			Action:      n.ActionLabel,
			OnAction:    onAction,
		})
	})
}

// noticeToast is the Explorer-style look of one notice: a theme-aware card
// with a tone icon, title and optional description, and a close button that
// dismisses it at once.
func noticeToast(t mgo.ToastParts) {
	fg, bg, icon := noticeLook(t.Type)
	t.Root.Style(
		s.Width(noticeToastWidth),
		s.Padding(12), s.Gap(0), s.Radius(10),
		s.Background(s.Palette.Surface),
		s.BorderWidth(1), s.BorderColor(colDivider),
		s.Shadow(s.BoxShadow{Y: 6, Blur: 18, Color: s.RGBA(0, 0, 0, 0.18)}),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Start)).Children(func() {
			mgo.Box().Style(
				s.Width(32), s.Height(32), s.Radius(8), s.Shrink(0),
				s.Align(s.Center), s.Justify(s.Center), s.Background(bg),
			).Children(func() {
				mgo.Icon(icon).Style(s.FontSize(18), s.TextColor(fg), s.NoShrink(true))
			})
			mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2), s.Padding(1, 0, 0, 0)).Children(func() {
				mgo.Text(t.Title).Style(
					s.Width(s.Fill), s.FontSize(13.5), s.FontWeight(s.Semibold),
					s.LineHeight(1.4), s.TextColor(s.Palette.Text),
				).Tooltip(t.Title)
				if t.Description != "" {
					mgo.Text(t.Description).Style(
						s.Width(s.Fill), s.FontSize(12.5), s.LineHeight(1.5),
						s.TextColor(s.Palette.TextMuted),
					).Tooltip(t.Description)
				}
				if t.Action != "" {
					mgo.Box().Style(s.MarginTop(4)).Children(func() {
						t.ActionButton().Style(styleCompactSecondary, s.Height(24), s.Padding(0, 9), s.FontSize(11.5)).Children(func() {
							mgo.Text(t.Action).Style(s.NoWrap(true), s.FontWeight(s.Medium))
						})
					})
				}
			})
			t.CloseButton().Label("关闭通知").Tooltip("关闭通知").
				Style(styleGhostIconButton, s.Width(26), s.Height(26), s.Margin(0)).Children(func() {
				mgo.Icon(icoClose).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
			})
		})
	})
}

// noticeLook maps a notice tone to semantic theme colors and an icon.
func noticeLook(kind string) (fg, bg s.Color, icon *mgo.SVG) {
	switch app.NoticeKind(kind) {
	case app.NoticeSuccess:
		return s.Palette.Success, colBannerSuccessBg, icoCheckCircle
	case app.NoticeWarning:
		return s.Palette.Warning, colBannerWarnBg, icoAlertTriangle
	default:
		return s.Palette.Accent, colBannerInfoBg, icoInfo
	}
}
