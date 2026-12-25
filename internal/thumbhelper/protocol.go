// Package thumbhelper implements the optional Linux thumbnail helper's
// transport, deployment and versioned stdio protocol. It is deliberately
// separate from the read-only SFTP browsing client: the helper uses its own
// pinned companion SSH connection and only ever returns small thumbnails.
package thumbhelper

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// ProtocolVersion is the stdio protocol version implemented here and by
	// the embedded helper.
	ProtocolVersion uint8 = 1
	// HeaderSize is the fixed frame header length.
	HeaderSize = 20
	// MaxFrameSize is the hard cap for one complete frame.
	MaxFrameSize = 65536
	// MaxPayloadSize is the largest payload that fits in a frame.
	MaxPayloadSize = MaxFrameSize - HeaderSize
	// MinMaxSide and MaxMaxSide bound the automatic thumbnail bounding box.
	MinMaxSide = 96
	MaxMaxSide = 384
	// MaxThumbnailBytes is the hard cap for one encoded thumbnail.
	MaxThumbnailBytes = 512 * 1024
	// MaxImagePreviewBytes bounds one encoded downscaled preview image.
	MaxImagePreviewBytes = 64 << 20
	// MaxImagePreviewSide is the largest requested output edge.
	MaxImagePreviewSide = 4096
	// MaxImageSourceSide is the largest accepted source edge.
	MaxImageSourceSide = 16384
	// MaxCredit is the maximum unconsumed result payload the helper may hold.
	MaxCredit = 2 * 1024 * 1024
	// InitialCredit is the first window granted after the handshake.
	InitialCredit = 512 * 1024
)

// FrameType identifies a protocol frame.
type FrameType uint8

const (
	FrameHello            FrameType = 1
	FrameHelloAck         FrameType = 2
	FrameCredit           FrameType = 3
	FrameThumbReq         FrameType = 4
	FrameThumbData        FrameType = 5
	FrameCancel           FrameType = 6
	FrameCacheQuery       FrameType = 7
	FrameCacheStats       FrameType = 8
	FrameCacheClear       FrameType = 9
	FrameCacheCleared     FrameType = 10
	FramePing             FrameType = 11
	FramePong             FrameType = 12
	FrameShutdown         FrameType = 13
	FrameError            FrameType = 14
	FrameImagePreviewReq  FrameType = 15
	FrameImagePreviewData FrameType = 16
	FrameProbeReq         FrameType = 17
	FrameProbeData        FrameType = 18
	FrameStreamReq        FrameType = 19
	FrameStreamCredit     FrameType = 20
	FrameStreamData       FrameType = 21
	FrameListDirReq       FrameType = 22
	FrameListDirData      FrameType = 23
	FrameVideoProbeReq    FrameType = 24
	FrameVideoProbeData   FrameType = 25
)

func (t FrameType) String() string {
	switch t {
	case FrameHello:
		return "hello"
	case FrameHelloAck:
		return "hello_ack"
	case FrameCredit:
		return "credit"
	case FrameThumbReq:
		return "thumb_request"
	case FrameThumbData:
		return "thumb_data"
	case FrameCancel:
		return "cancel"
	case FrameCacheQuery:
		return "cache_query"
	case FrameCacheStats:
		return "cache_stats"
	case FrameCacheClear:
		return "cache_clear"
	case FrameCacheCleared:
		return "cache_cleared"
	case FramePing:
		return "ping"
	case FramePong:
		return "pong"
	case FrameShutdown:
		return "shutdown"
	case FrameError:
		return "error"
	case FrameImagePreviewReq:
		return "image_preview_request"
	case FrameImagePreviewData:
		return "image_preview_data"
	case FrameProbeReq:
		return "probe_read_request"
	case FrameProbeData:
		return "probe_read_data"
	case FrameStreamReq:
		return "stream_read_request"
	case FrameStreamCredit:
		return "stream_credit"
	case FrameStreamData:
		return "stream_data"
	case FrameListDirReq:
		return "list_dir_request"
	case FrameListDirData:
		return "list_dir_data"
	case FrameVideoProbeReq:
		return "video_probe_request"
	case FrameVideoProbeData:
		return "video_probe_data"
	default:
		return fmt.Sprintf("type(%d)", uint8(t))
	}
}

// Frame is one decoded protocol frame.
type Frame struct {
	Type      FrameType
	Flags     uint16
	RequestID uint32
	Seq       uint32
	Payload   []byte
}

var frameMagic = [4]byte{'L', 'F', 'L', 'H'}

// ProtocolError marks a malformed frame or invalid protocol state. The
// companion session is closed when one is observed.
type ProtocolError struct {
	Reason string
}

func (e *ProtocolError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return "thumbhelper protocol: " + e.Reason
}

func protoErr(format string, args ...any) error {
	return &ProtocolError{Reason: fmt.Sprintf(format, args...)}
}

// ReadFrame reads one complete frame. A clean EOF before any header byte is
// returned as io.EOF; a partial header or payload is a ProtocolError.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return Frame{}, io.EOF
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return Frame{}, protoErr("truncated frame header")
		}
		return Frame{}, err
	}
	if !bytes.Equal(hdr[:4], frameMagic[:]) {
		return Frame{}, protoErr("bad frame magic")
	}
	if hdr[4] != ProtocolVersion {
		return Frame{}, protoErr("unsupported protocol version %d", hdr[4])
	}
	flags := binary.LittleEndian.Uint16(hdr[6:8])
	if flags != 0 {
		return Frame{}, protoErr("non-zero frame flags %#x", flags)
	}
	n := binary.LittleEndian.Uint32(hdr[16:20])
	if n > MaxPayloadSize {
		return Frame{}, protoErr("payload length %d exceeds %d", n, MaxPayloadSize)
	}
	f := Frame{
		Type:      FrameType(hdr[5]),
		Flags:     flags,
		RequestID: binary.LittleEndian.Uint32(hdr[8:12]),
		Seq:       binary.LittleEndian.Uint32(hdr[12:16]),
		Payload:   make([]byte, int(n)),
	}
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Frame{}, protoErr("truncated frame payload")
		}
		return Frame{}, err
	}
	return f, nil
}

// WriteFrame encodes and writes one complete frame. The caller must serialize
// concurrent writers (Client does so with a mutex).
func WriteFrame(w io.Writer, f Frame) error {
	var scratch []byte
	return writeFrameWithBuf(w, &scratch, f)
}

func writeFrameWithBuf(w io.Writer, scratch *[]byte, f Frame) error {
	if f.Flags != 0 {
		return protoErr("refusing to write non-zero flags")
	}
	if len(f.Payload) > MaxPayloadSize {
		return protoErr("refusing to write oversized payload %d", len(f.Payload))
	}
	total := HeaderSize + len(f.Payload)
	buf := *scratch
	if cap(buf) < total {
		buf = make([]byte, total)
		*scratch = buf
	} else {
		buf = buf[:total]
	}
	copy(buf[:4], frameMagic[:])
	buf[4] = ProtocolVersion
	buf[5] = byte(f.Type)
	binary.LittleEndian.PutUint16(buf[6:8], f.Flags)
	binary.LittleEndian.PutUint32(buf[8:12], f.RequestID)
	binary.LittleEndian.PutUint32(buf[12:16], f.Seq)
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(f.Payload)))
	copy(buf[HeaderSize:], f.Payload)
	for len(buf) > 0 {
		n, err := w.Write(buf)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		buf = buf[n:]
	}
	return nil
}

// Capability bits reported by HelloAck.
const (
	CapJPEG         uint32 = 1 << 0
	CapPNG          uint32 = 1 << 1
	CapCache        uint32 = 1 << 2
	CapCancel       uint32 = 1 << 3
	CapImagePreview uint32 = 1 << 4
	CapProbeRead    uint32 = 1 << 5
	CapStreamRead   uint32 = 1 << 6
	CapListDir      uint32 = 1 << 7
	CapVideoProbe   uint32 = 1 << 8

	RequiredCapabilities = CapJPEG | CapPNG | CapCache | CapCancel
)

const (
	ProbeSniffBytes          = 8 << 10
	ProbeMaxBytes            = 256 << 10
	ProbeRequestFlagCompress = 1 << 0

	ProbeResultBinary     = 1 << 0
	ProbeResultTruncated  = 1 << 1
	ProbeResultCompressed = 1 << 2

	ProbeCodecRaw uint8 = 0
	ProbeCodecLZ4 uint8 = 1

	StreamWindow      = 4 << 20
	MaxStreamCredit   = 8 << 20
	StreamRawChunk    = 60 << 10
	StreamMaxRawChunk = 256 << 10
	streamMaxFrameRaw = MaxPayloadSize - 56

	StreamRequestFlagAdaptive = 1 << 0
	StreamRequestFlagReadEOF  = 1 << 1
	StreamFlagEOF             = 1 << 0
	StreamFlagDigest          = 1 << 1

	ListDirFlagFinal       = 1 << 0
	DirKindFile            = 0
	DirKindDir             = 1
	DirKindSymlink         = 2
	DirKindOther           = 3
	ListDirMaxBatchEntries = 512

	VideoFlagRisk               = 1 << 0
	VideoFlagMoovSeparate       = 1 << 1
	VideoContainerMP4     uint8 = 1
	VideoContainerMOV     uint8 = 2
	VideoContainerMKV     uint8 = 3
	VideoContainerWebM    uint8 = 4
	VideoMoovMaxPrefetch        = 2 << 20
)

// Status is a per-request thumbnail result status.
type Status uint8

const (
	StatusOK             Status = 0
	StatusInvalidRequest Status = 1
	StatusNotFound       Status = 2
	StatusNotRegular     Status = 3
	StatusTooLarge       Status = 4
	StatusTooManyPixels  Status = 5
	StatusUnsupported    Status = 6
	StatusCorrupt        Status = 7
	StatusTimeout        Status = 8
	StatusSourceChanged  Status = 9
	StatusIOError        Status = 10
	StatusCanceled       Status = 11
	StatusBusy           Status = 12
)

func (s Status) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusInvalidRequest:
		return "invalid_request"
	case StatusNotFound:
		return "not_found"
	case StatusNotRegular:
		return "not_regular"
	case StatusTooLarge:
		return "too_large"
	case StatusTooManyPixels:
		return "too_many_pixels"
	case StatusUnsupported:
		return "unsupported"
	case StatusCorrupt:
		return "corrupt"
	case StatusTimeout:
		return "timeout"
	case StatusSourceChanged:
		return "source_changed"
	case StatusIOError:
		return "io_error"
	case StatusCanceled:
		return "canceled"
	case StatusBusy:
		return "busy"
	default:
		return fmt.Sprintf("status(%d)", uint8(s))
	}
}

// Thumbnail output formats.
const (
	FormatNone uint8 = 0
	FormatJPEG uint8 = 1
	FormatPNG  uint8 = 2
)

// HelloPayload is the client's handshake configuration.
type HelloPayload struct {
	Protocol        uint16
	MaxCredit       uint32
	CacheMaxBytes   uint64
	CacheTTLSecs    uint64
	SourceMaxBytes  uint64
	SourceMaxPixels uint64
	RequestTimeout  uint32
	MaxSide         uint16
	JPEGQuality     uint8
}

func EncodeHello(p HelloPayload) []byte {
	b := make([]byte, 47)
	binary.LittleEndian.PutUint16(b[0:2], p.Protocol)
	binary.LittleEndian.PutUint32(b[2:6], p.MaxCredit)
	binary.LittleEndian.PutUint64(b[6:14], p.CacheMaxBytes)
	binary.LittleEndian.PutUint64(b[14:22], p.CacheTTLSecs)
	binary.LittleEndian.PutUint64(b[22:30], p.SourceMaxBytes)
	binary.LittleEndian.PutUint64(b[30:38], p.SourceMaxPixels)
	binary.LittleEndian.PutUint32(b[38:42], p.RequestTimeout)
	binary.LittleEndian.PutUint16(b[42:44], p.MaxSide)
	b[44] = p.JPEGQuality
	return b
}

func DecodeHello(b []byte) (HelloPayload, error) {
	var p HelloPayload
	if len(b) != 47 {
		return p, protoErr("hello payload length %d, want 47", len(b))
	}
	p.Protocol = binary.LittleEndian.Uint16(b[0:2])
	p.MaxCredit = binary.LittleEndian.Uint32(b[2:6])
	p.CacheMaxBytes = binary.LittleEndian.Uint64(b[6:14])
	p.CacheTTLSecs = binary.LittleEndian.Uint64(b[14:22])
	p.SourceMaxBytes = binary.LittleEndian.Uint64(b[22:30])
	p.SourceMaxPixels = binary.LittleEndian.Uint64(b[30:38])
	p.RequestTimeout = binary.LittleEndian.Uint32(b[38:42])
	p.MaxSide = binary.LittleEndian.Uint16(b[42:44])
	p.JPEGQuality = b[44]
	if b[45] != 0 || b[46] != 0 {
		return p, protoErr("hello reserved bytes are non-zero")
	}
	return p, nil
}

// HelloAckPayload is the helper's self-identification.
type HelloAckPayload struct {
	Protocol     uint16
	Capabilities uint32
	UID          uint32
	CacheEnabled bool
	CacheSafe    bool
	BinarySHA256 [32]byte
	Version      string
	BuildID      string
}

func EncodeHelloAck(p HelloAckPayload) []byte {
	b := make([]byte, 50+len(p.Version)+len(p.BuildID))
	binary.LittleEndian.PutUint16(b[0:2], p.Protocol)
	binary.LittleEndian.PutUint16(b[2:4], uint16(len(p.Version)))
	binary.LittleEndian.PutUint16(b[4:6], uint16(len(p.BuildID)))
	binary.LittleEndian.PutUint32(b[6:10], p.Capabilities)
	binary.LittleEndian.PutUint32(b[10:14], p.UID)
	if p.CacheEnabled {
		b[14] = 1
	}
	if p.CacheSafe {
		b[15] = 1
	}
	copy(b[18:50], p.BinarySHA256[:])
	copy(b[50:], p.Version)
	copy(b[50+len(p.Version):], p.BuildID)
	return b
}

func DecodeHelloAck(b []byte) (HelloAckPayload, error) {
	var p HelloAckPayload
	if len(b) < 50 {
		return p, protoErr("hello_ack payload too short: %d", len(b))
	}
	p.Protocol = binary.LittleEndian.Uint16(b[0:2])
	vl := int(binary.LittleEndian.Uint16(b[2:4]))
	bl := int(binary.LittleEndian.Uint16(b[4:6]))
	p.Capabilities = binary.LittleEndian.Uint32(b[6:10])
	p.UID = binary.LittleEndian.Uint32(b[10:14])
	if b[14] > 1 || b[15] > 1 {
		return p, protoErr("hello_ack boolean fields invalid")
	}
	p.CacheEnabled = b[14] == 1
	p.CacheSafe = b[15] == 1
	if b[16] != 0 || b[17] != 0 {
		return p, protoErr("hello_ack reserved bytes are non-zero")
	}
	copy(p.BinarySHA256[:], b[18:50])
	if vl == 0 || bl == 0 || 50+vl+bl != len(b) {
		return p, protoErr("hello_ack string lengths do not match payload")
	}
	p.Version = string(b[50 : 50+vl])
	p.BuildID = string(b[50+vl:])
	if strings.IndexByte(p.Version, 0) >= 0 || strings.IndexByte(p.BuildID, 0) >= 0 {
		return p, protoErr("hello_ack strings contain NUL")
	}
	return p, nil
}

func EncodeCredit(bytes uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, bytes)
	return b
}

func DecodeCredit(b []byte) (uint32, error) {
	if len(b) != 4 {
		return 0, protoErr("credit payload length %d, want 4", len(b))
	}
	n := binary.LittleEndian.Uint32(b)
	if n == 0 || n > MaxCredit {
		return 0, protoErr("credit grant %d out of range", n)
	}
	return n, nil
}

// ThumbRequestPayload carries the listing metadata and canonical path.
type ThumbRequestPayload struct {
	MaxSide         uint16
	SourceSize      uint64
	SourceMtimeSecs int64
	Path            string
}

func EncodeThumbRequest(p ThumbRequestPayload) []byte {
	b := make([]byte, 24+len(p.Path))
	binary.LittleEndian.PutUint16(b[0:2], p.MaxSide)
	binary.LittleEndian.PutUint16(b[2:4], 0)
	binary.LittleEndian.PutUint64(b[4:12], p.SourceSize)
	binary.LittleEndian.PutUint64(b[12:20], uint64(p.SourceMtimeSecs))
	binary.LittleEndian.PutUint32(b[20:24], uint32(len(p.Path)))
	copy(b[24:], p.Path)
	return b
}

func DecodeThumbRequest(b []byte) (ThumbRequestPayload, error) {
	var p ThumbRequestPayload
	if len(b) < 24 {
		return p, protoErr("thumb_request payload too short: %d", len(b))
	}
	p.MaxSide = binary.LittleEndian.Uint16(b[0:2])
	if binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return p, protoErr("thumb_request flags are non-zero")
	}
	p.SourceSize = binary.LittleEndian.Uint64(b[4:12])
	p.SourceMtimeSecs = int64(binary.LittleEndian.Uint64(b[12:20]))
	n := binary.LittleEndian.Uint32(b[20:24])
	if uint64(n) != uint64(len(b)-24) {
		return p, protoErr("thumb_request path length mismatch")
	}
	p.Path = string(b[24:])
	if !ValidCanonicalPath(p.Path) {
		return p, protoErr("thumb_request path is not canonical absolute POSIX")
	}
	return p, nil
}

// ValidCanonicalPath reports whether p is a clean absolute POSIX path with no
// NUL, empty, "." or ".." component. Root "/" is canonical at this layer; the
// helper rejects it later as not a regular file.
func ValidCanonicalPath(p string) bool {
	if p == "" || p[0] != '/' || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	if p == "/" {
		return true
	}
	if strings.HasSuffix(p, "/") {
		return false
	}
	for part := range strings.SplitSeq(p[1:], "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ThumbDataPayload is one result metadata/chunk frame.
type ThumbDataPayload struct {
	Status   Status
	Format   uint8
	Width    uint16
	Height   uint16
	CacheHit bool
	TotalLen uint32
	Offset   uint32
	SHA256   [32]byte
	Data     []byte
}

// ImagePreviewRequestPayload carries listing metadata for a read-only large
// image preview. MaxSide is at most MaxImagePreviewSide.
type ImagePreviewRequestPayload struct {
	MaxSide         uint16
	SourceSize      uint64
	SourceMtimeSecs int64
	Path            string
}

func EncodeImagePreviewRequest(p ImagePreviewRequestPayload) []byte {
	b := make([]byte, 24+len(p.Path))
	binary.LittleEndian.PutUint16(b[0:2], p.MaxSide)
	binary.LittleEndian.PutUint16(b[2:4], 0)
	binary.LittleEndian.PutUint64(b[4:12], p.SourceSize)
	binary.LittleEndian.PutUint64(b[12:20], uint64(p.SourceMtimeSecs))
	binary.LittleEndian.PutUint32(b[20:24], uint32(len(p.Path)))
	copy(b[24:], p.Path)
	return b
}

func DecodeImagePreviewRequest(b []byte) (ImagePreviewRequestPayload, error) {
	var p ImagePreviewRequestPayload
	if len(b) < 24 {
		return p, protoErr("image_preview_request payload too short: %d", len(b))
	}
	p.MaxSide = binary.LittleEndian.Uint16(b[0:2])
	if binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return p, protoErr("image_preview_request flags are non-zero")
	}
	p.SourceSize = binary.LittleEndian.Uint64(b[4:12])
	p.SourceMtimeSecs = int64(binary.LittleEndian.Uint64(b[12:20]))
	n := binary.LittleEndian.Uint32(b[20:24])
	if uint64(n) != uint64(len(b)-24) {
		return p, protoErr("image_preview_request path length mismatch")
	}
	p.Path = string(b[24:])
	if !ValidCanonicalPath(p.Path) {
		return p, protoErr("image_preview_request path is not canonical absolute POSIX")
	}
	return p, nil
}

// ImagePreviewDataPayload is one chunk of a downscaled preview. OrigWidth and
// OrigHeight are the orientation-corrected source dimensions.
type ImagePreviewDataPayload struct {
	Status     Status
	Format     uint8
	Width      uint16
	Height     uint16
	OrigWidth  uint32
	OrigHeight uint32
	TotalLen   uint32
	Offset     uint32
	SHA256     [32]byte
	Data       []byte
}

func EncodeImagePreviewData(p ImagePreviewDataPayload) []byte {
	b := make([]byte, 56+len(p.Data))
	b[0] = byte(p.Status)
	b[1] = p.Format
	binary.LittleEndian.PutUint16(b[2:4], p.Width)
	binary.LittleEndian.PutUint16(b[4:6], p.Height)
	binary.LittleEndian.PutUint32(b[8:12], p.OrigWidth)
	binary.LittleEndian.PutUint32(b[12:16], p.OrigHeight)
	binary.LittleEndian.PutUint32(b[16:20], p.TotalLen)
	binary.LittleEndian.PutUint32(b[20:24], p.Offset)
	copy(b[24:56], p.SHA256[:])
	copy(b[56:], p.Data)
	return b
}

func DecodeImagePreviewData(b []byte) (ImagePreviewDataPayload, error) {
	var p ImagePreviewDataPayload
	if len(b) < 56 {
		return p, protoErr("image_preview_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	p.Format = b[1]
	p.Width = binary.LittleEndian.Uint16(b[2:4])
	p.Height = binary.LittleEndian.Uint16(b[4:6])
	if binary.LittleEndian.Uint16(b[6:8]) != 0 {
		return p, protoErr("image_preview_data reserved flags are non-zero")
	}
	p.OrigWidth = binary.LittleEndian.Uint32(b[8:12])
	p.OrigHeight = binary.LittleEndian.Uint32(b[12:16])
	p.TotalLen = binary.LittleEndian.Uint32(b[16:20])
	p.Offset = binary.LittleEndian.Uint32(b[20:24])
	copy(p.SHA256[:], b[24:56])
	p.Data = b[56:]
	if p.Status > StatusBusy {
		return p, protoErr("image_preview_data status %d invalid", p.Status)
	}
	if p.Status != StatusOK {
		if p.Format != FormatNone || p.Width != 0 || p.Height != 0 || p.OrigWidth != 0 ||
			p.OrigHeight != 0 || p.TotalLen != 0 || p.Offset != 0 || len(p.Data) != 0 {
			return p, protoErr("image_preview_data error frame carries data")
		}
		return p, nil
	}
	if p.Format != FormatJPEG && p.Format != FormatPNG {
		return p, protoErr("image_preview_data format %d invalid", p.Format)
	}
	if p.Width == 0 || p.Height == 0 || p.Width > MaxImagePreviewSide || p.Height > MaxImagePreviewSide {
		return p, protoErr("image_preview_data output dimensions %dx%d invalid", p.Width, p.Height)
	}
	if p.OrigWidth == 0 || p.OrigHeight == 0 || p.OrigWidth > MaxImageSourceSide || p.OrigHeight > MaxImageSourceSide {
		return p, protoErr("image_preview_data original dimensions %dx%d invalid", p.OrigWidth, p.OrigHeight)
	}
	if p.TotalLen == 0 || p.TotalLen > MaxImagePreviewBytes {
		return p, protoErr("image_preview_data total length %d out of range", p.TotalLen)
	}
	if p.Offset > p.TotalLen || uint64(p.Offset)+uint64(len(p.Data)) > uint64(p.TotalLen) {
		return p, protoErr("image_preview_data chunk range out of bounds")
	}
	return p, nil
}

// ProbeReadRequestPayload carries listing metadata for a remote text/binary
// preflight.
type ProbeReadRequestPayload struct {
	Flags           uint16
	SourceSize      uint64
	SourceMtimeSecs int64
	Path            string
}

func EncodeProbeReadRequest(p ProbeReadRequestPayload) []byte {
	b := make([]byte, 24+len(p.Path))
	binary.LittleEndian.PutUint16(b[0:2], p.Flags)
	binary.LittleEndian.PutUint16(b[2:4], 0)
	binary.LittleEndian.PutUint64(b[4:12], p.SourceSize)
	binary.LittleEndian.PutUint64(b[12:20], uint64(p.SourceMtimeSecs))
	binary.LittleEndian.PutUint32(b[20:24], uint32(len(p.Path)))
	copy(b[24:], p.Path)
	return b
}

func DecodeProbeReadRequest(b []byte) (ProbeReadRequestPayload, error) {
	var p ProbeReadRequestPayload
	if len(b) < 24 {
		return p, protoErr("probe_read_request payload too short: %d", len(b))
	}
	p.Flags = binary.LittleEndian.Uint16(b[0:2])
	if p.Flags&^uint16(ProbeRequestFlagCompress) != 0 || binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return p, protoErr("probe_read_request flags/reserved invalid")
	}
	p.SourceSize = binary.LittleEndian.Uint64(b[4:12])
	p.SourceMtimeSecs = int64(binary.LittleEndian.Uint64(b[12:20]))
	n := binary.LittleEndian.Uint32(b[20:24])
	if uint64(n) != uint64(len(b)-24) {
		return p, protoErr("probe_read_request path length mismatch")
	}
	p.Path = string(b[24:])
	if !ValidCanonicalPath(p.Path) {
		return p, protoErr("probe_read_request path is not canonical absolute POSIX")
	}
	return p, nil
}

// ProbeReadDataPayload is one chunk (or the single error frame) of a preflight
// result. Raw is the compressed or uncompressed wire body chunk.
type ProbeReadDataPayload struct {
	Status    Status
	Flags     uint8
	Codec     uint8
	FileSize  uint64
	BytesRead uint32
	RawLen    uint32
	TotalLen  uint32
	Offset    uint32
	Data      []byte
}

func EncodeProbeReadData(p ProbeReadDataPayload) []byte {
	b := make([]byte, 28+len(p.Data))
	b[0] = byte(p.Status)
	b[1] = p.Flags
	b[2] = p.Codec
	binary.LittleEndian.PutUint64(b[4:12], p.FileSize)
	binary.LittleEndian.PutUint32(b[12:16], p.BytesRead)
	binary.LittleEndian.PutUint32(b[16:20], p.RawLen)
	binary.LittleEndian.PutUint32(b[20:24], p.TotalLen)
	binary.LittleEndian.PutUint32(b[24:28], p.Offset)
	copy(b[28:], p.Data)
	return b
}

func DecodeProbeReadData(b []byte) (ProbeReadDataPayload, error) {
	var p ProbeReadDataPayload
	if len(b) < 28 {
		return p, protoErr("probe_read_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	p.Flags = b[1]
	p.Codec = b[2]
	if b[3] != 0 {
		return p, protoErr("probe_read_data reserved byte is non-zero")
	}
	if p.Flags&^(ProbeResultBinary|ProbeResultTruncated|ProbeResultCompressed) != 0 {
		return p, protoErr("probe_read_data reserved flags %#x", p.Flags)
	}
	p.FileSize = binary.LittleEndian.Uint64(b[4:12])
	p.BytesRead = binary.LittleEndian.Uint32(b[12:16])
	p.RawLen = binary.LittleEndian.Uint32(b[16:20])
	p.TotalLen = binary.LittleEndian.Uint32(b[20:24])
	p.Offset = binary.LittleEndian.Uint32(b[24:28])
	p.Data = b[28:]
	if p.Status > StatusBusy {
		return p, protoErr("probe_read_data status %d invalid", p.Status)
	}
	if p.Status != StatusOK {
		if p.Flags != 0 || p.Codec != 0 || p.FileSize != 0 || p.BytesRead != 0 || p.RawLen != 0 ||
			p.TotalLen != 0 || p.Offset != 0 || len(p.Data) != 0 {
			return p, protoErr("probe_read_data error frame carries data")
		}
		return p, nil
	}
	if p.Codec != ProbeCodecRaw && p.Codec != ProbeCodecLZ4 {
		return p, protoErr("probe_read_data codec %d invalid", p.Codec)
	}
	binaryResult := p.Flags&ProbeResultBinary != 0
	compressed := p.Flags&ProbeResultCompressed != 0
	if compressed != (p.Codec == ProbeCodecLZ4) {
		return p, protoErr("probe_read_data compressed flag/codec mismatch")
	}
	if p.BytesRead > ProbeMaxBytes || p.RawLen > ProbeMaxBytes || p.TotalLen > ProbeMaxBytes {
		return p, protoErr("probe_read_data text lengths exceed limit")
	}
	if p.Offset > p.TotalLen || uint64(p.Offset)+uint64(len(p.Data)) > uint64(p.TotalLen) {
		return p, protoErr("probe_read_data chunk range out of bounds")
	}
	if binaryResult {
		if compressed || p.RawLen != 0 || p.TotalLen != 0 || len(p.Data) != 0 {
			return p, protoErr("binary probe_read_data must not carry body bytes")
		}
	} else if p.RawLen != p.BytesRead || (p.TotalLen == 0 && p.BytesRead != 0) {
		return p, protoErr("probe_read_data text lengths inconsistent")
	}
	return p, nil
}

// StreamReadRequestPayload carries a bounded sequential read range and listing
// identity for a streamed helper read.
type StreamReadRequestPayload struct {
	Offset          uint64
	Length          uint64
	SourceSize      uint64
	SourceMtimeSecs int64
	Flags           uint16
	Path            string
}

func EncodeStreamReadRequest(p StreamReadRequestPayload) []byte {
	b := make([]byte, 40+len(p.Path))
	binary.LittleEndian.PutUint64(b[0:8], p.Offset)
	binary.LittleEndian.PutUint64(b[8:16], p.Length)
	binary.LittleEndian.PutUint64(b[16:24], p.SourceSize)
	binary.LittleEndian.PutUint64(b[24:32], uint64(p.SourceMtimeSecs))
	binary.LittleEndian.PutUint16(b[32:34], p.Flags)
	binary.LittleEndian.PutUint32(b[36:40], uint32(len(p.Path)))
	copy(b[40:], p.Path)
	return b
}

func DecodeStreamReadRequest(b []byte) (StreamReadRequestPayload, error) {
	var p StreamReadRequestPayload
	if len(b) < 40 {
		return p, protoErr("stream_read_request payload too short: %d", len(b))
	}
	p.Offset = binary.LittleEndian.Uint64(b[0:8])
	p.Length = binary.LittleEndian.Uint64(b[8:16])
	p.SourceSize = binary.LittleEndian.Uint64(b[16:24])
	p.SourceMtimeSecs = int64(binary.LittleEndian.Uint64(b[24:32]))
	p.Flags = binary.LittleEndian.Uint16(b[32:34])
	if p.Flags&^(StreamRequestFlagAdaptive|StreamRequestFlagReadEOF) != 0 || binary.LittleEndian.Uint16(b[34:36]) != 0 {
		return p, protoErr("stream_read_request flags/reserved invalid")
	}
	n := binary.LittleEndian.Uint32(b[36:40])
	if uint64(n) != uint64(len(b)-40) {
		return p, protoErr("stream_read_request path length mismatch")
	}
	p.Path = string(b[40:])
	if !ValidCanonicalPath(p.Path) {
		return p, protoErr("stream_read_request path is not canonical absolute POSIX")
	}
	return p, nil
}

func EncodeStreamCredit(bytes uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, bytes)
	return b
}

func DecodeStreamCredit(b []byte) (uint32, error) {
	if len(b) != 4 {
		return 0, protoErr("stream_credit payload length %d, want 4", len(b))
	}
	n := binary.LittleEndian.Uint32(b)
	if n == 0 || n > MaxStreamCredit {
		return 0, protoErr("stream_credit grant %d out of range", n)
	}
	return n, nil
}

// StreamDataPayload is one data frame, EOF digest frame, or error frame on a
// negotiated stream.
type StreamDataPayload struct {
	Status    Status
	Codec     uint8
	Flags     uint16
	RawOffset uint64
	RawLen    uint32
	DataLen   uint32
	SHA256    [32]byte
	Data      []byte
}

func EncodeStreamData(p StreamDataPayload) []byte {
	b := make([]byte, 56+len(p.Data))
	b[0] = byte(p.Status)
	b[1] = p.Codec
	binary.LittleEndian.PutUint16(b[2:4], p.Flags)
	binary.LittleEndian.PutUint64(b[4:12], p.RawOffset)
	binary.LittleEndian.PutUint32(b[12:16], p.RawLen)
	binary.LittleEndian.PutUint32(b[16:20], p.DataLen)
	copy(b[24:56], p.SHA256[:])
	copy(b[56:], p.Data)
	return b
}

func DecodeStreamData(b []byte) (StreamDataPayload, error) {
	var p StreamDataPayload
	if len(b) < 56 {
		return p, protoErr("stream_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	p.Codec = b[1]
	p.Flags = binary.LittleEndian.Uint16(b[2:4])
	p.RawOffset = binary.LittleEndian.Uint64(b[4:12])
	p.RawLen = binary.LittleEndian.Uint32(b[12:16])
	p.DataLen = binary.LittleEndian.Uint32(b[16:20])
	for _, v := range b[20:24] {
		if v != 0 {
			return p, protoErr("stream_data reserved field is non-zero")
		}
	}
	copy(p.SHA256[:], b[24:56])
	p.Data = b[56:]
	if p.Status > StatusBusy {
		return p, protoErr("stream_data status %d invalid", p.Status)
	}
	var zeroDigest [32]byte
	if p.Status != StatusOK {
		if p.Codec != 0 || p.Flags != 0 || p.RawOffset != 0 || p.RawLen != 0 || p.DataLen != 0 ||
			p.SHA256 != zeroDigest || len(p.Data) != 0 {
			return p, protoErr("stream_data error frame carries data")
		}
		return p, nil
	}
	if p.Flags&^(StreamFlagEOF|StreamFlagDigest) != 0 {
		return p, protoErr("stream_data reserved flags %#x", p.Flags)
	}
	if p.DataLen != uint32(len(p.Data)) {
		return p, protoErr("stream_data data_len mismatch")
	}
	if p.Flags&StreamFlagEOF != 0 {
		if p.Flags != StreamFlagEOF|StreamFlagDigest || p.Codec != ProbeCodecRaw ||
			p.RawLen != 0 || p.DataLen != 0 || len(p.Data) != 0 {
			return p, protoErr("stream_data EOF frame invalid")
		}
		return p, nil
	}
	if p.Flags != 0 || (p.Codec != ProbeCodecRaw && p.Codec != ProbeCodecLZ4) {
		return p, protoErr("stream_data chunk flags/codec invalid")
	}
	if p.RawLen == 0 || p.RawLen > StreamMaxRawChunk || p.DataLen == 0 || p.SHA256 != zeroDigest {
		return p, protoErr("stream_data chunk lengths/digest invalid")
	}
	if p.Codec == ProbeCodecRaw && p.DataLen != p.RawLen {
		return p, protoErr("stream_data raw chunk length mismatch")
	}
	if p.Codec == ProbeCodecLZ4 && p.DataLen >= p.RawLen {
		return p, protoErr("stream_data compressed chunk did not shrink")
	}
	return p, nil
}

// DirEntry is one decoded ListDir entry. The caller maps it to a remote.Entry
// using the requested directory path.
type DirEntry struct {
	Name      string
	Kind      uint8
	Size      uint64
	MtimeSecs int64
	MtimeNS   uint32
	Mode      uint32
}

func EncodeListDirRequest(path string) []byte {
	b := make([]byte, 8+len(path))
	binary.LittleEndian.PutUint32(b[4:8], uint32(len(path)))
	copy(b[8:], path)
	return b
}

func DecodeListDirRequest(b []byte) (string, error) {
	if len(b) < 8 {
		return "", protoErr("list_dir_request payload too short: %d", len(b))
	}
	if binary.LittleEndian.Uint16(b[0:2]) != 0 || binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return "", protoErr("list_dir_request flags/reserved must be zero")
	}
	n := binary.LittleEndian.Uint32(b[4:8])
	if uint64(n) != uint64(len(b)-8) {
		return "", protoErr("list_dir_request path length mismatch")
	}
	path := string(b[8:])
	if !ValidCanonicalPath(path) {
		return "", protoErr("list_dir_request path is not canonical absolute POSIX")
	}
	return path, nil
}

// ListDirDataPayload is one streamed batch of a directory listing.
type ListDirDataPayload struct {
	Status     Status
	Final      bool
	EntryCount uint32
	DataLen    uint32
	Entries    []DirEntry
}

func EncodeListDirData(status Status, final bool, entries []DirEntry) []byte {
	data := make([]byte, 0, len(entries)*64)
	for _, e := range entries {
		name := []byte(e.Name)
		var fixed [28]byte
		binary.LittleEndian.PutUint16(fixed[0:2], uint16(len(name)))
		fixed[2] = e.Kind
		binary.LittleEndian.PutUint64(fixed[4:12], e.Size)
		binary.LittleEndian.PutUint64(fixed[12:20], uint64(e.MtimeSecs))
		binary.LittleEndian.PutUint32(fixed[20:24], e.MtimeNS)
		binary.LittleEndian.PutUint32(fixed[24:28], e.Mode)
		data = append(data, fixed[:]...)
		data = append(data, name...)
	}
	b := make([]byte, 12+len(data))
	b[0] = byte(status)
	if final {
		b[1] = ListDirFlagFinal
	}
	binary.LittleEndian.PutUint32(b[4:8], uint32(len(entries)))
	binary.LittleEndian.PutUint32(b[8:12], uint32(len(data)))
	copy(b[12:], data)
	return b
}

func DecodeListDirData(b []byte) (ListDirDataPayload, error) {
	var p ListDirDataPayload
	if len(b) < 12 {
		return p, protoErr("list_dir_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	flags := b[1]
	if binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return p, protoErr("list_dir_data reserved field is non-zero")
	}
	if p.Status > StatusBusy {
		return p, protoErr("list_dir_data status %d invalid", p.Status)
	}
	p.EntryCount = binary.LittleEndian.Uint32(b[4:8])
	p.DataLen = binary.LittleEndian.Uint32(b[8:12])
	data := b[12:]
	if p.DataLen != uint32(len(data)) {
		return p, protoErr("list_dir_data data_len mismatch")
	}
	if p.Status != StatusOK {
		if flags != 0 || p.EntryCount != 0 || p.DataLen != 0 {
			return p, protoErr("list_dir_data error frame carries data")
		}
		return p, nil
	}
	if flags&^uint8(ListDirFlagFinal) != 0 {
		return p, protoErr("list_dir_data reserved flags %#x", flags)
	}
	p.Final = flags&ListDirFlagFinal != 0
	if p.EntryCount > ListDirMaxBatchEntries {
		return p, protoErr("list_dir_data entry_count %d out of range", p.EntryCount)
	}
	if p.Final {
		if p.EntryCount != 0 || p.DataLen != 0 {
			return p, protoErr("list_dir_data final frame carries entries")
		}
		return p, nil
	}
	entries := make([]DirEntry, 0, p.EntryCount)
	for off := 0; off < len(data); {
		if len(data)-off < 28 {
			return p, protoErr("list_dir_data truncated entry header")
		}
		nameLen := int(binary.LittleEndian.Uint16(data[off : off+2]))
		kind := data[off+2]
		if data[off+3] != 0 || kind > DirKindOther {
			return p, protoErr("list_dir_data entry kind/reserved invalid")
		}
		if nameLen == 0 || len(data)-off-28 < nameLen {
			return p, protoErr("list_dir_data entry name length invalid")
		}
		name := string(data[off+28 : off+28+nameLen])
		if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return p, protoErr("list_dir_data entry name invalid")
		}
		entries = append(entries, DirEntry{
			Name: name, Kind: kind,
			Size:      binary.LittleEndian.Uint64(data[off+4 : off+12]),
			MtimeSecs: int64(binary.LittleEndian.Uint64(data[off+12 : off+20])),
			MtimeNS:   binary.LittleEndian.Uint32(data[off+20 : off+24]),
			Mode:      binary.LittleEndian.Uint32(data[off+24 : off+28]),
		})
		off += 28 + nameLen
	}
	if len(entries) != int(p.EntryCount) {
		return p, protoErr("list_dir_data entry_count mismatch")
	}
	p.Entries = entries
	return p, nil
}

func EncodeVideoProbeRequest(path string, size uint64, mtimeSecs int64) []byte {
	b := make([]byte, 24+len(path))
	binary.LittleEndian.PutUint64(b[4:12], size)
	binary.LittleEndian.PutUint64(b[12:20], uint64(mtimeSecs))
	binary.LittleEndian.PutUint32(b[20:24], uint32(len(path)))
	copy(b[24:], path)
	return b
}

func DecodeVideoProbeRequest(b []byte) (path string, size uint64, mtimeSecs int64, err error) {
	if len(b) < 24 {
		return "", 0, 0, protoErr("video_probe_request payload too short: %d", len(b))
	}
	if binary.LittleEndian.Uint16(b[0:2]) != 0 || binary.LittleEndian.Uint16(b[2:4]) != 0 {
		return "", 0, 0, protoErr("video_probe_request flags/reserved must be zero")
	}
	size = binary.LittleEndian.Uint64(b[4:12])
	mtimeSecs = int64(binary.LittleEndian.Uint64(b[12:20]))
	n := binary.LittleEndian.Uint32(b[20:24])
	if uint64(n) != uint64(len(b)-24) {
		return "", 0, 0, protoErr("video_probe_request path length mismatch")
	}
	path = string(b[24:])
	if !ValidCanonicalPath(path) {
		return "", 0, 0, protoErr("video_probe_request path is not canonical absolute POSIX")
	}
	return path, size, mtimeSecs, nil
}

// VideoProbeDataPayload is the single metadata response for a video header
// probe. MoovOffset/Length identify an optional locally prefetchable range.
type VideoProbeDataPayload struct {
	Status     Status
	Container  uint8
	Flags      uint8
	VideoCodec string
	AudioCodec string
	MoovOffset uint64
	MoovLength uint32
}

func EncodeVideoProbeData(p VideoProbeDataPayload) []byte {
	b := make([]byte, 24+len(p.VideoCodec)+len(p.AudioCodec))
	b[0] = byte(p.Status)
	b[1] = p.Container
	b[2] = p.Flags
	b[3] = byte(len(p.VideoCodec))
	b[4] = byte(len(p.AudioCodec))
	binary.LittleEndian.PutUint64(b[8:16], p.MoovOffset)
	binary.LittleEndian.PutUint32(b[16:20], p.MoovLength)
	copy(b[24:], p.VideoCodec)
	copy(b[24+len(p.VideoCodec):], p.AudioCodec)
	return b
}

func DecodeVideoProbeData(b []byte) (VideoProbeDataPayload, error) {
	var p VideoProbeDataPayload
	if len(b) < 24 {
		return p, protoErr("video_probe_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	p.Container = b[1]
	p.Flags = b[2]
	vl, al := int(b[3]), int(b[4])
	if p.Status > StatusBusy {
		return p, protoErr("video_probe_data status %d invalid", p.Status)
	}
	if b[5] != 0 || binary.LittleEndian.Uint16(b[6:8]) != 0 || binary.LittleEndian.Uint32(b[20:24]) != 0 {
		return p, protoErr("video_probe_data reserved fields are non-zero")
	}
	p.MoovOffset = binary.LittleEndian.Uint64(b[8:16])
	p.MoovLength = binary.LittleEndian.Uint32(b[16:20])
	if p.Status != StatusOK {
		if p.Container != 0 || p.Flags != 0 || vl != 0 || al != 0 || p.MoovOffset != 0 ||
			p.MoovLength != 0 || len(b) != 24 {
			return p, protoErr("video_probe_data error frame carries metadata")
		}
		return p, nil
	}
	if p.Container < VideoContainerMP4 || p.Container > VideoContainerWebM ||
		p.Flags&^(VideoFlagRisk|VideoFlagMoovSeparate) != 0 {
		return p, protoErr("video_probe_data container/flags invalid")
	}
	if vl > 64 || al > 64 || len(b) != 24+vl+al {
		return p, protoErr("video_probe_data codec string lengths invalid")
	}
	if p.MoovLength > VideoMoovMaxPrefetch {
		return p, protoErr("video_probe_data moov length exceeds prefetch ceiling")
	}
	p.VideoCodec = string(b[24 : 24+vl])
	p.AudioCodec = string(b[24+vl:])
	if strings.IndexByte(p.VideoCodec, 0) >= 0 || strings.IndexByte(p.AudioCodec, 0) >= 0 {
		return p, protoErr("video_probe_data codec contains NUL")
	}
	return p, nil
}

func EncodeThumbData(p ThumbDataPayload) []byte {
	b := make([]byte, 48+len(p.Data))
	b[0] = byte(p.Status)
	b[1] = p.Format
	binary.LittleEndian.PutUint16(b[2:4], p.Width)
	binary.LittleEndian.PutUint16(b[4:6], p.Height)
	if p.CacheHit {
		binary.LittleEndian.PutUint16(b[6:8], 1)
	}
	binary.LittleEndian.PutUint32(b[8:12], p.TotalLen)
	binary.LittleEndian.PutUint32(b[12:16], p.Offset)
	copy(b[16:48], p.SHA256[:])
	copy(b[48:], p.Data)
	return b
}

func DecodeThumbData(b []byte) (ThumbDataPayload, error) {
	var p ThumbDataPayload
	if len(b) < 48 {
		return p, protoErr("thumb_data payload too short: %d", len(b))
	}
	p.Status = Status(b[0])
	p.Format = b[1]
	p.Width = binary.LittleEndian.Uint16(b[2:4])
	p.Height = binary.LittleEndian.Uint16(b[4:6])
	flags := binary.LittleEndian.Uint16(b[6:8])
	if flags&^uint16(1) != 0 {
		return p, protoErr("thumb_data flags %#x invalid", flags)
	}
	p.CacheHit = flags&1 != 0
	p.TotalLen = binary.LittleEndian.Uint32(b[8:12])
	p.Offset = binary.LittleEndian.Uint32(b[12:16])
	copy(p.SHA256[:], b[16:48])
	p.Data = b[48:]
	if p.Status > StatusBusy {
		return p, protoErr("thumb_data status %d invalid", p.Status)
	}
	if p.Status != StatusOK {
		if p.Format != FormatNone || p.Width != 0 || p.Height != 0 || p.TotalLen != 0 || p.Offset != 0 || len(p.Data) != 0 {
			return p, protoErr("thumb_data error frame carries data")
		}
		return p, nil
	}
	if p.Format != FormatJPEG && p.Format != FormatPNG {
		return p, protoErr("thumb_data format %d invalid", p.Format)
	}
	if p.TotalLen == 0 || p.TotalLen > MaxThumbnailBytes {
		return p, protoErr("thumb_data total length %d out of range", p.TotalLen)
	}
	if p.Width == 0 || p.Height == 0 || p.Width > MaxMaxSide || p.Height > MaxMaxSide {
		return p, protoErr("thumb_data dimensions %dx%d invalid", p.Width, p.Height)
	}
	if p.Offset > p.TotalLen || uint64(p.Offset)+uint64(len(p.Data)) > uint64(p.TotalLen) {
		return p, protoErr("thumb_data chunk range out of bounds")
	}
	return p, nil
}

// CacheStats is returned by FrameCacheStats.
type CacheStats struct {
	UsedBytes uint64
	MaxBytes  uint64
	Entries   uint64
	Hits      uint64
	Misses    uint64
	Evictions uint64
	Writes    uint64
	Errors    uint64
	Enabled   bool
	Safe      bool
}

// EncodeCacheStats encodes the complete 72-byte stats payload described in
// the protocol document (eight u64 counters plus flags and reserved bytes).
func EncodeCacheStats(p CacheStats) []byte {
	b := make([]byte, 72)
	binary.LittleEndian.PutUint64(b[0:8], p.UsedBytes)
	binary.LittleEndian.PutUint64(b[8:16], p.MaxBytes)
	binary.LittleEndian.PutUint64(b[16:24], p.Entries)
	binary.LittleEndian.PutUint64(b[24:32], p.Hits)
	binary.LittleEndian.PutUint64(b[32:40], p.Misses)
	binary.LittleEndian.PutUint64(b[40:48], p.Evictions)
	binary.LittleEndian.PutUint64(b[48:56], p.Writes)
	binary.LittleEndian.PutUint64(b[56:64], p.Errors)
	if p.Enabled {
		b[64] = 1
	}
	if p.Safe {
		b[65] = 1
	}
	return b
}

func DecodeCacheStats(b []byte) (CacheStats, error) {
	var p CacheStats
	if len(b) != 72 {
		return p, protoErr("cache_stats payload length %d, want 72", len(b))
	}
	p.UsedBytes = binary.LittleEndian.Uint64(b[0:8])
	p.MaxBytes = binary.LittleEndian.Uint64(b[8:16])
	p.Entries = binary.LittleEndian.Uint64(b[16:24])
	p.Hits = binary.LittleEndian.Uint64(b[24:32])
	p.Misses = binary.LittleEndian.Uint64(b[32:40])
	p.Evictions = binary.LittleEndian.Uint64(b[40:48])
	p.Writes = binary.LittleEndian.Uint64(b[48:56])
	p.Errors = binary.LittleEndian.Uint64(b[56:64])
	if b[64] > 1 || b[65] > 1 || b[66] != 0 || b[67] != 0 ||
		b[68] != 0 || b[69] != 0 || b[70] != 0 || b[71] != 0 {
		return p, protoErr("cache_stats flags/reserved invalid")
	}
	p.Enabled = b[64] == 1
	p.Safe = b[65] == 1
	return p, nil
}

// ClearResult is returned by FrameCacheCleared.
type ClearResult struct {
	RemovedBytes   uint64
	RemovedEntries uint64
}

func EncodeCacheCleared(p ClearResult) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], p.RemovedBytes)
	binary.LittleEndian.PutUint64(b[8:16], p.RemovedEntries)
	return b
}

func DecodeCacheCleared(b []byte) (ClearResult, error) {
	var p ClearResult
	if len(b) != 16 {
		return p, protoErr("cache_cleared payload length %d, want 16", len(b))
	}
	p.RemovedBytes = binary.LittleEndian.Uint64(b[0:8])
	p.RemovedEntries = binary.LittleEndian.Uint64(b[8:16])
	return p, nil
}

// ErrorPayload is sent before a fatal helper exit.
type ErrorPayload struct {
	Code    uint16
	Message string
}

func EncodeError(p ErrorPayload) []byte {
	b := make([]byte, 2+len(p.Message))
	binary.LittleEndian.PutUint16(b[:2], p.Code)
	copy(b[2:], p.Message)
	return b
}

func DecodeError(b []byte) (ErrorPayload, error) {
	var p ErrorPayload
	if len(b) < 2 {
		return p, protoErr("error payload too short")
	}
	p.Code = binary.LittleEndian.Uint16(b[:2])
	p.Message = string(b[2:])
	if strings.IndexByte(p.Message, 0) >= 0 {
		return p, protoErr("error message contains NUL")
	}
	return p, nil
}

// SHA256Hex is a small helper for manifests and tests.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
