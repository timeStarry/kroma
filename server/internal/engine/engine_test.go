package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kroma/server/internal/recipe"
)

// TestHelperWorkerProcess runs as a mock Rust kroma-engine --worker subprocess
// when invoked with KROMA_HELPER_WORKER=1.
func TestHelperWorkerProcess(t *testing.T) {
	if os.Getenv("KROMA_HELPER_WORKER") != "1" {
		return
	}
	pid := os.Getpid()
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)

	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "ping":
			_ = enc.Encode(map[string]any{
				"id": req.ID, "ok": true,
				"result": map[string]any{"version": fmt.Sprintf("pid-%d", pid), "looks_count": 10},
			})
		case "analyze":
			var p AnalyzeParams
			_ = json.Unmarshal(req.Params, &p)
			switch p.ImagePath {
			case "slow":
				time.Sleep(5 * time.Second)
				_ = enc.Encode(map[string]any{"id": req.ID, "ok": true, "result": map[string]any{}})
			case "check_env":
				leaked := os.Getenv("OPENAI_API_KEY") + os.Getenv("MEDIA_HMAC_SECRET") + os.Getenv("ADMIN_PASSWORD")
				_ = enc.Encode(map[string]any{
					"id": req.ID, "ok": true,
					"result": map[string]any{"analysis": map[string]any{"auto_level": map[string]any{"reason": leaked}}},
				})
			case "empty_result":
				_ = enc.Encode(map[string]any{"id": req.ID, "ok": true})
			case "desync":
				// Deliberately return wrong req_id
				_ = enc.Encode(map[string]any{"id": req.ID + 99, "ok": true, "result": map[string]any{}})
			case "stderr_flood":
				// Flood >1MB to stderr before responding: must NOT deadlock!
				chunk := strings.Repeat("WARN rust stderr diagnostics line 0123456789\n", 500)
				for i := 0; i < 60; i++ {
					_, _ = os.Stderr.WriteString(chunk)
				}
				_ = enc.Encode(map[string]any{
					"id": req.ID, "ok": true,
					"result": map[string]any{"analysis": map[string]any{"mean_luma": 0.5}},
				})
			case "oversize_resp":
				big := strings.Repeat("A", MaxNDJSONBytes+1024)
				_ = enc.Encode(map[string]any{
					"id": req.ID, "ok": true,
					"result": map[string]any{"analysis": map[string]any{"color_cast": big}},
				})
			default:
				_ = enc.Encode(map[string]any{
					"id": req.ID, "ok": true,
					"result": map[string]any{"analysis": map[string]any{"mean_luma": 0.45}},
				})
			}
		default:
			_ = enc.Encode(map[string]any{
				"id": req.ID, "ok": false,
				"error": map[string]any{"code": "E_INVALID", "message": "unsupported test method"},
			})
		}
	}
	os.Exit(0)
}

func newTestHelperPool(t *testing.T) *Pool {
	t.Helper()
	t.Setenv("KROMA_HELPER_WORKER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pool, err := NewPool(PoolConfig{
		BinPath:            exe,
		Args:               []string{"-test.run=^TestHelperWorkerProcess$"},
		ScratchRoot:        t.TempDir(),
		InteractiveWorkers: 1,
		HeavyWorkers:       1,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func TestWorkerPoolDirtyKillOnTimeoutAndDesync(t *testing.T) {
	pool := newTestHelperPool(t)
	ctx := context.Background()

	// First ping spawns worker PID #1
	p1, err := pool.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping 1: %v", err)
	}
	// Second ping reuses the same clean worker PID #1
	p2, err := pool.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping 2: %v", err)
	}
	if p1.Version != p2.Version {
		t.Fatalf("expected clean worker reuse (%s == %s)", p1.Version, p2.Version)
	}

	// Timeout MUST kill dirty worker PID #1
	tctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if _, err := pool.Analyze(tctx, AnalyzeParams{ImagePath: "slow"}); err == nil {
		t.Fatalf("expected timeout error on slow analyze")
	}

	// Next ping MUST spawn a brand new worker PID #2
	p3, err := pool.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping 3 after timeout: %v", err)
	}
	if p3.Version == p1.Version {
		t.Fatalf("dirty worker was NOT killed after timeout! still got %s", p3.Version)
	}

	// Protocol req_id desync MUST kill dirty worker PID #2
	if _, err := pool.Analyze(ctx, AnalyzeParams{ImagePath: "desync"}); err == nil || !strings.Contains(err.Error(), "desync") {
		t.Fatalf("expected desync error, got %v", err)
	}

	// Next ping MUST spawn fresh worker PID #3
	p4, err := pool.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping 4 after desync: %v", err)
	}
	if p4.Version == p3.Version {
		t.Fatalf("dirty worker was NOT killed after req_id desync! still got %s", p4.Version)
	}

	// Massive stderr flood (>1MB) MUST NOT deadlock
	floodCtx, floodCancel := context.WithTimeout(ctx, 5*time.Second)
	defer floodCancel()
	res, err := pool.Analyze(floodCtx, AnalyzeParams{ImagePath: "stderr_flood"})
	if err != nil {
		t.Fatalf("stderr_flood failed or deadlocked: %v", err)
	}
	if res.Analysis.MeanLuma != 0.5 {
		t.Fatalf("unexpected analysis result: %+v", res.Analysis)
	}

	// Oversized response > 2MB rejected & kills worker
	if _, err := pool.Analyze(ctx, AnalyzeParams{ImagePath: "oversize_resp"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversize ndjson error, got %v", err)
	}
}

func TestWorkerPoolCloseMidFlightKillsOrphansCleanly(t *testing.T) {
	pool := newTestHelperPool(t)
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	// Caller 1 occupies the single interactive slot
	go func() {
		_, err := pool.Analyze(context.Background(), AnalyzeParams{ImagePath: "slow"})
		done1 <- err
	}()
	time.Sleep(80 * time.Millisecond)
	// Caller 2 queues waiting on lp.slots
	go func() {
		_, err := pool.Analyze(context.Background(), AnalyzeParams{ImagePath: "slow"})
		done2 <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_ = pool.Close()

	for idx, ch := range []chan error{done1, done2} {
		select {
		case err := <-ch:
			if err == nil {
				t.Fatalf("caller %d: expected error when pool closes mid-flight/queued", idx+1)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("caller %d did not unblock after Pool.Close()", idx+1)
		}
	}
}

func TestWorkerPoolEnvIsolationAndEmptyResultValidation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-must-not-leak-to-worker")
	t.Setenv("MEDIA_HMAC_SECRET", "hmac-must-not-leak-to-worker")
	t.Setenv("ADMIN_PASSWORD", "admin-pw-must-not-leak")
	pool := newTestHelperPool(t)
	ctx := context.Background()

	res, err := pool.Analyze(ctx, AnalyzeParams{ImagePath: "check_env"})
	if err != nil {
		t.Fatalf("check_env analyze: %v", err)
	}
	if res.Analysis.AutoLevel.Reason != "" {
		t.Fatalf("server secret leaked into worker subprocess env: %q", res.Analysis.AutoLevel.Reason)
	}

	// Empty result on ok:true must fail protocol validation and kill dirty worker
	if _, err := pool.Analyze(ctx, AnalyzeParams{ImagePath: "empty_result"}); err == nil || !strings.Contains(err.Error(), "empty rpc result") {
		t.Fatalf("expected empty rpc result error, got %v", err)
	}
}

func TestWithScratchDirCleanup(t *testing.T) {
	root := t.TempDir()
	var created string
	err := WithScratchDir(root, func(dir string) error {
		created = dir
		return os.WriteFile(filepath.Join(dir, "tmp.txt"), []byte("ok"), 0o600)
	})
	if err != nil {
		t.Fatalf("WithScratchDir: %v", err)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("expected scratch dir %s to be deleted after return", created)
	}
}

func TestRealEngineBinaryIfAvailable(t *testing.T) {
	bin := os.Getenv("ENGINE_BIN")
	if bin == "" {
		candidates := []string{
			filepath.Join("..", "..", "..", "engine", "target", "release", "kroma-engine.exe"),
			filepath.Join("..", "..", "..", "engine", "target", "release", "kroma-engine"),
			filepath.Join("..", "..", "..", "engine", "target", "debug", "kroma-engine.exe"),
			filepath.Join("..", "..", "..", "engine", "target", "debug", "kroma-engine"),
		}
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				bin = c
				break
			}
		}
	}
	if bin == "" {
		t.Skip("ENGINE_BIN not compiled/present; skipping live Rust engine integration smoke test")
	}

	pool, err := NewPool(PoolConfig{
		BinPath:            bin,
		ScratchRoot:        t.TempDir(),
		InteractiveWorkers: 1,
		HeavyWorkers:       1,
	})
	if err != nil {
		t.Fatalf("NewPool real engine: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := pool.HealthCheck(ctx); err != nil {
		t.Fatalf("real engine HealthCheck: %v", err)
	}
	looks, err := pool.ListLooks(ctx)
	if err != nil {
		t.Fatalf("real engine ListLooks: %v", err)
	}
	if len(looks.Looks) != 10 {
		t.Fatalf("expected 10 built-in looks from real engine, got %d", len(looks.Looks))
	}

	// Prepare synthetic JPEG -> ExtractRegions -> RenderSandbox end-to-end against real Rust worker!
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jpg")
	work := filepath.Join(dir, "work.jpg")
	thumb := filepath.Join(dir, "thumb.jpg")
	proxy := filepath.Join(dir, "proxy.jpg")
	masksDir := filepath.Join(dir, "masks")
	out := filepath.Join(dir, "sandbox.jpg")
	if err := writeSyntheticJPEG(src, 320, 240, 0); err != nil {
		t.Fatalf("writeSyntheticJPEG: %v", err)
	}
	prep, err := pool.PrepareAsset(ctx, PrepareAssetParams{
		SrcPath: src, WorkOutPath: work, ThumbOutPath: thumb, AIProxyOutPath: proxy,
	})
	if err != nil {
		t.Fatalf("real engine PrepareAsset: %v", err)
	}
	if prep.Width != 320 || prep.Height != 240 {
		t.Fatalf("unexpected PrepareAsset dims: %dx%d", prep.Width, prep.Height)
	}
	regs, err := pool.ExtractRegions(ctx, ExtractRegionsParams{WorkPath: work, MasksDir: masksDir})
	if err != nil {
		t.Fatalf("real engine ExtractRegions: %v", err)
	}
	if len(regs.Regions) == 0 {
		t.Fatalf("expected semantic regions from real engine")
	}
	sb, err := pool.RenderSandbox(ctx, RenderSandboxParams{
		WorkPath: work, MasksDir: masksDir, Recipe: recipe.Default(), OutPath: out, CompareMode: "before_after", MaxEdge: 512,
	})
	if err != nil {
		t.Fatalf("real engine RenderSandbox: %v", err)
	}
	if sb.Critic.Verdict == "" || sb.Width == 0 {
		t.Fatalf("unexpected RenderSandbox result: %+v", sb)
	}
}
