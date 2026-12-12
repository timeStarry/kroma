//! NDJSON JSON-RPC 2.0-style worker dispatcher implementing all 16 methods
//! defined in `docs/CONTRACTS.md` Section 3.
//!
//! Enforces strict 2 MB single-line limit, zero image Base64 over stdio,
//! structured error codes (`E_INVALID | E_LIMIT | E_DECODE | E_IO | E_INTERNAL`),
//! and panic containment so untrusted inputs never crash the worker uncleanly.

use std::{
    io::{self, BufRead, Write},
    panic::{catch_unwind, AssertUnwindSafe},
    path::Path,
    time::Instant,
};

use anyhow::{bail, ensure, Context, Result};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::{
    analyze::{analyze_optical_image, solve_baseline},
    batch::{
        cluster_batch, propagate_anchor, render_contact_sheet, BatchClusterInput, ContactSheetItem,
        PropagateTargetInput,
    },
    critic::{evaluate_critic_v2, CriticExemptions, CriticInput},
    icc::{self, KnownGamut},
    io_safe::{
        build_sanitized_exif_tiff, load_oriented_image, resize_long_edge, write_jpeg_444, write_png,
    },
    lut::{get_builtin_look, list_builtin_looks, load_cube_file, ExportLookTextureResult, Lut3D},
    pipeline::{
        bake_recipe_to_lut, render_before_after_sprite, render_linear_pipeline_owned,
        render_pipeline, render_triptych_sprite, validate_render_inputs, LinearImageF32,
        OwnedRenderMode, RenderOptions,
    },
    recipe::EditRecipe,
    regions::{compute_region_after_stats, BuiltinPerceptualMaskProvider, MaskProvider, MaskSet},
    transfer::{extract_style_ref, fit_reference_transfer},
    xmp::export_recipe_xmp,
};

pub const ENGINE_VERSION: &str = env!("CARGO_PKG_VERSION");
pub const MAX_RPC_LINE_BYTES: usize = 2 * 1024 * 1024;

#[derive(Debug, Clone, Deserialize)]
pub struct RpcRequest {
    #[serde(default)]
    pub id: Value,
    pub method: String,
    #[serde(default)]
    pub params: Value,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RpcError {
    pub code: String,
    pub message: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RpcResponse {
    pub id: Value,
    pub ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub result: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<RpcError>,
}

impl RpcResponse {
    pub fn ok(id: Value, result: Value) -> Self {
        Self {
            id,
            ok: true,
            result: Some(result),
            error: None,
        }
    }

    pub fn err(id: Value, code: &str, message: impl Into<String>) -> Self {
        Self {
            id,
            ok: false,
            result: None,
            error: Some(RpcError {
                code: code.to_owned(),
                message: message.into(),
            }),
        }
    }
}

fn classify_error(err: &anyhow::Error) -> (&'static str, String) {
    let msg = format!("{err:#}");
    for code in ["E_INVALID", "E_LIMIT", "E_DECODE", "E_IO", "E_INTERNAL"] {
        if let Some(rest) = msg.strip_prefix(&format!("{code}:")) {
            return (code, rest.trim().to_owned());
        }
        if msg.contains(&format!("{code}:")) {
            return (code, msg);
        }
    }
    ("E_INTERNAL", msg)
}

/// Dispatch a single parsed JSON-RPC request with panic containment.
pub fn dispatch_request(req: RpcRequest) -> RpcResponse {
    let id = req.id.clone();
    let outcome = catch_unwind(AssertUnwindSafe(|| handle_method(&req.method, req.params)));
    match outcome {
        Ok(Ok(val)) => RpcResponse::ok(id, val),
        Ok(Err(err)) => {
            let (code, message) = classify_error(&err);
            RpcResponse::err(id, code, message)
        }
        Err(_) => RpcResponse::err(id, "E_INTERNAL", "Unexpected internal panic in engine"),
    }
}

/// Parse and dispatch one raw NDJSON line (enforcing 2 MB limit).
pub fn handle_raw_line(line: &str) -> RpcResponse {
    if line.len() > MAX_RPC_LINE_BYTES {
        return RpcResponse::err(
            Value::Null,
            "E_LIMIT",
            format!("RPC line exceeds {MAX_RPC_LINE_BYTES} bytes limit"),
        );
    }
    let req: RpcRequest = match serde_json::from_str(line) {
        Ok(r) => r,
        Err(e) => {
            return RpcResponse::err(
                Value::Null,
                "E_INVALID",
                format!("Malformed JSON-RPC request: {e}"),
            );
        }
    };
    dispatch_request(req)
}

enum BoundedLine {
    Line(String),
    InvalidUtf8,
    TooLong,
    Eof,
}

fn read_bounded_line<R: BufRead>(reader: &mut R, max_bytes: usize) -> io::Result<BoundedLine> {
    let mut buf = Vec::new();
    let mut exceeded = false;
    loop {
        let chunk = reader.fill_buf()?;
        if chunk.is_empty() {
            if exceeded {
                return Ok(BoundedLine::TooLong);
            }
            if buf.is_empty() {
                return Ok(BoundedLine::Eof);
            }
            break;
        }
        if let Some(pos) = chunk.iter().position(|&b| b == b'\n') {
            if !exceeded {
                if buf.len() + pos > max_bytes {
                    exceeded = true;
                } else {
                    buf.extend_from_slice(&chunk[..pos]);
                }
            }
            reader.consume(pos + 1);
            if exceeded {
                return Ok(BoundedLine::TooLong);
            }
            break;
        } else {
            if !exceeded {
                if buf.len() + chunk.len() > max_bytes {
                    exceeded = true;
                    buf.clear();
                } else {
                    buf.extend_from_slice(chunk);
                }
            }
            let len = chunk.len();
            reader.consume(len);
        }
    }
    if buf.last() == Some(&b'\r') {
        buf.pop();
    }
    match String::from_utf8(buf) {
        Ok(s) => Ok(BoundedLine::Line(s)),
        Err(_) => Ok(BoundedLine::InvalidUtf8),
    }
}

fn serialize_bounded_response(resp: &RpcResponse, max_bytes: usize) -> String {
    let json_line = serde_json::to_string(resp).unwrap_or_else(|e| {
        format!(
            r#"{{"id":null,"ok":false,"error":{{"code":"E_INTERNAL","message":"Response serialization failed: {e}"}}}}"#
        )
    });
    if json_line.len() <= max_bytes {
        return json_line;
    }
    let err_resp = RpcResponse::err(
        resp.id.clone(),
        "E_LIMIT",
        format!(
            "RPC response exceeds {max_bytes} bytes limit ({} bytes)",
            json_line.len()
        ),
    );
    let err_line = serde_json::to_string(&err_resp).unwrap_or_else(|_| {
        r#"{"id":null,"ok":false,"error":{"code":"E_LIMIT","message":"RPC response exceeds size limit"}}"#
            .to_owned()
    });
    if err_line.len() <= max_bytes {
        err_line
    } else {
        r#"{"id":null,"ok":false,"error":{"code":"E_LIMIT","message":"RPC response exceeds size limit"}}"#
            .to_owned()
    }
}

/// Persistent NDJSON worker loop: reads requests from `input`, writes pure single-line JSON to `output`.
pub fn run_worker_loop<R: BufRead, W: Write>(mut input: R, mut output: W) -> io::Result<()> {
    loop {
        match read_bounded_line(&mut input, MAX_RPC_LINE_BYTES)? {
            BoundedLine::Eof => break,
            BoundedLine::TooLong => {
                let resp = RpcResponse::err(
                    Value::Null,
                    "E_LIMIT",
                    format!("RPC request line exceeds {MAX_RPC_LINE_BYTES} bytes limit"),
                );
                let json_line = serialize_bounded_response(&resp, MAX_RPC_LINE_BYTES);
                writeln!(output, "{json_line}")?;
                output.flush()?;
            }
            BoundedLine::InvalidUtf8 => {
                let resp = RpcResponse::err(
                    Value::Null,
                    "E_INVALID",
                    "RPC request line is not valid UTF-8",
                );
                let json_line = serialize_bounded_response(&resp, MAX_RPC_LINE_BYTES);
                writeln!(output, "{json_line}")?;
                output.flush()?;
            }
            BoundedLine::Line(line) => {
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    continue;
                }
                let resp = handle_raw_line(trimmed);
                let json_line = serialize_bounded_response(&resp, MAX_RPC_LINE_BYTES);
                writeln!(output, "{json_line}")?;
                output.flush()?;
            }
        }
    }
    Ok(())
}

// --- Method parameter structs & handlers (all 16 CONTRACTS.md methods) ---

fn parse_params<T: for<'de> Deserialize<'de>>(params: Value) -> Result<T> {
    let v = if params.is_null() {
        Value::Object(serde_json::Map::new())
    } else {
        params
    };
    serde_json::from_value(v).context("E_INVALID: Invalid method parameters")
}

fn load_optional_lut(custom_lut_path: Option<&str>) -> Result<Option<Lut3D>> {
    match custom_lut_path.map(str::trim).filter(|s| !s.is_empty()) {
        Some(p) => Ok(Some(load_cube_file(Path::new(p))?)),
        None => Ok(None),
    }
}

fn load_optional_masks(masks_dir: Option<&str>) -> Result<Option<MaskSet>> {
    match masks_dir.map(str::trim).filter(|s| !s.is_empty()) {
        Some(dir) => Ok(Some(MaskSet::load_from_dir(Path::new(dir))?)),
        None => Ok(None),
    }
}

#[derive(Deserialize)]
struct PrepareAssetParams {
    src_path: String,
    work_out_path: String,
    thumb_out_path: String,
    ai_proxy_out_path: String,
}

#[derive(Deserialize)]
struct ExtractRegionsParams {
    work_path: String,
    masks_dir: String,
}

#[derive(Deserialize)]
struct AnalyzeParams {
    image_path: String,
    #[serde(default)]
    exif: Option<Value>,
}

#[derive(Deserialize)]
struct SolveBaselineParams {
    image_path: String,
    #[serde(default)]
    exif: Option<Value>,
    #[serde(default)]
    style: Option<String>,
    #[serde(default = "default_strength_80")]
    strength: f64,
}
fn default_strength_80() -> f64 {
    80.0
}

#[derive(Deserialize)]
struct ExportLookTextureParams {
    #[serde(default)]
    look_id: Option<String>,
    #[serde(default)]
    custom_cube_path: Option<String>,
    out_bin_path: String,
}

#[derive(Deserialize)]
struct ExtractStyleRefParams {
    ref_image_path: String,
}

#[derive(Deserialize)]
struct FitReferenceTransferParams {
    work_path: String,
    #[serde(default)]
    masks_dir: Option<String>,
    ref_image_path: String,
    #[serde(default = "default_transfer_strength")]
    strength: f64,
    #[serde(default = "default_true")]
    protect_skin: bool,
    #[serde(default)]
    exif: Option<Value>,
}
fn default_transfer_strength() -> f64 {
    65.0
}
fn default_true() -> bool {
    true
}

#[derive(Deserialize)]
struct RenderSandboxParams {
    work_path: String,
    #[serde(default)]
    masks_dir: Option<String>,
    #[serde(default)]
    recipe: EditRecipe,
    #[serde(default, alias = "custom_cube_path")]
    custom_lut_path: Option<String>,
    out_path: String,
    #[serde(default = "default_compare_none")]
    compare_mode: String,
    #[serde(default, alias = "ref_image_path")]
    ref_path: Option<String>,
    #[serde(default = "default_sandbox_edge")]
    max_edge: u32,
    #[serde(default)]
    exemptions: CriticExemptions,
    #[serde(default)]
    exif: Option<Value>,
}
fn default_compare_none() -> String {
    "none".to_owned()
}
fn default_sandbox_edge() -> u32 {
    1024
}

#[derive(Deserialize)]
struct RenderExportParams {
    src_path: String,
    #[serde(default)]
    masks_dir: Option<String>,
    #[serde(default)]
    recipe: EditRecipe,
    #[serde(default, alias = "custom_cube_path")]
    custom_lut_path: Option<String>,
    out_path: String,
    #[serde(default = "default_format_jpeg")]
    format: String,
    #[serde(default = "default_quality_95")]
    quality: u8,
    #[serde(default)]
    max_edge: Option<u32>,
    #[serde(default = "default_srgb")]
    color_space: String,
    #[serde(default = "default_true")]
    preserve_exif: bool,
}
fn default_format_jpeg() -> String {
    "jpeg".to_owned()
}
fn default_quality_95() -> u8 {
    95
}
fn default_srgb() -> String {
    "srgb".to_owned()
}

#[derive(Deserialize)]
struct ExportXmpParams {
    #[serde(default)]
    recipe: EditRecipe,
    out_path: String,
}

#[derive(Deserialize)]
struct ValidateCubeParams {
    cube_path: String,
}

#[derive(Deserialize)]
struct ExportCubeParams {
    #[serde(default)]
    recipe: EditRecipe,
    #[serde(default, alias = "custom_cube_path")]
    custom_lut_path: Option<String>,
    #[serde(default = "default_cube_33")]
    size: usize,
    #[serde(default = "default_cube_title")]
    title: String,
    out_path: String,
}
fn default_cube_33() -> usize {
    33
}
fn default_cube_title() -> String {
    "Kroma Look".to_owned()
}

#[derive(Deserialize)]
struct ClusterBatchParams {
    items: Vec<BatchClusterInput>,
    #[serde(default)]
    max_clusters: Option<usize>,
}

#[derive(Deserialize)]
struct PropagateAnchorParams {
    anchor_work_path: String,
    #[serde(default)]
    anchor_recipe: EditRecipe,
    #[serde(default, alias = "custom_cube_path")]
    custom_lut_path: Option<String>,
    targets: Vec<PropagateTargetInput>,
    #[serde(default = "default_true")]
    adapt_exposure: bool,
    #[serde(default = "default_true")]
    adapt_wb: bool,
    #[serde(default = "default_true")]
    rebind_regions: bool,
}

#[derive(Deserialize)]
struct RenderContactSheetParams {
    items: Vec<ContactSheetItem>,
    #[serde(default = "default_tile_512")]
    tile_size: u32,
    out_path: String,
}
fn default_tile_512() -> u32 {
    512
}

fn handle_method(method: &str, params: Value) -> Result<Value> {
    match method {
        "ping" => Ok(json!({
            "version": ENGINE_VERSION,
            "looks_count": list_builtin_looks().len()
        })),

        "prepare_asset" => {
            let p: PrepareAssetParams = parse_params(params)?;
            let loaded = load_oriented_image(Path::new(&p.src_path))?;
            let orig_w = loaded.rgb.width();
            let orig_h = loaded.rgb.height();
            let source_gamut = loaded.gamut;

            // Convert working copy into sRGB Rec.709 so WebGL2 & Rust share identical working base
            let mut srgb_rgb = loaded.rgb;
            if source_gamut != KnownGamut::Srgb {
                icc::convert_rgb_image(&mut srgb_rgb, source_gamut, KnownGamut::Srgb);
            }

            let work_img = resize_long_edge(&srgb_rgb, 2048);
            let thumb_img = resize_long_edge(&work_img, 512);
            let ai_proxy_img = resize_long_edge(&work_img, 1024);

            let srgb_icc = icc::srgb_icc();
            write_jpeg_444(
                &work_img,
                Path::new(&p.work_out_path),
                95,
                Some(&srgb_icc),
                None,
            )?;
            write_jpeg_444(
                &thumb_img,
                Path::new(&p.thumb_out_path),
                82,
                Some(&srgb_icc),
                None,
            )?;
            write_jpeg_444(
                &ai_proxy_img,
                Path::new(&p.ai_proxy_out_path),
                85,
                Some(&srgb_icc),
                None,
            )?;

            let analysis = analyze_optical_image(&work_img, &loaded.exif);
            Ok(json!({
                "width": orig_w,
                "height": orig_h,
                "work_width": work_img.width(),
                "work_height": work_img.height(),
                "color_space": source_gamut.as_str(),
                "exif": loaded.exif,
                "analysis": analysis
            }))
        }

        "extract_regions" => {
            let p: ExtractRegionsParams = parse_params(params)?;
            let loaded = load_oriented_image(Path::new(&p.work_path))?;
            let provider = BuiltinPerceptualMaskProvider;
            let extracted = provider.extract_masks(&loaded.rgb, Some(Path::new(&p.masks_dir)))?;
            Ok(json!({ "regions": extracted.stats }))
        }

        "analyze" => {
            let p: AnalyzeParams = parse_params(params)?;
            let mut loaded = load_oriented_image(Path::new(&p.image_path))?;
            if let Some(ov) = &p.exif {
                loaded.exif.merge_from_json(ov);
            }
            let analysis = analyze_optical_image(&loaded.rgb, &loaded.exif);
            Ok(json!({ "analysis": analysis }))
        }

        "solve_baseline" => {
            let p: SolveBaselineParams = parse_params(params)?;
            ensure!(
                p.strength.is_finite() && (0.0..=100.0).contains(&p.strength),
                "E_INVALID: strength must be within 0..=100"
            );
            let mut loaded = load_oriented_image(Path::new(&p.image_path))?;
            if let Some(ov) = &p.exif {
                loaded.exif.merge_from_json(ov);
            }
            let sol = solve_baseline(&loaded.rgb, &loaded.exif, p.style.as_deref(), p.strength);
            Ok(serde_json::to_value(sol)?)
        }

        "list_looks" => Ok(json!({ "looks": list_builtin_looks() })),

        "export_look_texture" => {
            let p: ExportLookTextureParams = parse_params(params)?;
            let look_id = p
                .look_id
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty());
            let cube_path = p
                .custom_cube_path
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty());

            let res = match (look_id, cube_path) {
                (Some(id), Some(cp)) if id.starts_with("custom:") => {
                    let lut = load_cube_file(Path::new(cp))?;
                    lut.export_rgba32f_flat(Path::new(&p.out_bin_path))?;
                    ExportLookTextureResult {
                        size: lut.size,
                        format: "rgba32f_flat".to_owned(),
                        domain_min: lut.domain_min,
                        domain_max: lut.domain_max,
                    }
                }
                (Some(id), Some(_)) => {
                    bail!(
                        "E_INVALID: Built-in look '{id}' cannot be overridden by custom_cube_path"
                    )
                }
                (Some(id), None) if id.starts_with("custom:") => {
                    bail!("E_INVALID: Custom look '{id}' requires custom_cube_path")
                }
                (Some(id), None) => {
                    let look = get_builtin_look(id)
                        .with_context(|| format!("E_INVALID: Unknown built-in look_id '{id}'"))?;
                    look.lut.export_rgba32f_flat(Path::new(&p.out_bin_path))?;
                    ExportLookTextureResult {
                        size: look.lut.size,
                        format: "rgba32f_flat".to_owned(),
                        domain_min: look.lut.domain_min,
                        domain_max: look.lut.domain_max,
                    }
                }
                (None, Some(cp)) => {
                    let lut = load_cube_file(Path::new(cp))?;
                    lut.export_rgba32f_flat(Path::new(&p.out_bin_path))?;
                    ExportLookTextureResult {
                        size: lut.size,
                        format: "rgba32f_flat".to_owned(),
                        domain_min: lut.domain_min,
                        domain_max: lut.domain_max,
                    }
                }
                (None, None) => {
                    bail!("E_INVALID: Either look_id or custom_cube_path is required")
                }
            };
            Ok(serde_json::to_value(res)?)
        }

        "extract_style_ref" => {
            let p: ExtractStyleRefParams = parse_params(params)?;
            let loaded = load_oriented_image(Path::new(&p.ref_image_path))?;
            let sig = extract_style_ref(&loaded.rgb);
            Ok(json!({ "signature": sig }))
        }

        "fit_reference_transfer" => {
            let p: FitReferenceTransferParams = parse_params(params)?;
            ensure!(
                p.strength.is_finite() && (0.0..=100.0).contains(&p.strength),
                "E_INVALID: strength must be within 0..=100"
            );
            let mut work = load_oriented_image(Path::new(&p.work_path))?;
            if let Some(ov) = &p.exif {
                work.exif.merge_from_json(ov);
            }
            let ref_img = load_oriented_image(Path::new(&p.ref_image_path))?;
            let masks = load_optional_masks(p.masks_dir.as_deref())?;
            let res = fit_reference_transfer(
                &work.rgb,
                masks.as_ref(),
                &ref_img.rgb,
                p.strength,
                p.protect_skin,
                Some(&work.exif),
            );
            Ok(serde_json::to_value(res)?)
        }

        "render_sandbox" => {
            let t0 = Instant::now();
            let mut p: RenderSandboxParams = parse_params(params)?;
            p.recipe.canonicalize();
            p.recipe.validate()?;

            // Validate compare_mode & triptych reference BEFORE rendering
            ensure!(
                matches!(
                    p.compare_mode.as_str(),
                    "none" | "before_after" | "triptych"
                ),
                "E_INVALID: Unknown compare_mode '{}'",
                p.compare_mode
            );
            let triptych_ref = if p.compare_mode == "triptych" {
                let rp = p
                    .ref_path
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .context(
                        "E_INVALID: compare_mode 'triptych' requires ref_path / ref_image_path",
                    )?;
                Some(load_oriented_image(Path::new(rp))?)
            } else {
                None
            };

            let masks = load_optional_masks(p.masks_dir.as_deref())?;
            let custom_lut = load_optional_lut(p.custom_lut_path.as_deref())?;
            validate_render_inputs(&p.recipe, masks.as_ref(), custom_lut.as_ref())?;

            let mut loaded = load_oriented_image(Path::new(&p.work_path))?;
            if let Some(ov) = &p.exif {
                loaded.exif.merge_from_json(ov);
            }
            let max_edge = p.max_edge.clamp(64, 4096);
            let work = resize_long_edge(&loaded.rgb, max_edge);

            // Geometry-aligned Before frame so Critic v2 compares identical framing
            let geom_only = EditRecipe {
                geometry: p.recipe.geometry.clone(),
                ..EditRecipe::default()
            };
            let before = render_pipeline(
                &work,
                &geom_only,
                &RenderOptions {
                    source_gamut: loaded.gamut,
                    target_gamut: KnownGamut::Srgb,
                    masks: None,
                    custom_lut: None,
                },
            );

            let after = render_pipeline(
                &work,
                &p.recipe,
                &RenderOptions {
                    source_gamut: loaded.gamut,
                    target_gamut: KnownGamut::Srgb,
                    masks: masks.as_ref(),
                    custom_lut: custom_lut.as_ref(),
                },
            );

            let critic = evaluate_critic_v2(&CriticInput {
                before_srgb: &before.srgb_f32,
                after_srgb: &after.srgb_f32,
                width: after.width,
                height: after.height,
                src_w: work.width() as usize,
                src_h: work.height() as usize,
                recipe: &p.recipe,
                masks: masks.as_ref(),
                exif: Some(&loaded.exif),
                exemptions: p.exemptions,
            })?;

            let region_after_stats = masks
                .as_ref()
                .map(|m| {
                    compute_region_after_stats(
                        &after.srgb_f32,
                        after.width,
                        after.height,
                        m,
                        &p.recipe.geometry,
                        work.width() as usize,
                        work.height() as usize,
                    )
                })
                .unwrap_or_default();

            let out_img = match p.compare_mode.as_str() {
                "before_after" => render_before_after_sprite(&before.rgb, &after.rgb, max_edge),
                "triptych" => {
                    let ref_loaded = triptych_ref
                        .as_ref()
                        .context("E_INVALID: Missing triptych reference image")?;
                    render_triptych_sprite(&ref_loaded.rgb, &before.rgb, &after.rgb, max_edge)
                }
                "none" => after.rgb.clone(),
                other => bail!("E_INVALID: Unknown compare_mode '{other}'"),
            };

            let out_path = Path::new(&p.out_path);
            let srgb_icc = icc::srgb_icc();
            if out_path
                .extension()
                .and_then(|e| e.to_str())
                .is_some_and(|e| e.eq_ignore_ascii_case("png"))
            {
                write_png(&out_img, out_path, Some(&srgb_icc), None)?;
            } else {
                write_jpeg_444(&out_img, out_path, 90, Some(&srgb_icc), None)?;
            }

            Ok(json!({
                "width": out_img.width(),
                "height": out_img.height(),
                "critic": critic,
                "region_after_stats": region_after_stats,
                "render_ms": t0.elapsed().as_millis() as u64
            }))
        }

        "render_export" => {
            let t0 = Instant::now();
            let mut p: RenderExportParams = parse_params(params)?;
            p.recipe.canonicalize();
            p.recipe.validate()?;
            let target_gamut = KnownGamut::parse(&p.color_space)
                .with_context(|| format!("E_INVALID: Unknown color_space '{}'", p.color_space))?;
            ensure!(
                matches!(p.format.as_str(), "jpeg" | "jpg" | "png"),
                "E_INVALID: format must be jpeg or png"
            );

            let masks = load_optional_masks(p.masks_dir.as_deref())?;
            let custom_lut = load_optional_lut(p.custom_lut_path.as_deref())?;
            validate_render_inputs(&p.recipe, masks.as_ref(), custom_lut.as_ref())?;

            // Stage 0 EXIF Orientation applied inside `load_oriented_image`
            let loaded = load_oriented_image(Path::new(&p.src_path))?;
            let source_gamut = loaded.gamut;
            let exif_tiff = p
                .preserve_exif
                .then(|| build_sanitized_exif_tiff(&loaded.exif));
            let linear = LinearImageF32::from_rgb_image(&loaded.rgb, source_gamut);
            // Release 8-bit source buffer (~240 MB at 80MP) immediately before pipeline execution.
            drop(loaded);

            let rendered = render_linear_pipeline_owned(
                linear,
                &p.recipe,
                &RenderOptions {
                    source_gamut,
                    target_gamut,
                    masks: masks.as_ref(),
                    custom_lut: custom_lut.as_ref(),
                },
                OwnedRenderMode::export(p.max_edge),
            );
            let final_img = rendered.rgb;

            let icc_bytes = icc::icc_profile_for_gamut(target_gamut);
            let bytes = if p.format == "png" {
                write_png(
                    &final_img,
                    Path::new(&p.out_path),
                    Some(&icc_bytes),
                    exif_tiff.as_deref(),
                )?
            } else {
                write_jpeg_444(
                    &final_img,
                    Path::new(&p.out_path),
                    p.quality.clamp(1, 100),
                    Some(&icc_bytes),
                    exif_tiff.as_deref(),
                )?
            };

            Ok(json!({
                "width": final_img.width(),
                "height": final_img.height(),
                "bytes": bytes,
                "render_ms": t0.elapsed().as_millis() as u64
            }))
        }

        "export_xmp" => {
            let p: ExportXmpParams = parse_params(params)?;
            let res = export_recipe_xmp(&p.recipe, Path::new(&p.out_path))?;
            Ok(serde_json::to_value(res)?)
        }

        "validate_cube" => {
            let p: ValidateCubeParams = parse_params(params)?;
            let path = p.cube_path.trim();
            ensure!(!path.is_empty(), "E_INVALID: cube_path is required");
            let lut = load_cube_file(Path::new(path))?;
            Ok(json!({
                "size": lut.size,
                "domain_min": lut.domain_min,
                "domain_max": lut.domain_max,
                "title": lut.title
            }))
        }

        "export_cube" => {
            let mut p: ExportCubeParams = parse_params(params)?;
            p.recipe.canonicalize();
            p.recipe.validate()?;
            let custom_lut = load_optional_lut(p.custom_lut_path.as_deref())?;
            let baked = bake_recipe_to_lut(&p.recipe, custom_lut.as_ref(), p.size, &p.title)?;
            let bytes = baked.write_cube_file(Some(&p.title), Path::new(&p.out_path))?;
            Ok(json!({
                "size": baked.size,
                "bytes": bytes
            }))
        }

        "cluster_batch" => {
            let p: ClusterBatchParams = parse_params(params)?;
            let clusters = cluster_batch(&p.items, p.max_clusters)?;
            Ok(json!({ "clusters": clusters }))
        }

        "propagate_anchor" => {
            let mut p: PropagateAnchorParams = parse_params(params)?;
            p.anchor_recipe.canonicalize();
            p.anchor_recipe.validate()?;
            let custom_lut = load_optional_lut(p.custom_lut_path.as_deref())?;
            let res = propagate_anchor(
                Path::new(&p.anchor_work_path),
                &p.anchor_recipe,
                custom_lut.as_ref(),
                &p.targets,
                p.adapt_exposure,
                p.adapt_wb,
                p.rebind_regions,
            )?;
            Ok(serde_json::to_value(res)?)
        }

        "render_contact_sheet" => {
            let p: RenderContactSheetParams = parse_params(params)?;
            let res = render_contact_sheet(&p.items, p.tile_size, Path::new(&p.out_path))?;
            Ok(serde_json::to_value(res)?)
        }

        other => bail!("E_INVALID: Unknown JSON-RPC method '{other}'"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn worker_loop_emits_structured_error_on_invalid_utf8_and_stays_alive() {
        let mut raw_input = Vec::new();
        raw_input.extend_from_slice(&[0xFF, 0xFE, 0xFD, b'\n']);
        raw_input.extend_from_slice(br#"{"id":42,"method":"ping","params":{}}"#);
        raw_input.push(b'\n');

        let mut output = Vec::new();
        run_worker_loop(Cursor::new(raw_input), &mut output).unwrap();

        let text = String::from_utf8(output).unwrap();
        let lines: Vec<&str> = text.lines().collect();
        assert_eq!(
            lines.len(),
            2,
            "Expected 2 JSON response lines, got: {text}"
        );

        let r0: Value = serde_json::from_str(lines[0]).unwrap();
        assert_eq!(r0["ok"], false);
        assert_eq!(r0["error"]["code"], "E_INVALID");

        let r1: Value = serde_json::from_str(lines[1]).unwrap();
        assert_eq!(r1["id"], 42);
        assert_eq!(r1["ok"], true);
    }

    #[test]
    fn serialize_bounded_response_enforces_limit_with_matching_id() {
        let huge = RpcResponse::ok(json!(77), json!({ "blob": "a".repeat(256) }));
        let bounded = serialize_bounded_response(&huge, 180);
        assert!(bounded.len() <= 180, "bounded len = {}", bounded.len());
        let parsed: Value = serde_json::from_str(&bounded).unwrap();
        assert_eq!(parsed["id"], 77);
        assert_eq!(parsed["ok"], false);
        assert_eq!(parsed["error"]["code"], "E_LIMIT");
    }
}
