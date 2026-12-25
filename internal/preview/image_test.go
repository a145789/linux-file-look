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

func testLetterColor(ch byte) color.RGBA {
	i := ch - 'A' + 1
	return color.RGBA{R: i * 31, G: i * 17, B: i * 7, A: 255}
}

func TestOrientImageAllOrientations(t *testing.T) {
	// 3x2 source with a unique color per pixel:
	//   A B C
	//   D E F
	// A non-zero origin verifies that orientation works on arbitrary bounds.
	src := image.NewRGBA(image.Rect(10, 20, 13, 22))
	letters := []byte("ABCDEF")
	for i, ch := range letters {
		src.SetRGBA(10+i%3, 20+i/3, testLetterColor(ch))
	}
	layouts := []struct {
		orientation int
		rows        []string
	}{
		{1, []string{"ABC", "DEF"}},
		{2, []string{"CBA", "FED"}},     // flip horizontal
		{3, []string{"FED", "CBA"}},     // rotate 180
		{4, []string{"DEF", "ABC"}},     // flip vertical
		{5, []string{"AD", "BE", "CF"}}, // transpose
		{6, []string{"DA", "EB", "FC"}}, // rotate 90 CW
		{7, []string{"FC", "EB", "DA"}}, // transverse
		{8, []string{"CF", "BE", "AD"}}, // rotate 90 CCW
	}
	for _, tc := range layouts {
		t.Run(fmt.Sprintf("orientation-%d", tc.orientation), func(t *testing.T) {
			got := orientImage(src, tc.orientation)
			h := len(tc.rows)
			w := len(tc.rows[0])
			if wantRect := image.Rect(0, 0, w, h); got.Rect != wantRect {
				t.Fatalf("bounds = %v, want %v", got.Rect, wantRect)
			}
			for y, row := range tc.rows {
				for x := 0; x < w; x++ {
					if c, want := got.RGBAAt(x, y), testLetterColor(row[x]); c != want {
						t.Errorf("pixel (%d,%d) = %v, want %q = %v", x, y, c, row[x], want)
					}
				}
			}
		})
	}
	// The source image must not be modified by orientation.
	for i, ch := range letters {
		if got, want := src.RGBAAt(10+i%3, 20+i/3), testLetterColor(ch); got != want {
			t.Fatalf("source pixel %q changed to %v, want %v", ch, got, want)
		}
	}
}

func exifTIFF(order binary.ByteOrder, orientation uint16) []byte {
	tiff := make([]byte, 8+2+12+4)
	if order == binary.LittleEndian {
		copy(tiff[0:2], "II")
	} else {
		copy(tiff[0:2], "MM")
	}
	order.PutUint16(tiff[2:4], 42)
	order.PutUint32(tiff[4:8], 8)
	order.PutUint16(tiff[8:10], 1)       // one entry
	order.PutUint16(tiff[10:12], 0x0112) // Orientation
	order.PutUint16(tiff[12:14], 3)      // SHORT
	order.PutUint32(tiff[14:18], 1)      // count 1
	order.PutUint16(tiff[18:20], orientation)
	return tiff
}

func exifAPP1Payload(tiff []byte) []byte {
	return append([]byte("Exif\x00\x00"), tiff...)
}

func jpegWithAPP1(t *testing.T, jpegData []byte, payloads ...[]byte) []byte {
	t.Helper()
	if len(jpegData) < 2 || jpegData[0] != 0xFF || jpegData[1] != 0xD8 {
		t.Fatal("jpegWithAPP1 needs a JPEG fixture")
	}
	out := make([]byte, 0, len(jpegData)+64*len(payloads))
	out = append(out, jpegData[:2]...)
	for _, payload := range payloads {
		if len(payload) > 0xFFFF-2 {
			t.Fatalf("APP1 payload too large for test: %d", len(payload))
		}
		n := len(payload) + 2
		out = append(out, 0xFF, 0xE1, byte(n>>8), byte(n))
		out = append(out, payload...)
	}
	out = append(out, jpegData[2:]...)
	return out
}

func jpegWithEXIFOrientation(t *testing.T, jpegData []byte, orientation uint16, order binary.ByteOrder) []byte {
	t.Helper()
	return jpegWithAPP1(t, jpegData, exifAPP1Payload(exifTIFF(order, orientation)))
}

var (
	exifQuadrantNames  = []string{"red", "green", "blue", "yellow"}
	exifQuadrantColors = map[string]color.RGBA{
		"red":    {R: 255, A: 255},
		"green":  {G: 255, A: 255},
		"blue":   {B: 255, A: 255},
		"yellow": {R: 255, G: 255, A: 255},
	}
)

// exifQuadrantJPEG returns a 32x16 JPEG with four solid 16x8 quadrants:
// red top-left, green top-right, blue bottom-left, yellow bottom-right.
func exifQuadrantJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 16))
	fill := func(x0, y0, x1, y1 int, c color.RGBA) {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				img.SetRGBA(x, y, c)
			}
		}
	}
	fill(0, 0, 16, 8, exifQuadrantColors["red"])
	fill(16, 0, 32, 8, exifQuadrantColors["green"])
	fill(0, 8, 16, 16, exifQuadrantColors["blue"])
	fill(16, 8, 32, 16, exifQuadrantColors["yellow"])
	return encodeJPEGForTest(t, img)
}

func nearestQuadrantColor(c color.RGBA) string {
	best := ""
	bestDist := int64(1<<62 - 1)
	for _, name := range exifQuadrantNames {
		ref := exifQuadrantColors[name]
		dr := int64(c.R) - int64(ref.R)
		dg := int64(c.G) - int64(ref.G)
		db := int64(c.B) - int64(ref.B)
		if d := dr*dr + dg*dg + db*db; d < bestDist {
			best, bestDist = name, d
		}
	}
	return best
}

func TestDecodeImageAppliesJPEGEXIFOrientation(t *testing.T) {
	baseJPEG := exifQuadrantJPEG(t)
	type quarters struct{ tl, tr, bl, br string }
	cases := []struct {
		orientation uint16
		w, h        int
		want        quarters
	}{
		{1, 32, 16, quarters{"red", "green", "blue", "yellow"}},
		{2, 32, 16, quarters{"green", "red", "yellow", "blue"}},
		{3, 32, 16, quarters{"yellow", "blue", "green", "red"}},
		{4, 32, 16, quarters{"blue", "yellow", "red", "green"}},
		{5, 16, 32, quarters{"red", "blue", "green", "yellow"}},
		{6, 16, 32, quarters{"blue", "red", "yellow", "green"}},
		{7, 16, 32, quarters{"yellow", "green", "blue", "red"}},
		{8, 16, 32, quarters{"green", "yellow", "red", "blue"}},
	}
	for _, tc := range cases {
		for _, byteOrder := range []struct {
			name  string
			order binary.ByteOrder
		}{
			{"little-endian", binary.LittleEndian},
			{"big-endian", binary.BigEndian},
		} {
			t.Run(fmt.Sprintf("orientation-%d/%s", tc.orientation, byteOrder.name), func(t *testing.T) {
				data := jpegWithEXIFOrientation(t, baseJPEG, tc.orientation, byteOrder.order)
				res, err := DecodeImage(data)
				if err != nil {
					t.Fatalf("DecodeImage: %v", err)
				}
				if res.Format != "jpeg" || res.Width != tc.w || res.Height != tc.h {
					t.Fatalf("result = %dx%d %q, want %dx%d jpeg", res.Width, res.Height, res.Format, tc.w, tc.h)
				}
				wantBounds := image.Rect(0, 0, tc.w, tc.h)
				if res.Image.Bounds() != wantBounds {
					t.Fatalf("image bounds = %v, want %v", res.Image.Bounds(), wantBounds)
				}

				var points [4][2]int
				if tc.w == 32 {
					points = [4][2]int{{8, 4}, {24, 4}, {8, 12}, {24, 12}}
				} else {
					points = [4][2]int{{4, 8}, {12, 8}, {4, 24}, {12, 24}}
				}
				wants := [4]string{tc.want.tl, tc.want.tr, tc.want.bl, tc.want.br}
				for i, p := range points {
					c := color.RGBAModel.Convert(res.Image.At(p[0], p[1])).(color.RGBA)
					if got := nearestQuadrantColor(c); got != wants[i] {
						t.Fatalf("orientation %d quadrant %d at %v = %v (%s), want %s", tc.orientation, i, p, c, got, wants[i])
					}
				}

				// Display downscaling keeps the oriented aspect ratio.
				scaled := DownscaleImage(res.Image, 8)
				rgba, ok := scaled.(*image.RGBA)
				if !ok {
					t.Fatalf("DownscaleImage returned %T, want *image.RGBA", scaled)
				}
				wantScaled := image.Rect(0, 0, 8, 4)
				if tc.w == 16 {
					wantScaled = image.Rect(0, 0, 4, 8)
				}
				if rgba.Rect != wantScaled {
					t.Fatalf("downscaled bounds = %v, want %v (oriented aspect ratio)", rgba.Rect, wantScaled)
				}
			})
		}
	}

	t.Run("orientation 1 matches JPEG without EXIF", func(t *testing.T) {
		plain, err := DecodeImage(baseJPEG)
		if err != nil {
			t.Fatalf("DecodeImage(plain): %v", err)
		}
		withOne, err := DecodeImage(jpegWithEXIFOrientation(t, baseJPEG, 1, binary.BigEndian))
		if err != nil {
			t.Fatalf("DecodeImage(orientation 1): %v", err)
		}
		if plain.Width != withOne.Width || plain.Height != withOne.Height || plain.Format != withOne.Format {
			t.Fatalf("orientation 1 result differs from plain JPEG: %+v vs %+v", withOne, plain)
		}
		for _, p := range [][2]int{{8, 4}, {24, 4}, {8, 12}, {24, 12}} {
			a := color.RGBAModel.Convert(plain.Image.At(p[0], p[1])).(color.RGBA)
			b := color.RGBAModel.Convert(withOne.Image.At(p[0], p[1])).(color.RGBA)
			if a != b {
				t.Fatalf("orientation 1 pixel %v = %v, want %v", p, b, a)
			}
		}
	})

	t.Run("grayscale JPEG", func(t *testing.T) {
		gray := image.NewGray(image.Rect(0, 0, 16, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 16; x++ {
				v := uint8(20)
				if x < 8 {
					v = 235
				}
				gray.SetGray(x, y, color.Gray{Y: v})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, gray, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatalf("jpeg.Encode: %v", err)
		}
		res, err := DecodeImage(jpegWithEXIFOrientation(t, buf.Bytes(), 6, binary.LittleEndian))
		if err != nil {
			t.Fatalf("DecodeImage: %v", err)
		}
		if res.Width != 8 || res.Height != 16 || res.Image.Bounds() != image.Rect(0, 0, 8, 16) {
			t.Fatalf("grayscale rotated result = %dx%d bounds=%v, want 8x16", res.Width, res.Height, res.Image.Bounds())
		}
		// The bright left half turns into the top half after a 90° CW turn.
		top := color.RGBAModel.Convert(res.Image.At(4, 4)).(color.RGBA)
		bottom := color.RGBAModel.Convert(res.Image.At(4, 12)).(color.RGBA)
		if top.R < 180 || top.R != top.G || top.G != top.B || top.A != 255 {
			t.Fatalf("top half pixel = %v, want opaque bright gray", top)
		}
		if bottom.R > 80 || bottom.R != bottom.G || bottom.G != bottom.B || bottom.A != 255 {
			t.Fatalf("bottom half pixel = %v, want opaque dark gray", bottom)
		}
	})
}

func tiffHeader(order binary.ByteOrder) []byte {
	tiff := make([]byte, 8)
	if order == binary.LittleEndian {
		copy(tiff[0:2], "II")
	} else {
		copy(tiff[0:2], "MM")
	}
	order.PutUint16(tiff[2:4], 42)
	order.PutUint32(tiff[4:8], 8)
	return tiff
}

func tiffSingleOrientationEntry(order binary.ByteOrder, typ uint16, count, value uint32) []byte {
	tiff := tiffHeader(order)
	body := make([]byte, 2+12+4)
	order.PutUint16(body[0:2], 1)
	order.PutUint16(body[2:4], 0x0112)
	order.PutUint16(body[4:6], typ)
	order.PutUint32(body[6:10], count)
	if typ == 3 && count == 1 {
		order.PutUint16(body[10:12], uint16(value))
	} else {
		order.PutUint32(body[10:14], value)
	}
	return append(tiff, body...)
}

func TestJPEGEXIFOrientationMalformedAndOutOfRangeIgnored(t *testing.T) {
	baseJPEG := exifQuadrantJPEG(t)
	validTIFF := exifTIFF(binary.BigEndian, 6)

	corruptPayloads := []struct {
		name    string
		payload []byte
	}{
		{"exif signature only", []byte("Exif\x00\x00")},
		{"short tiff header", exifAPP1Payload([]byte("II*\x00"))},
		{"wrong tiff byte order", exifAPP1Payload(append([]byte("XX"), validTIFF[2:]...))},
		{"wrong tiff magic", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint16(tiff[2:4], 43)
			return exifAPP1Payload(tiff)
		}()},
		{"ifd offset zero", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint32(tiff[4:8], 0)
			return exifAPP1Payload(tiff)
		}()},
		{"ifd offset inside header", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint32(tiff[4:8], 4)
			return exifAPP1Payload(tiff)
		}()},
		{"ifd offset out of range", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint32(tiff[4:8], 0xFFFFFFF0)
			return exifAPP1Payload(tiff)
		}()},
		{"ifd count out of range", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint16(tiff[8:10], 0xFFFF)
			return exifAPP1Payload(tiff)
		}()},
		{"entry table truncated", func() []byte {
			tiff := append([]byte(nil), validTIFF...)
			binary.BigEndian.PutUint16(tiff[8:10], 2) // only one entry present
			return exifAPP1Payload(tiff)
		}()},
		{"orientation zero", exifAPP1Payload(tiffSingleOrientationEntry(binary.LittleEndian, 3, 1, 0))},
		{"orientation nine", exifAPP1Payload(tiffSingleOrientationEntry(binary.BigEndian, 3, 1, 9))},
		{"orientation max", exifAPP1Payload(tiffSingleOrientationEntry(binary.LittleEndian, 3, 1, 0xFFFF))},
		{"wrong type LONG", exifAPP1Payload(tiffSingleOrientationEntry(binary.LittleEndian, 4, 1, 6))},
		{"wrong count two", exifAPP1Payload(tiffSingleOrientationEntry(binary.BigEndian, 3, 2, 6))},
	}
	for _, tc := range corruptPayloads {
		t.Run(tc.name, func(t *testing.T) {
			data := jpegWithAPP1(t, baseJPEG, tc.payload)
			if got := jpegEXIFOrientation(data); got != 1 {
				t.Fatalf("jpegEXIFOrientation = %d, want 1 (ignored)", got)
			}
			res, err := DecodeImage(data)
			if err != nil {
				t.Fatalf("DecodeImage rejected a valid JPEG with corrupt EXIF: %v", err)
			}
			if res.Width != 32 || res.Height != 16 || res.Image.Bounds() != image.Rect(0, 0, 32, 16) {
				t.Fatalf("corrupt EXIF changed image orientation: %dx%d bounds=%v", res.Width, res.Height, res.Image.Bounds())
			}
			c := color.RGBAModel.Convert(res.Image.At(8, 4)).(color.RGBA)
			if nearestQuadrantColor(c) != "red" {
				t.Fatalf("top-left quadrant = %v, want red (normal orientation)", c)
			}
		})
	}

	t.Run("not a jpeg", func(t *testing.T) {
		if got := jpegEXIFOrientation([]byte("not a jpeg")); got != 1 {
			t.Fatalf("jpegEXIFOrientation(non-JPEG) = %d, want 1", got)
		}
		if got := jpegEXIFOrientation(nil); got != 1 {
			t.Fatalf("jpegEXIFOrientation(nil) = %d, want 1", got)
		}
	})

	t.Run("truncated or malformed app1 segment", func(t *testing.T) {
		payload := exifAPP1Payload(validTIFF)
		// Declared segment length extends beyond the data.
		truncated := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF}, payload...)
		if got := jpegEXIFOrientation(truncated); got != 1 {
			t.Fatalf("truncated APP1 orientation = %d, want 1", got)
		}
		// Segment length shorter than the 2-byte length field.
		zeroLen := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x00}, payload...)
		if got := jpegEXIFOrientation(zeroLen); got != 1 {
			t.Fatalf("zero-length APP1 orientation = %d, want 1", got)
		}
		oneLen := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01}, payload...)
		if got := jpegEXIFOrientation(oneLen); got != 1 {
			t.Fatalf("length-1 APP1 orientation = %d, want 1", got)
		}
	})

	t.Run("xmp and corrupt app1 before valid exif", func(t *testing.T) {
		xmp := []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta/>")
		data := jpegWithAPP1(t, baseJPEG,
			xmp,
			exifAPP1Payload([]byte("II*\x00broken")),
			exifAPP1Payload(validTIFF),
		)
		if got := jpegEXIFOrientation(data); got != 6 {
			t.Fatalf("jpegEXIFOrientation = %d, want 6 from the later valid EXIF segment", got)
		}
		res, err := DecodeImage(data)
		if err != nil {
			t.Fatalf("DecodeImage: %v", err)
		}
		if res.Width != 16 || res.Height != 32 {
			t.Fatalf("rotated dimensions = %dx%d, want 16x32", res.Width, res.Height)
		}
	})

	t.Run("orientation tag after another ifd entry", func(t *testing.T) {
		order := binary.LittleEndian
		tiff := tiffHeader(order)
		body := make([]byte, 2+2*12+4)
		order.PutUint16(body[0:2], 2)
		order.PutUint16(body[2:4], 0x010F) // Make
		order.PutUint16(body[4:6], 2)
		order.PutUint32(body[6:10], 4)
		second := 2 + 12
		order.PutUint16(body[second:second+2], 0x0112)
		order.PutUint16(body[second+2:second+4], 3)
		order.PutUint32(body[second+4:second+8], 1)
		order.PutUint16(body[second+8:second+10], 7)
		data := jpegWithAPP1(t, baseJPEG, exifAPP1Payload(append(tiff, body...)))
		if got := jpegEXIFOrientation(data); got != 7 {
			t.Fatalf("jpegEXIFOrientation = %d, want 7 from the second IFD entry", got)
		}
	})

	t.Run("exif after other segments and fill bytes", func(t *testing.T) {
		payload := exifAPP1Payload(validTIFF)
		n := len(payload) + 2
		stream := []byte{0xFF, 0xD8}
		// COM segment "hi".
		stream = append(stream, 0xFF, 0xFE, 0x00, 0x04, 'h', 'i')
		// Extra fill bytes before the APP1 marker.
		stream = append(stream, 0xFF, 0xFF, 0xE1, byte(n>>8), byte(n))
		stream = append(stream, payload...)
		stream = append(stream, 0xFF, 0xDA, 0x00, 0x02)
		if got := jpegEXIFOrientation(stream); got != 6 {
			t.Fatalf("jpegEXIFOrientation = %d, want 6", got)
		}
	})

	t.Run("prefix truncation never panics", func(t *testing.T) {
		full := jpegWithEXIFOrientation(t, baseJPEG, 8, binary.LittleEndian)
		for n := 0; n <= len(full); n++ {
			if got := jpegEXIFOrientation(full[:n]); got < 1 || got > 8 {
				t.Fatalf("jpegEXIFOrientation(prefix %d) = %d, want 1..8", n, got)
			}
		}
	})

	t.Run("random bytes in tiff parser never panic", func(t *testing.T) {
		state := uint32(0x12345678)
		next := func() byte {
			state = state*1664525 + 1013904223
			return byte(state >> 24)
		}
		for n := 0; n < 64; n++ {
			for iter := 0; iter < 16; iter++ {
				buf := make([]byte, n)
				for i := range buf {
					buf[i] = next()
				}
				if got := tiffOrientation(buf); got < 0 || got > 8 {
					t.Fatalf("tiffOrientation(random %d bytes) = %d, want 0..8", n, got)
				}
			}
		}
	})
}

func TestDecodeImageForDisplayOrientations(t *testing.T) {
	base := testPatternImage(40, 20)
	baseJPEG := encodeJPEGForTest(t, base)

	for _, orientation := range []uint16{1, 2, 3, 4, 5, 6, 7, 8} {
		data := jpegWithEXIFOrientation(t, baseJPEG, orientation, binary.LittleEndian)
		full, err := DecodeImage(data)
		if err != nil {
			t.Fatalf("orientation %d DecodeImage: %v", orientation, err)
		}
		// Non-downscaled path preserves exact bounds & dimensions.
		same, err := DecodeImageForDisplay(data, 64)
		if err != nil {
			t.Fatalf("orientation %d DecodeImageForDisplay(64): %v", orientation, err)
		}
		if same.Width != full.Width || same.Height != full.Height {
			t.Fatalf("orientation %d dims = %dx%d, want %dx%d", orientation, same.Width, same.Height, full.Width, full.Height)
		}
		sb := same.Image.Bounds()
		if sb.Dx() != full.Width || sb.Dy() != full.Height {
			t.Fatalf("orientation %d image bounds = %dx%d, want %dx%d", orientation, sb.Dx(), sb.Dy(), full.Width, full.Height)
		}

		// Downscaled path preserves orientation-corrected original dimensions
		// while bounding the returned bitmap's longest edge to maxSide.
		scaled, err := DecodeImageForDisplay(data, 20)
		if err != nil {
			t.Fatalf("orientation %d DecodeImageForDisplay(20): %v", orientation, err)
		}
		if scaled.Width != full.Width || scaled.Height != full.Height {
			t.Fatalf("orientation %d scaled orig dims = %dx%d, want %dx%d", orientation, scaled.Width, scaled.Height, full.Width, full.Height)
		}
		b := scaled.Image.Bounds()
		if b.Dx() > 20 || b.Dy() > 20 {
			t.Fatalf("orientation %d scaled bounds = %dx%d, want max side <= 20", orientation, b.Dx(), b.Dy())
		}
		if orientation >= 5 && b.Dx() >= b.Dy() {
			t.Fatalf("orientation %d expected portrait after transpose, got %dx%d", orientation, b.Dx(), b.Dy())
		}
		if orientation < 5 && b.Dx() <= b.Dy() {
			t.Fatalf("orientation %d expected landscape, got %dx%d", orientation, b.Dx(), b.Dy())
		}
	}
}

func BenchmarkDecodeImageForDisplayRotated(b *testing.B) {
	src := testPatternImage(4800, 3200)
	baseJPEG := encodeJPEGForTest(&testing.T{}, src)
	// Attach EXIF orientation 6 (90 deg CW).
	tiff := tiffHeader(binary.LittleEndian)
	body := make([]byte, 2+12+4)
	binary.LittleEndian.PutUint16(body[0:2], 1)
	binary.LittleEndian.PutUint16(body[2:4], 0x0112)
	binary.LittleEndian.PutUint16(body[4:6], 3)
	binary.LittleEndian.PutUint32(body[6:10], 1)
	binary.LittleEndian.PutUint16(body[10:12], 6)
	payload := exifAPP1Payload(append(tiff, body...))
	n := len(payload) + 2
	data := make([]byte, 0, len(baseJPEG)+n+2)
	data = append(data, baseJPEG[:2]...)
	data = append(data, 0xFF, 0xE1, byte(n>>8), byte(n))
	data = append(data, payload...)
	data = append(data, baseJPEG[2:]...)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := DecodeImageForDisplay(data, 2048)
		if err != nil {
			b.Fatal(err)
		}
		if res.Width != 3200 || res.Height != 4800 {
			b.Fatalf("unexpected orig dims %dx%d", res.Width, res.Height)
		}
	}
}
