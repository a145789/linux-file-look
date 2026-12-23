package thumbhelper

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const lz4HashLog = 13

func appendLZ4Length(out []byte, extra int) []byte {
	for extra >= 255 {
		out = append(out, 255)
		extra -= 255
	}
	return append(out, byte(extra))
}

// lz4Compress emits one raw LZ4 block (no frame header or checksum).
func lz4Compress(input []byte) []byte {
	if len(input) == 0 {
		return []byte{0}
	}
	out := make([]byte, 0, len(input)+len(input)/255+16)
	var table [1 << lz4HashLog]uint32
	anchor, pos := 0, 0
	if len(input) >= 12 {
		mfLimit := len(input) - 12
		matchLimit := len(input) - 5
		for pos < mfLimit {
			seq := binary.LittleEndian.Uint32(input[pos : pos+4])
			h := (seq * 2654435761) >> (32 - lz4HashLog)
			candidate := int(table[h])
			table[h] = uint32(pos + 1)
			if candidate == 0 {
				pos++
				continue
			}
			candidate--
			distance := pos - candidate
			if distance <= 0 || distance > 65535 ||
				candidate+4 > len(input) || input[candidate] != input[pos] ||
				input[candidate+1] != input[pos+1] || input[candidate+2] != input[pos+2] ||
				input[candidate+3] != input[pos+3] {
				pos++
				continue
			}
			matchLen := 4
			maxMatch := matchLimit - pos
			for matchLen < maxMatch && input[candidate+matchLen] == input[pos+matchLen] {
				matchLen++
			}
			literals := input[anchor:pos]
			litLen := len(literals)
			litCode := litLen
			if litCode > 15 {
				litCode = 15
			}
			matchCode := matchLen - 4
			if matchCode > 15 {
				matchCode = 15
			}
			out = append(out, byte(litCode<<4|matchCode))
			if litLen >= 15 {
				out = appendLZ4Length(out, litLen-15)
			}
			out = append(out, literals...)
			out = append(out, byte(distance), byte(distance>>8))
			if matchLen-4 >= 15 {
				out = appendLZ4Length(out, matchLen-4-15)
			}
			pos += matchLen
			anchor = pos
		}
	}
	tail := input[anchor:]
	litCode := len(tail)
	if litCode > 15 {
		litCode = 15
	}
	out = append(out, byte(litCode<<4))
	if len(tail) >= 15 {
		out = appendLZ4Length(out, len(tail)-15)
	}
	out = append(out, tail...)
	return out
}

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
