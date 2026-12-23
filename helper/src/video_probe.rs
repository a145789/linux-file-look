//! Bounded, pure-Rust container header probing for MP4/MOV and MKV/WebM.
//! Never decodes media frames and never reads more than one 256 KiB head (for
//! EBML) or a bounded set of top-level headers plus at most 2 MiB of `moov`.

use crate::protocol::{
    Status, VideoProbeDataInfo, VIDEO_CONTAINER_MKV, VIDEO_CONTAINER_MOV, VIDEO_CONTAINER_MP4,
    VIDEO_CONTAINER_WEBM, VIDEO_FLAG_MOOV_SEPARATE, VIDEO_FLAG_RISK, VIDEO_MOOV_MAX_PREFETCH,
    VIDEO_PROBE_HEAD_BYTES,
};
use crate::source::OpenSource;

const MAX_TOP_LEVEL_BOXES: usize = 512;

struct ProbeRaw {
    container: u8,
    video_codec: String,
    audio_codec: String,
    moov_offset: u64,
    moov_length: u32,
    moov_separate: bool,
}

fn fourcc_label(codec: &str) -> String {
    match codec {
        "avc1" | "avc3" | "V_MPEG4/ISO/AVC" => "H.264".into(),
        "hvc1" | "hev1" | "V_MPEGH/ISO/HEVC" => "HEVC".into(),
        "vp09" | "V_VP9" => "VP9".into(),
        "av01" | "V_AV1" => "AV1".into(),
        "V_VP8" => "VP8".into(),
        "mp4v" => "MPEG-4".into(),
        "mp4a" | "A_AAC" => "AAC".into(),
        "Opus" | "A_OPUS" => "Opus".into(),
        "alac" => "ALAC".into(),
        "ac-3" | "A_AC3" => "AC-3".into(),
        "ec-3" | "A_EAC3" => "E-AC-3".into(),
        "vorbis" | "A_VORBIS" => "Vorbis".into(),
        "fLaC" | "A_FLAC" => "FLAC".into(),
        "A_MPEG/L3" => "MP3".into(),
        other => {
            let trimmed = other.trim_end_matches('\0');
            trimmed.chars().take(64).collect()
        }
    }
}

fn is_known_video(codec: &str) -> bool {
    matches!(codec, "H.264")
}

fn is_known_audio(codec: &str) -> bool {
    matches!(codec, "AAC" | "MP3")
}

fn child_payload<'a>(data: &'a [u8], wanted: &[u8; 4]) -> Option<&'a [u8]> {
    let mut pos = 0usize;
    while pos + 8 <= data.len() {
        let mut size = u32::from_be_bytes(data[pos..pos + 4].try_into().ok()?) as u64;
        let typ = &data[pos + 4..pos + 8];
        let mut header = 8usize;
        if size == 1 {
            if pos + 16 > data.len() {
                return None;
            }
            size = u64::from_be_bytes(data[pos + 8..pos + 16].try_into().ok()?);
            header = 16;
        } else if size == 0 {
            size = (data.len() - pos) as u64;
        }
        if size < header as u64 {
            return None;
        }
        let end = pos.checked_add(usize::try_from(size).ok()?)?;
        if end > data.len() {
            return None;
        }
        if typ == wanted {
            return Some(&data[pos + header..end]);
        }
        pos = end;
    }
    None
}

fn parse_moov_tracks(moov: &[u8]) -> (String, String) {
    let mut pos = 0usize;
    let mut video = String::new();
    let mut audio = String::new();
    let mut tracks = 0usize;
    while pos + 8 <= moov.len() && tracks < 256 {
        let mut size = u32::from_be_bytes(moov[pos..pos + 4].try_into().unwrap_or([0; 4])) as u64;
        let typ = &moov[pos + 4..pos + 8];
        let mut header = 8usize;
        if size == 1 {
            if pos + 16 > moov.len() {
                break;
            }
            size = u64::from_be_bytes(moov[pos + 8..pos + 16].try_into().unwrap_or([0; 8]));
            header = 16;
        } else if size == 0 {
            size = (moov.len() - pos) as u64;
        }
        let Ok(size_usize) = usize::try_from(size) else {
            break;
        };
        if size_usize < header || pos.saturating_add(size_usize) > moov.len() {
            break;
        }
        let payload = &moov[pos + header..pos + size_usize];
        if typ == b"trak" {
            tracks += 1;
            if let Some(mdia) = child_payload(payload, b"mdia") {
                let handler = child_payload(mdia, b"hdlr")
                    .and_then(|h| h.get(8..12))
                    .unwrap_or(b"");
                let track_type = if handler == b"vide" {
                    1
                } else if handler == b"soun" {
                    2
                } else {
                    0
                };
                if track_type != 0
                    && ((track_type == 1 && video.is_empty())
                        || (track_type == 2 && audio.is_empty()))
                {
                    let codec = child_payload(mdia, b"minf")
                        .and_then(|minf| child_payload(minf, b"stbl"))
                        .and_then(|stbl| child_payload(stbl, b"stsd"))
                        .and_then(|stsd| stsd.get(12..16))
                        .and_then(|raw| std::str::from_utf8(raw).ok())
                        .map(fourcc_label)
                        .unwrap_or_default();
                    if track_type == 1 {
                        video = codec;
                    } else {
                        audio = codec;
                    }
                }
            }
        }
        pos += size_usize;
    }
    (video, audio)
}

fn probe_mp4(
    opened: &mut OpenSource,
    file_size: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<ProbeRaw, Status> {
    let mut pos = 0u64;
    let mut boxes = 0usize;
    let mut brand = [0u8; 4];
    let mut moov_offset = 0u64;
    let mut moov_length = 0u64;
    let mut moov_parsed = None;
    let mut mdat_seen = false;
    let mut moov_after_mdat = false;
    let mut found_ftyp = false;
    while pos.saturating_add(8) <= file_size && boxes < MAX_TOP_LEVEL_BOXES {
        check()?;
        boxes += 1;
        opened.seek_to(pos, &mut *check)?;
        let header_len = usize::try_from((file_size - pos).min(16)).unwrap_or(8);
        let hdr = opened.read_prefix_exact(header_len, &mut *check)?;
        let size32 = u32::from_be_bytes(hdr[0..4].try_into().unwrap()) as u64;
        let typ = &hdr[4..8];
        let (size, header) = if size32 == 1 {
            if hdr.len() < 16 {
                return Err(Status::Corrupt);
            }
            (u64::from_be_bytes(hdr[8..16].try_into().unwrap()), 16u64)
        } else if size32 == 0 {
            (file_size - pos, 8u64)
        } else {
            (size32, 8u64)
        };
        if size < header || size > file_size - pos {
            return Err(Status::Corrupt);
        }
        if typ == b"ftyp" {
            found_ftyp = true;
            let take = usize::try_from((size - header).min(8)).unwrap_or(0);
            if take >= 4 {
                opened.seek_to(pos + header, &mut *check)?;
                let b = opened.read_prefix_exact(take, &mut *check)?;
                brand.copy_from_slice(&b[..4]);
            }
        } else if typ == b"mdat" {
            mdat_seen = true;
        } else if typ == b"moov" {
            moov_offset = pos;
            moov_length = size;
            moov_after_mdat = mdat_seen;
            let payload_len = size - header;
            if payload_len <= VIDEO_MOOV_MAX_PREFETCH {
                opened.seek_to(pos + header, &mut *check)?;
                let body = opened.read_prefix_exact(payload_len as usize, &mut *check)?;
                moov_parsed = Some(parse_moov_tracks(&body));
            }
        }
        let next = pos + size;
        if next <= pos {
            return Err(Status::Corrupt);
        }
        pos = next;
    }
    if !found_ftyp && moov_offset == 0 {
        return Err(Status::Unsupported);
    }
    let (video, audio) = moov_parsed.unwrap_or_default();
    Ok(ProbeRaw {
        container: if &brand == b"qt  " {
            VIDEO_CONTAINER_MOV
        } else {
            VIDEO_CONTAINER_MP4
        },
        video_codec: video,
        audio_codec: audio,
        moov_offset,
        moov_length: if moov_offset > 0 && moov_length <= VIDEO_MOOV_MAX_PREFETCH {
            moov_length as u32
        } else {
            0
        },
        moov_separate: moov_offset > 0 && moov_after_mdat,
    })
}

fn read_vint(data: &[u8], pos: &mut usize, keep_marker: bool) -> Option<(u64, bool)> {
    let first = *data.get(*pos)?;
    if first == 0 {
        return None;
    }
    let len = first.leading_zeros() as usize + 1;
    if len > 8 || *pos + len > data.len() {
        return None;
    }
    let marker = 1u8 << (8 - len);
    let mut value = if keep_marker {
        first as u64
    } else {
        (first & (marker - 1)) as u64
    };
    for byte in &data[*pos + 1..*pos + len] {
        value = (value << 8) | u64::from(*byte);
    }
    *pos += len;
    let all_ones = if len == 8 {
        u64::MAX >> 8
    } else {
        (1u64 << (7 * len)) - 1
    };
    Some((value, !keep_marker && value == all_ones))
}

struct EbmlState {
    doc_type: String,
    container: u8,
    video: String,
    audio: String,
}

fn parse_track_entry(data: &[u8], state: &mut EbmlState) {
    let mut pos = 0usize;
    let mut track_type = 0u8;
    let mut codec = String::new();
    while pos < data.len() {
        let Some((id, _)) = read_vint(data, &mut pos, true) else {
            break;
        };
        let Some((size, _unknown)) = read_vint(data, &mut pos, false) else {
            break;
        };
        let Ok(size) = usize::try_from(size) else {
            break;
        };
        if pos.saturating_add(size) > data.len() {
            break;
        }
        match id {
            0x83 if size >= 1 => track_type = data[pos],
            0x86 => {
                if let Ok(text) = std::str::from_utf8(&data[pos..pos + size]) {
                    codec = fourcc_label(text.trim_end_matches('\0'));
                }
            }
            _ => {}
        }
        pos += size;
    }
    if track_type == 1 && state.video.is_empty() {
        state.video = codec;
    } else if track_type == 2 && state.audio.is_empty() {
        state.audio = codec;
    }
}

fn parse_tracks(data: &[u8], state: &mut EbmlState) {
    let mut pos = 0usize;
    let mut tracks = 0usize;
    while pos < data.len() && tracks < 4096 {
        let Some((id, _)) = read_vint(data, &mut pos, true) else {
            break;
        };
        let Some((size, unknown)) = read_vint(data, &mut pos, false) else {
            break;
        };
        let end = if unknown {
            data.len()
        } else {
            match usize::try_from(size).ok().and_then(|n| pos.checked_add(n)) {
                Some(v) if v <= data.len() => v,
                _ => break,
            }
        };
        if id == 0xAE {
            parse_track_entry(&data[pos..end], state);
            tracks += 1;
        }
        pos = end;
    }
}

fn walk_ebml(data: &[u8], start: usize, end: usize, depth: usize, state: &mut EbmlState) {
    if depth > 8 {
        return;
    }
    let mut pos = start;
    let mut count = 0usize;
    while pos < end && count < 8192 {
        count += 1;
        let Some((id, _)) = read_vint(data, &mut pos, true) else {
            return;
        };
        let Some((size, unknown)) = read_vint(data, &mut pos, false) else {
            return;
        };
        let payload_end = if unknown {
            end
        } else {
            match usize::try_from(size).ok().and_then(|n| pos.checked_add(n)) {
                Some(v) if v <= end => v,
                _ => return,
            }
        };
        match id {
            0x4282 => {
                if let Ok(text) = std::str::from_utf8(&data[pos..payload_end]) {
                    state.doc_type = text.trim_end_matches('\0').to_ascii_lowercase();
                }
            }
            0x1A45DFA3 | 0x18538067 => walk_ebml(data, pos, payload_end, depth + 1, state),
            0x1654AE6B => parse_tracks(&data[pos..payload_end], state),
            0x1F43B675 => return,
            _ => {}
        }
        if unknown {
            return;
        }
        pos = payload_end;
    }
}

fn probe_mkv(
    opened: &mut OpenSource,
    file_size: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<ProbeRaw, Status> {
    let len = usize::try_from(file_size.min(VIDEO_PROBE_HEAD_BYTES as u64)).unwrap_or(0);
    opened.seek_to(0, &mut *check)?;
    let data = opened.read_prefix_exact(len, &mut *check)?;
    if data.len() < 4 || data[0..4] != [0x1A, 0x45, 0xDF, 0xA3] {
        return Err(Status::Unsupported);
    }
    let mut state = EbmlState {
        doc_type: String::new(),
        container: VIDEO_CONTAINER_MKV,
        video: String::new(),
        audio: String::new(),
    };
    walk_ebml(&data, 0, data.len(), 0, &mut state);
    state.container = if state.doc_type == "webm" {
        VIDEO_CONTAINER_WEBM
    } else {
        VIDEO_CONTAINER_MKV
    };
    Ok(ProbeRaw {
        container: state.container,
        video_codec: state.video,
        audio_codec: state.audio,
        moov_offset: 0,
        moov_length: 0,
        moov_separate: false,
    })
}

pub fn probe_video(
    opened: &mut OpenSource,
    file_size: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<VideoProbeDataInfo, Status> {
    if file_size < 8 {
        return Err(Status::Unsupported);
    }
    opened.seek_to(0, &mut *check)?;
    let signature = opened.read_prefix_exact(8, &mut *check)?;
    let raw = if &signature[4..8] == b"ftyp"
        || &signature[4..8] == b"moov"
        || &signature[4..8] == b"mdat"
    {
        probe_mp4(opened, file_size, check)?
    } else if signature[0..4] == [0x1A, 0x45, 0xDF, 0xA3] {
        probe_mkv(opened, file_size, check)?
    } else {
        return Err(Status::Unsupported);
    };
    let risk = !is_known_video(&raw.video_codec)
        || (!raw.audio_codec.is_empty() && !is_known_audio(&raw.audio_codec));
    let mut flags = 0u8;
    if risk {
        flags |= VIDEO_FLAG_RISK;
    }
    if raw.moov_separate {
        flags |= VIDEO_FLAG_MOOV_SEPARATE;
    }
    Ok(VideoProbeDataInfo {
        status: Status::Ok,
        container: raw.container,
        flags,
        video_codec: raw.video_codec,
        audio_codec: raw.audio_codec,
        moov_offset: raw.moov_offset,
        moov_length: raw.moov_length,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn bx(typ: &[u8; 4], body: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(8 + body.len());
        out.extend_from_slice(&((8 + body.len()) as u32).to_be_bytes());
        out.extend_from_slice(typ);
        out.extend_from_slice(body);
        out
    }

    fn full_box(typ: &[u8; 4], body: &[u8]) -> Vec<u8> {
        let mut payload = vec![0u8; 4];
        payload.extend_from_slice(body);
        bx(typ, &payload)
    }

    fn sample_mp4(video: &[u8; 4], audio: &[u8; 4], mdat_first: bool) -> Vec<u8> {
        let ftyp = bx(b"ftyp", b"isom\0\0\x02\0isom");
        let mut stsd_body = vec![0u8; 4];
        stsd_body.extend_from_slice(&1u32.to_be_bytes());
        let mut entry = Vec::new();
        entry.extend_from_slice(video);
        entry.resize(32, 0);
        stsd_body.extend_from_slice(&((entry.len() + 8) as u32).to_be_bytes());
        stsd_body.extend_from_slice(&entry);
        let stsd = bx(b"stsd", &stsd_body);
        let stbl = bx(b"stbl", &stsd);
        let minf = bx(b"minf", &stbl);
        let hdlr = full_box(
            b"hdlr",
            &[0u8; 4]
                .iter()
                .copied()
                .chain(*b"vide")
                .chain([0u8; 12])
                .collect::<Vec<_>>(),
        );
        let mdia = bx(b"mdia", &[hdlr.clone(), minf].concat());
        let mut video_trak = bx(b"trak", &mdia);
        // Audio track.
        let mut astsd_body = vec![0u8; 4];
        astsd_body.extend_from_slice(&1u32.to_be_bytes());
        let mut aentry = Vec::new();
        aentry.extend_from_slice(audio);
        aentry.resize(32, 0);
        astsd_body.extend_from_slice(&((aentry.len() + 8) as u32).to_be_bytes());
        astsd_body.extend_from_slice(&aentry);
        let astsd = bx(b"stsd", &astsd_body);
        let aminf = bx(b"minf", &bx(b"stbl", &astsd));
        let ahdlr = full_box(
            b"hdlr",
            &[0u8; 4]
                .iter()
                .copied()
                .chain(*b"soun")
                .chain([0u8; 12])
                .collect::<Vec<_>>(),
        );
        let amdia = bx(b"mdia", &[ahdlr, aminf].concat());
        let audio_trak = bx(b"trak", &amdia);
        video_trak.extend_from_slice(&audio_trak);
        let moov = bx(b"moov", &video_trak);
        let mdat = bx(b"mdat", &vec![0u8; 1000]);
        if mdat_first {
            [ftyp, mdat, moov].concat()
        } else {
            [ftyp, moov, mdat].concat()
        }
    }

    fn pod(name: &str, bytes: &[u8]) -> (tempfile::TempDir, std::path::PathBuf, String) {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join(name);
        std::fs::write(&path, bytes).unwrap();
        let posix = posix_path(&path);
        (temp, path, posix)
    }

    fn posix_path(path: &std::path::Path) -> String {
        #[cfg(unix)]
        {
            path.to_str().unwrap().to_owned()
        }
        #[cfg(not(unix))]
        {
            crate::source::host_path_for_test(path)
        }
    }

    fn mtime_secs(path: &std::path::Path) -> i64 {
        use std::time::UNIX_EPOCH;
        match std::fs::metadata(path)
            .unwrap()
            .modified()
            .unwrap()
            .duration_since(UNIX_EPOCH)
        {
            Ok(delta) => delta.as_secs() as i64,
            Err(err) => -(err.duration().as_secs() as i64),
        }
    }

    #[test]
    fn mp4_and_mov_probe_codecs_and_tail_moov() {
        let bytes = sample_mp4(b"hvc1", b"Opus", true);
        let (_temp, path, posix) = pod("tail.mov", &bytes);
        let mtime = mtime_secs(&path);
        let mut opened = crate::source::open_source(&posix, bytes.len() as u64, mtime).unwrap();
        let info = probe_video(&mut opened, bytes.len() as u64, &mut || Ok(())).unwrap();
        assert_eq!(info.container, VIDEO_CONTAINER_MP4);
        assert_eq!(info.video_codec, "HEVC");
        assert_eq!(info.audio_codec, "Opus");
        assert_ne!(info.flags & VIDEO_FLAG_RISK, 0);
        assert_ne!(info.flags & VIDEO_FLAG_MOOV_SEPARATE, 0);
        assert!(info.moov_offset > 0 && info.moov_length > 0);
        assert_eq!(
            info.moov_offset + u64::from(info.moov_length),
            bytes.len() as u64
        );
    }

    #[test]
    fn mp4_front_moov_known_codecs_and_exif_style_bad_boxes() {
        let bytes = sample_mp4(b"avc1", b"mp4a", false);
        let (_temp, path, posix) = pod("front.mp4", &bytes);
        let mtime = mtime_secs(&path);
        let mut opened = crate::source::open_source(&posix, bytes.len() as u64, mtime).unwrap();
        let info = probe_video(&mut opened, bytes.len() as u64, &mut || Ok(())).unwrap();
        assert_eq!(info.video_codec, "H.264");
        assert_eq!(info.audio_codec, "AAC");
        assert_eq!(info.flags & VIDEO_FLAG_RISK, 0);
        assert_eq!(info.flags & VIDEO_FLAG_MOOV_SEPARATE, 0);

        let bad = [0, 0, 0, 20, b'f', b't', b'y', b'p', 0, 0, 0, 0, 0, 0, 0];
        let (_t, p2, posix2) = pod("bad.mp4", &bad);
        let mut opened =
            crate::source::open_source(&posix2, bad.len() as u64, mtime_secs(&p2)).unwrap();
        assert!(probe_video(&mut opened, bad.len() as u64, &mut || Ok(())).is_err());
    }

    #[test]
    fn mkv_and_webm_probe_ebml_tracks() {
        fn vint_size(n: usize) -> Vec<u8> {
            if n < 127 {
                vec![0x80 | n as u8]
            } else {
                vec![0x40 | (n >> 8) as u8, (n & 0xff) as u8]
            }
        }
        fn el(id: &[u8], payload: &[u8]) -> Vec<u8> {
            let mut out = id.to_vec();
            out.extend_from_slice(&vint_size(payload.len()));
            out.extend_from_slice(payload);
            out
        }
        let ebml = el(&[0x1A, 0x45, 0xDF, 0xA3], &el(&[0x42, 0x82], b"webm"));
        let video_track = el(
            &[0xAE],
            &[el(&[0x83], &[1]), el(&[0x86], b"V_VP9")].concat(),
        );
        let audio_track = el(
            &[0xAE],
            &[el(&[0x83], &[2]), el(&[0x86], b"A_OPUS")].concat(),
        );
        let tracks = el(
            &[0x16, 0x54, 0xAE, 0x6B],
            &[video_track, audio_track].concat(),
        );
        let segment = el(
            &[0x18, 0x53, 0x80, 0x67],
            &el(&[0x15, 0x49, 0xA9, 0x66], &[])
                .into_iter()
                .chain(tracks)
                .collect::<Vec<_>>(),
        );
        let bytes = [ebml, segment].concat();
        let (_t, path, posix) = pod("clip.webm", &bytes);
        let mut opened =
            crate::source::open_source(&posix, bytes.len() as u64, mtime_secs(&path)).unwrap();
        let info = probe_video(&mut opened, bytes.len() as u64, &mut || Ok(())).unwrap();
        assert_eq!(info.container, VIDEO_CONTAINER_WEBM);
        assert_eq!(info.video_codec, "VP9");
        assert_eq!(info.audio_codec, "Opus");
        assert_ne!(info.flags & VIDEO_FLAG_RISK, 0);
        assert_eq!(info.moov_length, 0);
    }
}
