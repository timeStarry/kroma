package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"kroma/server/internal/config"
	"kroma/server/internal/engine"
	"kroma/server/internal/harness"
	"kroma/server/internal/httpapi"
	"kroma/server/internal/llm"
	"kroma/server/internal/metrics"
	"kroma/server/internal/opsapi"
	"kroma/server/internal/security"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.LoadFromEnv()
	if err != nil {
		logger.Error("configuration validation failed (fail-closed)", "err", err)
		os.Exit(1)
	}
	logger.Info("starting kromad", "config", cfg.RedactedSummary())

	if indexPath := filepath.Join(cfg.WebDistDir, "index.html"); cfg.WebDistDir != "" {
		if _, statErr := os.Stat(indexPath); statErr != nil {
			absDist, _ := filepath.Abs(cfg.WebDistDir)
			logger.Warn("WEB_DIST_DIR does not contain index.html; browser '/' will return 404 until web is built or WEB_DIST_DIR is fixed",
				"web_dist_dir", cfg.WebDistDir, "abs_path", absDist)
		}
	}

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		logger.Error("failed to create DATA_DIR", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "kroma.db"))
	if err != nil {
		logger.Error("failed to open sqlite dual-pool", "err", err)
		os.Exit(1)
	}

	initCtx, initCancel := context.WithTimeout(context.Background(), 15*time.Second)
	if staleRuns, staleExports, rerr := st.MarkInterruptedJobsFailed(initCtx); rerr != nil {
		logger.Warn("failed to recover interrupted jobs on startup", "err", rerr)
	} else if staleRuns > 0 || staleExports > 0 {
		logger.Info("recovered interrupted jobs from prior crash", "runs", staleRuns, "exports", staleExports)
	}

	if cfg.AdminEmail != "" && cfg.AdminPassword != "" {
		pwHash, herr := security.HashPassword(cfg.AdminPassword)
		if herr != nil {
			initCancel()
			_ = st.Close()
			logger.Error("failed to hash bootstrap admin password", "err", herr)
			os.Exit(1)
		}
		ten, usr, berr := st.EnsureBootstrapAdmin(initCtx, cfg.AdminTenantID, cfg.AdminEmail, "Kroma Admin", pwHash, cfg.DefaultMonthlyQuotaUnits)
		if berr != nil {
			initCancel()
			_ = st.Close()
			logger.Error("failed to bootstrap admin account", "err", berr)
			os.Exit(1)
		}
		logger.Info("bootstrap admin account ready", "tenant_id", ten.ID, "user_id", usr.ID, "email", usr.Email)
	}
	initCancel()

	objStore, err := storage.NewLocalFS(filepath.Join(cfg.DataDir, "objects"))
	if err != nil {
		_ = st.Close()
		logger.Error("failed to open object store", "err", err)
		os.Exit(1)
	}

	reg := metrics.NewRegistry()
	scratchRoot := filepath.Join(cfg.DataDir, "scratch")

	var eng engine.Engine
	if cfg.UseFakeEngine {
		logger.Warn("USE_FAKE_ENGINE=true active (non-production only)")
		eng = engine.NewFakeEngine()
	} else {
		if _, statErr := os.Stat(cfg.EngineBin); statErr != nil {
			if _, lookErr := exec.LookPath(cfg.EngineBin); lookErr != nil {
				_ = st.Close()
				absBin, _ := filepath.Abs(cfg.EngineBin)
				logger.Error("ENGINE_BIN not found; build engine (`cargo build --release --manifest-path engine/Cargo.toml`) or set ENGINE_BIN",
					"engine_bin", cfg.EngineBin, "abs_path", absBin)
				os.Exit(1)
			}
		}
		pool, perr := engine.NewPool(engine.PoolConfig{
			BinPath:            cfg.EngineBin,
			ScratchRoot:        scratchRoot,
			InteractiveWorkers: cfg.EngineInteractiveWorkers,
			HeavyWorkers:       cfg.EngineHeavyWorkers,
			Metrics:            reg,
			Logger:             logger,
		})
		if perr != nil {
			_ = st.Close()
			logger.Error("failed to initialize engine worker pool", "err", perr)
			os.Exit(1)
		}
		eng = pool
	}

	var llmClient llm.Client
	if cfg.OpenAIAPIKey != "" {
		llmClient = llm.NewOpenAIClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, reg)
	} else {
		logger.Warn("OPENAI_API_KEY not set; Tier 0b/1 LLM routes will fail until configured")
	}

	// Root service context wired into orchestrator, async exports, and sandbox GC for clean shutdown.
	srvCtx, srvCancel := context.WithCancel(context.Background())

	orch := harness.NewOrchestrator(harness.Config{
		BaseCtx:     srvCtx,
		Store:       st,
		Storage:     objStore,
		Engine:      eng,
		LLM:         llmClient,
		Metrics:     reg,
		VLMModel:    cfg.VLMModel,
		FastModel:   cfg.FastModel,
		ScratchRoot: scratchRoot,
		SandboxTTL:  cfg.SandboxTTL,
		Logger:      logger,
	})

	signer := security.NewMediaSigner(cfg.HMACKeyID, cfg.HMACSecret)
	apiServer := httpapi.NewServer(cfg, st, objStore, eng, orch, signer, reg, logger)
	apiServer.SetBaseContext(srvCtx)

	pubHTTP := &http.Server{
		Addr:              cfg.PublicListenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	opsHTTP := &http.Server{
		Addr:              cfg.OpsListenAddr,
		Handler:           opsapi.Handler(st, eng, reg),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	// Background expired sandbox candidate GC tracked via WaitGroup
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		runSandboxGC(srvCtx, st, objStore, logger)
	}()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("public API server listening", "addr", cfg.PublicListenAddr)
		if err := pubHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		logger.Info("internal ops server listening", "addr", cfg.OpsListenAddr)
		if err := opsHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	fatalExit := false
	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig.String())
	case srvErr := <-errCh:
		logger.Error("http server fatal error", "err", srvErr)
		fatalExit = true
	}

	// Ordered graceful shutdown: cancel root ctx -> stop HTTP listeners -> drain runs, exports & GC -> close engine & DB!
	srvCancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutCancel()
	_ = pubHTTP.Shutdown(shutCtx)
	_ = opsHTTP.Shutdown(shutCtx)
	orch.WaitRuns(shutCtx)
	apiServer.WaitExports(shutCtx)
	gcWG.Wait()
	_ = eng.Close()
	_ = st.Close()

	if fatalExit {
		logger.Error("kromad exited due to fatal listener error")
		os.Exit(1)
	}
	logger.Info("kromad stopped cleanly")
}

func runSandboxGC(ctx context.Context, st *store.Store, objStore storage.ObjectStore, logger *slog.Logger) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			gcRunCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			swept, removedRows, objFailures := sweepExpiredSandboxCandidates(gcRunCtx, st, objStore, now.UTC(), logger)
			if swept > 0 || objFailures > 0 {
				logger.Info("sandbox gc completed", "expired_candidates", swept, "deleted_rows", removedRows, "object_delete_failures", objFailures)
			}
			cancel()
		}
	}
}

// sweepExpiredSandboxCandidates deletes object files FIRST and deletes the DB row ONLY when
// all associated objects are removed (or already absent), so transient storage errors retry automatically.
func sweepExpiredSandboxCandidates(ctx context.Context, st *store.Store, objStore storage.ObjectStore, before time.Time, logger *slog.Logger) (swept, removedRows, objFailures int) {
	const batchLimit = 200
	const maxBatches = 5
	for batch := 0; batch < maxBatches; batch++ {
		if ctx.Err() != nil {
			break
		}
		cands, err := st.ListExpiredSandboxCandidates(ctx, before, batchLimit)
		if err != nil {
			logger.Warn("sandbox gc list failed", "err", err)
			break
		}
		if len(cands) == 0 {
			break
		}
		batchRemoved := 0
		for _, cand := range cands {
			swept++
			allDeleted := true
			if cand.PreviewKey != "" {
				if err := objStore.Delete(ctx, cand.TenantID, cand.PreviewKey); err != nil {
					allDeleted = false
					objFailures++
					logger.Warn("sandbox gc preview delete failed; retaining row for retry", "candidate_id", cand.ID, "err", err)
				}
			}
			if allDeleted && cand.CompareKey != "" {
				if err := objStore.Delete(ctx, cand.TenantID, cand.CompareKey); err != nil {
					allDeleted = false
					objFailures++
					logger.Warn("sandbox gc compare delete failed; retaining row for retry", "candidate_id", cand.ID, "err", err)
				}
			}
			if allDeleted {
				if err := st.DeleteSandboxCandidateByID(ctx, cand.TenantID, cand.ID); err != nil {
					logger.Warn("sandbox gc db row delete failed", "candidate_id", cand.ID, "err", err)
				} else {
					removedRows++
					batchRemoved++
				}
			}
		}
		// Avoid spinning forever on a batch whose objects all failed to delete.
		if len(cands) < batchLimit || batchRemoved == 0 {
			break
		}
	}
	return swept, removedRows, objFailures
}
