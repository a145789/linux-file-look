package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// answerHostKey answers only the pending request this window is showing. A
// request that was already cleared or replaced is never answered by a stale
// dialog.
func (c *connectionUI) answerHostKey(trusted bool) {
	req := c.hostReq.Peek()
	if req == nil || req.WindowID != c.windowID || c.a.PendingHostKey.Peek() != req {
		c.hostOpen.Set(false)
		c.hostReq.Set(nil)
		return
	}
	c.a.AnswerHostKey(trusted)
	c.hostReq.Set(nil)
	c.hostOpen.Set(false)
}

// hostKeyDialog is the first-use host-key confirmation. It is driven by
// hostOpen/hostReq rather than a.DialogFor so that Escape and outside clicks
// are seen by the hostOpen watch and reject the pending connection.
func (c *connectionUI) hostKeyDialog(panel mgo.Element) {
	panel.Label("确认主机指纹")
	panel.Style(s.Width(560), s.MaxWidth(s.Percent(92)), styleDialogPanel)
	mgo.DynamicOn(func() *app.HostKeyRequest { return c.hostReq.Get() }, func(req *app.HostKeyRequest) {
		if req == nil {
			return
		}
		mgo.Column().Style(s.Width(s.Fill), s.Gap(0)).Children(func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(18, 22, 12, 22), s.Gap(12), s.Align(s.Center),
			).Children(func() {
				mgo.Box().Style(
					s.Width(42), s.Height(42), s.Radius(10), s.Background(colAccentSoft),
					s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
				).Children(func() {
					mgo.Icon(icoShield).Style(s.FontSize(23), s.TextColor(s.Palette.Accent), s.NoShrink(true))
				})
				mgo.Column().Style(s.Gap(1), s.Grow(1), s.MinWidth(0)).Children(func() {
					mgo.Text("首次连接此主机").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
					mgo.Text("SSH 主机身份验证").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
				})
			})

			mgo.Column().Style(s.Width(s.Fill), s.Padding(4, 22, 8, 22), s.Gap(12)).Children(func() {
				mgo.Text("无法确认此主机的真实性。请核对下面的指纹后再决定是否信任。").
					Style(s.FontSize(13.5), s.LineHeight(1.5))
				mgo.Column().Style(
					s.Gap(10), s.Width(s.Fill), s.Padding(14, 16),
					s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
				).Children(func() {
					connHostKeyValueRow("主机", req.HostPort)
					connHostKeyValueRow("算法", req.Algorithm)
					mgo.Column().Style(s.Gap(5), s.Width(s.Fill)).Children(func() {
						mgo.Text("SHA-256 指纹").Style(
							s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted),
						)
						mgo.Box().Style(
							s.Width(s.Fill), s.Padding(8, 10), s.Background(colInputBg),
							s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
						).Children(func() {
							mgo.Text(req.Fingerprint).Style(
								s.Font("monospace"), s.FontSize(13), s.BreakAll(true),
								s.LineHeight(1.45), s.Width(s.Fill),
							).Selectable()
						})
					})
				})
				mgo.Row().Style(s.Width(s.Fill), s.Gap(7), s.Align(s.Start)).Children(func() {
					mgo.Icon(icoInfo).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
					mgo.Text("信任后，此主机的密钥将记录到应用的 known_hosts；如果指纹不一致，之后连接会被拒绝。").
						Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.5), s.Grow(1), s.MinWidth(0))
				})
			})

			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(12, 22, 16, 22), s.Gap(8), s.Justify(s.End), s.Wrap(true), s.Align(s.Center),
				s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
			).Children(func() {
				compactSecondaryButton("取消", func() {
					c.answerHostKey(false)
				}).Style(s.Padding(0, 16))
				mgo.Button("").Label("信任并连接").Tooltip("记录此主机密钥并继续连接").
					OnClick(func() {
						c.answerHostKey(true)
					}).Style(styleCompactPrimary, s.Padding(0, 16), s.Gap(6), s.Align(s.Center), s.Justify(s.Center)).
					Children(func() {
						mgo.Icon(icoShield).Style(s.FontSize(15), s.NoShrink(true))
						mgo.Text("信任并连接").Style(s.NoWrap(true), s.FontWeight(s.Medium))
					})
			})
		})
	})
}

// connHostKeyValueRow is one labelled value in the fingerprint card.
func connHostKeyValueRow(label, value string) {
	mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Start)).Children(func() {
		mgo.Text(label).Style(
			s.FontSize(12), s.TextColor(s.Palette.TextMuted),
			s.Width(60), s.NoShrink(true),
		)
		mgo.Text(value).Style(s.FontSize(13), s.FontWeight(s.Medium), s.Grow(1), s.MinWidth(0))
	})
}
