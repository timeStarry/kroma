//! Batch lighting/WB clustering (`cluster_batch`), anchor adaptive propagation with
//! semantic mask rebinding (`propagate_anchor`), and Top-9 high-res 3x3 contact sheet
//! rendering (`render_contact_sheet`).

use std::path::Path;

use anyhow::{ensure, Context, Result};
use image::{imageops, Rgb, RgbImage};
use serde::{Deserialize, Serialize};

use crate::{
    analyze::analyze_optical_image,
    critic::{evaluate_critic_v2, CriticExemptions, CriticInput, CriticReport},
    icc::srgb_to_linear_ext,
    io_safe::{load_oriented_image, resize_long_edge, write_jpeg_444, write_png},
    lut::Lut3D,
    pipeline::{
        draw_badge, linear_rgb_to_oklab, render_pipeline, resolve_active_look,
        validate_semantic_masks, RenderOptions,
    },
    recipe::EditRecipe,
    regions::MaskSet,
};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BatchClusterInput {
    pub asset_id: String,
    pub thumb_path: String,
    #[serde(default)]
    pub exif: Option<serde_json::Value>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BatchCluster {
    pub cluster_id: String,
    pub anchor_asset_id: String,
    pub asset_ids: Vec<String>,
    pub ev_std: f64,
    pub cct_std: f64,
    pub label: String,
}

#[derive(Debug, Clone)]
struct ItemFeature {
    asset_id: String,
    ev_proxy: f64,
    cct_k: f64,
    mired: f64,
    is_night: bool,
    clip_penalty: f64,
    vec: [f64; 3], // normalized [ev / 1.1, (mired - 182) / 55, night * 1.4]
}

fn round2(v: f64) -> f64 {
    (v * 100.0).round() / 100.0
}

fn dist2(a: [f64; 3], b: [f64; 3]) -> f64 {
    (a[0] - b[0]).powi(2) + (a[1] - b[1]).powi(2) + (a[2] - b[2]).powi(2)
}

/// Deterministic lighting & color-temperature clustering for batch workflows.
pub fn cluster_batch(
    items: &[BatchClusterInput],
    max_clusters: Option<usize>,
) -> Result<Vec<BatchCluster>> {
    ensure!(
        !items.is_empty(),
        "E_INVALID: cluster_batch items cannot be empty"
    );
    let max_k = max_clusters.unwrap_or(6).clamp(1, 16).min(items.len());

    let mut feats = Vec::with_capacity(items.len());
    for item in items {
        let loaded = load_oriented_image(Path::new(&item.thumb_path))
            .with_context(|| format!("E_DECODE: Failed loading thumb for {}", item.asset_id))?;
        let mut exif = loaded.exif;
        if let Some(ov) = &item.exif {
            exif.merge_from_json(ov);
        }
        let analysis = analyze_optical_image(&loaded.rgb, &exif);
        let luma_lin = analysis.oklab_percentiles.p50.max(0.03).powi(3);
        let ev_proxy = (luma_lin / 0.18).log2();
        let cct_k = analysis.auto_wb.temp.clamp(2000.0, 15_000.0);
        let mired = 1_000_000.0 / cct_k;
        let night_val = if analysis.is_night_scene { 1.4 } else { 0.0 };
        feats.push(ItemFeature {
            asset_id: item.asset_id.clone(),
            ev_proxy,
            cct_k,
            mired,
            is_night: analysis.is_night_scene,
            clip_penalty: analysis.highlight_clip_ratio + analysis.shadow_clip_ratio,
            vec: [ev_proxy / 1.1, (mired - 181.8) / 55.0, night_val],
        });
    }

    // Choose k deterministically by farthest-first seeding until intra-cluster spread converges
    let mut k = 1usize;
    let mut best_assign = vec![0usize; feats.len()];
    let mut best_centers = vec![mean_vec(&feats, &(0..feats.len()).collect::<Vec<_>>())];

    while k < max_k {
        let max_spread = (0..k)
            .map(|c| {
                let idxs: Vec<usize> = best_assign
                    .iter()
                    .enumerate()
                    .filter(|(_, &a)| a == c)
                    .map(|(i, _)| i)
                    .collect();
                if idxs.len() < 2 {
                    return 0.0_f64;
                }
                let (ev_min, ev_max) = idxs
                    .iter()
                    .fold((f64::INFINITY, f64::NEG_INFINITY), |(mn, mx), &i| {
                        (mn.min(feats[i].ev_proxy), mx.max(feats[i].ev_proxy))
                    });
                let (m_min, m_max) = idxs
                    .iter()
                    .fold((f64::INFINITY, f64::NEG_INFINITY), |(mn, mx), &i| {
                        (mn.min(feats[i].mired), mx.max(feats[i].mired))
                    });
                ((ev_max - ev_min) / 1.25).max((m_max - m_min) / 65.0)
            })
            .fold(0.0_f64, f64::max);

        if max_spread < 1.0 {
            break;
        }
        k += 1;
        let (assign, centers) = kmeans_deterministic(&feats, k);
        best_assign = assign;
        best_centers = centers;
    }

    let mut clusters = Vec::new();
    let mut cluster_idx = 0usize;
    for (c, &center) in best_centers.iter().enumerate() {
        let members: Vec<usize> = best_assign
            .iter()
            .enumerate()
            .filter(|(_, &a)| a == c)
            .map(|(i, _)| i)
            .collect();
        if members.is_empty() {
            continue;
        }
        cluster_idx += 1;

        // Anchor = closest to centroid with light tie-break favoring clean non-clipped exposure
        let anchor_i = *members
            .iter()
            .min_by(|&&a, &&b| {
                let sa = dist2(feats[a].vec, center) + feats[a].clip_penalty * 0.4;
                let sb = dist2(feats[b].vec, center) + feats[b].clip_penalty * 0.4;
                sa.total_cmp(&sb)
            })
            .expect("non-empty cluster");

        let n = members.len() as f64;
        let ev_mean = members.iter().map(|&i| feats[i].ev_proxy).sum::<f64>() / n;
        let cct_mean = members.iter().map(|&i| feats[i].cct_k).sum::<f64>() / n;
        let ev_std = (members
            .iter()
            .map(|&i| (feats[i].ev_proxy - ev_mean).powi(2))
            .sum::<f64>()
            / n)
            .sqrt();
        let cct_std = (members
            .iter()
            .map(|&i| (feats[i].cct_k - cct_mean).powi(2))
            .sum::<f64>()
            / n)
            .sqrt();
        let night_ratio = members.iter().filter(|&&i| feats[i].is_night).count() as f64 / n;

        let label = if night_ratio >= 0.5 || ev_mean < -1.5 {
            "夜景/低照度".to_owned()
        } else if cct_mean > 6400.0 {
            "冷调蓝天/阴影".to_owned()
        } else if cct_mean < 4500.0 {
            "暖光室内/黄金时刻".to_owned()
        } else if ev_mean > 0.65 {
            "高调强光".to_owned()
        } else {
            "日光标准".to_owned()
        };

        clusters.push(BatchCluster {
            cluster_id: format!("cluster_{cluster_idx}"),
            anchor_asset_id: feats[anchor_i].asset_id.clone(),
            asset_ids: members
                .into_iter()
                .map(|i| feats[i].asset_id.clone())
                .collect(),
            ev_std: round2(ev_std),
            cct_std: cct_std.round(),
            label,
        });
    }

    Ok(clusters)
}

fn mean_vec(feats: &[ItemFeature], indices: &[usize]) -> [f64; 3] {
    if indices.is_empty() {
        return [0.0; 3];
    }
    let mut sum = [0.0; 3];
    for &i in indices {
        for (s, v) in sum.iter_mut().zip(feats[i].vec) {
            *s += v;
        }
    }
    let inv = 1.0 / indices.len() as f64;
    [sum[0] * inv, sum[1] * inv, sum[2] * inv]
}

fn kmeans_deterministic(feats: &[ItemFeature], k: usize) -> (Vec<usize>, Vec<[f64; 3]>) {
    // Deterministic farthest-first seeding (0 -> farthest from all chosen centers)
    let mut centers = Vec::with_capacity(k);
    centers.push(feats[0].vec);
    while centers.len() < k {
        let mut best_idx = 0usize;
        let mut best_d = -1.0_f64;
        for (i, f) in feats.iter().enumerate() {
            let min_d = centers
                .iter()
                .map(|&c| dist2(f.vec, c))
                .fold(f64::INFINITY, f64::min);
            if min_d > best_d {
                best_d = min_d;
                best_idx = i;
            }
        }
        centers.push(feats[best_idx].vec);
    }

    let mut assign = vec![0usize; feats.len()];
    for _ in 0..12 {
        let mut changed = false;
        for (i, f) in feats.iter().enumerate() {
            let best_c = centers
                .iter()
                .enumerate()
                .min_by(|(_, a), (_, b)| dist2(f.vec, **a).total_cmp(&dist2(f.vec, **b)))
                .map(|(idx, _)| idx)
                .unwrap_or(0);
            if assign[i] != best_c {
                assign[i] = best_c;
                changed = true;
            }
        }
        for (c, center) in centers.iter_mut().enumerate() {
            let members: Vec<usize> = assign
                .iter()
                .enumerate()
                .filter(|(_, &a)| a == c)
                .map(|(i, _)| i)
                .collect();
            if !members.is_empty() {
                *center = mean_vec(feats, &members);
            }
        }
        if !changed {
            break;
        }
    }

    (assign, centers)
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PropagateTargetInput {
    pub asset_id: String,
    pub work_path: String,
    #[serde(default)]
    pub masks_dir: Option<String>,
    pub out_preview_path: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PropagateItemResult {
    pub asset_id: String,
    pub recipe: EditRecipe,
    pub critic: CriticReport,
    pub deviation_score: f64,
    pub delta_ev: f64,
    pub delta_cct: f64,
    pub is_outlier: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PropagateBatchResult {
    pub results: Vec<PropagateItemResult>,
    pub skipped_geometric_shapes: bool,
}

fn srgb_mean_oklab(srgb_f32: &[f32]) -> [f64; 3] {
    let px = srgb_f32.len() / 3;
    if px == 0 {
        return [0.5, 0.0, 0.0];
    }
    let step = (px / 8192).max(1);
    let mut sl = 0.0_f64;
    let mut sa = 0.0_f64;
    let mut sb = 0.0_f64;
    let mut n = 0_u64;
    for i in (0..px).step_by(step) {
        let o = i * 3;
        let [l, a, b] = linear_rgb_to_oklab(
            srgb_to_linear_ext(srgb_f32[o]),
            srgb_to_linear_ext(srgb_f32[o + 1]),
            srgb_to_linear_ext(srgb_f32[o + 2]),
        );
        sl += f64::from(l);
        sa += f64::from(a);
        sb += f64::from(b);
        n += 1;
    }
    let inv = 1.0 / n.max(1) as f64;
    [sl * inv, sa * inv, sb * inv]
}

/// Propagate anchor recipe across a cluster with adaptive EV/WB matching and semantic mask rebinding.
#[allow(clippy::too_many_arguments)]
pub fn propagate_anchor(
    anchor_work_path: &Path,
    anchor_recipe: &EditRecipe,
    custom_lut: Option<&Lut3D>,
    targets: &[PropagateTargetInput],
    adapt_exposure: bool,
    adapt_wb: bool,
    rebind_regions: bool,
) -> Result<PropagateBatchResult> {
    let _ = resolve_active_look(anchor_recipe, custom_lut)?;
    let anchor_loaded = load_oriented_image(anchor_work_path)
        .context("E_DECODE: Failed loading anchor work image")?;
    let anchor_analysis = analyze_optical_image(&anchor_loaded.rgb, &anchor_loaded.exif);
    let anchor_small = resize_long_edge(&anchor_loaded.rgb, 512);
    let anchor_rendered = render_pipeline(
        &anchor_small,
        anchor_recipe,
        &RenderOptions {
            custom_lut,
            ..RenderOptions::default()
        },
    );
    let anchor_lab = srgb_mean_oklab(&anchor_rendered.srgb_f32);

    let has_geometric_shapes = anchor_recipe
        .local_ops
        .iter()
        .any(|op| op.enabled && op.target.is_geometric_spatial());
    let skipped_geometric_shapes = has_geometric_shapes && rebind_regions;

    let mut base_recipe = anchor_recipe.clone();
    if skipped_geometric_shapes {
        base_recipe
            .local_ops
            .retain(|op| !op.target.is_geometric_spatial());
    }

    let anchor_mid = anchor_analysis.oklab_percentiles.p50.max(0.05);
    let anchor_mired = 1_000_000.0 / anchor_analysis.auto_wb.temp.clamp(2000.0, 15_000.0);
    let anchor_tint = anchor_analysis.auto_wb.tint;

    let mut results = Vec::with_capacity(targets.len());

    for t in targets {
        let loaded = load_oriented_image(Path::new(&t.work_path))
            .with_context(|| format!("E_DECODE: Failed loading target {}", t.asset_id))?;
        let t_analysis = analyze_optical_image(&loaded.rgb, &loaded.exif);
        let t_masks = if rebind_regions {
            if let Some(dir) = t
                .masks_dir
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                Some(MaskSet::load_from_dir(Path::new(dir))?)
            } else {
                None
            }
        } else {
            None
        };

        let mut rec = base_recipe.clone();
        validate_semantic_masks(&rec, t_masks.as_ref())?;

        if adapt_exposure {
            let t_mid = t_analysis.oklab_percentiles.p50.max(0.05);
            let mut raw_d_ev = (3.0 * (anchor_mid / t_mid).log2()).clamp(-1.8, 1.8);
            // Anti-overflow highlight protection when boosting a bright target frame
            if raw_d_ev > 0.0 && t_analysis.max_rgb_p99 > 0.94 {
                raw_d_ev *= ((0.99 - t_analysis.max_rgb_p99) / 0.06).clamp(0.1, 1.0);
            }
            let req_d_ev = (raw_d_ev * 100.0).round() / 100.0;
            rec.tone.exposure = (rec.tone.exposure + req_d_ev).clamp(-5.0, 5.0);
        }

        if adapt_wb && t_analysis.auto_wb.confidence >= 0.35 {
            let t_mired = 1_000_000.0 / t_analysis.auto_wb.temp.clamp(2000.0, 15_000.0);
            let d_mired = (t_mired - anchor_mired).clamp(-120.0, 120.0);
            let base_mired = 1_000_000.0 / rec.wb.temp.clamp(2000.0, 20_000.0);
            let new_mired =
                (base_mired + d_mired * 0.85).clamp(1_000_000.0 / 20_000.0, 1_000_000.0 / 2000.0);
            let new_temp = ((1_000_000.0 / new_mired) / 10.0).round() * 10.0;
            if (new_temp - rec.wb.temp).abs() >= 30.0 {
                rec.wb.temp = new_temp;
                rec.wb.mode = "custom".to_owned();
            }
            let d_tint = (t_analysis.auto_wb.tint - anchor_tint).clamp(-25.0, 25.0) * 0.6;
            if d_tint.abs() >= 2.0 {
                rec.wb.tint = (rec.wb.tint + d_tint).clamp(-150.0, 150.0).round();
                rec.wb.mode = "custom".to_owned();
            }
        }
        rec.canonicalize();
        // Report actual clamped deltas applied relative to the base/anchor recipe.
        let delta_ev = rec.tone.exposure - base_recipe.tone.exposure;
        let delta_cct = rec.wb.temp - base_recipe.wb.temp;

        let preview_src = resize_long_edge(&loaded.rgb, 768);
        let geom_only = EditRecipe {
            geometry: rec.geometry.clone(),
            ..EditRecipe::default()
        };
        let before = render_pipeline(&preview_src, &geom_only, &RenderOptions::default());
        let after = render_pipeline(
            &preview_src,
            &rec,
            &RenderOptions {
                masks: t_masks.as_ref(),
                custom_lut,
                ..RenderOptions::default()
            },
        );

        let critic = evaluate_critic_v2(&CriticInput {
            before_srgb: &before.srgb_f32,
            after_srgb: &after.srgb_f32,
            width: after.width,
            height: after.height,
            src_w: preview_src.width() as usize,
            src_h: preview_src.height() as usize,
            recipe: &rec,
            masks: t_masks.as_ref(),
            exif: Some(&loaded.exif),
            exemptions: CriticExemptions::default(),
        })?;

        let out_path = Path::new(&t.out_preview_path);
        if out_path
            .extension()
            .and_then(|e| e.to_str())
            .is_some_and(|e| e.eq_ignore_ascii_case("png"))
        {
            write_png(&after.rgb, out_path, None, None)?;
        } else {
            write_jpeg_444(&after.rgb, out_path, 88, None, None)?;
        }

        let t_lab = srgb_mean_oklab(&after.srgb_f32);
        let lab_dev = ((t_lab[0] - anchor_lab[0]).powi(2)
            + ((t_lab[1] - anchor_lab[1]) * 3.0).powi(2)
            + ((t_lab[2] - anchor_lab[2]) * 3.0).powi(2))
        .sqrt();
        let critic_pen = f64::from(100 - critic.score) * 0.012;
        let deviation_score = round2(
            lab_dev * 4.0 + delta_ev.abs() * 0.25 + (delta_cct.abs() / 1500.0) * 0.25 + critic_pen,
        );
        let is_outlier = critic.verdict == "FAIL" || deviation_score > 0.75;

        results.push(PropagateItemResult {
            asset_id: t.asset_id.clone(),
            recipe: rec,
            critic,
            deviation_score,
            delta_ev: round2(delta_ev),
            delta_cct: delta_cct.round(),
            is_outlier,
        });
    }

    Ok(PropagateBatchResult {
        results,
        skipped_geometric_shapes,
    })
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ContactSheetItem {
    pub index: usize,
    #[serde(default)]
    pub label: String,
    pub image_path: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ContactSheetResult {
    pub width: u32,
    pub height: u32,
    pub count: usize,
}

/// Render up to 9 outlier tiles into a crisp 3x3 (or 1xN / 2x2) darkroom contact sheet.
pub fn render_contact_sheet(
    items: &[ContactSheetItem],
    tile_size: u32,
    out_path: &Path,
) -> Result<ContactSheetResult> {
    ensure!(
        !items.is_empty() && items.len() <= 9,
        "E_INVALID: render_contact_sheet supports 1..=9 items, got {}",
        items.len()
    );
    let tile = tile_size.clamp(128, 1024);
    let count = items.len();
    let cols: u32 = if count <= 2 {
        count as u32
    } else if count <= 4 {
        2
    } else {
        3
    };
    let rows = (count as u32).div_ceil(cols);
    let pad = 8u32;
    let out_w = cols * tile + (cols + 1) * pad;
    let out_h = rows * tile + (rows + 1) * pad;
    let mut canvas = RgbImage::from_pixel(out_w, out_h, Rgb([20, 20, 20]));

    for (pos, item) in items.iter().enumerate() {
        let loaded = load_oriented_image(Path::new(&item.image_path)).with_context(|| {
            format!(
                "E_DECODE: Failed loading contact sheet tile {}",
                item.image_path
            )
        })?;
        let fitted = resize_long_edge(&loaded.rgb, tile);
        let col = (pos as u32) % cols;
        let row = (pos as u32) / cols;
        let x0 = pad + col * (tile + pad);
        let y0 = pad + row * (tile + pad);

        // Tile frame background (pure neutral darkroom #1E1E1E)
        for dy in 0..tile {
            for dx in 0..tile {
                canvas.put_pixel(x0 + dx, y0 + dy, Rgb([30, 30, 30]));
            }
        }
        let ox = x0 + (tile.saturating_sub(fitted.width())) / 2;
        let oy = y0 + (tile.saturating_sub(fitted.height())) / 2;
        imageops::overlay(&mut canvas, &fitted, i64::from(ox), i64::from(oy));

        let badge = if item.label.trim().is_empty() {
            format!("#{}", item.index)
        } else {
            let short: String = item
                .label
                .chars()
                .filter(|c| c.is_ascii_alphanumeric() || *c == '-' || *c == '.')
                .take(8)
                .collect();
            if short.is_empty() {
                format!("#{}", item.index)
            } else {
                format!("#{} {short}", item.index)
            }
        };
        draw_badge(&mut canvas, x0 + 8, y0 + 8, &badge);
    }

    if out_path
        .extension()
        .and_then(|e| e.to_str())
        .is_some_and(|e| e.eq_ignore_ascii_case("png"))
    {
        write_png(&canvas, out_path, None, None)?;
    } else {
        write_jpeg_444(&canvas, out_path, 90, None, None)?;
    }

    Ok(ContactSheetResult {
        width: out_w,
        height: out_h,
        count,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::recipe::{LocalAdjust, LocalOp, LocalTarget};

    #[test]
    fn cluster_batch_separates_bright_daylight_and_dark_night_groups() {
        let dir = tempfile::tempdir().unwrap();
        let mut inputs = Vec::new();
        for (id, rgb) in [
            ("d1", Rgb([195, 200, 210])),
            ("d2", Rgb([185, 192, 205])),
            ("n1", Rgb([26, 22, 16])),
            ("n2", Rgb([30, 24, 18])),
        ] {
            let p = dir.path().join(format!("{id}.jpg"));
            let img = RgbImage::from_pixel(64, 64, rgb);
            write_jpeg_444(&img, &p, 92, None, None).unwrap();
            inputs.push(BatchClusterInput {
                asset_id: id.to_owned(),
                thumb_path: p.to_string_lossy().into_owned(),
                exif: None,
            });
        }
        let clusters = cluster_batch(&inputs, Some(4)).unwrap();
        assert_eq!(clusters.len(), 2, "Expected 2 clusters, got {clusters:?}");
        for c in &clusters {
            assert_eq!(c.asset_ids.len(), 2);
            assert!(c.asset_ids.contains(&c.anchor_asset_id));
        }
    }

    #[test]
    fn propagate_anchor_adapts_exposure_skips_geometric_shapes_and_renders_contact_sheet() {
        let dir = tempfile::tempdir().unwrap();
        let anchor_p = dir.path().join("anchor.jpg");
        let target_dark_p = dir.path().join("target_dark.jpg");
        let target_out_p = dir.path().join("target_out.jpg");
        let sheet_p = dir.path().join("sheet.jpg");

        write_jpeg_444(
            &RgbImage::from_pixel(80, 60, Rgb([145, 145, 145])),
            &anchor_p,
            95,
            None,
            None,
        )
        .unwrap();
        write_jpeg_444(
            &RgbImage::from_pixel(80, 60, Rgb([80, 80, 80])),
            &target_dark_p,
            95,
            None,
            None,
        )
        .unwrap();

        let mut anchor_recipe = EditRecipe::default();
        anchor_recipe.tone.contrast = 12.0;
        anchor_recipe.local_ops.push(LocalOp {
            id: "loc_geo".into(),
            name: "Radial Spot".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Radial {
                cx: 0.5,
                cy: 0.5,
                rx: 0.3,
                ry: 0.3,
                rotation: 0.0,
                feather: 50.0,
            },
            adjust: LocalAdjust {
                exposure: 0.4,
                ..LocalAdjust::default()
            },
        });

        let prop = propagate_anchor(
            &anchor_p,
            &anchor_recipe,
            None,
            &[PropagateTargetInput {
                asset_id: "t1".into(),
                work_path: target_dark_p.to_string_lossy().into_owned(),
                masks_dir: None,
                out_preview_path: target_out_p.to_string_lossy().into_owned(),
            }],
            true,
            true,
            true,
        )
        .unwrap();

        assert!(prop.skipped_geometric_shapes);
        assert_eq!(prop.results.len(), 1);
        assert!(prop.results[0].recipe.local_ops.is_empty());
        assert!(
            prop.results[0].delta_ev > 0.3,
            "Expected positive EV adaptation for dark target"
        );
        assert!(target_out_p.is_file());

        // Render 3x3 contact sheet with 5 items
        let items: Vec<ContactSheetItem> = (1..=5)
            .map(|i| ContactSheetItem {
                index: i,
                label: format!("A{i}"),
                image_path: target_out_p.to_string_lossy().into_owned(),
            })
            .collect();
        let sheet = render_contact_sheet(&items, 256, &sheet_p).unwrap();
        assert_eq!(sheet.count, 5);
        assert!(sheet.width >= 256 * 3);
        assert!(sheet.height >= 256 * 2);
        assert!(sheet_p.is_file());
    }

    #[test]
    fn propagate_anchor_reports_actual_clamped_ev_and_temp_deltas() {
        let dir = tempfile::tempdir().unwrap();
        let anchor_p = dir.path().join("anchor_hi.jpg");
        let target_p = dir.path().join("target_lo.jpg");
        let target_out_p = dir.path().join("target_clamped.jpg");

        write_jpeg_444(
            &RgbImage::from_pixel(64, 64, Rgb([190, 190, 190])),
            &anchor_p,
            95,
            None,
            None,
        )
        .unwrap();
        write_jpeg_444(
            &RgbImage::from_pixel(64, 64, Rgb([50, 50, 50])),
            &target_p,
            95,
            None,
            None,
        )
        .unwrap();

        let mut anchor_recipe = EditRecipe::default();
        anchor_recipe.tone.exposure = 4.6;
        anchor_recipe.wb.mode = "custom".into();
        anchor_recipe.wb.temp = 5500.0;

        let prop = propagate_anchor(
            &anchor_p,
            &anchor_recipe,
            None,
            &[PropagateTargetInput {
                asset_id: "t_clamp".into(),
                work_path: target_p.to_string_lossy().into_owned(),
                masks_dir: None,
                out_preview_path: target_out_p.to_string_lossy().into_owned(),
            }],
            true,
            true,
            false,
        )
        .unwrap();

        let item = &prop.results[0];
        assert!(
            (item.recipe.tone.exposure - 5.0).abs() < 1e-6,
            "Expected clamped exposure 5.0, got {}",
            item.recipe.tone.exposure
        );
        assert!(
            (item.delta_ev - (item.recipe.tone.exposure - anchor_recipe.tone.exposure)).abs()
                < 1e-2,
            "delta_ev ({}) must match actual clamped delta ({})",
            item.delta_ev,
            item.recipe.tone.exposure - anchor_recipe.tone.exposure
        );
        assert!(
            (item.delta_cct - (item.recipe.wb.temp - anchor_recipe.wb.temp)).abs() < 1e-2,
            "delta_cct ({}) must match actual clamped temp delta ({})",
            item.delta_cct,
            item.recipe.wb.temp - anchor_recipe.wb.temp
        );
    }
}
