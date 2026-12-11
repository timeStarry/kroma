package metrics

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Registry collects Kroma's Prometheus metrics in standard text exposition format 0.0.4.
type Registry struct {
	mu         sync.RWMutex
	counters   map[string]*counterMetric
	histograms map[string]*histogramMetric
}

type counterMetric struct {
	name   string
	help   string
	labels []string
	values map[string]float64
}

type histogramMetric struct {
	name    string
	help    string
	labels  []string
	buckets []float64
	series  map[string]*histSeries
}

type histSeries struct {
	counts []uint64
	sum    float64
	count  uint64
}

var (
	defaultHTTPBuckets   = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	defaultEngineBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
)

// NewRegistry creates a registry pre-initialized with all required Kroma & tsio-service-ops metrics.
func NewRegistry() *Registry {
	r := &Registry{
		counters:   make(map[string]*counterMetric),
		histograms: make(map[string]*histogramMetric),
	}
	r.registerCounter("http_requests_total", "Total HTTP requests processed by kromad.", []string{"method", "route", "status"})
	r.registerHistogram("http_request_duration_seconds", "HTTP request latency in seconds.", []string{"method", "route"}, defaultHTTPBuckets)
	r.registerCounter("kroma_harness_runs_total", "Total Agent Harness runs by route and terminal status.", []string{"route", "status"})
	r.registerCounter("kroma_vlm_tokens_total", "Total LLM/VLM tokens consumed by model and token type.", []string{"model", "type"})
	r.registerCounter("kroma_critic_verdicts_total", "Total deterministic Critic v2 verdicts.", []string{"verdict"})
	r.registerHistogram("kroma_engine_render_seconds", "Rust engine RPC execution latency in seconds.", []string{"lane", "method"}, defaultEngineBuckets)
	return r
}

func (r *Registry) registerCounter(name, help string, labels []string) {
	r.counters[name] = &counterMetric{
		name:   name,
		help:   help,
		labels: labels,
		values: make(map[string]float64),
	}
}

func (r *Registry) registerHistogram(name, help string, labels []string, buckets []float64) {
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	r.histograms[name] = &histogramMetric{
		name:    name,
		help:    help,
		labels:  labels,
		buckets: b,
		series:  make(map[string]*histSeries),
	}
}

func (r *Registry) incCounter(name string, delta float64, labelVals ...string) {
	if r == nil || delta == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.counters[name]
	if !ok || len(labelVals) != len(m.labels) {
		return
	}
	key := formatLabels(m.labels, labelVals)
	m.values[key] += delta
}

func (r *Registry) observeHistogram(name string, val float64, labelVals ...string) {
	if r == nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.histograms[name]
	if !ok || len(labelVals) != len(m.labels) {
		return
	}
	key := formatLabels(m.labels, labelVals)
	s, ok := m.series[key]
	if !ok {
		s = &histSeries{counts: make([]uint64, len(m.buckets))}
		m.series[key] = s
	}
	for i, bound := range m.buckets {
		if val <= bound {
			s.counts[i]++
		}
	}
	s.sum += val
	s.count++
}

func (r *Registry) ObserveHTTP(method, route string, status int, durationSec float64) {
	r.incCounter("http_requests_total", 1, method, route, strconv.Itoa(status))
	r.observeHistogram("http_request_duration_seconds", durationSec, method, route)
}

func (r *Registry) IncHarnessRun(route, status string) {
	r.incCounter("kroma_harness_runs_total", 1, route, status)
}

func (r *Registry) AddVLMTokens(model string, promptTokens, completionTokens int) {
	if promptTokens > 0 {
		r.incCounter("kroma_vlm_tokens_total", float64(promptTokens), model, "prompt")
	}
	if completionTokens > 0 {
		r.incCounter("kroma_vlm_tokens_total", float64(completionTokens), model, "completion")
	}
}

func (r *Registry) IncCriticVerdict(verdict string) {
	r.incCounter("kroma_critic_verdicts_total", 1, verdict)
}

func (r *Registry) ObserveEngineCall(lane, method string, durationSec float64) {
	r.observeHistogram("kroma_engine_render_seconds", durationSec, lane, method)
}

// WriteText writes all registered metrics in Prometheus exposition text format 0.0.4.
func (r *Registry) WriteText(w io.Writer) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	counterNames := make([]string, 0, len(r.counters))
	for k := range r.counters {
		counterNames = append(counterNames, k)
	}
	sort.Strings(counterNames)

	for _, name := range counterNames {
		m := r.counters[name]
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", m.name, m.help, m.name)
		keys := make([]string, 0, len(m.values))
		for k := range m.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "%s{%s} %g\n", m.name, k, m.values[k])
		}
	}

	histNames := make([]string, 0, len(r.histograms))
	for k := range r.histograms {
		histNames = append(histNames, k)
	}
	sort.Strings(histNames)

	for _, name := range histNames {
		m := r.histograms[name]
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", m.name, m.help, m.name)
		keys := make([]string, 0, len(m.series))
		for k := range m.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := m.series[k]
			for i, bound := range m.buckets {
				fmt.Fprintf(w, "%s_bucket{%s,le=\"%g\"} %d\n", m.name, k, bound, s.counts[i])
			}
			fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n", m.name, k, s.count)
			fmt.Fprintf(w, "%s_sum{%s} %g\n", m.name, k, s.sum)
			fmt.Fprintf(w, "%s_count{%s} %d\n", m.name, k, s.count)
		}
	}
}

// Handler returns an http.Handler serving /metrics in Prometheus format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		r.WriteText(w)
	})
}

func formatLabels(names, vals []string) string {
	var b strings.Builder
	for i := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(names[i])
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(vals[i]))
		b.WriteByte('"')
	}
	return b.String()
}

func escapeLabelValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return r.Replace(v)
}
