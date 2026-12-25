//! Small pure-Rust LZ4 block codec used for optional text-probe and adaptive
//! stream compression. No frame format is added here; callers carry the
//! expected uncompressed length and enforce their own hard output ceiling.

const HASH_LOG: u32 = 13;
const HASH_SIZE: usize = 1 << HASH_LOG;

fn push_len(out: &mut Vec<u8>, mut extra: usize) {
    while extra >= 255 {
        out.push(255);
        extra -= 255;
    }
    out.push(extra as u8);
}

/// Reusable LZ4 block compressor that keeps its hash table allocated across
/// chunks so streaming compression avoids repeated 32 KiB allocations.
pub struct Lz4Compressor {
    table: Vec<u32>,
}

impl Default for Lz4Compressor {
    fn default() -> Self {
        Self::new()
    }
}

impl Lz4Compressor {
    pub fn new() -> Self {
        Self {
            table: vec![0u32; HASH_SIZE],
        }
    }

    pub fn compress_into(&mut self, input: &[u8], out: &mut Vec<u8>) {
        out.clear();
        if input.is_empty() {
            out.push(0);
            return;
        }
        out.reserve(input.len() + input.len() / 255 + 16);
        self.table.fill(0);
        let mut anchor = 0usize;
        let mut pos = 0usize;
        if input.len() >= 12 {
            let mflimit = input.len() - 12;
            let match_limit = input.len() - 5;
            let mut unmatched = 0usize;
            while pos < mflimit {
                let seq = u32::from_le_bytes([
                    input[pos],
                    input[pos + 1],
                    input[pos + 2],
                    input[pos + 3],
                ]);
                let hash = (seq.wrapping_mul(2_654_435_761) >> (32 - HASH_LOG)) as usize;
                let candidate = self.table[hash] as usize;
                self.table[hash] = (pos + 1) as u32;
                let step = 1 + (unmatched >> 6);
                if candidate == 0 {
                    pos += step;
                    unmatched += step;
                    continue;
                }
                let candidate = candidate - 1;
                let distance = pos - candidate;
                if distance == 0
                    || distance > 65_535
                    || input[candidate..candidate + 4] != input[pos..pos + 4]
                {
                    pos += step;
                    unmatched += step;
                    continue;
                }
                unmatched = 0;
                let mut match_len = 4usize;
                let max_match = match_limit - pos;
                // Compare 8 bytes at a time before finishing the tail byte-by-byte.
                while match_len + 8 <= max_match {
                    let a = u64::from_ne_bytes(
                        input[candidate + match_len..candidate + match_len + 8]
                            .try_into()
                            .unwrap(),
                    );
                    let b = u64::from_ne_bytes(
                        input[pos + match_len..pos + match_len + 8]
                            .try_into()
                            .unwrap(),
                    );
                    if a != b {
                        break;
                    }
                    match_len += 8;
                }
                while match_len < max_match
                    && input[candidate + match_len] == input[pos + match_len]
                {
                    match_len += 1;
                }
                let literals = &input[anchor..pos];
                let lit_len = literals.len();
                let match_code = (match_len - 4).min(15) as u8;
                let lit_code = lit_len.min(15) as u8;
                out.push((lit_code << 4) | match_code);
                if lit_len >= 15 {
                    push_len(out, lit_len - 15);
                }
                out.extend_from_slice(literals);
                out.extend_from_slice(&(distance as u16).to_le_bytes());
                if match_len - 4 >= 15 {
                    push_len(out, match_len - 4 - 15);
                }
                pos += match_len;
                anchor = pos;
            }
        }
        let tail = &input[anchor..];
        let lit_len = tail.len();
        out.push((lit_len.min(15) as u8) << 4);
        if lit_len >= 15 {
            push_len(out, lit_len - 15);
        }
        out.extend_from_slice(tail);
    }
}

/// Compress one block in the standard LZ4 block format. The output is always
/// a valid block, even when it grows by a few bytes for incompressible input.
pub fn lz4_compress(input: &[u8]) -> Vec<u8> {
    let mut compressor = Lz4Compressor::new();
    let mut out = Vec::new();
    compressor.compress_into(input, &mut out);
    out
}

/// Decompress one LZ4 block. `expected_len` must equal the uncompressed
/// length and must not exceed `max_output`; every append is bounded before it
/// happens so a forged length or match copy cannot act as a decompression
/// bomb.
pub fn lz4_decompress(
    input: &[u8],
    expected_len: usize,
    max_output: usize,
) -> Result<Vec<u8>, &'static str> {
    if expected_len > max_output {
        return Err("declared output exceeds limit");
    }
    if input.is_empty() {
        return if expected_len == 0 {
            Ok(Vec::new())
        } else {
            Err("empty compressed block")
        };
    }
    let mut out = Vec::with_capacity(expected_len.min(1024 * 1024));
    let mut pos = 0usize;
    loop {
        if pos >= input.len() {
            return Err("truncated token");
        }
        let token = input[pos];
        pos += 1;
        let mut lit_len = usize::from(token >> 4);
        if lit_len == 15 {
            loop {
                let byte = *input.get(pos).ok_or("truncated literal length")? as usize;
                pos += 1;
                lit_len = lit_len.checked_add(byte).ok_or("literal length overflow")?;
                if byte != 255 {
                    break;
                }
            }
        }
        let lit_end = pos.checked_add(lit_len).ok_or("literal range overflow")?;
        if lit_end > input.len() {
            return Err("truncated literals");
        }
        if out.len().checked_add(lit_len).ok_or("output overflow")? > expected_len {
            return Err("output exceeds declared length");
        }
        out.extend_from_slice(&input[pos..lit_end]);
        pos = lit_end;
        if pos == input.len() {
            break;
        }
        let off_end = pos.checked_add(2).ok_or("offset overflow")?;
        if off_end > input.len() {
            return Err("truncated match offset");
        }
        let offset = u16::from_le_bytes([input[pos], input[pos + 1]]) as usize;
        pos = off_end;
        if offset == 0 || offset > out.len() {
            return Err("invalid match offset");
        }
        let mut match_len = usize::from(token & 0x0f);
        if match_len == 15 {
            loop {
                let byte = *input.get(pos).ok_or("truncated match length")? as usize;
                pos += 1;
                match_len = match_len.checked_add(byte).ok_or("match length overflow")?;
                if byte != 255 {
                    break;
                }
            }
        }
        match_len = match_len.checked_add(4).ok_or("match length overflow")?;
        if out.len().checked_add(match_len).ok_or("output overflow")? > expected_len {
            return Err("output exceeds declared length");
        }
        for _ in 0..match_len {
            let byte = out[out.len() - offset];
            out.push(byte);
        }
    }
    if out.len() != expected_len {
        return Err("decoded length mismatch");
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn lz4_round_trips_text_binary_and_overlap_patterns() {
        let mut samples = vec![
            Vec::new(),
            b"a".to_vec(),
            b"hello hello hello hello hello".to_vec(),
            vec![b'x'; 200_000],
            (0..200_000u32).map(|i| (i % 17) as u8).collect::<Vec<_>>(),
            (0..70_000u32)
                .map(|i| ((i.wrapping_mul(2654435761)) >> 24) as u8)
                .collect::<Vec<_>>(),
        ];
        let mut state = 0x1234_5678u64;
        let mut noisy = Vec::with_capacity(256 * 1024);
        for _ in 0..256 * 1024 {
            state = state.wrapping_mul(6364136223846793005).wrapping_add(1);
            noisy.push((state >> 33) as u8);
        }
        samples.push(noisy);
        for sample in samples {
            let compressed = lz4_compress(&sample);
            let decoded = lz4_decompress(&compressed, sample.len(), 256 * 1024).unwrap();
            assert_eq!(decoded, sample);
        }
    }

    #[test]
    fn lz4_rejects_bombs_malformed_and_wrong_lengths() {
        let zeros = vec![0u8; 64 * 1024];
        let compressed = lz4_compress(&zeros);
        assert!(compressed.len() < 4096);
        assert_eq!(
            lz4_decompress(&compressed, 64 * 1024, 64 * 1024).unwrap(),
            zeros
        );
        assert!(lz4_decompress(&compressed, 64 * 1024 + 1, 64 * 1024).is_err());
        assert!(lz4_decompress(&compressed, usize::MAX, 256 * 1024).is_err());
        assert!(lz4_decompress(&compressed, 128 * 1024, 256 * 1024).is_err());
        for bad in [
            &[0x10][..],
            &[0xf0][..],
            &[0x00, 0x00, 0x00][..],
            &[0x00, 0x01, 0x00][..],
            &[0x10, b'a', 0x00][..],
        ] {
            assert!(lz4_decompress(bad, 16, 256 * 1024).is_err());
        }
        assert!(lz4_decompress(&[0xf0, 0xff, 0xff, 0xff, 0xff, 0x0f], 100, 256 * 1024).is_err());
        assert!(lz4_decompress(&[0x00, 0x00, 0x00], 1, 256 * 1024).is_err());
        assert!(lz4_decompress(&[0x00, 0x01, 0x00], 5, 256 * 1024).is_err());
    }

    #[test]
    fn compressor_reuse_across_chunks_round_trips() {
        let mut comp = Lz4Compressor::new();
        let mut out = Vec::new();
        let mut state = 0xDEAD_BEEFu64;
        let noisy: Vec<u8> = (0..60 * 1024)
            .map(|_| {
                state = state.wrapping_mul(6364136223846793005).wrapping_add(1);
                (state >> 33) as u8
            })
            .collect();
        let repetitive = vec![b'A'; 60 * 1024];
        let mixed: Vec<u8> = (0..60 * 1024)
            .map(|i| if (i / 128) % 2 == 0 { b'Z' } else { (i % 251) as u8 })
            .collect();
        for sample in [&repetitive, &noisy, &mixed, &repetitive] {
            comp.compress_into(sample, &mut out);
            let decoded = lz4_decompress(&out, sample.len(), 256 * 1024).unwrap();
            assert_eq!(&decoded, sample);
        }
    }
}
