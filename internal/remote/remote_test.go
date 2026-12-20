package remote_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"linux-file-look/internal/remote"
)

func TestErrorKindValues(t *testing.T) {
	cases := []struct {
		kind remote.ErrorKind
		want string
	}{
		{remote.KindOther, "other"},
		{remote.KindAuth, "auth"},
		{remote.KindKeyPassphrase, "key_passphrase"},
		{remote.KindHostKeyMismatch, "host_key_mismatch"},
		{remote.KindHostKeyUnknown, "host_key_unknown"},
		{remote.KindTimeout, "timeout"},
		{remote.KindRefused, "refused"},
		{remote.KindDisconnected, "disconnected"},
		{remote.KindNotExist, "not_exist"},
		{remote.KindPermission, "permission"},
		{remote.KindCanceled, "canceled"},
	}
	for _, tc := range cases {
		if got := string(tc.kind); got != tc.want {
			t.Errorf("constant value = %q, want %q", got, tc.want)
		}
	}
}

func TestWrapKindOfAndUnwrap(t *testing.T) {
	base := errors.New("底层原因")
	kind := remote.Wrap(remote.KindPermission, "open", base)
	if kind == nil {
		t.Fatal("Wrap returned nil for non-nil error")
	}
	if got := remote.KindOf(kind); got != remote.KindPermission {
		t.Fatalf("KindOf = %q, want permission", got)
	}
	if !errors.Is(kind, base) {
		t.Fatal("wrapped error does not unwrap to its cause")
	}
	var re *remote.Error
	if !errors.As(kind, &re) {
		t.Fatal("errors.As did not find *remote.Error")
	}
	if re.Kind != remote.KindPermission || re.Op != "open" || re.Err != base {
		t.Fatalf("unexpected fields: %+v", re)
	}
	if !strings.Contains(kind.Error(), "permission") || !strings.Contains(kind.Error(), "open") || !strings.Contains(kind.Error(), "底层原因") {
		t.Fatalf("Error() = %q, want kind, op and cause", kind.Error())
	}

	if got := remote.Wrap(remote.KindAuth, "dial", nil); got != nil {
		t.Fatalf("Wrap(nil) = %v, want nil", got)
	}
	// Empty kind falls back to other.
	if got := remote.KindOf(remote.Wrap("", "op", base)); got != remote.KindOther {
		t.Fatalf("empty kind classified as %q, want other", got)
	}
	// Outer classification wins.
	inner := remote.Wrap(remote.KindNotExist, "stat", base)
	outer := remote.Wrap(remote.KindCanceled, "list", inner)
	if got := remote.KindOf(outer); got != remote.KindCanceled {
		t.Fatalf("KindOf(nested) = %q, want canceled", got)
	}
	if !errors.Is(outer, base) {
		t.Fatal("nested wrap should still expose the root cause")
	}
}

func TestKindOfRawErrors(t *testing.T) {
	if got := remote.KindOf(nil); got != remote.KindOther {
		t.Errorf("KindOf(nil) = %q, want other", got)
	}
	if got := remote.KindOf(context.Canceled); got != remote.KindCanceled {
		t.Errorf("KindOf(context.Canceled) = %q", got)
	}
	if got := remote.KindOf(fmt.Errorf("wrapped: %w", context.Canceled)); got != remote.KindCanceled {
		t.Errorf("KindOf(wrapped context.Canceled) = %q", got)
	}
	if got := remote.KindOf(context.DeadlineExceeded); got != remote.KindTimeout {
		t.Errorf("KindOf(context.DeadlineExceeded) = %q", got)
	}
	if got := remote.KindOf(errors.New("plain")); got != remote.KindOther {
		t.Errorf("KindOf(plain) = %q, want other", got)
	}
}

func TestIsDisconnectAndIsCanceled(t *testing.T) {
	base := errors.New("cause")
	for _, tc := range []struct {
		kind       remote.ErrorKind
		disconnect bool
		canceled   bool
	}{
		{remote.KindDisconnected, true, false},
		{remote.KindCanceled, false, true},
		{remote.KindTimeout, false, false},
		{remote.KindAuth, false, false},
		{remote.KindOther, false, false},
	} {
		err := remote.Wrap(tc.kind, "op", base)
		if got := remote.IsDisconnect(err); got != tc.disconnect {
			t.Errorf("IsDisconnect(%s) = %v, want %v", tc.kind, got, tc.disconnect)
		}
		if got := remote.IsCanceled(err); got != tc.canceled {
			t.Errorf("IsCanceled(%s) = %v, want %v", tc.kind, got, tc.canceled)
		}
	}
	if !remote.IsCanceled(context.Canceled) {
		t.Error("raw context.Canceled should report IsCanceled")
	}
	if remote.IsDisconnect(remote.Wrap(remote.KindCanceled, "read", errors.New("connection lost"))) {
		t.Error("a canceled error must not be reported as a disconnect")
	}
	if remote.IsDisconnect(nil) || remote.IsCanceled(nil) {
		t.Error("nil must not be classified as disconnect/canceled")
	}
}

func TestFriendlyMappings(t *testing.T) {
	cases := []struct {
		kind remote.ErrorKind
		want string
	}{
		{remote.KindAuth, "认证失败"},
		{remote.KindKeyPassphrase, "私钥或口令错误"},
		{remote.KindHostKeyMismatch, "主机密钥不一致，已拒绝"},
		{remote.KindHostKeyUnknown, "未信任主机"},
		{remote.KindTimeout, "连接超时"},
		{remote.KindRefused, "拒绝连接"},
		{remote.KindDisconnected, "连接已断开"},
		{remote.KindNotExist, "路径不存在"},
		{remote.KindPermission, "权限不足"},
		{remote.KindCanceled, "操作已取消"},
	}
	for _, tc := range cases {
		err := remote.Wrap(tc.kind, "op", errors.New("technical detail"))
		if got := remote.Friendly(err); got != tc.want {
			t.Errorf("Friendly(%s) = %q, want %q", tc.kind, got, tc.want)
		}
		if strings.Contains(remote.Friendly(err), "technical detail") {
			t.Errorf("Friendly(%s) leaked technical detail", tc.kind)
		}
	}

	if got := remote.Friendly(nil); got != "" {
		t.Errorf("Friendly(nil) = %q, want empty", got)
	}
	if got := remote.Friendly(remote.Wrap(remote.KindOther, "dial", errors.New("boom\n  with   spacing"))); got != "其他错误：boom with spacing" {
		t.Errorf("Friendly(other) = %q", got)
	}
	if got := remote.Friendly(&remote.Error{Kind: remote.KindOther, Op: "op"}); got != "其他错误" {
		t.Errorf("Friendly(other, nil cause) = %q", got)
	}
	nested := remote.Wrap(remote.KindOther, "outer", remote.Wrap(remote.KindOther, "inner", errors.New("root cause")))
	if got := remote.Friendly(nested); got != "其他错误：root cause" {
		t.Errorf("Friendly(nested other) = %q", got)
	}

	// Friendly for non-other kinds must not echo underlying text that might
	// contain sensitive material.
	secretErr := remote.Wrap(remote.KindAuth, "dial", errors.New("password=hunter2"))
	if got := remote.Friendly(secretErr); got != "认证失败" || strings.Contains(got, "hunter2") {
		t.Errorf("Friendly(auth) = %q, secret leaked?", got)
	}

	long := strings.Repeat("长", 300)
	got := remote.Friendly(remote.Wrap(remote.KindOther, "op", errors.New(long)))
	if !strings.HasPrefix(got, "其他错误：") || !strings.HasSuffix(got, "…") {
		t.Errorf("long detail not truncated as expected: %q", got)
	}
	if n := len([]rune(got)); n > len("其他错误：")+161 {
		t.Errorf("truncated detail too long: %d runes", n)
	}
}
