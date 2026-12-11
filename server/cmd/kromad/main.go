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
	defer st.Close()

	objStore, err := storage.NewLocalFS(filepath.Join(cfg.DataDir, "objects"))
	if err != nil {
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
			logger.Error("failed to initialize engine worker pool", "err", perr)
			os.Exit(1)
		}
		eng = pool
	}
	defer eng.Close()

	var llmClient llm.Client
	if cfg.OpenAIAPIKey != "" {
		llmClient = llm.NewOpenAIClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, reg)
	} else {
		logger.Warn("OPENAI_API_KEY not set; Tier 0b/1 LLM routes will fail until configured")
	}

	orch := harness.NewOrchestrator(harness.Config{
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

	// Background expired sandbox candidate GC
	gcCtx, gcCancel := context.WithCancel(context.Background())
	defer gcCancel()
	go runSandboxGC(gcCtx, st, objStore, logger)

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

	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig.String())
	case srvErr := <-errCh:
		logger.Error("http server fatal error", "err", srvErr)
	}

	gcCancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutCancel()
	_ = pubHTTP.Shutdown(shutCtx)
	_ = opsHTTP.Shutdown(shutCtx)
	apiServer.WaitExports(shutCtx)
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
			objs, err := st.DeleteExpiredSandboxCandidates(gcRunCtx, now.UTC())
			if err != nil {
				logger.Warn("sandbox gc db sweep failed", "err", err)
			} else if len(objs) > 0 {
				removed := 0
				for _, o := range objs {
					if err := objStore.Delete(gcRunCtx, o.TenantID, o.Key); err == nil {
						removed++
					}
				}
				logger.Info("sandbox gc completed", "expired_objects", len(objs), "deleted", removed)
			}
			cancel()
		}
	}
}
