package ui

import "testing"

func TestFileVisualForName(t *testing.T) {
	cases := map[string]fileVisualKind{
		"notes.txt":       fileVisualText,
		"README.md":       fileVisualText,
		"notes.mdown":     fileVisualText,
		"notes.mkd":       fileVisualText,
		"notes.mkdn":      fileVisualText,
		"app.log":         fileVisualLog,
		"main.go":         fileVisualCode,
		"deploy.sh":       fileVisualCode,
		"script.pl":       fileVisualCode,
		"Module.pm":       fileVisualCode,
		"report.awk":      fileVisualCode,
		"build.bat":       fileVisualCode,
		"build.cmd":       fileVisualCode,
		"module.psm1":     fileVisualCode,
		"data.psd1":       fileVisualCode,
		"config.yaml":     fileVisualConfig,
		".bashrc":         fileVisualConfig,
		"photo.png":       fileVisualImage,
		"broken.jpg":      fileVisualImage,
		"clip.mp4":        fileVisualVideo,
		"clip.m2ts":       fileVisualVideo,
		"voice.flac":      fileVisualAudio,
		"archive.zip":     fileVisualArchive,
		"firmware.bin":    fileVisualBinary,
		"LICENSE":         fileVisualGeneric,
		"file.unknownext": fileVisualGeneric,
	}
	for name, want := range cases {
		if got := fileVisualForName(name); got != want {
			t.Errorf("fileVisualForName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestEmbeddedSVGsUseSupportedFeatures(t *testing.T) {
	icons := map[string]interface{ Unsupported() []string }{
		"folder":     icoFolderColor,
		"file-text":  icoFileText,
		"file-log":   icoFileLog,
		"file-code":  icoFileCode,
		"file-image": icoFileImage,
		"file-video": icoFileVideo,
		"file-zip":   icoFileZip,
		"file-bin":   icoFileBinary,
		"back":       icoBack,
		"refresh":    icoRefresh,
		"plug":       icoPlug,
		"shield":     icoShield,
		"play":       icoPlay,
		"pause":      icoPause,
		"volume":     icoVolume,
		"mute":       icoMute,
		"fullscreen": icoFullscreen,
	}
	for name, icon := range icons {
		if unsupported := icon.Unsupported(); len(unsupported) > 0 {
			t.Errorf("%s icon uses unsupported SVG features: %v", name, unsupported)
		}
	}
}

func TestShellEllipsizeMiddle(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"big.iso", 18, "big.iso"},
		{"archive-2026-12-20.tar.gz", 18, "archive-…20.tar.gz"},
		{"中文文件名称很长需要省略显示.txt", 12, "中文文件名…显示.txt"},
		{"abcdef", 3, "a…f"},
	}
	for _, tc := range cases {
		if got := shellEllipsizeMiddle(tc.in, tc.max); got != tc.want {
			t.Errorf("shellEllipsizeMiddle(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}
