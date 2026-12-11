package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CodexCLIConfig configures the local official Codex CLI multimodal adapter.
type CodexCLIConfig struct {
	BinPath         string // defaults to "codex" (or "codex.cmd" on Windows)
	ReasoningEffort string // low | medium | high (defaults to "low")
	WorkDir         string // optional working dir for codex exec
	Timeout         time.Duration
}

// CodexCLIClient implements llm.Client using `codex exec --sandbox read-only --skip-git-repo-check`.
// It writes any multimodal data-URI images into an isolated per-call 0700 temp directory,
// passes them via `-i <path>`, formats tool definitions into a strict JSON protocol,
// captures real token usage from `--json` JSONL events, and cleans up all temp files on return.
type CodexCLIClient struct {
	binPath         string
	reasoningEffort string
	workDir         string
	timeout         time.Duration
}

func NewCodexCLIClient(cfg CodexCLIConfig) *CodexCLIClient {
	bin := strings.TrimSpace(cfg.BinPath)
	if bin == "" {
		bin = "codex"
	}
	if runtime.GOOS == "windows" && strings.EqualFold(bin, "codex") {
		if cmdPath, err := exec.LookPath("codex.cmd"); err == nil {
			bin = cmdPath
		}
	}
	effort := strings.TrimSpace(cfg.ReasoningEffort)
	if effort == "" {
		effort = "low"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &CodexCLIClient{
		binPath:         bin,
		reasoningEffort: effort,
		workDir:         cfg.WorkDir,
		timeout:         timeout,
	}
}

func (c *CodexCLIClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	folded := FoldVisionHistory(req.Messages)

	tmpDir, err := os.MkdirTemp("", "kroma-codex-*")
	if err != nil {
		return nil, fmt.Errorf("codex temp dir: %w", err)
	}
	_ = os.Chmod(tmpDir, 0o700)
	defer os.RemoveAll(tmpDir)

	promptText, imgPaths, err := buildCodexPromptAndImages(folded, req.Tools, tmpDir)
	if err != nil {
		return nil, fmt.Errorf("prepare codex prompt: %w", err)
	}

	outFile := filepath.Join(tmpDir, "last_message.txt")
	args := []string{
		"exec",
		"--sandbox", "read-only",
		"--skip-git-repo-check",
		"--ephemeral",
		"--json",
		"-o", outFile,
	}
	if req.Model != "" {
		args = append(args, "-m", req.Model)
	}
	if c.reasoningEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%s", c.reasoningEffort))
	}
	args = append(args, "-c", "mcp_servers={}")
	for _, img := range imgPaths {
		args = append(args, "-i", img)
	}
	args = append(args, "-") // read prompt from stdin to avoid command-line length/quoting limits

	cmd := exec.CommandContext(callCtx, c.binPath, args...)
	if c.workDir != "" {
		cmd.Dir = c.workDir
	} else {
		cmd.Dir = tmpDir
	}
	cmd.Stdin = strings.NewReader(promptText)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		stderrStr := strings.TrimSpace(stderrBuf.String())
		if len(stderrStr) > 400 {
			stderrStr = stderrStr[len(stderrStr)-400:]
		}
		return nil, fmt.Errorf("codex exec failed: %w (stderr: %s)", err, stderrStr)
	}

	rawOut, err := os.ReadFile(outFile)
	if err != nil {
		// Fall back to parsing last assistant message from JSONL stdout
		rawOut = []byte(extractLastMessageFromCodexJSONL(stdoutBuf.Bytes()))
	}
	text := strings.TrimSpace(string(rawOut))
	if text == "" {
		return nil, errors.New("codex exec returned empty response")
	}

	promptToks, compToks := parseCodexJSONLUsage(stdoutBuf.Bytes())
	if promptToks == 0 && compToks == 0 {
		promptToks = max(1, len(promptText)/4) + len(imgPaths)*650
		compToks = max(1, len(text)/4)
	}
	usage := Usage{
		PromptTokens:     promptToks,
		CompletionTokens: compToks,
		TotalTokens:      promptToks + compToks,
		EstimatedCostUSD: EstimateCostUSD(req.Model, promptToks, compToks),
	}
	if len(imgPaths) > 0 {
		usage.VisionCalls = 1
	} else {
		usage.TextCalls = 1
	}

	resp := &ChatResponse{
		Model:        req.Model,
		FinishReason: "stop",
		Usage:        usage,
	}

	if len(req.Tools) > 0 {
		if calls, content, ok := parseCodexToolProtocol(text); ok {
			resp.ToolCalls = calls
			resp.Content = content
			if len(calls) > 0 {
				resp.FinishReason = "tool_calls"
			}
			return resp, nil
		}
	}
	resp.Content = text
	return resp, nil
}

func buildCodexPromptAndImages(msgs []Message, tools []ToolDef, tmpDir string) (string, []string, error) {
	var sb strings.Builder
	var imgPaths []string

	sb.WriteString("Do NOT run shell commands, do NOT inspect repository files, and do NOT modify files. Answer strictly from the provided text and attached images.\n\n")

	for _, m := range msgs {
		fmt.Fprintf(&sb, "=== ROLE: %s", strings.ToUpper(m.Role))
		if m.Name != "" {
			fmt.Fprintf(&sb, " (%s)", m.Name)
		}
		sb.WriteString(" ===\n")

		if len(m.Parts) > 0 {
			for _, p := range m.Parts {
				if p.Type == "text" && p.Text != "" {
					sb.WriteString(p.Text)
					sb.WriteByte('\n')
				} else if p.Type == "image_url" && p.ImageURL != nil {
					imgPath, err := decodeDataURLToFile(p.ImageURL.URL, tmpDir, len(imgPaths))
					if err != nil {
						return "", nil, err
					}
					imgPaths = append(imgPaths, imgPath)
					fmt.Fprintf(&sb, "[Attached Image #%d: %s]\n", len(imgPaths), filepath.Base(imgPath))
				}
			}
		} else if m.Content != "" {
			sb.WriteString(m.Content)
			sb.WriteByte('\n')
		}

		if len(m.ToolCalls) > 0 {
			b, _ := json.Marshal(m.ToolCalls)
			fmt.Fprintf(&sb, "ToolCalls: %s\n", string(b))
		}
		sb.WriteByte('\n')
	}

	if len(tools) > 0 {
		tb, _ := json.Marshal(tools)
		sb.WriteString("=== AVAILABLE TOOLS (JSON SCHEMA) ===\n")
		sb.Write(tb)
		sb.WriteString("\n\n=== STRICT OUTPUT CONTRACT ===\n")
		sb.WriteString("Respond with ONLY a single raw JSON object (no markdown fences, no commentary) matching ONE of:\n")
		sb.WriteString(`1) To call one or more tools: {"type":"tool_calls","tool_calls":[{"name":"<tool_name>","arguments":{...}}]}` + "\n")
		sb.WriteString(`2) To give a final text answer / approval without calling tools: {"type":"final","content":"..."}` + "\n")
	}

	return sb.String(), imgPaths, nil
}

func decodeDataURLToFile(dataURL, tmpDir string, idx int) (string, error) {
	if !strings.HasPrefix(dataURL, "data:") {
		// Already a local file path
		if _, err := os.Stat(dataURL); err == nil {
			return dataURL, nil
		}
		return "", fmt.Errorf("unsupported non-data image URL for codex adapter")
	}
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 {
		return "", errors.New("malformed data URL")
	}
	header := dataURL[5:comma]
	b64 := dataURL[comma+1:]
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", fmt.Errorf("decode image base64: %w", err)
	}
	ext := ".jpg"
	if strings.Contains(header, "image/png") {
		ext = ".png"
	} else if strings.Contains(header, "image/webp") {
		ext = ".webp"
	}
	outPath := filepath.Join(tmpDir, fmt.Sprintf("img_%d%s", idx, ext))
	if err := os.WriteFile(outPath, raw, 0o600); err != nil {
		return "", err
	}
	return outPath, nil
}

func parseCodexToolProtocol(text string) ([]ToolCall, string, bool) {
	cleaned := stripJSONFences(text)
	var env struct {
		Type      string `json:"type"`
		Content   string `json:"content"`
		ToolCalls []struct {
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Function  *struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(cleaned), &env); err != nil {
		return nil, "", false
	}
	if len(env.ToolCalls) > 0 {
		out := make([]ToolCall, 0, len(env.ToolCalls))
		for i, tc := range env.ToolCalls {
			name := tc.Name
			rawArgs := tc.Arguments
			if name == "" && tc.Function != nil {
				name = tc.Function.Name
				rawArgs = tc.Function.Arguments
			}
			if name == "" {
				continue
			}
			argsStr := "{}"
			if len(rawArgs) > 0 {
				var asString string
				if err := json.Unmarshal(rawArgs, &asString); err == nil {
					argsStr = asString
				} else {
					argsStr = string(rawArgs)
				}
			}
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("codex_call_%d", i+1)
			}
			out = append(out, ToolCall{
				ID:   id,
				Type: "function",
				Function: FunctionCall{
					Name:      name,
					Arguments: argsStr,
				},
			})
		}
		if len(out) > 0 {
			return out, env.Content, true
		}
	}
	if env.Type == "final" {
		return nil, env.Content, true
	}
	return nil, "", false
}

func stripJSONFences(s string) string {
	s = strings.TrimSpace(s)
	if start := strings.Index(s, "```json"); start >= 0 {
		s = s[start+7:]
		if end := strings.Index(s, "```"); end >= 0 {
			return strings.TrimSpace(s[:end])
		}
	}
	if start := strings.Index(s, "```"); start >= 0 {
		s = s[start+3:]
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

func parseCodexJSONLUsage(data []byte) (promptTokens, completionTokens int) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		var ev struct {
			Type  string `json:"type"`
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Usage != nil {
			promptTokens += ev.Usage.InputTokens
			completionTokens += ev.Usage.OutputTokens
		}
	}
	return promptTokens, completionTokens
}

func extractLastMessageFromCodexJSONL(data []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 4096), 2<<20)
	last := ""
	for sc.Scan() {
		var ev struct {
			Type string `json:"type"`
			Item *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Item != nil && ev.Item.Text != "" {
			last = ev.Item.Text
		}
	}
	return last
}
