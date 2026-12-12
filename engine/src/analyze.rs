//! Unified 640px optical diagnostics (OKLab percentiles, Haar HH1 MAD noise,
//! dual-channel 2D FFT FFCC Auto-WB with Planckian prior, LSD + Modulo 90° Auto-Level)
//! and deterministic anti-overflow baseline solver (`solve_baseline` -> `EditRecipe v2`).

use std::{collections::VecDeque, f64::consts::PI};

use image::RgbImage;
use serde::{Deserialize, Serialize};

use crate::{
    icc::srgb_to_linear,
    io_safe::{resize_long_edge, ExifInfo},
    pipeline::linear_rgb_to_oklab,
    recipe::{ColorEdit, DetailEdit, EditRecipe, PresenceEdit, ToneEdit, WhiteBalanceEdit},
};

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct OklabPercentiles {
    pub p05: f64,
    pub p5: f64,
    pub p25: f64,
    pub p50: f64,
    pub p75: f64,
    pub p95: f64,
    pub p995: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AutoWbEstimate {
    pub temp: f64,
    pub tint: f64,
    pub illuminant_uv: [f64; 2],
    pub confidence: f64,
    pub ambient_protected: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AutoLevelEstimate {
    pub angle_deg: f64,
    pub confidence: f64,
    pub inlier_segments: usize,
    pub total_segments: usize,
    pub applied: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct OpticalAnalysis {
    pub analyzed_width: u32,
    pub analyzed_height: u32,
    pub oklab_percentiles: OklabPercentiles,
    pub mean_luma: f64,
    pub center_luma: f64,
    pub mean_chroma: f64,
    pub shadow_clip_ratio: f64,
    pub highlight_clip_ratio: f64,
    pub max_rgb_p95: f64,
    pub max_rgb_p99: f64,
    pub min_rgb_p05: f64,
    pub dark_fraction: f64,
    pub shadow_entropy: f64,
    pub skin_ratio: f64,
    pub is_night_scene: bool,
    pub sigma_luma: f64,
    pub sigma_chroma: f64,
    pub exif_iso: Option<f64>,
    pub effective_iso: f64,
    pub auto_level: AutoLevelEstimate,
    pub auto_wb: AutoWbEstimate,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(rename_all = "snake_case")]
pub enum BaselineStyle {
    #[default]
    Natural,
    Vivid,
    Portrait,
}

impl BaselineStyle {
    pub fn parse(raw: Option<&str>) -> Self {
        match raw
            .map(str::trim)
            .unwrap_or("natural")
            .to_ascii_lowercase()
            .as_str()
        {
            "vivid" => Self::Vivid,
            "portrait" => Self::Portrait,
            _ => Self::Natural,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BaselineSolution {
    pub recipe: EditRecipe,
    pub applied_actions: Vec<String>,
    pub analysis: OpticalAnalysis,
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

fn round4(v: f64) -> f64 {
    (v * 10_000.0).round() / 10_000.0
}

/// Robust noise standard deviation via 2D Haar wavelet HH1 diagonal detail subband MAD:
/// `sigma = median(|HH1|) / 0.6745` (Donoho-Johnstone estimator).
pub fn haar_hh1_mad_sigma(plane: &[f32], w: usize, h: usize) -> f64 {
    if w < 4 || h < 4 || plane.len() < w * h {
        return 0.0;
    }
    let hw = w / 2;
    let hh = h / 2;
    let mut coeffs = Vec::with_capacity(hw * hh);
    for by in 0..hh {
        let r0 = (by * 2) * w;
        let r1 = r0 + w;
        for bx in 0..hw {
            let x0 = bx * 2;
            let a = plane[r0 + x0];
            let b = plane[r0 + x0 + 1];
            let c = plane[r1 + x0];
            let d = plane[r1 + x0 + 1];
            coeffs.push(((a - b - c + d) * 0.5).abs());
        }
    }
    if coeffs.is_empty() {
        return 0.0;
    }
    let mid = coeffs.len() / 2;
    coeffs.select_nth_unstable_by(mid, |x, y| x.total_cmp(y));
    f64::from(coeffs[mid]) / 0.6745
}

fn percentile_from_hist(hist: &[u64], total: u64, frac: f64) -> f64 {
    if total == 0 || hist.is_empty() {
        return 0.0;
    }
    let target = ((total as f64) * frac.clamp(0.0, 1.0)).ceil() as u64;
    let mut acc = 0u64;
    let last = (hist.len() - 1) as f64;
    for (idx, &count) in hist.iter().enumerate() {
        acc += count;
        if acc >= target {
            return (idx as f64) / last;
        }
    }
    1.0
}

/// Exact closed-form inverse of `pipeline::wb_linear_gains` mapping linear RGB gains
/// `(g_r, g_g, g_b)` to `(temp, tint)`.
pub fn linear_gains_to_wb(g_r: f64, g_g: f64, g_b: f64) -> (f64, f64) {
    let gr = g_r.max(1e-4);
    let gg = g_g.max(1e-4);
    let gb = g_b.max(1e-4);

    let warm = ((gr / gb).log2() / 1.10).clamp(-1.35, 1.35);
    let tint_norm = ((((gr * gb).sqrt() / gg).log2() + 0.03 * warm) / 0.56).clamp(-1.0, 1.0);

    let mired_ref = 1_000_000.0 / 5500.0;
    let mired_cur = (mired_ref - warm * 140.0).clamp(1_000_000.0 / 15_000.0, 1_000_000.0 / 2000.0);
    let temp = (1_000_000.0 / mired_cur).clamp(2000.0, 15_000.0);
    let tint = (tint_norm * 150.0).clamp(-150.0, 150.0);
    ((temp / 10.0).round() * 10.0, tint.round())
}

// --- Dual-Channel 2D FFT Fast Fourier Color Constancy (FFCC) ---

const FFCC_GRID: usize = 64;
const UV_MIN: f64 = -1.6;
const UV_MAX: f64 = 1.6;
const UV_STEP: f64 = (UV_MAX - UV_MIN) / (FFCC_GRID as f64);

#[derive(Clone, Copy, Default)]
struct C64 {
    re: f64,
    im: f64,
}

impl C64 {
    #[inline]
    fn new(re: f64, im: f64) -> Self {
        Self { re, im }
    }
    #[inline]
    fn add(self, o: Self) -> Self {
        Self::new(self.re + o.re, self.im + o.im)
    }
    #[inline]
    fn sub(self, o: Self) -> Self {
        Self::new(self.re - o.re, self.im - o.im)
    }
    #[inline]
    fn mul(self, o: Self) -> Self {
        Self::new(
            self.re * o.re - self.im * o.im,
            self.re * o.im + self.im * o.re,
        )
    }
}

fn fft_1d(buf: &mut [C64], inverse: bool) {
    let n = buf.len();
    let mut j = 0usize;
    for i in 1..n {
        let mut bit = n >> 1;
        while (j & bit) != 0 {
            j ^= bit;
            bit >>= 1;
        }
        j ^= bit;
        if i < j {
            buf.swap(i, j);
        }
    }
    let sign = if inverse { 1.0 } else { -1.0 };
    let mut len = 2;
    while len <= n {
        let ang = sign * 2.0 * PI / (len as f64);
        let wlen = C64::new(ang.cos(), ang.sin());
        let half = len / 2;
        for chunk in buf.chunks_exact_mut(len) {
            let mut w = C64::new(1.0, 0.0);
            for k in 0..half {
                let u = chunk[k];
                let v = chunk[k + half].mul(w);
                chunk[k] = u.add(v);
                chunk[k + half] = u.sub(v);
                w = w.mul(wlen);
            }
        }
        len <<= 1;
    }
    if inverse {
        let inv_n = 1.0 / (n as f64);
        for c in buf.iter_mut() {
            c.re *= inv_n;
            c.im *= inv_n;
        }
    }
}

fn fft_2d(grid: &mut [C64], inverse: bool) {
    for row in grid.as_chunks_mut::<FFCC_GRID>().0 {
        fft_1d(row, inverse);
    }
    let mut col = [C64::default(); FFCC_GRID];
    for x in 0..FFCC_GRID {
        for y in 0..FFCC_GRID {
            col[y] = grid[y * FFCC_GRID + x];
        }
        fft_1d(&mut col, inverse);
        for y in 0..FFCC_GRID {
            grid[y * FFCC_GRID + x] = col[y];
        }
    }
}

pub fn estimate_auto_wb_ffcc(linear_rgb: &[f32], w: usize, h: usize) -> AutoWbEstimate {
    if w < 8 || h < 8 || linear_rgb.len() < w * h * 3 {
        return AutoWbEstimate {
            temp: 5500.0,
            tint: 0.0,
            illuminant_uv: [0.0, 0.0],
            confidence: 0.0,
            ambient_protected: false,
        };
    }

    let mut h_pix = vec![C64::default(); FFCC_GRID * FFCC_GRID];
    let mut h_edge = vec![C64::default(); FFCC_GRID * FFCC_GRID];
    let mut pix_total = 0.0_f64;
    let mut edge_total = 0.0_f64;

    for y in 1..h - 1 {
        for x in 1..w - 1 {
            let o = (y * w + x) * 3;
            let r = f64::from(linear_rgb[o]);
            let g = f64::from(linear_rgb[o + 1]);
            let b = f64::from(linear_rgb[o + 2]);
            let max_c = r.max(g).max(b);
            let min_c = r.min(g).min(b);
            if max_c > 0.94 || min_c < 0.004 {
                continue;
            }
            let lum = 0.2126 * r + 0.7152 * g + 0.0722 * b;
            if lum < 0.015 {
                continue;
            }
            let u = (g / r).ln();
            let v = (g / b).ln();
            if !(UV_MIN..UV_MAX).contains(&u) || !(UV_MIN..UV_MAX).contains(&v) {
                continue;
            }
            let iu = (((u - UV_MIN) / UV_STEP) as usize).min(FFCC_GRID - 1);
            let iv = (((v - UV_MIN) / UV_STEP) as usize).min(FFCC_GRID - 1);
            let idx = iv * FFCC_GRID + iu;
            let w_pix = lum.sqrt() * (-(u * u + v * v) * 0.45).exp();
            h_pix[idx].re += w_pix;
            pix_total += w_pix;

            let or_x = (y * w + x + 1) * 3;
            let ol_x = (y * w + x - 1) * 3;
            let od_y = ((y + 1) * w + x) * 3;
            let ou_y = ((y - 1) * w + x) * 3;
            let dr = (f64::from(linear_rgb[or_x]) - f64::from(linear_rgb[ol_x]))
                .hypot(f64::from(linear_rgb[od_y]) - f64::from(linear_rgb[ou_y]));
            let dg = (f64::from(linear_rgb[or_x + 1]) - f64::from(linear_rgb[ol_x + 1]))
                .hypot(f64::from(linear_rgb[od_y + 1]) - f64::from(linear_rgb[ou_y + 1]));
            let db = (f64::from(linear_rgb[or_x + 2]) - f64::from(linear_rgb[ol_x + 2]))
                .hypot(f64::from(linear_rgb[od_y + 2]) - f64::from(linear_rgb[ou_y + 2]));
            if dr > 0.008 && dg > 0.008 && db > 0.008 {
                let eu = (dg / dr).ln();
                let ev = (dg / db).ln();
                if (UV_MIN..UV_MAX).contains(&eu) && (UV_MIN..UV_MAX).contains(&ev) {
                    let eiu = (((eu - UV_MIN) / UV_STEP) as usize).min(FFCC_GRID - 1);
                    let eiv = (((ev - UV_MIN) / UV_STEP) as usize).min(FFCC_GRID - 1);
                    let w_e = (dr + dg + db) * 0.333;
                    h_edge[eiv * FFCC_GRID + eiu].re += w_e;
                    edge_total += w_e;
                }
            }
        }
    }

    if pix_total < 1e-6 {
        return AutoWbEstimate {
            temp: 5500.0,
            tint: 0.0,
            illuminant_uv: [0.0, 0.0],
            confidence: 0.0,
            ambient_protected: false,
        };
    }

    for c in &mut h_pix {
        c.re /= pix_total;
    }
    if edge_total > 1e-6 {
        for c in &mut h_edge {
            c.re /= edge_total;
        }
    }

    let mut k_pix = vec![C64::default(); FFCC_GRID * FFCC_GRID];
    let mut k_edge = vec![C64::default(); FFCC_GRID * FFCC_GRID];
    let sigma0 = 0.22_f64;
    let sigma1 = 0.14_f64;
    for iv in 0..FFCC_GRID {
        let dv = if iv <= FFCC_GRID / 2 {
            iv as f64 * UV_STEP
        } else {
            (iv as isize - FFCC_GRID as isize) as f64 * UV_STEP
        };
        for iu in 0..FFCC_GRID {
            let du = if iu <= FFCC_GRID / 2 {
                iu as f64 * UV_STEP
            } else {
                (iu as isize - FFCC_GRID as isize) as f64 * UV_STEP
            };
            let d2 = du * du + dv * dv;
            k_pix[iv * FFCC_GRID + iu].re = 0.55 * (-d2 / (2.0 * sigma0 * sigma0)).exp();
            k_edge[iv * FFCC_GRID + iu].re = 0.45 * (-d2 / (2.0 * sigma1 * sigma1)).exp();
        }
    }

    fft_2d(&mut h_pix, false);
    fft_2d(&mut k_pix, false);
    fft_2d(&mut h_edge, false);
    fft_2d(&mut k_edge, false);

    let mut resp = vec![C64::default(); FFCC_GRID * FFCC_GRID];
    for i in 0..FFCC_GRID * FFCC_GRID {
        resp[i] = h_pix[i].mul(k_pix[i]).add(h_edge[i].mul(k_edge[i]));
    }
    fft_2d(&mut resp, true);

    let mut logits = vec![f64::NEG_INFINITY; FFCC_GRID * FFCC_GRID];
    let mut max_logit = f64::NEG_INFINITY;
    for iv in 0..FFCC_GRID {
        let v = UV_MIN + (iv as f64 + 0.5) * UV_STEP;
        for iu in 0..FFCC_GRID {
            let u = UV_MIN + (iu as f64 + 0.5) * UV_STEP;
            let idx = iv * FFCC_GRID + iu;
            let tint_dev = (u + v) * std::f64::consts::FRAC_1_SQRT_2;
            let temp_dev = (v - u) * std::f64::consts::FRAC_1_SQRT_2;
            let prior = -(tint_dev * tint_dev) / (2.0 * 0.18 * 0.18)
                - (temp_dev * temp_dev) / (2.0 * 0.75 * 0.75);
            let score = resp[idx].re * 18.0 + prior;
            logits[idx] = score;
            if score > max_logit {
                max_logit = score;
            }
        }
    }

    let mut p_sum = 0.0_f64;
    let mut u_exp = 0.0_f64;
    let mut v_exp = 0.0_f64;
    let mut max_p = 0.0_f64;
    for iv in 0..FFCC_GRID {
        let v = UV_MIN + (iv as f64 + 0.5) * UV_STEP;
        for iu in 0..FFCC_GRID {
            let u = UV_MIN + (iu as f64 + 0.5) * UV_STEP;
            let p = (logits[iv * FFCC_GRID + iu] - max_logit).exp();
            p_sum += p;
            u_exp += p * u;
            v_exp += p * v;
            if p > max_p {
                max_p = p;
            }
        }
    }
    let u_star = u_exp / p_sum.max(1e-9);
    let v_star = v_exp / p_sum.max(1e-9);
    let peak_prob = (max_p / p_sum.max(1e-9)).clamp(0.0, 1.0);
    let confidence = ((peak_prob * 14.0).sqrt()).clamp(0.15, 0.98);

    let is_warm_ambiance = u_star < -0.18 && v_star > 0.18;
    let damp = if is_warm_ambiance { 0.68 } else { 0.92 };
    let gain_r = (u_star * damp).exp();
    let gain_b = (v_star * damp).exp();
    let (temp, tint) = linear_gains_to_wb(gain_r, 1.0, gain_b);

    AutoWbEstimate {
        temp,
        tint,
        illuminant_uv: [round3(u_star), round3(v_star)],
        confidence: round3(confidence),
        ambient_protected: is_warm_ambiance,
    }
}

// --- LSD + Modulo-90° KDE + Huber Auto-Level ---

struct LineSegment {
    folded_deg: f64,
    length: f64,
    weight: f64,
}

fn fold_mod_90(deg: f64) -> f64 {
    let mut a = ((deg + 45.0).rem_euclid(90.0)) - 45.0;
    if a >= 45.0 {
        a -= 90.0;
    }
    a
}

fn undirected_angle_diff_deg(a: f64, b: f64) -> f64 {
    let d = (a - b).rem_euclid(180.0);
    d.min(180.0 - d)
}

fn signed_diff_mod_90(a: f64, b: f64) -> f64 {
    fold_mod_90(a - b)
}

pub fn estimate_auto_level(luma: &[f32], w: usize, h: usize) -> AutoLevelEstimate {
    if w < 32 || h < 32 || luma.len() < w * h {
        return AutoLevelEstimate {
            angle_deg: 0.0,
            confidence: 0.0,
            inlier_segments: 0,
            total_segments: 0,
            applied: false,
            reason: Some("图像尺寸过小，跳过自动调平".to_owned()),
        };
    }

    let mut tmp = vec![0.0_f32; w * h];
    for y in 0..h {
        let row = y * w;
        for x in 2..w - 2 {
            tmp[row + x] = (luma[row + x - 2]
                + 4.0 * luma[row + x - 1]
                + 6.0 * luma[row + x]
                + 4.0 * luma[row + x + 1]
                + luma[row + x + 2])
                * (1.0 / 16.0);
        }
    }
    let mut smooth = vec![0.0_f32; w * h];
    for y in 2..h - 2 {
        let r_m2 = (y - 2) * w;
        let r_m1 = (y - 1) * w;
        let r0 = y * w;
        let r_p1 = (y + 1) * w;
        let r_p2 = (y + 2) * w;
        for x in 2..w - 2 {
            smooth[r0 + x] = (tmp[r_m2 + x]
                + 4.0 * tmp[r_m1 + x]
                + 6.0 * tmp[r0 + x]
                + 4.0 * tmp[r_p1 + x]
                + tmp[r_p2 + x])
                * (1.0 / 16.0);
        }
    }

    let mut mag = vec![0.0_f32; w * h];
    let mut tangent_deg = vec![0.0_f32; w * h];
    let mut mag_sum = 0.0_f64;
    let mut mag_sq_sum = 0.0_f64;
    let mut interior = 0usize;

    for y in 4..h - 4 {
        let r0 = (y - 1) * w;
        let r1 = y * w;
        let r2 = (y + 1) * w;
        for x in 4..w - 4 {
            let gx = (3.0 * smooth[r0 + x + 1]
                + 10.0 * smooth[r1 + x + 1]
                + 3.0 * smooth[r2 + x + 1])
                - (3.0 * smooth[r0 + x - 1] + 10.0 * smooth[r1 + x - 1] + 3.0 * smooth[r2 + x - 1]);
            let gy = (3.0 * smooth[r2 + x - 1] + 10.0 * smooth[r2 + x] + 3.0 * smooth[r2 + x + 1])
                - (3.0 * smooth[r0 + x - 1] + 10.0 * smooth[r0 + x] + 3.0 * smooth[r0 + x + 1]);
            let m = (gx * gx + gy * gy).sqrt() * (1.0 / 32.0);
            let idx = r1 + x;
            mag[idx] = m;
            if m > 1e-4 {
                let mut ang = (-gx).atan2(gy).to_degrees();
                if ang < -90.0 {
                    ang += 180.0;
                } else if ang >= 90.0 {
                    ang -= 180.0;
                }
                tangent_deg[idx] = ang;
            }
            mag_sum += f64::from(m);
            mag_sq_sum += f64::from(m) * f64::from(m);
            interior += 1;
        }
    }

    if interior == 0 {
        return AutoLevelEstimate {
            angle_deg: 0.0,
            confidence: 0.0,
            inlier_segments: 0,
            total_segments: 0,
            applied: false,
            reason: Some("未检测到清晰参考线".to_owned()),
        };
    }

    let mean = mag_sum / interior as f64;
    let std = (mag_sq_sum / interior as f64 - mean * mean).max(0.0).sqrt();
    let grad_thresh = (mean + 1.2 * std).max(0.032) as f32;

    let mut seeds: Vec<(usize, f32)> = Vec::new();
    for y in 4..h - 4 {
        let row = y * w;
        for x in 4..w - 4 {
            let m = mag[row + x];
            if m >= grad_thresh {
                seeds.push((row + x, m));
            }
        }
    }
    seeds.sort_unstable_by(|a, b| b.1.total_cmp(&a.1));

    let min_seg_len = (w.min(h) as f64 * 0.06).max(16.0);
    let mut visited = vec![false; w * h];
    let mut queue = VecDeque::new();
    let mut segments: Vec<LineSegment> = Vec::new();
    let mut region_pts: Vec<(f64, f64, f64)> = Vec::new();

    for (seed_idx, _) in seeds {
        if visited[seed_idx] {
            continue;
        }
        let seed_ang = f64::from(tangent_deg[seed_idx]);
        visited[seed_idx] = true;
        queue.clear();
        queue.push_back(seed_idx);
        region_pts.clear();

        let mut cos2_sum = (2.0 * seed_ang.to_radians()).cos() * f64::from(mag[seed_idx]);
        let mut sin2_sum = (2.0 * seed_ang.to_radians()).sin() * f64::from(mag[seed_idx]);

        while let Some(idx) = queue.pop_front() {
            let x = idx % w;
            let y = idx / w;
            let m = f64::from(mag[idx]);
            region_pts.push((x as f64, y as f64, m));
            let reg_ang = 0.5 * sin2_sum.atan2(cos2_sum).to_degrees();
            if x <= 1 || y <= 1 || x >= w - 2 || y >= h - 2 {
                continue;
            }
            for dy in -1_isize..=1 {
                for dx in -1_isize..=1 {
                    if dx == 0 && dy == 0 {
                        continue;
                    }
                    let nidx = ((y as isize + dy) as usize) * w + (x as isize + dx) as usize;
                    if visited[nidx] || mag[nidx] < grad_thresh * 0.65 {
                        continue;
                    }
                    let nang = f64::from(tangent_deg[nidx]);
                    if undirected_angle_diff_deg(nang, reg_ang) <= 22.5 {
                        visited[nidx] = true;
                        let nm = f64::from(mag[nidx]);
                        cos2_sum += (2.0 * nang.to_radians()).cos() * nm;
                        sin2_sum += (2.0 * nang.to_radians()).sin() * nm;
                        queue.push_back(nidx);
                    }
                }
            }
        }

        if region_pts.len() < 12 {
            continue;
        }

        let mut w_sum = 0.0_f64;
        let mut mx = 0.0_f64;
        let mut my = 0.0_f64;
        for &(px, py, pw) in &region_pts {
            w_sum += pw;
            mx += px * pw;
            my += py * pw;
        }
        if w_sum <= 1e-9 {
            continue;
        }
        mx /= w_sum;
        my /= w_sum;

        let mut cxx = 0.0_f64;
        let mut cyy = 0.0_f64;
        let mut cxy = 0.0_f64;
        for &(px, py, pw) in &region_pts {
            let dx = px - mx;
            let dy = py - my;
            cxx += pw * dx * dx;
            cyy += pw * dy * dy;
            cxy += pw * dx * dy;
        }
        cxx /= w_sum;
        cyy /= w_sum;
        cxy /= w_sum;

        let trace = cxx + cyy;
        let det_term = ((cxx - cyy) * (cxx - cyy) + 4.0 * cxy * cxy).sqrt();
        let lambda1 = 0.5 * (trace + det_term);
        let lambda2 = 0.5 * (trace - det_term).max(0.0);
        let std1 = lambda1.max(0.0).sqrt();
        let std2 = lambda2.max(1e-6).sqrt();
        let seg_len = std1 * 3.464;
        if seg_len < min_seg_len || (std1 / std2) < 4.2 {
            continue;
        }
        let pca_deg = 0.5 * (2.0 * cxy).atan2(cxx - cyy).to_degrees();
        let folded = fold_mod_90(pca_deg);
        let avg_mag = w_sum / region_pts.len() as f64;
        segments.push(LineSegment {
            folded_deg: folded,
            length: seg_len,
            weight: seg_len * seg_len.sqrt() * avg_mag,
        });
    }

    if segments.is_empty() {
        return AutoLevelEstimate {
            angle_deg: 0.0,
            confidence: 0.0,
            inlier_segments: 0,
            total_segments: 0,
            applied: false,
            reason: Some("未检测到清晰水平或垂直参考线".to_owned()),
        };
    }

    let sigma = 0.75_f64;
    let inv_2s2 = 1.0 / (2.0 * sigma * sigma);
    let total_weight: f64 = segments.iter().map(|s| s.weight).sum();
    let mut best_peak = 0.0_f64;
    let mut best_score = 0.0_f64;
    for step_i in -150_i32..=150 {
        let cand = f64::from(step_i) * 0.1;
        let mut score = 0.0_f64;
        for seg in &segments {
            let d = signed_diff_mod_90(seg.folded_deg, cand);
            if d.abs() <= 4.0 {
                score += seg.weight * (-d * d * inv_2s2).exp();
            }
        }
        if score > best_score {
            best_score = score;
            best_peak = cand;
        }
    }

    let mut refined = best_peak;
    for _ in 0..3 {
        let mut num = 0.0_f64;
        let mut den = 0.0_f64;
        for seg in &segments {
            let d = signed_diff_mod_90(seg.folded_deg, refined);
            if d.abs() <= 1.6 {
                let huber = 1.0 / (1.0 + (d / 0.5).powi(2));
                let w_eff = seg.weight * huber;
                num += w_eff * d;
                den += w_eff;
            }
        }
        if den > 1e-9 {
            refined += num / den;
        }
    }

    let mut inlier_count = 0usize;
    let mut inlier_weight = 0.0_f64;
    let mut inlier_len = 0.0_f64;
    for seg in &segments {
        if signed_diff_mod_90(seg.folded_deg, refined).abs() <= 1.5 {
            inlier_count += 1;
            inlier_weight += seg.weight;
            inlier_len += seg.length;
        }
    }

    let dominance = (inlier_weight / total_weight.max(1e-9)).clamp(0.0, 1.0);
    let coverage = (inlier_len / (w.max(h) as f64 * 0.65)).clamp(0.0, 1.0);
    let angle_prior = 1.0 - 0.18 * (refined.abs() / 15.0).clamp(0.0, 1.0);
    let confidence = ((dominance * 0.65 + coverage * 0.35) * angle_prior).clamp(0.0, 1.0);
    let correction_deg = ((-refined).clamp(-15.0, 15.0) * 100.0).round() / 100.0;

    if confidence < 0.35 || inlier_count == 0 {
        return AutoLevelEstimate {
            angle_deg: 0.0,
            confidence: round3(confidence),
            inlier_segments: inlier_count,
            total_segments: segments.len(),
            applied: false,
            reason: Some("未检测到足够清晰的水平或垂直参考线".to_owned()),
        };
    }
    if correction_deg.abs() < 0.15 {
        return AutoLevelEstimate {
            angle_deg: 0.0,
            confidence: round3(confidence),
            inlier_segments: inlier_count,
            total_segments: segments.len(),
            applied: false,
            reason: Some("画面已基本水平".to_owned()),
        };
    }

    AutoLevelEstimate {
        angle_deg: correction_deg,
        confidence: round3(confidence),
        inlier_segments: inlier_count,
        total_segments: segments.len(),
        applied: true,
        reason: None,
    }
}

pub fn compute_effective_iso(exif_iso: Option<f64>, exposure_ev: f64, shadows: f64) -> f64 {
    let base = exif_iso.unwrap_or(200.0);
    let shadow_ev = (shadows.max(0.0) / 100.0) * 1.15;
    let total_boost = (exposure_ev.max(0.0) + shadow_ev).min(4.0);
    base * 2.0_f64.powf(total_boost)
}

/// Measure true sensor luma & chroma noise sigma via 2D Haar HH1 MAD on a native 1:1
/// centered crop (up to 768x768) directly from `src`, avoiding the 640px downsampling
/// averaging bias that otherwise hides ISO 1600-3200 sensor grain on high-res photos.
fn measure_native_noise_sigmas(src: &RgbImage) -> (f64, f64) {
    let sw = src.width() as usize;
    let sh = src.height() as usize;
    if sw < 4 || sh < 4 {
        return (0.0, 0.0);
    }
    const MAX_NATIVE_CROP: usize = 768;
    let cw = sw.min(MAX_NATIVE_CROP);
    let ch = sh.min(MAX_NATIVE_CROP);
    let x0 = (sw - cw) / 2;
    let y0 = (sh - ch) / 2;
    let n = cw * ch;

    let mut y_buf = vec![0.0_f32; n];
    let mut cr_buf = vec![0.0_f32; n];
    let mut cb_buf = vec![0.0_f32; n];
    let raw = src.as_raw();
    let row_stride = sw * 3;
    for y in 0..ch {
        let src_row = &raw[(y0 + y) * row_stride..];
        let dst_off = y * cw;
        for x in 0..cw {
            let o = (x0 + x) * 3;
            let rs = f32::from(src_row[o]) / 255.0;
            let gs = f32::from(src_row[o + 1]) / 255.0;
            let bs = f32::from(src_row[o + 2]) / 255.0;
            let ys = 0.2126 * rs + 0.7152 * gs + 0.0722 * bs;
            y_buf[dst_off + x] = ys;
            cr_buf[dst_off + x] = rs - ys;
            cb_buf[dst_off + x] = bs - ys;
        }
    }

    let sigma_luma = haar_hh1_mad_sigma(&y_buf, cw, ch);
    let sigma_cr = haar_hh1_mad_sigma(&cr_buf, cw, ch);
    let sigma_cb = haar_hh1_mad_sigma(&cb_buf, cw, ch);
    let sigma_chroma = sigma_cr.hypot(sigma_cb) * std::f64::consts::FRAC_1_SQRT_2;
    (sigma_luma, sigma_chroma)
}

/// Unified 640px optical diagnostics (with native 1:1 crop noise estimation) on an oriented sRGB `RgbImage`.
pub fn analyze_optical_image(src: &RgbImage, exif: &ExifInfo) -> OpticalAnalysis {
    let (sigma_luma, sigma_chroma) = measure_native_noise_sigmas(src);

    let work = resize_long_edge(src, 640);
    let w = work.width() as usize;
    let h = work.height() as usize;
    let n = (w * h).max(1);
    let raw = work.as_raw();

    let mut eotf = [0.0_f32; 256];
    for (i, slot) in eotf.iter_mut().enumerate() {
        *slot = srgb_to_linear((i as f32) / 255.0);
    }

    let mut linear_rgb = vec![0.0_f32; n * 3];
    let mut luma_plane = vec![0.0_f32; n];

    let mut oklab_l_hist = [0u64; 1024];
    let mut max_rgb_hist = [0u64; 256];
    let mut min_rgb_hist = [0u64; 256];
    let mut shadow_bins = [0u64; 32];
    let mut shadow_count = 0u64;
    let mut luma_sum = 0.0_f64;
    let mut center_luma_sum = 0.0_f64;
    let mut center_count = 0u64;
    let mut chroma_sum = 0.0_f64;
    let mut shadow_clip = 0u64;
    let mut highlight_clip = 0u64;
    let mut dark_pixels = 0u64;
    let mut skin_pixels = 0u64;

    let cx0 = w / 4;
    let cx1 = (w * 3) / 4;
    let cy0 = h / 4;
    let cy1 = (h * 3) / 4;

    for y in 0..h {
        for x in 0..w {
            let idx = y * w + x;
            let o = idx * 3;
            let r8 = raw[o];
            let g8 = raw[o + 1];
            let b8 = raw[o + 2];
            max_rgb_hist[r8.max(g8).max(b8) as usize] += 1;
            min_rgb_hist[r8.min(g8).min(b8) as usize] += 1;
            if r8 <= 3 && g8 <= 3 && b8 <= 3 {
                shadow_clip += 1;
            }
            if r8 >= 253 || g8 >= 253 || b8 >= 253 {
                highlight_clip += 1;
            }
            let rs = f32::from(r8) / 255.0;
            let gs = f32::from(g8) / 255.0;
            let bs = f32::from(b8) / 255.0;
            let y_srgb = 0.2126 * rs + 0.7152 * gs + 0.0722 * bs;
            luma_plane[idx] = y_srgb;

            let lr = eotf[r8 as usize];
            let lg = eotf[g8 as usize];
            let lb = eotf[b8 as usize];
            linear_rgb[o] = lr;
            linear_rgb[o + 1] = lg;
            linear_rgb[o + 2] = lb;

            let [ol, oa, ob] = linear_rgb_to_oklab(lr, lg, lb);
            let ol_c = ol.clamp(0.0, 1.0);
            let bin = ((ol_c * 1023.0 + 0.5) as usize).min(1023);
            oklab_l_hist[bin] += 1;

            let ol_f = f64::from(ol_c);
            luma_sum += ol_f;
            if x >= cx0 && x < cx1 && y >= cy0 && y < cy1 {
                center_luma_sum += ol_f;
                center_count += 1;
            }
            if ol_f < 0.26 {
                dark_pixels += 1;
                let sbin = ((ol_f / 0.26) * 31.0).round().clamp(0.0, 31.0) as usize;
                shadow_bins[sbin] += 1;
                shadow_count += 1;
            }
            let chroma = f64::from(oa.hypot(ob));
            chroma_sum += chroma;
            if (0.32..=0.86).contains(&ol)
                && (0.022..=0.15).contains(&oa)
                && (0.018..=0.14).contains(&ob)
                && (0.032..=0.19).contains(&chroma)
            {
                skin_pixels += 1;
            }
        }
    }

    let total_u64 = n as u64;
    let total_f = n as f64;
    let percentiles = OklabPercentiles {
        p05: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.005)),
        p5: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.05)),
        p25: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.25)),
        p50: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.50)),
        p75: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.75)),
        p95: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.95)),
        p995: round3(percentile_from_hist(&oklab_l_hist, total_u64, 0.995)),
    };

    let mut shadow_entropy = 0.0_f64;
    if shadow_count > 0 {
        let sc = shadow_count as f64;
        for &c in &shadow_bins {
            if c > 0 {
                let p = (c as f64) / sc;
                shadow_entropy -= p * p.log2();
            }
        }
    }
    let dark_fraction = (dark_pixels as f64) / total_f;
    let is_night_scene = percentiles.p50 < 0.26 && dark_fraction > 0.52 && percentiles.p95 < 0.78;

    let auto_level = estimate_auto_level(&luma_plane, w, h);

    // Downsample linear RGB to <= 192px for fast FFCC 2D FFT
    let (wb_rgb, wb_w, wb_h) = if w.max(h) > 192 {
        let scale = 192.0 / (w.max(h) as f64);
        let nw = ((w as f64) * scale).round().max(8.0) as usize;
        let nh = ((h as f64) * scale).round().max(8.0) as usize;
        let mut small = vec![0.0_f32; nw * nh * 3];
        for y in 0..nh {
            let sy = ((y * h) / nh).min(h - 1);
            for x in 0..nw {
                let sx = ((x * w) / nw).min(w - 1);
                let so = (sy * w + sx) * 3;
                let do_ = (y * nw + x) * 3;
                small[do_] = linear_rgb[so];
                small[do_ + 1] = linear_rgb[so + 1];
                small[do_ + 2] = linear_rgb[so + 2];
            }
        }
        (small, nw, nh)
    } else {
        (linear_rgb, w, h)
    };
    let auto_wb = estimate_auto_wb_ffcc(&wb_rgb, wb_w, wb_h);

    let effective_iso = compute_effective_iso(exif.iso, 0.0, 0.0);

    OpticalAnalysis {
        analyzed_width: w as u32,
        analyzed_height: h as u32,
        oklab_percentiles: percentiles,
        mean_luma: round3(luma_sum / total_f),
        center_luma: round3(if center_count > 0 {
            center_luma_sum / (center_count as f64)
        } else {
            luma_sum / total_f
        }),
        mean_chroma: round4(chroma_sum / total_f),
        shadow_clip_ratio: round4((shadow_clip as f64) / total_f),
        highlight_clip_ratio: round4((highlight_clip as f64) / total_f),
        max_rgb_p95: round3(percentile_from_hist(&max_rgb_hist, total_u64, 0.95)),
        max_rgb_p99: round3(percentile_from_hist(&max_rgb_hist, total_u64, 0.99)),
        min_rgb_p05: round3(percentile_from_hist(&min_rgb_hist, total_u64, 0.05)),
        dark_fraction: round3(dark_fraction),
        shadow_entropy: round3(shadow_entropy),
        skin_ratio: round4((skin_pixels as f64) / total_f),
        is_night_scene,
        sigma_luma: round4(sigma_luma),
        sigma_chroma: round4(sigma_chroma),
        exif_iso: exif.iso,
        effective_iso: effective_iso.round(),
        auto_level,
        auto_wb,
    }
}

/// Deterministic anti-overflow photographic baseline solver (`EditRecipe v2`).
pub fn solve_baseline(
    src: &RgbImage,
    exif: &ExifInfo,
    style_raw: Option<&str>,
    strength: f64,
) -> BaselineSolution {
    let analysis = analyze_optical_image(src, exif);
    let style = BaselineStyle::parse(style_raw);
    let s = (strength / 100.0).clamp(0.0, 1.0);
    let mut actions = Vec::new();

    let p05 = analysis.oklab_percentiles.p05;
    let p25 = analysis.oklab_percentiles.p25;
    let p50 = analysis.oklab_percentiles.p50;
    let p75 = analysis.oklab_percentiles.p75;
    let p95 = analysis.oklab_percentiles.p95;
    let p995 = analysis.oklab_percentiles.p995;

    let is_night = analysis.is_night_scene;
    let has_skin = analysis.skin_ratio > 0.035 || style == BaselineStyle::Portrait;

    // 1. Exposure with dual OKLab + single-channel highlight headroom guard
    let subject_l = p50 * 0.65 + analysis.center_luma * 0.35;
    let target_l = if is_night {
        (subject_l + 0.05).min(0.34)
    } else {
        match style {
            BaselineStyle::Portrait => 0.56,
            BaselineStyle::Vivid => 0.52,
            BaselineStyle::Natural => 0.53,
        }
    };
    let mut exposure = if subject_l > 0.03 {
        let ratio = (target_l / subject_l).clamp(0.45, 2.2);
        let mut raw_ev = (ratio.log2() * 2.3).clamp(-1.6, 1.6);
        if raw_ev > 0.0 {
            let oklab_hr = if p995 > 0.88 {
                ((0.96 - p995) / 0.08).clamp(0.20, 1.0)
            } else {
                1.0
            };
            let chan_hr = if analysis.highlight_clip_ratio > 0.015 || analysis.max_rgb_p99 > 0.96 {
                ((0.99 - analysis.max_rgb_p99) / 0.06).clamp(0.0, 0.20)
            } else if analysis.max_rgb_p95 > 0.88 {
                ((0.97 - analysis.max_rgb_p95) / 0.12).clamp(0.25, 1.0)
            } else {
                1.0
            };
            raw_ev *= oklab_hr.min(chan_hr);
        }
        raw_ev
    } else {
        0.45
    };
    exposure = if is_night {
        exposure.clamp(-0.35, 0.50)
    } else if has_skin {
        exposure.clamp(-1.0, 1.15)
    } else {
        exposure.clamp(-1.4, 1.50)
    };

    // 2. Highlights recovery
    let mut highlights = 0.0_f64;
    if analysis.highlight_clip_ratio > 0.008 || p95 > 0.86 || analysis.max_rgb_p99 > 0.96 {
        let luma_ex = (p95 - 0.82).max(0.0) * 260.0;
        let chan_ex =
            (analysis.max_rgb_p95 - 0.85).max(0.0) * 160.0 + analysis.highlight_clip_ratio * 400.0;
        highlights = -(luma_ex + chan_ex).clamp(0.0, 72.0);
    } else if p95 < 0.70 && analysis.max_rgb_p95 < 0.78 && !is_night {
        highlights = ((0.72 - p95) * 60.0).clamp(0.0, 16.0);
    }
    if style == BaselineStyle::Portrait {
        highlights = highlights.max(-45.0);
    }

    // 3. Shadows lift (noise & night restrained)
    let mut shadows = 0.0_f64;
    let eff_p25 = (p25 + exposure * 0.09).clamp(0.0, 1.0);
    if eff_p25 < 0.34 {
        let lift = ((0.36 - eff_p25) * 190.0).clamp(0.0, 58.0);
        let noise_cap = if analysis.sigma_luma > 0.025 {
            0.65
        } else {
            1.0
        };
        let night_cap = if is_night { 0.45 } else { 1.0 };
        let style_m = match style {
            BaselineStyle::Portrait => 1.10,
            BaselineStyle::Vivid => 0.85,
            BaselineStyle::Natural => 1.0,
        };
        shadows =
            (lift * noise_cap * night_cap * style_m).clamp(0.0, if is_night { 26.0 } else { 58.0 });
    }

    // 4. Whites & Blacks
    let est_p995 = (p995 + exposure * 0.08 + highlights * 0.0012).clamp(0.0, 1.0);
    let mut whites = if est_p995 < 0.89 && analysis.max_rgb_p99 < 0.92 && !is_night {
        ((0.91 - est_p995) * 175.0).clamp(0.0, 38.0)
    } else if est_p995 > 0.965 {
        -((est_p995 - 0.955) * 320.0).clamp(0.0, 32.0)
    } else {
        0.0
    };
    if style == BaselineStyle::Vivid && analysis.max_rgb_p99 < 0.94 {
        whites = (whites + 6.0).clamp(-32.0, 44.0);
    }

    let dark_near_zero = analysis.min_rgb_p05 < 0.055;
    let est_p05 = (p05 + exposure * 0.06 + shadows * 0.001).clamp(0.0, 1.0);
    let mut blacks = if !is_night && !dark_near_zero && est_p05 > 0.14 {
        -((est_p05 - 0.10) * 170.0).clamp(0.0, 32.0)
    } else if est_p05 < 0.03 && !is_night && analysis.shadow_clip_ratio > 0.03 {
        ((0.04 - est_p05) * 220.0).clamp(0.0, 16.0)
    } else {
        0.0
    };
    if is_night || dark_near_zero {
        blacks = blacks.max(0.0);
    } else if style == BaselineStyle::Portrait {
        blacks = blacks.max(-14.0);
    }

    // 5. Contrast
    let iqr = (p75 - p25).max(0.01);
    let target_iqr = match style {
        BaselineStyle::Vivid => 0.37,
        BaselineStyle::Natural => 0.32,
        BaselineStyle::Portrait => 0.28,
    };
    let mut contrast = ((target_iqr - iqr) * 115.0).clamp(-16.0, 30.0);
    if is_night {
        contrast = contrast.clamp(0.0, 8.0);
    } else if style == BaselineStyle::Vivid {
        contrast = (contrast + 8.0).clamp(-10.0, 38.0);
    } else if style == BaselineStyle::Portrait {
        contrast = (contrast - 4.0).clamp(-16.0, 16.0);
    }

    // 6. WB via FFCC (gated by confidence >= 0.38)
    let wb = if analysis.auto_wb.confidence >= 0.38 {
        let temp = ((5500.0 + (analysis.auto_wb.temp - 5500.0) * s) / 10.0).round() * 10.0;
        let tint = (analysis.auto_wb.tint * s).round();
        if (temp - 5500.0).abs() >= 40.0 || tint.abs() >= 2.0 {
            actions.push(format!("wb_ffcc({temp:.0}K, tint {tint:+.0})"));
            WhiteBalanceEdit {
                mode: "custom".to_owned(),
                temp: temp.clamp(2000.0, 20_000.0),
                tint: tint.clamp(-150.0, 150.0),
            }
        } else {
            WhiteBalanceEdit::default()
        }
    } else {
        WhiteBalanceEdit::default()
    };

    // 7. Vibrance & Saturation (skin-safe)
    let mean_c = analysis.mean_chroma;
    let target_c = match style {
        BaselineStyle::Vivid => 0.102,
        BaselineStyle::Natural => 0.082,
        BaselineStyle::Portrait => 0.072,
    };
    let mut vibrance = ((target_c - mean_c) * 300.0).clamp(-10.0, 30.0);
    let mut saturation: f64 = match style {
        BaselineStyle::Vivid => 6.0,
        BaselineStyle::Natural => 2.0,
        BaselineStyle::Portrait => 0.0,
    };
    if has_skin {
        vibrance = vibrance.clamp(-8.0, 14.0);
        saturation = saturation.clamp(-6.0, 4.0);
    }
    if mean_c > 0.12 {
        vibrance = vibrance.min(4.0);
        saturation = saturation.min(0.0);
    }

    // 8. Subtle Presence & Denoise
    let clarity = match style {
        BaselineStyle::Vivid => (10.0 * s).round(),
        BaselineStyle::Natural => (4.0 * s).round(),
        BaselineStyle::Portrait => 0.0,
    };
    let tone = ToneEdit {
        exposure: ((exposure * s) * 100.0).round() / 100.0,
        contrast: (contrast * s).round(),
        highlights: (highlights * s).round(),
        shadows: (shadows * s).round(),
        whites: (whites * s).round(),
        blacks: (blacks * s).round(),
    };
    let eff_iso = compute_effective_iso(exif.iso, tone.exposure, tone.shadows);
    let mut detail = DetailEdit::default();
    if analysis.sigma_chroma > 0.0055 || analysis.sigma_luma > 0.009 || eff_iso >= 1000.0 {
        let iso_c = (eff_iso / 500.0).max(1.0).log2() * 13.5;
        let sig_c = ((analysis.sigma_chroma - 0.0040) / 0.020).max(0.0) * 52.0;
        let nr_c = sig_c.max(iso_c).clamp(0.0, 65.0);

        let iso_l = (eff_iso / 650.0).max(1.0).log2() * 11.5;
        let sig_l = ((analysis.sigma_luma - 0.0070) / 0.030).max(0.0) * 48.0;
        let nr_l = sig_l.max(iso_l).clamp(0.0, 55.0);

        detail.denoise_chroma = (nr_c * s).round();
        detail.denoise_luma = (nr_l * s).round();
        if detail.denoise_luma >= 4.0 || detail.denoise_chroma >= 4.0 {
            actions.push(format!(
                "auto_denoise(luma={:.0}, chroma={:.0})",
                detail.denoise_luma, detail.denoise_chroma
            ));
        }
    }

    if !tone.is_identity() {
        actions.push(format!(
            "auto_tone(ev={:+.2}, hl={:+.0}, sh={:+.0}, con={:+.0})",
            tone.exposure, tone.highlights, tone.shadows, tone.contrast
        ));
    }

    let mut recipe = EditRecipe {
        wb,
        tone,
        presence: PresenceEdit {
            dehaze: 0.0,
            clarity,
        },
        color: ColorEdit {
            vibrance: (vibrance * s).round(),
            saturation: (saturation * s).round(),
        },
        detail,
        ..EditRecipe::default()
    };
    recipe.canonicalize();

    BaselineSolution {
        recipe,
        applied_actions: actions,
        analysis,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::Rgb;

    #[test]
    fn solve_baseline_lifts_underexposed_frame_without_blowing_highlights() {
        let dark = RgbImage::from_pixel(128, 96, Rgb([42, 46, 54]));
        let sol = solve_baseline(&dark, &ExifInfo::default(), Some("natural"), 85.0);
        assert!(sol.recipe.tone.exposure > 0.25);
        sol.recipe.validate().unwrap();
    }

    #[test]
    fn ffcc_recovers_cool_blue_cast_toward_warmer_wb() {
        // Synthetic scene with strong blue/cool cast (R < G < B)
        let cool = RgbImage::from_fn(96, 96, |x, y| {
            let v = if ((x / 8) + (y / 8)) % 2 == 0 {
                1.0
            } else {
                0.55
            };
            Rgb([(95.0 * v) as u8, (135.0 * v) as u8, (195.0 * v) as u8])
        });
        let analysis = analyze_optical_image(&cool, &ExifInfo::default());
        assert!(
            analysis.auto_wb.temp > 5700.0,
            "Expected warmer WB temp (>5700K) to neutralize cool cast, got {}",
            analysis.auto_wb.temp
        );
    }

    #[test]
    fn analyze_preserves_native_noise_sigma_on_large_image() {
        use crate::pipeline::pcg_hash_2d;
        // Build a 2048x1366 noisy twilight image: downsampling to 640px averages >10 pixels
        // and collapses HH1 sigma, whereas native 1:1 768x768 crop preserves true sensor noise.
        let img = RgbImage::from_fn(2048, 1366, |x, y| {
            let nl = (pcg_hash_2d(x, y, 7) - 0.5) * 24.0;
            let nr = (pcg_hash_2d(x, y, 13) - 0.5) * 18.0;
            let nb = (pcg_hash_2d(x, y, 19) - 0.5) * 18.0;
            let r = (48.0 + nl + nr).clamp(0.0, 255.0) as u8;
            let g = (48.0 + nl).clamp(0.0, 255.0) as u8;
            let b = (56.0 + nl + nb).clamp(0.0, 255.0) as u8;
            Rgb([r, g, b])
        });
        let analysis = analyze_optical_image(&img, &ExifInfo::default());
        assert!(
            analysis.sigma_luma > 0.020,
            "Native-crop sigma_luma should reflect un-averaged noise (> 0.020), got {}",
            analysis.sigma_luma
        );
        assert!(
            analysis.sigma_chroma > 0.012,
            "Native-crop sigma_chroma should reflect un-averaged color noise (> 0.012), got {}",
            analysis.sigma_chroma
        );

        // Contrast against 640px downsampled image to confirm downsampling would have collapsed sigma
        let small = resize_long_edge(&img, 640);
        let small_analysis = analyze_optical_image(&small, &ExifInfo::default());
        assert!(
            analysis.sigma_luma > small_analysis.sigma_luma * 2.0,
            "Native noise sigma ({}) should be >2x downsampled sigma ({})",
            analysis.sigma_luma,
            small_analysis.sigma_luma
        );
    }

    #[test]
    fn solve_baseline_enables_auto_denoise_on_iso_2000_twilight_scene() {
        let twilight = RgbImage::from_pixel(160, 120, Rgb([26, 32, 44]));
        let exif = ExifInfo {
            iso: Some(2000.0),
            ..ExifInfo::default()
        };
        let sol = solve_baseline(&twilight, &exif, Some("natural"), 100.0);
        assert!(
            sol.recipe.detail.denoise_chroma >= 22.0 && sol.recipe.detail.denoise_chroma <= 45.0,
            "Expected responsive chroma denoise on ISO 2000 twilight, got {}",
            sol.recipe.detail.denoise_chroma
        );
        assert!(
            sol.recipe.detail.denoise_luma >= 14.0 && sol.recipe.detail.denoise_luma <= 35.0,
            "Expected responsive luma denoise on ISO 2000 twilight, got {}",
            sol.recipe.detail.denoise_luma
        );
        assert!(
            sol.applied_actions
                .iter()
                .any(|a| a.starts_with("auto_denoise(")),
            "Expected auto_denoise action in {:?}",
            sol.applied_actions
        );
    }
}
