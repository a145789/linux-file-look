package preview

import (
	"bytes"
	"errors"
	"fmt"
	"image"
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

// DecodeImage 先检查数据大小并用 DecodeConfig 验证格式与声明尺寸，通过后才
// 完整解码首帧，再核对实际 bounds。支持 JPEG、PNG、GIF（仅首帧）、WebP、BMP。
//
// 超过 64 MiB 返回 ErrImageTooLarge；单边超过 16384 或总像素超过 1 亿返回
// ErrImageDimensions；不支持的格式返回 ErrUnsupportedFormat；损坏或解码失败
// 返回 ErrInvalidImage。错误会保留底层原因，可用 errors.Is 匹配哨兵。
func DecodeImage(data []byte) (*ImageResult, error) {
	if err := checkImageSize(len(data)); err != nil {
		return nil, err
	}

	cfg, format, err := decodeConfigSafely(data)
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedFormat, err)
		}
		return nil, fmt.Errorf("%w: DecodeConfig: %w", ErrInvalidImage, err)
	}
	if !isSupportedImageFormat(format) {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedFormat, format)
	}
	if err := validateImageDimensions(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}

	img, decodedFormat, err := decodeSafely(data)
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedFormat, err)
		}
		return nil, fmt.Errorf("%w: Decode: %w", ErrInvalidImage, err)
	}
	if !isSupportedImageFormat(decodedFormat) {
		return nil, fmt.Errorf("%w: decoded format %q", ErrUnsupportedFormat, decodedFormat)
	}
	if decodedFormat != format {
		return nil, fmt.Errorf(
			"%w: format changed from %q to %q during decode",
			ErrInvalidImage, format, decodedFormat,
		)
	}
	if img == nil {
		return nil, fmt.Errorf("%w: decoder returned a nil image", ErrInvalidImage)
	}

	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if err := validateImageDimensions(width, height); err != nil {
		return nil, err
	}
	return &ImageResult{
		Image:  img,
		Format: decodedFormat,
		Width:  width,
		Height: height,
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
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)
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
