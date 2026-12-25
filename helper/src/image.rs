//! Bounded image decoding, EXIF orientation, aspect-preserving resize and
//! JPEG/PNG thumbnail encoding.

use std::io::{self, BufRead, Cursor, Read, Seek, SeekFrom};

use image::codecs::jpeg::JpegEncoder;
use image::codecs::png::{CompressionType, FilterType as PngFilterType, PngEncoder};
use image::error::ImageError;
use image::imageops::{resize, FilterType};
use image::metadata::Orientation;
use image::{
    DynamicImage, ExtendedColorType, ImageDecoder, ImageEncoder, ImageFormat, ImageReader, Limits,
    RgbImage, RgbaImage,
};
use sha2::{Digest, Sha256};

use crate::protocol::{
    Status, ThumbFormat, MAX_IMAGE_PREVIEW_BYTES, MAX_IMAGE_PREVIEW_SIDE, MAX_IMAGE_SOURCE_BYTES,
    MAX_IMAGE_SOURCE_PIXELS, MAX_IMAGE_SOURCE_SIDE, MAX_MAX_SIDE, MAX_SOURCE_BYTES,
    MAX_SOURCE_PIXELS, MAX_THUMB_BYTES, MIN_MAX_SIDE,
};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Thumbnail {
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub data: Vec<u8>,
    pub sha256: [u8; 32],
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PreviewImage {
    pub thumbnail: Thumbnail,
    pub orig_width: u32,
    pub orig_height: u32,
}

#[derive(Clone, Copy)]
struct ImageProcessConfig {
    min_max_side: u16,
    max_max_side: u16,
    max_source_bytes: usize,
    max_pixels: u64,
    max_source_side: u32,
    max_output_bytes: usize,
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
            let entropy = &data[pos + seg_len..];
            if entropy.ends_with(&[0xFF, 0xD9]) {
                return true;
            }
            return entropy
                .windows(2)
                .rposition(|pair| pair[0] == 0xFF && pair[1] == 0xD9)
                .is_some();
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
    let init_cap = ((rgb.width() as usize).saturating_mul(rgb.height() as usize) / 2)
        .max(4096)
        .min(max_output_bytes);
    loop {
        check()?;
        let mut out = Vec::with_capacity(init_cap);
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

fn encode_png_with_settings(
    rgba: &image::RgbaImage,
    compression: CompressionType,
    filter: PngFilterType,
) -> Result<Vec<u8>, Status> {
    let mut out = Vec::with_capacity(
        ((rgba.width() as usize).saturating_mul(rgba.height() as usize)).clamp(4096, 1024 * 1024),
    );
    {
        let encoder = PngEncoder::new_with_quality(&mut out, compression, filter);
        encoder
            .write_image(
                rgba.as_raw(),
                rgba.width(),
                rgba.height(),
                ExtendedColorType::Rgba8,
            )
            .map_err(|_| Status::IoError)?;
    }
    Ok(out)
}

fn encode_png_rgba(
    rgba: &image::RgbaImage,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Vec<u8>, Status> {
    check()?;
    if max_output_bytes > MAX_THUMB_BYTES {
        // Large manual previews favor encoding speed over squeezing every byte.
        let out = encode_png_with_settings(rgba, CompressionType::Fast, PngFilterType::Sub)?;
        check()?;
        if out.len() > max_output_bytes {
            return Err(Status::TooLarge);
        }
        return Ok(out);
    }
    let out = encode_png_with_settings(rgba, CompressionType::Default, PngFilterType::Paeth)?;
    check()?;
    if out.len() <= max_output_bytes {
        return Ok(out);
    }
    // Retry once at maximum compression before rejecting as too large.
    let best = encode_png_with_settings(rgba, CompressionType::Best, PngFilterType::Adaptive)?;
    check()?;
    if best.len() > max_output_bytes {
        return Err(Status::TooLarge);
    }
    Ok(best)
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

/// Consume an owned encoded source buffer so it is freed immediately after
/// decoding, before transparency scanning, resizing, and encoding.
pub fn process_image_owned(
    data: Vec<u8>,
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Thumbnail, Status> {
    let config = ImageProcessConfig {
        min_max_side: MIN_MAX_SIDE,
        max_max_side: MAX_MAX_SIDE,
        max_source_bytes: MAX_SOURCE_BYTES as usize,
        max_pixels: MAX_SOURCE_PIXELS,
        max_source_side: MAX_SOURCE_PIXELS.min(u64::from(u32::MAX)) as u32,
        max_output_bytes: MAX_THUMB_BYTES,
    };
    process_image_inner_owned(Some(data), &[], max_side, jpeg_quality, max_pixels, config, check)
        .map(|processed| processed.thumbnail)
}

pub fn process_image_with_limit(
    data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Thumbnail, Status> {
    let config = ImageProcessConfig {
        min_max_side: MIN_MAX_SIDE,
        max_max_side: MAX_MAX_SIDE,
        max_source_bytes: MAX_SOURCE_BYTES as usize,
        max_pixels: MAX_SOURCE_PIXELS,
        max_source_side: MAX_SOURCE_PIXELS.min(u64::from(u32::MAX)) as u32,
        max_output_bytes,
    };
    process_image_inner(data, max_side, jpeg_quality, max_pixels, config, check)
        .map(|processed| processed.thumbnail)
}

/// Process a large manual-preview image: up to 64 MiB, 16384 px per side and
/// 100 megapixels, downscaled to at most 4096 px on the longest side. The
/// original, orientation-corrected dimensions are returned for the viewer
/// title bar. This function never touches the persistent thumbnail cache.
pub fn process_preview_image(
    data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<PreviewImage, Status> {
    let config = ImageProcessConfig {
        min_max_side: 1,
        max_max_side: MAX_IMAGE_PREVIEW_SIDE,
        max_source_bytes: MAX_IMAGE_SOURCE_BYTES,
        max_pixels: MAX_IMAGE_SOURCE_PIXELS,
        max_source_side: MAX_IMAGE_SOURCE_SIDE,
        max_output_bytes: MAX_IMAGE_PREVIEW_BYTES,
    };
    process_image_inner(
        data,
        max_side,
        jpeg_quality,
        MAX_IMAGE_SOURCE_PIXELS,
        config,
        check,
    )
}

/// Owned variant of `process_preview_image` that releases the compressed input
/// immediately after decoding to lower peak RSS on large images.
pub fn process_preview_image_owned(
    data: Vec<u8>,
    max_side: u16,
    jpeg_quality: u8,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<PreviewImage, Status> {
    let config = ImageProcessConfig {
        min_max_side: 1,
        max_max_side: MAX_IMAGE_PREVIEW_SIDE,
        max_source_bytes: MAX_IMAGE_SOURCE_BYTES,
        max_pixels: MAX_IMAGE_SOURCE_PIXELS,
        max_source_side: MAX_IMAGE_SOURCE_SIDE,
        max_output_bytes: MAX_IMAGE_PREVIEW_BYTES,
    };
    process_image_inner_owned(
        Some(data),
        &[],
        max_side,
        jpeg_quality,
        MAX_IMAGE_SOURCE_PIXELS,
        config,
        check,
    )
}

fn process_image_inner(
    data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    config: ImageProcessConfig,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<PreviewImage, Status> {
    process_image_inner_owned(None, data, max_side, jpeg_quality, max_pixels, config, check)
}

fn process_image_inner_owned(
    owned_data: Option<Vec<u8>>,
    borrowed_data: &[u8],
    max_side: u16,
    jpeg_quality: u8,
    max_pixels: u64,
    config: ImageProcessConfig,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<PreviewImage, Status> {
    let data: &[u8] = owned_data.as_deref().unwrap_or(borrowed_data);
    if !(config.min_max_side..=config.max_max_side).contains(&max_side)
        || !(1..=100).contains(&jpeg_quality)
        || config.max_output_bytes == 0
    {
        return Err(Status::InvalidRequest);
    }
    let effective_max_pixels = max_pixels.min(config.max_pixels);
    if effective_max_pixels == 0 {
        return Err(Status::InvalidRequest);
    }
    check()?;
    if data.len() > config.max_source_bytes {
        return Err(Status::TooLarge);
    }
    if data.is_empty() {
        return Err(Status::Unsupported);
    }

    let format = image::guess_format(data).map_err(|_| Status::Unsupported)?;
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

    // JPEG orientation is extracted from APP1 directly. No other supported
    // format has an orientation contract in v1; in particular, never ask the
    // WebP decoder for EXIF metadata (a malformed EXIF chunk can otherwise
    // request a multi-gigabyte allocation before any size check).
    let orientation = if format == ImageFormat::Jpeg {
        jpeg_exif_orientation(data)
            .and_then(Orientation::from_exif)
            .unwrap_or(Orientation::NoTransforms)
    } else {
        Orientation::NoTransforms
    };

    check()?;

    let limits = strict_limits(effective_max_pixels, config.max_source_side);
    let (header_width, header_height, owned) = match format {
        ImageFormat::Png => {
            let (width, height, pixels) = decode_png_bounded(
                data,
                effective_max_pixels,
                config.max_source_side,
                limits.max_alloc.unwrap_or(0),
                check,
            )?;
            (width, height, pixels)
        }
        ImageFormat::Gif => {
            let (screen_w, screen_h, frame_w, frame_h) = gif_dimensions(data)?;
            if screen_w > config.max_source_side || screen_h > config.max_source_side {
                return Err(Status::TooManyPixels);
            }
            let screen_pixels = u64::from(screen_w) * u64::from(screen_h);
            if screen_pixels > effective_max_pixels {
                return Err(Status::TooManyPixels);
            }
            if let Some((fw, fh)) = frame_w.zip(frame_h) {
                if fw > config.max_source_side || fh > config.max_source_side {
                    return Err(Status::TooManyPixels);
                }
                if u64::from(fw) * u64::from(fh) > effective_max_pixels {
                    return Err(Status::TooManyPixels);
                }
            }
            let mut stop: Option<Status> = None;
            let decoded = (|| -> Result<(u32, u32, DynamicImage), ImageError> {
                let mut reader =
                    ImageReader::with_format(CheckedReader::new(data, check, &mut stop), format);
                reader.limits(limits.clone());
                let decoder = reader.into_decoder()?;
                let (width, height) = decoder.dimensions();
                let decoded = DynamicImage::from_decoder(decoder)?;
                Ok((width, height, decoded))
            })();
            let (width, height, decoded) = match decoded {
                Ok(value) => value,
                Err(err) => return Err(stop.unwrap_or_else(|| map_decode_error(err))),
            };
            check()?;
            (width, height, own_dynamic_image(decoded)?)
        }
        _ => {
            let mut stop: Option<Status> = None;
            let decoded = (|| -> Result<(u32, u32, DynamicImage), ImageError> {
                let mut reader =
                    ImageReader::with_format(CheckedReader::new(data, check, &mut stop), format);
                reader.limits(limits.clone());
                let decoder = reader.into_decoder()?;
                let (width, height) = decoder.dimensions();
                let decoded = DynamicImage::from_decoder(decoder)?;
                Ok((width, height, decoded))
            })();
            let (width, height, decoded) = match decoded {
                Ok(value) => value,
                Err(err) => return Err(stop.unwrap_or_else(|| map_decode_error(err))),
            };
            check()?;
            (width, height, own_dynamic_image(decoded)?)
        }
    };
    // Release the encoded source bytes before scanning, resizing, and encoding.
    drop(owned_data);
    check()?;

    let (actual_width, actual_height) = owned.dimensions();
    if actual_width == 0 || actual_height == 0 {
        return Err(Status::Corrupt);
    }
    if actual_width > config.max_source_side || actual_height > config.max_source_side {
        return Err(Status::TooManyPixels);
    }
    if actual_width != header_width || actual_height != header_height {
        return Err(Status::Corrupt);
    }
    if u64::from(actual_width) * u64::from(actual_height) > effective_max_pixels {
        return Err(Status::TooManyPixels);
    }

    // Resize first (to the transposed box when orientation swaps axes), then
    // apply orientation on the small thumbnail buffer. This avoids a second
    // full-resolution allocation and makes orientation cost negligible.
    let swaps_axes = orientation_swaps_axes(orientation);
    let (oriented_width, oriented_height) = if swaps_axes {
        (actual_height, actual_width)
    } else {
        (actual_width, actual_height)
    };
    let (orig_width, orig_height) = (oriented_width, oriented_height);
    let (out_width, out_height) = fit_dimensions(oriented_width, oriented_height, max_side);
    let (pre_width, pre_height) = if swaps_axes {
        (out_height, out_width)
    } else {
        (out_width, out_height)
    };
    let needs_resize = (pre_width, pre_height) != (actual_width, actual_height);
    let use_area_pre = actual_width >= pre_width.saturating_mul(2)
        && actual_height >= pre_height.saturating_mul(2);

    match owned {
        OwnedPixels::Rgba(rgba) => {
            if has_transparency(rgba.as_raw()) {
                let resized = if needs_resize {
                    if use_area_pre {
                        let mid_w = pre_width.saturating_mul(2).min(actual_width);
                        let mid_h = pre_height.saturating_mul(2).min(actual_height);
                        let mid = downscale_area_rgba(&rgba, mid_w, mid_h, check)?;
                        drop(rgba);
                        check()?;
                        if (mid_w, mid_h) == (pre_width, pre_height) {
                            mid
                        } else {
                            resize(&mid, pre_width, pre_height, FilterType::Triangle)
                        }
                    } else {
                        resize(&rgba, pre_width, pre_height, FilterType::Triangle)
                    }
                } else {
                    rgba
                };
                check()?;
                let oriented = orient_rgba(resized, orientation);
                if (oriented.width(), oriented.height()) != (out_width, out_height) {
                    return Err(Status::Corrupt);
                }
                let encoded = encode_png_rgba(&oriented, config.max_output_bytes, check)?;
                let digest: [u8; 32] = Sha256::digest(&encoded).into();
                Ok(PreviewImage {
                    thumbnail: Thumbnail {
                        format: ThumbFormat::Png,
                        width: u16::try_from(out_width).map_err(|_| Status::TooLarge)?,
                        height: u16::try_from(out_height).map_err(|_| Status::TooLarge)?,
                        data: encoded,
                        sha256: digest,
                    },
                    orig_width,
                    orig_height,
                })
            } else {
                let thumbnail = if needs_resize && use_area_pre {
                    // Convert opaque RGBA -> RGB during integer area downscaling,
                    // skipping a full-resolution compaction pass.
                    let mid_w = pre_width.saturating_mul(2).min(actual_width);
                    let mid_h = pre_height.saturating_mul(2).min(actual_height);
                    let mid_rgb = downscale_area_rgba_to_rgb(&rgba, mid_w, mid_h, check)?;
                    drop(rgba);
                    check()?;
                    encode_rgb_thumbnail(
                        mid_rgb,
                        (mid_w, mid_h) != (pre_width, pre_height),
                        (pre_width, pre_height),
                        (out_width, out_height),
                        orientation,
                        jpeg_quality,
                        config.max_output_bytes,
                        check,
                    )?
                } else {
                    let rgb = rgba_to_rgb_in_place(rgba)?;
                    encode_rgb_thumbnail(
                        rgb,
                        needs_resize,
                        (pre_width, pre_height),
                        (out_width, out_height),
                        orientation,
                        jpeg_quality,
                        config.max_output_bytes,
                        check,
                    )?
                };
                Ok(PreviewImage {
                    thumbnail,
                    orig_width,
                    orig_height,
                })
            }
        }
        OwnedPixels::Rgb(rgb) => {
            let (rgb, still_needs_resize) = if needs_resize && use_area_pre {
                let mid_w = pre_width.saturating_mul(2).min(actual_width);
                let mid_h = pre_height.saturating_mul(2).min(actual_height);
                let mid = downscale_area_rgb(&rgb, mid_w, mid_h, check)?;
                drop(rgb);
                check()?;
                let need_tri = (mid_w, mid_h) != (pre_width, pre_height);
                (mid, need_tri)
            } else {
                (rgb, needs_resize)
            };
            let thumbnail = encode_rgb_thumbnail(
                rgb,
                still_needs_resize,
                (pre_width, pre_height),
                (out_width, out_height),
                orientation,
                jpeg_quality,
                config.max_output_bytes,
                check,
            )?;
            Ok(PreviewImage {
                thumbnail,
                orig_width,
                orig_height,
            })
        }
    }
}

struct CheckedReader<'a> {
    inner: Cursor<&'a [u8]>,
    check: &'a mut (dyn FnMut() -> Result<(), Status> + 'a),
    stop: &'a mut Option<Status>,
}

impl<'a> CheckedReader<'a> {
    fn new(
        data: &'a [u8],
        check: &'a mut (dyn FnMut() -> Result<(), Status> + 'a),
        stop: &'a mut Option<Status>,
    ) -> Self {
        Self {
            inner: Cursor::new(data),
            check,
            stop,
        }
    }

    fn poll(&mut self) -> io::Result<()> {
        match (self.check)() {
            Ok(()) => Ok(()),
            Err(status) => {
                *self.stop = Some(status);
                Err(io::Error::other("image decode interrupted"))
            }
        }
    }
}

impl Read for CheckedReader<'_> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        self.poll()?;
        self.inner.read(buf)
    }
}

impl BufRead for CheckedReader<'_> {
    fn fill_buf(&mut self) -> io::Result<&[u8]> {
        self.poll()?;
        self.inner.fill_buf()
    }

    fn consume(&mut self, amount: usize) {
        self.inner.consume(amount);
    }
}

impl Seek for CheckedReader<'_> {
    fn seek(&mut self, position: SeekFrom) -> io::Result<u64> {
        self.inner.seek(position)
    }
}

enum OwnedPixels {
    Rgba(RgbaImage),
    Rgb(RgbImage),
}

impl OwnedPixels {
    fn dimensions(&self) -> (u32, u32) {
        match self {
            Self::Rgba(image) => image.dimensions(),
            Self::Rgb(image) => image.dimensions(),
        }
    }
}

fn strict_limits(max_pixels: u64, max_side: u32) -> Limits {
    let mut limits = Limits::default();
    let max_dimension = max_side.min(max_pixels.min(u64::from(u32::MAX)) as u32);
    limits.max_image_width = Some(max_dimension);
    limits.max_image_height = Some(max_dimension);
    limits.max_alloc = Some(max_pixels.saturating_mul(8).saturating_add(4 * 1024 * 1024));
    limits
}

fn own_dynamic_image(decoded: DynamicImage) -> Result<OwnedPixels, Status> {
    if decoded.color().has_alpha() {
        Ok(OwnedPixels::Rgba(decoded.into_rgba8()))
    } else {
        Ok(OwnedPixels::Rgb(decoded.into_rgb8()))
    }
}

fn has_transparency(raw: &[u8]) -> bool {
    raw.as_chunks::<4>().0.iter().any(|px| px[3] != 255)
}

/// Fast integer area-box downscaler for RGB images. Processes contiguous row
/// slices and polls cancellation every 64 output rows so huge inputs remain
/// interruptible without float-weight allocation overhead.
fn downscale_area_rgb(
    src: &RgbImage,
    dst_w: u32,
    dst_h: u32,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<RgbImage, Status> {
    let (src_w, src_h) = src.dimensions();
    let raw = src.as_raw();
    let src_stride = src_w as usize * 3;
    let mut out = vec![0u8; dst_w as usize * dst_h as usize * 3];
    let dst_w_u64 = u64::from(dst_w);
    let dst_h_u64 = u64::from(dst_h);
    let src_w_u64 = u64::from(src_w);
    let src_h_u64 = u64::from(src_h);
    for dy in 0..dst_h {
        if dy & 63 == 0 {
            check()?;
        }
        let y0 = ((u64::from(dy) * src_h_u64) / dst_h_u64) as usize;
        let y1 = (((u64::from(dy + 1) * src_h_u64) / dst_h_u64) as usize)
            .max(y0 + 1)
            .min(src_h as usize);
        let dst_row = &mut out[dy as usize * dst_w as usize * 3..(dy as usize + 1) * dst_w as usize * 3];
        for dx in 0..dst_w {
            let x0 = ((u64::from(dx) * src_w_u64) / dst_w_u64) as usize;
            let x1 = (((u64::from(dx + 1) * src_w_u64) / dst_w_u64) as usize)
                .max(x0 + 1)
                .min(src_w as usize);
            let mut r = 0u64;
            let mut g = 0u64;
            let mut b = 0u64;
            for sy in y0..y1 {
                let row = &raw[sy * src_stride..sy * src_stride + src_stride];
                for px in row[x0 * 3..x1 * 3].as_chunks::<3>().0 {
                    r += u64::from(px[0]);
                    g += u64::from(px[1]);
                    b += u64::from(px[2]);
                }
            }
            let count = ((y1 - y0) * (x1 - x0)) as u64;
            let half = count / 2;
            let di = dx as usize * 3;
            dst_row[di] = ((r + half) / count) as u8;
            dst_row[di + 1] = ((g + half) / count) as u8;
            dst_row[di + 2] = ((b + half) / count) as u8;
        }
    }
    RgbImage::from_raw(dst_w, dst_h, out).ok_or(Status::Corrupt)
}

/// Fast integer area-box downscaler for transparent RGBA images.
fn downscale_area_rgba(
    src: &RgbaImage,
    dst_w: u32,
    dst_h: u32,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<RgbaImage, Status> {
    let (src_w, src_h) = src.dimensions();
    let raw = src.as_raw();
    let src_stride = src_w as usize * 4;
    let mut out = vec![0u8; dst_w as usize * dst_h as usize * 4];
    let dst_w_u64 = u64::from(dst_w);
    let dst_h_u64 = u64::from(dst_h);
    let src_w_u64 = u64::from(src_w);
    let src_h_u64 = u64::from(src_h);
    for dy in 0..dst_h {
        if dy & 63 == 0 {
            check()?;
        }
        let y0 = ((u64::from(dy) * src_h_u64) / dst_h_u64) as usize;
        let y1 = (((u64::from(dy + 1) * src_h_u64) / dst_h_u64) as usize)
            .max(y0 + 1)
            .min(src_h as usize);
        let dst_row =
            &mut out[dy as usize * dst_w as usize * 4..(dy as usize + 1) * dst_w as usize * 4];
        for dx in 0..dst_w {
            let x0 = ((u64::from(dx) * src_w_u64) / dst_w_u64) as usize;
            let x1 = (((u64::from(dx + 1) * src_w_u64) / dst_w_u64) as usize)
                .max(x0 + 1)
                .min(src_w as usize);
            let mut r = 0u64;
            let mut g = 0u64;
            let mut b = 0u64;
            let mut a = 0u64;
            for sy in y0..y1 {
                let row = &raw[sy * src_stride..sy * src_stride + src_stride];
                for px in row[x0 * 4..x1 * 4].as_chunks::<4>().0 {
                    r += u64::from(px[0]);
                    g += u64::from(px[1]);
                    b += u64::from(px[2]);
                    a += u64::from(px[3]);
                }
            }
            let count = ((y1 - y0) * (x1 - x0)) as u64;
            let half = count / 2;
            let di = dx as usize * 4;
            dst_row[di] = ((r + half) / count) as u8;
            dst_row[di + 1] = ((g + half) / count) as u8;
            dst_row[di + 2] = ((b + half) / count) as u8;
            dst_row[di + 3] = ((a + half) / count) as u8;
        }
    }
    RgbaImage::from_raw(dst_w, dst_h, out).ok_or(Status::Corrupt)
}

/// Fast integer area-box downscaler that compacts opaque RGBA directly into RGB.
fn downscale_area_rgba_to_rgb(
    src: &RgbaImage,
    dst_w: u32,
    dst_h: u32,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<RgbImage, Status> {
    let (src_w, src_h) = src.dimensions();
    let raw = src.as_raw();
    let src_stride = src_w as usize * 4;
    let mut out = vec![0u8; dst_w as usize * dst_h as usize * 3];
    let dst_w_u64 = u64::from(dst_w);
    let dst_h_u64 = u64::from(dst_h);
    let src_w_u64 = u64::from(src_w);
    let src_h_u64 = u64::from(src_h);
    for dy in 0..dst_h {
        if dy & 63 == 0 {
            check()?;
        }
        let y0 = ((u64::from(dy) * src_h_u64) / dst_h_u64) as usize;
        let y1 = (((u64::from(dy + 1) * src_h_u64) / dst_h_u64) as usize)
            .max(y0 + 1)
            .min(src_h as usize);
        let dst_row =
            &mut out[dy as usize * dst_w as usize * 3..(dy as usize + 1) * dst_w as usize * 3];
        for dx in 0..dst_w {
            let x0 = ((u64::from(dx) * src_w_u64) / dst_w_u64) as usize;
            let x1 = (((u64::from(dx + 1) * src_w_u64) / dst_w_u64) as usize)
                .max(x0 + 1)
                .min(src_w as usize);
            let mut r = 0u64;
            let mut g = 0u64;
            let mut b = 0u64;
            for sy in y0..y1 {
                let row = &raw[sy * src_stride..sy * src_stride + src_stride];
                for px in row[x0 * 4..x1 * 4].as_chunks::<4>().0 {
                    r += u64::from(px[0]);
                    g += u64::from(px[1]);
                    b += u64::from(px[2]);
                }
            }
            let count = ((y1 - y0) * (x1 - x0)) as u64;
            let half = count / 2;
            let di = dx as usize * 3;
            dst_row[di] = ((r + half) / count) as u8;
            dst_row[di + 1] = ((g + half) / count) as u8;
            dst_row[di + 2] = ((b + half) / count) as u8;
        }
    }
    RgbImage::from_raw(dst_w, dst_h, out).ok_or(Status::Corrupt)
}

fn rgba_to_rgb_in_place(rgba: RgbaImage) -> Result<RgbImage, Status> {
    let (width, height) = rgba.dimensions();
    let mut raw = rgba.into_raw();
    let pixels = raw.len() / 4;
    for index in 0..pixels {
        let src = index * 4;
        let dst = index * 3;
        let r = raw[src];
        let g = raw[src + 1];
        let b = raw[src + 2];
        raw[dst] = r;
        raw[dst + 1] = g;
        raw[dst + 2] = b;
    }
    raw.truncate(pixels * 3);
    RgbImage::from_raw(width, height, raw).ok_or(Status::Corrupt)
}

fn orientation_swaps_axes(orientation: Orientation) -> bool {
    matches!(
        orientation,
        Orientation::Rotate90
            | Orientation::Rotate270
            | Orientation::Rotate90FlipH
            | Orientation::Rotate270FlipH
    )
}

fn orient_rgba(image: RgbaImage, orientation: Orientation) -> RgbaImage {
    if orientation == Orientation::NoTransforms {
        return image;
    }
    let mut dynamic = DynamicImage::ImageRgba8(image);
    dynamic.apply_orientation(orientation);
    match dynamic {
        DynamicImage::ImageRgba8(image) => image,
        _ => unreachable!("RGBA image keeps its variant after orientation"),
    }
}

fn orient_rgb(image: RgbImage, orientation: Orientation) -> RgbImage {
    if orientation == Orientation::NoTransforms {
        return image;
    }
    let mut dynamic = DynamicImage::ImageRgb8(image);
    dynamic.apply_orientation(orientation);
    match dynamic {
        DynamicImage::ImageRgb8(image) => image,
        _ => unreachable!("RGB image keeps its variant after orientation"),
    }
}

#[allow(clippy::too_many_arguments)]
fn encode_rgb_thumbnail(
    rgb: RgbImage,
    needs_resize: bool,
    pre_dims: (u32, u32),
    out_dims: (u32, u32),
    orientation: Orientation,
    jpeg_quality: u8,
    max_output_bytes: usize,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<Thumbnail, Status> {
    let resized = if needs_resize {
        resize(&rgb, pre_dims.0, pre_dims.1, FilterType::Triangle)
    } else {
        rgb
    };
    check()?;
    let oriented = orient_rgb(resized, orientation);
    if (oriented.width(), oriented.height()) != out_dims {
        return Err(Status::Corrupt);
    }
    let encoded = encode_jpeg_capped(&oriented, jpeg_quality, max_output_bytes, check)?;
    let digest: [u8; 32] = Sha256::digest(&encoded).into();
    Ok(Thumbnail {
        format: ThumbFormat::Jpeg,
        width: u16::try_from(out_dims.0).map_err(|_| Status::TooLarge)?,
        height: u16::try_from(out_dims.1).map_err(|_| Status::TooLarge)?,
        data: encoded,
        sha256: digest,
    })
}

fn png_header_dimensions(data: &[u8]) -> Result<(u32, u32), Status> {
    const SIGNATURE: [u8; 8] = [137, 80, 78, 71, 13, 10, 26, 10];
    if data.len() < 33 || data[..8] != SIGNATURE || &data[12..16] != b"IHDR" {
        return Err(Status::Corrupt);
    }
    let width = u32::from_be_bytes([data[16], data[17], data[18], data[19]]);
    let height = u32::from_be_bytes([data[20], data[21], data[22], data[23]]);
    if width == 0 || height == 0 {
        return Err(Status::Corrupt);
    }
    Ok((width, height))
}

fn decode_png_bounded(
    data: &[u8],
    max_pixels: u64,
    max_side: u32,
    max_alloc: u64,
    check: &mut dyn FnMut() -> Result<(), Status>,
) -> Result<(u32, u32, OwnedPixels), Status> {
    let (header_width, header_height) = png_header_dimensions(data)?;
    if header_width > max_side || header_height > max_side {
        return Err(Status::TooManyPixels);
    }
    if u64::from(header_width) * u64::from(header_height) > max_pixels {
        return Err(Status::TooManyPixels);
    }
    let byte_limit = usize::try_from(max_alloc).unwrap_or(usize::MAX);
    let mut stop: Option<Status> = None;
    let decoded =
        (|| -> Result<(Vec<u8>, png::ColorType, png::BitDepth, u32, u32), png::DecodingError> {
            let mut decoder = png::Decoder::new_with_limits(
                CheckedReader::new(data, check, &mut stop),
                png::Limits { bytes: byte_limit },
            );
            // Thumbnails never need embedded ICC profiles or text metadata. Skip
            // those chunks entirely instead of letting the decoder inflate them
            // before the dimension check, and strip 16-bit samples to 8-bit so
            // 16-bit RGBA cannot double the decode allocation.
            decoder.set_ignore_iccp_chunk(true);
            decoder.set_ignore_text_chunk(true);
            decoder
                .set_transformations(png::Transformations::EXPAND | png::Transformations::STRIP_16);
            let mut reader = decoder.read_info()?;
            let buffer_size = reader
                .output_buffer_size()
                .ok_or(png::DecodingError::LimitsExceeded)?;
            if buffer_size > byte_limit {
                return Err(png::DecodingError::LimitsExceeded);
            }
            let mut buffer = vec![0u8; buffer_size];
            let info = reader.next_frame(&mut buffer)?;
            buffer.truncate(info.buffer_size());
            Ok((
                buffer,
                info.color_type,
                info.bit_depth,
                info.width,
                info.height,
            ))
        })();
    let (buffer, color_type, bit_depth, width, height) = match decoded {
        Ok(value) => value,
        Err(err) => {
            if let Some(status) = stop {
                return Err(status);
            }
            return Err(match err {
                png::DecodingError::LimitsExceeded => Status::TooManyPixels,
                png::DecodingError::IoError(_)
                | png::DecodingError::Format(_)
                | png::DecodingError::Parameter(_) => Status::Corrupt,
            });
        }
    };
    if width != header_width || height != header_height {
        return Err(Status::Corrupt);
    }
    if u64::from(width) * u64::from(height) > max_pixels {
        return Err(Status::TooManyPixels);
    }
    if bit_depth != png::BitDepth::Eight {
        return Err(Status::Corrupt);
    }
    let pixels =
        usize::try_from(u64::from(width) * u64::from(height)).map_err(|_| Status::TooLarge)?;
    let owned = match color_type {
        png::ColorType::Rgb => {
            if buffer.len() != pixels * 3 {
                return Err(Status::Corrupt);
            }
            OwnedPixels::Rgb(RgbImage::from_raw(width, height, buffer).ok_or(Status::Corrupt)?)
        }
        png::ColorType::Rgba => {
            if buffer.len() != pixels * 4 {
                return Err(Status::Corrupt);
            }
            OwnedPixels::Rgba(RgbaImage::from_raw(width, height, buffer).ok_or(Status::Corrupt)?)
        }
        png::ColorType::Grayscale => {
            if buffer.len() != pixels {
                return Err(Status::Corrupt);
            }
            let mut raw = buffer;
            raw.resize(pixels * 3, 0);
            for index in (0..pixels).rev() {
                let value = raw[index];
                raw[index * 3] = value;
                raw[index * 3 + 1] = value;
                raw[index * 3 + 2] = value;
            }
            OwnedPixels::Rgb(RgbImage::from_raw(width, height, raw).ok_or(Status::Corrupt)?)
        }
        png::ColorType::GrayscaleAlpha => {
            if buffer.len() != pixels * 2 {
                return Err(Status::Corrupt);
            }
            let mut raw = buffer;
            raw.resize(pixels * 4, 0);
            for index in (0..pixels).rev() {
                let value = raw[index * 2];
                let alpha = raw[index * 2 + 1];
                raw[index * 4] = value;
                raw[index * 4 + 1] = value;
                raw[index * 4 + 2] = value;
                raw[index * 4 + 3] = alpha;
            }
            OwnedPixels::Rgba(RgbaImage::from_raw(width, height, raw).ok_or(Status::Corrupt)?)
        }
        _ => return Err(Status::Corrupt),
    };
    Ok((width, height, owned))
}

/// Parse the GIF logical screen and first image descriptor dimensions without
/// decoding any pixel data. A tiny logical screen must not let a huge first
/// frame allocate an oversized buffer inside the decoder.
fn gif_dimensions(data: &[u8]) -> Result<(u32, u32, Option<u32>, Option<u32>), Status> {
    if data.len() < 13 || (&data[..6] != b"GIF87a" && &data[..6] != b"GIF89a") {
        return Err(Status::Corrupt);
    }
    let screen_w = u32::from(u16::from_le_bytes([data[6], data[7]]));
    let screen_h = u32::from(u16::from_le_bytes([data[8], data[9]]));
    if screen_w == 0 || screen_h == 0 {
        return Err(Status::Corrupt);
    }
    let packed = data[10];
    let mut pos = 13usize;
    if packed & 0x80 != 0 {
        let entries = 1usize << ((packed & 0x07) + 1);
        pos = pos.checked_add(entries * 3).ok_or(Status::Corrupt)?;
        if pos > data.len() {
            return Err(Status::Corrupt);
        }
    }
    while pos < data.len() {
        match data[pos] {
            0x21 => {
                // Extension block: label followed by length-prefixed sub-blocks.
                pos = pos.checked_add(2).ok_or(Status::Corrupt)?;
                if pos > data.len() {
                    return Err(Status::Corrupt);
                }
                loop {
                    if pos >= data.len() {
                        return Err(Status::Corrupt);
                    }
                    let len = data[pos] as usize;
                    pos += 1;
                    if len == 0 {
                        break;
                    }
                    pos = pos.checked_add(len).ok_or(Status::Corrupt)?;
                    if pos > data.len() {
                        return Err(Status::Corrupt);
                    }
                }
            }
            0x2C => {
                if pos + 10 > data.len() {
                    return Err(Status::Corrupt);
                }
                let frame_w = u32::from(u16::from_le_bytes([data[pos + 5], data[pos + 6]]));
                let frame_h = u32::from(u16::from_le_bytes([data[pos + 7], data[pos + 8]]));
                if frame_w == 0 || frame_h == 0 {
                    return Err(Status::Corrupt);
                }
                return Ok((screen_w, screen_h, Some(frame_w), Some(frame_h)));
            }
            0x3B => return Ok((screen_w, screen_h, None, None)),
            _ => return Err(Status::Corrupt),
        }
    }
    Ok((screen_w, screen_h, None, None))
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

        let medium = process_image(&wide, 256, 86, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((medium.width, medium.height), (256, 128));
        let high = process_image(&wide, 384, 92, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((high.width, high.height), (384, 192));
        assert_eq!(
            process_image(&wide, 385, 92, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap_err(),
            Status::InvalidRequest
        );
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

    fn webp_with_huge_exif_chunk() -> Vec<u8> {
        let base = encode_webp_fixture(&RgbaImage::from_pixel(1, 1, Rgba([10, 20, 30, 255])));
        let chunks = riff_chunks(&base);
        let mut body = Vec::new();
        let mut vp8x = vec![0x08]; // EXIF flag, no alpha/animation
        vp8x.extend_from_slice(&[0, 0, 0]);
        vp8x.extend_from_slice(&u24_le(0)); // canvas width - 1
        vp8x.extend_from_slice(&u24_le(0)); // canvas height - 1
        append_riff_chunk(&mut body, b"VP8X", &vp8x);
        body.extend_from_slice(&chunks);
        // A chunk header claiming ~3.75 GiB while the file ends right after
        // the eight-byte header. Asking image-webp for EXIF metadata would
        // allocate vec![0; 0xF000_0000] before any read.
        body.extend_from_slice(b"EXIF");
        body.extend_from_slice(&0xF000_0000u32.to_le_bytes());
        let mut out = b"RIFF".to_vec();
        out.extend_from_slice(&((body.len() + 4) as u32).to_le_bytes());
        out.extend_from_slice(b"WEBP");
        out.extend_from_slice(&body);
        out
    }

    #[test]
    fn malformed_webp_exif_chunk_never_allocates_or_aborts() {
        let webp = webp_with_huge_exif_chunk();
        assert!(webp.len() < 128, "fixture should stay tiny: {}", webp.len());
        let thumb = process_image(&webp, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (1, 1));
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
    }

    fn insert_png_chunks(png: &[u8], chunks: &[(&[u8; 4], &[u8])]) -> Vec<u8> {
        assert!(png.len() > 33);
        let mut out = png[..33].to_vec(); // signature + IHDR chunk
        for (kind, data) in chunks {
            out.extend_from_slice(&(data.len() as u32).to_be_bytes());
            out.extend_from_slice(*kind);
            out.extend_from_slice(data);
            let mut crc = crc32fast::Hasher::new();
            crc.update(*kind);
            crc.update(data);
            out.extend_from_slice(&crc.finalize().to_be_bytes());
        }
        out.extend_from_slice(&png[33..]);
        out
    }

    #[test]
    fn png_auxiliary_chunks_are_ignored_without_inflating() {
        let png = encode_png_rgb_fixture(&quadrant_rgb(32, 16));
        // These compressed metadata payloads are intentionally invalid zlib
        // streams: a decoder that tries to inflate them fails with corrupt.
        let with_aux = insert_png_chunks(
            &png,
            &[
                (b"iCCP", b"profile\0\0not-a-zlib-stream"),
                (b"zTXt", b"comment\0\0not-a-zlib-stream"),
                (b"iTXt", b"comment\0\x01\0\0\0not-a-zlib-stream"),
            ],
        );
        let thumb =
            process_image(&with_aux, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (32, 16));
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
    }

    #[test]
    fn png_sixteen_bit_samples_are_stripped_to_eight_bit() {
        let mut bytes = Vec::new();
        {
            let mut encoder = png::Encoder::new(&mut bytes, 2, 2);
            encoder.set_color(png::ColorType::Rgba);
            encoder.set_depth(png::BitDepth::Sixteen);
            let mut writer = encoder.write_header().unwrap();
            // Two opaque pixels and two semi-transparent pixels, big-endian u16.
            let samples: [u16; 16] = [
                0xFFFF, 0x0000, 0x0000, 0xFFFF, 0x0000, 0xFFFF, 0x0000, 0xFFFF, 0x0000, 0x0000,
                0xFFFF, 0x8000, 0xFFFF, 0xFFFF, 0xFFFF, 0x8000,
            ];
            let mut raw = Vec::with_capacity(samples.len() * 2);
            for sample in samples {
                raw.extend_from_slice(&sample.to_be_bytes());
            }
            writer.write_image_data(&raw).unwrap();
        }
        let thumb = process_image(&bytes, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Png);
        assert_eq!((thumb.width, thumb.height), (2, 2));
        let decoded = image::load_from_memory_with_format(&thumb.data, ImageFormat::Png)
            .unwrap()
            .to_rgba8();
        assert!(decoded.get_pixel(0, 0)[3] >= 250);
        assert!((100..=150).contains(&decoded.get_pixel(1, 1)[3]));
    }

    fn gif_header_only(screen: (u16, u16), frame: (u16, u16)) -> Vec<u8> {
        let mut out = b"GIF89a".to_vec();
        out.extend_from_slice(&screen.0.to_le_bytes());
        out.extend_from_slice(&screen.1.to_le_bytes());
        out.extend_from_slice(&[0x80, 0, 0]); // global color table, 2 entries
        out.extend_from_slice(&[0, 0, 0, 255, 255, 255]);
        out.push(0x2C);
        out.extend_from_slice(&[0, 0, 0, 0]); // left, top
        out.extend_from_slice(&frame.0.to_le_bytes());
        out.extend_from_slice(&frame.1.to_le_bytes());
        out.push(0); // packed
        out.extend_from_slice(&[2, 0, 0x3B]); // LZW minimum code size, empty data, trailer
        out
    }

    #[test]
    fn gif_first_frame_dimensions_are_bounded_before_decode() {
        // Logical screen is tiny but the first image descriptor claims 64x64.
        let bomb = gif_header_only((1, 1), (64, 64));
        assert_eq!(
            process_image(&bomb, 128, 82, 1000, &mut no_interrupt).unwrap_err(),
            Status::TooManyPixels
        );
        // An oversized logical screen is also rejected from the header.
        let huge_screen = gif_header_only((64, 64), (1, 1));
        assert_eq!(
            process_image(&huge_screen, 128, 82, 1000, &mut no_interrupt).unwrap_err(),
            Status::TooManyPixels
        );
    }

    #[test]
    fn resize_happens_before_orientation_is_applied() {
        let source_width = 400u32;
        let source_height = 200u32;
        let rgb = quadrant_rgb(source_width, source_height);
        let jpeg = encode_jpeg_fixture(&rgb, 100);
        let rotated = insert_exif_segment(&jpeg, 6, false);
        let thumb = process_image(&rotated, 96, 95, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
        assert_eq!((thumb.width, thumb.height), (48, 96));
        let decoded = decode_thumbnail(&thumb).to_rgb8();
        let samples = [
            (36u32, 24u32, 0usize), // red: source top-left after 90deg CW
            (36, 72, 1),            // green: source top-right
            (12, 24, 2),            // blue: source bottom-left
            (12, 72, 3),            // yellow: source bottom-right
        ];
        for (x, y, color_index) in samples {
            let pixel = decoded.get_pixel(x, y);
            let ok = match color_index {
                0 => pixel[0] > 150 && pixel[1] < 110 && pixel[2] < 110,
                1 => pixel[1] > 140 && pixel[0] < 120 && pixel[2] < 120,
                2 => pixel[2] > 150 && pixel[0] < 110 && pixel[1] < 110,
                3 => pixel[0] > 140 && pixel[1] > 140 && pixel[2] < 120,
                _ => unreachable!(),
            };
            assert!(ok, "sample {x},{y} index {color_index}: {pixel:?}");
        }
    }

    #[test]
    fn decode_reads_poll_cancellation_frequently() {
        let mut noise = RgbImage::new(384, 384);
        let mut state = 0x51A7_3C29u32;
        for pixel in noise.pixels_mut() {
            state = state.wrapping_mul(1664525).wrapping_add(1013904223);
            *pixel = Rgb([(state >> 24) as u8, (state >> 16) as u8, (state >> 8) as u8]);
        }
        let png = encode_png_rgb_fixture(&noise);
        let mut calls = 0usize;
        let thumb = process_image(&png, 128, 82, MAX_SOURCE_PIXELS, &mut || {
            calls += 1;
            Ok(())
        })
        .unwrap();
        assert_eq!((thumb.width, thumb.height), (128, 128));
        assert!(
            calls > 10,
            "decode reads should poll cancellation repeatedly, calls={calls}"
        );

        let mut calls = 0usize;
        let err = process_image(&png, 128, 82, MAX_SOURCE_PIXELS, &mut || {
            calls += 1;
            if calls >= 4 {
                Err(Status::Canceled)
            } else {
                Ok(())
            }
        })
        .unwrap_err();
        assert_eq!(err, Status::Canceled);
    }

    #[test]
    fn preview_image_keeps_oriented_original_dimensions_and_large_side() {
        let source = quadrant_rgb(100, 60);
        let jpeg = insert_exif_segment(&encode_jpeg_fixture(&source, 95), 6, false);
        let preview = process_preview_image(&jpeg, 64, 88, &mut || Ok(())).unwrap();
        assert_eq!(
            (preview.orig_width, preview.orig_height),
            (60, 100),
            "original dimensions must be orientation-corrected"
        );
        assert_eq!(
            (preview.thumbnail.width, preview.thumbnail.height),
            (38, 64)
        );

        let wide = RgbImage::from_fn(4200, 64, |x, y| {
            Rgb([(x % 251) as u8, (y * 3) as u8, ((x + y) % 239) as u8])
        });
        let wide_bytes = encode_jpeg_fixture(&wide, 80);
        let downscaled = process_preview_image(&wide_bytes, 4096, 88, &mut || Ok(())).unwrap();
        assert_eq!((downscaled.orig_width, downscaled.orig_height), (4200, 64));
        assert_eq!(
            (downscaled.thumbnail.width, downscaled.thumbnail.height),
            (4096, 62)
        );
        assert!(downscaled.thumbnail.data.len() <= MAX_IMAGE_PREVIEW_BYTES);
        assert!(downscaled.thumbnail.data.len() < wide.len() * 3);

        let err = process_preview_image(&wide_bytes, 4097, 88, &mut || Ok(()))
            .expect_err("preview max_side above 4096 must be rejected");
        assert_eq!(err, Status::InvalidRequest);
    }

    #[test]
    fn area_predownscaler_handles_rgb_rgba_aspect_ratios_and_cancel() {
        // Large RGB & opaque RGBA trigger area pre-downscaling (src >= pre*2).
        let rgb = quadrant_rgb(1001, 503);
        let jpg = encode_jpeg_fixture(&rgb, 90);
        let thumb = process_image_owned(jpg, 256, 86, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
        assert_eq!((thumb.width, thumb.height), (256, 129));

        let mut opaque_rgba = RgbaImage::new(1000, 500);
        for (x, y, px) in opaque_rgba.enumerate_pixels_mut() {
            let src = rgb.get_pixel(x, y);
            *px = Rgba([src[0], src[1], src[2], 255]);
        }
        let opaque_png = encode_png_rgba_fixture(&opaque_rgba);
        let thumb =
            process_image_owned(opaque_png, 256, 86, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Jpeg);
        assert_eq!((thumb.width, thumb.height), (256, 128));

        // Transparent RGBA preserves alpha through area pre-downscaling.
        let alpha = RgbaImage::from_fn(800, 400, |x, _| {
            if x < 400 {
                Rgba([255, 0, 0, 0])
            } else {
                Rgba([0, 0, 255, 180])
            }
        });
        let alpha_png = encode_png_rgba_fixture(&alpha);
        let thumb =
            process_image_owned(alpha_png, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!(thumb.format, ThumbFormat::Png);
        assert_eq!((thumb.width, thumb.height), (128, 64));
        let decoded = image::load_from_memory_with_format(&thumb.data, ImageFormat::Png)
            .unwrap()
            .to_rgba8();
        assert_eq!(decoded.get_pixel(4, 32)[3], 0);
        assert!((150..=210).contains(&decoded.get_pixel(120, 32)[3]));

        // Extreme aspect ratios bypass 2x area pre-downscale cleanly.
        let tall = encode_png_rgb_fixture(&quadrant_rgb(1, 2000));
        let thumb =
            process_image_owned(tall, 128, 82, MAX_SOURCE_PIXELS, &mut no_interrupt).unwrap();
        assert_eq!((thumb.width, thumb.height), (1, 128));

        // Cancellation is polled during area downscaling.
        let big = RgbImage::new(1024, 1024);
        let mut ticks = 0usize;
        let err = downscale_area_rgb(&big, 512, 512, &mut || {
            ticks += 1;
            if ticks >= 3 {
                Err(Status::Canceled)
            } else {
                Ok(())
            }
        })
        .unwrap_err();
        assert_eq!(err, Status::Canceled);
    }

    #[test]
    fn jpeg_has_eoi_fast_path_and_trailing_bytes() {
        let mut jpg = encode_jpeg_fixture(&quadrant_rgb(64, 64), 85);
        assert!(jpeg_has_eoi(&jpg));
        let truncated = jpg[..jpg.len() - 2].to_vec();
        assert!(!jpeg_has_eoi(&truncated));
        jpg.extend_from_slice(b"trailing-garbage");
        assert!(jpeg_has_eoi(&jpg));
    }
}
