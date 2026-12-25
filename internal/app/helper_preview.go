package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

func helperHasCapability(sess thumbhelper.Session, want uint32) bool {
	if sess == nil {
		return false
	}
	capable, ok := sess.(thumbhelper.CapabilitySession)
	return ok && capable.Capabilities()&want != 0
}

// imagePreviewHelper snapshots the active helper session for an image viewer.
// It must be called on the UI thread; the returned session is then safe to
// pass to a background preview task.
func (a *App) imagePreviewHelper() (thumbhelper.Session, uint64, bool) {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return nil, 0, false
	}
	sess := a.thumbSession
	if !helperHasCapability(sess, thumbhelper.CapImagePreview) {
		return nil, 0, false
	}
	if _, ok := sess.(thumbhelper.ImagePreviewer); !ok {
		return nil, 0, false
	}
	return sess, a.thumbEpoch, true
}

func (a *App) textProbeHelper() (thumbhelper.Session, uint64, bool) {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return nil, 0, false
	}
	sess := a.thumbSession
	if !helperHasCapability(sess, thumbhelper.CapProbeRead) {
		return nil, 0, false
	}
	if _, ok := sess.(thumbhelper.ProbeReader); !ok {
		return nil, 0, false
	}
	return sess, a.thumbEpoch, true
}

// previewTaskHelper snapshots the helper suitable for kind on the UI thread.
func (a *App) previewTaskHelper(kind preview.Kind) (thumbhelper.Session, uint64) {
	switch kind {
	case preview.KindImage:
		sess, epoch, _ := a.imagePreviewHelper()
		return sess, epoch
	case preview.KindText:
		sess, epoch, _ := a.textProbeHelper()
		return sess, epoch
	default:
		return nil, 0
	}
}

// previewImageViaHelper requests a remote downscale. fallback=true means the
// existing pure-SFTP preview path should be used. A non-nil fatal error must
// still be reported on the UI thread to retire only the companion helper.
func previewImageViaHelper(ctx context.Context, sess thumbhelper.Session, entry remote.Entry, epoch uint64) (res *previewTaskResult, fallback bool, fatal error, err error) {
	provider, ok := sess.(thumbhelper.ImagePreviewer)
	if !ok {
		return nil, true, nil, nil
	}
	if entry.Size < 0 || entry.Size > preview.ImageMaxBytes {
		return nil, false, nil, preview.ErrImageTooLarge
	}
	req := thumbhelper.ImagePreviewRequest{
		Path:        entry.Path,
		Size:        uint64(entry.Size),
		ModTimeSecs: entry.ModTime.Unix(),
		MaxSide:     preview.ImageDisplayMaxSide,
	}
	out, callErr := provider.ImagePreview(ctx, req)
	if callErr != nil {
		if ctx.Err() != nil {
			return nil, false, nil, ctx.Err()
		}
		if thumbhelper.IsFatal(callErr) {
			return nil, true, callErr, nil
		}
		// Non-fatal transport/helper failures degrade to the existing path.
		return nil, true, nil, nil
	}
	if out.Status != thumbhelper.StatusOK {
		switch out.Status {
		case thumbhelper.StatusTooLarge:
			return nil, false, nil, preview.ErrImageTooLarge
		case thumbhelper.StatusTooManyPixels:
			return nil, false, nil, preview.ErrImageDimensions
		case thumbhelper.StatusUnsupported:
			return nil, false, nil, preview.ErrUnsupportedFormat
		case thumbhelper.StatusCorrupt:
			return nil, false, nil, preview.ErrInvalidImage
		case thumbhelper.StatusSourceChanged:
			return nil, false, nil, remote.Wrap(remote.KindOther, "preview", errors.New("源文件已变化，请重试"))
		case thumbhelper.StatusIOError, thumbhelper.StatusTimeout, thumbhelper.StatusBusy,
			thumbhelper.StatusCanceled, thumbhelper.StatusNotFound, thumbhelper.StatusNotRegular,
			thumbhelper.StatusInvalidRequest:
			return nil, true, nil, nil
		default:
			return nil, true, nil, nil
		}
	}
	bmp, decodeErr := decodeHelperPreview(out)
	out.Data = nil
	if decodeErr != nil {
		// A digest-valid but undecodable or out-of-contract output means the
		// helper implementation is faulty. Retire it and use pure SFTP.
		return nil, true, &thumbhelper.FatalError{Err: fmt.Errorf("helper preview output invalid: %w", decodeErr)}, nil
	}
	return &previewTaskResult{
		bitmap:      bmp,
		imageWidth:  out.OrigWidth,
		imageHeight: out.OrigHeight,
		helperEpoch: epoch,
	}, false, nil, nil
}

func decodeHelperPreview(res thumbhelper.ImagePreviewResult) (bmp *ui.Bitmap, err error) {
	defer func() {
		if r := recover(); r != nil {
			bmp, err = nil, fmt.Errorf("helper preview decode panic: %v", r)
		}
	}()
	if res.Format != thumbhelper.FormatJPEG && res.Format != thumbhelper.FormatPNG {
		return nil, fmt.Errorf("unknown format %d", res.Format)
	}
	if len(res.Data) == 0 || len(res.Data) > thumbhelper.MaxImagePreviewBytes {
		return nil, errors.New("preview bytes outside limit")
	}
	if res.Width <= 0 || res.Height <= 0 || res.Width > thumbhelper.MaxImagePreviewSide ||
		res.Height > thumbhelper.MaxImagePreviewSide {
		return nil, errors.New("preview output dimensions outside limit")
	}
	if res.OrigWidth <= 0 || res.OrigHeight <= 0 || res.OrigWidth > thumbhelper.MaxImageSourceSide ||
		res.OrigHeight > thumbhelper.MaxImageSourceSide {
		return nil, errors.New("preview original dimensions outside limit")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(res.Data))
	if err != nil {
		return nil, err
	}
	wantFormat := "jpeg"
	if res.Format == thumbhelper.FormatPNG {
		wantFormat = "png"
	}
	if format != wantFormat || cfg.Width != res.Width || cfg.Height != res.Height {
		return nil, errors.New("preview header does not match declared dimensions/format")
	}
	img, decodedFormat, err := image.Decode(bytes.NewReader(res.Data))
	res.Data = nil
	if err != nil {
		return nil, err
	}
	if img == nil || decodedFormat != wantFormat {
		return nil, errors.New("preview decoder returned unexpected image")
	}
	bounds := img.Bounds()
	if bounds.Dx() != res.Width || bounds.Dy() != res.Height {
		return nil, errors.New("preview decoded bounds mismatch")
	}
	return ui.NewBitmap(img), nil
}
