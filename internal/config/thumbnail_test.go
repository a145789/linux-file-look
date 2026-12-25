package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestThumbnailConfigDefaultsAndRoundTrip(t *testing.T) {
	raw, err := json.Marshal(Default())
	if err != nil {
		t.Fatalf("marshal default: %v", err)
	}
	if strings.Contains(string(raw), "thumbnail") {
		t.Fatalf("default config unexpectedly includes thumbnail fields: %s", raw)
	}
	cfg := Default()
	cfg.Thumbnail = &ThumbnailConfig{
		Quality: ThumbnailQualityHigh,
		MaxSide: 112, SourceMaxBytes: 16 << 20, SourceMaxPixels: 20_000_000,
		TimeoutMS: 1800, CacheMaxBytes: 128 << 20, CacheTTLHours: 72, JPEGQuality: 78,
	}
	cfg.Connections = []Connection{{
		ID: "c1", Name: "srv", Host: "host", Port: 22, Username: "viewer",
		AuthMethod: AuthPassword, ThumbnailsEnabled: true, ThumbnailsBuildID: "build-1",
	}}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, warning, err := Load(path)
	if err != nil || warning != "" {
		t.Fatalf("Load: warning=%q err=%v", warning, err)
	}
	if got.Thumbnail == nil || *got.Thumbnail != *cfg.Thumbnail {
		t.Fatalf("thumbnail config round trip = %+v, want %+v", got.Thumbnail, cfg.Thumbnail)
	}
	if !got.Connections[0].ThumbnailsEnabled || got.Connections[0].ThumbnailsBuildID != "build-1" {
		t.Fatalf("thumbnail connection prefs lost: %+v", got.Connections[0])
	}
}

func TestThumbnailConfigOmittedWhenUnset(t *testing.T) {
	raw := `{"schema_version":1,"connections":[{"id":"c1","name":"s","host":"h","port":22,"username":"u","auth_method":"password","remember_secret":false}]}`
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, warning, err := Load(path)
	if err != nil || warning != "" {
		t.Fatalf("Load legacy: warning=%q err=%v", warning, err)
	}
	if cfg.Thumbnail != nil || cfg.Connections[0].ThumbnailsEnabled || cfg.Connections[0].ThumbnailsBuildID != "" {
		t.Fatalf("legacy config gained thumbnail prefs: %+v", cfg)
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "thumbnail") {
		t.Fatalf("unset thumbnail prefs were serialized: %s", out)
	}
}

func TestNormalizeCopiesThumbnailConfig(t *testing.T) {
	orig := &ThumbnailConfig{MaxSide: 128, JPEGQuality: 80}
	n := Normalize(Config{Thumbnail: orig})
	if n.Thumbnail == orig {
		t.Fatal("Normalize aliased caller's Thumbnail pointer")
	}
	n.Thumbnail.MaxSide = 96
	if orig.MaxSide != 128 {
		t.Fatalf("caller Thumbnail mutated: %+v", orig)
	}
	if !ValidThumbnailQuality("") || !ValidThumbnailQuality(ThumbnailQualityLow) ||
		!ValidThumbnailQuality(ThumbnailQualityMedium) || !ValidThumbnailQuality(ThumbnailQualityHigh) ||
		ValidThumbnailQuality("ultra") {
		t.Fatal("ValidThumbnailQuality returned unexpected result")
	}
	if NormalizeThumbnailQuality("") != ThumbnailQualityMedium ||
		NormalizeThumbnailQuality("unknown") != ThumbnailQualityMedium ||
		NormalizeThumbnailQuality(ThumbnailQualityLow) != ThumbnailQualityLow ||
		NormalizeThumbnailQuality(ThumbnailQualityHigh) != ThumbnailQualityHigh {
		t.Fatal("NormalizeThumbnailQuality returned unexpected result")
	}
}
