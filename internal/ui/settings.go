package ui

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// settingsUI owns the settings dialog: the saved default connection used for
// startup auto-connect and the optional per-connection thumbnail helper. The
// helper switch is still an explicit opt-in; clicking it on first shows the
// same inline consent text before anything is uploaded or executed.
type settingsUI struct {
	a    *app.App
	Open *mgo.Signal[bool]

	defaultChoice *mgo.Signal[string]
	defaultError  *mgo.Signal[string]
	helperOn       *mgo.Signal[bool]
	confirming     *mgo.Signal[bool]
	helperError    *mgo.Signal[string]
	confirmClear   *mgo.Signal[bool]
	autoCheckOn    *mgo.Signal[bool]
	silentUpdateOn *mgo.Signal[bool]
	prereleasesOn  *mgo.Signal[bool]
}

type defaultConnectionInfo struct {
	Summary string
	Hint    string
	Ready   bool
}

func newSettingsUI(a *app.App) *settingsUI {
	upd := a.UpdateState.Peek()
	u := &settingsUI{
		a:              a,
		Open:           mgo.NewSignal(false),
		defaultChoice:  mgo.NewSignal(""),
		defaultError:   mgo.NewSignal(""),
		helperOn:       mgo.NewSignal(false),
		confirming:     mgo.NewSignal(false),
		helperError:    mgo.NewSignal(""),
		confirmClear:   mgo.NewSignal(false),
		autoCheckOn:    mgo.NewSignal(upd.AutoCheck),
		silentUpdateOn: mgo.NewSignal(upd.SilentUpdate),
		prereleasesOn:  mgo.NewSignal(upd.Prereleases),
	}
	mgo.Watch(u.Open.Get, func(open, prev bool) {
		if open && !prev {
			u.defaultChoice.Set(a.DefaultConnectionID.Peek())
			u.defaultError.Set("")
			u.helperOn.Set(a.ThumbnailState.Peek().Enabled)
			u.confirming.Set(false)
			u.helperError.Set("")
			u.confirmClear.Set(false)
			curUpd := a.UpdateState.Peek()
			u.autoCheckOn.Set(curUpd.AutoCheck)
			u.silentUpdateOn.Set(curUpd.SilentUpdate)
			u.prereleasesOn.Set(curUpd.Prereleases)
			a.RefreshThumbnailCache()
		}
		if !open && prev {
			u.defaultError.Set("")
			u.confirming.Set(false)
			u.helperError.Set("")
			u.confirmClear.Set(false)
		}
	})
	mgo.Watch(a.DefaultConnectionID.Get, func(id, _ string) {
		if u.defaultChoice.Peek() != id {
			u.defaultChoice.Set(id)
		}
	})
	mgo.Watch(u.defaultChoice.Get, func(id, prev string) {
		if id == prev || id == a.DefaultConnectionID.Peek() {
			return
		}
		if err := a.SetDefaultConnection(id); err != nil {
			u.defaultError.Set(err.Error())
			u.defaultChoice.Set(a.DefaultConnectionID.Peek())
			return
		}
		u.defaultError.Set("")
	})
	mgo.Watch(func() bool { return a.ThumbnailState.Get().Enabled }, func(enabled, _ bool) {
		if u.helperOn.Peek() != enabled {
			u.helperOn.Set(enabled)
		}
		if enabled {
			u.confirming.Set(false)
		}
	})
	mgo.Watch(u.helperOn.Get, func(on, prev bool) {
		if on == prev || on == a.ThumbnailState.Peek().Enabled {
			return
		}
		if on {
			// Turning the switch on first asks for explicit consent. Keep the
			// visual switch off until EnableThumbnails records the preference.
			u.helperError.Set("")
			u.confirming.Set(true)
			u.helperOn.Set(false)
			return
		}
		u.helperError.Set("")
		u.confirming.Set(false)
		a.DisableThumbnails()
	})
	mgo.Watch(func() bool { return a.UpdateState.Get().AutoCheck }, func(on, _ bool) {
		if u.autoCheckOn.Peek() != on {
			u.autoCheckOn.Set(on)
		}
	})
	mgo.Watch(u.autoCheckOn.Get, func(on, prev bool) {
		if on == prev || on == a.UpdateState.Peek().AutoCheck {
			return
		}
		a.SetUpdateAutoCheck(on)
	})
	mgo.Watch(func() bool { return a.UpdateState.Get().SilentUpdate }, func(on, _ bool) {
		if u.silentUpdateOn.Peek() != on {
			u.silentUpdateOn.Set(on)
		}
	})
	mgo.Watch(u.silentUpdateOn.Get, func(on, prev bool) {
		if on == prev || on == a.UpdateState.Peek().SilentUpdate {
			return
		}
		a.SetUpdateSilent(on)
	})
	mgo.Watch(func() bool { return a.UpdateState.Get().Prereleases }, func(on, _ bool) {
		if u.prereleasesOn.Peek() != on {
			u.prereleasesOn.Set(on)
		}
	})
	mgo.Watch(u.prereleasesOn.Get, func(on, prev bool) {
		if on == prev || on == a.UpdateState.Peek().Prereleases {
			return
		}
		a.SetUpdatePrereleases(on)
	})
	return u
}

func (u *settingsUI) Dialogs() {
	mgo.Dialog(u.Open, u.dialog)
}

func (u *settingsUI) defaultInfo() defaultConnectionInfo {
	id := u.defaultChoice.Get()
	if id == "" {
		return defaultConnectionInfo{}
	}
	var profile config.Connection
	found := false
	for _, p := range u.a.Profiles.Get() {
		if p.ID == id {
			profile = p
			found = true
			break
		}
	}
	if !found {
		return defaultConnectionInfo{}
	}
	start := "家目录"
	if p := strings.TrimSpace(profile.StartPath); p != "" {
		start = "起始目录 " + p
	}
	summary := fmt.Sprintf("%s@%s:%d · 将进入：%s", profile.Username, profile.Host, profile.Port, start)
	saved := u.a.HasSavedSecret(profile)
	if profile.AuthMethod == config.AuthKey {
		if profile.RememberSecret && saved.Passphrase {
			return defaultConnectionInfo{Summary: summary, Hint: "已保存私钥口令，启动时将自动连接。", Ready: true}
		}
		return defaultConnectionInfo{
			Summary: summary,
			Hint:    "将使用私钥文件自动连接；如果私钥设置了口令，请先在“连接”中勾选“记住密码/口令”并连接一次。",
		}
	}
	if profile.RememberSecret && saved.Password {
		return defaultConnectionInfo{Summary: summary, Hint: "已保存密码，启动时将自动连接。", Ready: true}
	}
	return defaultConnectionInfo{
		Summary: summary,
		Hint:    "未保存密码，启动时无法自动连接；请先在“连接”中勾选“记住密码/口令”并连接一次。",
	}
}

func (u *settingsUI) dialog(panel mgo.Element) {
	panel.Label("设置")
	panel.Style(
		s.Width(700), s.MaxWidth(s.Percent(94)),
		s.Height(610), s.MaxHeight(s.Percent(92)),
		styleDialogPanel,
	)
	defaultOptions := mgo.NewMemoFunc(func() []string {
		profiles := u.a.Profiles.Get()
		ids := make([]string, 0, len(profiles)+1)
		ids = append(ids, "")
		for _, p := range profiles {
			ids = append(ids, p.ID)
		}
		return ids
	}, slices.Equal)
	profileNames := mgo.NewMemoFunc(func() map[string]string {
		profiles := u.a.Profiles.Get()
		names := make(map[string]string, len(profiles))
		for _, p := range profiles {
			names[p.ID] = config.DisplayName(p)
		}
		return names
	}, maps.Equal)
	optionName := func(id string) string {
		if id == "" {
			return "不自动连接"
		}
		if name, ok := profileNames.Get()[id]; ok {
			return name
		}
		return id
	}

	mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		dialogHeader(icoGear, "设置", "默认连接、缩略图 helper 与软件更新", "关闭设置", func() { u.Open.Set(false) })

		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Column().Style(s.Width(s.Fill), s.Padding(14, 20, 14, 20), s.Gap(14)).Children(func() {
				u.defaultSection(defaultOptions, optionName)
				u.helperSection()
				u.updateSection()
			})
		})

		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(12, 20, 14, 20), s.Gap(8), s.Align(s.Center),
			s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Text("更改会立即保存").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			compactSecondaryButton("完成", func() { u.Open.Set(false) })
		})
	})
}

func (u *settingsUI) defaultSection(options *mgo.Memo[[]string], name func(string) string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(14, 16), s.Gap(10),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Icon(icoServer).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			mgo.Text("默认连接").Style(s.FontSize(15), s.FontWeight(s.Semibold))
			mgo.Spacer()
			mgo.Text("启动时自动连接").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
		})
		mgo.Text("从已保存的连接中选择。设置后，下次打开应用会自动连接并进入目录；选择“不自动连接”则保持手动连接。").Style(
			s.FontSize(12.5), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.5),
		)
		mgo.SelectNamed(u.defaultChoice, options, name).Label("默认连接").
			Disabled(func() bool { return len(u.a.Profiles.Get()) == 0 }).
			Style(s.Width(s.Fill))
		mgo.Show(func() bool { return len(u.a.Profiles.Get()) == 0 }, func() {
			mgo.Text("还没有保存的连接。请先通过左侧栏底部的“连接”创建并保存连接。").Style(
				s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
			)
		})
		mgo.Show(func() bool { return u.defaultError.Get() != "" }, func() {
			inlineErrorRow(u.defaultError)
		})
		mgo.Show(func() bool { return u.defaultChoice.Get() != "" }, func() {
			mgo.DynamicOn(func() defaultConnectionInfo { return u.defaultInfo() }, func(info defaultConnectionInfo) {
				if info.Summary == "" {
					return
				}
				mgo.Column().Style(
					s.Width(s.Fill), s.Padding(10, 12), s.Gap(5),
					s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
				).Children(func() {
					mgo.Text(info.Summary).Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.LineHeight(1.45))
					hintColor := s.Palette.Warning
					if info.Ready {
						hintColor = s.Palette.Success
					}
					mgo.Text(info.Hint).Style(s.FontSize(12), s.TextColor(hintColor), s.LineHeight(1.45))
				})
			})
		})
	})
}
