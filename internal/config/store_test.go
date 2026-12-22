package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

func requireDefaultConfig(t *testing.T, cfg Config) {
	t.Helper()
	if cfg.SchemaVersion != 1 || cfg.LastConnectionID != "" || cfg.ShowHidden || !cfg.PreviewVisible {
		t.Fatalf("config is not default: %+v", cfg)
	}
	if string(cfg.TableColumns) != "{}" {
		t.Errorf("TableColumns = %q, want {}", cfg.TableColumns)
	}
	if cfg.Connections == nil || len(cfg.Connections) != 0 {
		t.Errorf("Connections = %#v (nil=%v), want non-nil empty slice", cfg.Connections, cfg.Connections == nil)
	}
}

func jsonEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		t.Fatalf("unmarshal %q: %v", a, err)
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		t.Fatalf("unmarshal %q: %v", b, err)
	}
	return reflect.DeepEqual(va, vb)
}

func requireConfigEqual(t *testing.T, want, got Config) {
	t.Helper()
	want = Normalize(want)
	if got.SchemaVersion != want.SchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, want.SchemaVersion)
	}
	if got.LastConnectionID != want.LastConnectionID {
		t.Errorf("LastConnectionID = %q, want %q", got.LastConnectionID, want.LastConnectionID)
	}
	if got.ShowHidden != want.ShowHidden {
		t.Errorf("ShowHidden = %v, want %v", got.ShowHidden, want.ShowHidden)
	}
	if got.PreviewVisible != want.PreviewVisible {
		t.Errorf("PreviewVisible = %v, want %v", got.PreviewVisible, want.PreviewVisible)
	}
	if !jsonEqual(t, want.TableColumns, got.TableColumns) {
		t.Errorf("TableColumns = %s, want JSON-equivalent to %s", got.TableColumns, want.TableColumns)
	}
	if !reflect.DeepEqual(got.Connections, want.Connections) {
		t.Errorf("Connections = %+v, want %+v", got.Connections, want.Connections)
	}
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func withFixedClock(t *testing.T, fixed time.Time) {
	t.Helper()
	old := timeNow
	timeNow = func() time.Time { return fixed }
	t.Cleanup(func() { timeNow = old })
}

func TestSaveLoadRoundTrip(t *testing.T) {
	const secretMarker = "PLAINTEXT_SECRET_MARKER_5d2f"
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	columns := json.RawMessage(`{"columns":[{"id":"name","width":220},{"id":"size","width":90}],"frozen":["name"]}`)
	want := Config{
		SchemaVersion:    1,
		LastConnectionID: "a1b2c3d4e5f60708",
		ShowHidden:       true,
		PreviewVisible:   false,
		TableColumns:     columns,
		Connections: []Connection{
			{
				ID: "a1b2c3d4e5f60708", Name: "my-server", Host: "192.168.1.10", Port: 22,
				Username: "viewer", AuthMethod: AuthKey, KeyPath: `C:\Users\me\.ssh\id_ed25519`,
				StartPath: "/var/log", RememberSecret: true,
			},
			{
				ID: "0011223344556677", Name: "", Host: "example.com", Port: 2222,
				Username: "guest", AuthMethod: AuthPassword, RememberSecret: false,
			},
		},
	}

	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if !bytes.HasPrefix(raw, []byte("{\n  \"schema_version\": 1,")) {
		t.Errorf("saved file is not indented with two spaces: %s", raw)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Errorf("saved file does not end with a newline")
	}
	if bytes.Contains(raw, []byte(secretMarker)) {
		t.Errorf("saved config contains secret marker")
	}

	got, msg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if msg != "" {
		t.Errorf("Load message = %q, want empty", msg)
	}
	requireConfigEqual(t, want, got)

	// Inspect the on-disk JSON shape and make sure no secret fields exist.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal saved file: %v", err)
	}
	wantTop := []string{"connections", "last_connection_id", "preview_visible", "schema_version", "show_hidden", "table_columns"}
	if keys := sortedKeys(top); !reflect.DeepEqual(keys, wantTop) {
		t.Errorf("top-level JSON keys = %v, want %v", keys, wantTop)
	}

	var wire []map[string]json.RawMessage
	if err := json.Unmarshal(top["connections"], &wire); err != nil {
		t.Fatalf("unmarshal saved connections: %v", err)
	}
	if len(wire) != 2 {
		t.Fatalf("len(saved connections) = %d, want 2", len(wire))
	}
	wantKeyConn := []string{"auth_method", "host", "id", "key_path", "name", "port", "remember_secret", "start_path", "username"}
	if keys := sortedKeys(wire[0]); !reflect.DeepEqual(keys, wantKeyConn) {
		t.Errorf("key connection JSON keys = %v, want %v", keys, wantKeyConn)
	}
	wantPasswordConn := []string{"auth_method", "host", "id", "name", "port", "remember_secret", "username"}
	if keys := sortedKeys(wire[1]); !reflect.DeepEqual(keys, wantPasswordConn) {
		t.Errorf("password connection JSON keys = %v, want %v", keys, wantPasswordConn)
	}
	if string(wire[0]["port"]) != "22" || string(wire[1]["port"]) != "2222" {
		t.Errorf("serialized ports = %s, %s; want 22, 2222", wire[0]["port"], wire[1]["port"])
	}
	if string(wire[1]["remember_secret"]) != "false" {
		t.Errorf("remember_secret for unremembered connection = %s, want explicit false", wire[1]["remember_secret"])
	}
	if _, ok := wire[1]["key_path"]; ok {
		t.Error("empty key_path was serialized instead of omitted")
	}
	if _, ok := wire[1]["start_path"]; ok {
		t.Error("empty start_path was serialized instead of omitted")
	}
	for _, forbidden := range []string{"password", "passphrase", "private_key", "private_key_content", "key_content", "secret"} {
		for i, c := range wire {
			if _, ok := c[forbidden]; ok {
				t.Errorf("connection %d JSON contains forbidden secret key %q", i, forbidden)
			}
		}
		if _, ok := top[forbidden]; ok {
			t.Errorf("top-level JSON contains forbidden secret key %q", forbidden)
		}
	}
	if _, ok := wire[0]["remember_secret"]; !ok {
		t.Error("remember_secret missing from key connection")
	}

	// The source config's raw bytes were not aliased or modified by Save.
	if string(columns) != `{"columns":[{"id":"name","width":220},{"id":"size","width":90}],"frozen":["name"]}` {
		t.Errorf("Save mutated caller's TableColumns: %s", columns)
	}
	if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
		t.Errorf("directory contains leftover files: %v", names)
	}
}

func TestLoadMissingFile(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{
		filepath.Join(dir, "config.json"),
		filepath.Join(dir, "not-created", "deeper", "config.json"),
	} {
		cfg, msg, err := Load(path)
		if err != nil || msg != "" {
			t.Fatalf("Load(%q) = (msg %q, err %v), want empty message and nil error", path, msg, err)
		}
		requireDefaultConfig(t, cfg)
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("Load created %q (stat err %v)", path, statErr)
		}
	}
	if names := readDirNames(t, dir); len(names) != 0 {
		t.Errorf("Load missing file created entries: %v", names)
	}
}

func TestLoadDefaultsAndPartialConfig(t *testing.T) {
	cases := []struct {
		name  string
		raw   string
		check func(t *testing.T, cfg Config)
	}{
		{
			name: "empty object yields defaults",
			raw:  `{}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
		{
			name: "missing preview_visible defaults to true",
			raw: `{
				"schema_version": 1,
				"last_connection_id": "a1b2c3d4",
				"show_hidden": true,
				"table_columns": {"order": ["name", "size"]},
				"connections": [
					{"id": "a1b2c3d4", "name": "my-server", "host": "192.168.1.10", "port": 2222,
					 "username": "viewer", "auth_method": "key", "key_path": "C:\\Users\\me\\.ssh\\id_ed25519",
					 "start_path": "/var/log", "remember_secret": true}
				]
			}`,
			check: func(t *testing.T, cfg Config) {
				if !cfg.PreviewVisible {
					t.Error("PreviewVisible = false when preview_visible was absent, want true")
				}
				if !cfg.ShowHidden {
					t.Error("ShowHidden = false, want true")
				}
				if cfg.LastConnectionID != "a1b2c3d4" {
					t.Errorf("LastConnectionID = %q, want a1b2c3d4", cfg.LastConnectionID)
				}
				if cfg.SchemaVersion != 1 {
					t.Errorf("SchemaVersion = %d, want 1", cfg.SchemaVersion)
				}
				if !jsonEqual(t, cfg.TableColumns, json.RawMessage(`{"order":["name","size"]}`)) {
					t.Errorf("TableColumns = %s, want order [name,size]", cfg.TableColumns)
				}
				if len(cfg.Connections) != 1 {
					t.Fatalf("len(Connections) = %d, want 1", len(cfg.Connections))
				}
				c := cfg.Connections[0]
				if c.Name != "my-server" || c.Host != "192.168.1.10" || c.Port != 2222 || c.Username != "viewer" ||
					c.AuthMethod != AuthKey || c.KeyPath != `C:\Users\me\.ssh\id_ed25519` || c.StartPath != "/var/log" ||
					!c.RememberSecret {
					t.Errorf("connection not decoded faithfully: %+v", c)
				}
			},
		},
		{
			name: "explicit preview_visible false is preserved",
			raw:  `{"schema_version":1,"preview_visible":false,"show_hidden":true}`,
			check: func(t *testing.T, cfg Config) {
				if cfg.PreviewVisible {
					t.Error("PreviewVisible = true, want explicit false preserved")
				}
				if !cfg.ShowHidden {
					t.Error("ShowHidden = false, want true")
				}
				if cfg.SchemaVersion != 1 {
					t.Errorf("SchemaVersion = %d, want 1", cfg.SchemaVersion)
				}
				if string(cfg.TableColumns) != "{}" {
					t.Errorf("TableColumns = %q, want {}", cfg.TableColumns)
				}
				if cfg.Connections == nil || len(cfg.Connections) != 0 {
					t.Errorf("Connections = %#v, want non-nil empty", cfg.Connections)
				}
			},
		},
		{
			name: "explicit preview_visible true is preserved",
			raw:  `{"preview_visible":true,"show_hidden":false}`,
			check: func(t *testing.T, cfg Config) {
				if !cfg.PreviewVisible || cfg.ShowHidden {
					t.Errorf("PreviewVisible=%v ShowHidden=%v, want true/false", cfg.PreviewVisible, cfg.ShowHidden)
				}
			},
		},
		{
			name: "null booleans leave defaults",
			raw:  `{"preview_visible":null,"show_hidden":null}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
		{
			name: "schema_version 0 becomes 1",
			raw:  `{"schema_version":0,"preview_visible":false}`,
			check: func(t *testing.T, cfg Config) {
				if cfg.SchemaVersion != 1 {
					t.Errorf("SchemaVersion = %d, want 1", cfg.SchemaVersion)
				}
				if cfg.PreviewVisible {
					t.Error("PreviewVisible = true, want explicit false preserved")
				}
			},
		},
		{
			name: "null table_columns and connections normalized",
			raw:  `{"table_columns":null,"connections":null}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
		{
			name: "empty JSON string table_columns normalized",
			raw:  `{"table_columns":""}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
		{
			name: "empty table_columns object and connections array",
			raw:  `{"table_columns":{},"connections":[]}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
		{
			name: "connection port zero becomes 22",
			raw:  `{"connections":[{"id":"x","host":"h","username":"u","auth_method":"password","port":0}]}`,
			check: func(t *testing.T, cfg Config) {
				if !cfg.PreviewVisible {
					t.Error("PreviewVisible = false, want default true")
				}
				if len(cfg.Connections) != 1 || cfg.Connections[0].Port != 22 {
					t.Fatalf("Connections = %+v, want one connection with port 22", cfg.Connections)
				}
			},
		},
		{
			name: "connection missing port becomes 22",
			raw:  `{"connections":[{"id":"x","host":"h","username":"u","auth_method":"password"}]}`,
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Connections) != 1 || cfg.Connections[0].Port != 22 {
					t.Fatalf("Connections = %+v, want one connection with port 22", cfg.Connections)
				}
			},
		},
		{
			name: "explicit connection port preserved",
			raw:  `{"connections":[{"id":"x","host":"h","username":"u","auth_method":"password","port":2200}]}`,
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Connections) != 1 || cfg.Connections[0].Port != 2200 {
					t.Fatalf("Connections = %+v, want port 2200", cfg.Connections)
				}
			},
		},
		{
			name: "unknown fields are ignored",
			raw:  `{"schema_version":1,"future_field":{"a":1},"connections":[]}`,
			check: func(t *testing.T, cfg Config) {
				requireDefaultConfig(t, cfg)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}

			cfg, msg, err := Load(path)
			if err != nil {
				t.Fatalf("Load valid config: %v", err)
			}
			if msg != "" {
				t.Errorf("Load valid config message = %q, want empty", msg)
			}
			tc.check(t, cfg)

			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read config after Load: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Error("Load modified a valid config file")
			}
			if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
				t.Errorf("Load of valid config left extra files: %v", names)
			}
		})
	}
}

func TestLoadCorruptJSON(t *testing.T) {
	const marker = "CORRUPT_SECRET_MARKER_9f3a"
	cases := []struct {
		name string
		raw  string
	}{
		{"truncated object", `{"schema_version":1,"connections":[` + marker},
		{"garbage text", "this is not json " + marker},
		{"empty file", ""},
		{"whitespace only", " \n\t\r\n "},
		{"top-level null", "null"},
		{"top-level array", `[{"schema_version":1}]`},
		{"top-level string", `"` + marker + `"`},
		{"wrong field type", `{"connections":[{"id":"x","port":"22"}],"password":"` + marker + `"}`},
		{"wrong top-level type", `{"schema_version":"one"}`},
		{"trailing garbage", `{"schema_version":1} {"schema_version":2}`},
		{"trailing non-whitespace", `{}` + marker},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			original := []byte(tc.raw)
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatalf("write corrupt fixture: %v", err)
			}

			cfg, msg, err := Load(path)
			if err != nil {
				t.Fatalf("Load corrupt config returned error %v, want nil after degradation", err)
			}
			if msg != "配置无法读取，已使用默认配置" {
				t.Errorf("message = %q, want exact %q", msg, "配置无法读取，已使用默认配置")
			}
			if MsgConfigUnreadable != "配置无法读取，已使用默认配置" {
				t.Errorf("MsgConfigUnreadable = %q, want exact specification text", MsgConfigUnreadable)
			}
			if strings.Contains(msg, marker) || strings.Contains(msg, "connections") {
				t.Errorf("message leaks corrupt file content: %q", msg)
			}
			requireDefaultConfig(t, cfg)

			entries := readDirNames(t, dir)
			var backups []string
			for _, name := range entries {
				if strings.HasPrefix(name, "config.json.corrupt-") {
					backups = append(backups, name)
				} else {
					t.Errorf("unexpected entry in config dir: %q", name)
				}
			}
			if len(backups) != 1 {
				t.Fatalf("backup files = %v, want exactly one config.json.corrupt-*", backups)
			}
			backupBytes, err := os.ReadFile(filepath.Join(dir, backups[0]))
			if err != nil {
				t.Fatalf("read backup: %v", err)
			}
			if !bytes.Equal(backupBytes, original) {
				t.Errorf("backup content = %q, want original bytes %q", backupBytes, original)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("corrupt original still exists at %s (stat err %v)", path, statErr)
			}

			// After quarantine the next Load behaves like a clean first run.
			cfg2, msg2, err2 := Load(path)
			if err2 != nil || msg2 != "" {
				t.Fatalf("second Load = (msg %q, err %v), want empty message and nil error", msg2, err2)
			}
			requireDefaultConfig(t, cfg2)
			if entries2 := readDirNames(t, dir); len(entries2) != 1 {
				t.Errorf("second Load changed directory entries: %v", entries2)
			}
		})
	}
}

func TestCorruptBackupNamingCollisionAndFallback(t *testing.T) {
	fixed := time.Date(2026, 12, 20, 12, 0, 0, 123456789, time.UTC)
	baseName := "config.json.corrupt-" + fixed.Format(backupStampLayout)

	t.Run("timestamp format and collision suffix", func(t *testing.T) {
		withFixedClock(t, fixed)
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		base := filepath.Join(dir, baseName)
		const oldBackup = "pre-existing backup must survive"
		if err := os.WriteFile(base, []byte(oldBackup), 0o600); err != nil {
			t.Fatalf("seed existing backup: %v", err)
		}
		corrupt := []byte(`{"broken":`)
		if err := os.WriteFile(path, corrupt, 0o600); err != nil {
			t.Fatalf("write corrupt config: %v", err)
		}

		cfg, msg, err := Load(path)
		if err != nil || msg != MsgConfigUnreadable {
			t.Fatalf("Load = (msg %q, err %v), want degraded config", msg, err)
		}
		requireDefaultConfig(t, cfg)

		kept, err := os.ReadFile(base)
		if err != nil || string(kept) != oldBackup {
			t.Errorf("existing backup was overwritten: %q (err %v)", kept, err)
		}
		suffixed := base + "-1"
		if strings.HasSuffix(base, "-1") {
			t.Fatalf("unexpected base name %q", baseName)
		}
		got, err := os.ReadFile(suffixed)
		if err != nil {
			t.Fatalf("read suffixed backup %s: %v", suffixed, err)
		}
		if !bytes.Equal(got, corrupt) {
			t.Errorf("suffixed backup = %q, want %q", got, corrupt)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("corrupt original still present: %v", statErr)
		}
	})

	t.Run("falls back to copy when rename fails", func(t *testing.T) {
		withFixedClock(t, fixed)
		oldRename := renameFile
		renameFile = func(string, string) error { return errors.New("simulated rename failure") }
		t.Cleanup(func() { renameFile = oldRename })

		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		corrupt := []byte(`{"still":"corrupt"`) // missing closing brace
		if err := os.WriteFile(path, corrupt, 0o600); err != nil {
			t.Fatalf("write corrupt config: %v", err)
		}
		cfg, msg, err := Load(path)
		if err != nil || msg != MsgConfigUnreadable {
			t.Fatalf("Load = (msg %q, err %v), want degraded config", msg, err)
		}
		requireDefaultConfig(t, cfg)

		backup := filepath.Join(dir, baseName)
		got, err := os.ReadFile(backup)
		if err != nil {
			t.Fatalf("read fallback backup: %v", err)
		}
		if !bytes.Equal(got, corrupt) {
			t.Errorf("fallback backup = %q, want %q", got, corrupt)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("corrupt original still present after fallback copy: %v", statErr)
		}
		if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{baseName}) {
			t.Errorf("directory entries = %v, want only %s", names, baseName)
		}
	})

	t.Run("backup failure still degrades safely", func(t *testing.T) {
		withFixedClock(t, fixed)
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		base := filepath.Join(dir, baseName)
		// Occupy every candidate backup name (base, base-1 … base-99) with directories.
		for i := 0; i < 100; i++ {
			candidate := base
			if i > 0 {
				candidate = fmt.Sprintf("%s-%d", base, i)
			}
			if err := os.Mkdir(candidate, 0o700); err != nil {
				t.Fatalf("occupy backup name %s: %v", candidate, err)
			}
		}
		corrupt := []byte(`{"cannot":"parse"`)
		if err := os.WriteFile(path, corrupt, 0o600); err != nil {
			t.Fatalf("write corrupt config: %v", err)
		}

		cfg, msg, err := Load(path)
		if err != nil {
			t.Fatalf("Load returned error %v on backup failure, want nil", err)
		}
		if msg != MsgConfigUnreadable {
			t.Errorf("message = %q, want %q", msg, MsgConfigUnreadable)
		}
		requireDefaultConfig(t, cfg)

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("corrupt original should remain when backup fails: %v", err)
		}
		if !bytes.Equal(got, corrupt) {
			t.Errorf("original bytes = %q, want %q", got, corrupt)
		}
		if entries := readDirNames(t, dir); len(entries) != 101 {
			t.Errorf("directory entries = %d, want 101 (100 occupied candidates + original)", len(entries))
		}
	})
}

func TestLoadReadError(t *testing.T) {
	dir := t.TempDir()
	cfg, msg, err := Load(dir)
	if err == nil {
		t.Fatal("Load(directory) returned nil error, want read error")
	}
	if msg != MsgConfigUnreadable {
		t.Errorf("message = %q, want %q", msg, MsgConfigUnreadable)
	}
	requireDefaultConfig(t, cfg)
	if entries := readDirNames(t, dir); len(entries) != 0 {
		t.Errorf("Load read error created entries: %v", entries)
	}
	info, statErr := os.Stat(dir)
	if statErr != nil || !info.IsDir() {
		t.Errorf("Load altered the directory that caused the read error: %v", statErr)
	}
}

func TestSaveOverwriteIsCompleteAndCleansTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	first := Default()
	first.LastConnectionID = "old-server-marker-6b1f"
	first.Connections = []Connection{{
		ID: "old", Name: "OLD_SERVER_MARKER", Host: "old.example", Port: 22,
		Username: "olduser", AuthMethod: AuthPassword,
	}}
	if err := Save(path, first); err != nil {
		t.Fatalf("first Save: %v", err)
	}
	firstBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read first save: %v", err)
	}
	if !bytes.Contains(firstBytes, []byte("OLD_SERVER_MARKER")) {
		t.Fatalf("first save missing expected marker: %s", firstBytes)
	}

	second := Default()
	second.LastConnectionID = "new-id"
	second.ShowHidden = true
	second.TableColumns = json.RawMessage(`{"order":["name","modified"]}`)
	second.Connections = []Connection{{
		ID: "new", Name: "NEW_SERVER", Host: "new.example", Port: 2222,
		Username: "newuser", AuthMethod: AuthKey, KeyPath: `C:\keys\id_ed25519`,
		StartPath: "/srv", RememberSecret: true,
	}}
	if err := Save(path, second); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	secondBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read second save: %v", err)
	}
	if bytes.Contains(secondBytes, []byte("OLD_SERVER_MARKER")) || bytes.Contains(secondBytes, []byte("old-server-marker-6b1f")) {
		t.Errorf("overwritten config still contains old content: %s", secondBytes)
	}
	if !json.Valid(secondBytes) {
		t.Fatalf("overwritten config is not valid JSON: %s", secondBytes)
	}
	got, msg, err := Load(path)
	if err != nil || msg != "" {
		t.Fatalf("Load after overwrite = (msg %q, err %v)", msg, err)
	}
	requireConfigEqual(t, second, got)
	if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
		t.Errorf("temp files not cleaned up: %v", names)
	}
}

func TestSaveRejectsInvalidTableColumnsWithoutTouchingTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := Save(path, Default()); err != nil {
		t.Fatalf("baseline Save: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}

	bad := Default()
	bad.TableColumns = json.RawMessage(`{"order":`)
	if err := Save(path, bad); err == nil {
		t.Fatal("Save with invalid TableColumns JSON succeeded, want error")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after failed Save: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("failed Save modified existing config file")
	}
	if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
		t.Errorf("failed Save left temp files: %v", names)
	}
}

func TestSaveFailurePreservesExistingTargetAndCleansTemp(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "occupied-by-directory")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := Save(target, Default()); err == nil {
		t.Fatal("Save over an existing directory succeeded, want rename failure")
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		t.Fatalf("existing target directory was damaged: info=%v err=%v", info, err)
	}
	if names := readDirNames(t, base); !reflect.DeepEqual(names, []string{"occupied-by-directory"}) {
		t.Errorf("failed Save left temp files or removed target: %v", names)
	}
}

func TestSaveUsesRenameFileHook(t *testing.T) {
	t.Run("successful save goes through the hook", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		oldRename := renameFile
		t.Cleanup(func() { renameFile = oldRename })

		var calls int
		var from, to string
		renameFile = func(src, dst string) error {
			calls++
			from, to = src, dst
			return os.Rename(src, dst)
		}
		if err := Save(path, Default()); err != nil {
			t.Fatalf("Save: %v", err)
		}
		if calls != 1 {
			t.Fatalf("renameFile calls = %d, want 1", calls)
		}
		if to != path {
			t.Errorf("renameFile destination = %q, want %q", to, path)
		}
		if filepath.Dir(from) != dir || from == path {
			t.Errorf("renameFile source = %q, want a temp file in %q", from, dir)
		}
		if !strings.HasPrefix(filepath.Base(from), ".lfl-config-") || !strings.HasSuffix(from, ".tmp") {
			t.Errorf("renameFile source = %q, want .lfl-config-*.tmp", from)
		}
		if _, err := os.Stat(from); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("temp file %q still exists after Save: %v", from, err)
		}
		if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
			t.Errorf("directory entries = %v, want only config.json", names)
		}
		got, msg, err := Load(path)
		if err != nil || msg != "" {
			t.Fatalf("Load saved config = (msg %q, err %v)", msg, err)
		}
		requireDefaultConfig(t, got)
	})

	t.Run("injected rename failure preserves target and removes temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		original := []byte("{\"schema_version\":1,\"show_hidden\":true,\"preview_visible\":true,\"table_columns\":{},\"connections\":[]}\n")
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatalf("seed config: %v", err)
		}

		oldRename := renameFile
		t.Cleanup(func() { renameFile = oldRename })
		renameErr := errors.New("injected rename failure")
		var calls int
		var from, to string
		renameFile = func(src, dst string) error {
			calls++
			from, to = src, dst
			return renameErr
		}

		replacement := Default()
		replacement.ShowHidden = false
		replacement.LastConnectionID = "changed-should-not-be-written"
		err := Save(path, replacement)
		if err == nil {
			t.Fatal("Save succeeded despite injected rename failure")
		}
		if !errors.Is(err, renameErr) {
			t.Fatalf("Save error = %v, want wrapping injected rename failure", err)
		}
		if calls != 1 || to != path || filepath.Dir(from) != dir {
			t.Fatalf("renameFile call = (%q -> %q) x%d, want temp in %q -> %q", from, to, calls, dir, path)
		}
		after, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read config after failed save: %v", readErr)
		}
		if !bytes.Equal(after, original) {
			t.Fatalf("failed Save changed existing target: %q, want %q", after, original)
		}
		if _, statErr := os.Stat(from); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("temp file %q was not removed after failed rename: %v", from, statErr)
		}
		if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"config.json"}) {
			t.Errorf("directory entries after failed Save = %v, want only config.json", names)
		}
	})
}

func TestSaveRejectsEmptyPath(t *testing.T) {
	for _, path := range []string{"", "   ", "\t\n"} {
		if err := Save(path, Default()); err == nil {
			t.Errorf("Save(%q) succeeded, want error", path)
		}
	}
}

func TestSaveNormalizesWhilePreservingExplicitPreferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	conns := []Connection{{ID: "c1", Host: "h", Username: "u", AuthMethod: AuthPassword, Port: 0}}
	cfg := Config{PreviewVisible: false, Connections: conns}

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if conns[0].Port != 0 {
		t.Errorf("Save mutated caller's connection slice: port = %d", conns[0].Port)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal saved file: %v", err)
	}
	if string(top["schema_version"]) != "1" {
		t.Errorf("written schema_version = %s, want 1", top["schema_version"])
	}
	if string(top["preview_visible"]) != "false" {
		t.Errorf("written preview_visible = %s, want explicit false", top["preview_visible"])
	}
	if strings.TrimSpace(string(top["table_columns"])) != "{}" {
		t.Errorf("written table_columns = %s, want {}", top["table_columns"])
	}
	var wireConns []map[string]json.RawMessage
	if err := json.Unmarshal(top["connections"], &wireConns); err != nil {
		t.Fatalf("unmarshal written connections: %v", err)
	}
	if len(wireConns) != 1 || string(wireConns[0]["port"]) != "22" {
		t.Errorf("written connections = %s, want one connection with port 22", top["connections"])
	}

	got, msg, err := Load(path)
	if err != nil || msg != "" {
		t.Fatalf("Load = (msg %q, err %v)", msg, err)
	}
	if got.PreviewVisible {
		t.Error("Load returned PreviewVisible = true, want saved explicit false")
	}
	if got.SchemaVersion != 1 || !jsonEqual(t, got.TableColumns, json.RawMessage(`{}`)) {
		t.Errorf("normalized fields wrong: schema=%d columns=%s", got.SchemaVersion, got.TableColumns)
	}
	if len(got.Connections) != 1 || got.Connections[0].Port != 22 {
		t.Errorf("normalized connections = %+v, want one with port 22", got.Connections)
	}

	// nil Connections must serialize as [] rather than null.
	emptyPath := filepath.Join(dir, "empty.json")
	if err := Save(emptyPath, Config{PreviewVisible: true, Connections: nil}); err != nil {
		t.Fatalf("Save nil connections: %v", err)
	}
	emptyRaw, err := os.ReadFile(emptyPath)
	if err != nil {
		t.Fatalf("read empty.json: %v", err)
	}
	var emptyTop map[string]json.RawMessage
	if err := json.Unmarshal(emptyRaw, &emptyTop); err != nil {
		t.Fatalf("unmarshal empty.json: %v", err)
	}
	if strings.TrimSpace(string(emptyTop["connections"])) != "[]" {
		t.Errorf("nil Connections serialized as %s, want []", emptyTop["connections"])
	}
	if strings.TrimSpace(string(emptyTop["table_columns"])) != "{}" {
		t.Errorf("nil TableColumns serialized as %s, want {}", emptyTop["table_columns"])
	}
}

func TestSaveCreatesParentDirectories(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "profile", "nested", "config.json")
	if err := Save(target, Default()); err != nil {
		t.Fatalf("Save into missing nested dirs: %v", err)
	}
	got, msg, err := Load(target)
	if err != nil || msg != "" {
		t.Fatalf("Load nested config = (msg %q, err %v)", msg, err)
	}
	requireDefaultConfig(t, got)

	if runtime.GOOS != "windows" {
		for _, dir := range []string{filepath.Join(base, "profile"), filepath.Join(base, "profile", "nested")} {
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("stat %s: %v", dir, err)
			}
			if perm := info.Mode().Perm(); perm != 0o700 {
				t.Errorf("dir %s perm = %04o, want 0700", dir, perm)
			}
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat config: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("config file perm = %04o, want 0600", perm)
		}
	}
	if names := readDirNames(t, filepath.Join(base, "profile", "nested")); !reflect.DeepEqual(names, []string{"config.json"}) {
		t.Errorf("nested config dir has unexpected entries: %v", names)
	}
}

func TestSecretsNeverPersistedAndLegacySecretFieldsDropped(t *testing.T) {
	const marker = "PLAINTEXT_SECRET_MARKER_a44c"
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "legacy.json")
	legacy := `{
  "schema_version": 1,
  "last_connection_id": "legacy1",
  "show_hidden": true,
  "preview_visible": true,
  "table_columns": {"order": ["name"]},
  "connections": [{
    "id": "legacy1",
    "name": "legacy",
    "host": "legacy.example",
    "port": 22,
    "username": "viewer",
    "auth_method": "key",
    "key_path": "C:\\keys\\id_ed25519",
    "start_path": "/srv",
    "remember_secret": true,
    "password": "` + marker + `_pw",
    "passphrase": "` + marker + `_pp",
    "private_key": "` + marker + `_key",
    "private_key_content": "` + marker + `_keycontent",
    "secret": "` + marker + `_secret"
  }],
  "password": "` + marker + `_top"
}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy fixture: %v", err)
	}

	cfg, msg, err := Load(legacyPath)
	if err != nil || msg != "" {
		t.Fatalf("Load legacy valid JSON = (msg %q, err %v), want success ignoring unknown fields", msg, err)
	}
	if len(cfg.Connections) != 1 {
		t.Fatalf("len(Connections) = %d, want 1", len(cfg.Connections))
	}
	if cfg.Connections[0].Name != "legacy" || cfg.Connections[0].KeyPath != `C:\keys\id_ed25519` {
		t.Errorf("known fields not decoded: %+v", cfg.Connections[0])
	}
	if !cfg.ShowHidden || !cfg.PreviewVisible || cfg.LastConnectionID != "legacy1" {
		t.Errorf("preferences not decoded: %+v", cfg)
	}
	// A valid JSON file is not treated as corrupt even though it carries unknown fields.
	if names := readDirNames(t, dir); !reflect.DeepEqual(names, []string{"legacy.json"}) {
		t.Errorf("Load of valid JSON with unknown fields created backups: %v", names)
	}

	cleanPath := filepath.Join(dir, "config.json")
	if err := Save(cleanPath, cfg); err != nil {
		t.Fatalf("Save cleaned config: %v", err)
	}
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if bytes.Contains(raw, []byte(marker)) {
		t.Fatalf("saved config contains secret marker: %s", raw)
	}
	for _, forbidden := range []string{`"password"`, `"passphrase"`, `"private_key"`, `"private_key_content"`, `"secret"`, `"key_content"`} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Errorf("saved config contains forbidden key %s: %s", forbidden, raw)
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal saved config: %v", err)
	}
	var wire []map[string]json.RawMessage
	if err := json.Unmarshal(top["connections"], &wire); err != nil {
		t.Fatalf("unmarshal saved connections: %v", err)
	}
	wantKeys := []string{"auth_method", "host", "id", "key_path", "name", "port", "remember_secret", "start_path", "username"}
	if len(wire) != 1 || !reflect.DeepEqual(sortedKeys(wire[0]), wantKeys) {
		t.Errorf("saved connection keys = %v, want exactly %v", sortedKeys(wire[0]), wantKeys)
	}

	reloaded, msg, err := Load(cleanPath)
	if err != nil || msg != "" {
		t.Fatalf("Load cleaned config = (msg %q, err %v)", msg, err)
	}
	requireConfigEqual(t, cfg, reloaded)
}
