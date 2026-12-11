//! Fast deterministic multi-feature perceptual semantic region segmentation
//! (`sky`, `skin`, `subject`, `foliage`, `background`, `highlights_zone`, `shadows_zone`)
//! refined with an O(N) Box Guided Filter, plus a pluggable `MaskProvider` trait for v1.5 ONNX/SAM-2.

use std::{collections::BTreeMap, fs, io::Read, path::Path};

use anyhow::{bail, ensure, Context, Result};
use image::{GrayImage, ImageFormat, ImageReader, Limits, Luma, RgbImage};
use serde::{Deserialize, Serialize};

use crate::{
    icc::{srgb_to_linear, srgb_to_linear_ext},
    io_safe::{resize_long_edge, write_gray_png},
    pipeline::{
        inv_geometry_uv, linear_rgb_to_oklab, linear_rgb_to_perceptual_hs, luma_709, smoothstep,
    },
    recipe::{GeometryEdit, VALID_REGIONS},
};

pub const MASK_MAX_EDGE: u32 = 512;
pub const MAX_MASK_DIM: u32 = 2048;
const MAX_MASK_FILE_BYTES: u64 = 16 * 1024 * 1024;
const PNG_MAGIC: [u8; 8] = [0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A];

/// Single-channel `[0.0, 1.0]` mask plane in Stage 0 oriented image coordinates.
#[derive(Debug, Clone)]
pub struct MaskPlane {
    pub width: usize,
    pub height: usize,
    pub data: Vec<f32>,
}

impl MaskPlane {
    pub fn from_gray_image(img: &GrayImage) -> Self {
        let width = img.width() as usize;
        let height = img.height() as usize;
        let data = img.as_raw().iter().map(|&v| f32::from(v) / 255.0).collect();
        Self {
            width,
            height,
            data,
        }
    }

    pub fn to_gray_image(&self) -> GrayImage {
        let raw: Vec<u8> = self
            .data
            .iter()
            .map(|&v| (v.clamp(0.0, 1.0) * 255.0 + 0.5) as u8)
            .collect();
        GrayImage::from_raw(self.width as u32, self.height as u32, raw)
            .unwrap_or_else(|| GrayImage::from_pixel(1, 1, Luma([0])))
    }

    /// Exact center-convention bilinear sample at normalized `(u, v) in [0, 1]^2`.
    /// Out-of-bounds `(u, v)` strictly returns `0.0` (matching `CONTRACTS.md` II.8).
    #[inline]
    pub fn sample_bilinear(&self, u: f32, v: f32) -> f32 {
        if self.width == 0
            || self.height == 0
            || !(0.0..=1.0).contains(&u)
            || !(0.0..=1.0).contains(&v)
        {
            return 0.0;
        }
        let fx = u * self.width as f32 - 0.5;
        let fy = v * self.height as f32 - 0.5;
        let max_x = (self.width - 1) as isize;
        let max_y = (self.height - 1) as isize;

        let x0 = fx.floor() as isize;
        let y0 = fy.floor() as isize;
        let tx = (fx - x0 as f32).clamp(0.0, 1.0);
        let ty = (fy - y0 as f32).clamp(0.0, 1.0);

        let sx0 = x0.clamp(0, max_x) as usize;
        let sx1 = (x0 + 1).clamp(0, max_x) as usize;
        let sy0 = y0.clamp(0, max_y) as usize;
        let sy1 = (y0 + 1).clamp(0, max_y) as usize;

        let v00 = self.data[sy0 * self.width + sx0];
        let v10 = self.data[sy0 * self.width + sx1];
        let v01 = self.data[sy1 * self.width + sx0];
        let v11 = self.data[sy1 * self.width + sx1];

        let top = v00 + (v10 - v00) * tx;
        let bot = v01 + (v11 - v01) * tx;
        top + (bot - top) * ty
    }

    /// 5-tap cross-feathered sample matching WebGL2 GLSL (`offset = feather * 0.012`).
    #[inline]
    pub fn sample_feathered(&self, u: f32, v: f32, feather: f32) -> f32 {
        if !(0.0..=1.0).contains(&u) || !(0.0..=1.0).contains(&v) {
            return 0.0;
        }
        let f = feather.clamp(0.0, 1.0);
        let center = self.sample_bilinear(u, v);
        if f < 1e-4 {
            return center;
        }
        let d = f * 0.012;
        let l = self.sample_bilinear((u - d).clamp(0.0, 1.0), v);
        let r = self.sample_bilinear((u + d).clamp(0.0, 1.0), v);
        let up = self.sample_bilinear(u, (v - d).clamp(0.0, 1.0));
        let dn = self.sample_bilinear(u, (v + d).clamp(0.0, 1.0));
        (center * 2.0 + l + r + up + dn) * (1.0 / 6.0)
    }
}

#[derive(Debug, Clone, Default)]
pub struct MaskSet {
    pub masks: BTreeMap<String, MaskPlane>,
}

impl MaskSet {
    pub fn get(&self, region: &str) -> Option<&MaskPlane> {
        self.masks.get(region)
    }

    pub fn load_from_dir(dir: &Path) -> Result<Self> {
        ensure!(
            dir.is_dir(),
            "E_IO: masks_dir does not exist or is not a directory: {}",
            dir.display()
        );
        let mut masks = BTreeMap::new();
        for region in VALID_REGIONS {
            let p = dir.join(format!("{region}.png"));
            if !p.exists() {
                continue;
            }
            ensure!(
                p.is_file(),
                "E_IO: Mask path is not a regular file: {}",
                p.display()
            );
            let meta = fs::metadata(&p)
                .with_context(|| format!("E_IO: Cannot stat mask {}", p.display()))?;
            ensure!(
                meta.len() >= 29 && meta.len() <= MAX_MASK_FILE_BYTES,
                "E_LIMIT: Mask {} size ({} bytes) is outside allowed bounds",
                p.display(),
                meta.len()
            );

            // Pre-decode PNG magic, IHDR dimensions, and readable color-type validation
            let mut hdr = [0u8; 29];
            fs::File::open(&p)
                .with_context(|| format!("E_IO: Cannot open mask {}", p.display()))?
                .read_exact(&mut hdr)
                .with_context(|| format!("E_DECODE: Mask {} header is truncated", p.display()))?;
            ensure!(
                hdr[0..8] == PNG_MAGIC,
                "E_DECODE: Mask {} does not have valid PNG signature",
                p.display()
            );
            ensure!(
                hdr[8..12] == [0, 0, 0, 13] && &hdr[12..16] == b"IHDR",
                "E_DECODE: Mask {} missing valid PNG IHDR chunk",
                p.display()
            );
            let w = u32::from_be_bytes([hdr[16], hdr[17], hdr[18], hdr[19]]);
            let h = u32::from_be_bytes([hdr[20], hdr[21], hdr[22], hdr[23]]);
            ensure!(
                w > 0 && h > 0 && w <= MAX_MASK_DIM && h <= MAX_MASK_DIM,
                "E_LIMIT: Mask {} dimensions {}x{} exceed {}px limit",
                p.display(),
                w,
                h,
                MAX_MASK_DIM
            );
            let bit_depth = hdr[24];
            let color_type = hdr[25];
            ensure!(
                matches!(bit_depth, 1 | 2 | 4 | 8 | 16) && matches!(color_type, 0 | 2 | 3 | 4 | 6),
                "E_DECODE: Mask {} has unsupported PNG bit_depth={bit_depth} color_type={color_type}",
                p.display()
            );

            let mut limits = Limits::default();
            limits.max_image_width = Some(MAX_MASK_DIM);
            limits.max_image_height = Some(MAX_MASK_DIM);
            limits.max_alloc = Some(32 * 1024 * 1024);

            let mut probe = ImageReader::open(&p)
                .with_context(|| format!("E_IO: Cannot open mask {}", p.display()))?
                .with_guessed_format()
                .context("E_DECODE: Cannot identify mask image format")?;
            if probe.format() != Some(ImageFormat::Png) {
                bail!("E_DECODE: Mask {} is not a PNG image", p.display());
            }
            probe.limits(limits.clone());
            let (rw, rh) = probe
                .into_dimensions()
                .with_context(|| format!("E_DECODE: Failed probing mask {}", p.display()))?;
            ensure!(
                rw == w && rh == h && rw > 0 && rh > 0 && rw <= MAX_MASK_DIM && rh <= MAX_MASK_DIM,
                "E_LIMIT: Mask {} dimensions {}x{} exceed {}px limit",
                p.display(),
                rw,
                rh,
                MAX_MASK_DIM
            );

            let mut decoder = ImageReader::open(&p)
                .with_context(|| format!("E_IO: Cannot open mask {}", p.display()))?;
            decoder.set_format(ImageFormat::Png);
            decoder.limits(limits);
            let gray = decoder
                .decode()
                .with_context(|| format!("E_DECODE: Failed decoding mask {}", p.display()))?
                .to_luma8();
            masks.insert(region.to_owned(), MaskPlane::from_gray_image(&gray));
        }
        Ok(Self { masks })
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RegionStats {
    pub id: String,
    pub area_pct: f64,
    pub confidence: f64,
    pub mean_luma: f64,
    pub clip_pct: f64,
    pub hue_deg: f64,
    pub chroma: f64,
    pub wb_bias: f64,
    pub mask_path: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RegionAfterStats {
    pub id: String,
    pub area_pct: f64,
    pub mean_luma: f64,
    pub clip_pct: f64,
    pub hue_deg: f64,
    pub chroma: f64,
    pub wb_bias: f64,
}

#[derive(Debug, Clone)]
pub struct ExtractedRegions {
    pub mask_set: MaskSet,
    pub stats: Vec<RegionStats>,
}

/// Pluggable semantic segmentation interface (v1.5 ONNX / BiRefNet / SAM-2 adapter hook).
pub trait MaskProvider: Send + Sync {
    fn name(&self) -> &'static str;
    fn extract_masks(&self, img: &RgbImage, masks_dir: Option<&Path>) -> Result<ExtractedRegions>;
}

#[derive(Debug, Default, Clone, Copy)]
pub struct BuiltinPerceptualMaskProvider;

impl MaskProvider for BuiltinPerceptualMaskProvider {
    fn name(&self) -> &'static str {
        "builtin_perceptual_guided_v1"
    }

    fn extract_masks(&self, img: &RgbImage, masks_dir: Option<&Path>) -> Result<ExtractedRegions> {
        let small = resize_long_edge(img, MASK_MAX_EDGE);
        let w = small.width() as usize;
        let h = small.height() as usize;
        let n = w * h;
        if n == 0 {
            return Ok(ExtractedRegions {
                mask_set: MaskSet::default(),
                stats: Vec::new(),
            });
        }

        let raw = small.as_raw();
        let mut guide_y = vec![0.0_f32; n];
        let mut ok_l = vec![0.0_f32; n];
        let mut ok_a = vec![0.0_f32; n];
        let mut ok_b = vec![0.0_f32; n];
        let mut hsv_h = vec![0.0_f32; n];
        let mut hsv_s = vec![0.0_f32; n];
        let mut is_clipped = vec![false; n];

        let mut eotf = [0.0_f32; 256];
        for (i, slot) in eotf.iter_mut().enumerate() {
            *slot = srgb_to_linear(i as f32 / 255.0);
        }

        for i in 0..n {
            let o = i * 3;
            let r8 = raw[o];
            let g8 = raw[o + 1];
            let b8 = raw[o + 2];
            is_clipped[i] = r8 >= 253 || g8 >= 253 || b8 >= 253;
            let rs = f32::from(r8) / 255.0;
            let gs = f32::from(g8) / 255.0;
            let bs = f32::from(b8) / 255.0;
            guide_y[i] = 0.2126 * rs + 0.7152 * gs + 0.0722 * bs;

            let lr = eotf[r8 as usize];
            let lg = eotf[g8 as usize];
            let lb = eotf[b8 as usize];
            let [l, a, b] = linear_rgb_to_oklab(lr, lg, lb);
            ok_l[i] = l;
            ok_a[i] = a;
            ok_b[i] = b;

            let (hh, hs, _) = linear_rgb_to_perceptual_hs(lr, lg, lb);
            hsv_h[i] = hh;
            hsv_s[i] = hs;
        }

        // Compute Sobel gradient magnitude on `guide_y` for texture / sharpness cues
        let mut grad = vec![0.0_f32; n];
        for y in 0..h {
            let ym1 = y.saturating_sub(1);
            let yp1 = (y + 1).min(h - 1);
            for x in 0..w {
                let xm1 = x.saturating_sub(1);
                let xp1 = (x + 1).min(w - 1);
                let gx =
                    (guide_y[ym1 * w + xp1] + 2.0 * guide_y[y * w + xp1] + guide_y[yp1 * w + xp1])
                        - (guide_y[ym1 * w + xm1]
                            + 2.0 * guide_y[y * w + xm1]
                            + guide_y[yp1 * w + xm1]);
                let gy =
                    (guide_y[yp1 * w + xm1] + 2.0 * guide_y[yp1 * w + x] + guide_y[yp1 * w + xp1])
                        - (guide_y[ym1 * w + xm1]
                            + 2.0 * guide_y[ym1 * w + x]
                            + guide_y[ym1 * w + xp1]);
                grad[y * w + x] = (gx * gx + gy * gy).sqrt() * 0.25;
            }
        }
        let grad_smooth = box_blur_2d(&grad, w, h, (w.max(h) / 40).clamp(2, 10));

        // Estimate border background median color in OKLab for Achanta-style foreground saliency
        let mut border_l = Vec::new();
        let mut border_a = Vec::new();
        let mut border_b = Vec::new();
        for x in 0..w {
            for y in [0, h.saturating_sub(1)] {
                let idx = y * w + x;
                border_l.push(ok_l[idx]);
                border_a.push(ok_a[idx]);
                border_b.push(ok_b[idx]);
            }
        }
        for y in 0..h {
            for x in [0, w.saturating_sub(1)] {
                let idx = y * w + x;
                border_l.push(ok_l[idx]);
                border_a.push(ok_a[idx]);
                border_b.push(ok_b[idx]);
            }
        }
        let bg_l = median_f32(&mut border_l);
        let bg_a = median_f32(&mut border_a);
        let bg_b = median_f32(&mut border_b);

        let mut p_sky = vec![0.0_f32; n];
        let mut p_skin = vec![0.0_f32; n];
        let mut p_foliage = vec![0.0_f32; n];
        let mut p_hi = vec![0.0_f32; n];
        let mut p_sh = vec![0.0_f32; n];

        let inv_w = 1.0 / (w as f32).max(1.0);
        let inv_h = 1.0 / (h as f32).max(1.0);

        for y in 0..h {
            let ny = (y as f32 + 0.5) * inv_h;
            for x in 0..w {
                let idx = y * w + x;
                let l = ok_l[idx];
                let a = ok_a[idx];
                let b = ok_b[idx];
                let chroma = a.hypot(b);
                let ok_hue = b.atan2(a).to_degrees().rem_euclid(360.0);
                let hh = hsv_h[idx];
                let hs = hsv_s[idx];
                let g = grad[idx];

                // 1. Sky prior: upper frame + smooth texture + blue/cyan OR bright overcast/sunset
                let pos_sky = 1.0 - smoothstep(0.32, 0.72, ny);
                let smooth_tex = 1.0 - smoothstep(0.035, 0.13, g);
                let blue_sky = (1.0 - smoothstep(18.0, 46.0, circular_diff_deg(hh, 212.0)))
                    * smoothstep(0.08, 0.24, hs)
                    * smoothstep(0.28, 0.52, l);
                let overcast_sky =
                    smoothstep(0.64, 0.84, l) * (1.0 - smoothstep(0.04, 0.11, chroma));
                let sunset_sky = (1.0 - smoothstep(0.22, 0.52, ny))
                    * smoothstep(0.45, 0.70, l)
                    * (1.0 - smoothstep(15.0, 42.0, circular_diff_deg(hh, 32.0)))
                    * smoothstep(0.10, 0.30, hs);
                p_sky[idx] = (pos_sky
                    * smooth_tex
                    * blue_sky.max(overcast_sky * 0.92).max(sunset_sky * 0.85))
                .clamp(0.0, 1.0);

                // 2. Skin prior: multicultural OKLab warm peach-brown locus
                let l_ok_w = smoothstep(0.24, 0.36, l) * (1.0 - smoothstep(0.84, 0.94, l));
                let a_ok_w = smoothstep(0.018, 0.035, a) * (1.0 - smoothstep(0.145, 0.185, a));
                let b_ok_w = smoothstep(0.014, 0.030, b) * (1.0 - smoothstep(0.135, 0.175, b));
                let c_ok_w =
                    smoothstep(0.026, 0.045, chroma) * (1.0 - smoothstep(0.17, 0.22, chroma));
                let hue_ok_w = 1.0 - smoothstep(16.0, 30.0, circular_diff_deg(ok_hue, 46.0));
                let tex_skin = 1.0 - smoothstep(0.10, 0.22, g);
                p_skin[idx] =
                    (l_ok_w * a_ok_w * b_ok_w * c_ok_w * hue_ok_w * tex_skin).clamp(0.0, 1.0);

                // 3. Foliage prior: natural greens / yellow-greens / deep pine
                let green_hue = 1.0 - smoothstep(32.0, 56.0, circular_diff_deg(hh, 118.0));
                let green_sat = smoothstep(0.10, 0.26, hs);
                let green_l = smoothstep(0.10, 0.22, l) * (1.0 - smoothstep(0.80, 0.92, l));
                let ok_green = 1.0 - smoothstep(-0.005, 0.025, a);
                p_foliage[idx] = (green_hue * green_sat * green_l * ok_green).clamp(0.0, 1.0);

                // 4. Highlights & Shadows tone zones
                p_hi[idx] = smoothstep(0.68, 0.90, l);
                p_sh[idx] = 1.0 - smoothstep(0.12, 0.34, l);
            }
        }

        // Top-down spatial coherence sweep for sky: suppress isolated blue blobs separated from top
        let mut sky_connected = p_sky.clone();
        for y in 1..h {
            for x in 0..w {
                let idx = y * w + x;
                let up = sky_connected[(y - 1) * w + x];
                let up_l = sky_connected[(y - 1) * w + x.saturating_sub(1)];
                let up_r = sky_connected[(y - 1) * w + (x + 1).min(w - 1)];
                let support = up.max(up_l).max(up_r);
                sky_connected[idx] = (p_sky[idx] * (0.30 + 0.70 * support)).clamp(0.0, 1.0);
            }
        }
        p_sky = sky_connected;

        // 5. Subject prior: border-contrast saliency + local sharpness + center Gaussian + skin boost - sky suppression
        let mut p_subject = vec![0.0_f32; n];
        for y in 0..h {
            let ny = (y as f32 + 0.5) * inv_h;
            for x in 0..w {
                let nx = (x as f32 + 0.5) * inv_w;
                let idx = y * w + x;
                let dl = ok_l[idx] - bg_l;
                let da = ok_a[idx] - bg_a;
                let db = ok_b[idx] - bg_b;
                let lab_dist = (dl * dl + 3.2 * da * da + 3.2 * db * db).sqrt();
                let sal_color = smoothstep(0.08, 0.38, lab_dist);
                let sal_sharp = smoothstep(0.015, 0.075, grad_smooth[idx]);
                let dx = (nx - 0.5) / 0.34;
                let dy = (ny - 0.52) / 0.38;
                let center_prior = (-0.5 * (dx * dx + dy * dy)).exp();

                let raw_subj = (0.42 * sal_color + 0.28 * sal_sharp + 0.30 * center_prior)
                    * (0.45 + 0.55 * center_prior)
                    + 0.45 * p_skin[idx];
                p_subject[idx] = (raw_subj * (1.0 - 0.90 * p_sky[idx])).clamp(0.0, 1.0);
            }
        }

        // O(N) Box Guided Filter refinement snapped to real luminance edges
        let radius = (w.max(h) / 48).clamp(4, 12);
        let q_sky = guided_filter_box(&guide_y, &p_sky, w, h, radius, 0.004);
        let q_skin = guided_filter_box(&guide_y, &p_skin, w, h, radius.min(8), 0.004);
        let q_foliage = guided_filter_box(&guide_y, &p_foliage, w, h, radius, 0.005);
        let q_subject = guided_filter_box(&guide_y, &p_subject, w, h, radius, 0.008);
        let q_background: Vec<f32> = q_subject
            .iter()
            .map(|&v| (1.0 - v).clamp(0.0, 1.0))
            .collect();
        let q_hi = guided_filter_box(&guide_y, &p_hi, w, h, radius, 0.012);
        let q_sh = guided_filter_box(&guide_y, &p_sh, w, h, radius, 0.012);

        let pairs: [(&str, Vec<f32>); 7] = [
            ("sky", q_sky),
            ("skin", q_skin),
            ("subject", q_subject),
            ("foliage", q_foliage),
            ("background", q_background),
            ("highlights_zone", q_hi),
            ("shadows_zone", q_sh),
        ];

        let mut mask_set = MaskSet::default();
        let mut stats = Vec::with_capacity(7);

        for (id, data) in pairs {
            let plane = MaskPlane {
                width: w,
                height: h,
                data,
            };
            let mask_path = if let Some(dir) = masks_dir {
                let p = dir.join(format!("{id}.png"));
                write_gray_png(&plane.to_gray_image(), &p)?;
                p.to_string_lossy().into_owned()
            } else {
                String::new()
            };

            let st = compute_stats_for_plane(
                id,
                &plane.data,
                &ok_l,
                &ok_a,
                &ok_b,
                &is_clipped,
                mask_path,
            );
            stats.push(st);
            mask_set.masks.insert(id.to_owned(), plane);
        }

        Ok(ExtractedRegions { mask_set, stats })
    }
}

/// Fast O(N) Box Guided Filter (He, Sun, Tang 2010) using separable running-sum box filters.
pub fn guided_filter_box(
    guide: &[f32],
    src: &[f32],
    w: usize,
    h: usize,
    radius: usize,
    eps: f32,
) -> Vec<f32> {
    let n = w * h;
    if n == 0 || guide.len() < n || src.len() < n {
        return vec![0.0; n];
    }
    let r = radius.max(1);
    let mean_i = box_blur_2d(guide, w, h, r);
    let mean_p = box_blur_2d(src, w, h, r);

    let mut ii = vec![0.0_f32; n];
    let mut ip = vec![0.0_f32; n];
    for idx in 0..n {
        ii[idx] = guide[idx] * guide[idx];
        ip[idx] = guide[idx] * src[idx];
    }
    let corr_i = box_blur_2d(&ii, w, h, r);
    let corr_ip = box_blur_2d(&ip, w, h, r);

    let mut a = vec![0.0_f32; n];
    let mut b = vec![0.0_f32; n];
    for idx in 0..n {
        let var_i = (corr_i[idx] - mean_i[idx] * mean_i[idx]).max(0.0);
        let cov_ip = corr_ip[idx] - mean_i[idx] * mean_p[idx];
        let ai = cov_ip / (var_i + eps);
        a[idx] = ai;
        b[idx] = mean_p[idx] - ai * mean_i[idx];
    }

    let mean_a = box_blur_2d(&a, w, h, r);
    let mean_b = box_blur_2d(&b, w, h, r);

    let mut out = vec![0.0_f32; n];
    for idx in 0..n {
        out[idx] = (mean_a[idx] * guide[idx] + mean_b[idx]).clamp(0.0, 1.0);
    }
    out
}

/// Strictly O(N) separable running-sum box filter (horizontal + vertical passes).
pub fn box_blur_2d(src: &[f32], w: usize, h: usize, radius: usize) -> Vec<f32> {
    let n = w * h;
    if n == 0 {
        return Vec::new();
    }
    let r = radius.max(1) as isize;
    let mut horiz = vec![0.0_f32; n];

    // Horizontal running sum using f64 accumulator for drift-free accuracy
    for y in 0..h {
        let row = y * w;
        let mut sum = 0.0_f64;
        let x_hi_init = (r as usize).min(w - 1);
        for x in 0..=x_hi_init {
            sum += f64::from(src[row + x]);
        }
        for x in 0..w {
            let lo = (x as isize - r).max(0) as usize;
            let hi = (x as isize + r).min((w - 1) as isize) as usize;
            let cnt = (hi - lo + 1) as f64;
            horiz[row + x] = (sum / cnt) as f32;

            let next_add = x as isize + r + 1;
            if next_add < w as isize {
                sum += f64::from(src[row + next_add as usize]);
            }
            let next_rem = x as isize - r;
            if next_rem >= 0 {
                sum -= f64::from(src[row + next_rem as usize]);
            }
        }
    }

    // Vertical running sum
    let mut out = vec![0.0_f32; n];
    for x in 0..w {
        let mut sum = 0.0_f64;
        let y_hi_init = (r as usize).min(h - 1);
        for y in 0..=y_hi_init {
            sum += f64::from(horiz[y * w + x]);
        }
        for y in 0..h {
            let lo = (y as isize - r).max(0) as usize;
            let hi = (y as isize + r).min((h - 1) as isize) as usize;
            let cnt = (hi - lo + 1) as f64;
            out[y * w + x] = (sum / cnt) as f32;

            let next_add = y as isize + r + 1;
            if next_add < h as isize {
                sum += f64::from(horiz[next_add as usize * w + x]);
            }
            let next_rem = y as isize - r;
            if next_rem >= 0 {
                sum -= f64::from(horiz[next_rem as usize * w + x]);
            }
        }
    }
    out
}

fn circular_diff_deg(a: f32, b: f32) -> f32 {
    let d = (a - b).abs();
    d.min(360.0 - d)
}

fn median_f32(vals: &mut [f32]) -> f32 {
    if vals.is_empty() {
        return 0.5;
    }
    let mid = vals.len() / 2;
    vals.select_nth_unstable_by(mid, |a, b| a.total_cmp(b));
    vals[mid]
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

fn round2(v: f64) -> f64 {
    (v * 100.0).round() / 100.0
}

fn compute_stats_for_plane(
    id: &str,
    mask: &[f32],
    ok_l: &[f32],
    ok_a: &[f32],
    ok_b: &[f32],
    clipped: &[bool],
    mask_path: String,
) -> RegionStats {
    let n = mask.len().max(1) as f64;
    let mut w_sum = 0.0_f64;
    let mut strong_count = 0.0_f64;
    let mut l_sum = 0.0_f64;
    let mut a_sum = 0.0_f64;
    let mut b_sum = 0.0_f64;
    let mut c_sum = 0.0_f64;
    let mut clip_w = 0.0_f64;

    for i in 0..mask.len() {
        let w = f64::from(mask[i]);
        if w < 1e-4 {
            continue;
        }
        w_sum += w;
        if w >= 0.55 {
            strong_count += 1.0;
        }
        l_sum += w * f64::from(ok_l[i]);
        let a = f64::from(ok_a[i]);
        let b = f64::from(ok_b[i]);
        a_sum += w * a;
        b_sum += w * b;
        c_sum += w * a.hypot(b);
        if clipped[i] {
            clip_w += w;
        }
    }

    let area_pct = (w_sum / n) * 100.0;
    if w_sum < 1e-6 {
        return RegionStats {
            id: id.to_owned(),
            area_pct: 0.0,
            confidence: 0.0,
            mean_luma: 0.0,
            clip_pct: 0.0,
            hue_deg: 0.0,
            chroma: 0.0,
            wb_bias: 0.0,
            mask_path,
        };
    }

    let mean_luma = l_sum / w_sum;
    let mean_a = a_sum / w_sum;
    let mean_b = b_sum / w_sum;
    let mean_chroma = c_sum / w_sum;
    let hue_deg = mean_b.atan2(mean_a).to_degrees().rem_euclid(360.0);
    let clip_pct = (clip_w / w_sum) * 100.0;
    let wb_bias = mean_b + 0.35 * mean_a;

    // Confidence reflects region presence + mask decisiveness (ratio of strong core pixels)
    let presence_factor = (area_pct / 4.0).clamp(0.0, 1.0);
    let decisiveness = (strong_count / w_sum.max(1.0)).clamp(0.0, 1.0);
    let confidence = (presence_factor * (0.45 + 0.55 * decisiveness)).clamp(0.0, 1.0);

    RegionStats {
        id: id.to_owned(),
        area_pct: round2(area_pct),
        confidence: round3(confidence),
        mean_luma: round3(mean_luma),
        clip_pct: round2(clip_pct),
        hue_deg: round2(hue_deg),
        chroma: round3(mean_chroma),
        wb_bias: round3(wb_bias),
        mask_path,
    }
}

/// Compute post-render per-region optical stats on Stage 14 sRGB `f32` output,
/// properly inverse-warping masks through `inv_geometry_uv`.
pub fn compute_region_after_stats(
    srgb_f32: &[f32],
    width: usize,
    height: usize,
    masks: &MaskSet,
    geom: &GeometryEdit,
    src_w: usize,
    src_h: usize,
) -> Vec<RegionAfterStats> {
    if masks.masks.is_empty() || width == 0 || height == 0 {
        return Vec::new();
    }
    let step = (width.max(height) / 256).max(1);
    let mut out = Vec::with_capacity(masks.masks.len());

    for (id, plane) in &masks.masks {
        let mut total_samples = 0.0_f64;
        let mut w_sum = 0.0_f64;
        let mut l_sum = 0.0_f64;
        let mut a_sum = 0.0_f64;
        let mut b_sum = 0.0_f64;
        let mut c_sum = 0.0_f64;
        let mut clip_w = 0.0_f64;

        for y in (0..height).step_by(step) {
            let v_out = (y as f32 + 0.5) / (height as f32);
            for x in (0..width).step_by(step) {
                total_samples += 1.0;
                let u_out = (x as f32 + 0.5) / (width as f32);
                let (su, sv) = inv_geometry_uv(u_out, v_out, src_w, src_h, geom);
                let w = f64::from(plane.sample_bilinear(su, sv));
                if w < 1e-4 {
                    continue;
                }
                let o = (y * width + x) * 3;
                let sr = srgb_f32[o];
                let sg = srgb_f32[o + 1];
                let sb = srgb_f32[o + 2];
                if sr >= 0.992 || sg >= 0.992 || sb >= 0.992 {
                    clip_w += w;
                }
                let lr = srgb_to_linear_ext(sr);
                let lg = srgb_to_linear_ext(sg);
                let lb = srgb_to_linear_ext(sb);
                let [ol, oa, ob] = linear_rgb_to_oklab(lr, lg, lb);
                w_sum += w;
                l_sum += w * f64::from(ol);
                a_sum += w * f64::from(oa);
                b_sum += w * f64::from(ob);
                c_sum += w * f64::from(oa.hypot(ob));
            }
        }

        let area_pct = if total_samples > 0.0 {
            (w_sum / total_samples) * 100.0
        } else {
            0.0
        };
        if w_sum < 1e-6 {
            out.push(RegionAfterStats {
                id: id.clone(),
                area_pct: 0.0,
                mean_luma: 0.0,
                clip_pct: 0.0,
                hue_deg: 0.0,
                chroma: 0.0,
                wb_bias: 0.0,
            });
            continue;
        }
        let ma = a_sum / w_sum;
        let mb = b_sum / w_sum;
        out.push(RegionAfterStats {
            id: id.clone(),
            area_pct: round2(area_pct),
            mean_luma: round3(l_sum / w_sum),
            clip_pct: round2((clip_w / w_sum) * 100.0),
            hue_deg: round2(mb.atan2(ma).to_degrees().rem_euclid(360.0)),
            chroma: round3(c_sum / w_sum),
            wb_bias: round3(mb + 0.35 * ma),
        });
    }

    // Keep reference helper live
    let _ = luma_709(0.0, 0.0, 0.0);
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::Rgb;

    #[test]
    fn perceptual_segmentation_detects_sky_skin_foliage_and_writes_512_pngs() {
        // Synthetic 160x120 scene: top 1/3 blue sky, center peach skin patch, bottom-right green foliage
        let img = RgbImage::from_fn(160, 120, |x, y| {
            if y < 40 {
                Rgb([95, 160, 235]) // sky
            } else if (55..105).contains(&x) && (48..92).contains(&y) {
                Rgb([212, 165, 138]) // warm human skin
            } else if x >= 110 && y >= 50 {
                Rgb([52, 138, 60]) // foliage
            } else {
                Rgb([50, 50, 55]) // dark background
            }
        });

        let dir = tempfile::tempdir().unwrap();
        let provider = BuiltinPerceptualMaskProvider;
        let res = provider.extract_masks(&img, Some(dir.path())).unwrap();
        assert_eq!(res.stats.len(), 7);

        let sky = res.stats.iter().find(|s| s.id == "sky").unwrap();
        let skin = res.stats.iter().find(|s| s.id == "skin").unwrap();
        let foliage = res.stats.iter().find(|s| s.id == "foliage").unwrap();
        assert!(sky.area_pct > 15.0, "sky area too low: {}", sky.area_pct);
        assert!(skin.area_pct > 5.0, "skin area too low: {}", skin.area_pct);
        assert!(
            foliage.area_pct > 5.0,
            "foliage area too low: {}",
            foliage.area_pct
        );

        // Verify all 7 R8 mask PNGs exist and reload identically
        for region in VALID_REGIONS {
            assert!(dir.path().join(format!("{region}.png")).is_file());
        }
        let reloaded = MaskSet::load_from_dir(dir.path()).unwrap();
        assert_eq!(reloaded.masks.len(), 7);
    }

    #[test]
    fn guided_filter_preserves_sharp_step_edge() {
        let w = 64;
        let h = 64;
        let mut guide = vec![0.1_f32; w * h];
        let mut src = vec![0.0_f32; w * h];
        for y in 0..h {
            for x in 0..w {
                if x >= 32 {
                    guide[y * w + x] = 0.9;
                    src[y * w + x] = 1.0;
                }
            }
        }
        let q = guided_filter_box(&guide, &src, w, h, 4, 0.002);
        assert!(q[32 * w + 30] < 0.08);
        assert!(q[32 * w + 33] > 0.92);
    }

    #[test]
    fn mask_set_load_rejects_missing_dir_non_png_and_oversized_dimensions() {
        let dir = tempfile::tempdir().unwrap();
        let missing = dir.path().join("does_not_exist");
        let err = MaskSet::load_from_dir(&missing).unwrap_err();
        assert!(err.to_string().contains("E_IO"), "unexpected err: {err}");

        // Non-PNG content named sky.png must fail with E_DECODE
        let bad_dir = dir.path().join("bad_magic");
        fs::create_dir_all(&bad_dir).unwrap();
        fs::write(
            bad_dir.join("sky.png"),
            b"not a valid png payload at all!!!!!!!!",
        )
        .unwrap();
        let err_magic = MaskSet::load_from_dir(&bad_dir).unwrap_err();
        assert!(
            err_magic.to_string().contains("E_DECODE"),
            "unexpected err: {err_magic}"
        );

        // Oversized 4096x4096 PNG header must fail BEFORE decode with E_LIMIT
        let big_dir = dir.path().join("oversized");
        fs::create_dir_all(&big_dir).unwrap();
        let mut fake_png = Vec::new();
        fake_png.extend_from_slice(&PNG_MAGIC);
        fake_png.extend_from_slice(&13u32.to_be_bytes());
        fake_png.extend_from_slice(b"IHDR");
        fake_png.extend_from_slice(&4096u32.to_be_bytes());
        fake_png.extend_from_slice(&4096u32.to_be_bytes());
        fake_png.extend_from_slice(&[8, 0, 0, 0, 0]);
        fake_png.extend_from_slice(&[0u8; 4]); // placeholder CRC
        fs::write(big_dir.join("sky.png"), &fake_png).unwrap();
        let err_big = MaskSet::load_from_dir(&big_dir).unwrap_err();
        assert!(
            err_big.to_string().contains("E_LIMIT"),
            "unexpected err: {err_big}"
        );
    }
}
