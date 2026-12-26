package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// uploadUI shows the overwrite confirmation for an upload dropped on this
// window. Only the window that received the drop presents the prompt; other
// windows ignore it. Closing the dialog without choosing, or closing the
// window while it is open, declines the upload.
type uploadUI struct {
	a        *app.App
	windowID string
	open     *mgo.Signal[bool]
	prompt   *mgo.Signal[*app.UploadPrompt]
}

func newUploadUI(a *app.App, windowID string) *uploadUI {
	return &uploadUI{
		a:        a,
		windowID: windowID,
		open:     mgo.NewSignal(false),
		prompt:   mgo.NewSignal[*app.UploadPrompt](nil),
	}
}

func (u *uploadUI) Dialogs() {
	mgo.Watch(func() *app.UploadPrompt { return u.a.UploadPrompt.Get() }, func(req, _ *app.UploadPrompt) {
		if req != nil && req.WindowID == u.windowID {
			u.prompt.Set(req)
			u.open.Set(true)
			return
		}
		u.open.Set(false)
		if req == nil {
			u.prompt.Set(nil)
		}
	})
	mgo.Watch(u.open.Get, func(open, prev bool) {
		if open || !prev {
			return
		}
		// Dismissed with Escape or a click outside: decline so the upload
		// worker never waits forever.
		if req := u.prompt.Peek(); req != nil && u.a.UploadPrompt.Peek() == req {
			u.a.AnswerUploadPrompt(false)
		}
		u.prompt.Set(nil)
	})
	mgo.Dialog(u.open, u.dialog)
}

// close declines a prompt still waiting for this window when the window
// closes.
func (u *uploadUI) close() {
	if u == nil {
		return
	}
	if req := u.prompt.Peek(); req != nil && req.WindowID == u.windowID && u.a.UploadPrompt.Peek() == req {
		u.a.AnswerUploadPrompt(false)
	}
	u.prompt.Set(nil)
	u.open.Set(false)
}

func (u *uploadUI) dialog(panel mgo.Element) {
	panel.Label("覆盖远端文件")
	panel.Style(s.Width(540), s.MaxWidth(s.Percent(94)), styleDialogPanel)
	mgo.Column().Style(s.Width(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		mgo.DynamicOn(func() *app.UploadPrompt { return u.prompt.Get() }, func(req *app.UploadPrompt) {
			if req == nil {
				return
			}
			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(16, 20, 12, 20), s.Gap(12), s.Align(s.Center),
			).Children(func() {
				mgo.Box().Style(
					s.Width(40), s.Height(40), s.Radius(10), s.Background(colWarningSoft),
					s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
				).Children(func() {
					mgo.Icon(icoUpload).Style(s.FontSize(21), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				})
				mgo.Column().Style(s.Gap(1), s.Grow(1), s.MinWidth(0)).Children(func() {
					mgo.Text("覆盖远端文件？").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
					mgo.Textf("上传到 %s", req.Dir).Style(
						s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true),
					)
				})
			})

			mgo.Column().Style(s.Width(s.Fill), s.Padding(4, 20, 10, 20), s.Gap(10)).Children(func() {
				mgo.Textf("目标目录中已存在以下 %d 个同名项目：", len(req.Conflicts)).
					Style(s.FontSize(13.5), s.LineHeight(1.5))
				mgo.Column().Style(
					s.Width(s.Fill), s.Padding(10, 12), s.Gap(4),
					s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
				).Children(func() {
					shown := req.ConflictDetails
					if len(shown) > 0 {
						if len(shown) > 6 {
							shown = shown[:6]
						}
						for _, c := range shown {
							localDesc := "目录"
							if !c.LocalIsDir {
								localDesc = app.FormatSize(c.LocalSize, false)
								if !c.LocalModTime.IsZero() {
									localDesc += " " + app.FormatModified(c.LocalModTime)
								}
							}
							remoteDesc := "目录"
							if c.RemoteIsSymlink {
								remoteDesc = "符号链接"
							} else if !c.RemoteIsDir {
								remoteDesc = app.FormatSize(c.RemoteSize, false)
								if !c.RemoteModTime.IsZero() {
									remoteDesc += " " + app.FormatModified(c.RemoteModTime)
								}
							}
							detail := "• " + c.RelPath
							mgo.Column().Style(s.Width(s.Fill), s.Gap(1)).Children(func() {
								mgo.Text(detail).Style(s.FontSize(12.5), s.SingleLine(true), s.NoWrap(true)).Tooltip(c.RelPath)
								mgo.Text("  本地：" + localDesc + "  |  远端：" + remoteDesc).Style(
									s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true), s.NoWrap(true),
								)
							})
						}
					} else {
						fallback := req.Conflicts
						if len(fallback) > 6 {
							fallback = fallback[:6]
						}
						for _, c := range fallback {
							mgo.Text("• "+c).Style(s.FontSize(12.5), s.SingleLine(true), s.NoWrap(true)).Tooltip(c)
						}
					}
					if len(req.Conflicts) > 6 {
						mgo.Textf("…等 %d 项", len(req.Conflicts)).Style(
							s.FontSize(12), s.TextColor(s.Palette.TextMuted),
						)
					}
				})
				mgo.Row().Style(s.Width(s.Fill), s.Gap(7), s.Align(s.Start)).Children(func() {
					mgo.Icon(icoAlertTriangle).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
					mgo.Text("可选择覆盖同名远端文件、跳过冲突仅上传其余新项目，或取消本次上传。").
						Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.5), s.Grow(1), s.MinWidth(0))
				})
			})

			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(12, 20, 16, 20), s.Gap(8), s.Justify(s.End), s.Wrap(true), s.Align(s.Center),
				s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
			).Children(func() {
				compactSecondaryButton("取消", func() {
					u.a.AnswerUploadDecision(app.UploadDecisionCancel)
					u.open.Set(false)
				}).Style(s.Padding(0, 14))
				compactSecondaryButton("跳过冲突项", func() {
					u.a.AnswerUploadDecision(app.UploadDecisionSkip)
					u.open.Set(false)
				}).Tooltip("保留远端同名文件，仅上传不冲突的项目").Style(s.Padding(0, 14))
				mgo.PrimaryButton("覆盖并上传").
					Tooltip("替换同名远端文件并继续上传").
					OnClick(func() {
						u.a.AnswerUploadDecision(app.UploadDecisionOverwrite)
						u.open.Set(false)
					}).
					Style(s.Height(30), s.Padding(0, 16), s.NoWrap(true))
			})
		})
	})
}

// handleBrowserDrop uploads files dropped onto win to the active tab's
// currently displayed directory. Copies staged by this app's own drag-out
// are ignored.
func handleBrowserDrop(a *app.App, win *app.BrowserWindow, files []string) {
	if a == nil || win == nil || len(files) == 0 {
		return
	}
	tab := win.ActiveTabPeek()
	if tab == nil {
		return
	}
	kept := make([]string, 0, len(files))
	for _, f := range files {
		if f != "" && !a.IsStagedDragPath(f) {
			kept = append(kept, f)
		}
	}
	if len(kept) == 0 {
		return
	}
	_ = a.StartUploadDrop(tab, kept)
}

// acceptsUploadDrag reports whether a drag hovering over win should show the
// upload overlay: the window must be connected with a ready active tab, and
// the drag must not consist only of files this app staged for its own
// drag-out. files is the system's hover-time path list (transfer.Offer.Files);
// it is empty for legacy file drags and for this app's in-process drags,
// whose paths MyGo only exposes at drop time. In that case an in-flight
// app drag-out is treated as our own and does not light the overlay.
func acceptsUploadDrag(a *app.App, win *app.BrowserWindow, files []string, over bool) bool {
	if a == nil || win == nil || !over || a.Phase.Peek() != app.PhaseConnected {
		return false
	}
	tab := win.ActiveTabPeek()
	if tab == nil || tab.Closed() || tab.NavPhase.Peek() != app.NavReady {
		return false
	}
	if len(files) > 0 {
		for _, f := range files {
			if f != "" && !a.IsStagedDragPath(f) {
				return true
			}
		}
		return false
	}
	return !appFileDragActive(a)
}
