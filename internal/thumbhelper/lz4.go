package thumbhelper

import (
	"errors"
	"fmt"
)

// lz4Decompress expands one raw LZ4 block after enforcing both the explicitly
// declared uncompressed length and the caller's hard output ceiling before any
// copy. It is deliberately not a streaming/general-purpose decompressor.
func lz4Decompress(input []byte, expectedLen, maxOutput int) ([]byte, error) {
	if expectedLen < 0 || maxOutput < 0 || expectedLen > maxOutput {
		return nil, errors.New("lz4: declared output exceeds limit")
	}
	if len(input) == 0 {
		if expectedLen == 0 {
			return []byte{}, nil
		}
		return nil, errors.New("lz4: empty compressed block")
	}
	out := make([]byte, 0, min(expectedLen, 1<<20))
	pos := 0
	for {
		if pos >= len(input) {
			return nil, errors.New("lz4: truncated token")
		}
		token := input[pos]
		pos++
		litLen := int(token >> 4)
		if litLen == 15 {
			for {
				if pos >= len(input) {
					return nil, errors.New("lz4: truncated literal length")
				}
				b := int(input[pos])
				pos++
				if litLen > maxOutput-b {
					return nil, errors.New("lz4: literal length overflow")
				}
				litLen += b
				if b != 255 {
					break
				}
			}
		}
		if litLen > len(input)-pos {
			return nil, errors.New("lz4: truncated literals")
		}
		if litLen > expectedLen-len(out) || litLen > maxOutput-len(out) {
			return nil, errors.New("lz4: output exceeds declared limit")
		}
		out = append(out, input[pos:pos+litLen]...)
		pos += litLen
		if pos == len(input) {
			break
		}
		if len(input)-pos < 2 {
			return nil, errors.New("lz4: truncated match offset")
		}
		offset := int(input[pos]) | int(input[pos+1])<<8
		pos += 2
		if offset == 0 || offset > len(out) {
			return nil, errors.New("lz4: invalid match offset")
		}
		matchLen := int(token & 0x0f)
		if matchLen == 15 {
			for {
				if pos >= len(input) {
					return nil, errors.New("lz4: truncated match length")
				}
				b := int(input[pos])
				pos++
				if matchLen > maxOutput-b {
					return nil, errors.New("lz4: match length overflow")
				}
				matchLen += b
				if b != 255 {
					break
				}
			}
		}
		matchLen += 4
		if matchLen > expectedLen-len(out) || matchLen > maxOutput-len(out) {
			return nil, errors.New("lz4: output exceeds declared length")
		}
		for i := 0; i < matchLen; i++ {
			out = append(out, out[len(out)-offset])
		}
	}
	if len(out) != expectedLen {
		return nil, fmt.Errorf("lz4: decoded length %d, want %d", len(out), expectedLen)
	}
	return out, nil
}
