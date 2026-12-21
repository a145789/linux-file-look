package preview

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestReadTextValidUTF8AcrossSniffBoundary(t *testing.T) {
	runes := []struct {
		name string
		text string
	}{
		{name: "2-byte", text: "é"},
		{name: "3-byte", text: "界"},
		{name: "4-byte", text: "🙂"},
	}

	for _, tc := range runes {
		runeBytes := []byte(tc.text)
		for leading := 1; leading < len(runeBytes); leading++ {
			raw := make([]byte, 0, TextSniffBytes+len(runeBytes))
			raw = append(raw, bytes.Repeat([]byte{'a'}, TextSniffBytes-leading)...)
			raw = append(raw, runeBytes...)
			raw = append(raw, "tail"...)
			want := string(raw)

			for _, unknown := range []bool{false, true} {
				sizeName := "known-size"
				size := int64(len(raw))
				if unknown {
					sizeName = "unknown-size"
					size = -1
				}
				t.Run(fmt.Sprintf("%s/leading-bytes-%d/%s", tc.name, leading, sizeName), func(t *testing.T) {
					r := &trackingReaderAt{data: raw}
					got, err := ReadText(r, size)
					if err != nil {
						t.Fatalf("ReadText returned error: %v", err)
					}
					if got.Text != want || got.Binary || got.Truncated || got.Empty {
						t.Fatalf("unexpected result: Binary=%v Truncated=%v Empty=%v text-equal=%v", got.Binary, got.Truncated, got.Empty, got.Text == want)
					}
					if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
						t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
					}
				})
			}
		}
	}
}

func TestReadTextInvalidUTF8AcrossSniffBoundary(t *testing.T) {
	prefix := bytes.Repeat([]byte{'a'}, TextSniffBytes-1)
	raw := append(append([]byte{}, prefix...), 0xff, 0xfe, 0x80, 0xbf, 't', 'a', 'i', 'l')
	want := string(prefix) + "\uFFFD" + "tail"
	if len(want) == len(raw) {
		t.Fatalf("fixture must change length when repaired: raw=%d repaired=%d", len(raw), len(want))
	}

	for _, unknown := range []bool{false, true} {
		sizeName := "known-size"
		size := int64(len(raw))
		if unknown {
			sizeName = "unknown-size"
			size = -1
		}
		t.Run(sizeName, func(t *testing.T) {
			r := &trackingReaderAt{data: raw}
			got, err := ReadText(r, size)
			if err != nil {
				t.Fatalf("ReadText returned error: %v", err)
			}
			if got.Text != want || got.Binary || got.Truncated || got.Empty {
				t.Fatalf("unexpected result: Binary=%v Truncated=%v Empty=%v text-equal=%v", got.Binary, got.Truncated, got.Empty, got.Text == want)
			}
			if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
				t.Fatalf("BytesRead=%d totalRead=%d, want pre-repair length %d", got.BytesRead, r.totalRead, len(raw))
			}
		})
	}
}

func TestReadTextSniffBoundaryWithUnknownSize(t *testing.T) {
	t.Run("nul after sniff window is returned as text", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'a'}, TextSniffBytes), 0, 't', 'a', 'i', 'l')
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Binary || got.Truncated || got.Empty || got.Text != string(raw) {
			t.Fatalf("unexpected result: Binary=%v Truncated=%v Empty=%v text-equal=%v", got.Binary, got.Truncated, got.Empty, got.Text == string(raw))
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
		}
		if len(r.calls) != 2 {
			t.Fatalf("got %d reads, want sniff and remainder only (no truncation probe): %+v", len(r.calls), r.calls)
		}
	})

	t.Run("invalid run after sniff window is replaced rather than binary", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'a'}, TextSniffBytes), bytes.Repeat([]byte{0xff}, 1024)...)
		want := strings.Repeat("a", TextSniffBytes) + "\uFFFD"
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Binary || got.Truncated || got.Empty || got.Text != want {
			t.Fatalf("unexpected result: Binary=%v Truncated=%v Empty=%v text-equal=%v", got.Binary, got.Truncated, got.Empty, got.Text == want)
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want pre-repair length %d", got.BytesRead, r.totalRead, len(raw))
		}
		if len(r.calls) != 2 {
			t.Fatalf("got %d reads, want sniff and remainder only (no truncation probe): %+v", len(r.calls), r.calls)
		}
	})
}

func TestReadTextUnknownSizeShortAfterSniff(t *testing.T) {
	raw := append(bytes.Repeat([]byte{'a'}, TextSniffBytes), []byte("short")...)
	r := &trackingReaderAt{data: raw}
	got, err := ReadText(r, -1)
	if err != nil {
		t.Fatalf("ReadText returned error: %v", err)
	}
	if got.Binary || got.Truncated || got.Empty || got.Text != string(raw) {
		t.Fatalf("unexpected result: %+v", got)
	}
	if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
		t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
	}
	if len(r.calls) != 2 {
		t.Fatalf("got %d reads, want 2 without truncation probe: %+v", len(r.calls), r.calls)
	}
	last := r.calls[len(r.calls)-1]
	if last.offset != TextSniffBytes || last.n != len(raw)-TextSniffBytes || last.err != io.EOF {
		t.Fatalf("unexpected remainder read: %+v", last)
	}
}

func TestReadTextDeclaredSizeShortAfterSniff(t *testing.T) {
	raw := append(bytes.Repeat([]byte{'b'}, TextSniffBytes), []byte("short tail")...)
	for _, declared := range []int64{TextLimit, TextLimit - 1024} {
		t.Run(fmt.Sprintf("declared-%d", declared), func(t *testing.T) {
			r := &trackingReaderAt{data: raw}
			got, err := ReadText(r, declared)
			if err != nil {
				t.Fatalf("ReadText returned error: %v", err)
			}
			if got.Binary || got.Truncated || got.Empty || got.Text != string(raw) {
				t.Fatalf("unexpected result: %+v", got)
			}
			if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
				t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
			}
			if r.maxRequestedEnd != declared || r.maxReadEnd != int64(len(raw)) {
				t.Fatalf("requestedEnd=%d readEnd=%d, want requested=%d read=%d", r.maxRequestedEnd, r.maxReadEnd, declared, len(raw))
			}
		})
	}
}
