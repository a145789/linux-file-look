package thumbhelper

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// The release binaries and their SHA-256 manifest are embedded into the
// Windows application. The helper is never downloaded at runtime.
//
//go:embed assets/manifest.json assets/lfl-thumb-helper-linux-amd64 assets/lfl-thumb-helper-linux-arm64
var embeddedAssets embed.FS

const (
	QualityLow    = "low"
	QualityMedium = "medium"
	QualityHigh   = "high"

	DefaultMaxSide          = 256
	DefaultSourceMaxBytes   = int64(32 << 20)
	DefaultSourceMaxPixels  = int64(32_000_000)
	DefaultTimeout          = 2 * time.Second
	DefaultCacheMaxBytes    = int64(256 << 20)
	DefaultCacheTTL         = 30 * 24 * time.Hour
	DefaultJPEGQuality      = 86
	DefaultClientCacheBytes = int64(16 << 20)
	DefaultClientCacheItems = 192
)

// QualityPreset maps a user-facing quality tier to its bounding box and JPEG
// quality. Empty string resolves to the default medium preset.
func QualityPreset(quality string) (maxSide, jpegQuality int, ok bool) {
	switch quality {
	case QualityLow:
		return 128, 82, true
	case "", QualityMedium:
		return 256, 86, true
	case QualityHigh:
		return 384, 92, true
	default:
		return 0, 0, false
	}
}

// ClientCacheBytesForMaxSide returns the bounded in-memory client LRU budget
// scaled for the active thumbnail bounding box.
func ClientCacheBytesForMaxSide(maxSide int) int64 {
	switch {
	case maxSide <= 128:
		return 8 << 20
	case maxSide <= 256:
		return 16 << 20
	default:
		return 32 << 20
	}
}

// Settings bounds the automatic thumbnail pipeline. Defaults are stricter
// than manual preview; values can be overridden in config.json.
type Settings struct {
	MaxSide         int
	SourceMaxBytes  int64
	SourceMaxPixels int64
	Timeout         time.Duration
	CacheMaxBytes   int64
	CacheTTL        time.Duration
	JPEGQuality     int
}

// DefaultSettings returns the automatic-thumbnail budget.
func DefaultSettings() Settings {
	return Settings{
		MaxSide:         DefaultMaxSide,
		SourceMaxBytes:  DefaultSourceMaxBytes,
		SourceMaxPixels: DefaultSourceMaxPixels,
		Timeout:         DefaultTimeout,
		CacheMaxBytes:   DefaultCacheMaxBytes,
		CacheTTL:        DefaultCacheTTL,
		JPEGQuality:     DefaultJPEGQuality,
	}
}

// Normalize fills zero fields with defaults and validates the ranges.
func (s Settings) Normalize() (Settings, error) {
	d := DefaultSettings()
	if s.MaxSide == 0 {
		s.MaxSide = d.MaxSide
	}
	if s.SourceMaxBytes == 0 {
		s.SourceMaxBytes = d.SourceMaxBytes
	}
	if s.SourceMaxPixels == 0 {
		s.SourceMaxPixels = d.SourceMaxPixels
	}
	if s.Timeout == 0 {
		s.Timeout = d.Timeout
	}
	if s.CacheMaxBytes == 0 {
		s.CacheMaxBytes = d.CacheMaxBytes
	}
	if s.CacheTTL == 0 {
		s.CacheTTL = d.CacheTTL
	}
	if s.JPEGQuality == 0 {
		s.JPEGQuality = d.JPEGQuality
	}
	if s.MaxSide < MinMaxSide || s.MaxSide > MaxMaxSide {
		return Settings{}, fmt.Errorf("thumbnail max_side %d outside %d..%d", s.MaxSide, MinMaxSide, MaxMaxSide)
	}
	if s.SourceMaxBytes < 1<<20 || s.SourceMaxBytes > 32<<20 {
		return Settings{}, fmt.Errorf("thumbnail source_max_bytes %d outside 1..32 MiB", s.SourceMaxBytes)
	}
	if s.SourceMaxPixels < 1 || s.SourceMaxPixels > 32_000_000 {
		return Settings{}, fmt.Errorf("thumbnail source_max_pixels %d outside 1..32000000", s.SourceMaxPixels)
	}
	if s.Timeout < 100*time.Millisecond || s.Timeout > 10*time.Second {
		return Settings{}, fmt.Errorf("thumbnail timeout %s outside 100ms..10s", s.Timeout)
	}
	if s.CacheMaxBytes < 1<<20 || s.CacheMaxBytes > 4<<30 {
		return Settings{}, fmt.Errorf("thumbnail cache_max_bytes %d outside 1 MiB..4 GiB", s.CacheMaxBytes)
	}
	if s.CacheTTL < time.Hour || s.CacheTTL > 365*24*time.Hour {
		return Settings{}, fmt.Errorf("thumbnail cache_ttl %s outside 1h..365d", s.CacheTTL)
	}
	if s.JPEGQuality < 40 || s.JPEGQuality > 95 {
		return Settings{}, fmt.Errorf("thumbnail jpeg_quality %d outside 40..95", s.JPEGQuality)
	}
	return s, nil
}

// Hello converts settings into the handshake payload.
func (s Settings) Hello() (HelloPayload, error) {
	n, err := s.Normalize()
	if err != nil {
		return HelloPayload{}, err
	}
	return HelloPayload{
		Protocol:        uint16(ProtocolVersion),
		MaxCredit:       MaxCredit,
		CacheMaxBytes:   uint64(n.CacheMaxBytes),
		CacheTTLSecs:    uint64(n.CacheTTL / time.Second),
		SourceMaxBytes:  uint64(n.SourceMaxBytes),
		SourceMaxPixels: uint64(n.SourceMaxPixels),
		RequestTimeout:  uint32(n.Timeout / time.Millisecond),
		MaxSide:         uint16(n.MaxSide),
		JPEGQuality:     uint8(n.JPEGQuality),
	}, nil
}

// ConnectConfig is the companion SSH session configuration. PinnedHostKey is
// the server public key confirmed by the main SFTP connection; the helper
// connection accepts exactly this key and never prompts.
type ConnectConfig struct {
	Host          string
	Port          int
	Username      string
	AuthMethod    string
	Password      string
	KeyPath       string
	KeyPassphrase string
	Timeout       time.Duration
	PinnedHostKey []byte
	PinnedKeyType string
	Settings      Settings
}

// Request asks the helper for one list-profile thumbnail.
type Request struct {
	Path        string
	Size        uint64
	ModTimeSecs int64
}

// Result is a small encoded thumbnail or a per-image failure status.
type Result struct {
	Status   Status
	Format   uint8
	Width    int
	Height   int
	CacheHit bool
	Data     []byte
}

// ImagePreviewRequest asks the helper to decode a large image on the remote
// host and return a bounded, aspect-preserving downscale.
type ImagePreviewRequest struct {
	Path        string
	Size        uint64
	ModTimeSecs int64
	MaxSide     int
}

// ImagePreviewResult is one encoded downscaled image plus its original
// orientation-corrected dimensions.
type ImagePreviewResult struct {
	Status     Status
	Format     uint8
	Width      int
	Height     int
	OrigWidth  int
	OrigHeight int
	Data       []byte
}

// ProbeReadRequest asks the helper to classify and, for text, return up to
// 256 KiB of the file in one remote operation.
type ProbeReadRequest struct {
	Path             string
	Size             uint64
	ModTimeSecs      int64
	AllowCompression bool
}

// ProbeReadResult is the already-decompressed preflight result. Raw is empty
// for binary files and contains at most 256 KiB for text.
type ProbeReadResult struct {
	Status    Status
	Binary    bool
	Truncated bool
	FileSize  uint64
	BytesRead int64
	Raw       []byte
}

// StreamReadRequest asks for a bounded sequential read beginning at Offset.
// ReadToEOF ignores Length and streams to the opened file size. Listing
// identity is verified before and after the read.
type StreamReadRequest struct {
	Path                string
	Size                uint64
	ModTimeSecs         int64
	Offset              uint64
	Length              uint64
	AdaptiveCompression bool
	ReadToEOF           bool
}

// StreamStatusError is a per-request helper status that ended a stream. It
// does not require closing the companion session by itself.
type StreamStatusError struct {
	Status Status
}

// ListDirResult is the complete decoded listing or a per-request failure
// status.
type ListDirResult struct {
	Status  Status
	Entries []DirEntry
}

// VideoProbeRequest asks for lightweight container/codec metadata.
type VideoProbeRequest struct {
	Path        string
	Size        uint64
	ModTimeSecs int64
}

// VideoProbeResult describes compatibility risk and an optional moov byte
// range suitable for local warm-up.
type VideoProbeResult struct {
	Status            Status
	Container         uint8
	CompatibilityRisk bool
	MoovSeparate      bool
	VideoCodec        string
	AudioCodec        string
	MoovOffset        uint64
	MoovLength        uint32
}

func (e *StreamStatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return "helper stream failed: " + e.Status.String()
}

// Session is one running helper process on its own SSH connection.
type Session interface {
	Thumbnail(ctx context.Context, req Request) (Result, error)
	CacheStats(ctx context.Context) (CacheStats, error)
	ClearCache(ctx context.Context) (ClearResult, error)
	// RemoteVersion and RemoteBuildID are the identity reported by the
	// running helper in its hello_ack handshake.
	RemoteVersion() string
	RemoteBuildID() string
	Close() error
}

// CapabilitySession is implemented by helper sessions that can report the
// negotiated HelloAck capability bitmap. Older/fake sessions without it are
// treated as lacking every optional capability.
type CapabilitySession interface {
	Capabilities() uint32
}

// ImagePreviewer is the optional Phase 1 extension. Callers must also check
// that CapabilitySession reports CapImagePreview.
type ImagePreviewer interface {
	ImagePreview(ctx context.Context, req ImagePreviewRequest) (ImagePreviewResult, error)
}

// ProbeReader is the optional Phase 2 text/binary preflight extension.
type ProbeReader interface {
	ProbeRead(ctx context.Context, req ProbeReadRequest) (ProbeReadResult, error)
}

// StreamHandle is one raw sequential helper stream.
type StreamHandle interface {
	io.Reader
	Close() error
	Sum() ([32]byte, bool)
}

// StreamReader is the optional Phase 3 streaming extension. Callers must also
// check for CapStreamRead and Close the returned stream when finished.
type StreamReader interface {
	OpenStream(ctx context.Context, req StreamReadRequest) (StreamHandle, error)
}

// DirLister is the optional Phase 4 streaming directory-listing extension.
type DirLister interface {
	ListDir(ctx context.Context, path string) (ListDirResult, error)
}

// VideoProber is the optional Phase 4 media header probe extension.
type VideoProber interface {
	VideoProbe(ctx context.Context, req VideoProbeRequest) (VideoProbeResult, error)
}

// Provider starts helper sessions and reports the embedded build identity.
type Provider interface {
	BuildID() string
	Version() string
	Available() bool
	Start(ctx context.Context, cfg ConnectConfig) (Session, error)
}

// FatalError marks a protocol, timeout or transport failure that requires
// closing the companion session. Per-image statuses are returned as Result
// values with a nil error and do not disable the helper.
type FatalError struct {
	Err error
}

func (e *FatalError) Error() string {
	if e == nil || e.Err == nil {
		return "thumbnail helper session failed"
	}
	return "thumbnail helper session failed: " + e.Err.Error()
}

func (e *FatalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsFatal reports whether err requires the caller to stop using the session.
func IsFatal(err error) bool {
	if err == nil {
		return false
	}
	var fatal *FatalError
	return errors.As(err, &fatal) || errors.Is(err, context.DeadlineExceeded)
}

// ManifestTarget describes one architecture's embedded helper.
type ManifestTarget struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest describes the embedded helper release.
type Manifest struct {
	Schema       int                       `json:"schema"`
	Version      string                    `json:"version"`
	BuildID      string                    `json:"build_id"`
	Protocol     int                       `json:"protocol"`
	Capabilities []string                  `json:"capabilities"`
	Targets      map[string]ManifestTarget `json:"targets"`
}

// EmbeddedProvider starts the embedded static helper.
type EmbeddedProvider struct {
	manifest     Manifest
	manifestErr  error
	testBinaries map[string][]byte
}

// NewProvider reads and validates the embedded manifest.
func NewProvider() *EmbeddedProvider {
	p := &EmbeddedProvider{}
	raw, err := embeddedAssets.ReadFile("assets/manifest.json")
	if err != nil {
		p.manifestErr = fmt.Errorf("read embedded thumbnail manifest: %w", err)
		return p
	}
	if err := json.Unmarshal(raw, &p.manifest); err != nil {
		p.manifestErr = fmt.Errorf("decode embedded thumbnail manifest: %w", err)
		return p
	}
	if err := p.validateManifest(); err != nil {
		p.manifestErr = err
	}
	return p
}

func (p *EmbeddedProvider) validateManifest() error {
	m := p.manifest
	if m.Schema != 1 || m.Protocol != int(ProtocolVersion) || m.Version == "" || m.BuildID == "" {
		return errors.New("embedded thumbnail manifest has invalid identity")
	}
	caps := make(map[string]bool, len(m.Capabilities))
	for _, c := range m.Capabilities {
		caps[c] = true
	}
	for _, want := range []string{"jpeg", "png", "cache", "cancel", "image_preview", "probe_read", "stream_read", "list_dir", "video_probe"} {
		if !caps[want] {
			return fmt.Errorf("embedded thumbnail manifest lacks capability %q", want)
		}
	}
	buf := make([]byte, 32<<10)
	for _, arch := range []string{"amd64", "arm64"} {
		t, ok := m.Targets[arch]
		if !ok {
			return fmt.Errorf("embedded thumbnail manifest lacks %s target", arch)
		}
		f, err := embeddedAssets.Open("assets/" + t.File)
		if err != nil {
			return fmt.Errorf("read embedded helper for %s: %w", arch, err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("stat embedded helper for %s: %w", arch, err)
		}
		if info.Size() != t.Size || t.Size <= 0 {
			_ = f.Close()
			return fmt.Errorf("embedded helper for %s has size %d, manifest says %d", arch, info.Size(), t.Size)
		}
		h := sha256.New()
		n, err := io.CopyBuffer(h, f, buf)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("hash embedded helper for %s: %w", arch, err)
		}
		if n != t.Size {
			return fmt.Errorf("embedded helper for %s has size %d, manifest says %d", arch, n, t.Size)
		}
		if hex.EncodeToString(h.Sum(nil)) != t.SHA256 {
			return fmt.Errorf("embedded helper for %s digest does not match manifest", arch)
		}
	}
	return nil
}

// BuildID implements Provider.
func (p *EmbeddedProvider) BuildID() string {
	if p == nil || p.manifestErr != nil {
		return ""
	}
	return p.manifest.BuildID
}

// Version implements Provider.
func (p *EmbeddedProvider) Version() string {
	if p == nil || p.manifestErr != nil {
		return ""
	}
	return p.manifest.Version
}

// Available implements Provider.
func (p *EmbeddedProvider) Available() bool {
	return p != nil && p.manifestErr == nil
}

// Manifest returns a copy of the embedded manifest for diagnostics and tests.
func (p *EmbeddedProvider) Manifest() (Manifest, error) {
	if p == nil {
		return Manifest{}, errors.New("nil embedded provider")
	}
	if p.manifestErr != nil {
		return Manifest{}, p.manifestErr
	}
	out := p.manifest
	out.Capabilities = append([]string(nil), p.manifest.Capabilities...)
	out.Targets = make(map[string]ManifestTarget, len(p.manifest.Targets))
	for k, v := range p.manifest.Targets {
		out.Targets[k] = v
	}
	return out, nil
}

func (p *EmbeddedProvider) binaryForArch(arch string) ([]byte, ManifestTarget, error) {
	if p == nil || p.manifestErr != nil {
		if p != nil && p.manifestErr != nil {
			return nil, ManifestTarget{}, p.manifestErr
		}
		return nil, ManifestTarget{}, errors.New("thumbnail helper is unavailable")
	}
	t, ok := p.manifest.Targets[arch]
	if !ok {
		return nil, ManifestTarget{}, fmt.Errorf("thumbnail helper does not support architecture %q", arch)
	}
	if p.testBinaries != nil {
		data, ok := p.testBinaries[arch]
		if !ok {
			return nil, ManifestTarget{}, fmt.Errorf("no test helper for architecture %q", arch)
		}
		return data, t, nil
	}
	data, err := embeddedAssets.ReadFile("assets/" + t.File)
	if err != nil {
		return nil, ManifestTarget{}, err
	}
	return data, t, nil
}

// TargetArch maps uname -m output to the manifest target name.
func TargetArch(machine string) (string, bool) {
	switch machine {
	case "x86_64", "amd64":
		return "amd64", true
	case "aarch64", "arm64":
		return "arm64", true
	default:
		return "", false
	}
}
