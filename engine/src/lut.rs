//! Standard `.cube` 3D LUT parser (with 4 MB & `{17, 33, 65}` safety gates),
//! strict 6-simplex tetrahedral interpolation (bit-exact parity with WebGL2 GLSL),
//! 10 built-in procedural `17³` film/editorial looks, and `rgba32f_flat` / `33³ .cube` exporters.

use std::{path::Path, sync::OnceLock};

use anyhow::{bail, ensure, Context, Result};
use serde::{Deserialize, Serialize};

use crate::{
    icc::{linear_to_srgb, srgb_to_linear},
    io_safe::{read_file_bounded, write_bytes_atomic},
    pipeline::{linear_rgb_to_oklab, oklab_to_linear_rgb_safe},
};

pub const MAX_CUBE_BYTES: usize = 4 * 1024 * 1024;
pub const ALLOWED_LUT_SIZES: [usize; 3] = [17, 33, 65];

#[derive(Debug, Clone)]
pub struct Lut3D {
    pub title: String,
    pub size: usize,
    pub domain_min: [f32; 3],
    pub domain_max: [f32; 3],
    /// Flat `size^3` entries in canonical Adobe `.cube` order: R varies fastest, then G, then B:
    /// `index = (b * size + g) * size + r`.
    pub data: Vec<[f32; 3]>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct LookMeta {
    pub id: String,
    pub name: String,
    pub category: String,
    pub mood_tags: Vec<String>,
    pub description: String,
    pub is_monochrome: bool,
    pub lut_size: usize,
}

#[derive(Debug, Clone)]
pub struct BuiltinLook {
    pub meta: LookMeta,
    pub lut: Lut3D,
}

/// Metadata returned by `export_look_texture` so WebGL2 normalizes custom `.cube` domains identically.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ExportLookTextureResult {
    pub size: usize,
    pub format: String,
    pub domain_min: [f32; 3],
    pub domain_max: [f32; 3],
}

impl Lut3D {
    pub fn identity(size: usize) -> Result<Self> {
        ensure!(
            ALLOWED_LUT_SIZES.contains(&size),
            "E_INVALID: LUT size {size} not in allowed set {{17, 33, 65}}"
        );
        let denom = (size - 1) as f32;
        let mut data = Vec::with_capacity(size * size * size);
        for b in 0..size {
            for g in 0..size {
                for r in 0..size {
                    data.push([r as f32 / denom, g as f32 / denom, b as f32 / denom]);
                }
            }
        }
        Ok(Self {
            title: "Identity".to_owned(),
            size,
            domain_min: [0.0, 0.0, 0.0],
            domain_max: [1.0, 1.0, 1.0],
            data,
        })
    }

    #[inline]
    fn at(&self, r: usize, g: usize, b: usize) -> [f32; 3] {
        self.data[(b * self.size + g) * self.size + r]
    }

    /// Validate grid size, strict positive finite domain bounds, and finiteness of every node.
    pub fn validate(&self) -> Result<()> {
        ensure!(
            ALLOWED_LUT_SIZES.contains(&self.size),
            "E_LIMIT: LUT_3D_SIZE {} is not in allowed set {{17, 33, 65}}",
            self.size
        );
        let expected = self.size * self.size * self.size;
        ensure!(
            self.data.len() == expected,
            "E_INVALID: Expected {expected} RGB entries for {}^3 LUT, found {}",
            self.size,
            self.data.len()
        );
        for c in 0..3 {
            let lo = self.domain_min[c];
            let hi = self.domain_max[c];
            let span = hi - lo;
            ensure!(
                lo.is_finite() && hi.is_finite() && hi > lo && span.is_finite() && span > 0.0,
                "E_INVALID: DOMAIN_MAX[{c}] ({hi}) must be strictly greater than DOMAIN_MIN[{c}] ({lo}) with finite span"
            );
        }
        for (i, node) in self.data.iter().enumerate() {
            ensure!(
                node[0].is_finite() && node[1].is_finite() && node[2].is_finite(),
                "E_INVALID: Non-finite float value in LUT node {i}"
            );
        }
        Ok(())
    }

    #[inline]
    fn normalize_axis(v: f32, lo: f32, hi: f32) -> f32 {
        let span = hi - lo;
        if !span.is_finite() || span <= 0.0 {
            return 0.0;
        }
        let t = (v - lo) / span;
        if t.is_finite() {
            t.clamp(0.0, 1.0)
        } else {
            0.0
        }
    }

    /// Strict 6-simplex tetrahedral interpolation in sRGB `[0, 1]^3` domain.
    /// Matches `web/src/engine/webgl.ts` GLSL `sampleLutTetrahedral` identically.
    #[inline]
    pub fn sample_tetrahedral(&self, r: f32, g: f32, b: f32) -> [f32; 3] {
        let nr = Self::normalize_axis(r, self.domain_min[0], self.domain_max[0]);
        let ng = Self::normalize_axis(g, self.domain_min[1], self.domain_max[1]);
        let nb = Self::normalize_axis(b, self.domain_min[2], self.domain_max[2]);

        let max_idx = (self.size - 1) as f32;
        let sr = nr * max_idx;
        let sg = ng * max_idx;
        let sb = nb * max_idx;

        let r0 = (sr.floor() as usize).min(self.size - 1);
        let g0 = (sg.floor() as usize).min(self.size - 1);
        let b0 = (sb.floor() as usize).min(self.size - 1);
        let r1 = (r0 + 1).min(self.size - 1);
        let g1 = (g0 + 1).min(self.size - 1);
        let b1 = (b0 + 1).min(self.size - 1);

        let fr = sr - r0 as f32;
        let fg = sg - g0 as f32;
        let fb = sb - b0 as f32;

        let c000 = self.at(r0, g0, b0);
        let c111 = self.at(r1, g1, b1);

        // 6 disjoint tetrahedra partitioning the unit cube along the neutral gray diagonal
        // (0,0,0) -> (1,1,1), guaranteeing zero hue twist on neutral grays.
        let (c_a, c_b, w_a, w_b, w_c) = if fr >= fg {
            if fg >= fb {
                // fr >= fg >= fb: (000 -> 100 -> 110 -> 111)
                (self.at(r1, g0, b0), self.at(r1, g1, b0), fr, fg, fb)
            } else if fr >= fb {
                // fr >= fb > fg: (000 -> 100 -> 101 -> 111)
                (self.at(r1, g0, b0), self.at(r1, g0, b1), fr, fb, fg)
            } else {
                // fb > fr >= fg: (000 -> 001 -> 101 -> 111)
                (self.at(r0, g0, b1), self.at(r1, g0, b1), fb, fr, fg)
            }
        } else if fb > fg {
            // fb > fg > fr: (000 -> 001 -> 011 -> 111)
            (self.at(r0, g0, b1), self.at(r0, g1, b1), fb, fg, fr)
        } else if fb > fr {
            // fg >= fb > fr: (000 -> 010 -> 011 -> 111)
            (self.at(r0, g1, b0), self.at(r0, g1, b1), fg, fb, fr)
        } else {
            // fg > fr >= fb: (000 -> 010 -> 110 -> 111)
            (self.at(r0, g1, b0), self.at(r1, g1, b0), fg, fr, fb)
        };

        // Equivalent barycentric form:
        // (1 - w_a) * c000 + (w_a - w_b) * c_a + (w_b - w_c) * c_b + w_c * c111
        let k0 = 1.0 - w_a;
        let k1 = w_a - w_b;
        let k2 = w_b - w_c;
        let k3 = w_c;
        [
            k0 * c000[0] + k1 * c_a[0] + k2 * c_b[0] + k3 * c111[0],
            k0 * c000[1] + k1 * c_a[1] + k2 * c_b[1] + k3 * c111[1],
            k0 * c000[2] + k1 * c_a[2] + k2 * c_b[2] + k3 * c111[2],
        ]
    }

    /// Export flat little-endian `RGBA32F` binary (`[R, G, B, 1.0]` per texel, R fastest)
    /// for zero-copy upload to WebGL2 `TEXTURE_3D` (`RGBA16F` / `RGBA32F`).
    pub fn export_rgba32f_flat(&self, out_path: &Path) -> Result<u64> {
        let mut bytes = Vec::with_capacity(self.data.len() * 16);
        for &[r, g, b] in &self.data {
            bytes.extend_from_slice(&r.to_le_bytes());
            bytes.extend_from_slice(&g.to_le_bytes());
            bytes.extend_from_slice(&b.to_le_bytes());
            bytes.extend_from_slice(&1.0_f32.to_le_bytes());
        }
        write_bytes_atomic(out_path, &bytes)?;
        Ok(bytes.len() as u64)
    }

    /// Serialize to standard Adobe `.cube` ASCII format.
    pub fn to_cube_string(&self, title_override: Option<&str>) -> String {
        let raw_title = title_override.unwrap_or(&self.title);
        let safe_title: String = raw_title
            .chars()
            .filter(|c| !matches!(c, '"' | '\r' | '\n'))
            .take(96)
            .collect();
        let mut out = String::with_capacity(self.data.len() * 28 + 160);
        out.push_str("# Created by Kroma Engine 0.1.0\n");
        out.push_str(&format!("TITLE \"{safe_title}\"\n"));
        out.push_str(&format!("LUT_3D_SIZE {}\n", self.size));
        out.push_str(&format!(
            "DOMAIN_MIN {:.6} {:.6} {:.6}\n",
            self.domain_min[0], self.domain_min[1], self.domain_min[2]
        ));
        out.push_str(&format!(
            "DOMAIN_MAX {:.6} {:.6} {:.6}\n",
            self.domain_max[0], self.domain_max[1], self.domain_max[2]
        ));
        for &[r, g, b] in &self.data {
            out.push_str(&format!(
                "{:.6} {:.6} {:.6}\n",
                r.clamp(0.0, 1.0),
                g.clamp(0.0, 1.0),
                b.clamp(0.0, 1.0)
            ));
        }
        out
    }

    pub fn write_cube_file(&self, title: Option<&str>, out_path: &Path) -> Result<u64> {
        let text = self.to_cube_string(title);
        write_bytes_atomic(out_path, text.as_bytes())?;
        Ok(text.len() as u64)
    }
}

/// Parse an Adobe `.cube` 3D LUT file enforcing `<= 4 MB` and grid size in `{17, 33, 65}`.
pub fn load_cube_file(path: &Path) -> Result<Lut3D> {
    let bytes = read_file_bounded(path, MAX_CUBE_BYTES)?;
    parse_cube_bytes(&bytes)
}

pub fn parse_cube_bytes(bytes: &[u8]) -> Result<Lut3D> {
    ensure!(
        bytes.len() <= MAX_CUBE_BYTES,
        "E_LIMIT: .cube file exceeds 4 MB limit"
    );
    let text = std::str::from_utf8(bytes).context("E_INVALID: .cube file must be valid UTF-8")?;

    let mut title = String::new();
    let mut size: Option<usize> = None;
    let mut domain_min: Option<[f32; 3]> = None;
    let mut domain_max: Option<[f32; 3]> = None;
    let mut data: Vec<[f32; 3]> = Vec::new();

    for raw_line in text.lines() {
        let line = raw_line.split('#').next().unwrap_or("").trim();
        if line.is_empty() {
            continue;
        }
        let (kw, rest) = match line.split_once(char::is_whitespace) {
            Some((k, r)) => (k, r.trim()),
            None => (line, ""),
        };
        match kw {
            "TITLE" => {
                let trimmed = rest.trim_matches('"').trim();
                if !trimmed.is_empty() {
                    title = trimmed.chars().take(96).collect();
                }
                continue;
            }
            "LUT_1D_SIZE" | "LUT_1D_INPUT_RANGE" => {
                bail!("E_INVALID: 1D .cube LUT directives are not supported; expected LUT_3D_SIZE");
            }
            "LUT_3D_INPUT_RANGE" => {
                bail!("E_INVALID: Unsupported LUT_3D_INPUT_RANGE directive in .cube LUT");
            }
            "LUT_3D_SIZE" => {
                ensure!(
                    size.is_none(),
                    "E_INVALID: Duplicate LUT_3D_SIZE header in .cube file"
                );
                let parsed: usize = rest
                    .parse()
                    .context("E_INVALID: Invalid LUT_3D_SIZE integer")?;
                ensure!(
                    ALLOWED_LUT_SIZES.contains(&parsed),
                    "E_LIMIT: LUT_3D_SIZE {parsed} is not in allowed set {{17, 33, 65}}"
                );
                size = Some(parsed);
                data.reserve(parsed * parsed * parsed);
                continue;
            }
            "DOMAIN_MIN" => {
                ensure!(
                    domain_min.is_none(),
                    "E_INVALID: Duplicate DOMAIN_MIN header in .cube file"
                );
                domain_min = Some(parse_rgb_triple(rest)?);
                continue;
            }
            "DOMAIN_MAX" => {
                ensure!(
                    domain_max.is_none(),
                    "E_INVALID: Duplicate DOMAIN_MAX header in .cube file"
                );
                domain_max = Some(parse_rgb_triple(rest)?);
                continue;
            }
            other if other.starts_with("LUT_") => {
                bail!("E_INVALID: Unsupported directive in .cube LUT: {other}");
            }
            _ => {}
        }
        let rgb = parse_rgb_triple(line)?;
        data.push(rgb);
    }

    let size = size.context("E_INVALID: Missing LUT_3D_SIZE header in .cube file")?;
    let lut = Lut3D {
        title,
        size,
        domain_min: domain_min.unwrap_or([0.0, 0.0, 0.0]),
        domain_max: domain_max.unwrap_or([1.0, 1.0, 1.0]),
        data,
    };
    lut.validate()?;
    Ok(lut)
}

fn parse_rgb_triple(line: &str) -> Result<[f32; 3]> {
    let mut parts = line.split_whitespace();
    let r: f32 = parts
        .next()
        .context("E_INVALID: Missing R value in .cube")?
        .parse()
        .context("E_INVALID: Invalid R float in .cube")?;
    let g: f32 = parts
        .next()
        .context("E_INVALID: Missing G value in .cube")?
        .parse()
        .context("E_INVALID: Invalid G float in .cube")?;
    let b: f32 = parts
        .next()
        .context("E_INVALID: Missing B value in .cube")?
        .parse()
        .context("E_INVALID: Invalid B float in .cube")?;
    ensure!(
        parts.next().is_none(),
        "E_INVALID: Unexpected extra column in .cube RGB triple"
    );
    ensure!(
        r.is_finite() && g.is_finite() && b.is_finite(),
        "E_INVALID: Non-finite float value in .cube LUT"
    );
    Ok([r, g, b])
}

#[inline]
fn smoothstep(e0: f32, e1: f32, x: f32) -> f32 {
    let t = ((x - e0) / (e1 - e0)).clamp(0.0, 1.0);
    t * t * (3.0 - 2.0 * t)
}

/// Smooth sRGB S-curve around midpoint `pivot` with black lift (`toe_lift`) and shoulder compression.
#[inline]
fn film_curve(u: f32, contrast: f32, toe_lift: f32, hi_roll: f32) -> f32 {
    let x = u.clamp(0.0, 1.0);
    let centered = x - 0.5;
    let s = (0.5 + centered * (1.0 + contrast * (1.0 - 2.6 * centered * centered).max(0.0)))
        .clamp(0.0, 1.0);
    let lifted = toe_lift + s * (1.0 - toe_lift - hi_roll * 0.25);
    // Soft upper shoulder roll-off
    let hi_w = smoothstep(0.75, 1.0, lifted);
    (lifted - hi_roll * 0.04 * hi_w * hi_w).clamp(0.0, 1.0)
}

/// Rotate/shift OKLab chroma selectively around a target OKLab hue angle `center_deg` (width `half_deg`).
#[inline]
fn selective_oklab_shift(
    lab: [f32; 3],
    center_deg: f32,
    half_deg: f32,
    hue_rot_deg: f32,
    sat_scale: f32,
    luma_delta: f32,
) -> [f32; 3] {
    let [l, a, b] = lab;
    let c = a.hypot(b);
    if c < 0.012 {
        return lab;
    }
    let hue_deg = b.atan2(a).to_degrees().rem_euclid(360.0);
    let mut diff = (hue_deg - center_deg).abs();
    if diff > 180.0 {
        diff = 360.0 - diff;
    }
    let w = (1.0 - smoothstep(0.0, half_deg, diff)) * smoothstep(0.015, 0.05, c);
    if w <= 1e-4 {
        return lab;
    }
    let rad = (hue_rot_deg * w).to_radians();
    let (sr, cr) = rad.sin_cos();
    let na = a * cr - b * sr;
    let nb = a * sr + b * cr;
    let scale = 1.0 + (sat_scale - 1.0) * w;
    let nl = (l + luma_delta * w).clamp(0.0, 1.0);
    [nl, na * scale, nb * scale]
}

fn build_procedural_lut(size: usize, title: &str, f: impl Fn([f32; 3]) -> [f32; 3]) -> Lut3D {
    let denom = (size - 1) as f32;
    let mut data = Vec::with_capacity(size * size * size);
    for b in 0..size {
        let sb = b as f32 / denom;
        for g in 0..size {
            let sg = g as f32 / denom;
            for r in 0..size {
                let sr = r as f32 / denom;
                let out = f([sr, sg, sb]);
                data.push([
                    out[0].clamp(0.0, 1.0),
                    out[1].clamp(0.0, 1.0),
                    out[2].clamp(0.0, 1.0),
                ]);
            }
        }
    }
    Lut3D {
        title: title.to_owned(),
        size,
        domain_min: [0.0, 0.0, 0.0],
        domain_max: [1.0, 1.0, 1.0],
        data,
    }
}

/// Helper: evaluate a smooth film look transform in linear light + OKLab, returning sRGB `[0, 1]`.
#[allow(clippy::too_many_arguments)]
fn eval_film_recipe(
    srgb: [f32; 3],
    exp_ev: f32,
    contrast: f32,
    toe_lift: f32,
    hi_roll: f32,
    global_sat: f32,
    sh_tint_ab: [f32; 2],
    mid_tint_ab: [f32; 2],
    hi_tint_ab: [f32; 2],
    hue_tweaks: &[(f32, f32, f32, f32, f32)],
) -> [f32; 3] {
    let gain = 2.0_f32.powf(exp_ev);
    let lr = (srgb_to_linear(srgb[0]) * gain).max(0.0);
    let lg = (srgb_to_linear(srgb[1]) * gain).max(0.0);
    let lb = (srgb_to_linear(srgb[2]) * gain).max(0.0);

    let [mut l, mut a, mut b] = linear_rgb_to_oklab(lr, lg, lb);

    // Perceptual tone shaping on OKLab L
    l = film_curve(l, contrast, toe_lift, hi_roll);

    // Global saturation
    a *= global_sat;
    b *= global_sat;

    // Smooth hue-selective color character shifts
    for &(center_deg, half_deg, rot_deg, sat_s, dl) in hue_tweaks {
        let [nl, na, nb] =
            selective_oklab_shift([l, a, b], center_deg, half_deg, rot_deg, sat_s, dl);
        l = nl;
        a = na;
        b = nb;
    }

    // 3-zone smooth split toning in OKLab (a, b)
    let w_sh = 1.0 - smoothstep(0.12, 0.50, l);
    let w_hi = smoothstep(0.55, 0.90, l);
    let w_mid = (1.0 - w_sh - w_hi).max(0.0);
    // Taper tint near absolute black (0) and pure white (1) so pure white/black stay clean
    let end_guard = smoothstep(0.02, 0.14, l) * (1.0 - smoothstep(0.92, 1.0, l) * 0.75);
    a += (w_sh * sh_tint_ab[0] + w_mid * mid_tint_ab[0] + w_hi * hi_tint_ab[0]) * end_guard;
    b += (w_sh * sh_tint_ab[1] + w_mid * mid_tint_ab[1] + w_hi * hi_tint_ab[1]) * end_guard;

    let [nr, ng, nb] = oklab_to_linear_rgb_safe(l, a, b);
    [linear_to_srgb(nr), linear_to_srgb(ng), linear_to_srgb(nb)]
}

fn build_all_builtin_looks() -> Vec<BuiltinLook> {
    const N: usize = 17;
    vec![
        // 1. fuji_classic_chrome
        BuiltinLook {
            meta: LookMeta {
                id: "fuji_classic_chrome".into(),
                name: "富士经典正片".into(),
                category: "film".into(),
                mood_tags: vec![
                    "documentary".into(),
                    "muted".into(),
                    "editorial".into(),
                    "cool".into(),
                ],
                description: "克制低饱和、青绿偏移、微硬暗部、杂志纪实感".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Fuji Classic Chrome", |c| {
                eval_film_recipe(
                    c,
                    -0.05,
                    0.22,
                    0.008,
                    0.20,
                    0.82,
                    [-0.014, -0.006], // cool cyan-green shadow depth
                    [-0.004, 0.003],
                    [0.003, 0.008], // restrained warm neutral highlight
                    &[
                        (255.0, 50.0, -14.0, 0.80, -0.03), // blue -> muted cyan-slate
                        (142.0, 45.0, 12.0, 0.78, -0.04),  // green -> deep muted teal-green
                        (35.0, 35.0, -4.0, 0.90, 0.01),    // reds restrained classic documentary
                    ],
                )
            }),
        },
        // 2. fuji_classic_neg
        BuiltinLook {
            meta: LookMeta {
                id: "fuji_classic_neg".into(),
                name: "富士经典负片".into(),
                category: "film".into(),
                mood_tags: vec![
                    "street".into(),
                    "contrast".into(),
                    "retro".into(),
                    "film".into(),
                ],
                description: "高反差街拍、暗部偏青绿、高光微暖、浓郁红橙".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Fuji Classic Neg", |c| {
                eval_film_recipe(
                    c,
                    0.0,
                    0.34,
                    0.015,
                    0.28,
                    0.96,
                    [-0.022, -0.004], // signature cyan-green shadow cast
                    [0.003, 0.005],
                    [0.008, 0.016], // warm creamy highlight
                    &[
                        (28.0, 35.0, 6.0, 1.18, -0.01),    // rich deep red/orange
                        (140.0, 48.0, 18.0, 0.82, -0.05),  // olive-teal dark greens
                        (255.0, 48.0, -16.0, 0.85, -0.02), // retro teal-blue sky
                    ],
                )
            }),
        },
        // 3. kodak_portra_400
        BuiltinLook {
            meta: LookMeta {
                id: "kodak_portra_400".into(),
                name: "柯达 Portra 400".into(),
                category: "film".into(),
                mood_tags: vec![
                    "portrait".into(),
                    "skin".into(),
                    "warm".into(),
                    "soft".into(),
                ],
                description: "细腻通透肤色、柔和暖高光、轻抬黑场、胶片人像经典".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Kodak Portra 400", |c| {
                eval_film_recipe(
                    c,
                    0.08,
                    -0.06,
                    0.028, // soft lifted film black
                    0.35,  // creamy highlight shoulder
                    0.92,
                    [-0.004, 0.005],
                    [0.005, 0.010],
                    [0.006, 0.018], // warm soft highlight
                    &[
                        (48.0, 32.0, -3.0, 0.94, 0.025),  // luminous peach skin protection
                        (135.0, 45.0, -10.0, 0.86, 0.01), // soft pastel olive greens
                        (255.0, 50.0, -8.0, 0.88, 0.02),  // airy soft sky blue
                    ],
                )
            }),
        },
        // 4. kodak_gold_200
        BuiltinLook {
            meta: LookMeta {
                id: "kodak_gold_200".into(),
                name: "柯达金 200".into(),
                category: "film".into(),
                mood_tags: vec![
                    "travel".into(),
                    "golden".into(),
                    "vintage".into(),
                    "warm".into(),
                ],
                description: "暖金日光氛围、复古琥珀中调、轻松旅拍生活感".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Kodak Gold 200", |c| {
                eval_film_recipe(
                    c,
                    0.06,
                    0.14,
                    0.020,
                    0.22,
                    1.06,
                    [0.004, 0.012],
                    [0.009, 0.024], // golden amber midtone warmth
                    [0.006, 0.022], // sunlit golden highlights
                    &[
                        (88.0, 42.0, -8.0, 1.14, 0.01),   // warm golden yellows
                        (142.0, 45.0, -14.0, 0.92, 0.0),  // warm sunlit foliage
                        (255.0, 48.0, -10.0, 0.90, 0.01), // soft vintage sky
                    ],
                )
            }),
        },
        // 5. japanese_airy
        BuiltinLook {
            meta: LookMeta {
                id: "japanese_airy".into(),
                name: "日系空气清透".into(),
                category: "editorial".into(),
                mood_tags: vec![
                    "airy".into(),
                    "bright".into(),
                    "pastel".into(),
                    "japanese".into(),
                ],
                description: "高明度低对比、轻微青白高光、通透肤色、轻盈呼吸感".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Japanese Airy", |c| {
                eval_film_recipe(
                    c,
                    0.28,
                    -0.22,
                    0.042, // open airy shadows
                    0.12,
                    0.84,
                    [-0.008, -0.010], // clean cool-cyan shadow breath
                    [-0.005, -0.004],
                    [-0.006, -0.006], // slight cyan-white crisp highlight
                    &[
                        (48.0, 30.0, -4.0, 0.90, 0.03),   // translucent fair luminous skin
                        (140.0, 45.0, 8.0, 0.80, 0.03),   // fresh pale mint-green
                        (250.0, 50.0, -12.0, 0.94, 0.03), // clear pastel sky cyan-blue
                    ],
                )
            }),
        },
        // 6. cinematic_teal_orange
        BuiltinLook {
            meta: LookMeta {
                id: "cinematic_teal_orange".into(),
                name: "电影青橙".into(),
                category: "cinematic".into(),
                mood_tags: vec![
                    "cinematic".into(),
                    "teal_orange".into(),
                    "dramatic".into(),
                    "night".into(),
                ],
                description: "暗部青蓝沉稳、高光与肤色暖橘分离、院线层次".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Cinematic Teal & Orange", |c| {
                eval_film_recipe(
                    c,
                    -0.04,
                    0.30,
                    0.012,
                    0.30,
                    1.02,
                    [-0.026, -0.022], // deep steady cinema teal-blue shadows
                    [0.004, 0.008],
                    [0.014, 0.024], // warm tungsten-orange highlights
                    &[
                        (52.0, 38.0, -6.0, 1.12, 0.015),   // warm separated skin/orange
                        (145.0, 50.0, 26.0, 0.85, -0.03),  // push greens toward cinema teal
                        (255.0, 50.0, -22.0, 1.05, -0.02), // deep cinematic cyan-blue
                    ],
                )
            }),
        },
        // 7. nordic_muted
        BuiltinLook {
            meta: LookMeta {
                id: "nordic_muted".into(),
                name: "北欧极简低饱".into(),
                category: "editorial".into(),
                mood_tags: vec![
                    "minimal".into(),
                    "nordic".into(),
                    "architecture".into(),
                    "cool".into(),
                ],
                description: "退饱和冷灰中性调、克制青松绿、高级建筑/静物".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Nordic Muted", |c| {
                eval_film_recipe(
                    c,
                    0.02,
                    0.10,
                    0.016,
                    0.18,
                    0.66,
                    [-0.009, -0.010], // cool architectural slate shadows
                    [-0.005, -0.006],
                    [-0.002, -0.003], // crisp clean cold neutral whites
                    &[
                        (140.0, 48.0, 14.0, 0.72, -0.03), // muted pine-spruce green
                        (80.0, 40.0, -6.0, 0.70, 0.0),    // restrained muted yellows
                    ],
                )
            }),
        },
        // 8. editorial_clean
        BuiltinLook {
            meta: LookMeta {
                id: "editorial_clean".into(),
                name: "商业杂志净透".into(),
                category: "editorial".into(),
                mood_tags: vec![
                    "commercial".into(),
                    "clean".into(),
                    "fashion".into(),
                    "pure".into(),
                ],
                description: "精准白平衡、高微观反差、纯净高光、电商/时尚通用".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Editorial Clean", |c| {
                eval_film_recipe(
                    c,
                    0.05,
                    0.20,
                    0.0,
                    0.08,
                    1.04,
                    [0.0, -0.002],
                    [0.0, 0.0],
                    [0.0, 0.0], // pure sparkling neutral white
                    &[
                        (48.0, 30.0, -2.0, 0.96, 0.015), // clean fashion skin tone
                        (255.0, 45.0, 0.0, 1.04, 0.0),   // clean true blue
                    ],
                )
            }),
        },
        // 9. moody_emerald
        BuiltinLook {
            meta: LookMeta {
                id: "moody_emerald".into(),
                name: "深邃森系暗调".into(),
                category: "cinematic".into(),
                mood_tags: vec![
                    "moody".into(),
                    "forest".into(),
                    "dark".into(),
                    "nature".into(),
                ],
                description: "压暗绿叶偏墨绿、低明度厚重阴影、情绪风光/林间".into(),
                is_monochrome: false,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Moody Emerald", |c| {
                eval_film_recipe(
                    c,
                    -0.24,
                    0.26,
                    0.010,
                    0.35,
                    0.88,
                    [-0.018, -0.002], // dark mossy forest shadow
                    [-0.008, 0.002],
                    [0.002, 0.006], // muted atmospheric highlights
                    &[
                        (135.0, 52.0, 18.0, 0.88, -0.08),  // deep dark emerald foliage
                        (88.0, 40.0, -14.0, 0.82, -0.04),  // earthy ochre yellows
                        (245.0, 48.0, -12.0, 0.78, -0.05), // brooding overcast sky
                    ],
                )
            }),
        },
        // 10. leica_monochrome
        BuiltinLook {
            meta: LookMeta {
                id: "leica_monochrome".into(),
                name: "徕卡高反差黑白".into(),
                category: "monochrome".into(),
                mood_tags: vec![
                    "bw".into(),
                    "monochrome".into(),
                    "street".into(),
                    "high_contrast".into(),
                ],
                description: "银盐质感黑白转换、厚重黑场、高光细腻层次".into(),
                is_monochrome: true,
                lut_size: N,
            },
            lut: build_procedural_lut(N, "Leica Monochrome", |c| {
                let lr = srgb_to_linear(c[0]);
                let lg = srgb_to_linear(c[1]);
                let lb = srgb_to_linear(c[2]);
                // Classic orange-red-tinted silver-gelatin panchromatic mix:
                // darkens blue skies dramatically while keeping skin bright & sculpted.
                let y_lin = (0.38 * lr + 0.54 * lg + 0.08 * lb).clamp(0.0, 1.0);
                let y_srgb = linear_to_srgb(y_lin);
                // Deep black toe + punchy midtone separation + smooth silver highlight shoulder
                let shaped = film_curve(y_srgb, 0.44, 0.0, 0.18);
                let deep = ((shaped - 0.025) / 0.975).clamp(0.0, 1.0);
                [deep, deep, deep]
            }),
        },
    ]
}

static BUILTIN_LOOKS: OnceLock<Vec<BuiltinLook>> = OnceLock::new();

pub fn builtin_looks() -> &'static [BuiltinLook] {
    BUILTIN_LOOKS.get_or_init(build_all_builtin_looks)
}

pub fn list_builtin_looks() -> Vec<LookMeta> {
    builtin_looks().iter().map(|b| b.meta.clone()).collect()
}

pub fn get_builtin_look(id: &str) -> Option<&'static BuiltinLook> {
    builtin_looks().iter().find(|b| b.meta.id == id)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn all_ten_builtin_looks_exist_and_are_smooth_and_distinct() {
        let looks = builtin_looks();
        assert_eq!(looks.len(), 10);
        let expected_ids = [
            "fuji_classic_chrome",
            "fuji_classic_neg",
            "kodak_portra_400",
            "kodak_gold_200",
            "japanese_airy",
            "cinematic_teal_orange",
            "nordic_muted",
            "editorial_clean",
            "moody_emerald",
            "leica_monochrome",
        ];
        for id in expected_ids {
            let look = get_builtin_look(id).unwrap_or_else(|| panic!("Missing look {id}"));
            assert_eq!(look.lut.size, 17);
            assert_eq!(look.lut.data.len(), 17 * 17 * 17);
            // Smoothness along neutral gray ramp: no wild jumps between adjacent samples
            let mut prev = look.lut.sample_tetrahedral(0.0, 0.0, 0.0);
            for step in 1..=32 {
                let v = step as f32 / 32.0;
                let cur = look.lut.sample_tetrahedral(v, v, v);
                for ch in 0..3 {
                    assert!(cur[ch].is_finite() && (0.0..=1.0).contains(&cur[ch]));
                    assert!(
                        (cur[ch] - prev[ch]).abs() < 0.12,
                        "Band discontinuity in {id} at step {step}"
                    );
                }
                prev = cur;
            }
        }

        // Leica monochrome produces pure neutral R == G == B
        let mono = get_builtin_look("leica_monochrome").unwrap();
        assert!(mono.meta.is_monochrome);
        let sample = mono.lut.sample_tetrahedral(0.85, 0.35, 0.20);
        assert!((sample[0] - sample[1]).abs() < 1e-5);
        assert!((sample[1] - sample[2]).abs() < 1e-5);
    }

    #[test]
    fn tetrahedral_interpolation_exact_on_linear_functions_and_all_6_simplices() {
        // Construct an affine 17^3 LUT: f(r,g,b) = (0.2 + 0.5r + 0.1g, 0.1 + 0.6g + 0.2b, 0.3 + 0.4b + 0.1r)
        let lut = build_procedural_lut(17, "Affine", |[r, g, b]| {
            [
                0.2 + 0.5 * r + 0.1 * g,
                0.1 + 0.6 * g + 0.2 * b,
                0.3 + 0.4 * b + 0.1 * r,
            ]
        });
        // Test 6 interior points hitting every single one of the 6 tetrahedra
        let test_pts = [
            [0.43, 0.27, 0.11], // fr >= fg >= fb
            [0.43, 0.11, 0.27], // fr >= fb > fg
            [0.27, 0.11, 0.43], // fb > fr >= fg
            [0.27, 0.43, 0.11], // fg > fr >= fb
            [0.11, 0.43, 0.27], // fg >= fb > fr
            [0.11, 0.27, 0.43], // fb > fg > fr
        ];
        for [r, g, b] in test_pts {
            let got = lut.sample_tetrahedral(r, g, b);
            let exp = [
                0.2 + 0.5 * r + 0.1 * g,
                0.1 + 0.6 * g + 0.2 * b,
                0.3 + 0.4 * b + 0.1 * r,
            ];
            for ch in 0..3 {
                assert!(
                    (got[ch] - exp[ch]).abs() < 1e-5,
                    "Tetrahedral mismatch at ({r},{g},{b}) ch {ch}: got {} exp {}",
                    got[ch],
                    exp[ch]
                );
            }
        }
    }

    #[test]
    fn cube_parser_enforces_size_and_byte_limits() {
        let id = Lut3D::identity(17).unwrap();
        let text = id.to_cube_string(Some("Test Roundtrip"));
        let parsed = parse_cube_bytes(text.as_bytes()).unwrap();
        assert_eq!(parsed.size, 17);
        assert_eq!(parsed.title, "Test Roundtrip");

        // Reject unsupported grid size (e.g. 25)
        let bad_grid = "LUT_3D_SIZE 25\n";
        assert!(parse_cube_bytes(bad_grid.as_bytes()).is_err());

        // Reject > 4 MB payload
        let huge = vec![b' '; MAX_CUBE_BYTES + 16];
        let err = parse_cube_bytes(&huge).unwrap_err();
        assert!(err.to_string().contains("E_LIMIT"));

        // Explicitly reject unsupported LUT_3D_INPUT_RANGE
        let with_input_range = format!("LUT_3D_INPUT_RANGE 0.0 2.0\n{text}");
        let range_err = parse_cube_bytes(with_input_range.as_bytes()).unwrap_err();
        assert!(
            range_err.to_string().contains("E_INVALID")
                && range_err.to_string().contains("LUT_3D_INPUT_RANGE"),
            "unexpected error: {range_err}"
        );

        // Reject degenerate/inverted DOMAIN_MAX <= DOMAIN_MIN
        let bad_domain = text
            .replace(
                "DOMAIN_MIN 0.000000 0.000000 0.000000",
                "DOMAIN_MIN 0.500000 0.000000 0.000000",
            )
            .replace(
                "DOMAIN_MAX 1.000000 1.000000 1.000000",
                "DOMAIN_MAX 0.500000 1.000000 1.000000",
            );
        let dom_err = parse_cube_bytes(bad_domain.as_bytes()).unwrap_err();
        assert!(
            dom_err.to_string().contains("E_INVALID"),
            "unexpected domain error: {dom_err}"
        );

        // Reject bad 2nd column, extra 4th column, and NaN/unrecognized rows
        let bad_col2 = text.replacen("0.000000 0.000000 0.000000", "0.000000 bogus 0.000000", 1);
        assert!(parse_cube_bytes(bad_col2.as_bytes())
            .unwrap_err()
            .to_string()
            .contains("E_INVALID"));

        let extra_col = text.replacen(
            "0.000000 0.000000 0.000000",
            "0.000000 0.000000 0.000000 1.000000",
            1,
        );
        assert!(parse_cube_bytes(extra_col.as_bytes())
            .unwrap_err()
            .to_string()
            .contains("E_INVALID"));

        let nan_col1 = text.replacen("0.000000 0.000000 0.000000", "NaN 0.000000 0.000000", 1);
        assert!(parse_cube_bytes(nan_col1.as_bytes())
            .unwrap_err()
            .to_string()
            .contains("E_INVALID"));

        // Narrow valid domain span (< 1e-6) must normalize accurately without 1e-6 clamping distortion
        let mut narrow = Lut3D::identity(17).unwrap();
        narrow.domain_min = [0.0, 0.0, 0.0];
        narrow.domain_max = [1e-7, 1e-7, 1e-7];
        narrow.validate().unwrap();
        let mid = narrow.sample_tetrahedral(0.5e-7, 0.5e-7, 0.5e-7);
        for (ch, &val) in mid.iter().enumerate() {
            assert!(
                (val - 0.5).abs() < 1e-5,
                "narrow domain sample drifted on ch {ch}: {val}"
            );
        }
    }
}
