package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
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

	// 1. /api/v1/me returns top-level user_id/tenant_id/email AND CORS headers on non-OPTIONS
	reqMe := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	reqMe.Header.Set("Authorization", "Bearer "+tok)
	rrMe := httptest.NewRecorder()
	env.pubHandler.ServeHTTP(rrMe, reqMe)
	if rrMe.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected CORS header on GET response")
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
