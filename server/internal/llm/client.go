package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"kroma/server/internal/metrics"
)

// Client is the interface for OpenAI-compatible multimodal chat completions.
type Client interface {
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

type ContentPart struct {
	Type     string    `json:"type"` // "text" | "image_url"
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"` // "low" | "high" | "auto"
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // "function"
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Message struct {
	Role       string        `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content    string        `json:"-"`
	Parts      []ContentPart `json:"-"`
	ToolCalls  []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

// MarshalJSON encodes Message using either plain string content or multimodal content array.
func (m Message) MarshalJSON() ([]byte, error) {
	obj := map[string]any{
		"role": m.Role,
	}
	if len(m.Parts) > 0 {
		obj["content"] = m.Parts
	} else if m.Content != "" || len(m.ToolCalls) == 0 {
		obj["content"] = m.Content
	}
	if len(m.ToolCalls) > 0 {
		obj["tool_calls"] = m.ToolCalls
	}
	if m.ToolCallID != "" {
		obj["tool_call_id"] = m.ToolCallID
	}
	if m.Name != "" {
		obj["name"] = m.Name
	}
	return json.Marshal(obj)
}

func (m Message) HasImage() bool {
	for _, p := range m.Parts {
		if p.Type == "image_url" && p.ImageURL != nil {
			return true
		}
	}
	return false
}

type ToolDef struct {
	Type     string         `json:"type"` // "function"
	Function FunctionSchema `json:"function"`
}

type FunctionSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ChatRequest struct {
	Model          string    `json:"model"`
	Messages       []Message `json:"messages"`
	Tools          []ToolDef `json:"tools,omitempty"`
	ToolChoice     any       `json:"tool_choice,omitempty"`
	Temperature    *float64  `json:"temperature,omitempty"`
	MaxTokens      int       `json:"max_tokens,omitempty"`
	ResponseFormat any       `json:"response_format,omitempty"`
}

// MarshalJSON adapts token limit and temperature fields for modern reasoning/GPT-5+ models
// (gpt-5*, gpt-6*, o1*, o3*, o4*), which require max_completion_tokens and reject temperature overrides.
func (r ChatRequest) MarshalJSON() ([]byte, error) {
	payload := map[string]any{
		"model":    r.Model,
		"messages": r.Messages,
	}
	if len(r.Tools) > 0 {
		payload["tools"] = r.Tools
	}
	if r.ToolChoice != nil {
		payload["tool_choice"] = r.ToolChoice
	}
	if r.ResponseFormat != nil {
		payload["response_format"] = r.ResponseFormat
	}
	if UsesModernCompletionTokens(r.Model) {
		if r.MaxTokens > 0 {
			payload["max_completion_tokens"] = r.MaxTokens
		}
		// Omit temperature override for gpt-5/gpt-6/o3/o4 compatibility.
	} else {
		if r.MaxTokens > 0 {
			payload["max_tokens"] = r.MaxTokens
		}
		if r.Temperature != nil {
			payload["temperature"] = *r.Temperature
		}
	}
	return json.Marshal(payload)
}

// UsesModernCompletionTokens returns true for OpenAI model families expecting max_completion_tokens.
func UsesModernCompletionTokens(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range []string{"gpt-5", "gpt-6", "o1", "o3", "o4"} {
		if strings.HasPrefix(m, prefix) || strings.Contains(m, "/"+prefix) {
			return true
		}
	}
	return false
}

type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	VisionCalls      int     `json:"vision_calls"`
	TextCalls        int     `json:"text_calls"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
}

func (u *Usage) Add(other Usage) {
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.TotalTokens += other.TotalTokens
	u.VisionCalls += other.VisionCalls
	u.TextCalls += other.TextCalls
	u.EstimatedCostUSD += other.EstimatedCostUSD
}

type ChatResponse struct {
	Model        string     `json:"model"`
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
	Usage        Usage      `json:"usage"`
}

// FoldVisionHistory removes image_url payloads from all messages prior to the most recent
// message containing an image, keeping multi-turn session vision tokens bounded.
func FoldVisionHistory(msgs []Message) []Message {
	lastImgIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].HasImage() {
			lastImgIdx = i
			break
		}
	}
	if lastImgIdx <= 0 {
		return msgs
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		if i < lastImgIdx && m.HasImage() {
			cp := m
			var folded []ContentPart
			for _, p := range m.Parts {
				if p.Type == "image_url" {
					folded = append(folded, ContentPart{
						Type: "text",
						Text: "[earlier preview image folded; refer to diff_chips & critic receipt]",
					})
				} else {
					folded = append(folded, p)
				}
			}
			cp.Parts = folded
			out[i] = cp
		} else {
			out[i] = m
		}
	}
	return out
}

// StripAllImages removes every image_url part from messages (used on text-only Critic repair turns
// so previously attached 1024px frames are never re-sent and never consume vision call budget).
func StripAllImages(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		if !m.HasImage() {
			out[i] = m
			continue
		}
		cp := m
		var parts []ContentPart
		for _, p := range m.Parts {
			if p.Type == "text" {
				parts = append(parts, p)
			} else if p.Type == "image_url" {
				parts = append(parts, ContentPart{
					Type: "text",
					Text: "[image omitted for text-only numerical repair turn]",
				})
			}
		}
		cp.Parts = parts
		out[i] = cp
	}
	return out
}

// EncodeImageDataURL reads a local image file and encodes it as a data URI for multimodal chat.
func EncodeImageDataURL(path, mimeType string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
		if strings.HasSuffix(strings.ToLower(path), ".png") {
			mimeType = "image/png"
		}
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// EstimateCostUSD calculates approximate USD COGS per 1M tokens for known models.
func EstimateCostUSD(model string, promptTokens, completionTokens int) float64 {
	m := strings.ToLower(model)
	var inPer1M, outPer1M float64
	switch {
	case strings.Contains(m, "mini") || strings.Contains(m, "flash") || strings.Contains(m, "haiku"):
		inPer1M, outPer1M = 0.40, 1.60
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-4o"):
		inPer1M, outPer1M = 2.50, 10.00
	default:
		inPer1M, outPer1M = 2.00, 8.00
	}
	return (float64(promptTokens)*inPer1M + float64(completionTokens)*outPer1M) / 1_000_000.0
}

// OpenAIClient calls an OpenAI-compatible /chat/completions endpoint configured strictly from server env.
type OpenAIClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	metrics    *metrics.Registry
}

func NewOpenAIClient(baseURL, apiKey string, reg *metrics.Registry) *OpenAIClient {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        32,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &OpenAIClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   90 * time.Second,
		},
		metrics: reg,
	}
}

func (c *OpenAIClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if c.apiKey == "" {
		return nil, errors.New("llm api key is not configured on server")
	}
	foldedReq := req
	foldedReq.Messages = FoldVisionHistory(req.Messages)

	hasVision := false
	for _, m := range foldedReq.Messages {
		if m.HasImage() {
			hasVision = true
			break
		}
	}

	bodyBytes, err := json.Marshal(foldedReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	endpoint := c.baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build llm request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("llm http request: %w", ctx.Err())
		}
		return nil, fmt.Errorf("llm http request: %s", redactSecret(err.Error(), c.apiKey))
	}
	defer resp.Body.Close()

	const maxRespBytes = 4 << 20
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("read llm response: %w", ctx.Err())
		}
		return nil, fmt.Errorf("read llm response: %w", err)
	}
	if len(respBody) > maxRespBytes {
		return nil, fmt.Errorf("llm response exceeds %d bytes limit (truncated)", maxRespBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(respBody)
		if len(snippet) > 400 {
			snippet = snippet[:400]
		}
		return nil, fmt.Errorf("llm api status %d: %s", resp.StatusCode, redactSecret(snippet, c.apiKey))
	}

	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role      string     `json:"role"`
				Content   any        `json:"content"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode llm response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("llm returned zero choices")
	}

	contentStr := extractContentText(parsed.Choices[0].Message.Content)
	modelName := parsed.Model
	if modelName == "" {
		modelName = req.Model
	}
	usage := Usage{
		PromptTokens:     parsed.Usage.PromptTokens,
		CompletionTokens: parsed.Usage.CompletionTokens,
		TotalTokens:      parsed.Usage.TotalTokens,
		EstimatedCostUSD: EstimateCostUSD(modelName, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens),
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	if hasVision {
		usage.VisionCalls = 1
	} else {
		usage.TextCalls = 1
	}
	if c.metrics != nil {
		c.metrics.AddVLMTokens(modelName, usage.PromptTokens, usage.CompletionTokens)
	}

	return &ChatResponse{
		Model:        modelName,
		Content:      contentStr,
		ToolCalls:    parsed.Choices[0].Message.ToolCalls,
		FinishReason: parsed.Choices[0].FinishReason,
		Usage:        usage,
	}, nil
}

func extractContentText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func redactSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

// MockClient is a programmable Client implementation for deterministic unit tests and dry-runs.
type MockClient struct {
	mu       sync.Mutex
	Requests []ChatRequest
	Handler  func(ctx context.Context, callIndex int, req ChatRequest) (*ChatResponse, error)
}

func (m *MockClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	m.mu.Lock()
	idx := len(m.Requests)
	folded := req
	folded.Messages = FoldVisionHistory(req.Messages)
	m.Requests = append(m.Requests, folded)
	h := m.Handler
	m.mu.Unlock()

	if h == nil {
		return &ChatResponse{
			Model:   req.Model,
			Content: "approved",
			Usage:   Usage{PromptTokens: 200, CompletionTokens: 60, TotalTokens: 260, TextCalls: 1},
		}, nil
	}
	resp, err := h(ctx, idx, folded)
	if err != nil {
		return nil, err
	}
	// Populate vision/text call count if caller left both zero.
	if resp.Usage.VisionCalls == 0 && resp.Usage.TextCalls == 0 {
		hasImg := false
		for _, msg := range folded.Messages {
			if msg.HasImage() {
				hasImg = true
				break
			}
		}
		if hasImg {
			resp.Usage.VisionCalls = 1
		} else {
			resp.Usage.TextCalls = 1
		}
	}
	if resp.Usage.TotalTokens == 0 {
		resp.Usage.TotalTokens = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	}
	if resp.Usage.EstimatedCostUSD == 0 && resp.Usage.TotalTokens > 0 {
		resp.Usage.EstimatedCostUSD = EstimateCostUSD(req.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	return resp, nil
}
