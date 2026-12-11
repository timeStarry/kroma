package harness

import "kroma/server/internal/llm"

// ToolsForRoute implements the Progressive Tool Registry (HARNESS.md Section 3).
//   - Base single-image modes (fast_delta, standard, variants): ONLY the 5 core * tools
//   - Reference mode: 5 core * tools + 2 reference tools (extract_style_ref, fit_reference_transfer)
//   - Batch mode: batch tools + core inspection/patching tools
//
// Security invariant: NO tenant_id parameter, NO arbitrary asset_id parameter on single-image tools,
// and NO write_taste_memory tool (to prevent prompt-injection memory poisoning).
func ToolsForRoute(route string) []llm.ToolDef {
	core := []llm.ToolDef{
		toolInspectHistory(),
		toolSolveBaseline(),
		toolSearchLooks(),
		toolProposeRecipe(),
		toolGenerateVariants(),
	}
	switch route {
	case RouteReference:
		return append(core, toolExtractStyleRef(), toolFitReferenceTransfer())
	case RouteBatchAudit:
		return []llm.ToolDef{
			toolClusterBatch(),
			toolPropagateAnchor(),
			toolProposeRecipe(),
			toolInspectHistory(),
		}
	default:
		return core
	}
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
					"mode":              map[string]any{"type": "string", "enum": []string{"patch", "delta"}},
					"recipe_ops":        map[string]any{"type": "object", "description": "EditRecipe v2 global sections (wb, tone, presence, curve, color_grading, hsl, color, look, detail, grain, geometry)."},
					"local_ops": map[string]any{
						"type":        "array",
						"description": "Optional semantic region or parametric local adjustments (max 8 layers). Regions: sky, skin, subject, foliage, background, highlights_zone, shadows_zone.",
						"items":       map[string]any{"type": "object"},
					},
					"render_compare": map[string]any{"type": "string", "enum": []string{"none", "before_after", "triptych"}},
					"summary":        map[string]any{"type": "string", "description": "Concise Chinese summary of the grading adjustment."},
					"finalize":       map[string]any{"type": "boolean", "description": "Set true to commit immediately when Critic returns PASS/WARN."},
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
			Description: "Generate 2 to 3 distinct candidate color-grading variants, run Critic v2 on each, and pause for user selection without polluting the Revision DAG.",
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
								"label":      map[string]any{"type": "string"},
								"style_hint": map[string]any{"type": "string"},
								"mode":       map[string]any{"type": "string", "enum": []string{"patch", "delta"}},
								"recipe_ops": map[string]any{"type": "object"},
								"local_ops":  map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
							},
							"required": []string{"label", "mode", "recipe_ops"},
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

func toolClusterBatch() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "cluster_batch",
			Description: "Inspect lighting clusters, anchor recommendations, and EV/CCT variance for the active batch.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"batch_id": map[string]any{"type": "string"},
				},
				"required": []string{"batch_id"},
			},
		},
	}
}

func toolPropagateAnchor() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "propagate_anchor",
			Description: "Propagate anchor grading adaptively across a batch cluster with semantic region rebinding and outlier detection.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"batch_id":           map[string]any{"type": "string"},
					"cluster_id":         map[string]any{"type": "string"},
					"anchor_revision_id": map[string]any{"type": "string"},
					"adapt_exposure":     map[string]any{"type": "boolean"},
					"adapt_wb":           map[string]any{"type": "boolean"},
					"rebind_regions":     map[string]any{"type": "boolean"},
				},
				"required": []string{"batch_id", "cluster_id", "anchor_revision_id"},
			},
		},
	}
}
