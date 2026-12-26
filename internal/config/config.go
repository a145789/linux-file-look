// Package config 负责 Linux File Look 的配置模型、校验与持久化。
//
// 配置只保存非敏感的连接资料和应用偏好。密码、私钥口令与私钥内容
// 绝不进入本包的数据结构或配置文件，由应用层交给系统凭据存储。
// 本包只依赖标准库，不依赖 UI 或 MyGo。
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

const (
	// SchemaVersion 是当前配置文件结构版本。
	SchemaVersion = 1
	// DefaultPort 是 SSH 默认端口。
	DefaultPort = 22

	// AuthPassword 表示使用密码认证。
	AuthPassword = "password"
	// AuthKey 表示使用私钥文件认证。
	AuthKey = "key"

	// MsgConfigUnreadable 是配置文件损坏或无法读取时返回给用户的提示。
	// 提示不包含文件内容或任何秘密。
	MsgConfigUnreadable = "配置无法读取，已使用默认配置"
)

// Config 是 config.json 的应用级配置。
//
// 结构中没有密码、私钥口令、私钥内容等秘密字段；秘密由应用层通过
// SecretKeys 生成固定键名后交给系统凭据存储。
type Config struct {
	SchemaVersion       int             `json:"schema_version"`
	LastConnectionID    string          `json:"last_connection_id"`
	DefaultConnectionID string          `json:"default_connection_id,omitempty"`
	ShowHidden          bool            `json:"show_hidden"`
	PreviewVisible      bool            `json:"preview_visible"`
	TableColumns        json.RawMessage `json:"table_columns"`
	Connections         []Connection    `json:"connections"`
	// QuickAccess maps a saved connection profile ID to the remote
	// directories pinned to the sidebar while that profile is shown. It is
	// non-sensitive navigation state only. Empty maps are omitted from JSON
	// so configs written before the field existed stay byte-compatible.
	QuickAccess map[string][]string `json:"quick_access,omitempty"`
	// Thumbnail optionally overrides the automatic list-thumbnail budget.
	// It is nil by default; the application uses built-in safe defaults.
	Thumbnail *ThumbnailConfig `json:"thumbnail,omitempty"`
	// Updates stores non-sensitive software update preferences. Nil keeps
	// the built-in defaults (auto-check on, silent background install on,
	// prereleases off) without altering legacy config files.
	Updates *UpdateConfig `json:"updates,omitempty"`
	// VideoVolume and VideoMuted persist the user's preferred video preview
	// audio level. Nil VideoVolume keeps the built-in default (0.8).
	VideoVolume *float64 `json:"video_volume,omitempty"`
	VideoMuted  bool     `json:"video_muted,omitempty"`
	// LastDownloadDir remembers the last local folder chosen in the Save dialog.
	LastDownloadDir string `json:"last_download_dir,omitempty"`
	// HelperPromptDismissed hides the Large Icons discovery banner for the optional helper.
	HelperPromptDismissed bool `json:"helper_prompt_dismissed,omitempty"`
}

// UpdateConfig controls automatic and silent application updates.
type UpdateConfig struct {
	AutoCheck    *bool `json:"auto_check,omitempty"`
	SilentUpdate *bool `json:"silent_update,omitempty"`
	Prereleases  bool  `json:"prereleases,omitempty"`
}

// EffectiveUpdateConfig resolves u against the built-in defaults:
// autoCheck=true, silentUpdate=true, prereleases=false.
func EffectiveUpdateConfig(u *UpdateConfig) (autoCheck, silentUpdate, prereleases bool) {
	autoCheck = true
	silentUpdate = true
	if u == nil {
		return autoCheck, silentUpdate, false
	}
	if u.AutoCheck != nil {
		autoCheck = *u.AutoCheck
	}
	if u.SilentUpdate != nil {
		silentUpdate = *u.SilentUpdate
	}
	return autoCheck, silentUpdate, u.Prereleases
}

const (
	// ThumbnailQualityLow uses smaller, faster thumbnails (128 px max side).
	ThumbnailQualityLow = "low"
	// ThumbnailQualityMedium is the default balanced quality (256 px max side).
	ThumbnailQualityMedium = "medium"
	// ThumbnailQualityHigh uses crisper thumbnails (384 px max side).
	ThumbnailQualityHigh = "high"
)

// ThumbnailConfig is the optional non-sensitive automatic thumbnail budget.
// Zero fields mean "use the built-in default". Invalid values are rejected by
// the app layer and replaced with defaults with a logged warning.
type ThumbnailConfig struct {
	Quality         string `json:"quality,omitempty"`
	MaxSide         int    `json:"max_side,omitempty"`
	SourceMaxBytes  int64  `json:"source_max_bytes,omitempty"`
	SourceMaxPixels int64  `json:"source_max_pixels,omitempty"`
	TimeoutMS       int    `json:"timeout_ms,omitempty"`
	CacheMaxBytes   int64  `json:"cache_max_bytes,omitempty"`
	CacheTTLHours   int    `json:"cache_ttl_hours,omitempty"`
	JPEGQuality     int    `json:"jpeg_quality,omitempty"`
}

// ValidThumbnailQuality reports whether q is empty or one of the supported
// thumbnail quality preset names.
func ValidThumbnailQuality(q string) bool {
	switch q {
	case "", ThumbnailQualityLow, ThumbnailQualityMedium, ThumbnailQualityHigh:
		return true
	default:
		return false
	}
}

// NormalizeThumbnailQuality returns the canonical thumbnail quality preset,
// falling back to ThumbnailQualityMedium for empty or unknown values.
func NormalizeThumbnailQuality(q string) string {
	switch q {
	case ThumbnailQualityLow:
		return ThumbnailQualityLow
	case ThumbnailQualityHigh:
		return ThumbnailQualityHigh
	default:
		return ThumbnailQualityMedium
	}
}

// Connection 是一个已保存的 SSH/SFTP 连接资料（不含任何秘密）。
type Connection struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Username       string `json:"username"`
	AuthMethod     string `json:"auth_method"`
	KeyPath        string `json:"key_path,omitempty"`
	StartPath      string `json:"start_path,omitempty"`
	RememberSecret bool   `json:"remember_secret"`
	// ThumbnailsEnabled is the user's explicit opt-in for the optional
	// thumbnail helper on this connection. ThumbnailsBuildID pins the helper
	// build the user consented to; a different build requires reconfirmation.
	ThumbnailsEnabled bool   `json:"thumbnails_enabled,omitempty"`
	ThumbnailsBuildID string `json:"thumbnails_build_id,omitempty"`
}

// Default 返回全新的默认配置。每次调用都返回独立的切片与字节，调用方
// 可以安全修改。
func Default() Config {
	return Config{
		SchemaVersion:    SchemaVersion,
		LastConnectionID: "",
		ShowHidden:       false,
		PreviewVisible:   true,
		TableColumns:     json.RawMessage(`{}`),
		Connections:      []Connection{},
		QuickAccess:      map[string][]string{},
	}
}

// Normalize 返回补齐结构默认值后的副本，不修改入参及其底层数组：
//   - schema_version 非正数时设为 SchemaVersion；
//   - TableColumns 为 nil、空白、JSON null 或空字符串时设为 {}；
//   - Connections 为 nil 时设为非 nil 空切片；
//   - 连接的 Port 为 0 时补为 DefaultPort（22），其他越界值保留给校验报错。
//   - QuickAccess 返回独立深拷贝：丢弃空连接 ID、无效路径与重复项，保留
//     首次出现的顺序；没有固定项的连接不保留键。
//
// ShowHidden 与 PreviewVisible 不会被改动，因为 false 是合法的显式偏好。
// “字段缺失时 preview_visible 默认为 true”只在 Load 反序列化时处理。
func Normalize(cfg Config) Config {
	if cfg.SchemaVersion <= 0 {
		cfg.SchemaVersion = SchemaVersion
	}

	trimmed := bytes.TrimSpace(cfg.TableColumns)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
		trimmed = []byte("{}")
	}
	columns := make(json.RawMessage, len(trimmed))
	copy(columns, trimmed)
	cfg.TableColumns = columns

	conns := make([]Connection, len(cfg.Connections))
	copy(conns, cfg.Connections)
	for i := range conns {
		if conns[i].Port == 0 {
			conns[i].Port = DefaultPort
		}
	}
	cfg.Connections = conns
	cfg.QuickAccess = normalizeQuickAccess(cfg.QuickAccess)
	if cfg.Thumbnail != nil {
		thumb := *cfg.Thumbnail
		cfg.Thumbnail = &thumb
	}
	if cfg.Updates != nil {
		upd := *cfg.Updates
		if upd.AutoCheck != nil {
			v := *upd.AutoCheck
			upd.AutoCheck = &v
		}
		if upd.SilentUpdate != nil {
			v := *upd.SilentUpdate
			upd.SilentUpdate = &v
		}
		cfg.Updates = &upd
	}
	if cfg.VideoVolume != nil {
		v := *cfg.VideoVolume
		cfg.VideoVolume = &v
	}
	return cfg
}

// CanonicalQuickAccessPath 返回 Quick Access 可保存的规范绝对 POSIX 路径。
// 去除首尾空白后必须以 / 开头且不含 NUL 字节；path.Clean 折叠重复斜杠并
// 消解 "." 与 ".." 段。相对路径、空路径和其他协议的写法都无效。
func CanonicalQuickAccessPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.IndexByte(trimmed, 0) >= 0 {
		return "", false
	}
	cleaned := path.Clean(trimmed)
	if !strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// normalizeQuickAccess returns a deep copy of in with canonical, de-duplicated
// paths in first-seen order. Invalid or empty entries and connections with no
// valid paths are dropped. The input map and its slices are never modified.
func normalizeQuickAccess(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for profileID, paths := range in {
		if strings.TrimSpace(profileID) == "" || len(paths) == 0 {
			continue
		}
		cleaned := make([]string, 0, len(paths))
		seen := make(map[string]struct{}, len(paths))
		for _, raw := range paths {
			p, ok := CanonicalQuickAccessPath(raw)
			if !ok {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			cleaned = append(cleaned, p)
		}
		if len(cleaned) == 0 {
			continue
		}
		out[profileID] = cleaned
	}
	return out
}

// ValidateConnection 校验连接资料中的非秘密字段。
//
// Host 与 Username 去除首尾空白后必须非空；Host 只要求非空，接受 IPv6
// 字面量（含方括号形式），地址解析由连接层处理。Port 必须在 1..65535。
// AuthMethod 只能是 AuthPassword 或 AuthKey。私钥认证要求 KeyPath 指向
// 存在、为普通文件且可打开读取的路径（只做打开与立即关闭，不读取/记录
// 内容）。StartPath 可选且不校验。密码/口令等秘密由应用层另行校验，
// 本函数不接收也不检查秘密。
func ValidateConnection(c Connection) error {
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("主机不能为空")
	}
	if strings.TrimSpace(c.Username) == "" {
		return errors.New("用户名不能为空")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("端口必须在 1 到 65535 之间")
	}

	switch c.AuthMethod {
	case AuthPassword:
		return nil
	case AuthKey:
		keyPath := strings.TrimSpace(c.KeyPath)
		if keyPath == "" {
			return errors.New("使用私钥认证时，私钥文件不能为空")
		}
		info, err := os.Stat(keyPath)
		if err != nil {
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return fmt.Errorf("私钥文件不存在：%s", keyPath)
			case errors.Is(err, fs.ErrPermission):
				return fmt.Errorf("没有权限访问私钥文件：%s", keyPath)
			default:
				return fmt.Errorf("无法访问私钥文件：%s", keyPath)
			}
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("私钥文件必须是普通文件：%s", keyPath)
		}
		f, err := os.Open(keyPath)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("私钥文件不可读：%s", keyPath)
			}
			return fmt.Errorf("无法读取私钥文件：%s", keyPath)
		}
		// 仅验证可读，立即关闭；绝不读取或记录文件内容。
		_ = f.Close()
		return nil
	default:
		return fmt.Errorf("认证方式无效：必须是 %q 或 %q", AuthPassword, AuthKey)
	}
}

// randRead 可在测试中替换以验证错误传播；生产环境使用 crypto/rand.Read。
var randRead = rand.Read

// GenerateID 使用 crypto/rand 生成 8 字节随机数并编码为 16 位小写十六进制
// 字符串，用作连接 ID。
func GenerateID() (string, error) {
	var b [8]byte
	if _, err := randRead(b[:]); err != nil {
		return "", fmt.Errorf("生成连接 ID 失败：%w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// DisplayName 返回连接的展示名称：Name 去除首尾空白后非空时使用它，
// 否则返回“用户名@主机”（不附加端口）。
func DisplayName(c Connection) string {
	if name := strings.TrimSpace(c.Name); name != "" {
		return name
	}
	return strings.TrimSpace(c.Username) + "@" + strings.TrimSpace(c.Host)
}

// SecretKeys 返回连接凭据在系统凭据存储中的两个固定键名：
// conn/<id>/password 与 conn/<id>/key_passphrase。键名不含任何秘密。
func SecretKeys(id string) (passwordKey, passphraseKey string) {
	return "conn/" + id + "/password", "conn/" + id + "/key_passphrase"
}
