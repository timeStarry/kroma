package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFoldVisionHistory(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Parts: []ContentPart{
			{Type: "text", Text: "turn 1"},
			{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/jpeg;base64,OLD1"}},
		}},
		{Role: "assistant", Content: "turn 1 done"},
		{Role: "user", Parts: []ContentPart{
			{Type: "text", Text: "turn 2"},
			{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/jpeg;base64,NEW2"}},
		}},
	}

	folded := FoldVisionHistory(msgs)
	if folded[1].HasImage() {
		t.Fatalf("expected earlier turn image to be folded out")
	}
	if !folded[3].HasImage() {
		t.Fatalf("expected latest turn image to be preserved")
	}
	if folded[3].Parts[1].ImageURL.URL != "data:image/jpeg;base64,NEW2" {
		t.Fatalf("unexpected latest image URL")
	}
}

func TestOpenAIClientToolCallingAndSecretRedaction(t *testing.T) {
	secret := "sk-super-secret-kroma-key-99999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("bad key " + secret))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == "trigger-error" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("upstream rejected key " + secret))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-5.4",
			"choices": []map[string]any{{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "propose_recipe",
							"arguments": `{"mode":"patch","recipe_ops":{"tone":{"exposure":0.3}},"summary":"brighten"}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 120, "total_tokens": 1120},
		})
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL, secret, nil)
	resp, err := client.Chat(context.Background(), ChatRequest{
		Model: "gpt-5.4",
		Messages: []Message{
			{Role: "user", Parts: []ContentPart{
				{Type: "text", Text: "grade this"},
				{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/jpeg;base64,AAAA"}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "propose_recipe" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.VisionCalls != 1 || resp.Usage.EstimatedCostUSD <= 0 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}

	// Secret redaction check on upstream error
	_, err = client.Chat(context.Background(), ChatRequest{
		Model:    "trigger-error",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
}

func TestStripAllImagesAndModernModelSerialization(t *testing.T) {
	msgs := []Message{
		{Role: "user", Parts: []ContentPart{
			{Type: "text", Text: "check this"},
			{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/jpeg;base64,AAAA"}},
		}},
	}
	stripped := StripAllImages(msgs)
	if stripped[0].HasImage() {
		t.Fatalf("expected StripAllImages to remove all image_url parts")
	}

	temp := 0.2
	gpt5Req := ChatRequest{
		Model:       "gpt-5.4",
		Messages:    stripped,
		MaxTokens:   1024,
		Temperature: &temp,
	}
	raw5, err := json.Marshal(gpt5Req)
	if err != nil {
		t.Fatalf("marshal gpt-5.4 request: %v", err)
	}
	var m5 map[string]any
	_ = json.Unmarshal(raw5, &m5)
	if _, ok := m5["max_completion_tokens"]; !ok {
		t.Fatalf("expected max_completion_tokens for gpt-5.4, got %s", string(raw5))
	}
	if _, ok := m5["max_tokens"]; ok {
		t.Fatalf("must NOT emit deprecated max_tokens for gpt-5.4, got %s", string(raw5))
	}
	if _, ok := m5["temperature"]; ok {
		t.Fatalf("must omit temperature override for gpt-5.4, got %s", string(raw5))
	}

	// Legacy model retains max_tokens & temperature
	gpt4Req := ChatRequest{
		Model:       "gpt-4o",
		Messages:    stripped,
		MaxTokens:   512,
		Temperature: &temp,
	}
	raw4, _ := json.Marshal(gpt4Req)
	var m4 map[string]any
	_ = json.Unmarshal(raw4, &m4)
	if _, ok := m4["max_tokens"]; !ok || m4["temperature"] == nil {
		t.Fatalf("expected max_tokens and temperature for gpt-4o, got %s", string(raw4))
	}
}

func TestCodexToolProtocolParsing(t *testing.T) {
	raw := "```json\n{\"type\":\"tool_calls\",\"tool_calls\":[{\"name\":\"propose_recipe\",\"arguments\":{\"mode\":\"patch\",\"recipe_ops\":{\"tone\":{\"exposure\":0.25}},\"summary\":\"提亮\"}}]}\n```"
	calls, _, ok := parseCodexToolProtocol(raw)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "propose_recipe" {
		t.Fatalf("failed to parse codex tool call protocol: ok=%v calls=%+v", ok, calls)
	}
	if !strings.Contains(calls[0].Function.Arguments, `"exposure":0.25`) {
		t.Fatalf("unexpected tool arguments: %s", calls[0].Function.Arguments)
	}
}

func TestOpenAIClientContextCanceledAndTruncationLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == "oversize" {
			w.Header().Set("Content-Type", "application/json")
			// Write > 4 MiB body to trigger truncation guard
			chunk := strings.Repeat("x", 1024*1024)
			for i := 0; i < 5; i++ {
				_, _ = w.Write([]byte(chunk))
			}
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL, "sk-test-key", nil)

	// 1. Pre-cancelled context MUST preserve errors.Is(err, context.Canceled)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.Chat(cctx, ChatRequest{
		Model:    "gpt-5.4",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected wrapped context.Canceled, got %v", err)
	}

	// 2. Oversized > 4 MiB response returns explicit truncation error
	_, err = client.Chat(context.Background(), ChatRequest{
		Model:    "oversize",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncation error for >4MiB response, got %v", err)
	}
}
