//! Lightroom / Adobe Camera Raw compatible `.xmp` sidecar exporter for `EditRecipe v2`.
//! Accurately maps standard `crs:*` attributes and honestly reports `mapped_sections`
//! vs `unmapped_notes` (e.g., 3D LUT looks, semantic local masks, 90°/flip transforms).

use std::path::Path;

use anyhow::{Context, Result};
use quick_xml::{
    events::{BytesEnd, BytesStart, BytesText, Event},
    Writer,
};
use serde::{Deserialize, Serialize};

use crate::{io_safe::write_bytes_atomic, recipe::EditRecipe};

const NS_X: &str = "adobe:ns:meta/";
const NS_RDF: &str = "http://www.w3.org/1999/02/22-rdf-syntax-ns#";
const NS_CRS: &str = "http://ns.adobe.com/camera-raw-settings/1.0/";
const NS_KROMA: &str = "https://kroma.app/ns/2.0/";

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct XmpExportResult {
    pub mapped_sections: Vec<String>,
    pub unmapped_notes: Vec<String>,
}

/// Generate a Lightroom/ACR-compatible `.xmp` XML packet from `EditRecipe v2`.
pub fn build_xmp_packet(recipe: &EditRecipe) -> Result<(String, XmpExportResult)> {
    let mut rec = recipe.clone();
    rec.canonicalize();
    rec.validate()?;

    let mut mapped_sections = Vec::new();
    let mut unmapped_notes = Vec::new();

    let mut writer = Writer::new_with_indent(Vec::with_capacity(4096), b' ', 2);

    let mut xmpmeta = BytesStart::new("x:xmpmeta");
    xmpmeta.push_attribute(("xmlns:x", NS_X));
    xmpmeta.push_attribute(("x:xmptk", "Kroma Engine 0.1.0"));
    writer.write_event(Event::Start(xmpmeta))?;

    let mut rdf = BytesStart::new("rdf:RDF");
    rdf.push_attribute(("xmlns:rdf", NS_RDF));
    writer.write_event(Event::Start(rdf))?;

    let mut desc = BytesStart::new("rdf:Description");
    desc.push_attribute(("rdf:about", ""));
    desc.push_attribute(("xmlns:crs", NS_CRS));
    desc.push_attribute(("xmlns:kroma", NS_KROMA));
    desc.push_attribute(("crs:Version", "16.0"));
    desc.push_attribute(("crs:ProcessVersion", "15.4"));
    desc.push_attribute(("crs:HasSettings", "True"));

    // 1. White Balance
    if !rec.wb.is_identity() {
        let lr_mode = match rec.wb.mode.as_str() {
            "as_shot" => "As Shot",
            "auto" => "Auto",
            "daylight" => "Daylight",
            "cloudy" => "Cloudy",
            "shade" => "Shade",
            "tungsten" => "Tungsten",
            "fluorescent" => "Fluorescent",
            "flash" => "Flash",
            _ => "Custom",
        };
        desc.push_attribute(("crs:WhiteBalance", lr_mode));
        let temp_s = format!("{:.0}", rec.wb.temp);
        let tint_s = format!("{:+.0}", rec.wb.tint);
        desc.push_attribute(("crs:Temperature", temp_s.as_str()));
        desc.push_attribute(("crs:Tint", tint_s.as_str()));
        mapped_sections.push("wb".to_owned());
    }

    // 2. Tone
    if !rec.tone.is_identity() {
        let exp_s = format!("{:+.2}", rec.tone.exposure);
        let con_s = format!("{:+.0}", rec.tone.contrast);
        let hl_s = format!("{:+.0}", rec.tone.highlights);
        let sh_s = format!("{:+.0}", rec.tone.shadows);
        let wh_s = format!("{:+.0}", rec.tone.whites);
        let bl_s = format!("{:+.0}", rec.tone.blacks);
        desc.push_attribute(("crs:Exposure2012", exp_s.as_str()));
        desc.push_attribute(("crs:Contrast2012", con_s.as_str()));
        desc.push_attribute(("crs:Highlights2012", hl_s.as_str()));
        desc.push_attribute(("crs:Shadows2012", sh_s.as_str()));
        desc.push_attribute(("crs:Whites2012", wh_s.as_str()));
        desc.push_attribute(("crs:Blacks2012", bl_s.as_str()));
        mapped_sections.push("tone".to_owned());
    }

    // 3. Presence
    if !rec.presence.is_identity() {
        let cl_s = format!("{:+.0}", rec.presence.clarity);
        let dh_s = format!("{:+.0}", rec.presence.dehaze);
        desc.push_attribute(("crs:Clarity2012", cl_s.as_str()));
        desc.push_attribute(("crs:Dehaze", dh_s.as_str()));
        mapped_sections.push("presence".to_owned());
    }

    // 4. Color (Vibrance & Saturation)
    if !rec.color.is_identity() {
        let vib_s = format!("{:+.0}", rec.color.vibrance);
        let sat_s = format!("{:+.0}", rec.color.saturation);
        desc.push_attribute(("crs:Vibrance", vib_s.as_str()));
        desc.push_attribute(("crs:Saturation", sat_s.as_str()));
        mapped_sections.push("color".to_owned());
    }

    // 5. 3-Way Color Grading
    if !rec.color_grading.is_identity() {
        let pairs = [
            (
                "crs:SplitToningShadowHue",
                format!("{:.0}", rec.color_grading.shadows.hue),
            ),
            (
                "crs:SplitToningShadowSaturation",
                format!("{:.0}", rec.color_grading.shadows.sat),
            ),
            (
                "crs:ColorGradeShadowLum",
                format!("{:+.0}", rec.color_grading.shadows.luma),
            ),
            (
                "crs:ColorGradeMidtoneHue",
                format!("{:.0}", rec.color_grading.midtones.hue),
            ),
            (
                "crs:ColorGradeMidtoneSat",
                format!("{:.0}", rec.color_grading.midtones.sat),
            ),
            (
                "crs:ColorGradeMidtoneLum",
                format!("{:+.0}", rec.color_grading.midtones.luma),
            ),
            (
                "crs:SplitToningHighlightHue",
                format!("{:.0}", rec.color_grading.highlights.hue),
            ),
            (
                "crs:SplitToningHighlightSaturation",
                format!("{:.0}", rec.color_grading.highlights.sat),
            ),
            (
                "crs:ColorGradeHighlightLum",
                format!("{:+.0}", rec.color_grading.highlights.luma),
            ),
            (
                "crs:SplitToningBalance",
                format!("{:+.0}", rec.color_grading.balance),
            ),
            (
                "crs:ColorGradeBlending",
                format!("{:.0}", rec.color_grading.blending),
            ),
        ];
        for (k, v) in &pairs {
            desc.push_attribute((*k, v.as_str()));
        }
        mapped_sections.push("color_grading".to_owned());
    }

    // 6. 8-Band HSL
    if !rec.hsl.is_identity() {
        let bands = [
            ("Red", &rec.hsl.red),
            ("Orange", &rec.hsl.orange),
            ("Yellow", &rec.hsl.yellow),
            ("Green", &rec.hsl.green),
            ("Aqua", &rec.hsl.aqua),
            ("Blue", &rec.hsl.blue),
            ("Purple", &rec.hsl.purple),
            ("Magenta", &rec.hsl.magenta),
        ];
        for (name, ch) in bands {
            if ch.h.abs() >= 1e-4 {
                let k = format!("crs:HueAdjustment{name}");
                let v = format!("{:+.0}", ch.h);
                desc.push_attribute((k.as_str(), v.as_str()));
            }
            if ch.s.abs() >= 1e-4 {
                let k = format!("crs:SaturationAdjustment{name}");
                let v = format!("{:+.0}", ch.s);
                desc.push_attribute((k.as_str(), v.as_str()));
            }
            if ch.l.abs() >= 1e-4 {
                let k = format!("crs:LuminanceAdjustment{name}");
                let v = format!("{:+.0}", ch.l);
                desc.push_attribute((k.as_str(), v.as_str()));
            }
        }
        mapped_sections.push("hsl".to_owned());
    }

    // 7. Detail
    if !rec.detail.is_identity() {
        let sh = format!("{:.0}", rec.detail.sharpness);
        let shm = format!("{:.0}", rec.detail.sharpness_mask);
        let dl = format!("{:.0}", rec.detail.denoise_luma);
        let dc = format!("{:.0}", rec.detail.denoise_chroma);
        desc.push_attribute(("crs:Sharpness", sh.as_str()));
        desc.push_attribute(("crs:SharpenEdgeMasking", shm.as_str()));
        desc.push_attribute(("crs:LuminanceSmoothing", dl.as_str()));
        desc.push_attribute(("crs:ColorNoiseReduction", dc.as_str()));
        mapped_sections.push("detail".to_owned());
    }

    // 8. Grain
    if !rec.grain.is_identity() {
        let ga = format!("{:.0}", rec.grain.amount);
        let gs = format!("{:.0}", rec.grain.size);
        let gr = format!("{:.0}", rec.grain.roughness);
        desc.push_attribute(("crs:GrainAmount", ga.as_str()));
        desc.push_attribute(("crs:GrainSize", gs.as_str()));
        desc.push_attribute(("crs:GrainFrequency", gr.as_str()));
        mapped_sections.push("grain".to_owned());
    }

    // 9. Geometry (crop & angle mapped; rotate_90 / flip honestly reported if set)
    if rec.geometry.crop.is_some() || rec.geometry.angle.abs() >= 1e-4 {
        desc.push_attribute(("crs:HasCrop", "True"));
        let c = rec.geometry.effective_crop();
        let cl = format!("{:.6}", c.x);
        let ct = format!("{:.6}", c.y);
        let cr = format!("{:.6}", (c.x + c.width).min(1.0));
        let cb = format!("{:.6}", (c.y + c.height).min(1.0));
        let ca = format!("{:.4}", rec.geometry.angle);
        desc.push_attribute(("crs:CropLeft", cl.as_str()));
        desc.push_attribute(("crs:CropTop", ct.as_str()));
        desc.push_attribute(("crs:CropRight", cr.as_str()));
        desc.push_attribute(("crs:CropBottom", cb.as_str()));
        desc.push_attribute(("crs:CropAngle", ca.as_str()));
        mapped_sections.push("geometry".to_owned());
    }
    if rec.geometry.rotate_90 != 0 || rec.geometry.flip_h || rec.geometry.flip_v {
        unmapped_notes.push(
            "geometry.rotate_90 与 flip_h/flip_v 无法通过标准 crs:Crop* 完整表达，请在 Lightroom 中手动同步方向".to_owned(),
        );
    }

    // 10. Tone Curve header flag
    let has_curve = !rec.curve.is_identity();
    if has_curve {
        desc.push_attribute(("crs:ToneCurveName2012", "Custom"));
        mapped_sections.push("curve".to_owned());
    }

    // Honest notes for non-ACR native sections
    if let Some(look_id) = &rec.look.look_id {
        if rec.look.strength > 1e-4 {
            unmapped_notes.push(format!(
                "3D LUT 风格 ({look_id}, 强度 {:.0}%) 未内嵌至 XMP，建议同时导出 33³ .cube 并在 Lightroom 中作为自定义配置文件载入",
                rec.look.strength
            ));
        }
    }
    let active_locals = rec
        .local_ops
        .iter()
        .filter(|l| l.is_render_active())
        .count();
    if active_locals > 0 {
        unmapped_notes.push(format!(
            "包含 {active_locals} 层局部语义/参数调整（local_ops），未转换为 ACR MaskGroupBasedCorrections，建议导出成片以获得完整效果"
        ));
    }

    // Embed lossless Kroma EditRecipe v2 JSON for exact round-trip re-import
    let recipe_json = serde_json::to_string(&rec)?;
    desc.push_attribute(("kroma:EditRecipe", recipe_json.as_str()));

    if has_curve {
        writer.write_event(Event::Start(desc))?;
        write_curve_seq(&mut writer, "crs:ToneCurvePV2012", &rec.curve.rgb)?;
        write_curve_seq(&mut writer, "crs:ToneCurvePV2012Red", &rec.curve.red)?;
        write_curve_seq(&mut writer, "crs:ToneCurvePV2012Green", &rec.curve.green)?;
        write_curve_seq(&mut writer, "crs:ToneCurvePV2012Blue", &rec.curve.blue)?;
        writer.write_event(Event::End(BytesEnd::new("rdf:Description")))?;
    } else {
        writer.write_event(Event::Empty(desc))?;
    }

    writer.write_event(Event::End(BytesEnd::new("rdf:RDF")))?;
    writer.write_event(Event::End(BytesEnd::new("x:xmpmeta")))?;

    let xml = String::from_utf8(writer.into_inner()).context("E_INTERNAL: XMP UTF-8 error")?;
    let packet = format!(
        "<?xpacket begin=\"\u{feff}\" id=\"W5M0MpCehiHzreSzNTczkc9d\"?>\n{xml}\n<?xpacket end=\"w\"?>\n"
    );
    Ok((
        packet,
        XmpExportResult {
            mapped_sections,
            unmapped_notes,
        },
    ))
}

fn write_curve_seq(writer: &mut Writer<Vec<u8>>, tag: &str, pts: &[[f64; 2]]) -> Result<()> {
    if pts.len() < 2 {
        return Ok(());
    }
    writer.write_event(Event::Start(BytesStart::new(tag)))?;
    writer.write_event(Event::Start(BytesStart::new("rdf:Seq")))?;
    for p in pts {
        let x = (p[0].clamp(0.0, 1.0) * 255.0).round() as i32;
        let y = (p[1].clamp(0.0, 1.0) * 255.0).round() as i32;
        writer.write_event(Event::Start(BytesStart::new("rdf:li")))?;
        writer.write_event(Event::Text(BytesText::new(&format!("{x}, {y}"))))?;
        writer.write_event(Event::End(BytesEnd::new("rdf:li")))?;
    }
    writer.write_event(Event::End(BytesEnd::new("rdf:Seq")))?;
    writer.write_event(Event::End(BytesEnd::new(tag)))?;
    Ok(())
}

pub fn export_recipe_xmp(recipe: &EditRecipe, out_path: &Path) -> Result<XmpExportResult> {
    let (packet, res) = build_xmp_packet(recipe)?;
    write_bytes_atomic(out_path, packet.as_bytes())?;
    Ok(res)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::recipe::{LocalAdjust, LocalOp, LocalTarget};

    #[test]
    fn xmp_export_maps_standard_tags_and_honestly_reports_unmapped_look_and_local_ops() {
        let mut r = EditRecipe::default();
        r.wb.mode = "custom".into();
        r.wb.temp = 6100.0;
        r.tone.exposure = 0.45;
        r.presence.clarity = 18.0;
        r.curve.rgb = vec![[0.0, 0.04], [0.5, 0.52], [1.0, 0.98]];
        r.look.look_id = Some("fuji_classic_neg".into());
        r.look.strength = 75.0;
        r.local_ops.push(LocalOp {
            id: "loc_1".into(),
            name: "Sky".into(),
            enabled: true,
            opacity: 100.0,
            invert: false,
            target: LocalTarget::Region {
                region: "sky".into(),
                subtract_region: None,
                feather: 0.2,
            },
            adjust: LocalAdjust {
                exposure: -0.5,
                ..LocalAdjust::default()
            },
        });

        let (xml, res) = build_xmp_packet(&r).unwrap();
        assert!(xml.contains("crs:Exposure2012=\"+0.45\""));
        assert!(xml.contains("crs:Temperature=\"6100\""));
        assert!(xml.contains("crs:Clarity2012=\"+18\""));
        assert!(xml.contains("crs:ToneCurvePV2012"));
        assert!(res.mapped_sections.contains(&"tone".to_owned()));
        assert!(res.mapped_sections.contains(&"curve".to_owned()));
        assert_eq!(res.unmapped_notes.len(), 2);
        assert!(res
            .unmapped_notes
            .iter()
            .any(|n| n.contains("fuji_classic_neg")));
        assert!(res.unmapped_notes.iter().any(|n| n.contains("local_ops")));
    }
}
