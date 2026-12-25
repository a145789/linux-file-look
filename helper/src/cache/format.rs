//! On-disk cache entry format, key derivation and shared cache types.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use crc32fast::Hasher as Crc32;
use sha2::{Digest, Sha256};

use crate::protocol::{ThumbFormat, MAX_MAX_SIDE, MAX_THUMB_BYTES};
use crate::source::SourceIdentity;

pub const CACHE_HEADER_LEN: usize = 160;
pub const CACHE_HEADER_MAGIC: [u8; 8] = *b"LFLTHUMB";
pub const CACHE_ENTRY_VERSION: u16 = 1;
pub const CACHE_SPEC_VERSION: u16 = 1;
pub const CACHE_KEY_DOMAIN: &[u8] = b"linux-file-look/thumbs/v1";
pub const MAX_CACHE_ENTRY_BYTES: usize = CACHE_HEADER_LEN + MAX_THUMB_BYTES;
pub(super) const CRC_OFFSET: usize = 156;
pub(super) const HEADER_FLAGS_OFFSET: usize = 136;
pub(super) const FULL_VALIDATIONS_AT_OPEN: usize = 64;
pub(super) const TEMP_STALE_SECS: u64 = 3600;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CacheConfig {
    pub max_bytes: u64,
    pub ttl_secs: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CachedThumbnail {
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub data: Vec<u8>,
    pub sha256: [u8; 32],
}

#[derive(Clone)]
pub struct Clock {
    now: Arc<dyn Fn() -> SystemTime + Send + Sync>,
}

impl Clock {
    pub fn system() -> Self {
        Self {
            now: Arc::new(SystemTime::now),
        }
    }

    pub fn now(&self) -> SystemTime {
        (self.now)()
    }

    #[cfg(test)]
    pub(crate) fn manual(start_unix_secs: u64) -> (Self, Arc<std::sync::atomic::AtomicU64>) {
        use std::sync::atomic::{AtomicU64, Ordering};
        let seconds = Arc::new(AtomicU64::new(start_unix_secs));
        let clock_seconds = Arc::clone(&seconds);
        (
            Self {
                now: Arc::new(move || {
                    UNIX_EPOCH
                        .checked_add(std::time::Duration::from_secs(
                            clock_seconds.load(Ordering::SeqCst),
                        ))
                        .unwrap_or(UNIX_EPOCH)
                }),
            },
            seconds,
        )
    }
}

pub(super) fn unix_secs(time: SystemTime) -> u64 {
    time.duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

pub(super) fn key_to_name(key: &[u8; 32]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(64);
    for byte in key {
        out.push(HEX[(byte >> 4) as usize] as char);
        out.push(HEX[(byte & 0x0f) as usize] as char);
    }
    out
}

pub(super) fn parse_entry_name(name: &str) -> Option<[u8; 32]> {
    let bytes = name.as_bytes();
    if bytes.len() != 64 {
        return None;
    }
    let hex_value = |b: u8| -> Option<u8> {
        match b {
            b'0'..=b'9' => Some(b - b'0'),
            b'a'..=b'f' => Some(b - b'a' + 10),
            _ => None,
        }
    };
    let mut key = [0u8; 32];
    for i in 0..32 {
        key[i] = (hex_value(bytes[i * 2])? << 4) | hex_value(bytes[i * 2 + 1])?;
    }
    Some(key)
}

pub(super) fn is_temp_name(name: &str) -> bool {
    name.starts_with(".tmp-")
}

pub(super) fn is_cache_name(name: &str) -> bool {
    is_temp_name(name) || parse_entry_name(name).is_some()
}

/// Persistent cache key: SHA-256 over a length-prefixed domain, spec version,
/// max side, JPEG quality, canonical path bytes and source identity.
pub fn cache_key(
    spec_version: u16,
    max_side: u16,
    jpeg_quality: u8,
    path_bytes: &[u8],
    identity: &SourceIdentity,
) -> [u8; 32] {
    let mut hasher = Sha256::new();
    hasher.update((CACHE_KEY_DOMAIN.len() as u32).to_le_bytes());
    hasher.update(CACHE_KEY_DOMAIN);
    hasher.update(spec_version.to_le_bytes());
    hasher.update(max_side.to_le_bytes());
    hasher.update([jpeg_quality]);
    hasher.update((path_bytes.len() as u32).to_le_bytes());
    hasher.update(path_bytes);
    hasher.update(identity.dev.to_le_bytes());
    hasher.update(identity.ino.to_le_bytes());
    hasher.update(identity.size.to_le_bytes());
    hasher.update(identity.mtime_ns.to_le_bytes());
    hasher.update(identity.ctime_ns.to_le_bytes());
    hasher.finalize().into()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) struct CacheHeader {
    pub(super) format: ThumbFormat,
    pub(super) width: u16,
    pub(super) height: u16,
    pub(super) total_len: u32,
    pub(super) created_unix_secs: u64,
    pub(super) identity: SourceIdentity,
    pub(super) key_digest: [u8; 32],
    pub(super) payload_sha256: [u8; 32],
}

pub(super) fn read_u16(bytes: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([bytes[off], bytes[off + 1]])
}

pub(super) fn read_u32(bytes: &[u8], off: usize) -> u32 {
    u32::from_le_bytes([bytes[off], bytes[off + 1], bytes[off + 2], bytes[off + 3]])
}

pub(super) fn read_u64(bytes: &[u8], off: usize) -> u64 {
    u64::from_le_bytes([
        bytes[off],
        bytes[off + 1],
        bytes[off + 2],
        bytes[off + 3],
        bytes[off + 4],
        bytes[off + 5],
        bytes[off + 6],
        bytes[off + 7],
    ])
}

pub(super) fn read_i64(bytes: &[u8], off: usize) -> i64 {
    i64::from_le_bytes([
        bytes[off],
        bytes[off + 1],
        bytes[off + 2],
        bytes[off + 3],
        bytes[off + 4],
        bytes[off + 5],
        bytes[off + 6],
        bytes[off + 7],
    ])
}

pub(super) fn parse_header(raw: &[u8]) -> Result<CacheHeader, ()> {
    if raw.len() < CACHE_HEADER_LEN || raw[0..8] != CACHE_HEADER_MAGIC {
        return Err(());
    }
    if read_u16(raw, 8) != CACHE_ENTRY_VERSION
        || read_u16(raw, 10) != CACHE_HEADER_LEN as u16
        || read_u16(raw, 12) != CACHE_SPEC_VERSION
    {
        return Err(());
    }
    let format = ThumbFormat::from_u8(raw[14]).ok_or(())?;
    if !matches!(format, ThumbFormat::Jpeg | ThumbFormat::Png) || raw[15] != 0 {
        return Err(());
    }
    let width = read_u16(raw, 16);
    let height = read_u16(raw, 18);
    if width == 0 || height == 0 || width > MAX_MAX_SIDE || height > MAX_MAX_SIDE {
        return Err(());
    }
    let total_len = read_u32(raw, 20);
    if total_len == 0 || total_len as usize > MAX_THUMB_BYTES {
        return Err(());
    }
    let created_unix_secs = read_u64(raw, 24);
    let identity = SourceIdentity {
        dev: read_u64(raw, 32),
        ino: read_u64(raw, 40),
        size: read_u64(raw, 48),
        mtime_ns: read_i64(raw, 56),
        ctime_ns: read_i64(raw, 64),
    };
    let mut key_digest = [0u8; 32];
    key_digest.copy_from_slice(&raw[72..104]);
    let mut payload_sha256 = [0u8; 32];
    payload_sha256.copy_from_slice(&raw[104..136]);
    if raw[HEADER_FLAGS_OFFSET..156].iter().any(|b| *b != 0) {
        return Err(());
    }
    Ok(CacheHeader {
        format,
        width,
        height,
        total_len,
        created_unix_secs,
        identity,
        key_digest,
        payload_sha256,
    })
}

pub(super) fn build_entry(
    format: ThumbFormat,
    width: u16,
    height: u16,
    created_unix_secs: u64,
    identity: &SourceIdentity,
    key: &[u8; 32],
    payload: &[u8],
) -> Vec<u8> {
    let payload_digest: [u8; 32] = Sha256::digest(payload).into();
    build_entry_with_digest(
        format,
        width,
        height,
        created_unix_secs,
        identity,
        key,
        payload,
        payload_digest,
    )
}

#[allow(clippy::too_many_arguments)]
pub(super) fn build_entry_with_digest(
    format: ThumbFormat,
    width: u16,
    height: u16,
    created_unix_secs: u64,
    identity: &SourceIdentity,
    key: &[u8; 32],
    payload: &[u8],
    payload_digest: [u8; 32],
) -> Vec<u8> {
    let mut header = [0u8; CACHE_HEADER_LEN];
    header[0..8].copy_from_slice(&CACHE_HEADER_MAGIC);
    header[8..10].copy_from_slice(&CACHE_ENTRY_VERSION.to_le_bytes());
    header[10..12].copy_from_slice(&(CACHE_HEADER_LEN as u16).to_le_bytes());
    header[12..14].copy_from_slice(&CACHE_SPEC_VERSION.to_le_bytes());
    header[14] = format as u8;
    header[16..18].copy_from_slice(&width.to_le_bytes());
    header[18..20].copy_from_slice(&height.to_le_bytes());
    header[20..24].copy_from_slice(&(payload.len() as u32).to_le_bytes());
    header[24..32].copy_from_slice(&created_unix_secs.to_le_bytes());
    header[32..40].copy_from_slice(&identity.dev.to_le_bytes());
    header[40..48].copy_from_slice(&identity.ino.to_le_bytes());
    header[48..56].copy_from_slice(&identity.size.to_le_bytes());
    header[56..64].copy_from_slice(&identity.mtime_ns.to_le_bytes());
    header[64..72].copy_from_slice(&identity.ctime_ns.to_le_bytes());
    header[72..104].copy_from_slice(key);
    header[104..136].copy_from_slice(&payload_digest);
    let mut crc = Crc32::new();
    crc.update(&header[..CRC_OFFSET]);
    crc.update(payload);
    header[CRC_OFFSET..CACHE_HEADER_LEN].copy_from_slice(&crc.finalize().to_le_bytes());

    let mut out = Vec::with_capacity(CACHE_HEADER_LEN + payload.len());
    out.extend_from_slice(&header);
    out.extend_from_slice(payload);
    out
}

pub(super) fn validate_full<'a>(
    bytes: &'a [u8],
    expected_key: Option<&[u8; 32]>,
    expected_identity: Option<&SourceIdentity>,
) -> Result<(CacheHeader, &'a [u8]), ()> {
    let header = parse_header(bytes)?;
    let expected_len = CACHE_HEADER_LEN
        .checked_add(header.total_len as usize)
        .ok_or(())?;
    if bytes.len() != expected_len {
        return Err(());
    }
    if let Some(key) = expected_key {
        if &header.key_digest != key {
            return Err(());
        }
    }
    if let Some(identity) = expected_identity {
        if &header.identity != identity {
            return Err(());
        }
    }
    let payload = &bytes[CACHE_HEADER_LEN..];
    let mut crc = Crc32::new();
    crc.update(&bytes[..CRC_OFFSET]);
    crc.update(payload);
    let stored_crc = read_u32(bytes, CRC_OFFSET);
    if crc.finalize() != stored_crc {
        return Err(());
    }
    let computed: [u8; 32] = Sha256::digest(payload).into();
    if computed != header.payload_sha256 {
        return Err(());
    }
    Ok((header, payload))
}

pub(super) fn validate_basic_header(
    bytes: &[u8],
    filename_key: &[u8; 32],
) -> Result<CacheHeader, ()> {
    let header = parse_header(bytes)?;
    if &header.key_digest != filename_key {
        return Err(());
    }
    Ok(header)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) struct EntryMeta {
    pub(super) size: u64,
    pub(super) mtime: SystemTime,
    pub(super) created_unix_secs: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum EntryReadError {
    Missing,
    Unsafe,
    Invalid,
    Io,
}

pub(super) struct EntryRead {
    pub(super) data: Vec<u8>,
    pub(super) full_size: u64,
    pub(super) mtime: SystemTime,
    /// Open descriptor of the validated entry. Keeping it lets lookup refresh
    /// the LRU mtime with futimens/SetFileTime on the same handle instead of
    /// reopening the pathname.
    pub(super) file: std::fs::File,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum EntryStat {
    Missing,
    Unsafe,
    Io,
    Ok { size: u64, mtime: SystemTime },
}

pub(super) struct ClearResult {
    pub(super) removed_bytes: u64,
    pub(super) removed_entries: u64,
    pub(super) removed_keys: Vec<[u8; 32]>,
    pub(super) failed: u64,
}
