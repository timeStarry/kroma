package recipe

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
)

func TestApplyOpsAndClamping(t *testing.T) {
	base := Default()
	r1, clamped, err := ApplyOps(base, "patch", map[string]any{
		"tone": map[string]any{
			"exposure":   9.5, // clamped to 5.0
			"highlights": -35.0,
		},
		"wb.temp": 6100.0,
		"grain":   map[string]any{"amount": 22.0},
	}, []LocalOpPatch{
		{
			ID:   "loc_sky",
			Name: "天空压暗",
			Target: &LocalTargetPatch{
				Kind:    "region",
				Region:  "sky",
				Feather: ptrFloat(0.25),
			},
			Adjust: map[string]any{"exposure": -0.7, "highlights": -20.0},
		},
	})
	if err != nil {
		t.Fatalf("ApplyOps patch failed: %v", err)
	}
	if r1.Tone.Exposure != 5.0 {
		t.Fatalf("expected exposure clamped to 5.0, got %v", r1.Tone.Exposure)
	}
	if !slices.Contains(clamped, "tone.exposure") {
		t.Fatalf("expected tone.exposure in clamped, got %v", clamped)
	}
	if r1.WB.Temp != 6100.0 || r1.Grain.Amount != 22.0 || len(r1.LocalOps) != 1 {
		t.Fatalf("unexpected recipe values: %+v", r1)
	}

	// Delta mode adjusts relative to r1 AND preserves existing feather=0.25 when omitted!
	r2, _, err := ApplyOps(r1, "delta", map[string]any{
		"tone.exposure": -4.6,
		"wb.temp":       -300.0,
	}, []LocalOpPatch{
		{
			ID:     "loc_sky",
			Target: &LocalTargetPatch{Kind: "region", Region: "sky"},
			Adjust: map[string]any{"exposure": -0.2},
		},
	})
	if err != nil {
		t.Fatalf("ApplyOps delta failed: %v", err)
	}
	if math.Abs(r2.Tone.Exposure-0.4) > 1e-4 {
		t.Fatalf("expected exposure 0.4, got %v", r2.Tone.Exposure)
	}
	if math.Abs(r2.WB.Temp-5800) > 1e-4 {
		t.Fatalf("expected temp 5800, got %v", r2.WB.Temp)
	}
	if math.Abs(r2.LocalOps[0].Adjust.Exposure-(-0.9)) > 1e-4 {
		t.Fatalf("expected sky exposure -0.9, got %v", r2.LocalOps[0].Adjust.Exposure)
	}
	if math.Abs(r2.LocalOps[0].Target.Feather-0.25) > 1e-4 {
		t.Fatalf("omitting feather in patch must preserve existing feather=0.25, got %v", r2.LocalOps[0].Target.Feather)
	}

	// Unknown / misspelled field path MUST return an error
	if _, _, err := ApplyOps(base, "patch", map[string]any{"tone.exposrue": 0.5}, nil); err == nil {
		t.Fatalf("expected error on unknown EditRecipe field path tone.exposrue")
	}
}

func ptrFloat(v float64) *float64 { return &v }

func TestEnforceLocksServerGate(t *testing.T) {
	base := Default()
	base.WB.Temp = 5400
	base.Tone.Exposure = 0.25
	base.Grain.Amount = 15
	base.LocalOps = []LocalOp{
		{
			ID:      "loc_skin",
			Name:    "肤色保护",
			Enabled: true,
			Opacity: 100,
			Target:  LocalTarget{Kind: "region", Region: "skin", Feather: 0.2},
			Adjust:  LocalAdjust{Exposure: 0.2},
		},
	}

	proposed := base.Clone()
	proposed.WB.Temp = 6800         // locked by "wb"
	proposed.Tone.Exposure = 1.1    // locked by "tone.exposure"
	proposed.Tone.Shadows = 30      // NOT locked
	proposed.Grain.Amount = 40      // locked by "grain.amount"
	proposed.LocalOps[0].Adjust.Exposure = -0.8 // locked by "region:skin"

	sanitized, blocked := EnforceLocks(base, proposed, []string{"wb", "tone.exposure", "grain.amount", "region:skin"})
	if sanitized.WB.Temp != 5400 {
		t.Fatalf("wb.temp should be restored to 5400, got %v", sanitized.WB.Temp)
	}
	if sanitized.Tone.Exposure != 0.25 {
		t.Fatalf("tone.exposure should be restored to 0.25, got %v", sanitized.Tone.Exposure)
	}
	if sanitized.Tone.Shadows != 30 {
		t.Fatalf("unlocked tone.shadows should remain 30, got %v", sanitized.Tone.Shadows)
	}
	if sanitized.Grain.Amount != 15 {
		t.Fatalf("grain.amount should be restored to 15, got %v", sanitized.Grain.Amount)
	}
	if sanitized.LocalOps[0].Adjust.Exposure != 0.2 {
		t.Fatalf("locked skin local op should be restored to 0.2, got %v", sanitized.LocalOps[0].Adjust.Exposure)
	}
	for _, want := range []string{"wb.temp", "tone.exposure", "grain.amount", "local_ops:skin"} {
		if !slices.Contains(blocked, want) {
			t.Fatalf("expected %q in blocked_locked_fields, got %v", want, blocked)
		}
	}
}

func TestThreeWayMergeCleanAndConflict(t *testing.T) {
	base := Default()

	// Clean merge: user changed WB, agent changed tone.shadows & local sky
	ours := base.Clone()
	ours.WB.Temp = 5900
	theirs := base.Clone()
	theirs.Tone.Shadows = 25
	theirs.LocalOps = []LocalOp{{
		ID: "loc_sky", Name: "天空", Enabled: true, Opacity: 100,
		Target: LocalTarget{Kind: "region", Region: "sky", Feather: 0.2},
		Adjust: LocalAdjust{Exposure: -0.5},
	}}

	merged, conflicts := ThreeWayMerge(base, ours, theirs)
	if len(conflicts) != 0 {
		t.Fatalf("expected clean merge, got conflicts: %v", conflicts)
	}
	if merged.WB.Temp != 5900 || merged.Tone.Shadows != 25 || len(merged.LocalOps) != 1 {
		t.Fatalf("unexpected merged state: %+v", merged)
	}

	// Conflict: both changed tone.exposure to different values
	ours2 := base.Clone()
	ours2.Tone.Exposure = 0.5
	theirs2 := base.Clone()
	theirs2.Tone.Exposure = -0.3

	_, conflicts2 := ThreeWayMerge(base, ours2, theirs2)
	if !slices.Contains(conflicts2, "tone.exposure") {
		t.Fatalf("expected conflict on tone.exposure, got %v", conflicts2)
	}

	// Semantic region conflict even when user & agent used different layer IDs!
	ours3 := base.Clone()
	ours3.LocalOps = []LocalOp{{
		ID: "user_sky_1", Name: "天空", Enabled: true, Opacity: 100,
		Target: LocalTarget{Kind: "region", Region: "sky", Feather: 0.2},
		Adjust: LocalAdjust{Exposure: -0.3},
	}}
	theirs3 := base.Clone()
	theirs3.LocalOps = []LocalOp{{
		ID: "agent_sky_9", Name: "天空压暗", Enabled: true, Opacity: 100,
		Target: LocalTarget{Kind: "region", Region: "sky", Feather: 0.2},
		Adjust: LocalAdjust{Exposure: -0.9},
	}}
	_, conflicts3 := ThreeWayMerge(base, ours3, theirs3)
	if !slices.Contains(conflicts3, "local_ops.region:sky") {
		t.Fatalf("expected semantic region conflict local_ops.region:sky, got %v", conflicts3)
	}
}

func TestEnforceLocksAliasesLocalAndBareRegion(t *testing.T) {
	base := Default()
	proposed := base.Clone()
	proposed.LocalOps = []LocalOp{
		{
			ID: "loc_1", Name: "皮肤", Enabled: true, Opacity: 100,
			Target: LocalTarget{Kind: "region", Region: "skin", Feather: 0.2},
			Adjust: LocalAdjust{Exposure: 0.5},
		},
		{
			ID: "loc_2", Name: "天空", Enabled: true, Opacity: 100,
			Target: LocalTarget{Kind: "region", Region: "sky", Feather: 0.2},
			Adjust: LocalAdjust{Exposure: -0.6},
		},
	}

	// Lock using bare "skin" and "local:loc_2"
	sanitized, blocked := EnforceLocks(base, proposed, []string{"skin", "local:loc_2"})
	if len(sanitized.LocalOps) != 0 {
		t.Fatalf("expected both locked local ops stripped, got %+v", sanitized.LocalOps)
	}
	if !slices.Contains(blocked, "local_ops:skin") || !slices.Contains(blocked, "local_ops:loc_2") {
		t.Fatalf("expected both skin and loc_2 blocked, got %v", blocked)
	}
}

func TestComputeDiffChipsRankingAndRegion(t *testing.T) {
	before := Default()
	after := before.Clone()
	lookID := "fuji_classic_neg"
	after.Look.LookID = &lookID
	after.Look.Strength = 75
	after.Tone.Exposure = 0.4
	after.LocalOps = []LocalOp{{
		ID: "loc_sky", Name: "天空压暗", Enabled: true, Opacity: 100,
		Target: LocalTarget{Kind: "region", Region: "sky", Feather: 0.2},
		Adjust: LocalAdjust{Exposure: -0.6},
	}}

	chips := ComputeDiffChips(before, after)
	if len(chips) < 3 {
		t.Fatalf("expected at least 3 chips, got %d", len(chips))
	}
	if chips[0].ImpactRank != 1 || chips[0].Section != "look" {
		t.Fatalf("expected look chip ranked #1, got %+v", chips[0])
	}
	foundSky := false
	for _, c := range chips {
		if c.Section == "local_ops" && c.Region == "sky" {
			foundSky = true
		}
	}
	if !foundSky {
		t.Fatalf("expected sky region chip in %+v", chips)
	}
}

func TestSparseEditRecipeUnmarshalInsideStruct(t *testing.T) {
	// Mirrors Rust kroma-engine solve_baseline sparse output (omitting default geometry/crop/grain/look).
	raw := `{"recipe":{"color":{"saturation":1.0,"vibrance":-5.0},"presence":{"clarity":3.0},"tone":{"blacks":-22.0,"contrast":8.0,"exposure":-0.39},"version":2,"wb":{"mode":"custom","temp":12150.0,"tint":25.0}}}`
	var env struct {
		Recipe EditRecipe `json:"recipe"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("unmarshal sparse recipe inside struct failed: %v", err)
	}
	if env.Recipe.Geometry.Crop.Width != 1.0 || env.Recipe.Geometry.Crop.Height != 1.0 {
		t.Fatalf("expected identity crop 1x1 when omitted, got %+v", env.Recipe.Geometry.Crop)
	}
	if env.Recipe.ColorGrading.Blending != 50.0 || env.Recipe.Look.Strength != 100.0 || env.Recipe.Grain.Size != 25.0 {
		t.Fatalf("expected identity defaults preserved for omitted sections, got %+v", env.Recipe)
	}
	if env.Recipe.Tone.Exposure != -0.39 || env.Recipe.WB.Temp != 12150.0 {
		t.Fatalf("expected explicit sparse fields decoded, got tone=%+v wb=%+v", env.Recipe.Tone, env.Recipe.WB)
	}
}
