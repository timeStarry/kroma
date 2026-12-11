package recipe

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
)

const floatEps = 1e-4

// LocalTargetPatch uses optional pointers so omitting fields like feather never zeroes
// out an existing layer's properties during partial updates.
type LocalTargetPatch struct {
	Kind           string   `json:"kind,omitempty"`
	Region         string   `json:"region,omitempty"`
	SubtractRegion *string  `json:"subtract_region,omitempty"`
	Feather        *float64 `json:"feather,omitempty"`
	CX             *float64 `json:"cx,omitempty"`
	CY             *float64 `json:"cy,omitempty"`
	RX             *float64 `json:"rx,omitempty"`
	RY             *float64 `json:"ry,omitempty"`
	Rotation       *float64 `json:"rotation,omitempty"`
	X0             *float64 `json:"x0,omitempty"`
	Y0             *float64 `json:"y0,omitempty"`
	X1             *float64 `json:"x1,omitempty"`
	Y1             *float64 `json:"y1,omitempty"`
	Min            *float64 `json:"min,omitempty"`
	Max            *float64 `json:"max,omitempty"`
	Hue            *float64 `json:"hue,omitempty"`
	HueWidth       *float64 `json:"hue_width,omitempty"`
	MinSat         *float64 `json:"min_sat,omitempty"`
}

func (tp *LocalTargetPatch) applyTo(dst *LocalTarget, isNew bool) {
	if tp == nil {
		return
	}
	if tp.Kind != "" {
		dst.Kind = tp.Kind
	} else if dst.Kind == "" && tp.Region != "" {
		dst.Kind = "region"
	}
	if tp.Region != "" {
		dst.Region = tp.Region
	}
	if tp.SubtractRegion != nil {
		cp := *tp.SubtractRegion
		if cp == "" {
			dst.SubtractRegion = nil
		} else {
			dst.SubtractRegion = &cp
		}
	}
	if tp.Feather != nil {
		dst.Feather = *tp.Feather
	} else if isNew && dst.Kind == "region" && dst.Feather == 0 {
		dst.Feather = 0.2
	}
	if tp.CX != nil {
		dst.CX = *tp.CX
	}
	if tp.CY != nil {
		dst.CY = *tp.CY
	}
	if tp.RX != nil {
		dst.RX = *tp.RX
	}
	if tp.RY != nil {
		dst.RY = *tp.RY
	}
	if tp.Rotation != nil {
		dst.Rotation = *tp.Rotation
	}
	if tp.X0 != nil {
		dst.X0 = *tp.X0
	}
	if tp.Y0 != nil {
		dst.Y0 = *tp.Y0
	}
	if tp.X1 != nil {
		dst.X1 = *tp.X1
	}
	if tp.Y1 != nil {
		dst.Y1 = *tp.Y1
	}
	if tp.Min != nil {
		dst.Min = *tp.Min
	}
	if tp.Max != nil {
		dst.Max = *tp.Max
	}
	if tp.Hue != nil {
		dst.Hue = *tp.Hue
	}
	if tp.HueWidth != nil {
		dst.HueWidth = *tp.HueWidth
	}
	if tp.MinSat != nil {
		dst.MinSat = *tp.MinSat
	}
}

// LocalOpPatch supports upserting, delta-updating, or removing a local adjustment layer.
type LocalOpPatch struct {
	Action  string            `json:"action,omitempty"` // "upsert" (default) | "remove"
	ID      string            `json:"id,omitempty"`
	Name    string            `json:"name,omitempty"`
	Enabled *bool             `json:"enabled,omitempty"`
	Opacity *float64          `json:"opacity,omitempty"`
	Invert  *bool             `json:"invert,omitempty"`
	Feather *float64          `json:"feather,omitempty"`
	Target  *LocalTargetPatch `json:"target,omitempty"`
	Adjust  map[string]any    `json:"adjust,omitempty"`
}

// ApplyOps applies a patch or delta map + optional local_ops patches onto base,
// then clamps all values strictly to CONTRACTS.md bounds.
func ApplyOps(base EditRecipe, mode string, recipeOps map[string]any, localPatches []LocalOpPatch) (EditRecipe, []string, error) {
	if mode == "" {
		mode = "patch"
	}
	if mode != "patch" && mode != "delta" {
		return base, nil, fmt.Errorf("invalid mode %q: expected patch or delta", mode)
	}

	out := base.Clone()
	flat := make(map[string]any)
	flattenMap("", recipeOps, flat)

	for path, rawVal := range flat {
		if strings.HasPrefix(path, "local_ops") {
			continue
		}
		if err := applyFieldOp(&out, path, rawVal, mode == "delta"); err != nil {
			return out, nil, err
		}
	}

	// If local_ops was also provided inline inside recipeOps and localPatches is empty, decode it.
	if len(localPatches) == 0 {
		if rawLocal, ok := recipeOps["local_ops"]; ok && rawLocal != nil {
			if b, err := json.Marshal(rawLocal); err == nil {
				var parsed []LocalOpPatch
				if err := json.Unmarshal(b, &parsed); err == nil {
					localPatches = parsed
				}
			}
		}
	}

	for idx, lp := range localPatches {
		applyLocalOpPatch(&out, lp, mode == "delta", idx)
	}

	clamped := out.NormalizeAndClamp()
	return out, clamped, nil
}

func flattenMap(prefix string, m map[string]any, out map[string]any) {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok {
			flattenMap(key, sub, out)
			continue
		}
		out[key] = v
	}
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func applyFloat(dst *float64, v any, isDelta bool) {
	f, ok := toFloat(v)
	if !ok {
		return
	}
	if isDelta {
		*dst += f
	} else {
		*dst = f
	}
}

func applyCurve(dst *[][2]float64, v any) {
	if v == nil {
		*dst = [][2]float64{}
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	var pts [][2]float64
	if err := json.Unmarshal(b, &pts); err == nil {
		*dst = pts
	}
}

func applyFieldOp(r *EditRecipe, path string, val any, isDelta bool) error {
	switch path {
	case "geometry.crop.x":
		applyFloat(&r.Geometry.Crop.X, val, isDelta)
	case "geometry.crop.y":
		applyFloat(&r.Geometry.Crop.Y, val, isDelta)
	case "geometry.crop.width":
		applyFloat(&r.Geometry.Crop.Width, val, isDelta)
	case "geometry.crop.height":
		applyFloat(&r.Geometry.Crop.Height, val, isDelta)
	case "geometry.angle":
		applyFloat(&r.Geometry.Angle, val, isDelta)
	case "geometry.rotate_90":
		if f, ok := toFloat(val); ok {
			if isDelta {
				r.Geometry.Rotate90 += int(math.Round(f))
			} else {
				r.Geometry.Rotate90 = int(math.Round(f))
			}
		}
	case "geometry.flip_h":
		if b, ok := val.(bool); ok {
			r.Geometry.FlipH = b
		}
	case "geometry.flip_v":
		if b, ok := val.(bool); ok {
			r.Geometry.FlipV = b
		}
	case "geometry.aspect_preset":
		if val == nil {
			r.Geometry.AspectPreset = nil
		} else if s, ok := val.(string); ok {
			r.Geometry.AspectPreset = &s
		}

	case "wb.mode":
		if s, ok := val.(string); ok {
			r.WB.Mode = s
		}
	case "wb.temp":
		applyFloat(&r.WB.Temp, val, isDelta)
		if r.WB.Mode == "as_shot" && math.Abs(r.WB.Temp-5500) > 1 {
			r.WB.Mode = "custom"
		}
	case "wb.tint":
		applyFloat(&r.WB.Tint, val, isDelta)
		if r.WB.Mode == "as_shot" && math.Abs(r.WB.Tint) > 0.5 {
			r.WB.Mode = "custom"
		}

	case "tone.exposure":
		applyFloat(&r.Tone.Exposure, val, isDelta)
	case "tone.contrast":
		applyFloat(&r.Tone.Contrast, val, isDelta)
	case "tone.highlights":
		applyFloat(&r.Tone.Highlights, val, isDelta)
	case "tone.shadows":
		applyFloat(&r.Tone.Shadows, val, isDelta)
	case "tone.whites":
		applyFloat(&r.Tone.Whites, val, isDelta)
	case "tone.blacks":
		applyFloat(&r.Tone.Blacks, val, isDelta)

	case "presence.dehaze":
		applyFloat(&r.Presence.Dehaze, val, isDelta)
	case "presence.clarity":
		applyFloat(&r.Presence.Clarity, val, isDelta)

	case "curve.rgb":
		applyCurve(&r.Curve.RGB, val)
	case "curve.red":
		applyCurve(&r.Curve.Red, val)
	case "curve.green":
		applyCurve(&r.Curve.Green, val)
	case "curve.blue":
		applyCurve(&r.Curve.Blue, val)

	case "color_grading.shadows.hue":
		applyFloat(&r.ColorGrading.Shadows.Hue, val, isDelta)
	case "color_grading.shadows.sat":
		applyFloat(&r.ColorGrading.Shadows.Sat, val, isDelta)
	case "color_grading.shadows.luma":
		applyFloat(&r.ColorGrading.Shadows.Luma, val, isDelta)
	case "color_grading.midtones.hue":
		applyFloat(&r.ColorGrading.Midtones.Hue, val, isDelta)
	case "color_grading.midtones.sat":
		applyFloat(&r.ColorGrading.Midtones.Sat, val, isDelta)
	case "color_grading.midtones.luma":
		applyFloat(&r.ColorGrading.Midtones.Luma, val, isDelta)
	case "color_grading.highlights.hue":
		applyFloat(&r.ColorGrading.Highlights.Hue, val, isDelta)
	case "color_grading.highlights.sat":
		applyFloat(&r.ColorGrading.Highlights.Sat, val, isDelta)
	case "color_grading.highlights.luma":
		applyFloat(&r.ColorGrading.Highlights.Luma, val, isDelta)
	case "color_grading.balance":
		applyFloat(&r.ColorGrading.Balance, val, isDelta)
	case "color_grading.blending":
		applyFloat(&r.ColorGrading.Blending, val, isDelta)

	case "hsl.red.h":
		applyFloat(&r.HSL.Red.H, val, isDelta)
	case "hsl.red.s":
		applyFloat(&r.HSL.Red.S, val, isDelta)
	case "hsl.red.l":
		applyFloat(&r.HSL.Red.L, val, isDelta)
	case "hsl.orange.h":
		applyFloat(&r.HSL.Orange.H, val, isDelta)
	case "hsl.orange.s":
		applyFloat(&r.HSL.Orange.S, val, isDelta)
	case "hsl.orange.l":
		applyFloat(&r.HSL.Orange.L, val, isDelta)
	case "hsl.yellow.h":
		applyFloat(&r.HSL.Yellow.H, val, isDelta)
	case "hsl.yellow.s":
		applyFloat(&r.HSL.Yellow.S, val, isDelta)
	case "hsl.yellow.l":
		applyFloat(&r.HSL.Yellow.L, val, isDelta)
	case "hsl.green.h":
		applyFloat(&r.HSL.Green.H, val, isDelta)
	case "hsl.green.s":
		applyFloat(&r.HSL.Green.S, val, isDelta)
	case "hsl.green.l":
		applyFloat(&r.HSL.Green.L, val, isDelta)
	case "hsl.aqua.h":
		applyFloat(&r.HSL.Aqua.H, val, isDelta)
	case "hsl.aqua.s":
		applyFloat(&r.HSL.Aqua.S, val, isDelta)
	case "hsl.aqua.l":
		applyFloat(&r.HSL.Aqua.L, val, isDelta)
	case "hsl.blue.h":
		applyFloat(&r.HSL.Blue.H, val, isDelta)
	case "hsl.blue.s":
		applyFloat(&r.HSL.Blue.S, val, isDelta)
	case "hsl.blue.l":
		applyFloat(&r.HSL.Blue.L, val, isDelta)
	case "hsl.purple.h":
		applyFloat(&r.HSL.Purple.H, val, isDelta)
	case "hsl.purple.s":
		applyFloat(&r.HSL.Purple.S, val, isDelta)
	case "hsl.purple.l":
		applyFloat(&r.HSL.Purple.L, val, isDelta)
	case "hsl.magenta.h":
		applyFloat(&r.HSL.Magenta.H, val, isDelta)
	case "hsl.magenta.s":
		applyFloat(&r.HSL.Magenta.S, val, isDelta)
	case "hsl.magenta.l":
		applyFloat(&r.HSL.Magenta.L, val, isDelta)

	case "color.vibrance":
		applyFloat(&r.Color.Vibrance, val, isDelta)
	case "color.saturation":
		applyFloat(&r.Color.Saturation, val, isDelta)

	case "look.look_id":
		if val == nil {
			r.Look.LookID = nil
		} else if s, ok := val.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" || s == "none" {
				r.Look.LookID = nil
			} else {
				r.Look.LookID = &s
			}
		}
	case "look.strength":
		applyFloat(&r.Look.Strength, val, isDelta)

	case "detail.sharpness":
		applyFloat(&r.Detail.Sharpness, val, isDelta)
	case "detail.sharpness_mask":
		applyFloat(&r.Detail.SharpnessMask, val, isDelta)
	case "detail.denoise_luma":
		applyFloat(&r.Detail.DenoiseLuma, val, isDelta)
	case "detail.denoise_chroma":
		applyFloat(&r.Detail.DenoiseChroma, val, isDelta)

	case "grain.amount":
		applyFloat(&r.Grain.Amount, val, isDelta)
	case "grain.size":
		applyFloat(&r.Grain.Size, val, isDelta)
	case "grain.roughness":
		applyFloat(&r.Grain.Roughness, val, isDelta)
	case "version":
		// Accept schema version tag cleanly without error.
		return nil
	default:
		return fmt.Errorf("unknown EditRecipe field path %q", path)
	}
	return nil
}

func applyLocalOpPatch(r *EditRecipe, lp LocalOpPatch, isDelta bool, idx int) {
	matchIdx := -1
	for i := range r.LocalOps {
		if lp.ID != "" && r.LocalOps[i].ID == lp.ID {
			matchIdx = i
			break
		}
		if lp.Target != nil && (lp.Target.Kind == "region" || lp.Target.Kind == "") && r.LocalOps[i].Target.Kind == "region" &&
			lp.Target.Region != "" && r.LocalOps[i].Target.Region == lp.Target.Region &&
			strPtrEqual(lp.Target.SubtractRegion, r.LocalOps[i].Target.SubtractRegion) {
			matchIdx = i
			break
		}
	}

	if strings.EqualFold(lp.Action, "remove") {
		if matchIdx >= 0 {
			r.LocalOps = append(r.LocalOps[:matchIdx], r.LocalOps[matchIdx+1:]...)
		}
		return
	}

	var target *LocalOp
	isNew := false
	if matchIdx >= 0 {
		target = &r.LocalOps[matchIdx]
	} else {
		if len(r.LocalOps) >= 8 {
			return
		}
		isNew = true
		id := lp.ID
		if id == "" {
			if lp.Target != nil && lp.Target.Region != "" {
				id = "loc_" + lp.Target.Region
			} else {
				id = fmt.Sprintf("loc_%d", len(r.LocalOps)+1+idx)
			}
		}
		name := lp.Name
		if name == "" && lp.Target != nil && lp.Target.Region != "" {
			name = regionDisplayName(lp.Target.Region)
		}
		newOp := LocalOp{
			ID:      id,
			Name:    name,
			Enabled: true,
			Opacity: 100.0,
		}
		lp.Target.applyTo(&newOp.Target, true)
		r.LocalOps = append(r.LocalOps, newOp)
		target = &r.LocalOps[len(r.LocalOps)-1]
	}

	if lp.Name != "" {
		target.Name = lp.Name
	}
	if lp.Enabled != nil {
		target.Enabled = *lp.Enabled
	}
	if lp.Opacity != nil {
		target.Opacity = *lp.Opacity
	}
	if lp.Invert != nil {
		target.Invert = *lp.Invert
	}
	if !isNew && lp.Target != nil {
		lp.Target.applyTo(&target.Target, false)
	}
	if lp.Feather != nil {
		target.Target.Feather = *lp.Feather
	}
	for k, v := range lp.Adjust {
		switch k {
		case "exposure":
			applyFloat(&target.Adjust.Exposure, v, isDelta)
		case "contrast":
			applyFloat(&target.Adjust.Contrast, v, isDelta)
		case "highlights":
			applyFloat(&target.Adjust.Highlights, v, isDelta)
		case "shadows":
			applyFloat(&target.Adjust.Shadows, v, isDelta)
		case "temp":
			applyFloat(&target.Adjust.Temp, v, isDelta)
		case "tint":
			applyFloat(&target.Adjust.Tint, v, isDelta)
		case "saturation":
			applyFloat(&target.Adjust.Saturation, v, isDelta)
		case "clarity":
			applyFloat(&target.Adjust.Clarity, v, isDelta)
		}
	}
}

// EnforceLocks is the SERVER-ENFORCED field-level anti-AI-overwrite gate.
// It runs unconditionally BEFORE Rust rendering and Critic evaluation so neither
// the rendered pixels nor the Critic ever observe an unauthorized change to locked fields.
// Supported lock patterns:
//   - Section: "wb", "tone", "presence", "curve", "color_grading", "hsl", "color", "look", "detail", "grain", "geometry", "local_ops"
//   - Sub-group: "hsl.orange", "color_grading.shadows"
//   - Exact leaf: "wb.temp", "tone.exposure", "grain.amount", "look.look_id"
//   - Local region/op: "local_ops:<id_or_region>", "region:<region>"
func EnforceLocks(base, proposed EditRecipe, lockedFields []string) (sanitized EditRecipe, blocked []string) {
	sanitized = proposed.Clone()
	if len(lockedFields) == 0 {
		return sanitized, nil
	}

	normalized := make([]string, 0, len(lockedFields))
	for _, lf := range lockedFields {
		lf = strings.TrimSpace(lf)
		if lf != "" {
			normalized = append(normalized, lf)
		}
	}
	if len(normalized) == 0 {
		return sanitized, nil
	}

	isLocked := func(field string) bool {
		for _, lf := range normalized {
			if lf == field || strings.HasPrefix(field, lf+".") {
				return true
			}
		}
		return false
	}

	checkFloat := func(field string, baseV float64, propV *float64) {
		if isLocked(field) && math.Abs(baseV-*propV) > floatEps {
			*propV = baseV
			blocked = append(blocked, field)
		}
	}
	checkInt := func(field string, baseV int, propV *int) {
		if isLocked(field) && baseV != *propV {
			*propV = baseV
			blocked = append(blocked, field)
		}
	}
	checkBool := func(field string, baseV bool, propV *bool) {
		if isLocked(field) && baseV != *propV {
			*propV = baseV
			blocked = append(blocked, field)
		}
	}
	checkStr := func(field string, baseV string, propV *string) {
		if isLocked(field) && baseV != *propV {
			*propV = baseV
			blocked = append(blocked, field)
		}
	}
	checkStrPtr := func(field string, baseV *string, propV **string) {
		if isLocked(field) && !strPtrEqual(baseV, *propV) {
			if baseV == nil {
				*propV = nil
			} else {
				cp := *baseV
				*propV = &cp
			}
			blocked = append(blocked, field)
		}
	}
	checkCurve := func(field string, baseV [][2]float64, propV *[][2]float64) {
		if isLocked(field) && !reflect.DeepEqual(baseV, *propV) {
			*propV = cloneCurve(baseV)
			blocked = append(blocked, field)
		}
	}

	// Geometry
	checkFloat("geometry.crop.x", base.Geometry.Crop.X, &sanitized.Geometry.Crop.X)
	checkFloat("geometry.crop.y", base.Geometry.Crop.Y, &sanitized.Geometry.Crop.Y)
	checkFloat("geometry.crop.width", base.Geometry.Crop.Width, &sanitized.Geometry.Crop.Width)
	checkFloat("geometry.crop.height", base.Geometry.Crop.Height, &sanitized.Geometry.Crop.Height)
	checkFloat("geometry.angle", base.Geometry.Angle, &sanitized.Geometry.Angle)
	checkInt("geometry.rotate_90", base.Geometry.Rotate90, &sanitized.Geometry.Rotate90)
	checkBool("geometry.flip_h", base.Geometry.FlipH, &sanitized.Geometry.FlipH)
	checkBool("geometry.flip_v", base.Geometry.FlipV, &sanitized.Geometry.FlipV)
	checkStrPtr("geometry.aspect_preset", base.Geometry.AspectPreset, &sanitized.Geometry.AspectPreset)

	// WB
	checkStr("wb.mode", base.WB.Mode, &sanitized.WB.Mode)
	checkFloat("wb.temp", base.WB.Temp, &sanitized.WB.Temp)
	checkFloat("wb.tint", base.WB.Tint, &sanitized.WB.Tint)

	// Tone
	checkFloat("tone.exposure", base.Tone.Exposure, &sanitized.Tone.Exposure)
	checkFloat("tone.contrast", base.Tone.Contrast, &sanitized.Tone.Contrast)
	checkFloat("tone.highlights", base.Tone.Highlights, &sanitized.Tone.Highlights)
	checkFloat("tone.shadows", base.Tone.Shadows, &sanitized.Tone.Shadows)
	checkFloat("tone.whites", base.Tone.Whites, &sanitized.Tone.Whites)
	checkFloat("tone.blacks", base.Tone.Blacks, &sanitized.Tone.Blacks)

	// Presence
	checkFloat("presence.dehaze", base.Presence.Dehaze, &sanitized.Presence.Dehaze)
	checkFloat("presence.clarity", base.Presence.Clarity, &sanitized.Presence.Clarity)

	// Curve
	checkCurve("curve.rgb", base.Curve.RGB, &sanitized.Curve.RGB)
	checkCurve("curve.red", base.Curve.Red, &sanitized.Curve.Red)
	checkCurve("curve.green", base.Curve.Green, &sanitized.Curve.Green)
	checkCurve("curve.blue", base.Curve.Blue, &sanitized.Curve.Blue)

	// Color Grading
	checkWheel := func(prefix string, bw ColorWheel, pw *ColorWheel) {
		checkFloat(prefix+".hue", bw.Hue, &pw.Hue)
		checkFloat(prefix+".sat", bw.Sat, &pw.Sat)
		checkFloat(prefix+".luma", bw.Luma, &pw.Luma)
	}
	checkWheel("color_grading.shadows", base.ColorGrading.Shadows, &sanitized.ColorGrading.Shadows)
	checkWheel("color_grading.midtones", base.ColorGrading.Midtones, &sanitized.ColorGrading.Midtones)
	checkWheel("color_grading.highlights", base.ColorGrading.Highlights, &sanitized.ColorGrading.Highlights)
	checkFloat("color_grading.balance", base.ColorGrading.Balance, &sanitized.ColorGrading.Balance)
	checkFloat("color_grading.blending", base.ColorGrading.Blending, &sanitized.ColorGrading.Blending)

	// HSL
	checkBand := func(prefix string, bb HSLBand, pb *HSLBand) {
		checkFloat(prefix+".h", bb.H, &pb.H)
		checkFloat(prefix+".s", bb.S, &pb.S)
		checkFloat(prefix+".l", bb.L, &pb.L)
	}
	checkBand("hsl.red", base.HSL.Red, &sanitized.HSL.Red)
	checkBand("hsl.orange", base.HSL.Orange, &sanitized.HSL.Orange)
	checkBand("hsl.yellow", base.HSL.Yellow, &sanitized.HSL.Yellow)
	checkBand("hsl.green", base.HSL.Green, &sanitized.HSL.Green)
	checkBand("hsl.aqua", base.HSL.Aqua, &sanitized.HSL.Aqua)
	checkBand("hsl.blue", base.HSL.Blue, &sanitized.HSL.Blue)
	checkBand("hsl.purple", base.HSL.Purple, &sanitized.HSL.Purple)
	checkBand("hsl.magenta", base.HSL.Magenta, &sanitized.HSL.Magenta)

	// Color
	checkFloat("color.vibrance", base.Color.Vibrance, &sanitized.Color.Vibrance)
	checkFloat("color.saturation", base.Color.Saturation, &sanitized.Color.Saturation)

	// Look
	checkStrPtr("look.look_id", base.Look.LookID, &sanitized.Look.LookID)
	checkFloat("look.strength", base.Look.Strength, &sanitized.Look.Strength)

	// Detail
	checkFloat("detail.sharpness", base.Detail.Sharpness, &sanitized.Detail.Sharpness)
	checkFloat("detail.sharpness_mask", base.Detail.SharpnessMask, &sanitized.Detail.SharpnessMask)
	checkFloat("detail.denoise_luma", base.Detail.DenoiseLuma, &sanitized.Detail.DenoiseLuma)
	checkFloat("detail.denoise_chroma", base.Detail.DenoiseChroma, &sanitized.Detail.DenoiseChroma)

	// Grain
	checkFloat("grain.amount", base.Grain.Amount, &sanitized.Grain.Amount)
	checkFloat("grain.size", base.Grain.Size, &sanitized.Grain.Size)
	checkFloat("grain.roughness", base.Grain.Roughness, &sanitized.Grain.Roughness)

	// Local Ops
	if isLocked("local_ops") || isLocked("local") {
		if !reflect.DeepEqual(base.LocalOps, sanitized.LocalOps) {
			sanitized.LocalOps = base.Clone().LocalOps
			blocked = append(blocked, "local_ops")
		}
	} else {
		lockedRegions := make(map[string]bool)
		lockedIDs := make(map[string]bool)
		bareRegions := map[string]bool{
			"sky": true, "skin": true, "subject": true, "foliage": true,
			"background": true, "highlights_zone": true, "shadows_zone": true,
		}
		for _, lf := range normalized {
			switch {
			case strings.HasPrefix(lf, "region:"):
				lockedRegions[strings.TrimPrefix(lf, "region:")] = true
			case strings.HasPrefix(lf, "local_ops:"):
				val := strings.TrimPrefix(lf, "local_ops:")
				lockedRegions[val] = true
				lockedIDs[val] = true
			case strings.HasPrefix(lf, "local:"):
				val := strings.TrimPrefix(lf, "local:")
				lockedRegions[val] = true
				lockedIDs[val] = true
			case bareRegions[lf]:
				lockedRegions[lf] = true
			}
		}
		if len(lockedRegions) > 0 || len(lockedIDs) > 0 {
			sanitized.LocalOps, blocked = enforceLocalOpLocks(base.LocalOps, sanitized.LocalOps, lockedRegions, lockedIDs, blocked)
		}
	}

	sort.Strings(blocked)
	return sanitized, dedupeStrings(blocked)
}

func enforceLocalOpLocks(baseOps, propOps []LocalOp, lockedRegions, lockedIDs map[string]bool, blocked []string) ([]LocalOp, []string) {
	isOpLocked := func(op LocalOp) (bool, string) {
		if lockedIDs[op.ID] {
			return true, "local_ops:" + op.ID
		}
		if op.Target.Kind == "region" && lockedRegions[op.Target.Region] {
			return true, "local_ops:" + op.Target.Region
		}
		return false, ""
	}

	baseByKey := make(map[string]LocalOp)
	for _, op := range baseOps {
		baseByKey[localOpKey(op)] = op
	}
	propByKey := make(map[string]LocalOp)
	for _, op := range propOps {
		propByKey[localOpKey(op)] = op
	}

	var result []LocalOp
	seen := make(map[string]bool)

	// Keep base locked ops untouched; allow unlocked ops from proposed.
	for _, op := range baseOps {
		k := localOpKey(op)
		if locked, tag := isOpLocked(op); locked {
			propOp, exists := propByKey[k]
			if !exists || !reflect.DeepEqual(op, propOp) {
				blocked = append(blocked, tag)
			}
			result = append(result, op)
			seen[k] = true
		}
	}
	for _, op := range propOps {
		k := localOpKey(op)
		if seen[k] {
			continue
		}
		if locked, tag := isOpLocked(op); locked {
			// Proposed tried to add a brand-new op on a locked region/id -> block it.
			blocked = append(blocked, tag)
			continue
		}
		result = append(result, op)
		seen[k] = true
	}
	if len(result) > 8 {
		result = result[:8]
	}
	if result == nil {
		result = []LocalOp{}
	}
	return result, blocked
}

func localOpKey(op LocalOp) string {
	// Key semantic region layers by semantic target first so concurrent edits to the same
	// semantic region (even under different layer IDs) merge or conflict accurately.
	if op.Target.Kind == "region" && op.Target.Region != "" {
		sub := ""
		if op.Target.SubtractRegion != nil && *op.Target.SubtractRegion != "" {
			sub = "-" + *op.Target.SubtractRegion
		}
		return "region:" + op.Target.Region + sub
	}
	if op.ID != "" {
		return "id:" + op.ID
	}
	return fmt.Sprintf("kind:%s:%s", op.Target.Kind, op.Name)
}

// ThreeWayMerge merges concurrent edits (ours = current head, theirs = agent proposal)
// relative to common ancestor base. Non-overlapping field edits merge cleanly;
// overlapping divergent edits are reported in conflicts.
func ThreeWayMerge(base, ours, theirs EditRecipe) (merged EditRecipe, conflicts []string) {
	merged = ours.Clone()

	mergeFloat := func(field string, b, o, t float64, dst *float64) {
		oCh := math.Abs(o-b) > floatEps
		tCh := math.Abs(t-b) > floatEps
		switch {
		case !oCh && tCh:
			*dst = t
		case oCh && !tCh:
			*dst = o
		case oCh && tCh:
			if math.Abs(o-t) <= floatEps {
				*dst = o
			} else {
				conflicts = append(conflicts, field)
			}
		}
	}
	mergeInt := func(field string, b, o, t int, dst *int) {
		oCh := o != b
		tCh := t != b
		if !oCh && tCh {
			*dst = t
		} else if oCh && tCh && o != t {
			conflicts = append(conflicts, field)
		}
	}
	mergeBool := func(field string, b, o, t bool, dst *bool) {
		oCh := o != b
		tCh := t != b
		if !oCh && tCh {
			*dst = t
		} else if oCh && tCh && o != t {
			conflicts = append(conflicts, field)
		}
	}
	mergeStr := func(field string, b, o, t string, dst *string) {
		oCh := o != b
		tCh := t != b
		if !oCh && tCh {
			*dst = t
		} else if oCh && tCh && o != t {
			conflicts = append(conflicts, field)
		}
	}
	mergeStrPtr := func(field string, b, o, t *string, dst **string) {
		oCh := !strPtrEqual(o, b)
		tCh := !strPtrEqual(t, b)
		if !oCh && tCh {
			if t == nil {
				*dst = nil
			} else {
				cp := *t
				*dst = &cp
			}
		} else if oCh && tCh && !strPtrEqual(o, t) {
			conflicts = append(conflicts, field)
		}
	}
	mergeCurve := func(field string, b, o, t [][2]float64, dst *[][2]float64) {
		oCh := !reflect.DeepEqual(o, b)
		tCh := !reflect.DeepEqual(t, b)
		if !oCh && tCh {
			*dst = cloneCurve(t)
		} else if oCh && tCh && !reflect.DeepEqual(o, t) {
			conflicts = append(conflicts, field)
		}
	}

	// Geometry
	mergeFloat("geometry.crop.x", base.Geometry.Crop.X, ours.Geometry.Crop.X, theirs.Geometry.Crop.X, &merged.Geometry.Crop.X)
	mergeFloat("geometry.crop.y", base.Geometry.Crop.Y, ours.Geometry.Crop.Y, theirs.Geometry.Crop.Y, &merged.Geometry.Crop.Y)
	mergeFloat("geometry.crop.width", base.Geometry.Crop.Width, ours.Geometry.Crop.Width, theirs.Geometry.Crop.Width, &merged.Geometry.Crop.Width)
	mergeFloat("geometry.crop.height", base.Geometry.Crop.Height, ours.Geometry.Crop.Height, theirs.Geometry.Crop.Height, &merged.Geometry.Crop.Height)
	mergeFloat("geometry.angle", base.Geometry.Angle, ours.Geometry.Angle, theirs.Geometry.Angle, &merged.Geometry.Angle)
	mergeInt("geometry.rotate_90", base.Geometry.Rotate90, ours.Geometry.Rotate90, theirs.Geometry.Rotate90, &merged.Geometry.Rotate90)
	mergeBool("geometry.flip_h", base.Geometry.FlipH, ours.Geometry.FlipH, theirs.Geometry.FlipH, &merged.Geometry.FlipH)
	mergeBool("geometry.flip_v", base.Geometry.FlipV, ours.Geometry.FlipV, theirs.Geometry.FlipV, &merged.Geometry.FlipV)
	mergeStrPtr("geometry.aspect_preset", base.Geometry.AspectPreset, ours.Geometry.AspectPreset, theirs.Geometry.AspectPreset, &merged.Geometry.AspectPreset)

	// WB
	mergeStr("wb.mode", base.WB.Mode, ours.WB.Mode, theirs.WB.Mode, &merged.WB.Mode)
	mergeFloat("wb.temp", base.WB.Temp, ours.WB.Temp, theirs.WB.Temp, &merged.WB.Temp)
	mergeFloat("wb.tint", base.WB.Tint, ours.WB.Tint, theirs.WB.Tint, &merged.WB.Tint)

	// Tone
	mergeFloat("tone.exposure", base.Tone.Exposure, ours.Tone.Exposure, theirs.Tone.Exposure, &merged.Tone.Exposure)
	mergeFloat("tone.contrast", base.Tone.Contrast, ours.Tone.Contrast, theirs.Tone.Contrast, &merged.Tone.Contrast)
	mergeFloat("tone.highlights", base.Tone.Highlights, ours.Tone.Highlights, theirs.Tone.Highlights, &merged.Tone.Highlights)
	mergeFloat("tone.shadows", base.Tone.Shadows, ours.Tone.Shadows, theirs.Tone.Shadows, &merged.Tone.Shadows)
	mergeFloat("tone.whites", base.Tone.Whites, ours.Tone.Whites, theirs.Tone.Whites, &merged.Tone.Whites)
	mergeFloat("tone.blacks", base.Tone.Blacks, ours.Tone.Blacks, theirs.Tone.Blacks, &merged.Tone.Blacks)

	// Presence
	mergeFloat("presence.dehaze", base.Presence.Dehaze, ours.Presence.Dehaze, theirs.Presence.Dehaze, &merged.Presence.Dehaze)
	mergeFloat("presence.clarity", base.Presence.Clarity, ours.Presence.Clarity, theirs.Presence.Clarity, &merged.Presence.Clarity)

	// Curve
	mergeCurve("curve.rgb", base.Curve.RGB, ours.Curve.RGB, theirs.Curve.RGB, &merged.Curve.RGB)
	mergeCurve("curve.red", base.Curve.Red, ours.Curve.Red, theirs.Curve.Red, &merged.Curve.Red)
	mergeCurve("curve.green", base.Curve.Green, ours.Curve.Green, theirs.Curve.Green, &merged.Curve.Green)
	mergeCurve("curve.blue", base.Curve.Blue, ours.Curve.Blue, theirs.Curve.Blue, &merged.Curve.Blue)

	// Color Grading
	mergeWheel := func(prefix string, b, o, t ColorWheel, dst *ColorWheel) {
		mergeFloat(prefix+".hue", b.Hue, o.Hue, t.Hue, &dst.Hue)
		mergeFloat(prefix+".sat", b.Sat, o.Sat, t.Sat, &dst.Sat)
		mergeFloat(prefix+".luma", b.Luma, o.Luma, t.Luma, &dst.Luma)
	}
	mergeWheel("color_grading.shadows", base.ColorGrading.Shadows, ours.ColorGrading.Shadows, theirs.ColorGrading.Shadows, &merged.ColorGrading.Shadows)
	mergeWheel("color_grading.midtones", base.ColorGrading.Midtones, ours.ColorGrading.Midtones, theirs.ColorGrading.Midtones, &merged.ColorGrading.Midtones)
	mergeWheel("color_grading.highlights", base.ColorGrading.Highlights, ours.ColorGrading.Highlights, theirs.ColorGrading.Highlights, &merged.ColorGrading.Highlights)
	mergeFloat("color_grading.balance", base.ColorGrading.Balance, ours.ColorGrading.Balance, theirs.ColorGrading.Balance, &merged.ColorGrading.Balance)
	mergeFloat("color_grading.blending", base.ColorGrading.Blending, ours.ColorGrading.Blending, theirs.ColorGrading.Blending, &merged.ColorGrading.Blending)

	// HSL
	mergeBand := func(prefix string, b, o, t HSLBand, dst *HSLBand) {
		mergeFloat(prefix+".h", b.H, o.H, t.H, &dst.H)
		mergeFloat(prefix+".s", b.S, o.S, t.S, &dst.S)
		mergeFloat(prefix+".l", b.L, o.L, t.L, &dst.L)
	}
	mergeBand("hsl.red", base.HSL.Red, ours.HSL.Red, theirs.HSL.Red, &merged.HSL.Red)
	mergeBand("hsl.orange", base.HSL.Orange, ours.HSL.Orange, theirs.HSL.Orange, &merged.HSL.Orange)
	mergeBand("hsl.yellow", base.HSL.Yellow, ours.HSL.Yellow, theirs.HSL.Yellow, &merged.HSL.Yellow)
	mergeBand("hsl.green", base.HSL.Green, ours.HSL.Green, theirs.HSL.Green, &merged.HSL.Green)
	mergeBand("hsl.aqua", base.HSL.Aqua, ours.HSL.Aqua, theirs.HSL.Aqua, &merged.HSL.Aqua)
	mergeBand("hsl.blue", base.HSL.Blue, ours.HSL.Blue, theirs.HSL.Blue, &merged.HSL.Blue)
	mergeBand("hsl.purple", base.HSL.Purple, ours.HSL.Purple, theirs.HSL.Purple, &merged.HSL.Purple)
	mergeBand("hsl.magenta", base.HSL.Magenta, ours.HSL.Magenta, theirs.HSL.Magenta, &merged.HSL.Magenta)

	// Color
	mergeFloat("color.vibrance", base.Color.Vibrance, ours.Color.Vibrance, theirs.Color.Vibrance, &merged.Color.Vibrance)
	mergeFloat("color.saturation", base.Color.Saturation, ours.Color.Saturation, theirs.Color.Saturation, &merged.Color.Saturation)

	// Look
	mergeStrPtr("look.look_id", base.Look.LookID, ours.Look.LookID, theirs.Look.LookID, &merged.Look.LookID)
	mergeFloat("look.strength", base.Look.Strength, ours.Look.Strength, theirs.Look.Strength, &merged.Look.Strength)

	// Detail
	mergeFloat("detail.sharpness", base.Detail.Sharpness, ours.Detail.Sharpness, theirs.Detail.Sharpness, &merged.Detail.Sharpness)
	mergeFloat("detail.sharpness_mask", base.Detail.SharpnessMask, ours.Detail.SharpnessMask, theirs.Detail.SharpnessMask, &merged.Detail.SharpnessMask)
	mergeFloat("detail.denoise_luma", base.Detail.DenoiseLuma, ours.Detail.DenoiseLuma, theirs.Detail.DenoiseLuma, &merged.Detail.DenoiseLuma)
	mergeFloat("detail.denoise_chroma", base.Detail.DenoiseChroma, ours.Detail.DenoiseChroma, theirs.Detail.DenoiseChroma, &merged.Detail.DenoiseChroma)

	// Grain
	mergeFloat("grain.amount", base.Grain.Amount, ours.Grain.Amount, theirs.Grain.Amount, &merged.Grain.Amount)
	mergeFloat("grain.size", base.Grain.Size, ours.Grain.Size, theirs.Grain.Size, &merged.Grain.Size)
	mergeFloat("grain.roughness", base.Grain.Roughness, ours.Grain.Roughness, theirs.Grain.Roughness, &merged.Grain.Roughness)

	// LocalOps keyed by localOpKey
	baseOps := mapLocalOps(base.LocalOps)
	oursOps := mapLocalOps(ours.LocalOps)
	theirsOps := mapLocalOps(theirs.LocalOps)
	allKeys := make(map[string]bool)
	for k := range baseOps {
		allKeys[k] = true
	}
	for k := range oursOps {
		allKeys[k] = true
	}
	for k := range theirsOps {
		allKeys[k] = true
	}
	sortedKeys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

	var mergedOps []LocalOp
	for _, k := range sortedKeys {
		bOp, bOk := baseOps[k]
		oOp, oOk := oursOps[k]
		tOp, tOk := theirsOps[k]
		oCh := bOk != oOk || (bOk && !reflect.DeepEqual(bOp, oOp))
		tCh := bOk != tOk || (bOk && !reflect.DeepEqual(bOp, tOp))
		switch {
		case !oCh && tCh:
			if tOk {
				mergedOps = append(mergedOps, tOp)
			}
		case oCh && !tCh:
			if oOk {
				mergedOps = append(mergedOps, oOp)
			}
		case !oCh && !tCh:
			if oOk {
				mergedOps = append(mergedOps, oOp)
			}
		default: // both changed
			if oOk == tOk && (!oOk || reflect.DeepEqual(oOp, tOp)) {
				if oOk {
					mergedOps = append(mergedOps, oOp)
				}
			} else {
				conflicts = append(conflicts, "local_ops."+k)
				if oOk {
					mergedOps = append(mergedOps, oOp)
				}
			}
		}
	}
	if len(mergedOps) > 8 {
		mergedOps = mergedOps[:8]
	}
	if mergedOps == nil {
		mergedOps = []LocalOp{}
	}
	merged.LocalOps = mergedOps
	merged.NormalizeAndClamp()
	sort.Strings(conflicts)
	return merged, conflicts
}

func mapLocalOps(ops []LocalOp) map[string]LocalOp {
	m := make(map[string]LocalOp, len(ops))
	for _, op := range ops {
		m[localOpKey(op)] = op
	}
	return m
}

// ComputeDiffChips returns impact-ranked DiffChips between before and after recipes.
func ComputeDiffChips(before, after EditRecipe) []DiffChip {
	type rankedChip struct {
		chip   DiffChip
		impact float64
	}
	var items []rankedChip

	addFloat := func(section, field, labelFmt string, oldV, newV, scale float64) {
		delta := newV - oldV
		if math.Abs(delta) <= floatEps {
			return
		}
		sign := "+"
		if delta < 0 {
			sign = ""
		}
		items = append(items, rankedChip{
			chip: DiffChip{
				Section: section,
				Field:   field,
				OldVal:  round2(oldV),
				NewVal:  round2(newV),
				Label:   fmt.Sprintf(labelFmt, sign, round2(delta), round2(newV)),
			},
			impact: math.Abs(delta) / scale,
		})
	}

	// Look (high perceptual impact)
	if !strPtrEqual(before.Look.LookID, after.Look.LookID) {
		oldID := "无"
		if before.Look.LookID != nil {
			oldID = *before.Look.LookID
		}
		newID := "无"
		if after.Look.LookID != nil {
			newID = *after.Look.LookID
		}
		items = append(items, rankedChip{
			chip: DiffChip{
				Section: "look",
				Field:   "look.look_id",
				OldVal:  oldID,
				NewVal:  newID,
				Label:   fmt.Sprintf("风格 %s (%.0f%%)", lookDisplayName(newID), after.Look.Strength),
			},
			impact: 2.5,
		})
	} else if after.Look.LookID != nil && math.Abs(after.Look.Strength-before.Look.Strength) > 0.5 {
		addFloat("look", "look.strength", "风格强度 %s%.0f%% (%.0f%%)", before.Look.Strength, after.Look.Strength, 40)
	}

	// WB
	if math.Abs(after.WB.Temp-before.WB.Temp) > 1 {
		d := after.WB.Temp - before.WB.Temp
		items = append(items, rankedChip{
			chip: DiffChip{
				Section: "wb",
				Field:   "wb.temp",
				OldVal:  math.Round(before.WB.Temp),
				NewVal:  math.Round(after.WB.Temp),
				Label:   fmt.Sprintf("色温 %.0fK", after.WB.Temp),
			},
			impact: math.Abs(d) / 350.0,
		})
	}
	addFloat("wb", "wb.tint", "色调 %s%.0f (%.0f)", before.WB.Tint, after.WB.Tint, 25)

	// Tone
	addFloat("tone", "tone.exposure", "曝光 %s%.2f EV (%.2f)", before.Tone.Exposure, after.Tone.Exposure, 0.45)
	addFloat("tone", "tone.contrast", "对比度 %s%.0f (%.0f)", before.Tone.Contrast, after.Tone.Contrast, 28)
	addFloat("tone", "tone.highlights", "高光 %s%.0f (%.0f)", before.Tone.Highlights, after.Tone.Highlights, 30)
	addFloat("tone", "tone.shadows", "阴影 %s%.0f (%.0f)", before.Tone.Shadows, after.Tone.Shadows, 30)
	addFloat("tone", "tone.whites", "白色 %s%.0f (%.0f)", before.Tone.Whites, after.Tone.Whites, 35)
	addFloat("tone", "tone.blacks", "黑色 %s%.0f (%.0f)", before.Tone.Blacks, after.Tone.Blacks, 35)

	// Presence
	addFloat("presence", "presence.dehaze", "去雾 %s%.0f (%.0f)", before.Presence.Dehaze, after.Presence.Dehaze, 30)
	addFloat("presence", "presence.clarity", "清晰度 %s%.0f (%.0f)", before.Presence.Clarity, after.Presence.Clarity, 30)

	// Color
	addFloat("color", "color.vibrance", "自然饱和 %s%.0f (%.0f)", before.Color.Vibrance, after.Color.Vibrance, 28)
	addFloat("color", "color.saturation", "饱和度 %s%.0f (%.0f)", before.Color.Saturation, after.Color.Saturation, 25)

	// Curves
	if !reflect.DeepEqual(before.Curve.RGB, after.Curve.RGB) {
		items = append(items, rankedChip{
			chip:   DiffChip{Section: "curve", Field: "curve.rgb", OldVal: len(before.Curve.RGB), NewVal: len(after.Curve.RGB), Label: "RGB 曲线调整"},
			impact: 1.4,
		})
	}

	// Color grading
	checkWheelChip := func(name, cn string, b, a ColorWheel) {
		if math.Abs(a.Sat-b.Sat) > 0.5 || math.Abs(a.Luma-b.Luma) > 0.5 || (a.Sat > 0.5 && math.Abs(a.Hue-b.Hue) > 1) {
			imp := math.Max(math.Abs(a.Sat-b.Sat)/22.0, math.Abs(a.Luma-b.Luma)/25.0)
			if imp < 0.4 {
				imp = 0.4
			}
			items = append(items, rankedChip{
				chip: DiffChip{
					Section: "color_grading",
					Field:   "color_grading." + name,
					OldVal:  fmt.Sprintf("%.0f°/%.0f", b.Hue, b.Sat),
					NewVal:  fmt.Sprintf("%.0f°/%.0f", a.Hue, a.Sat),
					Label:   fmt.Sprintf("%s色轮 %.0f°/%.0f", cn, a.Hue, a.Sat),
				},
				impact: imp,
			})
		}
	}
	checkWheelChip("shadows", "阴影", before.ColorGrading.Shadows, after.ColorGrading.Shadows)
	checkWheelChip("midtones", "中间调", before.ColorGrading.Midtones, after.ColorGrading.Midtones)
	checkWheelChip("highlights", "高光", before.ColorGrading.Highlights, after.ColorGrading.Highlights)

	// HSL bands
	checkHSLChip := func(name, cn string, b, a HSLBand) {
		dh := math.Abs(a.H - b.H)
		ds := math.Abs(a.S - b.S)
		dl := math.Abs(a.L - b.L)
		maxD := math.Max(dh, math.Max(ds, dl))
		if maxD > 0.5 {
			items = append(items, rankedChip{
				chip: DiffChip{
					Section: "hsl",
					Field:   "hsl." + name,
					OldVal:  map[string]float64{"h": round2(b.H), "s": round2(b.S), "l": round2(b.L)},
					NewVal:  map[string]float64{"h": round2(a.H), "s": round2(a.S), "l": round2(a.L)},
					Label:   fmt.Sprintf("HSL %s (%+.0f/%+.0f/%+.0f)", cn, a.H, a.S, a.L),
				},
				impact: maxD / 30.0,
			})
		}
	}
	checkHSLChip("red", "红", before.HSL.Red, after.HSL.Red)
	checkHSLChip("orange", "橙", before.HSL.Orange, after.HSL.Orange)
	checkHSLChip("yellow", "黄", before.HSL.Yellow, after.HSL.Yellow)
	checkHSLChip("green", "绿", before.HSL.Green, after.HSL.Green)
	checkHSLChip("aqua", "青", before.HSL.Aqua, after.HSL.Aqua)
	checkHSLChip("blue", "蓝", before.HSL.Blue, after.HSL.Blue)
	checkHSLChip("purple", "紫", before.HSL.Purple, after.HSL.Purple)
	checkHSLChip("magenta", "洋红", before.HSL.Magenta, after.HSL.Magenta)

	// Local Ops (aggregated per layer/region with region tag for mask hover preview)
	beforeLoc := mapLocalOps(before.LocalOps)
	afterLoc := mapLocalOps(after.LocalOps)
	for k, aOp := range afterLoc {
		bOp, existed := beforeLoc[k]
		if existed && reflect.DeepEqual(bOp, aOp) {
			continue
		}
		region := aOp.Target.Region
		title := aOp.Name
		if title == "" {
			title = regionDisplayName(region)
		}
		if title == "" {
			title = aOp.ID
		}
		var parts []string
		imp := 0.8
		if math.Abs(aOp.Adjust.Exposure-bOp.Adjust.Exposure) > 0.02 || (!existed && math.Abs(aOp.Adjust.Exposure) > 0.02) {
			parts = append(parts, fmt.Sprintf("曝光 %+.2f", aOp.Adjust.Exposure))
			imp = math.Max(imp, math.Abs(aOp.Adjust.Exposure)/0.35)
		}
		if math.Abs(aOp.Adjust.Highlights-bOp.Adjust.Highlights) > 1 {
			parts = append(parts, fmt.Sprintf("高光 %+.0f", aOp.Adjust.Highlights))
			imp = math.Max(imp, math.Abs(aOp.Adjust.Highlights)/25)
		}
		if math.Abs(aOp.Adjust.Shadows-bOp.Adjust.Shadows) > 1 {
			parts = append(parts, fmt.Sprintf("阴影 %+.0f", aOp.Adjust.Shadows))
			imp = math.Max(imp, math.Abs(aOp.Adjust.Shadows)/25)
		}
		if math.Abs(aOp.Adjust.Temp-bOp.Adjust.Temp) > 1 {
			parts = append(parts, fmt.Sprintf("色温 %+.0f", aOp.Adjust.Temp))
		}
		if math.Abs(aOp.Adjust.Saturation-bOp.Adjust.Saturation) > 1 {
			parts = append(parts, fmt.Sprintf("饱和 %+.0f", aOp.Adjust.Saturation))
		}
		if math.Abs(aOp.Adjust.Clarity-bOp.Adjust.Clarity) > 1 {
			parts = append(parts, fmt.Sprintf("清晰 %+.0f", aOp.Adjust.Clarity))
		}
		label := title
		if len(parts) > 0 {
			label = title + " " + strings.Join(parts, " ")
		}
		items = append(items, rankedChip{
			chip: DiffChip{
				Section: "local_ops",
				Field:   "local_ops." + aOp.ID,
				Region:  region,
				OldVal:  bOp.Adjust,
				NewVal:  aOp.Adjust,
				Label:   label,
			},
			impact: imp + 0.35,
		})
	}
	for k, bOp := range beforeLoc {
		if _, exists := afterLoc[k]; !exists {
			items = append(items, rankedChip{
				chip: DiffChip{
					Section: "local_ops",
					Field:   "local_ops." + bOp.ID,
					Region:  bOp.Target.Region,
					OldVal:  bOp.Name,
					NewVal:  "removed",
					Label:   "移除局部 " + bOp.Name,
				},
				impact: 1.0,
			})
		}
	}

	// Detail & Grain
	addFloat("detail", "detail.sharpness", "锐化 %s%.0f (%.0f)", before.Detail.Sharpness, after.Detail.Sharpness, 40)
	addFloat("detail", "detail.denoise_luma", "明度降噪 %s%.0f (%.0f)", before.Detail.DenoiseLuma, after.Detail.DenoiseLuma, 35)
	addFloat("grain", "grain.amount", "颗粒 %s%.0f (%.0f)", before.Grain.Amount, after.Grain.Amount, 30)

	// Geometry
	if math.Abs(after.Geometry.Angle-before.Geometry.Angle) > 0.05 {
		addFloat("geometry", "geometry.angle", "旋转 %s%.1f° (%.1f°)", before.Geometry.Angle, after.Geometry.Angle, 3.0)
	}
	if after.Geometry.Rotate90 != before.Geometry.Rotate90 {
		items = append(items, rankedChip{
			chip:   DiffChip{Section: "geometry", Field: "geometry.rotate_90", OldVal: before.Geometry.Rotate90, NewVal: after.Geometry.Rotate90, Label: fmt.Sprintf("旋转 %d°", after.Geometry.Rotate90)},
			impact: 1.2,
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if math.Abs(items[i].impact-items[j].impact) > 1e-6 {
			return items[i].impact > items[j].impact
		}
		return items[i].chip.Field < items[j].chip.Field
	})

	chips := make([]DiffChip, len(items))
	for i, it := range items {
		c := it.chip
		c.ImpactRank = i + 1
		chips[i] = c
	}
	return chips
}

func strPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func regionDisplayName(r string) string {
	switch r {
	case "sky":
		return "天空"
	case "skin":
		return "肤色"
	case "subject":
		return "主体"
	case "foliage":
		return "绿植"
	case "background":
		return "背景"
	case "highlights_zone":
		return "高光区"
	case "shadows_zone":
		return "暗部区"
	default:
		return r
	}
}

func lookDisplayName(id string) string {
	names := map[string]string{
		"fuji_classic_chrome":   "富士经典正片",
		"fuji_classic_neg":      "富士经典负片",
		"kodak_portra_400":      "柯达 Portra 400",
		"kodak_gold_200":        "柯达金 200",
		"japanese_airy":         "日系空气清透",
		"cinematic_teal_orange": "电影青橙",
		"nordic_muted":          "北欧极简低饱",
		"editorial_clean":       "商业杂志净透",
		"moody_emerald":         "深邃森系暗调",
		"leica_monochrome":      "徕卡高反差黑白",
	}
	if n, ok := names[id]; ok {
		return n
	}
	return id
}
