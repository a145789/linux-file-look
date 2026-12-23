package sftpfs

import "testing"

func TestPOSIXShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/tmp/logs", `'/tmp/logs'`},
		{"/srv/a b", `'/srv/a b'`},
		{"/srv/a'b", `'/srv/a'\''b'`},
		{`/srv/$HOME";echo pwned`, `'/srv/$HOME";echo pwned'`},
		{"/srv/line1\nline2", "'/srv/line1\nline2'"},
	}
	for _, tc := range cases {
		if got := posixShellQuote(tc.in); got != tc.want {
			t.Errorf("posixShellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShellStartCommand(t *testing.T) {
	dir := "/srv/a b"
	got := shellStartCommand(dir)
	want := `exec /bin/sh -c 'cd -- '\''/srv/a b'\'' && exec "${SHELL:-/bin/sh}" -l'`
	if got != want {
		t.Fatalf("shellStartCommand(%q) = %q, want %q", dir, got, want)
	}
}
