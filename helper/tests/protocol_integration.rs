use std::io::Write;
use std::path::Path;
use std::process::{Child, ChildStdin, Command, ExitStatus, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::time::{Duration, UNIX_EPOCH};

use image::codecs::png::PngEncoder;
use image::{ExtendedColorType, ImageEncoder, RgbImage, RgbaImage};
use lfl_thumb_helper::protocol::{
    encode_frame, encode_hello, encode_image_preview_request, encode_list_dir_request,
    encode_probe_read_request, encode_stream_read_request, encode_thumb_request,
    encode_video_probe_request, parse_cache_cleared, parse_cache_stats, parse_hello_ack,
    parse_image_preview_data, parse_list_dir_data, parse_probe_data, parse_stream_data,
    parse_thumb_data, parse_video_probe_data, read_frame, Frame, FrameType, Hello, HelloAck,
    ImagePreviewDataInfo, ImagePreviewRequest, ProbeDataInfo, ProbeReadRequest, Status,
    StreamReadRequest, ThumbDataInfo, ThumbFormat, ALL_CAPABILITIES, MAX_CREDIT, PROBE_CODEC_LZ4,
    PROBE_CODEC_RAW, PROBE_REQUEST_FLAG_ALLOW_COMPRESSION, PROBE_RESULT_BINARY,
    PROBE_RESULT_COMPRESSED, PROBE_RESULT_TRUNCATED, STREAM_FLAG_EOF, STREAM_MAX_CREDIT,
    STREAM_REQUEST_FLAG_ADAPTIVE, STREAM_REQUEST_FLAG_READ_TO_EOF, THUMB_FLAG_CACHE_HIT,
    VIDEO_FLAG_MOOV_SEPARATE, VIDEO_FLAG_RISK,
};
use sha2::{Digest, Sha256};
use tempfile::tempdir;

fn sha256(data: &[u8]) -> [u8; 32] {
    Sha256::digest(data).into()
}

const BIN: &str = env!("CARGO_BIN_EXE_lfl-thumb-helper");
const WAIT: Duration = Duration::from_secs(8);
const QUIET: Duration = Duration::from_millis(220);

type StreamChunk = (u64, u8, Vec<u8>);
type StreamReadResult = (Vec<StreamChunk>, [u8; 32]);

fn posix_path(path: &Path) -> String {
    #[cfg(unix)]
    {
        path.to_str().unwrap().to_owned()
    }
    #[cfg(not(unix))]
    {
        lfl_thumb_helper::source::host_path_for_test(path)
    }
}

fn mtime_secs(path: &Path) -> i64 {
    let modified = std::fs::metadata(path).unwrap().modified().unwrap();
    match modified.duration_since(UNIX_EPOCH) {
        Ok(delta) => delta.as_secs() as i64,
        Err(err) => -(err.duration().as_secs() as i64),
    }
}

fn png_rgb(path: &Path, width: u32, height: u32) {
    let mut image = RgbImage::new(width, height);
    let mut state = 0x9876_1234u32;
    for (x, y, pixel) in image.enumerate_pixels_mut() {
        state = state.wrapping_mul(1664525).wrapping_add(1013904223);
        *pixel = image::Rgb([
            ((x * 5) ^ (state >> 16)) as u8,
            ((y * 7) ^ (state >> 8)) as u8,
            (state & 0x7f) as u8,
        ]);
    }
    let mut bytes = Vec::new();
    PngEncoder::new(&mut bytes)
        .write_image(image.as_raw(), width, height, ExtendedColorType::Rgb8)
        .unwrap();
    std::fs::write(path, bytes).unwrap();
}

fn png_transparent_noise_128(path: &Path) {
    let mut image = RgbaImage::new(128, 128);
    let mut state = 0x1357_9bdfu64;
    for pixel in image.pixels_mut() {
        // SplitMix64 keeps the RGBA payload incompressible so the 128x128 PNG
        // necessarily spans multiple maximal ThumbData chunks.
        state = state.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = state;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^= z >> 31;
        let mut bytes = z.to_le_bytes();
        if bytes[3] == 255 {
            bytes[3] = 254;
        }
        *pixel = image::Rgba([bytes[0], bytes[1], bytes[2], bytes[3]]);
    }
    let mut bytes = Vec::new();
    let encoder = image::codecs::png::PngEncoder::new_with_quality(
        &mut bytes,
        image::codecs::png::CompressionType::Best,
        image::codecs::png::FilterType::Adaptive,
    );
    encoder
        .write_image(image.as_raw(), 128, 128, ExtendedColorType::Rgba8)
        .unwrap();
    std::fs::write(path, bytes).unwrap();
}

fn png_solid_rgb(path: &Path, width: u32, height: u32) {
    let image = RgbImage::from_pixel(width, height, image::Rgb([30, 140, 210]));
    let mut bytes = Vec::new();
    PngEncoder::new(&mut bytes)
        .write_image(image.as_raw(), width, height, ExtendedColorType::Rgb8)
        .unwrap();
    std::fs::write(path, bytes).unwrap();
}

fn hello(
    source_max_bytes: u64,
    source_max_pixels: u64,
    timeout_ms: u32,
    cache_max_bytes: u64,
) -> Hello {
    Hello {
        cache_max_bytes,
        cache_ttl_secs: 3600,
        source_max_bytes,
        source_max_pixels,
        request_timeout_ms: timeout_ms,
        max_side: 128,
        jpeg_quality: 82,
    }
}

type ReadResult = Result<Option<Frame>, String>;

struct Helper {
    child: Child,
    stdin: Option<ChildStdin>,
    rx: Receiver<ReadResult>,
    finished: bool,
}

impl Helper {
    fn spawn(cache_base: &Path) -> Self {
        let stderr = if std::env::var_os("LFL_TEST_STDERR").is_some() {
            Stdio::inherit()
        } else {
            Stdio::null()
        };
        let mut child = Command::new(BIN)
            .arg("--stdio")
            .env("XDG_CACHE_HOME", cache_base)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(stderr)
            .spawn()
            .expect("spawn lfl-thumb-helper");
        let stdin = child.stdin.take().unwrap();
        let mut stdout = child.stdout.take().unwrap();
        let (tx, rx) = mpsc::channel();
        std::thread::spawn(move || loop {
            match read_frame(&mut stdout) {
                Ok(Some(frame)) => {
                    if tx.send(Ok(Some(frame))).is_err() {
                        break;
                    }
                }
                Ok(None) => {
                    let _ = tx.send(Ok(None));
                    break;
                }
                Err(err) => {
                    let _ = tx.send(Err(err.to_string()));
                    break;
                }
            }
        });
        Self {
            child,
            stdin: Some(stdin),
            rx,
            finished: false,
        }
    }

    fn send_frame(&mut self, typ: FrameType, rid: u32, seq: u32, payload: &[u8]) {
        let bytes = encode_frame(typ, rid, seq, payload).unwrap();
        self.send_raw(&bytes);
    }

    fn send_raw(&mut self, bytes: &[u8]) {
        let stdin = self.stdin.as_mut().unwrap();
        stdin.write_all(bytes).unwrap();
        stdin.flush().unwrap();
    }

    fn recv(&self, timeout: Duration) -> ReadResult {
        match self.rx.recv_timeout(timeout) {
            Ok(result) => result,
            Err(mpsc::RecvTimeoutError::Timeout) => Ok(None),
            Err(mpsc::RecvTimeoutError::Disconnected) => Ok(None),
        }
    }

    fn expect_frame(&self, timeout: Duration) -> Frame {
        match self.recv(timeout) {
            Ok(Some(frame)) => frame,
            Ok(None) => panic!("timed out or helper EOF while waiting for frame"),
            Err(err) => panic!("stdout protocol error: {err}"),
        }
    }

    fn expect_quiet(&self, timeout: Duration) {
        match self.recv(timeout) {
            Ok(None) => {}
            Ok(Some(frame)) => panic!("unexpected frame while quiet: {frame:?}"),
            Err(err) => panic!("stdout protocol error while quiet: {err}"),
        }
    }

    fn handshake(&mut self, hello: Hello) -> HelloAck {
        let payload = encode_hello(&hello);
        self.send_frame(FrameType::Hello, 0, 0, &payload);
        let frame = self.expect_frame(WAIT);
        assert_eq!(frame.typ, FrameType::HelloAck);
        assert_eq!((frame.request_id, frame.seq), (0, 0));
        parse_hello_ack(&frame.payload).unwrap()
    }

    fn grant_credit(&mut self, bytes: u32) {
        self.send_frame(FrameType::Credit, 0, 0, &bytes.to_le_bytes());
    }

    fn send_thumb(
        &mut self,
        rid: u32,
        path: &Path,
        max_side: u16,
        override_size: Option<u64>,
        override_mtime: Option<i64>,
    ) {
        let metadata = std::fs::metadata(path).unwrap();
        let request = lfl_thumb_helper::protocol::ThumbRequest {
            max_side,
            source_size: override_size.unwrap_or(metadata.len()),
            source_mtime_secs: override_mtime.unwrap_or_else(|| mtime_secs(path)),
            path_bytes: posix_path(path).into_bytes(),
        };
        let payload = encode_thumb_request(&request);
        self.send_frame(FrameType::ThumbRequest, rid, 0, &payload);
    }

    fn send_thumb_raw_path(
        &mut self,
        rid: u32,
        path_bytes: &[u8],
        max_side: u16,
        size: u64,
        mtime: i64,
    ) -> lfl_thumb_helper::protocol::ThumbRequest {
        let request = lfl_thumb_helper::protocol::ThumbRequest {
            max_side,
            source_size: size,
            source_mtime_secs: mtime,
            path_bytes: path_bytes.to_vec(),
        };
        let payload = encode_thumb_request(&request);
        self.send_frame(FrameType::ThumbRequest, rid, 0, &payload);
        request
    }

    fn recv_thumb_all(&mut self, rid: u32) -> (ThumbDataInfo, Vec<u8>) {
        let mut data = Vec::new();
        let mut expected_seq = 0u32;
        let mut result_info: Option<ThumbDataInfo> = None;
        loop {
            let frame = self.expect_frame(WAIT);
            assert_eq!(frame.typ, FrameType::ThumbData);
            assert_eq!(frame.request_id, rid);
            assert_eq!(frame.seq, expected_seq);
            let (info, chunk) = parse_thumb_data(&frame.payload).unwrap();
            expected_seq += 1;
            if let Some(previous) = result_info {
                assert_eq!(info.status, previous.status);
                assert_eq!(info.format, previous.format);
                assert_eq!((info.width, info.height), (previous.width, previous.height));
                assert_eq!(info.total_len, previous.total_len);
                assert_eq!(info.sha256, previous.sha256);
                assert_eq!(info.offset as usize, data.len());
            } else {
                assert_eq!(info.offset, 0);
                result_info = Some(info);
            }
            data.extend_from_slice(chunk);
            if info.status != Status::Ok || data.len() == info.total_len as usize {
                return (info, data);
            }
            assert!(data.len() < info.total_len as usize);
            assert!(expected_seq <= 4);
        }
    }

    fn recv_error_status(&mut self, rid: u32) -> (ThumbDataInfo, Vec<u8>) {
        let (info, data) = self.recv_thumb_all(rid);
        assert_ne!(info.status, Status::Ok);
        assert_eq!(info.format, ThumbFormat::None);
        assert_eq!((info.width, info.height), (0, 0));
        assert_eq!((info.total_len, info.offset), (0, 0));
        assert_eq!(info.sha256, [0u8; 32]);
        assert!(data.is_empty());
        (info, data)
    }

    fn send_preview(
        &mut self,
        rid: u32,
        path: &Path,
        max_side: u16,
        override_size: Option<u64>,
        override_mtime: Option<i64>,
    ) {
        let metadata = std::fs::metadata(path).unwrap();
        let request = ImagePreviewRequest {
            max_side,
            source_size: override_size.unwrap_or(metadata.len()),
            source_mtime_secs: override_mtime.unwrap_or_else(|| mtime_secs(path)),
            path_bytes: posix_path(path).into_bytes(),
        };
        let payload = encode_image_preview_request(&request);
        self.send_frame(FrameType::ImagePreviewRequest, rid, 0, &payload);
    }

    fn recv_preview_all(&mut self, rid: u32) -> (ImagePreviewDataInfo, Vec<u8>) {
        let mut data = Vec::new();
        let mut expected_seq = 0u32;
        let mut result_info: Option<ImagePreviewDataInfo> = None;
        loop {
            let frame = self.expect_frame(WAIT);
            assert_eq!(frame.typ, FrameType::ImagePreviewData);
            assert_eq!(frame.request_id, rid);
            assert_eq!(frame.seq, expected_seq);
            let (info, chunk) = parse_image_preview_data(&frame.payload).unwrap();
            expected_seq += 1;
            if let Some(previous) = result_info {
                assert_eq!(info.status, previous.status);
                assert_eq!(info.format, previous.format);
                assert_eq!((info.width, info.height), (previous.width, previous.height));
                assert_eq!(
                    (info.orig_width, info.orig_height),
                    (previous.orig_width, previous.orig_height)
                );
                assert_eq!(info.total_len, previous.total_len);
                assert_eq!(info.sha256, previous.sha256);
                assert_eq!(info.offset as usize, data.len());
            } else {
                assert_eq!(info.offset, 0);
                result_info = Some(info);
            }
            data.extend_from_slice(chunk);
            if info.status != Status::Ok || data.len() == info.total_len as usize {
                return (info, data);
            }
            assert!(data.len() < info.total_len as usize);
        }
    }

    fn send_probe(&mut self, rid: u32, path: &Path, flags: u16, override_mtime: Option<i64>) {
        let metadata = std::fs::metadata(path).unwrap();
        let request = ProbeReadRequest {
            flags,
            source_size: metadata.len(),
            source_mtime_secs: override_mtime.unwrap_or_else(|| mtime_secs(path)),
            path_bytes: posix_path(path).into_bytes(),
        };
        let payload = encode_probe_read_request(&request);
        self.send_frame(FrameType::ProbeReadRequest, rid, 0, &payload);
    }

    fn recv_probe_all(&mut self, rid: u32) -> (ProbeDataInfo, Vec<u8>) {
        let mut data = Vec::new();
        let mut expected_seq = 0u32;
        let mut result_info: Option<ProbeDataInfo> = None;
        loop {
            let frame = self.expect_frame(WAIT);
            assert_eq!(frame.typ, FrameType::ProbeReadData);
            assert_eq!(frame.request_id, rid);
            assert_eq!(frame.seq, expected_seq);
            let (info, chunk) = parse_probe_data(&frame.payload).unwrap();
            expected_seq += 1;
            if let Some(previous) = result_info {
                assert_eq!(info.status, previous.status);
                assert_eq!(info.flags, previous.flags);
                assert_eq!(info.codec, previous.codec);
                assert_eq!(info.file_size, previous.file_size);
                assert_eq!(info.bytes_read, previous.bytes_read);
                assert_eq!(info.raw_len, previous.raw_len);
                assert_eq!(info.total_len, previous.total_len);
                assert_eq!(info.offset as usize, data.len());
            } else {
                assert_eq!(info.offset, 0);
                result_info = Some(info);
            }
            data.extend_from_slice(chunk);
            if info.status != Status::Ok || data.len() == info.total_len as usize {
                return (info, data);
            }
            assert!(data.len() < info.total_len as usize);
        }
    }

    fn send_stream(
        &mut self,
        rid: u32,
        path: &Path,
        offset: u64,
        length: u64,
        flags: u16,
        override_mtime: Option<i64>,
    ) {
        let metadata = std::fs::metadata(path).unwrap();
        let request = StreamReadRequest {
            offset,
            length,
            source_size: metadata.len(),
            source_mtime_secs: override_mtime.unwrap_or_else(|| mtime_secs(path)),
            flags,
            path_bytes: posix_path(path).into_bytes(),
        };
        let payload = encode_stream_read_request(&request);
        self.send_frame(FrameType::StreamReadRequest, rid, 0, &payload);
    }

    fn stream_credit(&mut self, rid: u32, bytes: u32) {
        self.send_frame(FrameType::StreamCredit, rid, 0, &bytes.to_le_bytes());
    }

    fn recv_stream_all(&mut self, rid: u32) -> StreamReadResult {
        let mut chunks = Vec::new();
        let mut next_seq = 0u32;
        loop {
            let frame = self.expect_frame(WAIT);
            assert_eq!(frame.typ, FrameType::StreamData);
            assert_eq!(frame.request_id, rid);
            assert_eq!(frame.seq, next_seq);
            next_seq += 1;
            let (info, data) = parse_stream_data(&frame.payload).unwrap();
            assert_eq!(info.status, Status::Ok);
            if info.flags & STREAM_FLAG_EOF != 0 {
                assert!(data.is_empty());
                return (chunks, info.sha256);
            }
            chunks.push((
                info.raw_offset,
                info.codec,
                if info.codec == PROBE_CODEC_LZ4 {
                    lfl_thumb_helper::codec::lz4_decompress(data, info.raw_len as usize, 256 * 1024)
                        .unwrap()
                } else {
                    data.to_vec()
                },
            ));
        }
    }

    fn wait_exit(mut self) -> ExitStatus {
        self.stdin.take();
        let status = self.child.wait().unwrap();
        self.finished = true;
        status
    }

    fn wait_exit_keep_stdin(mut self) -> ExitStatus {
        let status = self.child.wait().unwrap();
        self.finished = true;
        status
    }
}

impl Drop for Helper {
    fn drop(&mut self) {
        if !self.finished {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

#[test]
fn handshake_ping_cache_query_shutdown_and_binary_digest() {
    let cache = tempdir().unwrap();
    let mut helper = Helper::spawn(cache.path());
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    assert_eq!(ack.protocol, 1);
    assert_eq!(ack.capabilities, ALL_CAPABILITIES);
    assert_eq!(ack.capabilities, 0b1_1111_1111);
    assert_ne!(ack.uid, 0);
    assert!(ack.cache_enabled && ack.cache_safe);
    assert_eq!(ack.version, "1.0.0");
    assert_eq!(ack.build_id, "lfl-thumb-1.0.0-r8");
    let exe_digest = sha256(&std::fs::read(BIN).unwrap());
    assert_eq!(ack.binary_sha256, exe_digest);

    helper.send_frame(FrameType::Ping, 0, 0, b"nonce-42");
    let pong = helper.expect_frame(WAIT);
    assert_eq!(pong.typ, FrameType::Pong);
    assert_eq!((pong.request_id, pong.seq), (0, 0));
    assert_eq!(pong.payload, b"nonce-42");

    helper.send_frame(FrameType::CacheQuery, 77, 0, &[]);
    let stats_frame = helper.expect_frame(WAIT);
    assert_eq!(stats_frame.typ, FrameType::CacheStats);
    assert_eq!((stats_frame.request_id, stats_frame.seq), (77, 0));
    let stats = parse_cache_stats(&stats_frame.payload).unwrap();
    assert!(stats.enabled && stats.safe);
    assert_eq!(stats.max_bytes, 1024 * 1024);
    assert_eq!(stats.entries, 0);
    assert_eq!(stats.used_bytes, 0);

    // Unknown or already-finished cancellation ids are ignored.
    helper.send_frame(FrameType::Cancel, 999, 0, &[]);
    helper.send_frame(FrameType::Ping, 0, 0, b"aftercxl");
    assert_eq!(helper.expect_frame(WAIT).payload, b"aftercxl".as_slice());

    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    let status = helper.wait_exit();
    assert!(status.success(), "Shutdown should exit cleanly: {status:?}");
}

#[test]
fn image_preview_downscales_keeps_original_size_and_skips_cache() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let source = temp.path().join("large.png");
    png_rgb(&source, 800, 400);
    let mut helper = Helper::spawn(&cache);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 32 * 1024 * 1024));
    assert_eq!(
        ack.capabilities & lfl_thumb_helper::protocol::CAP_IMAGE_PREVIEW,
        lfl_thumb_helper::protocol::CAP_IMAGE_PREVIEW
    );
    helper.grant_credit(MAX_CREDIT);
    helper.send_preview(41, &source, 512, None, None);
    let (info, data) = helper.recv_preview_all(41);
    assert_eq!(info.status, Status::Ok);
    assert_eq!((info.width, info.height), (512, 256));
    assert_eq!((info.orig_width, info.orig_height), (800, 400));
    assert_eq!(data.len(), info.total_len as usize);
    assert_eq!(sha256(&data), info.sha256);
    assert!(data.len() < std::fs::metadata(&source).unwrap().len() as usize);

    // Preview processing must not populate or evict the persistent thumbnail cache.
    helper.send_frame(FrameType::CacheQuery, 42, 0, &[]);
    let stats_frame = helper.expect_frame(WAIT);
    assert_eq!(stats_frame.typ, FrameType::CacheStats);
    let stats = parse_cache_stats(&stats_frame.payload).unwrap();
    assert_eq!((stats.entries, stats.used_bytes), (0, 0));

    // Stale listing metadata is rejected as source_changed.
    helper.send_preview(43, &source, 512, None, Some(mtime_secs(&source) + 1));
    let (stale, stale_data) = helper.recv_preview_all(43);
    assert_eq!(stale.status, Status::SourceChanged);
    assert_eq!(stale.format, ThumbFormat::None);
    assert!(stale_data.is_empty());

    // The size cap is enforced per request without killing the helper.
    helper.send_preview(44, &source, 4097, None, None);
    let (too_big, _) = helper.recv_preview_all(44);
    assert_eq!(too_big.status, Status::InvalidRequest);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn probe_read_returns_compressed_text_prefix_and_zero_body_binary() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let text = temp.path().join("big.ts");
    let binary = temp.path().join("video.ts");
    let empty = temp.path().join("empty.txt");
    let text_bytes = "export const 提示 = '你好'; // repeated line\n"
        .repeat(7000)
        .into_bytes();
    assert!(text_bytes.len() > 256 * 1024);
    std::fs::write(&text, &text_bytes).unwrap();
    std::fs::write(&binary, b"abc\0defghijkl").unwrap();
    std::fs::write(&empty, b"").unwrap();

    let mut helper = Helper::spawn(&cache);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 16 * 1024 * 1024));
    assert_eq!(
        ack.capabilities & lfl_thumb_helper::protocol::CAP_PROBE_READ,
        lfl_thumb_helper::protocol::CAP_PROBE_READ
    );
    helper.grant_credit(MAX_CREDIT);

    helper.send_probe(51, &text, PROBE_REQUEST_FLAG_ALLOW_COMPRESSION, None);
    let (info, encoded) = helper.recv_probe_all(51);
    assert_eq!(info.status, Status::Ok);
    assert_eq!(info.flags & PROBE_RESULT_BINARY, 0);
    assert_ne!(info.flags & PROBE_RESULT_TRUNCATED, 0);
    assert_ne!(info.flags & PROBE_RESULT_COMPRESSED, 0);
    assert_eq!(info.codec, PROBE_CODEC_LZ4);
    assert_eq!(info.file_size, text_bytes.len() as u64);
    assert_eq!(info.bytes_read as usize, 256 * 1024);
    assert_eq!(info.raw_len, info.bytes_read);
    assert_eq!(info.total_len as usize, encoded.len());
    assert!(encoded.len() < info.raw_len as usize);
    let decoded =
        lfl_thumb_helper::codec::lz4_decompress(&encoded, info.raw_len as usize, 256 * 1024)
            .unwrap();
    assert_eq!(decoded, text_bytes[..256 * 1024]);

    helper.send_probe(52, &binary, PROBE_REQUEST_FLAG_ALLOW_COMPRESSION, None);
    let (info, encoded) = helper.recv_probe_all(52);
    assert_eq!(info.status, Status::Ok);
    assert_ne!(info.flags & PROBE_RESULT_BINARY, 0);
    assert_eq!(info.file_size, 13);
    assert_eq!(info.raw_len, 0);
    assert_eq!(info.total_len, 0);
    assert!(encoded.is_empty());

    helper.send_probe(53, &empty, PROBE_REQUEST_FLAG_ALLOW_COMPRESSION, None);
    let (info, encoded) = helper.recv_probe_all(53);
    assert_eq!(info.status, Status::Ok);
    assert_eq!(info.flags, 0);
    assert_eq!(info.file_size, 0);
    assert_eq!(info.bytes_read, 0);
    assert_eq!(info.total_len, 0);
    assert!(encoded.is_empty());

    helper.send_probe(54, &text, 0, None);
    let (info, encoded) = helper.recv_probe_all(54);
    assert_eq!(info.codec, PROBE_CODEC_RAW);
    assert_eq!(info.flags & PROBE_RESULT_COMPRESSED, 0);
    assert_eq!(encoded, text_bytes[..256 * 1024]);

    helper.send_probe(
        55,
        &text,
        PROBE_REQUEST_FLAG_ALLOW_COMPRESSION,
        Some(mtime_secs(&text) + 1),
    );
    let (info, _) = helper.recv_probe_all(55);
    assert_eq!(info.status, Status::SourceChanged);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn stream_read_compresses_adaptively_ranges_and_digests() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let text = temp.path().join("notes.txt");
    let video = temp.path().join("clip.bin");
    let text_bytes = "streaming line with 文本 and repeated content\n"
        .repeat(6000)
        .into_bytes();
    std::fs::write(&text, &text_bytes).unwrap();
    let mut state = 0x9e3779b97f4a7c15u64;
    let mut video_bytes = Vec::with_capacity(180 * 1024);
    for _ in 0..180 * 1024 {
        state = state.wrapping_mul(6364136223846793005).wrapping_add(1);
        video_bytes.push((state >> 33) as u8);
    }
    std::fs::write(&video, &video_bytes).unwrap();

    let mut helper = Helper::spawn(&cache);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 16 * 1024 * 1024));
    assert_ne!(
        ack.capabilities & lfl_thumb_helper::protocol::CAP_STREAM_READ,
        0
    );

    // Offset/length range of compressible text: adaptively compressed and
    // the EOF digest covers exactly the raw requested bytes.
    let rid = 71;
    helper.send_stream(rid, &text, 100, 180_000, STREAM_REQUEST_FLAG_ADAPTIVE, None);
    helper.stream_credit(rid, STREAM_MAX_CREDIT);
    let (chunks, digest) = helper.recv_stream_all(rid);
    let mut reassembled = Vec::new();
    let mut expected_offset = 100u64;
    for (offset, codec, raw) in &chunks {
        assert_eq!(*offset, expected_offset);
        assert_eq!(*codec, PROBE_CODEC_LZ4);
        expected_offset += raw.len() as u64;
        reassembled.extend_from_slice(raw);
    }
    assert_eq!(expected_offset, 100 + 180_000);
    assert_eq!(reassembled, text_bytes[100..180_100]);
    assert_eq!(digest, sha256(&reassembled));

    // Incompressible input: first chunk fails the 10% test, so that chunk and
    // every following chunk pass through raw with no compression overhead.
    let rid = 72;
    helper.send_stream(
        rid,
        &video,
        0,
        0,
        STREAM_REQUEST_FLAG_ADAPTIVE | STREAM_REQUEST_FLAG_READ_TO_EOF,
        None,
    );
    helper.stream_credit(rid, STREAM_MAX_CREDIT);
    let (chunks, digest) = helper.recv_stream_all(rid);
    let mut reassembled = Vec::new();
    for (_, codec, raw) in &chunks {
        assert_eq!(*codec, PROBE_CODEC_RAW);
        reassembled.extend_from_slice(raw);
    }
    assert_eq!(reassembled, video_bytes);
    assert_eq!(digest, sha256(&video_bytes));

    // Stale source identity is a per-request error, not a protocol crash.
    let rid = 73;
    helper.send_stream(rid, &video, 0, 10, 0, Some(mtime_secs(&video) + 1));
    helper.stream_credit(rid, STREAM_MAX_CREDIT);
    let frame = helper.expect_frame(WAIT);
    assert_eq!(frame.typ, FrameType::StreamData);
    assert_eq!(frame.request_id, rid);
    let (info, data) = parse_stream_data(&frame.payload).unwrap();
    assert_eq!(info.status, Status::SourceChanged);
    assert!(data.is_empty());

    helper.send_frame(FrameType::Ping, 0, 0, b"streamok");
    assert_eq!(helper.expect_frame(WAIT).payload, b"streamok".as_slice());
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn stream_cancel_wakes_credit_wait_and_keeps_ping_responsive() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let path = temp.path().join("noise.bin");
    let mut state = 0x1234_5678u32;
    let data: Vec<u8> = (0..400_000)
        .map(|_| {
            state = state.wrapping_mul(1664525).wrapping_add(1013904223);
            (state >> 24) as u8
        })
        .collect();
    std::fs::write(&path, &data).unwrap();
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 16 * 1024 * 1024));
    helper.send_stream(75, &path, 0, 0, STREAM_REQUEST_FLAG_READ_TO_EOF, None);
    // Enough for two 60 KiB raw chunks but not the next reservation.
    helper.stream_credit(75, 128 * 1024);
    let mut received = 0usize;
    while received < 2 {
        let frame = helper.expect_frame(WAIT);
        assert_eq!(frame.typ, FrameType::StreamData);
        let (info, chunk) = parse_stream_data(&frame.payload).unwrap();
        assert_eq!(info.status, Status::Ok);
        received += 1;
        assert!(chunk.len() <= 60 * 1024);
    }
    helper.send_frame(FrameType::Cancel, 75, 0, &[]);
    helper.send_frame(FrameType::Ping, 0, 0, b"ping-now");
    let pong = helper.expect_frame(WAIT);
    assert_eq!(pong.typ, FrameType::Pong);
    assert_eq!(pong.payload, b"ping-now");
    helper.expect_quiet(QUIET);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

fn decode_dir_names(data: &[u8]) -> Vec<(String, u8, u32)> {
    let mut out = Vec::new();
    let mut pos = 0usize;
    while pos < data.len() {
        let n = u16::from_le_bytes([data[pos], data[pos + 1]]) as usize;
        let kind = data[pos + 2];
        let mode = u32::from_le_bytes(data[pos + 24..pos + 28].try_into().unwrap());
        let name = std::str::from_utf8(&data[pos + 28..pos + 28 + n])
            .unwrap()
            .to_owned();
        out.push((name, kind, mode));
        pos += 28 + n;
    }
    out
}

#[test]
fn list_dir_streams_batches_and_cancel_stops_without_tail() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let dir = temp.path().join("many");
    std::fs::create_dir(&dir).unwrap();
    for i in 0..300 {
        std::fs::write(dir.join(format!("file-{i:04}.txt")), b"x").unwrap();
    }
    std::fs::create_dir(dir.join("subdir")).unwrap();
    std::fs::write(dir.join(".hidden"), b"h").unwrap();
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 16 * 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);
    let payload = encode_list_dir_request(&lfl_thumb_helper::protocol::ListDirRequest {
        path_bytes: posix_path(&dir).into_bytes(),
    });
    helper.send_frame(FrameType::ListDirRequest, 81, 0, &payload);
    let mut names = Vec::new();
    let mut seq = 0u32;
    let mut batches = 0usize;
    loop {
        let frame = helper.expect_frame(WAIT);
        assert_eq!(frame.typ, FrameType::ListDirData);
        assert_eq!((frame.request_id, frame.seq), (81, seq));
        seq += 1;
        let (info, data) = parse_list_dir_data(&frame.payload).unwrap();
        assert_eq!(info.status, Status::Ok);
        if info.flags & lfl_thumb_helper::protocol::LIST_DIR_FLAG_FINAL != 0 {
            assert_eq!(info.entry_count, 0);
            assert!(data.is_empty());
            break;
        }
        batches += 1;
        let decoded = decode_dir_names(data);
        assert_eq!(decoded.len() as u32, info.entry_count);
        names.extend(decoded);
    }
    assert!(
        batches >= 3,
        "300 entries should span multiple 128-entry batches"
    );
    assert_eq!(names.len(), 302);
    assert!(names.iter().any(|(n, kind, _)| n == "subdir" && *kind == 1));
    assert!(names
        .iter()
        .any(|(n, kind, _)| n == "file-0000.txt" && *kind == 0));
    assert!(names.iter().any(|(n, _, _)| n == ".hidden"));
    assert!(!names.iter().any(|(n, _, _)| n == "." || n == ".."));

    // Cancellation during a large listing stops the readdir loop; Ping is
    // answered and no trailing batches arrive.
    helper.send_frame(FrameType::ListDirRequest, 82, 0, &payload);
    let first = helper.expect_frame(WAIT);
    assert_eq!(first.typ, FrameType::ListDirData);
    helper.send_frame(FrameType::Cancel, 82, 0, &[]);
    helper.send_frame(FrameType::Ping, 0, 0, b"dirping!");
    loop {
        let frame = helper.expect_frame(WAIT);
        if frame.typ == FrameType::Pong {
            assert_eq!(frame.payload, b"dirping!");
            break;
        }
        // A batch already on the wire before Cancel was read is allowed; once
        // Pong arrives the canceled listing must be completely silent.
        assert_eq!(frame.typ, FrameType::ListDirData);
        assert_eq!(frame.request_id, 82);
    }
    // Drain nothing else; a late Pong is not expected and no ListDirData for
    // the canceled id may appear.
    match helper.recv(QUIET) {
        Ok(Some(frame)) => panic!("unexpected trailing frame after ListDir cancel: {frame:?}"),
        Ok(None) => {}
        Err(err) => panic!("stdout protocol error after cancel: {err}"),
    }
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

fn mp4_box(typ: &[u8; 4], body: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(8 + body.len());
    out.extend_from_slice(&((8 + body.len()) as u32).to_be_bytes());
    out.extend_from_slice(typ);
    out.extend_from_slice(body);
    out
}

#[test]
fn video_probe_reports_tail_moov_risk_and_stale_source() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let path = temp.path().join("clip.mp4");
    let ftyp = mp4_box(b"ftyp", b"isom\0\0\x02\0isom");
    let mdat = mp4_box(b"mdat", &[0u8; 64]);
    let moov = mp4_box(b"moov", &[]);
    let bytes = [ftyp.clone(), mdat.clone(), moov.clone()].concat();
    let moov_offset = (ftyp.len() + mdat.len()) as u64;
    std::fs::write(&path, &bytes).unwrap();

    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 16 * 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);
    let posix = posix_path(&path);
    let payload = encode_video_probe_request(&lfl_thumb_helper::protocol::VideoProbeRequest {
        source_size: bytes.len() as u64,
        source_mtime_secs: mtime_secs(&path),
        path_bytes: posix.clone().into_bytes(),
    });
    helper.send_frame(FrameType::VideoProbeRequest, 91, 0, &payload);
    let frame = helper.expect_frame(WAIT);
    assert_eq!(frame.typ, FrameType::VideoProbeData);
    assert_eq!((frame.request_id, frame.seq), (91, 0));
    let info = parse_video_probe_data(&frame.payload).unwrap();
    assert_eq!(info.status, Status::Ok);
    assert_eq!(
        info.container,
        lfl_thumb_helper::protocol::VIDEO_CONTAINER_MP4
    );
    assert_ne!(info.flags & VIDEO_FLAG_RISK, 0);
    assert_ne!(info.flags & VIDEO_FLAG_MOOV_SEPARATE, 0);
    assert_eq!(info.moov_offset, moov_offset);
    assert_eq!(u64::from(info.moov_length), moov.len() as u64);

    let stale = encode_video_probe_request(&lfl_thumb_helper::protocol::VideoProbeRequest {
        source_size: bytes.len() as u64,
        source_mtime_secs: mtime_secs(&path) + 1,
        path_bytes: posix.into_bytes(),
    });
    helper.send_frame(FrameType::VideoProbeRequest, 92, 0, &stale);
    let frame = helper.expect_frame(WAIT);
    let info = parse_video_probe_data(&frame.payload).unwrap();
    assert_eq!(info.status, Status::SourceChanged);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn credit_gates_full_payload_multipart_cache_hit_and_clear() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let image_path = temp.path().join("noise-alpha.png");
    png_transparent_noise_128(&image_path);
    let original_file = std::fs::read(&image_path).unwrap();

    let mut helper = Helper::spawn(&cache);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 2 * 1024 * 1024));
    assert!(ack.cache_enabled && ack.cache_safe);

    // Initial credit is zero: a request must not produce ThumbData yet.
    helper.send_thumb(1, &image_path, 128, None, None);
    helper.expect_quiet(QUIET);
    let mut outstanding_credit: u64 = 0;

    // A small credit window is honored by clipping the chunk to the remaining
    // credit instead of waiting forever for a maximal 65516-byte frame.
    helper.grant_credit(1000);
    outstanding_credit += 1000;
    let first = helper.expect_frame(WAIT);
    outstanding_credit -= first.payload.len() as u64;
    assert_eq!(first.typ, FrameType::ThumbData);
    assert_eq!((first.request_id, first.seq), (1, 0));
    assert_eq!(first.payload.len(), 1000);
    let (info0, chunk0) = parse_thumb_data(&first.payload).unwrap();
    assert_eq!(info0.status, Status::Ok);
    assert_eq!(info0.format, ThumbFormat::Png);
    assert_eq!((info0.width, info0.height), (128, 128));
    assert_eq!(info0.flags & THUMB_FLAG_CACHE_HIT, 0);
    assert_eq!(info0.offset, 0);
    assert_eq!(chunk0.len(), 1000 - 48);
    assert!(
        info0.total_len as usize > chunk0.len(),
        "fixture must require multiple chunks, total={}",
        info0.total_len
    );

    // The clipped payload consumed all credit; the remainder waits.
    helper.expect_quiet(QUIET);
    let first_payload_len = 48u32 + 65468u32;
    helper.grant_credit(first_payload_len);
    outstanding_credit += u64::from(first_payload_len);

    let mut assembled = chunk0.to_vec();
    let mut expected_seq = 1u32;
    let remaining = info0.total_len as usize - assembled.len();
    let second_payload_len = remaining.min(65468) + 48;
    let second = helper.expect_frame(WAIT);
    outstanding_credit -= second.payload.len() as u64;
    assert_eq!(second.typ, FrameType::ThumbData);
    assert_eq!((second.request_id, second.seq), (1, expected_seq));
    assert_eq!(second.payload.len(), second_payload_len);
    let (info_second, chunk_second) = parse_thumb_data(&second.payload).unwrap();
    assert_eq!(info_second.offset as usize, assembled.len());
    assert_eq!(info_second.total_len, info0.total_len);
    assert_eq!(info_second.sha256, info0.sha256);
    assert_eq!(info_second.flags, info0.flags);
    assert!(!chunk_second.is_empty());
    assembled.extend_from_slice(chunk_second);
    expected_seq += 1;
    if assembled.len() < info0.total_len as usize {
        helper.expect_quiet(QUIET);
        let top_up = u64::from(MAX_CREDIT) - outstanding_credit;
        if top_up > 0 {
            helper.grant_credit(top_up as u32);
            outstanding_credit += top_up;
        }
    }

    while assembled.len() < info0.total_len as usize {
        let frame = helper.expect_frame(WAIT);
        outstanding_credit -= frame.payload.len() as u64;
        assert_eq!(frame.typ, FrameType::ThumbData);
        assert_eq!((frame.request_id, frame.seq), (1, expected_seq));
        let (info, chunk) = parse_thumb_data(&frame.payload).unwrap();
        assert_eq!(info.offset as usize, assembled.len());
        assert_eq!(info.total_len, info0.total_len);
        assert_eq!(info.sha256, info0.sha256);
        assert_eq!(info.flags, info0.flags);
        assert!(!chunk.is_empty());
        assembled.extend_from_slice(chunk);
        expected_seq += 1;
        assert!(expected_seq <= 4);
    }
    if outstanding_credit < u64::from(MAX_CREDIT) {
        helper.grant_credit((u64::from(MAX_CREDIT) - outstanding_credit) as u32);
    }
    assert_eq!(assembled.len(), info0.total_len as usize);
    assert_eq!(sha256(&assembled), info0.sha256);
    let decoded = image::load_from_memory_with_format(&assembled, image::ImageFormat::Png)
        .unwrap()
        .to_rgba8();
    assert_eq!((decoded.width(), decoded.height()), (128, 128));
    assert!(decoded.pixels().any(|p| p[3] < 255));
    assert_eq!(std::fs::read(&image_path).unwrap(), original_file);

    // Second request is served from the persistent cache (flag bit 0), with
    // identical data and untouched source metadata.
    helper.send_thumb(2, &image_path, 128, None, None);
    let (hit_info, hit_data) = helper.recv_thumb_all(2);
    assert_eq!(hit_info.status, Status::Ok);
    assert_eq!(hit_info.format, ThumbFormat::Png);
    assert_ne!(hit_info.flags & THUMB_FLAG_CACHE_HIT, 0);
    assert_eq!(hit_data, assembled);
    assert_eq!(hit_info.sha256, info0.sha256);

    helper.send_frame(FrameType::CacheQuery, 200, 0, &[]);
    let stats_frame = helper.expect_frame(WAIT);
    let stats = parse_cache_stats(&stats_frame.payload).unwrap();
    assert_eq!(stats.entries, 1);
    assert!(stats.used_bytes > assembled.len() as u64);
    assert_eq!(stats.writes, 1);
    assert_eq!(stats.hits, 1);
    assert!(stats.misses >= 1);

    // Misaligned/duplicate or already-finished cancel is ignored.
    helper.send_frame(FrameType::Cancel, 2, 0, &[]);
    helper.send_frame(FrameType::Ping, 0, 0, b"stillok!");
    assert_eq!(helper.expect_frame(WAIT).typ, FrameType::Pong);

    helper.send_frame(FrameType::CacheClear, 201, 0, &[]);
    let cleared_frame = helper.expect_frame(WAIT);
    assert_eq!(cleared_frame.typ, FrameType::CacheCleared);
    assert_eq!((cleared_frame.request_id, cleared_frame.seq), (201, 0));
    let (removed_bytes, removed_entries) = parse_cache_cleared(&cleared_frame.payload).unwrap();
    assert_eq!(removed_entries, 1);
    assert!(removed_bytes >= assembled.len() as u64);

    helper.send_frame(FrameType::CacheQuery, 202, 0, &[]);
    let stats = parse_cache_stats(&helper.expect_frame(WAIT).payload).unwrap();
    assert_eq!(stats.entries, 0);
    assert_eq!(stats.used_bytes, 0);
    assert!(stats.enabled && stats.safe);
    assert_eq!(stats.hits, 1);
    assert_eq!(stats.writes, 1);

    // Cache is now a miss and regenerates an identical result.
    helper.send_thumb(3, &image_path, 128, None, None);
    let (miss_info, miss_data) = helper.recv_thumb_all(3);
    assert_eq!(miss_info.status, Status::Ok);
    assert_eq!(miss_info.flags & THUMB_FLAG_CACHE_HIT, 0);
    assert_eq!(miss_data, assembled);

    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
    assert_eq!(std::fs::read(&image_path).unwrap(), original_file);
}

#[test]
fn cancel_before_output_and_after_partial_result_suppresses_remaining_frames() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let image_path = temp.path().join("noise-alpha.png");
    png_transparent_noise_128(&image_path);
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));

    // Queued/ready request canceled while credit is zero: even after credit,
    // no ThumbData or canceled error frame is emitted.
    helper.send_thumb(1, &image_path, 128, None, None);
    helper.send_frame(FrameType::Cancel, 1, 0, &[]);
    helper.grant_credit(MAX_CREDIT);
    helper.send_frame(FrameType::Ping, 0, 0, b"cancelok");
    let frame = helper.expect_frame(WAIT);
    assert_eq!(frame.typ, FrameType::Pong);
    assert_eq!(frame.payload, b"cancelok");

    // Let the canceled request's worker finish before the next part.
    std::thread::sleep(Duration::from_millis(150));

    // Cancel after a first chunk was sent and while the rest waits for credit.
    // Re-open with a separate helper so the outstanding credit is controlled.
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());

    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    helper.grant_credit(48 + 65468);
    helper.send_thumb(4, &image_path, 128, None, None);
    let first = helper.expect_frame(WAIT);
    assert_eq!(first.typ, FrameType::ThumbData);
    assert_eq!((first.request_id, first.seq), (4, 0));
    let (info, _) = parse_thumb_data(&first.payload).unwrap();
    assert_eq!(info.status, Status::Ok);
    assert!(info.total_len > 65468);
    helper.expect_quiet(QUIET);
    helper.send_frame(FrameType::Cancel, 4, 0, &[]);
    helper.grant_credit(MAX_CREDIT);
    helper.send_frame(FrameType::Ping, 0, 0, b"aftercxl");
    let frame = helper.expect_frame(WAIT);
    assert_eq!(
        frame.typ,
        FrameType::Pong,
        "remaining chunks must be suppressed"
    );
    assert_eq!(frame.payload, b"aftercxl");

    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn request_level_error_statuses_never_kill_helper() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(1024, 2000, 2000, 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);

    // Invalid path, never touches the filesystem.
    helper.send_thumb_raw_path(1, b"relative/a.png", 128, 0, 0);
    assert_eq!(helper.recv_error_status(1).0.status, Status::InvalidRequest);
    helper.send_thumb_raw_path(2, b"/a/../b.png", 128, 0, 0);
    assert_eq!(helper.recv_error_status(2).0.status, Status::InvalidRequest);
    helper.send_thumb_raw_path(3, &[b'/', 0xff, b'a'], 128, 0, 0);
    assert_eq!(helper.recv_error_status(3).0.status, Status::InvalidRequest);

    // Valid path but out-of-range requested max_side.
    let tiny = temp.path().join("tiny.png");
    png_rgb(&tiny, 16, 16);
    helper.send_thumb(4, &tiny, 95, None, None);
    assert_eq!(helper.recv_error_status(4).0.status, Status::InvalidRequest);

    let posix = posix_path(&tiny);
    helper.send_thumb_raw_path(5, posix.as_bytes(), 128, 16, 1);
    assert_eq!(helper.recv_error_status(5).0.status, Status::SourceChanged);

    let missing = temp.path().join("no-such-file.png");
    helper.send_thumb_raw_path(6, posix_path(&missing).as_bytes(), 128, 123, 456);
    assert_eq!(helper.recv_error_status(6).0.status, Status::NotFound);

    let dir_posix = posix_path(temp.path());
    helper.send_thumb_raw_path(7, dir_posix.as_bytes(), 128, 0, 0);
    assert_eq!(helper.recv_error_status(7).0.status, Status::NotRegular);
    #[cfg(unix)]
    {
        let symlink_path = temp.path().join("tiny-link.png");
        std::os::unix::fs::symlink(&tiny, &symlink_path).unwrap();
        helper.send_thumb(8, &symlink_path, 128, None, None);
        assert_eq!(helper.recv_error_status(8).0.status, Status::NotRegular);
    }

    // Source byte limit is enforced before decode even with matching listing.
    let large = temp.path().join("large.bin");
    std::fs::write(&large, vec![0x11u8; 1025]).unwrap();
    helper.send_thumb(9, &large, 128, None, None);
    assert_eq!(helper.recv_error_status(9).0.status, Status::TooLarge);

    // 64x64 = 4096 declared pixels, above the 2000-pixel Hello limit.
    let too_many = temp.path().join("64.png");
    png_solid_rgb(&too_many, 64, 64);
    assert!(std::fs::metadata(&too_many).unwrap().len() <= 1024);
    helper.send_thumb(10, &too_many, 128, None, None);
    assert_eq!(helper.recv_error_status(10).0.status, Status::TooManyPixels);

    // Unsupported, corrupt, then a successful request to prove the queue is alive.
    let text = temp.path().join("note.txt");
    std::fs::write(&text, b"not an image").unwrap();
    helper.send_thumb(11, &text, 128, None, None);
    assert_eq!(helper.recv_error_status(11).0.status, Status::Unsupported);
    let bad = temp.path().join("broken.png");
    let mut bytes = std::fs::read(&tiny).unwrap();
    bytes[40] ^= 0x7F;
    std::fs::write(&bad, bytes).unwrap();
    helper.send_thumb(12, &bad, 128, None, None);
    assert_eq!(helper.recv_error_status(12).0.status, Status::Corrupt);

    helper.send_thumb(13, &tiny, 128, None, None);
    let (ok, data) = helper.recv_thumb_all(13);
    assert_eq!(ok.status, Status::Ok);
    assert_eq!(ok.format, ThumbFormat::Jpeg);
    assert_eq!((ok.width, ok.height), (16, 16));
    assert!(data.len() <= 131_072);
    assert_eq!(sha256(&data), ok.sha256);

    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn processing_timeout_returns_status_8_and_queue_recovers() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let slow = temp.path().join("large-unrecognized.bin");
    std::fs::write(&slow, vec![0xA5u8; 24 * 1024 * 1024]).unwrap();
    let tiny = temp.path().join("tiny.png");
    png_rgb(&tiny, 16, 16);

    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 1, 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);
    helper.send_thumb(1, &slow, 128, None, None);
    assert_eq!(
        helper.recv_error_status(1).0.status,
        Status::Timeout,
        "bounded read must observe the 1ms processing deadline"
    );
    helper.send_frame(FrameType::Ping, 0, 0, b"alive!!!");
    assert_eq!(helper.expect_frame(WAIT).typ, FrameType::Pong);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());

    // A fresh helper with the normal budget confirms the failure did not
    // corrupt cache state and a normal request still succeeds.
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);
    helper.send_thumb(2, &tiny, 128, None, None);
    let (ok, data) = helper.recv_thumb_all(2);
    assert_eq!(ok.status, Status::Ok);
    assert_eq!((ok.width, ok.height), (16, 16));
    assert_eq!(sha256(&data), ok.sha256);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn unavailable_cache_is_advertised_but_thumbnails_still_succeed() {
    let temp = tempdir().unwrap();
    let not_a_directory = temp.path().join("cache-file");
    std::fs::write(&not_a_directory, b"x").unwrap();
    let image_path = temp.path().join("tiny.png");
    png_rgb(&image_path, 32, 32);
    let mut helper = Helper::spawn(&not_a_directory);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    assert!(!ack.cache_enabled);
    assert!(!ack.cache_safe);
    helper.grant_credit(MAX_CREDIT);
    helper.send_thumb(1, &image_path, 128, None, None);
    let (first, first_data) = helper.recv_thumb_all(1);
    assert_eq!(first.status, Status::Ok);
    assert_eq!(first.flags & THUMB_FLAG_CACHE_HIT, 0);
    helper.send_thumb(2, &image_path, 128, None, None);
    let (second, second_data) = helper.recv_thumb_all(2);
    assert_eq!(second.status, Status::Ok);
    assert_eq!(second.flags & THUMB_FLAG_CACHE_HIT, 0);
    assert_eq!(first_data, second_data);
    helper.send_frame(FrameType::CacheQuery, 42, 0, &[]);
    let stats = parse_cache_stats(&helper.expect_frame(WAIT).payload).unwrap();
    assert!(!stats.enabled && !stats.safe);
    assert_eq!(stats.entries, 0);
    assert_eq!(stats.writes, 0);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn malformed_frames_and_credit_overflow_are_fatal() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");

    // Bad magic header.
    let mut helper = Helper::spawn(&cache);
    let mut bad = encode_frame(FrameType::Ping, 0, 0, b"12345678").unwrap();
    bad[0] = b'X';
    helper.send_raw(&bad);
    let status = helper.wait_exit_keep_stdin();
    assert!(
        !status.success(),
        "bad magic must exit non-zero: {status:?}"
    );

    // Type-specific length mismatch: Ping payload of 7 bytes.
    let mut helper = Helper::spawn(&cache);
    helper.send_frame(FrameType::Ping, 0, 0, b"1234567");
    let frame = helper.expect_frame(WAIT);
    assert_eq!(frame.typ, FrameType::Error);
    assert_eq!((frame.request_id, frame.seq), (0, 0));
    assert!(frame.payload.len() >= 2);
    let code = u16::from_le_bytes([frame.payload[0], frame.payload[1]]);
    assert_ne!(code, 0);
    assert!(std::str::from_utf8(&frame.payload[2..]).is_ok());
    let status = helper.wait_exit_keep_stdin();
    assert!(!status.success());

    // Wrong direction (helper-to-client frame sent to helper).
    let mut helper = Helper::spawn(&cache);
    helper.send_frame(FrameType::Pong, 0, 0, b"12345678");
    assert_eq!(helper.expect_frame(WAIT).typ, FrameType::Error);
    assert!(!helper.wait_exit_keep_stdin().success());

    // Request before Hello.
    let mut helper = Helper::spawn(&cache);
    helper.send_frame(FrameType::CacheQuery, 9, 0, &[]);
    assert_eq!(helper.expect_frame(WAIT).typ, FrameType::Error);
    assert!(!helper.wait_exit_keep_stdin().success());

    // Reserved frame flag set.
    let mut helper = Helper::spawn(&cache);
    let mut bad_flags = encode_frame(
        FrameType::Hello,
        0,
        0,
        &encode_hello(&hello(1024 * 1024, 1_000_000, 1000, 1024 * 1024)),
    )
    .unwrap();
    bad_flags[6] = 1;
    helper.send_raw(&bad_flags);
    assert!(!helper.wait_exit_keep_stdin().success());

    // Credit accumulation above 2 MiB is fatal.
    let mut helper = Helper::spawn(&cache);
    helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    helper.grant_credit(MAX_CREDIT);
    helper.grant_credit(1);
    let status = helper.wait_exit_keep_stdin();
    assert!(
        !status.success(),
        "credit overflow must exit non-zero: {status:?}"
    );
}

#[test]
fn clean_eof_exits_zero_and_bad_arguments_exit_nonzero() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let helper = Helper::spawn(&cache);
    let status = helper.wait_exit();
    assert!(
        status.success(),
        "stdin EOF should be a clean exit: {status:?}"
    );

    for args in [vec![], vec!["--help"], vec!["--stdio", "extra"]] {
        let output = Command::new(BIN).args(&args).output().unwrap();
        assert!(
            !output.status.success(),
            "invalid args {args:?} must fail: {:?}",
            output.status
        );
        assert!(output.stdout.is_empty(), "stdout must stay protocol-only");
    }
}

#[test]
fn small_credit_window_streams_chunks_without_deadlock() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let image_path = temp.path().join("noise-alpha.png");
    png_transparent_noise_128(&image_path);
    let mut helper = Helper::spawn(&cache);
    let ack = helper.handshake(hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024));
    assert!(ack.cache_enabled && ack.cache_safe);
    helper.send_thumb(1, &image_path, 128, None, None);
    helper.grant_credit(4096);

    let mut assembled = Vec::new();
    let mut expected_seq = 0u32;
    let mut first_info: Option<ThumbDataInfo> = None;
    loop {
        let frame = helper.expect_frame(WAIT);
        assert_eq!(frame.typ, FrameType::ThumbData);
        assert_eq!(frame.request_id, 1);
        assert_eq!(frame.seq, expected_seq);
        assert!(
            frame.payload.len() <= 4096,
            "frame payload {} exceeds granted window",
            frame.payload.len()
        );
        let (info, chunk) = parse_thumb_data(&frame.payload).unwrap();
        assert_eq!(info.status, Status::Ok);
        assert_eq!(info.offset as usize, assembled.len());
        assert!(!chunk.is_empty());
        if let Some(previous) = first_info {
            assert_eq!(info.total_len, previous.total_len);
            assert_eq!(info.sha256, previous.sha256);
            assert_eq!(info.format, previous.format);
        } else {
            assert_eq!(info.offset, 0);
            assert_eq!(info.format, ThumbFormat::Png);
            assert!(info.total_len as usize > 4096);
            first_info = Some(info);
        }
        assembled.extend_from_slice(chunk);
        expected_seq += 1;
        if assembled.len() == info.total_len as usize {
            break;
        }
        // Replenish exactly the consumed payload bytes, as the Go client does.
        helper.grant_credit(frame.payload.len() as u32);
        assert!(expected_seq < 64, "too many chunks for 4 KiB window");
    }
    let info = first_info.unwrap();
    assert_eq!(sha256(&assembled), info.sha256);
    let decoded = image::load_from_memory_with_format(&assembled, image::ImageFormat::Png)
        .unwrap()
        .to_rgba8();
    assert_eq!((decoded.width(), decoded.height()), (128, 128));
    assert!(decoded.pixels().any(|p| p[3] < 255));
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn zero_cache_ttl_disables_persistent_cache() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let image_path = temp.path().join("tiny.png");
    png_rgb(&image_path, 32, 32);
    let mut helper = Helper::spawn(&cache);
    let mut settings = hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024);
    settings.cache_ttl_secs = 0;
    let ack = helper.handshake(settings);
    assert!(!ack.cache_enabled);
    assert!(!ack.cache_safe);
    helper.grant_credit(MAX_CREDIT);
    helper.send_thumb(1, &image_path, 128, None, None);
    let (first, first_data) = helper.recv_thumb_all(1);
    assert_eq!(first.status, Status::Ok);
    assert_eq!(first.flags & THUMB_FLAG_CACHE_HIT, 0);
    helper.send_thumb(2, &image_path, 128, None, None);
    let (second, second_data) = helper.recv_thumb_all(2);
    assert_eq!(second.status, Status::Ok);
    assert_eq!(second.flags & THUMB_FLAG_CACHE_HIT, 0);
    assert_eq!(first_data, second_data);
    helper.send_frame(FrameType::CacheQuery, 50, 0, &[]);
    let stats = parse_cache_stats(&helper.expect_frame(WAIT).payload).unwrap();
    assert!(!stats.enabled && !stats.safe);
    assert_eq!(stats.entries, 0);
    assert_eq!(stats.writes, 0);
    assert!(
        !cache.join("linux-file-look").exists(),
        "ttl=0 must not create or touch the persistent cache directory"
    );
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[test]
fn hello_max_side_bounds_thumbnail_requests() {
    let temp = tempdir().unwrap();
    let cache = temp.path().join("cache");
    let image_path = temp.path().join("tiny.png");
    png_rgb(&image_path, 16, 16);
    let mut helper = Helper::spawn(&cache);
    let mut settings = hello(32 * 1024 * 1024, 32_000_000, 2000, 1024 * 1024);
    settings.max_side = 96;
    let ack = helper.handshake(settings);
    assert!(ack.cache_enabled);
    helper.grant_credit(MAX_CREDIT);
    helper.send_thumb(1, &image_path, 128, None, None);
    assert_eq!(helper.recv_error_status(1).0.status, Status::InvalidRequest);
    helper.send_thumb(2, &image_path, 96, None, None);
    let (ok, data) = helper.recv_thumb_all(2);
    assert_eq!(ok.status, Status::Ok);
    assert_eq!((ok.width, ok.height), (16, 16));
    assert_eq!(sha256(&data), ok.sha256);
    helper.send_frame(FrameType::Shutdown, 0, 0, &[]);
    assert!(helper.wait_exit().success());
}

#[cfg(unix)]
#[test]
fn session_install_is_removed_only_after_clean_exit() {
    use std::os::unix::fs::PermissionsExt;

    let temp = tempdir().unwrap();
    let session = temp.path().join("s-a1B2c3");
    std::fs::create_dir(&session).unwrap();
    let installed = session.join("lfl-thumb-helper");
    std::fs::copy(BIN, &installed).unwrap();
    std::fs::set_permissions(&installed, std::fs::Permissions::from_mode(0o700)).unwrap();

    let mut child = Command::new(&installed)
        .arg("--stdio")
        .env("XDG_CACHE_HOME", temp.path().join("cache"))
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    drop(child.stdin.take());
    let status = child.wait().unwrap();
    assert!(status.success());
    assert!(
        !installed.exists(),
        "helper should unlink its session install"
    );
    assert!(
        !session.exists(),
        "empty s-<hex> directory should be removed"
    );
    assert!(
        Path::new(BIN).exists(),
        "cargo test binary must not be touched"
    );

    // A non-empty session directory keeps the helper unlinked but parent intact.
    let session = temp.path().join("s-deadbeef");
    std::fs::create_dir(&session).unwrap();
    let installed = session.join("lfl-thumb-helper");
    std::fs::copy(BIN, &installed).unwrap();
    std::fs::set_permissions(&installed, std::fs::Permissions::from_mode(0o700)).unwrap();
    let keep = session.join("keep.txt");
    std::fs::write(&keep, b"keep").unwrap();
    let mut child = Command::new(&installed)
        .arg("--stdio")
        .env("XDG_CACHE_HOME", temp.path().join("cache"))
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    drop(child.stdin.take());
    assert!(child.wait().unwrap().success());
    assert!(!installed.exists());
    assert_eq!(std::fs::read(&keep).unwrap(), b"keep");

    // Protocol errors (non-zero exit) also self-clean the exact install.
    let session = temp.path().join("s-badf00d");
    std::fs::create_dir(&session).unwrap();
    let installed = session.join("lfl-thumb-helper");
    std::fs::copy(BIN, &installed).unwrap();
    std::fs::set_permissions(&installed, std::fs::Permissions::from_mode(0o700)).unwrap();
    let mut child = Command::new(&installed)
        .arg("--stdio")
        .env("XDG_CACHE_HOME", temp.path().join("cache"))
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    {
        let mut stdin = child.stdin.take().unwrap();
        stdin.write_all(b"NOT-A-VALID-HEADER!!").unwrap();
    }
    let status = child.wait().unwrap();
    assert!(!status.success(), "malformed frame must exit non-zero");
    assert!(
        !installed.exists(),
        "non-argument error exits must also unlink the session install"
    );
    assert!(!session.exists());

    // Argument errors must leave the installed binary alone.
    let session = temp.path().join("s-a1150000");
    std::fs::create_dir(&session).unwrap();
    let installed = session.join("lfl-thumb-helper");
    std::fs::copy(BIN, &installed).unwrap();
    std::fs::set_permissions(&installed, std::fs::Permissions::from_mode(0o700)).unwrap();
    let output = Command::new(&installed).arg("--help").output().unwrap();
    assert!(!output.status.success());
    assert!(
        installed.exists(),
        "argument errors must not self-clean the installed binary"
    );
}
