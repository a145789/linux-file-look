package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
)

// Shared Explorer-style controls. All state colors come from semantic tokens
// or Palette, so every helper works in both light and dark appearance.
var (
	styleGhostIconButton = s.Of(
		s.Width(32), s.Height(32), s.Padding(0), s.Gap(0), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(6),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleViewModeButton = s.Of(
		s.Width(28), s.Height(28), s.Padding(0), s.Gap(0), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(6),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleCommandButton = s.Of(
		s.Height(32), s.Padding(0, 10), s.Gap(6), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(6),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleNavRow = s.Of(
		s.Width(s.Fill), s.Height(34), s.Padding(0, 8), s.Gap(9), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Start), s.Radius(6),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleCrumbButton = s.Of(
		s.Height(26), s.Padding(0, 7), s.Shrink(0), s.Align(s.Center), s.Justify(s.Center),
		s.Radius(5), s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleCompactPrimary = s.Of(
		s.Height(34), s.Padding(0, 16), s.Radius(8),
		s.Background(s.Palette.Accent), s.BorderWidth(0), s.TextColor(s.Palette.AccentText),
		s.Hover(s.Background(s.Palette.AccentHover)), s.Pressed(s.Background(s.Palette.AccentPressed)),
	)
	styleCompactSecondary = s.Of(
		s.Height(34), s.Padding(0, 14), s.Radius(8),
		s.Background(colInputBg), s.BorderWidth(1), s.BorderColor(colDivider),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
)

func ghostIconButton(icon *mgo.SVG, label, tip string, disabled func() bool, click func()) mgo.Element {
	btn := mgo.Button("").Label(label).Tooltip(tip).OnClick(click).Style(styleGhostIconButton)
	if disabled != nil {
		btn.Disabled(disabled)
	}
	return btn.Children(func() {
		mgo.Icon(icon).Style(s.FontSize(17), s.NoShrink(true))
	})
}

func toolbarCommandButton(icon *mgo.SVG, label, tip string, disabled func() bool, click func()) mgo.Element {
	btn := mgo.Button("").Label(label).Tooltip(tip).OnClick(click).Style(styleCommandButton)
	if disabled != nil {
		btn.Disabled(disabled)
	}
	return btn.Children(func() {
		mgo.Icon(icon).Style(s.FontSize(16), s.NoShrink(true))
		mgo.Text(label).Style(s.NoWrap(true), s.FontWeight(s.Medium))
	})
}

func toolbarToggleButton(icon *mgo.SVG, label, tip string, checked func() bool, click func()) mgo.Element {
	return mgo.Button("").Label(label).Tooltip(tip).Checked(checked).OnClick(click).
		Style(styleCommandButton, s.Dynamic(func() s.Attr {
			if checked() {
				return s.Of(
					s.Background(colAccentSoft), s.TextColor(s.Palette.Accent),
					s.Hover(s.Background(colAccentSoftHover)), s.Pressed(s.Background(colAccentSoftPress)),
				)
			}
			return s.Attr{}
		})).Children(func() {
		mgo.Icon(icon).Style(s.FontSize(16), s.NoShrink(true))
		mgo.Text(label).Style(s.NoWrap(true), s.FontWeight(s.Medium))
	})
}

// viewModeButton is one icon in the two-way list/large-icon view switch.
// The active mode is carried by the button's checked state and accent tint.
func viewModeButton(icon *mgo.SVG, label, tip string, checked func() bool, click func()) mgo.Element {
	return mgo.Button("").Label(label).Tooltip(tip).Checked(checked).OnClick(click).
		Style(styleViewModeButton, s.Dynamic(func() s.Attr {
			if checked() {
				return s.Of(
					s.Background(colAccentSoft), s.TextColor(s.Palette.Accent),
					s.Hover(s.Background(colAccentSoftHover)), s.Pressed(s.Background(colAccentSoftPress)),
				)
			}
			return s.Attr{}
		})).Children(func() {
		mgo.Icon(icon).Style(s.FontSize(16), s.NoShrink(true))
	})
}

func navRowButton(icon *mgo.SVG, label, tip string, disabled func() bool, click func()) mgo.Element {
	btn := mgo.Button("").Label(label).Tooltip(tip).OnClick(click).Style(styleNavRow)
	if disabled != nil {
		btn.Disabled(disabled)
	}
	return btn.Children(func() {
		mgo.Icon(icon).Style(s.FontSize(17), s.NoShrink(true))
		mgo.Text(label).Style(s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true))
	})
}

func compactPrimaryButton(label string, click func()) mgo.Element {
	return mgo.PrimaryButton(label).OnClick(click).Style(styleCompactPrimary)
}

func compactSecondaryButton(label string, click func()) mgo.Element {
	return mgo.Button(label).OnClick(click).Style(styleCompactSecondary)
}
