package harness

import "kroma/server/internal/llm"

// ToolsForRoute implements the Progressive Tool Registry (HARNESS.md Section 3).
//   - Base single-image modes (fast_delta, standard): ONLY the 5 core * tools
//   - Variants mode (variants): ONLY generate_variants + inspect_history (structurally excludes propose_recipe)
//   - Reference mode: 5 core * tools + 2 reference tools (extract_style_ref, fit_reference_transfer)
//   - Batch mode: batch tools + core inspection/patching tools
//
// Security invariant: NO tenant_id parameter, NO arbitrary asset_id parameter on single-image tools,
// and NO write_taste_memory tool (to prevent prompt-injection memory poisoning).
func ToolsForRoute(route string) []llm.ToolDef {
	switch route {
	case RouteVariants:
		return []llm.ToolDef{
			toolGenerateVariants(),
			toolInspectHistory(),
		}
	case RouteBatchAudit:
		return []llm.ToolDef{
			toolProposeRecipe(),
			toolInspectHistory(),
		}
	}
	core := []llm.ToolDef{
		toolInspectHistory(),
		toolSolveBaseline(),
		toolSearchLooks(),
		toolProposeRecipe(),
		toolGenerateVariants(),
	}
	if route == RouteReference {
		return append(core, toolExtractStyleRef(), toolFitReferenceTransfer())
	}
	return core
}

func toolInspectHistory() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "inspect_history",
			Description: "Inspect exact EditRecipe parameters, intent tags, and parameter diffs of specified past revisions of the current asset (for cross-version requests like 'keep the transparency of v1 while removing current yellow cast').",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"revision_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of revision IDs to inspect; omit to inspect the latest 5 revisions.",
					},
				},
			},
		},
	}
}

func toolSolveBaseline() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "solve_baseline",
			Description: "Run deterministic Rust optical baseline solver (anti-clipping WB, tone balance, highlight recovery) and return candidate_id with diagnostic summary.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"style":    map[string]any{"type": "string", "enum": []string{"natural", "vivid", "portrait"}},
					"strength": map[string]any{"type": "number", "minimum": 0, "maximum": 100},
				},
				"required": []string{"style", "strength"},
			},
		},
	}
}

func toolSearchLooks() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "search_looks",
			Description: "Search built-in curated 3D LUT Looks and tenant custom Look library by query or mood tags.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":          map[string]any{"type": "string"},
					"mood_tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"include_custom": map[string]any{"type": "boolean"},
					"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
				},
			},
		},
	}
}

const recipeOpsSchemaDesc = "EditRecipe v2 global sections (use exact keys ONLY): " +
	"wb: {mode: 'as_shot'|'auto'|'custom', temp: 2000..20000, tint: -150..150}; " +
	"tone: {exposure: -4..4, contrast/highlights/shadows/whites/blacks: -100..100}; " +
	"presence: {dehaze/clarity: -100..100}; " +
	"color_grading: {shadows/midtones/highlights: {hue: 0..360, sat: 0..100, luma: -100..100}, balance: -100..100, blending: 0..100}; " +
	"hsl: {red/orange/yellow/green/aqua/blue/purple/magenta: {h/s/l: -100..100}}; " +
	"color: {vibrance/saturation: -100..100}; " +
	"look: {look_id: '<catalog_id>'|null, strength: 0..100}; " +
	"detail: {sharpness/sharpness_mask/denoise_luma/denoise_chroma: 0..100}; " +
	"grain: {amount/size/roughness: 0..100}."

func localOpsArraySchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Optional semantic region or parametric local adjustments (max 8 layers; omit empty layers). Supported regions: sky, skin, subject, foliage, background, highlights_zone, shadows_zone.",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":      map[string]any{"type": "string"},
				"name":    map[string]any{"type": "string"},
				"enabled": map[string]any{"type": "boolean"},
				"opacity": map[string]any{"type": "number", "minimum": 0, "maximum": 100},
				"invert":  map[string]any{"type": "boolean"},
				"target": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":            map[string]any{"type": "string", "enum": []string{"region", "linear", "radial", "luma_range", "color_range"}},
						"region":          map[string]any{"type": "string", "enum": []string{"sky", "skin", "subject", "foliage", "background", "highlights_zone", "shadows_zone"}},
						"subtract_region": map[string]any{"type": "string"},
						"feather":         map[string]any{"type": "number", "minimum": 0, "maximum": 1},
					},
					"required": []string{"kind", "region"},
				},
				"adjust": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"exposure":   map[string]any{"type": "number"},
						"contrast":   map[string]any{"type": "number"},
						"highlights": map[string]any{"type": "number"},
						"shadows":    map[string]any{"type": "number"},
						"temp":       map[string]any{"type": "number"},
						"tint":       map[string]any{"type": "number"},
						"saturation": map[string]any{"type": "number"},
						"clarity":    map[string]any{"type": "number"},
					},
				},
			},
			"required": []string{"target", "adjust"},
		},
	}
}

func toolProposeRecipe() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "propose_recipe",
			Description: "Render a candidate EditRecipe v2 in sandbox and run deterministic Rust Critic v2. Server unconditionally enforces locked_fields before render and returns a full Diagnostic Receipt.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"base_revision_id":  map[string]any{"type": "string", "description": "Optional historical revision ID to branch from."},
					"base_candidate_id": map[string]any{"type": "string", "description": "Optional sandbox candidate ID from an earlier tool call in this run."},
					"mode":              map[string]any{"type": "string", "enum": []string{"patch", "delta"}, "description": "Use 'patch' for absolute values (recommended for full grading, e.g. wb.temp=5200); use 'delta' ONLY for relative offsets (e.g. wb.temp=-300)."},
					"recipe_ops":        map[string]any{"type": "object", "description": recipeOpsSchemaDesc},
					"local_ops":         localOpsArraySchema(),
					"render_compare":    map[string]any{"type": "string", "enum": []string{"none", "before_after", "triptych"}},
					"summary":           map[string]any{"type": "string", "description": "Concise Chinese summary of the grading adjustment."},
					"finalize":          map[string]any{"type": "boolean", "description": "Set true to commit immediately when Critic returns PASS/WARN."},
				},
				"required": []string{"mode", "recipe_ops", "summary"},
			},
		},
	}
}

func toolGenerateVariants() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "generate_variants",
			Description: "Generate 3 distinct candidate color-grading variants, run Critic v2 on each, and pause for user selection without polluting the Revision DAG. Always use mode='patch' with exact EditRecipe v2 absolute values (e.g. wb.temp=5400, NOT delta!).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"variants": map[string]any{
						"type":     "array",
						"minItems": 2,
						"maxItems": 3,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"label":      map[string]any{"type": "string", "description": "Short Chinese variant title (4-10 chars)."},
								"style_hint": map[string]any{"type": "string", "description": "Concise 1-sentence Chinese description of mood & visual focus."},
								"mode":       map[string]any{"type": "string", "enum": []string{"patch", "delta"}, "description": "Prefer 'patch' with absolute EditRecipe values (e.g. wb.temp=5200, detail.denoise_luma=20)."},
								"recipe_ops": map[string]any{"type": "object", "description": recipeOpsSchemaDesc},
								"local_ops":  localOpsArraySchema(),
							},
							"required": []string{"label", "style_hint", "mode", "recipe_ops"},
						},
					},
				},
				"required": []string{"variants"},
			},
		},
	}
}

func toolExtractStyleRef() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "extract_style_ref",
			Description: "Extract decoupled style signature (black lift, contrast curve, 3-zone OKLab tint, non-skin dominant hue, grain, closest Look IDs) from the attached reference photo.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

func toolFitReferenceTransfer() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "fit_reference_transfer",
			Description: "Run semantic-aware skin-protected reference style transfer solver (strength capped <= 65) returning an initial candidate_id.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"strength": map[string]any{"type": "number", "minimum": 0, "maximum": 65},
				},
				"required": []string{"strength"},
			},
		},
	}
}
