package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// viewerRootFor returns the root view function for one independent preview
// window. The manager wraps it to close the native window; onClosed (optional)
// removes the manager's mapping before the viewer is closed.
func viewerRootFor(a *app.App, v *app.Viewer, onClosed func()) func() {
	return func() {
		c := mgo.Current()
		applyExplorerTheme(c)
		installNotices(a, "", false)
		ctrl := newPreviewController(v)
		mgo.OnCleanup(func() {
			if onClosed != nil {
				onClosed()
			}
			ctrl.Close()
			v.Close()
		})
		mgo.Shortcut(0, mgo.KeyEscape, func() {
			if ctrl.Fullscreen.Peek() {
				ctrl.ExitFullscreen()
			}
		})
		previewPane(a, v, ctrl)
	}
}

// previewPane is the viewer window: a compact file identity header above a
// calm, read-only content surface. It fills the whole window.
func previewPane(a *app.App, v *app.Viewer, c *previewController) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Background(colPreviewBg),
	).Children(func() {
		previewHeader(a, v)
		mgo.Box().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			mgo.DynamicOn(func() *app.PreviewModel {
				return v.Preview.Get()
			}, func(p *app.PreviewModel) {
				previewContent(a, v, c, p)
			})
		})
	})
}

type previewHeaderKey struct {
	hasEntry bool
	name     string
}

// previewHeader shows the file identity: a type icon, name, type/size line,
// a download action for ready content and a quiet read-only badge.
func previewHeader(a *app.App, v *app.Viewer) {
	headerName := func() string {
		if p := v.Preview.Get(); p != nil && p.HasEntry && p.Name != "" {
			return p.Name
		}
		return "预览"
	}
	mgo.Row().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Gap(10), s.Align(s.Center), s.Padding(10, 14),
		s.Background(colPreviewBg),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.DynamicOn(func() previewHeaderKey {
			p := v.Preview.Get()
			if p == nil || !p.HasEntry || p.Name == "" {
				return previewHeaderKey{}
			}
			return previewHeaderKey{hasEntry: true, name: p.Name}
		}, func(k previewHeaderKey) {
			mgo.Box().Style(
				s.Width(36), s.Height(36), s.Radius(9), s.NoShrink(true),
				s.Align(s.Center), s.Justify(s.Center),
				s.Background(func() s.Color {
					if k.hasEntry {
						return colTileBg
					}
					return colAccentSoft
				}),
			).Children(func() {
				if !k.hasEntry {
					mgo.Icon(icoPanelRight).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
					return
				}
				fileVisualByName(k.name, 24)
			})
		})
		mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			mgo.Text(headerName).Style(
				s.Width(s.Fill), s.FontWeight(s.Semibold), s.SingleLine(true), s.NoWrap(true),
			).Tooltip(headerName)
			mgo.Show(func() bool {
				p := v.Preview.Get()
				return p != nil && p.HasEntry
			}, func() {
				mgo.Text(func() string {
					p := v.Preview.Get()
					if p == nil {
						return ""
					}
					sub := app.FormatSize(p.Size, false)
					if p.TypeLabel != "" {
						sub = p.TypeLabel + " · " + sub
					}
					if p.Kind == app.PreviewImage && p.ImageWidth > 0 && p.ImageHeight > 0 {
						sub += fmt.Sprintf(" · %d × %d", p.ImageWidth, p.ImageHeight)
					}
					return sub
				}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Width(s.Fill), s.SingleLine(true))
			})
		})
		// Download is available from the header for ready content too; the
		// unsupported and error states below carry their own button.
		mgo.Show(func() bool {
			p := v.Preview.Get()
			return p != nil && p.HasEntry && p.CanDownload
		}, func() {
			mgo.Button("").Label("下载此文件").Tooltip("下载到本地…").
				Disabled(func() bool {
					return a.Phase.Get() != app.PhaseConnected || a.Download.Get() != nil
				}).
				OnClick(func() { previewStartDownload(a, v) }).
				Style(styleGhostIconButton).Children(func() {
				mgo.Icon(icoDownload).Style(s.FontSize(17), s.NoShrink(true))
			})
		})
		mgo.Row().Style(
			s.Height(22), s.Padding(0, 7), s.Gap(4), s.Align(s.Center), s.NoShrink(true),
			s.Background(colAccentTint), s.Radius(6),
		).Children(func() {
			mgo.Icon(icoLock).Style(s.FontSize(11), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			mgo.Text("只读").Style(
				s.FontSize(11), s.FontWeight(s.Medium), s.TextColor(s.Palette.Accent), s.NoWrap(true),
			)
		}).Tooltip("预览为只读，不会修改远程文件")
	})
}
