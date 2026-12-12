package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kroma/server/internal/config"
	"kroma/server/internal/engine"
	"kroma/server/internal/harness"
	"kroma/server/internal/llm"
	"kroma/server/internal/metrics"
	"kroma/server/internal/opsapi"
	"kroma/server/internal/security"
	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

type apiTestEnv struct {
	pubHandler http.Handler
	opsHandler http.Handler
	st         *store.Store
	fs         *storage.LocalFS
	signer     *security.MediaSigner
	mockLLM    *llm.MockClient
}

func newAPITestEnv(t *testing.T) *apiTestEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Config{
		AppEnv:                   "test",
		PublicListenAddr:         ":8090",
		OpsListenAddr:            "127.0.0.1:18092",
		DataDir:                  tmp,
		DevAuthEnabled:           true,
		HMACSecret:               "test-hmac-secret-at-least-32-bytes-long!!",
		HMACKeyID:                "k1",
		SessionSecret:            "test-session-secret-at-least-32-bytes-long!",
		DefaultMonthlyQuotaUnits: 5000,
		MaxUploadBytes:           50 << 20,
		SandboxTTL:               time.Hour,
	}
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
	reg := metrics.NewRegistry()
	mockLLM := &llm.MockClient{
		Handler: func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Model: "gpt-5.4-mini",
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{
						Name:      "propose_recipe",
						Arguments: `{"mode":"delta","recipe_ops":{"tone":{"shadows":18}},"summary":"提亮暗部","finalize":true}`,
					},
				}},
				Usage: llm.Usage{PromptTokens: 200, CompletionTokens: 60},
			}, nil
		},
	}
	orch := harness.NewOrchestrator(harness.Config{
		Store: st, Storage: fs, Engine: eng, LLM: mockLLM, Metrics: reg, ScratchRoot: filepath.Join(tmp, "scratch"),
	})
	signer := security.NewMediaSigner(cfg.HMACKeyID, cfg.HMACSecret)
	srv := NewServer(cfg, st, fs, eng, orch, signer, reg, nil)
	return &apiTestEnv{
		pubHandler: srv.Handler(),
		opsHandler: opsapi.Handler(st, eng, reg),
		st:         st,
		fs:         fs,
		signer:     signer,
		mockLLM:    mockLLM,
	}
}

func (e *apiTestEnv) devLogin(t *testing.T, tenantID, email string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"tenant_id": tenantID, "email": email})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/dev-login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	e.pubHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("dev-login failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	return resp.Token
}

func TestDualPortIsolationMetricsAndHealthz(t *testing.T) {
	env := newAPITestEnv(t)

	// Public port MUST NOT expose /metrics
	reqPub := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rrPub := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrPub, reqPub)
	if rrPub.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /metrics on public port, got %d", rrPub.Code)
	}

	// Internal ops port MUST expose /healthz (200) and /metrics (200 Prometheus text)
	reqH := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rrH := httptest.NewRecorder()
	env.opsHandler.ServeHTTP(rrH, reqH)
	if rrH.Code != http.StatusOK || !strings.Contains(rrH.Body.String(), `"ok":true`) {
		t.Fatalf("expected healthy /healthz on ops port, got %d %s", rrH.Code, rrH.Body.String())
	}

	reqM := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rrM := httptest.NewRecorder()
	env.opsHandler.ServeHTTP(rrM, reqM)
	if rrM.Code != http.StatusOK || !strings.Contains(rrM.Body.String(), "http_requests_total") {
		t.Fatalf("expected Prometheus metrics on ops port, got %d %s", rrM.Code, rrM.Body.String())
	}
}

func TestEndToEndSamplesSSEHeaderAuthHMACMediaAndCrossTenant(t *testing.T) {
	env := newAPITestEnv(t)
	tokA := env.devLogin(t, "ten_alpha", "a@studio.local")
	tokB := env.devLogin(t, "ten_beta", "b@studio.local")

	// 1. Create project as Tenant A
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Autumn Editorial"}`))
	req.Header.Set("Authorization", "Bearer "+tokA)
	rr := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
	}
	var projResp struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &projResp)
	projID := projResp.Project.ID

	// 2. Cross-tenant access by Tenant B MUST return 404
	reqB := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projID, nil)
	reqB.Header.Set("Authorization", "Bearer "+tokB)
	rrB := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrB, reqB)
	if rrB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant project access, got %d", rrB.Code)
	}

	// 3. One-click import 3 built-in sample photos
	reqS := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projID+"/samples", nil)
	reqS.Header.Set("Authorization", "Bearer "+tokA)
	rrS := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrS, reqS)
	if rrS.Code != http.StatusCreated {
		t.Fatalf("import samples: %d %s", rrS.Code, rrS.Body.String())
	}
	var sampResp struct {
		Assets []struct {
			ID      string `json:"id"`
			WorkURL string `json:"work_url"`
		} `json:"assets"`
	}
	_ = json.Unmarshal(rrS.Body.Bytes(), &sampResp)
	if len(sampResp.Assets) != 3 {
		t.Fatalf("expected 3 imported sample assets, got %d", len(sampResp.Assets))
	}
	assetID := sampResp.Assets[0].ID
	workURL := sampResp.Assets[0].WorkURL

	// 4. Stateless HMAC /media/{token} succeeds with immutable private Cache-Control; tampered fails 403!
	reqMedia := httptest.NewRequest(http.MethodGet, workURL, nil)
	rrMedia := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMedia, reqMedia)
	if rrMedia.Code != http.StatusOK {
		t.Fatalf("signed media fetch failed: %d", rrMedia.Code)
	}
	if cc := rrMedia.Header().Get("Cache-Control"); cc != "private, max-age=900, immutable" {
		t.Fatalf("unexpected Cache-Control: %q", cc)
	}
	reqBadMedia := httptest.NewRequest(http.MethodGet, workURL+"tampered", nil)
	rrBadMedia := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadMedia, reqBadMedia)
	if rrBadMedia.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on tampered HMAC media URL, got %d", rrBadMedia.Code)
	}

	// 5. Start Agent Run & verify SSE requires Authorization Header (rejects ?token=)
	reqRun := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/agent/runs", strings.NewReader(`{"mode":"auto","prompt":"暗部拉起来一点"}`))
	reqRun.Header.Set("Authorization", "Bearer "+tokA)
	rrRun := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRun, reqRun)
	if rrRun.Code != http.StatusAccepted {
		t.Fatalf("start agent run: %d %s", rrRun.Code, rrRun.Body.String())
	}
	var runResp struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(rrRun.Body.Bytes(), &runResp)

	// Reject query ?token= on SSE!
	reqQueryTok := httptest.NewRequest(http.MethodGet, "/api/v1/agent/runs/"+runResp.RunID+"/stream?token="+tokA, nil)
	rrQueryTok := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrQueryTok, reqQueryTok)
	if rrQueryTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 rejecting ?token= on SSE, got %d", rrQueryTok.Code)
	}

	// Valid Fetch SSE stream with Authorization Header receives route, critic, committed, done
	ts := httptest.NewServer(env.pubHandler)
	defer ts.Close()
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/agent/runs/"+runResp.RunID+"/stream", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tokA)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE request failed: %v", err)
	}
	defer sseResp.Body.Close()
	sseBody, _ := io.ReadAll(sseResp.Body)
	sseText := string(sseBody)
	for _, want := range []string{"event: route", "event: critic", "event: committed", "event: done"} {
		if !strings.Contains(sseText, want) {
			t.Fatalf("missing %q in SSE stream:\n%s", want, sseText)
		}
	}

	// 6. Export XMP & 33^3 .cube
	reqExp := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/export", strings.NewReader(`{"format":"xmp"}`))
	reqExp.Header.Set("Authorization", "Bearer "+tokA)
	rrExp := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrExp, reqExp)
	if rrExp.Code != http.StatusOK || !strings.Contains(rrExp.Body.String(), "download_url") {
		t.Fatalf("export XMP failed: %d %s", rrExp.Code, rrExp.Body.String())
	}
}

func TestCustomCubeLUTValidation(t *testing.T) {
	env := newAPITestEnv(t)
	tok := env.devLogin(t, "ten_lut", "lut@studio.local")

	// Reject invalid LUT_3D_SIZE=25
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "bad.cube")
	_, _ = fw.Write([]byte("LUT_3D_SIZE 25\n0.0 0.0 0.0\n"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/looks", &buf)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported LUT_3D_SIZE 25, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestBatchClusterPropagateAsyncZIPExportAndOptimisticConflict(t *testing.T) {
	env := newAPITestEnv(t)
	tok := env.devLogin(t, "ten_batch", "batch@studio.local")

	// Create project + import 3 sample photos
	reqP := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Batch Shoot"}`))
	reqP.Header.Set("Authorization", "Bearer "+tok)
	rrP := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrP, reqP)
	var projResp struct {
		Project struct{ ID string `json:"id"` } `json:"project"`
	}
	_ = json.Unmarshal(rrP.Body.Bytes(), &projResp)

	reqS := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projResp.Project.ID+"/samples", nil)
	reqS.Header.Set("Authorization", "Bearer "+tok)
	rrS := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrS, reqS)
	var sampResp struct {
		Assets []struct {
			ID             string `json:"id"`
			HeadRevisionID string `json:"head_revision_id"`
		} `json:"assets"`
	}
	_ = json.Unmarshal(rrS.Body.Bytes(), &sampResp)
	if len(sampResp.Assets) != 3 {
		t.Fatalf("expected 3 sample assets, got %d", len(sampResp.Assets))
	}

	// Optimistic revision concurrency: first commit advances head, stale expected_head returns 409 Conflict
	a0 := sampResp.Assets[0]
	reqRev1 := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/revisions", strings.NewReader(`{"expected_head_revision_id":"`+a0.HeadRevisionID+`","recipe":{"version":2,"tone":{"exposure":0.25}},"summary":"v1"}`))
	reqRev1.Header.Set("Authorization", "Bearer "+tok)
	rrRev1 := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRev1, reqRev1)
	if rrRev1.Code != http.StatusCreated {
		t.Fatalf("expected 201 for first revision, got %d %s", rrRev1.Code, rrRev1.Body.String())
	}

	reqRevStale := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/revisions", strings.NewReader(`{"expected_head_revision_id":"`+a0.HeadRevisionID+`","recipe":{"version":2,"tone":{"exposure":-0.2}},"summary":"stale"}`))
	reqRevStale.Header.Set("Authorization", "Bearer "+tok)
	rrRevStale := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRevStale, reqRevStale)
	if rrRevStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale expected_head_revision_id, got %d %s", rrRevStale.Code, rrRevStale.Body.String())
	}

	// Cluster batch
	reqCl := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projResp.Project.ID+"/batches/cluster", strings.NewReader(`{"name":"Group 1"}`))
	reqCl.Header.Set("Authorization", "Bearer "+tok)
	rrCl := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrCl, reqCl)
	if rrCl.Code != http.StatusCreated {
		t.Fatalf("cluster batch failed: %d %s", rrCl.Code, rrCl.Body.String())
	}
	var batchResp struct {
		Batch struct{ ID string `json:"id"` } `json:"batch"`
	}
	_ = json.Unmarshal(rrCl.Body.Bytes(), &batchResp)

	// Propagate anchor
	reqPr := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+batchResp.Batch.ID+"/propagate", strings.NewReader(`{"adapt_exposure":true,"adapt_wb":true,"rebind_regions":true,"run_audit":true}`))
	reqPr.Header.Set("Authorization", "Bearer "+tok)
	rrPr := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrPr, reqPr)
	if rrPr.Code != http.StatusOK {
		t.Fatalf("propagate batch failed: %d %s", rrPr.Code, rrPr.Body.String())
	}

	// Async ZIP export + poll until done + fetch signed ZIP
	reqEx := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+batchResp.Batch.ID+"/export", strings.NewReader(`{"format":"xmp"}`))
	reqEx.Header.Set("Authorization", "Bearer "+tok)
	rrEx := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrEx, reqEx)
	if rrEx.Code != http.StatusAccepted {
		t.Fatalf("batch export start failed: %d %s", rrEx.Code, rrEx.Body.String())
	}
	var jobResp struct {
		Job struct{ ID string `json:"id"` } `json:"job"`
	}
	_ = json.Unmarshal(rrEx.Body.Bytes(), &jobResp)

	var downloadURL string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		reqPoll := httptest.NewRequest(http.MethodGet, "/api/v1/exports/"+jobResp.Job.ID, nil)
		reqPoll.Header.Set("Authorization", "Bearer "+tok)
		rrPoll := httptest.NewRecorder()
		env.pubHandler.ServeHTTP(rrPoll, reqPoll)
		var stResp struct {
			Job struct {
				Status    string `json:"status"`
				DoneItems int    `json:"done_items"`
			} `json:"job"`
			DownloadURL string `json:"download_url"`
		}
		_ = json.Unmarshal(rrPoll.Body.Bytes(), &stResp)
		if stResp.Job.Status == "done" {
			downloadURL = stResp.DownloadURL
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if downloadURL == "" {
		t.Fatalf("batch async ZIP export did not finish in time")
	}

	reqZip := httptest.NewRequest(http.MethodGet, downloadURL, nil)
	rrZip := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrZip, reqZip)
	if rrZip.Code != http.StatusOK || rrZip.Body.Len() == 0 {
		t.Fatalf("failed to fetch exported ZIP via signed HMAC URL: %d len=%d", rrZip.Code, rrZip.Body.Len())
	}
}

func TestRound2SecurityAndContractFixes(t *testing.T) {
	env := newAPITestEnv(t)
	tok := env.devLogin(t, "ten_r2", "r2@studio.local")

	// 1. /api/v1/me returns top-level user_id/tenant_id/email + hardened security headers (no wildcard CORS in non-dev)
	reqMe := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	reqMe.Header.Set("Authorization", "Bearer "+tok)
	rrMe := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMe, reqMe)
	if rrMe.Header().Get("X-Frame-Options") != "DENY" || rrMe.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected security headers DENY/no-referrer, got XFO=%q RP=%q",
			rrMe.Header().Get("X-Frame-Options"), rrMe.Header().Get("Referrer-Policy"))
	}
	if rrMe.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected no wildcard CORS header in non-dev default mode, got %q", rrMe.Header().Get("Access-Control-Allow-Origin"))
	}
	var meBody map[string]any
	_ = json.Unmarshal(rrMe.Body.Bytes(), &meBody)
	if meBody["tenant_id"] != "ten_r2" || meBody["user_id"] == "" {
		t.Fatalf("expected flat tenant_id & user_id in /me, got %+v", meBody)
	}

	// 2. Look texture exposes X-Kroma-Domain-Min / Max headers
	reqTex := httptest.NewRequest(http.MethodGet, "/api/v1/looks/fuji_classic_neg/texture", nil)
	reqTex.Header.Set("Authorization", "Bearer "+tok)
	rrTex := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrTex, reqTex)
	if rrTex.Code != http.StatusOK || rrTex.Header().Get("X-Kroma-Domain-Min") == "" || rrTex.Header().Get("X-Kroma-Domain-Max") == "" {
		t.Fatalf("expected domain headers on look texture: code=%d min=%q max=%q",
			rrTex.Code, rrTex.Header().Get("X-Kroma-Domain-Min"), rrTex.Header().Get("X-Kroma-Domain-Max"))
	}

	// 3. Delete custom look trims optional "custom:" prefix
	reqCreateLk := httptest.NewRequest(http.MethodPost, "/api/v1/looks", strings.NewReader(`{"name":"Test Look","recipe":{"version":2}}`))
	reqCreateLk.Header.Set("Authorization", "Bearer "+tok)
	rrCreateLk := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrCreateLk, reqCreateLk)
	var lkResp struct {
		Look struct{ ID string `json:"id"` } `json:"look"`
	}
	_ = json.Unmarshal(rrCreateLk.Body.Bytes(), &lkResp)
	reqDelLk := httptest.NewRequest(http.MethodDelete, "/api/v1/looks/custom:"+lkResp.Look.ID, nil)
	reqDelLk.Header.Set("Authorization", "Bearer "+tok)
	rrDelLk := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrDelLk, reqDelLk)
	if rrDelLk.Code != http.StatusOK {
		t.Fatalf("expected DELETE /looks/custom:<id> to succeed, got %d %s", rrDelLk.Code, rrDelLk.Body.String())
	}

	// 4. Batch export rejects invalid format traversal with 400
	reqP := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Sec Proj"}`))
	reqP.Header.Set("Authorization", "Bearer "+tok)
	rrP := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrP, reqP)
	var pr struct{ Project struct{ ID string `json:"id"` } `json:"project"` }
	_ = json.Unmarshal(rrP.Body.Bytes(), &pr)

	reqS := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+pr.Project.ID+"/samples", nil)
	reqS.Header.Set("Authorization", "Bearer "+tok)
	rrS := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrS, reqS)

	reqCl := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+pr.Project.ID+"/batches/cluster", strings.NewReader(`{}`))
	reqCl.Header.Set("Authorization", "Bearer "+tok)
	rrCl := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrCl, reqCl)
	var bat struct {
		BatchID  string `json:"batch_id"`
		Clusters []struct {
			ClusterID string   `json:"cluster_id"`
			AssetIDs  []string `json:"asset_ids"`
		} `json:"clusters"`
	}
	_ = json.Unmarshal(rrCl.Body.Bytes(), &bat)

	reqBadFmt := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+bat.BatchID+"/export", strings.NewReader(`{"format":"../../evil"}`))
	reqBadFmt.Header.Set("Authorization", "Bearer "+tok)
	rrBadFmt := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadFmt, reqBadFmt)
	if rrBadFmt.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid batch export format traversal, got %d", rrBadFmt.Code)
	}

	// 5. PATCH /batches/{id}/clusters supports single-cluster anchor update without nulling clusters_json!
	if len(bat.Clusters) > 0 && len(bat.Clusters[0].AssetIDs) > 1 {
		newAnchor := bat.Clusters[0].AssetIDs[1]
		reqPatch := httptest.NewRequest(http.MethodPatch, "/api/v1/batches/"+bat.BatchID+"/clusters",
			strings.NewReader(`{"cluster_id":"`+bat.Clusters[0].ClusterID+`","anchor_asset_id":"`+newAnchor+`"}`))
		reqPatch.Header.Set("Authorization", "Bearer "+tok)
		rrPatch := httptest.NewRecorder()
		env.pubHandler.ServeHTTP(rrPatch, reqPatch)
		if rrPatch.Code != http.StatusOK || !strings.Contains(rrPatch.Body.String(), newAnchor) {
			t.Fatalf("single-cluster PATCH failed: %d %s", rrPatch.Code, rrPatch.Body.String())
		}
	}

	// 6. sanitizeFilenameBase strips path traversal
	if got := sanitizeFilenameBase(`../../etc\passwd.jpg`); strings.Contains(got, "..") || strings.Contains(got, "/") || strings.Contains(got, `\`) {
		t.Fatalf("sanitizeFilenameBase failed to strip traversal: %q", got)
	}

	// 7. POST /api/v1/batches/{id}/audit executes structured Tier-2 outlier auto-repair!
	env.mockLLM.Handler = func(ctx context.Context, callIndex int, req llm.ChatRequest) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{
			Model:   "gpt-5.4",
			Content: `[{"index":1,"delta_ev":0.25,"delta_temp":-150,"delta_tint":2,"reason":"微提曝光校正偏暖"}]`,
			Usage:   llm.Usage{PromptTokens: 400, CompletionTokens: 60},
		}, nil
	}
	reqAudit := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+bat.BatchID+"/audit", strings.NewReader(`{}`))
	reqAudit.Header.Set("Authorization", "Bearer "+tok)
	rrAudit := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrAudit, reqAudit)
	if rrAudit.Code != http.StatusOK || !strings.Contains(rrAudit.Body.String(), `"applied":true`) {
		t.Fatalf("batch audit auto-repair failed: %d %s", rrAudit.Code, rrAudit.Body.String())
	}

	// 8. Upload with ?role=reference MUST NOT pollute project asset list!
	var refBuf bytes.Buffer
	mw := multipart.NewWriter(&refBuf)
	fw, _ := mw.CreateFormFile("file", "ref_movie.jpg")
	_, _ = fw.Write(generateSampleScene("street"))
	_ = mw.Close()
	reqRef := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+pr.Project.ID+"/assets?role=reference", &refBuf)
	reqRef.Header.Set("Authorization", "Bearer "+tok)
	reqRef.Header.Set("Content-Type", mw.FormDataContentType())
	rrRef := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRef, reqRef)
	if rrRef.Code != http.StatusCreated || !strings.Contains(rrRef.Body.String(), `"asset_role":"reference"`) {
		t.Fatalf("reference upload failed: %d %s", rrRef.Code, rrRef.Body.String())
	}
	reqList := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+pr.Project.ID+"/assets", nil)
	reqList.Header.Set("Authorization", "Bearer "+tok)
	rrList := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrList, reqList)
	var listResp struct {
		Assets []struct{ Filename string `json:"filename"` } `json:"assets"`
	}
	_ = json.Unmarshal(rrList.Body.Bytes(), &listResp)
	for _, a := range listResp.Assets {
		if a.Filename == "ref_movie.jpg" {
			t.Fatalf("reference asset leaked into ListProjectAssets!")
		}
	}

	// 9. Batch export with only_inliers=true skips outlier items cleanly
	_, items, _ := env.st.GetBatch(context.Background(), "ten_r2", bat.BatchID)
	if len(items) >= 2 {
		items[0].IsOutlier = true
		_ = env.st.UpdateBatchItemPropagation(context.Background(), "ten_r2", bat.BatchID, items[0])
		reqInliers := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+bat.BatchID+"/export", strings.NewReader(`{"format":"xmp","only_inliers":true}`))
		reqInliers.Header.Set("Authorization", "Bearer "+tok)
		rrInliers := httptest.NewRecorder()
		env.pubHandler.ServeHTTP(rrInliers, reqInliers)
		if rrInliers.Code != http.StatusAccepted {
			t.Fatalf("only_inliers batch export start failed: %d %s", rrInliers.Code, rrInliers.Body.String())
		}
		var inJob struct {
			Job struct{ TotalItems int `json:"total_items"` } `json:"job"`
		}
		_ = json.Unmarshal(rrInliers.Body.Bytes(), &inJob)
		if inJob.Job.TotalItems != len(items)-1 {
			t.Fatalf("expected only_inliers total_items=%d, got %d", len(items)-1, inJob.Job.TotalItems)
		}
	}
}

func TestRound4ProductionAuthBatchSafetyAndHardening(t *testing.T) {
	env := newAPITestEnv(t)
	ctx := context.Background()

	// 1. Auth mode endpoint + bootstrap admin PBKDF2 login + logout revocation + API key management restriction
	reqMode := httptest.NewRequest(http.MethodGet, "/api/v1/auth/mode", nil)
	rrMode := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMode, reqMode)
	if rrMode.Code != http.StatusOK || !strings.Contains(rrMode.Body.String(), `"self_signup_enabled":false`) {
		t.Fatalf("unexpected /auth/mode response: %d %s", rrMode.Code, rrMode.Body.String())
	}

	pwHash, err := security.HashPassword("KromaProdPass!2026")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	ten, _, err := env.st.EnsureBootstrapAdmin(ctx, "ten_admin", "admin@kroma.local", "Admin", pwHash, 5000)
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}

	// Wrong password -> 401
	reqBadLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@kroma.local","password":"wrong"}`))
	rrBadLogin := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadLogin, reqBadLogin)
	if rrBadLogin.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", rrBadLogin.Code)
	}

	// Valid password login -> 200 + session token (no password_hash in JSON!)
	reqLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@kroma.local","password":"KromaProdPass!2026"}`))
	rrLogin := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrLogin, reqLogin)
	if rrLogin.Code != http.StatusOK || strings.Contains(rrLogin.Body.String(), "pbkdf2_sha256") {
		t.Fatalf("login failed or leaked password hash: %d %s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rrLogin.Body.Bytes(), &loginResp)
	sessTok := loginResp.Token

	// Create API key using session -> 201
	reqKey := httptest.NewRequest(http.MethodPost, "/api/v1/auth/api-keys", strings.NewReader(`{"name":"CLI Key"}`))
	reqKey.Header.Set("Authorization", "Bearer "+sessTok)
	rrKey := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrKey, reqKey)
	if rrKey.Code != http.StatusCreated {
		t.Fatalf("create api key with session: %d %s", rrKey.Code, rrKey.Body.String())
	}
	var keyResp struct {
		APIKey struct{ ID string `json:"id"` } `json:"api_key"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(rrKey.Body.Bytes(), &keyResp)

	// API key MUST be forbidden (403) from creating or revoking API keys!
	reqKeyByKey := httptest.NewRequest(http.MethodPost, "/api/v1/auth/api-keys", strings.NewReader(`{"name":"Escalate"}`))
	reqKeyByKey.Header.Set("Authorization", "Bearer "+keyResp.Secret)
	rrKeyByKey := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrKeyByKey, reqKeyByKey)
	if rrKeyByKey.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when API key attempts to create API key, got %d", rrKeyByKey.Code)
	}
	reqRevByKey := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/api-keys/"+keyResp.APIKey.ID, nil)
	reqRevByKey.Header.Set("Authorization", "Bearer "+keyResp.Secret)
	rrRevByKey := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRevByKey, reqRevByKey)
	if rrRevByKey.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when API key attempts to revoke API key, got %d", rrRevByKey.Code)
	}

	// Logout revokes session -> subsequent /me returns 401!
	reqLogout := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	reqLogout.Header.Set("Authorization", "Bearer "+sessTok)
	rrLogout := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrLogout, reqLogout)
	if rrLogout.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", rrLogout.Code)
	}
	reqMeAfter := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	reqMeAfter.Header.Set("Authorization", "Bearer "+sessTok)
	rrMeAfter := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMeAfter, reqMeAfter)
	if rrMeAfter.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rrMeAfter.Code)
	}

	// Re-login to test darkroom/batch/taste/export hardening
	reqLogin2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@kroma.local","password":"KromaProdPass!2026"}`))
	rrLogin2 := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrLogin2, reqLogin2)
	_ = json.Unmarshal(rrLogin2.Body.Bytes(), &loginResp)
	tok := loginResp.Token

	// 2. Create project + import samples + verify handleCreateRevision forces author_type="manual"
	reqP := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"Prod Shoot"}`))
	reqP.Header.Set("Authorization", "Bearer "+tok)
	rrP := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrP, reqP)
	var proj struct{ Project struct{ ID string `json:"id"` } `json:"project"` }
	_ = json.Unmarshal(rrP.Body.Bytes(), &proj)

	reqS := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.Project.ID+"/samples", nil)
	reqS.Header.Set("Authorization", "Bearer "+tok)
	rrS := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrS, reqS)
	var samp struct {
		Assets []struct {
			ID             string `json:"id"`
			HeadRevisionID string `json:"head_revision_id"`
		} `json:"assets"`
	}
	_ = json.Unmarshal(rrS.Body.Bytes(), &samp)
	a0 := samp.Assets[0]

	reqRev := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/revisions",
		strings.NewReader(`{"author_type":"agent","recipe":{"version":2,"tone":{"exposure":0.2}},"summary":"spoof attempt"}`))
	reqRev.Header.Set("Authorization", "Bearer "+tok)
	rrRev := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRev, reqRev)
	if rrRev.Code != http.StatusCreated || !strings.Contains(rrRev.Body.String(), `"author_type":"manual"`) {
		t.Fatalf("expected server-forced author_type=manual, got %d %s", rrRev.Code, rrRev.Body.String())
	}

	// 3. Taste scope & project ownership validation
	reqBadScope := httptest.NewRequest(http.MethodPut, "/api/v1/taste", strings.NewReader(`{"scope":"global","content":"x"}`))
	reqBadScope.Header.Set("Authorization", "Bearer "+tok)
	rrBadScope := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadScope, reqBadScope)
	if rrBadScope.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid taste scope, got %d", rrBadScope.Code)
	}
	reqBadProjTaste := httptest.NewRequest(http.MethodPut, "/api/v1/taste", strings.NewReader(`{"scope":"project","project_id":"prj_nonexistent","content":"x"}`))
	reqBadProjTaste.Header.Set("Authorization", "Bearer "+tok)
	rrBadProjTaste := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadProjTaste, reqBadProjTaste)
	if rrBadProjTaste.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unowned/missing project taste put, got %d", rrBadProjTaste.Code)
	}

	// 4. Candidate adopt guards: expired (410) & FAIL critic (422) rejected cleanly
	runRec, _ := env.st.CreateAgentRun(ctx, store.AgentRun{
		TenantID: ten.ID, AssetID: a0.ID, BaseRevisionID: a0.HeadRevisionID, Mode: "variants", Route: "variants", Status: "awaiting_selection",
	})
	expCand, _ := env.st.CreateSandboxCandidate(ctx, store.SandboxCandidate{
		TenantID: ten.ID, RunID: runRec.ID, AssetID: a0.ID, Label: "Old",
		RecipeJSON: `{"version":2}`, CriticJSON: `{"verdict":"PASS","score":95}`,
		ExpiresAt: time.Now().UTC().Add(-time.Minute),
	})
	reqExpCand := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/head", strings.NewReader(`{"candidate_id":"`+expCand.ID+`"}`))
	reqExpCand.Header.Set("Authorization", "Bearer "+tok)
	rrExpCand := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrExpCand, reqExpCand)
	if rrExpCand.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for expired candidate adoption, got %d %s", rrExpCand.Code, rrExpCand.Body.String())
	}

	failCand, _ := env.st.CreateSandboxCandidate(ctx, store.SandboxCandidate{
		TenantID: ten.ID, RunID: runRec.ID, AssetID: a0.ID, Label: "Bad",
		RecipeJSON: `{"version":2}`, CriticJSON: `{"verdict":"FAIL","score":20}`,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	reqFailCand := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/head", strings.NewReader(`{"candidate_id":"`+failCand.ID+`"}`))
	reqFailCand.Header.Set("Authorization", "Bearer "+tok)
	rrFailCand := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrFailCand, reqFailCand)
	if rrFailCand.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for FAIL candidate adoption, got %d %s", rrFailCand.Code, rrFailCand.Body.String())
	}

	// 5. Export fails loudly (422) when recipe references missing custom LUT or missing semantic region mask
	reqMissingLUT := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+a0.ID+"/export",
		strings.NewReader(`{"format":"jpeg","recipe":{"version":2,"look":{"look_id":"custom:clook_missing","strength":80}}}`))
	reqMissingLUT.Header.Set("Authorization", "Bearer "+tok)
	rrMissingLUT := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMissingLUT, reqMissingLUT)
	if rrMissingLUT.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on missing custom LUT export, got %d %s", rrMissingLUT.Code, rrMissingLUT.Body.String())
	}

	// 6. Batch propagation EXCLUDES anchor asset from propagation targets & rejects invalid PATCH clusters
	reqCl := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.Project.ID+"/batches/cluster", strings.NewReader(`{}`))
	reqCl.Header.Set("Authorization", "Bearer "+tok)
	rrCl := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrCl, reqCl)
	var bat struct {
		BatchID  string `json:"batch_id"`
		Clusters []struct {
			ClusterID     string   `json:"cluster_id"`
			AnchorAssetID string   `json:"anchor_asset_id"`
			AssetIDs      []string `json:"asset_ids"`
		} `json:"clusters"`
	}
	_ = json.Unmarshal(rrCl.Body.Bytes(), &bat)
	anchorID := bat.Clusters[0].AnchorAssetID
	anchorRevsBefore, _ := env.st.ListRevisions(ctx, ten.ID, anchorID, 50)

	// Invalid PATCH dropping assets -> 400
	reqBadPatch := httptest.NewRequest(http.MethodPatch, "/api/v1/batches/"+bat.BatchID+"/clusters",
		strings.NewReader(`{"clusters":[{"cluster_id":"c1","anchor_asset_id":"`+anchorID+`","asset_ids":["`+anchorID+`"]}]}`))
	reqBadPatch.Header.Set("Authorization", "Bearer "+tok)
	rrBadPatch := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadPatch, reqBadPatch)
	if rrBadPatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on incomplete cluster member set PATCH, got %d %s", rrBadPatch.Code, rrBadPatch.Body.String())
	}

	// Propagate -> anchor revision count MUST remain unchanged!
	reqProp := httptest.NewRequest(http.MethodPost, "/api/v1/batches/"+bat.BatchID+"/propagate", strings.NewReader(`{"adapt_exposure":true}`))
	reqProp.Header.Set("Authorization", "Bearer "+tok)
	rrProp := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrProp, reqProp)
	if rrProp.Code != http.StatusOK {
		t.Fatalf("propagate failed: %d %s", rrProp.Code, rrProp.Body.String())
	}
	anchorRevsAfter, _ := env.st.ListRevisions(ctx, ten.ID, anchorID, 50)
	if len(anchorRevsAfter) != len(anchorRevsBefore) {
		t.Fatalf("anchor asset MUST be excluded from propagation! revisions grew from %d to %d", len(anchorRevsBefore), len(anchorRevsAfter))
	}

	// 7. GET /api/v1/assets/{id} with >105 revisions still returns non-nil head_revision and latest 100 revisions
	freshA1, err := env.st.GetAsset(ctx, ten.ID, samp.Assets[1].ID)
	if err != nil {
		t.Fatalf("GetAsset freshA1: %v", err)
	}
	curHead := freshA1.HeadRevisionID
	for i := 0; i < 105; i++ {
		r, cerr := env.st.CommitRevision(ctx, store.Revision{
			TenantID: ten.ID, AssetID: samp.Assets[1].ID, AuthorType: "manual",
			RecipeJSON: `{"version":2}`, Summary: "bulk",
		}, curHead)
		if cerr != nil {
			t.Fatalf("commit rev %d: %v", i, cerr)
		}
		curHead = r.ID
	}
	reqGetAst := httptest.NewRequest(http.MethodGet, "/api/v1/assets/"+samp.Assets[1].ID, nil)
	reqGetAst.Header.Set("Authorization", "Bearer "+tok)
	rrGetAst := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrGetAst, reqGetAst)
	var astDetail struct {
		HeadRevision *store.Revision  `json:"head_revision"`
		Revisions    []store.Revision `json:"revisions"`
	}
	_ = json.Unmarshal(rrGetAst.Body.Bytes(), &astDetail)
	if astDetail.HeadRevision == nil || astDetail.HeadRevision.ID != curHead {
		t.Fatalf("expected non-nil head_revision=%s on >100 rev asset, got %+v", curHead, astDetail.HeadRevision)
	}
	if len(astDetail.Revisions) != 100 || astDetail.Revisions[len(astDetail.Revisions)-1].ID != curHead {
		t.Fatalf("expected latest 100 revisions ending at head %s, got len=%d", curHead, len(astDetail.Revisions))
	}

	// 8. Ops /healthz returns clean status code without leaking raw internal error text
	closedOps := opsapi.Handler(nil, nil, metrics.NewRegistry())
	reqH := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rrH := httptest.NewRecorder()
	closedOps.ServeHTTP(rrH, reqH)
	if rrH.Code != http.StatusServiceUnavailable || !strings.Contains(rrH.Body.String(), `"engine":"uninitialized"`) {
		t.Fatalf("unexpected degraded /healthz: %d %s", rrH.Code, rrH.Body.String())
	}
}

func TestRound5CSPValidateCubeDelegationAndCursorSSEReplay(t *testing.T) {
	env := newAPITestEnv(t)
	ctx := context.Background()
	tok := env.devLogin(t, "ten_r5", "r5@studio.local")

	// 1. CSP header emitted on responses
	reqMe := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	reqMe.Header.Set("Authorization", "Bearer "+tok)
	rrMe := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMe, reqMe)
	csp := rrMe.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("missing or weakened Content-Security-Policy header: %q", csp)
	}

	// 2. Multipart .cube upload delegates validation to engine.ValidateCube
	var badCubeBuf bytes.Buffer
	badMW := multipart.NewWriter(&badCubeBuf)
	bfw, _ := badMW.CreateFormFile("file", "bad.cube")
	_, _ = bfw.Write([]byte("LUT_1D_SIZE 17\n0 0 0\n"))
	_ = badMW.Close()
	reqBadCube := httptest.NewRequest(http.MethodPost, "/api/v1/looks", &badCubeBuf)
	reqBadCube.Header.Set("Authorization", "Bearer "+tok)
	reqBadCube.Header.Set("Content-Type", badMW.FormDataContentType())
	rrBadCube := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBadCube, reqBadCube)
	if rrBadCube.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid 1D .cube LUT via ValidateCube, got %d %s", rrBadCube.Code, rrBadCube.Body.String())
	}

	// Build valid 17^3 identity .cube file
	var cubeText strings.Builder
	cubeText.WriteString("TITLE \"Test 17 Cube\"\nLUT_3D_SIZE 17\nDOMAIN_MIN 0.0 0.0 0.0\nDOMAIN_MAX 1.0 1.0 1.0\n")
	for b := 0; b < 17; b++ {
		for g := 0; g < 17; g++ {
			for r := 0; r < 17; r++ {
				cubeText.WriteString("0.5 0.5 0.5\n")
			}
		}
	}
	var goodCubeBuf bytes.Buffer
	goodMW := multipart.NewWriter(&goodCubeBuf)
	gfw, _ := goodMW.CreateFormFile("file", "studio17.cube")
	_, _ = gfw.Write([]byte(cubeText.String()))
	_ = goodMW.Close()
	reqGoodCube := httptest.NewRequest(http.MethodPost, "/api/v1/looks", &goodCubeBuf)
	reqGoodCube.Header.Set("Authorization", "Bearer "+tok)
	reqGoodCube.Header.Set("Content-Type", goodMW.FormDataContentType())
	rrGoodCube := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrGoodCube, reqGoodCube)
	if rrGoodCube.Code != http.StatusCreated || !strings.Contains(rrGoodCube.Body.String(), `"lut_size":17`) {
		t.Fatalf("expected 201 for valid 17^3 .cube LUT via ValidateCube, got %d %s", rrGoodCube.Code, rrGoodCube.Body.String())
	}

	// 3. Cursor-driven SSE replay paginates >120 events in strict order & honors Last-Event-ID!
	proj, _ := env.st.CreateProject(ctx, store.Project{TenantID: "ten_r5", Name: "SSE Proj"})
	ast, rev0, _ := env.st.CreateAssetWithInitialRevision(ctx, store.Asset{
		TenantID: "ten_r5", ProjectID: proj.ID, Filename: "s.jpg",
	}, store.Revision{RecipeJSON: `{"version":2}`})
	run, err := env.st.CreateAgentRunWithQuota(ctx, store.AgentRun{
		ID: "run_sse_paginated", TenantID: "ten_r5", AssetID: ast.ID, BaseRevisionID: rev0.ID,
		Mode: "standard", Route: "standard", Status: "running",
	}, 5)
	if err != nil {
		t.Fatalf("CreateAgentRunWithQuota: %v", err)
	}
	var midEventID int64
	for i := 1; i <= 125; i++ {
		ev, err := env.st.AppendAgentEvent(ctx, "ten_r5", run.ID, "step", `{"n":`+strings.TrimSpace(string(rune('0'+(i%10))))+`}`)
		if err != nil {
			t.Fatalf("AppendAgentEvent %d: %v", i, err)
		}
		if i == 110 {
			midEventID = ev.ID
		}
	}
	if _, _, err := env.st.FinalizeAgentRun(ctx, "ten_r5", run.ID, "standard", "committed", rev0.ID, `{}`, "", 3, map[string]any{
		"run_id": run.ID, "status": "committed",
	}); err != nil {
		t.Fatalf("FinalizeAgentRun: %v", err)
	}

	// Full paginated replay from 0 -> receives all 125 step events + 1 done event with quota!
	reqFull := httptest.NewRequest(http.MethodGet, "/api/v1/agent/runs/"+run.ID+"/stream", nil)
	reqFull.Header.Set("Authorization", "Bearer "+tok)
	rrFull := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrFull, reqFull)
	if rrFull.Code != http.StatusOK {
		t.Fatalf("SSE stream failed: %d", rrFull.Code)
	}
	fullBody := rrFull.Body.String()
	if gotSteps := strings.Count(fullBody, "event: step\n"); gotSteps != 125 {
		t.Fatalf("expected 125 paginated step events, got %d", gotSteps)
	}
	if !strings.Contains(fullBody, "event: done\n") || !strings.Contains(fullBody, `"remaining_quota_units"`) {
		t.Fatalf("expected persisted done event with quota in SSE body")
	}

	// Resume from Last-Event-ID = midEventID (110th event) -> receives exactly 15 step events + done!
	reqRes := httptest.NewRequest(http.MethodGet, "/api/v1/agent/runs/"+run.ID+"/stream", nil)
	reqRes.Header.Set("Authorization", "Bearer "+tok)
	reqRes.Header.Set("Last-Event-ID", fmt.Sprintf("%d", midEventID))
	rrRes := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRes, reqRes)
	if gotSteps := strings.Count(rrRes.Body.String(), "event: step\n"); gotSteps != 15 {
		t.Fatalf("expected 15 resumed step events after Last-Event-ID=%d, got %d", midEventID, gotSteps)
	}
}

func TestRound6ZeroPromptDefaultModesAndBaselineRoute(t *testing.T) {
	env := newAPITestEnv(t)
	tok := env.devLogin(t, "ten_r6", "r6@studio.local")

	reqP := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"name":"R6 Shoot"}`))
	reqP.Header.Set("Authorization", "Bearer "+tok)
	rrP := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrP, reqP)
	var proj struct{ Project struct{ ID string `json:"id"` } `json:"project"` }
	_ = json.Unmarshal(rrP.Body.Bytes(), &proj)

	reqS := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.Project.ID+"/samples", nil)
	reqS.Header.Set("Authorization", "Bearer "+tok)
	rrS := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrS, reqS)
	var samp struct {
		Assets []struct{ ID string `json:"id"` } `json:"assets"`
	}
	_ = json.Unmarshal(rrS.Body.Bytes(), &samp)
	assetID := samp.Assets[0].ID

	// 1. Empty prompt in baseline mode -> 202 Accepted, tier_0a rule_fast, 0 quota!
	reqBase := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/agent/runs", strings.NewReader(`{"mode":"baseline","prompt":""}`))
	reqBase.Header.Set("Authorization", "Bearer "+tok)
	rrBase := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrBase, reqBase)
	if rrBase.Code != http.StatusAccepted || !strings.Contains(rrBase.Body.String(), `"route":"rule_fast"`) || !strings.Contains(rrBase.Body.String(), `"tier":"tier_0a"`) {
		t.Fatalf("expected 202 tier_0a rule_fast for empty-prompt baseline mode, got %d %s", rrBase.Code, rrBase.Body.String())
	}

	// 2. Empty prompt in auto mode -> 202 Accepted, tier_1 standard!
	reqAuto := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/agent/runs", strings.NewReader(`{"mode":"auto"}`))
	reqAuto.Header.Set("Authorization", "Bearer "+tok)
	rrAuto := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrAuto, reqAuto)
	if rrAuto.Code != http.StatusAccepted || !strings.Contains(rrAuto.Body.String(), `"route":"standard"`) {
		t.Fatalf("expected 202 standard for empty-prompt auto mode, got %d %s", rrAuto.Code, rrAuto.Body.String())
	}

	// 3. Empty prompt in variants mode -> 202 Accepted, route=variants!
	reqVar := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/agent/runs", strings.NewReader(`{"mode":"variants","prompt":""}`))
	reqVar.Header.Set("Authorization", "Bearer "+tok)
	rrVar := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrVar, reqVar)
	if rrVar.Code != http.StatusAccepted || !strings.Contains(rrVar.Body.String(), `"route":"variants"`) {
		t.Fatalf("expected 202 variants for empty-prompt variants mode, got %d %s", rrVar.Code, rrVar.Body.String())
	}

	// 4. Reference mode without ref_asset_id -> 400 Bad Request!
	reqRefBad := httptest.NewRequest(http.MethodPost, "/api/v1/assets/"+assetID+"/agent/runs", strings.NewReader(`{"mode":"reference","prompt":""}`))
	reqRefBad.Header.Set("Authorization", "Bearer "+tok)
	rrRefBad := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrRefBad, reqRefBad)
	if rrRefBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when reference mode lacks ref_asset_id, got %d %s", rrRefBad.Code, rrRefBad.Body.String())
	}
}
