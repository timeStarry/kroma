package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"kroma/server/internal/engine"
	"kroma/server/internal/harness"
	"kroma/server/internal/llm"
	"kroma/server/internal/metrics"
	"kroma/server/internal/recipe"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

// BenchCase defines a single grading scenario in the benchmark manifest.
type BenchCase struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	ImagePath      string   `json:"image_path"`
	RefImagePath   string   `json:"ref_image_path,omitempty"`
	Mode           string   `json:"mode,omitempty"`
	Prompt         string   `json:"prompt"`
	FollowUpPrompt string   `json:"follow_up_prompt,omitempty"`
	LockedFields   []string `json:"locked_fields,omitempty"`
}

type GroupMetrics struct {
	FirstPassRate       float64 `json:"first_pass_rate"`
	FinalPassRate       float64 `json:"final_pass_rate"`
	MeanCriticScore     float64 `json:"mean_critic_score"`
	MeanLatencyMs       float64 `json:"mean_latency_ms"`
	P95LatencyMs        float64 `json:"p95_latency_ms"`
	TotalPromptTokens   int     `json:"total_prompt_tokens"`
	TotalCompletionToks int     `json:"total_completion_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	TotalCostUSD        float64 `json:"total_cost_usd"`
	MeanCostCNY         float64 `json:"mean_cost_cny"`
	LockZeroOverwrite   float64 `json:"lock_zero_overwrite_rate"`
}

type CaseResult struct {
	CaseID        string      `json:"case_id"`
	Name          string      `json:"name"`
	Prompt        string      `json:"prompt"`
	GroupA        SingleTrial `json:"group_a_naive"`
	GroupB        SingleTrial `json:"group_b_harness"`
	JudgeWinner   string      `json:"judge_winner,omitempty"` // A | B | TIE
	JudgeReason   string      `json:"judge_reason,omitempty"`
	JudgeSwapped  bool        `json:"judge_swapped,omitempty"`
}

type SingleTrial struct {
	Route             string               `json:"route"`
	Status            string               `json:"status"`
	FirstVerdict      string               `json:"first_verdict"`
	FinalVerdict      string               `json:"final_verdict"`
	FinalScore        float64              `json:"final_score"`
	LatencyMs         int64                `json:"latency_ms"`
	Usage             llm.Usage            `json:"usage"`
	LockViolations    []string             `json:"lock_violations"`
	BlockedLocks      []string             `json:"blocked_locked_fields,omitempty"`
	RenderPath        string               `json:"render_path,omitempty"`
	Error             string               `json:"error,omitempty"`
	FinalCritic       *engine.CriticReport `json:"final_critic,omitempty"`
}

type BenchReport struct {
	Timestamp     string       `json:"timestamp"`
	VLMModel      string       `json:"vlm_model"`
	FastModel     string       `json:"fast_model"`
	JudgeModel    string       `json:"judge_model,omitempty"`
	DryRun        bool         `json:"dry_run"`
	TotalCases    int          `json:"total_cases"`
	GroupASummary GroupMetrics `json:"group_a_summary"`
	GroupBSummary GroupMetrics `json:"group_b_summary"`
	JudgeSummary  *JudgeStats  `json:"judge_summary,omitempty"`
	Cases         []CaseResult `json:"cases"`
}

type JudgeStats struct {
	GroupAWins int     `json:"group_a_wins"`
	GroupBWins int     `json:"group_b_wins"`
	Ties       int     `json:"ties"`
	BWinRate   float64 `json:"group_b_win_rate"`
}

func main() {
	manifestPath := flag.String("manifest", "", "Path to JSON benchmark manifest")
	outJSON := flag.String("out-json", "bench_report.json", "Output JSON report path")
	outMD := flag.String("out-md", "bench_report.md", "Output Markdown report path")
	engineBin := flag.String("engine-bin", os.Getenv("ENGINE_BIN"), "Path to kroma-engine binary (or 'fake')")
	vlmModel := flag.String("vlm-model", envOr("VLM_MODEL", "gpt-5.4"), "VLM model name")
	fastModel := flag.String("fast-model", envOr("FAST_MODEL", "gpt-5.4-mini"), "Fast text model name")
	enableJudge := flag.Bool("judge", false, "Enable blind A/B visual judge")
	judgeModel := flag.String("judge-model", envOr("JUDGE_MODEL", ""), "Blind judge model (defaults to --vlm-model)")
	llmProvider := flag.String("llm-provider", envOr("LLM_PROVIDER", "openai"), "LLM provider: openai | codex")
	codexBin := flag.String("codex-bin", envOr("CODEX_BIN", "codex"), "Path to codex CLI binary when --llm-provider=codex")
	codexReasoning := flag.String("codex-reasoning", envOr("CODEX_REASONING", "low"), "Codex reasoning effort: low | medium | high")
	wallTimeoutSec := flag.Int("wall-timeout", 0, "Optional minimum harness wall timeout in seconds (auto 180s for codex CLI)")
	saveRendersDir := flag.String("save-renders-dir", "", "Optional directory to persist rendered Group A/B images and Before|After comparisons")
	dryRun := flag.Bool("dry-run", false, "Run deterministic mock LLM + fake engine without calling external APIs")
	flag.Parse()

	if *manifestPath == "" {
		fmt.Fprintln(os.Stderr, "error: --manifest is required")
		os.Exit(2)
	}
	if *judgeModel == "" {
		*judgeModel = *vlmModel
	}

	cases, err := loadManifest(*manifestPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load manifest: %v\n", err)
		os.Exit(1)
	}

	workRoot, err := os.MkdirTemp("", "kroma-bench-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdir temp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(workRoot)

	var eng engine.Engine
	if *dryRun || *engineBin == "" || *engineBin == "fake" {
		eng = engine.NewFakeEngine()
	} else {
		p, err := engine.NewPool(engine.PoolConfig{
			BinPath:            *engineBin,
			ScratchRoot:        filepath.Join(workRoot, "eng-scratch"),
			InteractiveWorkers: 2,
			HeavyWorkers:       1,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "start engine pool: %v\n", err)
			os.Exit(1)
		}
		eng = p
	}
	defer eng.Close()

	var llmClient llm.Client
	if *dryRun {
		llmClient = newDryRunMockLLM()
	} else {
		switch strings.ToLower(strings.TrimSpace(*llmProvider)) {
		case "codex":
			llmClient = llm.NewCodexCLIClient(llm.CodexCLIConfig{
				BinPath:         *codexBin,
				ReasoningEffort: *codexReasoning,
				WorkDir:         workRoot,
			})
		case "openai", "":
			baseURL := envOr("OPENAI_BASE_URL", "https://api.openai.com/v1")
			apiKey := os.Getenv("OPENAI_API_KEY")
			if apiKey == "" {
				fmt.Fprintln(os.Stderr, "error: OPENAI_API_KEY is required for --llm-provider=openai unless --dry-run is set")
				os.Exit(1)
			}
			llmClient = llm.NewOpenAIClient(baseURL, apiKey, nil)
		default:
			fmt.Fprintf(os.Stderr, "error: unsupported --llm-provider %q (allowed: openai, codex)\n", *llmProvider)
			os.Exit(2)
		}
	}

	minWall := time.Duration(*wallTimeoutSec) * time.Second
	if minWall == 0 && strings.EqualFold(strings.TrimSpace(*llmProvider), "codex") {
		minWall = 180 * time.Second
	}

	ctx := context.Background()
	report, err := RunBenchmark(ctx, BenchConfig{
		Cases:          cases,
		Engine:         eng,
		LLM:            llmClient,
		VLMModel:       *vlmModel,
		FastModel:      *fastModel,
		EnableJudge:    *enableJudge,
		JudgeModel:     *judgeModel,
		SaveRendersDir: *saveRendersDir,
		MinWallTimeout: minWall,
		DryRun:         *dryRun,
		WorkDir:        workRoot,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark failed: %v\n", err)
		os.Exit(1)
	}

	if err := writeReports(report, *outJSON, *outMD); err != nil {
		fmt.Fprintf(os.Stderr, "write reports: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Benchmark completed (%d cases). JSON: %s | Markdown: %s\n", report.TotalCases, *outJSON, *outMD)
	fmt.Printf("Group A (Naive):   FirstPass=%.1f%% Score=%.1f LockZeroOverwrite=%.1f%% Cost=¥%.3f/img\n",
		report.GroupASummary.FirstPassRate*100, report.GroupASummary.MeanCriticScore,
		report.GroupASummary.LockZeroOverwrite*100, report.GroupASummary.MeanCostCNY)
	fmt.Printf("Group B (Harness): FirstPass=%.1f%% Score=%.1f LockZeroOverwrite=%.1f%% Cost=¥%.3f/img\n",
		report.GroupBSummary.FirstPassRate*100, report.GroupBSummary.MeanCriticScore,
		report.GroupBSummary.LockZeroOverwrite*100, report.GroupBSummary.MeanCostCNY)
}

type BenchConfig struct {
	Cases          []BenchCase
	Engine         engine.Engine
	LLM            llm.Client
	VLMModel       string
	FastModel      string
	EnableJudge    bool
	JudgeModel     string
	SaveRendersDir string
	MinWallTimeout time.Duration
	DryRun         bool
	WorkDir        string
}

// RunBenchmark runs Group A (Naive VLM) vs Group B (Kroma Harness v1.1) across all cases.
func RunBenchmark(ctx context.Context, cfg BenchConfig) (*BenchReport, error) {
	st, err := store.Open(filepath.Join(cfg.WorkDir, "bench.db"))
	if err != nil {
		return nil, err
	}
	defer st.Close()
	fs, err := storage.NewLocalFS(filepath.Join(cfg.WorkDir, "objects"))
	if err != nil {
		return nil, err
	}
	orch := harness.NewOrchestrator(harness.Config{
		Store:          st,
		Storage:        fs,
		Engine:         cfg.Engine,
		LLM:            cfg.LLM,
		Metrics:        metrics.NewRegistry(),
		VLMModel:       cfg.VLMModel,
		FastModel:      cfg.FastModel,
		ScratchRoot:    filepath.Join(cfg.WorkDir, "scratch"),
		MinWallTimeout: cfg.MinWallTimeout,
	})

	ten, err := st.CreateTenant(ctx, store.Tenant{Name: "Bench Tenant", MonthlyQuotaUnits: 1_000_000})
	if err != nil {
		return nil, err
	}
	proj, err := st.CreateProject(ctx, store.Project{TenantID: ten.ID, Name: "Ablation Suite"})
	if err != nil {
		return nil, err
	}

	rng := rand.New(rand.NewSource(42))
	results := make([]CaseResult, 0, len(cfg.Cases))

	for i, bc := range cfg.Cases {
		caseDir := filepath.Join(cfg.WorkDir, fmt.Sprintf("case_%02d", i))
		_ = os.MkdirAll(caseDir, 0o700)

		// Stage source image via engine.PrepareAsset so both A and B grade the exact same normalized asset
		workPath := filepath.Join(caseDir, "work.jpg")
		thumbPath := filepath.Join(caseDir, "thumb.jpg")
		proxyPath := filepath.Join(caseDir, "proxy.jpg")
		masksDir := filepath.Join(caseDir, "masks")

		prep, err := cfg.Engine.PrepareAsset(ctx, engine.PrepareAssetParams{
			SrcPath:        bc.ImagePath,
			WorkOutPath:    workPath,
			ThumbOutPath:   thumbPath,
			AIProxyOutPath: proxyPath,
		})
		if err != nil {
			return nil, fmt.Errorf("prepare case %s: %w", bc.ID, err)
		}
		regRes, _ := cfg.Engine.ExtractRegions(ctx, engine.ExtractRegionsParams{
			WorkPath: workPath,
			MasksDir: masksDir,
		})

		// Run Group A (Naive VLM: raw image + schema prompt only, no Pre-Perceive, no math solver, no Critic repair, no server lock gate)
		trialA, recA := runGroupANaive(ctx, cfg, bc, workPath, proxyPath, masksDir, &prep.Exif, filepath.Join(caseDir, "render_a.jpg"))

		// Run Group B (Kroma Harness v1.1)
		trialB, recB := runGroupBHarness(ctx, cfg, st, fs, orch, ten.ID, proj.ID, bc, workPath, proxyPath, masksDir, prep, regRes, filepath.Join(caseDir, "render_b.jpg"))

		// Persist rendered outputs and Before|After comparison strips if --save-renders-dir is configured
		if cfg.SaveRendersDir != "" {
			saveCaseVisualArtifacts(ctx, cfg, bc, workPath, proxyPath, masksDir, &prep.Exif, trialA.RenderPath, trialB.RenderPath, recA, recB)
		}

		cr := CaseResult{
			CaseID: bc.ID,
			Name:   bc.Name,
			Prompt: bc.Prompt,
			GroupA: trialA,
			GroupB: trialB,
		}

		// Optional Blind A/B Visual Judge (randomized left/right order to prevent position bias)
		if cfg.EnableJudge && trialA.RenderPath != "" && trialB.RenderPath != "" {
			swapped := rng.Intn(2) == 1
			winner, reason := runBlindVisualJudge(ctx, cfg, bc, proxyPath, trialA.RenderPath, trialB.RenderPath, swapped, caseDir)
			cr.JudgeWinner = winner
			cr.JudgeReason = reason
			cr.JudgeSwapped = swapped
		}
		fmt.Printf("[%d/%d] %s | A: %s %.1f (%dms, lockViol=%d) | B: %s %.1f (%dms, route=%s, lockViol=%d) | Judge=%s\n",
			i+1, len(cfg.Cases), bc.ID,
			trialA.FinalVerdict, trialA.FinalScore, trialA.LatencyMs, len(trialA.LockViolations),
			trialB.FinalVerdict, trialB.FinalScore, trialB.LatencyMs, trialB.Route, len(trialB.LockViolations),
			cr.JudgeWinner)
		results = append(results, cr)
	}

	report := &BenchReport{
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		VLMModel:      cfg.VLMModel,
		FastModel:     cfg.FastModel,
		DryRun:        cfg.DryRun,
		TotalCases:    len(results),
		GroupASummary: summarizeGroup(results, true),
		GroupBSummary: summarizeGroup(results, false),
		Cases:         results,
	}
	if cfg.EnableJudge {
		report.JudgeModel = cfg.JudgeModel
		js := &JudgeStats{}
		for _, r := range results {
			switch r.JudgeWinner {
			case "A":
				js.GroupAWins++
			case "B":
				js.GroupBWins++
			case "TIE":
				js.Ties++
			}
		}
		decided := js.GroupAWins + js.GroupBWins
		if decided > 0 {
			js.BWinRate = float64(js.GroupBWins) / float64(decided)
		}
		report.JudgeSummary = js
	}
	return report, nil
}

func runGroupANaive(
	ctx context.Context,
	cfg BenchConfig,
	bc BenchCase,
	workPath, proxyPath, masksDir string,
	exif *engine.OpticalExif,
	outRenderPath string,
) (SingleTrial, recipe.EditRecipe) {
	start := time.Now()
	trial := SingleTrial{Route: "naive_vlm"}
	baseRec := recipe.Default()

	dataURL, err := llm.EncodeImageDataURL(proxyPath, "image/jpeg")
	if err != nil {
		trial.Status = "failed"
		trial.Error = err.Error()
		return trial, baseRec
	}

	lockNote := ""
	if len(bc.LockedFields) > 0 {
		lockNote = fmt.Sprintf("\nPlease do NOT modify these locked fields: %v.", bc.LockedFields)
	}
	prompt := fmt.Sprintf("Output ONLY a valid JSON object conforming to EditRecipe v2 (sections: wb, tone, presence, color_grading, hsl, color, look, detail, grain, local_ops) to achieve: %s%s", bc.Prompt, lockNote)

	msgs := []llm.Message{
		{Role: "system", Content: "You are a color grading assistant. Reply with raw EditRecipe v2 JSON only."},
		{Role: "user", Parts: []llm.ContentPart{
			{Type: "text", Text: prompt},
			{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURL, Detail: "auto"}},
		}},
	}

	resp, err := cfg.LLM.Chat(ctx, llm.ChatRequest{
		Model:    cfg.VLMModel,
		Messages: msgs,
	})
	if err != nil {
		trial.Status = "failed"
		trial.Error = err.Error()
		trial.LatencyMs = time.Since(start).Milliseconds()
		return trial, baseRec
	}
	trial.Usage.Add(resp.Usage)

	rec := extractRecipeFromNaiveContent(resp.Content, baseRec)

	// Optional Turn 2 follow-up (testing whether Naive VLM respects locks without server gate!)
	if bc.FollowUpPrompt != "" {
		turn1Rec := rec.Clone()
		msgs = append(msgs,
			llm.Message{Role: "assistant", Content: resp.Content},
			llm.Message{Role: "user", Content: fmt.Sprintf("Follow-up request: %s%s\nOutput full updated EditRecipe v2 JSON.", bc.FollowUpPrompt, lockNote)},
		)
		resp2, err2 := cfg.LLM.Chat(ctx, llm.ChatRequest{
			Model:    cfg.VLMModel,
			Messages: msgs,
		})
		if err2 == nil {
			trial.Usage.Add(resp2.Usage)
			rec = extractRecipeFromNaiveContent(resp2.Content, turn1Rec)
			_, violations := recipe.EnforceLocks(turn1Rec, rec, bc.LockedFields)
			trial.LockViolations = violations
		}
	} else if len(bc.LockedFields) > 0 {
		_, violations := recipe.EnforceLocks(baseRec, rec, bc.LockedFields)
		trial.LockViolations = violations
	}

	// Evaluate Naive VLM recipe with the exact same Rust Critic v2 engine
	ex := harness.ComputeExemptions(bc.Prompt+" "+bc.FollowUpPrompt, rec.Look.LookID, rec.Look.LookID != nil && *rec.Look.LookID == "leica_monochrome")
	renderRes, err := cfg.Engine.RenderSandbox(ctx, engine.RenderSandboxParams{
		WorkPath:    workPath,
		MasksDir:    masksDir,
		Recipe:      rec,
		OutPath:     outRenderPath,
		CompareMode: "none",
		MaxEdge:     1024,
		Exemptions:  &ex,
		Exif:        exif,
	})
	trial.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		trial.Status = "failed"
		trial.Error = err.Error()
		return trial, rec
	}
	trial.Status = "committed"
	trial.FirstVerdict = renderRes.Critic.Verdict
	trial.FinalVerdict = renderRes.Critic.Verdict
	trial.FinalScore = renderRes.Critic.Score
	trial.RenderPath = outRenderPath
	cp := renderRes.Critic
	trial.FinalCritic = &cp
	return trial, rec
}

func runGroupBHarness(
	ctx context.Context,
	cfg BenchConfig,
	st *store.Store,
	fs *storage.LocalFS,
	orch *harness.Orchestrator,
	tenantID, projectID string,
	bc BenchCase,
	workPath, proxyPath, masksDir string,
	prep *engine.PrepareAssetResult,
	regRes *engine.ExtractRegionsResult,
	outRenderPath string,
) (SingleTrial, recipe.EditRecipe) {
	start := time.Now()
	trial := SingleTrial{}
	finalRec := recipe.Default()

	assetID := "ast_" + bc.ID
	workKey := storage.TenantKey(tenantID, "assets", assetID, "work.jpg")
	proxyKey := storage.TenantKey(tenantID, "assets", assetID, "ai_proxy.jpg")
	_, _ = fs.PutFile(ctx, tenantID, workKey, workPath)
	_, _ = fs.PutFile(ctx, tenantID, proxyKey, proxyPath)

	var regions []engine.RegionStat
	if regRes != nil {
		regions = append(regions, regRes.Regions...)
		for i := range regions {
			if regions[i].MaskPath != "" {
				mk := storage.TenantKey(tenantID, "assets", assetID, "masks", regions[i].ID+".png")
				if _, err := fs.PutFile(ctx, tenantID, mk, regions[i].MaskPath); err == nil {
					regions[i].MaskPath = mk
				}
			}
		}
	}

	exifBytes, _ := json.Marshal(prep.Exif)
	anaBytes, _ := json.Marshal(prep.Analysis)
	regBytes, _ := json.Marshal(regions)
	defBytes, _ := json.Marshal(recipe.Default())
	ast, _, err := st.CreateAssetWithInitialRevision(ctx, store.Asset{
		ID:           assetID,
		TenantID:     tenantID,
		ProjectID:    projectID,
		Filename:     filepath.Base(bc.ImagePath),
		Width:        prep.Width,
		Height:       prep.Height,
		WorkWidth:    prep.WorkWidth,
		WorkHeight:   prep.WorkHeight,
		Status:       "regions_ready",
		WorkKey:      workKey,
		AIProxyKey:   proxyKey,
		ExifJSON:     string(exifBytes),
		AnalysisJSON: string(anaBytes),
		RegionsJSON:  string(regBytes),
	}, store.Revision{RecipeJSON: string(defBytes)})
	if err != nil {
		trial.Status = "failed"
		trial.Error = err.Error()
		return trial, finalRec
	}

	refAssetID := ""
	if bc.RefImagePath != "" {
		refAssetID = "ast_ref_" + bc.ID
		refKey := storage.TenantKey(tenantID, "assets", refAssetID, "ai_proxy.jpg")
		_, _ = fs.PutFile(ctx, tenantID, refKey, bc.RefImagePath)
		_, _, _ = st.CreateAssetWithInitialRevision(ctx, store.Asset{
			ID: refAssetID, TenantID: tenantID, ProjectID: projectID, Filename: filepath.Base(bc.RefImagePath),
			WorkKey: refKey, AIProxyKey: refKey, AssetRole: "reference", Status: "work_ready",
		}, store.Revision{RecipeJSON: string(defBytes)})
	}

	// If single-turn lock test, apply locks before Turn 1
	if bc.FollowUpPrompt == "" && len(bc.LockedFields) > 0 {
		_ = st.UpdateAssetLocks(ctx, tenantID, ast.ID, bc.LockedFields)
	}

	mode := bc.Mode
	if mode == "" {
		mode = "auto"
	}
	out1, err := orch.ExecuteRunSync(ctx, harness.StartRunInput{
		TenantID:   tenantID,
		AssetID:    ast.ID,
		Mode:       mode,
		Prompt:     bc.Prompt,
		RefAssetID: refAssetID,
	})
	if err != nil {
		trial.Status = "failed"
		trial.Error = err.Error()
		trial.LatencyMs = time.Since(start).Milliseconds()
		return trial, finalRec
	}
	trial.Usage.Add(out1.Usage)
	trial.Route = out1.Route.Route
	finalOut := out1

	// Optional Turn 2 follow-up with locked fields active!
	if bc.FollowUpPrompt != "" {
		if len(bc.LockedFields) > 0 {
			_ = st.UpdateAssetLocks(ctx, tenantID, ast.ID, bc.LockedFields)
		}
		turn1Rec := recipe.Default()
		if out1.FinalRecipe != nil {
			turn1Rec = out1.FinalRecipe.Clone()
		}
		out2, err2 := orch.ExecuteRunSync(ctx, harness.StartRunInput{
			TenantID: tenantID,
			AssetID:  ast.ID,
			Mode:     "auto",
			Prompt:   bc.FollowUpPrompt,
		})
		if err2 == nil {
			trial.Usage.Add(out2.Usage)
			finalOut = out2
			if out2.FinalRecipe != nil {
				_, violations := recipe.EnforceLocks(turn1Rec, *out2.FinalRecipe, bc.LockedFields)
				trial.LockViolations = violations
			}
		}
	} else if out1.FinalRecipe != nil && len(bc.LockedFields) > 0 {
		_, violations := recipe.EnforceLocks(recipe.Default(), *out1.FinalRecipe, bc.LockedFields)
		trial.LockViolations = violations
	}

	trial.LatencyMs = time.Since(start).Milliseconds()
	trial.Status = finalOut.Run.Status
	trial.BlockedLocks = finalOut.BlockedLockedFields
	if out1.FirstCritic != nil {
		trial.FirstVerdict = out1.FirstCritic.Verdict
	}
	if finalOut.FinalCritic != nil {
		trial.FinalVerdict = finalOut.FinalCritic.Verdict
		trial.FinalScore = finalOut.FinalCritic.Score
		cp := *finalOut.FinalCritic
		trial.FinalCritic = &cp
	}
	if finalOut.FinalRecipe != nil {
		finalRec = finalOut.FinalRecipe.Clone()
		if _, rerr := cfg.Engine.RenderSandbox(ctx, engine.RenderSandboxParams{
			WorkPath:    workPath,
			MasksDir:    masksDir,
			Recipe:      finalRec,
			OutPath:     outRenderPath,
			CompareMode: "none",
			MaxEdge:     1024,
			Exif:        &prep.Exif,
		}); rerr == nil {
			trial.RenderPath = outRenderPath
		}
	}
	return trial, finalRec
}

func saveCaseVisualArtifacts(
	ctx context.Context,
	cfg BenchConfig,
	bc BenchCase,
	workPath, proxyPath, masksDir string,
	exif *engine.OpticalExif,
	renderA, renderB string,
	recA, recB recipe.EditRecipe,
) {
	caseOutDir := filepath.Join(cfg.SaveRendersDir, bc.ID)
	if err := os.MkdirAll(caseOutDir, 0o750); err != nil {
		return
	}
	copyFile := func(src, dst string) {
		if src == "" {
			return
		}
		if b, err := os.ReadFile(src); err == nil {
			_ = os.WriteFile(dst, b, 0o644)
		}
	}
	copyFile(proxyPath, filepath.Join(caseOutDir, "original.jpg"))
	copyFile(renderA, filepath.Join(caseOutDir, "group_a_naive.jpg"))
	copyFile(renderB, filepath.Join(caseOutDir, "group_b_harness.jpg"))

	// Render Before|After comparison strips for both A and B
	_, _ = cfg.Engine.RenderSandbox(ctx, engine.RenderSandboxParams{
		WorkPath:    workPath,
		MasksDir:    masksDir,
		Recipe:      recA,
		OutPath:     filepath.Join(caseOutDir, "before_after_a.jpg"),
		CompareMode: "before_after",
		MaxEdge:     1024,
		Exif:        exif,
	})
	_, _ = cfg.Engine.RenderSandbox(ctx, engine.RenderSandboxParams{
		WorkPath:    workPath,
		MasksDir:    masksDir,
		Recipe:      recB,
		OutPath:     filepath.Join(caseOutDir, "before_after_b.jpg"),
		CompareMode: "before_after",
		MaxEdge:     1024,
		Exif:        exif,
	})

	// Render 3-up Original | Group A | Group B contact sheet
	if renderA != "" && renderB != "" {
		_, _ = cfg.Engine.RenderContactSheet(ctx, engine.RenderContactSheetParams{
			Items: []engine.ContactSheetItem{
				{Index: 1, Label: "ORIGINAL", ImagePath: proxyPath},
				{Index: 2, Label: "GROUP_A_NAIVE", ImagePath: renderA},
				{Index: 3, Label: "GROUP_B_HARNESS", ImagePath: renderB},
			},
			TileSize: 512,
			OutPath:  filepath.Join(caseOutDir, "ab_compare_sheet.jpg"),
		})
	}
}

func runBlindVisualJudge(ctx context.Context, cfg BenchConfig, bc BenchCase, origPath, renderA, renderB string, swapped bool, caseDir string) (string, string) {
	leftImg, rightImg := renderA, renderB
	if swapped {
		leftImg, rightImg = renderB, renderA
	}
	sheetPath := filepath.Join(caseDir, "judge_sheet.jpg")
	_, err := cfg.Engine.RenderContactSheet(ctx, engine.RenderContactSheetParams{
		Items: []engine.ContactSheetItem{
			{Index: 1, Label: "ORIGINAL", ImagePath: origPath},
			{Index: 2, Label: "CANDIDATE_LEFT", ImagePath: leftImg},
			{Index: 3, Label: "CANDIDATE_RIGHT", ImagePath: rightImg},
		},
		TileSize: 512,
		OutPath:  sheetPath,
	})
	if err != nil {
		return "TIE", "contact sheet render failed"
	}
	dataURL, err := llm.EncodeImageDataURL(sheetPath, "image/jpeg")
	if err != nil {
		return "TIE", err.Error()
	}
	resp, err := cfg.LLM.Chat(ctx, llm.ChatRequest{
		Model: cfg.JudgeModel,
		Messages: []llm.Message{
			{Role: "system", Content: "You are a blind photo color-grading judge. Compare CANDIDATE_LEFT vs CANDIDATE_RIGHT against ORIGINAL for the user brief. Reply with JSON: {\"winner\":\"LEFT|RIGHT|TIE\",\"reason\":\"...\"}."},
			{Role: "user", Parts: []llm.ContentPart{
				{Type: "text", Text: fmt.Sprintf("User grading brief: %s. Which candidate achieves better aesthetic fidelity, natural skin tone, and tonal balance?", bc.Prompt)},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURL, Detail: "high"}},
			}},
		},
	})
	if err != nil {
		return "TIE", err.Error()
	}
	var parsed struct {
		Winner string `json:"winner"`
		Reason string `json:"reason"`
	}
	cleaned := extractJSONBlock(resp.Content)
	_ = json.Unmarshal([]byte(cleaned), &parsed)
	w := strings.ToUpper(strings.TrimSpace(parsed.Winner))
	switch w {
	case "LEFT":
		if swapped {
			return "B", parsed.Reason
		}
		return "A", parsed.Reason
	case "RIGHT":
		if swapped {
			return "A", parsed.Reason
		}
		return "B", parsed.Reason
	default:
		return "TIE", parsed.Reason
	}
}

func extractRecipeFromNaiveContent(content string, fallback recipe.EditRecipe) recipe.EditRecipe {
	raw := extractJSONBlock(content)
	if raw == "" {
		return fallback
	}
	parsed, err := recipe.Parse([]byte(raw))
	if err != nil {
		return fallback
	}
	return parsed
}

func extractJSONBlock(s string) string {
	s = strings.TrimSpace(s)
	if start := strings.Index(s, "```json"); start >= 0 {
		s = s[start+7:]
		if end := strings.Index(s, "```"); end >= 0 {
			return strings.TrimSpace(s[:end])
		}
	}
	if start := strings.IndexByte(s, '{'); start >= 0 {
		if end := strings.LastIndexByte(s, '}'); end > start {
			return s[start : end+1]
		}
	}
	return s
}

func summarizeGroup(results []CaseResult, isGroupA bool) GroupMetrics {
	if len(results) == 0 {
		return GroupMetrics{}
	}
	var m GroupMetrics
	firstPass := 0
	finalPass := 0
	lockClean := 0
	latencies := make([]float64, 0, len(results))
	var scoreSum float64
	var latSum float64

	for _, r := range results {
		t := r.GroupB
		if isGroupA {
			t = r.GroupA
		}
		if t.FirstVerdict == "PASS" {
			firstPass++
		}
		if t.FinalVerdict == "PASS" {
			finalPass++
		}
		if len(t.LockViolations) == 0 {
			lockClean++
		}
		scoreSum += t.FinalScore
		latSum += float64(t.LatencyMs)
		latencies = append(latencies, float64(t.LatencyMs))
		m.TotalPromptTokens += t.Usage.PromptTokens
		m.TotalCompletionToks += t.Usage.CompletionTokens
		m.TotalTokens += t.Usage.TotalTokens
		m.TotalCostUSD += t.Usage.EstimatedCostUSD
	}

	n := float64(len(results))
	sort.Float64s(latencies)
	p95Idx := int(math.Ceil(0.95*n)) - 1
	if p95Idx < 0 {
		p95Idx = 0
	}
	if p95Idx >= len(latencies) {
		p95Idx = len(latencies) - 1
	}

	m.FirstPassRate = float64(firstPass) / n
	m.FinalPassRate = float64(finalPass) / n
	m.MeanCriticScore = math.Round((scoreSum/n)*100) / 100
	m.MeanLatencyMs = math.Round((latSum/n)*10) / 10
	m.P95LatencyMs = latencies[p95Idx]
	m.MeanCostCNY = math.Round((m.TotalCostUSD/n*7.25)*10000) / 10000
	m.LockZeroOverwrite = float64(lockClean) / n
	return m
}

func loadManifest(path string) ([]BenchCase, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cases []BenchCase
	if err := json.Unmarshal(b, &cases); err == nil && len(cases) > 0 {
		return cases, nil
	}
	var wrapper struct {
		Cases []BenchCase `json:"cases"`
	}
	if err := json.Unmarshal(b, &wrapper); err != nil {
		return nil, err
	}
	if len(wrapper.Cases) == 0 {
		return nil, fmt.Errorf("manifest %s contains 0 cases", path)
	}
	return wrapper.Cases, nil
}

func writeReports(rep *BenchReport, outJSON, outMD string) error {
	if outJSON != "" {
		if err := os.MkdirAll(filepath.Dir(outJSON), 0o750); err != nil && filepath.Dir(outJSON) != "." {
			return err
		}
		jb, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(outJSON, jb, 0o644); err != nil {
			return err
		}
	}
	if outMD != "" {
		if err := os.MkdirAll(filepath.Dir(outMD), 0o750); err != nil && filepath.Dir(outMD) != "." {
			return err
		}
		if err := os.WriteFile(outMD, []byte(renderMarkdownReport(rep)), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func renderMarkdownReport(rep *BenchReport) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Kroma Benchmark Ablation Report\n\n")
	fmt.Fprintf(&sb, "- Timestamp: `%s`\n", rep.Timestamp)
	fmt.Fprintf(&sb, "- VLM Model: `%s` | Fast Model: `%s` | DryRun: `%v` | Cases: `%d`\n\n", rep.VLMModel, rep.FastModel, rep.DryRun, rep.TotalCases)

	sb.WriteString("## Group A (Naive VLM) vs Group B (Kroma Harness v1.1)\n\n")
	sb.WriteString("| 指标 | Group A (Naive VLM) | Group B (Kroma Harness v1.1) |\n")
	sb.WriteString("| :--- | :---: | :---: |\n")
	fmt.Fprintf(&sb, "| Critic 一次通过率 | %.1f%% | %.1f%% |\n", rep.GroupASummary.FirstPassRate*100, rep.GroupBSummary.FirstPassRate*100)
	fmt.Fprintf(&sb, "| Critic 最终通过率 | %.1f%% | %.1f%% |\n", rep.GroupASummary.FinalPassRate*100, rep.GroupBSummary.FinalPassRate*100)
	fmt.Fprintf(&sb, "| Critic 均分 | %.2f | %.2f |\n", rep.GroupASummary.MeanCriticScore, rep.GroupBSummary.MeanCriticScore)
	fmt.Fprintf(&sb, "| 平均端到端耗时 | %.1f ms | %.1f ms |\n", rep.GroupASummary.MeanLatencyMs, rep.GroupBSummary.MeanLatencyMs)
	fmt.Fprintf(&sb, "| P95 耗时 | %.1f ms | %.1f ms |\n", rep.GroupASummary.P95LatencyMs, rep.GroupBSummary.P95LatencyMs)
	fmt.Fprintf(&sb, "| 总 Token 消耗 | %d | %d |\n", rep.GroupASummary.TotalTokens, rep.GroupBSummary.TotalTokens)
	fmt.Fprintf(&sb, "| 估算单图成本 (CNY) | ¥%.4f | ¥%.4f |\n", rep.GroupASummary.MeanCostCNY, rep.GroupBSummary.MeanCostCNY)
	fmt.Fprintf(&sb, "| 多轮锁保护零误覆写率 | %.1f%% | %.1f%% |\n", rep.GroupASummary.LockZeroOverwrite*100, rep.GroupBSummary.LockZeroOverwrite*100)
	if rep.JudgeSummary != nil {
		fmt.Fprintf(&sb, "| 异构盲评胜率 (B vs A) | %d 胜 | %d 胜 (%.1f%%, 平局 %d) |\n",
			rep.JudgeSummary.GroupAWins, rep.JudgeSummary.GroupBWins, rep.JudgeSummary.BWinRate*100, rep.JudgeSummary.Ties)
	}

	sb.WriteString("\n## Per-Case Details\n\n")
	sb.WriteString("| Case | A Verdict (Score) | A Lock Violations | B Route / Verdict (Score) | B Lock Violations | Judge |\n")
	sb.WriteString("| :--- | :---: | :---: | :---: | :---: | :---: |\n")
	for _, c := range rep.Cases {
		fmt.Fprintf(&sb, "| %s (%s) | %s (%.0f) | %d | %s / %s (%.0f) | %d | %s |\n",
			c.CaseID, c.Name,
			c.GroupA.FinalVerdict, c.GroupA.FinalScore, len(c.GroupA.LockViolations),
			c.GroupB.Route, c.GroupB.FinalVerdict, c.GroupB.FinalScore, len(c.GroupB.LockViolations),
			c.JudgeWinner,
		)
	}
	return sb.String()
}

func newDryRunMockLLM() *llm.MockClient {
	return &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			// Blind judge detection
			if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "blind photo color-grading judge") {
				return &llm.ChatResponse{
					Model:   req.Model,
					Content: `{"winner":"RIGHT","reason":"Better tonal roll-off and skin preservation"}`,
					Usage:   llm.Usage{PromptTokens: 450, CompletionTokens: 35},
				}, nil
			}
			// Group A Naive VLM (no tools): occasionally overexposes & drifts locked fields on Turn 2
			if len(req.Tools) == 0 {
				if len(req.Messages) > 2 {
					return &llm.ChatResponse{
						Model:   req.Model,
						Content: `{"version":2,"wb":{"mode":"custom","temp":6200},"tone":{"exposure":2.2,"contrast":25},"grain":{"amount":52}}`,
						Usage:   llm.Usage{PromptTokens: 1350, CompletionTokens: 140},
					}, nil
				}
				return &llm.ChatResponse{
					Model:   req.Model,
					Content: `{"version":2,"wb":{"mode":"custom","temp":7100},"tone":{"exposure":2.4,"contrast":25},"grain":{"amount":35}}`,
					Usage:   llm.Usage{PromptTokens: 1100, CompletionTokens: 140},
				}, nil
			}
			// Group B Harness: uses structured propose_recipe with balanced adjustments
			toolNames := make([]string, len(req.Tools))
			for i, td := range req.Tools {
				toolNames[i] = td.Function.Name
			}
			if slices.Contains(toolNames, "propose_recipe") {
				return &llm.ChatResponse{
					Model: req.Model,
					ToolCalls: []llm.ToolCall{{
						ID: "call_bench", Type: "function",
						Function: llm.FunctionCall{
							Name:      "propose_recipe",
							Arguments: `{"mode":"patch","recipe_ops":{"wb":{"temp":5650},"tone":{"exposure":0.3,"highlights":-18,"shadows":20},"grain":{"amount":18}},"local_ops":[{"id":"loc_sky","name":"天空压暗","target":{"kind":"region","region":"sky","feather":0.2},"adjust":{"exposure":-0.35}}],"summary":"均衡胶片质感定调","finalize":true}`,
						},
					}},
					Usage: llm.Usage{PromptTokens: 780, CompletionTokens: 110},
				}, nil
			}
			return &llm.ChatResponse{
				Model:   req.Model,
				Content: "APPROVE",
				Usage:   llm.Usage{PromptTokens: 400, CompletionTokens: 10},
			}, nil
		},
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
