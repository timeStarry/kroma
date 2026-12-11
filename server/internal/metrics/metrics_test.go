package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestRegistryPrometheusOutput(t *testing.T) {
	reg := NewRegistry()
	reg.ObserveHTTP("GET", "/api/v1/me", 200, 0.012)
	reg.IncHarnessRun("standard", "committed")
	reg.AddVLMTokens("gpt-5.4", 1200, 350)
	reg.IncCriticVerdict("PASS")
	reg.ObserveEngineCall("fast", "render_sandbox", 0.045)

	var buf bytes.Buffer
	reg.WriteText(&buf)
	out := buf.String()

	required := []string{
		`# TYPE http_requests_total counter`,
		`http_requests_total{method="GET",route="/api/v1/me",status="200"} 1`,
		`# TYPE http_request_duration_seconds histogram`,
		`http_request_duration_seconds_count{method="GET",route="/api/v1/me"} 1`,
		`kroma_harness_runs_total{route="standard",status="committed"} 1`,
		`kroma_vlm_tokens_total{model="gpt-5.4",type="prompt"} 1200`,
		`kroma_vlm_tokens_total{model="gpt-5.4",type="completion"} 350`,
		`kroma_critic_verdicts_total{verdict="PASS"} 1`,
		`kroma_engine_render_seconds_count{lane="fast",method="render_sandbox"} 1`,
	}
	for _, want := range required {
		if !strings.Contains(out, want) {
			t.Fatalf("missing metric line %q in:\n%s", want, out)
		}
	}
}
