package preview

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/image/bmp"
)

func TestPreviewLimitConstants(t *testing.T) {
	if TextSniffBytes != 8<<10 {
		t.Errorf("TextSniffBytes = %d, want %d", TextSniffBytes, 8<<10)
	}
	if TextLimit != 256<<10 {
		t.Errorf("TextLimit = %d, want %d", TextLimit, 256<<10)
	}
	if ImageMaxBytes != 64<<20 {
		t.Errorf("ImageMaxBytes = %d, want %d", ImageMaxBytes, 64<<20)
	}
	if ImageMaxSide != 16384 {
		t.Errorf("ImageMaxSide = %d, want 16384", ImageMaxSide)
	}
	if ImageMaxPixels != 100_000_000 {
		t.Errorf("ImageMaxPixels = %d, want 100000000", ImageMaxPixels)
	}
	if ImageDisplayMaxSide != 4096 {
		t.Errorf("ImageDisplayMaxSide = %d, want 4096", ImageDisplayMaxSide)
	}
}

func testPatternImage(width, height int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*37 + y*11) % 256),
				G: uint8((x*13 + y*29 + 40) % 256),
				B: uint8((x*7 + y*17 + 80) % 256),
				A: 255,
			})
		}
	}
	return img
}

func encodePNGForTest(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeJPEGForTest(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeBMPForTest(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := bmp.Encode(&buf, img); err != nil {
		t.Fatalf("bmp.Encode: %v", err)
	}
	return buf.Bytes()
}

var (
	gifFirstFrameColor  = color.RGBA{R: 240, G: 20, B: 20, A: 255}
	gifSecondFrameColor = color.RGBA{R: 20, G: 220, B: 20, A: 255}
)

func encodeAnimatedGIFForTest(t *testing.T, width, height int) []byte {
	t.Helper()
	palette := color.Palette{gifFirstFrameColor, gifSecondFrameColor}
	first := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	// 索引 0 是红色，NewPaletted 的零值 Pix 已全部指向首帧颜色。
	second := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	for i := range second.Pix {
		second.Pix[i] = 1
	}
	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{first, second},
		Delay: []int{10, 10},
	})
	if err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func readWebPFixture(t *testing.T) []byte {
	t.Helper()
	// 复制自 golang.org/x/image@v0.49.0/testdata/blue-purple-pink.lossy.webp。
	data, err := os.ReadFile("testdata/blue-purple-pink.lossy.webp")
	if err != nil {
		t.Fatalf("read WebP fixture: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("WebP fixture is empty")
	}
	return data
}

func TestDecodeImageSupportedFormats(t *testing.T) {
	const width, height = 7, 5
	base := testPatternImage(width, height)
	gifData := encodeAnimatedGIFForTest(t, width, height)
	animated, err := gif.DecodeAll(bytes.NewReader(gifData))
	if err != nil {
		t.Fatalf("decode animated GIF fixture: %v", err)
	}
	if len(animated.Image) != 2 {
		t.Fatalf("GIF fixture has %d frames, want 2", len(animated.Image))
	}

	tests := []struct {
		name       string
		data       []byte
		wantFormat string
		wantWidth  int
		wantHeight int
		checkPixel bool
	}{
		{
			name:       "PNG",
			data:       encodePNGForTest(t, base),
			wantFormat: "png",
			wantWidth:  width,
			wantHeight: height,
			checkPixel: true,
		},
		{
			name:       "JPEG",
			data:       encodeJPEGForTest(t, base),
			wantFormat: "jpeg",
			wantWidth:  width,
			wantHeight: height,
		},
		{
			name:       "GIF first frame",
			data:       gifData,
			wantFormat: "gif",
			wantWidth:  width,
			wantHeight: height,
		},
		{
			name:       "BMP",
			data:       encodeBMPForTest(t, base),
			wantFormat: "bmp",
			wantWidth:  width,
			wantHeight: height,
			checkPixel: true,
		},
		{
			name:       "WebP",
			data:       readWebPFixture(t),
			wantFormat: "webp",
			wantWidth:  150,
			wantHeight: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := DecodeImage(tt.data)
			if err != nil {
				t.Fatalf("DecodeImage returned error: %v", err)
			}
			if res == nil {
				t.Fatal("DecodeImage returned nil result and nil error")
			}
			if res.Format != tt.wantFormat {
				t.Errorf("Format = %q, want %q", res.Format, tt.wantFormat)
			}
			if res.Width != tt.wantWidth || res.Height != tt.wantHeight {
				t.Errorf("result size = %dx%d, want %dx%d", res.Width, res.Height, tt.wantWidth, tt.wantHeight)
			}
			if res.Image == nil {
				t.Fatal("Image is nil")
			}
			bounds := res.Image.Bounds()
			if bounds.Dx() != tt.wantWidth || bounds.Dy() != tt.wantHeight {
				t.Errorf("image bounds = %v (%dx%d), want %dx%d", bounds, bounds.Dx(), bounds.Dy(), tt.wantWidth, tt.wantHeight)
			}
			if tt.checkPixel {
				got := color.RGBAModel.Convert(res.Image.At(bounds.Min.X+1, bounds.Min.Y+1))
				want := color.RGBAModel.Convert(base.At(1, 1))
				if got != want {
					t.Errorf("pixel at (1,1) = %#v, want %#v", got, want)
				}
			}
			if tt.wantFormat == "gif" {
				got := color.RGBAModel.Convert(res.Image.At(bounds.Min.X, bounds.Min.Y))
				if got != color.Color(gifFirstFrameColor) {
					t.Errorf("GIF first pixel = %#v, want first frame color %#v (not second frame)", got, gifFirstFrameColor)
				}
				if got == color.Color(gifSecondFrameColor) {
					t.Error("GIF returned the second frame instead of the first")
				}
			}
		})
	}
}

func TestDecodeImageCorruptData(t *testing.T) {
	base := testPatternImage(7, 5)
	pngData := encodePNGForTest(t, base)
	jpegData := encodeJPEGForTest(t, base)
	gifData := encodeAnimatedGIFForTest(t, 7, 5)
	bmpData := encodeBMPForTest(t, base)
	webpData := readWebPFixture(t)

	tests := []struct {
		name string
		data []byte
	}{
		{name: "truncated PNG", data: append([]byte(nil), pngData[:len(pngData)/2]...)},
		{name: "truncated JPEG", data: append([]byte(nil), jpegData[:len(jpegData)/2]...)},
		{name: "truncated GIF", data: append([]byte(nil), gifData[:len(gifData)/2]...)},
		{name: "truncated BMP", data: append([]byte(nil), bmpData[:len(bmpData)/2]...)},
		{name: "truncated WebP", data: append([]byte(nil), webpData[:len(webpData)/2]...)},
		{name: "PNG signature only", data: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}},
		{name: "PNG header then garbage", data: append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("not-a-png-chunk")...)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := DecodeImage(tt.data)
			if err == nil {
				t.Fatalf("DecodeImage succeeded with %+v for corrupt data", res)
			}
			if res != nil {
				t.Fatalf("DecodeImage result = %+v, want nil on error", res)
			}
			if !errors.Is(err, ErrInvalidImage) {
				t.Fatalf("error = %v, want errors.Is(err, ErrInvalidImage)", err)
			}
			if errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("corrupt recognized format must not be reported as unsupported: %v", err)
			}
			if !strings.Contains(err.Error(), "Decode") {
				t.Fatalf("error lost decoder reason: %v", err)
			}
		})
	}

	t.Run("png signature only preserves unexpected eof cause", func(t *testing.T) {
		_, err := DecodeImage([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		if !errors.Is(err, ErrInvalidImage) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("error = %v, want ErrInvalidImage wrapping io.ErrUnexpectedEOF", err)
		}
	})
}

func TestDecodeImageUnsupportedFormat(t *testing.T) {
	t.Run("unrecognized bytes", func(t *testing.T) {
		res, err := DecodeImage([]byte("plain text, not an image"))
		if err == nil || res != nil {
			t.Fatalf("DecodeImage = %+v, %v; want nil result and error", res, err)
		}
		if !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("error = %v, want ErrUnsupportedFormat", err)
		}
		if !errors.Is(err, image.ErrFormat) {
			t.Fatalf("error = %v, want wrapped image.ErrFormat reason", err)
		}
		if errors.Is(err, ErrInvalidImage) {
			t.Fatalf("unrecognized format should not be mislabeled invalid: %v", err)
		}
	})

	t.Run("empty input", func(t *testing.T) {
		res, err := DecodeImage(nil)
		if res != nil || !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("DecodeImage(nil) = %+v, %v; want ErrUnsupportedFormat", res, err)
		}
	})

	t.Run("registered but not allowlisted format", func(t *testing.T) {
		// 仅在本测试进程注册一个格式，验证 DecodeImage 依据格式名白名单拒绝，
		// 且不会调用完整 Decode。唯一 magic 避免与其它测试冲突。
		const magic = "\x89LFLpreviewUnsupportedTest\r\n\x1a\n"
		var fullDecodeCalled atomic.Bool
		image.RegisterFormat(
			"lfl-unsupported-test",
			magic,
			func(io.Reader) (image.Image, error) {
				fullDecodeCalled.Store(true)
				return image.NewRGBA(image.Rect(0, 0, 1, 1)), nil
			},
			func(io.Reader) (image.Config, error) {
				return image.Config{ColorModel: color.RGBAModel, Width: 2, Height: 2}, nil
			},
		)

		data := append([]byte(magic), []byte("body-bytes")...)
		res, err := DecodeImage(data)
		if res != nil || !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("DecodeImage(fake format) = %+v, %v; want nil and ErrUnsupportedFormat", res, err)
		}
		if fullDecodeCalled.Load() {
			t.Fatal("full Decode was called for a format outside the allowlist")
		}
		if !strings.Contains(err.Error(), "lfl-unsupported-test") {
			t.Fatalf("error should name rejected format, got %v", err)
		}
	})
}

func TestValidateImageDimensions(t *testing.T) {
	tests := []struct {
		name   string
		width  int
		height int
		want   error
	}{
		{name: "zero width", width: 0, height: 1, want: ErrInvalidImage},
		{name: "zero height", width: 1, height: 0, want: ErrInvalidImage},
		{name: "negative width", width: -1, height: 100, want: ErrInvalidImage},
		{name: "negative height", width: 100, height: -1, want: ErrInvalidImage},
		{name: "both zero", width: 0, height: 0, want: ErrInvalidImage},
		{name: "width over max side", width: ImageMaxSide + 1, height: 1, want: ErrImageDimensions},
		{name: "height over max side", width: 1, height: ImageMaxSide + 1, want: ErrImageDimensions},
		{name: "both sides over", width: ImageMaxSide + 1, height: ImageMaxSide + 1, want: ErrImageDimensions},
		{name: "over pixels within side limits", width: 10000, height: 10001, want: ErrImageDimensions},
		{name: "pixels just over at max side", width: ImageMaxSide, height: 6104, want: ErrImageDimensions},
		{name: "max side square", width: ImageMaxSide, height: ImageMaxSide, want: ErrImageDimensions},
		{name: "width at max side", width: ImageMaxSide, height: 1, want: nil},
		{name: "height at max side", width: 1, height: ImageMaxSide, want: nil},
		{name: "exact pixel limit", width: 10000, height: 10000, want: nil},
		{name: "exact pixel limit alternate", width: 12500, height: 8000, want: nil},
		{name: "just under pixel limit at max side", width: ImageMaxSide, height: 6103, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateImageDimensions(tt.width, tt.height)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("validateImageDimensions(%d, %d) = %v, want nil", tt.width, tt.height, err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("validateImageDimensions(%d, %d) = %v, want %v", tt.width, tt.height, err, tt.want)
			}
			if tt.want == ErrInvalidImage && errors.Is(err, ErrImageDimensions) {
				t.Fatalf("non-positive dimensions should be invalid, not over-limit: %v", err)
			}
		})
	}
}

// pngHeaderOnly 生成带有合法签名、IHDR 与 CRC，但没有 IDAT/IEND 的 PNG。
// DecodeConfig 只需 IHDR 即可读出声明尺寸；若误走完整 Decode 则会失败。
func pngHeaderOnly(width, height uint32) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	chunk := make([]byte, 4+4+13)
	binary.BigEndian.PutUint32(chunk[0:4], 13)
	copy(chunk[4:8], "IHDR")
	binary.BigEndian.PutUint32(chunk[8:12], width)
	binary.BigEndian.PutUint32(chunk[12:16], height)
	chunk[16] = 8 // bit depth
	chunk[17] = 2 // truecolor RGB
	out.Write(chunk)
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], crc32.ChecksumIEEE(chunk[4:]))
	out.Write(crc[:])
	return out.Bytes()
}

func TestDecodeImageRejectsHugeDeclaredDimensionsBeforeFullDecode(t *testing.T) {
	tests := []struct {
		name   string
		width  uint32
		height uint32
	}{
		{name: "declared width over max side", width: ImageMaxSide + 1, height: 1},
		{name: "declared height over max side", width: 1, height: ImageMaxSide + 1},
		{name: "declared pixels over limit", width: 10000, height: 10001},
		{name: "declared pixels just over at max side", width: ImageMaxSide, height: 6104},
		{name: "declared square bomb", width: 65535, height: 65535},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := pngHeaderOnly(tt.width, tt.height)
			res, err := DecodeImage(data)
			if err == nil || res != nil {
				t.Fatalf("DecodeImage(%dx%d header) = %+v, %v; want ErrImageDimensions", tt.width, tt.height, res, err)
			}
			if !errors.Is(err, ErrImageDimensions) {
				t.Fatalf("error = %v, want ErrImageDimensions (config rejection before Decode)", err)
			}
			if errors.Is(err, ErrInvalidImage) {
				t.Fatalf("header-only image reached full Decode instead of being rejected by DecodeConfig check: %v", err)
			}
		})
	}
}

func TestCheckImageSizeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		size int
		want error
	}{
		{size: 0, want: nil},
		{size: 1, want: nil},
		{size: ImageMaxBytes, want: nil},
		{size: ImageMaxBytes + 1, want: ErrImageTooLarge},
		{size: ImageMaxBytes * 2, want: ErrImageTooLarge},
	} {
		err := checkImageSize(tc.size)
		if tc.want == nil {
			if err != nil {
				t.Errorf("checkImageSize(%d) = %v, want nil", tc.size, err)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("checkImageSize(%d) = %v, want %v", tc.size, err, tc.want)
		}
		if errors.Is(err, ErrImageDimensions) || errors.Is(err, ErrInvalidImage) {
			t.Errorf("oversize error misclassified: %v", err)
		}
	}
}

func TestDecodeImageRejectsOversizedSlice(t *testing.T) {
	// 只分配不触碰底层字节；DecodeImage 必须在任何解析前按长度拒绝。
	oversized := make([]byte, ImageMaxBytes+1)
	res, err := DecodeImage(oversized)
	if res != nil || !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("DecodeImage(oversized) = %+v, %v; want nil and ErrImageTooLarge", res, err)
	}
	if !strings.Contains(ImageFriendlyError(err), "过大") {
		t.Fatalf("friendly message = %q, want oversize explanation", ImageFriendlyError(err))
	}
}

func TestDownscaleImage(t *testing.T) {
	t.Run("nil image and non-positive limit return original", func(t *testing.T) {
		if got := DownscaleImage(nil, 4); got != nil {
			t.Fatalf("DownscaleImage(nil, 4) = %v, want nil", got)
		}
		src := testPatternImage(8, 4)
		for _, limit := range []int{0, -1} {
			if got := DownscaleImage(src, limit); got != src {
				t.Fatalf("DownscaleImage(src, %d) copied or changed the image", limit)
			}
		}
	})

	tests := []struct {
		name          string
		width, height int
		maxSide       int
		wantWidth     int
		wantHeight    int
		wantSame      bool
	}{
		{name: "within limit unchanged", width: 8, height: 4, maxSide: 8, wantWidth: 8, wantHeight: 4, wantSame: true},
		{name: "smaller unchanged", width: 3, height: 2, maxSide: 4096, wantWidth: 3, wantHeight: 2, wantSame: true},
		{name: "wide", width: 8, height: 4, maxSide: 4, wantWidth: 4, wantHeight: 2},
		{name: "tall", width: 4, height: 8, maxSide: 4, wantWidth: 2, wantHeight: 4},
		{name: "square", width: 5, height: 5, maxSide: 4, wantWidth: 4, wantHeight: 4},
		{name: "extreme wide keeps one pixel high", width: 9, height: 1, maxSide: 4, wantWidth: 4, wantHeight: 1},
		{name: "extreme tall keeps one pixel wide", width: 1, height: 9, maxSide: 4, wantWidth: 1, wantHeight: 4},
		{name: "display limit wide", width: 5000, height: 8, maxSide: ImageDisplayMaxSide, wantWidth: 4096, wantHeight: 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := testPatternImage(tt.width, tt.height)
			got := DownscaleImage(src, tt.maxSide)
			if tt.wantSame {
				if got != src {
					t.Fatal("image within limit should be returned unchanged")
				}
				return
			}
			rgba, ok := got.(*image.RGBA)
			if !ok {
				t.Fatalf("DownscaleImage returned %T, want *image.RGBA", got)
			}
			wantRect := image.Rect(0, 0, tt.wantWidth, tt.wantHeight)
			if rgba.Rect != wantRect {
				t.Fatalf("bounds = %v, want %v", rgba.Rect, wantRect)
			}
			if rgba.Stride != tt.wantWidth*4 {
				t.Fatalf("stride = %d, want %d", rgba.Stride, tt.wantWidth*4)
			}
			if len(rgba.Pix) != tt.wantWidth*tt.wantHeight*4 || cap(rgba.Pix) != len(rgba.Pix) {
				t.Fatalf("pixels len=%d cap=%d, want tight %d bytes", len(rgba.Pix), cap(rgba.Pix), tt.wantWidth*tt.wantHeight*4)
			}
		})
	}

	t.Run("non-zero source origin", func(t *testing.T) {
		src := image.NewRGBA(image.Rect(10, 20, 18, 24))
		for i := 0; i < len(src.Pix); i += 4 {
			src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = 240, 20, 10, 255
		}
		got := DownscaleImage(src, 4)
		rgba, ok := got.(*image.RGBA)
		if !ok {
			t.Fatalf("DownscaleImage returned %T, want *image.RGBA", got)
		}
		if rgba.Rect != image.Rect(0, 0, 4, 2) {
			t.Fatalf("bounds = %v, want (0,0)-(4,2)", rgba.Rect)
		}
		for y := 0; y < 2; y++ {
			for x := 0; x < 4; x++ {
				gotColor := rgba.RGBAAt(x, y)
				if gotColor.A != 255 || gotColor.R < 200 || gotColor.G > 60 || gotColor.B > 40 {
					t.Fatalf("pixel (%d,%d) = %#v, want opaque source red", x, y, gotColor)
				}
			}
		}
	})

	t.Run("alpha is downscaled premultiplied", func(t *testing.T) {
		src := image.NewNRGBA(image.Rect(0, 0, 2, 1))
		src.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
		src.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 0, B: 255, A: 0})
		got := DownscaleImage(src, 1)
		rgba, ok := got.(*image.RGBA)
		if !ok {
			t.Fatalf("DownscaleImage returned %T, want *image.RGBA", got)
		}
		c := rgba.RGBAAt(0, 0)
		if c.R < 120 || c.R > 136 || c.A < 120 || c.A > 136 || c.G > 4 || c.B > 4 {
			t.Fatalf("premultiplied alpha pixel = %#v, want about R=128 A=128 with no blue bleed", c)
		}
	})
}

func TestDownscaleImageAcrossFormats(t *testing.T) {
	base := testPatternImage(7, 5)
	tests := []struct {
		name       string
		data       []byte
		wantWidth  int
		wantHeight int
		wantFormat string
		firstGIF   bool
	}{
		{name: "PNG", data: encodePNGForTest(t, base), wantWidth: 7, wantHeight: 5, wantFormat: "png"},
		{name: "JPEG", data: encodeJPEGForTest(t, base), wantWidth: 7, wantHeight: 5, wantFormat: "jpeg"},
		{name: "GIF first frame", data: encodeAnimatedGIFForTest(t, 7, 5), wantWidth: 7, wantHeight: 5, wantFormat: "gif", firstGIF: true},
		{name: "BMP", data: encodeBMPForTest(t, base), wantWidth: 7, wantHeight: 5, wantFormat: "bmp"},
		{name: "WebP", data: readWebPFixture(t), wantWidth: 150, wantHeight: 100, wantFormat: "webp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := DecodeImage(tt.data)
			if err != nil {
				t.Fatalf("DecodeImage: %v", err)
			}
			if res.Width != tt.wantWidth || res.Height != tt.wantHeight || res.Format != tt.wantFormat {
				t.Fatalf("DecodeImage = %dx%d %q, want %dx%d %q", res.Width, res.Height, res.Format, tt.wantWidth, tt.wantHeight, tt.wantFormat)
			}
			got := DownscaleImage(res.Image, 4)
			rgba, ok := got.(*image.RGBA)
			if !ok {
				t.Fatalf("DownscaleImage returned %T, want *image.RGBA", got)
			}
			if rgba.Rect != image.Rect(0, 0, 4, 2) {
				t.Fatalf("bounds = %v, want (0,0)-(4,2)", rgba.Rect)
			}
			if tt.firstGIF {
				c := rgba.RGBAAt(0, 0)
				if c.R < 200 || c.G > 60 || c.B > 60 || c.A != 255 {
					t.Fatalf("GIF first pixel = %#v, want first-frame red", c)
				}
			}
		})
	}
}

func TestImageFriendlyError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		contains []string
	}{
		{name: "nil", err: nil},
		{name: "too large", err: ErrImageTooLarge, contains: []string{"过大", "64 MiB"}},
		{name: "too large wrapped", err: fmt.Errorf("outer: %w", ErrImageTooLarge), contains: []string{"过大"}},
		{name: "dimensions", err: ErrImageDimensions, contains: []string{"尺寸超限", "16384", "1 亿"}},
		{name: "dimensions wrapped", err: fmt.Errorf("outer: %w", ErrImageDimensions), contains: []string{"尺寸超限"}},
		{name: "unsupported", err: ErrUnsupportedFormat, contains: []string{"格式不支持", "JPEG", "PNG", "GIF", "WebP", "BMP"}},
		{name: "unsupported wrapped", err: fmt.Errorf("outer: %w", ErrUnsupportedFormat), contains: []string{"格式不支持"}},
		{name: "invalid", err: ErrInvalidImage, contains: []string{"损坏"}},
		{name: "invalid with cause", err: fmt.Errorf("%w: %w", ErrInvalidImage, errors.New("decoder detail")), contains: []string{"损坏"}},
		{name: "unknown", err: errors.New("boom 123"), contains: []string{"图片", "boom 123"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ImageFriendlyError(tt.err)
			if tt.err == nil {
				if got != "" {
					t.Fatalf("ImageFriendlyError(nil) = %q, want empty string", got)
				}
				return
			}
			if got == "" {
				t.Fatal("ImageFriendlyError returned empty string")
			}
			for _, want := range tt.contains {
				if !strings.Contains(got, want) {
					t.Errorf("ImageFriendlyError(%v) = %q, want substring %q", tt.err, got, want)
				}
			}
		})
	}
}
