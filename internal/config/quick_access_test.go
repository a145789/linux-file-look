package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestDefaultQuickAccessIsEmptyAndIndependent(t *testing.T) {
	cfg := Default()
	if cfg.QuickAccess == nil {
		t.Fatal("Default().QuickAccess is nil, want non-nil empty map")
	}
	if len(cfg.QuickAccess) != 0 {
		t.Fatalf("len(Default().QuickAccess) = %d, want 0", len(cfg.QuickAccess))
	}

	cfg.QuickAccess["p1"] = []string{"/mutated"}
	if again := Default(); len(again.QuickAccess) != 0 {
		t.Fatalf("Default() shares its QuickAccess map between calls: %+v", again.QuickAccess)
	}

	// An empty map is omitted from JSON so configs without pins keep their
	// previous on-disk shape.
	raw, err := json.Marshal(Default())
	if err != nil {
		t.Fatalf("marshal default: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal default: %v", err)
	}
	if _, ok := top["quick_access"]; ok {
		t.Errorf("empty QuickAccess should be omitted from JSON, got: %s", raw)
	}
}

func TestCanonicalQuickAccessPath(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"/", "/", true},
		{"/home/u", "/home/u", true},
		{"/home/u/docs/", "/home/u/docs", true},
		{"  /home/u/docs  ", "/home/u/docs", true},
		{"//home//u///docs", "/home/u/docs", true},
		{"/home/u/./docs/../docs", "/home/u/docs", true},
		{"/home/u/../var", "/home/var", true},
		{"/..", "/", true},
		{"/a/b/.hidden", "/a/b/.hidden", true},
		{"/路径/文档", "/路径/文档", true},
		{"", "", false},
		{"   ", "", false},
		{"relative/path", "", false},
		{"home/u", "", false},
		{".", "", false},
		{"..", "", false},
		{"~", "", false},
		{"~/docs", "", false},
		{"C:\\Users\\me", "", false},
		{"file:///home/u", "", false},
		{"https://example.test/home", "", false},
		{"/home/u\x00/docs", "", false},
		{"\x00/home/u", "", false},
	}
	for _, tc := range cases {
		got, ok := CanonicalQuickAccessPath(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("CanonicalQuickAccessPath(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeQuickAccessCanonicalizesDedupesAndCopies(t *testing.T) {
	in := map[string][]string{
		"p1": {
			"/home/u/docs/",
			" /var/log ",
			"/home/u/docs",     // duplicate after cleaning
			"/home/../var/log", // duplicate after cleaning
			"relative/path",    // invalid: not absolute
			"",                 // invalid: empty
			"   ",              // invalid: blank
			"/bad\x00path",     // invalid: NUL byte
			"/",
			"/a//b/",
			"/c/./d/../e",
			"C:\\Users\\me", // invalid: not POSIX
		},
		"p2": {"/srv/app", "/srv/app/"},
		"p3": {"relative", "", "/x\x00"},
		"":   {"/orphan"},
		"  ": {"/blank-id"},
	}
	snapshot := make(map[string][]string, len(in))
	for k, v := range in {
		snapshot[k] = append([]string(nil), v...)
	}

	n := Normalize(Config{QuickAccess: in})
	want := map[string][]string{
		"p1": {"/home/u/docs", "/var/log", "/", "/a/b", "/c/e"},
		"p2": {"/srv/app"},
	}
	if !reflect.DeepEqual(n.QuickAccess, want) {
		t.Fatalf("Normalize QuickAccess = %#v, want %#v", n.QuickAccess, want)
	}
	if !reflect.DeepEqual(in, snapshot) {
		t.Fatalf("Normalize mutated its input: got %#v, want %#v", in, snapshot)
	}

	// The normalized map and every slice are independent of the input.
	n.QuickAccess["p1"][0] = "/changed"
	n.QuickAccess["p4"] = []string{"/added"}
	delete(n.QuickAccess, "p2")
	if !reflect.DeepEqual(in, snapshot) {
		t.Fatalf("mutating the Normalize result changed the input: got %#v, want %#v", in, snapshot)
	}

	// Normalizing the same input twice yields independent results as well.
	a := Normalize(Config{QuickAccess: in})
	b := Normalize(Config{QuickAccess: in})
	a.QuickAccess["p1"][0] = "/changed-again"
	if b.QuickAccess["p1"][0] != "/home/u/docs" {
		t.Fatalf("two Normalize results share storage: %#v vs %#v", a.QuickAccess, b.QuickAccess)
	}

	// Nil and empty inputs normalize to a non-nil empty map.
	for _, empty := range []map[string][]string{nil, {}} {
		n := Normalize(Config{QuickAccess: empty})
		if n.QuickAccess == nil || len(n.QuickAccess) != 0 {
			t.Errorf("Normalize(%#v).QuickAccess = %#v, want non-nil empty map", empty, n.QuickAccess)
		}
	}
}

func TestQuickAccessSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	want := Default()
	want.LastConnectionID = "p1"
	want.ShowHidden = true
	want.Connections = []Connection{
		{ID: "p1", Name: "alpha", Host: "a.example", Port: 22, Username: "alice", AuthMethod: AuthPassword},
		{ID: "p2", Name: "beta", Host: "b.example", Port: 2222, Username: "bob", AuthMethod: AuthKey, KeyPath: `C:\keys\id_ed25519`},
	}
	want.QuickAccess = map[string][]string{
		"p1": {"/home/u/docs", "/var/log", "/"},
		"p2": {"/srv/app"},
	}

	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("saved config is not valid JSON: %v\n%s", err, raw)
	}
	if string(top["schema_version"]) != "1" {
		t.Errorf("schema_version = %s, want 1 (Quick Access must not break the schema)", top["schema_version"])
	}
	if _, ok := top["quick_access"]; !ok {
		t.Fatalf("saved config missing quick_access: %s", raw)
	}
	var wire map[string][]string
	if err := json.Unmarshal(top["quick_access"], &wire); err != nil {
		t.Fatalf("unmarshal saved quick_access: %v (%s)", err, top["quick_access"])
	}
	if !reflect.DeepEqual(wire, want.QuickAccess) {
		t.Errorf("saved quick_access = %#v, want %#v", wire, want.QuickAccess)
	}
	// Saving pins must not introduce secret fields or credential values.
	for _, forbidden := range []string{`"password":`, `"passphrase":`, `"private_key":`, `"private_key_content":`, `"key_content":`, `"secret":`} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Errorf("saved config contains forbidden secret key %s: %s", forbidden, raw)
		}
	}
	if !bytes.Contains(raw, []byte("id_ed25519")) {
		t.Errorf("existing non-secret connection fields were lost: %s", raw)
	}

	got, msg, err := Load(path)
	if err != nil || msg != "" {
		t.Fatalf("Load = (msg %q, err %v), want empty/nil", msg, err)
	}
	if !reflect.DeepEqual(got.QuickAccess, want.QuickAccess) {
		t.Fatalf("Load QuickAccess = %#v, want %#v", got.QuickAccess, want.QuickAccess)
	}
	if got.SchemaVersion != 1 || got.LastConnectionID != "p1" || !got.ShowHidden {
		t.Errorf("existing fields not preserved: %+v", got)
	}
	if !reflect.DeepEqual(got.Connections, want.Connections) {
		t.Errorf("connections not preserved: %+v, want %+v", got.Connections, want.Connections)
	}

	// The loaded config is independent of the config passed to Save.
	want.QuickAccess["p1"][0] = "/mutated-after-save"
	if got.QuickAccess["p1"][0] != "/home/u/docs" {
		t.Errorf("Load result aliases the caller's QuickAccess: %#v", got.QuickAccess)
	}
}

func TestQuickAccessSaveNormalizesOnDiskWithoutMutatingInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := Default()
	cfg.QuickAccess = map[string][]string{
		"p1": {"/home/u/docs/", "/var/log", "/home/u/docs", "relative", ""},
		"p2": {"not-absolute"},
		"":   {"/orphan"},
	}

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if cfg.QuickAccess["p1"][0] != "/home/u/docs/" || len(cfg.QuickAccess["p1"]) != 5 || len(cfg.QuickAccess) != 3 {
		t.Errorf("Save mutated the caller's QuickAccess: %#v", cfg.QuickAccess)
	}
	got, msg, err := Load(path)
	if err != nil || msg != "" {
		t.Fatalf("Load = (msg %q, err %v)", msg, err)
	}
	want := map[string][]string{"p1": {"/home/u/docs", "/var/log"}}
	if !reflect.DeepEqual(got.QuickAccess, want) {
		t.Errorf("on-disk QuickAccess = %#v, want %#v", got.QuickAccess, want)
	}
}

func TestQuickAccessLegacyConfigWithoutField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
  "schema_version": 1,
  "last_connection_id": "legacy1",
  "show_hidden": true,
  "preview_visible": true,
  "table_columns": {},
  "connections": [
    {"id": "legacy1", "name": "old", "host": "old.example", "port": 22,
     "username": "alice", "auth_method": "password", "remember_secret": false}
  ]
}
`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	cfg, msg, err := Load(path)
	if err != nil || msg != "" {
		t.Fatalf("Load legacy config = (msg %q, err %v), want empty/nil", msg, err)
	}
	if cfg.QuickAccess == nil || len(cfg.QuickAccess) != 0 {
		t.Fatalf("legacy config QuickAccess = %#v, want non-nil empty map", cfg.QuickAccess)
	}
	if !cfg.ShowHidden || cfg.LastConnectionID != "legacy1" || len(cfg.Connections) != 1 {
		t.Errorf("legacy fields not decoded: %+v", cfg)
	}
	if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
		t.Errorf("loading legacy config created backups: %v", names)
	}

	// Saving the migrated config without pins keeps the legacy JSON shape.
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save migrated config: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal saved config: %v", err)
	}
	wantKeys := []string{"connections", "last_connection_id", "preview_visible", "schema_version", "show_hidden", "table_columns"}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Errorf("saved config top-level keys = %v, want legacy shape %v", keys, wantKeys)
	}
}

func TestQuickAccessLoadNullAndCorruptShapes(t *testing.T) {
	t.Run("null becomes an empty map", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(`{"schema_version":1,"quick_access":null}`), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, msg, err := Load(path)
		if err != nil || msg != "" {
			t.Fatalf("Load = (msg %q, err %v), want empty/nil", msg, err)
		}
		if cfg.QuickAccess == nil || len(cfg.QuickAccess) != 0 {
			t.Errorf("QuickAccess = %#v, want non-nil empty map", cfg.QuickAccess)
		}
		if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
			t.Errorf("null quick_access should not be treated as corrupt; files: %v", names)
		}
	})

	t.Run("valid entries are normalized while loading", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		raw := `{"schema_version":1,"quick_access":{"p1":["/b/","/a","/b","relative",""],"p2":["bad"]}}`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, msg, err := Load(path)
		if err != nil || msg != "" {
			t.Fatalf("Load = (msg %q, err %v), want empty/nil", msg, err)
		}
		want := map[string][]string{"p1": {"/b", "/a"}}
		if !reflect.DeepEqual(cfg.QuickAccess, want) {
			t.Errorf("QuickAccess = %#v, want %#v", cfg.QuickAccess, want)
		}
	})

	corrupt := []struct {
		name string
		raw  string
	}{
		{"array instead of object", `{"quick_access":["/home"]}`},
		{"path list is not an array", `{"quick_access":{"p1":"/home"}}`},
		{"path is not a string", `{"quick_access":{"p1":[42]}}`},
		{"malformed trailing data", `{"quick_access":{"p1":["/home"]`},
	}
	for _, tc := range corrupt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, msg, err := Load(path)
			if err != nil {
				t.Fatalf("Load returned unexpected error: %v", err)
			}
			if msg != MsgConfigUnreadable {
				t.Errorf("Load message = %q, want %q", msg, MsgConfigUnreadable)
			}
			if cfg.QuickAccess == nil || len(cfg.QuickAccess) != 0 || len(cfg.Connections) != 0 {
				t.Errorf("corrupt config did not degrade to defaults: %+v", cfg)
			}
			entries := readDirNames(t, dir)
			if len(entries) != 1 || !strings.HasPrefix(entries[0], "config.json.corrupt-") {
				t.Errorf("corrupt config backup files = %v, want only the renamed backup", entries)
			}
		})
	}
}
