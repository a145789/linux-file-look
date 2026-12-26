package ui

import (
	"fmt"
	"math"

	mygo "github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

const (
	imageMinZoom = 0.25
	imageMaxZoom = 8.0
	imageZoomMul = 1.25
)

// writeClipboardImage writes PNG image bytes to the system clipboard. Tests
// replace this seam to verify copy behavior without a native clipboard.
var writeClipboardImage = func(pngBytes []byte) error {
	return mygo.Clipboard.Write(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, pngBytes))))
}

func clampImageZoom(z float64) float64 {
	if math.IsNaN(z) || z < imageMinZoom {
		return imageMinZoom
	}
	if z > imageMaxZoom {
		return imageMaxZoom
	}
	return z
}

func previewImageView(a *app.App, v *app.Viewer, p *app.PreviewModel) {
	if p.Image == nil {
		previewMessageView("图片无法显示")
		return
	}
	label := "图片预览"
	if p.Name != "" {
		label = p.Name + " 图片预览"
	}

	zoom := mgo.NewSignal(1.0)
	panX := mgo.NewSignal(float32(0))
	panY := mgo.NewSignal(float32(0))
	copying := mgo.NewSignal(false)

	var canvasEl mgo.Element
	var dragging bool
	var lastX, lastY float32

	resetFit := func() {
		zoom.Set(1.0)
		panX.Set(0)
		panY.Set(0)
	}
	setZoom := func(next float64) {
		clamped := clampImageZoom(next)
		zoom.Set(clamped)
		if clamped <= 1.0 {
			panX.Set(0)
			panY.Set(0)
		}
	}
	setActualSize := func() {
		imgW, imgH := p.Image.Size()
		if imgW <= 0 || imgH <= 0 {
			return
		}
		b := canvasEl.Bounds()
		if b.W <= 0 || b.H <= 0 {
			return
		}
		fitScale := min(float64(b.W)/float64(imgW), float64(b.H)/float64(imgH))
		if fitScale <= 0 {
			return
		}
		target := 1.0 / fitScale
		setZoom(target)
	}
	copyImage := func() {
		if a == nil || v == nil || copying.Peek() {
			return
		}
		copying.Set(true)
		a.CopyImageAsync(v.Entry(), func(pngBytes []byte, err error) {
			copying.Set(false)
			if err != nil {
				a.Notify(app.NoticeWarning, "复制图片失败", err.Error())
				return
			}
			if len(pngBytes) == 0 {
				a.Notify(app.NoticeWarning, "复制图片失败", "未能编码图片数据")
				return
			}
			if err := writeClipboardImage(pngBytes); err != nil {
				a.Notify(app.NoticeWarning, "复制图片失败", err.Error())
				return
			}
			a.Notify(app.NoticeInfo, "已复制图片", "")
		})
	}

	mgo.Shortcut(mgo.Ctrl, mgo.KeyEqual, func() { setZoom(zoom.Peek() * imageZoomMul) })
	mgo.Shortcut(mgo.Ctrl, mgo.KeyMinus, func() { setZoom(zoom.Peek() / imageZoomMul) })
	mgo.Shortcut(mgo.Ctrl, mgo.Key0, resetFit)
	if v != nil {
		mgo.Shortcut(0, mgo.KeyLeft, func() { v.StepImage(-1) })
		mgo.Shortcut(0, mgo.KeyRight, func() { v.StepImage(1) })
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(0), s.Background(colPreviewBg),
	).Children(func() {
		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(6, 12), s.Gap(6), s.Align(s.Center),
			s.Background(colPreviewBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			if v != nil && v.ImageNav != nil {
				mgo.Show(func() bool { return v.ImageNav.Get().Total > 1 }, func() {
					mgo.Button("").Label("上一张").Tooltip("上一张图片（←）").
						Disabled(func() bool { return !v.ImageNav.Get().HasPrev }).
						OnClick(func() { v.StepImage(-1) }).
						Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
						mgo.Icon(icoBack).Style(s.FontSize(14), s.NoShrink(true))
					})
					mgo.Text(func() string {
						nav := v.ImageNav.Get()
						return fmt.Sprintf("%d / %d", nav.Index+1, nav.Total)
					}).Style(
						s.FontSize(12), s.TextColor(s.Palette.TextMuted),
						s.NoWrap(true), s.Padding(0, 2),
					)
					mgo.Button("").Label("下一张").Tooltip("下一张图片（→）").
						Disabled(func() bool { return !v.ImageNav.Get().HasNext }).
						OnClick(func() { v.StepImage(1) }).
						Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
						mgo.Icon(icoForward).Style(s.FontSize(14), s.NoShrink(true))
					})
					mgo.Box().Style(s.Width(1), s.Height(16), s.NoShrink(true), s.Margin(0, 4), s.Background(colDivider)).AccessHidden(true)
				})
			}
			mgo.Button("-").Label("缩小").Tooltip("缩小（Ctrl+-）").
				Disabled(func() bool { return zoom.Get() <= imageMinZoom+0.001 }).
				OnClick(func() { setZoom(zoom.Peek() / imageZoomMul) }).
				Style(styleGhostIconButton, s.Width(28), s.Height(28))
			mgo.Text(func() string {
				return fmt.Sprintf("%d%%", int(math.Round(zoom.Get()*100)))
			}).Style(
				s.Font("monospace"), s.FontSize(12), s.TextColor(s.Palette.TextMuted),
				s.MinWidth(44), s.TextAlign(s.Center), s.NoWrap(true),
			)
			mgo.Button("+").Label("放大").Tooltip("放大（Ctrl+=）").
				Disabled(func() bool { return zoom.Get() >= imageMaxZoom-0.001 }).
				OnClick(func() { setZoom(zoom.Peek() * imageZoomMul) }).
				Style(styleGhostIconButton, s.Width(28), s.Height(28))
			compactSecondaryButton("适应", resetFit).Tooltip("适应窗口（Ctrl+0）").
				Style(s.Height(26), s.Padding(0, 9), s.FontSize(12))
			compactSecondaryButton("1:1", setActualSize).Tooltip("按原始像素大小查看").
				Style(s.Height(26), s.Padding(0, 9), s.FontSize(12))
			mgo.Spacer()
			if a != nil && v != nil {
				mgo.Button("").Label("复制图片").Tooltip("复制图片到剪贴板").
					Disabled(func() bool { return copying.Get() || a.Phase.Get() != app.PhaseConnected }).
					OnClick(copyImage).
					Style(styleCompactSecondary, s.Height(26), s.Padding(0, 9), s.Gap(5)).Children(func() {
					mgo.Icon(icoCopy).Style(s.FontSize(13), s.NoShrink(true))
					mgo.Text(func() string {
						if copying.Get() {
							return "复制中…"
						}
						return "复制图片"
					}).Style(s.FontSize(12), s.NoWrap(true))
				})
			}
		})

		mgo.Box().Style(
			s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Padding(12), s.Background(colPreviewBg),
		).Children(func() {
			canvas := mgo.Box().Ref(&canvasEl).Style(
				s.Width(s.Fill), s.Height(s.Fill), s.Radius(8), s.Overflow(s.Clip),
				s.Background(colPreviewCanvasBg), s.BorderWidth(1), s.BorderColor(colDivider),
				s.Dynamic(func() s.Attr {
					if zoom.Get() > 1.0 {
						return s.Cursor(s.CursorGrab)
					}
					return s.Attr{}
				}),
			)
			canvas.OnScroll(func(ev mgo.ScrollEvent) bool {
				_, dy := ev.Distance()
				if dy == 0 {
					return false
				}
				if dy < 0 {
					setZoom(zoom.Peek() * imageZoomMul)
				} else {
					setZoom(zoom.Peek() / imageZoomMul)
				}
				return true
			})
			canvas.OnPointer(func(ev mgo.PointerEvent) {
				switch ev.Kind {
				case mgo.PointerPress:
					if ev.Button == 0 && ev.Clicks == 2 {
						dragging = false
						if zoom.Peek() > 1.01 {
							resetFit()
						} else {
							setZoom(2.0)
						}
						return
					}
					if ev.Button == 0 && zoom.Peek() > 1.0 {
						dragging = true
						lastX, lastY = ev.X, ev.Y
					}
				case mgo.PointerMove:
					if dragging {
						dx := ev.X - lastX
						dy := ev.Y - lastY
						lastX, lastY = ev.X, ev.Y
						panX.Set(panX.Peek() + dx)
						panY.Set(panY.Peek() + dy)
					}
				case mgo.PointerRelease, mgo.PointerCancel:
					dragging = false
				}
			})
			canvas.Children(func() {
				mgo.Image(p.Image).Fit(mgo.Contain).
					Style(
						s.Width(s.Fill), s.Height(s.Fill),
						s.Dynamic(func() s.Attr {
							return s.Of(
								s.Translate(panX.Get(), panY.Get()),
								s.Scale(zoom.Get()),
							)
						}),
					).Label(label)
			})
		})
	})
}
