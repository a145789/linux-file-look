package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDefault(t *testing.T) {
	cfg := Default()
	if cfg.SchemaVersion != 1 {
		t.Errorf("SchemaVersion = %d, want 1", cfg.SchemaVersion)
	}
	if cfg.LastConnectionID != "" {
		t.Errorf("LastConnectionID = %q, want empty", cfg.LastConnectionID)
	}
	if cfg.ShowHidden {
		t.Error("ShowHidden = true, want false")
	}
	if !cfg.PreviewVisible {
		t.Error("PreviewVisible = false, want true")
	}
	if string(cfg.TableColumns) != "{}" {
		t.Errorf("TableColumns = %q, want {}", cfg.TableColumns)
	}
	if cfg.Connections == nil {
		t.Error("Connections is nil, want non-nil empty slice")
	}
	if len(cfg.Connections) != 0 {
		t.Errorf("len(Connections) = %d, want 0", len(cfg.Connections))
	}

	// Each call must return independent slices/bytes.
	cfg.Connections = append(cfg.Connections, Connection{ID: "mutated"})
	cfg.TableColumns[0] = 'x'
	again := Default()
	if len(again.Connections) != 0 || string(again.TableColumns) != "{}" {
		t.Fatalf("Default() shares mutable state between calls: %+v", again)
	}

	raw, err := json.Marshal(Default())
	if err != nil {
		t.Fatalf("marshal default: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal default: %v", err)
	}
	for _, key := range []string{"schema_version", "last_connection_id", "show_hidden", "preview_visible", "table_columns", "connections"} {
		if _, ok := top[key]; !ok {
			t.Errorf("default JSON missing key %q: %s", key, raw)
		}
	}
	if strings.TrimSpace(string(top["connections"])) != "[]" {
		t.Errorf("default connections JSON = %s, want []", top["connections"])
	}
	if strings.TrimSpace(string(top["table_columns"])) != "{}" {
		t.Errorf("default table_columns JSON = %s, want {}", top["table_columns"])
	}
}

func TestNormalize(t *testing.T) {
	t.Run("zero value fills structural defaults only", func(t *testing.T) {
		n := Normalize(Config{})
		if n.SchemaVersion != SchemaVersion {
			t.Errorf("SchemaVersion = %d, want %d", n.SchemaVersion, SchemaVersion)
		}
		if string(n.TableColumns) != "{}" {
			t.Errorf("TableColumns = %q, want {}", n.TableColumns)
		}
		if n.Connections == nil || len(n.Connections) != 0 {
			t.Errorf("Connections = %#v, want non-nil empty slice", n.Connections)
		}
		if n.PreviewVisible {
			t.Error("Normalize changed PreviewVisible false to true; false is an explicit preference")
		}
		if n.ShowHidden {
			t.Error("Normalize changed ShowHidden false to true")
		}
	})

	t.Run("schema version", func(t *testing.T) {
		if got := Normalize(Config{SchemaVersion: 0}).SchemaVersion; got != 1 {
			t.Errorf("SchemaVersion 0 normalized to %d, want 1", got)
		}
		if got := Normalize(Config{SchemaVersion: -3}).SchemaVersion; got != 1 {
			t.Errorf("SchemaVersion -3 normalized to %d, want 1", got)
		}
		if got := Normalize(Config{SchemaVersion: 1}).SchemaVersion; got != 1 {
			t.Errorf("SchemaVersion 1 normalized to %d, want 1", got)
		}
	})

	t.Run("table columns", func(t *testing.T) {
		cases := []struct {
			name string
			in   json.RawMessage
			want string
		}{
			{"nil", nil, "{}"},
			{"empty", json.RawMessage(""), "{}"},
			{"whitespace", json.RawMessage(" \n\t "), "{}"},
			{"null", json.RawMessage(" null "), "{}"},
			{"empty JSON string", json.RawMessage(` "" `), "{}"},
			{"empty object", json.RawMessage("{}"), "{}"},
			{"layout kept", json.RawMessage(` { "order": ["name"] } `), `{ "order": ["name"] }`},
		}
		for _, tc := range cases {
			if got := string(Normalize(Config{TableColumns: tc.in}).TableColumns); got != tc.want {
				t.Errorf("%s: TableColumns = %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	t.Run("does not alias caller data", func(t *testing.T) {
		origCols := json.RawMessage(`{"order":["name"]}`)
		origConns := []Connection{{ID: "a", Port: 0}, {ID: "b", Port: 2222}}
		cfg := Config{TableColumns: origCols, Connections: origConns}
		n := Normalize(cfg)

		if &n.TableColumns[0] == &origCols[0] {
			t.Error("Normalize aliases caller TableColumns bytes")
		}
		n.TableColumns[0] = '['
		if string(origCols) != `{"order":["name"]}` {
			t.Errorf("caller TableColumns mutated: %q", origCols)
		}

		if n.Connections[0].Port != DefaultPort {
			t.Errorf("zero port normalized to %d, want %d", n.Connections[0].Port, DefaultPort)
		}
		if n.Connections[1].Port != 2222 {
			t.Errorf("explicit port normalized to %d, want 2222", n.Connections[1].Port)
		}
		if origConns[0].Port != 0 {
			t.Errorf("caller connection slice mutated: port = %d, want 0", origConns[0].Port)
		}
		if &n.Connections[0] == &origConns[0] {
			t.Error("Normalize aliases caller connection slice")
		}
	})

	t.Run("negative port is preserved for validation", func(t *testing.T) {
		n := Normalize(Config{Connections: []Connection{{Port: -1}, {Port: 70000}}})
		if n.Connections[0].Port != -1 || n.Connections[1].Port != 70000 {
			t.Errorf("out-of-range ports changed: %+v", n.Connections)
		}
	})
}

func TestValidateConnection(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "id_ed25519")
	const keyMarker = "KEY_MARKER_DO_NOT_LEAK_7c1e"
	keyContent := []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n" + keyMarker + "\n-----END OPENSSH PRIVATE KEY-----\n")
	if err := os.WriteFile(keyFile, keyContent, 0o600); err != nil {
		t.Fatalf("write key fixture: %v", err)
	}
	missingKey := filepath.Join(dir, "no-such-key")
	dirAsKey := filepath.Join(dir, "keydir")
	if err := os.Mkdir(dirAsKey, 0o700); err != nil {
		t.Fatalf("mkdir keydir: %v", err)
	}

	base := Connection{
		ID: "conn1", Name: "srv", Host: "192.168.1.10", Port: 22,
		Username: "viewer", AuthMethod: AuthPassword,
	}
	keyConn := Connection{
		ID: "conn2", Name: "srv-key", Host: "example.com", Port: 2222,
		Username: "viewer", AuthMethod: AuthKey, KeyPath: keyFile, StartPath: "/var/log",
	}

	cases := []struct {
		name       string
		conn       Connection
		wantErr    bool
		wantSubstr string
	}{
		{"password valid", base, false, ""},
		{"password ignores key path", func() Connection { c := base; c.KeyPath = missingKey; return c }(), false, ""},
		{"password with start path", func() Connection { c := base; c.StartPath = "/srv/data"; return c }(), false, ""},
		{"key valid", keyConn, false, ""},
		{"key valid absolute path", func() Connection { c := keyConn; c.KeyPath = "  " + keyFile + "  "; return c }(), false, ""},
		{"ipv6 bare host", func() Connection { c := base; c.Host = "2001:db8::1"; return c }(), false, ""},
		{"ipv6 bracketed host", func() Connection { c := base; c.Host = "[2001:db8::1]"; return c }(), false, ""},
		{"min port", func() Connection { c := base; c.Port = 1; return c }(), false, ""},
		{"max port", func() Connection { c := base; c.Port = 65535; return c }(), false, ""},
		{"host empty", func() Connection { c := base; c.Host = ""; return c }(), true, "主机"},
		{"host whitespace", func() Connection { c := base; c.Host = " \t\n"; return c }(), true, "主机"},
		{"username empty", func() Connection { c := base; c.Username = ""; return c }(), true, "用户名"},
		{"username whitespace", func() Connection { c := base; c.Username = "   "; return c }(), true, "用户名"},
		{"port zero", func() Connection { c := base; c.Port = 0; return c }(), true, "端口"},
		{"port negative", func() Connection { c := base; c.Port = -1; return c }(), true, "端口"},
		{"port too large", func() Connection { c := base; c.Port = 65536; return c }(), true, "端口"},
		{"auth empty", func() Connection { c := base; c.AuthMethod = ""; return c }(), true, "认证方式"},
		{"auth uppercase rejected", func() Connection { c := base; c.AuthMethod = "PASSWORD"; return c }(), true, "认证方式"},
		{"auth publickey rejected", func() Connection { c := base; c.AuthMethod = "publickey"; return c }(), true, "认证方式"},
		{"auth padded rejected", func() Connection { c := base; c.AuthMethod = " password "; return c }(), true, "认证方式"},
		{"key path empty", func() Connection { c := keyConn; c.KeyPath = ""; return c }(), true, "私钥"},
		{"key path whitespace", func() Connection { c := keyConn; c.KeyPath = "  \t "; return c }(), true, "私钥"},
		{"key path missing", func() Connection { c := keyConn; c.KeyPath = missingKey; return c }(), true, "不存在"},
		{"key path directory", func() Connection { c := keyConn; c.KeyPath = dirAsKey; return c }(), true, "普通文件"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConnection(tc.conn)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateConnection(%+v) = nil, want error", tc.conn)
				}
				msg := err.Error()
				if strings.TrimSpace(msg) == "" || !utf8.ValidString(msg) {
					t.Errorf("error text is not readable UTF-8: %q", msg)
				}
				if !strings.Contains(msg, tc.wantSubstr) {
					t.Errorf("error %q does not contain %q", msg, tc.wantSubstr)
				}
				if strings.Contains(msg, keyMarker) {
					t.Errorf("error leaks key content marker: %q", msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateConnection(%+v) = %v, want nil", tc.conn, err)
			}
		})
	}

	t.Run("validation does not modify key file", func(t *testing.T) {
		if err := ValidateConnection(keyConn); err != nil {
			t.Fatalf("ValidateConnection: %v", err)
		}
		got, err := os.ReadFile(keyFile)
		if err != nil {
			t.Fatalf("read key fixture: %v", err)
		}
		if !reflect.DeepEqual(got, keyContent) {
			t.Errorf("key file content changed during validation")
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("unreadable key file", func(t *testing.T) {
			locked := filepath.Join(dir, "locked_key")
			if err := os.WriteFile(locked, keyContent, 0o600); err != nil {
				t.Fatalf("write locked key: %v", err)
			}
			if err := os.Chmod(locked, 0o000); err != nil {
				t.Fatalf("chmod locked key: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
			c := keyConn
			c.KeyPath = locked
			err := ValidateConnection(c)
			if err == nil {
				t.Fatal("ValidateConnection accepted an unreadable key file")
			}
			if !strings.Contains(err.Error(), "不可读") && !strings.Contains(err.Error(), "权限") {
				t.Errorf("unreadable key error = %q, want readable permission error", err)
			}
		})
	}
}

func TestGenerateID(t *testing.T) {
	t.Run("length alphabet and uniqueness", func(t *testing.T) {
		seen := make(map[string]struct{}, 512)
		for i := 0; i < 512; i++ {
			id, err := GenerateID()
			if err != nil {
				t.Fatalf("GenerateID: %v", err)
			}
			if len(id) != 16 {
				t.Fatalf("len(GenerateID()) = %d (%q), want 16", len(id), id)
			}
			for _, r := range id {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
					t.Fatalf("id %q contains non-lowercase-hex character %q", id, r)
				}
			}
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate id %q in %d draws", id, i+1)
			}
			seen[id] = struct{}{}
		}
	})

	t.Run("propagates random source failure", func(t *testing.T) {
		old := randRead
		randRead = func([]byte) (int, error) { return 0, errors.New("entropy unavailable") }
		t.Cleanup(func() { randRead = old })

		id, err := GenerateID()
		if err == nil {
			t.Fatal("GenerateID succeeded with failing entropy source")
		}
		if id != "" {
			t.Errorf("GenerateID returned id %q alongside error", id)
		}
		if !strings.Contains(err.Error(), "entropy unavailable") {
			t.Errorf("error %q does not wrap the random source error", err)
		}
	})
}

func TestSecretKeys(t *testing.T) {
	cases := []struct {
		id       string
		password string
		keyPass  string
	}{
		{"a1b2c3d4", "conn/a1b2c3d4/password", "conn/a1b2c3d4/key_passphrase"},
		{"deadbeefcafebabe", "conn/deadbeefcafebabe/password", "conn/deadbeefcafebabe/key_passphrase"},
	}
	for _, tc := range cases {
		pw, pp := SecretKeys(tc.id)
		if pw != tc.password {
			t.Errorf("SecretKeys(%q) passwordKey = %q, want %q", tc.id, pw, tc.password)
		}
		if pp != tc.keyPass {
			t.Errorf("SecretKeys(%q) passphraseKey = %q, want %q", tc.id, pp, tc.keyPass)
		}
		if pw == pp {
			t.Errorf("SecretKeys(%q) returned identical keys", tc.id)
		}
	}
}

func TestDisplayName(t *testing.T) {
	cases := []struct {
		name string
		conn Connection
		want string
	}{
		{"explicit name", Connection{Name: "my-server", Username: "viewer", Host: "192.168.1.10"}, "my-server"},
		{"name trimmed", Connection{Name: "  my-server  ", Username: "viewer", Host: "h"}, "my-server"},
		{"empty name falls back", Connection{Name: "", Username: "viewer", Host: "192.168.1.10"}, "viewer@192.168.1.10"},
		{"whitespace name falls back", Connection{Name: " \t ", Username: "viewer", Host: "192.168.1.10"}, "viewer@192.168.1.10"},
		{"fallback omits port", Connection{Username: "viewer", Host: "192.168.1.10", Port: 2222}, "viewer@192.168.1.10"},
		{"unicode name", Connection{Name: "我的服务器", Username: "viewer", Host: "h"}, "我的服务器"},
		{"ipv6 host fallback", Connection{Username: "viewer", Host: "2001:db8::1"}, "viewer@2001:db8::1"},
	}
	for _, tc := range cases {
		if got := DisplayName(tc.conn); got != tc.want {
			t.Errorf("%s: DisplayName(%+v) = %q, want %q", tc.name, tc.conn, got, tc.want)
		}
	}
}
