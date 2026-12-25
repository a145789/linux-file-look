//! Wire protocol v1 for the stdio thumbnail helper.
//!
//! The layout in this module is the byte-for-byte contract documented in
//! `docs/THUMBNAIL_HELPER_PROTOCOL.md` and shared with the Go client.

use std::fmt;
use std::io::{self, Read, Write};

pub const MAGIC: [u8; 4] = *b"LFLH";
pub const FRAME_VERSION: u8 = 1;
pub const PROTOCOL_VERSION: u16 = 1;
pub const HEADER_LEN: usize = 20;
pub const MAX_FRAME_BYTES: usize = 65_536;
pub const MAX_PAYLOAD_BYTES: usize = MAX_FRAME_BYTES - HEADER_LEN;
pub const MAX_CREDIT: u32 = 2 * 1024 * 1024;
pub const MAX_SOURCE_BYTES: u64 = 32 * 1024 * 1024;
pub const MAX_SOURCE_PIXELS: u64 = 32_000_000;
pub const MAX_THUMB_BYTES: usize = 512 * 1024;
pub const MIN_MAX_SIDE: u16 = 96;
pub const MAX_MAX_SIDE: u16 = 384;
pub const MAX_IMAGE_PREVIEW_SIDE: u16 = 4096;
pub const MAX_IMAGE_SOURCE_SIDE: u32 = 16_384;
pub const MAX_IMAGE_SOURCE_BYTES: usize = 64 * 1024 * 1024;
pub const MAX_IMAGE_SOURCE_PIXELS: u64 = 100_000_000;
pub const MAX_IMAGE_PREVIEW_BYTES: usize = 64 * 1024 * 1024;
pub const IMAGE_PREVIEW_TIMEOUT_MS: u32 = 12_000;
pub const PROBE_SNIFF_BYTES: usize = 8 * 1024;
pub const PROBE_MAX_BYTES: usize = 256 * 1024;
pub const STREAM_RAW_CHUNK_BYTES: usize = 60 * 1024;
pub const STREAM_MAX_RAW_CHUNK: usize = 256 * 1024;
pub const VIDEO_PROBE_HEAD_BYTES: usize = 256 * 1024;
pub const VIDEO_MOOV_MAX_PREFETCH: u64 = 2 * 1024 * 1024;

pub const HELLO_LEN: usize = 47;
pub const THUMB_REQUEST_PREFIX_LEN: usize = 24;
pub const THUMB_DATA_HEADER_LEN: usize = 48;
pub const IMAGE_PREVIEW_REQUEST_PREFIX_LEN: usize = 24;
pub const IMAGE_PREVIEW_DATA_HEADER_LEN: usize = 56;
pub const PROBE_REQUEST_PREFIX_LEN: usize = 24;
pub const PROBE_DATA_HEADER_LEN: usize = 28;
pub const STREAM_REQUEST_PREFIX_LEN: usize = 40;
pub const STREAM_DATA_HEADER_LEN: usize = 56;
pub const LIST_DIR_REQUEST_PREFIX_LEN: usize = 8;
pub const LIST_DIR_DATA_HEADER_LEN: usize = 12;
pub const VIDEO_PROBE_REQUEST_PREFIX_LEN: usize = 24;
pub const VIDEO_PROBE_DATA_HEADER_LEN: usize = 24;
pub const CACHE_STATS_LEN: usize = 72;
pub const CACHE_CLEARED_LEN: usize = 16;
pub const PING_LEN: usize = 8;
pub const HELLO_ACK_PREFIX_LEN: usize = 50;

pub const CAP_JPEG: u32 = 1 << 0;
pub const CAP_PNG: u32 = 1 << 1;
pub const CAP_CACHE: u32 = 1 << 2;
pub const CAP_CANCEL: u32 = 1 << 3;
pub const CAP_IMAGE_PREVIEW: u32 = 1 << 4;
pub const CAP_PROBE_READ: u32 = 1 << 5;
pub const CAP_STREAM_READ: u32 = 1 << 6;
pub const CAP_LIST_DIR: u32 = 1 << 7;
pub const CAP_VIDEO_PROBE: u32 = 1 << 8;
pub const ALL_CAPABILITIES: u32 = CAP_JPEG
    | CAP_PNG
    | CAP_CACHE
    | CAP_CANCEL
    | CAP_IMAGE_PREVIEW
    | CAP_PROBE_READ
    | CAP_STREAM_READ
    | CAP_LIST_DIR
    | CAP_VIDEO_PROBE;

pub const THUMB_FLAG_CACHE_HIT: u16 = 1 << 0;
pub const PROBE_REQUEST_FLAG_ALLOW_COMPRESSION: u16 = 1 << 0;

pub const PROBE_RESULT_BINARY: u8 = 1 << 0;
pub const PROBE_RESULT_TRUNCATED: u8 = 1 << 1;
pub const PROBE_RESULT_COMPRESSED: u8 = 1 << 2;

pub const PROBE_CODEC_RAW: u8 = 0;
pub const PROBE_CODEC_LZ4: u8 = 1;

pub const STREAM_REQUEST_FLAG_ADAPTIVE: u16 = 1 << 0;
pub const STREAM_REQUEST_FLAG_READ_TO_EOF: u16 = 1 << 1;
pub const STREAM_FLAG_EOF: u16 = 1 << 0;
pub const STREAM_FLAG_DIGEST: u16 = 1 << 1;
pub const STREAM_MAX_CREDIT: u32 = 8 * 1024 * 1024;
pub const LIST_DIR_FLAG_FINAL: u8 = 1 << 0;
pub const DIR_KIND_FILE: u8 = 0;
pub const DIR_KIND_DIR: u8 = 1;
pub const DIR_KIND_SYMLINK: u8 = 2;
pub const DIR_KIND_OTHER: u8 = 3;

pub const VIDEO_FLAG_RISK: u8 = 1 << 0;
pub const VIDEO_FLAG_MOOV_SEPARATE: u8 = 1 << 1;
pub const VIDEO_CONTAINER_MP4: u8 = 1;
pub const VIDEO_CONTAINER_MOV: u8 = 2;
pub const VIDEO_CONTAINER_MKV: u8 = 3;
pub const VIDEO_CONTAINER_WEBM: u8 = 4;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u8)]
pub enum FrameType {
    Hello = 1,
    HelloAck = 2,
    Credit = 3,
    ThumbRequest = 4,
    ThumbData = 5,
    Cancel = 6,
    CacheQuery = 7,
    CacheStats = 8,
    CacheClear = 9,
    CacheCleared = 10,
    Ping = 11,
    Pong = 12,
    Shutdown = 13,
    Error = 14,
    ImagePreviewRequest = 15,
    ImagePreviewData = 16,
    ProbeReadRequest = 17,
    ProbeReadData = 18,
    StreamReadRequest = 19,
    StreamCredit = 20,
    StreamData = 21,
    ListDirRequest = 22,
    ListDirData = 23,
    VideoProbeRequest = 24,
    VideoProbeData = 25,
}

impl FrameType {
    pub fn from_u8(value: u8) -> Option<Self> {
        Some(match value {
            1 => Self::Hello,
            2 => Self::HelloAck,
            3 => Self::Credit,
            4 => Self::ThumbRequest,
            5 => Self::ThumbData,
            6 => Self::Cancel,
            7 => Self::CacheQuery,
            8 => Self::CacheStats,
            9 => Self::CacheClear,
            10 => Self::CacheCleared,
            11 => Self::Ping,
            12 => Self::Pong,
            13 => Self::Shutdown,
            14 => Self::Error,
            15 => Self::ImagePreviewRequest,
            16 => Self::ImagePreviewData,
            17 => Self::ProbeReadRequest,
            18 => Self::ProbeReadData,
            19 => Self::StreamReadRequest,
            20 => Self::StreamCredit,
            21 => Self::StreamData,
            22 => Self::ListDirRequest,
            23 => Self::ListDirData,
            24 => Self::VideoProbeRequest,
            25 => Self::VideoProbeData,
            _ => return None,
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Frame {
    pub typ: FrameType,
    pub request_id: u32,
    pub seq: u32,
    pub payload: Vec<u8>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProtocolError(pub String);

impl ProtocolError {
    pub fn new(message: impl Into<String>) -> Self {
        Self(message.into())
    }
}

impl fmt::Display for ProtocolError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for ProtocolError {}

fn read_u16(bytes: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([bytes[off], bytes[off + 1]])
}

fn read_u32(bytes: &[u8], off: usize) -> u32 {
    u32::from_le_bytes([bytes[off], bytes[off + 1], bytes[off + 2], bytes[off + 3]])
}

fn read_u64(bytes: &[u8], off: usize) -> u64 {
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

fn read_i64(bytes: &[u8], off: usize) -> i64 {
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

fn push_u16(out: &mut Vec<u8>, value: u16) {
    out.extend_from_slice(&value.to_le_bytes());
}

fn push_u32(out: &mut Vec<u8>, value: u32) {
    out.extend_from_slice(&value.to_le_bytes());
}

fn push_u64(out: &mut Vec<u8>, value: u64) {
    out.extend_from_slice(&value.to_le_bytes());
}

/// Read one frame. A clean EOF at a frame boundary returns `Ok(None)`;
/// trailing or truncated bytes are a fatal protocol error.
pub fn read_frame<R: Read + ?Sized>(reader: &mut R) -> Result<Option<Frame>, ProtocolError> {
    let mut header = [0u8; HEADER_LEN];
    let mut filled = 0usize;
    while filled < HEADER_LEN {
        match reader.read(&mut header[filled..]) {
            Ok(0) => {
                if filled == 0 {
                    return Ok(None);
                }
                return Err(ProtocolError::new(format!(
                    "truncated frame header ({filled} trailing bytes)"
                )));
            }
            Ok(n) => filled += n,
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => {
                return Err(ProtocolError::new(format!(
                    "failed to read frame header: {err}"
                )))
            }
        }
    }

    if header[0..4] != MAGIC {
        return Err(ProtocolError::new("bad frame magic"));
    }
    if header[4] != FRAME_VERSION {
        return Err(ProtocolError::new(format!(
            "unsupported frame version {}",
            header[4]
        )));
    }
    let typ = FrameType::from_u8(header[5])
        .ok_or_else(|| ProtocolError::new(format!("unknown frame type {}", header[5])))?;
    let flags = read_u16(&header, 6);
    if flags != 0 {
        return Err(ProtocolError::new(format!(
            "non-zero reserved frame flags 0x{flags:04x}"
        )));
    }
    let request_id = read_u32(&header, 8);
    let seq = read_u32(&header, 12);
    let payload_len = read_u32(&header, 16) as usize;
    if payload_len > MAX_PAYLOAD_BYTES {
        return Err(ProtocolError::new(format!(
            "frame payload length {payload_len} exceeds {MAX_PAYLOAD_BYTES}"
        )));
    }
    let mut payload = vec![0u8; payload_len];
    let mut got = 0usize;
    while got < payload_len {
        match reader.read(&mut payload[got..]) {
            Ok(0) => {
                return Err(ProtocolError::new(format!(
                    "truncated frame payload: got {got} of {payload_len} bytes"
                )))
            }
            Ok(n) => got += n,
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => {
                return Err(ProtocolError::new(format!(
                    "failed to read frame payload: {err}"
                )))
            }
        }
    }
    Ok(Some(Frame {
        typ,
        request_id,
        seq,
        payload,
    }))
}

/// Serialize a frame. All outbound frames are validated against the same
/// 64 KiB complete-frame ceiling as inbound frames.
pub fn encode_frame(
    typ: FrameType,
    request_id: u32,
    seq: u32,
    payload: &[u8],
) -> Result<Vec<u8>, ProtocolError> {
    if payload.len() > MAX_PAYLOAD_BYTES {
        return Err(ProtocolError::new(format!(
            "outbound payload {} exceeds {MAX_PAYLOAD_BYTES}",
            payload.len()
        )));
    }
    let mut out = Vec::with_capacity(HEADER_LEN + payload.len());
    out.extend_from_slice(&MAGIC);
    out.push(FRAME_VERSION);
    out.push(typ as u8);
    out.extend_from_slice(&0u16.to_le_bytes());
    out.extend_from_slice(&request_id.to_le_bytes());
    out.extend_from_slice(&seq.to_le_bytes());
    out.extend_from_slice(&(payload.len() as u32).to_le_bytes());
    out.extend_from_slice(payload);
    Ok(out)
}

pub fn write_frame<W: Write + ?Sized>(
    writer: &mut W,
    typ: FrameType,
    request_id: u32,
    seq: u32,
    payload: &[u8],
) -> io::Result<()> {
    write_frame_parts(writer, typ, request_id, seq, payload, &[])
}

pub fn write_frame_parts<W: Write + ?Sized>(
    writer: &mut W,
    typ: FrameType,
    request_id: u32,
    seq: u32,
    header_payload: &[u8],
    body_payload: &[u8],
) -> io::Result<()> {
    let total_len = header_payload
        .len()
        .checked_add(body_payload.len())
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "frame length overflow"))?;
    if total_len > MAX_PAYLOAD_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "outbound frame exceeds protocol limit",
        ));
    }
    let mut header = [0u8; HEADER_LEN];
    header[0..4].copy_from_slice(&MAGIC);
    header[4] = FRAME_VERSION;
    header[5] = typ as u8;
    header[6..8].copy_from_slice(&0u16.to_le_bytes());
    header[8..12].copy_from_slice(&request_id.to_le_bytes());
    header[12..16].copy_from_slice(&seq.to_le_bytes());
    header[16..20].copy_from_slice(&(total_len as u32).to_le_bytes());
    writer.write_all(&header)?;
    if !header_payload.is_empty() {
        writer.write_all(header_payload)?;
    }
    if !body_payload.is_empty() {
        writer.write_all(body_payload)?;
    }
    Ok(())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u8)]
pub enum Status {
    Ok = 0,
    InvalidRequest = 1,
    NotFound = 2,
    NotRegular = 3,
    TooLarge = 4,
    TooManyPixels = 5,
    Unsupported = 6,
    Corrupt = 7,
    Timeout = 8,
    SourceChanged = 9,
    IoError = 10,
    Canceled = 11,
    Busy = 12,
}

impl Status {
    pub fn from_u8(value: u8) -> Option<Self> {
        Some(match value {
            0 => Self::Ok,
            1 => Self::InvalidRequest,
            2 => Self::NotFound,
            3 => Self::NotRegular,
            4 => Self::TooLarge,
            5 => Self::TooManyPixels,
            6 => Self::Unsupported,
            7 => Self::Corrupt,
            8 => Self::Timeout,
            9 => Self::SourceChanged,
            10 => Self::IoError,
            11 => Self::Canceled,
            12 => Self::Busy,
            _ => return None,
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u8)]
pub enum ThumbFormat {
    None = 0,
    Jpeg = 1,
    Png = 2,
}

impl ThumbFormat {
    pub fn from_u8(value: u8) -> Option<Self> {
        Some(match value {
            0 => Self::None,
            1 => Self::Jpeg,
            2 => Self::Png,
            _ => return None,
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Hello {
    pub cache_max_bytes: u64,
    pub cache_ttl_secs: u64,
    pub source_max_bytes: u64,
    pub source_max_pixels: u64,
    pub request_timeout_ms: u32,
    pub max_side: u16,
    pub jpeg_quality: u8,
}

pub fn parse_hello(payload: &[u8]) -> Result<Hello, ProtocolError> {
    if payload.len() != HELLO_LEN {
        return Err(ProtocolError::new(format!(
            "Hello payload must be {HELLO_LEN} bytes, got {}",
            payload.len()
        )));
    }
    let protocol = read_u16(payload, 0);
    if protocol != PROTOCOL_VERSION {
        return Err(ProtocolError::new(format!(
            "unsupported protocol {protocol}"
        )));
    }
    let max_credit = read_u32(payload, 2);
    if max_credit != MAX_CREDIT {
        return Err(ProtocolError::new(format!(
            "Hello max_credit must be {MAX_CREDIT}, got {max_credit}"
        )));
    }
    let cache_max_bytes = read_u64(payload, 6);
    let cache_ttl_secs = read_u64(payload, 14);
    let source_max_bytes = read_u64(payload, 22);
    let source_max_pixels = read_u64(payload, 30);
    let request_timeout_ms = read_u32(payload, 38);
    let max_side = read_u16(payload, 42);
    let jpeg_quality = payload[44];
    let flags = payload[45];
    let reserved = payload[46];
    if flags != 0 || reserved != 0 {
        return Err(ProtocolError::new(format!(
            "Hello reserved fields must be zero (flags={flags}, reserved={reserved})"
        )));
    }
    if source_max_bytes == 0 || source_max_bytes > MAX_SOURCE_BYTES {
        return Err(ProtocolError::new(format!(
            "Hello source_max_bytes must be in 1..={MAX_SOURCE_BYTES}, got {source_max_bytes}"
        )));
    }
    if source_max_pixels == 0 || source_max_pixels > MAX_SOURCE_PIXELS {
        return Err(ProtocolError::new(format!(
            "Hello source_max_pixels must be in 1..={MAX_SOURCE_PIXELS}, got {source_max_pixels}"
        )));
    }
    if request_timeout_ms == 0 {
        return Err(ProtocolError::new(
            "Hello request_timeout_ms must be non-zero",
        ));
    }
    if !(MIN_MAX_SIDE..=MAX_MAX_SIDE).contains(&max_side) {
        return Err(ProtocolError::new(format!(
            "Hello max_side must be in {MIN_MAX_SIDE}..={MAX_MAX_SIDE}, got {max_side}"
        )));
    }
    if !(1..=100).contains(&jpeg_quality) {
        return Err(ProtocolError::new(format!(
            "Hello jpeg_quality must be in 1..=100, got {jpeg_quality}"
        )));
    }
    Ok(Hello {
        cache_max_bytes,
        cache_ttl_secs,
        source_max_bytes,
        source_max_pixels,
        request_timeout_ms,
        max_side,
        jpeg_quality,
    })
}

pub fn encode_hello(hello: &Hello) -> Vec<u8> {
    let mut out = Vec::with_capacity(HELLO_LEN);
    push_u16(&mut out, PROTOCOL_VERSION);
    push_u32(&mut out, MAX_CREDIT);
    push_u64(&mut out, hello.cache_max_bytes);
    push_u64(&mut out, hello.cache_ttl_secs);
    push_u64(&mut out, hello.source_max_bytes);
    push_u64(&mut out, hello.source_max_pixels);
    push_u32(&mut out, hello.request_timeout_ms);
    push_u16(&mut out, hello.max_side);
    out.push(hello.jpeg_quality);
    out.push(0);
    out.push(0);
    debug_assert_eq!(out.len(), HELLO_LEN);
    out
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HelloAck {
    pub protocol: u16,
    pub capabilities: u32,
    pub uid: u32,
    pub cache_enabled: bool,
    pub cache_safe: bool,
    pub binary_sha256: [u8; 32],
    pub version: String,
    pub build_id: String,
}

impl HelloAck {
    pub fn encode(&self) -> Result<Vec<u8>, ProtocolError> {
        let version = self.version.as_bytes();
        let build = self.build_id.as_bytes();
        let version_len =
            u16::try_from(version.len()).map_err(|_| ProtocolError::new("version too long"))?;
        let build_len =
            u16::try_from(build.len()).map_err(|_| ProtocolError::new("build id too long"))?;
        let mut out = Vec::with_capacity(HELLO_ACK_PREFIX_LEN + version.len() + build.len());
        push_u16(&mut out, self.protocol);
        push_u16(&mut out, version_len);
        push_u16(&mut out, build_len);
        push_u32(&mut out, self.capabilities);
        push_u32(&mut out, self.uid);
        out.push(u8::from(self.cache_enabled));
        out.push(u8::from(self.cache_safe));
        push_u16(&mut out, 0);
        out.extend_from_slice(&self.binary_sha256);
        out.extend_from_slice(version);
        out.extend_from_slice(build);
        debug_assert_eq!(
            out.len(),
            HELLO_ACK_PREFIX_LEN + version.len() + build.len()
        );
        Ok(out)
    }
}

pub fn parse_hello_ack(payload: &[u8]) -> Result<HelloAck, ProtocolError> {
    if payload.len() < HELLO_ACK_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "HelloAck payload too short: {}",
            payload.len()
        )));
    }
    let protocol = read_u16(payload, 0);
    let version_len = read_u16(payload, 2) as usize;
    let build_len = read_u16(payload, 4) as usize;
    let expected = HELLO_ACK_PREFIX_LEN + version_len + build_len;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "HelloAck length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    let capabilities = read_u32(payload, 6);
    let uid = read_u32(payload, 10);
    let cache_enabled = payload[14];
    let cache_safe = payload[15];
    if cache_enabled > 1 || cache_safe > 1 {
        return Err(ProtocolError::new("HelloAck boolean field is not 0/1"));
    }
    if read_u16(payload, 16) != 0 {
        return Err(ProtocolError::new("HelloAck reserved field is non-zero"));
    }
    let mut binary_sha256 = [0u8; 32];
    binary_sha256.copy_from_slice(&payload[18..50]);
    let version_start = HELLO_ACK_PREFIX_LEN;
    let version = std::str::from_utf8(&payload[version_start..version_start + version_len])
        .map_err(|_| ProtocolError::new("HelloAck version is not UTF-8"))?
        .to_owned();
    let build_start = version_start + version_len;
    let build_id = std::str::from_utf8(&payload[build_start..build_start + build_len])
        .map_err(|_| ProtocolError::new("HelloAck build id is not UTF-8"))?
        .to_owned();
    Ok(HelloAck {
        protocol,
        capabilities,
        uid,
        cache_enabled: cache_enabled == 1,
        cache_safe: cache_safe == 1,
        binary_sha256,
        version,
        build_id,
    })
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ThumbRequest {
    pub max_side: u16,
    pub source_size: u64,
    pub source_mtime_secs: i64,
    pub path_bytes: Vec<u8>,
}

pub fn parse_thumb_request(payload: &[u8]) -> Result<ThumbRequest, ProtocolError> {
    if payload.len() < THUMB_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "ThumbRequest payload too short: {}",
            payload.len()
        )));
    }
    let max_side = read_u16(payload, 0);
    let flags = read_u16(payload, 2);
    if flags != 0 {
        return Err(ProtocolError::new(format!(
            "ThumbRequest flags must be zero, got 0x{flags:04x}"
        )));
    }
    let source_size = read_u64(payload, 4);
    let source_mtime_secs = read_i64(payload, 12);
    let path_len = read_u32(payload, 20) as usize;
    let expected = THUMB_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("ThumbRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "ThumbRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(ThumbRequest {
        max_side,
        source_size,
        source_mtime_secs,
        path_bytes: payload[THUMB_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_thumb_request(request: &ThumbRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(THUMB_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u16(&mut out, request.max_side);
    push_u16(&mut out, 0);
    push_u64(&mut out, request.source_size);
    out.extend_from_slice(&request.source_mtime_secs.to_le_bytes());
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImagePreviewRequest {
    pub max_side: u16,
    pub source_size: u64,
    pub source_mtime_secs: i64,
    pub path_bytes: Vec<u8>,
}

pub fn parse_image_preview_request(payload: &[u8]) -> Result<ImagePreviewRequest, ProtocolError> {
    if payload.len() < IMAGE_PREVIEW_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "ImagePreviewRequest payload too short: {}",
            payload.len()
        )));
    }
    let max_side = read_u16(payload, 0);
    let flags = read_u16(payload, 2);
    if flags != 0 {
        return Err(ProtocolError::new(format!(
            "ImagePreviewRequest flags must be zero, got 0x{flags:04x}"
        )));
    }
    let source_size = read_u64(payload, 4);
    let source_mtime_secs = read_i64(payload, 12);
    let path_len = read_u32(payload, 20) as usize;
    let expected = IMAGE_PREVIEW_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("ImagePreviewRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "ImagePreviewRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(ImagePreviewRequest {
        max_side,
        source_size,
        source_mtime_secs,
        path_bytes: payload[IMAGE_PREVIEW_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_image_preview_request(request: &ImagePreviewRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(IMAGE_PREVIEW_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u16(&mut out, request.max_side);
    push_u16(&mut out, 0);
    push_u64(&mut out, request.source_size);
    out.extend_from_slice(&request.source_mtime_secs.to_le_bytes());
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ThumbDataInfo {
    pub status: Status,
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub flags: u16,
    pub total_len: u32,
    pub offset: u32,
    pub sha256: [u8; 32],
}

impl ThumbDataInfo {
    pub fn error(status: Status) -> Result<Self, ProtocolError> {
        if status == Status::Ok {
            return Err(ProtocolError::new("ThumbData error cannot use status ok"));
        }
        Ok(Self {
            status,
            format: ThumbFormat::None,
            width: 0,
            height: 0,
            flags: 0,
            total_len: 0,
            offset: 0,
            sha256: [0u8; 32],
        })
    }

    pub fn encode(&self) -> [u8; THUMB_DATA_HEADER_LEN] {
        let mut out = [0u8; THUMB_DATA_HEADER_LEN];
        out[0] = self.status as u8;
        out[1] = self.format as u8;
        out[2..4].copy_from_slice(&self.width.to_le_bytes());
        out[4..6].copy_from_slice(&self.height.to_le_bytes());
        out[6..8].copy_from_slice(&self.flags.to_le_bytes());
        out[8..12].copy_from_slice(&self.total_len.to_le_bytes());
        out[12..16].copy_from_slice(&self.offset.to_le_bytes());
        out[16..48].copy_from_slice(&self.sha256);
        out
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ImagePreviewDataInfo {
    pub status: Status,
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub flags: u16,
    pub orig_width: u32,
    pub orig_height: u32,
    pub total_len: u32,
    pub offset: u32,
    pub sha256: [u8; 32],
}

impl ImagePreviewDataInfo {
    pub fn error(status: Status) -> Result<Self, ProtocolError> {
        if status == Status::Ok {
            return Err(ProtocolError::new(
                "ImagePreviewData error cannot use status ok",
            ));
        }
        Ok(Self {
            status,
            format: ThumbFormat::None,
            width: 0,
            height: 0,
            flags: 0,
            orig_width: 0,
            orig_height: 0,
            total_len: 0,
            offset: 0,
            sha256: [0u8; 32],
        })
    }

    pub fn encode(&self) -> [u8; IMAGE_PREVIEW_DATA_HEADER_LEN] {
        let mut out = [0u8; IMAGE_PREVIEW_DATA_HEADER_LEN];
        out[0] = self.status as u8;
        out[1] = self.format as u8;
        out[2..4].copy_from_slice(&self.width.to_le_bytes());
        out[4..6].copy_from_slice(&self.height.to_le_bytes());
        out[6..8].copy_from_slice(&self.flags.to_le_bytes());
        out[8..12].copy_from_slice(&self.orig_width.to_le_bytes());
        out[12..16].copy_from_slice(&self.orig_height.to_le_bytes());
        out[16..20].copy_from_slice(&self.total_len.to_le_bytes());
        out[20..24].copy_from_slice(&self.offset.to_le_bytes());
        out[24..56].copy_from_slice(&self.sha256);
        out
    }
}

pub fn parse_image_preview_data(
    payload: &[u8],
) -> Result<(ImagePreviewDataInfo, &[u8]), ProtocolError> {
    if payload.len() < IMAGE_PREVIEW_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "ImagePreviewData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0]).ok_or_else(|| {
        ProtocolError::new(format!("unknown ImagePreviewData status {}", payload[0]))
    })?;
    let format = ThumbFormat::from_u8(payload[1]).ok_or_else(|| {
        ProtocolError::new(format!("unknown ImagePreviewData format {}", payload[1]))
    })?;
    let width = read_u16(payload, 2);
    let height = read_u16(payload, 4);
    let flags = read_u16(payload, 6);
    let orig_width = read_u32(payload, 8);
    let orig_height = read_u32(payload, 12);
    let total_len = read_u32(payload, 16);
    let offset = read_u32(payload, 20);
    let mut sha256 = [0u8; 32];
    sha256.copy_from_slice(&payload[24..56]);
    let data = &payload[IMAGE_PREVIEW_DATA_HEADER_LEN..];
    if status != Status::Ok {
        if format != ThumbFormat::None
            || width != 0
            || height != 0
            || flags != 0
            || orig_width != 0
            || orig_height != 0
            || total_len != 0
            || offset != 0
            || !data.is_empty()
        {
            return Err(ProtocolError::new(
                "ImagePreviewData error frame carries data",
            ));
        }
        return Ok((
            ImagePreviewDataInfo {
                status,
                format,
                width,
                height,
                flags,
                orig_width,
                orig_height,
                total_len,
                offset,
                sha256,
            },
            data,
        ));
    }
    if flags != 0 {
        return Err(ProtocolError::new(format!(
            "ImagePreviewData reserved flags set: 0x{flags:04x}"
        )));
    }
    if format != ThumbFormat::Jpeg && format != ThumbFormat::Png {
        return Err(ProtocolError::new(
            "ImagePreviewData success requires JPEG or PNG",
        ));
    }
    if width == 0
        || height == 0
        || width > MAX_IMAGE_PREVIEW_SIDE
        || height > MAX_IMAGE_PREVIEW_SIDE
    {
        return Err(ProtocolError::new(format!(
            "ImagePreviewData output dimensions {width}x{height} invalid"
        )));
    }
    if orig_width == 0
        || orig_height == 0
        || orig_width > MAX_IMAGE_SOURCE_SIDE
        || orig_height > MAX_IMAGE_SOURCE_SIDE
    {
        return Err(ProtocolError::new(format!(
            "ImagePreviewData original dimensions {orig_width}x{orig_height} invalid"
        )));
    }
    if total_len == 0 || total_len as usize > MAX_IMAGE_PREVIEW_BYTES {
        return Err(ProtocolError::new(format!(
            "ImagePreviewData total length {total_len} out of range"
        )));
    }
    if offset > total_len || (offset as usize).saturating_add(data.len()) > total_len as usize {
        return Err(ProtocolError::new(
            "ImagePreviewData chunk range out of bounds",
        ));
    }
    Ok((
        ImagePreviewDataInfo {
            status,
            format,
            width,
            height,
            flags,
            orig_width,
            orig_height,
            total_len,
            offset,
            sha256,
        },
        data,
    ))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProbeReadRequest {
    pub flags: u16,
    pub source_size: u64,
    pub source_mtime_secs: i64,
    pub path_bytes: Vec<u8>,
}

pub fn parse_probe_read_request(payload: &[u8]) -> Result<ProbeReadRequest, ProtocolError> {
    if payload.len() < PROBE_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "ProbeReadRequest payload too short: {}",
            payload.len()
        )));
    }
    let flags = read_u16(payload, 0);
    if flags & !PROBE_REQUEST_FLAG_ALLOW_COMPRESSION != 0 {
        return Err(ProtocolError::new(format!(
            "ProbeReadRequest reserved flags set: 0x{flags:04x}"
        )));
    }
    if read_u16(payload, 2) != 0 {
        return Err(ProtocolError::new(
            "ProbeReadRequest reserved field is non-zero",
        ));
    }
    let source_size = read_u64(payload, 4);
    let source_mtime_secs = read_i64(payload, 12);
    let path_len = read_u32(payload, 20) as usize;
    let expected = PROBE_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("ProbeReadRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "ProbeReadRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(ProbeReadRequest {
        flags,
        source_size,
        source_mtime_secs,
        path_bytes: payload[PROBE_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_probe_read_request(request: &ProbeReadRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(PROBE_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u16(&mut out, request.flags);
    push_u16(&mut out, 0);
    push_u64(&mut out, request.source_size);
    out.extend_from_slice(&request.source_mtime_secs.to_le_bytes());
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ProbeDataInfo {
    pub status: Status,
    pub flags: u8,
    pub codec: u8,
    pub file_size: u64,
    pub bytes_read: u32,
    pub raw_len: u32,
    pub total_len: u32,
    pub offset: u32,
}

impl ProbeDataInfo {
    pub fn error(status: Status) -> Result<Self, ProtocolError> {
        if status == Status::Ok {
            return Err(ProtocolError::new(
                "ProbeReadData error cannot use status ok",
            ));
        }
        Ok(Self {
            status,
            flags: 0,
            codec: 0,
            file_size: 0,
            bytes_read: 0,
            raw_len: 0,
            total_len: 0,
            offset: 0,
        })
    }

    pub fn encode(&self) -> [u8; PROBE_DATA_HEADER_LEN] {
        let mut out = [0u8; PROBE_DATA_HEADER_LEN];
        out[0] = self.status as u8;
        out[1] = self.flags;
        out[2] = self.codec;
        out[4..12].copy_from_slice(&self.file_size.to_le_bytes());
        out[12..16].copy_from_slice(&self.bytes_read.to_le_bytes());
        out[16..20].copy_from_slice(&self.raw_len.to_le_bytes());
        out[20..24].copy_from_slice(&self.total_len.to_le_bytes());
        out[24..28].copy_from_slice(&self.offset.to_le_bytes());
        out
    }
}

pub fn parse_probe_data(payload: &[u8]) -> Result<(ProbeDataInfo, &[u8]), ProtocolError> {
    if payload.len() < PROBE_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "ProbeReadData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0]).ok_or_else(|| {
        ProtocolError::new(format!("unknown ProbeReadData status {}", payload[0]))
    })?;
    let flags = payload[1];
    let codec = payload[2];
    if payload[3] != 0 {
        return Err(ProtocolError::new(
            "ProbeReadData reserved byte is non-zero",
        ));
    }
    if flags & !(PROBE_RESULT_BINARY | PROBE_RESULT_TRUNCATED | PROBE_RESULT_COMPRESSED) != 0 {
        return Err(ProtocolError::new(format!(
            "ProbeReadData reserved flags set: 0x{flags:02x}"
        )));
    }
    let file_size = read_u64(payload, 4);
    let bytes_read = read_u32(payload, 12);
    let raw_len = read_u32(payload, 16);
    let total_len = read_u32(payload, 20);
    let offset = read_u32(payload, 24);
    let data = &payload[PROBE_DATA_HEADER_LEN..];
    let info = ProbeDataInfo {
        status,
        flags,
        codec,
        file_size,
        bytes_read,
        raw_len,
        total_len,
        offset,
    };
    if status != Status::Ok {
        if flags != 0
            || codec != 0
            || file_size != 0
            || bytes_read != 0
            || raw_len != 0
            || total_len != 0
            || offset != 0
            || !data.is_empty()
        {
            return Err(ProtocolError::new("ProbeReadData error frame carries data"));
        }
        return Ok((info, data));
    }
    if codec != PROBE_CODEC_RAW && codec != PROBE_CODEC_LZ4 {
        return Err(ProtocolError::new(format!(
            "ProbeReadData codec {codec} invalid"
        )));
    }
    let binary = flags & PROBE_RESULT_BINARY != 0;
    let compressed = flags & PROBE_RESULT_COMPRESSED != 0;
    if compressed != (codec == PROBE_CODEC_LZ4) {
        return Err(ProtocolError::new(
            "ProbeReadData compressed flag/codec mismatch",
        ));
    }
    if bytes_read as usize > PROBE_MAX_BYTES || raw_len as usize > PROBE_MAX_BYTES {
        return Err(ProtocolError::new(
            "ProbeReadData text lengths exceed limit",
        ));
    }
    if total_len as usize > PROBE_MAX_BYTES {
        return Err(ProtocolError::new(
            "ProbeReadData total length exceeds limit",
        ));
    }
    if offset > total_len || (offset as usize).saturating_add(data.len()) > total_len as usize {
        return Err(ProtocolError::new(
            "ProbeReadData chunk range out of bounds",
        ));
    }
    if binary {
        if compressed || raw_len != 0 || total_len != 0 || !data.is_empty() {
            return Err(ProtocolError::new(
                "binary ProbeReadData must not carry body bytes",
            ));
        }
    } else if raw_len != bytes_read || total_len == 0 && bytes_read != 0 {
        return Err(ProtocolError::new(
            "ProbeReadData text lengths are inconsistent",
        ));
    }
    if compressed && raw_len == 0 {
        return Err(ProtocolError::new(
            "compressed ProbeReadData has empty raw body",
        ));
    }
    Ok((info, data))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StreamReadRequest {
    pub offset: u64,
    pub length: u64,
    pub source_size: u64,
    pub source_mtime_secs: i64,
    pub flags: u16,
    pub path_bytes: Vec<u8>,
}

pub fn parse_stream_read_request(payload: &[u8]) -> Result<StreamReadRequest, ProtocolError> {
    if payload.len() < STREAM_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "StreamReadRequest payload too short: {}",
            payload.len()
        )));
    }
    let offset = read_u64(payload, 0);
    let length = read_u64(payload, 8);
    let source_size = read_u64(payload, 16);
    let source_mtime_secs = read_i64(payload, 24);
    let flags = read_u16(payload, 32);
    if flags & !(STREAM_REQUEST_FLAG_ADAPTIVE | STREAM_REQUEST_FLAG_READ_TO_EOF) != 0 {
        return Err(ProtocolError::new(format!(
            "StreamReadRequest reserved flags set: 0x{flags:04x}"
        )));
    }
    if read_u16(payload, 34) != 0 {
        return Err(ProtocolError::new(
            "StreamReadRequest reserved field is non-zero",
        ));
    }
    let path_len = read_u32(payload, 36) as usize;
    let expected = STREAM_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("StreamReadRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "StreamReadRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(StreamReadRequest {
        offset,
        length,
        source_size,
        source_mtime_secs,
        flags,
        path_bytes: payload[STREAM_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_stream_read_request(request: &StreamReadRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(STREAM_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u64(&mut out, request.offset);
    push_u64(&mut out, request.length);
    push_u64(&mut out, request.source_size);
    out.extend_from_slice(&request.source_mtime_secs.to_le_bytes());
    push_u16(&mut out, request.flags);
    push_u16(&mut out, 0);
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StreamDataInfo {
    pub status: Status,
    pub codec: u8,
    pub flags: u16,
    pub raw_offset: u64,
    pub raw_len: u32,
    pub data_len: u32,
    pub sha256: [u8; 32],
}

impl StreamDataInfo {
    pub fn data(codec: u8, raw_offset: u64, raw_len: u32, data_len: u32) -> Self {
        Self {
            status: Status::Ok,
            codec,
            flags: 0,
            raw_offset,
            raw_len,
            data_len,
            sha256: [0u8; 32],
        }
    }

    pub fn eof(raw_offset: u64, sha256: [u8; 32]) -> Self {
        Self {
            status: Status::Ok,
            codec: PROBE_CODEC_RAW,
            flags: STREAM_FLAG_EOF | STREAM_FLAG_DIGEST,
            raw_offset,
            raw_len: 0,
            data_len: 0,
            sha256,
        }
    }

    pub fn error(status: Status) -> Result<Self, ProtocolError> {
        if status == Status::Ok {
            return Err(ProtocolError::new("StreamData error cannot use status ok"));
        }
        Ok(Self {
            status,
            codec: 0,
            flags: 0,
            raw_offset: 0,
            raw_len: 0,
            data_len: 0,
            sha256: [0u8; 32],
        })
    }

    pub fn encode(&self) -> [u8; STREAM_DATA_HEADER_LEN] {
        let mut out = [0u8; STREAM_DATA_HEADER_LEN];
        out[0] = self.status as u8;
        out[1] = self.codec;
        out[2..4].copy_from_slice(&self.flags.to_le_bytes());
        out[4..12].copy_from_slice(&self.raw_offset.to_le_bytes());
        out[12..16].copy_from_slice(&self.raw_len.to_le_bytes());
        out[16..20].copy_from_slice(&self.data_len.to_le_bytes());
        out[24..56].copy_from_slice(&self.sha256);
        out
    }
}

pub fn parse_stream_data(payload: &[u8]) -> Result<(StreamDataInfo, &[u8]), ProtocolError> {
    if payload.len() < STREAM_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "StreamData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0])
        .ok_or_else(|| ProtocolError::new(format!("unknown StreamData status {}", payload[0])))?;
    let codec = payload[1];
    let flags = read_u16(payload, 2);
    let raw_offset = read_u64(payload, 4);
    let raw_len = read_u32(payload, 12);
    let data_len = read_u32(payload, 16);
    if payload[20..24] != [0, 0, 0, 0] {
        return Err(ProtocolError::new("StreamData reserved field is non-zero"));
    }
    let mut sha256 = [0u8; 32];
    sha256.copy_from_slice(&payload[24..56]);
    let data = &payload[STREAM_DATA_HEADER_LEN..];
    let info = StreamDataInfo {
        status,
        codec,
        flags,
        raw_offset,
        raw_len,
        data_len,
        sha256,
    };
    if status != Status::Ok {
        if codec != 0
            || flags != 0
            || raw_offset != 0
            || raw_len != 0
            || data_len != 0
            || sha256 != [0u8; 32]
            || !data.is_empty()
        {
            return Err(ProtocolError::new("StreamData error frame carries data"));
        }
        return Ok((info, data));
    }
    if flags & !(STREAM_FLAG_EOF | STREAM_FLAG_DIGEST) != 0 {
        return Err(ProtocolError::new(format!(
            "StreamData reserved flags set: 0x{flags:04x}"
        )));
    }
    if data_len as usize != data.len() {
        return Err(ProtocolError::new(
            "StreamData data_len does not match payload",
        ));
    }
    if flags & STREAM_FLAG_EOF != 0 {
        if flags != (STREAM_FLAG_EOF | STREAM_FLAG_DIGEST)
            || codec != PROBE_CODEC_RAW
            || raw_len != 0
            || data_len != 0
            || !data.is_empty()
        {
            return Err(ProtocolError::new("StreamData EOF frame is invalid"));
        }
        return Ok((info, data));
    }
    if flags != 0 || codec != PROBE_CODEC_RAW && codec != PROBE_CODEC_LZ4 {
        return Err(ProtocolError::new(
            "StreamData chunk flags or codec invalid",
        ));
    }
    if raw_len == 0
        || raw_len as usize > STREAM_MAX_RAW_CHUNK
        || data_len == 0
        || sha256 != [0u8; 32]
    {
        return Err(ProtocolError::new(
            "StreamData chunk lengths or digest invalid",
        ));
    }
    if codec == PROBE_CODEC_RAW && data_len != raw_len {
        return Err(ProtocolError::new("StreamData raw chunk length mismatch"));
    }
    if codec == PROBE_CODEC_LZ4 && data_len as usize >= raw_len as usize {
        return Err(ProtocolError::new(
            "StreamData compressed chunk did not shrink",
        ));
    }
    Ok((info, data))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ListDirRequest {
    pub path_bytes: Vec<u8>,
}

pub fn parse_list_dir_request(payload: &[u8]) -> Result<ListDirRequest, ProtocolError> {
    if payload.len() < LIST_DIR_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "ListDirRequest payload too short: {}",
            payload.len()
        )));
    }
    if read_u16(payload, 0) != 0 || read_u16(payload, 2) != 0 {
        return Err(ProtocolError::new(
            "ListDirRequest flags/reserved must be zero",
        ));
    }
    let path_len = read_u32(payload, 4) as usize;
    let expected = LIST_DIR_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("ListDirRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "ListDirRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(ListDirRequest {
        path_bytes: payload[LIST_DIR_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_list_dir_request(request: &ListDirRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(LIST_DIR_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u16(&mut out, 0);
    push_u16(&mut out, 0);
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ListDirDataInfo {
    pub status: Status,
    pub flags: u8,
    pub entry_count: u32,
    pub data_len: u32,
}

impl ListDirDataInfo {
    pub fn encode(&self) -> [u8; LIST_DIR_DATA_HEADER_LEN] {
        let mut out = [0u8; LIST_DIR_DATA_HEADER_LEN];
        out[0] = self.status as u8;
        out[1] = self.flags;
        out[4..8].copy_from_slice(&self.entry_count.to_le_bytes());
        out[8..12].copy_from_slice(&self.data_len.to_le_bytes());
        out
    }
}

pub fn parse_list_dir_data(payload: &[u8]) -> Result<(ListDirDataInfo, &[u8]), ProtocolError> {
    if payload.len() < LIST_DIR_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "ListDirData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0])
        .ok_or_else(|| ProtocolError::new(format!("unknown ListDirData status {}", payload[0])))?;
    let flags = payload[1];
    if read_u16(payload, 2) != 0 {
        return Err(ProtocolError::new("ListDirData reserved field is non-zero"));
    }
    let entry_count = read_u32(payload, 4);
    let data_len = read_u32(payload, 8);
    let data = &payload[LIST_DIR_DATA_HEADER_LEN..];
    if data_len as usize != data.len() {
        return Err(ProtocolError::new("ListDirData data_len mismatch"));
    }
    if status != Status::Ok {
        if flags != 0 || entry_count != 0 || data_len != 0 {
            return Err(ProtocolError::new("ListDirData error frame carries data"));
        }
        return Ok((
            ListDirDataInfo {
                status,
                flags,
                entry_count,
                data_len,
            },
            data,
        ));
    }
    if flags & !LIST_DIR_FLAG_FINAL != 0 {
        return Err(ProtocolError::new("ListDirData reserved flags set"));
    }
    if flags & LIST_DIR_FLAG_FINAL != 0 && (entry_count != 0 || data_len != 0) {
        return Err(ProtocolError::new("ListDirData final frame must be empty"));
    }
    if !(0..=512).contains(&entry_count) {
        return Err(ProtocolError::new("ListDirData entry_count out of range"));
    }
    Ok((
        ListDirDataInfo {
            status,
            flags,
            entry_count,
            data_len,
        },
        data,
    ))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VideoProbeRequest {
    pub source_size: u64,
    pub source_mtime_secs: i64,
    pub path_bytes: Vec<u8>,
}

pub fn parse_video_probe_request(payload: &[u8]) -> Result<VideoProbeRequest, ProtocolError> {
    if payload.len() < VIDEO_PROBE_REQUEST_PREFIX_LEN {
        return Err(ProtocolError::new(format!(
            "VideoProbeRequest payload too short: {}",
            payload.len()
        )));
    }
    if read_u16(payload, 0) != 0 || read_u16(payload, 2) != 0 {
        return Err(ProtocolError::new(
            "VideoProbeRequest flags/reserved must be zero",
        ));
    }
    let source_size = read_u64(payload, 4);
    let source_mtime_secs = read_i64(payload, 12);
    let path_len = read_u32(payload, 20) as usize;
    let expected = VIDEO_PROBE_REQUEST_PREFIX_LEN
        .checked_add(path_len)
        .ok_or_else(|| ProtocolError::new("VideoProbeRequest path length overflow"))?;
    if payload.len() != expected {
        return Err(ProtocolError::new(format!(
            "VideoProbeRequest length mismatch: expected {expected}, got {}",
            payload.len()
        )));
    }
    Ok(VideoProbeRequest {
        source_size,
        source_mtime_secs,
        path_bytes: payload[VIDEO_PROBE_REQUEST_PREFIX_LEN..].to_vec(),
    })
}

pub fn encode_video_probe_request(request: &VideoProbeRequest) -> Vec<u8> {
    let mut out = Vec::with_capacity(VIDEO_PROBE_REQUEST_PREFIX_LEN + request.path_bytes.len());
    push_u16(&mut out, 0);
    push_u16(&mut out, 0);
    push_u64(&mut out, request.source_size);
    out.extend_from_slice(&request.source_mtime_secs.to_le_bytes());
    push_u32(&mut out, request.path_bytes.len() as u32);
    out.extend_from_slice(&request.path_bytes);
    out
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VideoProbeDataInfo {
    pub status: Status,
    pub container: u8,
    pub flags: u8,
    pub video_codec: String,
    pub audio_codec: String,
    pub moov_offset: u64,
    pub moov_length: u32,
}

impl VideoProbeDataInfo {
    pub fn encode(&self) -> Vec<u8> {
        let video = self.video_codec.as_bytes();
        let audio = self.audio_codec.as_bytes();
        let mut out = Vec::with_capacity(VIDEO_PROBE_DATA_HEADER_LEN + video.len() + audio.len());
        out.resize(VIDEO_PROBE_DATA_HEADER_LEN, 0);
        out[0] = self.status as u8;
        out[1] = self.container;
        out[2] = self.flags;
        out[3] = video.len() as u8;
        out[4] = audio.len() as u8;
        out[8..16].copy_from_slice(&self.moov_offset.to_le_bytes());
        out[16..20].copy_from_slice(&self.moov_length.to_le_bytes());
        out.extend_from_slice(video);
        out.extend_from_slice(audio);
        out
    }
}

pub fn parse_video_probe_data(payload: &[u8]) -> Result<VideoProbeDataInfo, ProtocolError> {
    if payload.len() < VIDEO_PROBE_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "VideoProbeData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0]).ok_or_else(|| {
        ProtocolError::new(format!("unknown VideoProbeData status {}", payload[0]))
    })?;
    let container = payload[1];
    let flags = payload[2];
    let video_len = payload[3] as usize;
    let audio_len = payload[4] as usize;
    if payload[5] != 0 || read_u16(payload, 6) != 0 || read_u32(payload, 20) != 0 {
        return Err(ProtocolError::new(
            "VideoProbeData reserved bytes are non-zero",
        ));
    }
    let moov_offset = read_u64(payload, 8);
    let moov_length = read_u32(payload, 16);
    if status != Status::Ok {
        if container != 0
            || flags != 0
            || video_len != 0
            || audio_len != 0
            || moov_offset != 0
            || moov_length != 0
            || payload.len() != VIDEO_PROBE_DATA_HEADER_LEN
        {
            return Err(ProtocolError::new(
                "VideoProbeData error frame carries metadata",
            ));
        }
        return Ok(VideoProbeDataInfo {
            status,
            container,
            flags,
            video_codec: String::new(),
            audio_codec: String::new(),
            moov_offset,
            moov_length,
        });
    }
    if container > VIDEO_CONTAINER_WEBM
        || flags & !(VIDEO_FLAG_RISK | VIDEO_FLAG_MOOV_SEPARATE) != 0
    {
        return Err(ProtocolError::new("VideoProbeData container/flags invalid"));
    }
    if video_len > 64
        || audio_len > 64
        || payload.len() != VIDEO_PROBE_DATA_HEADER_LEN + video_len + audio_len
    {
        return Err(ProtocolError::new("VideoProbeData codec strings invalid"));
    }
    let video_codec = std::str::from_utf8(&payload[24..24 + video_len])
        .map_err(|_| ProtocolError::new("VideoProbeData video codec is not UTF-8"))?
        .to_owned();
    let audio_codec = std::str::from_utf8(&payload[24 + video_len..])
        .map_err(|_| ProtocolError::new("VideoProbeData audio codec is not UTF-8"))?
        .to_owned();
    if moov_length as u64 > VIDEO_MOOV_MAX_PREFETCH {
        return Err(ProtocolError::new(
            "VideoProbeData moov length exceeds prefetch ceiling",
        ));
    }
    Ok(VideoProbeDataInfo {
        status,
        container,
        flags,
        video_codec,
        audio_codec,
        moov_offset,
        moov_length,
    })
}

pub fn parse_thumb_data(payload: &[u8]) -> Result<(ThumbDataInfo, &[u8]), ProtocolError> {
    if payload.len() < THUMB_DATA_HEADER_LEN {
        return Err(ProtocolError::new(format!(
            "ThumbData payload too short: {}",
            payload.len()
        )));
    }
    let status = Status::from_u8(payload[0])
        .ok_or_else(|| ProtocolError::new(format!("unknown ThumbData status {}", payload[0])))?;
    let format = ThumbFormat::from_u8(payload[1])
        .ok_or_else(|| ProtocolError::new(format!("unknown ThumbData format {}", payload[1])))?;
    let width = read_u16(payload, 2);
    let height = read_u16(payload, 4);
    let flags = read_u16(payload, 6);
    if flags & !THUMB_FLAG_CACHE_HIT != 0 {
        return Err(ProtocolError::new(format!(
            "ThumbData reserved flags set: 0x{flags:04x}"
        )));
    }
    let total_len = read_u32(payload, 8);
    let offset = read_u32(payload, 12);
    let mut sha256 = [0u8; 32];
    sha256.copy_from_slice(&payload[16..48]);
    Ok((
        ThumbDataInfo {
            status,
            format,
            width,
            height,
            flags,
            total_len,
            offset,
            sha256,
        },
        &payload[THUMB_DATA_HEADER_LEN..],
    ))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct CacheStats {
    pub used_bytes: u64,
    pub max_bytes: u64,
    pub entries: u64,
    pub hits: u64,
    pub misses: u64,
    pub evictions: u64,
    pub writes: u64,
    pub errors: u64,
    pub enabled: bool,
    pub safe: bool,
}

impl CacheStats {
    pub fn encode(&self) -> [u8; CACHE_STATS_LEN] {
        let mut out = [0u8; CACHE_STATS_LEN];
        out[0..8].copy_from_slice(&self.used_bytes.to_le_bytes());
        out[8..16].copy_from_slice(&self.max_bytes.to_le_bytes());
        out[16..24].copy_from_slice(&self.entries.to_le_bytes());
        out[24..32].copy_from_slice(&self.hits.to_le_bytes());
        out[32..40].copy_from_slice(&self.misses.to_le_bytes());
        out[40..48].copy_from_slice(&self.evictions.to_le_bytes());
        out[48..56].copy_from_slice(&self.writes.to_le_bytes());
        out[56..64].copy_from_slice(&self.errors.to_le_bytes());
        out[64] = u8::from(self.enabled);
        out[65] = u8::from(self.safe);
        out
    }
}

pub fn parse_cache_stats(payload: &[u8]) -> Result<CacheStats, ProtocolError> {
    if payload.len() != CACHE_STATS_LEN {
        return Err(ProtocolError::new(format!(
            "CacheStats must be {CACHE_STATS_LEN} bytes, got {}",
            payload.len()
        )));
    }
    if read_u16(payload, 66) != 0 || read_u32(payload, 68) != 0 {
        return Err(ProtocolError::new(
            "CacheStats reserved fields are non-zero",
        ));
    }
    if payload[64] > 1 || payload[65] > 1 {
        return Err(ProtocolError::new("CacheStats boolean field is not 0/1"));
    }
    Ok(CacheStats {
        used_bytes: read_u64(payload, 0),
        max_bytes: read_u64(payload, 8),
        entries: read_u64(payload, 16),
        hits: read_u64(payload, 24),
        misses: read_u64(payload, 32),
        evictions: read_u64(payload, 40),
        writes: read_u64(payload, 48),
        errors: read_u64(payload, 56),
        enabled: payload[64] == 1,
        safe: payload[65] == 1,
    })
}

pub fn encode_cache_cleared(removed_bytes: u64, removed_entries: u64) -> [u8; CACHE_CLEARED_LEN] {
    let mut out = [0u8; CACHE_CLEARED_LEN];
    out[0..8].copy_from_slice(&removed_bytes.to_le_bytes());
    out[8..16].copy_from_slice(&removed_entries.to_le_bytes());
    out
}

pub fn parse_cache_cleared(payload: &[u8]) -> Result<(u64, u64), ProtocolError> {
    if payload.len() != CACHE_CLEARED_LEN {
        return Err(ProtocolError::new(format!(
            "CacheCleared must be {CACHE_CLEARED_LEN} bytes, got {}",
            payload.len()
        )));
    }
    Ok((read_u64(payload, 0), read_u64(payload, 8)))
}

pub fn encode_error_payload(code: u16, message: &str) -> Vec<u8> {
    let mut msg = message.as_bytes();
    let max_msg = MAX_PAYLOAD_BYTES - 2;
    if msg.len() > max_msg {
        // Keep the error payload valid UTF-8 without splitting a code point.
        let mut end = max_msg;
        while end > 0 && !message.is_char_boundary(end) {
            end -= 1;
        }
        msg = &msg[..end];
    }
    let mut out = Vec::with_capacity(2 + msg.len());
    push_u16(&mut out, code);
    out.extend_from_slice(msg);
    out
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ClientMessage {
    Hello(Hello),
    Credit(u32),
    ThumbRequest(ThumbRequest),
    ImagePreviewRequest(ImagePreviewRequest),
    ProbeReadRequest(ProbeReadRequest),
    StreamReadRequest(StreamReadRequest),
    StreamCredit(u32),
    ListDirRequest(ListDirRequest),
    VideoProbeRequest(VideoProbeRequest),
    Cancel,
    CacheQuery,
    CacheClear,
    Ping([u8; 8]),
    Shutdown,
}

/// Fully validate a client->helper frame, including direction, header
/// request-id/sequence rules, reserved fields and type-specific length.
pub fn decode_client_frame(frame: Frame) -> Result<ClientMessage, ProtocolError> {
    let Frame {
        typ,
        request_id,
        seq,
        payload,
    } = frame;
    match typ {
        FrameType::Hello => {
            require_ids(request_id, 0, seq, 0, "Hello")?;
            Ok(ClientMessage::Hello(parse_hello(&payload)?))
        }
        FrameType::Credit => {
            require_ids(request_id, 0, seq, 0, "Credit")?;
            if payload.len() != 4 {
                return Err(ProtocolError::new(format!(
                    "Credit payload must be 4 bytes, got {}",
                    payload.len()
                )));
            }
            let bytes = read_u32(&payload, 0);
            if bytes == 0 || bytes > MAX_CREDIT {
                return Err(ProtocolError::new(format!(
                    "Credit bytes must be in 1..={MAX_CREDIT}, got {bytes}"
                )));
            }
            Ok(ClientMessage::Credit(bytes))
        }
        FrameType::ThumbRequest => {
            require_seq_zero(seq, "ThumbRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "ThumbRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::ThumbRequest(parse_thumb_request(&payload)?))
        }
        FrameType::ImagePreviewRequest => {
            require_seq_zero(seq, "ImagePreviewRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "ImagePreviewRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::ImagePreviewRequest(
                parse_image_preview_request(&payload)?,
            ))
        }
        FrameType::ProbeReadRequest => {
            require_seq_zero(seq, "ProbeReadRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "ProbeReadRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::ProbeReadRequest(parse_probe_read_request(
                &payload,
            )?))
        }
        FrameType::StreamReadRequest => {
            require_seq_zero(seq, "StreamReadRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "StreamReadRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::StreamReadRequest(parse_stream_read_request(
                &payload,
            )?))
        }
        FrameType::StreamCredit => {
            require_seq_zero(seq, "StreamCredit")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "StreamCredit request_id must be non-zero",
                ));
            }
            if payload.len() != 4 {
                return Err(ProtocolError::new(format!(
                    "StreamCredit payload must be 4 bytes, got {}",
                    payload.len()
                )));
            }
            let bytes = read_u32(&payload, 0);
            if bytes == 0 || bytes > STREAM_MAX_CREDIT {
                return Err(ProtocolError::new(format!(
                    "StreamCredit bytes must be in 1..={STREAM_MAX_CREDIT}, got {bytes}"
                )));
            }
            Ok(ClientMessage::StreamCredit(bytes))
        }
        FrameType::ListDirRequest => {
            require_seq_zero(seq, "ListDirRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "ListDirRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::ListDirRequest(parse_list_dir_request(
                &payload,
            )?))
        }
        FrameType::VideoProbeRequest => {
            require_seq_zero(seq, "VideoProbeRequest")?;
            if request_id == 0 {
                return Err(ProtocolError::new(
                    "VideoProbeRequest request_id must be non-zero",
                ));
            }
            Ok(ClientMessage::VideoProbeRequest(parse_video_probe_request(
                &payload,
            )?))
        }
        FrameType::Cancel => {
            require_zero_payload(&payload, "Cancel")?;
            require_seq_zero(seq, "Cancel")?;
            if request_id == 0 {
                return Err(ProtocolError::new("Cancel request_id must be non-zero"));
            }
            Ok(ClientMessage::Cancel)
        }
        FrameType::CacheQuery => {
            require_zero_payload(&payload, "CacheQuery")?;
            require_seq_zero(seq, "CacheQuery")?;
            if request_id == 0 {
                return Err(ProtocolError::new("CacheQuery request_id must be non-zero"));
            }
            Ok(ClientMessage::CacheQuery)
        }
        FrameType::CacheClear => {
            require_zero_payload(&payload, "CacheClear")?;
            require_seq_zero(seq, "CacheClear")?;
            if request_id == 0 {
                return Err(ProtocolError::new("CacheClear request_id must be non-zero"));
            }
            Ok(ClientMessage::CacheClear)
        }
        FrameType::Ping => {
            require_ids(request_id, 0, seq, 0, "Ping")?;
            if payload.len() != PING_LEN {
                return Err(ProtocolError::new(format!(
                    "Ping payload must be {PING_LEN} bytes, got {}",
                    payload.len()
                )));
            }
            let mut nonce = [0u8; 8];
            nonce.copy_from_slice(&payload);
            Ok(ClientMessage::Ping(nonce))
        }
        FrameType::Shutdown => {
            require_ids(request_id, 0, seq, 0, "Shutdown")?;
            require_zero_payload(&payload, "Shutdown")?;
            Ok(ClientMessage::Shutdown)
        }
        FrameType::HelloAck
        | FrameType::ThumbData
        | FrameType::ImagePreviewData
        | FrameType::ProbeReadData
        | FrameType::StreamData
        | FrameType::ListDirData
        | FrameType::VideoProbeData
        | FrameType::CacheStats
        | FrameType::CacheCleared
        | FrameType::Pong
        | FrameType::Error => Err(ProtocolError::new(format!(
            "client sent helper-to-client frame type {typ:?}"
        ))),
    }
}

fn require_ids(
    actual_id: u32,
    expected_id: u32,
    actual_seq: u32,
    expected_seq: u32,
    name: &str,
) -> Result<(), ProtocolError> {
    if actual_id != expected_id || actual_seq != expected_seq {
        return Err(ProtocolError::new(format!(
            "{name} requires request_id={expected_id} seq={expected_seq}, got request_id={actual_id} seq={actual_seq}"
        )));
    }
    Ok(())
}

fn require_seq_zero(seq: u32, name: &str) -> Result<(), ProtocolError> {
    if seq != 0 {
        return Err(ProtocolError::new(format!(
            "{name} requires seq=0, got {seq}"
        )));
    }
    Ok(())
}

fn require_zero_payload(payload: &[u8], name: &str) -> Result<(), ProtocolError> {
    if !payload.is_empty() {
        return Err(ProtocolError::new(format!(
            "{name} payload must be empty, got {} bytes",
            payload.len()
        )));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    fn sample_hello() -> Hello {
        Hello {
            cache_max_bytes: 256 * 1024 * 1024,
            cache_ttl_secs: 30 * 24 * 3600,
            source_max_bytes: MAX_SOURCE_BYTES,
            source_max_pixels: MAX_SOURCE_PIXELS,
            request_timeout_ms: 2000,
            max_side: 128,
            jpeg_quality: 82,
        }
    }

    #[test]
    fn round_trip_frames_and_clean_eof() {
        let hello = sample_hello();
        let payload = encode_hello(&hello);
        assert_eq!(payload.len(), 47);
        let bytes = encode_frame(FrameType::Hello, 0, 0, &payload).unwrap();
        assert_eq!(bytes.len(), 20 + 47);
        let mut cursor = Cursor::new(bytes);
        let frame = read_frame(&mut cursor).unwrap().unwrap();
        assert_eq!(frame.typ, FrameType::Hello);
        assert_eq!(
            decode_client_frame(frame).unwrap(),
            ClientMessage::Hello(hello)
        );
        assert_eq!(read_frame(&mut cursor).unwrap(), None);
    }

    #[test]
    fn hello_layout_and_reserved_byte() {
        let hello = sample_hello();
        let mut payload = encode_hello(&hello);
        assert_eq!(payload.len(), 47);
        assert_eq!(payload[46], 0);
        payload[46] = 1;
        assert!(parse_hello(&payload).is_err());
    }

    #[test]
    fn hello_ack_prefix_is_50_bytes() {
        let ack = HelloAck {
            protocol: 1,
            capabilities: ALL_CAPABILITIES,
            uid: 1000,
            cache_enabled: true,
            cache_safe: true,
            binary_sha256: [7u8; 32],
            version: "1.0.0".into(),
            build_id: "lfl-thumb-1.0.0-r1".into(),
        };
        let payload = ack.encode().unwrap();
        assert_eq!(payload.len(), 50 + 5 + 18);
        let parsed = parse_hello_ack(&payload).unwrap();
        assert_eq!(parsed, ack);
    }

    #[test]
    fn hello_accepts_quality_tiers_and_rejects_oversized_max_side() {
        for side in [128u16, 256u16, 384u16] {
            let mut h = sample_hello();
            h.max_side = side;
            let parsed = parse_hello(&encode_hello(&h)).unwrap();
            assert_eq!(parsed.max_side, side);
        }
        let mut h = sample_hello();
        h.max_side = 385;
        assert!(parse_hello(&encode_hello(&h)).is_err());
    }

    #[test]
    fn thumb_request_layout_is_24_plus_path() {
        let req = ThumbRequest {
            max_side: 128,
            source_size: 42,
            source_mtime_secs: -7,
            path_bytes: b"/tmp/a.png".to_vec(),
        };
        let payload = encode_thumb_request(&req);
        assert_eq!(payload.len(), 24 + 10);
        assert_eq!(parse_thumb_request(&payload).unwrap(), req);
        let frame = Frame {
            typ: FrameType::ThumbRequest,
            request_id: 1,
            seq: 0,
            payload,
        };
        assert!(matches!(
            decode_client_frame(frame).unwrap(),
            ClientMessage::ThumbRequest(_)
        ));
    }

    #[test]
    fn rejects_malformed_frames() {
        let base = encode_frame(FrameType::Ping, 0, 0, &[1, 2, 3, 4, 5, 6, 7, 8]).unwrap();

        let mut bad_magic = base.clone();
        bad_magic[0] ^= 1;
        assert!(read_frame(&mut Cursor::new(bad_magic)).is_err());

        let mut bad_version = base.clone();
        bad_version[4] = 2;
        assert!(read_frame(&mut Cursor::new(bad_version)).is_err());

        let mut bad_type = base.clone();
        bad_type[5] = 99;
        assert!(read_frame(&mut Cursor::new(bad_type)).is_err());

        let mut bad_flags = base.clone();
        bad_flags[6] = 1;
        assert!(read_frame(&mut Cursor::new(bad_flags)).is_err());

        let mut oversized = base.clone();
        oversized[16..20].copy_from_slice(&((MAX_PAYLOAD_BYTES + 1) as u32).to_le_bytes());
        assert!(read_frame(&mut Cursor::new(oversized)).is_err());

        // Truncated header and payload are fatal, not a clean EOF.
        assert!(read_frame(&mut Cursor::new(&base[..19])).is_err());
        assert!(read_frame(&mut Cursor::new(&base[..base.len() - 1])).is_err());
    }

    #[test]
    fn rejects_wrong_direction_and_ids() {
        let wrong_dir = Frame {
            typ: FrameType::Pong,
            request_id: 0,
            seq: 0,
            payload: [0u8; 8].to_vec(),
        };
        assert!(decode_client_frame(wrong_dir).is_err());

        let ping_id = Frame {
            typ: FrameType::Ping,
            request_id: 3,
            seq: 0,
            payload: [0u8; 8].to_vec(),
        };
        assert!(decode_client_frame(ping_id).is_err());

        let hello_seq = Frame {
            typ: FrameType::Hello,
            request_id: 0,
            seq: 1,
            payload: encode_hello(&sample_hello()),
        };
        assert!(decode_client_frame(hello_seq).is_err());

        let req_seq = Frame {
            typ: FrameType::ThumbRequest,
            request_id: 1,
            seq: 1,
            payload: encode_thumb_request(&ThumbRequest {
                max_side: 128,
                source_size: 0,
                source_mtime_secs: 0,
                path_bytes: b"/a".to_vec(),
            }),
        };
        assert!(decode_client_frame(req_seq).is_err());

        let req_zero = Frame {
            typ: FrameType::ThumbRequest,
            request_id: 0,
            seq: 0,
            payload: encode_thumb_request(&ThumbRequest {
                max_side: 128,
                source_size: 0,
                source_mtime_secs: 0,
                path_bytes: b"/a".to_vec(),
            }),
        };
        assert!(decode_client_frame(req_zero).is_err());
    }

    #[test]
    fn rejects_payload_length_mismatches() {
        let hello_short = Frame {
            typ: FrameType::Hello,
            request_id: 0,
            seq: 0,
            payload: vec![0u8; 46],
        };
        assert!(decode_client_frame(hello_short).is_err());

        let credit_zero = Frame {
            typ: FrameType::Credit,
            request_id: 0,
            seq: 0,
            payload: 0u32.to_le_bytes().to_vec(),
        };
        assert!(decode_client_frame(credit_zero).is_err());
        let credit_overflow = Frame {
            typ: FrameType::Credit,
            request_id: 0,
            seq: 0,
            payload: (MAX_CREDIT + 1).to_le_bytes().to_vec(),
        };
        assert!(decode_client_frame(credit_overflow).is_err());

        let mut req = encode_thumb_request(&ThumbRequest {
            max_side: 128,
            source_size: 0,
            source_mtime_secs: 0,
            path_bytes: b"/a".to_vec(),
        });
        req.push(b'x');
        let trailing = Frame {
            typ: FrameType::ThumbRequest,
            request_id: 1,
            seq: 0,
            payload: req,
        };
        assert!(decode_client_frame(trailing).is_err());

        let cancel_nonempty = Frame {
            typ: FrameType::Cancel,
            request_id: 1,
            seq: 0,
            payload: vec![1],
        };
        assert!(decode_client_frame(cancel_nonempty).is_err());
    }

    #[test]
    fn credit_and_connection_messages() {
        let credit = Frame {
            typ: FrameType::Credit,
            request_id: 0,
            seq: 0,
            payload: 2_097_152u32.to_le_bytes().to_vec(),
        };
        assert_eq!(
            decode_client_frame(credit).unwrap(),
            ClientMessage::Credit(MAX_CREDIT)
        );
        let ping = Frame {
            typ: FrameType::Ping,
            request_id: 0,
            seq: 0,
            payload: b"12345678".to_vec(),
        };
        assert_eq!(
            decode_client_frame(ping).unwrap(),
            ClientMessage::Ping(*b"12345678")
        );
        let shutdown = Frame {
            typ: FrameType::Shutdown,
            request_id: 0,
            seq: 0,
            payload: vec![],
        };
        assert_eq!(
            decode_client_frame(shutdown).unwrap(),
            ClientMessage::Shutdown
        );
    }

    #[test]
    fn thumb_data_and_cache_layouts() {
        let info = ThumbDataInfo {
            status: Status::Ok,
            format: ThumbFormat::Jpeg,
            width: 128,
            height: 64,
            flags: THUMB_FLAG_CACHE_HIT,
            total_len: 3,
            offset: 0,
            sha256: [9u8; 32],
        };
        let mut payload = info.encode().to_vec();
        payload.extend_from_slice(&[1, 2, 3]);
        let (parsed, data) = parse_thumb_data(&payload).unwrap();
        assert_eq!(parsed, info);
        assert_eq!(data, &[1, 2, 3]);

        let err = ThumbDataInfo::error(Status::NotFound).unwrap();
        assert_eq!(err.format, ThumbFormat::None);
        assert_eq!(err.total_len, 0);

        let stats = CacheStats {
            used_bytes: 1,
            max_bytes: 2,
            entries: 3,
            hits: 4,
            misses: 5,
            evictions: 6,
            writes: 7,
            errors: 8,
            enabled: true,
            safe: true,
        };
        let encoded = stats.encode();
        assert_eq!(encoded.len(), 72);
        assert_eq!(parse_cache_stats(&encoded).unwrap(), stats);

        let cleared = encode_cache_cleared(111, 2);
        assert_eq!(cleared.len(), 16);
        assert_eq!(parse_cache_cleared(&cleared).unwrap(), (111, 2));
    }

    #[test]
    fn image_preview_request_and_data_layouts() {
        let req = ImagePreviewRequest {
            max_side: 4096,
            source_size: 64 * 1024 * 1024,
            source_mtime_secs: 123,
            path_bytes: b"/tmp/large.png".to_vec(),
        };
        let payload = encode_image_preview_request(&req);
        assert_eq!(payload.len(), 24 + 14);
        assert_eq!(parse_image_preview_request(&payload).unwrap(), req);
        let frame = Frame {
            typ: FrameType::ImagePreviewRequest,
            request_id: 9,
            seq: 0,
            payload,
        };
        assert!(matches!(
            decode_client_frame(frame).unwrap(),
            ClientMessage::ImagePreviewRequest(_)
        ));

        let info = ImagePreviewDataInfo {
            status: Status::Ok,
            format: ThumbFormat::Jpeg,
            width: 4096,
            height: 2048,
            flags: 0,
            orig_width: 16384,
            orig_height: 8192,
            total_len: 4,
            offset: 0,
            sha256: [3u8; 32],
        };
        let mut data = info.encode().to_vec();
        assert_eq!(data.len(), 56);
        data.extend_from_slice(&[1, 2, 3, 4]);
        let (parsed, chunk) = parse_image_preview_data(&data).unwrap();
        assert_eq!(parsed, info);
        assert_eq!(chunk, &[1, 2, 3, 4]);

        let err = ImagePreviewDataInfo::error(Status::TooLarge).unwrap();
        let mut err_payload = err.encode().to_vec();
        err_payload.push(1);
        assert!(parse_image_preview_data(&err_payload).is_err());
        assert!(ImagePreviewDataInfo::error(Status::Ok).is_err());
    }
}
