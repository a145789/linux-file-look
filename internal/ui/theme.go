package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
)

// The visual language follows Windows 11 File Explorer: quiet window chrome,
// a clear content surface, restrained blue accents, and dense but comfortable
// controls. The palette stays theme-aware, so light and dark appearances both
// remain first-class.
func explorerLightTheme() *mgo.Theme {
	t := mgo.LightTheme()
	t.Background = s.Hex("#F3F3F3")
	t.Surface = s.Hex("#FFFFFF")
	t.SurfaceHover = s.Hex("#F0F0F0")
	t.SurfacePressed = s.Hex("#E6E6E6")
	t.Border = s.Hex("#E1E1E1")
	t.BorderStrong = s.Hex("#B4B4B4")
	t.Text = s.Hex("#1B1B1B")
	t.TextMuted = s.Hex("#616161")
	t.Accent = s.Hex("#0067C0")
	t.AccentHover = s.Hex("#005A9E")
	t.AccentPressed = s.Hex("#004578")
	t.AccentText = s.Hex("#FFFFFF")
	t.InactiveAccent = s.Hex("#858585")
	t.Danger = s.Hex("#C42B1C")
	t.Warning = s.Hex("#9D5D00")
	t.Success = s.Hex("#0F7B0F")
	t.Selection = s.RGBA(0, 103, 192, 0.24)
	t.Focus = s.RGBA(0, 103, 192, 0.58)
	t.Scrollbar = s.RGBA(0, 0, 0, 0.30)
	t.Inverse = s.Hex("#2B2B2B")
	t.InverseText = s.Hex("#FFFFFF")
	t.Radius = 8
	t.FontSize = 14
	t.Spacing = 4
	t.FocusRingWidth = 2
	t.FocusRingOffset = 1
	return t
}

func explorerDarkTheme() *mgo.Theme {
	t := mgo.DarkTheme()
	t.Background = s.Hex("#202020")
	t.Surface = s.Hex("#2B2B2B")
	t.SurfaceHover = s.Hex("#363636")
	t.SurfacePressed = s.Hex("#404040")
	t.Border = s.Hex("#3A3A3A")
	t.BorderStrong = s.Hex("#606060")
	t.Text = s.Hex("#FFFFFF")
	t.TextMuted = s.Hex("#B0B0B0")
	t.Accent = s.Hex("#60CDFF")
	t.AccentHover = s.Hex("#7AD7FF")
	t.AccentPressed = s.Hex("#4CB8E8")
	t.AccentText = s.Hex("#003A5C")
	t.InactiveAccent = s.Hex("#7A7A7A")
	t.Danger = s.Hex("#FF99A4")
	t.Warning = s.Hex("#F4B85A")
	t.Success = s.Hex("#6CCB5F")
	t.Selection = s.RGBA(96, 205, 255, 0.25)
	t.Focus = s.RGBA(96, 205, 255, 0.62)
	t.Scrollbar = s.RGBA(255, 255, 255, 0.32)
	t.Inverse = s.Hex("#F2F2F2")
	t.InverseText = s.Hex("#1B1B1B")
	t.Radius = 8
	t.FontSize = 14
	t.Spacing = 4
	t.FocusRingWidth = 2
	t.FocusRingOffset = 1
	return t
}

func applyExplorerTheme() {
	c := mgo.Current()
	if c == nil {
		return
	}
	c.SetThemes(explorerLightTheme(), explorerDarkTheme())
}

// Semantic colors built once at package level. s.LightDark resolves them while
// painting, so every style below follows the active appearance without
// rebuilding the view.
var (
	colNavPane          = s.LightDark(s.Hex("#F3F3F3"), s.Hex("#202020"))
	colPreviewBg        = s.LightDark(s.Hex("#FBFBFB"), s.Hex("#252525"))
	colNavHover         = s.LightDark(s.Hex("#E8E8E8"), s.Hex("#333333"))
	colNavPressed       = s.LightDark(s.Hex("#DDDDDD"), s.Hex("#3D3D3D"))
	colDivider          = s.LightDark(s.Hex("#E4E4E4"), s.Hex("#3A3A3A"))
	colDividerStrong    = s.LightDark(s.Hex("#CFCFCF"), s.Hex("#505050"))
	colInputBg          = s.LightDark(s.Hex("#FFFFFF"), s.Hex("#303030"))
	colAccentSoft       = s.LightDark(s.Hex("#E5F3FC"), s.Hex("#1B4059"))
	colAccentSoftHover  = s.LightDark(s.Hex("#D6EBFA"), s.Hex("#234F6C"))
	colAccentSoftPress  = s.LightDark(s.Hex("#C7E2F6"), s.Hex("#2A5D80"))
	colAccentTint       = s.LightDark(s.Hex("#F0F8FE"), s.Hex("#203746"))
	colRowSelected      = s.LightDark(s.Hex("#CCE8FF"), s.Hex("#214B6B"))
	colRowSelectedText  = s.LightDark(s.Hex("#102A43"), s.Hex("#FFFFFF"))
	colCodeBg           = s.LightDark(s.Hex("#FCFCFC"), s.Hex("#1E1E1E"))
	colCardBg           = s.LightDark(s.Hex("#F7F7F7"), s.Hex("#242424"))
	colTileBg           = s.LightDark(s.Hex("#ECECEC"), s.Hex("#333333"))
	colThumbSlotBg      = s.LightDark(s.Hex("#EEF1F4"), s.Hex("#383D43"))
	colPreviewCanvasBg  = s.LightDark(s.Hex("#F1F1F1"), s.Hex("#1D1D1D"))
	colBannerInfoBg     = s.LightDark(s.Hex("#EEF6FD"), s.Hex("#1B3246"))
	colBannerWarnBg     = s.LightDark(s.Hex("#FFF7E8"), s.Hex("#3A2E16"))
	colBannerErrorBg    = s.LightDark(s.Hex("#FDF1F0"), s.Hex("#3C2020"))
	colBannerSuccessBg  = s.LightDark(s.Hex("#EFF8ED"), s.Hex("#1E3521"))
	colDangerSoft       = s.LightDark(s.Hex("#FDEAE8"), s.Hex("#442424"))
	colDangerSoftPress  = s.LightDark(s.Hex("#F4CAC4"), s.Hex("#5E3232"))
	colDangerBorder     = s.LightDark(s.Hex("#F1B8B2"), s.Hex("#6B3535"))
	colDangerOn         = s.LightDark(s.Hex("#FFFFFF"), s.Hex("#3B1014"))
	colDangerHover      = s.LightDark(s.Hex("#A62417"), s.Hex("#FFB0BA"))
	colDangerPressed    = s.LightDark(s.Hex("#8F1D12"), s.Hex("#F28B97"))
	colWarningSoft      = s.LightDark(s.Hex("#FFF4DF"), s.Hex("#3B2D15"))
	colVideoStage        = s.Hex("#111111")
	colVideoStageBorder  = s.LightDark(s.Hex("#D9D9D9"), s.Hex("#333333"))
	colTabActive         = s.LightDark(s.Hex("#FBFBFB"), s.Hex("#2D2D2D"))
	colOverlayNavBg      = s.LightDark(s.RGBA(255, 255, 255, 0.80), s.RGBA(32, 32, 32, 0.78))
	colOverlayNavHover   = s.LightDark(s.RGBA(255, 255, 255, 0.94), s.RGBA(56, 56, 56, 0.92))
	colOverlayNavPressed = s.LightDark(s.RGBA(232, 232, 232, 0.96), s.RGBA(72, 72, 72, 0.96))
	colOverlayNavBorder  = s.LightDark(s.RGBA(0, 0, 0, 0.14), s.RGBA(255, 255, 255, 0.18))
)
