//! Bounded image decoding, EXIF orientation, aspect-preserving resize and
//! JPEG/PNG thumbnail encoding.

use std::io::Cursor;

use image::codecs::jpeg::JpegEncoder;
use image::codecs::png::{CompressionType, FilterType as PngFilterType, PngEncoder};
use image::error::ImageError;
use image::imageops::{resize, FilterType};
use image::metadata::Orientation;
use image::{
    DynamicImage, ExtendedColorType, ImageDecoder, ImageEncoder, ImageFormat, ImageReader,
};
use sha2::{Digest, Sha256};

use crate::protocol::{
    Status, ThumbFormat, MAX_MAX_SIDE, MAX_SOURCE_PIXELS, MAX_THUMB_BYTES, MIN_MAX_SIDE,
};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Thumbnail {
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub data: Vec<u8>,
    pub sha256: [u8; 32],
}

/// Parse the TIFF header/IFD0 carried inside a JPEG APP1 Exif segment and
/// return orientation 1..=8. Both little- and big-endian TIFF are supported.
/// Malformed metadata simply yields `None` (treated as orientation 1).
pub fn parse_tiff_orientation(tiff: &[u8]) -> Option<u8> {
    if tiff.len() < 8 {
        return None;
    }
    let little = match &tiff[0..2] {
        b"II" => true,
        b"MM" => false,
        _ => return None,
    };
    let u16_at = |off: usize| -> Option<u16> {
        let bytes: [u8; 2] = tiff.get(off..off + 2)?.try_into().ok()?;
        Some(if little {
            u16::from_le_bytes(bytes)
        } else {
            u16::from_be_bytes(bytes)
        })
    };
    let u32_at = |off: usize| -> Option<u32> {
        let bytes: [u8; 4] = tiff.get(off..off + 4)?.try_into().ok()?;
        Some(if little {
            u32::from_le_bytes(bytes)
        } else {
            u32::from_be_bytes(bytes)
        })
    };
    if u16_at(2)? != 42 {
        return None;
    }
    let ifd0 = u32_at(4)? as usize;
    let count = u16_at(ifd0)? as usize;
    for index in 0..count {
        let entry = ifd0.checked_add(2)?.checked_add(index.checked_mul(12)?)?;
        if entry.checked_add(12)? > tiff.len() {
            return None;
        }
        let tag = u16_at(entry)?;
        let kind = u16_at(entry + 2)?;
        let item_count = u32_at(entry + 4)?;
        if tag == 0x0112 && kind == 3 && item_count == 1 {
            let value = u16_at(entry + 8)?;
            return (1..=8).contains(&value).then_some(value as u8);
        }
    }
    None
}

/// Extract orientation from JPEG APP1 `Exif\0\0` segments appearing before
/// the start of scan. The parser is bounds-checked and never panics on
/// malformed data.
pub fn jpeg_exif_orientation(data: &[u8]) -> Option<u8> {
    if data.len() < 4 || data[0] != 0xFF || data[1] != 0xD8 {
        return None;
    }
    let mut pos = 2usize;
    while pos < data.len() {
        if data[pos] != 0xFF {
            // Outside a marker at the top level: stop scanning rather than
            // guessing through compressed entropy data.
            break;
        }
        while pos < data.len() && data[pos] == 0xFF {
            pos += 1;
        }
        if pos >= data.len() {
            break;
        }
        let marker = data[pos];
        pos += 1;
        // Standalone markers without a length field.
        if marker == 0x01 || marker == 0xD8 || (0xD0..=0xD7).contains(&marker) {
            continue;
        }
        // EOI or start-of-scan: no metadata after this point is considered.
        if marker == 0xD9 || marker == 0xDA {
            break;
        }
        if pos + 2 > data.len() {
            break;
        }
        let seg_len = u16::from_be_bytes([data[pos], data[pos + 1]]) as usize;
        if seg_len < 2 || pos.checked_add(seg_len).is_none_or(|end| end > data.len()) {
            break;
        }
        let seg = &data[pos + 2..pos + seg_len];
        if marker == 0xE1 && seg.len() >= 6 && &seg[..6] == b"Exif\0\0" {
            if let Some(orientation) = parse_tiff_orientation(&seg[6..]) {
                return Some(orientation);
            }
        }
        pos += seg_len;
    }
    None
}

/// zune-jpeg deliberately decodes some truncated entropy streams by filling
/// missing blocks. Automatic thumbnails must reject those as corrupt, so a
/// supported JPEG stream is required to contain an EOI marker. Byte-stuffing
/// inside entropy data (FF 00) cannot produce this marker by accident.
fn jpeg_has_eoi(data: &[u8]) -> bool {
    if data.len() < 4 || data[0] != 0xFF || data[1] != 0xD8 {
        return false;
    }
    // Walk marker segments up to the first SOS so an EOI byte pair embedded
    // in APP/EXIF metadata cannot make a truncated entropy stream look valid.
    let mut pos = 2usize;
    while pos + 1 < data.len() {
        if data[pos] != 0xFF {
            return false;
        }
        while pos < data.len() && data[pos] == 0xFF {
            pos += 1;
        }
        if pos >= data.len() {
            return false;
        }
        let marker = data[pos];
        pos += 1;
        if marker == 0x01 || marker == 0xD8 || (0xD0..=0xD7).contains(&marker) {
            continue;
        }
        if marker == 0xD9 {
            return false;
        }
        if pos + 2 > data.len() {
            return false;
        }
        let seg_len = u16::from_be_bytes([data[pos], data[pos + 1]]) as usize;
        if seg_len < 2 || pos.checked_add(seg_len).is_none_or(|end| end > data.len()) {
            return false;
        }
        if marker == 0xDA {
            let entropy_start = pos + seg_len;
            return data[entropy_start..]
                .windows(2)
                .any(|pair| pair[0] == 0xFF && pair[1] == 0xD9);
        }
        pos += seg_len;
    }
    false
}

/// Fit inside a square bounding box, preserving aspect ratio. Small images
/// are not upscaled; both output dimensions are at least one pixel.
pub fn fit_dimensions(width: u32, height: u32, max_side: u16) -> (u32, u32) {
    let limit = max_side as u32;
    let longest = width.max(height);
    if longest <= limit {
        return (width.max(1), height.max(1));
    }
    if width >= height {
        let out_h = ((u64::from(height) * u64::from(limit) + u64::from(longest) / 2)
            / u64::from(longest))
        .clamp(1, u64::from(limit)) as u32;
        (limit, out_h)
    } else {
        let out_w = ((u64::from(width) * u64::from(limit) + u64::from(longest) / 2)
            / u64::from(longest))
        .clamp(1, u64::from(limit)) as u32;
        (out_w, limit)
    }
}

fn map_decode_error(err: ImageError) -> Status {
    match err {
        ImageError::Unsupported(_) => Status::Unsupported,
        ImageError::Limits(_) => Status::TooManyPixels,
        ImageError::IoError(_)
        | ImageError::Decoding(_)
        | ImageError::Parameter(_)
        | ImageError::Encoding(_) => Status::Corrupt,
    }
}

/// Encode an RGB buffer as JPEG, lowering quality in steps if needed to honor
/// the hard byte ceiling. If even quality 1 exceeds the ceiling, returns
/// `too_large`.
pub(crate) fn encode_jpeg_capped(
    rgb: &image::RgbImage,
    requested_quality: u8,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Vec<u8>, Status> {
    let mut quality = requested_quality.clamp(1, 100);
    loop {
        check()?;
        let mut out = Vec::new();
        let mut encoder = JpegEncoder::new_with_quality(&mut out, quality);
        encoder
            .encode(
                rgb.as_raw(),
                rgb.width(),
                rgb.height(),
                ExtendedColorType::Rgb8,
            )
            .map_err(|_| Status::IoError)?;
        if out.len() <= max_output_bytes {
            return Ok(out);
        }
        let next = quality.saturating_sub(8).max(1);
        if next == quality {
            return Err(Status::TooLarge);
        }
        quality = next;
    }
}

fn encode_png_rgba(
    rgba: &image::RgbaImage,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Vec<u8>, Status> {
    check()?;
    let mut out = Vec::new();
    {
        let encoder =
            PngEncoder::new_with_quality(&mut out, CompressionType::Best, PngFilterType::Adaptive);
        encoder
            .write_image(
                rgba.as_raw(),
                rgba.width(),
                rgba.height(),
                ExtendedColorType::Rgba8,
            )
            .map_err(|_| Status::IoError)?;
    }
    check()?;
    if out.len() > max_output_bytes {
        return Err(Status::TooLarge);
    }
    Ok(out)
}

pub fn process_image(
    data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Thumbnail, Status> {
    process_image_with_limit(
        data,
        max_side,
        jpeg_quality,
        max_pixels,
        MAX_THUMB_BYTES,
        check,
    )
}

pub fn process_image_with_limit(
    data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Thumbnail, Status> {
    if !(MIN_MAX_SIDE..=MAX_MAX_SIDE).contains(&max_side)
        || !(1..=100).contains(&jpeg_quality)
        || max_output_bytes == 0
    {
        return Err(Status::InvalidRequest);
    }
    let effective_max_pixels = max_pixels.min(MAX_SOURCE_PIXELS);
    if effective_max_pixels == 0 {
        return Err(Status::InvalidRequest);
    }
    check()?;
    if data.len() > crate::protocol::MAX_SOURCE_BYTES as usize {
        return Err(Status::TooLarge);
    }
    if data.is_empty() {
        return Err(Status::Unsupported);
    }

    let reader = ImageReader::new(Cursor::new(data))
        .with_guessed_format()
        .map_err(|_| Status::Corrupt)?;
    let format = reader.format().ok_or(Status::Unsupported)?;
    if !matches!(
        format,
        ImageFormat::Jpeg
            | ImageFormat::Png
            | ImageFormat::Gif
            | ImageFormat::WebP
            | ImageFormat::Bmp
    ) {
        return Err(Status::Unsupported);
    }
    if format == ImageFormat::Jpeg && !jpeg_has_eoi(data) {
        return Err(Status::Corrupt);
    }
    check()?;
    let mut decoder = reader.into_decoder().map_err(map_decode_error)?;
    let (header_width, header_height) = decoder.dimensions();
    if header_width == 0 || header_height == 0 {
        return Err(Status::Corrupt);
    }
    let declared_pixels = u64::from(header_width) * u64::from(header_height);
    if declared_pixels > effective_max_pixels {
        return Err(Status::TooManyPixels);
    }

    // JPEG orientation is extracted from APP1 directly; other supported
    // formats have no orientation contract in v1 (WebP eXIf is applied as a
    // harmless extra if the decoder reports it).
    let orientation = if format == ImageFormat::Jpeg {
        jpeg_exif_orientation(data)
            .and_then(Orientation::from_exif)
            .unwrap_or(Orientation::NoTransforms)
    } else {
        decoder.orientation().unwrap_or(Orientation::NoTransforms)
    };

    check()?;
    let mut decoded = DynamicImage::from_decoder(decoder).map_err(map_decode_error)?;
    check()?;
    let actual_pixels = u64::from(decoded.width()) * u64::from(decoded.height());
    if actual_pixels > effective_max_pixels {
        return Err(Status::TooManyPixels);
    }
    if decoded.width() != header_width || decoded.height() != header_height {
        return Err(Status::Corrupt);
    }

    decoded.apply_orientation(orientation);
    check()?;

    let oriented_width = decoded.width();
    let oriented_height = decoded.height();
    if oriented_width == 0 || oriented_height == 0 {
        return Err(Status::Corrupt);
    }
    let (out_width, out_height) = fit_dimensions(oriented_width, oriented_height, max_side);

    let has_alpha_channel = decoded.color().has_alpha();
    let rgba_full = if has_alpha_channel {
        Some(decoded.to_rgba8())
    } else {
        None
    };
    let transparent = rgba_full
        .as_ref()
        .is_some_and(|rgba| rgba.pixels().any(|pixel| pixel.0[3] != 255));

    if transparent {
        let source = rgba_full.expect("rgba_full is present when transparent");
        let resized = if (out_width, out_height) != (oriented_width, oriented_height) {
            resize(&source, out_width, out_height, FilterType::Triangle)
        } else {
            source
        };
        check()?;
        let encoded = encode_png_rgba(&resized, max_output_bytes, check)?;
        let digest: [u8; 32] = Sha256::digest(&encoded).into();
        Ok(Thumbnail {
            format: ThumbFormat::Png,
            width: u16::try_from(out_width).map_err(|_| Status::TooLarge)?,
            height: u16::try_from(out_height).map_err(|_| Status::TooLarge)?,
            data: encoded,
            sha256: digest,
        })
    } else {
        let source = decoded.to_rgb8();
        let resized = if (out_width, out_height) != (oriented_width, oriented_height) {
            resize(&source, out_width, out_height, FilterType::Triangle)
        } else {
            source
        };
        check()?;
        let encoded = encode_jpeg_capped(&resized, jpeg_quality, max_output_bytes, check)?;
        let digest: [u8; 32] = Sha256::digest(&encoded).into();
        Ok(Thumbnail {
            format: ThumbFormat::Jpeg,
            width: u16::try_from(out_width).map_err(|_| Status::TooLarge)?,
            height: u16::try_from(out_height).map_err(|_| Status::TooLarge)?,
            data: encoded,
            sha256: digest,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::codecs::bmp::BmpEncoder;
    use image::codecs::gif::{GifEncoder, Repeat};
    use image::codecs::webp::WebPEncoder;
    use image::{Frame, ImageFormat, Rgb, RgbImage, Rgba, RgbaImage};

    fn no_interrupt() -> Result<(), Status> {
        Ok(())
    }

    fn encode_jpeg_fixture(image: &RgbImage, quality: u8) -> Vec<u8> {
        let mut out = Vec::new();
        JpegEncoder::new_with_quality(&mut out, quality)
            .encode(
                image.as_raw(),
                image.width(),
                image.height(),
                ExtendedColorType::Rgb8,
            )
            .unwrap();
        out
    }

    fn encode_png_rgb_fixture(image: &RgbImage) -> Vec<u8> {
        let mut out = Vec::new();
        PngEncoder::new(&mut out)
            .write_image(
                image.as_raw(),
                image.width(),
                image.height(),
                ExtendedColorType::Rgb8,
            )
            .unwrap();
        out
    }

    fn encode_png_rgba_fixture(image: &RgbaImage) -> Vec<u8> {
        let mut out = Vec::new();
        PngEncoder::new(&mut out)
            .write_image(
                image.as_raw(),
                image.width(),
                image.height(),
                ExtendedColorType::Rgba8,
            )
            .unwrap();
        out
    }

    fn encode_bmp_fixture(image: &RgbImage) -> Vec<u8> {
        let mut out = Vec::new();
        BmpEncoder::new(&mut out)
            .encode(
                image.as_raw(),
                image.width(),
                image.height(),
                ExtendedColorType::Rgb8,
            )
            .unwrap();
        out
    }

    fn encode_webp_fixture(image: &RgbaImage) -> Vec<u8> {
        let mut out = Vec::new();
        WebPEncoder::new_lossless(&mut out)
            .encode(
                image.as_raw(),
                image.width(),
                image.height(),
                ExtendedColorType::Rgba8,
            )
            .unwrap();
        out
    }

    fn riff_chunks(still_webp: &[u8]) -> Vec<u8> {
        assert_eq!(&still_webp[0..4], b"RIFF");
        assert_eq!(&still_webp[8..12], b"WEBP");
        let mut out = Vec::new();
        let mut pos = 12usize;
        while pos + 8 <= still_webp.len() {
            let len = u32::from_le_bytes(still_webp[pos + 4..pos + 8].try_into().unwrap()) as usize;
            let padded = len + (len & 1);
            let end = pos + 8 + padded;
            assert!(end <= still_webp.len());
            out.extend_from_slice(&still_webp[pos..end]);
            pos = end;
        }
        out
    }

    fn append_riff_chunk(out: &mut Vec<u8>, fourcc: &[u8; 4], payload: &[u8]) {
        out.extend_from_slice(fourcc);
        out.extend_from_slice(&(payload.len() as u32).to_le_bytes());
        out.extend_from_slice(payload);
        if payload.len() % 2 == 1 {
            out.push(0);
        }
    }

    fn u24_le(value: u32) -> [u8; 3] {
        let bytes = value.to_le_bytes();
        [bytes[0], bytes[1], bytes[2]]
    }

    /// Wrap two still VP8L images into a minimal animated WebP (VP8X + ANIM +
    /// two ANMF chunks) for first-frame testing without a libwebp dependency.
    fn encode_animated_webp(first: &RgbaImage, second: &RgbaImage) -> Vec<u8> {
        let width = first.width();
        let height = first.height();
        let mut body = Vec::new();
        let mut vp8x = vec![0x12]; // animation + alpha
        vp8x.extend_from_slice(&[0, 0, 0]);
        vp8x.extend_from_slice(&u24_le(width - 1));
        vp8x.extend_from_slice(&u24_le(height - 1));
        append_riff_chunk(&mut body, b"VP8X", &vp8x);
        append_riff_chunk(&mut body, b"ANIM", &[0u8; 6]);
        for (frame, duration) in [(first, 0u32), (second, 100u32)] {
            let mut anmf = Vec::new();
            anmf.extend_from_slice(&u24_le(0));
            anmf.extend_from_slice(&u24_le(0));
            anmf.extend_from_slice(&u24_le(width - 1));
            anmf.extend_from_slice(&u24_le(height - 1));
            anmf.extend_from_slice(&u24_le(duration));
            anmf.push(0);
            let still = encode_webp_fixture(frame);
            anmf.extend_from_slice(&riff_chunks(&still));
            append_riff_chunk(&mut body, b"ANMF", &anmf);
        }
        let mut out = b"RIFF".to_vec();
        out.extend_from_slice(&((body.len() + 4) as u32).to_le_bytes());
        out.extend_from_slice(b"WEBP");
        out.extend_from_slice(&body);
        out
    }

    fn encode_animated_gif(first: &RgbaImage, second: &RgbaImage) -> Vec<u8> {
        let mut out = Vec::new();
        {
            let mut encoder = GifEncoder::new_with_speed(&mut out, 10);
            encoder.set_repeat(Repeat::Infinite).unwrap();
            encoder.encode_frame(Frame::new(first.clone())).unwrap();
            encoder.encode_frame(Frame::new(second.clone())).unwrap();
        }
        out
    }

    fn decode_thumbnail(thumb: &Thumbnail) -> DynamicImage {
        let format = match thumb.format {
            ThumbFormat::Jpeg => ImageFormat::Jpeg,
            ThumbFormat::Png => ImageFormat::Png,
            ThumbFormat::None => panic!("no image format"),
        };
        image::load_from_memory_with_format(&thumb.data, format).unwrap()
    }

    fn quadrant_rgb(width: u32, height: u32) -> RgbImage {
        let mut image = RgbImage::new(width, height);
        for (x, y, pixel) in image.enumerate_pixels_mut() {
            *pixel = if x < width / 2 && y < height / 2 {
                Rgb([235, 25, 25])
            } else if x >= width / 2 && y < height / 2 {
                Rgb([25, 225, 25])
            } else if x < width / 2 {
                Rgb([25, 25, 235])
            } else {
                Rgb([235, 225, 25])
            };
        }
        image
    }

    fn insert_exif_segment(jpeg: &[u8], orientation: u16, big_endian: bool) -> Vec<u8> {
        assert_eq!(&jpeg[..2], &[0xFF, 0xD8]);
        let mut tiff = Vec::new();
        if big_endian {
            tiff.extend_from_slice(b"MM");
            tiff.extend_from_slice(&42u16.to_be_bytes());
            tiff.extend_from_slice(&8u32.to_be_bytes());
            tiff.extend_from_slice(&1u16.to_be_bytes());
            tiff.extend_from_slice(&0x0112u16.to_be_bytes());
            tiff.extend_from_slice(&3u16.to_be_bytes());
            tiff.extend_from_slice(&1u32.to_be_bytes());
            tiff.extend_from_slice(&orientation.to_be_bytes());
            tiff.extend_from_slice(&[0, 0]);
            tiff.extend_from_slice(&0u32.to_be_bytes());
        } else {
            tiff.extend_from_slice(b"II");
            tiff.extend_from_slice(&42u16.to_le_bytes());
            tiff.extend_from_slice(&8u32.to_le_bytes());
            tiff.extend_from_slice(&1u16.to_le_bytes());
            tiff.extend_from_slice(&0x0112u16.to_le_bytes());
            tiff.extend_from_slice(&3u16.to_le_bytes());
            tiff.extend_from_slice(&1u32.to_le_bytes());
            tiff.extend_from_slice(&orientation.to_le_bytes());
            tiff.extend_from_slice(&[0, 0]);
            tiff.extend_from_slice(&0u32.to_le_bytes());
        }
        let mut payload = b"Exif\0\0".to_vec();
        payload.extend_from_slice(&tiff);
        let segment_len = (payload.len() + 2) as u16;
        let mut out = Vec::with_capacity(jpeg.len() + 2 + segment_len as usize);
        out.extend_from_slice(&jpeg[..2]);
        out.extend_from_slice(&[0xFF, 0xE1]);
        out.extend_from_slice(&segment_len.to_be_bytes());
        out.extend_from_slice(&payload);
        out.extend_from_slice(&jpeg[2..]);
        out
    }

    fn expected_orientation_point(
        orientation: u8,
        x: u32,
        y: u32,
        width: u32,
        height: u32,
    ) -> (u32, u32) {
        match orientation {
            1 => (x, y),
            2 => (width - 1 - x, y),
            3 => (width - 1 - x, height - 1 - y),
            4 => (x, height - 1 - y),
            5 => (y, x),
            6 => (height - 1 - y, x),
            7 => (height - 1 - y, width - 1 - x),
            8 => (y, width - 1 - x),
            _ => unreachable!(),
        }
    }

    #[test]
    fn supports_jpeg_png_gif_webp_and_bmp() {
        let rgb = quadrant_rgb(96, 48);
        let mut rgba = RgbaImage::new(96, 48);
        for (x, y, pixel) in rgba.enumerate_pixels_mut() {
            let src = rgb.get_pixel(x, y);
            *pixel = Rgba([src[0], src[1], src[2], 255]);
        }
        let jpeg = encode_jpeg_fixture(&rgb, 90);
        let png_rgb = encode_png_rgb_fixture(&rgb);
        let png_rgba = encode_png_rgba_fixture(&rgba);
        let bmp = encode_bmp_fixture(&rgb);
        let webp = encode_webp_fixture(&rgba);
        let gif = encode_animated_gif(
            &rgba,
            &RgbaImage::from_pixel(96, 48, Rgba([0, 0, 255, 255])),
        );

        for (label, source) in [
            ("jpeg", jpeg),
            ("png-rgb", png_rgb),
            ("png-opaque-rgba", png_rgba),
            ("bmp", bmp),
            ("webp", webp),
            ("gif", gif),
        ] {
            let thumb = process_image(&source, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt)
                .unwrap_or_else(|err| panic!("{label} failed: {err:?}"));
            assert_eq!(
                thumb.format,
                ThumbFormat::Jpeg,
                "{label} should be opaque JPEG"
            );
            assert_eq!((thumb.width, thumb.height), (96, 48), "{label}");
            assert!(!thumb.data.is_empty());
            assert!(thumb.data.len() <= MAX_THUMB_BYTES);
            let digest: [u8; 32] = Sha256::digest(&thumb.data).into();
            assert_eq!(digest, thumb.sha256, "{label}");
            let decoded = decode_thumbnail(&thumb);
            assert_eq!((decoded.width(), decoded.height()), (96, 48), "{label}");
        }
    }

    #[test]
    fn transparent_png_preserves_alpha_and_never_uses_jpeg() {
        let mut rgba = RgbaImage::new(48, 24);
        for (x, _y, pixel) in rgba.enumerate_pixels_mut() {
            *pixel = if x < 16 {
                Rgba([220, 30, 40, 0])
            } else if x < 32 {
                Rgba([30, 200, 60, 96])
            } else {
                Rgba([40, 60, 220, 255])
            };
        }
        let png = encode_png_rgba_fixture(&rgba);
        let thumb = process_image(&png, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Png);
        assert_eq!((thumb.width, thumb.height), (48, 24));
        let decoded = image::load_from_memory_with_format(&thumb.data, ImageFormat::Png).unwrap();
        assert_eq!(decoded.color(), image::ColorType::Rgba8);
        let decoded = decoded.to_rgba8();
        assert_eq!(decoded.get_pixel(4, 4).0, [220, 30, 40, 0]);
        assert_eq!(decoded.get_pixel(20, 4).0, [30, 200, 60, 96]);
        assert_eq!(decoded.get_pixel(40, 4).0, [40, 60, 220, 255]);

        // A larger transparent image is resized, remains PNG, and keeps alpha.
        let large = RgbaImage::from_fn(240, 120, |x, _| {
            if x < 120 {
                Rgba([255, 0, 0, 0])
            } else {
                Rgba([0, 0, 255, 180])
            }
        });
        let large_png = encode_png_rgba_fixture(&large);
        let thumb =
            process_image(&large_png, 96, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Png);
        assert_eq!((thumb.width, thumb.height), (96, 48));
        let decoded = image::load_from_memory_with_format(&thumb.data, ImageFormat::Png)
            .unwrap()
            .to_rgba8();
        assert_eq!(decoded.get_pixel(4, 24)[3], 0);
        assert!((150..=210).contains(&decoded.get_pixel(90, 24)[3]));

        // RGBA WebP with real transparency also becomes PNG.
        let mut webp_rgba = RgbaImage::from_pixel(32, 32, Rgba([10, 20, 30, 0]));
        webp_rgba.put_pixel(16, 16, Rgba([200, 50, 50, 255]));
        let webp = encode_webp_fixture(&webp_rgba);
        let thumb = process_image(&webp, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Png);
    }

    #[test]
    fn gif_animation_uses_first_frame_only() {
        let first = RgbaImage::from_pixel(32, 32, Rgba([235, 20, 20, 255]));
        let second = RgbaImage::from_pixel(32, 32, Rgba([20, 20, 235, 255]));
        let gif = encode_animated_gif(&first, &second);
        let thumb = process_image(&gif, 96, 95, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
        assert_eq!((thumb.width, thumb.height), (32, 32));
        let decoded = decode_thumbnail(&thumb).to_rgb8();
        let center = decoded.get_pixel(16, 16);
        assert!(
            center[0] > 180 && center[1] < 80 && center[2] < 80,
            "{center:?}"
        );
    }

    #[test]
    fn webp_animation_uses_first_frame_only() {
        let first = RgbaImage::from_pixel(32, 32, Rgba([235, 20, 20, 255]));
        let second = RgbaImage::from_pixel(32, 32, Rgba([20, 20, 235, 255]));
        let webp = encode_animated_webp(&first, &second);
        let thumb = process_image(&webp, 96, 95, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
        assert_eq!((thumb.width, thumb.height), (32, 32));
        let decoded = decode_thumbnail(&thumb).to_rgb8();
        let center = decoded.get_pixel(16, 16);
        assert!(
            center[0] > 180 && center[1] < 80 && center[2] < 80,
            "{center:?}"
        );
    }

    #[test]
    fn exif_orientation_one_through_eight_is_applied() {
        let source_width = 80u32;
        let source_height = 40u32;
        let rgb = quadrant_rgb(source_width, source_height);
        let jpeg = encode_jpeg_fixture(&rgb, 100);
        let samples = [
            (20u32, 10u32, 0usize), // red
            (60, 10, 1),            // green
            (20, 30, 2),            // blue
            (60, 30, 3),            // yellow
        ];
        for orientation in 1u8..=8 {
            for big_endian in [false, true] {
                let with_exif = insert_exif_segment(&jpeg, u16::from(orientation), big_endian);
                assert_eq!(jpeg_exif_orientation(&with_exif), Some(orientation));
                let thumb =
                    process_image(&with_exif, 128, 95, MAX_SOURCE_PIXELS, &mut no_interrupt)
                        .unwrap_or_else(|err| panic!("orientation {orientation}: {err:?}"));
                let expected_dims: (u16, u16) = if orientation >= 5 {
                    (source_height as u16, source_width as u16)
                } else {
                    (source_width as u16, source_height as u16)
                };
                assert_eq!(
                    (thumb.width, thumb.height),
                    expected_dims,
                    "orientation {orientation}"
                );
                let decoded = decode_thumbnail(&thumb).to_rgb8();
                assert_eq!(
                    (decoded.width() as u16, decoded.height() as u16),
                    expected_dims
                );
                for (src_x, src_y, color_index) in samples {
                    let (out_x, out_y) = expected_orientation_point(
                        orientation,
                        src_x,
                        src_y,
                        source_width,
                        source_height,
                    );
                    let pixel = decoded.get_pixel(out_x, out_y);
                    let ok = match color_index {
                        0 => pixel[0] > 160 && pixel[1] < 100 && pixel[2] < 100,
                        1 => pixel[1] > 160 && pixel[0] < 100 && pixel[2] < 100,
                        2 => pixel[2] > 160 && pixel[0] < 100 && pixel[1] < 100,
                        3 => pixel[0] > 160 && pixel[1] > 150 && pixel[2] < 100,
                        _ => unreachable!(),
                    };
                    assert!(
                        ok,
                        "orientation {orientation}, big={big_endian}, sample {src_x},{src_y} -> {out_x},{out_y}: {pixel:?}"
                    );
                }
            }
        }
    }

    #[test]
    fn malformed_or_invalid_exif_is_ignored() {
        let tiff = [
            b'I', b'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 0x01, 3, 0, 1, 0, 0, 0, 9, 0, 0, 0, 0, 0, 0,
            0,
        ];
        assert_eq!(parse_tiff_orientation(&tiff), None);
        assert_eq!(parse_tiff_orientation(&tiff[..10]), None);
        let mut wrong_magic = tiff;
        wrong_magic[0] = b'X';
        assert_eq!(parse_tiff_orientation(&wrong_magic), None);

        let source = quadrant_rgb(80, 40);
        let jpeg = encode_jpeg_fixture(&source, 95);
        let invalid = insert_exif_segment(&jpeg, 9, false);
        assert_eq!(jpeg_exif_orientation(&invalid), None);
        let thumb = process_image(&invalid, 128, 95, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (80, 40));
        assert_eq!(jpeg_exif_orientation(&jpeg), None);
    }

    #[test]
    fn fit_dimensions_preserves_aspect_and_does_not_upscale() {
        assert_eq!(fit_dimensions(128, 64, 128), (128, 64));
        assert_eq!(fit_dimensions(64, 32, 128), (64, 32));
        assert_eq!(fit_dimensions(1000, 500, 128), (128, 64));
        assert_eq!(fit_dimensions(500, 1000, 128), (64, 128));
        assert_eq!(fit_dimensions(1, 10000, 128), (1, 128));
        assert_eq!(fit_dimensions(10000, 1, 128), (128, 1));
        assert_eq!(fit_dimensions(300, 300, 96), (96, 96));
        for (w, h, max_side) in [
            (1024, 512, 96),
            (513, 1024, 128),
            (13, 97, 96),
            (999, 1001, 100),
        ] {
            let (ow, oh) = fit_dimensions(w, h, max_side);
            assert!(ow <= u32::from(max_side) && oh <= u32::from(max_side));
            assert!(ow >= 1 && oh >= 1);
            let expected_ratio = f64::from(w) / f64::from(h);
            let actual_ratio = f64::from(ow) / f64::from(oh);
            assert!((actual_ratio / expected_ratio - 1.0).abs() < 0.02);
        }
        let wide = encode_png_rgb_fixture(&quadrant_rgb(1024, 512));
        let thumb = process_image(&wide, 96, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (96, 48));
        let portrait = encode_png_rgb_fixture(&quadrant_rgb(512, 1024));
        let thumb = process_image(&portrait, 96, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (48, 96));
    }

    #[test]
    fn corrupt_unsupported_and_oversize_inputs() {
        assert_eq!(
            process_image(b"", 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::Unsupported
        );
        assert_eq!(
            process_image(
                b"plain text, not an image",
                128,
                82,
                MAX_SOURCE_PIXELS,
                &mut no_interrupt
            )
            .unwrap_err(),
            Status::Unsupported
        );
        let jpeg = encode_jpeg_fixture(&quadrant_rgb(256, 256), 90);
        assert_eq!(
            process_image(
                &jpeg[..jpeg.len() / 2],
                128,
                82,
                MAX_SOURCE_PIXELS,
                &mut no_interrupt
            )
            .unwrap_err(),
            Status::Corrupt
        );
        let png = encode_png_rgb_fixture(&quadrant_rgb(64, 64));
        let mut corrupt_png = png.clone();
        let idat = corrupt_png
            .windows(4)
            .position(|window| window == b"IDAT")
            .expect("fixture PNG has IDAT");
        corrupt_png[idat + 8] ^= 0x5A;
        assert_eq!(
            process_image(&corrupt_png, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::Corrupt
        );
        // Oversize declared pixels are rejected from the budget before decode.
        let thumb = process_image(&png, 128, 82, 100, &mut no_interrupt);
        assert_eq!(thumb.unwrap_err(), Status::TooManyPixels);

        let mut huge = png.clone();
        huge[16..20].copy_from_slice(&10_000u32.to_be_bytes());
        huge[20..24].copy_from_slice(&5_000u32.to_be_bytes());
        let crc = crc32fast::hash(&huge[12..29]);
        huge[29..33].copy_from_slice(&crc.to_be_bytes());
        assert_eq!(
            process_image(&huge, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::TooManyPixels
        );
        assert_eq!(
            process_image(&png, 95, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::InvalidRequest
        );
        assert_eq!(
            process_image(&png, 128, 0, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::InvalidRequest
        );
    }

    #[test]
    fn output_cap_drops_jpeg_quality_then_fails() {
        let mut noisy = RgbImage::new(128, 128);
        let mut state = 0x1234_5678u32;
        for pixel in noisy.pixels_mut() {
            state = state.wrapping_mul(1664525).wrapping_add(1013904223);
            *pixel = Rgb([(state >> 16) as u8, (state >> 8) as u8, state as u8]);
        }
        let normal = encode_jpeg_capped(&noisy, 95, MAX_THUMB_BYTES, &mut no_interrupt).unwrap();
        assert!(normal.len() <= MAX_THUMB_BYTES);
        let capped = encode_jpeg_capped(&noisy, 95, 4096, &mut no_interrupt).unwrap();
        assert!(capped.len() <= 4096);
        assert_eq!(
            encode_jpeg_capped(&noisy, 95, 32, &mut no_interrupt).unwrap_err(),
            Status::TooLarge
        );

        let rgba = RgbaImage::from_fn(128, 128, |x, y| {
            Rgba([
                (x * 7) as u8,
                (y * 9) as u8,
                (x ^ y) as u8,
                if x % 2 == 0 { 0 } else { 255 },
            ])
        });
        let png = encode_png_rgba_fixture(&rgba);
        assert_eq!(
            process_image_with_limit(&png, 128, 82, MAX_SOURCE_PIXELS, 16, &mut no_interrupt)
                .unwrap_err(),
            Status::TooLarge
        );
    }

    #[test]
    fn cancellation_and_timeout_are_observed_between_stages() {
        let png = encode_png_rgb_fixture(&quadrant_rgb(128, 64));
        let err = process_image(&png, 128, 82, MAX_SOURCE_PIXELS, &mut || {
            Err(Status::Canceled)
        })
        .unwrap_err();
        assert_eq!(err, Status::Canceled);

        let mut calls = 0;
        let err = process_image(&png, 128, 82, MAX_SOURCE_PIXELS, &mut || {
            calls += 1;
            if calls >= 2 {
                Err(Status::Timeout)
            } else {
                Ok(())
            }
        })
        .unwrap_err();
        assert_eq!(err, Status::Timeout);
        assert!(calls >= 2);
    }
}
