package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"kroma/server/internal/engine"
	"kroma/server/internal/llm"
	"kroma/server/internal/metrics"
	"kroma/server/internal/recipe"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

// EventBroker fans out live persisted AgentEvents to active SSE subscribers per run_id.
type EventBroker struct {
	mu   sync.RWMutex
	subs map[string]map[chan store.AgentEvent]struct{}
}

func NewEventBroker() *EventBroker {
	return &EventBroker{subs: make(map[string]map[chan store.AgentEvent]struct{})}
}

func (b *EventBroker) Subscribe(runID string) (ch chan store.AgentEvent, unsubscribe func()) {
	ch = make(chan store.AgentEvent, 64)
	b.mu.Lock()
	if b.subs[runID] == nil {
		b.subs[runID] = make(map[chan store.AgentEvent]struct{})
	}
	b.subs[runID][ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if m, ok := b.subs[runID]; ok {
			delete(m, ch)
			if len(m) == 0 {
				delete(b.subs, runID)
			}
		}
		b.mu.Unlock()
	}
}

func (b *EventBroker) Publish(ev store.AgentEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs[ev.RunID] {
		select {
		case ch <- ev:
		default:
			// Slow consumer; events remain persisted in SQLite for Last-Event-ID replay.
		}
	}
}

// Config holds Orchestrator dependencies.
type Config struct {
	Store       *store.Store
	Storage     storage.ObjectStore
	Engine      engine.Engine
	LLM         llm.Client
	Metrics     *metrics.Registry
	VLMModel    string
	FastModel   string
	ScratchRoot string
	SandboxTTL  time.Duration
	Logger      *slog.Logger
}

// Orchestrator executes the Kroma Bounded Agent Harness v1.1 state machine.
type Orchestrator struct {
	store       *store.Store
	storage     storage.ObjectStore
	engine      engine.Engine
	llm         llm.Client
	metrics     *metrics.Registry
	vlmModel    string
	fastModel   string
	scratchRoot string
	sandboxTTL  time.Duration
	logger      *slog.Logger
	Broker      *EventBroker

	activeCancels sync.Map // runID -> context.CancelFunc
}

func NewOrchestrator(cfg Config) *Orchestrator {
	if cfg.VLMModel == "" {
		cfg.VLMModel = "gpt-5.4"
	}
	if cfg.FastModel == "" {
		cfg.FastModel = "gpt-5.4-mini"
	}
	if cfg.SandboxTTL <= 0 {
		cfg.SandboxTTL = 24 * time.Hour
	}
	if cfg.ScratchRoot == "" {
		cfg.ScratchRoot = filepath.Join(os.TempDir(), "kroma-harness-scratch")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Orchestrator{
		store:       cfg.Store,
		storage:     cfg.Storage,
		engine:      cfg.Engine,
		llm:         cfg.LLM,
		metrics:     cfg.Metrics,
		vlmModel:    cfg.VLMModel,
		fastModel:   cfg.FastModel,
		scratchRoot: cfg.ScratchRoot,
		sandboxTTL:  cfg.SandboxTTL,
		logger:      cfg.Logger,
		Broker:      NewEventBroker(),
	}
}

// StartRunInput carries the validated request parameters for an Agent run.
type StartRunInput struct {
	TenantID       string
	AssetID        string
	BatchID        string
	BaseRevisionID string
	Mode           string // auto | standard | variants | reference | batch_audit
	Prompt         string
	RefAssetID     string
}

// RunOutcome summarizes the completed harness execution (used by ExecuteRunSync & kroma-bench).
type RunOutcome struct {
	Run                 store.AgentRun       `json:"run"`
	Route               RouteDecision        `json:"route"`
	FinalRecipe         *recipe.EditRecipe   `json:"final_recipe,omitempty"`
	FinalCritic         *engine.CriticReport `json:"final_critic,omitempty"`
	FirstCritic         *engine.CriticReport `json:"first_critic,omitempty"`
	BlockedLockedFields []string             `json:"blocked_locked_fields,omitempty"`
	DiffChips           []recipe.DiffChip    `json:"diff_chips,omitempty"`
	Usage               llm.Usage            `json:"usage"`
	ElapsedMs           int64                `json:"elapsed_ms"`
}

// StartRun validates tenancy, classifies intent, atomically reserves quota, creates the
// agent_runs record, and starts asynchronous execution.
func (o *Orchestrator) StartRun(ctx context.Context, in StartRunInput) (store.AgentRun, RouteDecision, error) {
	run, decision, err := o.prepareRun(ctx, in)
	if err != nil {
		return store.AgentRun{}, RouteDecision{}, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	o.activeCancels.Store(run.ID, cancel)
	go func() {
		defer cancel()
		defer o.activeCancels.Delete(run.ID)
		_ = o.executePreparedRun(runCtx, run, decision)
	}()
	return run, decision, nil
}

// ExecuteRunSync runs the full harness state machine synchronously (for tests & kroma-bench).
func (o *Orchestrator) ExecuteRunSync(ctx context.Context, in StartRunInput) (*RunOutcome, error) {
	run, decision, err := o.prepareRun(ctx, in)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	o.activeCancels.Store(run.ID, cancel)
	defer cancel()
	defer o.activeCancels.Delete(run.ID)
	return o.executePreparedRun(runCtx, run, decision), nil
}

// CancelRun immediately cancels an active run context (which also kills any in-flight Rust worker).
func (o *Orchestrator) CancelRun(tenantID, runID string) bool {
	if _, err := o.store.GetAgentRun(context.Background(), tenantID, runID); err != nil {
		return false
	}
	if fn, ok := o.activeCancels.Load(runID); ok {
		fn.(context.CancelFunc)()
		return true
	}
	return false
}

func (o *Orchestrator) prepareRun(ctx context.Context, in StartRunInput) (store.AgentRun, RouteDecision, error) {
	asset, err := o.store.GetAsset(ctx, in.TenantID, in.AssetID)
	if err != nil {
		return store.AgentRun{}, RouteDecision{}, err
	}
	baseRevID := in.BaseRevisionID
	if baseRevID == "" {
		baseRevID = asset.HeadRevisionID
	} else {
		rev, err := o.store.GetRevision(ctx, in.TenantID, baseRevID)
		if err != nil || rev.AssetID != asset.ID {
			return store.AgentRun{}, RouteDecision{}, store.ErrNotFound
		}
	}
	if in.RefAssetID != "" {
		if _, err := o.store.GetAsset(ctx, in.TenantID, in.RefAssetID); err != nil {
			return store.AgentRun{}, RouteDecision{}, fmt.Errorf("reference asset: %w", err)
		}
	}

	looks := engine.BuiltinLooks()
	decision := ClassifyIntent(in.Prompt, in.Mode, in.RefAssetID, looks)

	runID := fmt.Sprintf("run_%d", time.Now().UTC().UnixNano())
	// Atomic quota pre-reservation inside single writeDB BEGIN IMMEDIATE tx (zero TOCTOU).
	if decision.Budget.ReserveQuotaUnits > 0 {
		if _, err := o.store.ReserveQuota(ctx, in.TenantID, runID, decision.Budget.ReserveQuotaUnits); err != nil {
			return store.AgentRun{}, decision, err
		}
	}

	run, err := o.store.CreateAgentRun(ctx, store.AgentRun{
		ID:             runID,
		TenantID:       in.TenantID,
		AssetID:        in.AssetID,
		BatchID:        in.BatchID,
		BaseRevisionID: baseRevID,
		Mode:           in.Mode,
		Route:          decision.Route,
		Prompt:         in.Prompt,
		RefAssetID:     in.RefAssetID,
		Status:         "running",
	})
	if err != nil {
		_ = o.store.SettleQuota(context.Background(), in.TenantID, runID, 0)
		return store.AgentRun{}, decision, err
	}
	return run, decision, nil
}

type candidateRecord struct {
	ID                  string
	Recipe              recipe.EditRecipe
	Critic              engine.CriticReport
	RegionAfterStats    []engine.RegionStat
	DiffChips           []recipe.DiffChip
	BlockedLockedFields []string
	ClampedFields       []string
	PreviewKey          string
	CompareKey          string
	CompareLocalPath    string
	Summary             string
}

type prePerceiveData struct {
	Asset           store.Asset
	BaseRevision    store.Revision
	BaseRecipe      recipe.EditRecipe
	LockedFields    []string
	Exif            engine.OpticalExif
	Analysis        engine.Analysis
	Regions         []engine.RegionStat
	RecentRevisions []store.Revision
	TasteProfile    string
	WorkLocalPath   string
	MasksLocalDir   string
	ProxyLocalPath  string
	RefLocalPath    string
	CustomLooks     []store.CustomLook
	BuiltinLooks    []engine.LookInfo
}

func (o *Orchestrator) executePreparedRun(parentCtx context.Context, run store.AgentRun, decision RouteDecision) *RunOutcome {
	start := time.Now()
	outcome := &RunOutcome{Run: run, Route: decision}
	var usage llm.Usage
	terminalStatus := "failed"
	resultRevID := ""
	errMsg := ""

	// Enforce per-route wall timeout
	ctx, cancel := context.WithTimeout(parentCtx, decision.Budget.WallTimeout)
	defer cancel()

	// Guaranteed atomic quota settlement, metrics recording, run update & terminal SSE done event.
	defer func() {
		if r := recover(); r != nil {
			terminalStatus = "failed"
			errMsg = fmt.Sprintf("internal harness panic: %v", r)
			o.logger.Error("harness panic recovered", "run_id", run.ID, "panic", r)
		}
		usageBytes, _ := json.Marshal(usage)
		actualUnits := computeQuotaUnits(decision.Route, usage)
		settleCtx, settleCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer settleCancel()
		_ = o.store.SettleQuota(settleCtx, run.TenantID, run.ID, actualUnits)
		_ = o.store.UpdateAgentRun(settleCtx, run.TenantID, run.ID, decision.Route, terminalStatus, resultRevID, string(usageBytes), errMsg)
		if o.metrics != nil {
			o.metrics.IncHarnessRun(decision.Route, terminalStatus)
		}
		o.emit(settleCtx, run.TenantID, run.ID, "done", map[string]any{
			"run_id":             run.ID,
			"status":             terminalStatus,
			"route":              decision.Route,
			"result_revision_id": resultRevID,
			"usage":              usage,
			"elapsed_ms":         time.Since(start).Milliseconds(),
			"error":              errMsg,
		})
		outcome.Run.Status = terminalStatus
		outcome.Run.ResultRevisionID = resultRevID
		outcome.Run.UsageJSON = string(usageBytes)
		outcome.Run.ErrorMsg = errMsg
		outcome.Usage = usage
		outcome.ElapsedMs = time.Since(start).Milliseconds()
	}()

	// Isolated 0700 per-run scratch workspace
	err := engine.WithScratchDir(o.scratchRoot, func(scratchDir string) error {
		// Stage 1: PRE_PERCEIVE (deterministic, zero LLM token!)
		pp, err := o.prePerceive(ctx, run, scratchDir)
		if err != nil {
			return fmt.Errorf("pre_perceive: %w", err)
		}

		o.emit(ctx, run.TenantID, run.ID, "route", map[string]any{
			"route":         decision.Route,
			"tier":          decision.Tier,
			"reason":        decision.Reason,
			"budget":        decision.Budget,
			"locked_fields": pp.LockedFields,
		})

		// Tier 0a: Local Deterministic Rule Fast-Path (0 LLM Tokens, <50ms)
		if decision.Route == RouteRuleFast && decision.RuleAction != nil {
			st, revID, finalRec, finalCrit, blocked, chips, rerr := o.executeTier0a(ctx, run, pp, decision.RuleAction, scratchDir)
			terminalStatus = st
			resultRevID = revID
			outcome.FinalRecipe = finalRec
			outcome.FinalCritic = finalCrit
			outcome.FirstCritic = finalCrit
			outcome.BlockedLockedFields = blocked
			outcome.DiffChips = chips
			if rerr != nil {
				errMsg = rerr.Error()
			}
			return nil
		}

		// Tier 0b / Tier 1 bounded LLM/VLM loop
		st, revID, bestCand, firstCrit, loopUsage, lerr := o.executeBoundedLoop(ctx, run, decision, pp, scratchDir)
		usage.Add(loopUsage)
		terminalStatus = st
		resultRevID = revID
		outcome.FirstCritic = firstCrit
		if bestCand != nil {
			cpRec := bestCand.Recipe.Clone()
			cpCrit := bestCand.Critic
			outcome.FinalRecipe = &cpRec
			outcome.FinalCritic = &cpCrit
			outcome.BlockedLockedFields = bestCand.BlockedLockedFields
			outcome.DiffChips = bestCand.DiffChips
		}
		if lerr != nil {
			errMsg = lerr.Error()
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(parentCtx.Err(), context.Canceled) {
			terminalStatus = "cancelled"
			errMsg = "run cancelled by user"
		} else {
			terminalStatus = "failed"
			errMsg = err.Error()
		}
	}
	return outcome
}

func (o *Orchestrator) prePerceive(ctx context.Context, run store.AgentRun, scratchDir string) (*prePerceiveData, error) {
	asset, err := o.store.GetAsset(ctx, run.TenantID, run.AssetID)
	if err != nil {
		return nil, err
	}
	baseRev, err := o.store.GetRevision(ctx, run.TenantID, run.BaseRevisionID)
	if err != nil {
		return nil, err
	}
	baseRecipe, err := recipe.Parse([]byte(baseRev.RecipeJSON))
	if err != nil {
		baseRecipe = recipe.Default()
	}

	var lockedFields []string
	_ = json.Unmarshal([]byte(asset.LockedFieldsJSON), &lockedFields)

	var exif engine.OpticalExif
	_ = json.Unmarshal([]byte(asset.ExifJSON), &exif)

	var analysis engine.Analysis
	_ = json.Unmarshal([]byte(asset.AnalysisJSON), &analysis)

	var regions []engine.RegionStat
	_ = json.Unmarshal([]byte(asset.RegionsJSON), &regions)

	// Stage working files into isolated 0700 scratch directory
	workLocal := filepath.Join(scratchDir, "work.jpg")
	if asset.WorkKey != "" {
		if err := o.storage.CopyToPath(ctx, run.TenantID, asset.WorkKey, workLocal); err != nil {
			return nil, fmt.Errorf("stage work image: %w", err)
		}
	} else if asset.SrcKey != "" {
		if err := o.storage.CopyToPath(ctx, run.TenantID, asset.SrcKey, workLocal); err != nil {
			return nil, fmt.Errorf("stage src image: %w", err)
		}
	}

	proxyLocal := filepath.Join(scratchDir, "ai_proxy.jpg")
	if asset.AIProxyKey != "" {
		if err := o.storage.CopyToPath(ctx, run.TenantID, asset.AIProxyKey, proxyLocal); err != nil {
			proxyLocal = workLocal
		}
	} else {
		proxyLocal = workLocal
	}

	masksDir := filepath.Join(scratchDir, "masks")
	_ = os.MkdirAll(masksDir, 0o700)

	// Populate optical analysis if absent
	if analysis.MeanLuma == 0 && analysis.OklabPercentiles.P95 == 0 {
		if res, aerr := o.engine.Analyze(ctx, engine.AnalyzeParams{ImagePath: workLocal, Exif: &exif}); aerr == nil {
			analysis = res.Analysis
			if b, merr := json.Marshal(analysis); merr == nil {
				_ = o.store.UpdateAssetAnalysis(ctx, run.TenantID, asset.ID, string(b))
			}
		}
	}

	// Stage semantic region masks (extract lazily if not ready)
	if len(regions) == 0 {
		if res, rerr := o.engine.ExtractRegions(ctx, engine.ExtractRegionsParams{WorkPath: workLocal, MasksDir: masksDir}); rerr == nil {
			regions = res.Regions
			for i := range regions {
				if regions[i].MaskPath != "" {
					objKey := storage.TenantKey(run.TenantID, "assets", asset.ID, "masks", regions[i].ID+".png")
					if _, perr := o.storage.PutFile(ctx, run.TenantID, objKey, regions[i].MaskPath); perr == nil {
						regions[i].MaskPath = objKey
					}
				}
			}
			if b, merr := json.Marshal(regions); merr == nil {
				_ = o.store.UpdateAssetRegions(ctx, run.TenantID, asset.ID, string(b), "regions_ready")
			}
		}
	} else {
		for _, reg := range regions {
			if reg.MaskPath != "" {
				_ = o.storage.CopyToPath(ctx, run.TenantID, reg.MaskPath, filepath.Join(masksDir, reg.ID+".png"))
			}
		}
	}

	// Stage reference image if present
	refLocal := ""
	if run.RefAssetID != "" {
		refAsset, err := o.store.GetAsset(ctx, run.TenantID, run.RefAssetID)
		if err == nil {
			key := refAsset.AIProxyKey
			if key == "" {
				key = refAsset.WorkKey
			}
			if key == "" {
				key = refAsset.SrcKey
			}
			if key != "" {
				refLocal = filepath.Join(scratchDir, "ref.jpg")
				if err := o.storage.CopyToPath(ctx, run.TenantID, key, refLocal); err != nil {
					refLocal = ""
				}
			}
		}
	}

	recentRevs, _ := o.store.ListRevisions(ctx, run.TenantID, asset.ID, 5)
	tenantTaste, _ := o.store.GetTasteProfile(ctx, run.TenantID, "")
	projectTaste, _ := o.store.GetTasteProfile(ctx, run.TenantID, asset.ProjectID)
	combinedTaste := strings.TrimSpace(strings.Join([]string{tenantTaste.Content, projectTaste.Content}, "\n"))
	customLooks, _ := o.store.ListCustomLooks(ctx, run.TenantID)

	return &prePerceiveData{
		Asset:           asset,
		BaseRevision:    baseRev,
		BaseRecipe:      baseRecipe,
		LockedFields:    lockedFields,
		Exif:            exif,
		Analysis:        analysis,
		Regions:         regions,
		RecentRevisions: recentRevs,
		TasteProfile:    combinedTaste,
		WorkLocalPath:   workLocal,
		MasksLocalDir:   masksDir,
		ProxyLocalPath:  proxyLocal,
		RefLocalPath:    refLocal,
		CustomLooks:     customLooks,
		BuiltinLooks:    engine.BuiltinLooks(),
	}, nil
}

func (o *Orchestrator) executeTier0a(
	ctx context.Context,
	run store.AgentRun,
	pp *prePerceiveData,
	act *RuleAction,
	scratchDir string,
) (status string, revID string, finalRec *recipe.EditRecipe, finalCrit *engine.CriticReport, blocked []string, chips []recipe.DiffChip, err error) {
	// Undo directly switches head to parent_revision_id
	if act.Kind == "undo" {
		if pp.BaseRevision.ParentRevisionID == "" {
			return "safe_abort", "", &pp.BaseRecipe, nil, nil, nil, errors.New("已在原片版本，无法继续撤销")
		}
		parentRev, gerr := o.store.GetRevision(ctx, run.TenantID, pp.BaseRevision.ParentRevisionID)
		if gerr != nil {
			return "failed", "", nil, nil, nil, nil, gerr
		}
		if serr := o.store.SetAssetHead(ctx, run.TenantID, run.AssetID, parentRev.ID); serr != nil {
			return "failed", "", nil, nil, nil, nil, serr
		}
		parentRec, _ := recipe.Parse([]byte(parentRev.RecipeJSON))
		diff := recipe.ComputeDiffChips(pp.BaseRecipe, parentRec)
		o.emit(ctx, run.TenantID, run.ID, "committed", map[string]any{
			"revision_id": parentRev.ID,
			"summary":     act.Summary,
			"recipe":      parentRec,
			"diff_chips":  diff,
		})
		return "committed", parentRev.ID, &parentRec, nil, nil, diff, nil
	}

	var proposed recipe.EditRecipe
	switch act.Kind {
	case "reset":
		proposed = recipe.Default()
	case "remove_grain":
		proposed = pp.BaseRecipe.Clone()
		proposed.Grain.Amount = 0
	case "set_look":
		proposed = pp.BaseRecipe.Clone()
		id := act.StringVal
		proposed.Look.LookID = &id
		if proposed.Look.Strength <= 0 {
			proposed.Look.Strength = 100
		}
	case "single_axis":
		var aerr error
		proposed, _, aerr = recipe.ApplyOps(pp.BaseRecipe, act.OpMode, map[string]any{act.Field: act.FloatVal}, nil)
		if aerr != nil {
			return "failed", "", nil, nil, nil, nil, aerr
		}
	default:
		proposed = pp.BaseRecipe.Clone()
	}

	// SERVER-ENFORCED LOCK GATE BEFORE RENDER & CRITIC!
	sanitized, blockedFields := recipe.EnforceLocks(pp.BaseRecipe, proposed, pp.LockedFields)
	cand, rerr := o.evaluateCandidate(ctx, run, pp, sanitized, "rule_fast", act.Summary, "none", scratchDir, 0)
	if rerr != nil {
		return "failed", "", nil, nil, blockedFields, nil, rerr
	}
	cand.BlockedLockedFields = blockedFields

	o.emit(ctx, run.TenantID, run.ID, "critic", map[string]any{
		"candidate_id":          cand.ID,
		"critic":                cand.Critic,
		"blocked_locked_fields": blockedFields,
		"diff_chips":            cand.DiffChips,
	})

	if cand.Critic.Verdict == "FAIL" {
		o.emit(ctx, run.TenantID, run.ID, "safe_abort", map[string]any{
			"candidate_id": cand.ID,
			"reason":       "确定性规则改动触发物理门禁 FAIL，未提交到版本树",
			"critic":       cand.Critic,
		})
		return "safe_abort", "", &cand.Recipe, &cand.Critic, blockedFields, cand.DiffChips, nil
	}

	st, committedID, cerr := o.commitWithThreeWayMerge(ctx, run, pp, cand, "auto", scratchDir)
	return st, committedID, &cand.Recipe, &cand.Critic, blockedFields, cand.DiffChips, cerr
}

func (o *Orchestrator) executeBoundedLoop(
	ctx context.Context,
	run store.AgentRun,
	decision RouteDecision,
	pp *prePerceiveData,
	scratchDir string,
) (status string, revID string, bestCand *candidateRecord, firstCritic *engine.CriticReport, totalUsage llm.Usage, err error) {
	if o.llm == nil {
		return "failed", "", nil, nil, totalUsage, errors.New("LLM client is not configured")
	}

	budget := decision.Budget
	tools := ToolsForRoute(decision.Route)
	model := o.vlmModel
	if decision.Route == RouteFastDelta {
		model = o.fastModel
	}

	candidates := make(map[string]*candidateRecord)
	var latestCand *candidateRecord
	var bestPassOrWarn *candidateRecord
	stepCounter := 0
	llmCalls := 0
	visionCalls := 0

	// Progressive <1s First-Frame Preview for first-time standard grading or reference transfer
	var previewCand *candidateRecord
	if decision.Route == RouteReference && pp.RefLocalPath != "" {
		if fitRes, ferr := o.engine.FitReferenceTransfer(ctx, engine.FitReferenceTransferParams{
			WorkPath:     pp.WorkLocalPath,
			MasksDir:     pp.MasksLocalDir,
			RefImagePath: pp.RefLocalPath,
			Strength:     55,
			ProtectSkin:  true,
		}); ferr == nil {
			sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, fitRes.Recipe, pp.LockedFields)
			if cand, cerr := o.evaluateCandidate(ctx, run, pp, sanitized, "preview_ref", "参考图数学首帧", "none", scratchDir, stepCounter); cerr == nil {
				cand.BlockedLockedFields = blocked
				candidates[cand.ID] = cand
				previewCand = cand
				if cand.Critic.Verdict != "FAIL" {
					bestPassOrWarn = cand
				}
				o.emit(ctx, run.TenantID, run.ID, "preview_candidate", map[string]any{
					"candidate_id":          cand.ID,
					"recipe":                cand.Recipe,
					"critic":                cand.Critic,
					"diff_chips":            cand.DiffChips,
					"blocked_locked_fields": blocked,
				})
			}
		}
	} else if decision.Route == RouteStandard && pp.BaseRecipe.IsIdentity() {
		if baseRes, berr := o.engine.SolveBaseline(ctx, engine.SolveBaselineParams{
			ImagePath: pp.WorkLocalPath,
			Exif:      &pp.Exif,
			Style:     "natural",
			Strength:  70,
		}); berr == nil {
			sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, baseRes.Recipe, pp.LockedFields)
			if cand, cerr := o.evaluateCandidate(ctx, run, pp, sanitized, "preview_baseline", "光学基底首帧", "none", scratchDir, stepCounter); cerr == nil {
				cand.BlockedLockedFields = blocked
				candidates[cand.ID] = cand
				previewCand = cand
				if cand.Critic.Verdict != "FAIL" {
					bestPassOrWarn = cand
				}
				o.emit(ctx, run.TenantID, run.ID, "preview_candidate", map[string]any{
					"candidate_id":          cand.ID,
					"recipe":                cand.Recipe,
					"critic":                cand.Critic,
					"diff_chips":            cand.DiffChips,
					"blocked_locked_fields": blocked,
				})
			}
		}
	}

	// Build system + Pre-Perceive user prompt
	messages := []llm.Message{
		{Role: "system", Content: buildSystemPrompt(decision.Route)},
	}
	userText := buildPrePerceiveUserPrompt(run, pp, previewCand)
	if decision.Route == RouteFastDelta {
		// Tier 0b: STRICTLY 0 vision tokens!
		messages = append(messages, llm.Message{Role: "user", Content: userText})
	} else {
		parts := []llm.ContentPart{{Type: "text", Text: userText}}
		if pp.ProxyLocalPath != "" {
			if dataURL, derr := llm.EncodeImageDataURL(pp.ProxyLocalPath, "image/jpeg"); derr == nil {
				parts = append(parts, llm.ContentPart{
					Type:     "image_url",
					ImageURL: &llm.ImageURL{URL: dataURL, Detail: "auto"},
				})
			}
		}
		if decision.Route == RouteReference && pp.RefLocalPath != "" {
			if refURL, derr := llm.EncodeImageDataURL(pp.RefLocalPath, "image/jpeg"); derr == nil {
				parts = append(parts, llm.ContentPart{Type: "text", Text: "参考目标图（Reference Photo）："})
				parts = append(parts, llm.ContentPart{
					Type:     "image_url",
					ImageURL: &llm.ImageURL{URL: refURL, Detail: "auto"},
				})
			}
		}
		messages = append(messages, llm.Message{Role: "user", Parts: parts})
	}

	finalized := false
	awaitingSelection := false
	toolSteps := 0
	repairsAttempted := 0

	for llmCalls < budget.MaxTotalLLMCalls && toolSteps < budget.MaxToolSteps {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				return "cancelled", "", bestPassOrWarn, firstCritic, totalUsage, err
			}
			break // wall timeout -> proceed to best non-FAIL or safe_abort
		}

		// Fold older images before every call
		callMsgs := llm.FoldVisionHistory(messages)
		callHasImg := false
		for _, m := range callMsgs {
			if m.HasImage() {
				callHasImg = true
				break
			}
		}
		// Enforce vision call budget strictly
		if callHasImg && visionCalls >= budget.MaxVLMVisionCalls {
			callMsgs = stripAllImages(callMsgs)
			callHasImg = false
		}

		resp, cerr := o.llm.Chat(ctx, llm.ChatRequest{
			Model:    model,
			Messages: callMsgs,
			Tools:    tools,
		})
		if cerr != nil {
			if errors.Is(cerr, context.Canceled) {
				return "cancelled", "", bestPassOrWarn, firstCritic, totalUsage, cerr
			}
			return "failed", "", bestPassOrWarn, firstCritic, totalUsage, cerr
		}
		llmCalls++
		if callHasImg {
			visionCalls++
		}
		totalUsage.Add(resp.Usage)

		messages = append(messages, llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		if len(resp.ToolCalls) == 0 {
			// Model concluded without further tool calls
			break
		}

		var repairVisualAttachPath string

		for _, tc := range resp.ToolCalls {
			if toolSteps >= budget.MaxToolSteps {
				messages = append(messages, llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    `{"error":"tool step budget exhausted"}`,
				})
				continue
			}
			toolSteps++
			stepCounter++

			o.emit(ctx, run.TenantID, run.ID, "tool_start", map[string]any{
				"step": toolSteps,
				"tool": tc.Function.Name,
			})

			switch tc.Function.Name {
			case "inspect_history":
				receipt := o.execInspectHistory(ctx, run, pp, tc.Function.Arguments)
				messages = append(messages, toolMsg(tc, receipt))
				o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{"tool": tc.Function.Name, "summary": "history loaded"})

			case "search_looks":
				receipt := o.execSearchLooks(pp, tc.Function.Arguments)
				messages = append(messages, toolMsg(tc, receipt))
				o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{"tool": tc.Function.Name, "summary": "looks searched"})

			case "solve_baseline":
				cand, receipt, serr := o.execSolveBaseline(ctx, run, pp, tc.Function.Arguments, scratchDir, stepCounter)
				if serr != nil {
					messages = append(messages, toolMsg(tc, map[string]any{"error": serr.Error()}))
				} else {
					candidates[cand.ID] = cand
					latestCand = cand
					if cand.Critic.Verdict != "FAIL" && (bestPassOrWarn == nil || cand.Critic.Score >= bestPassOrWarn.Critic.Score) {
						bestPassOrWarn = cand
					}
					messages = append(messages, toolMsg(tc, receipt))
					o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{"tool": tc.Function.Name, "candidate_id": cand.ID})
				}

			case "extract_style_ref":
				receipt := o.execExtractStyleRef(ctx, pp)
				messages = append(messages, toolMsg(tc, receipt))
				o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{"tool": tc.Function.Name, "summary": "style signature extracted"})

			case "fit_reference_transfer":
				cand, receipt, ferr := o.execFitReferenceTransfer(ctx, run, pp, tc.Function.Arguments, scratchDir, stepCounter)
				if ferr != nil {
					messages = append(messages, toolMsg(tc, map[string]any{"error": ferr.Error()}))
				} else {
					candidates[cand.ID] = cand
					latestCand = cand
					if cand.Critic.Verdict != "FAIL" && (bestPassOrWarn == nil || cand.Critic.Score >= bestPassOrWarn.Critic.Score) {
						bestPassOrWarn = cand
					}
					messages = append(messages, toolMsg(tc, receipt))
					o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{"tool": tc.Function.Name, "candidate_id": cand.ID})
				}

			case "propose_recipe":
				cand, wantFinalize, receipt, perr := o.execProposeRecipe(ctx, run, pp, candidates, tc.Function.Arguments, scratchDir, stepCounter)
				if perr != nil {
					messages = append(messages, toolMsg(tc, map[string]any{"error": perr.Error()}))
					continue
				}
				candidates[cand.ID] = cand
				latestCand = cand
				if firstCritic == nil {
					cp := cand.Critic
					firstCritic = &cp
				}
				if cand.Critic.Verdict != "FAIL" {
					if bestPassOrWarn == nil || cand.Critic.Score >= bestPassOrWarn.Critic.Score {
						bestPassOrWarn = cand
					}
				}
				messages = append(messages, toolMsg(tc, receipt))
				o.emit(ctx, run.TenantID, run.ID, "tool_result", map[string]any{
					"tool":                  tc.Function.Name,
					"candidate_id":          cand.ID,
					"blocked_locked_fields": cand.BlockedLockedFields,
					"diff_chips":            cand.DiffChips,
				})
				o.emit(ctx, run.TenantID, run.ID, "critic", map[string]any{
					"candidate_id":          cand.ID,
					"critic":                cand.Critic,
					"blocked_locked_fields": cand.BlockedLockedFields,
					"diff_chips":            cand.DiffChips,
				})

				if cand.Critic.Verdict == "FAIL" {
					repairsAttempted++
					// First repair: text-only numerical diagnostic feedback (0 image tokens!).
					// Second repair (if still FAIL and vision budget remains): attach compare image.
					if repairsAttempted >= 2 && decision.Route != RouteFastDelta && visionCalls < budget.MaxVLMVisionCalls && cand.CompareLocalPath != "" {
						repairVisualAttachPath = cand.CompareLocalPath
					}
				} else if wantFinalize {
					finalized = true
				}

			case "generate_variants":
				variantList, verr := o.execGenerateVariants(ctx, run, pp, tc.Function.Arguments, scratchDir, stepCounter)
				if verr != nil {
					messages = append(messages, toolMsg(tc, map[string]any{"error": verr.Error()}))
					continue
				}
				if len(variantList) > 0 {
					if firstCritic == nil {
						cp := variantList[0].Critic
						firstCritic = &cp
					}
					bestPassOrWarn = variantList[0]
				}
				messages = append(messages, toolMsg(tc, map[string]any{
					"status":         "awaiting_selection",
					"variants_count": len(variantList),
				}))
				payloadVariants := make([]map[string]any, 0, len(variantList))
				for _, vc := range variantList {
					payloadVariants = append(payloadVariants, map[string]any{
						"candidate_id":          vc.ID,
						"label":                 vc.Summary,
						"recipe":                vc.Recipe,
						"critic":                vc.Critic,
						"diff_chips":            vc.DiffChips,
						"blocked_locked_fields": vc.BlockedLockedFields,
						"preview_key":           vc.PreviewKey,
					})
				}
				o.emit(ctx, run.TenantID, run.ID, "variants_ready", map[string]any{
					"variants": payloadVariants,
				})
				awaitingSelection = true

			default:
				messages = append(messages, toolMsg(tc, map[string]any{"error": "unknown or disallowed tool for current route"}))
			}

			if awaitingSelection {
				break
			}
		}

		if awaitingSelection {
			// Variants terminal state: NEVER mutate Revision DAG until user selects a candidate!
			return "awaiting_selection", "", bestPassOrWarn, firstCritic, totalUsage, nil
		}

		// If Critic FAILED and we still have repair budget, explicitly guide text-first repair.
		if latestCand != nil && latestCand.Critic.Verdict == "FAIL" && llmCalls < budget.MaxTotalLLMCalls {
			repairText := buildCriticRepairFeedback(latestCand)
			if repairVisualAttachPath != "" {
				if dataURL, derr := llm.EncodeImageDataURL(repairVisualAttachPath, "image/jpeg"); derr == nil {
					messages = append(messages, llm.Message{
						Role: "user",
						Parts: []llm.ContentPart{
							{Type: "text", Text: repairText},
							{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURL, Detail: "auto"}},
						},
					})
					continue
				}
			}
			// Text-only numerical feedback (0 vision tokens!)
			messages = append(messages, llm.Message{Role: "user", Content: repairText})
			continue
		}

		if finalized && latestCand != nil && latestCand.Critic.Verdict != "FAIL" {
			break
		}
	}

	// Optional VLM_VISUAL_VERIFY (Vision #2): for reference mode or complex high-impact standard edits
	if bestPassOrWarn != nil && shouldVisualVerify(decision.Route, bestPassOrWarn) &&
		visionCalls < budget.MaxVLMVisionCalls && llmCalls < budget.MaxTotalLLMCalls && ctx.Err() == nil {
		// Ensure we have a before_after or triptych compare render for visual verification
		cmpMode := "before_after"
		if decision.Route == RouteReference && pp.RefLocalPath != "" {
			cmpMode = "triptych"
		}
		if bestPassOrWarn.CompareLocalPath == "" {
			stepCounter++
			if cmpCand, cerr := o.evaluateCandidate(ctx, run, pp, bestPassOrWarn.Recipe, "verify_cmp", bestPassOrWarn.Summary, cmpMode, scratchDir, stepCounter); cerr == nil {
				bestPassOrWarn.CompareLocalPath = cmpCand.CompareLocalPath
				bestPassOrWarn.CompareKey = cmpCand.CompareKey
			}
		}
		if bestPassOrWarn.CompareLocalPath != "" {
			if dataURL, derr := llm.EncodeImageDataURL(bestPassOrWarn.CompareLocalPath, "image/jpeg"); derr == nil {
				verifyMsgs := llm.FoldVisionHistory(append(messages, llm.Message{
					Role: "user",
					Parts: []llm.ContentPart{
						{
							Type: "text",
							Text: fmt.Sprintf("视觉终审（VLM_VISUAL_VERIFY）：当前候选 candidate_id=%s 已通过物理门禁（Critic %.0f · %s）。请审查对比图：若满意请直接回复 APPROVE（不调用工具）；若仍有明显视觉瑕疵，最多调用 1 次 propose_recipe(base_candidate_id=%q) 微调。", bestPassOrWarn.ID, bestPassOrWarn.Critic.Score, bestPassOrWarn.Critic.Verdict, bestPassOrWarn.ID),
						},
						{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURL, Detail: "auto"}},
					},
				}))
				vresp, verr := o.llm.Chat(ctx, llm.ChatRequest{
					Model:    model,
					Messages: verifyMsgs,
					Tools:    []llm.ToolDef{toolProposeRecipe()},
				})
				if verr == nil {
					llmCalls++
					visionCalls++
					totalUsage.Add(vresp.Usage)
					for _, tc := range vresp.ToolCalls {
						if tc.Function.Name == "propose_recipe" {
							stepCounter++
							// During visual-verify refine, default base to bestPassOrWarn if caller omitted base_candidate_id
							argsStr := tc.Function.Arguments
							var rawArgs map[string]any
							if json.Unmarshal([]byte(argsStr), &rawArgs) == nil {
								if _, hasCand := rawArgs["base_candidate_id"]; !hasCand {
									rawArgs["base_candidate_id"] = bestPassOrWarn.ID
									if b, merr := json.Marshal(rawArgs); merr == nil {
										argsStr = string(b)
									}
								}
							}
							refined, _, _, rerr := o.execProposeRecipe(ctx, run, pp, candidates, argsStr, scratchDir, stepCounter)
							if rerr == nil {
								o.emit(ctx, run.TenantID, run.ID, "critic", map[string]any{
									"candidate_id":          refined.ID,
									"critic":                refined.Critic,
									"blocked_locked_fields": refined.BlockedLockedFields,
									"diff_chips":            refined.DiffChips,
									"stage":                 "visual_verify_refine",
								})
								if refined.Critic.Verdict != "FAIL" {
									bestPassOrWarn = refined
								}
							}
							break // At most ONE refine!
						}
					}
				}
			}
		}
	}

	// Terminal decision: commit highest-scoring non-FAIL candidate, OR FAILED_SAFE_ABORT!
	if bestPassOrWarn == nil {
		draftID := ""
		var draftCritic *engine.CriticReport
		if latestCand != nil {
			draftID = latestCand.ID
			cp := latestCand.Critic
			draftCritic = &cp
		}
		o.emit(ctx, run.TenantID, run.ID, "safe_abort", map[string]any{
			"candidate_id": draftID,
			"reason":       "预算耗尽且所有候选均未通过 Critic 物理门禁，已保留只读草稿，未污染版本树",
			"critic":       draftCritic,
		})
		return "safe_abort", "", latestCand, firstCritic, totalUsage, nil
	}

	st, committedID, cerr := o.commitWithThreeWayMerge(ctx, run, pp, bestPassOrWarn, "agent", scratchDir)
	return st, committedID, bestPassOrWarn, firstCritic, totalUsage, cerr
}

func (o *Orchestrator) evaluateCandidate(
	ctx context.Context,
	run store.AgentRun,
	pp *prePerceiveData,
	candRecipe recipe.EditRecipe,
	label, summary, compareMode, scratchDir string,
	step int,
) (*candidateRecord, error) {
	if compareMode == "" {
		compareMode = "none"
	}
	isMono := o.isLookMonochrome(pp, candRecipe.Look.LookID)
	exemptions := ComputeExemptions(run.Prompt, candRecipe.Look.LookID, isMono)
	customLUTPath := o.stageCustomLUT(ctx, run.TenantID, pp, candRecipe.Look.LookID, scratchDir)

	outLocal := filepath.Join(scratchDir, fmt.Sprintf("cand_%d_%s.jpg", step, label))
	renderRes, err := o.engine.RenderSandbox(ctx, engine.RenderSandboxParams{
		WorkPath:      pp.WorkLocalPath,
		MasksDir:      pp.MasksLocalDir,
		Recipe:        candRecipe,
		CustomLUTPath: customLUTPath,
		OutPath:       outLocal,
		CompareMode:   compareMode,
		RefPath:       pp.RefLocalPath,
		MaxEdge:       1024,
		Exemptions:    &exemptions,
		Exif:          &pp.Exif,
	})
	if err != nil {
		return nil, err
	}
	if o.metrics != nil {
		o.metrics.IncCriticVerdict(renderRes.Critic.Verdict)
	}

	diffChips := recipe.ComputeDiffChips(pp.BaseRecipe, candRecipe)
	candID := fmt.Sprintf("cand_%d_%s", step, uuid.NewString()[:8])

	previewKey := ""
	compareKey := ""
	compareLocal := ""
	if _, serr := os.Stat(outLocal); serr == nil {
		key := storage.TenantKey(run.TenantID, "sandbox", run.ID, fmt.Sprintf("%s_%d.jpg", label, step))
		if _, perr := o.storage.PutFile(ctx, run.TenantID, key, outLocal); perr == nil {
			if compareMode == "none" {
				previewKey = key
			} else {
				compareKey = key
				compareLocal = outLocal
			}
		}
	}

	recJSON, _ := json.Marshal(candRecipe)
	critJSON, _ := json.Marshal(renderRes.Critic)
	regJSON, _ := json.Marshal(renderRes.RegionAfterStats)
	chipsJSON, _ := json.Marshal(diffChips)

	saved, err := o.store.CreateSandboxCandidate(ctx, store.SandboxCandidate{
		ID:              candID,
		TenantID:        run.TenantID,
		RunID:           run.ID,
		AssetID:         run.AssetID,
		Label:           label,
		StyleHint:       summary,
		RecipeJSON:      string(recJSON),
		CriticJSON:      string(critJSON),
		RegionStatsJSON: string(regJSON),
		DiffChipsJSON:   string(chipsJSON),
		PreviewKey:      previewKey,
		CompareKey:      compareKey,
		ExpiresAt:       time.Now().UTC().Add(o.sandboxTTL),
	})
	if err != nil {
		return nil, err
	}

	return &candidateRecord{
		ID:               saved.ID,
		Recipe:           candRecipe,
		Critic:           renderRes.Critic,
		RegionAfterStats: renderRes.RegionAfterStats,
		DiffChips:        diffChips,
		PreviewKey:       previewKey,
		CompareKey:       compareKey,
		CompareLocalPath: compareLocal,
		Summary:          summary,
	}, nil
}

// commitWithThreeWayMerge attempts an optimistic commit at run.BaseRevisionID.
// If the user manually edited the asset while the agent was running:
//   - Non-overlapping field edits -> field-level 3-way merge + 30ms Critic re-check -> commit merge revision.
//   - Overlapping field conflicts (or failed Critic) -> create parallel conflict branch & emit SSE conflict.
func (o *Orchestrator) commitWithThreeWayMerge(
	ctx context.Context,
	run store.AgentRun,
	pp *prePerceiveData,
	cand *candidateRecord,
	authorType string,
	scratchDir string,
) (string, string, error) {
	recJSON, _ := json.Marshal(cand.Recipe)
	critJSON, _ := json.Marshal(cand.Critic)
	chipsJSON, _ := json.Marshal(cand.DiffChips)
	locksJSON, _ := json.Marshal(pp.LockedFields)

	summary := cand.Summary
	if summary == "" {
		summary = "AI 参数化调色"
	}

	rev, err := o.store.CommitRevision(ctx, store.Revision{
		TenantID:         run.TenantID,
		AssetID:          run.AssetID,
		ParentRevisionID: run.BaseRevisionID,
		AuthorType:       authorType,
		RecipeJSON:       string(recJSON),
		LockedFieldsJSON: string(locksJSON),
		CriticJSON:       string(critJSON),
		Summary:          summary,
		DiffChipsJSON:    string(chipsJSON),
	}, run.BaseRevisionID)

	if err == nil {
		o.emit(ctx, run.TenantID, run.ID, "committed", map[string]any{
			"revision_id":           rev.ID,
			"parent_revision_id":    rev.ParentRevisionID,
			"author_type":           rev.AuthorType,
			"summary":               rev.Summary,
			"recipe":                cand.Recipe,
			"critic":                cand.Critic,
			"diff_chips":            cand.DiffChips,
			"blocked_locked_fields": cand.BlockedLockedFields,
		})
		return "committed", rev.ID, nil
	}

	var conflictErr store.ErrHeadConflict
	if !errors.As(err, &conflictErr) {
		return "failed", "", err
	}

	// Concurrent manual edit detected! Perform field-level 3-way merge.
	currentHeadRev, herr := o.store.GetRevision(ctx, run.TenantID, conflictErr.CurrentHeadID)
	if herr != nil {
		return "failed", "", herr
	}
	currentHeadRecipe, _ := recipe.Parse([]byte(currentHeadRev.RecipeJSON))
	merged, conflicts := recipe.ThreeWayMerge(pp.BaseRecipe, currentHeadRecipe, cand.Recipe)

	if len(conflicts) == 0 {
		// Re-enforce locks and re-run 30ms Rust Critic on merged recipe!
		mergedSanitized, mergedBlocked := recipe.EnforceLocks(currentHeadRecipe, merged, pp.LockedFields)
		mergedCand, merr := o.evaluateCandidate(ctx, run, pp, mergedSanitized, "three_way_merge", summary+"（三向合并）", "none", scratchDir, 999)
		if merr == nil && mergedCand.Critic.Verdict != "FAIL" {
			mRecJSON, _ := json.Marshal(mergedCand.Recipe)
			mCritJSON, _ := json.Marshal(mergedCand.Critic)
			mChips := recipe.ComputeDiffChips(currentHeadRecipe, mergedCand.Recipe)
			mChipsJSON, _ := json.Marshal(mChips)
			mergedRev, cerr := o.store.CommitRevision(ctx, store.Revision{
				TenantID:         run.TenantID,
				AssetID:          run.AssetID,
				ParentRevisionID: currentHeadRev.ID,
				AuthorType:       "merge",
				RecipeJSON:       string(mRecJSON),
				LockedFieldsJSON: string(locksJSON),
				CriticJSON:       string(mCritJSON),
				Summary:          summary + "（与手调自动合并）",
				DiffChipsJSON:    string(mChipsJSON),
			}, currentHeadRev.ID)
			if cerr == nil {
				cand.Recipe = mergedCand.Recipe
				cand.Critic = mergedCand.Critic
				cand.DiffChips = mChips
				cand.BlockedLockedFields = append(cand.BlockedLockedFields, mergedBlocked...)
				o.emit(ctx, run.TenantID, run.ID, "committed", map[string]any{
					"revision_id":           mergedRev.ID,
					"parent_revision_id":    mergedRev.ParentRevisionID,
					"author_type":           "merge",
					"merged":                true,
					"summary":               mergedRev.Summary,
					"recipe":                mergedCand.Recipe,
					"critic":                mergedCand.Critic,
					"diff_chips":            mChips,
					"blocked_locked_fields": cand.BlockedLockedFields,
				})
				return "committed", mergedRev.ID, nil
			}
		}
	}

	// Unresolvable conflict -> create parallel conflict branch without overwriting user's head!
	branchRev, berr := o.store.CreateBranchRevision(ctx, store.Revision{
		TenantID:         run.TenantID,
		AssetID:          run.AssetID,
		ParentRevisionID: run.BaseRevisionID,
		AuthorType:       authorType,
		RecipeJSON:       string(recJSON),
		LockedFieldsJSON: string(locksJSON),
		CriticJSON:       string(critJSON),
		Summary:          summary + "（平行分支）",
		DiffChipsJSON:    string(chipsJSON),
		IsBranchConflict: true,
	})
	if berr != nil {
		return "failed", "", berr
	}

	o.emit(ctx, run.TenantID, run.ID, "conflict", map[string]any{
		"branch_revision_id":       branchRev.ID,
		"current_head_revision_id": currentHeadRev.ID,
		"conflicting_fields":       conflicts,
		"recipe":                   cand.Recipe,
		"critic":                   cand.Critic,
		"diff_chips":               cand.DiffChips,
		"message":                  "AI 运行期间检测到同字段手工修改，已保存为平行分支供一键切换",
	})
	return "conflict", branchRev.ID, nil
}

// --- Tool Executors ---

func (o *Orchestrator) execInspectHistory(ctx context.Context, run store.AgentRun, pp *prePerceiveData, argsJSON string) map[string]any {
	var args struct {
		RevisionIDs []string `json:"revision_ids"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &args)

	var revs []store.Revision
	if len(args.RevisionIDs) > 0 {
		for _, rid := range args.RevisionIDs {
			if r, err := o.store.GetRevision(ctx, run.TenantID, rid); err == nil && r.AssetID == run.AssetID {
				revs = append(revs, r)
			}
		}
	} else {
		revs = pp.RecentRevisions
	}

	items := make([]map[string]any, 0, len(revs))
	for _, r := range revs {
		rec, _ := recipe.Parse([]byte(r.RecipeJSON))
		diffFromCurrent := recipe.ComputeDiffChips(pp.BaseRecipe, rec)
		items = append(items, map[string]any{
			"revision_id":  r.ID,
			"author_type":  r.AuthorType,
			"summary":      r.Summary,
			"recipe":       rec,
			"diff_to_head": diffFromCurrent,
		})
	}
	return map[string]any{"revisions": items}
}

func (o *Orchestrator) execSearchLooks(pp *prePerceiveData, argsJSON string) map[string]any {
	var args struct {
		Query         string   `json:"query"`
		MoodTags      []string `json:"mood_tags"`
		IncludeCustom *bool    `json:"include_custom"`
		Limit         int      `json:"limit"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &args)
	if args.Limit <= 0 || args.Limit > 10 {
		args.Limit = 5
	}
	includeCustom := true
	if args.IncludeCustom != nil {
		includeCustom = *args.IncludeCustom
	}

	type scored struct {
		item  map[string]any
		score int
	}
	var all []scored
	q := strings.ToLower(strings.TrimSpace(args.Query))
	scoreMatch := func(name, desc string, tags []string) int {
		s := 0
		hay := strings.ToLower(name + " " + desc + " " + strings.Join(tags, " "))
		if q != "" {
			for _, tok := range strings.Fields(q) {
				if strings.Contains(hay, tok) {
					s += 3
				}
			}
			if strings.Contains(hay, q) {
				s += 5
			}
		} else {
			s = 1
		}
		for _, mt := range args.MoodTags {
			if strings.Contains(hay, strings.ToLower(mt)) {
				s += 4
			}
		}
		return s
	}

	for _, lk := range pp.BuiltinLooks {
		sc := scoreMatch(lk.Name+" "+lk.ID, lk.Description, lk.MoodTags)
		if sc > 0 || q == "" {
			all = append(all, scored{
				item: map[string]any{
					"id": lk.ID, "name": lk.Name, "category": lk.Category,
					"description": lk.Description, "mood_tags": lk.MoodTags,
					"is_monochrome": lk.IsMonochrome, "source": "builtin",
				},
				score: sc,
			})
		}
	}
	if includeCustom {
		for _, cl := range pp.CustomLooks {
			var tags []string
			_ = json.Unmarshal([]byte(cl.MoodTagsJSON), &tags)
			sc := scoreMatch(cl.Name, cl.Description, tags)
			if sc > 0 || q == "" {
				all = append(all, scored{
					item: map[string]any{
						"id": "custom:" + cl.ID, "name": cl.Name, "category": cl.Category,
						"description": cl.Description, "mood_tags": tags,
						"is_monochrome": cl.IsMonochrome, "source": "custom",
					},
					score: sc + 1,
				})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })
	if len(all) > args.Limit {
		all = all[:args.Limit]
	}
	res := make([]map[string]any, len(all))
	for i, it := range all {
		res[i] = it.item
	}
	return map[string]any{"looks": res}
}

func (o *Orchestrator) execSolveBaseline(ctx context.Context, run store.AgentRun, pp *prePerceiveData, argsJSON, scratchDir string, step int) (*candidateRecord, map[string]any, error) {
	var args struct {
		Style    string  `json:"style"`
		Strength float64 `json:"strength"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &args)
	if args.Style == "" {
		args.Style = "natural"
	}
	if args.Strength <= 0 {
		args.Strength = 70
	}
	res, err := o.engine.SolveBaseline(ctx, engine.SolveBaselineParams{
		ImagePath: pp.WorkLocalPath,
		Exif:      &pp.Exif,
		Style:     args.Style,
		Strength:  args.Strength,
	})
	if err != nil {
		return nil, nil, err
	}
	sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, res.Recipe, pp.LockedFields)
	cand, err := o.evaluateCandidate(ctx, run, pp, sanitized, "baseline", "光学基准纠偏", "none", scratchDir, step)
	if err != nil {
		return nil, nil, err
	}
	cand.BlockedLockedFields = blocked
	return cand, map[string]any{
		"candidate_id":          cand.ID,
		"applied_actions":       res.AppliedActions,
		"critic":                cand.Critic,
		"blocked_locked_fields": blocked,
		"diff_chips":            cand.DiffChips,
	}, nil
}

func (o *Orchestrator) execExtractStyleRef(ctx context.Context, pp *prePerceiveData) map[string]any {
	if pp.RefLocalPath == "" {
		return map[string]any{"error": "no reference image attached to this run"}
	}
	res, err := o.engine.ExtractStyleRef(ctx, engine.ExtractStyleRefParams{RefImagePath: pp.RefLocalPath})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"signature": res.Signature}
}

func (o *Orchestrator) execFitReferenceTransfer(ctx context.Context, run store.AgentRun, pp *prePerceiveData, argsJSON, scratchDir string, step int) (*candidateRecord, map[string]any, error) {
	if pp.RefLocalPath == "" {
		return nil, nil, errors.New("no reference image attached to this run")
	}
	var args struct {
		Strength float64 `json:"strength"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &args)
	if args.Strength <= 0 {
		args.Strength = 55
	}
	if args.Strength > 65 {
		args.Strength = 65
	}
	res, err := o.engine.FitReferenceTransfer(ctx, engine.FitReferenceTransferParams{
		WorkPath:     pp.WorkLocalPath,
		MasksDir:     pp.MasksLocalDir,
		RefImagePath: pp.RefLocalPath,
		Strength:     args.Strength,
		ProtectSkin:  true,
	})
	if err != nil {
		return nil, nil, err
	}
	sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, res.Recipe, pp.LockedFields)
	cand, err := o.evaluateCandidate(ctx, run, pp, sanitized, "ref_transfer", "参考图肤色保护迁移", "none", scratchDir, step)
	if err != nil {
		return nil, nil, err
	}
	cand.BlockedLockedFields = blocked
	return cand, map[string]any{
		"candidate_id":          cand.ID,
		"signature":             res.Signature,
		"critic":                cand.Critic,
		"blocked_locked_fields": blocked,
		"diff_chips":            cand.DiffChips,
	}, nil
}

func (o *Orchestrator) execProposeRecipe(
	ctx context.Context,
	run store.AgentRun,
	pp *prePerceiveData,
	candidates map[string]*candidateRecord,
	argsJSON, scratchDir string,
	step int,
) (*candidateRecord, bool, map[string]any, error) {
	var args struct {
		BaseRevisionID  string                `json:"base_revision_id"`
		BaseCandidateID string                `json:"base_candidate_id"`
		Mode            string                `json:"mode"`
		RecipeOps       map[string]any        `json:"recipe_ops"`
		LocalOps        []recipe.LocalOpPatch `json:"local_ops"`
		RenderCompare   string                `json:"render_compare"`
		Summary         string                `json:"summary"`
		Finalize        bool                  `json:"finalize"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return nil, false, nil, fmt.Errorf("invalid propose_recipe arguments: %w", err)
	}

	// Resolve starting base recipe (strictly scoped to same tenant + asset!)
	baseRec := pp.BaseRecipe.Clone()
	if args.BaseCandidateID != "" {
		if c, ok := candidates[args.BaseCandidateID]; ok {
			baseRec = c.Recipe.Clone()
		}
	} else if args.BaseRevisionID != "" {
		if r, err := o.store.GetRevision(ctx, run.TenantID, args.BaseRevisionID); err == nil && r.AssetID == run.AssetID {
			if parsed, perr := recipe.Parse([]byte(r.RecipeJSON)); perr == nil {
				baseRec = parsed
			}
		}
	}

	proposed, clamped, err := recipe.ApplyOps(baseRec, args.Mode, args.RecipeOps, args.LocalOps)
	if err != nil {
		return nil, false, nil, err
	}

	// SERVER-ENFORCED FIELD-LEVEL ANTI-AI-OVERWRITE LOCK GATE:
	// Runs UNCONDITIONALLY BEFORE Rust rendering and Critic v2!
	sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, proposed, pp.LockedFields)

	cmpMode := args.RenderCompare
	if cmpMode == "" {
		cmpMode = "none"
	}
	cand, err := o.evaluateCandidate(ctx, run, pp, sanitized, "proposal", args.Summary, cmpMode, scratchDir, step)
	if err != nil {
		return nil, false, nil, err
	}
	cand.BlockedLockedFields = blocked
	cand.ClampedFields = clamped

	receipt := map[string]any{
		"candidate_id":          cand.ID,
		"critic":                cand.Critic,
		"region_after_stats":    cand.RegionAfterStats,
		"blocked_locked_fields": blocked,
		"clamped_fields":        clamped,
		"diff_chips":            cand.DiffChips,
	}
	return cand, args.Finalize, receipt, nil
}

func (o *Orchestrator) execGenerateVariants(
	ctx context.Context,
	run store.AgentRun,
	pp *prePerceiveData,
	argsJSON, scratchDir string,
	step int,
) ([]*candidateRecord, error) {
	var args struct {
		Variants []struct {
			Label     string                `json:"label"`
			StyleHint string                `json:"style_hint"`
			Mode      string                `json:"mode"`
			RecipeOps map[string]any        `json:"recipe_ops"`
			LocalOps  []recipe.LocalOpPatch `json:"local_ops"`
		} `json:"variants"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return nil, fmt.Errorf("invalid generate_variants arguments: %w", err)
	}
	if len(args.Variants) < 2 {
		return nil, errors.New("generate_variants requires 2 to 3 variants")
	}
	if len(args.Variants) > 3 {
		args.Variants = args.Variants[:3]
	}

	out := make([]*candidateRecord, len(args.Variants))
	errs := make([]error, len(args.Variants))
	var wg sync.WaitGroup
	for i, v := range args.Variants {
		wg.Add(1)
		go func(idx int, item struct {
			Label     string                `json:"label"`
			StyleHint string                `json:"style_hint"`
			Mode      string                `json:"mode"`
			RecipeOps map[string]any        `json:"recipe_ops"`
			LocalOps  []recipe.LocalOpPatch `json:"local_ops"`
		}) {
			defer wg.Done()
			prop, clamped, err := recipe.ApplyOps(pp.BaseRecipe, item.Mode, item.RecipeOps, item.LocalOps)
			if err != nil {
				errs[idx] = err
				return
			}
			// Server-enforced lock gate on EVERY variant before render!
			sanitized, blocked := recipe.EnforceLocks(pp.BaseRecipe, prop, pp.LockedFields)
			cand, err := o.evaluateCandidate(ctx, run, pp, sanitized, fmt.Sprintf("var_%d", idx+1), item.Label, "none", scratchDir, step*10+idx)
			if err != nil {
				errs[idx] = err
				return
			}
			cand.BlockedLockedFields = blocked
			cand.ClampedFields = clamped
			out[idx] = cand
		}(i, v)
	}
	wg.Wait()

	var valid []*candidateRecord
	for i, c := range out {
		if errs[i] == nil && c != nil {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return nil, errors.New("all variants failed rendering")
	}
	return valid, nil
}

// RunBatchAudit renders a Top 6-9 outlier 3x3 contact sheet and optionally invokes a single
// bounded VLM audit call (Tier 2 amortized cost).
func (o *Orchestrator) RunBatchAudit(ctx context.Context, tenantID, batchID string, outlierItems []store.BatchItem) (string, string, error) {
	if len(outlierItems) == 0 {
		return "", "批次内无离群帧，一致性良好", nil
	}
	if len(outlierItems) > 9 {
		outlierItems = outlierItems[:9]
	}
	var contactKey string
	var auditSummary string
	err := engine.WithScratchDir(o.scratchRoot, func(dir string) error {
		sheetItems := make([]engine.ContactSheetItem, 0, len(outlierItems))
		for i, it := range outlierItems {
			key := it.PreviewKey
			if key == "" {
				if a, err := o.store.GetAsset(ctx, tenantID, it.AssetID); err == nil {
					key = a.ThumbKey
				}
			}
			if key == "" {
				continue
			}
			localImg := filepath.Join(dir, fmt.Sprintf("tile_%d.jpg", i+1))
			if err := o.storage.CopyToPath(ctx, tenantID, key, localImg); err != nil {
				continue
			}
			sheetItems = append(sheetItems, engine.ContactSheetItem{
				Index:     i + 1,
				Label:     fmt.Sprintf("#%d ΔEV%+.2f ΔCCT%+.0f", i+1, it.DeltaEV, it.DeltaCCT),
				ImagePath: localImg,
			})
		}
		if len(sheetItems) == 0 {
			auditSummary = "无可抽检预览图"
			return nil
		}
		sheetOut := filepath.Join(dir, "contact_sheet.jpg")
		if _, err := o.engine.RenderContactSheet(ctx, engine.RenderContactSheetParams{
			Items:    sheetItems,
			TileSize: 512,
			OutPath:  sheetOut,
		}); err != nil {
			return err
		}
		contactKey = storage.TenantKey(tenantID, "batches", batchID, "audit_contact_sheet.jpg")
		if _, err := o.storage.PutFile(ctx, tenantID, contactKey, sheetOut); err != nil {
			return err
		}

		if o.llm != nil {
			if dataURL, derr := llm.EncodeImageDataURL(sheetOut, "image/jpeg"); derr == nil {
				auditCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				resp, cerr := o.llm.Chat(auditCtx, llm.ChatRequest{
					Model: o.vlmModel,
					Messages: []llm.Message{
						{Role: "system", Content: "你是 Kroma 批量调色一致性审片官。请简洁指出 3x3 离群联系表中需要微调的编号（如 #1/#3）及具体 EV/色温建议。"},
						{Role: "user", Parts: []llm.ContentPart{
							{Type: "text", Text: fmt.Sprintf("共 %d 张离群帧，请评估一致性并给出简洁修补建议：", len(sheetItems))},
							{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURL, Detail: "auto"}},
						}},
					},
				})
				if cerr == nil && resp.Content != "" {
					auditSummary = resp.Content
					return nil
				}
			}
		}
		auditSummary = fmt.Sprintf("已生成 %d 张离群帧 3x3 联系表供复核", len(sheetItems))
		return nil
	})
	return contactKey, auditSummary, err
}

// --- Helpers ---

func (o *Orchestrator) isLookMonochrome(pp *prePerceiveData, lookID *string) bool {
	if lookID == nil || *lookID == "" {
		return false
	}
	id := *lookID
	for _, lk := range pp.BuiltinLooks {
		if lk.ID == id {
			return lk.IsMonochrome
		}
	}
	if strings.HasPrefix(id, "custom:") {
		cid := strings.TrimPrefix(id, "custom:")
		for _, cl := range pp.CustomLooks {
			if cl.ID == cid {
				return cl.IsMonochrome
			}
		}
	}
	return false
}

func (o *Orchestrator) stageCustomLUT(ctx context.Context, tenantID string, pp *prePerceiveData, lookID *string, scratchDir string) string {
	if lookID == nil || !strings.HasPrefix(*lookID, "custom:") {
		return ""
	}
	cid := strings.TrimPrefix(*lookID, "custom:")
	for _, cl := range pp.CustomLooks {
		if cl.ID == cid && cl.CubeKey != "" {
			dst := filepath.Join(scratchDir, "custom_"+cid+".cube")
			if err := o.storage.CopyToPath(ctx, tenantID, cl.CubeKey, dst); err == nil {
				return dst
			}
		}
	}
	return ""
}

func (o *Orchestrator) emit(ctx context.Context, tenantID, runID, eventType string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{}`)
	}
	ev, err := o.store.AppendAgentEvent(ctx, tenantID, runID, eventType, string(b))
	if err != nil {
		o.logger.Warn("append agent event failed", "run_id", runID, "event", eventType, "err", err)
		return
	}
	o.Broker.Publish(ev)
}

func toolMsg(tc llm.ToolCall, payload any) llm.Message {
	b, _ := json.Marshal(payload)
	return llm.Message{
		Role:       "tool",
		ToolCallID: tc.ID,
		Name:       tc.Function.Name,
		Content:    string(b),
	}
}

func shouldVisualVerify(route string, cand *candidateRecord) bool {
	if cand == nil || cand.Critic.Verdict != "PASS" {
		return false
	}
	if route == RouteReference {
		return true
	}
	if route == RouteStandard && (len(cand.Recipe.LocalOps) > 0 || len(cand.DiffChips) >= 5) {
		return true
	}
	return false
}

func stripAllImages(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		if !m.HasImage() {
			out[i] = m
			continue
		}
		cp := m
		var parts []llm.ContentPart
		for _, p := range m.Parts {
			if p.Type == "text" {
				parts = append(parts, p)
			}
		}
		cp.Parts = parts
		out[i] = cp
	}
	return out
}

func buildSystemPrompt(route string) string {
	base := `你是 Kroma 专业参数化 AI 调色师（EditRecipe v2）。
严格遵守以下原则：
1. 100% 原片无损参数化调色，禁止虚构不存在的滑块或工具参数。
2. 优先使用命名语义区域（sky, skin, subject, foliage, background, highlights_zone, shadows_zone）做分层光影，注意低置信度（confidence < 0.5）区域要柔和克制。
3. 肤色优先保护：避免让 skin 区域 OKLab 色相偏绿/偏品红或过饱和。
4. 尊重用户 locked_fields（服务端会强制拦截任何对锁定字段的修改）。
5. 调整完成后务必通过 propose_recipe(finalize=true) 提交候选；若需要提供 2-3 套对比方案，调用 generate_variants。`
	if route == RouteFastDelta {
		return base + "\n当前为 Tier 0b 极速增量模式（无图像输入）：请基于当前配方和区域光学统计，直接用 propose_recipe(mode=\"delta\", finalize=true) 完成精准单维微调。"
	}
	if route == RouteReference {
		return base + "\n当前为参考图高保真迁移模式：可先参考已注入的数学迁移首帧 candidate_id，再结合参考图氛围与原片肤色做精细局部与色轮精修。"
	}
	return base
}

func buildPrePerceiveUserPrompt(run store.AgentRun, pp *prePerceiveData, preview *candidateRecord) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "用户指令：%s\n\n", run.Prompt)

	anaJSON, _ := json.Marshal(pp.Analysis)
	fmt.Fprintf(&sb, "【光学诊断 PRE_PERCEIVE】\n%s\n", string(anaJSON))

	// Compact semantic regions without file paths
	compactRegions := make([]map[string]any, 0, len(pp.Regions))
	for _, r := range pp.Regions {
		compactRegions = append(compactRegions, map[string]any{
			"id": r.ID, "area_pct": r.AreaPct, "confidence": r.Confidence,
			"mean_luma": r.MeanLuma, "clip_pct": r.ClipPct, "hue_deg": r.HueDeg, "chroma": r.Chroma, "wb_bias": r.WBBias,
		})
	}
	regJSON, _ := json.Marshal(compactRegions)
	fmt.Fprintf(&sb, "\n【语义区域统计】\n%s\n", string(regJSON))

	recJSON, _ := json.Marshal(pp.BaseRecipe)
	fmt.Fprintf(&sb, "\n【当前配方 base_revision_id=%s】\n%s\n", pp.BaseRevision.ID, string(recJSON))

	if len(pp.LockedFields) > 0 {
		locksJSON, _ := json.Marshal(pp.LockedFields)
		fmt.Fprintf(&sb, "\n【生效防 AI 覆写锁 locked_fields（严禁修改）】\n%s\n", string(locksJSON))
	}

	if len(pp.RecentRevisions) > 0 {
		fmt.Fprintf(&sb, "\n【最近版本历史（最新 5 版）】\n")
		for _, r := range pp.RecentRevisions {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", r.ID, r.AuthorType, r.Summary)
		}
	}

	if pp.TasteProfile != "" {
		fmt.Fprintf(&sb, "\n【租户审美偏好卡】\n%s\n", pp.TasteProfile)
	}

	if preview != nil {
		pRec, _ := json.Marshal(preview.Recipe)
		pCrit, _ := json.Marshal(preview.Critic)
		fmt.Fprintf(&sb, "\n【确定性数学首帧候选 candidate_id=%s】\nCritic: %s\nRecipe: %s\n可直接以 base_candidate_id=%s 为基础精修。\n",
			preview.ID, string(pCrit), string(pRec), preview.ID)
	}

	return sb.String()
}

func buildCriticRepairFeedback(cand *candidateRecord) string {
	critJSON, _ := json.Marshal(cand.Critic)
	return fmt.Sprintf(
		"物理门禁 Critic 拦截了候选 %s（verdict=FAIL, score=%.0f）。详细指标：%s。请仅基于数值反馈修正超标项（如回收高光/暗部、校正肤色色相或降低饱和度），并以 base_candidate_id=%q 调用 propose_recipe 重新验证。",
		cand.ID, cand.Critic.Score, string(critJSON), cand.ID,
	)
}

func computeQuotaUnits(route string, usage llm.Usage) int64 {
	if route == RouteRuleFast || usage.TotalTokens == 0 {
		return 0
	}
	units := int64(usage.TotalTokens)/100 + int64(usage.VisionCalls)*5
	if units < 1 {
		units = 1
	}
	return units
}
