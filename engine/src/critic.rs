//! Deterministic physical quality gate (Critic v2) evaluated directly on Stage 14 sRGB `f32`
//! buffers with Before/After relative-delta baseline protection (per `docs/HARNESS.md` Section 4).

use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Serialize};

use crate::{
    analyze::haar_hh1_mad_sigma,
    icc::srgb_to_linear_ext,
    io_safe::ExifInfo,
    lut::get_builtin_look,
    pipeline::{eval_local_op_alpha, inv_geometry_uv, linear_rgb_to_oklab, luma_709},
    recipe::EditRecipe,
    regions::MaskSet,
};

#[derive(Debug, Clone, Copy, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct CriticExemptions {
    #[serde(default)]
    pub high_key: bool,
    #[serde(default)]
    pub low_key: bool,
    #[serde(default)]
    pub monochrome: bool,
    #[serde(default)]
    pub neon_cyber: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CriticCheck {
    pub id: String,
    /// `"PASS" | "WARN" | "FAIL"`
    pub status: String,
    pub value: f64,
    pub before_value: f64,
    pub delta: f64,
    pub threshold: String,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub suggestion: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CriticReport {
    /// `"PASS" | "WARN" | "FAIL"`
    pub verdict: String,
    /// `0..=100`
    pub score: i32,
    pub checks: Vec<CriticCheck>,
}

pub struct CriticInput<'a> {
    /// Geometry-aligned Before frame in Stage 14 sRGB `f32` `[0, 1]`.
    pub before_srgb: &'a [f32],
    /// Graded After frame in Stage 14 sRGB `f32` `[0, 1]`.
    pub after_srgb: &'a [f32],
    pub width: usize,
    pub height: usize,
    pub src_w: usize,
    pub src_h: usize,
    pub recipe: &'a EditRecipe,
    pub masks: Option<&'a MaskSet>,
    pub exif: Option<&'a ExifInfo>,
    pub exemptions: CriticExemptions,
}

fn round2(v: f64) -> f64 {
    (v * 100.0).round() / 100.0
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

/// Evaluate all 6 Critic v2 physical checks on Stage 14 sRGB `f32` buffers.
pub fn evaluate_critic_v2(input: &CriticInput<'_>) -> Result<CriticReport> {
    let w = input.width;
    let h = input.height;
    ensure!(
        w > 0 && h > 0,
        "E_INVALID: Critic v2 requires non-zero dimensions, got {w}x{h}"
    );
    let expected_len = w
        .checked_mul(h)
        .and_then(|px| px.checked_mul(3))
        .context("E_INVALID: Critic v2 dimensions overflow")?;
    ensure!(
        input.before_srgb.len() == expected_len && input.after_srgb.len() == expected_len,
        "E_INVALID: Critic v2 buffer length mismatch (expected {expected_len}, before={}, after={})",
        input.before_srgb.len(),
        input.after_srgb.len()
    );

    // Auto-detect built-in monochrome Look metadata (server-side factual metadata, not LLM-controlled)
    let mut exemptions = input.exemptions;
    if input.recipe.look.is_render_active() {
        if let Some(id) = input.recipe.look.look_id.as_deref() {
            if get_builtin_look(id).is_some_and(|b| b.meta.is_monochrome)
                && input.recipe.look.strength >= 50.0
            {
                exemptions.monochrome = true;
            }
        }
    }

    let step = (w.max(h) / 384).max(1);
    let mut sample_count = 0_u64;

    let mut before_hi_clip = 0_u64;
    let mut after_hi_clip = 0_u64;
    let mut before_sh_crush = 0_u64;
    let mut after_sh_crush = 0_u64;
    let mut before_oversat = 0_u64;
    let mut after_oversat = 0_u64;

    // Skin vector-weighted OKLab accumulators
    let mut skin_w_sum = 0.0_f64;
    let mut skin_b_a = 0.0_f64;
    let mut skin_b_b = 0.0_f64;
    let mut skin_a_a = 0.0_f64;
    let mut skin_a_b = 0.0_f64;
    let mut skin_a_chroma = 0.0_f64;
    let mut skin_b_chroma = 0.0_f64;

    let skin_mask = input.masks.and_then(|m| m.get("skin"));

    for y in (0..h).step_by(step) {
        let v_out = (y as f32 + 0.5) / h as f32;
        for x in (0..w).step_by(step) {
            let u_out = (x as f32 + 0.5) / w as f32;
            let o = (y * w + x) * 3;
            let br = input.before_srgb[o];
            let bg = input.before_srgb[o + 1];
            let bb = input.before_srgb[o + 2];
            let ar = input.after_srgb[o];
            let ag = input.after_srgb[o + 1];
            let ab = input.after_srgb[o + 2];

            sample_count += 1;

            // 1. Highlight clip: any channel >= 0.992
            if br >= 0.992 || bg >= 0.992 || bb >= 0.992 {
                before_hi_clip += 1;
            }
            if ar >= 0.992 || ag >= 0.992 || ab >= 0.992 {
                after_hi_clip += 1;
            }

            // 2. Shadow crush: sRGB luma < 0.02
            let b_luma = luma_709(br, bg, bb);
            let a_luma = luma_709(ar, ag, ab);
            if b_luma < 0.02 {
                before_sh_crush += 1;
            }
            if a_luma < 0.02 {
                after_sh_crush += 1;
            }

            // 4. Gamut oversat: high saturation + single-channel clipping
            let b_max = br.max(bg).max(bb);
            let b_min = br.min(bg).min(bb);
            if b_max >= 0.992 && b_min <= 0.04 && (b_max - b_min) / b_max.max(1e-4) > 0.85 {
                before_oversat += 1;
            }
            let a_max = ar.max(ag).max(ab);
            let a_min = ar.min(ag).min(ab);
            if a_max >= 0.992 && a_min <= 0.04 && (a_max - a_min) / a_max.max(1e-4) > 0.85 {
                after_oversat += 1;
            }

            // 3. Skin locus weight (from semantic skin mask if available, else OKLab detector on Before)
            let sw = if let Some(sm) = skin_mask {
                let (su, sv) = inv_geometry_uv(
                    u_out,
                    v_out,
                    input.src_w,
                    input.src_h,
                    &input.recipe.geometry,
                );
                f64::from(sm.sample_bilinear(su, sv))
            } else {
                let [bl, ba, bb_ok] = linear_rgb_to_oklab(
                    srgb_to_linear_ext(br),
                    srgb_to_linear_ext(bg),
                    srgb_to_linear_ext(bb),
                );
                let bc = ba.hypot(bb_ok);
                let bh = bb_ok.atan2(ba).to_degrees().rem_euclid(360.0);
                if (0.30..=0.86).contains(&bl)
                    && (0.022..=0.15).contains(&ba)
                    && (0.018..=0.14).contains(&bb_ok)
                    && (0.032..=0.185).contains(&bc)
                    && (22.0..=66.0).contains(&bh)
                {
                    1.0
                } else {
                    0.0
                }
            };

            if sw > 0.15 {
                let [_, ba, bb_ok] = linear_rgb_to_oklab(
                    srgb_to_linear_ext(br),
                    srgb_to_linear_ext(bg),
                    srgb_to_linear_ext(bb),
                );
                let [_, aa, ab_ok] = linear_rgb_to_oklab(
                    srgb_to_linear_ext(ar),
                    srgb_to_linear_ext(ag),
                    srgb_to_linear_ext(ab),
                );
                skin_w_sum += sw;
                skin_b_a += sw * f64::from(ba);
                skin_b_b += sw * f64::from(bb_ok);
                skin_b_chroma += sw * f64::from(ba.hypot(bb_ok));
                skin_a_a += sw * f64::from(aa);
                skin_a_b += sw * f64::from(ab_ok);
                skin_a_chroma += sw * f64::from(aa.hypot(ab_ok));
            }
        }
    }

    let denom = sample_count.max(1) as f64;
    let mut checks = Vec::with_capacity(6);
    let mut score = 100.0_f64;

    // --- Check 1: highlight_clip ---
    let b_hi_pct = (before_hi_clip as f64 / denom) * 100.0;
    let a_hi_pct = (after_hi_clip as f64 / denom) * 100.0;
    let d_hi = a_hi_pct - b_hi_pct;
    let (hi_status, hi_msg, hi_sug) = if exemptions.high_key {
        ("PASS", "高调意图豁免高光裁切检查".to_owned(), None)
    } else if d_hi > 4.5 || (a_hi_pct > 12.0 && a_hi_pct > b_hi_pct + 0.5) {
        score -= 32.0;
        (
            "FAIL",
            format!("高光溢出严重：{a_hi_pct:.2}%（原片 {b_hi_pct:.2}%，增量 {d_hi:+.2}%）"),
            Some(
                "降低 tone.highlights (-20..-40) 或调低 tone.exposure (-0.25..-0.5 EV)".to_owned(),
            ),
        )
    } else if d_hi > 1.8 {
        score -= 12.0;
        (
            "WARN",
            format!("高光裁切增加：{a_hi_pct:.2}%（增量 {d_hi:+.2}%）"),
            Some("轻压 tone.highlights (-12..-20) 或收紧 tone.whites".to_owned()),
        )
    } else {
        (
            "PASS",
            format!("高光受控：{a_hi_pct:.2}%（增量 {d_hi:+.2}%）"),
            None,
        )
    };
    checks.push(CriticCheck {
        id: "highlight_clip".to_owned(),
        status: hi_status.to_owned(),
        value: round2(a_hi_pct),
        before_value: round2(b_hi_pct),
        delta: round2(d_hi),
        threshold: "WARN > +1.8%; FAIL > +4.5% or (>12% & >before+0.5%)".to_owned(),
        message: hi_msg,
        suggestion: hi_sug,
    });

    // --- Check 2: shadow_crush ---
    let b_sh_pct = (before_sh_crush as f64 / denom) * 100.0;
    let a_sh_pct = (after_sh_crush as f64 / denom) * 100.0;
    let d_sh = a_sh_pct - b_sh_pct;
    let (sh_status, sh_msg, sh_sug) = if exemptions.low_key {
        ("PASS", "暗调意图豁免阴影死黑检查".to_owned(), None)
    } else if d_sh > 12.0 && a_sh_pct > b_sh_pct + 1.0 {
        score -= 28.0;
        (
            "FAIL",
            format!("阴影死黑面积过大：{a_sh_pct:.2}%（原片 {b_sh_pct:.2}%，增量 {d_sh:+.2}%）"),
            Some("抬升 tone.shadows (+18..+35) 或提升 tone.blacks (+10..+20)".to_owned()),
        )
    } else if d_sh > 5.0 {
        score -= 10.0;
        (
            "WARN",
            format!("阴影偏暗：{a_sh_pct:.2}%（增量 {d_sh:+.2}%）"),
            Some("适度抬升 tone.shadows (+10..+20) 保留暗部细节".to_owned()),
        )
    } else {
        (
            "PASS",
            format!("暗部层次健康：{a_sh_pct:.2}%（增量 {d_sh:+.2}%）"),
            None,
        )
    };
    checks.push(CriticCheck {
        id: "shadow_crush".to_owned(),
        status: sh_status.to_owned(),
        value: round2(a_sh_pct),
        before_value: round2(b_sh_pct),
        delta: round2(d_sh),
        threshold: "WARN > +5.0%; FAIL > +12.0% & after > before+1.0%".to_owned(),
        message: sh_msg,
        suggestion: sh_sug,
    });

    // --- Check 3: skin_locus (vector-weighted circular OKLab mean hue) ---
    let skin_area_pct = (skin_w_sum / denom) * 100.0;
    let before_skin_chroma = if skin_w_sum > 1e-6 {
        skin_b_chroma / skin_w_sum
    } else {
        0.0
    };
    let after_skin_chroma = if skin_w_sum > 1e-6 {
        skin_a_chroma / skin_w_sum
    } else {
        0.0
    };
    let before_skin_hue = if skin_w_sum > 1e-6 {
        (skin_b_b / skin_w_sum)
            .atan2(skin_b_a / skin_w_sum)
            .to_degrees()
            .rem_euclid(360.0)
    } else {
        45.0
    };
    let after_skin_hue = if skin_w_sum > 1e-6 {
        (skin_a_b / skin_w_sum)
            .atan2(skin_a_a / skin_w_sum)
            .to_degrees()
            .rem_euclid(360.0)
    } else {
        45.0
    };
    let hue_shift = (after_skin_hue - before_skin_hue + 540.0).rem_euclid(360.0) - 180.0;

    let (sk_status, sk_msg, sk_sug) = if exemptions.monochrome || exemptions.neon_cyber {
        ("PASS", "黑白/赛博风格豁免肤色色域检查".to_owned(), None)
    } else if skin_area_pct < 1.5 || after_skin_chroma < 0.025 {
        (
            "PASS",
            format!(
                "肤色占比 {skin_area_pct:.2}% 或色度 {after_skin_chroma:.3} 低于检测门槛，跳过"
            ),
            None,
        )
    } else if !(8.0..=72.0).contains(&after_skin_hue) || after_skin_chroma > 0.135 {
        score -= 34.0;
        let reason = if after_skin_chroma > 0.135 {
            format!("肤色过饱和（OKLab chroma={after_skin_chroma:.3} > 0.135）")
        } else if after_skin_hue < 8.0 || after_skin_hue > 240.0 {
            format!("肤色严重偏洋红/紫（OKLab hue={after_skin_hue:.1}°）")
        } else {
            format!("肤色严重偏绿/蜡黄（OKLab hue={after_skin_hue:.1}°）")
        };
        (
            "FAIL",
            reason,
            Some("回调 wb.tint / hsl.orange.h 与 hsl.orange.s (-10..-25)，或降低 look.strength 保护肤色".to_owned()),
        )
    } else if hue_shift.abs() > 12.0 || after_skin_chroma > 0.105 {
        score -= 14.0;
        (
            "WARN",
            format!(
                "肤色轻度偏移（hue={after_skin_hue:.1}°, Δ={hue_shift:+.1}°, chroma={after_skin_chroma:.3}）"
            ),
            Some("微调 hsl.orange.h / hsl.orange.s 或降低 color.saturation".to_owned()),
        )
    } else {
        (
            "PASS",
            format!(
                "肤色自然健康（hue={after_skin_hue:.1}°, Δ={hue_shift:+.1}°, chroma={after_skin_chroma:.3}）"
            ),
            None,
        )
    };
    checks.push(CriticCheck {
        id: "skin_locus".to_owned(),
        status: sk_status.to_owned(),
        value: round2(after_skin_hue),
        before_value: round2(before_skin_hue),
        delta: round2(hue_shift),
        threshold: "WARN |Δhue|>12° or chroma>0.105; FAIL hue<8°|>72° or chroma>0.135".to_owned(),
        message: sk_msg,
        suggestion: sk_sug,
    });
    let _ = before_skin_chroma;

    // --- Check 4: gamut_oversat ---
    let b_os_pct = (before_oversat as f64 / denom) * 100.0;
    let a_os_pct = (after_oversat as f64 / denom) * 100.0;
    let d_os = a_os_pct - b_os_pct;
    let (os_status, os_msg, os_sug) = if a_os_pct > 6.5 && a_os_pct > b_os_pct + 0.5 {
        score -= 28.0;
        (
            "FAIL",
            format!("色域单通道过饱和截断：{a_os_pct:.2}%（原片 {b_os_pct:.2}%）"),
            Some("降低 color.saturation (-15..-30) 或对应色相 hsl.*.s，避免色块断层".to_owned()),
        )
    } else if a_os_pct > 2.5 && a_os_pct > b_os_pct + 0.3 {
        score -= 10.0;
        (
            "WARN",
            format!("局部色彩饱和度偏高：{a_os_pct:.2}%（增量 {d_os:+.2}%）"),
            Some("略降 color.saturation 或 color.vibrance (-8..-15)".to_owned()),
        )
    } else {
        ("PASS", format!("色域饱和度安全：{a_os_pct:.2}%"), None)
    };
    checks.push(CriticCheck {
        id: "gamut_oversat".to_owned(),
        status: os_status.to_owned(),
        value: round2(a_os_pct),
        before_value: round2(b_os_pct),
        delta: round2(d_os),
        threshold: "WARN > 2.5%; FAIL > 6.5% (with before-baseline protection)".to_owned(),
        message: os_msg,
        suggestion: os_sug,
    });

    // --- Check 5: shadow_noise ---
    let max_local_ev = input
        .recipe
        .local_ops
        .iter()
        .filter(|op| op.is_render_active())
        .map(|op| op.adjust.exposure.max(0.0))
        .fold(0.0_f64, f64::max);
    let has_denoise =
        input.recipe.detail.denoise_luma >= 10.0 || input.recipe.detail.denoise_chroma >= 15.0;

    let noise_check = if let Some(iso) = input.exif.and_then(|e| e.iso).filter(|&v| v > 0.0) {
        let boost_stops = input.recipe.tone.exposure.max(0.0)
            + max_local_ev
            + (input.recipe.tone.shadows.max(0.0) / 55.0);
        let eff_iso = iso * 2.0_f64.powf(boost_stops);
        let grain_on_high_iso =
            eff_iso >= 1600.0 && input.recipe.grain.amount >= 8.0 && !has_denoise;
        if grain_on_high_iso {
            score -= 9.0;
            CriticCheck {
                id: "shadow_noise".to_owned(),
                status: "WARN".to_owned(),
                value: eff_iso.round(),
                before_value: iso.round(),
                delta: (eff_iso - iso).round(),
                threshold: "WARN effective_iso > 2400 or (>= 1600 with grain >= 8) without denoise"
                    .to_owned(),
                message: format!(
                    "高 ISO（等效 ISO {eff_iso:.0}）未先降噪却叠加合成胶片颗粒（grain.amount={:.0}），易放大粗糙数字噪点",
                    input.recipe.grain.amount
                ),
                suggestion: Some(
                    "先开启 detail.denoise_chroma (20..38) 与 detail.denoise_luma (12..26)，或将 grain.amount 降至 0..6"
                        .to_owned(),
                ),
            }
        } else if eff_iso > 2400.0 && !has_denoise {
            score -= 9.0;
            CriticCheck {
                id: "shadow_noise".to_owned(),
                status: "WARN".to_owned(),
                value: eff_iso.round(),
                before_value: iso.round(),
                delta: (eff_iso - iso).round(),
                threshold: "WARN effective_iso > 2400 or (>= 1600 with grain >= 8) without denoise"
                    .to_owned(),
                message: format!("提亮后等效 ISO 达 {eff_iso:.0} 且未开启降噪，暗部易出噪点"),
                suggestion: Some(
                    "增加 detail.denoise_chroma (20..38) 与 detail.denoise_luma (12..26)"
                        .to_owned(),
                ),
            }
        } else {
            CriticCheck {
                id: "shadow_noise".to_owned(),
                status: "PASS".to_owned(),
                value: eff_iso.round(),
                before_value: iso.round(),
                delta: (eff_iso - iso).round(),
                threshold: "WARN effective_iso > 2400 or (>= 1600 with grain >= 8) without denoise"
                    .to_owned(),
                message: format!("等效 ISO {eff_iso:.0}，噪点风险可控"),
                suggestion: None,
            }
        }
    } else {
        // No EXIF ISO -> fallback to shadow flat-region HH1 MAD noise amplification check
        let (before_sig, after_sig) =
            shadow_flat_hh1_sigma(input.before_srgb, input.after_srgb, w, h);
        // Require both absolute floor (> 0.018) and > 1.65x amplification relative to before_sig
        // so near-zero clean baselines cannot bypass detection.
        let noise_amplified = after_sig > 0.018 && after_sig > before_sig * 1.65;
        if noise_amplified && !has_denoise {
            score -= 9.0;
            CriticCheck {
                id: "shadow_noise".to_owned(),
                status: "WARN".to_owned(),
                value: round3(after_sig),
                before_value: round3(before_sig),
                delta: round3(after_sig - before_sig),
                threshold: "WARN shadow HH1 MAD > 0.018 & > 1.65x before".to_owned(),
                message: format!("暗部平坦区噪点增幅显著（MAD {before_sig:.4} -> {after_sig:.4}）"),
                suggestion: Some(
                    "适当开启 detail.denoise_luma (15..28) 与 detail.denoise_chroma (20..35)"
                        .to_owned(),
                ),
            }
        } else {
            CriticCheck {
                id: "shadow_noise".to_owned(),
                status: "PASS".to_owned(),
                value: round3(after_sig),
                before_value: round3(before_sig),
                delta: round3(after_sig - before_sig),
                threshold: "WARN shadow HH1 MAD > 0.018 & > 1.65x before".to_owned(),
                message: format!("暗部噪点平稳（MAD {after_sig:.4}）"),
                suggestion: None,
            }
        }
    };
    checks.push(noise_check);

    // --- Check 6: mask_halo ---
    let active_ops: Vec<_> = input
        .recipe
        .local_ops
        .iter()
        .filter(|op| op.is_render_active())
        .collect();
    let halo_check = if active_ops.is_empty() {
        CriticCheck {
            id: "mask_halo".to_owned(),
            status: "PASS".to_owned(),
            value: 0.0,
            before_value: 0.0,
            delta: 0.0,
            threshold: "WARN transition gradient jump > +0.045 & > 1.50x".to_owned(),
            message: "无启用局部蒙版层".to_owned(),
            suggestion: None,
        }
    } else {
        let (b_grad, a_grad, excess_delta) = measure_mask_transition_halo(input, &active_ops);
        if excess_delta > 0.045 && a_grad > b_grad * 1.50 {
            score -= 10.0;
            CriticCheck {
                id: "mask_halo".to_owned(),
                status: "WARN".to_owned(),
                value: round3(a_grad),
                before_value: round3(b_grad),
                delta: round3(excess_delta),
                threshold: "WARN transition gradient jump > +0.045 & > 1.50x".to_owned(),
                message: format!(
                    "局部蒙版过渡带出现明显亮度跳变光晕（梯度 {b_grad:.3} -> {a_grad:.3}）"
                ),
                suggestion: Some(
                    "增大局部层 feather 或减弱局部 exposure / clarity 跨度".to_owned(),
                ),
            }
        } else {
            CriticCheck {
                id: "mask_halo".to_owned(),
                status: "PASS".to_owned(),
                value: round3(a_grad),
                before_value: round3(b_grad),
                delta: round3(excess_delta),
                threshold: "WARN transition gradient jump > +0.045 & > 1.50x".to_owned(),
                message: format!("局部蒙版边缘过渡自然（梯度 {a_grad:.3}）"),
                suggestion: None,
            }
        }
    };
    checks.push(halo_check);

    let has_fail = checks.iter().any(|c| c.status == "FAIL");
    let has_warn = checks.iter().any(|c| c.status == "WARN");
    let verdict = if has_fail {
        "FAIL"
    } else if has_warn {
        "WARN"
    } else {
        "PASS"
    };

    Ok(CriticReport {
        verdict: verdict.to_owned(),
        score: score.round().clamp(0.0, 100.0) as i32,
        checks,
    })
}

fn shadow_flat_hh1_sigma(before: &[f32], after: &[f32], w: usize, h: usize) -> (f64, f64) {
    let step = (w.max(h) / 256).max(1);
    let sw = (w / step).max(4);
    let sh = (h / step).max(4);
    let mut b_y = vec![0.0_f32; sw * sh];
    let mut a_y = vec![0.0_f32; sw * sh];
    let mut is_shadow_block = vec![false; (sw / 2) * (sh / 2)];

    for sy in 0..sh {
        let y = (sy * step).min(h - 1);
        for sx in 0..sw {
            let x = (sx * step).min(w - 1);
            let o = (y * w + x) * 3;
            b_y[sy * sw + sx] = luma_709(before[o], before[o + 1], before[o + 2]);
            a_y[sy * sw + sx] = luma_709(after[o], after[o + 1], after[o + 2]);
        }
    }

    let hw = sw / 2;
    let hh = sh / 2;
    let mut b_coeffs = Vec::new();
    let mut a_coeffs = Vec::new();
    for by in 0..hh {
        let r0 = (by * 2) * sw;
        let r1 = r0 + sw;
        for bx in 0..hw {
            let x0 = bx * 2;
            let bm = (b_y[r0 + x0] + b_y[r0 + x0 + 1] + b_y[r1 + x0] + b_y[r1 + x0 + 1]) * 0.25;
            let b_span = b_y[r0 + x0]
                .max(b_y[r0 + x0 + 1])
                .max(b_y[r1 + x0])
                .max(b_y[r1 + x0 + 1])
                - b_y[r0 + x0]
                    .min(b_y[r0 + x0 + 1])
                    .min(b_y[r1 + x0])
                    .min(b_y[r1 + x0 + 1]);
            // Select dark, relatively flat shadow blocks (ignore high-contrast edges)
            if bm < 0.28 && b_span < 0.14 {
                is_shadow_block[by * hw + bx] = true;
                let bh = ((b_y[r0 + x0] - b_y[r0 + x0 + 1] - b_y[r1 + x0] + b_y[r1 + x0 + 1])
                    * 0.5)
                    .abs();
                let ah = ((a_y[r0 + x0] - a_y[r0 + x0 + 1] - a_y[r1 + x0] + a_y[r1 + x0 + 1])
                    * 0.5)
                    .abs();
                b_coeffs.push(bh);
                a_coeffs.push(ah);
            }
        }
    }

    if b_coeffs.len() < 16 {
        return (
            haar_hh1_mad_sigma(&b_y, sw, sh),
            haar_hh1_mad_sigma(&a_y, sw, sh),
        );
    }
    let mid = b_coeffs.len() / 2;
    b_coeffs.select_nth_unstable_by(mid, |x, y| x.total_cmp(y));
    a_coeffs.select_nth_unstable_by(mid, |x, y| x.total_cmp(y));
    (
        f64::from(b_coeffs[mid]) / 0.6745,
        f64::from(a_coeffs[mid]) / 0.6745,
    )
}

fn measure_mask_transition_halo(
    input: &CriticInput<'_>,
    active_ops: &[&crate::recipe::LocalOp],
) -> (f64, f64, f64) {
    let w = input.width;
    let h = input.height;
    let step = (w.max(h) / 256).max(1);
    let out_aspect = (w as f32) / (h as f32).max(1.0);

    let luma_at = |buf: &[f32], x: usize, y: usize| -> f32 {
        let o = (y * w + x) * 3;
        luma_709(buf[o], buf[o + 1], buf[o + 2])
    };

    let mut worst_failing: Option<(f64, f64, f64)> = None;
    let mut worst_passing: Option<(f64, f64, f64)> = None;

    for op in active_ops {
        let mut trans_b = 0.0_f64;
        let mut trans_a = 0.0_f64;
        let mut trans_n = 0_u64;
        let mut body_b = 0.0_f64;
        let mut body_a = 0.0_f64;
        let mut body_n = 0_u64;

        for y in (step..h.saturating_sub(step)).step_by(step) {
            let v_out = (y as f32 + 0.5) / h as f32;
            for x in (step..w.saturating_sub(step)).step_by(step) {
                let u_out = (x as f32 + 0.5) / w as f32;
                let o = (y * w + x) * 3;
                let alpha = eval_local_op_alpha(
                    op,
                    u_out,
                    v_out,
                    out_aspect,
                    input.src_w,
                    input.src_h,
                    &input.recipe.geometry,
                    input.masks,
                    srgb_to_linear_ext(input.before_srgb[o]),
                    srgb_to_linear_ext(input.before_srgb[o + 1]),
                    srgb_to_linear_ext(input.before_srgb[o + 2]),
                );

                let g_b = (luma_at(input.before_srgb, x + step, y)
                    - luma_at(input.before_srgb, x - step, y))
                .hypot(
                    luma_at(input.before_srgb, x, y + step)
                        - luma_at(input.before_srgb, x, y - step),
                );
                let g_a = (luma_at(input.after_srgb, x + step, y)
                    - luma_at(input.after_srgb, x - step, y))
                .hypot(
                    luma_at(input.after_srgb, x, y + step) - luma_at(input.after_srgb, x, y - step),
                );

                if alpha > 0.10 && alpha < 0.90 {
                    trans_b += f64::from(g_b);
                    trans_a += f64::from(g_a);
                    trans_n += 1;
                } else {
                    body_b += f64::from(g_b);
                    body_a += f64::from(g_a);
                    body_n += 1;
                }
            }
        }

        if trans_n >= 8 && body_n >= 8 {
            let tb = trans_b / trans_n as f64;
            let ta = trans_a / trans_n as f64;
            let bb = body_b / body_n as f64;
            let ba = body_a / body_n as f64;
            // Transition jump increment net of overall contrast change in interior/exterior
            let excess = (ta - tb) - (ba - bb).max(0.0);
            // Evaluate BOTH halo thresholds per layer before selecting the worst layer so a
            // high-excess non-triggering layer can never mask a truly haloing layer.
            if excess > 0.045 && ta > tb * 1.50 {
                if worst_failing.is_none_or(|(_, _, prev_ex)| excess > prev_ex) {
                    worst_failing = Some((tb, ta, excess));
                }
            } else if worst_passing.is_none_or(|(_, _, prev_ex)| excess > prev_ex) {
                worst_passing = Some((tb, ta, excess));
            }
        }
    }

    worst_failing.or(worst_passing).unwrap_or((0.0, 0.0, 0.0))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::pipeline::{render_pipeline, RenderOptions};
    use image::{Rgb, RgbImage};

    #[test]
    fn critic_v2_passes_identity_and_fails_extreme_exposure_clipping() {
        let img = RgbImage::from_fn(96, 96, |x, y| {
            let v = (80 + ((x + y) % 100)) as u8;
            Rgb([v, v, v])
        });
        let id = EditRecipe::default();
        let before = render_pipeline(&img, &id, &RenderOptions::default());

        let pass_rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &before.srgb_f32,
            width: before.width,
            height: before.height,
            src_w: before.width,
            src_h: before.height,
            recipe: &id,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        assert_eq!(pass_rep.verdict, "PASS");
        assert_eq!(pass_rep.score, 100);

        // Blow out highlights with +3.0 EV
        let mut blown = EditRecipe::default();
        blown.tone.exposure = 3.0;
        let after = render_pipeline(&img, &blown, &RenderOptions::default());
        let fail_rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after.srgb_f32,
            width: after.width,
            height: after.height,
            src_w: before.width,
            src_h: before.height,
            recipe: &blown,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        assert_eq!(fail_rep.verdict, "FAIL");
        assert!(fail_rep.score < 80);
        let hi_chk = fail_rep
            .checks
            .iter()
            .find(|c| c.id == "highlight_clip")
            .unwrap();
        assert_eq!(hi_chk.status, "FAIL");
        assert!(hi_chk.suggestion.is_some());

        // High-key exemption allows intentional high-key overexposure
        let exempt_rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after.srgb_f32,
            width: after.width,
            height: after.height,
            src_w: before.width,
            src_h: before.height,
            recipe: &blown,
            masks: None,
            exif: None,
            exemptions: CriticExemptions {
                high_key: true,
                ..CriticExemptions::default()
            },
        })
        .unwrap();
        let hi_exempt = exempt_rep
            .checks
            .iter()
            .find(|c| c.id == "highlight_clip")
            .unwrap();
        assert_eq!(hi_exempt.status, "PASS");
    }

    #[test]
    fn critic_v2_catches_green_skin_cast_and_high_iso_shadow_push() {
        let portrait = RgbImage::from_fn(96, 96, |x, y| {
            if (20..76).contains(&x) && (20..76).contains(&y) {
                Rgb([214, 166, 138]) // natural healthy peach skin
            } else {
                Rgb([70, 75, 85])
            }
        });
        let id = EditRecipe::default();
        let before = render_pipeline(&portrait, &id, &RenderOptions::default());

        // Severe green tint pushes skin out of healthy OKLab locus
        let mut bad_skin = EditRecipe::default();
        bad_skin.wb.mode = "custom".into();
        bad_skin.wb.tint = -135.0;
        bad_skin.tone.exposure = 1.5;
        bad_skin.tone.shadows = 60.0;
        let after = render_pipeline(&portrait, &bad_skin, &RenderOptions::default());

        let exif = ExifInfo {
            iso: Some(3200.0),
            ..ExifInfo::default()
        };
        let rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after.srgb_f32,
            width: after.width,
            height: after.height,
            src_w: before.width,
            src_h: before.height,
            recipe: &bad_skin,
            masks: None,
            exif: Some(&exif),
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let skin_chk = rep.checks.iter().find(|c| c.id == "skin_locus").unwrap();
        assert_eq!(skin_chk.status, "FAIL", "skin_chk={skin_chk:?}");
        let noise_chk = rep.checks.iter().find(|c| c.id == "shadow_noise").unwrap();
        assert_eq!(noise_chk.status, "WARN", "noise_chk={noise_chk:?}");
    }

    #[test]
    fn critic_v2_rejects_empty_and_mismatched_buffers() {
        let id = EditRecipe::default();
        // Zero dimensions -> Err
        assert!(evaluate_critic_v2(&CriticInput {
            before_srgb: &[],
            after_srgb: &[],
            width: 0,
            height: 0,
            src_w: 0,
            src_h: 0,
            recipe: &id,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .is_err());

        // Short buffer -> Err
        let full = vec![0.5_f32; 8 * 8 * 3];
        let short = vec![0.5_f32; 8 * 8 * 3 - 3];
        assert!(evaluate_critic_v2(&CriticInput {
            before_srgb: &full,
            after_srgb: &short,
            width: 8,
            height: 8,
            src_w: 8,
            src_h: 8,
            recipe: &id,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .is_err());

        // Overflowing dimensions -> Err
        assert!(evaluate_critic_v2(&CriticInput {
            before_srgb: &full,
            after_srgb: &full,
            width: usize::MAX / 2,
            height: 4,
            src_w: 8,
            src_h: 8,
            recipe: &id,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .is_err());
    }

    #[test]
    fn critic_v2_catches_noise_amplification_from_zero_noise_baseline() {
        let w = 64;
        let h = 64;
        // Pure flat dark shadow before buffer => before_sig == 0.0
        let before_srgb = vec![0.10_f32; w * h * 3];
        // Checkerboard shadow noise in after buffer => high HH1 MAD > 0.018
        let mut after_srgb = vec![0.10_f32; w * h * 3];
        for y in 0..h {
            for x in 0..w {
                let v = if (x + y) % 2 == 0 { 0.14_f32 } else { 0.06_f32 };
                let o = (y * w + x) * 3;
                after_srgb[o] = v;
                after_srgb[o + 1] = v;
                after_srgb[o + 2] = v;
            }
        }
        let rec = EditRecipe::default();
        let rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before_srgb,
            after_srgb: &after_srgb,
            width: w,
            height: h,
            src_w: w,
            src_h: h,
            recipe: &rec,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let noise_chk = rep.checks.iter().find(|c| c.id == "shadow_noise").unwrap();
        assert_eq!(noise_chk.status, "WARN", "noise_chk={noise_chk:?}");
    }

    #[test]
    fn critic_v2_evaluates_both_halo_thresholds_per_layer_before_picking_worst() {
        use crate::recipe::{LocalAdjust, LocalOp, LocalTarget};
        let w = 128;
        let h = 128;
        // Left half (x < 64) has strong pre-existing vertical edge gradient; right half (x >= 64) is flat mid-gray.
        let mut before_srgb = vec![0.5_f32; w * h * 3];
        let mut after_srgb = vec![0.5_f32; w * h * 3];
        for y in 0..h {
            for x in 0..w {
                let o = (y * w + x) * 3;
                if x < 64 {
                    // Alternating steep stripes => high baseline gradient tb ~ 0.40
                    let bv = if (x / 2) % 2 == 0 { 0.70_f32 } else { 0.30_f32 };
                    // Layer 1 transition around x in [24..40] gets +0.12 gradient jump (ratio ~ 1.30 <= 1.50)
                    let av = if (24..40).contains(&x) {
                        if (x / 2) % 2 == 0 {
                            0.82_f32
                        } else {
                            0.18_f32
                        }
                    } else {
                        bv
                    };
                    before_srgb[o..o + 3].fill(bv);
                    after_srgb[o..o + 3].fill(av);
                } else {
                    // Flat region => baseline gradient tb = 0.0.
                    // Layer 2 transition around x in [88..104] creates a crisp step jump (excess ~ 0.08, ratio >> 1.50).
                    let bv = 0.45_f32;
                    let av = if x >= 96 { 0.85_f32 } else { 0.45_f32 };
                    before_srgb[o..o + 3].fill(bv);
                    after_srgb[o..o + 3].fill(av);
                }
            }
        }

        let mut rec = EditRecipe::default();
        // Layer 1: larger excess on steep edge but ratio <= 1.50
        rec.local_ops.push(LocalOp {
            id: "layer_high_base".into(),
            name: "High base".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Linear {
                x0: 24.0 / 128.0,
                y0: 0.5,
                x1: 40.0 / 128.0,
                y1: 0.5,
            },
            adjust: LocalAdjust {
                exposure: 0.5,
                ..LocalAdjust::default()
            },
        });
        // Layer 2: true halo on flat region (excess > 0.045 AND ta > tb * 1.50)
        rec.local_ops.push(LocalOp {
            id: "layer_true_halo".into(),
            name: "True halo".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Linear {
                x0: 88.0 / 128.0,
                y0: 0.5,
                x1: 104.0 / 128.0,
                y1: 0.5,
            },
            adjust: LocalAdjust {
                exposure: 1.5,
                ..LocalAdjust::default()
            },
        });

        let rep = evaluate_critic_v2(&CriticInput {
            before_srgb: &before_srgb,
            after_srgb: &after_srgb,
            width: w,
            height: h,
            src_w: w,
            src_h: h,
            recipe: &rec,
            masks: None,
            exif: None,
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let halo_chk = rep.checks.iter().find(|c| c.id == "mask_halo").unwrap();
        assert_eq!(halo_chk.status, "WARN", "halo_chk={halo_chk:?}");
    }

    #[test]
    fn critic_v2_warns_iso_2000_shadow_lift_and_undenoised_high_iso_grain() {
        let img = RgbImage::from_pixel(64, 64, Rgb([42, 48, 62]));
        let before = render_pipeline(&img, &EditRecipe::default(), &RenderOptions::default());

        // Case 1: ISO 2000 + shadows=+40 without denoise => eff_iso ~ 3311 > 2400 -> WARN
        let mut rec_lift = EditRecipe::default();
        rec_lift.tone.shadows = 40.0;
        let after_lift = render_pipeline(&img, &rec_lift, &RenderOptions::default());
        let exif_2000 = ExifInfo {
            iso: Some(2000.0),
            ..ExifInfo::default()
        };
        let rep_lift = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after_lift.srgb_f32,
            width: after_lift.width,
            height: after_lift.height,
            src_w: 64,
            src_h: 64,
            recipe: &rec_lift,
            masks: None,
            exif: Some(&exif_2000),
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let chk_lift = rep_lift
            .checks
            .iter()
            .find(|c| c.id == "shadow_noise")
            .unwrap();
        assert_eq!(chk_lift.status, "WARN", "chk_lift={chk_lift:?}");

        // Case 2: ISO 1600 + grain.amount=10 without denoise => WARN against stacking synthetic grain
        let mut rec_grain = EditRecipe::default();
        rec_grain.grain.amount = 10.0;
        let after_grain = render_pipeline(&img, &rec_grain, &RenderOptions::default());
        let exif_1600 = ExifInfo {
            iso: Some(1600.0),
            ..ExifInfo::default()
        };
        let rep_grain = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after_grain.srgb_f32,
            width: after_grain.width,
            height: after_grain.height,
            src_w: 64,
            src_h: 64,
            recipe: &rec_grain,
            masks: None,
            exif: Some(&exif_1600),
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let chk_grain = rep_grain
            .checks
            .iter()
            .find(|c| c.id == "shadow_noise")
            .unwrap();
        assert_eq!(chk_grain.status, "WARN", "chk_grain={chk_grain:?}");
        assert!(
            chk_grain.message.contains("grain.amount"),
            "Expected explicit synthetic-grain warning, got: {}",
            chk_grain.message
        );

        // Case 3: Enabling denoise_chroma >= 15 / denoise_luma >= 10 clears the WARN to PASS
        rec_lift.detail.denoise_chroma = 22.0;
        rec_lift.detail.denoise_luma = 14.0;
        let after_clean = render_pipeline(&img, &rec_lift, &RenderOptions::default());
        let rep_clean = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after_clean.srgb_f32,
            width: after_clean.width,
            height: after_clean.height,
            src_w: 64,
            src_h: 64,
            recipe: &rec_lift,
            masks: None,
            exif: Some(&exif_2000),
            exemptions: CriticExemptions::default(),
        })
        .unwrap();
        let chk_clean = rep_clean
            .checks
            .iter()
            .find(|c| c.id == "shadow_noise")
            .unwrap();
        assert_eq!(chk_clean.status, "PASS", "chk_clean={chk_clean:?}");
    }
}
