//! ICC v2.1 profile synthesis, gamut detection, transfer functions (EOTF/OETF),
//! and D65 linear-light 3x3 chromaticity conversions across sRGB, Display P3,
//! and Adobe RGB (1998).

use exif::{In, Tag, Value};
use image::RgbImage;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum KnownGamut {
    #[default]
    Srgb,
    DisplayP3,
    AdobeRgb,
}

impl KnownGamut {
    pub fn parse(raw: &str) -> Option<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "srgb" | "rec709" | "rec.709" => Some(Self::Srgb),
            "display_p3" | "display-p3" | "p3" | "dci-p3" => Some(Self::DisplayP3),
            "adobe_rgb" | "adobe-rgb" | "adobergb" | "adobe_rgb_1998" => Some(Self::AdobeRgb),
            _ => None,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Srgb => "srgb",
            Self::DisplayP3 => "display_p3",
            Self::AdobeRgb => "adobe_rgb",
        }
    }
}

/// Returns `true` when EXIF metadata declares Adobe RGB (1998) via standard camera conventions:
/// 1. `ColorSpace == 2`
/// 2. `InteroperabilityIndex == "R03"`
/// 3. `PrimaryChromaticities` matching Adobe RGB `(0.64, 0.33), (0.21, 0.71), (0.15, 0.06)`
pub fn is_adobe_rgb_exif(exif: &exif::Exif) -> bool {
    if exif
        .get_field(Tag::ColorSpace, In::PRIMARY)
        .and_then(|field| field.value.get_uint(0))
        == Some(2)
    {
        return true;
    }

    for field in exif.fields() {
        if field.tag == Tag::InteroperabilityIndex {
            if let Value::Ascii(values) = &field.value {
                if values.iter().any(|bytes| {
                    let text = std::str::from_utf8(bytes)
                        .unwrap_or_default()
                        .trim_matches(|c: char| c == '\0' || c.is_ascii_whitespace());
                    text.eq_ignore_ascii_case("R03")
                }) {
                    return true;
                }
            }
        }
    }

    if let Some(field) = exif.get_field(Tag::PrimaryChromaticities, In::PRIMARY) {
        if let Value::Rational(values) = &field.value {
            if values.len() >= 6 && values.iter().take(6).all(|r| r.denom != 0) {
                let coords: Vec<f64> = values
                    .iter()
                    .take(6)
                    .map(|r| f64::from(r.num) / f64::from(r.denom))
                    .collect();
                let target = [0.64, 0.33, 0.21, 0.71, 0.15, 0.06];
                if coords
                    .iter()
                    .zip(target)
                    .all(|(actual, expected)| (actual - expected).abs() < 0.008)
                {
                    return true;
                }
            }
        }
    }

    false
}

/// Inspect an embedded ICC profile byte slice to identify common photography color spaces.
pub fn detect_gamut(icc: Option<&[u8]>) -> Option<KnownGamut> {
    let Some(bytes) = icc else {
        return Some(KnownGamut::Srgb);
    };
    let contains_ascii = |needle: &[u8]| {
        bytes
            .windows(needle.len())
            .any(|w| w.eq_ignore_ascii_case(needle))
    };
    let contains_utf16be = |ascii: &[u8]| {
        let mut wide = Vec::with_capacity(ascii.len() * 2);
        for &b in ascii {
            wide.push(0);
            wide.push(b);
        }
        bytes.windows(wide.len()).any(|w| w == wide.as_slice())
    };
    let matches_name = |name: &[u8]| contains_ascii(name) || contains_utf16be(name);

    if matches_name(b"Adobe RGB") || matches_name(b"ClayRGB") {
        Some(KnownGamut::AdobeRgb)
    } else if matches_name(b"Display P3") || matches_name(b"DCI-P3") {
        Some(KnownGamut::DisplayP3)
    } else if matches_name(b"sRGB") || matches_name(b"IEC 61966") {
        Some(KnownGamut::Srgb)
    } else {
        None
    }
}

/// Standard IEC 61966-2-1 sRGB EOTF (`[0, 1]` -> linear `[0, 1]`).
#[inline]
pub fn srgb_to_linear(u: f32) -> f32 {
    let c = u.clamp(0.0, 1.0);
    if c <= 0.04045 {
        c / 12.92
    } else {
        ((c + 0.055) / 1.055).powf(2.4)
    }
}

/// Extended IEC 61966-2-1 sRGB EOTF preserving `u > 1.0` HDR headroom without clamping.
#[inline]
pub fn srgb_to_linear_ext(u: f32) -> f32 {
    if u <= 0.0 {
        0.0
    } else if u <= 0.04045 {
        u / 12.92
    } else {
        ((u + 0.055) / 1.055).powf(2.4)
    }
}

/// Standard IEC 61966-2-1 sRGB OETF (linear `[0, 1]` -> sRGB `[0, 1]`).
#[inline]
pub fn linear_to_srgb(l: f32) -> f32 {
    let c = l.clamp(0.0, 1.0);
    if c <= 0.003_130_8 {
        c * 12.92
    } else {
        1.055 * c.powf(1.0 / 2.4) - 0.055
    }
}

/// Extended IEC 61966-2-1 sRGB OETF preserving `l > 1.0` HDR headroom without clamping.
#[inline]
pub fn linear_to_srgb_ext(l: f32) -> f32 {
    if l <= 0.0 {
        0.0
    } else if l <= 0.003_130_8 {
        l * 12.92
    } else {
        1.055 * l.powf(1.0 / 2.4) - 0.055
    }
}

#[inline]
pub fn gamut_to_linear(u: f32, gamut: KnownGamut) -> f32 {
    match gamut {
        KnownGamut::Srgb | KnownGamut::DisplayP3 => srgb_to_linear(u),
        KnownGamut::AdobeRgb => u.clamp(0.0, 1.0).powf(563.0 / 256.0),
    }
}

#[inline]
pub fn linear_to_gamut(l: f32, gamut: KnownGamut) -> f32 {
    let clamped = l.clamp(0.0, 1.0);
    match gamut {
        KnownGamut::Srgb | KnownGamut::DisplayP3 => linear_to_srgb(clamped),
        KnownGamut::AdobeRgb => clamped.powf(256.0 / 563.0),
    }
}

#[allow(clippy::excessive_precision)]
pub fn rgb_to_xyz_d65(gamut: KnownGamut) -> [[f32; 3]; 3] {
    match gamut {
        KnownGamut::Srgb => [
            [0.412_456_4, 0.357_576_1, 0.180_437_5],
            [0.212_672_9, 0.715_152_2, 0.072_175_0],
            [0.019_333_9, 0.119_192_0, 0.950_304_1],
        ],
        KnownGamut::DisplayP3 => [
            [0.486_570_9, 0.265_667_7, 0.198_217_3],
            [0.228_974_6, 0.691_738_5, 0.079_286_9],
            [0.000_000_0, 0.045_113_4, 1.043_944_4],
        ],
        KnownGamut::AdobeRgb => [
            [0.576_730_9, 0.185_554_0, 0.188_185_2],
            [0.297_376_9, 0.627_349_1, 0.075_274_1],
            [0.027_034_3, 0.070_687_2, 0.991_108_5],
        ],
    }
}

#[allow(clippy::excessive_precision)]
pub fn xyz_d65_to_rgb(gamut: KnownGamut) -> [[f32; 3]; 3] {
    match gamut {
        KnownGamut::Srgb => [
            [3.240_454_2, -1.537_138_5, -0.498_531_4],
            [-0.969_266_0, 1.876_010_8, 0.041_556_0],
            [0.055_643_4, -0.204_025_9, 1.057_225_2],
        ],
        KnownGamut::DisplayP3 => [
            [2.493_496_9, -0.931_383_6, -0.402_710_8],
            [-0.829_489_0, 1.762_664_1, 0.023_624_7],
            [0.035_845_8, -0.076_172_4, 0.956_884_5],
        ],
        KnownGamut::AdobeRgb => [
            [2.041_369_0, -0.564_946_4, -0.344_694_4],
            [-0.969_266_0, 1.876_010_8, 0.041_556_0],
            [0.013_447_4, -0.118_389_7, 1.015_409_6],
        ],
    }
}

pub fn mul3x3(a: [[f32; 3]; 3], b: [[f32; 3]; 3]) -> [[f32; 3]; 3] {
    let mut out = [[0.0_f32; 3]; 3];
    for r in 0..3 {
        for c in 0..3 {
            out[r][c] = a[r][0] * b[0][c] + a[r][1] * b[1][c] + a[r][2] * b[2][c];
        }
    }
    out
}

/// Linear-light 3x3 conversion matrix from `from` primaries to `to` primaries under D65.
pub fn gamut_matrix(from: KnownGamut, to: KnownGamut) -> [[f32; 3]; 3] {
    if from == to {
        return [[1.0, 0.0, 0.0], [0.0, 1.0, 0.0], [0.0, 0.0, 1.0]];
    }
    mul3x3(xyz_d65_to_rgb(to), rgb_to_xyz_d65(from))
}

/// Apply a linear-light 3x3 matrix to an RGB triple with smooth luminance-preserving
/// desaturation toward gray if any transformed channel becomes negative (wide-to-narrow gamut).
#[inline]
pub fn apply_gamut_matrix_safe(m: &[[f32; 3]; 3], r: f32, g: f32, b: f32) -> [f32; 3] {
    let mut nr = m[0][0] * r + m[0][1] * g + m[0][2] * b;
    let mut ng = m[1][0] * r + m[1][1] * g + m[1][2] * b;
    let mut nb = m[2][0] * r + m[2][1] * g + m[2][2] * b;
    let mn = nr.min(ng).min(nb);
    if mn < 0.0 {
        let y = (0.2126 * nr + 0.7152 * ng + 0.0722 * nb).max(0.0);
        if y <= 1e-6 {
            return [0.0, 0.0, 0.0];
        }
        let t = (y / (y - mn).max(1e-6)).clamp(0.0, 1.0);
        nr = y + (nr - y) * t;
        ng = y + (ng - y) * t;
        nb = y + (nb - y) * t;
    }
    [nr.max(0.0), ng.max(0.0), nb.max(0.0)]
}

/// Convert an 8-bit `RgbImage` in-place between `Srgb`, `DisplayP3`, and `AdobeRgb`.
pub fn convert_rgb_image(rgb: &mut RgbImage, from: KnownGamut, to: KnownGamut) {
    if from == to {
        return;
    }
    let mut eotf = [0.0_f32; 256];
    for (i, slot) in eotf.iter_mut().enumerate() {
        *slot = gamut_to_linear((i as f32) / 255.0, from);
    }
    let mat = gamut_matrix(from, to);
    for pixel in rgb.pixels_mut() {
        let r = eotf[pixel[0] as usize];
        let g = eotf[pixel[1] as usize];
        let b = eotf[pixel[2] as usize];
        let [lr, lg, lb] = apply_gamut_matrix_safe(&mat, r, g, b);
        pixel[0] = (linear_to_gamut(lr, to) * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
        pixel[1] = (linear_to_gamut(lg, to) * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
        pixel[2] = (linear_to_gamut(lb, to) * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
    }
}

/// Synthesize a compact, standards-compliant ICC v2.1.0 display profile for the requested gamut.
pub fn icc_profile_for_gamut(gamut: KnownGamut) -> Vec<u8> {
    match gamut {
        KnownGamut::Srgb => srgb_icc(),
        KnownGamut::DisplayP3 => display_p3_icc(),
        KnownGamut::AdobeRgb => adobe_rgb_1998_icc(),
    }
}

pub fn adobe_rgb_1998_icc() -> Vec<u8> {
    build_icc_v2(
        b"Adobe RGB (1998)",
        (0x0000_9C18, 0x0000_4FA5, 0x0000_04FC),
        (0x0000_348D, 0x0000_A02C, 0x0000_0F95),
        (0x0000_2631, 0x0000_102F, 0x0000_BE9C),
        &gamma_curv_tag(0x0233),
    )
}

pub fn srgb_icc() -> Vec<u8> {
    build_icc_v2(
        b"sRGB IEC61966-2.1",
        (0x0000_6FA2, 0x0000_38F5, 0x0000_0390),
        (0x0000_6294, 0x0000_B785, 0x0000_18DA),
        (0x0000_24A0, 0x0000_0F86, 0x0000_B6C3),
        &srgb_curv_tag(),
    )
}

pub fn display_p3_icc() -> Vec<u8> {
    build_icc_v2(
        b"Display P3",
        (0x0000_83D6, 0x0000_3D6E, 0x0000_0000),
        (0x0000_4AD8, 0x0000_B11D, 0x0000_0AD4),
        (0x0000_2828, 0x0000_1175, 0x0000_C859),
        &srgb_curv_tag(),
    )
}

fn push_u16(out: &mut Vec<u8>, v: u16) {
    out.extend_from_slice(&v.to_be_bytes());
}
fn push_u32(out: &mut Vec<u8>, v: u32) {
    out.extend_from_slice(&v.to_be_bytes());
}
fn pad4(out: &mut Vec<u8>) {
    while !out.len().is_multiple_of(4) {
        out.push(0);
    }
}
fn xyz_tag(x: u32, y: u32, z: u32) -> Vec<u8> {
    let mut tag = Vec::with_capacity(20);
    tag.extend_from_slice(b"XYZ ");
    push_u32(&mut tag, 0);
    push_u32(&mut tag, x);
    push_u32(&mut tag, y);
    push_u32(&mut tag, z);
    tag
}
fn desc_tag(ascii: &[u8]) -> Vec<u8> {
    let mut tag = Vec::with_capacity(90 + ascii.len() + 1);
    tag.extend_from_slice(b"desc");
    push_u32(&mut tag, 0);
    push_u32(&mut tag, (ascii.len() + 1) as u32);
    tag.extend_from_slice(ascii);
    tag.push(0);
    push_u32(&mut tag, 0);
    push_u32(&mut tag, 0);
    push_u16(&mut tag, 0);
    tag.push(0);
    tag.resize(tag.len() + 67, 0);
    tag
}
fn text_tag(ascii: &[u8]) -> Vec<u8> {
    let mut tag = Vec::with_capacity(8 + ascii.len() + 1);
    tag.extend_from_slice(b"text");
    push_u32(&mut tag, 0);
    tag.extend_from_slice(ascii);
    tag.push(0);
    tag
}
fn gamma_curv_tag(gamma_u8f8: u16) -> Vec<u8> {
    let mut tag = Vec::with_capacity(14);
    tag.extend_from_slice(b"curv");
    push_u32(&mut tag, 0);
    push_u32(&mut tag, 1);
    push_u16(&mut tag, gamma_u8f8);
    tag
}
fn srgb_curv_tag() -> Vec<u8> {
    const N: u32 = 1024;
    let mut tag = Vec::with_capacity(12 + (N as usize) * 2);
    tag.extend_from_slice(b"curv");
    push_u32(&mut tag, 0);
    push_u32(&mut tag, N);
    for i in 0..N {
        let u = (i as f32) / ((N - 1) as f32);
        let lin = srgb_to_linear(u);
        let q = (lin * 65535.0 + 0.5).clamp(0.0, 65535.0) as u16;
        push_u16(&mut tag, q);
    }
    tag
}

fn build_icc_v2(
    description: &[u8],
    r_xyz: (u32, u32, u32),
    g_xyz: (u32, u32, u32),
    b_xyz: (u32, u32, u32),
    trc: &[u8],
) -> Vec<u8> {
    let desc = desc_tag(description);
    let cprt = text_tag(b"Public Domain");
    let wtpt = xyz_tag(0x0000_F351, 0x0001_0000, 0x0001_16CC); // D65
    let r_tag = xyz_tag(r_xyz.0, r_xyz.1, r_xyz.2);
    let g_tag = xyz_tag(g_xyz.0, g_xyz.1, g_xyz.2);
    let b_tag = xyz_tag(b_xyz.0, b_xyz.1, b_xyz.2);

    let tag_count: u32 = 9;
    let table_end = 128 + 4 + (tag_count as usize) * 12;
    let mut body = Vec::new();
    let mut push_payload = |payload: &[u8]| -> (u32, u32) {
        pad4(&mut body);
        let offset = (table_end + body.len()) as u32;
        let size = payload.len() as u32;
        body.extend_from_slice(payload);
        (offset, size)
    };

    let desc_loc = push_payload(&desc);
    let cprt_loc = push_payload(&cprt);
    let wtpt_loc = push_payload(&wtpt);
    let rxyz_loc = push_payload(&r_tag);
    let gxyz_loc = push_payload(&g_tag);
    let bxyz_loc = push_payload(&b_tag);
    let trc_loc = push_payload(trc);
    pad4(&mut body);

    let total_size = (table_end + body.len()) as u32;
    let mut profile = Vec::with_capacity(total_size as usize);

    push_u32(&mut profile, total_size);
    profile.extend_from_slice(b"ADBE");
    push_u32(&mut profile, 0x0210_0000);
    profile.extend_from_slice(b"mntr");
    profile.extend_from_slice(b"RGB ");
    profile.extend_from_slice(b"XYZ ");
    for v in [2026_u16, 1, 1, 0, 0, 0] {
        push_u16(&mut profile, v);
    }
    profile.extend_from_slice(b"acsp");
    profile.extend_from_slice(b"APPL");
    push_u32(&mut profile, 0);
    profile.extend_from_slice(b"none");
    push_u32(&mut profile, 0);
    push_u32(&mut profile, 0);
    push_u32(&mut profile, 0);
    push_u32(&mut profile, 0);
    push_u32(&mut profile, 0x0000_F6D6);
    push_u32(&mut profile, 0x0001_0000);
    push_u32(&mut profile, 0x0000_D32D);
    profile.extend_from_slice(b"KRMA");
    profile.resize(128, 0);

    push_u32(&mut profile, tag_count);
    for (sig, (offset, size)) in [
        (*b"desc", desc_loc),
        (*b"cprt", cprt_loc),
        (*b"wtpt", wtpt_loc),
        (*b"rXYZ", rxyz_loc),
        (*b"gXYZ", gxyz_loc),
        (*b"bXYZ", bxyz_loc),
        (*b"rTRC", trc_loc),
        (*b"gTRC", trc_loc),
        (*b"bTRC", trc_loc),
    ] {
        profile.extend_from_slice(&sig);
        push_u32(&mut profile, offset);
        push_u32(&mut profile, size);
    }
    profile.extend_from_slice(&body);
    debug_assert_eq!(profile.len(), total_size as usize);
    profile
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::Rgb;

    #[test]
    fn icc_profiles_roundtrip_and_headers_valid() {
        for (gamut, icc) in [
            (KnownGamut::Srgb, srgb_icc()),
            (KnownGamut::DisplayP3, display_p3_icc()),
            (KnownGamut::AdobeRgb, adobe_rgb_1998_icc()),
        ] {
            assert_eq!(
                u32::from_be_bytes(icc[0..4].try_into().unwrap()) as usize,
                icc.len()
            );
            assert_eq!(&icc[12..24], b"mntrRGB XYZ ");
            assert_eq!(&icc[36..40], b"acsp");
            assert_eq!(detect_gamut(Some(&icc)), Some(gamut));
        }
    }

    #[test]
    fn extended_srgb_transfer_preserves_hdr_roundtrip() {
        for v in [0.0_f32, 0.002, 0.18, 0.5, 1.0, 1.5, 2.75] {
            let enc = linear_to_srgb_ext(v);
            let dec = srgb_to_linear_ext(enc);
            assert!((dec - v).abs() < 1e-5, "roundtrip mismatch for {v}: {dec}");
        }
    }

    #[test]
    fn gamut_conversion_preserves_neutrals_and_luminance() {
        let mut img = RgbImage::from_fn(2, 1, |x, _| {
            if x == 0 {
                Rgb([128, 128, 128])
            } else {
                Rgb([40, 200, 60])
            }
        });
        let before_xyz_y = {
            let r = gamut_to_linear(40.0 / 255.0, KnownGamut::AdobeRgb);
            let g = gamut_to_linear(200.0 / 255.0, KnownGamut::AdobeRgb);
            let b = gamut_to_linear(60.0 / 255.0, KnownGamut::AdobeRgb);
            let m = rgb_to_xyz_d65(KnownGamut::AdobeRgb);
            m[1][0] * r + m[1][1] * g + m[1][2] * b
        };
        convert_rgb_image(&mut img, KnownGamut::AdobeRgb, KnownGamut::Srgb);
        let grey = img.get_pixel(0, 0);
        assert_eq!(grey[0], grey[1]);
        assert_eq!(grey[1], grey[2]);

        let green = img.get_pixel(1, 0);
        assert!(green[1] > 180 && green[1] > green[0] + 150);
        let after_xyz_y = {
            let r = srgb_to_linear(f32::from(green[0]) / 255.0);
            let g = srgb_to_linear(f32::from(green[1]) / 255.0);
            let b = srgb_to_linear(f32::from(green[2]) / 255.0);
            let m = rgb_to_xyz_d65(KnownGamut::Srgb);
            m[1][0] * r + m[1][1] * g + m[1][2] * b
        };
        assert!(
            (after_xyz_y - before_xyz_y).abs() < 0.015,
            "Gamut projection should preserve CIE Y luminance: before={before_xyz_y} after={after_xyz_y}"
        );
    }
}
