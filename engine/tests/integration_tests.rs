//! End-to-end integration tests for `kroma-engine`:
//! - Spawns real `kroma-engine --self-check` and persistent `--worker` NDJSON daemon
//! - Exercises all 16 JSON-RPC methods from `docs/CONTRACTS.md` Section 3
//! - Verifies Stage 10 (Local Ops) strictly precedes Stage 11 (3D LUT)
//! - Verifies EXIF Orientation=6 + rotate + crop + semantic mask alignment across sandbox & export
//! - Verifies Display P3 / Adobe RGB ICC embedding and EXIF sanitization/stripping
//! - Verifies decompression-bomb, >2MB RPC line, >4MB .cube, and malformed JSON resilience
//! - Verifies Critic v2 relative baseline protection, mask_halo, and no-EXIF HH1 MAD shadow_noise

use std::{
    fs,
    io::{BufRead, BufReader, Write},
    path::Path,
    process::{Command, Stdio},
};

use image::{Rgb, RgbImage};
use kroma_engine::{
    critic::{evaluate_critic_v2, CriticExemptions, CriticInput},
    icc::{self, KnownGamut},
    io_safe::{
        build_sanitized_exif_tiff, load_oriented_image, read_exif_whitelist, write_jpeg_444,
        ExifInfo,
    },
    lut::load_cube_file,
    pipeline::{render_pipeline, RenderOptions},
    recipe::{Crop, EditRecipe, LocalAdjust, LocalOp, LocalTarget},
};
use serde_json::{json, Value};

fn engine_bin() -> &'static str {
    env!("CARGO_BIN_EXE_kroma-engine")
}

/// Build a valid JPEG whose raw pixels are `120x80` (landscape) with EXIF `Orientation = 6`
/// (meaning viewer / Stage 0 must rotate 90° CW -> `80x120` portrait), plus `Make = "NIKON"`, `ISO = 400`.
fn write_oriented_6_jpeg(path: &Path) {
    // Raw 120x80: left third (x < 40) is bright blue sky -> after 90° CW becomes top third (y < 40)!
    // Middle region (x in 45..85, y in 20..60) is healthy peach skin.
    // Right-bottom (x >= 85, y < 35) is green foliage.
    let raw = RgbImage::from_fn(120, 80, |x, y| {
        if x < 40 {
            Rgb([92, 162, 238]) // sky
        } else if (48..88).contains(&x) && (20..60).contains(&y) {
            Rgb([212, 165, 138]) // skin
        } else if x >= 88 && y < 40 {
            Rgb([50, 140, 58]) // foliage
        } else {
            Rgb([58, 62, 68]) // shadow background
        }
    });

    // Patch orientation byte in sanitized TIFF to 6 (90 CW)
    let info = ExifInfo {
        make: Some("NIKON".into()),
        model: Some("Z6_3".into()),
        iso: Some(400.0),
        orientation: 6,
        ..ExifInfo::default()
    };
    let mut tiff = build_sanitized_exif_tiff(&info);
    // Replace Orientation tag 0x0112 inline value (1u16 LE) with 6u16 LE
    for win in tiff.windows(8).enumerate() {
        let (idx, bytes) = win;
        if bytes[0] == 0x12 && bytes[1] == 0x01 && bytes[2] == 0x03 && bytes[3] == 0x00 {
            tiff[idx + 8] = 6;
            tiff[idx + 9] = 0;
            break;
        }
    }
    write_jpeg_444(&raw, path, 95, Some(&icc::srgb_icc()), Some(&tiff)).unwrap();
    let (check_exif, _) = read_exif_whitelist(path);
    assert_eq!(check_exif.orientation, 6);
    assert_eq!(check_exif.iso, Some(400.0));
}

#[test]
fn cli_self_check_succeeds_with_clean_json() {
    let out = Command::new(engine_bin())
        .arg("--self-check")
        .output()
        .expect("spawn kroma-engine --self-check");
    assert!(
        out.status.success(),
        "stderr: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    let v: Value = serde_json::from_slice(&out.stdout).expect("valid JSON on stdout");
    assert_eq!(v["ok"], true);
    assert_eq!(v["looks_count"], 10);
    assert_eq!(v["identity_critic_score"], 100);
}

#[test]
fn stage_10_local_ops_strictly_precedes_stage_11_3d_lut() {
    // Applying a strong warm local temp shift (+100) AND Leica Monochrome 3D LUT (strength 100):
    // Because Stage 10 (Local Ops) runs BEFORE Stage 11 (3D LUT), the output MUST remain
    // pure neutral grayscale (R == G == B), while the warm local shift alters the B&W luminance
    // via Leica Monochrome's red-weighted panchromatic channel mix!
    let img = RgbImage::from_pixel(64, 64, Rgb([120, 120, 140]));
    let mut rec_plain = EditRecipe::default();
    rec_plain.look.look_id = Some("leica_monochrome".into());
    rec_plain.look.strength = 100.0;

    let mut rec_warm_local = rec_plain.clone();
    rec_warm_local.local_ops.push(LocalOp {
        id: "loc_warm".into(),
        name: "Warm Half".into(),
        enabled: true,
        opacity: 100.0,
        invert: false,
        target: LocalTarget::Linear {
            x0: 0.0,
            y0: 0.0,
            x1: 1.0,
            y1: 0.0,
        },
        adjust: LocalAdjust {
            temp: 100.0,
            ..LocalAdjust::default()
        },
    });

    let out_plain = render_pipeline(&img, &rec_plain, &RenderOptions::default());
    let out_warm = render_pipeline(&img, &rec_warm_local, &RenderOptions::default());

    let p_warm = out_warm.rgb.get_pixel(4, 32);
    let p_plain = out_plain.rgb.get_pixel(4, 32);
    // Still strictly grayscale because Monochrome LUT ran AFTER Local Ops!
    assert!(
        (i16::from(p_warm[0]) - i16::from(p_warm[1])).abs() <= 1
            && (i16::from(p_warm[1]) - i16::from(p_warm[2])).abs() <= 1,
        "Expected monochrome output (Stage 10 before Stage 11), got {p_warm:?}"
    );
    // Warm boost increased red channel BEFORE monochrome red-weighted mix -> brighter grayscale!
    assert!(
        p_warm[0] > p_plain[0],
        "Expected local temp shift before monochrome LUT to brighten B&W tone: warm={p_warm:?} plain={p_plain:?}"
    );
}

#[test]
fn semantic_subtract_region_and_adobe_rgb_export_roundtrip() {
    use kroma_engine::regions::{MaskPlane, MaskSet};

    // Full subject mask covering entire 64x64 frame, skin mask covering right half (x >= 32).
    // Local op targeting `subject - skin` with exposure +1.5 EV must brighten left half ONLY!
    let img = RgbImage::from_pixel(64, 64, Rgb([90, 90, 90]));
    let mut masks = MaskSet::default();
    masks.masks.insert(
        "subject".into(),
        MaskPlane {
            width: 64,
            height: 64,
            data: vec![1.0; 64 * 64],
        },
    );
    let mut skin_data = vec![0.0_f32; 64 * 64];
    for y in 0..64 {
        for x in 32..64 {
            skin_data[y * 64 + x] = 1.0;
        }
    }
    masks.masks.insert(
        "skin".into(),
        MaskPlane {
            width: 64,
            height: 64,
            data: skin_data,
        },
    );

    let mut recipe = EditRecipe::default();
    recipe.local_ops.push(LocalOp {
        id: "loc_sub".into(),
        name: "Subject minus skin".into(),
        enabled: true,
        opacity: 100.0,
        invert: false,
        target: LocalTarget::Region {
            region: "subject".into(),
            subtract_region: Some("skin".into()),
            feather: 0.0,
        },
        adjust: LocalAdjust {
            exposure: 1.5,
            ..LocalAdjust::default()
        },
    });

    let out = render_pipeline(
        &img,
        &recipe,
        &RenderOptions {
            target_gamut: KnownGamut::AdobeRgb,
            masks: Some(&masks),
            ..RenderOptions::default()
        },
    );
    let left_px = out.rgb.get_pixel(10, 32);
    let right_px = out.rgb.get_pixel(50, 32);
    assert!(
        left_px[0] > right_px[0] + 45,
        "subject - skin failed: left={left_px:?} right={right_px:?}"
    );

    // Save with Adobe RGB ICC and verify gamut detection on reload
    let dir = tempfile::tempdir().unwrap();
    let adobe_path = dir.path().join("adobe.jpg");
    write_jpeg_444(
        &out.rgb,
        &adobe_path,
        95,
        Some(&icc::adobe_rgb_1998_icc()),
        None,
    )
    .unwrap();
    let reloaded = load_oriented_image(&adobe_path).unwrap();
    assert_eq!(reloaded.gamut, KnownGamut::AdobeRgb);
}

#[test]
fn critic_v2_relative_baseline_mask_halo_and_no_exif_shadow_noise() {
    // 1. Pre-clipped original (>15% clipped highlights) edited gently (delta <= 0.5%) must PASS
    let pre_clipped = RgbImage::from_fn(80, 80, |x, _| {
        if x < 16 {
            Rgb([255, 255, 255]) // 20% already clipped
        } else {
            Rgb([110, 110, 110])
        }
    });
    let before = render_pipeline(
        &pre_clipped,
        &EditRecipe::default(),
        &RenderOptions::default(),
    );
    let mut gentle = EditRecipe::default();
    gentle.tone.contrast = 6.0;
    let after_gentle = render_pipeline(&pre_clipped, &gentle, &RenderOptions::default());
    let rep_gentle = evaluate_critic_v2(&CriticInput {
        before_srgb: &before.srgb_f32,
        after_srgb: &after_gentle.srgb_f32,
        width: before.width,
        height: before.height,
        src_w: before.width,
        src_h: before.height,
        recipe: &gentle,
        masks: None,
        exif: None,
        exemptions: CriticExemptions::default(),
    })
    .unwrap();
    assert_eq!(
        rep_gentle
            .checks
            .iter()
            .find(|c| c.id == "highlight_clip")
            .unwrap()
            .status,
        "PASS",
        "Pre-clipped photo with zero added clipping should PASS: {rep_gentle:?}"
    );

    // 2. Hard mask halo check: sharp radial transition with +3.0 EV jump triggers mask_halo WARN
    let flat = RgbImage::from_pixel(128, 128, Rgb([90, 90, 90]));
    let flat_b = render_pipeline(&flat, &EditRecipe::default(), &RenderOptions::default());
    let mut halo_rec = EditRecipe::default();
    halo_rec.local_ops.push(LocalOp {
        id: "loc_halo".into(),
        name: "Harsh Spot".into(),
        enabled: true,
        opacity: 100.0,
        invert: false,
        target: LocalTarget::Radial {
            cx: 0.5,
            cy: 0.5,
            rx: 0.25,
            ry: 0.25,
            rotation: 0.0,
            feather: 12.0,
        },
        adjust: LocalAdjust {
            exposure: 2.8,
            ..LocalAdjust::default()
        },
    });
    let flat_a = render_pipeline(&flat, &halo_rec, &RenderOptions::default());
    let halo_rep = evaluate_critic_v2(&CriticInput {
        before_srgb: &flat_b.srgb_f32,
        after_srgb: &flat_a.srgb_f32,
        width: flat_a.width,
        height: flat_a.height,
        src_w: 128,
        src_h: 128,
        recipe: &halo_rec,
        masks: None,
        exif: None,
        exemptions: CriticExemptions::default(),
    })
    .unwrap();
    let halo_chk = halo_rep
        .checks
        .iter()
        .find(|c| c.id == "mask_halo")
        .unwrap();
    assert_eq!(
        halo_chk.status, "WARN",
        "Expected mask_halo WARN: {halo_chk:?}"
    );

    // 3. No-EXIF shadow_noise fallback (HH1 MAD on noisy dark flat patch pushed heavily)
    let noisy_dark = RgbImage::from_fn(96, 96, |x, y| {
        let h = ((x.wrapping_mul(374_761_393) ^ y.wrapping_mul(668_265_263)) >> 24) as u8;
        let v = 18u8.saturating_add(h % 9);
        Rgb([v, v, v])
    });
    let nb = render_pipeline(
        &noisy_dark,
        &EditRecipe::default(),
        &RenderOptions::default(),
    );
    let mut push_sh = EditRecipe::default();
    push_sh.tone.exposure = 2.2;
    push_sh.tone.shadows = 95.0;
    let na = render_pipeline(&noisy_dark, &push_sh, &RenderOptions::default());
    let noise_rep = evaluate_critic_v2(&CriticInput {
        before_srgb: &nb.srgb_f32,
        after_srgb: &na.srgb_f32,
        width: na.width,
        height: na.height,
        src_w: 96,
        src_h: 96,
        recipe: &push_sh,
        masks: None,
        exif: None,
        exemptions: CriticExemptions::default(),
    })
    .unwrap();
    let noise_chk = noise_rep
        .checks
        .iter()
        .find(|c| c.id == "shadow_noise")
        .unwrap();
    assert_eq!(
        noise_chk.status, "WARN",
        "Expected no-EXIF HH1 MAD shadow_noise WARN: {noise_chk:?}"
    );
}

fn send_rpc(
    stdin: &mut std::process::ChildStdin,
    stdout: &mut BufReader<std::process::ChildStdout>,
    id: u64,
    method: &str,
    params: Value,
) -> Value {
    let req = json!({ "id": id, "method": method, "params": params });
    writeln!(stdin, "{req}").unwrap();
    stdin.flush().unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).unwrap();
    let resp: Value = serde_json::from_str(line.trim())
        .unwrap_or_else(|e| panic!("Invalid JSON on stdout for {method}: {e} (line={line:?})"));
    assert_eq!(resp["id"], id, "Response id mismatch for {method}");
    resp
}

#[test]
fn worker_ndjson_end_to_end_all_16_methods_and_error_resilience() {
    let dir = tempfile::tempdir().unwrap();
    let src_path = dir.path().join("src_orient6.jpg");
    let work_path = dir.path().join("work.jpg");
    let thumb_path = dir.path().join("thumb.jpg");
    let ai_proxy_path = dir.path().join("ai_proxy.jpg");
    let masks_dir = dir.path().join("masks");
    let lut_bin_path = dir.path().join("look.rgba32f");
    let ref_path = dir.path().join("ref_warm.jpg");
    let sandbox_out = dir.path().join("sandbox_triptych.jpg");
    let export_p3_out = dir.path().join("export_p3.jpg");
    let export_noexif_out = dir.path().join("export_noexif.png");
    let xmp_out = dir.path().join("grade.xmp");
    let cube_out = dir.path().join("grade_33.cube");
    let batch_thumb_2 = dir.path().join("thumb_night.jpg");
    let prop_out = dir.path().join("prop_out.jpg");
    let sheet_out = dir.path().join("contact_sheet.jpg");
    let bomb_png = dir.path().join("bomb.png");

    write_oriented_6_jpeg(&src_path);
    write_jpeg_444(
        &RgbImage::from_fn(96, 96, |x, y| {
            let v = 60 + ((x + y) % 100) as u8;
            Rgb([
                v.saturating_add(45),
                v.saturating_add(18),
                v.saturating_sub(20),
            ])
        }),
        &ref_path,
        92,
        None,
        None,
    )
    .unwrap();
    write_jpeg_444(
        &RgbImage::from_pixel(64, 64, Rgb([25, 22, 18])),
        &batch_thumb_2,
        90,
        None,
        None,
    )
    .unwrap();

    // Malicious 20000x20000 PNG bomb header with valid IHDR + IDAT + IEND chunks
    let crc32_ieee = |bytes: &[u8]| -> u32 {
        let mut crc = 0xFFFF_FFFF_u32;
        for &b in bytes {
            crc ^= u32::from(b);
            for _ in 0..8 {
                let mask = (crc & 1).wrapping_neg();
                crc = (crc >> 1) ^ (0xEDB8_8320 & mask);
            }
        }
        !crc
    };
    let mut bomb = vec![0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A];
    let push_chunk = |out: &mut Vec<u8>, tag: &[u8; 4], data: &[u8]| {
        out.extend_from_slice(&(data.len() as u32).to_be_bytes());
        let mut body = Vec::with_capacity(4 + data.len());
        body.extend_from_slice(tag);
        body.extend_from_slice(data);
        let crc = crc32_ieee(&body);
        out.extend_from_slice(&body);
        out.extend_from_slice(&crc.to_be_bytes());
    };
    let mut ihdr = Vec::new();
    ihdr.extend_from_slice(&20_000u32.to_be_bytes());
    ihdr.extend_from_slice(&20_000u32.to_be_bytes());
    ihdr.extend_from_slice(&[8, 2, 0, 0, 0]);
    push_chunk(&mut bomb, b"IHDR", &ihdr);
    push_chunk(
        &mut bomb,
        b"IDAT",
        &[0x78, 0x9C, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01],
    );
    push_chunk(&mut bomb, b"IEND", &[]);
    fs::write(&bomb_png, &bomb).unwrap();

    let mut child = Command::new(engine_bin())
        .arg("--worker")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn kroma-engine --worker");

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    // 1. ping
    let r1 = send_rpc(&mut stdin, &mut stdout, 1, "ping", json!({}));
    assert_eq!(r1["ok"], true);
    assert_eq!(r1["result"]["version"], "0.1.0");
    assert_eq!(r1["result"]["looks_count"], 10);

    // 2. list_looks
    let r2 = send_rpc(&mut stdin, &mut stdout, 2, "list_looks", json!({}));
    assert_eq!(r2["ok"], true);
    assert_eq!(r2["result"]["looks"].as_array().unwrap().len(), 10);

    // 3. prepare_asset (EXIF Orientation=6 rotates 120x80 -> 80x120!)
    let r3 = send_rpc(
        &mut stdin,
        &mut stdout,
        3,
        "prepare_asset",
        json!({
            "src_path": src_path,
            "work_out_path": work_path,
            "thumb_out_path": thumb_path,
            "ai_proxy_out_path": ai_proxy_path
        }),
    );
    assert_eq!(r3["ok"], true, "{r3}");
    assert_eq!(r3["result"]["width"], 80);
    assert_eq!(r3["result"]["height"], 120);
    assert_eq!(r3["result"]["exif"]["make"], "NIKON");
    assert_eq!(r3["result"]["exif"]["iso"], 400.0);
    assert!(work_path.is_file() && thumb_path.is_file() && ai_proxy_path.is_file());

    // 4. extract_regions
    let r4 = send_rpc(
        &mut stdin,
        &mut stdout,
        4,
        "extract_regions",
        json!({ "work_path": work_path, "masks_dir": masks_dir }),
    );
    assert_eq!(r4["ok"], true, "{r4}");
    assert_eq!(r4["result"]["regions"].as_array().unwrap().len(), 7);
    assert!(masks_dir.join("sky.png").is_file());
    assert!(masks_dir.join("skin.png").is_file());

    // 5. analyze
    let r5 = send_rpc(
        &mut stdin,
        &mut stdout,
        5,
        "analyze",
        json!({ "image_path": work_path }),
    );
    assert_eq!(r5["ok"], true, "{r5}");
    assert!(r5["result"]["analysis"]["oklab_percentiles"]["p50"].is_f64());

    // 6. solve_baseline
    let r6 = send_rpc(
        &mut stdin,
        &mut stdout,
        6,
        "solve_baseline",
        json!({ "image_path": work_path, "style": "portrait", "strength": 75.0 }),
    );
    assert_eq!(r6["ok"], true, "{r6}");
    assert_eq!(r6["result"]["recipe"]["version"], 2);

    // 7. export_look_texture (built-in + custom extended-domain .cube)
    let r7 = send_rpc(
        &mut stdin,
        &mut stdout,
        7,
        "export_look_texture",
        json!({ "look_id": "fuji_classic_neg", "out_bin_path": lut_bin_path }),
    );
    assert_eq!(r7["ok"], true, "{r7}");
    assert_eq!(r7["result"]["size"], 17);
    assert_eq!(r7["result"]["format"], "rgba32f_flat");
    assert_eq!(r7["result"]["domain_min"], json!([0.0, 0.0, 0.0]));
    assert_eq!(r7["result"]["domain_max"], json!([1.0, 1.0, 1.0]));
    assert_eq!(
        fs::metadata(&lut_bin_path).unwrap().len(),
        17 * 17 * 17 * 16
    );

    // Custom extended-domain 17^3 .cube preserves domain_min/domain_max verbatim
    let custom_cube_path = dir.path().join("extended_domain.cube");
    let custom_bin_path = dir.path().join("extended_domain.rgba32f");
    let mut custom_lut = kroma_engine::lut::Lut3D::identity(17).unwrap();
    custom_lut.domain_min = [-0.1, 0.0, 0.05];
    custom_lut.domain_max = [1.2, 1.1, 1.0];
    custom_lut
        .write_cube_file(Some("Extended Domain"), &custom_cube_path)
        .unwrap();
    let r7b = send_rpc(
        &mut stdin,
        &mut stdout,
        702,
        "export_look_texture",
        json!({
            "custom_cube_path": custom_cube_path,
            "out_bin_path": custom_bin_path
        }),
    );
    assert_eq!(r7b["ok"], true, "{r7b}");
    assert_eq!(r7b["result"]["size"], 17);
    let dmin = r7b["result"]["domain_min"].as_array().unwrap();
    let dmax = r7b["result"]["domain_max"].as_array().unwrap();
    assert!((dmin[0].as_f64().unwrap() - (-0.1)).abs() < 1e-5);
    assert!((dmin[2].as_f64().unwrap() - 0.05).abs() < 1e-5);
    assert!((dmax[0].as_f64().unwrap() - 1.2).abs() < 1e-5);
    assert!((dmax[1].as_f64().unwrap() - 1.1).abs() < 1e-5);

    // 8. extract_style_ref
    let r8 = send_rpc(
        &mut stdin,
        &mut stdout,
        8,
        "extract_style_ref",
        json!({ "ref_image_path": ref_path }),
    );
    assert_eq!(r8["ok"], true, "{r8}");
    assert_eq!(
        r8["result"]["signature"]["recommended_look_ids"]
            .as_array()
            .unwrap()
            .len(),
        3
    );

    // 9. fit_reference_transfer (including optional EXIF pass-through into Critic)
    let r9 = send_rpc(
        &mut stdin,
        &mut stdout,
        9,
        "fit_reference_transfer",
        json!({
            "work_path": work_path,
            "masks_dir": masks_dir,
            "ref_image_path": ref_path,
            "strength": 60.0,
            "protect_skin": true,
            "exif": { "iso": 3200 }
        }),
    );
    assert_eq!(r9["ok"], true, "{r9}");
    assert!(r9["result"]["critic"]["score"].is_i64());
    let r9_noise = r9["result"]["critic"]["checks"]
        .as_array()
        .unwrap()
        .iter()
        .find(|c| c["id"] == "shadow_noise")
        .unwrap();
    assert_eq!(r9_noise["before_value"], 3200.0);

    // Build rich EditRecipe v2 exercising all stages (including geometry + semantic local_ops + 3D LUT + grain)
    let mut recipe = EditRecipe::default();
    recipe.geometry.rotate_90 = 90;
    recipe.geometry.crop = Some(Crop {
        x: 0.05,
        y: 0.05,
        width: 0.9,
        height: 0.9,
    });
    recipe.wb.mode = "custom".into();
    recipe.wb.temp = 5900.0;
    recipe.tone.exposure = 0.25;
    recipe.tone.highlights = -20.0;
    recipe.presence.clarity = 15.0;
    recipe.presence.dehaze = 10.0;
    recipe.curve.rgb = vec![[0.0, 0.02], [0.5, 0.52], [1.0, 1.0]];
    recipe.color_grading.shadows.hue = 205.0;
    recipe.color_grading.shadows.sat = 14.0;
    recipe.hsl.blue.s = 12.0;
    recipe.color.vibrance = 10.0;
    recipe.local_ops.push(LocalOp {
        id: "loc_1".into(),
        name: "Sky darken".into(),
        enabled: true,
        opacity: 90.0,
        invert: false,
        target: LocalTarget::Region {
            region: "sky".into(),
            subtract_region: None,
            feather: 0.2,
        },
        adjust: LocalAdjust {
            exposure: -0.6,
            clarity: 12.0,
            ..LocalAdjust::default()
        },
    });
    recipe.look.look_id = Some("kodak_portra_400".into());
    recipe.look.strength = 60.0;
    recipe.detail.sharpness = 20.0;
    recipe.grain.amount = 18.0;

    // 10. render_sandbox (triptych)
    let r10 = send_rpc(
        &mut stdin,
        &mut stdout,
        10,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "masks_dir": masks_dir,
            "recipe": recipe,
            "out_path": sandbox_out,
            "compare_mode": "triptych",
            "ref_path": ref_path,
            "max_edge": 512
        }),
    );
    assert_eq!(r10["ok"], true, "{r10}");
    assert!(sandbox_out.is_file());
    assert_eq!(
        r10["result"]["region_after_stats"]
            .as_array()
            .unwrap()
            .len(),
        7
    );
    assert_eq!(
        r10["result"]["critic"]["checks"].as_array().unwrap().len(),
        6
    );

    // 11. render_export (from ORIGINAL src_path with Orientation=6, Display P3 + preserve_exif=true)
    let r11 = send_rpc(
        &mut stdin,
        &mut stdout,
        11,
        "render_export",
        json!({
            "src_path": src_path,
            "masks_dir": masks_dir,
            "recipe": recipe,
            "out_path": export_p3_out,
            "format": "jpeg",
            "quality": 95,
            "color_space": "display_p3",
            "preserve_exif": true
        }),
    );
    assert_eq!(r11["ok"], true, "{r11}");
    assert!(r11["result"]["bytes"].as_u64().unwrap() > 100);
    let exported_loaded = load_oriented_image(&export_p3_out).unwrap();
    assert_eq!(exported_loaded.gamut, KnownGamut::DisplayP3);
    assert_eq!(exported_loaded.exif.orientation, 1);
    assert_eq!(exported_loaded.exif.make.as_deref(), Some("NIKON"));

    // Also test PNG export with preserve_exif=false strips EXIF (supplying masks_dir for enabled semantic op)
    let r11b = send_rpc(
        &mut stdin,
        &mut stdout,
        111,
        "render_export",
        json!({
            "src_path": src_path,
            "masks_dir": masks_dir,
            "recipe": recipe,
            "out_path": export_noexif_out,
            "format": "png",
            "color_space": "srgb",
            "preserve_exif": false
        }),
    );
    assert_eq!(r11b["ok"], true, "{r11b}");
    let (stripped_exif, _) = read_exif_whitelist(&export_noexif_out);
    assert!(stripped_exif.make.is_none());

    // Enabled semantic op without masks_dir must fail loudly with E_INVALID
    let r11_nomask = send_rpc(
        &mut stdin,
        &mut stdout,
        112,
        "render_export",
        json!({
            "src_path": src_path,
            "recipe": recipe,
            "out_path": dir.path().join("should_not_exist.png"),
            "format": "png",
            "color_space": "srgb"
        }),
    );
    assert_eq!(r11_nomask["ok"], false, "{r11_nomask}");
    assert_eq!(r11_nomask["error"]["code"], "E_INVALID");

    // Non-existent masks_dir must fail loudly with E_IO
    let r11_baddir = send_rpc(
        &mut stdin,
        &mut stdout,
        113,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "masks_dir": dir.path().join("missing_masks_dir"),
            "recipe": EditRecipe::default(),
            "out_path": dir.path().join("should_not_exist_2.jpg")
        }),
    );
    assert_eq!(r11_baddir["ok"], false, "{r11_baddir}");
    assert_eq!(r11_baddir["error"]["code"], "E_IO");

    // Built-in look cannot be overridden by custom_lut_path
    let r11_override = send_rpc(
        &mut stdin,
        &mut stdout,
        114,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "masks_dir": masks_dir,
            "recipe": recipe,
            "custom_lut_path": custom_cube_path,
            "out_path": dir.path().join("should_not_exist_3.jpg")
        }),
    );
    assert_eq!(r11_override["ok"], false, "{r11_override}");
    assert_eq!(r11_override["error"]["code"], "E_INVALID");

    // Custom look without custom_lut_path must fail loudly with E_INVALID
    let mut custom_missing_recipe = EditRecipe::default();
    custom_missing_recipe.look.look_id = Some("custom:missing".into());
    custom_missing_recipe.look.strength = 75.0;
    let r11_custom_miss = send_rpc(
        &mut stdin,
        &mut stdout,
        115,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "recipe": custom_missing_recipe,
            "out_path": dir.path().join("should_not_exist_4.jpg")
        }),
    );
    assert_eq!(r11_custom_miss["ok"], false, "{r11_custom_miss}");
    assert_eq!(r11_custom_miss["error"]["code"], "E_INVALID");

    // Triptych compare_mode without ref_path must fail BEFORE rendering with E_INVALID
    let r10_triptych_miss = send_rpc(
        &mut stdin,
        &mut stdout,
        116,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "recipe": EditRecipe::default(),
            "compare_mode": "triptych",
            "out_path": dir.path().join("should_not_exist_5.jpg")
        }),
    );
    assert_eq!(r10_triptych_miss["ok"], false, "{r10_triptych_miss}");
    assert_eq!(r10_triptych_miss["error"]["code"], "E_INVALID");

    // Invalid compare_mode must fail BEFORE rendering with E_INVALID
    let r10_bad_cmp = send_rpc(
        &mut stdin,
        &mut stdout,
        117,
        "render_sandbox",
        json!({
            "work_path": work_path,
            "recipe": EditRecipe::default(),
            "compare_mode": "quad",
            "out_path": dir.path().join("should_not_exist_6.jpg")
        }),
    );
    assert_eq!(r10_bad_cmp["ok"], false, "{r10_bad_cmp}");
    assert_eq!(r10_bad_cmp["error"]["code"], "E_INVALID");

    // 12. export_xmp
    let r12 = send_rpc(
        &mut stdin,
        &mut stdout,
        12,
        "export_xmp",
        json!({ "recipe": recipe, "out_path": xmp_out }),
    );
    assert_eq!(r12["ok"], true, "{r12}");
    assert!(xmp_out.is_file());
    assert!(!r12["result"]["mapped_sections"]
        .as_array()
        .unwrap()
        .is_empty());
    assert!(!r12["result"]["unmapped_notes"]
        .as_array()
        .unwrap()
        .is_empty());

    // 13. export_cube (33^3) and verify reloadability + custom_cube_path texture export
    let r13 = send_rpc(
        &mut stdin,
        &mut stdout,
        13,
        "export_cube",
        json!({ "recipe": recipe, "size": 33, "title": "Kroma Test 33", "out_path": cube_out }),
    );
    assert_eq!(r13["ok"], true, "{r13}");
    assert_eq!(r13["result"]["size"], 33);
    let parsed_cube = load_cube_file(&cube_out).unwrap();
    assert_eq!(parsed_cube.size, 33);
    assert_eq!(parsed_cube.data.len(), 33 * 33 * 33);

    // 14. cluster_batch
    let r14 = send_rpc(
        &mut stdin,
        &mut stdout,
        14,
        "cluster_batch",
        json!({
            "items": [
                { "asset_id": "a1", "thumb_path": thumb_path },
                { "asset_id": "a2", "thumb_path": batch_thumb_2 }
            ],
            "max_clusters": 4
        }),
    );
    assert_eq!(r14["ok"], true, "{r14}");
    assert!(!r14["result"]["clusters"].as_array().unwrap().is_empty());

    // 15. propagate_anchor
    let r15 = send_rpc(
        &mut stdin,
        &mut stdout,
        15,
        "propagate_anchor",
        json!({
            "anchor_work_path": work_path,
            "anchor_recipe": recipe,
            "targets": [
                {
                    "asset_id": "t1",
                    "work_path": batch_thumb_2,
                    "masks_dir": masks_dir,
                    "out_preview_path": prop_out
                }
            ],
            "adapt_exposure": true,
            "adapt_wb": true,
            "rebind_regions": true
        }),
    );
    assert_eq!(r15["ok"], true, "{r15}");
    assert_eq!(r15["result"]["results"].as_array().unwrap().len(), 1);
    assert!(prop_out.is_file());

    // 16. render_contact_sheet
    let r16 = send_rpc(
        &mut stdin,
        &mut stdout,
        16,
        "render_contact_sheet",
        json!({
            "items": [
                { "index": 1, "label": "A1", "image_path": thumb_path },
                { "index": 2, "label": "A2", "image_path": prop_out },
                { "index": 3, "label": "A3", "image_path": ref_path }
            ],
            "tile_size": 256,
            "out_path": sheet_out
        }),
    );
    assert_eq!(r16["ok"], true, "{r16}");
    assert_eq!(r16["result"]["count"], 3);
    assert!(sheet_out.is_file());

    // --- Resilience & Security Gates over persistent worker ---
    // Malicious decompression bomb rejected with E_LIMIT
    let rbomb = send_rpc(
        &mut stdin,
        &mut stdout,
        17,
        "analyze",
        json!({ "image_path": bomb_png }),
    );
    assert_eq!(rbomb["ok"], false);
    assert_eq!(rbomb["error"]["code"], "E_LIMIT");

    // Malformed JSON rejected with E_INVALID, worker stays alive!
    writeln!(stdin, "{{not valid json").unwrap();
    stdin.flush().unwrap();
    let mut bad_line = String::new();
    stdout.read_line(&mut bad_line).unwrap();
    let rbad: Value = serde_json::from_str(bad_line.trim()).unwrap();
    assert_eq!(rbad["ok"], false);
    assert_eq!(rbad["error"]["code"], "E_INVALID");

    // Oversized > 2 MB single line rejected with E_LIMIT, worker stays alive!
    let huge_pad = "x".repeat(2 * 1024 * 1024 + 64);
    writeln!(
        stdin,
        "{{\"id\":99,\"method\":\"ping\",\"pad\":\"{huge_pad}\"}}"
    )
    .unwrap();
    stdin.flush().unwrap();
    let mut limit_line = String::new();
    stdout.read_line(&mut limit_line).unwrap();
    let rlimit: Value = serde_json::from_str(limit_line.trim()).unwrap();
    assert_eq!(rlimit["ok"], false);
    assert_eq!(rlimit["error"]["code"], "E_LIMIT");

    // Invalid UTF-8 line rejected with structured E_INVALID, worker stays alive!
    stdin.write_all(&[0xFF, 0xFE, b'\n']).unwrap();
    stdin.flush().unwrap();
    let mut utf8_line = String::new();
    stdout.read_line(&mut utf8_line).unwrap();
    let rutf8: Value = serde_json::from_str(utf8_line.trim()).unwrap();
    assert_eq!(rutf8["ok"], false);
    assert_eq!(rutf8["error"]["code"], "E_INVALID");

    // Worker still healthy after all errors!
    let r_after = send_rpc(&mut stdin, &mut stdout, 18, "ping", json!({}));
    assert_eq!(r_after["ok"], true);

    // render_export with max_edge scales cleanly at Stage 2 before Stages 3..=14
    let capped_out = dir.path().join("export_capped.jpg");
    let r_cap = send_rpc(
        &mut stdin,
        &mut stdout,
        19,
        "render_export",
        json!({
            "src_path": src_path,
            "masks_dir": masks_dir,
            "recipe": recipe,
            "out_path": capped_out,
            "format": "jpeg",
            "quality": 92,
            "max_edge": 64,
            "color_space": "srgb",
            "preserve_exif": false
        }),
    );
    assert_eq!(r_cap["ok"], true, "{r_cap}");
    assert_eq!(
        r_cap["result"]["width"]
            .as_u64()
            .unwrap()
            .max(r_cap["result"]["height"].as_u64().unwrap()),
        64
    );
    assert!(capped_out.is_file());

    drop(stdin);
    let status = child.wait().unwrap();
    assert!(status.success());
}

#[test]
fn validate_cube_rpc_enforces_authoritative_cube_validation() {
    let dir = tempfile::tempdir().unwrap();

    let mut child = Command::new(engine_bin())
        .arg("--worker")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn kroma-engine --worker");

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    // 1. Valid 17^3 with title + custom domain
    let valid17_path = dir.path().join("valid17.cube");
    let mut lut17 = kroma_engine::lut::Lut3D::identity(17).unwrap();
    lut17.domain_min = [-0.05, 0.0, 0.02];
    lut17.domain_max = [1.15, 1.05, 1.0];
    lut17
        .write_cube_file(Some("Kodak Warm 17"), &valid17_path)
        .unwrap();

    let r1 = send_rpc(
        &mut stdin,
        &mut stdout,
        1,
        "validate_cube",
        json!({ "cube_path": valid17_path }),
    );
    assert_eq!(r1["ok"], true, "{r1}");
    assert_eq!(r1["result"]["size"], 17);
    assert_eq!(r1["result"]["title"], "Kodak Warm 17");
    let dmin = r1["result"]["domain_min"].as_array().unwrap();
    let dmax = r1["result"]["domain_max"].as_array().unwrap();
    assert!((dmin[0].as_f64().unwrap() - (-0.05)).abs() < 1e-5);
    assert!((dmax[0].as_f64().unwrap() - 1.15).abs() < 1e-5);

    // 2. Valid 33^3 without TITLE header -> returns empty string title ""
    let valid33_path = dir.path().join("valid33_notitle.cube");
    let lut33 = kroma_engine::lut::Lut3D::identity(33).unwrap();
    let no_title_text: String = lut33
        .to_cube_string(Some("Temp"))
        .lines()
        .filter(|l| !l.starts_with("TITLE"))
        .collect::<Vec<_>>()
        .join("\n");
    fs::write(&valid33_path, &no_title_text).unwrap();

    let r2 = send_rpc(
        &mut stdin,
        &mut stdout,
        2,
        "validate_cube",
        json!({ "cube_path": valid33_path }),
    );
    assert_eq!(r2["ok"], true, "{r2}");
    assert_eq!(r2["result"]["size"], 33);
    assert_eq!(r2["result"]["title"], "");
    assert_eq!(r2["result"]["domain_min"], json!([0.0, 0.0, 0.0]));
    assert_eq!(r2["result"]["domain_max"], json!([1.0, 1.0, 1.0]));

    // 3. Bad second column (malformed G float) -> E_INVALID
    let base17_text = lut17.to_cube_string(Some("Base17"));
    let bad_col2_path = dir.path().join("bad_col2.cube");
    fs::write(
        &bad_col2_path,
        base17_text.replacen("0.000000 0.000000 0.000000", "0.000000 bad_g 0.000000", 1),
    )
    .unwrap();
    let r3 = send_rpc(
        &mut stdin,
        &mut stdout,
        3,
        "validate_cube",
        json!({ "cube_path": bad_col2_path }),
    );
    assert_eq!(r3["ok"], false, "{r3}");
    assert_eq!(r3["error"]["code"], "E_INVALID");

    // 4. Unsupported LUT_3D_INPUT_RANGE -> E_INVALID
    let input_range_path = dir.path().join("input_range.cube");
    fs::write(
        &input_range_path,
        format!("LUT_3D_INPUT_RANGE 0.0 1.0\n{base17_text}"),
    )
    .unwrap();
    let r4 = send_rpc(
        &mut stdin,
        &mut stdout,
        4,
        "validate_cube",
        json!({ "cube_path": input_range_path }),
    );
    assert_eq!(r4["ok"], false, "{r4}");
    assert_eq!(r4["error"]["code"], "E_INVALID");

    // 5. Inverted domain (DOMAIN_MIN > DOMAIN_MAX) -> E_INVALID
    let inv_domain_path = dir.path().join("inverted_domain.cube");
    let inv_text = base17_text
        .replace(
            "DOMAIN_MIN -0.050000 0.000000 0.020000",
            "DOMAIN_MIN 1.000000 0.000000 0.000000",
        )
        .replace(
            "DOMAIN_MAX 1.150000 1.050000 1.000000",
            "DOMAIN_MAX 0.200000 1.000000 1.000000",
        );
    fs::write(&inv_domain_path, inv_text).unwrap();
    let r5 = send_rpc(
        &mut stdin,
        &mut stdout,
        5,
        "validate_cube",
        json!({ "cube_path": inv_domain_path }),
    );
    assert_eq!(r5["ok"], false, "{r5}");
    assert_eq!(r5["error"]["code"], "E_INVALID");

    // 6. Oversized > 4 MiB .cube file -> E_LIMIT
    let huge_cube_path = dir.path().join("oversized.cube");
    fs::write(
        &huge_cube_path,
        vec![b' '; kroma_engine::lut::MAX_CUBE_BYTES + 64],
    )
    .unwrap();
    let r6 = send_rpc(
        &mut stdin,
        &mut stdout,
        6,
        "validate_cube",
        json!({ "cube_path": huge_cube_path }),
    );
    assert_eq!(r6["ok"], false, "{r6}");
    assert_eq!(r6["error"]["code"], "E_LIMIT");

    drop(stdin);
    let status = child.wait().unwrap();
    assert!(status.success());
}
