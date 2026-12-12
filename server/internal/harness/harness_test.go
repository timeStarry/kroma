package harness

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kroma/server/internal/engine"
	"kroma/server/internal/llm"
	"kroma/server/internal/metrics"
	"kroma/server/internal/recipe"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

func TestClassifyIntentFourTierAndEscalations(t *testing.T) {
	looks := engine.BuiltinLooks()

	cases := []struct {
		prompt    string
		mode      string
		refID     string
		wantRoute string
		wantTier  string
	}{
		// Tier 0a deterministic local rules (0 LLM tokens)
		{"撤销", "auto", "", RouteRuleFast, "tier_0a"},
		{"复位", "auto", "", RouteRuleFast, "tier_0a"},
		{"去掉颗粒", "auto", "", RouteRuleFast, "tier_0a"},
		{"曝光 +0.3", "auto", "", RouteRuleFast, "tier_0a"},
		{"色温 5600K", "auto", "", RouteRuleFast, "tier_0a"},
		{"换富士经典负片", "auto", "", RouteRuleFast, "tier_0a"},

		// Tier 0b fast_delta (0 vision tokens)
		{"天空再压暗一点", "auto", "", RouteFastDelta, "tier_0b"},
		{"对比度稍微柔和一点", "auto", "", RouteFastDelta, "tier_0b"},

		// CRITICAL ESCALATIONS: color cast & cross-version MUST escalate to Tier 1 VLM!
		{"太黄了保留第一版通透", "auto", "", RouteStandard, "tier_1"},
		{"画面发绿有点脏", "auto", "", RouteStandard, "tier_1"},
		{"人物偏色太黄", "auto", "", RouteStandard, "tier_1"},
		{"回到第一版但保留现在的暗部层次", "auto", "", RouteStandard, "tier_1"},

		// Tier 1 variants & reference
		{"给我3个不同风格的方案对比", "auto", "", RouteVariants, "tier_1"},
		{"参考这张电影剧照调色", "auto", "ast_ref1", RouteReference, "tier_1"},

		// Tier 2 batch_audit
		{"检查一致性", "batch_audit", "", RouteBatchAudit, "tier_2"},
	}

	for _, tc := range cases {
		t.Run(tc.prompt+"_"+tc.mode, func(t *testing.T) {
			got := ClassifyIntent(tc.prompt, tc.mode, tc.refID, looks)
			if got.Route != tc.wantRoute || got.Tier != tc.wantTier {
				t.Fatalf("prompt=%q mode=%q -> got (%s, %s, reason=%s), want (%s, %s)",
					tc.prompt, tc.mode, got.Route, got.Tier, got.Reason, tc.wantRoute, tc.wantTier)
			}
		})
	}
}

func TestProgressiveToolRegistry(t *testing.T) {
	baseTools := ToolsForRoute(RouteStandard)
	if len(baseTools) != 5 {
		t.Fatalf("expected exactly 5 core tools for base single-image mode, got %d", len(baseTools))
	}
	for _, td := range baseTools {
		if td.Function.Name == "write_taste_memory" || td.Function.Name == "extract_style_ref" || td.Function.Name == "cluster_batch" {
			t.Fatalf("unexpected tool %s in base mode", td.Function.Name)
		}
		if props, ok := td.Function.Parameters["properties"].(map[string]any); ok {
			if _, hasTenant := props["tenant_id"]; hasTenant {
				t.Fatalf("tool %s MUST NOT expose tenant_id parameter", td.Function.Name)
			}
		}
	}

	refTools := ToolsForRoute(RouteReference)
	if len(refTools) != 7 {
		t.Fatalf("expected 7 tools for reference mode, got %d", len(refTools))
	}
}

func TestDeterministicExemptions(t *testing.T) {
	monoID := "leica_monochrome"
	ex1 := ComputeExemptions("调成高级感", &monoID, true)
	if !ex1.Monochrome {
		t.Fatalf("expected Monochrome exemption from monochrome Look metadata")
	}
	ex2 := ComputeExemptions("做成日系过曝高调清透感", nil, false)
	if !ex2.HighKey {
		t.Fatalf("expected HighKey exemption from prompt")
	}
	ex3 := ComputeExemptions("暗调黑金氛围", nil, false)
	if !ex3.LowKey {
		t.Fatalf("expected LowKey exemption from prompt")
	}
	ex4 := ComputeExemptions("赛博朋克霓虹夜景", nil, false)
	if !ex4.NeonCyber {
		t.Fatalf("expected NeonCyber exemption from prompt")
	}
}

type harnessFixture struct {
	st   *store.Store
	fs   *storage.LocalFS
	eng  *engine.FakeEngine
	ten  store.Tenant
	proj store.Project
	ast  store.Asset
	rev0 store.Revision
}

func setupHarnessFixture(t *testing.T) *harnessFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "kroma.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	fs, err := storage.NewLocalFS(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	eng := engine.NewFakeEngine()

	ten, err := st.CreateTenant(ctx, store.Tenant{Name: "Harness Studio", MonthlyQuotaUnits: 500})
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	proj, err := st.CreateProject(ctx, store.Project{TenantID: ten.ID, Name: "Shoot 1"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Create valid work/proxy JPEG in object store
	workTmp := filepath.Join(tmp, "work.jpg")
	thumbTmp := filepath.Join(tmp, "thumb.jpg")
	proxyTmp := filepath.Join(tmp, "proxy.jpg")
	if _, err := eng.PrepareAsset(ctx, engine.PrepareAssetParams{
		SrcPath: workTmp, WorkOutPath: workTmp, ThumbOutPath: thumbTmp, AIProxyOutPath: proxyTmp,
	}); err != nil {
		t.Fatalf("PrepareAsset: %v", err)
	}
	workKey := storage.TenantKey(ten.ID, "assets", "ast_1", "work.jpg")
	proxyKey := storage.TenantKey(ten.ID, "assets", "ast_1", "ai_proxy.jpg")
	_, _ = fs.PutFile(ctx, ten.ID, workKey, workTmp)
	_, _ = fs.PutFile(ctx, ten.ID, proxyKey, proxyTmp)

	defJSON, _ := json.Marshal(recipe.Default())
	ast, rev0, err := st.CreateAssetWithInitialRevision(ctx, store.Asset{
		ID:         "ast_1",
		TenantID:   ten.ID,
		ProjectID:  proj.ID,
		Filename:   "hero.jpg",
		WorkKey:    workKey,
		AIProxyKey: proxyKey,
		Status:     "work_ready",
	}, store.Revision{RecipeJSON: string(defJSON)})
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}

	return &harnessFixture{st: st, fs: fs, eng: eng, ten: ten, proj: proj, ast: ast, rev0: rev0}
}

func TestHarnessTier0aZeroLLMTokenAndFieldLocks(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// Lock wb.temp so even rule_fast cannot overwrite it!
	if err := fx.st.UpdateAssetLocks(ctx, fx.ten.ID, fx.ast.ID, []string{"wb.temp"}); err != nil {
		t.Fatalf("UpdateAssetLocks: %v", err)
	}

	llmCalled := false
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			llmCalled = true
			return nil, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})

	// 1. Unlocked single-axis rule succeeds with 0 LLM calls
	out1, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "曝光 +0.3",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync tier0a: %v", err)
	}
	if llmCalled {
		t.Fatalf("Tier 0a MUST NOT invoke LLM")
	}
	if out1.Run.Status != "committed" || out1.FinalRecipe.Tone.Exposure != 0.3 {
		t.Fatalf("unexpected tier0a outcome: status=%s rec=%+v", out1.Run.Status, out1.FinalRecipe)
	}

	// 2. Locked wb.temp is blocked BEFORE render and reported in blocked_locked_fields
	out2, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "色温 6800K",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync locked tier0a: %v", err)
	}
	if out2.FinalRecipe.WB.Temp != 5500 {
		t.Fatalf("locked wb.temp was mutated to %v", out2.FinalRecipe.WB.Temp)
	}
	if !slices.Contains(out2.BlockedLockedFields, "wb.temp") {
		t.Fatalf("expected wb.temp in blocked_locked_fields, got %v", out2.BlockedLockedFields)
	}
}

func TestHarnessServerEnforcedLocksBeforeRenderAndCritic(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// Lock WB section & grain.amount
	_ = fx.st.UpdateAssetLocks(ctx, fx.ten.ID, fx.ast.ID, []string{"wb", "grain.amount"})

	var renderedTemp float64
	var renderedGrain float64
	fx.eng.RenderSandboxHook = func(ctx context.Context, p engine.RenderSandboxParams) (*engine.RenderSandboxResult, error) {
		renderedTemp = p.Recipe.WB.Temp
		renderedGrain = p.Recipe.Grain.Amount
		return &engine.RenderSandboxResult{
			Width: 640, Height: 427,
			Critic: engine.CriticReport{Verdict: "PASS", Score: 96},
		}, nil
	}

	// Rogue LLM attempts to overwrite locked wb.temp=8200 and grain.amount=60 while adjusting unlocked shadows=+25
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "call_1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"wb":{"temp":8200},"grain":{"amount":60},"tone":{"shadows":25}},"summary":"try rogue override","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 600, CompletionTokens: 120},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})

	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "standard", Prompt: "拉亮暗部",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	// Verify Rust engine NEVER saw the illegal locked mutations!
	if renderedTemp != 5500 || renderedGrain != 0 {
		t.Fatalf("server lock gate failed before render! engine saw temp=%v grain=%v", renderedTemp, renderedGrain)
	}
	if out.FinalRecipe.Tone.Shadows != 25 {
		t.Fatalf("expected unlocked tone.shadows=25, got %v", out.FinalRecipe.Tone.Shadows)
	}
	if !slices.Contains(out.BlockedLockedFields, "wb.temp") || !slices.Contains(out.BlockedLockedFields, "grain.amount") {
		t.Fatalf("expected wb.temp and grain.amount blocked, got %v", out.BlockedLockedFields)
	}
}

func TestHarnessBudgetExhaustedSafeAbortDoesNotPolluteDAG(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// Force every RenderSandbox call to FAIL Critic
	fx.eng.ForceFailVerdict = true

	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4-mini",
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"delta","recipe_ops":{"tone":{"exposure":3.5}},"summary":"extreme overexpose","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 300, CompletionTokens: 80},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})

	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "稍微亮一点",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	if out.Run.Status != "safe_abort" {
		t.Fatalf("expected status safe_abort when all candidates FAIL, got %s", out.Run.Status)
	}
	// Verify fast_delta budget respected (max_total_llm_calls = 2) and 0 vision calls!
	if len(mockLLM.Requests) != 2 {
		t.Fatalf("expected fast_delta max 2 LLM calls, got %d", len(mockLLM.Requests))
	}
	if out.Usage.VisionCalls != 0 {
		t.Fatalf("expected 0 vision calls in Tier 0b fast_delta, got %d", out.Usage.VisionCalls)
	}
	// Verify Revision DAG was NOT polluted
	revs, _ := fx.st.ListRevisions(ctx, fx.ten.ID, fx.ast.ID, 10)
	if len(revs) != 1 || revs[0].ID != fx.rev0.ID {
		t.Fatalf("DAG was polluted on safe_abort! revisions=%d", len(revs))
	}
	// Verify quota reservation was settled cleanly (reserved back to 0)
	tenAfter, _ := fx.st.GetTenant(ctx, fx.ten.ID)
	if tenAfter.ReservedQuotaUnits != 0 {
		t.Fatalf("expected reserved quota settled to 0, got %d", tenAfter.ReservedQuotaUnits)
	}
}

func TestHarnessConcurrentThreeWayMergeAndConflictBranch(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// Case 1: Clean 3-way merge — user edits wb.temp while agent edits tone.shadows
	mockClean := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			// Simulate concurrent manual user tweak committed while LLM was thinking!
			if callIndex == 0 {
				userRec := recipe.Default()
				userRec.WB.Temp = 6100
				b, _ := json.Marshal(userRec)
				_, _ = fx.st.CommitRevision(ctx, store.Revision{
					TenantID: fx.ten.ID, AssetID: fx.ast.ID, AuthorType: "user",
					RecipeJSON: string(b), Summary: "user manual wb",
				}, fx.rev0.ID)
			}
			return &llm.ChatResponse{
				Model: "gpt-5.4-mini",
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"tone":{"shadows":28}},"summary":"lift shadows","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 250, CompletionTokens: 60},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockClean, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})

	outClean, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, BaseRevisionID: fx.rev0.ID, Mode: "auto", Prompt: "暗部拉起来一点",
	})
	if err != nil {
		t.Fatalf("clean 3-way merge run: %v", err)
	}
	if outClean.Run.Status != "committed" {
		t.Fatalf("expected clean 3-way merge committed, got %s", outClean.Run.Status)
	}
	if outClean.FinalRecipe.WB.Temp != 6100 || outClean.FinalRecipe.Tone.Shadows != 28 {
		t.Fatalf("expected merged recipe temp=6100 shadows=28, got temp=%v shadows=%v",
			outClean.FinalRecipe.WB.Temp, outClean.FinalRecipe.Tone.Shadows)
	}

	// Case 2: Overlapping conflict on tone.exposure -> parallel conflict branch, user head preserved!
	astNow, _ := fx.st.GetAsset(ctx, fx.ten.ID, fx.ast.ID)
	baseHead := astNow.HeadRevisionID
	var userHeadID string

	mockConflict := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			if callIndex == 0 {
				userRec := outClean.FinalRecipe.Clone()
				userRec.Tone.Exposure = 0.65
				b, _ := json.Marshal(userRec)
				rev, _ := fx.st.CommitRevision(ctx, store.Revision{
					TenantID: fx.ten.ID, AssetID: fx.ast.ID, AuthorType: "user",
					RecipeJSON: string(b), Summary: "user manual exposure",
				}, baseHead)
				userHeadID = rev.ID
			}
			return &llm.ChatResponse{
				Model: "gpt-5.4-mini",
				ToolCalls: []llm.ToolCall{{
					ID: "c2", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"tone":{"exposure":-0.45}},"summary":"agent lower exposure","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 250, CompletionTokens: 60},
			}, nil
		},
	}

	orch2 := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockConflict, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	outConf, err := orch2.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, BaseRevisionID: baseHead, Mode: "auto", Prompt: "曝光稍微压暗一点",
	})
	if err != nil {
		t.Fatalf("conflict branch run: %v", err)
	}
	if outConf.Run.Status != "conflict" {
		t.Fatalf("expected conflict status, got %s", outConf.Run.Status)
	}
	astAfter, _ := fx.st.GetAsset(ctx, fx.ten.ID, fx.ast.ID)
	if astAfter.HeadRevisionID != userHeadID {
		t.Fatalf("user head %s should NOT be overwritten by conflicting branch, got %s", userHeadID, astAfter.HeadRevisionID)
	}
}

func TestHarnessVariantsAwaitingSelectionDoesNotPolluteDAG(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "cv1", Type: "function",
					Function: llm.FunctionCall{
						Name: "generate_variants",
						Arguments: `{"variants":[
							{"label":"富士经典负片","style_hint":"film","mode":"patch","recipe_ops":{"look":{"look_id":"fuji_classic_neg","strength":75}}},
							{"label":"日系空气清透","style_hint":"airy","mode":"patch","recipe_ops":{"look":{"look_id":"japanese_airy","strength":70},"tone":{"exposure":0.3}}}
						]}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 800, CompletionTokens: 200},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})

	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "variants", Prompt: "给2个风格方案对比",
	})
	if err != nil {
		t.Fatalf("variants run: %v", err)
	}
	if out.Run.Status != "awaiting_selection" {
		t.Fatalf("expected awaiting_selection, got %s", out.Run.Status)
	}
	revs, _ := fx.st.ListRevisions(ctx, fx.ten.ID, fx.ast.ID, 10)
	if len(revs) != 1 {
		t.Fatalf("variants run MUST NOT pollute Revision DAG, got %d revisions", len(revs))
	}
}

func TestHarnessProgressivePreviewAndVisualVerifyRefine(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			if callIndex == 0 {
				// Vision #1: propose a multi-region edit -> triggers VLM_VISUAL_VERIFY (Vision #2)
				return &llm.ChatResponse{
					Model: "gpt-5.4",
					ToolCalls: []llm.ToolCall{{
						ID: "c1", Type: "function",
						Function: llm.FunctionCall{
							Name:      "propose_recipe",
							Arguments: `{"mode":"patch","recipe_ops":{"look":{"look_id":"fuji_classic_neg","strength":70},"tone":{"contrast":12}},"local_ops":[{"id":"loc_sky","name":"天空压暗","target":{"kind":"region","region":"sky","feather":0.2},"adjust":{"exposure":-0.4}}],"summary":"胶片街拍初版","finalize":true}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 900, CompletionTokens: 180},
				}, nil
			}
			// Vision #2 (VLM_VISUAL_VERIFY): verify old images were folded and refine once!
			imgCount := 0
			for _, m := range req.Messages {
				if m.HasImage() {
					imgCount++
				}
			}
			if imgCount != 1 {
				t.Errorf("expected folded vision history with exactly 1 latest image on Vision #2, got %d", imgCount)
			}
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "c2", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"delta","recipe_ops":{"tone":{"highlights":-15}},"summary":"终审微调高光","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 700, CompletionTokens: 100},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "给我调出富士胶片街拍电影感",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	if out.Run.Status != "committed" {
		t.Fatalf("expected committed, got %s", out.Run.Status)
	}
	if len(mockLLM.Requests) != 2 {
		t.Fatalf("expected 2 VLM calls (plan + visual verify), got %d", len(mockLLM.Requests))
	}
	if out.FinalRecipe.Tone.Highlights != -15 {
		t.Fatalf("expected refined highlights=-15, got %v", out.FinalRecipe.Tone.Highlights)
	}

	// Verify SSE event stream persisted preview_candidate, route, critic, committed, done!
	events, err := fx.st.ListAgentEventsAfter(ctx, fx.ten.ID, out.Run.ID, 0)
	if err != nil {
		t.Fatalf("ListAgentEventsAfter: %v", err)
	}
	types := make([]string, len(events))
	for i, e := range events {
		types[i] = e.EventType
	}
	for _, want := range []string{"route", "preview_candidate", "tool_start", "tool_result", "critic", "committed", "done"} {
		if !slices.Contains(types, want) {
			t.Fatalf("missing expected SSE event %q in %v", want, types)
		}
	}
}

func TestTier0aExpandedSpokenRollbackAndCustomLook(t *testing.T) {
	looks := append(engine.BuiltinLooks(), engine.LookInfo{ID: "custom:clook_warm", Name: "暖调复古自制"})
	cases := []struct {
		prompt    string
		wantRoute string
		wantKind  string
	}{
		{"回到第一版", RouteRuleFast, "rollback_version"},
		{"切回 v1", RouteRuleFast, "rollback_version"},
		{"恢复原版", RouteRuleFast, "rollback_version"},
		{"曝光加0.3", RouteRuleFast, "single_axis"},
		{"色温调到5600", RouteRuleFast, "single_axis"},
		{"高光减20", RouteRuleFast, "single_axis"},
		{"颗粒设为15", RouteRuleFast, "single_axis"},
		{"风格强度60%", RouteRuleFast, "single_axis"},
		{"去掉风格", RouteRuleFast, "remove_look"},
		{"旋转90度", RouteRuleFast, "rotate_90"},
		{"裁成4:5", RouteRuleFast, "set_crop"},
		{"换暖调复古自制", RouteRuleFast, "set_look"},
		// Compound cross-version STILL escalates to Tier 1!
		{"回到第一版但保留暗部层次", RouteStandard, ""},
		{"太黄了保留第一版通透", RouteStandard, ""},
	}
	for _, tc := range cases {
		t.Run(tc.prompt, func(t *testing.T) {
			d := ClassifyIntent(tc.prompt, "auto", "", looks)
			if d.Route != tc.wantRoute {
				t.Fatalf("prompt=%q: got route %s (%s), want %s", tc.prompt, d.Route, d.Reason, tc.wantRoute)
			}
			if tc.wantKind != "" && (d.RuleAction == nil || d.RuleAction.Kind != tc.wantKind) {
				t.Fatalf("prompt=%q: got kind %+v, want %s", tc.prompt, d.RuleAction, tc.wantKind)
			}
		})
	}
}

func TestMultiTurnCurrentRenderedInputTurnLedgerAndMidRunLockReread(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// Turn 1: Tier 0a sets exposure +0.4 so asset head is now non-identity
	orch0 := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: &llm.MockClient{}, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	if _, err := orch0.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "曝光加0.4",
	}); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}

	// Turn 2: VLM must receive current rendered frame note + Turn 1 ledger, AND a lock added mid-run must be enforced at commit!
	var sawRenderedNote bool
	var sawTurnLedger bool
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if p.Type == "text" {
						if strings.Contains(p.Text, "实时渲染画面") {
							sawRenderedNote = true
						}
						if strings.Contains(p.Text, "曝光加0.4") {
							sawTurnLedger = true
						}
					}
				}
			}
			// Simulate user toggling lock on "grain.amount" WHILE agent is running!
			_ = fx.st.UpdateAssetLocks(ctx, fx.ten.ID, fx.ast.ID, []string{"grain.amount"})
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"tone":{"contrast":12},"grain":{"amount":45}},"summary":"增加对比与颗粒","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 600, CompletionTokens: 100},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "standard", Prompt: "太黄了调整成通透电影感",
	})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if !sawRenderedNote {
		t.Fatalf("expected PRE_PERCEIVE to render and annotate current graded frame on multi-turn run")
	}
	if !sawTurnLedger {
		t.Fatalf("expected PRE_PERCEIVE to inject prior turn prompt & diff_chips ledger")
	}
	if out.FinalRecipe.Grain.Amount != 0 {
		t.Fatalf("mid-run newly locked grain.amount was NOT enforced on commit! got %v", out.FinalRecipe.Grain.Amount)
	}
	if !slices.Contains(out.BlockedLockedFields, "grain.amount") {
		t.Fatalf("expected grain.amount in blocked_locked_fields after mid-run lock re-read, got %v", out.BlockedLockedFields)
	}
}

func TestTextOnlyCriticRepairDoesNotBurnVisionBudget(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	var callHasImg []bool
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			hasImg := false
			for _, m := range req.Messages {
				if m.HasImage() {
					hasImg = true
				}
			}
			callHasImg = append(callHasImg, hasImg)
			if callIndex == 0 {
				// Call 0 (Vision #1): overexpose to trigger Critic FAIL
				return &llm.ChatResponse{
					Model: "gpt-5.4",
					ToolCalls: []llm.ToolCall{{
						ID: "c1", Type: "function",
						Function: llm.FunctionCall{
							Name:      "propose_recipe",
							Arguments: `{"mode":"patch","recipe_ops":{"tone":{"exposure":3.2}},"local_ops":[{"id":"loc_sky","name":"天空","target":{"kind":"region","region":"sky"},"adjust":{"exposure":-0.3}}],"summary":"过曝初版","finalize":true}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 800, CompletionTokens: 100},
				}, nil
			}
			if callIndex == 1 {
				// Call 1 (Text-only Critic repair): MUST have 0 images! Now return clean PASS recipe.
				return &llm.ChatResponse{
					Model: "gpt-5.4",
					ToolCalls: []llm.ToolCall{{
						ID: "c2", Type: "function",
						Function: llm.FunctionCall{
							Name:      "propose_recipe",
							Arguments: `{"mode":"patch","recipe_ops":{"tone":{"exposure":0.35,"highlights":-15}},"local_ops":[{"id":"loc_sky","name":"天空","target":{"kind":"region","region":"sky"},"adjust":{"exposure":-0.3}}],"summary":"修复曝光","finalize":true}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 400, CompletionTokens: 90},
				}, nil
			}
			// Call 2 (VLM_VISUAL_VERIFY Vision #2): receives compare image & approves!
			return &llm.ChatResponse{
				Model:   "gpt-5.4",
				Content: "APPROVE",
				Usage:   llm.Usage{PromptTokens: 650, CompletionTokens: 15},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "standard", Prompt: "调出高质感胶片风",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	if out.Run.Status != "committed" {
		t.Fatalf("expected committed, got %s", out.Run.Status)
	}
	if len(callHasImg) != 3 {
		t.Fatalf("expected 3 calls (Vision#1 -> TextRepair -> Vision#2 VisualVerify), got %d: %v", len(callHasImg), callHasImg)
	}
	if !callHasImg[0] || callHasImg[1] || !callHasImg[2] {
		t.Fatalf("expected image pattern [true, false, true], got %v", callHasImg)
	}
}

func TestRound4RouterExemptionsVisualVerifyNullAndModelPriority(t *testing.T) {
	looks := engine.BuiltinLooks()

	// 1. Router fixes: 旋转180度 / 旋转270度 / 色温提高2000K / 回到上一版
	d180 := ClassifyIntent("旋转180度", "auto", "", looks)
	if d180.Route != RouteRuleFast || d180.RuleAction == nil || d180.RuleAction.Kind != "rotate_90" || d180.RuleAction.IntVal != 180 {
		t.Fatalf("expected 旋转180度 -> rotate_90 IntVal=180, got %+v", d180)
	}
	d270 := ClassifyIntent("旋转270度", "auto", "", looks)
	if d270.Route != RouteRuleFast || d270.RuleAction == nil || d270.RuleAction.IntVal != 270 {
		t.Fatalf("expected 旋转270度 -> rotate_90 IntVal=270, got %+v", d270)
	}
	dTemp := ClassifyIntent("色温提高2000K", "auto", "", looks)
	if dTemp.Route != RouteRuleFast || dTemp.RuleAction == nil || dTemp.RuleAction.OpMode != "delta" || dTemp.RuleAction.FloatVal != 2000 {
		t.Fatalf("expected 色温提高2000K -> delta +2000, got %+v", dTemp.RuleAction)
	}
	dPrev := ClassifyIntent("回到上一版", "auto", "", looks)
	if dPrev.Route != RouteRuleFast || dPrev.RuleAction == nil || dPrev.RuleAction.Kind != "undo" {
		t.Fatalf("expected 回到上一版 -> Tier 0a undo, got %+v", dPrev)
	}

	// 2. ComputeExemptions MUST NOT fire on negated phrases or 黑白场, while positive transition still fires
	for _, negPrompt := range []string{"不要黑白", "别用高调", "勿做成暗调", "黑白场不要动", "调整黑白场", "not monochrome", "avoid high key"} {
		ex := ComputeExemptions(negPrompt, nil, false)
		if ex.Monochrome || ex.HighKey || ex.LowKey || ex.NeonCyber {
			t.Fatalf("negated/non-exemption prompt %q falsely triggered exemptions: %+v", negPrompt, ex)
		}
	}
	if exPos := ComputeExemptions("不要偏黄，改成黑白", nil, false); !exPos.Monochrome {
		t.Fatalf("expected positive clause after negation to trigger Monochrome, got %+v", exPos)
	}

	// 3. Visual verify returning "null" tool args MUST NOT panic, AND model-finalized candidate (score 90)
	// MUST win over earlier math preview_baseline (score 100)!
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	var sawRegionStatsInSolveBaseline bool
	callNum := 0
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			callNum++
			if callIndex == 0 {
				// First call: invoke solve_baseline(strength: 0) to verify *float64 preserves 0 and returns region_after_stats
				return &llm.ChatResponse{
					Model: "gpt-5.4",
					ToolCalls: []llm.ToolCall{{
						ID: "c0", Type: "function",
						Function: llm.FunctionCall{
							Name:      "solve_baseline",
							Arguments: `{"style":"natural","strength":0}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 400, CompletionTokens: 60},
				}, nil
			}
			if callIndex == 1 {
				// Verify solve_baseline receipt included region_after_stats
				for _, m := range req.Messages {
					if m.Role == "tool" && m.Name == "solve_baseline" && strings.Contains(m.Content, `"region_after_stats"`) {
						sawRegionStatsInSolveBaseline = true
					}
				}
				return &llm.ChatResponse{
					Model: "gpt-5.4",
					ToolCalls: []llm.ToolCall{{
						ID: "c1", Type: "function",
						Function: llm.FunctionCall{
							Name:      "propose_recipe",
							Arguments: `{"mode":"patch","recipe_ops":{"tone":{"contrast":22,"shadows":18}},"local_ops":[{"id":"loc_sky","name":"天空","target":{"kind":"region","region":"sky"},"adjust":{"exposure":-0.2}}],"summary":"最终模型方案","finalize":true}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 400, CompletionTokens: 80},
				}, nil
			}
			// Call 2 (VLM_VISUAL_VERIFY): malicious/malformed "null" tool arguments MUST NOT panic!
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "c2", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `null`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 500, CompletionTokens: 20},
			}, nil
		},
	}

	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "standard", Prompt: "通透胶片质感",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	if out.Run.Status != "committed" {
		t.Fatalf("expected committed even after null visual-verify args, got %s (%s)", out.Run.Status, out.Run.ErrorMsg)
	}
	if !sawRegionStatsInSolveBaseline {
		t.Fatalf("expected solve_baseline receipt to include region_after_stats")
	}
	if out.FinalRecipe.Tone.Contrast != 22 {
		t.Fatalf("expected model-finalized candidate (contrast=22) to beat preview_baseline, got contrast=%v", out.FinalRecipe.Tone.Contrast)
	}

	// 4. Variants mode MUST NOT auto-commit if model calls propose_recipe instead of generate_variants
	fx2 := setupHarnessFixture(t)
	mockBadVar := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "v1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"tone":{"exposure":0.2}},"summary":"wrong tool","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 300, CompletionTokens: 50},
			}, nil
		},
	}
	orchVar := NewOrchestrator(Config{
		Store: fx2.st, Storage: fx2.fs, Engine: fx2.eng, LLM: mockBadVar, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	outVar, err := orchVar.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx2.ten.ID, AssetID: fx2.ast.ID, Mode: "variants", Prompt: "给我3个风格方案",
	})
	if err != nil {
		t.Fatalf("variants guard run: %v", err)
	}
	if outVar.Run.Status != "safe_abort" {
		t.Fatalf("variants mode MUST NOT auto-commit single proposal, got %s", outVar.Run.Status)
	}
	revsVar, _ := fx2.st.ListRevisions(ctx, fx2.ten.ID, fx2.ast.ID, 10)
	if len(revsVar) != 1 {
		t.Fatalf("variants safe_abort polluted DAG: revisions=%d", len(revsVar))
	}

	// 5. RunBatchAudit returns explicit error on invalid VLM JSON instead of claiming "无需修补"
	mockBadAudit := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model:   "gpt-5.4",
				Content: "抱歉，我无法输出 JSON",
				Usage:   llm.Usage{PromptTokens: 300, CompletionTokens: 20},
			}, nil
		},
	}
	orchAudit := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockBadAudit, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	_, aerr := orchAudit.RunBatchAudit(ctx, fx.ten.ID, "bat_test", []store.BatchItem{{AssetID: fx.ast.ID, PreviewKey: fx.ast.WorkKey}})
	if aerr == nil || !strings.Contains(aerr.Error(), "invalid batch audit VLM JSON") {
		t.Fatalf("expected explicit error on invalid batch audit VLM JSON, got %v", aerr)
	}
}

func TestRound5QuotaDoneEventOrdinalRollbackBeyond100AndAtomicLockRetry(t *testing.T) {
	fx := setupHarnessFixture(t)
	ctx := context.Background()

	// 1. Persisted "done" SSE event MUST contain live tenant quota snapshot!
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4-mini",
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"patch","recipe_ops":{"tone":{"shadows":15}},"summary":"提亮阴影","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 200, CompletionTokens: 40},
			}, nil
		},
	}
	orch := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockLLM, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	out, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "暗部稍微亮一点",
	})
	if err != nil {
		t.Fatalf("ExecuteRunSync: %v", err)
	}
	events, err := fx.st.ListAgentEventsAfter(ctx, fx.ten.ID, out.Run.ID, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("ListAgentEventsAfter: %v len=%d", err, len(events))
	}
	lastEv := events[len(events)-1]
	if lastEv.EventType != "done" || !strings.Contains(lastEv.PayloadJSON, `"remaining_quota_units"`) || !strings.Contains(lastEv.PayloadJSON, `"monthly_quota_units"`) {
		t.Fatalf("expected persisted done event to contain live quota snapshot, got type=%s payload=%s", lastEv.EventType, lastEv.PayloadJSON)
	}

	// 2. Rollback to ordinal > 100 ("回到第105版") MUST succeed via GetRevisionByOrdinal!
	astNow, _ := fx.st.GetAsset(ctx, fx.ten.ID, fx.ast.ID)
	curHead := astNow.HeadRevisionID
	for i := 2; i <= 108; i++ {
		rec := recipe.Default()
		rec.Tone.Exposure = float64(i) * 0.01
		b, _ := json.Marshal(rec)
		r, cerr := fx.st.CommitRevision(ctx, store.Revision{
			TenantID: fx.ten.ID, AssetID: fx.ast.ID, AuthorType: "manual",
			RecipeJSON: string(b), Summary: "bulk",
		}, curHead)
		if cerr != nil {
			t.Fatalf("seed rev %d: %v", i, cerr)
		}
		curHead = r.ID
	}

	outRoll, err := orch.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "auto", Prompt: "回到第105版",
	})
	if err != nil {
		t.Fatalf("rollback beyond 100 failed: %v", err)
	}
	if outRoll.Run.Status != "committed" || outRoll.Route.Route != RouteRuleFast {
		t.Fatalf("expected committed Tier 0a rollback, got status=%s route=%s", outRoll.Run.Status, outRoll.Route.Route)
	}
	if outRoll.FinalRecipe == nil || outRoll.FinalRecipe.Tone.Exposure < 1.049 || outRoll.FinalRecipe.Tone.Exposure > 1.051 {
		t.Fatalf("expected rolled-back v105 exposure=1.05, got %+v", outRoll.FinalRecipe)
	}
}

func TestRound6VariantsStructuralFixBaselineAndDenoiseDiscipline(t *testing.T) {
	looks := engine.BuiltinLooks()

	// (a) ToolsForRoute(RouteVariants) exposes ONLY generate_variants + inspect_history (NO propose_recipe!)
	varTools := ToolsForRoute(RouteVariants)
	toolNames := make([]string, 0, len(varTools))
	for _, td := range varTools {
		toolNames = append(toolNames, td.Function.Name)
	}
	if !slices.Contains(toolNames, "generate_variants") || !slices.Contains(toolNames, "inspect_history") || len(toolNames) != 2 {
		t.Fatalf("expected ToolsForRoute(RouteVariants) = [generate_variants, inspect_history], got %v", toolNames)
	}
	if slices.Contains(toolNames, "propose_recipe") || slices.Contains(toolNames, "solve_baseline") || slices.Contains(toolNames, "search_looks") {
		t.Fatalf("RouteVariants MUST NOT expose single-recipe/baseline/search tools, got %v", toolNames)
	}
	vb := BudgetForRoute(RouteVariants)
	if vb.MaxTotalLLMCalls != 3 || vb.MaxToolSteps != 4 {
		t.Fatalf("unexpected RouteVariants budget: %+v", vb)
	}

	// (b) Router: "你看着办就行" routes to standard in auto mode, variants in variants mode, NEVER fast_delta;
	// "光学自动纠偏" & mode="baseline" route to tier_0a (0 quota, rule_fast auto_baseline)
	for _, openPrompt := range []string{"你看着办就行", "你看着办，稍微亮一点", "帮我修得亮一点", "随便调", "一键精修", "auto grade"} {
		dAuto := ClassifyIntent(openPrompt, "auto", "", looks)
		if dAuto.Route != RouteStandard || dAuto.Tier != "tier_1" {
			t.Fatalf("open prompt %q in auto mode must route to standard (tier_1), NEVER fast_delta: got %+v", openPrompt, dAuto)
		}
		dVar := ClassifyIntent(openPrompt, "variants", "", looks)
		if dVar.Route != RouteVariants || dVar.Tier != "tier_1" {
			t.Fatalf("open prompt %q in variants mode must route to variants: got %+v", openPrompt, dVar)
		}
	}
	for _, baseCase := range []struct {
		prompt string
		mode   string
	}{
		{"", "baseline"},
		{"光学自动纠偏", "auto"},
		{"一键纠偏", "auto"},
		{"auto baseline", "auto"},
	} {
		db := ClassifyIntent(baseCase.prompt, baseCase.mode, "", looks)
		if db.Route != RouteRuleFast || db.Tier != "tier_0a" || db.Budget.ReserveQuotaUnits != 0 || db.RuleAction == nil || db.RuleAction.Kind != "auto_baseline" {
			t.Fatalf("baseline case (%q, %q) expected tier_0a auto_baseline 0 quota, got %+v", baseCase.prompt, baseCase.mode, db)
		}
	}

	// (c) System prompt contains denoise/grain discipline & RouteVariants directive
	sysVar := buildSystemPrompt(RouteVariants)
	for _, want := range []string{"denoise_chroma", "denoise_luma", "grain.amount", "generate_variants", "RouteVariants"} {
		if !strings.Contains(sysVar, want) {
			t.Fatalf("expected %q in RouteVariants system prompt", want)
		}
	}

	// (d) RouteVariants retries with text-only nudge if first LLM turn omits generate_variants,
	// then cleanly succeeds with awaiting_selection and 3 variants (plus prunes inert all-zero local_ops!)
	fx := setupHarnessFixture(t)
	ctx := context.Background()
	var sawNudgeTextOnly bool
	var sawPromptReminder bool
	mockVarRetry := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			if callIndex == 0 {
				for _, m := range req.Messages {
					for _, p := range m.Parts {
						if p.Type == "text" && strings.Contains(p.Text, "generate_variants") {
							sawPromptReminder = true
						}
					}
				}
				// Turn 1: model mistakenly replies with plain text instead of calling generate_variants
				return &llm.ChatResponse{
					Model:   "gpt-5.4",
					Content: "我建议可以尝试清透、电影感和胶片三种风格。",
					Usage:   llm.Usage{PromptTokens: 700, CompletionTokens: 30},
				}, nil
			}
			// Turn 2: verify text-only nudge (0 images sent!)
			hasImg := false
			hasNudge := false
			for _, m := range req.Messages {
				if m.HasImage() {
					hasImg = true
				}
				if m.Role == "user" && strings.Contains(m.Content, "请直接调用 generate_variants") {
					hasNudge = true
				}
			}
			if !hasImg && hasNudge {
				sawNudgeTextOnly = true
			}
			return &llm.ChatResponse{
				Model: "gpt-5.4",
				ToolCalls: []llm.ToolCall{{
					ID: "gv_1", Type: "function",
					Function: llm.FunctionCall{
						Name: "generate_variants",
						Arguments: `{"variants":[
							{"label":"通透自然质感","style_hint":"clean","mode":"patch","recipe_ops":{"tone":{"exposure":0.25,"shadows":20},"detail":{"denoise_chroma":25,"denoise_luma":15}},"local_ops":[{"id":"loc_empty","name":"空层","target":{"kind":"region","region":"subject"},"adjust":{}}]},
							{"label":"电影氛围定调","style_hint":"cinematic","mode":"patch","recipe_ops":{"look":{"look_id":"cinematic_teal_orange","strength":60},"tone":{"contrast":14}}},
							{"label":"富士胶片情绪","style_hint":"film","mode":"patch","recipe_ops":{"look":{"look_id":"fuji_classic_neg","strength":65},"tone":{"highlights":-15}}}
						]}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 500, CompletionTokens: 180},
			}, nil
		},
	}

	orchVar := NewOrchestrator(Config{
		Store: fx.st, Storage: fx.fs, Engine: fx.eng, LLM: mockVarRetry, Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	outVar, err := orchVar.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fx.ten.ID, AssetID: fx.ast.ID, Mode: "variants", Prompt: "你看着办就行",
	})
	if err != nil {
		t.Fatalf("variants nudge retry run failed: %v", err)
	}
	if outVar.Run.Status != "awaiting_selection" {
		t.Fatalf("expected awaiting_selection after nudge retry, got %s (%s)", outVar.Run.Status, outVar.Run.ErrorMsg)
	}
	if !sawPromptReminder || !sawNudgeTextOnly {
		t.Fatalf("expected prompt reminder (%v) and text-only nudge (%v)", sawPromptReminder, sawNudgeTextOnly)
	}
	if len(mockVarRetry.Requests) != 2 {
		t.Fatalf("expected 2 LLM calls (initial text + text-only retry), got %d", len(mockVarRetry.Requests))
	}
	// Verify variants_ready event carries 3 persisted sandbox candidates and empty local_ops was pruned!
	varEvs, err := fx.st.ListAgentEventsAfter(ctx, fx.ten.ID, outVar.Run.ID, 0)
	if err != nil {
		t.Fatalf("ListAgentEventsAfter: %v", err)
	}
	var variantsCount int
	for _, ev := range varEvs {
		if ev.EventType == "variants_ready" {
			var payload struct {
				Variants []struct {
					CandidateID string            `json:"candidate_id"`
					Recipe      recipe.EditRecipe `json:"recipe"`
				} `json:"variants"`
			}
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
				t.Fatalf("unmarshal variants_ready: %v", err)
			}
			variantsCount = len(payload.Variants)
			for _, vc := range payload.Variants {
				if _, gerr := fx.st.GetSandboxCandidate(ctx, fx.ten.ID, vc.CandidateID); gerr != nil {
					t.Fatalf("sandbox candidate %s not persisted: %v", vc.CandidateID, gerr)
				}
			}
			if len(payload.Variants) > 0 && len(payload.Variants[0].Recipe.LocalOps) != 0 {
				t.Fatalf("expected all-zero inert local_op pruned from variant 1, got %+v", payload.Variants[0].Recipe.LocalOps)
			}
		}
	}
	if variantsCount != 3 {
		t.Fatalf("expected 3 variants in variants_ready event, got %d", variantsCount)
	}

	// (e) End-to-end Tier 0a auto_baseline execution: 0 LLM calls, 0 quota used, commits SolveBaseline recipe!
	fxBase := setupHarnessFixture(t)
	llmCalled := false
	orchBase := NewOrchestrator(Config{
		Store: fxBase.st, Storage: fxBase.fs, Engine: fxBase.eng,
		LLM: &llm.MockClient{
			Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
				llmCalled = true
				return nil, nil
			},
		},
		Metrics: metrics.NewRegistry(), ScratchRoot: t.TempDir(),
	})
	outBase, err := orchBase.ExecuteRunSync(ctx, StartRunInput{
		TenantID: fxBase.ten.ID, AssetID: fxBase.ast.ID, Mode: "baseline", Prompt: "光学自动纠偏",
	})
	if err != nil {
		t.Fatalf("auto_baseline run failed: %v", err)
	}
	if llmCalled {
		t.Fatalf("mode=baseline MUST NOT invoke LLM")
	}
	if outBase.Run.Status != "committed" || outBase.Route.Route != RouteRuleFast || outBase.Route.Tier != "tier_0a" {
		t.Fatalf("unexpected auto_baseline outcome: status=%s route=%+v", outBase.Run.Status, outBase.Route)
	}
	tenBase, _ := fxBase.st.GetTenant(ctx, fxBase.ten.ID)
	if tenBase.UsedQuotaUnits != 0 || tenBase.ReservedQuotaUnits != 0 {
		t.Fatalf("auto_baseline MUST consume 0 quota units, got used=%d reserved=%d", tenBase.UsedQuotaUnits, tenBase.ReservedQuotaUnits)
	}
}
