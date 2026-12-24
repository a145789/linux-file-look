package buildinfo

import "testing"

func TestResolveAndLabels(t *testing.T) {
	origCommit, origDate := Commit, BuildDate
	t.Cleanup(func() {
		Commit = origCommit
		BuildDate = origDate
	})

	Commit = "abcdef1234567890"
	BuildDate = "2026-12-25T02:00:00Z"

	m := Resolve("v0.1.0")
	if m.Version != "0.1.0" {
		t.Fatalf("Version = %q, want 0.1.0", m.Version)
	}
	if m.Commit != "abcdef1" {
		t.Fatalf("Commit = %q, want abcdef1", m.Commit)
	}
	if m.BuildDate != "2026-12-25T02:00:00Z" {
		t.Fatalf("BuildDate = %q", m.BuildDate)
	}
	if got := m.DisplayVersion(); got != "v0.1.0" {
		t.Fatalf("DisplayVersion = %q, want v0.1.0", got)
	}
	if got := m.DetailLabel(); got != "v0.1.0 (abcdef1)" {
		t.Fatalf("DetailLabel = %q, want v0.1.0 (abcdef1)", got)
	}
	if m.ReleasesURL != ReleasesURL || m.ChangelogURL != ChangelogURL {
		t.Fatalf("unexpected URLs: %+v", m)
	}

	dev := Resolve("")
	if dev.DisplayVersion() != "dev" {
		t.Fatalf("empty version DisplayVersion = %q, want dev", dev.DisplayVersion())
	}
}
