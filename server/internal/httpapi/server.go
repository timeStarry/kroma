package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"kroma/server/internal/config"
	"kroma/server/internal/engine"
	"kroma/server/internal/harness"
	"kroma/server/internal/metrics"
	"kroma/server/internal/recipe"
	"kroma/server/internal/security"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

const (
	MaxCubeBytes = 4 << 20 // 4 MB hard limit for custom .cube 3D LUTs
)

// Server serves Kroma's public B/S API, Fetch SSE, stateless HMAC media, and static Web UI.
// It NEVER mounts /metrics (internal ops port only).
type Server struct {
	baseCtx     context.Context
	cfg         config.Config
	store       *store.Store
	storage     storage.ObjectStore
	engine      engine.Engine
	orch        *harness.Orchestrator
	signer      *security.MediaSigner
	limiter     *security.TenantRateLimiter
	metrics     *metrics.Registry
	logger      *slog.Logger
	mux         *http.ServeMux
	exportQueue chan struct{}
	exportSem   chan struct{}
	exportWG    sync.WaitGroup
}

type authPrincipal struct {
	TenantID  string
	UserID    string
	AuthType  string // "session" | "api_key"
	TokenHash string
}

type ctxKey string

const principalCtxKey ctxKey = "principal"

func NewServer(
	cfg config.Config,
	st *store.Store,
	objStore storage.ObjectStore,
	eng engine.Engine,
	orch *harness.Orchestrator,
	signer *security.MediaSigner,
	reg *metrics.Registry,
	logger *slog.Logger,
) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		baseCtx:     context.Background(),
		cfg:         cfg,
		store:       st,
		storage:     objStore,
		engine:      eng,
		orch:        orch,
		signer:      signer,
		limiter:     security.NewTenantRateLimiter(30, 60),
		metrics:     reg,
		logger:      logger,
		mux:         http.NewServeMux(),
		exportQueue: make(chan struct{}, 4), // bounded queued+running batch export cap
		exportSem:   make(chan struct{}, 2), // bounded concurrent batch export renders
	}
	s.registerRoutes()
	return s
}

// SetBaseContext binds background tasks (such as async batch exports) to the service root context.
func (s *Server) SetBaseContext(ctx context.Context) {
	if ctx != nil {
		s.baseCtx = ctx
	}
}

// WaitExports waits for in-flight background batch export jobs to finish during graceful shutdown.
func (s *Server) WaitExports(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.exportWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) Handler() http.Handler {
	return s.instrument(s.mux)
}

func (s *Server) registerRoutes() {
	// Auth & Account
	s.mux.HandleFunc("GET /api/v1/auth/mode", s.handleAuthMode)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handlePasswordLogin)
	s.mux.Handle("POST /api/v1/auth/logout", s.requireAuth(s.handleLogout))
	s.mux.HandleFunc("POST /api/v1/auth/dev-login", s.handleDevLogin)
	s.mux.Handle("POST /api/v1/auth/api-keys", s.requireAuth(s.handleCreateAPIKey))
	s.mux.Handle("GET /api/v1/auth/api-keys", s.requireAuth(s.handleListAPIKeys))
	s.mux.Handle("DELETE /api/v1/auth/api-keys/{id}", s.requireAuth(s.handleRevokeAPIKey))
	s.mux.Handle("GET /api/v1/me", s.requireAuth(s.handleMe))

	// Projects & Assets
	s.mux.Handle("POST /api/v1/projects", s.requireAuth(s.handleCreateProject))
	s.mux.Handle("GET /api/v1/projects", s.requireAuth(s.handleListProjects))
	s.mux.Handle("GET /api/v1/projects/{id}", s.requireAuth(s.handleGetProject))
	s.mux.Handle("POST /api/v1/projects/{id}/assets", s.requireAuth(s.handleUploadAsset))
	s.mux.Handle("GET /api/v1/projects/{id}/assets", s.requireAuth(s.handleListProjectAssets))
	s.mux.Handle("POST /api/v1/projects/{id}/samples", s.requireAuth(s.handleImportSamples))
	s.mux.Handle("GET /api/v1/assets/{id}", s.requireAuth(s.handleGetAsset))
	s.mux.Handle("GET /api/v1/assets/{id}/regions/{region}/mask", s.requireAuth(s.handleGetRegionMask))

	// Darkroom Revisions & Field Locks
	s.mux.Handle("POST /api/v1/assets/{id}/revisions", s.requireAuth(s.handleCreateRevision))
	s.mux.Handle("POST /api/v1/assets/{id}/head", s.requireAuth(s.handleSetHead))
	s.mux.Handle("PATCH /api/v1/assets/{id}/locks", s.requireAuth(s.handleUpdateLocks))

	// Agent Harness & Fetch SSE
	s.mux.Handle("POST /api/v1/assets/{id}/agent/runs", s.requireAuth(s.handleStartAgentRun))
	s.mux.Handle("GET /api/v1/agent/runs/{run_id}", s.requireAuth(s.handleGetAgentRun))
	s.mux.Handle("GET /api/v1/agent/runs/{run_id}/stream", s.requireAuth(s.handleStreamAgentRun))
	s.mux.Handle("POST /api/v1/agent/runs/{run_id}/cancel", s.requireAuth(s.handleCancelAgentRun))

	// Looks & Taste Memory
	s.mux.Handle("GET /api/v1/looks", s.requireAuth(s.handleListLooks))
	s.mux.Handle("GET /api/v1/looks/{id}/texture", s.requireAuth(s.handleGetLookTexture))
	s.mux.Handle("POST /api/v1/looks", s.requireAuth(s.handleCreateCustomLook))
	s.mux.Handle("DELETE /api/v1/looks/{id}", s.requireAuth(s.handleDeleteCustomLook))
	s.mux.Handle("GET /api/v1/taste", s.requireAuth(s.handleGetTaste))
	s.mux.Handle("PUT /api/v1/taste", s.requireAuth(s.handlePutTaste))

	// Single Export & Batch Workflows
	s.mux.Handle("POST /api/v1/assets/{id}/export", s.requireAuth(s.handleExportAsset))
	s.mux.Handle("POST /api/v1/projects/{id}/batches/cluster", s.requireAuth(s.handleClusterBatch))
	s.mux.Handle("GET /api/v1/batches/{id}", s.requireAuth(s.handleGetBatch))
	s.mux.Handle("PATCH /api/v1/batches/{id}/clusters", s.requireAuth(s.handlePatchBatchClusters))
	s.mux.Handle("POST /api/v1/batches/{id}/propagate", s.requireAuth(s.handlePropagateBatch))
	s.mux.Handle("POST /api/v1/batches/{id}/audit", s.requireAuth(s.handleAuditBatch))
	s.mux.Handle("POST /api/v1/batches/{id}/export", s.requireAuth(s.handleExportBatch))
	s.mux.Handle("GET /api/v1/exports/{job_id}", s.requireAuth(s.handleGetExportJob))

	// Stateless HMAC-signed media delivery (ZERO DB lookup!)
	s.mux.HandleFunc("GET /media/{token}", s.handleServeMedia)

	// Explicitly block /metrics on public port (defense in depth even with SPA fallback)
	s.mux.HandleFunc("/metrics", http.NotFound)

	// Static Web UI SPA hosting (web/dist)
	s.mux.HandleFunc("/", s.handleStaticWebUI)
}

// --- Middleware ---

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if fl, ok := sr.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http panic recovered", "path", r.URL.Path, "panic", rec)
				writeError(sr, http.StatusInternalServerError, "internal server error")
			}
			if s.metrics != nil {
				s.metrics.ObserveHTTP(r.Method, normalizeMetricRoute(r.URL.Path), sr.status, time.Since(start).Seconds())
			}
		}()

		// Security headers emitted on ALL responses
		sr.Header().Set("X-Content-Type-Options", "nosniff")
		sr.Header().Set("X-Frame-Options", "DENY")
		sr.Header().Set("Referrer-Policy", "no-referrer")
		sr.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; font-src 'self' data:; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")

		// CORS headers emitted ONLY when explicitly configured or in local development mode (same-origin by default).
		allowOrigin := strings.TrimSpace(s.cfg.CORSAllowedOrigin)
		if allowOrigin == "" && s.cfg.AppEnv == "development" {
			allowOrigin = "*"
		}
		if allowOrigin != "" {
			sr.Header().Set("Access-Control-Allow-Origin", allowOrigin)
			if allowOrigin != "*" {
				sr.Header().Add("Vary", "Origin")
			}
			sr.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			sr.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			sr.Header().Set("Access-Control-Expose-Headers", "X-Kroma-LUT-Size, X-Kroma-LUT-Format, X-Kroma-Domain-Min, X-Kroma-Domain-Max")
			if r.Method == http.MethodOptions {
				sr.WriteHeader(http.StatusNoContent)
				return
			}
		} else if r.Method == http.MethodOptions {
			sr.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(sr, r)
	})
}

func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// SECURITY REDLINE: NEVER accept ?token= in query strings (prevents leakage in logs/referrers).
		if r.URL.Query().Get("token") != "" || r.URL.Query().Get("access_token") != "" {
			writeError(w, http.StatusUnauthorized, "query string tokens are forbidden; use Authorization: Bearer header")
			return
		}
		authz := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(authz, "Bearer ") {
			writeError(w, http.StatusUnauthorized, "missing Bearer token")
			return
		}
		rawToken := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		if rawToken == "" {
			writeError(w, http.StatusUnauthorized, "empty Bearer token")
			return
		}
		hash := security.HashToken(rawToken)

		var p authPrincipal
		if sess, err := s.store.LookupSessionByHash(r.Context(), hash); err == nil {
			p = authPrincipal{
				TenantID:  sess.TenantID,
				UserID:    sess.UserID,
				AuthType:  "session",
				TokenHash: hash,
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			s.logger.Error("session lookup backend error", "err", err)
			writeError(w, http.StatusServiceUnavailable, "authentication service unavailable")
			return
		} else {
			key, kerr := s.store.LookupAPIKeyByHash(r.Context(), hash)
			if kerr == nil {
				p = authPrincipal{
					TenantID:  key.TenantID,
					UserID:    key.UserID,
					AuthType:  "api_key",
					TokenHash: hash,
				}
			} else if !errors.Is(kerr, store.ErrNotFound) {
				s.logger.Error("api key lookup backend error", "err", kerr)
				writeError(w, http.StatusServiceUnavailable, "authentication service unavailable")
				return
			} else {
				writeError(w, http.StatusUnauthorized, "invalid or expired token")
				return
			}
		}

		if !s.limiter.Allow(p.TenantID) {
			writeError(w, http.StatusTooManyRequests, "tenant rate limit exceeded")
			return
		}
		ctx := context.WithValue(r.Context(), principalCtxKey, p)
		next(w, r.WithContext(ctx))
	})
}

func getPrincipal(r *http.Request) authPrincipal {
	p, _ := r.Context().Value(principalCtxKey).(authPrincipal)
	return p
}

// --- Auth & Account Handlers ---

func (s *Server) isDevAuthActive() bool {
	return s.cfg.DevAuthEnabled && (s.cfg.AppEnv == "development" || s.cfg.AppEnv == "test")
}

func (s *Server) handleAuthMode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"app_env":               s.cfg.AppEnv,
		"dev_auth_enabled":      s.isDevAuthActive(),
		"password_auth_enabled": true,
		"self_signup_enabled":   false,
	})
}

func (s *Server) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" || req.Password == "" {
		writeError(w, http.StatusBadRequest, "email and password are required")
		return
	}

	ctx := r.Context()
	var usr store.User
	var err error
	if tid := strings.TrimSpace(req.TenantID); tid != "" {
		usr, err = s.store.GetTenantUserByEmail(ctx, tid, email)
	} else {
		usr, err = s.store.GetUserByEmail(ctx, email)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "invalid email or password")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "authentication service unavailable")
		return
	}
	if usr.PasswordHash == "" || !security.VerifyPassword(req.Password, usr.PasswordHash) {
		writeError(w, http.StatusUnauthorized, "invalid email or password")
		return
	}

	ten, err := s.store.GetTenant(ctx, usr.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load tenant")
		return
	}

	rawTok, hashTok, err := security.GenerateToken("krs_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate session token")
		return
	}
	sess, err := s.store.CreateSession(ctx, store.Session{
		TenantID:  ten.ID,
		UserID:    usr.ID,
		TokenHash: hashTok,
		ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"token":      rawTok,
		"expires_at": sess.ExpiresAt,
		"user_id":    usr.ID,
		"tenant_id":  ten.ID,
		"email":      usr.Email,
		"name":       usr.DisplayName,
		"tenant":     ten,
		"user":       usr,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	if p.AuthType == "session" && p.TokenHash != "" {
		if err := s.store.RevokeSessionByHash(r.Context(), p.TokenHash); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to revoke session")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDevLogin(w http.ResponseWriter, r *http.Request) {
	if !s.isDevAuthActive() {
		writeError(w, http.StatusForbidden, "dev-login is disabled")
		return
	}
	var req struct {
		TenantID    string `json:"tenant_id"`
		TenantName  string `json:"tenant_name"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.TenantID == "" {
		req.TenantID = "ten_dev"
	}
	if req.TenantName == "" {
		req.TenantName = "Kroma Dev Studio"
	}
	if req.Email == "" {
		req.Email = "dev@kroma.local"
	}
	if req.DisplayName == "" {
		req.DisplayName = "Darkroom Creator"
	}

	ctx := r.Context()
	ten, err := s.store.GetTenant(ctx, req.TenantID)
	if errors.Is(err, store.ErrNotFound) {
		ten, err = s.store.CreateTenant(ctx, store.Tenant{
			ID:                req.TenantID,
			Name:              req.TenantName,
			Plan:              "studio",
			MonthlyQuotaUnits: s.cfg.DefaultMonthlyQuotaUnits,
		})
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	usr, err := s.store.GetTenantUserByEmail(ctx, ten.ID, req.Email)
	if errors.Is(err, store.ErrNotFound) {
		usr, err = s.store.CreateUser(ctx, store.User{
			TenantID:    ten.ID,
			Email:       req.Email,
			DisplayName: req.DisplayName,
			Role:        "owner",
		})
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	rawTok, hashTok, err := security.GenerateToken("krs_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate session token")
		return
	}
	sess, err := s.store.CreateSession(ctx, store.Session{
		TenantID:  ten.ID,
		UserID:    usr.ID,
		TokenHash: hashTok,
		ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"token":      rawTok,
		"expires_at": sess.ExpiresAt,
		"user_id":    usr.ID,
		"tenant_id":  ten.ID,
		"email":      usr.Email,
		"name":       usr.DisplayName,
		"tenant":     ten,
		"user":       usr,
	})
}

func (s *Server) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	if p.AuthType != "session" {
		writeError(w, http.StatusForbidden, "session authentication required to create API keys")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = "API Key"
	}
	raw, hash, err := security.GenerateToken("krk_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate api key")
		return
	}
	k, err := s.store.CreateAPIKey(r.Context(), store.APIKey{
		TenantID:  p.TenantID,
		UserID:    p.UserID,
		Name:      strings.TrimSpace(req.Name),
		KeyPrefix: raw[:12],
		KeyHash:   hash,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"api_key": k,
		"secret":  raw,
	})
}

func (s *Server) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	keys, err := s.store.ListAPIKeys(r.Context(), p.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_keys": keys})
}

func (s *Server) handleRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	if p.AuthType != "session" {
		writeError(w, http.StatusForbidden, "session authentication required to revoke API keys")
		return
	}
	if err := s.store.RevokeAPIKey(r.Context(), p.TenantID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "api key not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	ten, err := s.store.GetTenant(r.Context(), p.TenantID)
	if err != nil {
		writeError(w, http.StatusNotFound, "tenant not found")
		return
	}
	usr, err := s.store.GetUser(r.Context(), p.TenantID, p.UserID)
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user_id":   usr.ID,
		"tenant_id": ten.ID,
		"email":     usr.Email,
		"name":      usr.DisplayName,
		"tenant":    ten,
		"user":      usr,
	})
}

// --- Agent Harness & Fetch SSE Handlers ---

func (s *Server) handleStartAgentRun(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	assetID := r.PathValue("id")
	var req struct {
		Mode           string `json:"mode"`
		Prompt         string `json:"prompt"`
		BaseRevisionID string `json:"base_revision_id"`
		RefAssetID     string `json:"ref_asset_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "standard", "variants", "reference", "baseline":
	default:
		writeError(w, http.StatusBadRequest, "invalid mode; allowed: auto, standard, variants, reference, baseline")
		return
	}
	refAssetID := strings.TrimSpace(req.RefAssetID)
	if mode == "reference" && refAssetID == "" {
		writeError(w, http.StatusBadRequest, "reference mode requires ref_asset_id")
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		switch mode {
		case "baseline":
			prompt = "光学自动纠偏"
		case "variants":
			prompt = "根据当前画面自动生成 3 套风格差异鲜明、画质纯净的专业调色方案"
		case "reference":
			prompt = "高保真迁移参考图影调与色彩氛围，同时保护原片主体质感与肤色"
		default: // auto or standard
			prompt = "智能自动精修：根据当前画面的曝光、色温、动态范围、高感噪点与主体层次，自动完成自然通透、画质纯净的商业级调色"
		}
	}

	run, decision, err := s.orch.StartRun(r.Context(), harness.StartRunInput{
		TenantID:       p.TenantID,
		AssetID:        assetID,
		BaseRevisionID: req.BaseRevisionID,
		Mode:           mode,
		Prompt:         prompt,
		RefAssetID:     refAssetID,
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset or revision not found")
			return
		}
		if errors.Is(err, store.ErrQuotaExceeded) {
			writeError(w, http.StatusTooManyRequests, "monthly AI quota exceeded")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id": run.ID,
		"status": run.Status,
		"route":  decision.Route,
		"tier":   decision.Tier,
		"budget": decision.Budget,
	})
}

func (s *Server) handleGetAgentRun(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	run, err := s.store.GetAgentRun(r.Context(), p.TenantID, r.PathValue("run_id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "agent run not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (s *Server) handleCancelAgentRun(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	runID := r.PathValue("run_id")
	if _, err := s.store.GetAgentRun(r.Context(), p.TenantID, runID); err != nil {
		writeError(w, http.StatusNotFound, "agent run not found")
		return
	}
	cancelled := s.orch.CancelRun(p.TenantID, runID)
	writeJSON(w, http.StatusOK, map[string]any{"run_id": runID, "cancelled": cancelled})
}

func (s *Server) handleStreamAgentRun(w http.ResponseWriter, r *http.Request) {
	p := getPrincipal(r)
	runID := r.PathValue("run_id")
	if _, err := s.store.GetAgentRun(r.Context(), p.TenantID, runID); err != nil {
		writeError(w, http.StatusNotFound, "agent run not found")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	var lastSentID int64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			lastSentID = n
		}
	}

	// Subscribe BEFORE initial DB replay so any event committed concurrently triggers a wakeup.
	liveCh, unsub := s.orch.Broker.Subscribe(runID)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	const replayPageSize = 100
	// DB-cursor-driven replay loop: SQLite is the single source of ordering and completeness.
	// Broker signals act strictly as wakeups so dropped live channel pushes never cause gaps or reordering.
	replayFromDB := func() (sawDone bool, ok bool) {
		for {
			page, err := s.store.ListAgentEventsAfterPaginated(r.Context(), p.TenantID, runID, lastSentID, replayPageSize)
			if err != nil {
				s.logger.Warn("sse db cursor replay failed", "run_id", runID, "after_id", lastSentID, "err", err)
				return false, false
			}
			for _, ev := range page {
				if ev.ID <= lastSentID {
					continue
				}
				if _, werr := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.EventType, ev.PayloadJSON); werr != nil {
					return false, false
				}
				flusher.Flush()
				lastSentID = ev.ID
				if ev.EventType == "done" {
					return true, true
				}
			}
			if len(page) < replayPageSize {
				return false, true
			}
		}
	}

	checkTerminalAndFinish := func() (finished bool) {
		freshRun, ferr := s.store.GetAgentRun(r.Context(), p.TenantID, runID)
		if ferr != nil || !isTerminalRunStatus(freshRun.Status) {
			return false
		}
		// Always replay persisted DB events first so the authoritative committed "done" event (with quota) is delivered.
		sawDone, ok := replayFromDB()
		if !ok || sawDone {
			return true
		}
		// Fallback only if the terminal run somehow lacks a persisted "done" event after Last-Event-ID.
		donePayload, _ := json.Marshal(map[string]any{
			"run_id":             freshRun.ID,
			"status":             freshRun.Status,
			"route":              freshRun.Route,
			"result_revision_id": freshRun.ResultRevisionID,
			"error":              freshRun.ErrorMsg,
		})
		_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", string(donePayload))
		flusher.Flush()
		return true
	}

	// 1. Initial paginated replay after Last-Event-ID.
	if sawDone, ok := replayFromDB(); !ok || sawDone {
		return
	}
	if checkTerminalAndFinish() {
		return
	}

	// 2. Wakeup-driven cursor loop with keepalive & periodic terminal-state recheck.
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case _, open := <-liveCh:
			if !open {
				return
			}
			// Coalesce burst wakeups before querying SQLite once.
		drainWakeups:
			for {
				select {
				case _, stillOpen := <-liveCh:
					if !stillOpen {
						break drainWakeups
					}
				default:
					break drainWakeups
				}
			}
			if sawDone, ok := replayFromDB(); !ok || sawDone {
				return
			}
			if checkTerminalAndFinish() {
				return
			}
		case <-keepalive.C:
			if _, werr := fmt.Fprint(w, ": keepalive\n\n"); werr != nil {
				return
			}
			flusher.Flush()
			if sawDone, ok := replayFromDB(); !ok || sawDone {
				return
			}
			if checkTerminalAndFinish() {
				return
			}
		}
	}
}

func isTerminalRunStatus(st string) bool {
	switch st {
	case "committed", "conflict", "safe_abort", "awaiting_selection", "cancelled", "failed":
		return true
	default:
		return false
	}
}

// --- Stateless HMAC-Signed Media Delivery (ZERO DB access!) ---

func (s *Server) handleServeMedia(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	now := time.Now().UTC()
	claims, err := s.signer.Verify(token, now)
	if err != nil {
		if errors.Is(err, security.ErrExpiredMediaToken) {
			writeError(w, http.StatusForbidden, "media url expired")
			return
		}
		writeError(w, http.StatusForbidden, "invalid media signature")
		return
	}

	rc, size, err := s.storage.Open(r.Context(), claims.TenantID, claims.ObjectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "media object not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to open media object")
		return
	}
	defer rc.Close()

	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(claims.ObjectKey)))
	if ct == "" {
		switch strings.ToLower(filepath.Ext(claims.ObjectKey)) {
		case ".cube", ".xmp":
			ct = "text/plain; charset=utf-8"
		case ".bin":
			ct = "application/octet-stream"
		case ".zip":
			ct = "application/zip"
		default:
			ct = "application/octet-stream"
		}
	}
	// Clamp Cache-Control max-age strictly to remaining token TTL (capped at 900s).
	remainingTTL := claims.ExpBucket - now.Unix()
	if remainingTTL < 0 {
		remainingTTL = 0
	}
	if remainingTTL > security.MediaBucketSeconds {
		remainingTTL = security.MediaBucketSeconds
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Cache-Control", fmt.Sprintf("private, max-age=%d, immutable", remainingTTL))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) signMediaURLChecked(tenantID, objectKey, purpose string) (string, error) {
	if objectKey == "" {
		return "", nil
	}
	tok, _, err := s.signer.Sign(tenantID, objectKey, purpose, time.Now().UTC())
	if err != nil {
		return "", err
	}
	return "/media/" + tok, nil
}

func (s *Server) signMediaURL(tenantID, objectKey, purpose string) string {
	urlStr, err := s.signMediaURLChecked(tenantID, objectKey, purpose)
	if err != nil {
		s.logger.Warn("sign media url failed", "tenant_id", tenantID, "purpose", purpose, "err", err)
		return ""
	}
	return urlStr
}

// --- Static Web UI (web/dist) ---

func (s *Server) handleStaticWebUI(w http.ResponseWriter, r *http.Request) {
	// Never serve SPA for unknown /api/ or /media/ or /metrics routes
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/media/") || r.URL.Path == "/metrics" {
		http.NotFound(w, r)
		return
	}
	distDir := s.cfg.WebDistDir
	if distDir == "" {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(distDir)
	if err != nil || !info.IsDir() {
		http.NotFound(w, r)
		return
	}

	absDist, err := filepath.Abs(distDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cleanDistPrefix := filepath.Clean(absDist) + string(os.PathSeparator)
	cleanRel := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), string(filepath.Separator))
	candidate := filepath.Clean(filepath.Join(absDist, cleanRel))
	if strings.HasPrefix(candidate, cleanDistPrefix) {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			http.ServeFile(w, r, candidate)
			return
		}
	}
	indexPath := filepath.Join(absDist, "index.html")
	if _, err := os.Stat(indexPath); err == nil {
		http.ServeFile(w, r, indexPath)
		return
	}
	http.NotFound(w, r)
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func normalizeMetricRoute(path string) string {
	switch {
	case strings.HasPrefix(path, "/media/"):
		return "/media/:token"
	case strings.HasPrefix(path, "/api/v1/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/"), "/")
		for i, seg := range parts {
			if strings.Contains(seg, "_") && len(seg) >= 8 {
				parts[i] = ":id"
			}
		}
		return "/api/v1/" + strings.Join(parts, "/")
	default:
		return "/static"
	}
}

// Reference unused recipe import in this file for shared helper consistency.
var _ = recipe.Default
