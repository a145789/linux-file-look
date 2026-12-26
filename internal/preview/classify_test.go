package preview

import (
	"fmt"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		name string
		want Kind
	}{
		{name: "", want: KindText},
		{name: "README", want: KindText},
		{name: "notes.txt", want: KindText},
		{name: "config.yaml", want: KindText},
		{name: ".bashrc", want: KindText},
		{name: ".env.local", want: KindText},
		{name: ".png", want: KindText},
		{name: "dir/.bashrc", want: KindText},
		{name: `dir\.bashrc`, want: KindText},
		{name: "dir.with.dot/README", want: KindText},
		{name: "dir.png/README", want: KindText},
		{name: "file.", want: KindText},
		{name: "document.pdf.txt", want: KindText},
		{name: "archive.txt.gz", want: KindOther},
		{name: "archive.tar.GZ", want: KindOther},
		{name: "photo.png.exe", want: KindOther},
		{name: "archive.zip.png", want: KindImage},
		{name: "notes.txt.png", want: KindImage},
		{name: "icon.ico", want: KindOther},
		{name: "photo.heic", want: KindOther},
		{name: "design.PSD", want: KindOther},
		{name: ".cover.PNG", want: KindImage},
		{name: "dir/.hidden.WebP", want: KindImage},
		{name: `dir\.hidden.JPG`, want: KindImage},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.name), func(t *testing.T) {
			if got := Classify(tt.name); got != tt.want {
				t.Fatalf("Classify(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestClassifyImagesAndVideosCaseInsensitive(t *testing.T) {
	imageExts := []string{"jpg", "jpeg", "png", "gif", "webp", "bmp"}
	for _, ext := range imageExts {
		for _, candidate := range []string{"photo." + ext, "photo." + strings.ToUpper(ext)} {
			if got := Classify(candidate); got != KindImage {
				t.Errorf("Classify(%q) = %v, want KindImage", candidate, got)
			}
			if !IsImageExt(candidate) || IsAmbiguousVideoExt(candidate) {
				t.Errorf("extension helpers disagree for %q", candidate)
			}
		}
	}

	videoExts := []string{"mp4", "m4v", "mov", "mkv", "webm", "avi", "ts", "m2ts"}
	for _, ext := range videoExts {
		for _, candidate := range []string{"clip." + ext, "clip." + strings.ToUpper(ext)} {
			if got := Classify(candidate); got != KindVideo {
				t.Errorf("Classify(%q) = %v, want KindVideo", candidate, got)
			}
			if IsImageExt(candidate) || IsAudioExt(candidate) || IsAmbiguousVideoExt(candidate) != (ext == "ts") {
				t.Errorf("extension helpers disagree for %q", candidate)
			}
		}
	}

	audioExts := []string{"mp3", "wav", "m4a", "aac", "flac", "ogg", "opus", "wma", "aif", "aiff", "m4b", "mka"}
	for _, ext := range audioExts {
		for _, candidate := range []string{"track." + ext, "track." + strings.ToUpper(ext)} {
			if got := Classify(candidate); got != KindAudio {
				t.Errorf("Classify(%q) = %v, want KindAudio", candidate, got)
			}
			if !IsAudioExt(candidate) || IsImageExt(candidate) || IsAmbiguousVideoExt(candidate) {
				t.Errorf("extension helpers disagree for %q", candidate)
			}
		}
	}
}

func TestKnownBinaryExtensions(t *testing.T) {
	// 契约列出的扩展名逐项检查，大小写均须识别为 KindOther。
	required := []string{
		"exe", "dll", "so", "dylib", "bin", "zip", "gz", "bz2", "xz", "7z", "rar", "tar",
		"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt",
		"woff", "woff2", "ttf", "otf",
		"class", "jar", "war", "pyc", "o", "a", "obj", "lib",
		"db", "sqlite", "sqlite3", "iso", "dmg", "msi", "deb", "rpm", "apk", "ipa",
		"wasm", "ico", "psd",
	}
	for _, ext := range required {
		for _, candidate := range []string{"payload." + ext, "payload." + strings.ToUpper(ext)} {
			if got := Classify(candidate); got != KindOther {
				t.Errorf("Classify(%q) = %v, want KindOther", candidate, got)
			}
			if IsImageExt(candidate) || IsAudioExt(candidate) || IsAmbiguousVideoExt(candidate) {
				t.Errorf("%q must not be classified as an image, audio, or video extension", candidate)
			}
		}
	}
}

func TestKnownBinaryExtras(t *testing.T) {
	// “等”包含的常见二进制类型，避免把明显不可读为文本的内容送去嗅探。
	for _, name := range []string{
		"data.tgz", "data.zst", "data.lz4", "data.epub", "data.odp", "data.ods",
		"lib.aar", "app.dex", "app.apk", "app.ipa", "font.ttc", "font.eot",
		"image.tiff", "image.tif", "image.avif", "image.jxl", "image.psb",
		"cert.der", "cert.p12", "cert.jks",
		"model.onnx", "model.pt", "model.safetensors", "movie.ogv",
	} {
		if Classify(name) != KindOther {
			t.Errorf("%q should be a known binary (KindOther)", name)
		}
	}
}

func TestAmbiguousVideoExtensions(t *testing.T) {
	for _, candidate := range []string{"app.ts", "src/types.ts", "APP.TS", "app.Ts"} {
		if !IsAmbiguousVideoExt(candidate) {
			t.Errorf("IsAmbiguousVideoExt(%q) = false, want true", candidate)
		}
		if Classify(candidate) != KindVideo {
			t.Errorf("%q must remain a video extension (content preflight happens in app)", candidate)
		}
	}
	for _, candidate := range []string{"clip.m2ts", "app.tsx", "app.js", "README", ".ts", "dir/.ts"} {
		if IsAmbiguousVideoExt(candidate) {
			t.Errorf("IsAmbiguousVideoExt(%q) = true, want false", candidate)
		}
	}
	for ext := range ambiguousVideoExts {
		if _, ok := videoExts[ext]; !ok {
			t.Errorf("ambiguous video extension %q is not listed in videoExts", ext)
		}
	}
}

func TestExtensionSetsAreDisjoint(t *testing.T) {
	for ext := range imageExts {
		if _, ok := knownBinaryExts[ext]; ok {
			t.Errorf("image extension %q also listed as known binary", ext)
		}
		if _, ok := videoExts[ext]; ok {
			t.Errorf("image extension %q also listed as video", ext)
		}
		if _, ok := audioExts[ext]; ok {
			t.Errorf("image extension %q also listed as audio", ext)
		}
	}
	for ext := range videoExts {
		if _, ok := knownBinaryExts[ext]; ok {
			t.Errorf("video extension %q also listed as known binary", ext)
		}
		if _, ok := audioExts[ext]; ok {
			t.Errorf("video extension %q also listed as audio", ext)
		}
	}
	for ext := range audioExts {
		if _, ok := knownBinaryExts[ext]; ok {
			t.Errorf("audio extension %q also listed as known binary", ext)
		}
	}
}

func TestExtensionHelpersIgnoreLeadingDotOnlyName(t *testing.T) {
	for _, name := range []string{".bashrc", ".exe", ".png", ".mp3", "README", "file."} {
		if IsImageExt(name) || IsAudioExt(name) || IsAmbiguousVideoExt(name) || Classify(name) != KindText {
			t.Errorf("%q should not have a classified extension", name)
		}
	}
}

func TestClassifyTreatsBackslashAsOrdinaryFilenameCharacter(t *testing.T) {
	tests := []struct {
		name    string
		kind    Kind
		image   bool
		ambigTS bool
	}{
		{name: `foo\.exe`, kind: KindOther},
		{name: `/home/u/foo\.exe`, kind: KindOther},
		{name: `dir/file\.exe`, kind: KindOther},
		{name: `a\b\c.ZIP`, kind: KindOther},
		{name: `foo\.png`, kind: KindImage, image: true},
		{name: `/home/u/foo\.JPG`, kind: KindImage, image: true},
		{name: `foo\.ts`, kind: KindVideo, ambigTS: true},
		{name: `dir\sub/photo.WebP`, kind: KindImage, image: true},
		{name: `dir\.bashrc`, kind: KindText},
		{name: `\.bashrc`, kind: KindText},
		{name: `dir.png/README`, kind: KindText},
		{name: `/var/log/.hidden.md`, kind: KindText},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%q", tc.name), func(t *testing.T) {
			if got := Classify(tc.name); got != tc.kind {
				t.Fatalf("Classify(%q) = %v, want %v", tc.name, got, tc.kind)
			}
			if IsImageExt(tc.name) != tc.image {
				t.Errorf("IsImageExt(%q) = %v, want %v", tc.name, !tc.image, tc.image)
			}
			if IsAmbiguousVideoExt(tc.name) != tc.ambigTS {
				t.Errorf("IsAmbiguousVideoExt(%q) = %v, want %v", tc.name, !tc.ambigTS, tc.ambigTS)
			}
		})
	}
}
