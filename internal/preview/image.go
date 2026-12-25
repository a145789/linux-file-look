package preview

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// ImageMaxBytes 是允许交给图片解码器的最多字节数（64 MiB）。
	ImageMaxBytes = 64 << 20
	// ImageMaxSide 是图片单边允许的最大像素数。
	ImageMaxSide = 16384
	// ImageMaxPixels 是图片允许的最大总像素数（约 1 亿）。
	ImageMaxPixels = 100_000_000
	// ImageDisplayMaxSide 是交给显示位图的单边最大像素数。更大的图片
	// 仍可按上面的上限完整解码，只为显示等比缩小；原始尺寸另行保留。
	ImageDisplayMaxSide = 4096
)

var (
	// ErrImageTooLarge 表示输入图片字节数超过 ImageMaxBytes。
	ErrImageTooLarge = errors.New("preview: image exceeds 64 MiB limit")
	// ErrImageDimensions 表示声明或实际解码尺寸非正、单边或总像素超限。
	ErrImageDimensions = errors.New("preview: image dimensions exceed limits")
	// ErrUnsupportedFormat 表示数据不属于受支持的图片格式。
	ErrUnsupportedFormat = errors.New("preview: unsupported image format")
	// ErrInvalidImage 表示图片数据损坏、无法解码或解码结果无效。
	ErrInvalidImage = errors.New("preview: invalid or corrupted image")
)

// ImageResult 是受限解码后的首帧图片及其实际尺寸。
type ImageResult struct {
	Image  image.Image
	Format string
	Width  int
	Height int
}

func isSupportedImageFormat(format string) bool {
	switch format {
	case "jpeg", "png", "gif", "webp", "bmp":
		return true
	default:
		return false
	}
}

func checkImageSize(byteLen int) error {
	if byteLen > ImageMaxBytes {
		return fmt.Errorf("%w: %d bytes (max %d)", ErrImageTooLarge, byteLen, ImageMaxBytes)
	}
	return nil
}

// validateImageDimensions 同时用于 DecodeConfig 的声明尺寸和完整解码后的
// 实际 bounds。非正尺寸视为损坏数据；超过资源上限则归为尺寸超限。
func validateImageDimensions(width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("%w: non-positive dimensions %dx%d", ErrInvalidImage, width, height)
	}
	if width > ImageMaxSide || height > ImageMaxSide {
		return fmt.Errorf(
			"%w: %dx%d exceeds max side %d",
			ErrImageDimensions, width, height, ImageMaxSide,
		)
	}
	if pixels := int64(width) * int64(height); pixels > ImageMaxPixels {
		return fmt.Errorf(
			"%w: %dx%d = %d pixels exceeds %d",
			ErrImageDimensions, width, height, pixels, ImageMaxPixels,
		)
	}
	return nil
}

func decodeImageChecked(data []byte) (img image.Image, format string, width, height, orientation int, err error) {
	if err := checkImageSize(len(data)); err != nil {
		return nil, "", 0, 0, 1, err
	}

	cfg, cfgFormat, err := decodeConfigSafely(data)
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return nil, "", 0, 0, 1, fmt.Errorf("%w: %w", ErrUnsupportedFormat, err)
		}
		return nil, "", 0, 0, 1, fmt.Errorf("%w: DecodeConfig: %w", ErrInvalidImage, err)
	}
	if !isSupportedImageFormat(cfgFormat) {
		return nil, "", 0, 0, 1, fmt.Errorf("%w: %q", ErrUnsupportedFormat, cfgFormat)
	}
	if err := validateImageDimensions(cfg.Width, cfg.Height); err != nil {
		return nil, "", 0, 0, 1, err
	}

	img, decodedFormat, err := decodeSafely(data)
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return nil, "", 0, 0, 1, fmt.Errorf("%w: %w", ErrUnsupportedFormat, err)
		}
		return nil, "", 0, 0, 1, fmt.Errorf("%w: Decode: %w", ErrInvalidImage, err)
	}
	if !isSupportedImageFormat(decodedFormat) {
		return nil, "", 0, 0, 1, fmt.Errorf("%w: decoded format %q", ErrUnsupportedFormat, decodedFormat)
	}
	if decodedFormat != cfgFormat {
		return nil, "", 0, 0, 1, fmt.Errorf(
			"%w: format changed from %q to %q during decode",
			ErrInvalidImage, cfgFormat, decodedFormat,
		)
	}
	if img == nil {
		return nil, "", 0, 0, 1, fmt.Errorf("%w: decoder returned a nil image", ErrInvalidImage)
	}

	bounds := img.Bounds()
	width, height = bounds.Dx(), bounds.Dy()
	if err := validateImageDimensions(width, height); err != nil {
		return nil, "", 0, 0, 1, err
	}
	orientation = 1
	if decodedFormat == "jpeg" {
		if o := jpegEXIFOrientation(data); o > 1 {
			orientation = o
		}
	}
	return img, decodedFormat, width, height, orientation, nil
}

// DecodeImage 先检查数据大小并用 DecodeConfig 验证格式与声明尺寸，通过后才
// 完整解码首帧，再核对实际 bounds。支持 JPEG、PNG、GIF（仅首帧）、WebP、BMP。
// JPEG 的 APP1 EXIF Orientation（1..8）会在解码后应用对应的旋转/翻转，
// 返回的 Image 与 Width/Height 都是校正后的方向；缺失、损坏或越界的 EXIF
// 元数据被安全忽略，不影响图片本身。GIF 仍只取首帧。
//
// 超过 64 MiB 返回 ErrImageTooLarge；单边超过 16384 或总像素超过 1 亿返回
// ErrImageDimensions；不支持的格式返回 ErrUnsupportedFormat；损坏或解码失败
// 返回 ErrInvalidImage。错误会保留底层原因，可用 errors.Is 匹配哨兵。
func DecodeImage(data []byte) (*ImageResult, error) {
	img, decodedFormat, width, height, orientation, err := decodeImageChecked(data)
	if err != nil {
		return nil, err
	}
	if orientation > 1 {
		img = orientImage(img, orientation)
		bounds := img.Bounds()
		width, height = bounds.Dx(), bounds.Dy()
	}
	return &ImageResult{
		Image:  img,
		Format: decodedFormat,
		Width:  width,
		Height: height,
	}, nil
}

// DecodeImageForDisplay 执行与 DecodeImage 相同的大小、格式、声明尺寸、实际
// 尺寸和 EXIF 校验，但当任一边超过 maxSide（且 maxSide > 0）时先等比缩放到
// maxSide 以内再应用 EXIF 方向校正，从而避免为超大旋转 JPEG 分配全尺寸 RGBA
// 中间缓冲。返回的 Width/Height 仍是方向校正后的原始尺寸。
func DecodeImageForDisplay(data []byte, maxSide int) (*ImageResult, error) {
	img, decodedFormat, width, height, orientation, err := decodeImageChecked(data)
	if err != nil {
		return nil, err
	}
	origW, origH := width, height
	if orientation >= 5 {
		origW, origH = height, width
	}
	var display image.Image
	if maxSide > 0 && (width > maxSide || height > maxSide) {
		display = DownscaleImage(img, maxSide)
		img = nil
		if orientation > 1 {
			display = orientImage(display, orientation)
		}
	} else {
		display = img
		img = nil
		if orientation > 1 {
			display = orientImage(display, orientation)
		}
	}
	return &ImageResult{
		Image:  display,
		Format: decodedFormat,
		Width:  origW,
		Height: origH,
	}, nil
}

// DownscaleImage 返回用于显示的图片：当任一边超过 maxSide 时，按原宽高比
// 用 ApproxBiLinear 缩小到单边不超过 maxSide 的紧致、零原点、预乘 RGBA；
// 否则原样返回，不放大也不复制。maxSide<=0 或 nil 图片原样返回。
// 它只影响显示位图，不改变 DecodeImage 的尺寸上限、格式或首帧语义。
func DownscaleImage(img image.Image, maxSide int) image.Image {
	if img == nil || maxSide <= 0 {
		return img
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 || (width <= maxSide && height <= maxSide) {
		return img
	}
	targetWidth, targetHeight := maxSide, maxSide
	if width > height {
		targetHeight = max(1, int(int64(height)*int64(maxSide)/int64(width)))
	} else {
		targetWidth = max(1, int(int64(width)*int64(maxSide)/int64(height)))
	}
	dst := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, bounds, xdraw.Src, nil)
	return dst
}

var exifHeaderBytes = []byte("Exif\x00\x00")

// jpegEXIFOrientation 解析 JPEG 的 APP1 Exif 段，返回 IFD0 中 Orientation
// 标签（0x0112）的值 1..8。缺少 EXIF、不是 JPEG、或段/TIFF 结构畸形、越界、
// 类型与数量不符时一律返回 1（正常方向），不把元数据损坏当作图片损坏。
func jpegEXIFOrientation(data []byte) int {
	const (
		markerSOI  = 0xD8
		markerEOI  = 0xD9
		markerSOS  = 0xDA
		markerAPP1 = 0xE1
	)
	if len(data) < 4 || data[0] != 0xFF || data[1] != markerSOI {
		return 1
	}
	for i := 2; i < len(data); {
		if data[i] != 0xFF {
			return 1
		}
		// Any number of 0xFF fill bytes may precede a marker.
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			return 1
		}
		marker := data[i]
		i++
		if marker == 0x00 || marker == markerSOI || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			// Stuffed zero, SOI, TEM and RSTn are standalone markers without a length.
			continue
		}
		if marker == markerEOI || marker == markerSOS {
			// Entropy-coded scan data starts here; EXIF must precede it.
			return 1
		}
		if i+2 > len(data) {
			return 1
		}
		segmentLen := int(binary.BigEndian.Uint16(data[i:]))
		if segmentLen < 2 || i+segmentLen > len(data) {
			return 1
		}
		payload := data[i+2 : i+segmentLen]
		if marker == markerAPP1 && bytes.HasPrefix(payload, exifHeaderBytes) {
			if orientation := tiffOrientation(payload[len(exifHeaderBytes):]); orientation >= 1 && orientation <= 8 {
				return orientation
			}
		}
		i += segmentLen
	}
	return 1
}

// tiffOrientation 在 EXIF TIFF 数据的第一个 IFD 中查找 Orientation 标签。
// 所有偏移都相对 TIFF 头起算并做边界检查；畸形、越界或取值不在 1..8 时
// 返回 0（忽略该 EXIF）。
func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch {
	case tiff[0] == 'I' && tiff[1] == 'I':
		order = binary.LittleEndian
	case tiff[0] == 'M' && tiff[1] == 'M':
		order = binary.BigEndian
	default:
		return 0
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 0
	}
	total := uint64(len(tiff))
	ifdOffset := uint64(order.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > total {
		return 0
	}
	entryCount := uint64(order.Uint16(tiff[ifdOffset:]))
	if entryCount > (total-ifdOffset-2)/12 {
		return 0
	}
	for n := uint64(0); n < entryCount; n++ {
		entry := ifdOffset + 2 + n*12
		if order.Uint16(tiff[entry:]) != 0x0112 {
			continue
		}
		if order.Uint16(tiff[entry+2:]) != 3 || order.Uint32(tiff[entry+4:]) != 1 {
			return 0
		}
		if value := int(order.Uint16(tiff[entry+8:])); value >= 1 && value <= 8 {
			return value
		}
		return 0
	}
	return 0
}

// orientRowStartStep returns the source coordinate at destination pixel (0, y)
// and the per-pixel source step for destination row y under EXIF orientation.
func orientRowStartStep(w, h, orientation, y int) (sx, sy, dsx, dsy int) {
	switch orientation {
	case 2: // 水平翻转
		return w - 1, y, -1, 0
	case 3: // 旋转 180°
		return w - 1, h - 1 - y, -1, 0
	case 4: // 垂直翻转
		return 0, h - 1 - y, 1, 0
	case 5: // 主对角线转置
		return y, 0, 0, 1
	case 6: // 顺时针旋转 90°
		return y, h - 1, 0, -1
	case 7: // 副对角线转置（transverse）
		return w - 1 - y, h - 1, 0, -1
	case 8: // 逆时针旋转 90°
		return w - 1 - y, 0, 0, 1
	default:
		return 0, y, 1, 0
	}
}

// orientImage 按 EXIF Orientation（2..8）旋转/翻转已解码的图片，返回零原点、
// 紧致尺寸的预乘 RGBA 图片。方向 5..8 交换宽高。它只改变像素布局，不改变
// 解码资源上限、格式或首帧语义。
func orientImage(src image.Image, orientation int) *image.RGBA {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dstW, dstH := w, h
	if orientation >= 5 {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	minX, minY := bounds.Min.X, bounds.Min.Y

	// Hoist both the source type switch and orientation geometry outside the
	// inner pixel loop to avoid per-pixel interface checks, redundant chroma
	// offset switches, and color.Color boxing.
	switch s := src.(type) {
	case *image.RGBA:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				si := s.PixOffset(rx, ry)
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = s.Pix[si], s.Pix[si+1], s.Pix[si+2], s.Pix[si+3]
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	case *image.NRGBA:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				si := s.PixOffset(rx, ry)
				a := uint32(s.Pix[si+3])
				dstRow[di] = uint8((uint32(s.Pix[si]) * a) / 255)
				dstRow[di+1] = uint8((uint32(s.Pix[si+1]) * a) / 255)
				dstRow[di+2] = uint8((uint32(s.Pix[si+2]) * a) / 255)
				dstRow[di+3] = uint8(a)
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	case *image.YCbCr:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				ci := s.COffset(rx, ry)
				r, g, b := color.YCbCrToRGB(s.Y[s.YOffset(rx, ry)], s.Cb[ci], s.Cr[ci])
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = r, g, b, 0xFF
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	case *image.Gray:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				v := s.Pix[s.PixOffset(rx, ry)]
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = v, v, v, 0xFF
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	case *image.CMYK:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				si := s.PixOffset(rx, ry)
				r, g, b := color.CMYKToRGB(s.Pix[si], s.Pix[si+1], s.Pix[si+2], s.Pix[si+3])
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = r, g, b, 0xFF
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	default:
		for y := 0; y < dstH; y++ {
			sx, sy, dsx, dsy := orientRowStartStep(w, h, orientation, y)
			rx, ry := minX+sx, minY+sy
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			di := 0
			for x := 0; x < dstW; x++ {
				r16, g16, b16, a16 := src.At(rx, ry).RGBA()
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = uint8(r16>>8), uint8(g16>>8), uint8(b16>>8), uint8(a16>>8)
				rx += dsx
				ry += dsy
				di += 4
			}
		}
	}
	return dst
}

// decodeConfigSafely 隔离畸形样本可能触发的解码器 panic；配置解析阶段只读取
// 头部元数据，必须在完整解码前完成上限检查。
func decodeConfigSafely(data []byte) (cfg image.Config, format string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			cfg = image.Config{}
			format = ""
			err = fmt.Errorf("image config decoder panic: %v", recovered)
		}
	}()
	return image.DecodeConfig(bytes.NewReader(data))
}

func decodeSafely(data []byte) (img image.Image, format string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			img = nil
			format = ""
			err = fmt.Errorf("image decoder panic: %v", recovered)
		}
	}()
	return image.Decode(bytes.NewReader(data))
}

// ImageFriendlyError 把图片解码错误转换为面向界面的中文说明。
func ImageFriendlyError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrImageTooLarge):
		return "图片过大（超过 64 MiB），无法预览"
	case errors.Is(err, ErrImageDimensions):
		return "图片尺寸超限（单边最多 16384 像素，总像素不超过 1 亿），无法预览"
	case errors.Is(err, ErrUnsupportedFormat):
		return "图片格式不支持（仅支持 JPEG、PNG、GIF、WebP 和 BMP），无法预览"
	case errors.Is(err, ErrInvalidImage):
		return "图片已损坏或无法解码"
	default:
		return "图片无法预览：" + err.Error()
	}
}
