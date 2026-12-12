package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"kroma/server/internal/recipe"
)

// FakeEngine is a pure-Go deterministic Engine implementation for unit/integration tests
// and dry-run benchmarks without requiring a compiled Rust kroma-engine binary.
type FakeEngine struct {
	mu                sync.Mutex
	RenderSandboxHook func(ctx context.Context, p RenderSandboxParams) (*RenderSandboxResult, error)
	ForceFailVerdict  bool
	SandboxCalls      int
	LastSandboxParams RenderSandboxParams
	Looks             []LookInfo
}

func NewFakeEngine() *FakeEngine {
	return &FakeEngine{Looks: BuiltinLooks()}
}

func (f *FakeEngine) HealthCheck(ctx context.Context) error { return ctx.Err() }
func (f *FakeEngine) Close() error                          { return nil }

func (f *FakeEngine) Ping(ctx context.Context) (*PingResult, error) {
	return &PingResult{Version: "0.1.0-fake", LooksCount: len(f.Looks)}, nil
}

func (f *FakeEngine) PrepareAsset(ctx context.Context, p PrepareAssetParams) (*PrepareAssetResult, error) {
	w, h := 1280, 854
	if b, err := os.ReadFile(p.SrcPath); err == nil {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			w, h = cfg.Width, cfg.Height
		}
	}
	if w > 16384 || h > 16384 || int64(w)*int64(h) > 80_000_000 {
		return nil, &RPCError{Code: "E_LIMIT", Message: "image exceeds 16384px / 80MP limit"}
	}
	if err := writeSyntheticJPEG(p.WorkOutPath, min(w, 2048), min(h, 2048), 0); err != nil {
		return nil, err
	}
	if err := writeSyntheticJPEG(p.ThumbOutPath, min(w, 512), min(h, 512), 0); err != nil {
		return nil, err
	}
	if err := writeSyntheticJPEG(p.AIProxyOutPath, min(w, 1024), min(h, 1024), 0); err != nil {
		return nil, err
	}
	return &PrepareAssetResult{
		Width:      w,
		Height:     h,
		WorkWidth:  min(w, 2048),
		WorkHeight: min(h, 2048),
		ColorSpace: "srgb",
		Exif:       OpticalExif{Make: "Kroma", Model: "VirtualCam", ISO: 200, Orientation: 1},
		Analysis:   defaultFakeAnalysis(),
	}, nil
}

func (f *FakeEngine) ExtractRegions(ctx context.Context, p ExtractRegionsParams) (*ExtractRegionsResult, error) {
	if err := os.MkdirAll(p.MasksDir, 0o700); err != nil {
		return nil, err
	}
	regions := []RegionStat{
		{ID: "sky", AreaPct: 28.5, Confidence: 0.91, MeanLuma: 0.72, ClipPct: 1.2, HueDeg: 215, Chroma: 0.08, WBBias: -4.2},
		{ID: "skin", AreaPct: 14.2, Confidence: 0.87, MeanLuma: 0.56, ClipPct: 0.0, HueDeg: 42, Chroma: 0.065, WBBias: 3.1},
		{ID: "subject", AreaPct: 36.0, Confidence: 0.84, MeanLuma: 0.44, ClipPct: 0.1, HueDeg: 38, Chroma: 0.07, WBBias: 1.5},
		{ID: "foliage", AreaPct: 16.4, Confidence: 0.82, MeanLuma: 0.34, ClipPct: 0.0, HueDeg: 132, Chroma: 0.09, WBBias: -1.0},
		{ID: "background", AreaPct: 64.0, Confidence: 0.84, MeanLuma: 0.52, ClipPct: 0.8, HueDeg: 195, Chroma: 0.06, WBBias: -2.0},
		{ID: "highlights_zone", AreaPct: 22.0, Confidence: 0.96, MeanLuma: 0.83, ClipPct: 1.4, HueDeg: 55, Chroma: 0.04, WBBias: 0.5},
		{ID: "shadows_zone", AreaPct: 24.0, Confidence: 0.96, MeanLuma: 0.14, ClipPct: 0.0, HueDeg: 220, Chroma: 0.03, WBBias: -1.2},
	}
	for i := range regions {
		mp := filepath.Join(p.MasksDir, regions[i].ID+".png")
		if err := writeGrayMaskPNG(mp, 64, 64, uint8(100+i*20)); err != nil {
			return nil, err
		}
		regions[i].MaskPath = mp
	}
	return &ExtractRegionsResult{Regions: regions}, nil
}

func (f *FakeEngine) Analyze(ctx context.Context, p AnalyzeParams) (*AnalyzeResult, error) {
	return &AnalyzeResult{Analysis: defaultFakeAnalysis()}, nil
}

func (f *FakeEngine) SolveBaseline(ctx context.Context, p SolveBaselineParams) (*SolveBaselineResult, error) {
	scale := p.Strength / 100.0
	if scale <= 0 {
		scale = 0.7
	}
	r := recipe.Default()
	r.WB.Mode = "custom"
	r.WB.Temp = 5400
	r.Tone.Exposure = round2(0.25 * scale)
	r.Tone.Highlights = round2(-18 * scale)
	r.Tone.Shadows = round2(22 * scale)
	r.Tone.Contrast = round2(10 * scale)
	r.Color.Vibrance = round2(12 * scale)
	if p.Style == "vivid" {
		r.Color.Vibrance = round2(24 * scale)
		r.Presence.Clarity = round2(14 * scale)
	} else if p.Style == "portrait" {
		r.Tone.Contrast = round2(6 * scale)
		r.Tone.Shadows = round2(28 * scale)
	}
	return &SolveBaselineResult{
		Recipe:         r,
		AppliedActions: []string{"auto_wb_neutralize", "highlight_recovery", "shadow_lift"},
		Analysis:       defaultFakeAnalysis(),
	}, nil
}

func (f *FakeEngine) ListLooks(ctx context.Context) (*ListLooksResult, error) {
	return &ListLooksResult{Looks: append([]LookInfo(nil), f.Looks...)}, nil
}

func (f *FakeEngine) ExportLookTexture(ctx context.Context, p ExportLookTextureParams) (*ExportLookTextureResult, error) {
	const size = 17
	buf := bytes.NewBuffer(make([]byte, 0, size*size*size*4*4))
	for b := 0; b < size; b++ {
		for g := 0; g < size; g++ {
			for r := 0; r < size; r++ {
				rf := float32(r) / float32(size-1)
				gf := float32(g) / float32(size-1)
				bf := float32(b) / float32(size-1)
				if p.LookID == "leica_monochrome" {
					l := 0.2126*rf + 0.7152*gf + 0.0722*bf
					rf, gf, bf = l, l, l
				}
				_ = binary.Write(buf, binary.LittleEndian, [4]float32{rf, gf, bf, 1.0})
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(p.OutBinPath), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p.OutBinPath, buf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	return &ExportLookTextureResult{
		Size:      size,
		Format:    "rgba32f_flat",
		DomainMin: [3]float32{0, 0, 0},
		DomainMax: [3]float32{1, 1, 1},
	}, nil
}

func (f *FakeEngine) ValidateCube(ctx context.Context, p ValidateCubeParams) (*ValidateCubeResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Stat(p.CubePath)
	if err != nil {
		return nil, &RPCError{Code: "E_IO", Message: "unable to stat cube file: " + err.Error()}
	}
	if info.Size() > 4<<20 {
		return nil, &RPCError{Code: "E_LIMIT", Message: ".cube file exceeds 4MB limit"}
	}
	file, err := os.Open(p.CubePath)
	if err != nil {
		return nil, &RPCError{Code: "E_IO", Message: "unable to open cube file: " + err.Error()}
	}
	defer file.Close()

	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 4096), 256*1024)
	lutSize := 0
	triplets := 0
	title := ""
	domainMin := [3]float32{0, 0, 0}
	domainMax := [3]float32{1, 1, 1}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "TITLE":
			rest := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
			title = strings.Trim(rest, `"`)
		case "LUT_3D_SIZE":
			if len(fields) != 2 {
				return nil, &RPCError{Code: "E_INVALID", Message: "malformed LUT_3D_SIZE directive"}
			}
			n, perr := strconv.Atoi(fields[1])
			if perr != nil || (n != 17 && n != 33 && n != 65) {
				return nil, &RPCError{Code: "E_INVALID", Message: fmt.Sprintf("unsupported LUT_3D_SIZE %q: only {17, 33, 65} allowed", fields[1])}
			}
			lutSize = n
		case "DOMAIN_MIN":
			if len(fields) != 4 {
				return nil, &RPCError{Code: "E_INVALID", Message: "malformed DOMAIN_MIN directive"}
			}
			for i := 0; i < 3; i++ {
				v, perr := strconv.ParseFloat(fields[i+1], 64)
				if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, &RPCError{Code: "E_INVALID", Message: "invalid DOMAIN_MIN value"}
				}
				domainMin[i] = float32(v)
			}
		case "DOMAIN_MAX":
			if len(fields) != 4 {
				return nil, &RPCError{Code: "E_INVALID", Message: "malformed DOMAIN_MAX directive"}
			}
			for i := 0; i < 3; i++ {
				v, perr := strconv.ParseFloat(fields[i+1], 64)
				if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, &RPCError{Code: "E_INVALID", Message: "invalid DOMAIN_MAX value"}
				}
				domainMax[i] = float32(v)
			}
		case "LUT_1D_SIZE":
			return nil, &RPCError{Code: "E_INVALID", Message: "1D LUTs are not supported; expected 3D .cube LUT"}
		default:
			if len(fields) != 3 {
				return nil, &RPCError{Code: "E_INVALID", Message: "invalid .cube data row"}
			}
			for i := 0; i < 3; i++ {
				v, perr := strconv.ParseFloat(fields[i], 64)
				if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, &RPCError{Code: "E_INVALID", Message: "non-finite .cube triplet value"}
				}
			}
			triplets++
		}
	}
	if err := sc.Err(); err != nil {
		return nil, &RPCError{Code: "E_IO", Message: "failed reading .cube file: " + err.Error()}
	}
	if lutSize == 0 {
		return nil, &RPCError{Code: "E_INVALID", Message: "missing LUT_3D_SIZE header in .cube file"}
	}
	for i := 0; i < 3; i++ {
		if domainMax[i] <= domainMin[i] {
			return nil, &RPCError{Code: "E_INVALID", Message: "DOMAIN_MAX must be greater than DOMAIN_MIN"}
		}
	}
	expected := lutSize * lutSize * lutSize
	if triplets != expected {
		return nil, &RPCError{Code: "E_INVALID", Message: fmt.Sprintf(".cube LUT has %d entries, expected %d (%d^3)", triplets, expected, lutSize)}
	}
	return &ValidateCubeResult{
		Size:      lutSize,
		DomainMin: domainMin,
		DomainMax: domainMax,
		Title:     title,
	}, nil
}

func (f *FakeEngine) ExtractStyleRef(ctx context.Context, p ExtractStyleRefParams) (*ExtractStyleRefResult, error) {
	return &ExtractStyleRefResult{
		Signature: StyleSignature{
			BlackLift:           0.04,
			WhitePoint:          0.95,
			MidLuma:             0.48,
			ContrastIQR:         0.38,
			MeanChroma:          0.075,
			ChromaP90:           0.11,
			DominantNonSkinHues: []DominantHue{{HueDeg: 208, Weight: 0.65}},
			GrainLevel:          12,
			IsMonochrome:        false,
			RecommendedLookIDs:  []string{"fuji_classic_neg", "cinematic_teal_orange", "kodak_portra_400"},
		},
	}, nil
}

func (f *FakeEngine) FitReferenceTransfer(ctx context.Context, p FitReferenceTransferParams) (*FitReferenceTransferResult, error) {
	strength := p.Strength
	if strength > 65 {
		strength = 65
	}
	scale := strength / 65.0
	r := recipe.Default()
	lookID := "fuji_classic_neg"
	r.Look.LookID = &lookID
	r.Look.Strength = round2(55 * scale)
	r.Tone.Contrast = round2(14 * scale)
	r.Tone.Highlights = round2(-15 * scale)
	r.Tone.Shadows = round2(12 * scale)
	r.ColorGrading.Shadows = recipe.ColorWheel{Hue: 205, Sat: round2(18 * scale), Luma: -4}
	r.ColorGrading.Highlights = recipe.ColorWheel{Hue: 42, Sat: round2(12 * scale), Luma: 2}
	critic := evaluateFakeCritic(r, nil, p.ProtectSkin)
	return &FitReferenceTransferResult{
		Recipe: r,
		Signature: StyleSignature{
			BlackLift:           0.03,
			WhitePoint:          0.96,
			MidLuma:             0.48,
			ContrastIQR:         0.38,
			MeanChroma:          0.075,
			ChromaP90:           0.11,
			DominantNonSkinHues: []DominantHue{{HueDeg: 205, Weight: 0.6}},
			RecommendedLookIDs:  []string{"fuji_classic_neg", "cinematic_teal_orange"},
		},
		Critic: critic,
	}, nil
}

func (f *FakeEngine) RenderSandbox(ctx context.Context, p RenderSandboxParams) (*RenderSandboxResult, error) {
	f.mu.Lock()
	f.SandboxCalls++
	f.LastSandboxParams = p
	hook := f.RenderSandboxHook
	forceFail := f.ForceFailVerdict
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, p)
	}
	w, h := 640, 427
	if p.CompareMode == "before_after" {
		w = 1024
	} else if p.CompareMode == "triptych" {
		w = 1280
	}
	if p.OutPath != "" {
		if err := writeSyntheticJPEG(p.OutPath, w, h, p.Recipe.Tone.Exposure); err != nil {
			return nil, err
		}
	}
	critic := evaluateFakeCritic(p.Recipe, p.Exemptions, true)
	if forceFail {
		critic.Verdict = "FAIL"
		critic.Score = 32
		critic.Checks = append(critic.Checks, CriticCheck{
			ID: "highlight_clip", Status: "FAIL", BeforeValue: 0.5, Value: 14.2, Delta: 13.7,
			Message: "forced critic fail for test",
		})
	}
	return &RenderSandboxResult{
		Width:    w,
		Height:   h,
		Critic:   critic,
		RenderMs: 14,
		RegionAfterStats: []RegionStat{
			{ID: "sky", AreaPct: 28.5, Confidence: 0.91, MeanLuma: clamp01(0.72 + p.Recipe.Tone.Exposure*0.12), ClipPct: 0.6, HueDeg: 214, Chroma: 0.08},
			{ID: "skin", AreaPct: 14.2, Confidence: 0.87, MeanLuma: clamp01(0.56 + p.Recipe.Tone.Exposure*0.1), ClipPct: 0.0, HueDeg: 41, Chroma: 0.068},
		},
	}, nil
}

func (f *FakeEngine) RenderExport(ctx context.Context, p RenderExportParams) (*RenderExportResult, error) {
	w, h := 1280, 854
	if p.MaxEdge > 0 && p.MaxEdge < w {
		h = int(float64(h) * float64(p.MaxEdge) / float64(w))
		w = p.MaxEdge
	}
	if p.Format == "png" {
		if err := writeSyntheticPNG(p.OutPath, w, h, p.Recipe.Tone.Exposure); err != nil {
			return nil, err
		}
	} else {
		if err := writeSyntheticJPEG(p.OutPath, w, h, p.Recipe.Tone.Exposure); err != nil {
			return nil, err
		}
	}
	info, err := os.Stat(p.OutPath)
	if err != nil {
		return nil, err
	}
	return &RenderExportResult{Width: w, Height: h, Bytes: info.Size(), RenderMs: 22}, nil
}

func (f *FakeEngine) ExportXMP(ctx context.Context, p ExportXMPParams) (*ExportXMPResult, error) {
	xmp := fmt.Sprintf(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description xmlns:crs="http://ns.adobe.com/camera-raw-settings/1.0/"
   crs:Version="16.0"
   crs:Temperature="%.0f"
   crs:Tint="%.0f"
   crs:Exposure2012="%.2f"
   crs:Contrast2012="%.0f"
   crs:Highlights2012="%.0f"
   crs:Shadows2012="%.0f"
   crs:Vibrance="%.0f"
   crs:Saturation="%.0f"/>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`,
		p.Recipe.WB.Temp, p.Recipe.WB.Tint, p.Recipe.Tone.Exposure, p.Recipe.Tone.Contrast,
		p.Recipe.Tone.Highlights, p.Recipe.Tone.Shadows, p.Recipe.Color.Vibrance, p.Recipe.Color.Saturation,
	)
	if err := os.MkdirAll(filepath.Dir(p.OutPath), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p.OutPath, []byte(xmp), 0o600); err != nil {
		return nil, err
	}
	return &ExportXMPResult{
		MappedSections: []string{"wb", "tone", "presence", "hsl", "color", "detail", "grain"},
		UnmappedNotes:  []string{"Semantic local masks and custom 3D LUTs are Kroma-native; export 33^3 .cube for full look fidelity."},
	}, nil
}

func (f *FakeEngine) ExportCube(ctx context.Context, p ExportCubeParams) (*ExportCubeResult, error) {
	size := p.Size
	if size != 17 && size != 33 && size != 65 {
		size = 33
	}
	title := p.Title
	if title == "" {
		title = "Kroma Export LUT"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "TITLE %q\nLUT_3D_SIZE %d\nDOMAIN_MIN 0.0 0.0 0.0\nDOMAIN_MAX 1.0 1.0 1.0\n", title, size)
	for b := 0; b < size; b++ {
		for g := 0; g < size; g++ {
			for r := 0; r < size; r++ {
				fmt.Fprintf(&sb, "%.6f %.6f %.6f\n",
					float64(r)/float64(size-1),
					float64(g)/float64(size-1),
					float64(b)/float64(size-1),
				)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(p.OutPath), 0o700); err != nil {
		return nil, err
	}
	data := []byte(sb.String())
	if err := os.WriteFile(p.OutPath, data, 0o600); err != nil {
		return nil, err
	}
	return &ExportCubeResult{Size: size, Bytes: int64(len(data))}, nil
}

func (f *FakeEngine) ClusterBatch(ctx context.Context, p ClusterBatchParams) (*ClusterBatchResult, error) {
	if len(p.Items) == 0 {
		return &ClusterBatchResult{Clusters: []BatchCluster{}}, nil
	}
	ids := make([]string, len(p.Items))
	for i, it := range p.Items {
		ids[i] = it.AssetID
	}
	return &ClusterBatchResult{
		Clusters: []BatchCluster{
			{
				ClusterID:     "clu_1",
				AnchorAssetID: ids[0],
				AssetIDs:      ids,
				EVStd:         0.22,
				CCTStd:        180.0,
				Label:         "自然日光组",
			},
		},
	}, nil
}

func (f *FakeEngine) PropagateAnchor(ctx context.Context, p PropagateAnchorParams) (*PropagateAnchorResult, error) {
	results := make([]PropagateItemResult, 0, len(p.Targets))
	for i, tgt := range p.Targets {
		r := p.AnchorRecipe.Clone()
		deltaEV := float64(i%3-1) * 0.18
		deltaCCT := float64(i%3-1) * 120
		if p.AdaptExposure {
			r.Tone.Exposure = round2(r.Tone.Exposure + deltaEV)
		}
		if p.AdaptWB {
			r.WB.Temp = round2(r.WB.Temp + deltaCCT)
		}
		if tgt.OutPreviewPath != "" {
			_ = writeSyntheticJPEG(tgt.OutPreviewPath, 512, 341, r.Tone.Exposure)
		}
		dev := math.Abs(deltaEV)*1.8 + math.Abs(deltaCCT)/600.0
		results = append(results, PropagateItemResult{
			AssetID:        tgt.AssetID,
			Recipe:         r,
			Critic:         evaluateFakeCritic(r, nil, true),
			DeviationScore: round2(dev),
			DeltaEV:        round2(deltaEV),
			DeltaCCT:       round2(deltaCCT),
			IsOutlier:      dev > 0.45,
		})
	}
	return &PropagateAnchorResult{Results: results, SkippedGeometricShapes: false}, nil
}

func (f *FakeEngine) RenderContactSheet(ctx context.Context, p RenderContactSheetParams) (*RenderContactSheetResult, error) {
	tile := p.TileSize
	if tile <= 0 {
		tile = 256
	}
	cols := 3
	if len(p.Items) < 3 && len(p.Items) > 0 {
		cols = len(p.Items)
	}
	rows := (len(p.Items) + cols - 1) / max(cols, 1)
	if rows < 1 {
		rows = 1
	}
	w, h := cols*tile, rows*tile
	if err := writeSyntheticJPEG(p.OutPath, w, h, 0); err != nil {
		return nil, err
	}
	return &RenderContactSheetResult{Width: w, Height: h, Count: len(p.Items)}, nil
}

func evaluateFakeCritic(r recipe.EditRecipe, ex *CriticExemptions, _ bool) CriticReport {
	if ex == nil {
		ex = &CriticExemptions{}
	}
	checks := make([]CriticCheck, 0, 6)
	verdict := "PASS"
	score := 95.0

	addCheck := func(c CriticCheck, exempt bool) {
		checks = append(checks, c)
		if exempt {
			return
		}
		switch c.Status {
		case "FAIL":
			verdict = "FAIL"
			score -= 35
		case "WARN":
			if verdict == "PASS" {
				verdict = "WARN"
			}
			score -= 8
		}
	}

	// highlight_clip
	hlDelta := math.Max(0, (r.Tone.Exposure-0.8)*3.8+r.Tone.Highlights*0.03+r.Tone.Whites*0.04)
	hlStatus := "PASS"
	if !ex.HighKey {
		if hlDelta > 4.5 {
			hlStatus = "FAIL"
		} else if hlDelta > 1.8 {
			hlStatus = "WARN"
		}
	}
	addCheck(CriticCheck{
		ID: "highlight_clip", Status: hlStatus, BeforeValue: 0.6, Value: round2(0.6 + hlDelta), Delta: round2(hlDelta),
		Threshold: "warn>1.8%, fail>4.5%", Message: "highlight clipping delta",
	}, ex.HighKey)

	// shadow_crush
	shDelta := math.Max(0, (-r.Tone.Exposure-0.8)*7.5-r.Tone.Shadows*0.06-r.Tone.Blacks*0.08)
	shStatus := "PASS"
	if !ex.LowKey {
		if shDelta > 12.0 {
			shStatus = "FAIL"
		} else if shDelta > 5.0 {
			shStatus = "WARN"
		}
	}
	addCheck(CriticCheck{
		ID: "shadow_crush", Status: shStatus, BeforeValue: 1.1, Value: round2(1.1 + shDelta), Delta: round2(shDelta),
		Threshold: "warn>5%, fail>12%", Message: "shadow crush delta",
	}, ex.LowKey)

	// skin_locus
	skinExempt := ex.Monochrome || ex.NeonCyber || (r.Look.LookID != nil && *r.Look.LookID == "leica_monochrome")
	skinShift := math.Abs(r.HSL.Orange.H)*0.55 + math.Abs(r.WB.Tint)*0.28 + math.Max(0, (r.WB.Temp-7800)/120)
	skinChroma := 0.065 * (1 + r.Color.Saturation/120 + r.HSL.Orange.S/130)
	skinStatus := "PASS"
	if !skinExempt {
		if skinShift > 32 || skinChroma > 0.135 {
			skinStatus = "FAIL"
		} else if skinShift > 12 || skinChroma > 0.105 {
			skinStatus = "WARN"
		}
	}
	addCheck(CriticCheck{
		ID: "skin_locus", Status: skinStatus, BeforeValue: 42.0, Value: round2(42.0 + skinShift), Delta: round2(skinShift),
		Threshold: "warn>12deg, fail>32deg/chroma>0.135", Message: "skin OKLab hue/chroma locus",
	}, skinExempt)

	// gamut_oversat
	satPct := math.Max(0, (r.Color.Saturation-35)*0.18+(r.Color.Vibrance-55)*0.12)
	satStatus := "PASS"
	if satPct > 6.5 {
		satStatus = "FAIL"
	} else if satPct > 2.5 {
		satStatus = "WARN"
	}
	addCheck(CriticCheck{
		ID: "gamut_oversat", Status: satStatus, BeforeValue: 0.2, Value: round2(0.2 + satPct), Delta: round2(satPct),
		Threshold: "warn>2.5%, fail>6.5%", Message: "gamut saturation clipping",
	}, false)

	if score < 0 {
		score = 0
	}
	return CriticReport{Verdict: verdict, Score: round2(score), Checks: checks}
}

func defaultFakeAnalysis() Analysis {
	iso := 200.0
	return Analysis{
		AnalyzedWidth:      640,
		AnalyzedHeight:     427,
		OklabPercentiles:   OklabPercentiles{P05: 0.08, P5: 0.16, P25: 0.30, P50: 0.44, P75: 0.62, P95: 0.86, P995: 0.94},
		MeanLuma:           0.44,
		CenterLuma:         0.48,
		MeanChroma:         0.068,
		ShadowClipRatio:    0.011,
		HighlightClipRatio: 0.006,
		MaxRGBP95:          0.86,
		MaxRGBP99:          0.95,
		MinRGBP05:          0.07,
		DarkFraction:       0.18,
		ShadowEntropy:      3.4,
		SkinRatio:          0.142,
		IsNightScene:       false,
		SigmaLuma:          0.012,
		SigmaChroma:        0.008,
		ExifISO:            &iso,
		EffectiveISO:       200.0,
		AutoWB:             AutoWBEstimate{Temp: 5400, Tint: -2, Confidence: 0.85},
	}
}

func writeSyntheticJPEG(outPath string, w, h int, exposure float64) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return err
	}
	img := makeSyntheticImage(w, h, exposure)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return err
	}
	return os.WriteFile(outPath, buf.Bytes(), 0o600)
}

func writeSyntheticPNG(outPath string, w, h int, exposure float64) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return err
	}
	img := makeSyntheticImage(w, h, exposure)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return err
	}
	return os.WriteFile(outPath, buf.Bytes(), 0o600)
}

func writeGrayMaskPNG(outPath string, w, h int, level uint8) error {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetGray(x, y, color.Gray{Y: level})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return err
	}
	return os.WriteFile(outPath, buf.Bytes(), 0o600)
}

func makeSyntheticImage(w, h int, exposure float64) *image.RGBA {
	if w <= 0 {
		w = 128
	}
	if h <= 0 {
		h = 96
	}
	if w > 512 {
		w = 512
	}
	if h > 512 {
		h = 512
	}
	gain := math.Pow(2, exposure*0.4)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			var r, g, b float64
			if fy < 0.45 {
				// sky gradient
				r = 0.45 + 0.25*fx
				g = 0.62 + 0.18*fx
				b = 0.85 - 0.1*fy
			} else if fx > 0.35 && fx < 0.65 && fy < 0.78 {
				// warm portrait skin midtone patch
				r, g, b = 0.78, 0.61, 0.50
			} else {
				// foliage / foreground
				r = 0.22 + 0.1*fx
				g = 0.42 + 0.15*fy
				b = 0.24
			}
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(clamp01(r*gain) * 255),
				G: uint8(clamp01(g*gain) * 255),
				B: uint8(clamp01(b*gain) * 255),
				A: 255,
			})
		}
	}
	return img
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
