package recipe

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
)

// EditRecipe v2 strictly mirrors CONTRACTS.md Section 1.
type EditRecipe struct {
	Version      int          `json:"version"`
	Geometry     Geometry     `json:"geometry"`
	WB           WhiteBalance `json:"wb"`
	Tone         Tone         `json:"tone"`
	Presence     Presence     `json:"presence"`
	Curve        Curve        `json:"curve"`
	ColorGrading ColorGrading `json:"color_grading"`
	HSL          HSL          `json:"hsl"`
	Color        Color        `json:"color"`
	LocalOps     []LocalOp    `json:"local_ops"`
	Look         Look         `json:"look"`
	Detail       Detail       `json:"detail"`
	Grain        Grain        `json:"grain"`
}

type Geometry struct {
	Crop         Crop    `json:"crop"`
	Angle        float64 `json:"angle"`
	Rotate90     int     `json:"rotate_90"`
	FlipH        bool    `json:"flip_h"`
	FlipV        bool    `json:"flip_v"`
	AspectPreset *string `json:"aspect_preset"`
}

type Crop struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type WhiteBalance struct {
	Mode string  `json:"mode"`
	Temp float64 `json:"temp"`
	Tint float64 `json:"tint"`
}

type Tone struct {
	Exposure   float64 `json:"exposure"`
	Contrast   float64 `json:"contrast"`
	Highlights float64 `json:"highlights"`
	Shadows    float64 `json:"shadows"`
	Whites     float64 `json:"whites"`
	Blacks     float64 `json:"blacks"`
}

type Presence struct {
	Dehaze  float64 `json:"dehaze"`
	Clarity float64 `json:"clarity"`
}

type Curve struct {
	RGB   [][2]float64 `json:"rgb"`
	Red   [][2]float64 `json:"red"`
	Green [][2]float64 `json:"green"`
	Blue  [][2]float64 `json:"blue"`
}

type ColorGrading struct {
	Shadows    ColorWheel `json:"shadows"`
	Midtones   ColorWheel `json:"midtones"`
	Highlights ColorWheel `json:"highlights"`
	Balance    float64    `json:"balance"`
	Blending   float64    `json:"blending"`
}

type ColorWheel struct {
	Hue  float64 `json:"hue"`
	Sat  float64 `json:"sat"`
	Luma float64 `json:"luma"`
}

type HSL struct {
	Red     HSLBand `json:"red"`
	Orange  HSLBand `json:"orange"`
	Yellow  HSLBand `json:"yellow"`
	Green   HSLBand `json:"green"`
	Aqua    HSLBand `json:"aqua"`
	Blue    HSLBand `json:"blue"`
	Purple  HSLBand `json:"purple"`
	Magenta HSLBand `json:"magenta"`
}

type HSLBand struct {
	H float64 `json:"h"`
	S float64 `json:"s"`
	L float64 `json:"l"`
}

type Color struct {
	Vibrance   float64 `json:"vibrance"`
	Saturation float64 `json:"saturation"`
}

type LocalOp struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Enabled bool        `json:"enabled"`
	Opacity float64     `json:"opacity"`
	Invert  bool        `json:"invert"`
	Target  LocalTarget `json:"target"`
	Adjust  LocalAdjust `json:"adjust"`
}

type LocalTarget struct {
	Kind           string  `json:"kind"`
	Region         string  `json:"region,omitempty"`
	SubtractRegion *string `json:"subtract_region,omitempty"`
	Feather        float64 `json:"feather,omitempty"`
	// radial
	CX       float64 `json:"cx,omitempty"`
	CY       float64 `json:"cy,omitempty"`
	RX       float64 `json:"rx,omitempty"`
	RY       float64 `json:"ry,omitempty"`
	Rotation float64 `json:"rotation,omitempty"`
	// linear
	X0 float64 `json:"x0,omitempty"`
	Y0 float64 `json:"y0,omitempty"`
	X1 float64 `json:"x1,omitempty"`
	Y1 float64 `json:"y1,omitempty"`
	// luma_range
	Min float64 `json:"min,omitempty"`
	Max float64 `json:"max,omitempty"`
	// color_range
	Hue      float64 `json:"hue,omitempty"`
	HueWidth float64 `json:"hue_width,omitempty"`
	MinSat   float64 `json:"min_sat,omitempty"`
}

// MarshalJSON emits only the exact fields for LocalTarget.Kind so Rust's tagged
// serde enum LocalTarget deserializes cleanly even when coordinates equal 0.0.
func (t LocalTarget) MarshalJSON() ([]byte, error) {
	switch t.Kind {
	case "radial":
		return json.Marshal(struct {
			Kind     string  `json:"kind"`
			CX       float64 `json:"cx"`
			CY       float64 `json:"cy"`
			RX       float64 `json:"rx"`
			RY       float64 `json:"ry"`
			Rotation float64 `json:"rotation"`
			Feather  float64 `json:"feather"`
		}{"radial", t.CX, t.CY, t.RX, t.RY, t.Rotation, t.Feather})
	case "linear":
		return json.Marshal(struct {
			Kind string  `json:"kind"`
			X0   float64 `json:"x0"`
			Y0   float64 `json:"y0"`
			X1   float64 `json:"x1"`
			Y1   float64 `json:"y1"`
		}{"linear", t.X0, t.Y0, t.X1, t.Y1})
	case "luma_range":
		return json.Marshal(struct {
			Kind    string  `json:"kind"`
			Min     float64 `json:"min"`
			Max     float64 `json:"max"`
			Feather float64 `json:"feather"`
		}{"luma_range", t.Min, t.Max, t.Feather})
	case "color_range":
		return json.Marshal(struct {
			Kind     string  `json:"kind"`
			Hue      float64 `json:"hue"`
			HueWidth float64 `json:"hue_width"`
			MinSat   float64 `json:"min_sat"`
			Feather  float64 `json:"feather"`
		}{"color_range", t.Hue, t.HueWidth, t.MinSat, t.Feather})
	default:
		return json.Marshal(struct {
			Kind           string  `json:"kind"`
			Region         string  `json:"region"`
			SubtractRegion *string `json:"subtract_region,omitempty"`
			Feather        float64 `json:"feather"`
		}{"region", t.Region, t.SubtractRegion, t.Feather})
	}
}

type LocalAdjust struct {
	Exposure   float64 `json:"exposure"`
	Contrast   float64 `json:"contrast"`
	Highlights float64 `json:"highlights"`
	Shadows    float64 `json:"shadows"`
	Temp       float64 `json:"temp"`
	Tint       float64 `json:"tint"`
	Saturation float64 `json:"saturation"`
	Clarity    float64 `json:"clarity"`
}

type Look struct {
	LookID   *string `json:"look_id"`
	Strength float64 `json:"strength"`
}

type Detail struct {
	Sharpness     float64 `json:"sharpness"`
	SharpnessMask float64 `json:"sharpness_mask"`
	DenoiseLuma   float64 `json:"denoise_luma"`
	DenoiseChroma float64 `json:"denoise_chroma"`
}

type Grain struct {
	Amount    float64 `json:"amount"`
	Size      float64 `json:"size"`
	Roughness float64 `json:"roughness"`
}

// DiffChip describes a human-readable, interactive parameter change chip for the darkroom UI.
type DiffChip struct {
	Section    string `json:"section"`
	Field      string `json:"field"`
	Region     string `json:"region,omitempty"`
	OldVal     any    `json:"old_val"`
	NewVal     any    `json:"new_val"`
	ImpactRank int    `json:"impact_rank"`
	Label      string `json:"label"`
}

// Default returns the identity EditRecipe v2 matching CONTRACTS.md defaults.
func Default() EditRecipe {
	return EditRecipe{
		Version: 2,
		Geometry: Geometry{
			Crop: Crop{X: 0, Y: 0, Width: 1, Height: 1},
		},
		WB: WhiteBalance{
			Mode: "as_shot",
			Temp: 5500.0,
			Tint: 0.0,
		},
		Curve: Curve{
			RGB:   [][2]float64{},
			Red:   [][2]float64{},
			Green: [][2]float64{},
			Blue:  [][2]float64{},
		},
		ColorGrading: ColorGrading{
			Blending: 50.0,
		},
		LocalOps: []LocalOp{},
		Look: Look{
			LookID:   nil,
			Strength: 100.0,
		},
		Grain: Grain{
			Amount:    0.0,
			Size:      25.0,
			Roughness: 50.0,
		},
	}
}

// Clone returns a deep copy of the EditRecipe.
func (r EditRecipe) Clone() EditRecipe {
	out := r
	if r.Geometry.AspectPreset != nil {
		s := *r.Geometry.AspectPreset
		out.Geometry.AspectPreset = &s
	}
	if r.Look.LookID != nil {
		s := *r.Look.LookID
		out.Look.LookID = &s
	}
	out.Curve.RGB = cloneCurve(r.Curve.RGB)
	out.Curve.Red = cloneCurve(r.Curve.Red)
	out.Curve.Green = cloneCurve(r.Curve.Green)
	out.Curve.Blue = cloneCurve(r.Curve.Blue)
	out.LocalOps = make([]LocalOp, len(r.LocalOps))
	for i, op := range r.LocalOps {
		cp := op
		if op.Target.SubtractRegion != nil {
			s := *op.Target.SubtractRegion
			cp.Target.SubtractRegion = &s
		}
		out.LocalOps[i] = cp
	}
	return out
}

func cloneCurve(pts [][2]float64) [][2]float64 {
	if len(pts) == 0 {
		return [][2]float64{}
	}
	out := make([][2]float64, len(pts))
	copy(out, pts)
	return out
}

// UnmarshalJSON decodes sparse or full EditRecipe v2 payloads on top of Default()
// so omitted sections (such as identity geometry/crop from Rust RPCs) always retain valid defaults.
func (r *EditRecipe) UnmarshalJSON(data []byte) error {
	type editRecipeAlias EditRecipe
	def := editRecipeAlias(Default())
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		*r = EditRecipe(def)
		return nil
	}
	if err := json.Unmarshal(data, &def); err != nil {
		return err
	}
	res := EditRecipe(def)
	res.NormalizeAndClamp()
	*r = res
	return nil
}

// Parse unmarshals JSON on top of Default() so omitted fields retain identity defaults.
func Parse(data []byte) (EditRecipe, error) {
	r := Default()
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return r, nil
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	r.NormalizeAndClamp()
	return r, nil
}

// IsIdentity returns true if the recipe equals the default identity recipe within epsilon.
func (r EditRecipe) IsIdentity() bool {
	return len(ComputeDiffChips(Default(), r)) == 0
}

// NormalizeAndClamp enforces every range invariant in CONTRACTS.md and returns clamped field paths.
func (r *EditRecipe) NormalizeAndClamp() []string {
	var clamped []string
	clamp := func(field string, v *float64, lo, hi float64) {
		if math.IsNaN(*v) || math.IsInf(*v, 0) {
			*v = lo
			clamped = append(clamped, field)
			return
		}
		if *v < lo {
			*v = lo
			clamped = append(clamped, field)
		} else if *v > hi {
			*v = hi
			clamped = append(clamped, field)
		}
	}

	r.Version = 2

	// Geometry
	clamp("geometry.crop.x", &r.Geometry.Crop.X, 0, 0.99)
	clamp("geometry.crop.y", &r.Geometry.Crop.Y, 0, 0.99)
	if r.Geometry.Crop.Width == 0 {
		r.Geometry.Crop.Width = 1.0 - r.Geometry.Crop.X
	}
	if r.Geometry.Crop.Height == 0 {
		r.Geometry.Crop.Height = 1.0 - r.Geometry.Crop.Y
	}
	clamp("geometry.crop.width", &r.Geometry.Crop.Width, 0.01, 1.0-r.Geometry.Crop.X)
	clamp("geometry.crop.height", &r.Geometry.Crop.Height, 0.01, 1.0-r.Geometry.Crop.Y)
	clamp("geometry.angle", &r.Geometry.Angle, -45, 45)
	rot := ((r.Geometry.Rotate90 % 360) + 360) % 360
	switch rot {
	case 0, 90, 180, 270:
		r.Geometry.Rotate90 = rot
	default:
		r.Geometry.Rotate90 = ((rot + 45) / 90 * 90) % 360
		clamped = append(clamped, "geometry.rotate_90")
	}

	// WB
	if r.WB.Mode == "" {
		r.WB.Mode = "as_shot"
	}
	if r.WB.Temp == 0 {
		r.WB.Temp = 5500.0
	}
	clamp("wb.temp", &r.WB.Temp, 2000, 20000)
	clamp("wb.tint", &r.WB.Tint, -150, 150)

	// Tone
	clamp("tone.exposure", &r.Tone.Exposure, -5, 5)
	clamp("tone.contrast", &r.Tone.Contrast, -100, 100)
	clamp("tone.highlights", &r.Tone.Highlights, -100, 100)
	clamp("tone.shadows", &r.Tone.Shadows, -100, 100)
	clamp("tone.whites", &r.Tone.Whites, -100, 100)
	clamp("tone.blacks", &r.Tone.Blacks, -100, 100)

	// Presence
	clamp("presence.dehaze", &r.Presence.Dehaze, -100, 100)
	clamp("presence.clarity", &r.Presence.Clarity, -100, 100)

	// Curves
	r.Curve.RGB = normalizeCurve("curve.rgb", r.Curve.RGB, &clamped)
	r.Curve.Red = normalizeCurve("curve.red", r.Curve.Red, &clamped)
	r.Curve.Green = normalizeCurve("curve.green", r.Curve.Green, &clamped)
	r.Curve.Blue = normalizeCurve("curve.blue", r.Curve.Blue, &clamped)

	// Color Grading
	clampWheel := func(prefix string, w *ColorWheel) {
		if w.Hue < 0 || w.Hue >= 360 {
			w.Hue = math.Mod(math.Mod(w.Hue, 360)+360, 360)
			clamped = append(clamped, prefix+".hue")
		}
		clamp(prefix+".sat", &w.Sat, 0, 100)
		clamp(prefix+".luma", &w.Luma, -100, 100)
	}
	clampWheel("color_grading.shadows", &r.ColorGrading.Shadows)
	clampWheel("color_grading.midtones", &r.ColorGrading.Midtones)
	clampWheel("color_grading.highlights", &r.ColorGrading.Highlights)
	clamp("color_grading.balance", &r.ColorGrading.Balance, -100, 100)
	clamp("color_grading.blending", &r.ColorGrading.Blending, 0, 100)

	// HSL
	clampHSL := func(prefix string, b *HSLBand) {
		clamp(prefix+".h", &b.H, -100, 100)
		clamp(prefix+".s", &b.S, -100, 100)
		clamp(prefix+".l", &b.L, -100, 100)
	}
	clampHSL("hsl.red", &r.HSL.Red)
	clampHSL("hsl.orange", &r.HSL.Orange)
	clampHSL("hsl.yellow", &r.HSL.Yellow)
	clampHSL("hsl.green", &r.HSL.Green)
	clampHSL("hsl.aqua", &r.HSL.Aqua)
	clampHSL("hsl.blue", &r.HSL.Blue)
	clampHSL("hsl.purple", &r.HSL.Purple)
	clampHSL("hsl.magenta", &r.HSL.Magenta)

	// Color
	clamp("color.vibrance", &r.Color.Vibrance, -100, 100)
	clamp("color.saturation", &r.Color.Saturation, -100, 100)

	// Local Ops (max 8)
	if r.LocalOps == nil {
		r.LocalOps = []LocalOp{}
	}
	if len(r.LocalOps) > 8 {
		r.LocalOps = r.LocalOps[:8]
		clamped = append(clamped, "local_ops")
	}
	validRegions := map[string]bool{
		"sky": true, "skin": true, "subject": true, "foliage": true,
		"background": true, "highlights_zone": true, "shadows_zone": true,
	}
	for i := range r.LocalOps {
		op := &r.LocalOps[i]
		p := "local_ops." + op.ID
		clamp(p+".opacity", &op.Opacity, 0, 100)
		switch op.Target.Kind {
		case "region":
			if !validRegions[op.Target.Region] {
				op.Target.Region = "subject"
				clamped = append(clamped, p+".target.region")
			}
			if op.Target.SubtractRegion != nil && !validRegions[*op.Target.SubtractRegion] {
				op.Target.SubtractRegion = nil
				clamped = append(clamped, p+".target.subtract_region")
			}
			clamp(p+".target.feather", &op.Target.Feather, 0, 1)
		case "radial":
			clamp(p+".target.cx", &op.Target.CX, -0.5, 1.5)
			clamp(p+".target.cy", &op.Target.CY, -0.5, 1.5)
			clamp(p+".target.rx", &op.Target.RX, 0.01, 2.0)
			clamp(p+".target.ry", &op.Target.RY, 0.01, 2.0)
			clamp(p+".target.rotation", &op.Target.Rotation, -180, 180)
			clamp(p+".target.feather", &op.Target.Feather, 0, 100)
		case "linear":
			clamp(p+".target.x0", &op.Target.X0, -1, 2)
			clamp(p+".target.y0", &op.Target.Y0, -1, 2)
			clamp(p+".target.x1", &op.Target.X1, -1, 2)
			clamp(p+".target.y1", &op.Target.Y1, -1, 2)
		case "luma_range":
			clamp(p+".target.min", &op.Target.Min, 0, 1)
			clamp(p+".target.max", &op.Target.Max, 0, 1)
			if op.Target.Max < op.Target.Min {
				op.Target.Max = op.Target.Min
				clamped = append(clamped, p+".target.max")
			}
			clamp(p+".target.feather", &op.Target.Feather, 0, 0.5)
		case "color_range":
			if op.Target.Hue < 0 || op.Target.Hue >= 360 {
				op.Target.Hue = math.Mod(math.Mod(op.Target.Hue, 360)+360, 360)
				clamped = append(clamped, p+".target.hue")
			}
			clamp(p+".target.hue_width", &op.Target.HueWidth, 5, 180)
			clamp(p+".target.min_sat", &op.Target.MinSat, 0, 1)
			clamp(p+".target.feather", &op.Target.Feather, 0, 1)
		default:
			op.Target.Kind = "region"
			if !validRegions[op.Target.Region] {
				op.Target.Region = "subject"
			}
			clamp(p+".target.feather", &op.Target.Feather, 0, 1)
		}
		clamp(p+".adjust.exposure", &op.Adjust.Exposure, -4, 4)
		clamp(p+".adjust.contrast", &op.Adjust.Contrast, -100, 100)
		clamp(p+".adjust.highlights", &op.Adjust.Highlights, -100, 100)
		clamp(p+".adjust.shadows", &op.Adjust.Shadows, -100, 100)
		clamp(p+".adjust.temp", &op.Adjust.Temp, -100, 100)
		clamp(p+".adjust.tint", &op.Adjust.Tint, -100, 100)
		clamp(p+".adjust.saturation", &op.Adjust.Saturation, -100, 100)
		clamp(p+".adjust.clarity", &op.Adjust.Clarity, -100, 100)
	}

	// Look
	if r.Look.LookID != nil && strings.TrimSpace(*r.Look.LookID) == "" {
		r.Look.LookID = nil
	}
	clamp("look.strength", &r.Look.Strength, 0, 100)

	// Detail
	clamp("detail.sharpness", &r.Detail.Sharpness, 0, 100)
	clamp("detail.sharpness_mask", &r.Detail.SharpnessMask, 0, 100)
	clamp("detail.denoise_luma", &r.Detail.DenoiseLuma, 0, 100)
	clamp("detail.denoise_chroma", &r.Detail.DenoiseChroma, 0, 100)

	// Grain
	clamp("grain.amount", &r.Grain.Amount, 0, 100)
	clamp("grain.size", &r.Grain.Size, 10, 100)
	clamp("grain.roughness", &r.Grain.Roughness, 0, 100)

	sort.Strings(clamped)
	return dedupeStrings(clamped)
}

func normalizeCurve(field string, pts [][2]float64, clamped *[]string) [][2]float64 {
	if len(pts) == 0 {
		return [][2]float64{}
	}
	if len(pts) < 2 {
		*clamped = append(*clamped, field)
		return [][2]float64{}
	}
	if len(pts) > 16 {
		pts = pts[:16]
		*clamped = append(*clamped, field)
	}
	out := make([][2]float64, len(pts))
	copy(out, pts)
	for i := range out {
		for axis := 0; axis < 2; axis++ {
			if out[i][axis] < 0 {
				out[i][axis] = 0
				*clamped = append(*clamped, field)
			} else if out[i][axis] > 1 {
				out[i][axis] = 1
				*clamped = append(*clamped, field)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	// Ensure strictly increasing X
	dedup := make([][2]float64, 0, len(out))
	for _, pt := range out {
		if len(dedup) > 0 && pt[0] <= dedup[len(dedup)-1][0]+1e-4 {
			*clamped = append(*clamped, field)
			continue
		}
		dedup = append(dedup, pt)
	}
	if len(dedup) < 2 {
		*clamped = append(*clamped, field)
		return [][2]float64{}
	}
	return dedup
}

func dedupeStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	out := make([]string, 0, len(in))
	prev := ""
	for i, s := range in {
		if i == 0 || s != prev {
			out = append(out, s)
			prev = s
		}
	}
	return out
}
