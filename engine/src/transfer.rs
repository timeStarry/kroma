//! Semantic-aware reference style fingerprint extraction (`extract_style_ref`)
//! and skin-protected statistical reference transfer solver (`fit_reference_transfer`).

use image::RgbImage;
use serde::{Deserialize, Serialize};

use crate::{
    analyze::haar_hh1_mad_sigma,
    critic::{evaluate_critic_v2, CriticExemptions, CriticInput, CriticReport},
    icc::srgb_to_linear,
    io_safe::{resize_long_edge, ExifInfo},
    lut::builtin_looks,
    pipeline::{
        linear_rgb_to_oklab, linear_rgb_to_perceptual_hs, luma_709, render_pipeline, RenderOptions,
    },
    recipe::{
        ColorEdit, ColorGradingEdit, ColorWheel, CurveEdit, EditRecipe, GrainEdit, HslEdit,
        LookEdit, ToneEdit, WhiteBalanceEdit,
    },
    regions::MaskSet,
};

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct DominantHue {
    pub hue_deg: f64,
    pub weight: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct StyleSignature {
    pub black_lift: f64,
    pub white_point: f64,
    pub mid_luma: f64,
    pub contrast_iqr: f64,
    pub shadow_cast_ab: [f64; 2],
    pub midtone_cast_ab: [f64; 2],
    pub highlight_cast_ab: [f64; 2],
    pub mean_chroma: f64,
    pub chroma_p90: f64,
    pub dominant_non_skin_hues: Vec<DominantHue>,
    pub grain_level: f64,
    pub is_monochrome: bool,
    pub recommended_look_ids: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TransferResult {
    pub recipe: EditRecipe,
    pub signature: StyleSignature,
    pub critic: CriticReport,
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

fn round4(v: f64) -> f64 {
    (v * 10_000.0).round() / 10_000.0
}

fn percentile_hist(hist: &[u64], total: u64, frac: f64) -> f64 {
    if total == 0 || hist.is_empty() {
        return 0.0;
    }
    let target = ((total as f64) * frac.clamp(0.0, 1.0)).ceil() as u64;
    let mut acc = 0u64;
    let last = (hist.len() - 1) as f64;
    for (idx, &c) in hist.iter().enumerate() {
        acc += c;
        if acc >= target {
            return (idx as f64) / last;
        }
    }
    1.0
}

#[derive(Debug, Clone, Copy, Default)]
struct BandColorStat {
    weight: f64,
    mean_ok_hue: f64,
    mean_chroma: f64,
    mean_l: f64,
}

const HSL_BAND_CENTERS: [f32; 8] = [0.0, 30.0, 60.0, 120.0, 180.0, 240.0, 280.0, 320.0];

fn nearest_hsl_band(hue_deg: f32) -> usize {
    let mut best_i = 0usize;
    let mut best_d = f32::INFINITY;
    for (i, &c) in HSL_BAND_CENTERS.iter().enumerate() {
        let diff = (hue_deg - c).abs();
        let d = diff.min(360.0 - diff);
        if d < best_d {
            best_d = d;
            best_i = i;
        }
    }
    best_i
}

fn circular_delta_deg(from: f64, to: f64) -> f64 {
    (to - from + 540.0).rem_euclid(360.0) - 180.0
}

/// Extract decoupled photographic style fingerprint from a reference image.
pub fn extract_style_ref(ref_img: &RgbImage) -> StyleSignature {
    extract_style_with_bands(ref_img, None, true).0
}

fn extract_style_with_bands(
    img: &RgbImage,
    masks: Option<&MaskSet>,
    exclude_skin_for_cast: bool,
) -> (StyleSignature, [BandColorStat; 8]) {
    let small = resize_long_edge(img, 512);
    let w = small.width() as usize;
    let h = small.height() as usize;
    let n = (w * h).max(1);
    let raw = small.as_raw();

    let mut eotf = [0.0_f32; 256];
    for (i, slot) in eotf.iter_mut().enumerate() {
        *slot = srgb_to_linear(i as f32 / 255.0);
    }

    let mut srgb_luma_hist = [0u64; 256];
    let mut oklab_l_hist = [0u64; 512];
    let mut chroma_hist = [0u64; 256];
    let mut hue_bins = [0.0_f64; 36];
    let mut luma_plane = vec![0.0_f32; n];

    let mut sh_a = 0.0_f64;
    let mut sh_b = 0.0_f64;
    let mut sh_w = 0.0_f64;
    let mut mid_a = 0.0_f64;
    let mut mid_b = 0.0_f64;
    let mut mid_w = 0.0_f64;
    let mut hi_a = 0.0_f64;
    let mut hi_b = 0.0_f64;
    let mut hi_w = 0.0_f64;
    let mut chroma_sum = 0.0_f64;

    // Per-band accumulators for 8-band non-skin HSL fitting
    let mut band_w = [0.0_f64; 8];
    let mut band_a = [0.0_f64; 8];
    let mut band_b = [0.0_f64; 8];
    let mut band_c = [0.0_f64; 8];
    let mut band_l = [0.0_f64; 8];

    let skin_mask = masks.and_then(|m| m.get("skin"));

    for y in 0..h {
        let v = (y as f32 + 0.5) / h.max(1) as f32;
        for x in 0..w {
            let idx = y * w + x;
            let o = idx * 3;
            let r8 = raw[o];
            let g8 = raw[o + 1];
            let b8 = raw[o + 2];
            let ys = luma_709(
                f32::from(r8) / 255.0,
                f32::from(g8) / 255.0,
                f32::from(b8) / 255.0,
            );
            luma_plane[idx] = ys;
            srgb_luma_hist[((ys * 255.0 + 0.5) as usize).min(255)] += 1;

            let lr = eotf[r8 as usize];
            let lg = eotf[g8 as usize];
            let lb = eotf[b8 as usize];
            let [ol, oa, ob] = linear_rgb_to_oklab(lr, lg, lb);
            let ol_c = ol.clamp(0.0, 1.0);
            oklab_l_hist[((ol_c * 511.0 + 0.5) as usize).min(511)] += 1;
            let c = f64::from(oa.hypot(ob));
            chroma_sum += c;
            chroma_hist[((c / 0.35 * 255.0).round().clamp(0.0, 255.0)) as usize] += 1;

            let ok_hue = f64::from(ob.atan2(oa).to_degrees().rem_euclid(360.0));
            let is_skin = if let Some(sm) = skin_mask {
                let u = (x as f32 + 0.5) / w.max(1) as f32;
                sm.sample_bilinear(u, v) > 0.35
            } else {
                (0.30..=0.86).contains(&ol)
                    && (0.022..=0.15).contains(&oa)
                    && (0.018..=0.14).contains(&ob)
                    && (0.032..=0.185).contains(&c)
                    && (22.0..=66.0).contains(&ok_hue)
            };

            if !is_skin && c > 0.030 {
                let bin = ((ok_hue / 10.0) as usize).min(35);
                hue_bins[bin] += c;

                let (p_hue, p_sat, p_cmax) = linear_rgb_to_perceptual_hs(lr, lg, lb);
                if p_sat > 0.08 && p_cmax > 0.04 {
                    let b_idx = nearest_hsl_band(p_hue);
                    let w_px = f64::from(p_sat);
                    band_w[b_idx] += w_px;
                    band_a[b_idx] += f64::from(oa) * w_px;
                    band_b[b_idx] += f64::from(ob) * w_px;
                    band_c[b_idx] += c * w_px;
                    band_l[b_idx] += f64::from(ol_c) * w_px;
                }
            }

            let cast_w = if exclude_skin_for_cast && is_skin {
                0.10
            } else {
                // Downweight neon-saturated outliers so true illuminant / toning cast dominates
                (-c * c * 18.0).exp().max(0.15)
            };
            if ol_c < 0.32 {
                sh_a += f64::from(oa) * cast_w;
                sh_b += f64::from(ob) * cast_w;
                sh_w += cast_w;
            } else if ol_c <= 0.72 {
                mid_a += f64::from(oa) * cast_w;
                mid_b += f64::from(ob) * cast_w;
                mid_w += cast_w;
            } else {
                hi_a += f64::from(oa) * cast_w;
                hi_b += f64::from(ob) * cast_w;
                hi_w += cast_w;
            }
        }
    }

    let total = n as u64;
    let total_f = n as f64;
    let black_lift = percentile_hist(&srgb_luma_hist, total, 0.02);
    let white_point = percentile_hist(&srgb_luma_hist, total, 0.98);
    let p25 = percentile_hist(&oklab_l_hist, total, 0.25);
    let p50 = percentile_hist(&oklab_l_hist, total, 0.50);
    let p75 = percentile_hist(&oklab_l_hist, total, 0.75);
    let contrast_iqr = (p75 - p25).max(0.01);
    let mean_chroma = chroma_sum / total_f;
    let chroma_p90 = percentile_hist(&chroma_hist, total, 0.90) * 0.35;
    let is_monochrome = chroma_p90 < 0.018 && mean_chroma < 0.012;

    let sh_cast = if sh_w > 1e-6 {
        [sh_a / sh_w, sh_b / sh_w]
    } else {
        [0.0, 0.0]
    };
    let mid_cast = if mid_w > 1e-6 {
        [mid_a / mid_w, mid_b / mid_w]
    } else {
        [0.0, 0.0]
    };
    let hi_cast = if hi_w > 1e-6 {
        [hi_a / hi_w, hi_b / hi_w]
    } else {
        [0.0, 0.0]
    };

    let mut bands = [BandColorStat::default(); 8];
    for i in 0..8 {
        if band_w[i] > 1e-6 {
            let ma = band_a[i] / band_w[i];
            let mb = band_b[i] / band_w[i];
            bands[i] = BandColorStat {
                weight: band_w[i] / total_f,
                mean_ok_hue: mb.atan2(ma).to_degrees().rem_euclid(360.0),
                mean_chroma: band_c[i] / band_w[i],
                mean_l: band_l[i] / band_w[i],
            };
        }
    }

    // Dominant non-skin hues (Top 3)
    let hue_total: f64 = hue_bins.iter().sum();
    let mut ranked_hues: Vec<(usize, f64)> = hue_bins.iter().copied().enumerate().collect();
    ranked_hues.sort_by(|a, b| b.1.total_cmp(&a.1));
    let dominant_non_skin_hues = if hue_total > 1e-6 {
        ranked_hues
            .into_iter()
            .filter(|(_, w)| *w > hue_total * 0.06)
            .take(3)
            .map(|(bin, w)| DominantHue {
                hue_deg: (bin as f64) * 10.0 + 5.0,
                weight: round3(w / hue_total),
            })
            .collect()
    } else {
        Vec::new()
    };

    let hh1_sigma = haar_hh1_mad_sigma(&luma_plane, w, h);
    let grain_level = ((hh1_sigma - 0.005) / 0.045 * 100.0).clamp(0.0, 100.0);

    let mut sig = StyleSignature {
        black_lift: round3(black_lift),
        white_point: round3(white_point),
        mid_luma: round3(p50),
        contrast_iqr: round3(contrast_iqr),
        shadow_cast_ab: [round4(sh_cast[0]), round4(sh_cast[1])],
        midtone_cast_ab: [round4(mid_cast[0]), round4(mid_cast[1])],
        highlight_cast_ab: [round4(hi_cast[0]), round4(hi_cast[1])],
        mean_chroma: round4(mean_chroma),
        chroma_p90: round4(chroma_p90),
        dominant_non_skin_hues,
        grain_level: (grain_level * 10.0).round() / 10.0,
        is_monochrome,
        recommended_look_ids: Vec::new(),
    };
    sig.recommended_look_ids = rank_nearest_builtin_looks(&sig);
    (sig, bands)
}

fn rank_nearest_builtin_looks(sig: &StyleSignature) -> Vec<String> {
    let mut scored: Vec<(String, f64)> = Vec::new();
    for look in builtin_looks() {
        if sig.is_monochrome {
            let d = if look.meta.is_monochrome { 0.0 } else { 10.0 };
            scored.push((look.meta.id.clone(), d));
            continue;
        }
        if look.meta.is_monochrome {
            scored.push((look.meta.id.clone(), 20.0));
            continue;
        }
        // Probe LUT at shadow (0.16), mid (0.50), highlight (0.84) neutrals + black (0.0)
        let probe_ab = |v: f32| -> (f64, f64, f64) {
            let s = look.lut.sample_tetrahedral(v, v, v);
            let [l, a, b] = linear_rgb_to_oklab(
                srgb_to_linear(s[0]),
                srgb_to_linear(s[1]),
                srgb_to_linear(s[2]),
            );
            (f64::from(l), f64::from(a), f64::from(b))
        };
        let (l_blk, _, _) = probe_ab(0.0);
        let (l_sh, sh_a, sh_b) = probe_ab(0.18);
        let (l_mid, mid_a, mid_b) = probe_ab(0.50);
        let (l_hi, hi_a, hi_b) = probe_ab(0.84);
        let look_contrast = (l_hi - l_sh).max(0.1);
        let target_contrast = (sig.contrast_iqr * 1.9).clamp(0.25, 0.85);

        // Estimate saturation scaling of look using a mid-saturated probe
        let sat_in = [0.75_f32, 0.35, 0.35];
        let sat_out = look.lut.sample_tetrahedral(sat_in[0], sat_in[1], sat_in[2]);
        let [_, sa, sb] = linear_rgb_to_oklab(
            srgb_to_linear(sat_out[0]),
            srgb_to_linear(sat_out[1]),
            srgb_to_linear(sat_out[2]),
        );
        let look_sat_est = f64::from(sa.hypot(sb)) / 0.145;
        let ref_sat_est = (sig.mean_chroma / 0.085).clamp(0.4, 1.4);

        let dist = ((l_blk - sig.black_lift) * 2.5).powi(2)
            + ((l_mid - sig.mid_luma) * 1.4).powi(2)
            + ((look_contrast - target_contrast) * 1.6).powi(2)
            + ((sh_a - sig.shadow_cast_ab[0]) * 14.0).powi(2)
            + ((sh_b - sig.shadow_cast_ab[1]) * 14.0).powi(2)
            + ((mid_a - sig.midtone_cast_ab[0]) * 12.0).powi(2)
            + ((mid_b - sig.midtone_cast_ab[1]) * 12.0).powi(2)
            + ((hi_a - sig.highlight_cast_ab[0]) * 12.0).powi(2)
            + ((hi_b - sig.highlight_cast_ab[1]) * 12.0).powi(2)
            + ((look_sat_est - ref_sat_est) * 0.9).powi(2);

        scored.push((look.meta.id.clone(), dist));
    }
    scored.sort_by(|a, b| a.1.total_cmp(&b.1));
    scored.into_iter().take(3).map(|(id, _)| id).collect()
}

fn ab_delta_to_wheel(da: f64, db: f64, max_sat: f64) -> ColorWheel {
    let mag = da.hypot(db);
    if mag < 0.005 {
        return ColorWheel::default();
    }
    let hue = db.atan2(da).to_degrees().rem_euclid(360.0);
    let sat = (mag * 720.0).clamp(0.0, max_sat);
    ColorWheel {
        hue: (hue * 10.0).round() / 10.0,
        sat: sat.round(),
        luma: 0.0,
    }
}

/// Fit 8-band OKLab HSL from non-skin band distributions & `dominant_non_skin_hues`,
/// strictly protecting the orange skin channel when `protect_skin == true`.
fn fit_non_skin_hsl(
    work_bands: &[BandColorStat; 8],
    ref_bands: &[BandColorStat; 8],
    ref_sig: &StyleSignature,
    s: f64,
    protect_skin: bool,
) -> HslEdit {
    let mut hsl = HslEdit::default();
    let channels = hsl.channels_mut();

    for i in 0..8 {
        let wb = work_bands[i];
        if wb.weight < 0.012 {
            continue;
        }
        // Strictly guard primary skin band (orange, idx 1) when skin protection is enabled
        if protect_skin && i == 1 {
            continue;
        }
        // Adjacent warm bands (red=0, yellow=2) get conservative hue damping under skin protection
        let hue_guard = if protect_skin && matches!(i, 0 | 2) {
            0.35
        } else {
            1.0
        };

        let rb = ref_bands[i];
        let mut h_shift = 0.0_f64;
        let mut s_shift = 0.0_f64;
        let mut l_shift = 0.0_f64;

        if rb.weight >= 0.012 {
            let d_deg = circular_delta_deg(wb.mean_ok_hue, rb.mean_ok_hue).clamp(-28.0, 28.0);
            if d_deg.abs() >= 3.0 {
                h_shift = (d_deg / 30.0 * 100.0 * 0.55 * s * hue_guard).clamp(-45.0, 45.0);
            }
            let rel_c = (rb.mean_chroma - wb.mean_chroma) / wb.mean_chroma.max(0.04);
            s_shift = (rel_c * 55.0 * s).clamp(-40.0, 35.0);
            let dl = rb.mean_l - wb.mean_l;
            if dl.abs() >= 0.04 {
                l_shift = (dl * 95.0 * s).clamp(-32.0, 28.0);
            }
        } else if let Some((best_dom, d_deg)) = ref_sig
            .dominant_non_skin_hues
            .iter()
            .map(|dom| (dom, circular_delta_deg(wb.mean_ok_hue, dom.hue_deg)))
            .filter(|(_, d)| d.abs() <= 75.0)
            .min_by(|a, b| a.1.abs().total_cmp(&b.1.abs()))
        {
            // Pull non-skin band gently toward the nearest dominant reference hue (e.g. green -> cinema teal)
            let proximity = (1.0 - (d_deg.abs() / 90.0)).clamp(0.35, 1.0);
            let clamped_d = d_deg.clamp(-28.0, 28.0);
            let dom_w = (best_dom.weight * 2.2).clamp(0.45, 1.0) * proximity;
            if clamped_d.abs() >= 3.5 {
                h_shift =
                    (clamped_d / 30.0 * 100.0 * 0.58 * s * dom_w * hue_guard).clamp(-45.0, 45.0);
            }
            let rel_c = (ref_sig.mean_chroma - wb.mean_chroma) / wb.mean_chroma.max(0.045);
            s_shift = (rel_c * 45.0 * s * dom_w).clamp(-38.0, 28.0);
            let dl = ref_sig.mid_luma - wb.mean_l;
            if dl.abs() >= 0.05 {
                l_shift = (dl * 65.0 * s * dom_w).clamp(-26.0, 22.0);
            }
        } else if wb.mean_chroma > ref_sig.mean_chroma + 0.04 {
            // Reference lacks this band and is globally more muted: softly tame loud off-palette saturation
            let rel_c = (ref_sig.mean_chroma - wb.mean_chroma) / wb.mean_chroma.max(0.05);
            s_shift = (rel_c * 35.0 * s).clamp(-32.0, 0.0);
        }

        channels[i].h = h_shift.round();
        channels[i].s = s_shift.round();
        channels[i].l = l_shift.round();
    }

    hsl.canonicalize();
    hsl
}

/// Skin-protected semantic-aware reference transfer solver.
pub fn fit_reference_transfer(
    work_img: &RgbImage,
    masks: Option<&MaskSet>,
    ref_img: &RgbImage,
    strength: f64,
    protect_skin: bool,
    exif: Option<&ExifInfo>,
) -> TransferResult {
    let s = (strength / 100.0).clamp(0.0, 1.0);
    let (ref_sig, ref_bands) = extract_style_with_bands(ref_img, None, true);
    let (work_sig, work_bands) = extract_style_with_bands(work_img, masks, protect_skin);

    let mut recipe = EditRecipe::default();

    // 1. Tone transfer (anti-overflow exposure, contrast IQR, highlight/white/black anchor)
    let ratio = (ref_sig.mid_luma.max(0.08) / work_sig.mid_luma.max(0.08)).clamp(0.5, 2.0);
    let mut exposure = (ratio.log2() * 1.9 * s).clamp(-1.35, 1.35);
    if exposure > 0.0 && work_sig.white_point > 0.88 {
        let hr = ((0.97 - work_sig.white_point) / 0.09).clamp(0.15, 1.0);
        exposure *= hr;
    }

    let contrast =
        (((ref_sig.contrast_iqr - work_sig.contrast_iqr) * 165.0) * s).clamp(-35.0, 42.0);
    let highlights =
        (((ref_sig.white_point - work_sig.white_point) * 140.0) * s).clamp(-55.0, 35.0);
    let blacks = (((ref_sig.black_lift - work_sig.black_lift) * 260.0) * s).clamp(-35.0, 40.0);

    recipe.tone = ToneEdit {
        exposure: (exposure * 100.0).round() / 100.0,
        contrast: contrast.round(),
        highlights: highlights.round(),
        shadows: if ref_sig.black_lift > work_sig.black_lift + 0.03 {
            ((ref_sig.black_lift - work_sig.black_lift) * 160.0 * s)
                .clamp(0.0, 32.0)
                .round()
        } else {
            0.0
        },
        whites: 0.0,
        blacks: blacks.round(),
    };

    // Subtle film black-lift tone curve if reference has genuinely faded blacks
    if ref_sig.black_lift > 0.045 && ref_sig.black_lift > work_sig.black_lift + 0.02 {
        let lift = ((ref_sig.black_lift - work_sig.black_lift) * 0.65 * s).clamp(0.0, 0.085);
        if lift >= 0.012 {
            recipe.curve = CurveEdit {
                rgb: vec![
                    [0.0, (lift * 1000.0).round() / 1000.0],
                    [0.25, (0.25 + lift * 0.35).min(0.32)],
                    [0.75, 0.75],
                    [
                        1.0,
                        (1.0 - (0.98 - ref_sig.white_point).clamp(0.0, 0.04) * s),
                    ],
                ],
                ..CurveEdit::default()
            };
        }
    }

    // 2. Monochrome vs Color transfer
    if ref_sig.is_monochrome {
        recipe.look = LookEdit {
            look_id: Some("leica_monochrome".to_owned()),
            strength: (s * 100.0).clamp(0.0, 100.0).round(),
        };
    } else {
        // WB gentle alignment (60% of midtone cast) + 3-Way Color Grading (including residual 40% midtone atmosphere)
        let wb_damp = if protect_skin { 0.38 } else { 0.58 };
        let raw_mid_a = (ref_sig.midtone_cast_ab[0] - work_sig.midtone_cast_ab[0]) * s;
        let raw_mid_b = (ref_sig.midtone_cast_ab[1] - work_sig.midtone_cast_ab[1]) * s;
        let temp_shift = (raw_mid_b * wb_damp * 18_000.0).clamp(-1400.0, 1800.0);
        let tint_shift = (raw_mid_a * wb_damp * 420.0).clamp(-26.0, 26.0);
        if temp_shift.abs() >= 60.0 || tint_shift.abs() >= 2.0 {
            recipe.wb = WhiteBalanceEdit {
                mode: "custom".to_owned(),
                temp: ((5500.0 + temp_shift) / 10.0).round() * 10.0,
                tint: tint_shift.round(),
            };
        }

        // 3-Way Color Grading from decoupled shadow / midtone / highlight casts
        let max_wheel_sat = if protect_skin { 38.0 } else { 52.0 };
        let mid_max_sat = if protect_skin { 22.0 } else { 34.0 };
        let mid_resid = 1.0 - wb_damp;
        let sh_da = (ref_sig.shadow_cast_ab[0] - work_sig.shadow_cast_ab[0]) * s;
        let sh_db = (ref_sig.shadow_cast_ab[1] - work_sig.shadow_cast_ab[1]) * s;
        let hi_da = (ref_sig.highlight_cast_ab[0] - work_sig.highlight_cast_ab[0]) * s;
        let hi_db = (ref_sig.highlight_cast_ab[1] - work_sig.highlight_cast_ab[1]) * s;
        recipe.color_grading = ColorGradingEdit {
            shadows: ab_delta_to_wheel(sh_da, sh_db, max_wheel_sat),
            midtones: ab_delta_to_wheel(raw_mid_a * mid_resid, raw_mid_b * mid_resid, mid_max_sat),
            highlights: ab_delta_to_wheel(hi_da, hi_db, max_wheel_sat * 0.85),
            balance: 0.0,
            blending: 60.0,
        };

        // 8-Band OKLab HSL transfer on non-skin hues (orange skin band protected)
        recipe.hsl = fit_non_skin_hsl(&work_bands, &ref_bands, &ref_sig, s, protect_skin);

        // Chroma match
        let d_chroma = ref_sig.mean_chroma - work_sig.mean_chroma;
        let sat = (d_chroma * 340.0 * s).clamp(-40.0, if protect_skin { 18.0 } else { 32.0 });
        let vib = (d_chroma * 220.0 * s).clamp(-25.0, if protect_skin { 22.0 } else { 35.0 });
        recipe.color = ColorEdit {
            vibrance: vib.round(),
            saturation: sat.round(),
        };

        // Blend top recommended built-in LUT gently to capture film character
        if s > 0.08 {
            if let Some(top_id) = ref_sig.recommended_look_ids.first() {
                let look_str = (s * if protect_skin { 35.0 } else { 45.0 }).round();
                if look_str >= 5.0 {
                    recipe.look = LookEdit {
                        look_id: Some(top_id.clone()),
                        strength: look_str,
                    };
                }
            }
        }
    }

    // 3. Organic grain transfer when reference is visibly grainier
    if ref_sig.grain_level > work_sig.grain_level + 10.0 {
        recipe.grain = GrainEdit {
            amount: ((ref_sig.grain_level - work_sig.grain_level) * 0.55 * s)
                .clamp(0.0, 38.0)
                .round(),
            size: 28.0,
            roughness: 50.0,
        };
    }

    recipe.canonicalize();

    // 4. Sandbox render & Critic v2 verification + 1-step deterministic self-repair on FAIL
    let eval_img = resize_long_edge(work_img, 512);
    let before = render_pipeline(&eval_img, &EditRecipe::default(), &RenderOptions::default());
    let render_and_crit = |rec: &EditRecipe| -> CriticReport {
        let after = render_pipeline(
            &eval_img,
            rec,
            &RenderOptions {
                masks,
                ..RenderOptions::default()
            },
        );
        evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after.srgb_f32,
            width: after.width,
            height: after.height,
            src_w: eval_img.width() as usize,
            src_h: eval_img.height() as usize,
            recipe: rec,
            masks,
            exif,
            exemptions: CriticExemptions {
                monochrome: ref_sig.is_monochrome,
                ..CriticExemptions::default()
            },
        })
        .unwrap_or_else(|_| CriticReport {
            verdict: "FAIL".to_owned(),
            score: 0,
            checks: Vec::new(),
        })
    };

    let mut critic = render_and_crit(&recipe);
    if critic.verdict == "FAIL" {
        for chk in &critic.checks {
            if chk.status != "FAIL" {
                continue;
            }
            match chk.id.as_str() {
                "highlight_clip" => {
                    recipe.tone.exposure = (recipe.tone.exposure - 0.35).clamp(-5.0, 5.0);
                    recipe.tone.highlights = (recipe.tone.highlights - 25.0).clamp(-100.0, 100.0);
                }
                "shadow_crush" => {
                    recipe.tone.shadows = (recipe.tone.shadows + 25.0).clamp(-100.0, 100.0);
                    recipe.tone.blacks = (recipe.tone.blacks + 15.0).clamp(-100.0, 100.0);
                }
                "skin_locus" if protect_skin => {
                    recipe.wb.temp = 5500.0 + (recipe.wb.temp - 5500.0) * 0.4;
                    recipe.wb.tint *= 0.3;
                    recipe.color_grading.shadows.sat *= 0.5;
                    recipe.color_grading.midtones.sat *= 0.4;
                    recipe.color_grading.highlights.sat *= 0.4;
                    recipe.color.saturation = recipe.color.saturation.min(0.0);
                    recipe.hsl.red.h = 0.0;
                    recipe.hsl.orange.h = 0.0;
                    recipe.hsl.yellow.h = 0.0;
                    recipe.hsl.orange.s = (recipe.hsl.orange.s - 12.0).clamp(-100.0, 100.0);
                    if recipe.look.look_id.is_some() {
                        recipe.look.strength *= 0.5;
                    }
                }
                "gamut_oversat" => {
                    recipe.color.saturation = (recipe.color.saturation - 20.0).clamp(-100.0, 100.0);
                    recipe.color.vibrance = (recipe.color.vibrance - 15.0).clamp(-100.0, 100.0);
                }
                _ => {}
            }
        }
        recipe.canonicalize();
        critic = render_and_crit(&recipe);
    }

    TransferResult {
        recipe,
        signature: ref_sig,
        critic,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::Rgb;

    #[test]
    fn extract_style_ref_identifies_monochrome_and_warm_references() {
        let bw = RgbImage::from_fn(96, 96, |x, y| {
            let v = ((x + y) % 220 + 15) as u8;
            Rgb([v, v, v])
        });
        let sig_bw = extract_style_ref(&bw);
        assert!(sig_bw.is_monochrome);
        assert_eq!(
            sig_bw.recommended_look_ids.first().map(String::as_str),
            Some("leica_monochrome")
        );

        let warm = RgbImage::from_fn(96, 96, |x, y| {
            let v = ((x + y) % 120 + 70) as f32 / 255.0;
            Rgb([
                (v * 245.0).min(255.0) as u8,
                (v * 205.0).min(255.0) as u8,
                (v * 145.0).min(255.0) as u8,
            ])
        });
        let sig_warm = extract_style_ref(&warm);
        assert!(!sig_warm.is_monochrome);
        assert!(sig_warm.midtone_cast_ab[1] > 0.02);
        assert_eq!(sig_warm.recommended_look_ids.len(), 3);
    }

    #[test]
    fn fit_reference_transfer_fits_non_skin_hsl_midtones_exif_and_protects_skin() {
        // Portrait with healthy peach skin + bright green foliage background
        let portrait = RgbImage::from_fn(96, 96, |x, y| {
            if (26..70).contains(&x) && (26..70).contains(&y) {
                Rgb([214, 166, 138]) // healthy skin
            } else {
                Rgb([68, 178, 72]) // vibrant foliage green
            }
        });
        // Stylized moody dark-teal reference (shifted greens toward dark cyan-teal + cool midtone cast)
        let ref_img = RgbImage::from_fn(96, 96, |x, y| {
            let v = ((x + y) % 80 + 45) as f32 / 255.0;
            Rgb([(v * 55.0) as u8, (v * 142.0) as u8, (v * 150.0) as u8])
        });
        let exif = ExifInfo {
            iso: Some(6400.0),
            ..ExifInfo::default()
        };
        let res = fit_reference_transfer(&portrait, None, &ref_img, 65.0, true, Some(&exif));
        res.recipe.validate().unwrap();
        // Skin band (orange) strictly protected from hue shift, and skin_locus must not FAIL
        assert_eq!(res.recipe.hsl.orange.h, 0.0);
        let skin_chk = res
            .critic
            .checks
            .iter()
            .find(|c| c.id == "skin_locus")
            .unwrap();
        assert_ne!(
            skin_chk.status, "FAIL",
            "Skin protection failed under reference transfer: {skin_chk:?}"
        );
        // Non-skin foliage green band & midtones color grading actively transfer reference mood
        assert!(
            !res.recipe.hsl.green.is_identity(),
            "Expected non-skin green HSL fit, got {:?}",
            res.recipe.hsl
        );
        assert!(
            res.recipe.color_grading.midtones.sat > 0.0,
            "Expected midtones atmosphere transfer, got {:?}",
            res.recipe.color_grading.midtones
        );
        // EXIF ISO 6400 propagated cleanly into Critic v2 shadow_noise check
        let noise_chk = res
            .critic
            .checks
            .iter()
            .find(|c| c.id == "shadow_noise")
            .unwrap();
        assert_eq!(noise_chk.before_value, 6400.0);
    }
}
