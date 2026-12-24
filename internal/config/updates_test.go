package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateConfigDefaultsAndNormalizeCopy(t *testing.T) {
	auto, silent, pre := EffectiveUpdateConfig(nil)
	if !auto || !silent || pre {
		t.Fatalf("EffectiveUpdateConfig(nil) = (%v,%v,%v), want (true,true,false)", auto, silent, pre)
	}

	f := false
	tr := true
	orig := Default()
	orig.Updates = &UpdateConfig{
		AutoCheck:    &f,
		SilentUpdate: &tr,
		Prereleases:  true,
	}
	norm := Normalize(orig)
	if norm.Updates == orig.Updates || norm.Updates.AutoCheck == orig.Updates.AutoCheck || norm.Updates.SilentUpdate == orig.Updates.SilentUpdate {
		t.Fatal("Normalize did not deep-copy UpdateConfig pointers")
	}
	// Mutating normalized copy must not affect original.
	*norm.Updates.AutoCheck = true
	*norm.Updates.SilentUpdate = false
	norm.Updates.Prereleases = false

	auto, silent, pre = EffectiveUpdateConfig(orig.Updates)
	if auto || !silent || !pre {
		t.Fatalf("orig mutated: (%v,%v,%v), want (false,true,true)", auto, silent, pre)
	}

	// Round-trip via Save/Load.
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := Save(p, orig); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, warning, err := Load(p)
	if err != nil || warning != "" {
		t.Fatalf("Load: warning=%q err=%v", warning, err)
	}
	auto, silent, pre = EffectiveUpdateConfig(loaded.Updates)
	if auto || !silent || !pre {
		t.Fatalf("loaded EffectiveUpdateConfig = (%v,%v,%v), want (false,true,true)", auto, silent, pre)
	}

	// Default config omits updates section.
	rawPath := filepath.Join(dir, "default.json")
	if err := Save(rawPath, Default()); err != nil {
		t.Fatalf("Save default: %v", err)
	}
	loadedDefault, _, err := Load(rawPath)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if loadedDefault.Updates != nil {
		t.Fatalf("default Updates = %+v, want nil", loadedDefault.Updates)
	}
	rawBytes, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	if strings.Contains(string(rawBytes), `"updates"`) {
		t.Fatalf("default config unexpectedly serialized updates field")
	}
}
