package thumbhelper

import "encoding/binary"

const lz4HashLog = 13

func appendLZ4Length(out []byte, extra int) []byte {
	for extra >= 255 {
		out = append(out, 255)
		extra -= 255
	}
	return append(out, byte(extra))
}

// lz4Compress emits one raw LZ4 block (no frame header or checksum). The helper
// only produces LZ4 blocks; the Go client only decodes them, so this encoder
// exists solely for tests that construct helper frames.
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
