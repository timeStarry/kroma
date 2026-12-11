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
	cfg       config.Config
	store     *store.Store
	storage   storage.ObjectStore
	engine    engine.Engine
	orch      *harness.Orchestrator
	signer    *security.MediaSigner
	limiter   *security.TenantRateLimiter
	metrics   *metrics.Registry
	logger    *slog.Logger
	mux       *http.ServeMux
	exportSem chan struct{}
	exportWG  sync.WaitGroup
}

type authPrincipal struct {
	TenantID string
	UserID   string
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
		cfg:       cfg,
		store:     st,
		storage:   objStore,
		engine:    eng,
		orch:      orch,
		signer:    signer,
		limiter:   security.NewTenantRateLimiter(30, 60),
		metrics:   reg,
		logger:    logger,
		mux:       http.NewServeMux(),
		exportSem: make(chan struct{}, 2), // bounded batch export concurrency
	}
	s.registerRoutes()
	return s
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

		// CORS & security headers emitted on ALL responses (not only OPTIONS)
		sr.Header().Set("X-Content-Type-Options", "nosniff")
		sr.Header().Set("Access-Control-Allow-Origin", "*")
		sr.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		sr.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
		sr.Header().Set("Access-Control-Expose-Headers", "X-Kroma-LUT-Size, X-Kroma-LUT-Format, X-Kroma-Domain-Min, X-Kroma-Domain-Max")
		if r.Method == http.MethodOptions {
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
			p = authPrincipal{TenantID: sess.TenantID, UserID: sess.UserID}
		} else if key, err := s.store.LookupAPIKeyByHash(r.Context(), hash); err == nil {
			p = authPrincipal{TenantID: key.TenantID, UserID: key.UserID}
		} else {
			writeError(w, http.StatusUnauthorized, "invalid or expired token")
			return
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

func (s *Server) handleDevLogin(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DevAuthEnabled || s.cfg.AppEnv == "production" {
		writeError(w, http.StatusForbidden, "dev-login is disabled")
		return
	}
	var req struct {
		TenantID    string `json:"tenant_id"`
		TenantName  string `json:"tenant_name"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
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

	usr, err := s.store.GetUserByEmail(ctx, ten.ID, req.Email)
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
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Prompt) == "" && req.RefAssetID == "" {
		writeError(w, http.StatusBadRequest, "prompt or ref_asset_id is required")
		return
	}
	if req.Mode == "" {
		req.Mode = "auto"
	}

	run, decision, err := s.orch.StartRun(r.Context(), harness.StartRunInput{
		TenantID:       p.TenantID,
		AssetID:        assetID,
		BaseRevisionID: req.BaseRevisionID,
		Mode:           req.Mode,
		Prompt:         req.Prompt,
		RefAssetID:     req.RefAssetID,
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
	run, err := s.store.GetAgentRun(r.Context(), p.TenantID, runID)
	if err != nil {
		writeError(w, http.StatusNotFound, "agent run not found")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	var lastID int64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			lastID = n
		}
	}

	// Subscribe BEFORE loading backlog so no live events are missed in the gap.
	liveCh, unsub := s.orch.Broker.Subscribe(runID)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	sendEvent := func(ev store.AgentEvent) bool {
		if ev.ID <= lastID {
			return false
		}
		lastID = ev.ID
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.EventType, ev.PayloadJSON)
		flusher.Flush()
		return ev.EventType == "done"
	}

	// 1. Replay persisted events after Last-Event-ID
	backlog, err := s.store.ListAgentEventsAfter(r.Context(), p.TenantID, runID, lastID)
	if err == nil {
		for _, ev := range backlog {
			if sendEvent(ev) {
				return
			}
		}
	}

	// P1-6 Race Fix: ALWAYS re-query GetAgentRun AFTER Subscribe + backlog replay.
	// If the run reached a terminal state between initial lookup and subscribe, replay any
	// stragglers and terminate immediately so clients NEVER hang on reconnect!
	freshRun, ferr := s.store.GetAgentRun(r.Context(), p.TenantID, runID)
	if ferr == nil && isTerminalRunStatus(freshRun.Status) {
		more, _ := s.store.ListAgentEventsAfter(r.Context(), p.TenantID, runID, lastID)
		for _, ev := range more {
			if sendEvent(ev) {
				return
			}
		}
		// Synthesize terminal done event if somehow absent after Last-Event-ID
		donePayload, _ := json.Marshal(map[string]any{
			"run_id":             freshRun.ID,
			"status":             freshRun.Status,
			"route":              freshRun.Route,
			"result_revision_id": freshRun.ResultRevisionID,
			"error":              freshRun.ErrorMsg,
		})
		fmt.Fprintf(w, "event: done\ndata: %s\n\n", string(donePayload))
		flusher.Flush()
		return
	}
	_ = run

	// 2. Stream live events with keepalive
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-liveCh:
			if ev.TenantID != p.TenantID {
				continue
			}
			if sendEvent(ev) {
				return
			}
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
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
	claims, err := s.signer.Verify(token, time.Now().UTC())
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
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Cache-Control", "private, max-age=900, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) signMediaURL(tenantID, objectKey, purpose string) string {
	if objectKey == "" {
		return ""
	}
	tok, _, err := s.signer.Sign(tenantID, objectKey, purpose, time.Now().UTC())
	if err != nil {
		return ""
	}
	return "/media/" + tok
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
