package opsapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"kroma/server/internal/engine"
	"kroma/server/internal/metrics"
	"kroma/server/internal/store"
)

const Version = "0.1.0"

// Handler builds the internal-only ops HTTP mux (:18092) serving /healthz and /metrics.
// This handler MUST ONLY be bound to loopback/Tailnet internal addresses, never public ports.
func Handler(st *store.Store, eng engine.Engine, reg *metrics.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		resp := map[string]any{
			"ok":      true,
			"version": Version,
			"db":      "ok",
			"engine":  "ok",
		}
		status := http.StatusOK

		if st == nil {
			resp["ok"] = false
			resp["db"] = "uninitialized"
			status = http.StatusServiceUnavailable
		} else if err := st.Ping(ctx); err != nil {
			resp["ok"] = false
			resp["db"] = "db_unavailable"
			status = http.StatusServiceUnavailable
		}

		if eng == nil {
			resp["ok"] = false
			resp["engine"] = "uninitialized"
			status = http.StatusServiceUnavailable
		} else if err := eng.HealthCheck(ctx); err != nil {
			resp["ok"] = false
			resp["engine"] = "engine_unavailable"
			status = http.StatusServiceUnavailable
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.Handle("GET /metrics", reg.Handler())
	return mux
}
