//! Text/binary sniffing shared by the `ProbeRead` extension. The decision
//! matches the client's `preview.LooksBinary`: any NUL byte, or strictly more
//! than 10% invalid UTF-8 bytes (counted one invalid byte at a time like Go's
//! `utf8.DecodeRune`).

/// Return the length of one valid UTF-8 scalar starting at `bytes[0]`, or 0
/// when the leading byte begins no valid shortest-form scalar.
fn valid_utf8_sequence_len(bytes: &[u8]) -> usize {
    let first = bytes[0];
    if first < 0x80 {
        return 1;
    }
    let (need, min_second, max_second) = match first {
        0xC2..=0xDF => (2, 0x80, 0xBF),
        0xE0 => (3, 0xA0, 0xBF),
        0xE1..=0xEC | 0xEE..=0xEF => (3, 0x80, 0xBF),
        0xED => (3, 0x80, 0x9F),
        0xF0 => (4, 0x90, 0xBF),
        0xF1..=0xF3 => (4, 0x80, 0xBF),
        0xF4 => (4, 0x80, 0x8F),
        _ => return 0,
    };
    if bytes.len() < need {
        return 0;
    }
    if bytes[1] < min_second || bytes[1] > max_second {
        return 0;
    }
    if need >= 3 && !(0x80..=0xBF).contains(&bytes[2]) {
        return 0;
    }
    if need == 4 && !(0x80..=0xBF).contains(&bytes[3]) {
        return 0;
    }
    need
}

pub fn looks_binary(sample: &[u8]) -> bool {
    if sample.is_empty() {
        return false;
    }
    if sample.contains(&0) {
        return true;
    }
    let mut invalid = 0usize;
    let mut offset = 0usize;
    while offset < sample.len() {
        let len = valid_utf8_sequence_len(&sample[offset..]);
        if len == 0 {
            invalid += 1;
            offset += 1;
        } else {
            offset += len;
        }
    }
    invalid.saturating_mul(10) > sample.len()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn binary_detection_matches_nul_and_ten_percent_utf8_rule() {
        assert!(!looks_binary(b""));
        assert!(!looks_binary("你好，world\n".as_bytes()));
        assert!(looks_binary(b"a\0b"));
        // Exactly 10% invalid is text; one byte over the threshold is binary.
        let mut exact = vec![b'a'; 90];
        exact.extend_from_slice(&[0xff; 10]);
        assert!(!looks_binary(&exact));
        exact.push(0xff);
        assert!(looks_binary(&exact));
        // Invalid bytes within otherwise plausible multi-byte sequences are
        // counted byte-by-byte, just like Go's utf8.DecodeRune.
        assert!(looks_binary(&[0xE4, 0xBD, 0x41]));
        assert!(looks_binary(&[0xC0, 0xAF, b'a']));
        assert!(looks_binary(&[0xED, 0xA0, 0x80]));
    }
}
