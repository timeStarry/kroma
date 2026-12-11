package llm

import (
	"context"
	"encoding/json"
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
