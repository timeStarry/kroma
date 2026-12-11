//! `EditRecipe` v2 schema, strict validation, canonicalization, patch/delta application,
//! human-readable diff chips, Fritsch-Carlson monotone cubic curve LUTs, and rotated crop math.
//!
//! Field names and ranges match `docs/CONTRACTS.md` Section 1 verbatim.

use std::collections::HashSet;

use anyhow::{bail, ensure, Context, Result};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};

pub const EDIT_RECIPE_VERSION: u32 = 2;
pub const MAX_CURVE_POINTS: usize = 16;
pub const MAX_LOCAL_OPS: usize = 8;

pub const VALID_REGIONS: [&str; 7] = [
    "sky",
    "skin",
    "subject",
    "foliage",
    "background",
    "highlights_zone",
    "shadows_zone",
];

fn recipe_v2() -> u32 {
    EDIT_RECIPE_VERSION
}
fn default_wb_mode() -> String {
    "as_shot".to_owned()
}
fn default_wb_temp() -> f64 {
    5500.0
}
fn default_blending() -> f64 {
    50.0
}
fn is_default_blending(v: &f64) -> bool {
    (*v - 50.0).abs() < 1e-4
}
fn default_true() -> bool {
    true
}
fn is_true(v: &bool) -> bool {
    *v
}
fn is_false(v: &bool) -> bool {
    !*v
}
fn is_zero_f64(v: &f64) -> bool {
    v.abs() < 1e-6
}
fn is_zero_u16(v: &u16) -> bool {
    *v == 0
}
fn default_100() -> f64 {
    100.0
}
fn is_100(v: &f64) -> bool {
    (*v - 100.0).abs() < 1e-4
}
fn default_region_feather() -> f64 {
    0.2
}
fn default_radial_feather() -> f64 {
    50.0
}
fn default_luma_feather() -> f64 {
    0.15
}
fn default_color_hue_width() -> f64 {
    30.0
}
fn default_color_min_sat() -> f64 {
    0.12
}
fn default_color_feather() -> f64 {
    0.35
}
fn default_grain_size() -> f64 {
    25.0
}
fn is_default_grain_size(v: &f64) -> bool {
    (*v - 25.0).abs() < 1e-4
}
fn default_grain_roughness() -> f64 {
    50.0
}
fn is_default_grain_roughness(v: &f64) -> bool {
    (*v - 50.0).abs() < 1e-4
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq)]
pub struct Crop {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

impl Default for Crop {
    fn default() -> Self {
        Self {
            x: 0.0,
            y: 0.0,
            width: 1.0,
            height: 1.0,
        }
    }
}

impl Crop {
    pub fn is_full(&self) -> bool {
        self.x <= 1e-6 && self.y <= 1e-6 && self.width >= 1.0 - 1e-6 && self.height >= 1.0 - 1e-6
    }

    pub fn validate(&self) -> Result<()> {
        for (name, v) in [
            ("x", self.x),
            ("y", self.y),
            ("width", self.width),
            ("height", self.height),
        ] {
            ensure!(v.is_finite(), "E_INVALID: crop.{name} must be finite");
        }
        ensure!(
            self.x >= -1e-6 && self.y >= -1e-6,
            "E_INVALID: crop origin must be >= 0"
        );
        ensure!(
            self.width >= 0.01 && self.height >= 0.01,
            "E_INVALID: crop width and height must be >= 0.01"
        );
        ensure!(
            self.x + self.width <= 1.0 + 1e-5 && self.y + self.height <= 1.0 + 1e-5,
            "E_INVALID: crop exceeds [0, 1] normalized image bounds"
        );
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        self.x = self.x.clamp(0.0, 0.99);
        self.y = self.y.clamp(0.0, 0.99);
        self.width = self.width.clamp(0.01, 1.0 - self.x);
        self.height = self.height.clamp(0.01, 1.0 - self.y);
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct GeometryEdit {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub crop: Option<Crop>,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub angle: f64,
    #[serde(default, skip_serializing_if = "is_zero_u16")]
    pub rotate_90: u16,
    #[serde(default, skip_serializing_if = "is_false")]
    pub flip_h: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub flip_v: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub aspect_preset: Option<String>,
}

impl GeometryEdit {
    pub fn is_identity(&self) -> bool {
        self.crop.is_none_or(|c| c.is_full())
            && is_zero_f64(&self.angle)
            && self.rotate_90 == 0
            && !self.flip_h
            && !self.flip_v
    }

    pub fn effective_crop(&self) -> Crop {
        self.crop.unwrap_or_default()
    }

    pub fn validate(&self) -> Result<()> {
        if let Some(crop) = self.crop {
            crop.validate()?;
        }
        ensure!(
            self.angle.is_finite() && (-45.0..=45.0).contains(&self.angle),
            "E_INVALID: geometry.angle must be within -45..=45"
        );
        ensure!(
            matches!(self.rotate_90, 0 | 90 | 180 | 270),
            "E_INVALID: geometry.rotate_90 must be 0, 90, 180 or 270"
        );
        if let Some(preset) = &self.aspect_preset {
            ensure!(
                matches!(
                    preset.as_str(),
                    "free" | "original" | "3:2" | "4:3" | "16:9" | "4:5" | "1:1" | "9:16"
                ),
                "E_INVALID: Unknown geometry.aspect_preset"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.angle.abs() < 1e-4 {
            self.angle = 0.0;
        }
        if let Some(mut c) = self.crop {
            c.canonicalize();
            if c.is_full() {
                self.crop = None;
            } else {
                self.crop = Some(c);
            }
        }
        if self.is_identity() {
            self.aspect_preset = None;
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WhiteBalanceEdit {
    #[serde(default = "default_wb_mode")]
    pub mode: String,
    #[serde(default = "default_wb_temp")]
    pub temp: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub tint: f64,
}

impl Default for WhiteBalanceEdit {
    fn default() -> Self {
        Self {
            mode: default_wb_mode(),
            temp: default_wb_temp(),
            tint: 0.0,
        }
    }
}

impl WhiteBalanceEdit {
    pub fn is_identity(&self) -> bool {
        (self.temp - 5500.0).abs() < 1e-2 && is_zero_f64(&self.tint) && self.mode == "as_shot"
    }

    pub fn is_neutral_gains(&self) -> bool {
        (self.temp - 5500.0).abs() < 1e-2 && is_zero_f64(&self.tint)
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            matches!(
                self.mode.as_str(),
                "as_shot"
                    | "auto"
                    | "custom"
                    | "daylight"
                    | "cloudy"
                    | "shade"
                    | "tungsten"
                    | "fluorescent"
                    | "flash"
            ),
            "E_INVALID: Unknown wb.mode"
        );
        ensure!(
            self.temp.is_finite() && (2000.0..=20_000.0).contains(&self.temp),
            "E_INVALID: wb.temp must be within 2000..=20000"
        );
        ensure!(
            self.tint.is_finite() && (-150.0..=150.0).contains(&self.tint),
            "E_INVALID: wb.tint must be within -150..=150"
        );
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.tint.abs() < 1e-4 {
            self.tint = 0.0;
        }
        if (self.temp - 5500.0).abs() < 1e-2 && self.tint == 0.0 {
            self.temp = 5500.0;
            if self.mode == "custom" {
                self.mode = "as_shot".to_owned();
            }
        } else if self.mode == "as_shot" {
            // Preserve caller's explicit temp/tint adjustment rather than discarding it.
            self.mode = "custom".to_owned();
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ToneEdit {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub exposure: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub contrast: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub highlights: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub shadows: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub whites: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub blacks: f64,
}

impl ToneEdit {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.exposure)
            && is_zero_f64(&self.contrast)
            && is_zero_f64(&self.highlights)
            && is_zero_f64(&self.shadows)
            && is_zero_f64(&self.whites)
            && is_zero_f64(&self.blacks)
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.exposure.is_finite() && (-5.0..=5.0).contains(&self.exposure),
            "E_INVALID: tone.exposure must be within -5..=5"
        );
        for (name, val) in [
            ("contrast", self.contrast),
            ("highlights", self.highlights),
            ("shadows", self.shadows),
            ("whites", self.whites),
            ("blacks", self.blacks),
        ] {
            ensure!(
                val.is_finite() && (-100.0..=100.0).contains(&val),
                "E_INVALID: tone.{name} must be within -100..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        for v in [
            &mut self.exposure,
            &mut self.contrast,
            &mut self.highlights,
            &mut self.shadows,
            &mut self.whites,
            &mut self.blacks,
        ] {
            if v.abs() < 1e-4 {
                *v = 0.0;
            }
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct PresenceEdit {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub dehaze: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub clarity: f64,
}

impl PresenceEdit {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.dehaze) && is_zero_f64(&self.clarity)
    }

    pub fn validate(&self) -> Result<()> {
        for (name, val) in [("dehaze", self.dehaze), ("clarity", self.clarity)] {
            ensure!(
                val.is_finite() && (-100.0..=100.0).contains(&val),
                "E_INVALID: presence.{name} must be within -100..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.dehaze.abs() < 1e-4 {
            self.dehaze = 0.0;
        }
        if self.clarity.abs() < 1e-4 {
            self.clarity = 0.0;
        }
    }
}

pub fn is_identity_curve_points(pts: &[[f64; 2]]) -> bool {
    if pts.is_empty() {
        return true;
    }
    pts.iter().all(|p| (p[0] - p[1]).abs() < 1e-4)
}

fn canonicalize_curve_channel(pts: &mut Vec<[f64; 2]>) {
    if pts.is_empty() {
        return;
    }
    pts.retain(|p| p[0].is_finite() && p[1].is_finite());
    for p in pts.iter_mut() {
        p[0] = (p[0].clamp(0.0, 1.0) * 10_000.0).round() / 10_000.0;
        p[1] = (p[1].clamp(0.0, 1.0) * 10_000.0).round() / 10_000.0;
    }
    pts.sort_by(|a, b| a[0].total_cmp(&b[0]));
    let mut dedup: Vec<[f64; 2]> = Vec::with_capacity(pts.len());
    for p in pts.iter().copied() {
        if let Some(last) = dedup.last_mut() {
            if (p[0] - last[0]).abs() < 1e-4 {
                *last = p;
                continue;
            }
        }
        dedup.push(p);
    }
    if dedup.len() < 2 || is_identity_curve_points(&dedup) {
        pts.clear();
    } else {
        *pts = dedup;
    }
}

fn validate_curve_channel(name: &str, pts: &[[f64; 2]]) -> Result<()> {
    if pts.is_empty() {
        return Ok(());
    }
    ensure!(
        pts.len() >= 2 && pts.len() <= MAX_CURVE_POINTS,
        "E_INVALID: curve.{name} must have 0 or 2..={MAX_CURVE_POINTS} points"
    );
    let mut prev_x = -1.0_f64;
    for p in pts {
        ensure!(
            p[0].is_finite() && p[1].is_finite(),
            "E_INVALID: curve.{name} point must be finite"
        );
        ensure!(
            (0.0..=1.0).contains(&p[0]) && (0.0..=1.0).contains(&p[1]),
            "E_INVALID: curve.{name} coordinates must be within 0..=1"
        );
        ensure!(
            p[0] > prev_x,
            "E_INVALID: curve.{name} x coordinates must be strictly increasing"
        );
        prev_x = p[0];
    }
    Ok(())
}

/// Evaluates a Fritsch-Carlson monotone cubic Hermite spline into a 256-entry `[0.0, 1.0]` LUT.
pub fn build_curve_lut(pts: &[[f64; 2]]) -> [f32; 256] {
    let mut lut = [0.0_f32; 256];
    if pts.len() < 2 || is_identity_curve_points(pts) {
        for (i, slot) in lut.iter_mut().enumerate() {
            *slot = (i as f32) / 255.0;
        }
        return lut;
    }
    let n = pts.len();
    let mut h = vec![0.0_f64; n - 1];
    let mut delta = vec![0.0_f64; n - 1];
    for k in 0..n - 1 {
        h[k] = (pts[k + 1][0] - pts[k][0]).max(1e-6);
        delta[k] = (pts[k + 1][1] - pts[k][1]) / h[k];
    }
    let mut m = vec![0.0_f64; n];
    m[0] = delta[0];
    m[n - 1] = delta[n - 2];
    for k in 1..n - 1 {
        if delta[k - 1] * delta[k] <= 0.0 {
            m[k] = 0.0;
        } else {
            m[k] = 0.5 * (delta[k - 1] + delta[k]);
        }
    }
    for k in 0..n - 1 {
        if delta[k].abs() < 1e-6 {
            m[k] = 0.0;
            m[k + 1] = 0.0;
        } else {
            let a = m[k] / delta[k];
            let b = m[k + 1] / delta[k];
            let r2 = a * a + b * b;
            if r2 > 9.0 {
                let tau = 3.0 / r2.sqrt();
                m[k] = tau * a * delta[k];
                m[k + 1] = tau * b * delta[k];
            }
        }
    }

    for (i, slot) in lut.iter_mut().enumerate() {
        let x = (i as f64) / 255.0;
        let y = if x <= pts[0][0] {
            pts[0][1]
        } else if x >= pts[n - 1][0] {
            pts[n - 1][1]
        } else {
            let mut seg = 0usize;
            while seg + 1 < n - 1 && x > pts[seg + 1][0] {
                seg += 1;
            }
            let t = ((x - pts[seg][0]) / h[seg]).clamp(0.0, 1.0);
            let t2 = t * t;
            let t3 = t2 * t;
            let h00 = 2.0 * t3 - 3.0 * t2 + 1.0;
            let h10 = t3 - 2.0 * t2 + t;
            let h01 = -2.0 * t3 + 3.0 * t2;
            let h11 = t3 - t2;
            h00 * pts[seg][1]
                + h10 * h[seg] * m[seg]
                + h01 * pts[seg + 1][1]
                + h11 * h[seg] * m[seg + 1]
        };
        *slot = y.clamp(0.0, 1.0) as f32;
    }
    lut
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct CurveEdit {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub rgb: Vec<[f64; 2]>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub red: Vec<[f64; 2]>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub green: Vec<[f64; 2]>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub blue: Vec<[f64; 2]>,
}

impl CurveEdit {
    pub fn is_identity(&self) -> bool {
        is_identity_curve_points(&self.rgb)
            && is_identity_curve_points(&self.red)
            && is_identity_curve_points(&self.green)
            && is_identity_curve_points(&self.blue)
    }

    pub fn canonicalize(&mut self) {
        canonicalize_curve_channel(&mut self.rgb);
        canonicalize_curve_channel(&mut self.red);
        canonicalize_curve_channel(&mut self.green);
        canonicalize_curve_channel(&mut self.blue);
    }

    pub fn validate(&self) -> Result<()> {
        validate_curve_channel("rgb", &self.rgb)?;
        validate_curve_channel("red", &self.red)?;
        validate_curve_channel("green", &self.green)?;
        validate_curve_channel("blue", &self.blue)?;
        Ok(())
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ColorWheel {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub hue: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub sat: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub luma: f64,
}

impl ColorWheel {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.sat) && is_zero_f64(&self.luma)
    }

    pub fn validate(&self, name: &str) -> Result<()> {
        ensure!(
            self.hue.is_finite() && (0.0..=360.0).contains(&self.hue),
            "E_INVALID: color_grading.{name}.hue must be within [0, 360)"
        );
        ensure!(
            self.sat.is_finite() && (0.0..=100.0).contains(&self.sat),
            "E_INVALID: color_grading.{name}.sat must be within 0..=100"
        );
        ensure!(
            self.luma.is_finite() && (-100.0..=100.0).contains(&self.luma),
            "E_INVALID: color_grading.{name}.luma must be within -100..=100"
        );
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.hue.is_finite() {
            self.hue = self.hue.rem_euclid(360.0);
            if self.hue >= 359.9999 || self.hue.abs() < 1e-4 {
                self.hue = 0.0;
            }
        }
        if self.sat.abs() < 1e-4 {
            self.sat = 0.0;
        }
        if self.luma.abs() < 1e-4 {
            self.luma = 0.0;
        }
        if self.sat == 0.0 && self.luma == 0.0 {
            self.hue = 0.0;
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ColorGradingEdit {
    #[serde(default, skip_serializing_if = "ColorWheel::is_identity")]
    pub shadows: ColorWheel,
    #[serde(default, skip_serializing_if = "ColorWheel::is_identity")]
    pub midtones: ColorWheel,
    #[serde(default, skip_serializing_if = "ColorWheel::is_identity")]
    pub highlights: ColorWheel,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub balance: f64,
    #[serde(
        default = "default_blending",
        skip_serializing_if = "is_default_blending"
    )]
    pub blending: f64,
}

impl Default for ColorGradingEdit {
    fn default() -> Self {
        Self {
            shadows: ColorWheel::default(),
            midtones: ColorWheel::default(),
            highlights: ColorWheel::default(),
            balance: 0.0,
            blending: default_blending(),
        }
    }
}

impl ColorGradingEdit {
    pub fn is_identity(&self) -> bool {
        self.shadows.is_identity()
            && self.midtones.is_identity()
            && self.highlights.is_identity()
            && is_zero_f64(&self.balance)
            && is_default_blending(&self.blending)
    }

    pub fn is_render_active(&self) -> bool {
        !self.shadows.is_identity()
            || !self.midtones.is_identity()
            || !self.highlights.is_identity()
    }

    pub fn validate(&self) -> Result<()> {
        self.shadows.validate("shadows")?;
        self.midtones.validate("midtones")?;
        self.highlights.validate("highlights")?;
        ensure!(
            self.balance.is_finite() && (-100.0..=100.0).contains(&self.balance),
            "E_INVALID: color_grading.balance must be within -100..=100"
        );
        ensure!(
            self.blending.is_finite() && (0.0..=100.0).contains(&self.blending),
            "E_INVALID: color_grading.blending must be within 0..=100"
        );
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        self.shadows.canonicalize();
        self.midtones.canonicalize();
        self.highlights.canonicalize();
        if self.balance.abs() < 1e-4 {
            self.balance = 0.0;
        }
        if (self.blending - 50.0).abs() < 1e-4 {
            self.blending = 50.0;
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct HslChannel {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub h: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub s: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub l: f64,
}

impl HslChannel {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.h) && is_zero_f64(&self.s) && is_zero_f64(&self.l)
    }

    pub fn validate(&self, channel: &str) -> Result<()> {
        for (axis, val) in [("h", self.h), ("s", self.s), ("l", self.l)] {
            ensure!(
                val.is_finite() && (-100.0..=100.0).contains(&val),
                "E_INVALID: hsl.{channel}.{axis} must be within -100..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        for v in [&mut self.h, &mut self.s, &mut self.l] {
            if v.abs() < 1e-4 {
                *v = 0.0;
            }
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct HslEdit {
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub red: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub orange: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub yellow: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub green: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub aqua: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub blue: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub purple: HslChannel,
    #[serde(default, skip_serializing_if = "HslChannel::is_identity")]
    pub magenta: HslChannel,
}

impl HslEdit {
    pub fn channels(&self) -> [&HslChannel; 8] {
        [
            &self.red,
            &self.orange,
            &self.yellow,
            &self.green,
            &self.aqua,
            &self.blue,
            &self.purple,
            &self.magenta,
        ]
    }

    pub fn channels_mut(&mut self) -> [&mut HslChannel; 8] {
        [
            &mut self.red,
            &mut self.orange,
            &mut self.yellow,
            &mut self.green,
            &mut self.aqua,
            &mut self.blue,
            &mut self.purple,
            &mut self.magenta,
        ]
    }

    pub fn is_identity(&self) -> bool {
        self.channels().into_iter().all(HslChannel::is_identity)
    }

    pub fn validate(&self) -> Result<()> {
        let names = [
            "red", "orange", "yellow", "green", "aqua", "blue", "purple", "magenta",
        ];
        for (name, ch) in names.into_iter().zip(self.channels()) {
            ch.validate(name)?;
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        for ch in self.channels_mut() {
            ch.canonicalize();
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ColorEdit {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub vibrance: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub saturation: f64,
}

impl ColorEdit {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.vibrance) && is_zero_f64(&self.saturation)
    }

    pub fn validate(&self) -> Result<()> {
        for (name, val) in [("vibrance", self.vibrance), ("saturation", self.saturation)] {
            ensure!(
                val.is_finite() && (-100.0..=100.0).contains(&val),
                "E_INVALID: color.{name} must be within -100..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.vibrance.abs() < 1e-4 {
            self.vibrance = 0.0;
        }
        if self.saturation.abs() < 1e-4 {
            self.saturation = 0.0;
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum LocalTarget {
    Region {
        region: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        subtract_region: Option<String>,
        #[serde(default = "default_region_feather")]
        feather: f64,
    },
    Radial {
        cx: f64,
        cy: f64,
        rx: f64,
        ry: f64,
        #[serde(default, skip_serializing_if = "is_zero_f64")]
        rotation: f64,
        #[serde(default = "default_radial_feather")]
        feather: f64,
    },
    Linear {
        x0: f64,
        y0: f64,
        x1: f64,
        y1: f64,
    },
    LumaRange {
        min: f64,
        max: f64,
        #[serde(default = "default_luma_feather")]
        feather: f64,
    },
    ColorRange {
        hue: f64,
        #[serde(default = "default_color_hue_width")]
        hue_width: f64,
        #[serde(default = "default_color_min_sat")]
        min_sat: f64,
        #[serde(default = "default_color_feather")]
        feather: f64,
    },
}

impl LocalTarget {
    pub fn is_geometric_spatial(&self) -> bool {
        matches!(self, Self::Radial { .. } | Self::Linear { .. })
    }

    pub fn validate(&self) -> Result<()> {
        match self {
            Self::Region {
                region,
                subtract_region,
                feather,
            } => {
                ensure!(
                    VALID_REGIONS.contains(&region.as_str()),
                    "E_INVALID: Unknown semantic region '{region}'"
                );
                if let Some(sub) = subtract_region {
                    ensure!(
                        VALID_REGIONS.contains(&sub.as_str()),
                        "E_INVALID: Unknown subtract_region '{sub}'"
                    );
                }
                ensure!(
                    feather.is_finite() && (0.0..=1.0).contains(feather),
                    "E_INVALID: region.feather must be within 0..=1"
                );
            }
            Self::Radial {
                cx,
                cy,
                rx,
                ry,
                rotation,
                feather,
            } => {
                for (name, v) in [("cx", *cx), ("cy", *cy)] {
                    ensure!(
                        v.is_finite() && (-0.5..=1.5).contains(&v),
                        "E_INVALID: radial.{name} must be within -0.5..=1.5"
                    );
                }
                for (name, v) in [("rx", *rx), ("ry", *ry)] {
                    ensure!(
                        v.is_finite() && (0.01..=2.0).contains(&v),
                        "E_INVALID: radial.{name} must be within 0.01..=2.0"
                    );
                }
                ensure!(
                    rotation.is_finite() && (-180.0..=180.0).contains(rotation),
                    "E_INVALID: radial.rotation must be within -180..=180"
                );
                ensure!(
                    feather.is_finite() && (0.0..=100.0).contains(feather),
                    "E_INVALID: radial.feather must be within 0..=100"
                );
            }
            Self::Linear { x0, y0, x1, y1 } => {
                for (name, v) in [("x0", *x0), ("y0", *y0), ("x1", *x1), ("y1", *y1)] {
                    ensure!(
                        v.is_finite() && (-1.0..=2.0).contains(&v),
                        "E_INVALID: linear.{name} must be within -1..=2"
                    );
                }
            }
            Self::LumaRange { min, max, feather } => {
                ensure!(
                    min.is_finite() && (0.0..=1.0).contains(min),
                    "E_INVALID: luma_range.min must be within 0..=1"
                );
                ensure!(
                    max.is_finite() && (0.0..=1.0).contains(max),
                    "E_INVALID: luma_range.max must be within 0..=1"
                );
                ensure!(
                    min <= max,
                    "E_INVALID: luma_range.min must be <= luma_range.max"
                );
                ensure!(
                    feather.is_finite() && (0.0..=0.5).contains(feather),
                    "E_INVALID: luma_range.feather must be within 0..=0.5"
                );
            }
            Self::ColorRange {
                hue,
                hue_width,
                min_sat,
                feather,
            } => {
                ensure!(
                    hue.is_finite() && (0.0..=360.0).contains(hue),
                    "E_INVALID: color_range.hue must be within [0, 360)"
                );
                ensure!(
                    hue_width.is_finite() && (5.0..=180.0).contains(hue_width),
                    "E_INVALID: color_range.hue_width must be within 5..=180"
                );
                ensure!(
                    min_sat.is_finite() && (0.0..=1.0).contains(min_sat),
                    "E_INVALID: color_range.min_sat must be within 0..=1"
                );
                ensure!(
                    feather.is_finite() && (0.0..=1.0).contains(feather),
                    "E_INVALID: color_range.feather must be within 0..=1"
                );
            }
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        match self {
            Self::Region {
                subtract_region,
                feather,
                ..
            } => {
                if subtract_region.as_deref().is_some_and(str::is_empty) {
                    *subtract_region = None;
                }
                if feather.is_finite() {
                    *feather = (*feather * 1000.0).round() / 1000.0;
                }
            }
            Self::Radial {
                cx,
                cy,
                rx,
                ry,
                rotation,
                feather,
            } => {
                for v in [cx, cy, rx, ry] {
                    if v.is_finite() {
                        *v = (*v * 10_000.0).round() / 10_000.0;
                    }
                }
                if rotation.abs() < 1e-4 {
                    *rotation = 0.0;
                }
                if feather.is_finite() {
                    *feather = (*feather * 100.0).round() / 100.0;
                }
            }
            Self::Linear { x0, y0, x1, y1 } => {
                for v in [x0, y0, x1, y1] {
                    if v.is_finite() {
                        *v = (*v * 10_000.0).round() / 10_000.0;
                    }
                }
            }
            Self::LumaRange { min, max, feather } => {
                for v in [min, max, feather] {
                    if v.is_finite() {
                        *v = (*v * 10_000.0).round() / 10_000.0;
                    }
                }
            }
            Self::ColorRange {
                hue,
                hue_width,
                min_sat,
                feather,
            } => {
                if hue.is_finite() {
                    *hue = (hue.rem_euclid(360.0) * 100.0).round() / 100.0;
                    if *hue >= 360.0 {
                        *hue = 0.0;
                    }
                }
                if hue_width.is_finite() {
                    *hue_width = (*hue_width * 100.0).round() / 100.0;
                }
                for v in [min_sat, feather] {
                    if v.is_finite() {
                        *v = (*v * 10_000.0).round() / 10_000.0;
                    }
                }
            }
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct LocalAdjust {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub exposure: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub contrast: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub highlights: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub shadows: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub temp: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub tint: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub saturation: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub clarity: f64,
}

impl LocalAdjust {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.exposure)
            && is_zero_f64(&self.contrast)
            && is_zero_f64(&self.highlights)
            && is_zero_f64(&self.shadows)
            && is_zero_f64(&self.temp)
            && is_zero_f64(&self.tint)
            && is_zero_f64(&self.saturation)
            && is_zero_f64(&self.clarity)
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.exposure.is_finite() && (-4.0..=4.0).contains(&self.exposure),
            "E_INVALID: local_ops[].adjust.exposure must be within -4..=4"
        );
        for (name, v) in [
            ("contrast", self.contrast),
            ("highlights", self.highlights),
            ("shadows", self.shadows),
            ("temp", self.temp),
            ("tint", self.tint),
            ("saturation", self.saturation),
            ("clarity", self.clarity),
        ] {
            ensure!(
                v.is_finite() && (-100.0..=100.0).contains(&v),
                "E_INVALID: local_ops[].adjust.{name} must be within -100..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        for v in [
            &mut self.exposure,
            &mut self.contrast,
            &mut self.highlights,
            &mut self.shadows,
            &mut self.temp,
            &mut self.tint,
            &mut self.saturation,
            &mut self.clarity,
        ] {
            if v.abs() < 1e-4 {
                *v = 0.0;
            }
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct LocalOp {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub name: String,
    #[serde(default = "default_true", skip_serializing_if = "is_true")]
    pub enabled: bool,
    #[serde(default = "default_100", skip_serializing_if = "is_100")]
    pub opacity: f64,
    #[serde(default, skip_serializing_if = "is_false")]
    pub invert: bool,
    pub target: LocalTarget,
    #[serde(default)]
    pub adjust: LocalAdjust,
}

impl LocalOp {
    pub fn is_render_active(&self) -> bool {
        self.enabled && self.opacity > 1e-4 && !self.adjust.is_identity()
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.opacity.is_finite() && (0.0..=100.0).contains(&self.opacity),
            "E_INVALID: local_ops[].opacity must be within 0..=100"
        );
        self.target.validate()?;
        self.adjust.validate()?;
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        self.name = self.name.trim().chars().take(64).collect();
        self.opacity = self.opacity.clamp(0.0, 100.0);
        self.target.canonicalize();
        self.adjust.canonicalize();
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct LookEdit {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub look_id: Option<String>,
    #[serde(default = "default_100", skip_serializing_if = "is_100")]
    pub strength: f64,
}

impl Default for LookEdit {
    fn default() -> Self {
        Self {
            look_id: None,
            strength: default_100(),
        }
    }
}

impl LookEdit {
    pub fn is_identity(&self) -> bool {
        self.look_id.is_none() && is_100(&self.strength)
    }

    pub fn is_render_active(&self) -> bool {
        self.look_id.is_some() && self.strength > 1e-4
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.strength.is_finite() && (0.0..=100.0).contains(&self.strength),
            "E_INVALID: look.strength must be within 0..=100"
        );
        if let Some(id) = &self.look_id {
            ensure!(
                !id.trim().is_empty() && id.len() <= 128,
                "E_INVALID: look.look_id must be non-empty and <= 128 chars"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if let Some(id) = &self.look_id {
            let trimmed = id.trim();
            if trimmed.is_empty() {
                self.look_id = None;
            } else {
                self.look_id = Some(trimmed.to_owned());
            }
        }
        if self.look_id.is_none() {
            self.strength = 100.0;
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct DetailEdit {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub sharpness: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub sharpness_mask: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub denoise_luma: f64,
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub denoise_chroma: f64,
}

impl DetailEdit {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.sharpness)
            && is_zero_f64(&self.sharpness_mask)
            && is_zero_f64(&self.denoise_luma)
            && is_zero_f64(&self.denoise_chroma)
    }

    pub fn validate(&self) -> Result<()> {
        for (name, v) in [
            ("sharpness", self.sharpness),
            ("sharpness_mask", self.sharpness_mask),
            ("denoise_luma", self.denoise_luma),
            ("denoise_chroma", self.denoise_chroma),
        ] {
            ensure!(
                v.is_finite() && (0.0..=100.0).contains(&v),
                "E_INVALID: detail.{name} must be within 0..=100"
            );
        }
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        for v in [
            &mut self.sharpness,
            &mut self.sharpness_mask,
            &mut self.denoise_luma,
            &mut self.denoise_chroma,
        ] {
            if v.abs() < 1e-4 {
                *v = 0.0;
            }
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct GrainEdit {
    #[serde(default, skip_serializing_if = "is_zero_f64")]
    pub amount: f64,
    #[serde(
        default = "default_grain_size",
        skip_serializing_if = "is_default_grain_size"
    )]
    pub size: f64,
    #[serde(
        default = "default_grain_roughness",
        skip_serializing_if = "is_default_grain_roughness"
    )]
    pub roughness: f64,
}

impl Default for GrainEdit {
    fn default() -> Self {
        Self {
            amount: 0.0,
            size: default_grain_size(),
            roughness: default_grain_roughness(),
        }
    }
}

impl GrainEdit {
    pub fn is_identity(&self) -> bool {
        is_zero_f64(&self.amount)
            && is_default_grain_size(&self.size)
            && is_default_grain_roughness(&self.roughness)
    }

    pub fn is_render_active(&self) -> bool {
        self.amount > 1e-4
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.amount.is_finite() && (0.0..=100.0).contains(&self.amount),
            "E_INVALID: grain.amount must be within 0..=100"
        );
        ensure!(
            self.size.is_finite() && (10.0..=100.0).contains(&self.size),
            "E_INVALID: grain.size must be within 10..=100"
        );
        ensure!(
            self.roughness.is_finite() && (0.0..=100.0).contains(&self.roughness),
            "E_INVALID: grain.roughness must be within 0..=100"
        );
        Ok(())
    }

    pub fn canonicalize(&mut self) {
        if self.amount.abs() < 1e-4 {
            self.amount = 0.0;
        }
        if (self.size - 25.0).abs() < 1e-4 {
            self.size = 25.0;
        }
        if (self.roughness - 50.0).abs() < 1e-4 {
            self.roughness = 50.0;
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct EditRecipe {
    #[serde(default = "recipe_v2")]
    pub version: u32,
    #[serde(default, skip_serializing_if = "GeometryEdit::is_identity")]
    pub geometry: GeometryEdit,
    #[serde(default, skip_serializing_if = "WhiteBalanceEdit::is_identity")]
    pub wb: WhiteBalanceEdit,
    #[serde(default, skip_serializing_if = "ToneEdit::is_identity")]
    pub tone: ToneEdit,
    #[serde(default, skip_serializing_if = "PresenceEdit::is_identity")]
    pub presence: PresenceEdit,
    #[serde(default, skip_serializing_if = "CurveEdit::is_identity")]
    pub curve: CurveEdit,
    #[serde(default, skip_serializing_if = "ColorGradingEdit::is_identity")]
    pub color_grading: ColorGradingEdit,
    #[serde(default, skip_serializing_if = "HslEdit::is_identity")]
    pub hsl: HslEdit,
    #[serde(default, skip_serializing_if = "ColorEdit::is_identity")]
    pub color: ColorEdit,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub local_ops: Vec<LocalOp>,
    #[serde(default, skip_serializing_if = "LookEdit::is_identity")]
    pub look: LookEdit,
    #[serde(default, skip_serializing_if = "DetailEdit::is_identity")]
    pub detail: DetailEdit,
    #[serde(default, skip_serializing_if = "GrainEdit::is_identity")]
    pub grain: GrainEdit,
}

impl Default for EditRecipe {
    fn default() -> Self {
        Self {
            version: EDIT_RECIPE_VERSION,
            geometry: GeometryEdit::default(),
            wb: WhiteBalanceEdit::default(),
            tone: ToneEdit::default(),
            presence: PresenceEdit::default(),
            curve: CurveEdit::default(),
            color_grading: ColorGradingEdit::default(),
            hsl: HslEdit::default(),
            color: ColorEdit::default(),
            local_ops: Vec::new(),
            look: LookEdit::default(),
            detail: DetailEdit::default(),
            grain: GrainEdit::default(),
        }
    }
}

impl EditRecipe {
    pub fn is_identity(&self) -> bool {
        self.geometry.is_identity()
            && self.wb.is_identity()
            && self.tone.is_identity()
            && self.presence.is_identity()
            && self.curve.is_identity()
            && self.color_grading.is_identity()
            && self.hsl.is_identity()
            && self.color.is_identity()
            && self.local_ops.is_empty()
            && self.look.is_identity()
            && self.detail.is_identity()
            && self.grain.is_identity()
    }

    pub fn has_active_local_ops(&self) -> bool {
        self.local_ops.iter().any(LocalOp::is_render_active)
    }

    pub fn canonicalize(&mut self) {
        self.version = EDIT_RECIPE_VERSION;
        self.geometry.canonicalize();
        self.wb.canonicalize();
        self.tone.canonicalize();
        self.presence.canonicalize();
        self.curve.canonicalize();
        self.color_grading.canonicalize();
        self.hsl.canonicalize();
        self.color.canonicalize();

        let mut used_ids = HashSet::with_capacity(self.local_ops.len());
        for op in &mut self.local_ops {
            op.id = op.id.trim().to_owned();
            if !op.id.is_empty() {
                used_ids.insert(op.id.clone());
            }
        }
        let mut next_idx = 1usize;
        for op in &mut self.local_ops {
            if op.id.is_empty() {
                while used_ids.contains(&format!("loc_{next_idx}")) {
                    next_idx += 1;
                }
                op.id = format!("loc_{next_idx}");
                used_ids.insert(op.id.clone());
                next_idx += 1;
            }
            op.canonicalize();
        }
        self.look.canonicalize();
        self.detail.canonicalize();
        self.grain.canonicalize();
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.version == EDIT_RECIPE_VERSION,
            "E_INVALID: Unsupported EditRecipe version {}, expected {}",
            self.version,
            EDIT_RECIPE_VERSION
        );
        self.geometry.validate()?;
        self.wb.validate()?;
        self.tone.validate()?;
        self.presence.validate()?;
        self.curve.validate()?;
        self.color_grading.validate()?;
        self.hsl.validate()?;
        self.color.validate()?;
        ensure!(
            self.local_ops.len() <= MAX_LOCAL_OPS,
            "E_INVALID: At most {MAX_LOCAL_OPS} local_ops layers are supported"
        );
        for op in &self.local_ops {
            op.validate()?;
        }
        self.look.validate()?;
        self.detail.validate()?;
        self.grain.validate()?;
        Ok(())
    }

    /// Apply a `"patch"` (RFC 7396 merge patch) or `"delta"` (additive numeric shift) onto this recipe.
    /// Out-of-range numeric inputs are clamped to legal bounds and returned in `clamped_fields`.
    pub fn apply_patch_or_delta(&mut self, mode: &str, ops: &Value) -> Result<Vec<String>> {
        ensure!(
            ops.is_object(),
            "E_INVALID: recipe_ops must be a JSON object"
        );
        let mut clamped = Vec::new();
        match mode {
            "patch" => {
                // If patch explicitly sets wb.mode = "as_shot" without temp/tint, reset WB cleanly.
                let explicit_as_shot = ops.get("wb").and_then(Value::as_object).is_some_and(|wb| {
                    wb.get("mode").and_then(Value::as_str) == Some("as_shot")
                        && !wb.contains_key("temp")
                        && !wb.contains_key("tint")
                });
                let mut current = serde_json::to_value(&*self)?;
                json_merge_patch(&mut current, ops);
                if explicit_as_shot {
                    if let Some(wb) = current.get_mut("wb").and_then(Value::as_object_mut) {
                        wb.insert("temp".into(), Value::from(5500.0));
                        wb.insert("tint".into(), Value::from(0.0));
                    }
                }
                let mut updated: EditRecipe =
                    serde_json::from_value(current).context("E_INVALID: Invalid recipe patch")?;
                updated.clamp_all(&mut clamped);
                updated.canonicalize();
                updated.validate()?;
                *self = updated;
            }
            "delta" => {
                let obj = ops.as_object().expect("checked object");
                self.apply_delta_object(obj, &mut clamped)?;
                self.clamp_all(&mut clamped);
                self.canonicalize();
                self.validate()?;
            }
            other => bail!("E_INVALID: Unsupported apply mode '{other}', expected patch or delta"),
        }
        Ok(clamped)
    }

    fn apply_delta_object(
        &mut self,
        obj: &Map<String, Value>,
        clamped: &mut Vec<String>,
    ) -> Result<()> {
        let add_f64 = |target: &mut f64, val: &Value, name: &str| -> Result<()> {
            let d = val
                .as_f64()
                .with_context(|| format!("E_INVALID: delta {name} must be a number"))?;
            ensure!(d.is_finite(), "E_INVALID: delta {name} must be finite");
            *target += d;
            Ok(())
        };

        if let Some(wb) = obj.get("wb").and_then(Value::as_object) {
            if let Some(v) = wb.get("temp") {
                add_f64(&mut self.wb.temp, v, "wb.temp")?;
                self.wb.mode = "custom".to_owned();
            }
            if let Some(v) = wb.get("tint") {
                add_f64(&mut self.wb.tint, v, "wb.tint")?;
                self.wb.mode = "custom".to_owned();
            }
            if let Some(m) = wb.get("mode").and_then(Value::as_str) {
                self.wb.mode = m.to_owned();
            }
        }
        if let Some(tone) = obj.get("tone").and_then(Value::as_object) {
            if let Some(v) = tone.get("exposure") {
                add_f64(&mut self.tone.exposure, v, "tone.exposure")?;
            }
            if let Some(v) = tone.get("contrast") {
                add_f64(&mut self.tone.contrast, v, "tone.contrast")?;
            }
            if let Some(v) = tone.get("highlights") {
                add_f64(&mut self.tone.highlights, v, "tone.highlights")?;
            }
            if let Some(v) = tone.get("shadows") {
                add_f64(&mut self.tone.shadows, v, "tone.shadows")?;
            }
            if let Some(v) = tone.get("whites") {
                add_f64(&mut self.tone.whites, v, "tone.whites")?;
            }
            if let Some(v) = tone.get("blacks") {
                add_f64(&mut self.tone.blacks, v, "tone.blacks")?;
            }
        }
        if let Some(p) = obj.get("presence").and_then(Value::as_object) {
            if let Some(v) = p.get("dehaze") {
                add_f64(&mut self.presence.dehaze, v, "presence.dehaze")?;
            }
            if let Some(v) = p.get("clarity") {
                add_f64(&mut self.presence.clarity, v, "presence.clarity")?;
            }
        }
        if let Some(cg) = obj.get("color_grading").and_then(Value::as_object) {
            for (k, wheel) in [
                ("shadows", &mut self.color_grading.shadows),
                ("midtones", &mut self.color_grading.midtones),
                ("highlights", &mut self.color_grading.highlights),
            ] {
                if let Some(w) = cg.get(k).and_then(Value::as_object) {
                    if let Some(v) = w.get("hue") {
                        add_f64(&mut wheel.hue, v, &format!("color_grading.{k}.hue"))?;
                        wheel.hue = wheel.hue.rem_euclid(360.0);
                    }
                    if let Some(v) = w.get("sat") {
                        add_f64(&mut wheel.sat, v, &format!("color_grading.{k}.sat"))?;
                    }
                    if let Some(v) = w.get("luma") {
                        add_f64(&mut wheel.luma, v, &format!("color_grading.{k}.luma"))?;
                    }
                }
            }
            if let Some(v) = cg.get("balance") {
                add_f64(&mut self.color_grading.balance, v, "color_grading.balance")?;
            }
            if let Some(v) = cg.get("blending") {
                add_f64(
                    &mut self.color_grading.blending,
                    v,
                    "color_grading.blending",
                )?;
            }
        }
        if let Some(hsl) = obj.get("hsl").and_then(Value::as_object) {
            let names = [
                "red", "orange", "yellow", "green", "aqua", "blue", "purple", "magenta",
            ];
            for (name, ch) in names.into_iter().zip(self.hsl.channels_mut()) {
                if let Some(c) = hsl.get(name).and_then(Value::as_object) {
                    if let Some(v) = c.get("h") {
                        add_f64(&mut ch.h, v, &format!("hsl.{name}.h"))?;
                    }
                    if let Some(v) = c.get("s") {
                        add_f64(&mut ch.s, v, &format!("hsl.{name}.s"))?;
                    }
                    if let Some(v) = c.get("l") {
                        add_f64(&mut ch.l, v, &format!("hsl.{name}.l"))?;
                    }
                }
            }
        }
        if let Some(c) = obj.get("color").and_then(Value::as_object) {
            if let Some(v) = c.get("vibrance") {
                add_f64(&mut self.color.vibrance, v, "color.vibrance")?;
            }
            if let Some(v) = c.get("saturation") {
                add_f64(&mut self.color.saturation, v, "color.saturation")?;
            }
        }
        if let Some(look) = obj.get("look").and_then(Value::as_object) {
            if let Some(id_val) = look.get("look_id") {
                if id_val.is_null() {
                    self.look.look_id = None;
                } else if let Some(s) = id_val.as_str() {
                    self.look.look_id = Some(s.to_owned());
                }
            }
            if let Some(v) = look.get("strength") {
                add_f64(&mut self.look.strength, v, "look.strength")?;
            }
        }
        if let Some(d) = obj.get("detail").and_then(Value::as_object) {
            if let Some(v) = d.get("sharpness") {
                add_f64(&mut self.detail.sharpness, v, "detail.sharpness")?;
            }
            if let Some(v) = d.get("sharpness_mask") {
                add_f64(&mut self.detail.sharpness_mask, v, "detail.sharpness_mask")?;
            }
            if let Some(v) = d.get("denoise_luma") {
                add_f64(&mut self.detail.denoise_luma, v, "detail.denoise_luma")?;
            }
            if let Some(v) = d.get("denoise_chroma") {
                add_f64(&mut self.detail.denoise_chroma, v, "detail.denoise_chroma")?;
            }
        }
        if let Some(g) = obj.get("grain").and_then(Value::as_object) {
            if let Some(v) = g.get("amount") {
                add_f64(&mut self.grain.amount, v, "grain.amount")?;
            }
            if let Some(v) = g.get("size") {
                add_f64(&mut self.grain.size, v, "grain.size")?;
            }
            if let Some(v) = g.get("roughness") {
                add_f64(&mut self.grain.roughness, v, "grain.roughness")?;
            }
        }
        if let Some(geom) = obj.get("geometry").and_then(Value::as_object) {
            if let Some(v) = geom.get("angle") {
                add_f64(&mut self.geometry.angle, v, "geometry.angle")?;
            }
        }
        if let Some(local_arr) = obj.get("local_ops").and_then(Value::as_array) {
            let parsed: Vec<LocalOp> = serde_json::from_value(Value::Array(local_arr.clone()))
                .context("E_INVALID: Invalid local_ops in delta")?;
            for mut incoming in parsed {
                if let Some(existing) = self
                    .local_ops
                    .iter_mut()
                    .find(|x| !incoming.id.is_empty() && x.id == incoming.id)
                {
                    existing.adjust.exposure += incoming.adjust.exposure;
                    existing.adjust.contrast += incoming.adjust.contrast;
                    existing.adjust.highlights += incoming.adjust.highlights;
                    existing.adjust.shadows += incoming.adjust.shadows;
                    existing.adjust.temp += incoming.adjust.temp;
                    existing.adjust.tint += incoming.adjust.tint;
                    existing.adjust.saturation += incoming.adjust.saturation;
                    existing.adjust.clarity += incoming.adjust.clarity;
                } else if self.local_ops.len() < MAX_LOCAL_OPS {
                    incoming.canonicalize();
                    self.local_ops.push(incoming);
                } else {
                    clamped.push("local_ops".to_owned());
                }
            }
        }
        Ok(())
    }

    fn clamp_all(&mut self, clamped: &mut Vec<String>) {
        let mut clamp_field = |val: &mut f64, lo: f64, hi: f64, name: &str| {
            if val.is_finite() && (*val < lo || *val > hi) {
                *val = val.clamp(lo, hi);
                clamped.push(name.to_owned());
            }
        };
        clamp_field(&mut self.geometry.angle, -45.0, 45.0, "geometry.angle");
        clamp_field(&mut self.wb.temp, 2000.0, 20_000.0, "wb.temp");
        clamp_field(&mut self.wb.tint, -150.0, 150.0, "wb.tint");
        clamp_field(&mut self.tone.exposure, -5.0, 5.0, "tone.exposure");
        clamp_field(&mut self.tone.contrast, -100.0, 100.0, "tone.contrast");
        clamp_field(&mut self.tone.highlights, -100.0, 100.0, "tone.highlights");
        clamp_field(&mut self.tone.shadows, -100.0, 100.0, "tone.shadows");
        clamp_field(&mut self.tone.whites, -100.0, 100.0, "tone.whites");
        clamp_field(&mut self.tone.blacks, -100.0, 100.0, "tone.blacks");
        clamp_field(&mut self.presence.dehaze, -100.0, 100.0, "presence.dehaze");
        clamp_field(
            &mut self.presence.clarity,
            -100.0,
            100.0,
            "presence.clarity",
        );
        for (name, w) in [
            ("shadows", &mut self.color_grading.shadows),
            ("midtones", &mut self.color_grading.midtones),
            ("highlights", &mut self.color_grading.highlights),
        ] {
            clamp_field(&mut w.sat, 0.0, 100.0, &format!("color_grading.{name}.sat"));
            clamp_field(
                &mut w.luma,
                -100.0,
                100.0,
                &format!("color_grading.{name}.luma"),
            );
        }
        clamp_field(
            &mut self.color_grading.balance,
            -100.0,
            100.0,
            "color_grading.balance",
        );
        clamp_field(
            &mut self.color_grading.blending,
            0.0,
            100.0,
            "color_grading.blending",
        );
        let hsl_names = [
            "red", "orange", "yellow", "green", "aqua", "blue", "purple", "magenta",
        ];
        for (name, ch) in hsl_names.into_iter().zip(self.hsl.channels_mut()) {
            clamp_field(&mut ch.h, -100.0, 100.0, &format!("hsl.{name}.h"));
            clamp_field(&mut ch.s, -100.0, 100.0, &format!("hsl.{name}.s"));
            clamp_field(&mut ch.l, -100.0, 100.0, &format!("hsl.{name}.l"));
        }
        clamp_field(&mut self.color.vibrance, -100.0, 100.0, "color.vibrance");
        clamp_field(
            &mut self.color.saturation,
            -100.0,
            100.0,
            "color.saturation",
        );
        clamp_field(&mut self.look.strength, 0.0, 100.0, "look.strength");
        clamp_field(&mut self.detail.sharpness, 0.0, 100.0, "detail.sharpness");
        clamp_field(
            &mut self.detail.sharpness_mask,
            0.0,
            100.0,
            "detail.sharpness_mask",
        );
        clamp_field(
            &mut self.detail.denoise_luma,
            0.0,
            100.0,
            "detail.denoise_luma",
        );
        clamp_field(
            &mut self.detail.denoise_chroma,
            0.0,
            100.0,
            "detail.denoise_chroma",
        );
        clamp_field(&mut self.grain.amount, 0.0, 100.0, "grain.amount");
        clamp_field(&mut self.grain.size, 10.0, 100.0, "grain.size");
        clamp_field(&mut self.grain.roughness, 0.0, 100.0, "grain.roughness");

        for (i, op) in self.local_ops.iter_mut().enumerate() {
            clamp_field(
                &mut op.opacity,
                0.0,
                100.0,
                &format!("local_ops[{i}].opacity"),
            );
            clamp_field(
                &mut op.adjust.exposure,
                -4.0,
                4.0,
                &format!("local_ops[{i}].adjust.exposure"),
            );
            clamp_field(
                &mut op.adjust.contrast,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.contrast"),
            );
            clamp_field(
                &mut op.adjust.highlights,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.highlights"),
            );
            clamp_field(
                &mut op.adjust.shadows,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.shadows"),
            );
            clamp_field(
                &mut op.adjust.temp,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.temp"),
            );
            clamp_field(
                &mut op.adjust.tint,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.tint"),
            );
            clamp_field(
                &mut op.adjust.saturation,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.saturation"),
            );
            clamp_field(
                &mut op.adjust.clarity,
                -100.0,
                100.0,
                &format!("local_ops[{i}].adjust.clarity"),
            );
        }
    }

    /// Generate concise UI/Agent diff chips comparing `before` -> `self`.
    pub fn diff_chips(&self, before: &EditRecipe) -> Vec<String> {
        let mut chips = Vec::new();
        if (self.tone.exposure - before.tone.exposure).abs() >= 0.02 {
            chips.push(format!("曝光 {:+.2}", self.tone.exposure));
        }
        if (self.tone.contrast - before.tone.contrast).abs() >= 1.0 {
            chips.push(format!("对比 {:+.0}", self.tone.contrast));
        }
        if (self.tone.highlights - before.tone.highlights).abs() >= 1.0 {
            chips.push(format!("高光 {:+.0}", self.tone.highlights));
        }
        if (self.tone.shadows - before.tone.shadows).abs() >= 1.0 {
            chips.push(format!("阴影 {:+.0}", self.tone.shadows));
        }
        if (self.tone.whites - before.tone.whites).abs() >= 1.0 {
            chips.push(format!("白色 {:+.0}", self.tone.whites));
        }
        if (self.tone.blacks - before.tone.blacks).abs() >= 1.0 {
            chips.push(format!("黑色 {:+.0}", self.tone.blacks));
        }
        if (self.wb.temp - before.wb.temp).abs() >= 25.0 {
            chips.push(format!("色温 {:.0}K", self.wb.temp));
        }
        if (self.wb.tint - before.wb.tint).abs() >= 1.0 {
            chips.push(format!("色调 {:+.0}", self.wb.tint));
        }
        if (self.presence.clarity - before.presence.clarity).abs() >= 1.0 {
            chips.push(format!("清晰度 {:+.0}", self.presence.clarity));
        }
        if (self.presence.dehaze - before.presence.dehaze).abs() >= 1.0 {
            chips.push(format!("去雾 {:+.0}", self.presence.dehaze));
        }
        if (self.color.vibrance - before.color.vibrance).abs() >= 1.0 {
            chips.push(format!("自然饱和 {:+.0}", self.color.vibrance));
        }
        if (self.color.saturation - before.color.saturation).abs() >= 1.0 {
            chips.push(format!("饱和度 {:+.0}", self.color.saturation));
        }
        if self.curve != before.curve {
            chips.push("色调曲线".to_owned());
        }
        if self.color_grading != before.color_grading {
            chips.push("三向色轮".to_owned());
        }
        if self.hsl != before.hsl {
            chips.push("HSL分色".to_owned());
        }
        if self.look != before.look {
            if let Some(id) = &self.look.look_id {
                chips.push(format!("风格 {} {:.0}%", id, self.look.strength));
            } else {
                chips.push("清除风格".to_owned());
            }
        }
        if self.local_ops != before.local_ops {
            chips.push(format!("局部层({})", self.local_ops.len()));
        }
        if (self.grain.amount - before.grain.amount).abs() >= 1.0 {
            chips.push(format!("颗粒 {:.0}", self.grain.amount));
        }
        if (self.detail.sharpness - before.detail.sharpness).abs() >= 1.0 {
            chips.push(format!("锐化 {:.0}", self.detail.sharpness));
        }
        if (self.detail.denoise_luma - before.detail.denoise_luma).abs() >= 1.0
            || (self.detail.denoise_chroma - before.detail.denoise_chroma).abs() >= 1.0
        {
            chips.push("降噪".to_owned());
        }
        if self.geometry != before.geometry {
            chips.push("构图裁剪".to_owned());
        }
        chips
    }

    pub fn stable_hash(&self) -> String {
        let mut clone = self.clone();
        clone.canonicalize();
        let bytes = serde_json::to_vec(&clone).unwrap_or_default();
        let digest = Sha256::digest(bytes);
        hex::encode(&digest[..8])
    }
}

fn json_merge_patch(target: &mut Value, patch: &Value) {
    match patch {
        Value::Object(patch_map) => {
            if !target.is_object() {
                *target = Value::Object(Map::new());
            }
            let target_map = target.as_object_mut().expect("object guaranteed");
            for (key, value) in patch_map {
                if value.is_null() {
                    target_map.remove(key);
                } else {
                    json_merge_patch(target_map.entry(key.clone()).or_insert(Value::Null), value);
                }
            }
        }
        other => {
            *target = other.clone();
        }
    }
}

/// Computes the largest axis-aligned normalized crop rectangle whose 4 rotated corners remain
/// inside `[0, 1] x [0, 1]` under `angle_deg` (`-45..=45`) and aspect ratio `width / height`.
pub fn constrain_rotated_crop(crop: Crop, angle_deg: f64, image_aspect: f64) -> Crop {
    let aspect = image_aspect.clamp(0.05, 20.0);
    let rad_signed = (-angle_deg).to_radians();
    let rad = rad_signed.abs();
    if rad < 1e-6 {
        return crop;
    }
    let cos_s = rad_signed.cos();
    let sin_s = rad_signed.sin();
    let cos_a = rad.cos();
    let sin_a = rad.sin();

    let max_cx = aspect * 0.5;
    let max_cy = 0.5;
    let cx_crop = (crop.x + crop.width * 0.5 - 0.5) * aspect;
    let cy_crop = crop.y + crop.height * 0.5 - 0.5;
    let half_w = (crop.width * 0.5) * aspect;
    let half_h = crop.height * 0.5;

    let dx = half_w * cos_a + half_h * sin_a;
    let dy = half_w * sin_a + half_h * cos_a;

    let scale = if max_cx >= dx && max_cy >= dy {
        1.0
    } else {
        (max_cx / dx.max(1e-9)).min(max_cy / dy.max(1e-9)).min(1.0)
    };

    let hw = half_w * scale;
    let hh = half_h * scale;
    let lim_src_x = (max_cx - dx * scale).max(0.0);
    let lim_src_y = (max_cy - dy * scale).max(0.0);
    let lim_crop_x = (max_cx - hw).max(0.0);
    let lim_crop_y = (max_cy - hh).max(0.0);

    let mut cx = cx_crop;
    let mut cy = cy_crop;
    for _ in 0..8 {
        let rcx = (cx * cos_s - cy * sin_s).clamp(-lim_src_x, lim_src_x);
        let rcy = (cx * sin_s + cy * cos_s).clamp(-lim_src_y, lim_src_y);
        cx = (rcx * cos_s + rcy * sin_s).clamp(-lim_crop_x, lim_crop_x);
        cy = (-rcx * sin_s + rcy * cos_s).clamp(-lim_crop_y, lim_crop_y);
    }
    let rcx_f = cx * cos_s - cy * sin_s;
    let rcy_f = cx * sin_s + cy * cos_s;
    let mut t = 1.0_f64;
    if rcx_f.abs() > lim_src_x {
        t = t.min(lim_src_x / rcx_f.abs());
    }
    if rcy_f.abs() > lim_src_y {
        t = t.min(lim_src_y / rcy_f.abs());
    }
    if cx.abs() > lim_crop_x {
        t = t.min(lim_crop_x / cx.abs());
    }
    if cy.abs() > lim_crop_y {
        t = t.min(lim_crop_y / cy.abs());
    }
    cx *= t;
    cy *= t;

    let out_w = ((hw * 2.0) / aspect).clamp(0.01, 1.0);
    let out_h = (hh * 2.0).clamp(0.01, 1.0);
    let out_x = ((cx / aspect) + 0.5 - out_w * 0.5).clamp(0.0, 1.0 - out_w);
    let out_y = (cy + 0.5 - out_h * 0.5).clamp(0.0, 1.0 - out_h);
    Crop {
        x: out_x,
        y: out_y,
        width: out_w,
        height: out_h,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn recipe_v2_defaults_and_sparse_serialization() {
        let r = EditRecipe::default();
        assert_eq!(r.version, 2);
        assert!(r.is_identity());
        r.validate().unwrap();
        let serialized = serde_json::to_string(&r).unwrap();
        assert_eq!(serialized, r#"{"version":2}"#);
    }

    #[test]
    fn apply_patch_and_delta_with_clamping_and_diff_chips() {
        let base = EditRecipe::default();
        let mut r = base.clone();
        let clamped = r
            .apply_patch_or_delta(
                "patch",
                &json!({
                    "wb": { "temp": 6200.0 },
                    "tone": { "exposure": 7.5, "highlights": -30.0 },
                    "look": { "look_id": "fuji_classic_neg", "strength": 80.0 }
                }),
            )
            .unwrap();
        assert!(clamped.contains(&"tone.exposure".to_owned()));
        assert_eq!(r.tone.exposure, 5.0);
        assert_eq!(r.wb.mode, "custom");
        assert_eq!(r.wb.temp, 6200.0);

        let clamped2 = r
            .apply_patch_or_delta(
                "delta",
                &json!({
                    "tone": { "exposure": -4.5 },
                    "presence": { "clarity": 15.0 }
                }),
            )
            .unwrap();
        assert!(clamped2.is_empty());
        assert!((r.tone.exposure - 0.5).abs() < 1e-6);
        assert_eq!(r.presence.clarity, 15.0);

        let chips = r.diff_chips(&base);
        assert!(chips.iter().any(|c| c.contains("曝光")));
        assert!(chips.iter().any(|c| c.contains("色温")));
        assert!(chips.iter().any(|c| c.contains("fuji_classic_neg")));
    }

    #[test]
    fn reject_non_finite_and_invalid_ranges() {
        let mut bad = EditRecipe::default();
        bad.tone.exposure = f64::NAN;
        assert!(bad.validate().is_err());

        let mut bad_curve = EditRecipe::default();
        bad_curve.curve.rgb = vec![[0.5, 0.5], [0.3, 0.7]];
        assert!(bad_curve.validate().is_err());
    }

    #[test]
    fn curve_canonicalize_deduplicates_duplicate_x_keeping_latest_y() {
        let mut r = EditRecipe::default();
        r.curve.rgb = vec![[0.0, 0.0], [0.5, 0.4], [0.5, 0.62], [1.0, 1.0]];
        r.canonicalize();
        r.validate().unwrap();
        assert_eq!(r.curve.rgb.len(), 3);
        assert!((r.curve.rgb[1][1] - 0.62).abs() < 1e-4);
    }
}
