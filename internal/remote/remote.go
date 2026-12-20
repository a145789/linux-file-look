// Package remote defines the read-only remote filesystem boundary used by
// Linux File Look. It intentionally has no UI or framework dependencies.
package remote

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"time"
)

// Entry describes one remote directory entry or a stat result. Path is always
// a cleaned, absolute POSIX path; Name is the final path component.
type Entry struct {
	Path      string
	Name      string
	IsDir     bool
	IsSymlink bool
	Size      int64
	ModTime   time.Time
	Mode      fs.FileMode
	Type      string // "dir", "file", "symlink" or "other"
}

// Reader is a read-only, random-access handle to a remote file. The zero
// offset is the first byte of the file.
type Reader interface {
	io.ReaderAt
	io.Closer
}

// FS is the minimal remote filesystem surface the application is allowed to
// use. Implementations must be read-only.
type FS interface {
	RealPath(ctx context.Context, p string) (string, error)
	List(ctx context.Context, dir string) ([]Entry, error)
	Stat(ctx context.Context, p string) (Entry, error)  // follows symlinks
	Open(ctx context.Context, p string) (Reader, error) // read-only
}

// ErrorKind is the small, stable set of error categories exposed to callers.
type ErrorKind string

const (
	KindOther           ErrorKind = "other"
	KindAuth            ErrorKind = "auth"
	KindKeyPassphrase   ErrorKind = "key_passphrase"
	KindHostKeyMismatch ErrorKind = "host_key_mismatch"
	KindHostKeyUnknown  ErrorKind = "host_key_unknown"
	KindTimeout         ErrorKind = "timeout"
	KindRefused         ErrorKind = "refused"
	KindDisconnected    ErrorKind = "disconnected"
	KindNotExist        ErrorKind = "not_exist"
	KindPermission      ErrorKind = "permission"
	KindCanceled        ErrorKind = "canceled"
)

// Error carries a classified error together with the operation and the
// underlying cause. Its text never contains credentials.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	parts := make([]string, 0, 3)
	if e.Kind != "" {
		parts = append(parts, string(e.Kind))
	}
	if e.Op != "" {
		parts = append(parts, e.Op)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	if len(parts) == 0 {
		return "remote error"
	}
	return strings.Join(parts, ": ")
}

// Unwrap exposes the underlying cause for errors.Is/errors.As.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Wrap classifies err with kind and op. It returns nil when err is nil.
func Wrap(kind ErrorKind, op string, err error) error {
	if err == nil {
		return nil
	}
	if kind == "" {
		kind = KindOther
	}
	return &Error{Kind: kind, Op: op, Err: err}
}

// KindOf reports the classification of err. A raw context.Canceled maps to
// KindCanceled, a raw context.DeadlineExceeded to KindTimeout, and everything
// unclassified to KindOther.
func KindOf(err error) ErrorKind {
	if err == nil {
		return KindOther
	}
	var classified *Error
	if errors.As(err, &classified) && classified != nil {
		if classified.Kind == "" {
			return KindOther
		}
		return classified.Kind
	}
	switch {
	case errors.Is(err, context.Canceled):
		return KindCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return KindTimeout
	default:
		return KindOther
	}
}

// IsDisconnect reports whether err belongs to the disconnected category.
func IsDisconnect(err error) bool {
	return KindOf(err) == KindDisconnected
}

// IsCanceled reports whether err belongs to the canceled category.
func IsCanceled(err error) bool {
	return KindOf(err) == KindCanceled
}

// Friendly renders a short Chinese, user-facing message for err. Only the
// "other" category includes a shortened underlying explanation. Callers must
// still keep credentials out of the errors they wrap.
func Friendly(err error) string {
	if err == nil {
		return ""
	}
	switch KindOf(err) {
	case KindAuth:
		return "认证失败"
	case KindKeyPassphrase:
		return "私钥或口令错误"
	case KindHostKeyMismatch:
		return "主机密钥不一致，已拒绝"
	case KindHostKeyUnknown:
		return "未信任主机"
	case KindTimeout:
		return "连接超时"
	case KindRefused:
		return "拒绝连接"
	case KindDisconnected:
		return "连接已断开"
	case KindNotExist:
		return "路径不存在"
	case KindPermission:
		return "权限不足"
	case KindCanceled:
		return "操作已取消"
	default:
		detail := briefCause(err)
		if detail == "" {
			return "其他错误"
		}
		return "其他错误：" + detail
	}
}

// briefCause returns a single-line, length-limited description of the deepest
// underlying error, collapsing whitespace and truncating long details.
func briefCause(err error) string {
	cause := err
	for cause != nil {
		var classified *Error
		if !errors.As(cause, &classified) || classified == nil {
			break
		}
		if classified.Err == nil {
			return ""
		}
		cause = classified.Err
	}
	if cause == nil {
		return ""
	}
	text := strings.Join(strings.Fields(cause.Error()), " ")
	const maxRunes = 160
	runes := []rune(text)
	if len(runes) > maxRunes {
		text = string(runes[:maxRunes]) + "…"
	}
	return text
}

// Compile-time sanity checks for the public contracts.
var _ error = (*Error)(nil)
