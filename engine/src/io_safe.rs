//! Safe image decoding & encoding with decompression-bomb protection,
//! Stage 0 EXIF orientation normalization, whitelisted EXIF extraction/sanitization
//! (stripping GPS & MakerNote), and 4:4:4 Q95 JPEG / PNG / R8 mask writers.

use std::{
    collections::BTreeMap,
    fs::{self, File},
    io::{BufReader, BufWriter, Cursor, Read, Write},
    path::Path,
};

use anyhow::{bail, ensure, Context, Result};
use exif::{In, Tag};
use image::{
    codecs::{jpeg::JpegEncoder, png::PngEncoder},
    imageops::{self, FilterType},
    DynamicImage, ExtendedColorType, GrayImage, ImageDecoder, ImageEncoder, ImageReader, Limits,
    RgbImage,
};
use serde::{Deserialize, Serialize};

use crate::icc::{self, KnownGamut};

pub const MAX_IMAGE_DIM: u32 = 16_384;
pub const MAX_IMAGE_PIXELS: u64 = 80_000_000;
pub const MAX_IMAGE_FILE_BYTES: u64 = 100 * 1024 * 1024;
pub const MAX_EXIF_BUDGET_BYTES: usize = 16 * 1024;

/// Whitelisted optical & camera metadata (strictly strips GPS, MakerNote, thumbnails).
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ExifInfo {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub make: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lens: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub iso: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exposure_time: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub f_number: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub focal_length: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub focal_length_35mm: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub date_time_original: Option<String>,
    #[serde(default = "default_orientation")]
    pub orientation: u16,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exposure_bias: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub white_balance: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub color_space: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub artist: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub copyright: Option<String>,
}

fn default_orientation() -> u16 {
    1
}

impl ExifInfo {
    /// Merge any optional caller-supplied EXIF overrides (e.g., from Go DB metadata).
    pub fn merge_from_json(&mut self, value: &serde_json::Value) {
        let Some(obj) = value.as_object() else {
            return;
        };
        if self.iso.is_none() {
            if let Some(v) = obj.get("iso").or_else(|| obj.get("ISO")) {
                if let Some(n) = v.as_f64().filter(|n| n.is_finite() && *n > 0.0) {
                    self.iso = Some(n);
                } else if let Some(s) = v.as_str() {
                    if let Ok(n) = s.trim().parse::<f64>() {
                        if n.is_finite() && n > 0.0 {
                            self.iso = Some(n);
                        }
                    }
                }
            }
        }
        let take_str = |key: &str| -> Option<String> {
            obj.get(key)
                .and_then(|v| v.as_str())
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(|s| truncate_utf8_bytes(s, 256).to_owned())
        };
        if self.make.is_none() {
            self.make = take_str("make").or_else(|| take_str("Make"));
        }
        if self.model.is_none() {
            self.model = take_str("model")
                .or_else(|| take_str("Model"))
                .or_else(|| take_str("Camera"));
        }
        if self.lens.is_none() {
            self.lens = take_str("lens").or_else(|| take_str("Lens"));
        }
        if self.date_time_original.is_none() {
            self.date_time_original = take_str("date_time_original");
        }
    }

    pub fn to_metadata_map(&self) -> BTreeMap<String, String> {
        let mut map = BTreeMap::new();
        if let Some(iso) = self.iso {
            map.insert("ISO".to_owned(), format!("{iso:.0}"));
        }
        if let Some(m) = &self.model {
            map.insert("Camera".to_owned(), m.clone());
        }
        if let Some(m) = &self.make {
            map.insert("Make".to_owned(), m.clone());
        }
        if let Some(l) = &self.lens {
            map.insert("Lens".to_owned(), l.clone());
        }
        map
    }
}

/// Decoded image normalized to Stage 0 Top-Left (`Orientation = 1`) coordinates.
#[derive(Debug, Clone)]
pub struct LoadedImage {
    pub rgb: RgbImage,
    pub raw_width: u32,
    pub raw_height: u32,
    pub orientation: u16,
    pub gamut: KnownGamut,
    pub exif: ExifInfo,
}

/// Validate image file size and header dimensions BEFORE allocating pixel buffers.
pub fn inspect_image_header(path: &Path) -> Result<(u32, u32)> {
    let meta = fs::metadata(path)
        .with_context(|| format!("E_IO: Cannot stat image file {}", path.display()))?;
    ensure!(
        meta.is_file(),
        "E_INVALID: Image path is not a regular file"
    );
    ensure!(
        meta.len() > 0 && meta.len() <= MAX_IMAGE_FILE_BYTES,
        "E_LIMIT: Image file size {} exceeds limit ({MAX_IMAGE_FILE_BYTES} bytes)",
        meta.len()
    );

    let reader = ImageReader::open(path)
        .with_context(|| format!("E_IO: Cannot open image {}", path.display()))?
        .with_guessed_format()
        .context("E_DECODE: Cannot identify image container format")?;
    let (w, h) = reader
        .into_dimensions()
        .context("E_DECODE: Cannot read image header dimensions")?;
    validate_dimensions(w, h)?;
    Ok((w, h))
}

pub fn validate_dimensions(width: u32, height: u32) -> Result<()> {
    ensure!(
        width > 0 && height > 0,
        "E_DECODE: Image has zero dimensions ({width}x{height})"
    );
    ensure!(
        width <= MAX_IMAGE_DIM && height <= MAX_IMAGE_DIM,
        "E_LIMIT: Image dimension {width}x{height} exceeds max_dim {MAX_IMAGE_DIM}"
    );
    let pixels = u64::from(width) * u64::from(height);
    ensure!(
        pixels <= MAX_IMAGE_PIXELS,
        "E_LIMIT: Image pixel count {pixels} exceeds max_pixels {MAX_IMAGE_PIXELS}"
    );
    Ok(())
}

/// Stage 0: Normalize EXIF TIFF orientation (`1..=8`) to canonical Top-Left (`Orientation = 1`).
pub fn apply_exif_orientation(img: RgbImage, orientation: u16) -> RgbImage {
    match orientation {
        2 => imageops::flip_horizontal(&img),
        3 => imageops::rotate180(&img),
        4 => imageops::flip_vertical(&img),
        5 => imageops::flip_horizontal(&imageops::rotate90(&img)),
        6 => imageops::rotate90(&img),
        7 => imageops::flip_horizontal(&imageops::rotate270(&img)),
        8 => imageops::rotate270(&img),
        _ => img,
    }
}

/// Read strictly whitelisted optical EXIF tags from a file (bounded <= 16 KB, strips GPS/MakerNote).
pub fn read_exif_whitelist(path: &Path) -> (ExifInfo, bool) {
    let Ok(file) = File::open(path) else {
        return (ExifInfo::default(), false);
    };
    let mut reader = BufReader::with_capacity(64 * 1024, file);
    let Ok(exif_data) = exif::Reader::new()
        .continue_on_error(true)
        .read_from_container(&mut reader)
        .or_else(|e| e.distill_partial_result(|_| {}))
    else {
        return (ExifInfo::default(), false);
    };
    let adobe_rgb = icc::is_adobe_rgb_exif(&exif_data);
    let info = extract_whitelist_fields(&exif_data);
    (info, adobe_rgb)
}

pub fn read_exif_whitelist_bytes(bytes: &[u8]) -> (ExifInfo, bool) {
    let mut cursor = Cursor::new(bytes);
    let Ok(exif_data) = exif::Reader::new()
        .continue_on_error(true)
        .read_from_container(&mut cursor)
        .or_else(|e| e.distill_partial_result(|_| {}))
    else {
        return (ExifInfo::default(), false);
    };
    let adobe_rgb = icc::is_adobe_rgb_exif(&exif_data);
    let info = extract_whitelist_fields(&exif_data);
    (info, adobe_rgb)
}

fn truncate_utf8_bytes(s: &str, max_bytes: usize) -> &str {
    if s.len() <= max_bytes {
        return s;
    }
    let mut end = max_bytes;
    while end > 0 && !s.is_char_boundary(end) {
        end -= 1;
    }
    &s[..end]
}

fn take_budgeted_utf8(s: &str, budget: &mut usize, per_field_cap: usize) -> Option<String> {
    let cleaned = s.trim();
    if cleaned.is_empty() || *budget == 0 {
        return None;
    }
    let max_bytes = (*budget).min(per_field_cap);
    let limited = truncate_utf8_bytes(cleaned, max_bytes);
    if limited.is_empty() {
        return None;
    }
    *budget -= limited.len();
    Some(limited.to_owned())
}

fn extract_whitelist_fields(exif_data: &exif::Exif) -> ExifInfo {
    let mut budget = MAX_EXIF_BUDGET_BYTES;
    let mut take_field = |tag: Tag| -> Option<String> {
        let field = exif_data.get_field(tag, In::PRIMARY)?;
        let raw = if let exif::Value::Ascii(vals) = &field.value {
            vals.iter()
                .filter_map(|b| {
                    let s = String::from_utf8_lossy(b);
                    let trimmed = s.trim_matches(|c: char| c == '\0' || c.is_whitespace());
                    (!trimmed.is_empty()).then(|| trimmed.to_owned())
                })
                .collect::<Vec<_>>()
                .join("; ")
        } else {
            field.display_value().with_unit(exif_data).to_string()
        };
        take_budgeted_utf8(&raw, &mut budget, 512)
    };

    let orientation = exif_data
        .get_field(Tag::Orientation, In::PRIMARY)
        .and_then(|f| f.value.get_uint(0))
        .and_then(|v| u16::try_from(v).ok())
        .filter(|v| (1..=8).contains(v))
        .unwrap_or(1);

    let iso = exif_data
        .get_field(Tag::PhotographicSensitivity, In::PRIMARY)
        .and_then(|f| f.value.get_uint(0))
        .map(f64::from)
        .filter(|v| (25.0..=409_600.0).contains(v));

    ExifInfo {
        make: take_field(Tag::Make),
        model: take_field(Tag::Model),
        lens: take_field(Tag::LensModel),
        iso,
        exposure_time: take_field(Tag::ExposureTime),
        f_number: take_field(Tag::FNumber),
        focal_length: take_field(Tag::FocalLength),
        focal_length_35mm: take_field(Tag::FocalLengthIn35mmFilm),
        date_time_original: take_field(Tag::DateTimeOriginal),
        orientation,
        exposure_bias: take_field(Tag::ExposureBiasValue),
        white_balance: take_field(Tag::WhiteBalance),
        color_space: take_field(Tag::ColorSpace),
        artist: take_field(Tag::Artist),
        copyright: take_field(Tag::Copyright),
    }
}

/// Safely decode an image file with decompression-bomb guards, ICC/EXIF inspection,
/// and Stage 0 EXIF orientation normalization.
pub fn load_oriented_image(path: &Path) -> Result<LoadedImage> {
    let (raw_w, raw_h) = inspect_image_header(path)?;
    let (mut exif_info, adobe_rgb_exif) = read_exif_whitelist(path);

    let mut reader = ImageReader::open(path)
        .with_context(|| format!("E_IO: Cannot open image {}", path.display()))?
        .with_guessed_format()
        .context("E_DECODE: Cannot identify image container format")?;
    let mut limits = Limits::default();
    limits.max_image_width = Some(MAX_IMAGE_DIM);
    limits.max_image_height = Some(MAX_IMAGE_DIM);
    limits.max_alloc = Some(512 * 1024 * 1024);
    reader.limits(limits);

    let mut decoder = reader
        .into_decoder()
        .context("E_DECODE: Failed to initialize image decoder")?;
    let icc_bytes = decoder.icc_profile().ok().flatten();
    let dynamic =
        DynamicImage::from_decoder(decoder).context("E_DECODE: Failed to decode image pixels")?;
    let rgb_raw = dynamic.to_rgb8();

    let orientation = exif_info.orientation;
    let oriented = apply_exif_orientation(rgb_raw, orientation);
    exif_info.orientation = 1;

    let gamut = match icc::detect_gamut(icc_bytes.as_deref()) {
        Some(g) if icc_bytes.is_some() => g,
        _ if adobe_rgb_exif => KnownGamut::AdobeRgb,
        _ => KnownGamut::Srgb,
    };

    Ok(LoadedImage {
        rgb: oriented,
        raw_width: raw_w,
        raw_height: raw_h,
        orientation,
        gamut,
        exif: exif_info,
    })
}

/// Resize an `RgbImage` preserving aspect ratio if its longest edge exceeds `max_edge`.
pub fn resize_long_edge(img: &RgbImage, max_edge: u32) -> RgbImage {
    let max_edge = max_edge.max(1);
    let long = img.width().max(img.height());
    if long <= max_edge {
        return img.clone();
    }
    let scale = f64::from(max_edge) / f64::from(long);
    let nw = ((f64::from(img.width())) * scale).round().max(1.0) as u32;
    let nh = ((f64::from(img.height())) * scale).round().max(1.0) as u32;
    imageops::resize(img, nw, nh, FilterType::Triangle)
}

/// Build a compact sanitized TIFF EXIF payload containing only whitelisted optical tags
/// with `Orientation = 1` (zero GPS, zero MakerNote, guaranteed < 4 KB).
pub fn build_sanitized_exif_tiff(info: &ExifInfo) -> Vec<u8> {
    // Little-endian TIFF header: "II", 42, IFD0 offset = 8
    let mut entries: Vec<(u16, u16, u32, Vec<u8>)> = Vec::new();
    let push_ascii = |entries: &mut Vec<(u16, u16, u32, Vec<u8>)>, tag: u16, s: &str| {
        let mut bytes: Vec<u8> = s.bytes().filter(|&b| b != 0).take(120).collect();
        bytes.push(0);
        entries.push((tag, 2, bytes.len() as u32, bytes));
    };

    if let Some(make) = &info.make {
        push_ascii(&mut entries, 0x010F, make);
    }
    if let Some(model) = &info.model {
        push_ascii(&mut entries, 0x0110, model);
    }
    // Orientation = 1 (Top-Left, SHORT)
    entries.push((0x0112, 3, 1, 1u16.to_le_bytes().to_vec()));
    push_ascii(&mut entries, 0x0131, "Kroma Engine 0.1.0");
    if let Some(artist) = &info.artist {
        push_ascii(&mut entries, 0x013B, artist);
    }
    if let Some(copy) = &info.copyright {
        push_ascii(&mut entries, 0x8298, copy);
    }

    let mut exif_sub: Vec<(u16, u16, u32, Vec<u8>)> = Vec::new();
    if let Some(iso) = info.iso {
        let iso_u16 = iso.round().clamp(1.0, 65535.0) as u16;
        exif_sub.push((0x8827, 3, 1, iso_u16.to_le_bytes().to_vec()));
    }
    if let Some(dt) = &info.date_time_original {
        push_ascii(&mut exif_sub, 0x9003, dt);
    }
    if let Some(lens) = &info.lens {
        push_ascii(&mut exif_sub, 0xA434, lens);
    }

    let has_sub = !exif_sub.is_empty();
    let ifd0_count = entries.len() + usize::from(has_sub);
    entries.sort_by_key(|e| e.0);
    exif_sub.sort_by_key(|e| e.0);

    let mut buf = Vec::with_capacity(512);
    buf.extend_from_slice(b"II");
    buf.extend_from_slice(&42u16.to_le_bytes());
    buf.extend_from_slice(&8u32.to_le_bytes());

    let ifd0_end = 8 + 2 + ifd0_count * 12 + 4;
    let mut data_blob = Vec::new();

    buf.extend_from_slice(&(ifd0_count as u16).to_le_bytes());
    for (tag, typ, count, payload) in &entries {
        buf.extend_from_slice(&tag.to_le_bytes());
        buf.extend_from_slice(&typ.to_le_bytes());
        buf.extend_from_slice(&count.to_le_bytes());
        if payload.len() <= 4 {
            let mut inline = [0u8; 4];
            inline[..payload.len()].copy_from_slice(payload);
            buf.extend_from_slice(&inline);
        } else {
            let off = (ifd0_end + data_blob.len()) as u32;
            buf.extend_from_slice(&off.to_le_bytes());
            data_blob.extend_from_slice(payload);
            if !data_blob.len().is_multiple_of(2) {
                data_blob.push(0);
            }
        }
    }

    let sub_ifd_offset_pos = if has_sub {
        // ExifIFDPointer tag 0x8769 (LONG, count 1)
        buf.extend_from_slice(&0x8769u16.to_le_bytes());
        buf.extend_from_slice(&4u16.to_le_bytes());
        buf.extend_from_slice(&1u32.to_le_bytes());
        let pos = buf.len();
        buf.extend_from_slice(&0u32.to_le_bytes());
        Some(pos)
    } else {
        None
    };

    // Next IFD offset = 0
    buf.extend_from_slice(&0u32.to_le_bytes());
    buf.extend_from_slice(&data_blob);

    if let Some(pos) = sub_ifd_offset_pos {
        if !buf.len().is_multiple_of(2) {
            buf.push(0);
        }
        let sub_start = buf.len() as u32;
        buf[pos..pos + 4].copy_from_slice(&sub_start.to_le_bytes());

        let sub_end = buf.len() + 2 + exif_sub.len() * 12 + 4;
        let mut sub_blob = Vec::new();
        buf.extend_from_slice(&(exif_sub.len() as u16).to_le_bytes());
        for (tag, typ, count, payload) in &exif_sub {
            buf.extend_from_slice(&tag.to_le_bytes());
            buf.extend_from_slice(&typ.to_le_bytes());
            buf.extend_from_slice(&count.to_le_bytes());
            if payload.len() <= 4 {
                let mut inline = [0u8; 4];
                inline[..payload.len()].copy_from_slice(payload);
                buf.extend_from_slice(&inline);
            } else {
                let off = (sub_end + sub_blob.len()) as u32;
                buf.extend_from_slice(&off.to_le_bytes());
                sub_blob.extend_from_slice(payload);
                if !sub_blob.len().is_multiple_of(2) {
                    sub_blob.push(0);
                }
            }
        }
        buf.extend_from_slice(&0u32.to_le_bytes());
        buf.extend_from_slice(&sub_blob);
    }

    buf
}

fn ensure_parent_dir(path: &Path) -> Result<()> {
    if let Some(parent) = path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent).with_context(|| {
                format!("E_IO: Cannot create parent directory {}", parent.display())
            })?;
        }
    }
    Ok(())
}

/// Write an `RgbImage` as a strictly 4:4:4 baseline JPEG with optional ICC profile & sanitized EXIF.
/// Uses `image::codecs::jpeg::JpegEncoder`, which encodes Y/Cb/Cr at 1x1 (4:4:4) sampling.
pub fn write_jpeg_444(
    img: &RgbImage,
    out_path: &Path,
    quality: u8,
    icc: Option<&[u8]>,
    exif_tiff: Option<&[u8]>,
) -> Result<u64> {
    ensure_parent_dir(out_path)?;
    let mut encoded = Vec::with_capacity((img.width() as usize * img.height() as usize) / 2);
    {
        let mut enc = JpegEncoder::new_with_quality(&mut encoded, quality.clamp(1, 100));
        if let Some(profile) = icc {
            let _ = enc.set_icc_profile(profile.to_vec());
        }
        if let Some(exif_bytes) = exif_tiff {
            let _ = enc.set_exif_metadata(exif_bytes.to_vec());
        }
        enc.write_image(
            img.as_raw(),
            img.width(),
            img.height(),
            ExtendedColorType::Rgb8,
        )
        .context("E_IO: Failed to encode 4:4:4 JPEG")?;
    }
    write_bytes_atomic(out_path, &encoded)?;
    Ok(encoded.len() as u64)
}

/// Write an `RgbImage` as PNG with optional ICC profile and sanitized EXIF.
pub fn write_png(
    img: &RgbImage,
    out_path: &Path,
    icc: Option<&[u8]>,
    exif_tiff: Option<&[u8]>,
) -> Result<u64> {
    ensure_parent_dir(out_path)?;
    let mut encoded = Vec::with_capacity(img.as_raw().len() / 2);
    {
        let mut enc = PngEncoder::new(&mut encoded);
        if let Some(profile) = icc {
            let _ = enc.set_icc_profile(profile.to_vec());
        }
        if let Some(exif_bytes) = exif_tiff {
            let _ = enc.set_exif_metadata(exif_bytes.to_vec());
        }
        enc.write_image(
            img.as_raw(),
            img.width(),
            img.height(),
            ExtendedColorType::Rgb8,
        )
        .context("E_IO: Failed to encode PNG")?;
    }
    write_bytes_atomic(out_path, &encoded)?;
    Ok(encoded.len() as u64)
}

/// Write a single-channel 8-bit grayscale PNG (for 512px semantic region masks).
pub fn write_gray_png(img: &GrayImage, out_path: &Path) -> Result<u64> {
    ensure_parent_dir(out_path)?;
    let mut encoded = Vec::with_capacity(img.as_raw().len() / 2);
    {
        let enc = PngEncoder::new(&mut encoded);
        enc.write_image(
            img.as_raw(),
            img.width(),
            img.height(),
            ExtendedColorType::L8,
        )
        .context("E_IO: Failed to encode grayscale PNG mask")?;
    }
    write_bytes_atomic(out_path, &encoded)?;
    Ok(encoded.len() as u64)
}

/// Write bytes atomically via a temporary file in the destination parent directory.
pub fn write_bytes_atomic(out_path: &Path, bytes: &[u8]) -> Result<()> {
    ensure_parent_dir(out_path)?;
    let parent = out_path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    let mut tmp = tempfile::Builder::new()
        .prefix(".kroma-tmp-")
        .tempfile_in(parent)
        .with_context(|| format!("E_IO: Cannot create temp file in {}", parent.display()))?;
    {
        let mut writer = BufWriter::new(tmp.as_file_mut());
        writer
            .write_all(bytes)
            .context("E_IO: Failed writing temporary output file")?;
        writer.flush().context("E_IO: Failed flushing temp file")?;
    }
    tmp.persist(out_path).map_err(|e| {
        anyhow::anyhow!(
            "E_IO: Failed committing output {}: {}",
            out_path.display(),
            e.error
        )
    })?;
    Ok(())
}

/// Read up to `max_bytes` from a file, returning `E_LIMIT` if the file exceeds `max_bytes`.
pub fn read_file_bounded(path: &Path, max_bytes: usize) -> Result<Vec<u8>> {
    let meta =
        fs::metadata(path).with_context(|| format!("E_IO: Cannot stat file {}", path.display()))?;
    ensure!(meta.is_file(), "E_INVALID: Path is not a regular file");
    if meta.len() > max_bytes as u64 {
        bail!(
            "E_LIMIT: File {} ({} bytes) exceeds limit of {max_bytes} bytes",
            path.display(),
            meta.len()
        );
    }
    let file =
        File::open(path).with_context(|| format!("E_IO: Cannot open file {}", path.display()))?;
    let mut out = Vec::with_capacity(meta.len() as usize);
    file.take((max_bytes + 1) as u64)
        .read_to_end(&mut out)
        .with_context(|| format!("E_IO: Failed reading {}", path.display()))?;
    ensure!(
        out.len() <= max_bytes,
        "E_LIMIT: File {} exceeds limit of {max_bytes} bytes",
        path.display()
    );
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::Rgb;

    fn crc32_ieee(bytes: &[u8]) -> u32 {
        let mut crc = 0xFFFF_FFFF_u32;
        for &b in bytes {
            crc ^= u32::from(b);
            for _ in 0..8 {
                let mask = (crc & 1).wrapping_neg();
                crc = (crc >> 1) ^ (0xEDB8_8320 & mask);
            }
        }
        !crc
    }

    fn build_png_bomb_header(w: u32, h: u32) -> Vec<u8> {
        let mut png = vec![0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A];
        let push_chunk = |out: &mut Vec<u8>, tag: &[u8; 4], data: &[u8]| {
            out.extend_from_slice(&(data.len() as u32).to_be_bytes());
            let mut body = Vec::with_capacity(4 + data.len());
            body.extend_from_slice(tag);
            body.extend_from_slice(data);
            let crc = crc32_ieee(&body);
            out.extend_from_slice(&body);
            out.extend_from_slice(&crc.to_be_bytes());
        };
        let mut ihdr = Vec::with_capacity(13);
        ihdr.extend_from_slice(&w.to_be_bytes());
        ihdr.extend_from_slice(&h.to_be_bytes());
        ihdr.extend_from_slice(&[8, 2, 0, 0, 0]);
        push_chunk(&mut png, b"IHDR", &ihdr);
        push_chunk(
            &mut png,
            b"IDAT",
            &[0x78, 0x9C, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01],
        );
        push_chunk(&mut png, b"IEND", &[]);
        png
    }

    #[test]
    fn decompression_bomb_header_rejected_without_decoding() {
        let dir = tempfile::tempdir().unwrap();

        // Case 1: exceeds max_dim (20000 > 16384)
        let dim_bomb = dir.path().join("bomb_dim.png");
        fs::write(&dim_bomb, build_png_bomb_header(20_000, 20_000)).unwrap();
        let err1 = load_oriented_image(&dim_bomb).unwrap_err();
        assert!(
            err1.to_string().contains("E_LIMIT"),
            "Expected E_LIMIT dim bomb rejection, got: {err1:#}"
        );

        // Case 2: each dim <= 16384, but total pixels 12000*8000 = 96MP > 80MP
        let px_bomb = dir.path().join("bomb_pixels.png");
        fs::write(&px_bomb, build_png_bomb_header(12_000, 8_000)).unwrap();
        let err2 = load_oriented_image(&px_bomb).unwrap_err();
        assert!(
            err2.to_string().contains("E_LIMIT"),
            "Expected E_LIMIT pixel bomb rejection, got: {err2:#}"
        );
    }

    #[test]
    fn sanitized_exif_roundtrips_optical_tags_and_orientation_1() {
        let info = ExifInfo {
            make: Some("SONY".into()),
            model: Some("ILCE-7M4".into()),
            lens: Some("FE 35mm F1.4 GM".into()),
            iso: Some(800.0),
            date_time_original: Some("2026:10:01 12:30:00".into()),
            orientation: 6,
            ..ExifInfo::default()
        };
        let tiff = build_sanitized_exif_tiff(&info);
        let dir = tempfile::tempdir().unwrap();
        let out = dir.path().join("test.jpg");
        let img = RgbImage::from_pixel(16, 16, Rgb([120, 140, 160]));
        write_jpeg_444(&img, &out, 95, Some(&icc::srgb_icc()), Some(&tiff)).unwrap();

        let (parsed, _) = read_exif_whitelist(&out);
        assert_eq!(parsed.make.as_deref(), Some("SONY"));
        assert_eq!(parsed.model.as_deref(), Some("ILCE-7M4"));
        assert_eq!(parsed.iso, Some(800.0));
        assert_eq!(parsed.orientation, 1);
    }

    #[test]
    fn exif_orientation_6_rotates_90_cw() {
        // 4x2 image with bright red pixel at top-left (0, 0)
        let mut src = RgbImage::from_pixel(4, 2, Rgb([10, 10, 10]));
        src.put_pixel(0, 0, Rgb([250, 20, 20]));
        let rotated = apply_exif_orientation(src, 6);
        assert_eq!(rotated.width(), 2);
        assert_eq!(rotated.height(), 4);
        // 90 CW moves top-left (0, 0) to top-right (1, 0)
        assert_eq!(*rotated.get_pixel(1, 0), Rgb([250, 20, 20]));
    }

    #[test]
    fn exif_budget_enforced_strictly_in_utf8_bytes() {
        // 4-byte emoji repeated 600 times = 2400 UTF-8 bytes
        let emoji_field = "📷".repeat(600);
        let cjk_field = "胶片色彩".repeat(400);

        // Tight budget: ensure total UTF-8 bytes never exceed budget even with 4-byte chars
        let mut small_budget = 100usize;
        let f1 = take_budgeted_utf8(&emoji_field, &mut small_budget, 512).unwrap();
        assert!(f1.len() <= 100 && f1.len().is_multiple_of(4));
        assert_eq!(f1.len() + small_budget, 100);
        assert!(take_budgeted_utf8(&cjk_field, &mut small_budget, 512).is_none());

        // Full 16 KiB budget across many oversized multi-byte fields
        let mut full_budget = MAX_EXIF_BUDGET_BYTES;
        let mut total_bytes = 0usize;
        for i in 0..64 {
            let src = if i % 2 == 0 { &emoji_field } else { &cjk_field };
            if let Some(s) = take_budgeted_utf8(src, &mut full_budget, 512) {
                assert!(
                    s.len() <= 512,
                    "per-field UTF-8 byte cap exceeded: {}",
                    s.len()
                );
                total_bytes += s.len();
            }
        }
        assert!(
            total_bytes <= MAX_EXIF_BUDGET_BYTES,
            "total UTF-8 bytes {total_bytes} exceeded 16 KiB budget"
        );
        assert!(full_budget < 4);
    }
}
