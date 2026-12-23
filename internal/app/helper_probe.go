package app

import (
	"bytes"
	"context"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

// previewTextViaHelper runs the remote binary sniff plus bounded text prefix
// read. fallback=true requests the existing pure-SFTP preflight. A non-nil
// fatal error is carried to the UI thread after the SFTP fallback completes.
func previewTextViaHelper(ctx context.Context, sess thumbhelper.Session, entry remote.Entry, epoch uint64) (*previewTaskResult, bool, error, error) {
	provider, ok := sess.(thumbhelper.ProbeReader)
	if !ok {
		return nil, true, nil, nil
	}
	if entry.Size < 0 {
		return nil, true, nil, nil
	}
	out, callErr := provider.ProbeRead(ctx, thumbhelper.ProbeReadRequest{
		Path:             entry.Path,
		Size:             uint64(entry.Size),
		ModTimeSecs:      entry.ModTime.Unix(),
		AllowCompression: true,
	})
	if callErr != nil {
		if ctx.Err() != nil {
			return nil, false, nil, ctx.Err()
		}
		if thumbhelper.IsFatal(callErr) {
			return nil, true, callErr, nil
		}
		return nil, true, nil, nil
	}
	if out.Status != thumbhelper.StatusOK {
		// Per-request helper failures (including stale listing metadata) use
		// the existing SFTP preflight and its retry semantics.
		return nil, true, nil, nil
	}
	if out.Binary {
		if len(out.Raw) != 0 {
			return nil, true, &thumbhelper.FatalError{Err: previewProtocolError("binary probe carried body bytes")}, nil
		}
		return &previewTaskResult{
			text: preview.TextResult{Binary: true, BytesRead: out.BytesRead},
		}, false, nil, nil
	}
	if out.BytesRead < 0 || int64(len(out.Raw)) != out.BytesRead || out.BytesRead > preview.TextLimit {
		return nil, true, &thumbhelper.FatalError{Err: previewProtocolError("probe body length outside contract")}, nil
	}
	if out.Truncated && (out.FileSize <= preview.TextLimit || out.BytesRead != preview.TextLimit) {
		return nil, true, &thumbhelper.FatalError{Err: previewProtocolError("probe truncation flags inconsistent")}, nil
	}
	if out.FileSize == 0 || out.BytesRead == 0 {
		return &previewTaskResult{text: preview.TextResult{Empty: true}}, false, nil, nil
	}
	raw := out.Raw
	if !utf8.Valid(raw) {
		raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	}
	result := &previewTaskResult{text: preview.TextResult{
		Text:      string(raw),
		Truncated: out.Truncated,
		BytesRead: out.BytesRead,
	}}
	if preview.IsMarkdown(entry.Name) {
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		parsed := richtext.ParseMarkdown(result.text.Text)
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		result.markdown = &parsed
	}
	return result, false, nil, nil
}

type previewProtocolError string

func (e previewProtocolError) Error() string { return string(e) }
