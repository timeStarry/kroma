//! Complete 14-stage `f32` linear-light imaging & color pipeline with strict
//! mathematical parity against `web/src/engine/webgl.ts` (see `docs/CONTRACTS.md` Section 2):
//!
//! 0. EXIF Orientation normalization (performed on ingest / export via `io_safe::apply_exif_orientation`)
//! 1. Linearize source gamut -> Linear Rec.709 / sRGB (`f32`)
//! 2. Inverse Geometry resample (`rotate_90` -> `angle` -> `flip_h/v` -> `crop`)
//! 3. Mired Bradford WB (ref 5500K, Rec.709 luma-normalized) + Exposure (`* 2^EV`)
//! 4. Global Tone (Highlights / Shadows / Whites / Blacks + 0.18-pivot Contrast, preserves HDR > 1.0)
//! 5. Presence (`dehaze` & `clarity` via fixed 256px long-edge pyramid 13-tap separable Gaussian)
//! 6. Tone Curve (sRGB extended domain Fritsch-Carlson 256-LUT with HDR tail-slope linear extrapolation)
//! 7. 3-Way Color Grading (`shadows` / `midtones` / `highlights` + `balance` + `blending`)
//! 8. 8-Band OKLab HSL (partition-of-unity + chroma gate + constant-L gamut projection)
//! 9. Global Color (skin-protected OKLab Vibrance + Saturation)
//! 10. Local Adjustments (BEFORE 3D LUT! Semantic inverse-geometry masks & parametric shapes, single reused low-freq pyramid)
//! 11. 3D LUT Creative Look (sRGB domain 6-simplex tetrahedral interpolation preserving HDR peak ratio)
//! 12. Detail & Organic Film Grain (lightweight chroma/luma denoise + edge-masked USM + PCG32 virtual 2048px grain)
//! 13. C1-continuous Soft Highlight Roll-off `[0.985, 1.015] -> [0.985, 1.0]`
//! 14. Target Gamut Encode (`sRGB` / `Display P3` / `Adobe RGB`)

use anyhow::{bail, ensure, Context, Result};
use image::{imageops, Rgb, RgbImage};

use crate::{
    icc::{
        apply_gamut_matrix_safe, gamut_matrix, gamut_to_linear, linear_to_gamut, linear_to_srgb,
        linear_to_srgb_ext, srgb_to_linear, srgb_to_linear_ext, KnownGamut,
    },
    lut::{get_builtin_look, Lut3D, ALLOWED_LUT_SIZES},
    recipe::{
        build_curve_lut, ColorGradingEdit, ColorWheel, EditRecipe, GeometryEdit, GrainEdit,
        HslEdit, LocalOp, LocalTarget, WhiteBalanceEdit,
    },
    regions::MaskSet,
};

/// v1.5-ready scene-referred linear Rec.709 / sRGB `f32` image buffer (values may exceed `1.0`).
#[derive(Debug, Clone)]
pub struct LinearImageF32 {
    pub width: usize,
    pub height: usize,
    /// Interleaved `[R, G, B, ...]` linear light values (`len == width * height * 3`).
    pub data: Vec<f32>,
}

impl LinearImageF32 {
    pub fn from_rgb_image(src: &RgbImage, source_gamut: KnownGamut) -> Self {
        let width = src.width() as usize;
        let height = src.height() as usize;
        let mut eotf = [0.0_f32; 256];
        for (i, slot) in eotf.iter_mut().enumerate() {
            *slot = gamut_to_linear((i as f32) / 255.0, source_gamut);
        }
        let mat = (source_gamut != KnownGamut::Srgb)
            .then(|| gamut_matrix(source_gamut, KnownGamut::Srgb));
        let raw = src.as_raw();
        let mut data = vec![0.0_f32; width * height * 3];
        par_rows_mut(&mut data, width * 3, |y, out_row| {
            let in_row = &raw[y * width * 3..(y + 1) * width * 3];
            for x in 0..width {
                let o = x * 3;
                let r = eotf[in_row[o] as usize];
                let g = eotf[in_row[o + 1] as usize];
                let b = eotf[in_row[o + 2] as usize];
                if let Some(m) = mat {
                    let [nr, ng, nb] = apply_gamut_matrix_safe(&m, r, g, b);
                    out_row[o] = nr;
                    out_row[o + 1] = ng;
                    out_row[o + 2] = nb;
                } else {
                    out_row[o] = r;
                    out_row[o + 1] = g;
                    out_row[o + 2] = b;
                }
            }
        });
        Self {
            width,
            height,
            data,
        }
    }
}

pub struct RenderOptions<'a> {
    pub source_gamut: KnownGamut,
    pub target_gamut: KnownGamut,
    pub masks: Option<&'a MaskSet>,
    pub custom_lut: Option<&'a Lut3D>,
}

impl Default for RenderOptions<'_> {
    fn default() -> Self {
        Self {
            source_gamut: KnownGamut::Srgb,
            target_gamut: KnownGamut::Srgb,
            masks: None,
            custom_lut: None,
        }
    }
}

#[derive(Debug, Clone)]
pub struct RenderOutput {
    pub rgb: RgbImage,
    /// Stage 14 sRGB `f32` buffer `[0, 1]` (always computed for exact Critic v2 inspection).
    pub srgb_f32: Vec<f32>,
    pub width: usize,
    pub height: usize,
}

/// Parallel row-band executor using `std::thread::scope` (zero external threadpool dependency).
pub fn par_rows_mut<T: Send>(
    slice: &mut [T],
    row_stride: usize,
    f: impl Fn(usize, &mut [T]) + Sync,
) {
    if row_stride == 0 || slice.is_empty() {
        return;
    }
    let total_rows = slice.len() / row_stride;
    let threads = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1)
        .min(8);
    if threads <= 1 || total_rows < 64 {
        for (y, row) in slice.chunks_exact_mut(row_stride).enumerate() {
            f(y, row);
        }
        return;
    }
    let band_rows = total_rows.div_ceil(threads);
    let band_elems = band_rows * row_stride;
    let f_ref = &f;
    std::thread::scope(|s| {
        for (band_idx, band) in slice.chunks_mut(band_elems).enumerate() {
            let y_start = band_idx * band_rows;
            s.spawn(move || {
                for (dy, row) in band.chunks_exact_mut(row_stride).enumerate() {
                    f_ref(y_start + dy, row);
                }
            });
        }
    });
}

#[inline]
pub fn smoothstep(edge0: f32, edge1: f32, x: f32) -> f32 {
    let denom = edge1 - edge0;
    if denom.abs() < 1e-7 {
        return if x >= edge1 { 1.0 } else { 0.0 };
    }
    let t = ((x - edge0) / denom).clamp(0.0, 1.0);
    t * t * (3.0 - 2.0 * t)
}

#[inline]
pub fn luma_709(r: f32, g: f32, b: f32) -> f32 {
    0.2126 * r + 0.7152 * g + 0.0722 * b
}

/// Safe signed cube root matching GLSL `sign(x) * pow(max(abs(x), 0.0), 1.0/3.0)` (zero NaN).
#[inline]
pub fn safe_cbrt(x: f32) -> f32 {
    if x == 0.0 || !x.is_finite() {
        0.0
    } else {
        x.signum() * x.abs().cbrt()
    }
}

/// Linear sRGB -> OKLab `(L, a, b)` per Björn Ottosson's specification.
#[inline]
#[allow(clippy::excessive_precision)]
pub fn linear_rgb_to_oklab(r: f32, g: f32, b: f32) -> [f32; 3] {
    let l = 0.41222147 * r + 0.53633254 * g + 0.05144599 * b;
    let m = 0.21190350 * r + 0.68069955 * g + 0.10739696 * b;
    let s = 0.08830246 * r + 0.28171884 * g + 0.62997870 * b;

    let l_ = safe_cbrt(l.max(0.0));
    let m_ = safe_cbrt(m.max(0.0));
    let s_ = safe_cbrt(s.max(0.0));

    [
        0.21045426 * l_ + 0.79361779 * m_ - 0.00407205 * s_,
        1.97799850 * l_ - 2.42859221 * m_ + 0.45059371 * s_,
        0.02590404 * l_ + 0.78277177 * m_ - 0.80867577 * s_,
    ]
}

/// OKLab `(L, a, b)` -> linear sRGB with constant-L gamut-preserving projection (preserves HDR > 1.0).
#[inline]
#[allow(clippy::excessive_precision)]
pub fn oklab_to_linear_rgb_safe(l_ok: f32, a_ok: f32, b_ok: f32) -> [f32; 3] {
    let l_ = l_ok + 0.396_337_78 * a_ok + 0.215_803_76 * b_ok;
    let m_ = l_ok - 0.105_561_35 * a_ok - 0.063_854_17 * b_ok;
    let s_ = l_ok - 0.089_484_18 * a_ok - 1.291_485_55 * b_ok;

    let l3 = l_ * l_ * l_;
    let m3 = m_ * m_ * m_;
    let s3 = s_ * s_ * s_;

    let mut nr = 4.076_741_66 * l3 - 3.307_711_59 * m3 + 0.230_969_93 * s3;
    let mut ng = -1.268_438_00 * l3 + 2.609_757_40 * m3 - 0.341_319_40 * s3;
    let mut nb = -0.004_196_09 * l3 - 0.703_418_61 * m3 + 1.707_614_70 * s3;

    let mn = nr.min(ng).min(nb);
    if mn < 0.0 {
        let y = (l_ok * l_ok * l_ok).max(0.0);
        let t = (y / (y - mn).max(1e-6)).clamp(0.0, 1.0);
        nr = y + (nr - y) * t;
        ng = y + (ng - y) * t;
        nb = y + (nb - y) * t;
    }
    [nr.max(0.0), ng.max(0.0), nb.max(0.0)]
}

/// Perceptual gamma-2.2 hue `[0..360)`, HSV saturation `[0..1]`, and normalized max component.
/// Preserves accurate hue & saturation even for HDR pixels `> 1.0`.
#[inline]
pub fn linear_rgb_to_perceptual_hs(r: f32, g: f32, b: f32) -> (f32, f32, f32) {
    let peak = r.max(g).max(b).max(1.0);
    let inv_g = 1.0_f32 / 2.2_f32;
    let pr = (r.max(0.0) / peak).powf(inv_g);
    let pg = (g.max(0.0) / peak).powf(inv_g);
    let pb = (b.max(0.0) / peak).powf(inv_g);
    let cmax = pr.max(pg).max(pb);
    let cmin = pr.min(pg).min(pb);
    let delta = cmax - cmin;
    if delta < 1e-5 || cmax < 1e-5 {
        return (0.0, 0.0, cmax);
    }
    let sat = delta / cmax;
    let h_raw = if (cmax - pr).abs() < 1e-6 {
        ((pg - pb) / delta).rem_euclid(6.0)
    } else if (cmax - pg).abs() < 1e-6 {
        (pb - pr) / delta + 2.0
    } else {
        (pr - pg) / delta + 4.0
    };
    ((h_raw * 60.0).rem_euclid(360.0), sat, cmax)
}

/// Stage 3: Mired Bradford WB gains relative to 5500K (Rec.709 luminance normalized).
pub fn wb_linear_gains(wb: &WhiteBalanceEdit) -> [f32; 3] {
    if wb.is_neutral_gains() {
        return [1.0, 1.0, 1.0];
    }
    let temp = wb.temp.clamp(2000.0, 20_000.0) as f32;
    let tint = wb.tint.clamp(-150.0, 150.0) as f32;

    let warm = ((1_000_000.0_f32 / 5500.0_f32 - 1_000_000.0_f32 / temp) / 140.0).clamp(-1.35, 1.35);
    let tn = (tint / 150.0).clamp(-1.0, 1.0);

    let r = 2.0_f32.powf(warm * 0.52 + tn * 0.22);
    let g = 2.0_f32.powf(-tn * 0.34);
    let b = 2.0_f32.powf(-warm * 0.58 + tn * 0.22);

    let norm = luma_709(r, g, b).max(1e-4);
    [r / norm, g / norm, b / norm]
}

#[inline]
pub fn local_wb_gains(temp_norm: f32, tint_norm: f32) -> [f32; 3] {
    if temp_norm.abs() < 1e-4 && tint_norm.abs() < 1e-4 {
        return [1.0, 1.0, 1.0];
    }
    let warm = temp_norm * 0.65;
    let tn = tint_norm * 0.65;
    let r = 2.0_f32.powf(warm * 0.52 + tn * 0.22);
    let g = 2.0_f32.powf(-tn * 0.34);
    let b = 2.0_f32.powf(-warm * 0.58 + tn * 0.22);
    let norm = luma_709(r, g, b).max(1e-4);
    [r / norm, g / norm, b / norm]
}

/// Zero-luminance unit RGB chroma offset vector for an OKLab hue angle (`hue_deg`).
#[inline]
#[allow(clippy::excessive_precision)]
pub fn ok_hue_unit_rgb(hue_deg: f32) -> [f32; 3] {
    let rad = hue_deg.to_radians();
    let (b, a) = rad.sin_cos();
    let dl = 0.396_337_78 * a + 0.215_803_76 * b;
    let dm = -0.105_561_35 * a - 0.063_854_17 * b;
    let ds = -0.089_484_18 * a - 1.291_485_55 * b;
    let tr = 4.076_741_66 * dl - 3.307_711_59 * dm + 0.230_969_93 * ds;
    let tg = -1.268_438_00 * dl + 2.609_757_40 * dm - 0.341_319_40 * ds;
    let tb = -0.004_196_09 * dl - 0.703_418_61 * dm + 1.707_614_70 * ds;
    let y = luma_709(tr, tg, tb);
    let zr = tr - y;
    let zg = tg - y;
    let zb = tb - y;
    let len = (zr * zr + zg * zg + zb * zb).sqrt().max(1e-5);
    [zr / len, zg / len, zb / len]
}

/// Stage 13: C1-continuous soft highlight shoulder `[0.985, 1.015] -> [0.985, 1.0]`.
#[inline]
pub fn soft_highlight_rolloff(v: f32) -> f32 {
    if !v.is_finite() {
        return if v.is_infinite() && v.is_sign_positive() {
            1.0
        } else {
            0.0
        };
    }
    if v <= 0.985 {
        v.max(0.0)
    } else if v >= 1.015 {
        1.0
    } else {
        let u = (v - 0.985) / 0.03;
        0.985 + 0.015 * (2.0 * u - u * u)
    }
}

/// Stage 2 & Stage 10 shared inverse geometry mapping:
/// Forward order: `rotate_90 -> angle -> flip_h/v -> crop`.
/// Inverse order: `inv_crop -> inv_flip_h/v -> inv_angle -> inv_rotate_90`.
/// Maps output normalized UV `(u_out, v_out)` in `[0, 1]^2` back to Stage 0 source UV `(sx, sy)`.
#[inline]
pub fn inv_geometry_uv(
    u_out: f32,
    v_out: f32,
    src_w: usize,
    src_h: usize,
    g: &GeometryEdit,
) -> (f32, f32) {
    let swapped = matches!(g.rotate_90, 90 | 270);
    let orient_w = (if swapped { src_h } else { src_w }).max(1) as f64;
    let orient_h = (if swapped { src_w } else { src_h }).max(1) as f64;
    let orient_aspect = orient_w / orient_h;
    let crop = g.effective_crop();

    // 1. Undo crop
    let mut rx = crop.x + f64::from(u_out) * crop.width;
    let mut ry = crop.y + f64::from(v_out) * crop.height;

    // 2. Undo flip_h / flip_v
    if g.flip_h {
        rx = 1.0 - rx;
    }
    if g.flip_v {
        ry = 1.0 - ry;
    }

    // 3. Undo straighten angle around oriented center (0.5, 0.5) in metric coordinates
    if g.angle.abs() >= 1e-4 {
        let rad = (-g.angle).to_radians();
        let (sin_a, cos_a) = rad.sin_cos();
        let dx = (rx - 0.5) * orient_aspect;
        let dy = ry - 0.5;
        let ux = dx * cos_a - dy * sin_a;
        let uy = dx * sin_a + dy * cos_a;
        rx = ux / orient_aspect + 0.5;
        ry = uy + 0.5;
    }

    // 4. Undo right-angle clockwise rotation
    let (sx, sy) = match g.rotate_90 {
        90 => (ry, 1.0 - rx),
        180 => (1.0 - rx, 1.0 - ry),
        270 => (1.0 - ry, rx),
        _ => (rx, ry),
    };
    (sx as f32, sy as f32)
}

/// Output pixel dimensions after Stage 2 Geometry.
pub fn output_dimensions(src_w: usize, src_h: usize, g: &GeometryEdit) -> (usize, usize) {
    let swapped = matches!(g.rotate_90, 90 | 270);
    let orient_w = if swapped { src_h } else { src_w };
    let orient_h = if swapped { src_w } else { src_h };
    let crop = g.effective_crop();
    let out_w = ((orient_w as f64) * crop.width).round().max(1.0) as usize;
    let out_h = ((orient_h as f64) * crop.height).round().max(1.0) as usize;
    (out_w, out_h)
}

#[inline]
fn sample_rgb_bilinear(src: &[f32], w: usize, h: usize, u: f32, v: f32) -> [f32; 3] {
    let fx = u * w as f32 - 0.5;
    let fy = v * h as f32 - 0.5;
    let max_x = (w - 1) as isize;
    let max_y = (h - 1) as isize;

    let x0 = fx.floor() as isize;
    let y0 = fy.floor() as isize;
    let tx = (fx - x0 as f32).clamp(0.0, 1.0);
    let ty = (fy - y0 as f32).clamp(0.0, 1.0);

    let sx0 = x0.clamp(0, max_x) as usize;
    let sx1 = (x0 + 1).clamp(0, max_x) as usize;
    let sy0 = y0.clamp(0, max_y) as usize;
    let sy1 = (y0 + 1).clamp(0, max_y) as usize;

    let o00 = (sy0 * w + sx0) * 3;
    let o10 = (sy0 * w + sx1) * 3;
    let o01 = (sy1 * w + sx0) * 3;
    let o11 = (sy1 * w + sx1) * 3;

    let mut out = [0.0_f32; 3];
    for c in 0..3 {
        let top = src[o00 + c] + (src[o10 + c] - src[o00 + c]) * tx;
        let bot = src[o01 + c] + (src[o11 + c] - src[o01 + c]) * tx;
        out[c] = (top + (bot - top) * ty).max(0.0);
    }
    out
}

/// Stage 2: Inverse geometry resample using exact center-aligned bilinear sampling
/// (identical to WebGL2 `GL_LINEAR` hardware sampling).
/// Out-of-bounds inverse UVs strictly fill `[0.0, 0.0, 0.0]` (matching `PASS1_FS` in `webgl.ts`)
/// so uncropped rotations never exhibit edge-stretch streaking parity drift.
pub fn resample_geometry(
    src: &[f32],
    src_w: usize,
    src_h: usize,
    g: &GeometryEdit,
) -> (Vec<f32>, usize, usize) {
    if g.is_identity() {
        return (src.to_vec(), src_w, src_h);
    }
    let (out_w, out_h) = output_dimensions(src_w, src_h, g);
    let mut out = vec![0.0_f32; out_w * out_h * 3];
    let inv_w = 1.0 / out_w as f32;
    let inv_h = 1.0 / out_h as f32;

    par_rows_mut(&mut out, out_w * 3, |oy, row| {
        let v_out = (oy as f32 + 0.5) * inv_h;
        for ox in 0..out_w {
            let u_out = (ox as f32 + 0.5) * inv_w;
            let (sx, sy) = inv_geometry_uv(u_out, v_out, src_w, src_h, g);
            let px = if !(0.0..=1.0).contains(&sx) || !(0.0..=1.0).contains(&sy) {
                [0.0, 0.0, 0.0]
            } else {
                sample_rgb_bilinear(src, src_w, src_h, sx, sy)
            };
            let o = ox * 3;
            row[o] = px[0];
            row[o + 1] = px[1];
            row[o + 2] = px[2];
        }
    });
    (out, out_w, out_h)
}

/// Fixed 256px long-edge pyramid low-frequency RGB buffer for resolution-invariant
/// Stage 5 Presence (`dehaze` / `clarity`) and Stage 10 Local Clarity.
#[derive(Debug, Clone)]
pub struct LowFreqPyramid {
    pub width: usize,
    pub height: usize,
    pub data: Vec<f32>,
}

const GAUSS_13_WEIGHTS: [f32; 7] = [
    0.121_641_34,
    0.116_773_08,
    0.103_294_67,
    0.084_201_08,
    0.063_236_53,
    0.043_765_56,
    0.027_908_41,
]; // Symmetric 13-tap Gaussian (r=6, sigma=3.5), exact normalized sum = w[0] + 2*sum(w[1..7]) = 1.00000000

impl LowFreqPyramid {
    pub fn build(src: &[f32], width: usize, height: usize) -> Self {
        const PYR_LONG: usize = 256;
        let (pw, ph) = if width >= height {
            let h_scaled = ((PYR_LONG as f64) * (height as f64) / (width.max(1) as f64))
                .round()
                .max(1.0) as usize;
            (PYR_LONG, h_scaled)
        } else {
            let w_scaled = ((PYR_LONG as f64) * (width as f64) / (height.max(1) as f64))
                .round()
                .max(1.0) as usize;
            (w_scaled, PYR_LONG)
        };

        // Area-averaged resample into fixed 256px grid -> zero drift across 512 / 1024 / 2048 / 6000px
        let mut base = vec![0.0_f32; pw * ph * 3];
        if width >= pw && height >= ph {
            for py in 0..ph {
                let y0 = (py * height) / ph;
                let y1 = (((py + 1) * height) / ph).max(y0 + 1).min(height);
                for px in 0..pw {
                    let x0 = (px * width) / pw;
                    let x1 = (((px + 1) * width) / pw).max(x0 + 1).min(width);
                    let mut sr = 0.0_f64;
                    let mut sg = 0.0_f64;
                    let mut sb = 0.0_f64;
                    let mut cnt = 0.0_f64;
                    for sy in y0..y1 {
                        let row_off = sy * width * 3;
                        for sx in x0..x1 {
                            let o = row_off + sx * 3;
                            sr += f64::from(src[o]);
                            sg += f64::from(src[o + 1]);
                            sb += f64::from(src[o + 2]);
                            cnt += 1.0;
                        }
                    }
                    let inv = 1.0 / cnt.max(1.0);
                    let do_ = (py * pw + px) * 3;
                    base[do_] = (sr * inv) as f32;
                    base[do_ + 1] = (sg * inv) as f32;
                    base[do_ + 2] = (sb * inv) as f32;
                }
            }
        } else {
            for py in 0..ph {
                let v = (py as f32 + 0.5) / ph as f32;
                for px in 0..pw {
                    let u = (px as f32 + 0.5) / pw as f32;
                    let rgb = sample_rgb_bilinear(src, width, height, u, v);
                    let do_ = (py * pw + px) * 3;
                    base[do_] = rgb[0];
                    base[do_ + 1] = rgb[1];
                    base[do_ + 2] = rgb[2];
                }
            }
        }

        // Fixed 13-tap separable Gaussian blur (identical to WebGL2 2-pass RGBA16F FBO)
        let mut tmp = vec![0.0_f32; pw * ph * 3];
        let max_x = (pw - 1) as isize;
        for y in 0..ph {
            let row = y * pw * 3;
            for x in 0..pw {
                let mut acc = [0.0_f32; 3];
                let o0 = row + x * 3;
                for c in 0..3 {
                    acc[c] = base[o0 + c] * GAUSS_13_WEIGHTS[0];
                }
                for (k, &w_k) in GAUSS_13_WEIGHTS.iter().enumerate().skip(1) {
                    let ki = k as isize;
                    let xl = (x as isize - ki).clamp(0, max_x) as usize;
                    let xr = (x as isize + ki).clamp(0, max_x) as usize;
                    let ol = row + xl * 3;
                    let or = row + xr * 3;
                    for c in 0..3 {
                        acc[c] += (base[ol + c] + base[or + c]) * w_k;
                    }
                }
                tmp[o0] = acc[0];
                tmp[o0 + 1] = acc[1];
                tmp[o0 + 2] = acc[2];
            }
        }

        let mut blurred = vec![0.0_f32; pw * ph * 3];
        let max_y = (ph - 1) as isize;
        for y in 0..ph {
            for x in 0..pw {
                let mut acc = [0.0_f32; 3];
                let o0 = (y * pw + x) * 3;
                for c in 0..3 {
                    acc[c] = tmp[o0 + c] * GAUSS_13_WEIGHTS[0];
                }
                for (k, &w_k) in GAUSS_13_WEIGHTS.iter().enumerate().skip(1) {
                    let ki = k as isize;
                    let yu = (y as isize - ki).clamp(0, max_y) as usize;
                    let yd = (y as isize + ki).clamp(0, max_y) as usize;
                    let ou = (yu * pw + x) * 3;
                    let od = (yd * pw + x) * 3;
                    for c in 0..3 {
                        acc[c] += (tmp[ou + c] + tmp[od + c]) * w_k;
                    }
                }
                blurred[o0] = acc[0];
                blurred[o0 + 1] = acc[1];
                blurred[o0 + 2] = acc[2];
            }
        }

        Self {
            width: pw,
            height: ph,
            data: blurred,
        }
    }

    #[inline]
    pub fn sample(&self, u: f32, v: f32) -> [f32; 3] {
        sample_rgb_bilinear(&self.data, self.width, self.height, u, v)
    }
}

/// Exact PCG32 `u32` integer bit-hash returning deterministic `[0.0, 1.0)` with 24-bit IEEE-754 mantissa
/// (bit-for-bit identical to WebGL2 GLSL `uint` implementation).
#[inline]
pub fn pcg_hash_2d(ix: u32, iy: u32, seed: u32) -> f32 {
    let state = ix
        .wrapping_mul(747_796_405)
        .wrapping_add(iy.wrapping_mul(2_891_336_453))
        .wrapping_add(seed.wrapping_mul(1_664_525))
        .wrapping_add(2_891_336_453);
    let shift = (state >> 28).wrapping_add(4);
    let word = ((state >> shift) ^ state).wrapping_mul(277_803_737);
    let out = (word >> 22) ^ word;
    ((out >> 8) as f32) * (1.0 / 16_777_216.0)
}

#[inline]
fn value_noise_2d(gx: f32, gy: f32, seed: u32) -> f32 {
    let fx_fl = gx.floor();
    let fy_fl = gy.floor();
    let ix = fx_fl as i32 as u32;
    let iy = fy_fl as i32 as u32;
    let tx = gx - fx_fl;
    let ty = gy - fy_fl;
    let sx = tx * tx * (3.0 - 2.0 * tx);
    let sy = ty * ty * (3.0 - 2.0 * ty);

    let h00 = pcg_hash_2d(ix, iy, seed);
    let h10 = pcg_hash_2d(ix.wrapping_add(1), iy, seed);
    let h01 = pcg_hash_2d(ix, iy.wrapping_add(1), seed);
    let h11 = pcg_hash_2d(ix.wrapping_add(1), iy.wrapping_add(1), seed);

    let top = h00 + (h10 - h00) * sx;
    let bot = h01 + (h11 - h01) * sx;
    (top + (bot - top) * sy) - 0.5
}

/// Evaluates resolution-independent PCG32 CLT Gaussian-shaped film grain noise on a fixed
/// virtual 2048px grid anchored to cropped top-left normalized UV `(u_out, v_out)`.
#[inline]
pub fn eval_film_grain_noise(
    u_out: f32,
    v_out: f32,
    aspect: f32,
    size: f32,
    roughness: f32,
) -> f32 {
    let grid = 2048.0_f32 / (size * 0.08).max(1.0);
    let (sx, sy) = if aspect >= 1.0 {
        (grid, grid / aspect.max(1e-4))
    } else {
        (grid * aspect, grid)
    };
    let gx = u_out * sx;
    let gy = v_out * sy;
    let r = (roughness / 100.0).clamp(0.0, 1.0);
    let n1 = (value_noise_2d(gx, gy, 1) + value_noise_2d(gx + 37.1, gy + 59.3, 3))
        * std::f32::consts::SQRT_2;
    let n2 = (value_noise_2d(gx * 2.13 + 17.3, gy * 2.13 + 31.7, 2)
        + value_noise_2d(gx * 2.13 + 83.7, gy * 2.13 + 19.1, 4))
        * std::f32::consts::SQRT_2;
    n1 * (1.0 - 0.45 * r) + n2 * (0.45 * r)
}

#[inline]
fn sample_curve_ext(lut: &[f32; 256], u: f32) -> f32 {
    if u <= 0.0 {
        return lut[0];
    }
    if u <= 1.0 {
        let scaled = u * 255.0;
        let idx = (scaled.floor() as usize).min(255);
        let next = (idx + 1).min(255);
        let frac = scaled - idx as f32;
        return lut[idx] + (lut[next] - lut[idx]) * frac;
    }
    // Preserve signed endpoint slope (including descending terminal segments), clamping output >= 0.0.
    let slope = (lut[255] - lut[251]) / (4.0 / 255.0);
    (lut[255] + (u - 1.0) * slope).max(0.0)
}

/// Resolve and strictly validate the active Stage 11 Creative Look before rendering.
///
/// - Inactive (`look_id` is `None`, empty, `"none"`, or `strength <= 1e-4`) -> `Ok(None)`.
/// - `custom:*` -> REQUIRES `custom_lut` to be provided and valid (never silently skips).
/// - Built-in Look ID -> REJECTS external `custom_lut` override and returns the built-in table.
/// - Any other unknown ID -> `Err("E_INVALID: Unknown look_id ...")`.
pub fn resolve_active_look<'a>(
    recipe: &EditRecipe,
    custom_lut: Option<&'a Lut3D>,
) -> Result<Option<&'a Lut3D>> {
    let Some(raw_id) = recipe.look.look_id.as_deref() else {
        return Ok(None);
    };
    let id = raw_id.trim();
    if id.is_empty() || id.eq_ignore_ascii_case("none") || recipe.look.strength <= 1e-4 {
        return Ok(None);
    }
    if id.starts_with("custom:") {
        let lut = custom_lut.with_context(|| {
            format!("E_INVALID: Custom look '{id}' requires custom_lut_path to be provided")
        })?;
        lut.validate()?;
        return Ok(Some(lut));
    }
    if let Some(builtin) = get_builtin_look(id) {
        ensure!(
            custom_lut.is_none(),
            "E_INVALID: Built-in look '{id}' cannot be overridden by custom_lut_path"
        );
        return Ok(Some(&builtin.lut));
    }
    bail!("E_INVALID: Unknown look_id '{id}'")
}

/// Validate that every enabled semantic (`LocalTarget::Region`) local op references
/// masks that exist in `masks` (both primary `region` and optional `subtract_region`).
pub fn validate_semantic_masks(recipe: &EditRecipe, masks: Option<&MaskSet>) -> Result<()> {
    for op in &recipe.local_ops {
        if !op.enabled {
            continue;
        }
        if let LocalTarget::Region {
            region,
            subtract_region,
            ..
        } = &op.target
        {
            let mset = masks.with_context(|| {
                format!(
                    "E_INVALID: missing semantic mask '{region}' for enabled local op '{}' (no masks_dir loaded)",
                    op.id
                )
            })?;
            ensure!(
                mset.get(region).is_some(),
                "E_INVALID: missing semantic mask '{region}' for enabled local op '{}'",
                op.id
            );
            if let Some(sub) = subtract_region {
                ensure!(
                    mset.get(sub).is_some(),
                    "E_INVALID: missing semantic subtract mask '{sub}' for enabled local op '{}'",
                    op.id
                );
            }
        }
    }
    Ok(())
}

/// Pre-render validation for both semantic mask bindings and Stage 11 Creative Look resolution.
pub fn validate_render_inputs(
    recipe: &EditRecipe,
    masks: Option<&MaskSet>,
    custom_lut: Option<&Lut3D>,
) -> Result<()> {
    validate_semantic_masks(recipe, masks)?;
    let _ = resolve_active_look(recipe, custom_lut)?;
    Ok(())
}

/// Apply Stages 3..=12 in linear Rec.709 `f32` space (retaining HDR `> 1.0` headroom).
#[allow(clippy::too_many_arguments)]
pub fn run_linear_stages_3_to_12(
    buf: &mut [f32],
    width: usize,
    height: usize,
    src_w: usize,
    src_h: usize,
    recipe: &EditRecipe,
    masks: Option<&MaskSet>,
    custom_lut: Option<&Lut3D>,
) {
    if width == 0 || height == 0 {
        return;
    }

    // Stage 3: White Balance & Exposure
    let wb_gains = wb_linear_gains(&recipe.wb);
    let exp_mult = 2.0_f32.powf(recipe.tone.exposure as f32);
    let total_gain = [
        wb_gains[0] * exp_mult,
        wb_gains[1] * exp_mult,
        wb_gains[2] * exp_mult,
    ];
    if (total_gain[0] - 1.0).abs() > 1e-5
        || (total_gain[1] - 1.0).abs() > 1e-5
        || (total_gain[2] - 1.0).abs() > 1e-5
    {
        par_rows_mut(buf, width * 3, |_, row| {
            for px in row.as_chunks_mut::<3>().0 {
                px[0] *= total_gain[0];
                px[1] *= total_gain[1];
                px[2] *= total_gain[2];
            }
        });
    }

    // Stage 4: Global Tone (preserves HDR > 1.0)
    let hl = (recipe.tone.highlights / 100.0) as f32;
    let sh = (recipe.tone.shadows / 100.0) as f32;
    let wh = (recipe.tone.whites / 100.0) as f32;
    let bl = (recipe.tone.blacks / 100.0) as f32;
    let con = (recipe.tone.contrast / 100.0) as f32;
    if hl.abs() > 1e-4 || sh.abs() > 1e-4 || wh.abs() > 1e-4 || bl.abs() > 1e-4 || con.abs() > 1e-4
    {
        let con_k = 1.0 + con * 0.55;
        let has_con = con.abs() > 1e-4;
        par_rows_mut(buf, width * 3, |_, row| {
            for px in row.as_chunks_mut::<3>().0 {
                let mut r = px[0].max(0.0);
                let mut g = px[1].max(0.0);
                let mut b = px[2].max(0.0);
                let y = luma_709(r, g, b).max(0.0);
                let p = y.clamp(0.0, 2.0).powf(0.45);
                let hl_w = smoothstep(0.45, 0.92, p);
                let sh_w = 1.0 - smoothstep(0.08, 0.55, p);
                let wh_w = smoothstep(0.72, 1.0, p);
                let bl_w = 1.0 - smoothstep(0.0, 0.28, p);
                let ev_adj =
                    hl * 0.85 * hl_w + sh * 0.95 * sh_w + wh * 0.55 * wh_w + bl * 0.45 * bl_w;
                if ev_adj.abs() > 1e-5 {
                    let mult = 2.0_f32.powf(ev_adj);
                    r *= mult;
                    g *= mult;
                    b *= mult;
                }
                if has_con {
                    r = 0.18 * (r / 0.18).max(0.0).powf(con_k);
                    g = 0.18 * (g / 0.18).max(0.0).powf(con_k);
                    b = 0.18 * (b / 0.18).max(0.0).powf(con_k);
                }
                px[0] = r;
                px[1] = g;
                px[2] = b;
            }
        });
    }

    // Stage 5: Presence (Fixed 256px Pyramid Dehaze + Clarity)
    let dehaze = (recipe.presence.dehaze / 100.0) as f32;
    let clarity = (recipe.presence.clarity / 100.0) as f32;
    if dehaze.abs() > 1e-4 || clarity.abs() > 1e-4 {
        let pyramid = LowFreqPyramid::build(buf, width, height);
        let inv_w = 1.0 / width as f32;
        let inv_h = 1.0 / height as f32;
        let has_dehaze = dehaze.abs() > 1e-4;
        let has_clarity = clarity.abs() > 1e-4;
        let chroma_nudge = (1.0 + dehaze * 0.14).max(0.0);

        par_rows_mut(buf, width * 3, |y, row| {
            let v = (y as f32 + 0.5) * inv_h;
            for x in 0..width {
                let u = (x as f32 + 0.5) * inv_w;
                let o = x * 3;
                let mut r = row[o].max(0.0);
                let mut g = row[o + 1].max(0.0);
                let mut b = row[o + 2].max(0.0);
                let mut low = pyramid.sample(u, v);

                if has_dehaze {
                    let m_low = low[0].min(low[1]).min(low[2]).max(0.0);
                    let veil = (m_low * 0.85).clamp(0.0, 0.65);
                    let t = (1.0 - dehaze * veil * 0.72).max(0.35);
                    let shift = veil * dehaze * 0.42;
                    r = ((r - shift) / t).max(0.0);
                    g = ((g - shift) / t).max(0.0);
                    b = ((b - shift) / t).max(0.0);
                    low = [
                        ((low[0] - shift) / t).max(0.0),
                        ((low[1] - shift) / t).max(0.0),
                        ((low[2] - shift) / t).max(0.0),
                    ];
                    let [ol, oa, ob] = linear_rgb_to_oklab(r, g, b);
                    let [nr, ng, nb] =
                        oklab_to_linear_rgb_safe(ol, oa * chroma_nudge, ob * chroma_nudge);
                    r = nr;
                    g = ng;
                    b = nb;
                }

                if has_clarity {
                    let yc = luma_709(r, g, b).max(0.0);
                    let ylow = luma_709(low[0], low[1], low[2]).max(0.0);
                    let lp = yc.powf(0.45).clamp(0.0, 1.0);
                    let mid_w = 4.0 * lp * (1.0 - lp);
                    let detail_l = yc - ylow;
                    let rel = (detail_l / yc.max(0.04)).clamp(-0.8, 0.8);
                    let scale = (1.0 + clarity * 0.55 * mid_w * rel).max(0.0);
                    r *= scale;
                    g *= scale;
                    b *= scale;
                }

                row[o] = r;
                row[o + 1] = g;
                row[o + 2] = b;
            }
        });
    }

    // Stage 6: Tone Curve (sRGB extended domain + HDR linear tail extrapolation)
    if !recipe.curve.is_identity() {
        let rgb_lut = build_curve_lut(&recipe.curve.rgb);
        let red_lut = build_curve_lut(&recipe.curve.red);
        let green_lut = build_curve_lut(&recipe.curve.green);
        let blue_lut = build_curve_lut(&recipe.curve.blue);
        par_rows_mut(buf, width * 3, |_, row| {
            for px in row.as_chunks_mut::<3>().0 {
                let ur = sample_curve_ext(
                    &red_lut,
                    sample_curve_ext(&rgb_lut, linear_to_srgb_ext(px[0])),
                );
                let ug = sample_curve_ext(
                    &green_lut,
                    sample_curve_ext(&rgb_lut, linear_to_srgb_ext(px[1])),
                );
                let ub = sample_curve_ext(
                    &blue_lut,
                    sample_curve_ext(&rgb_lut, linear_to_srgb_ext(px[2])),
                );
                px[0] = srgb_to_linear_ext(ur);
                px[1] = srgb_to_linear_ext(ug);
                px[2] = srgb_to_linear_ext(ub);
            }
        });
    }

    // Stage 7: 3-Way Color Grading
    if recipe.color_grading.is_render_active() {
        apply_color_grading(buf, width, &recipe.color_grading);
    }

    // Stage 8: 8-Band OKLab HSL
    if !recipe.hsl.is_identity() {
        apply_hsl_mixer(buf, width, &recipe.hsl);
    }

    // Stage 9: Global Color (OKLab skin-protected Vibrance + Saturation)
    let vibrance = (recipe.color.vibrance / 100.0) as f32;
    let saturation = (recipe.color.saturation / 100.0) as f32;
    if vibrance.abs() > 1e-4 || saturation.abs() > 1e-4 {
        par_rows_mut(buf, width * 3, |_, row| {
            for px in row.as_chunks_mut::<3>().0 {
                let [l, a, b] = linear_rgb_to_oklab(px[0], px[1], px[2]);
                let chroma = a.hypot(b);
                let hue = b.atan2(a);
                let hue_diff = (hue - 0.88).abs();
                let skin_w = (1.0 - smoothstep(0.0, 0.48, hue_diff))
                    * smoothstep(0.02, 0.06, chroma)
                    * (1.0 - smoothstep(0.14, 0.24, chroma));
                let vib_term = if vibrance >= 0.0 {
                    vibrance * (1.0 - smoothstep(0.04, 0.22, chroma)) * (1.0 - 0.55 * skin_w)
                } else {
                    vibrance * (1.0 - 0.35 * skin_w)
                };
                let sat_scale = ((1.0 + saturation) * (1.0 + vib_term * 0.72)).clamp(0.0, 2.8);
                let [nr, ng, nb] = oklab_to_linear_rgb_safe(l, a * sat_scale, b * sat_scale);
                px[0] = nr;
                px[1] = ng;
                px[2] = nb;
            }
        });
    }

    // Stage 10: Local Adjustments (BEFORE 3D LUT! Reuses single 256px low-freq buffer if local clarity is used)
    if recipe.has_active_local_ops() {
        apply_local_ops(
            buf,
            width,
            height,
            src_w,
            src_h,
            &recipe.geometry,
            &recipe.local_ops,
            masks,
        );
    }

    // Stage 11: 3D LUT Creative Look (sRGB domain 6-simplex tetrahedral preserving HDR peak ratio)
    if recipe.look.is_render_active() {
        let resolved_lut: Option<&Lut3D> = recipe.look.look_id.as_deref().and_then(|raw_id| {
            let id = raw_id.trim();
            if id.is_empty() || id.eq_ignore_ascii_case("none") {
                None
            } else if id.starts_with("custom:") {
                custom_lut
            } else {
                get_builtin_look(id).map(|b| &b.lut)
            }
        });
        if let Some(lut) = resolved_lut {
            let strength = (recipe.look.strength / 100.0).clamp(0.0, 1.0) as f32;
            par_rows_mut(buf, width * 3, |_, row| {
                for px in row.as_chunks_mut::<3>().0 {
                    let r = px[0].max(0.0);
                    let g = px[1].max(0.0);
                    let b = px[2].max(0.0);
                    let peak = r.max(g).max(b).max(1.0);
                    let sr = linear_to_srgb(r / peak);
                    let sg = linear_to_srgb(g / peak);
                    let sb = linear_to_srgb(b / peak);
                    let lut_srgb = lut.sample_tetrahedral(sr, sg, sb);
                    let lr = srgb_to_linear(lut_srgb[0]) * peak;
                    let lg = srgb_to_linear(lut_srgb[1]) * peak;
                    let lb = srgb_to_linear(lut_srgb[2]) * peak;
                    px[0] = r + (lr - r) * strength;
                    px[1] = g + (lg - g) * strength;
                    px[2] = b + (lb - b) * strength;
                }
            });
        }
    }

    // Stage 12: Detail (lightweight denoise + edge-masked USM) & Organic Film Grain (PCG32)
    let chroma_nr = (recipe.detail.denoise_chroma / 100.0) as f32;
    let luma_nr = (recipe.detail.denoise_luma / 100.0) as f32;
    if (chroma_nr > 1e-4 || luma_nr > 1e-4) && width >= 3 && height >= 3 {
        apply_fast_denoise(buf, width, height, luma_nr, chroma_nr);
    }
    let sharpness = (recipe.detail.sharpness / 100.0) as f32;
    if sharpness > 1e-4 && width >= 3 && height >= 3 {
        let mask_thresh = (recipe.detail.sharpness_mask / 100.0) as f32 * 0.08;
        apply_unsharp_mask(buf, width, height, sharpness, mask_thresh);
    }
    if recipe.grain.is_render_active() {
        apply_film_grain(buf, width, height, &recipe.grain);
    }
}

fn apply_color_grading(buf: &mut [f32], width: usize, cg: &ColorGradingEdit) {
    let wheel_vec = |w: &ColorWheel| -> ([f32; 3], f32) {
        let sat = (w.sat / 100.0) as f32;
        let tint = if sat > 1e-4 {
            let u = ok_hue_unit_rgb(w.hue as f32);
            let scale = sat * 0.22;
            [u[0] * scale, u[1] * scale, u[2] * scale]
        } else {
            [0.0, 0.0, 0.0]
        };
        let luma_ev = (w.luma / 100.0) as f32 * 0.35;
        (tint, luma_ev)
    };
    let (sh_t, sh_l) = wheel_vec(&cg.shadows);
    let (mid_t, mid_l) = wheel_vec(&cg.midtones);
    let (hi_t, hi_l) = wheel_vec(&cg.highlights);
    let bal = (cg.balance / 100.0) as f32 * 0.25;
    let bw = 0.18 + (cg.blending / 100.0) as f32 * 0.32;
    let sh_e0 = 0.15 + bal - bw * 0.5;
    let sh_e1 = 0.50 + bal + bw * 0.5;
    let hi_e0 = 0.50 + bal - bw * 0.5;
    let hi_e1 = 0.85 + bal + bw * 0.5;

    par_rows_mut(buf, width * 3, |_, row| {
        for px in row.as_chunks_mut::<3>().0 {
            let r = px[0].max(0.0);
            let g = px[1].max(0.0);
            let b = px[2].max(0.0);
            let y = luma_709(r, g, b).max(0.0);
            let p = y.powf(0.45).clamp(0.0, 1.0);
            let w_sh = 1.0 - smoothstep(sh_e0, sh_e1, p);
            let w_hi = smoothstep(hi_e0, hi_e1, p);
            let w_mid = (1.0 - w_sh - w_hi).clamp(0.0, 1.0);

            let amp = (y * 0.70 + 0.06).min(1.5);
            let tr = (w_sh * sh_t[0] + w_mid * mid_t[0] + w_hi * hi_t[0]) * amp;
            let tg = (w_sh * sh_t[1] + w_mid * mid_t[1] + w_hi * hi_t[1]) * amp;
            let tb = (w_sh * sh_t[2] + w_mid * mid_t[2] + w_hi * hi_t[2]) * amp;
            let l_gain = 2.0_f32.powf(w_sh * sh_l + w_mid * mid_l + w_hi * hi_l);

            px[0] = ((r + tr) * l_gain).max(0.0);
            px[1] = ((g + tg) * l_gain).max(0.0);
            px[2] = ((b + tb) * l_gain).max(0.0);
        }
    });
}

fn apply_hsl_mixer(buf: &mut [f32], width: usize, hsl: &HslEdit) {
    const CENTERS: [f32; 8] = [0.0, 30.0, 60.0, 120.0, 180.0, 240.0, 280.0, 320.0];
    let chs = hsl.channels();
    let mut h_vals = [0.0_f32; 8];
    let mut s_vals = [0.0_f32; 8];
    let mut l_vals = [0.0_f32; 8];
    for i in 0..8 {
        h_vals[i] = (chs[i].h / 100.0) as f32;
        s_vals[i] = (chs[i].s / 100.0) as f32;
        l_vals[i] = (chs[i].l / 100.0) as f32;
    }

    par_rows_mut(buf, width * 3, |_, row| {
        for px in row.as_chunks_mut::<3>().0 {
            let (hue_deg, sat, cmax) = linear_rgb_to_perceptual_hs(px[0], px[1], px[2]);
            let chroma_gate = smoothstep(0.02, 0.10, sat) * smoothstep(0.005, 0.03, cmax);
            if chroma_gate < 1e-4 {
                continue;
            }
            let (i0, i1, t) = if hue_deg >= 320.0 {
                (7_usize, 0_usize, (hue_deg - 320.0) / 40.0)
            } else {
                let mut seg = 0_usize;
                while seg < 7 && hue_deg >= CENTERS[seg + 1] {
                    seg += 1;
                }
                let span = (CENTERS[seg + 1] - CENTERS[seg]).max(1.0);
                (seg, seg + 1, (hue_deg - CENTERS[seg]) / span)
            };
            let s = smoothstep(0.0, 1.0, t);
            let dh = h_vals[i0] * (1.0 - s) + h_vals[i1] * s;
            let ds = s_vals[i0] * (1.0 - s) + s_vals[i1] * s;
            let dl = l_vals[i0] * (1.0 - s) + l_vals[i1] * s;
            if dh.abs() < 1e-4 && ds.abs() < 1e-4 && dl.abs() < 1e-4 {
                continue;
            }

            let [mut l_ok, mut a_ok, mut b_ok] = linear_rgb_to_oklab(px[0], px[1], px[2]);
            if dl.abs() >= 1e-4 {
                l_ok = (l_ok * 2.0_f32.powf(dl * 0.28 * chroma_gate)).max(0.0);
            }
            if dh.abs() >= 1e-4 {
                let theta = dh * std::f32::consts::FRAC_PI_6 * chroma_gate;
                let (st, ct) = theta.sin_cos();
                let na = a_ok * ct - b_ok * st;
                let nb = a_ok * st + b_ok * ct;
                a_ok = na;
                b_ok = nb;
            }
            if ds.abs() >= 1e-4 {
                let sat_scale = (1.0 + ds * chroma_gate).clamp(0.0, 2.0);
                a_ok *= sat_scale;
                b_ok *= sat_scale;
            }
            let [nr, ng, nb] = oklab_to_linear_rgb_safe(l_ok, a_ok, b_ok);
            px[0] = nr;
            px[1] = ng;
            px[2] = nb;
        }
    });
}

const MAX_STAGE10_LINEAR: f32 = 1.0e6;

#[inline]
fn sanitize_stage10_linear(v: f32) -> f32 {
    if v.is_nan() {
        0.0
    } else {
        v.clamp(0.0, MAX_STAGE10_LINEAR)
    }
}

#[allow(clippy::too_many_arguments)]
#[inline]
pub fn eval_local_op_alpha(
    op: &LocalOp,
    u_out: f32,
    v_out: f32,
    out_aspect: f32,
    src_w: usize,
    src_h: usize,
    geom: &GeometryEdit,
    masks: Option<&MaskSet>,
    r: f32,
    g: f32,
    b: f32,
) -> f32 {
    // Separate Stage 2 geometry bounds from `op.invert` so out-of-bounds rotated pixels
    // ALWAYS yield alpha = 0.0 even when `op.invert == true`.
    let (su, sv) = inv_geometry_uv(u_out, v_out, src_w, src_h, geom);
    let geom_in_bounds = (0.0..=1.0).contains(&su) && (0.0..=1.0).contains(&sv);
    if !geom_in_bounds {
        return 0.0;
    }

    let raw = match &op.target {
        LocalTarget::Region {
            region,
            subtract_region,
            feather,
        } => {
            let Some(mset) = masks else {
                return 0.0;
            };
            let f = *feather as f32;
            let a1 = mset
                .get(region)
                .map(|p| p.sample_feathered(su, sv, f))
                .unwrap_or(0.0);
            if let Some(sub) = subtract_region {
                let a2 = mset
                    .get(sub)
                    .map(|p| p.sample_feathered(su, sv, f))
                    .unwrap_or(0.0);
                (a1 - a2).clamp(0.0, 1.0)
            } else {
                a1
            }
        }
        LocalTarget::Linear { x0, y0, x1, y1 } => {
            let p0x = (*x0 as f32) * out_aspect;
            let p0y = *y0 as f32;
            let p1x = (*x1 as f32) * out_aspect;
            let p1y = *y1 as f32;
            let vx = p1x - p0x;
            let vy = p1y - p0y;
            let len2 = (vx * vx + vy * vy).max(1e-6);
            let px = u_out * out_aspect - p0x;
            let py = v_out - p0y;
            let t = (px * vx + py * vy) / len2;
            1.0 - smoothstep(0.0, 1.0, t)
        }
        LocalTarget::Radial {
            cx,
            cy,
            rx,
            ry,
            rotation,
            feather,
        } => {
            let dx = (u_out - *cx as f32) * out_aspect;
            let dy = v_out - *cy as f32;
            let rad = (-(*rotation as f32)).to_radians();
            let (sr, cr) = rad.sin_cos();
            let ux = dx * cr - dy * sr;
            let uy = dx * sr + dy * cr;
            // Clamp rx/ry in normalized UV units BEFORE aspect scaling so narrow aspect
            // ratios keep identical minimum radii to WebGL2.
            let rx_m = (*rx as f32).max(0.01) * out_aspect.max(1e-4);
            let ry_m = (*ry as f32).max(0.01);
            let d = (ux / rx_m).hypot(uy / ry_m);
            // Match WebGL2 PASS4_LOCAL_LUT_FS: clamp inner <= 0.99 so feather == 0 still has
            // an ultra-narrow smooth anti-aliased edge over [0.99, 1.0].
            let inner = (1.0 - (*feather as f32) / 100.0).clamp(0.0, 0.99);
            1.0 - smoothstep(inner, 1.0, d)
        }
        LocalTarget::LumaRange { min, max, feather } => {
            let p = luma_709(r, g, b).clamp(0.0, 1.0).powf(0.45);
            let mn = *min as f32;
            let mx = *max as f32;
            let ft = *feather as f32;
            let lo = if mn <= 0.001 {
                1.0
            } else {
                smoothstep((mn - ft).max(0.0), mn + 1e-4, p)
            };
            let hi = if mx >= 0.999 {
                1.0
            } else {
                1.0 - smoothstep(mx - 1e-4, (mx + ft).min(1.0), p)
            };
            lo * hi
        }
        LocalTarget::ColorRange {
            hue,
            hue_width,
            min_sat,
            feather,
        } => {
            let (h, s, _) = linear_rgb_to_perceptual_hs(r, g, b);
            let target = *hue as f32;
            let diff = (h - target).abs();
            let d_hue = diff.min(360.0 - diff);
            let hw = *hue_width as f32;
            let ft = *feather as f32;
            let inner_w = hw * (1.0 - ft);
            let outer_w = hw * (1.0 + ft * 0.5) + 1.0;
            let w_hue = 1.0 - smoothstep(inner_w, outer_w, d_hue);
            let ms = *min_sat as f32;
            let w_sat = smoothstep((ms - 0.06).max(0.0), ms + 0.04, s);
            w_hue * w_sat
        }
    };
    let inverted = if op.invert { 1.0 - raw } else { raw };
    (inverted * (op.opacity as f32 / 100.0)).clamp(0.0, 1.0)
}

#[allow(clippy::too_many_arguments)]
fn apply_local_ops(
    buf: &mut [f32],
    width: usize,
    height: usize,
    src_w: usize,
    src_h: usize,
    geom: &GeometryEdit,
    ops: &[LocalOp],
    masks: Option<&MaskSet>,
) {
    let active: Vec<&LocalOp> = ops.iter().filter(|op| op.is_render_active()).collect();
    if active.is_empty() {
        return;
    }

    // Reuse a SINGLE 256px low-frequency buffer across all layers (zero pass explosion)
    let needs_clarity = active.iter().any(|op| op.adjust.clarity.abs() > 1e-4);
    let low_pyr = needs_clarity.then(|| LowFreqPyramid::build(buf, width, height));

    let wb_list: Vec<[f32; 3]> = active
        .iter()
        .map(|op| {
            local_wb_gains(
                (op.adjust.temp / 100.0) as f32,
                (op.adjust.tint / 100.0) as f32,
            )
        })
        .collect();

    let out_aspect = (width as f32) / (height as f32).max(1.0);
    let inv_w = 1.0 / width as f32;
    let inv_h = 1.0 / height as f32;

    par_rows_mut(buf, width * 3, |y, row| {
        let v_out = (y as f32 + 0.5) * inv_h;
        for x in 0..width {
            let u_out = (x as f32 + 0.5) * inv_w;
            let o = x * 3;
            let mut r = sanitize_stage10_linear(row[o]);
            let mut g = sanitize_stage10_linear(row[o + 1]);
            let mut b = sanitize_stage10_linear(row[o + 2]);
            let base_low = low_pyr.as_ref().map(|p| p.sample(u_out, v_out));

            for (idx, op) in active.iter().enumerate() {
                let alpha = eval_local_op_alpha(
                    op, u_out, v_out, out_aspect, src_w, src_h, geom, masks, r, g, b,
                );
                if alpha < 1e-4 {
                    continue;
                }
                let adj = &op.adjust;
                let wb = wb_list[idx];
                let exp_gain = 2.0_f32.powf(adj.exposure as f32);
                let mut ar = sanitize_stage10_linear(r * wb[0] * exp_gain);
                let mut ag = sanitize_stage10_linear(g * wb[1] * exp_gain);
                let mut ab = sanitize_stage10_linear(b * wb[2] * exp_gain);

                let hl = (adj.highlights / 100.0) as f32;
                let sh = (adj.shadows / 100.0) as f32;
                if hl.abs() > 1e-4 || sh.abs() > 1e-4 {
                    let y_cur = luma_709(ar, ag, ab).max(0.0);
                    let p = y_cur.clamp(0.0, 2.0).powf(0.45);
                    let hl_w = smoothstep(0.45, 0.92, p);
                    let sh_w = 1.0 - smoothstep(0.08, 0.55, p);
                    let gain = 2.0_f32.powf(hl * 0.85 * hl_w + sh * 0.95 * sh_w);
                    ar = sanitize_stage10_linear(ar * gain);
                    ag = sanitize_stage10_linear(ag * gain);
                    ab = sanitize_stage10_linear(ab * gain);
                }

                let con = (adj.contrast / 100.0) as f32;
                if con.abs() > 1e-4 {
                    let k = 1.0 + con * 0.55;
                    ar = sanitize_stage10_linear(0.18 * (ar / 0.18).max(0.0).powf(k));
                    ag = sanitize_stage10_linear(0.18 * (ag / 0.18).max(0.0).powf(k));
                    ab = sanitize_stage10_linear(0.18 * (ab / 0.18).max(0.0).powf(k));
                }

                let cl = (adj.clarity / 100.0) as f32;
                if cl.abs() > 1e-4 {
                    if let Some(low) = base_low {
                        let yc = luma_709(ar, ag, ab).max(0.0);
                        let ylow = luma_709(low[0], low[1], low[2]).max(0.0) * exp_gain;
                        let lp = yc.powf(0.45).clamp(0.0, 1.0);
                        let mid_w = 4.0 * lp * (1.0 - lp);
                        let detail_l = yc - ylow;
                        let rel = (detail_l / yc.max(0.04)).clamp(-0.8, 0.8);
                        let scale = (1.0 + cl * 0.55 * mid_w * rel).max(0.0);
                        ar = sanitize_stage10_linear(ar * scale);
                        ag = sanitize_stage10_linear(ag * scale);
                        ab = sanitize_stage10_linear(ab * scale);
                    }
                }

                let sat = (adj.saturation / 100.0) as f32;
                if sat.abs() > 1e-4 {
                    let [ol, oa, ob] = linear_rgb_to_oklab(ar, ag, ab);
                    let scale = (1.0 + sat).clamp(0.0, 2.5);
                    let [nr, ng, nb] = oklab_to_linear_rgb_safe(ol, oa * scale, ob * scale);
                    ar = sanitize_stage10_linear(nr);
                    ag = sanitize_stage10_linear(ng);
                    ab = sanitize_stage10_linear(nb);
                }

                r = sanitize_stage10_linear(r + (ar - r) * alpha);
                g = sanitize_stage10_linear(g + (ag - g) * alpha);
                b = sanitize_stage10_linear(b + (ab - b) * alpha);
            }

            row[o] = sanitize_stage10_linear(r);
            row[o + 1] = sanitize_stage10_linear(g);
            row[o + 2] = sanitize_stage10_linear(b);
        }
    });
}

// ============================================================================
// Stage 12a Perceptual Edge-Preserving Denoise Exact Parity Constants (CPU <-> WebGL2)
// ============================================================================
//
// 1. Chroma Denoise (applied first when `chroma_strength > 1e-4`):
//    - Opponent channels: `Y = luma709(r,g,b)`, `Cr = r - Y`, `Cb = b - Y`
//    - Perceptual luma guide: `P = sqrt(max(Y, 0.0))` (variance-stabilized across shadows/highlights)
//    - Fixed 7-tap separable bilateral (`dx, dy in -3..=3`, clamp-to-edge)
//    - Spatial weights: `CHROMA_SPATIAL_W[|d|] = [1.0, 0.85, 0.60, 0.35]`
//    - Range sigma: `sigma_p = DENOISE_CHROMA_SIGMA_BASE + DENOISE_CHROMA_SIGMA_SCALE * strength`
//    - Bilateral weight: `CHROMA_SPATIAL_W[|d|] * exp(-((P_nbr - P_c)^2) / (2 * sigma_p^2))`
//    - Blend: `mix(c_orig, c_filtered, strength)` then reconstruct RGB clamped `>= 0.0`
//
// 2. Luma Denoise (applied second when `luma_strength > 1e-4`):
//    - 3-pass à-trous 3x3 bilateral on perceptual luma `P = sqrt(max(luma709(r,g,b), 0.0))`
//      with dilation `steps = [1, 2, 4]` (clamp-to-edge)
//    - Spatial weights: separable 1D `[0.25, 0.5, 0.25]` (`wx * wy` -> `[1,2,1; 2,4,2; 1,2,1] / 16`)
//    - Range sigma: `sigma_p = DENOISE_LUMA_SIGMA_BASE + DENOISE_LUMA_SIGMA_SCALE * strength`
//    - Bilateral weight: `wx * wy * exp(-((P_nbr - P_c)^2) / (2 * sigma_p^2))`
//    - Reconstruct linear `y_denoised = P_filtered^2`, then ratio blend (for `orig_y >= 1e-6`):
//      `ratio = clamp(mix(orig_y, y_denoised, strength) / orig_y, 0.25, 4.0)`

/// Fixed half-width of separable chroma bilateral filter (`3` -> exact 7-tap `-3..=3`).
pub const DENOISE_CHROMA_RADIUS: isize = 3;
pub const CHROMA_SPATIAL_W: [f32; 4] = [1.0, 0.85, 0.60, 0.35];
pub const DENOISE_CHROMA_SIGMA_BASE: f32 = 0.045;
pub const DENOISE_CHROMA_SIGMA_SCALE: f32 = 0.140;

/// 3-pass à-trous dilation steps for perceptual luma bilateral denoise.
pub const DENOISE_LUMA_STEPS: [isize; 3] = [1, 2, 4];
pub const DENOISE_LUMA_SPATIAL_CENTER: f32 = 0.5;
pub const DENOISE_LUMA_SPATIAL_EDGE: f32 = 0.25;
pub const DENOISE_LUMA_SIGMA_BASE: f32 = 0.024;
pub const DENOISE_LUMA_SIGMA_SCALE: f32 = 0.092;
pub const DENOISE_LUMA_RATIO_MIN: f32 = 0.25;
pub const DENOISE_LUMA_RATIO_MAX: f32 = 4.0;

/// Stage 12a deterministic perceptual edge-preserving denoise: 7-tap separable bilateral
/// chroma denoise followed by 3-pass à-trous (`step = 1, 2, 4`) perceptual luma denoise.
pub fn apply_fast_denoise(
    buf: &mut [f32],
    w: usize,
    h: usize,
    luma_strength: f32,
    chroma_strength: f32,
) {
    if w < 3 || h < 3 {
        return;
    }
    if chroma_strength > 1e-4 {
        apply_chroma_denoise(buf, w, h, chroma_strength.clamp(0.0, 1.0));
    }
    if luma_strength > 1e-4 {
        apply_luma_denoise(buf, w, h, luma_strength.clamp(0.0, 1.0));
    }
}

fn apply_chroma_denoise(buf: &mut [f32], w: usize, h: usize, strength: f32) {
    let n = w * h;
    let mut y_ch = vec![0.0_f32; n];
    let mut p_ch = vec![0.0_f32; n];
    let mut cr_ch = vec![0.0_f32; n];
    let mut cb_ch = vec![0.0_f32; n];
    for i in 0..n {
        let o = i * 3;
        let y = luma_709(buf[o], buf[o + 1], buf[o + 2]).max(0.0);
        y_ch[i] = y;
        p_ch[i] = y.sqrt();
        cr_ch[i] = buf[o] - y;
        cb_ch[i] = buf[o + 2] - y;
    }

    let radius: isize = DENOISE_CHROMA_RADIUS;
    let sigma_p = DENOISE_CHROMA_SIGMA_BASE + DENOISE_CHROMA_SIGMA_SCALE * strength;
    let inv_2sigma2 = 1.0 / (2.0 * sigma_p * sigma_p);

    let mut chroma_tmp = vec![[0.0_f32; 2]; n];

    par_rows_mut(&mut chroma_tmp, w, |y, row_out| {
        let row = y * w;
        for (x, slot) in row_out.iter_mut().enumerate().take(w) {
            let pc = p_ch[row + x];
            let mut wsum = 0.0_f32;
            let mut cr_acc = 0.0_f32;
            let mut cb_acc = 0.0_f32;
            for dx in -radius..=radius {
                let sx = (x as isize + dx).clamp(0, w as isize - 1) as usize;
                let dp = p_ch[row + sx] - pc;
                let weight = CHROMA_SPATIAL_W[dx.unsigned_abs()] * (-dp * dp * inv_2sigma2).exp();
                wsum += weight;
                cr_acc += cr_ch[row + sx] * weight;
                cb_acc += cb_ch[row + sx] * weight;
            }
            let inv = 1.0 / wsum.max(1e-6);
            *slot = [cr_acc * inv, cb_acc * inv];
        }
    });

    par_rows_mut(buf, w * 3, |y, out_row| {
        for x in 0..w {
            let yc = y_ch[y * w + x];
            let pc = p_ch[y * w + x];
            let mut wsum = 0.0_f32;
            let mut cr_acc = 0.0_f32;
            let mut cb_acc = 0.0_f32;
            for dy_i in -radius..=radius {
                let sy = (y as isize + dy_i).clamp(0, h as isize - 1) as usize;
                let dp = p_ch[sy * w + x] - pc;
                let weight = CHROMA_SPATIAL_W[dy_i.unsigned_abs()] * (-dp * dp * inv_2sigma2).exp();
                wsum += weight;
                let tmp = chroma_tmp[sy * w + x];
                cr_acc += tmp[0] * weight;
                cb_acc += tmp[1] * weight;
            }
            let inv = 1.0 / wsum.max(1e-6);
            let cr_f = cr_ch[y * w + x] * (1.0 - strength) + (cr_acc * inv) * strength;
            let cb_f = cb_ch[y * w + x] * (1.0 - strength) + (cb_acc * inv) * strength;
            let r = (yc + cr_f).max(0.0);
            let b = (yc + cb_f).max(0.0);
            let g = ((yc - 0.2126 * r - 0.0722 * b) / 0.7152).max(0.0);
            let o = x * 3;
            out_row[o] = r;
            out_row[o + 1] = g;
            out_row[o + 2] = b;
        }
    });
}

fn apply_luma_denoise(buf: &mut [f32], w: usize, h: usize, strength: f32) {
    let n = w * h;
    let mut y0 = vec![0.0_f32; n];
    let mut p_cur = vec![0.0_f32; n];
    for i in 0..n {
        let o = i * 3;
        let y = luma_709(buf[o], buf[o + 1], buf[o + 2]).max(0.0);
        y0[i] = y;
        p_cur[i] = y.sqrt();
    }

    let sigma = DENOISE_LUMA_SIGMA_BASE + DENOISE_LUMA_SIGMA_SCALE * strength;
    let inv_2sigma2 = 1.0 / (2.0 * sigma * sigma).max(1e-7);

    let mut p_next = vec![0.0_f32; n];
    for step in DENOISE_LUMA_STEPS {
        par_rows_mut(&mut p_next, w, |y, out_row| {
            for (x, slot) in out_row.iter_mut().enumerate().take(w) {
                let pc = p_cur[y * w + x];
                let mut wsum = 0.0_f32;
                let mut acc = 0.0_f32;
                for oy in [-step, 0, step] {
                    let sy = (y as isize + oy).clamp(0, h as isize - 1) as usize;
                    let wy = if oy == 0 {
                        DENOISE_LUMA_SPATIAL_CENTER
                    } else {
                        DENOISE_LUMA_SPATIAL_EDGE
                    };
                    for ox in [-step, 0, step] {
                        let sx = (x as isize + ox).clamp(0, w as isize - 1) as usize;
                        let wx = if ox == 0 {
                            DENOISE_LUMA_SPATIAL_CENTER
                        } else {
                            DENOISE_LUMA_SPATIAL_EDGE
                        };
                        let v = p_cur[sy * w + sx];
                        let diff = v - pc;
                        let weight = wx * wy * (-diff * diff * inv_2sigma2).exp();
                        wsum += weight;
                        acc += v * weight;
                    }
                }
                *slot = acc / wsum.max(1e-6);
            }
        });
        std::mem::swap(&mut p_cur, &mut p_next);
    }

    par_rows_mut(buf, w * 3, |y, row| {
        for x in 0..w {
            let idx = y * w + x;
            let orig_y = y0[idx];
            if orig_y < 1e-6 {
                continue;
            }
            let y_denoised = p_cur[idx] * p_cur[idx];
            let target_y = orig_y * (1.0 - strength) + y_denoised * strength;
            let ratio = (target_y / orig_y).clamp(DENOISE_LUMA_RATIO_MIN, DENOISE_LUMA_RATIO_MAX);
            let o = x * 3;
            row[o] *= ratio;
            row[o + 1] *= ratio;
            row[o + 2] *= ratio;
        }
    });
}

fn apply_unsharp_mask(buf: &mut [f32], w: usize, h: usize, strength: f32, mask_thresh: f32) {
    let n = w * h;
    let mut y_plane = vec![0.0_f32; n];
    for (i, slot) in y_plane.iter_mut().enumerate().take(n) {
        let o = i * 3;
        *slot = luma_709(buf[o], buf[o + 1], buf[o + 2]);
    }
    let amount = strength * 0.9;
    par_rows_mut(buf, w * 3, |y, row| {
        let ym1 = y.saturating_sub(1);
        let yp1 = (y + 1).min(h - 1);
        for x in 0..w {
            let xm1 = x.saturating_sub(1);
            let xp1 = (x + 1).min(w - 1);
            let yc = y_plane[y * w + x];
            let blur = (y_plane[ym1 * w + xm1]
                + 2.0 * y_plane[ym1 * w + x]
                + y_plane[ym1 * w + xp1]
                + 2.0 * y_plane[y * w + xm1]
                + 4.0 * yc
                + 2.0 * y_plane[y * w + xp1]
                + y_plane[yp1 * w + xm1]
                + 2.0 * y_plane[yp1 * w + x]
                + y_plane[yp1 * w + xp1])
                * (1.0 / 16.0);
            let hp = yc - blur;
            let edge_w = if mask_thresh > 1e-6 {
                smoothstep(mask_thresh * 0.5, mask_thresh * 2.0, hp.abs())
            } else {
                1.0
            };
            let delta = hp * amount * edge_w;
            let o = x * 3;
            row[o] = (row[o] + delta).max(0.0);
            row[o + 1] = (row[o + 1] + delta).max(0.0);
            row[o + 2] = (row[o + 2] + delta).max(0.0);
        }
    });
}

fn apply_film_grain(buf: &mut [f32], w: usize, h: usize, grain: &GrainEdit) {
    let amt = (grain.amount / 100.0) as f32 * 0.068;
    let size = grain.size as f32;
    let rough = grain.roughness as f32;
    let aspect = (w as f32) / (h as f32).max(1.0);
    let inv_w = 1.0 / w as f32;
    let inv_h = 1.0 / h as f32;

    par_rows_mut(buf, w * 3, |y, row| {
        let v_out = (y as f32 + 0.5) * inv_h;
        for x in 0..w {
            let u_out = (x as f32 + 0.5) * inv_w;
            let o = x * 3;
            let r = row[o].max(0.0);
            let g = row[o + 1].max(0.0);
            let b = row[o + 2].max(0.0);
            let orig_y = luma_709(r, g, b).max(0.0);
            let y_srgb = linear_to_srgb(orig_y.clamp(0.0, 1.0));
            let bell = smoothstep(0.06, 0.32, y_srgb) * (1.0 - smoothstep(0.68, 0.96, y_srgb));
            if bell <= 1e-6 {
                continue;
            }
            let n = eval_film_grain_noise(u_out, v_out, aspect, size, rough);
            let delta_srgb = n * amt * bell;
            let new_y_srgb = (y_srgb + delta_srgb).clamp(0.0, 1.0);
            let new_y_lin = srgb_to_linear(new_y_srgb);
            if orig_y > 1e-5 {
                let ratio = (new_y_lin / orig_y).clamp(0.25, 4.0);
                row[o] = (r * ratio).max(0.0);
                row[o + 1] = (g * ratio).max(0.0);
                row[o + 2] = (b * ratio).max(0.0);
            } else {
                let d = new_y_lin - orig_y;
                row[o] = (r + d).max(0.0);
                row[o + 1] = (g + d).max(0.0);
                row[o + 2] = (b + d).max(0.0);
            }
        }
    });
}

/// Execution flags for the owning linear pipeline entry (`render_linear_pipeline_owned`).
#[derive(Debug, Clone, Copy)]
pub struct OwnedRenderMode {
    /// Optional longest-edge cap applied right after Stage 2 geometry in linear light
    /// so Stages 3..=14 peak memory and CPU scale with target export dimensions.
    /// `None` (or `>= max(geom_w, geom_h)`) preserves full-resolution processing.
    pub max_edge: Option<u32>,
    /// Whether to materialize the full-resolution Stage 14 `srgb_f32` Critic check frame.
    /// Set `false` for `render_export` to skip allocating 12 bytes/pixel (~960 MB at 80MP).
    pub produce_srgb_f32: bool,
}

impl Default for OwnedRenderMode {
    fn default() -> Self {
        Self {
            max_edge: None,
            produce_srgb_f32: true,
        }
    }
}

impl OwnedRenderMode {
    pub fn export(max_edge: Option<u32>) -> Self {
        Self {
            max_edge: max_edge.filter(|&v| v > 0),
            produce_srgb_f32: false,
        }
    }
}

fn compute_capped_dims(w: usize, h: usize, max_edge: Option<u32>) -> (usize, usize) {
    let Some(me) = max_edge.filter(|&v| v > 0) else {
        return (w, h);
    };
    let me = me as usize;
    let long = w.max(h);
    if long <= me {
        return (w, h);
    }
    let scale = me as f64 / long as f64;
    let nw = ((w as f64) * scale).round().max(1.0) as usize;
    let nh = ((h as f64) * scale).round().max(1.0) as usize;
    (nw, nh)
}

fn build_triangle_taps(src_len: usize, dst_len: usize) -> Vec<(usize, Vec<f32>)> {
    let scale = (src_len as f32 / dst_len.max(1) as f32).max(1.0);
    let support = scale;
    let max_idx = src_len.saturating_sub(1);
    let mut taps = Vec::with_capacity(dst_len);
    for d in 0..dst_len {
        let center = (d as f32 + 0.5) * scale - 0.5;
        let left = (center - support).floor().max(0.0) as usize;
        let right = (center + support).ceil().min(max_idx as f32) as usize;
        let mut weights = Vec::with_capacity(right.saturating_sub(left) + 1);
        let mut sum = 0.0_f32;
        for s in left..=right {
            let w = (1.0 - (s as f32 - center).abs() / support).max(0.0);
            weights.push(w);
            sum += w;
        }
        if sum > 1e-8 {
            let inv = 1.0 / sum;
            for w in &mut weights {
                *w *= inv;
            }
        } else if !weights.is_empty() {
            weights[0] = 1.0;
        }
        taps.push((left, weights));
    }
    taps
}

/// Anti-aliased separable Triangle downscaler in `f32` linear light (strictly non-negative,
/// zero ringing, preserves flat linear fields identically).
fn downscale_linear_rgb(
    src: &[f32],
    src_w: usize,
    src_h: usize,
    dst_w: usize,
    dst_h: usize,
) -> Vec<f32> {
    if src_w == dst_w && src_h == dst_h {
        return src.to_vec();
    }
    let x_taps = build_triangle_taps(src_w, dst_w);
    let y_taps = build_triangle_taps(src_h, dst_h);

    // Pass 1: Horizontal shrink (src_w -> dst_w) at height src_h
    let mut tmp = vec![0.0_f32; dst_w * src_h * 3];
    par_rows_mut(&mut tmp, dst_w * 3, |y, dst_row| {
        let s_row = &src[y * src_w * 3..(y + 1) * src_w * 3];
        for (dx, (left, weights)) in x_taps.iter().enumerate() {
            let mut ar = 0.0_f32;
            let mut ag = 0.0_f32;
            let mut ab = 0.0_f32;
            for (k, &w) in weights.iter().enumerate() {
                if w == 0.0 {
                    continue;
                }
                let o = (left + k) * 3;
                ar += s_row[o] * w;
                ag += s_row[o + 1] * w;
                ab += s_row[o + 2] * w;
            }
            let o = dx * 3;
            dst_row[o] = ar.max(0.0);
            dst_row[o + 1] = ag.max(0.0);
            dst_row[o + 2] = ab.max(0.0);
        }
    });

    // Pass 2: Vertical shrink (src_h -> dst_h) at width dst_w
    let mut out = vec![0.0_f32; dst_w * dst_h * 3];
    par_rows_mut(&mut out, dst_w * 3, |dy, dst_row| {
        let (top, weights) = &y_taps[dy];
        for (k, &w) in weights.iter().enumerate() {
            if w == 0.0 {
                continue;
            }
            let t_row = &tmp[(top + k) * dst_w * 3..(top + k + 1) * dst_w * 3];
            for (dst_val, &src_val) in dst_row.iter_mut().zip(t_row.iter()) {
                *dst_val += src_val * w;
            }
        }
        for v in dst_row.iter_mut() {
            *v = v.max(0.0);
        }
    });
    out
}

/// Combined Stage 2 inverse geometry + linear-light supersampled downscale directly into
/// `(target_w, target_h)` so full-resolution Stage 2 intermediates are never allocated when
/// `max_edge` caps export size.
fn resample_geometry_downscaled(
    src: &[f32],
    src_w: usize,
    src_h: usize,
    g: &GeometryEdit,
    target_w: usize,
    target_h: usize,
) -> Vec<f32> {
    let (geom_w, geom_h) = output_dimensions(src_w, src_h, g);
    let nx = ((geom_w as f32 / target_w.max(1) as f32).ceil() as usize).clamp(1, 4);
    let ny = ((geom_h as f32 / target_h.max(1) as f32).ceil() as usize).clamp(1, 4);
    let inv_samples = 1.0 / (nx * ny) as f32;
    let inv_w = 1.0 / target_w.max(1) as f32;
    let inv_h = 1.0 / target_h.max(1) as f32;
    let inv_nx = 1.0 / nx as f32;
    let inv_ny = 1.0 / ny as f32;

    let mut out = vec![0.0_f32; target_w * target_h * 3];
    par_rows_mut(&mut out, target_w * 3, |oy, row| {
        for ox in 0..target_w {
            let mut ar = 0.0_f32;
            let mut ag = 0.0_f32;
            let mut ab = 0.0_f32;
            for sy_i in 0..ny {
                let v_out = (oy as f32 + (sy_i as f32 + 0.5) * inv_ny) * inv_h;
                for sx_i in 0..nx {
                    let u_out = (ox as f32 + (sx_i as f32 + 0.5) * inv_nx) * inv_w;
                    let (sx, sy) = inv_geometry_uv(u_out, v_out, src_w, src_h, g);
                    if (0.0..=1.0).contains(&sx) && (0.0..=1.0).contains(&sy) {
                        let px = sample_rgb_bilinear(src, src_w, src_h, sx, sy);
                        ar += px[0];
                        ag += px[1];
                        ab += px[2];
                    }
                }
            }
            let o = ox * 3;
            row[o] = (ar * inv_samples).max(0.0);
            row[o + 1] = (ag * inv_samples).max(0.0);
            row[o + 2] = (ab * inv_samples).max(0.0);
        }
    });
    out
}

#[allow(clippy::too_many_arguments)]
fn finish_stages_3_to_14(
    mut work: Vec<f32>,
    width: usize,
    height: usize,
    src_w: usize,
    src_h: usize,
    recipe: &EditRecipe,
    opts: &RenderOptions<'_>,
    produce_srgb_f32: bool,
) -> RenderOutput {
    // Stages 3..=12 (in-place on `work`)
    run_linear_stages_3_to_12(
        &mut work,
        width,
        height,
        src_w,
        src_h,
        recipe,
        opts.masks,
        opts.custom_lut,
    );

    // Stage 13 (C1 Highlight Roll-off in working Rec.709, in-place)
    // Applied BEFORE converting to Display P3 / Adobe RGB so sRGB check frame and wide-gamut
    // exports share strictly identical Stage 13 -> Stage 14 ordering.
    par_rows_mut(&mut work, width * 3, |_, w_row| {
        for v in w_row.iter_mut() {
            *v = soft_highlight_rolloff(*v);
        }
    });

    // Stage 14 (Gamut Convert & Encode)
    let out_mat = (opts.target_gamut != KnownGamut::Srgb)
        .then(|| gamut_matrix(KnownGamut::Srgb, opts.target_gamut));
    let mut out_raw = vec![0_u8; width * height * 3];

    let srgb_f32 = if produce_srgb_f32 {
        let mut srgb = vec![0.0_f32; width * height * 3];
        par_rows_mut(&mut srgb, width * 3, |y, s_row| {
            let w_row = &work[y * width * 3..(y + 1) * width * 3];
            for x in 0..width {
                let o = x * 3;
                s_row[o] = linear_to_srgb(w_row[o]);
                s_row[o + 1] = linear_to_srgb(w_row[o + 1]);
                s_row[o + 2] = linear_to_srgb(w_row[o + 2]);
            }
        });
        if let Some(m) = out_mat {
            par_rows_mut(&mut out_raw, width * 3, |y, dst_row| {
                let w_row = &work[y * width * 3..(y + 1) * width * 3];
                for x in 0..width {
                    let o = x * 3;
                    let [tr, tg, tb] =
                        apply_gamut_matrix_safe(&m, w_row[o], w_row[o + 1], w_row[o + 2]);
                    let er = linear_to_gamut(tr.clamp(0.0, 1.0), opts.target_gamut);
                    let eg = linear_to_gamut(tg.clamp(0.0, 1.0), opts.target_gamut);
                    let eb = linear_to_gamut(tb.clamp(0.0, 1.0), opts.target_gamut);
                    dst_row[o] = (er * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                    dst_row[o + 1] = (eg * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                    dst_row[o + 2] = (eb * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                }
            });
        } else {
            par_rows_mut(&mut out_raw, width * 3, |y, dst_row| {
                let s_row = &srgb[y * width * 3..(y + 1) * width * 3];
                for (dst, &sv) in dst_row.iter_mut().zip(s_row.iter()) {
                    *dst = (sv * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                }
            });
        }
        srgb
    } else {
        // Export fast-path: skip allocating/computing the full-res sRGB f32 Critic check frame
        // (saves 12 bytes/pixel = ~960 MB on 80MP exports).
        if let Some(m) = out_mat {
            par_rows_mut(&mut out_raw, width * 3, |y, dst_row| {
                let w_row = &work[y * width * 3..(y + 1) * width * 3];
                for x in 0..width {
                    let o = x * 3;
                    let [tr, tg, tb] =
                        apply_gamut_matrix_safe(&m, w_row[o], w_row[o + 1], w_row[o + 2]);
                    let er = linear_to_gamut(tr.clamp(0.0, 1.0), opts.target_gamut);
                    let eg = linear_to_gamut(tg.clamp(0.0, 1.0), opts.target_gamut);
                    let eb = linear_to_gamut(tb.clamp(0.0, 1.0), opts.target_gamut);
                    dst_row[o] = (er * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                    dst_row[o + 1] = (eg * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                    dst_row[o + 2] = (eb * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                }
            });
        } else {
            par_rows_mut(&mut out_raw, width * 3, |y, dst_row| {
                let w_row = &work[y * width * 3..(y + 1) * width * 3];
                for (dst, &lv) in dst_row.iter_mut().zip(w_row.iter()) {
                    *dst = (linear_to_srgb(lv) * 255.0 + 0.5).clamp(0.0, 255.0) as u8;
                }
            });
        }
        Vec::new()
    };

    let rgb = RgbImage::from_raw(width as u32, height as u32, out_raw)
        .expect("output dimensions match buffer");
    RenderOutput {
        rgb,
        srgb_f32,
        width,
        height,
    }
}

/// Owning 14-stage render consuming a `LinearImageF32` (Linear Rec.709 / sRGB).
///
/// Memory optimizations for high-megapixel (up to 80MP) exports:
/// - When Stage 2 geometry is identity and no `max_edge` downscale is needed, mutates
///   `src.data` **in-place** with zero cloning (saves ~960 MB at 80MP).
/// - When Stage 2 geometry or `max_edge` downscale allocates a new working buffer, drops
///   `src.data` immediately BEFORE Stages 3..=14 execute.
/// - When `mode.produce_srgb_f32 == false`, skips allocating the full-resolution `srgb_f32`
///   Critic buffer (saves another ~960 MB at 80MP).
/// - When `mode.max_edge` is smaller than Stage 2 output dimensions, resizes in linear light
///   right at Stage 2 BEFORE Stages 3..=14 (denoise, USM, grain) so peak memory and CPU scale
///   with target export dimensions.
pub fn render_linear_pipeline_owned(
    src: LinearImageF32,
    recipe: &EditRecipe,
    opts: &RenderOptions<'_>,
    mode: OwnedRenderMode,
) -> RenderOutput {
    let src_w = src.width;
    let src_h = src.height;
    if src_w == 0 || src_h == 0 {
        return RenderOutput {
            rgb: RgbImage::new(0, 0),
            srgb_f32: Vec::new(),
            width: 0,
            height: 0,
        };
    }

    let (geom_w, geom_h) = output_dimensions(src_w, src_h, &recipe.geometry);
    let (target_w, target_h) = compute_capped_dims(geom_w, geom_h, mode.max_edge);
    let needs_downscale = target_w < geom_w || target_h < geom_h;

    let (work, width, height) = if recipe.geometry.is_identity() {
        if needs_downscale {
            let scaled = downscale_linear_rgb(&src.data, src_w, src_h, target_w, target_h);
            drop(src);
            (scaled, target_w, target_h)
        } else {
            // Zero-copy in-place ownership transfer
            (src.data, src_w, src_h)
        }
    } else if needs_downscale {
        let scaled = resample_geometry_downscaled(
            &src.data,
            src_w,
            src_h,
            &recipe.geometry,
            target_w,
            target_h,
        );
        drop(src);
        (scaled, target_w, target_h)
    } else {
        let (resampled, rw, rh) = resample_geometry(&src.data, src_w, src_h, &recipe.geometry);
        drop(src);
        (resampled, rw, rh)
    };

    finish_stages_3_to_14(
        work,
        width,
        height,
        src_w,
        src_h,
        recipe,
        opts,
        mode.produce_srgb_f32,
    )
}

/// Complete 14-stage render starting from a borrowed `LinearImageF32` (Linear Rec.709 / sRGB).
pub fn render_linear_pipeline(
    src: &LinearImageF32,
    recipe: &EditRecipe,
    opts: &RenderOptions<'_>,
) -> RenderOutput {
    if src.width == 0 || src.height == 0 {
        return RenderOutput {
            rgb: RgbImage::new(0, 0),
            srgb_f32: Vec::new(),
            width: 0,
            height: 0,
        };
    }

    let (work, width, height) = if recipe.geometry.is_identity() {
        (src.data.clone(), src.width, src.height)
    } else {
        resample_geometry(&src.data, src.width, src.height, &recipe.geometry)
    };

    finish_stages_3_to_14(
        work, width, height, src.width, src.height, recipe, opts, true,
    )
}

/// Complete 14-stage render from a Stage-0 oriented 8-bit `RgbImage`.
pub fn render_pipeline(
    src: &RgbImage,
    recipe: &EditRecipe,
    opts: &RenderOptions<'_>,
) -> RenderOutput {
    let linear = LinearImageF32::from_rgb_image(src, opts.source_gamut);
    render_linear_pipeline_owned(linear, recipe, opts, OwnedRenderMode::default())
}

/// Bake all point-wise global color stages of an `EditRecipe` (Stages 3, 4, 6, 7, 8, 9, 11, 13, 14)
/// into a standard sRGB `size^3` 3D LUT (`size ∈ {17, 33, 65}`) for `.cube` export.
pub fn bake_recipe_to_lut(
    recipe: &EditRecipe,
    custom_lut: Option<&Lut3D>,
    size: usize,
    title: &str,
) -> Result<Lut3D> {
    ensure!(
        ALLOWED_LUT_SIZES.contains(&size),
        "E_INVALID: LUT size {size} not in allowed set {{17, 33, 65}}"
    );
    let _ = resolve_active_look(recipe, custom_lut)?;
    let total = size * size * size;
    let denom = (size - 1) as f32;
    let mut lin_buf = vec![0.0_f32; total * 3];
    let mut idx = 0usize;
    for b in 0..size {
        let lb = srgb_to_linear(b as f32 / denom);
        for g in 0..size {
            let lg = srgb_to_linear(g as f32 / denom);
            for r in 0..size {
                let lr = srgb_to_linear(r as f32 / denom);
                lin_buf[idx] = lr;
                lin_buf[idx + 1] = lg;
                lin_buf[idx + 2] = lb;
                idx += 3;
            }
        }
    }

    // Build a point-wise color-only clone (skip geometry, spatial presence/local_ops, detail, grain)
    let mut color_only = recipe.clone();
    color_only.geometry = GeometryEdit::default();
    color_only.presence = Default::default();
    color_only.local_ops.clear();
    color_only.detail = Default::default();
    color_only.grain = GrainEdit::default();

    run_linear_stages_3_to_12(
        &mut lin_buf,
        size * size,
        size,
        size * size,
        size,
        &color_only,
        None,
        custom_lut,
    );

    let mut data = Vec::with_capacity(total);
    for px in lin_buf.as_chunks::<3>().0 {
        data.push([
            linear_to_srgb(soft_highlight_rolloff(px[0])),
            linear_to_srgb(soft_highlight_rolloff(px[1])),
            linear_to_srgb(soft_highlight_rolloff(px[2])),
        ]);
    }

    Ok(Lut3D {
        title: title.to_owned(),
        size,
        domain_min: [0.0, 0.0, 0.0],
        domain_max: [1.0, 1.0, 1.0],
        data,
    })
}

/// Compose a side-by-side Before | After sprite for VLM visual verification.
pub fn render_before_after_sprite(before: &RgbImage, after: &RgbImage, max_side: u32) -> RgbImage {
    let half = (max_side / 2).max(256);
    let b_img = crate::io_safe::resize_long_edge(before, half);
    let a_img = crate::io_safe::resize_long_edge(after, half);
    let gap = 4u32;
    let out_w = b_img.width() + gap + a_img.width();
    let out_h = b_img.height().max(a_img.height());
    let mut canvas = RgbImage::from_pixel(out_w, out_h, Rgb([20, 20, 20]));
    imageops::overlay(
        &mut canvas,
        &b_img,
        0,
        i64::from((out_h - b_img.height()) / 2),
    );
    imageops::overlay(
        &mut canvas,
        &a_img,
        i64::from(b_img.width() + gap),
        i64::from((out_h - a_img.height()) / 2),
    );
    draw_badge(&mut canvas, 8, 8, "B");
    draw_badge(&mut canvas, b_img.width() + gap + 8, 8, "A");
    canvas
}

/// Compose a 3-panel Reference | Before | After triptych sprite for reference transfer verification.
pub fn render_triptych_sprite(
    reference: &RgbImage,
    before: &RgbImage,
    after: &RgbImage,
    max_side: u32,
) -> RgbImage {
    let panel = (max_side / 3).max(220);
    let r_img = crate::io_safe::resize_long_edge(reference, panel);
    let b_img = crate::io_safe::resize_long_edge(before, panel);
    let a_img = crate::io_safe::resize_long_edge(after, panel);
    let gap = 4u32;
    let out_w = r_img.width() + b_img.width() + a_img.width() + gap * 2;
    let out_h = r_img.height().max(b_img.height()).max(a_img.height());
    let mut canvas = RgbImage::from_pixel(out_w, out_h, Rgb([20, 20, 20]));
    let x1 = r_img.width() + gap;
    let x2 = x1 + b_img.width() + gap;
    imageops::overlay(
        &mut canvas,
        &r_img,
        0,
        i64::from((out_h - r_img.height()) / 2),
    );
    imageops::overlay(
        &mut canvas,
        &b_img,
        i64::from(x1),
        i64::from((out_h - b_img.height()) / 2),
    );
    imageops::overlay(
        &mut canvas,
        &a_img,
        i64::from(x2),
        i64::from((out_h - a_img.height()) / 2),
    );
    draw_badge(&mut canvas, 8, 8, "REF");
    draw_badge(&mut canvas, x1 + 8, 8, "B");
    draw_badge(&mut canvas, x2 + 8, 8, "A");
    canvas
}

/// Draw a minimal high-contrast neutral ASCII badge onto an `RgbImage` (5x7 bitmap font).
pub fn draw_badge(canvas: &mut RgbImage, x0: u32, y0: u32, text: &str) {
    let chars: Vec<char> = text.chars().take(16).collect();
    let pad = 4u32;
    let char_w = 6u32;
    let bw = chars.len() as u32 * char_w + pad * 2;
    let bh = 7 + pad * 2;
    let cw = canvas.width();
    let ch = canvas.height();
    for dy in 0..bh {
        let py = y0 + dy;
        if py >= ch {
            break;
        }
        for dx in 0..bw {
            let px = x0 + dx;
            if px >= cw {
                break;
            }
            let p = canvas.get_pixel_mut(px, py);
            p[0] = (u16::from(p[0]) / 4 + 10) as u8;
            p[1] = (u16::from(p[1]) / 4 + 10) as u8;
            p[2] = (u16::from(p[2]) / 4 + 10) as u8;
        }
    }
    for (ci, c) in chars.iter().enumerate() {
        let glyph = glyph_5x7(*c);
        for (ry, &row_bits) in glyph.iter().enumerate() {
            let py = y0 + pad + ry as u32;
            if py >= ch {
                continue;
            }
            for rx in 0..5u32 {
                if (row_bits >> (4 - rx)) & 1 != 0 {
                    let px = x0 + pad + (ci as u32) * char_w + rx;
                    if px < cw {
                        canvas.put_pixel(px, py, Rgb([242, 242, 242]));
                    }
                }
            }
        }
    }
}

fn glyph_5x7(c: char) -> [u8; 7] {
    match c.to_ascii_uppercase() {
        '0' => [0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E],
        '1' => [0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E],
        '2' => [0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F],
        '3' => [0x1E, 0x01, 0x01, 0x0E, 0x01, 0x01, 0x1E],
        '4' => [0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02],
        '5' => [0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E],
        '6' => [0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E],
        '7' => [0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08],
        '8' => [0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E],
        '9' => [0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C],
        'A' => [0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11],
        'B' => [0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E],
        'C' => [0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E],
        'D' => [0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C],
        'E' => [0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F],
        'F' => [0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10],
        'G' => [0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F],
        'H' => [0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11],
        'I' => [0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E],
        'J' => [0x07, 0x02, 0x02, 0x02, 0x12, 0x12, 0x0C],
        'K' => [0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11],
        'L' => [0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F],
        'M' => [0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11],
        'N' => [0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11],
        'O' => [0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E],
        'P' => [0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10],
        'Q' => [0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D],
        'R' => [0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11],
        'S' => [0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E],
        'T' => [0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04],
        'U' => [0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E],
        'V' => [0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04],
        'W' => [0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11],
        'X' => [0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11],
        'Y' => [0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04],
        'Z' => [0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F],
        '#' => [0x0A, 0x1F, 0x0A, 0x0A, 0x1F, 0x0A, 0x00],
        '-' => [0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00],
        '.' => [0x00, 0x00, 0x00, 0x00, 0x00, 0x06, 0x06],
        '_' => [0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F],
        _ => [0x00; 7],
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        io_safe::apply_exif_orientation,
        recipe::{Crop, LocalAdjust, LocalOp, LocalTarget},
        regions::MaskPlane,
    };

    #[test]
    fn hdr_above_one_survives_curve_local_and_3d_lut_without_premature_clipping() {
        // Two super-white HDR linear pixels: 1.4 and 2.2 (different brightnesses > 1.0)
        let mut buf = vec![1.4_f32, 1.0, 0.8, 2.2, 1.6, 1.2];
        let mut recipe = EditRecipe::default();
        recipe.curve.rgb = vec![[0.0, 0.0], [0.5, 0.54], [1.0, 1.0]];
        recipe.local_ops.push(LocalOp {
            id: "loc_1".into(),
            name: "Mild Local".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::LumaRange {
                min: 0.5,
                max: 1.0,
                feather: 0.2,
            },
            adjust: LocalAdjust {
                exposure: 0.15,
                ..LocalAdjust::default()
            },
        });
        recipe.look.look_id = Some("kodak_portra_400".into());
        recipe.look.strength = 85.0;

        run_linear_stages_3_to_12(&mut buf, 2, 1, 2, 1, &recipe, None, None);

        // Both pixels must remain strictly > 1.0 AND retain strict brightness ordering (px1 > px0)!
        assert!(buf[0] > 1.15, "px0 red was prematurely clipped: {}", buf[0]);
        assert!(
            buf[3] > buf[0] * 1.35,
            "HDR separation lost: px0={} px1={}",
            buf[0],
            buf[3]
        );
    }

    #[test]
    fn pcg32_grain_is_consistent_across_resolutions() {
        // Evaluating the same normalized UV (0.37, 0.61) on 16:9 aspect gives identical noise
        // regardless of whether rendered at 512px, 1024px, or 2048px!
        let n_a = eval_film_grain_noise(0.37, 0.61, 16.0 / 9.0, 35.0, 60.0);
        let n_b = eval_film_grain_noise(0.37, 0.61, 16.0 / 9.0, 35.0, 60.0);
        assert_eq!(n_a, n_b);

        // Full render comparison at 256x144 vs 512x288 at matching center pixel coordinates
        let mut recipe = EditRecipe::default();
        recipe.grain.amount = 65.0;
        recipe.grain.size = 40.0;
        recipe.grain.roughness = 50.0;
        let flat_lo = RgbImage::from_pixel(256, 144, Rgb([128, 128, 128]));
        let flat_hi = RgbImage::from_pixel(512, 288, Rgb([128, 128, 128]));
        let out_lo = render_pipeline(&flat_lo, &recipe, &RenderOptions::default());
        let out_hi = render_pipeline(&flat_hi, &recipe, &RenderOptions::default());

        // Compare mean & std of grain energy (should match closely across resolutions)
        let stats = |img: &RgbImage| -> (f64, f64) {
            let vals: Vec<f64> = img.pixels().map(|p| f64::from(p[0])).collect();
            let mean = vals.iter().sum::<f64>() / vals.len() as f64;
            let var = vals.iter().map(|v| (v - mean).powi(2)).sum::<f64>() / vals.len() as f64;
            (mean, var.sqrt())
        };
        let (m_lo, s_lo) = stats(&out_lo.rgb);
        let (m_hi, s_hi) = stats(&out_hi.rgb);
        assert!(
            (m_lo - m_hi).abs() < 1.0,
            "grain mean drifted: {m_lo} vs {m_hi}"
        );
        assert!(
            s_lo > 2.0 && (s_lo - s_hi).abs() < 1.2,
            "grain std drifted: {s_lo} vs {s_hi}"
        );
    }

    #[test]
    fn clarity_and_dehaze_256px_pyramid_consistent_across_resolutions() {
        let make_scene = |w: u32, h: u32| {
            RgbImage::from_fn(w, h, |x, y| {
                let u = x as f32 / w as f32;
                let v = y as f32 / h as f32;
                let stripe = ((u * 8.0 * std::f32::consts::PI).sin() * 0.5 + 0.5) * 80.0;
                let base = (90.0 + v * 60.0 + stripe) as u8;
                Rgb([base, base.saturating_add(8), base.saturating_add(16)])
            })
        };
        let mut recipe = EditRecipe::default();
        recipe.presence.clarity = 45.0;
        recipe.presence.dehaze = 35.0;

        let out_512 = render_pipeline(&make_scene(512, 384), &recipe, &RenderOptions::default());
        let out_1024 = render_pipeline(&make_scene(1024, 768), &recipe, &RenderOptions::default());

        // Sample 5x5 interior grid at identical normalized coordinates -> delta must be tiny (< 0.015 sRGB)
        let mut max_diff = 0.0_f32;
        for gy in 1..5 {
            for gx in 1..5 {
                let u = gx as f32 / 5.0;
                let v = gy as f32 / 5.0;
                let p1 = out_512
                    .rgb
                    .get_pixel((u * 512.0) as u32, (v * 384.0) as u32);
                let p2 = out_1024
                    .rgb
                    .get_pixel((u * 1024.0) as u32, (v * 768.0) as u32);
                for c in 0..3 {
                    let d = (f32::from(p1[c]) - f32::from(p2[c])).abs() / 255.0;
                    max_diff = max_diff.max(d);
                }
            }
        }
        assert!(
            max_diff < 0.02,
            "256px pyramid Clarity/Dehaze drifted across resolutions: max_diff={max_diff}"
        );
    }

    #[test]
    fn exif_orientation_6_plus_rotate_crop_aligns_semantic_mask_precisely() {
        // Raw sensor 120x80 with Orientation=6 (needs 90 CW -> Stage 0 oriented 80x120).
        // Put a bright target square in the oriented top-right quadrant (x in 50..75, y in 10..35).
        // In pre-orientation raw 120x80: oriented(x, y) = raw(y, 80 - 1 - x), wait: let's build
        // raw image and verify by applying Stage 0 `apply_exif_orientation(..., 6)`.
        let mut raw = RgbImage::from_pixel(120, 80, Rgb([100, 100, 100]));
        // Fill raw top-left band (x in 0..40, y in 0..30) -> after 90 CW lands on oriented top-right!
        for y in 0..30 {
            for x in 0..40 {
                raw.put_pixel(x, y, Rgb([100, 100, 200]));
            }
        }
        let stage0 = apply_exif_orientation(raw, 6); // 80x120
        assert_eq!((stage0.width(), stage0.height()), (80, 120));

        // Build exact Stage 0 mask marking ONLY the blue square (`b > 150`)
        let mut mask_data = vec![0.0_f32; 80 * 120];
        for y in 0..120 {
            for x in 0..80 {
                if stage0.get_pixel(x, y)[2] > 150 {
                    mask_data[(y * 80 + x) as usize] = 1.0;
                }
            }
        }
        let mut masks = MaskSet::default();
        masks.masks.insert(
            "sky".into(),
            MaskPlane {
                width: 80,
                height: 120,
                data: mask_data,
            },
        );

        // Apply rotate_90=90 + crop + semantic local op darkening "sky" by -2.0 EV
        let mut recipe = EditRecipe::default();
        recipe.geometry.rotate_90 = 90;
        recipe.geometry.crop = Some(Crop {
            x: 0.1,
            y: 0.1,
            width: 0.8,
            height: 0.8,
        });
        recipe.local_ops.push(LocalOp {
            id: "loc_sky".into(),
            name: "Darken Sky".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Region {
                region: "sky".into(),
                subtract_region: None,
                feather: 0.0,
            },
            adjust: LocalAdjust {
                exposure: -2.0,
                ..LocalAdjust::default()
            },
        });

        let opts = RenderOptions {
            masks: Some(&masks),
            ..RenderOptions::default()
        };
        let out = render_pipeline(&stage0, &recipe, &opts);

        // Render reference with geometry ONLY (no local op) to find where the blue patch landed
        let geom_only = EditRecipe {
            geometry: recipe.geometry.clone(),
            ..EditRecipe::default()
        };
        let ref_geom = render_pipeline(&stage0, &geom_only, &RenderOptions::default());

        let mut blue_checked = 0usize;
        let mut gray_checked = 0usize;
        for y in 2..out.height - 2 {
            for x in 2..out.width - 2 {
                let p_ref = ref_geom.rgb.get_pixel(x as u32, y as u32);
                let p_out = out.rgb.get_pixel(x as u32, y as u32);
                if p_ref[2] > 180 && p_ref[0] < 120 {
                    // Inside blue patch: must be darkened sharply by -2 EV
                    assert!(
                        p_out[2] < 130,
                        "Masked blue pixel at ({x},{y}) was not darkened: ref={p_ref:?} out={p_out:?}"
                    );
                    blue_checked += 1;
                } else if (i16::from(p_ref[2]) - i16::from(p_ref[0])).abs() < 5 {
                    // Outside blue patch (far from edge): must stay unchanged (~100)
                    let dx_ok = (p_out[0] as i16 - p_ref[0] as i16).abs() <= 4;
                    if dx_ok {
                        gray_checked += 1;
                    }
                }
            }
        }
        assert!(
            blue_checked > 100,
            "Expected substantial blue patch in cropped output"
        );
        assert!(
            gray_checked > 500,
            "Expected untouched gray pixels outside mask"
        );
    }

    #[test]
    fn stage2_uncropped_rotation_fills_oob_corners_strictly_black() {
        let img = RgbImage::from_pixel(64, 64, Rgb([210, 180, 140]));
        let mut recipe = EditRecipe::default();
        recipe.geometry.angle = 18.0;
        let out = render_pipeline(&img, &recipe, &RenderOptions::default());

        // All 4 corners lie strictly outside [0, 1]^2 under 18 deg rotation -> [0, 0, 0]
        for (x, y) in [(0, 0), (63, 0), (0, 63), (63, 63)] {
            assert_eq!(
                *out.rgb.get_pixel(x, y),
                Rgb([0, 0, 0]),
                "Expected OOB corner ({x},{y}) filled strictly black"
            );
        }
        // Center pixel remains untouched warm beige
        let center = *out.rgb.get_pixel(32, 32);
        assert!(center[0] > 200 && center[1] > 170);
    }

    #[test]
    fn fast_denoise_preserves_edges_reduces_flat_noise_and_is_smooth_across_strength_50() {
        // 1. High-contrast vertical step edge + flat chroma/luma noise
        let w = 48usize;
        let h = 48usize;
        let mut noisy = vec![0.0_f32; w * h * 3];
        for y in 0..h {
            for x in 0..w {
                let base = if x < 24 { 0.08_f32 } else { 0.72_f32 };
                let n_l = (pcg_hash_2d(x as u32, y as u32, 11) - 0.5) * 0.04;
                let n_r = (pcg_hash_2d(x as u32, y as u32, 23) - 0.5) * 0.05;
                let n_b = (pcg_hash_2d(x as u32, y as u32, 37) - 0.5) * 0.05;
                let o = (y * w + x) * 3;
                noisy[o] = (base + n_l + n_r).max(0.0);
                noisy[o + 1] = (base + n_l).max(0.0);
                noisy[o + 2] = (base + n_l + n_b).max(0.0);
            }
        }

        let flat_var = |buf: &[f32]| -> f32 {
            let mut vals = Vec::new();
            for y in 6..42 {
                for x in 6..18 {
                    let o = (y * w + x) * 3;
                    vals.push(buf[o]);
                }
            }
            let mean = vals.iter().sum::<f32>() / vals.len() as f32;
            vals.iter().map(|v| (v - mean).powi(2)).sum::<f32>() / vals.len() as f32
        };

        let mut d49 = noisy.clone();
        let mut d51 = noisy.clone();
        apply_fast_denoise(&mut d49, w, h, 0.49, 0.49);
        apply_fast_denoise(&mut d51, w, h, 0.51, 0.51);

        // Flat noise variance decreases sharply
        let var_in = flat_var(&noisy);
        let var_out = flat_var(&d51);
        assert!(
            var_out < var_in * 0.45,
            "Expected strong flat-region noise reduction: in={var_in} out={var_out}"
        );

        // Sharp step edge remains crisp (bilateral range kernel protects across x=23/24)
        let left_y = luma_709(
            d51[(24 * w + 22) * 3],
            d51[(24 * w + 22) * 3 + 1],
            d51[(24 * w + 22) * 3 + 2],
        );
        let right_y = luma_709(
            d51[(24 * w + 25) * 3],
            d51[(24 * w + 25) * 3 + 1],
            d51[(24 * w + 25) * 3 + 2],
        );
        assert!(
            right_y - left_y > 0.55,
            "Expected edge preservation across step boundary: left={left_y} right={right_y}"
        );

        // Smooth continuity across strength = 0.50 (fixed 5-tap chroma radius -> zero jump)
        let max_delta = d49
            .iter()
            .zip(d51.iter())
            .map(|(a, b)| (a - b).abs())
            .fold(0.0_f32, f32::max);
        assert!(
            max_delta < 0.01,
            "Expected smooth continuity across strength=0.50, got max_delta={max_delta}"
        );
    }

    #[test]
    fn radial_zero_feather_uses_smooth_099_inner_and_clamps_min_radius() {
        let op = LocalOp {
            id: "r0".into(),
            name: "Hard radial".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Radial {
                cx: 0.5,
                cy: 0.5,
                rx: 0.25,
                ry: 0.25,
                rotation: 0.0,
                feather: 0.0,
            },
            adjust: LocalAdjust {
                exposure: 1.0,
                ..LocalAdjust::default()
            },
        };
        let geom = GeometryEdit::default();
        // Inside (d = 0.98 <= 0.99) -> 1.0; boundary transition (d = 0.995) -> 0.5; outside (d = 1.01) -> 0.0
        let a_in = eval_local_op_alpha(
            &op,
            0.5 + 0.25 * 0.98,
            0.5,
            1.0,
            100,
            100,
            &geom,
            None,
            0.5,
            0.5,
            0.5,
        );
        let a_mid = eval_local_op_alpha(
            &op,
            0.5 + 0.25 * 0.995,
            0.5,
            1.0,
            100,
            100,
            &geom,
            None,
            0.5,
            0.5,
            0.5,
        );
        let a_out = eval_local_op_alpha(
            &op,
            0.5 + 0.25 * 1.01,
            0.5,
            1.0,
            100,
            100,
            &geom,
            None,
            0.5,
            0.5,
            0.5,
        );
        assert!((a_in - 1.0).abs() < 1e-5);
        assert!(
            (a_mid - 0.5).abs() < 1e-3,
            "Expected smooth anti-aliased edge at d=0.995, got {a_mid}"
        );
        assert!(a_out < 1e-5);

        // Verify rx/ry clamp happens in normalized UV space BEFORE aspect scaling
        let narrow_op = LocalOp {
            id: "r_narrow".into(),
            name: "Tiny radius".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Radial {
                cx: 0.5,
                cy: 0.5,
                rx: 0.002,
                ry: 0.25,
                rotation: 0.0,
                feather: 0.0,
            },
            adjust: LocalAdjust {
                exposure: 1.0,
                ..LocalAdjust::default()
            },
        };
        // With portrait aspect = 0.25:
        // rx clamped BEFORE aspect scaling => rx_m = 0.01 * 0.25 = 0.0025 => dx = (u - 0.5) * 0.25 => u - 0.5 = 0.01 gives d = 1.0.
        // At u = 0.5 + 0.005 (half of clamped normalized radius 0.01): d = 0.5 => alpha = 1.0.
        // At u = 0.5 + 0.015 (outside clamped normalized radius 0.01): d = 1.5 => alpha = 0.0.
        let a_narrow_in = eval_local_op_alpha(
            &narrow_op, 0.505, 0.5, 0.25, 100, 400, &geom, None, 0.5, 0.5, 0.5,
        );
        let a_narrow_out = eval_local_op_alpha(
            &narrow_op, 0.515, 0.5, 0.25, 100, 400, &geom, None, 0.5, 0.5, 0.5,
        );
        assert!((a_narrow_in - 1.0).abs() < 1e-5, "got {a_narrow_in}");
        assert!(a_narrow_out < 1e-5, "got {a_narrow_out}");
    }

    #[test]
    fn flat_linear_gray_stays_invariant_under_pyramid_and_clarity() {
        let weight_sum =
            GAUSS_13_WEIGHTS[0] + 2.0 * GAUSS_13_WEIGHTS[1..].iter().copied().sum::<f32>();
        assert!(
            (weight_sum - 1.0).abs() < 1e-6,
            "13-tap Gaussian kernel sum drifted: {weight_sum}"
        );

        let w = 128;
        let h = 96;
        for gray in [0.04_f32, 0.18_f32, 0.50_f32] {
            let src = vec![gray; w * h * 3];
            let pyr = LowFreqPyramid::build(&src, w, h);
            let sample = pyr.sample(0.5, 0.5);
            for &val in &sample {
                assert!(
                    (val - gray).abs() < 1e-5,
                    "Pyramid shifted flat gray {gray} to {val}"
                );
            }

            let mut buf = src.clone();
            let mut rec = EditRecipe::default();
            rec.presence.clarity = 80.0;
            run_linear_stages_3_to_12(&mut buf, w, h, w, h, &rec, None, None);
            let max_drift = buf
                .iter()
                .map(|&v| (v - gray).abs())
                .fold(0.0_f32, f32::max);
            assert!(
                max_drift < 1e-5,
                "Clarity shifted flat linear gray {gray} by {max_drift}"
            );
        }
    }

    #[test]
    fn stage10_oob_rotated_pixel_stays_zero_even_when_inverted() {
        let geom = GeometryEdit {
            angle: 30.0,
            ..GeometryEdit::default()
        };
        let op_radial_inv = LocalOp {
            id: "inv_rad".into(),
            name: "Inverted radial".into(),
            enabled: true,
            opacity: 100.0,
            invert: true,
            target: LocalTarget::Radial {
                cx: 0.5,
                cy: 0.5,
                rx: 0.2,
                ry: 0.2,
                rotation: 0.0,
                feather: 20.0,
            },
            adjust: LocalAdjust {
                exposure: 2.0,
                ..LocalAdjust::default()
            },
        };
        // Corner (0.01, 0.01) is strictly out-of-bounds under 30 deg rotation
        let alpha_corner = eval_local_op_alpha(
            &op_radial_inv,
            0.01,
            0.01,
            1.0,
            120,
            120,
            &geom,
            None,
            0.0,
            0.0,
            0.0,
        );
        assert_eq!(
            alpha_corner, 0.0,
            "OOB rotated corner must stay 0.0 even when invert=true"
        );

        // Full pipeline render: corner pixel must remain pure black [0, 0, 0]
        let mut rec = EditRecipe::default();
        rec.geometry.angle = 30.0;
        rec.local_ops.push(op_radial_inv);
        let img = RgbImage::from_pixel(64, 64, Rgb([140, 140, 140]));
        let out = render_pipeline(&img, &rec, &RenderOptions::default());
        assert_eq!(*out.rgb.get_pixel(0, 0), Rgb([0, 0, 0]));
    }

    #[test]
    fn stage6_descending_terminal_curve_preserves_negative_slope_and_clamps_zero() {
        let mut lut = [0.0_f32; 256];
        for (i, slot) in lut.iter_mut().enumerate() {
            let x = i as f32 / 255.0;
            // Ascending until 0.90, then strictly descending toward 0.60 at x=1.0
            *slot = if x <= 0.90 {
                x
            } else {
                0.90 - (x - 0.90) * 3.0
            };
        }
        // Slope on [251..=255] is -3.0, lut[255] = 0.60.
        let v_105 = sample_curve_ext(&lut, 1.05);
        assert!(
            (v_105 - 0.45).abs() < 1e-3,
            "Expected descending extrapolation ~0.45 at u=1.05, got {v_105}"
        );
        // Far HDR u=1.50 extrapolates below 0 and must clamp cleanly at 0.0
        let v_150 = sample_curve_ext(&lut, 1.50);
        assert_eq!(v_150, 0.0);
    }

    #[test]
    fn stage10_extreme_stacked_layers_remain_finite() {
        let mut rec = EditRecipe::default();
        for i in 0..8 {
            rec.local_ops.push(LocalOp {
                id: format!("ext_{i}"),
                name: format!("Extreme {i}"),
                enabled: true,
                opacity: 100.0,
                invert: false,
                target: LocalTarget::Radial {
                    cx: 0.5,
                    cy: 0.5,
                    rx: 1.0,
                    ry: 1.0,
                    rotation: 0.0,
                    feather: 0.0,
                },
                adjust: LocalAdjust {
                    exposure: 4.0,
                    contrast: 100.0,
                    highlights: 100.0,
                    saturation: 100.0,
                    ..LocalAdjust::default()
                },
            });
        }
        let img = RgbImage::from_pixel(32, 32, Rgb([250, 220, 190]));
        let out = render_pipeline(&img, &rec, &RenderOptions::default());
        assert!(
            out.srgb_f32
                .iter()
                .all(|v| v.is_finite() && (0.0..=1.0).contains(v)),
            "Non-finite value leaked after 8 extreme stacked Stage 10 layers"
        );
    }

    #[test]
    fn look_resolution_and_semantic_mask_validation_enforce_integrity() {
        let custom_lut = Lut3D::identity(17).unwrap();

        // Custom look without custom_lut -> error
        let mut r_custom = EditRecipe::default();
        r_custom.look.look_id = Some("custom:my_film".into());
        r_custom.look.strength = 80.0;
        assert!(resolve_active_look(&r_custom, None).is_err());
        assert!(resolve_active_look(&r_custom, Some(&custom_lut)).is_ok());

        // Built-in look rejects custom_lut override
        let mut r_builtin = EditRecipe::default();
        r_builtin.look.look_id = Some("kodak_portra_400".into());
        r_builtin.look.strength = 80.0;
        assert!(resolve_active_look(&r_builtin, None).unwrap().is_some());
        assert!(resolve_active_look(&r_builtin, Some(&custom_lut)).is_err());

        // Unknown non-custom look -> error
        let mut r_unknown = EditRecipe::default();
        r_unknown.look.look_id = Some("nonexistent_look".into());
        r_unknown.look.strength = 80.0;
        assert!(resolve_active_look(&r_unknown, None).is_err());

        // Missing primary or subtract semantic mask -> error when enabled, allowed when disabled
        let mut r_sem = EditRecipe::default();
        r_sem.local_ops.push(LocalOp {
            id: "sem_1".into(),
            name: "Sky minus skin".into(),
            enabled: true,
            opacity: 100.0,
            invert: true,
            target: LocalTarget::Region {
                region: "sky".into(),
                subtract_region: Some("skin".into()),
                feather: 0.1,
            },
            adjust: LocalAdjust {
                exposure: -0.5,
                ..LocalAdjust::default()
            },
        });
        assert!(validate_semantic_masks(&r_sem, None).is_err());

        let mut partial_masks = MaskSet::default();
        partial_masks.masks.insert(
            "sky".into(),
            MaskPlane {
                width: 4,
                height: 4,
                data: vec![1.0; 16],
            },
        );
        // Primary present, subtract_region ("skin") still missing -> must fail
        assert!(validate_semantic_masks(&r_sem, Some(&partial_masks)).is_err());

        // Add subtract_region -> passes
        partial_masks.masks.insert(
            "skin".into(),
            MaskPlane {
                width: 4,
                height: 4,
                data: vec![0.0; 16],
            },
        );
        assert!(validate_semantic_masks(&r_sem, Some(&partial_masks)).is_ok());

        // Disabled semantic op without masks -> allowed
        r_sem.local_ops[0].enabled = false;
        assert!(validate_semantic_masks(&r_sem, None).is_ok());
    }

    #[test]
    fn stage13_soft_shoulder_precedes_display_p3_gamut_conversion() {
        // Construct HDR Rec.709 linear pixel [2.0, 0.4, 0.4].
        // Correct Stage 13 -> Stage 14 order:
        //   1. soft_highlight_rolloff in Rec.709 => [1.0, 0.4, 0.4]
        //   2. Rec.709 -> Display P3 matrix on [1.0, 0.4, 0.4]
        // Incorrect reverse order would multiply 2.0 into P3 green channel before rolloff!
        let lin = LinearImageF32 {
            width: 2,
            height: 2,
            data: vec![2.0, 0.4, 0.4, 2.0, 0.4, 0.4, 2.0, 0.4, 0.4, 2.0, 0.4, 0.4],
        };
        let out_p3 = render_linear_pipeline(
            &lin,
            &EditRecipe::default(),
            &RenderOptions {
                source_gamut: KnownGamut::Srgb,
                target_gamut: KnownGamut::DisplayP3,
                masks: None,
                custom_lut: None,
            },
        );
        let m = gamut_matrix(KnownGamut::Srgb, KnownGamut::DisplayP3);
        let [er, eg, eb] = apply_gamut_matrix_safe(&m, 1.0, 0.4, 0.4);
        let exp_g = (linear_to_gamut(eg.clamp(0.0, 1.0), KnownGamut::DisplayP3) * 255.0 + 0.5)
            .clamp(0.0, 255.0) as u8;
        let exp_r = (linear_to_gamut(er.clamp(0.0, 1.0), KnownGamut::DisplayP3) * 255.0 + 0.5)
            .clamp(0.0, 255.0) as u8;
        let exp_b = (linear_to_gamut(eb.clamp(0.0, 1.0), KnownGamut::DisplayP3) * 255.0 + 0.5)
            .clamp(0.0, 255.0) as u8;
        assert_eq!(*out_p3.rgb.get_pixel(0, 0), Rgb([exp_r, exp_g, exp_b]));
    }

    #[test]
    fn render_linear_pipeline_owned_matches_render_pipeline_identity_and_rotated_cropped() {
        let img = RgbImage::from_fn(96, 72, |x, y| {
            let r = ((x * 2 + y) % 210 + 25) as u8;
            let g = ((x + y * 3) % 190 + 30) as u8;
            let b = ((220 - (x + y)) % 200 + 20) as u8;
            Rgb([r, g, b])
        });

        let mut masks = MaskSet::default();
        masks.masks.insert(
            "sky".into(),
            MaskPlane {
                width: 48,
                height: 36,
                data: (0..48 * 36)
                    .map(|i| if (i / 48) < 18 { 1.0 } else { 0.0 })
                    .collect(),
            },
        );

        let mut base_recipe = EditRecipe::default();
        base_recipe.wb.mode = "custom".into();
        base_recipe.wb.temp = 6100.0;
        base_recipe.wb.tint = 8.0;
        base_recipe.tone.exposure = 0.35;
        base_recipe.tone.contrast = 18.0;
        base_recipe.tone.highlights = -25.0;
        base_recipe.tone.shadows = 20.0;
        base_recipe.presence.clarity = 22.0;
        base_recipe.presence.dehaze = 12.0;
        base_recipe.curve.rgb = vec![[0.0, 0.02], [0.5, 0.54], [1.0, 0.98]];
        base_recipe.color_grading.shadows.hue = 210.0;
        base_recipe.color_grading.shadows.sat = 16.0;
        base_recipe.hsl.blue.s = 15.0;
        base_recipe.color.vibrance = 14.0;
        base_recipe.local_ops.push(LocalOp {
            id: "sky_op".into(),
            name: "Sky".into(),
            enabled: true,
            opacity: 85.0,
            invert: false,
            target: LocalTarget::Region {
                region: "sky".into(),
                subtract_region: None,
                feather: 0.15,
            },
            adjust: LocalAdjust {
                exposure: -0.45,
                clarity: 10.0,
                ..LocalAdjust::default()
            },
        });
        base_recipe.look.look_id = Some("fuji_classic_neg".into());
        base_recipe.look.strength = 65.0;
        base_recipe.detail.denoise_chroma = 20.0;
        base_recipe.detail.denoise_luma = 15.0;
        base_recipe.detail.sharpness = 25.0;
        base_recipe.grain.amount = 16.0;

        let mut geom_recipe = base_recipe.clone();
        geom_recipe.geometry.rotate_90 = 90;
        geom_recipe.geometry.angle = 7.5;
        geom_recipe.geometry.flip_h = true;
        geom_recipe.geometry.crop = Some(Crop {
            x: 0.08,
            y: 0.06,
            width: 0.84,
            height: 0.88,
        });

        for target_gamut in [KnownGamut::Srgb, KnownGamut::DisplayP3] {
            for (label, recipe) in [
                ("identity", &base_recipe),
                ("rotated_cropped", &geom_recipe),
            ] {
                let opts = RenderOptions {
                    source_gamut: KnownGamut::Srgb,
                    target_gamut,
                    masks: Some(&masks),
                    custom_lut: None,
                };
                let ref_out = render_pipeline(&img, recipe, &opts);
                let ref_lin = render_linear_pipeline(
                    &LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
                    recipe,
                    &opts,
                );

                // 1. Owned full mode (with srgb_f32) must match bit-identically
                let owned_full = render_linear_pipeline_owned(
                    LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
                    recipe,
                    &opts,
                    OwnedRenderMode::default(),
                );
                assert_eq!(owned_full.width, ref_out.width, "{label}");
                assert_eq!(owned_full.height, ref_out.height, "{label}");
                assert_eq!(owned_full.rgb.as_raw(), ref_out.rgb.as_raw(), "{label}");
                assert_eq!(owned_full.rgb.as_raw(), ref_lin.rgb.as_raw(), "{label}");
                let max_f32_diff = owned_full
                    .srgb_f32
                    .iter()
                    .zip(ref_lin.srgb_f32.iter())
                    .map(|(a, b)| (a - b).abs())
                    .fold(0.0_f32, f32::max);
                assert!(
                    max_f32_diff < 1e-6,
                    "{label}: srgb_f32 drift {max_f32_diff}"
                );

                // 2. Owned export mode skips srgb_f32 allocation while staying bit-identical in rgb
                let owned_export = render_linear_pipeline_owned(
                    LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
                    recipe,
                    &opts,
                    OwnedRenderMode::export(None),
                );
                assert!(
                    owned_export.srgb_f32.is_empty(),
                    "{label}: export mode must skip allocating srgb_f32"
                );
                assert_eq!(
                    owned_export.rgb.as_raw(),
                    ref_out.rgb.as_raw(),
                    "{label} {target_gamut:?}: export rgb drifted from render_pipeline"
                );

                // 3. Export mode with max_edge >= max(w, h) preserves full-res bit-identical output
                let owned_large_cap = render_linear_pipeline_owned(
                    LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
                    recipe,
                    &opts,
                    OwnedRenderMode::export(Some(512)),
                );
                assert!(owned_large_cap.srgb_f32.is_empty());
                assert_eq!(owned_large_cap.rgb.as_raw(), ref_out.rgb.as_raw());
            }
        }
    }

    #[test]
    fn render_linear_pipeline_owned_export_max_edge_downscales_cleanly() {
        let img = RgbImage::from_fn(200, 100, |x, y| {
            let v = ((x + y) % 180 + 40) as u8;
            Rgb([v, v.saturating_sub(15), v.saturating_add(10)])
        });

        let mut rec_id = EditRecipe::default();
        rec_id.tone.exposure = 0.2;
        rec_id.detail.denoise_luma = 20.0;
        rec_id.detail.sharpness = 25.0;
        rec_id.grain.amount = 15.0;

        let out_id = render_linear_pipeline_owned(
            LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
            &rec_id,
            &RenderOptions::default(),
            OwnedRenderMode::export(Some(64)),
        );
        assert_eq!((out_id.width, out_id.height), (64, 32));
        assert!(out_id.srgb_f32.is_empty());

        // Rotated 90 deg (100x200) -> max_edge 64 => 32x64
        let mut rec_rot = rec_id.clone();
        rec_rot.geometry.rotate_90 = 90;
        rec_rot.geometry.angle = 5.0;
        let out_rot = render_linear_pipeline_owned(
            LinearImageF32::from_rgb_image(&img, KnownGamut::Srgb),
            &rec_rot,
            &RenderOptions::default(),
            OwnedRenderMode::export(Some(64)),
        );
        assert_eq!((out_rot.width, out_rot.height), (32, 64));
        assert!(out_rot.srgb_f32.is_empty());

        // Flat linear gray field stays invariant under downscale_linear_rgb
        let flat = vec![0.18_f32; 160 * 120 * 3];
        let shrunk = downscale_linear_rgb(&flat, 160, 120, 40, 30);
        let max_err = shrunk
            .iter()
            .map(|&v| (v - 0.18_f32).abs())
            .fold(0.0_f32, f32::max);
        assert!(max_err < 1e-6, "Flat downscale drifted by {max_err}");
    }

    #[test]
    fn perceptual_grain_protects_dark_twilight_shadows() {
        let w = 96usize;
        let h = 96usize;
        let base_lin = 0.025_f32;
        let base_srgb = linear_to_srgb(base_lin);
        let lin_dark = LinearImageF32 {
            width: w,
            height: h,
            data: vec![base_lin; w * h * 3],
        };
        let mut recipe = EditRecipe::default();
        recipe.grain.amount = 10.0;
        recipe.grain.size = 25.0;
        recipe.grain.roughness = 50.0;

        let out_dark = render_linear_pipeline(&lin_dark, &recipe, &RenderOptions::default());
        let max_srgb_delta = out_dark
            .srgb_f32
            .iter()
            .map(|&v| (v - base_srgb).abs())
            .fold(0.0_f32, f32::max);
        assert!(
            max_srgb_delta < 0.015,
            "Dark twilight shadow grain must stay subtle (< 0.015 sRGB), got {max_srgb_delta}"
        );

        // Midtone (linear 0.22 -> sRGB ~0.506) receives visible organic grain
        let mid_lin = 0.22_f32;
        let mid_srgb = linear_to_srgb(mid_lin);
        let lin_mid = LinearImageF32 {
            width: w,
            height: h,
            data: vec![mid_lin; w * h * 3],
        };
        let out_mid = render_linear_pipeline(&lin_mid, &recipe, &RenderOptions::default());
        let mid_max_delta = out_mid
            .srgb_f32
            .iter()
            .map(|&v| (v - mid_srgb).abs())
            .fold(0.0_f32, f32::max);
        assert!(
            mid_max_delta > max_srgb_delta && mid_max_delta > 0.002,
            "Midtone grain should exceed attenuated dark-shadow grain: mid={mid_max_delta} dark={max_srgb_delta}"
        );

        // HDR highlights (> 1.0) remain strictly untouched by Stage 12c grain
        let mut hdr_buf = vec![1.8_f32; 16 * 16 * 3];
        apply_film_grain(&mut hdr_buf, 16, 16, &recipe.grain);
        assert!(
            hdr_buf.iter().all(|&v| (v - 1.8).abs() < 1e-6),
            "Stage 12c grain must not attenuate HDR highlights > 1.0"
        );
    }

    #[test]
    fn perceptual_3pass_denoise_cleans_twilight_noise_while_preserving_edges() {
        use crate::analyze::haar_hh1_mad_sigma;
        let w = 96usize;
        let h = 96usize;
        let mut buf = vec![0.0_f32; w * h * 3];
        for y in 0..h {
            for x in 0..w {
                let base = if x < 48 { 0.025_f32 } else { 0.62_f32 };
                // Inject twilight ISO-2000-like luma + chroma noise in sRGB-proportional scale
                let base_p = base.sqrt();
                let nl = (pcg_hash_2d(x as u32, y as u32, 101) - 0.5) * 0.09;
                let nr = (pcg_hash_2d(x as u32, y as u32, 211) - 0.5) * 0.06;
                let nb = (pcg_hash_2d(x as u32, y as u32, 307) - 0.5) * 0.06;
                let l_noisy = (base_p + nl).max(0.0).powi(2);
                let o = (y * w + x) * 3;
                buf[o] = (l_noisy + nr * base_p).max(0.0);
                buf[o + 1] = l_noisy;
                buf[o + 2] = (l_noisy + nb * base_p).max(0.0);
            }
        }

        let extract_twilight_srgb = |data: &[f32]| -> (Vec<f32>, Vec<f32>) {
            let pw = 36usize;
            let ph = 80usize;
            let mut y_srgb = Vec::with_capacity(pw * ph);
            let mut cr_srgb = Vec::with_capacity(pw * ph);
            for y in 8..88 {
                for x in 6..42 {
                    let o = (y * w + x) * 3;
                    let rs = linear_to_srgb(data[o]);
                    let gs = linear_to_srgb(data[o + 1]);
                    let bs = linear_to_srgb(data[o + 2]);
                    let ys = 0.2126 * rs + 0.7152 * gs + 0.0722 * bs;
                    y_srgb.push(ys);
                    cr_srgb.push(rs - ys);
                }
            }
            (y_srgb, cr_srgb)
        };

        let (y_before, cr_before) = extract_twilight_srgb(&buf);
        let sig_y_before = haar_hh1_mad_sigma(&y_before, 36, 80);
        let sig_cr_before = haar_hh1_mad_sigma(&cr_before, 36, 80);

        // Moderate twilight denoise (strength 0.40/0.50: theoretical lower bound is (1 - strength))
        let mut buf_med = buf.clone();
        apply_fast_denoise(&mut buf_med, w, h, 0.40, 0.50);
        let (y_med, cr_med) = extract_twilight_srgb(&buf_med);
        let sig_y_med = haar_hh1_mad_sigma(&y_med, 36, 80);
        let sig_cr_med = haar_hh1_mad_sigma(&cr_med, 36, 80);
        assert!(
            sig_y_med < sig_y_before * 0.65,
            "Moderate 3-pass perceptual luma denoise should track near (1-0.40) theoretical bound: {sig_y_before:.4} -> {sig_y_med:.4}"
        );
        assert!(
            sig_cr_med < sig_cr_before * 0.55,
            "Moderate 7-tap perceptual chroma denoise should track near (1-0.50) theoretical bound: {sig_cr_before:.4} -> {sig_cr_med:.4}"
        );

        // Stronger twilight denoise (strength 0.70/0.70) strongly suppresses both luma & chroma noise
        apply_fast_denoise(&mut buf, w, h, 0.70, 0.70);
        let (y_after, cr_after) = extract_twilight_srgb(&buf);
        let sig_y_after = haar_hh1_mad_sigma(&y_after, 36, 80);
        let sig_cr_after = haar_hh1_mad_sigma(&cr_after, 36, 80);
        assert!(
            sig_y_after < sig_y_before * 0.36,
            "Strong 3-pass perceptual luma denoise should suppress >64% twilight noise: {sig_y_before:.4} -> {sig_y_after:.4}"
        );
        assert!(
            sig_cr_after < sig_cr_before * 0.36,
            "Strong 7-tap perceptual chroma denoise should suppress >64% color blotches: {sig_cr_before:.4} -> {sig_cr_after:.4}"
        );

        // Verify sharp step edge at x=47 vs x=48 remains preserved
        let left_y = luma_709(
            buf[(48 * w + 46) * 3],
            buf[(48 * w + 46) * 3 + 1],
            buf[(48 * w + 46) * 3 + 2],
        );
        let right_y = luma_709(
            buf[(48 * w + 49) * 3],
            buf[(48 * w + 49) * 3 + 1],
            buf[(48 * w + 49) * 3 + 2],
        );
        assert!(
            right_y - left_y > 0.50,
            "High-contrast edge must stay crisp after 3-pass perceptual denoise: left={left_y} right={right_y}"
        );
    }
}
