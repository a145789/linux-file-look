package sftpfs_test

import (
	"bytes"
	"testing"
)

func TestServerKeyReportsConfirmedHostKey(t *testing.T) {
	srv, _, client := dialFixture(t)
	got := client.ServerKey()
	if got == nil {
		t.Fatal("ServerKey() = nil after a verified connection")
	}
	want := srv.hostSigner.PublicKey()
	if got.Type() != want.Type() || !bytes.Equal(got.Marshal(), want.Marshal()) {
		t.Fatalf("ServerKey() = %s %x, want %s %x", got.Type(), got.Marshal(), want.Type(), want.Marshal())
	}
}
