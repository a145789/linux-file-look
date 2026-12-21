package preview

import (
	"bytes"
	"testing"
)

var benchmarkTextResult TextResult

func benchmarkTextData(n int) []byte {
	raw := make([]byte, n)
	for i := range raw {
		raw[i] = byte('a' + i%26)
		if i%80 == 79 {
			raw[i] = '\n'
		}
	}
	return raw
}

func benchmarkInvalidUTF8Data(n int) []byte {
	raw := bytes.Repeat([]byte{'a'}, n)
	for i := 0; i < n; i += 97 {
		raw[i] = 0xff
	}
	return raw
}

func BenchmarkReadText(b *testing.B) {
	valid256K := benchmarkTextData(TextLimit)
	invalid256K := benchmarkInvalidUTF8Data(TextLimit)
	nul256K := bytes.Repeat([]byte{'a'}, TextLimit)
	nul256K[100] = 0
	valid8K := benchmarkTextData(TextSniffBytes)
	valid8KPlusOne := append(append([]byte(nil), valid8K...), 'Z')

	cases := []struct {
		name string
		data []byte
		size int64
	}{
		{name: "valid-256KiB", data: valid256K, size: int64(len(valid256K))},
		{name: "invalid-utf8-256KiB", data: invalid256K, size: int64(len(invalid256K))},
		{name: "nul-binary-256KiB", data: nul256K, size: int64(len(nul256K))},
		{name: "valid-8KiB", data: valid8K, size: int64(len(valid8K))},
		{name: "valid-8KiB+1", data: valid8KPlusOne, size: int64(len(valid8KPlusOne))},
		{name: "empty", data: nil, size: 0},
		{name: "unknown-size-256KiB", data: valid256K, size: -1},
		{name: "unknown-size-8KiB+1", data: valid8KPlusOne, size: -1},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			r := bytes.NewReader(tc.data)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := ReadText(r, tc.size)
				if err != nil {
					b.Fatalf("ReadText returned error: %v", err)
				}
				benchmarkTextResult = got
			}
		})
	}
}
