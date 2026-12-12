package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kroma/server/internal/metrics"
)

const (
	// MaxNDJSONBytes enforces the 2 MiB hard wire payload limit (zero Base64 over stdio).
	MaxNDJSONBytes = 2 << 20
	maxStderrBytes = 8192
)

// PoolConfig configures the dual-lane Go <-> Rust worker pool.
type PoolConfig struct {
	BinPath            string
	Args               []string // defaults to ["--worker"]
	ScratchRoot        string
	InteractiveWorkers int
	HeavyWorkers       int
	Metrics            *metrics.Registry
	Logger             *slog.Logger
}

// Pool separates interactive low-latency RPCs from heavy decode/export RPCs
// so full-res exports never starve interactive Agent or preview calls.
type Pool struct {
	cfg             PoolConfig
	interactivePool *lanePool
	heavyPool       *lanePool
	closed          atomic.Bool
}

func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.BinPath == "" {
		return nil, errors.New("engine BinPath is required")
	}
	if len(cfg.Args) == 0 {
		cfg.Args = []string{"--worker"}
	}
	if cfg.InteractiveWorkers < 1 {
		cfg.InteractiveWorkers = 2
	}
	if cfg.HeavyWorkers < 1 {
		cfg.HeavyWorkers = 1
	}
	if cfg.ScratchRoot == "" {
		cfg.ScratchRoot = filepath.Join(os.TempDir(), "kroma-scratch")
	}
	if err := os.MkdirAll(cfg.ScratchRoot, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir scratch root: %w", err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	p := &Pool{
		cfg:             cfg,
		interactivePool: newLanePool("fast", cfg.BinPath, cfg.Args, cfg.InteractiveWorkers, cfg.Metrics, cfg.Logger),
		heavyPool:       newLanePool("heavy", cfg.BinPath, cfg.Args, cfg.HeavyWorkers, cfg.Metrics, cfg.Logger),
	}
	return p, nil
}

// WithScratchDir creates a per-request 0700 isolated temp directory and removes it on return.
func WithScratchDir(baseDir string, fn func(dir string) error) error {
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(baseDir, "kr-req-*")
	if err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	defer os.RemoveAll(dir)
	return fn(dir)
}

func (p *Pool) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.interactivePool.close()
	p.heavyPool.close()
	return nil
}

func (p *Pool) HealthCheck(ctx context.Context) error {
	if p.closed.Load() || p.interactivePool.isClosed() || p.heavyPool.isClosed() {
		return errors.New("engine pool closed")
	}
	// Ping only the interactive lane so long-running heavy exports never block /healthz probes.
	var res PingResult
	if err := p.interactivePool.call(ctx, "ping", struct{}{}, &res); err != nil {
		return fmt.Errorf("interactive lane ping: %w", err)
	}
	return nil
}

// --- All 16 RPC Methods mapped to their contract lanes ---

func (p *Pool) Ping(ctx context.Context) (*PingResult, error) {
	var out PingResult
	err := p.interactivePool.call(ctx, "ping", struct{}{}, &out)
	return &out, err
}

func (p *Pool) PrepareAsset(ctx context.Context, params PrepareAssetParams) (*PrepareAssetResult, error) {
	var out PrepareAssetResult
	err := p.heavyPool.call(ctx, "prepare_asset", params, &out)
	return &out, err
}

func (p *Pool) ExtractRegions(ctx context.Context, params ExtractRegionsParams) (*ExtractRegionsResult, error) {
	var out ExtractRegionsResult
	err := p.heavyPool.call(ctx, "extract_regions", params, &out)
	return &out, err
}

func (p *Pool) Analyze(ctx context.Context, params AnalyzeParams) (*AnalyzeResult, error) {
	var out AnalyzeResult
	err := p.interactivePool.call(ctx, "analyze", params, &out)
	return &out, err
}

func (p *Pool) SolveBaseline(ctx context.Context, params SolveBaselineParams) (*SolveBaselineResult, error) {
	var out SolveBaselineResult
	err := p.interactivePool.call(ctx, "solve_baseline", params, &out)
	return &out, err
}

func (p *Pool) ListLooks(ctx context.Context) (*ListLooksResult, error) {
	var out ListLooksResult
	err := p.interactivePool.call(ctx, "list_looks", struct{}{}, &out)
	return &out, err
}

func (p *Pool) ExportLookTexture(ctx context.Context, params ExportLookTextureParams) (*ExportLookTextureResult, error) {
	var out ExportLookTextureResult
	err := p.interactivePool.call(ctx, "export_look_texture", params, &out)
	return &out, err
}

func (p *Pool) ExtractStyleRef(ctx context.Context, params ExtractStyleRefParams) (*ExtractStyleRefResult, error) {
	var out ExtractStyleRefResult
	err := p.interactivePool.call(ctx, "extract_style_ref", params, &out)
	return &out, err
}

func (p *Pool) FitReferenceTransfer(ctx context.Context, params FitReferenceTransferParams) (*FitReferenceTransferResult, error) {
	var out FitReferenceTransferResult
	err := p.interactivePool.call(ctx, "fit_reference_transfer", params, &out)
	return &out, err
}

func (p *Pool) RenderSandbox(ctx context.Context, params RenderSandboxParams) (*RenderSandboxResult, error) {
	var out RenderSandboxResult
	err := p.interactivePool.call(ctx, "render_sandbox", params, &out)
	return &out, err
}

func (p *Pool) RenderExport(ctx context.Context, params RenderExportParams) (*RenderExportResult, error) {
	var out RenderExportResult
	err := p.heavyPool.call(ctx, "render_export", params, &out)
	return &out, err
}

func (p *Pool) ExportXMP(ctx context.Context, params ExportXMPParams) (*ExportXMPResult, error) {
	var out ExportXMPResult
	err := p.interactivePool.call(ctx, "export_xmp", params, &out)
	return &out, err
}

func (p *Pool) ExportCube(ctx context.Context, params ExportCubeParams) (*ExportCubeResult, error) {
	var out ExportCubeResult
	err := p.interactivePool.call(ctx, "export_cube", params, &out)
	return &out, err
}

func (p *Pool) ValidateCube(ctx context.Context, params ValidateCubeParams) (*ValidateCubeResult, error) {
	var out ValidateCubeResult
	err := p.interactivePool.call(ctx, "validate_cube", params, &out)
	return &out, err
}

func (p *Pool) ClusterBatch(ctx context.Context, params ClusterBatchParams) (*ClusterBatchResult, error) {
	var out ClusterBatchResult
	err := p.interactivePool.call(ctx, "cluster_batch", params, &out)
	return &out, err
}

func (p *Pool) PropagateAnchor(ctx context.Context, params PropagateAnchorParams) (*PropagateAnchorResult, error) {
	var out PropagateAnchorResult
	err := p.heavyPool.call(ctx, "propagate_anchor", params, &out)
	return &out, err
}

func (p *Pool) RenderContactSheet(ctx context.Context, params RenderContactSheetParams) (*RenderContactSheetResult, error) {
	var out RenderContactSheetResult
	err := p.interactivePool.call(ctx, "render_contact_sheet", params, &out)
	return &out, err
}

// --- Lane Pool & Subprocess Worker Implementation ---

type workerSlot struct {
	proc *workerProc
}

type lanePool struct {
	lane    string
	binPath string
	args    []string
	slots   chan *workerSlot
	metrics *metrics.Registry
	logger  *slog.Logger

	mu       sync.Mutex
	closed   bool
	closeCh  chan struct{}
	inFlight sync.WaitGroup
}

func newLanePool(lane, binPath string, args []string, size int, m *metrics.Registry, logger *slog.Logger) *lanePool {
	lp := &lanePool{
		lane:    lane,
		binPath: binPath,
		args:    append([]string(nil), args...),
		slots:   make(chan *workerSlot, size),
		metrics: m,
		logger:  logger,
		closeCh: make(chan struct{}),
	}
	for i := 0; i < size; i++ {
		lp.slots <- &workerSlot{}
	}
	return lp
}

func (lp *lanePool) isClosed() bool {
	lp.mu.Lock()
	c := lp.closed
	lp.mu.Unlock()
	return c
}

func (lp *lanePool) close() {
	lp.mu.Lock()
	if lp.closed {
		lp.mu.Unlock()
		return
	}
	lp.closed = true
	close(lp.closeCh)
	lp.mu.Unlock()

	// Wait for all in-flight callers (which observe closeCh and terminate+reap their own slot.proc)
	// before draining idle slots, eliminating any concurrent access to slot.proc.
	lp.inFlight.Wait()

	for {
		select {
		case slot := <-lp.slots:
			if slot.proc != nil {
				slot.proc.killAndReap()
				slot.proc = nil
			}
		default:
			return
		}
	}
}

func (lp *lanePool) call(ctx context.Context, method string, params any, resultDst any) error {
	lp.mu.Lock()
	if lp.closed {
		lp.mu.Unlock()
		return errors.New("engine lane pool closed")
	}
	lp.inFlight.Add(1)
	lp.mu.Unlock()
	defer lp.inFlight.Done()

	start := time.Now()
	defer func() {
		if lp.metrics != nil {
			lp.metrics.ObserveEngineCall(lp.lane, method, time.Since(start).Seconds())
		}
	}()

	var slot *workerSlot
	select {
	case slot = <-lp.slots:
	case <-lp.closeCh:
		return errors.New("engine lane pool closed")
	case <-ctx.Done():
		return ctx.Err()
	}

	dirty := false
	defer func() {
		closedNow := lp.isClosed()
		if dirty || closedNow {
			if slot.proc != nil {
				slot.proc.killAndReap()
				slot.proc = nil
			}
		}
		if !closedNow {
			lp.slots <- slot
		}
	}()

	if lp.isClosed() {
		return errors.New("engine lane pool closed")
	}

	if slot.proc == nil {
		proc, err := spawnWorker(lp.binPath, lp.args, lp.lane, lp.logger)
		if err != nil {
			return fmt.Errorf("spawn %s worker: %w", lp.lane, err)
		}
		if lp.isClosed() {
			proc.killAndReap()
			return errors.New("engine lane pool closed")
		}
		slot.proc = proc
	}

	err, mustKill := slot.proc.call(ctx, lp.closeCh, method, params, resultDst)
	if mustKill {
		dirty = true
	}
	return err
}

type rpcRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

type rpcResponse struct {
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
}

type workerProc struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	stderrMu   sync.Mutex
	stderrBuf  bytes.Buffer
	stderrWg   sync.WaitGroup
	reqID      int64
	lane       string
	logger     *slog.Logger
	terminated atomic.Bool
	reapOnce   sync.Once
}

// minimalWorkerEnv builds a strict whitelisted environment for Rust worker subprocesses
// so server secrets (OPENAI_API_KEY, MEDIA_HMAC_SECRET, SESSION_SECRET, ADMIN_PASSWORD, etc.)
// are never inherited by image-processing workers.
func minimalWorkerEnv() []string {
	allowed := map[string]struct{}{
		"PATH":                {},
		"PATHEXT":             {},
		"SYSTEMROOT":          {},
		"WINDIR":              {},
		"COMSPEC":             {},
		"TEMP":                {},
		"TMP":                 {},
		"TMPDIR":              {},
		"HOME":                {},
		"USERPROFILE":         {},
		"APPDATA":             {},
		"LOCALAPPDATA":        {},
		"RUST_LOG":            {},
		"RUST_BACKTRACE":      {},
		"RAYON_NUM_THREADS":   {},
		"KROMA_HELPER_WORKER": {},
	}
	out := make([]string, 0, len(allowed))
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		keyUpper := strings.ToUpper(kv[:idx])
		if _, ok := allowed[keyUpper]; ok {
			out = append(out, kv)
		}
	}
	return out
}

func spawnWorker(binPath string, args []string, lane string, logger *slog.Logger) (*workerProc, error) {
	cmd := exec.Command(binPath, args...)
	cmd.Env = minimalWorkerEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	wp := &workerProc{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdoutPipe, 64*1024),
		lane:   lane,
		logger: logger,
	}

	// Independent goroutine continuously drains stderr to prevent OS pipe deadlock.
	wp.stderrWg.Add(1)
	go func() {
		defer wp.stderrWg.Done()
		sc := bufio.NewScanner(stderrPipe)
		sc.Buffer(make([]byte, 4096), 64*1024)
		for sc.Scan() {
			line := sc.Text()
			wp.stderrMu.Lock()
			if wp.stderrBuf.Len() > maxStderrBytes {
				wp.stderrBuf.Reset()
			}
			wp.stderrBuf.WriteString(line)
			wp.stderrBuf.WriteByte('\n')
			wp.stderrMu.Unlock()
		}
		// Drain any remaining bytes if scanner exited due to a huge line.
		_, _ = io.Copy(io.Discard, stderrPipe)
	}()

	return wp, nil
}

func (w *workerProc) lastStderr() string {
	w.stderrMu.Lock()
	defer w.stderrMu.Unlock()
	return w.stderrBuf.String()
}

// terminate kills the subprocess and closes stdin without waiting on cmd.Wait(),
// allowing any concurrent stdout reader goroutine to hit EOF cleanly before pipes close.
func (w *workerProc) terminate() {
	if w.terminated.Swap(true) {
		return
	}
	_ = w.stdin.Close()
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
}

// reap waits for the subprocess and stderr drain goroutine to exit.
// MUST ONLY be called after all stdout readers have finished to prevent pipe-close races.
func (w *workerProc) reap() {
	w.reapOnce.Do(func() {
		_ = w.cmd.Wait()
		w.stderrWg.Wait()
	})
}

func (w *workerProc) killAndReap() {
	w.terminate()
	w.reap()
}

func (w *workerProc) call(ctx context.Context, closeCh <-chan struct{}, method string, params any, resultDst any) (err error, mustKill bool) {
	w.reqID++
	expectedID := w.reqID

	payload, err := json.Marshal(rpcRequest{
		ID:     expectedID,
		Method: method,
		Params: params,
	})
	if err != nil {
		return fmt.Errorf("marshal rpc request: %w", err), false
	}
	if len(payload)+1 > MaxNDJSONBytes {
		return fmt.Errorf("rpc request exceeds %d bytes hard limit (zero Base64 over stdio)", MaxNDJSONBytes), false
	}
	payload = append(payload, '\n')

	type ioResult struct {
		line []byte
		err  error
	}
	resCh := make(chan ioResult, 1)
	go func() {
		if _, werr := w.stdin.Write(payload); werr != nil {
			resCh <- ioResult{err: fmt.Errorf("write stdin: %w", werr)}
			return
		}
		line, rerr := readLimitedLine(w.stdout, MaxNDJSONBytes)
		resCh <- ioResult{line: line, err: rerr}
	}()

	var res ioResult
	select {
	case <-ctx.Done():
		// Strict order: terminate() -> drain stdout reader goroutine -> reap()
		// Prevents cmd.Wait() from racing with active stdout reads!
		w.terminate()
		<-resCh
		w.reap()
		return ctx.Err(), true
	case <-closeCh:
		w.terminate()
		<-resCh
		w.reap()
		return errors.New("engine lane pool closed"), true
	case res = <-resCh:
	}

	if res.err != nil {
		return fmt.Errorf("worker ipc (%s): %w (stderr: %s)", method, res.err, trimErr(w.lastStderr())), true
	}

	var env rpcResponse
	if err := json.Unmarshal(res.line, &env); err != nil {
		return fmt.Errorf("unmarshal worker response (%s): %w", method, err), true
	}
	if env.ID != expectedID {
		return fmt.Errorf("worker protocol desync: expected req_id=%d, got %d", expectedID, env.ID), true
	}
	if !env.OK {
		rpcErr := env.Error
		if rpcErr == nil {
			rpcErr = &RPCError{Code: "E_INTERNAL", Message: "unknown engine error"}
		}
		kill := rpcErr.Code == "E_INTERNAL"
		return rpcErr, kill
	}
	if resultDst != nil {
		trimmed := bytes.TrimSpace(env.Result)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("empty rpc result (%s)", method), true
		}
		if err := json.Unmarshal(trimmed, resultDst); err != nil {
			return fmt.Errorf("unmarshal rpc result (%s): %w", method, err), true
		}
	}
	return nil, false
}

// readLimitedLine reads a single \n-delimited line up to maxBytes without allocating unbounded memory.
func readLimitedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if buf.Len()+len(frag) > maxBytes {
			return nil, fmt.Errorf("ndjson line exceeds %d bytes hard limit", maxBytes)
		}
		buf.Write(frag)
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func trimErr(s string) string {
	if len(s) > 256 {
		return s[len(s)-256:]
	}
	return s
}
