package config

import (
	"strings"
	"testing"
)

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.PublicListenAddr != ":8090" {
		t.Fatalf("expected :8090, got %s", cfg.PublicListenAddr)
	}
	if cfg.OpsListenAddr != "127.0.0.1:18092" {
		t.Fatalf("expected 127.0.0.1:18092, got %s", cfg.OpsListenAddr)
	}
	if cfg.VLMModel != "gpt-5.4" || cfg.FastModel != "gpt-5.4-mini" {
		t.Fatalf("unexpected default models: vlm=%s fast=%s", cfg.VLMModel, cfg.FastModel)
	}
	if !cfg.DevAuthEnabled {
		t.Fatalf("expected dev auth enabled in development")
	}
	if len(cfg.HMACSecret) < 32 || len(cfg.SessionSecret) < 32 {
		t.Fatalf("expected generated dev secrets >= 32 bytes")
	}
}

func TestProductionFailClosed(t *testing.T) {
	goodHMAC := "a9F!k2Z8xL4pQ7mR1vN6wB3cT5yH0jD9eU2iO8sA"
	goodSess := "Z7q#P4nM9kL2xW8vR5bC1tY6uJ3hF0dS8gE4aK1p"

	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "missing secrets",
			env:  map[string]string{"APP_ENV": "production"},
			want: "HMAC_SECRET",
		},
		{
			name: "short secret",
			env: map[string]string{
				"APP_ENV":        "production",
				"HMAC_SECRET":    "too-short-1234",
				"SESSION_SECRET": goodSess,
			},
			want: "at least 32 bytes",
		},
		{
			name: "low entropy secret",
			env: map[string]string{
				"APP_ENV":        "production",
				"HMAC_SECRET":    strings.Repeat("a", 40),
				"SESSION_SECRET": goodSess,
			},
			want: "insufficient entropy",
		},
		{
			name: "dev auth enabled in prod",
			env: map[string]string{
				"APP_ENV":          "production",
				"DEV_AUTH_ENABLED": "true",
				"HMAC_SECRET":      goodHMAC,
				"SESSION_SECRET":   goodSess,
			},
			want: "DEV_AUTH_ENABLED",
		},
		{
			name: "identical hmac and session secrets",
			env: map[string]string{
				"APP_ENV":        "production",
				"HMAC_SECRET":    goodHMAC,
				"SESSION_SECRET": goodHMAC,
			},
			want: "must be distinct",
		},
		{
			name: "fake engine in production",
			env: map[string]string{
				"APP_ENV":         "production",
				"HMAC_SECRET":     goodHMAC,
				"SESSION_SECRET":  goodSess,
				"USE_FAKE_ENGINE": "true",
			},
			want: "USE_FAKE_ENGINE",
		},
		{
			name: "same public and ops port",
			env: map[string]string{
				"APP_ENV":            "production",
				"PUBLIC_LISTEN_ADDR": ":8090",
				"OPS_LISTEN_ADDR":    ":8090",
				"HMAC_SECRET":        goodHMAC,
				"SESSION_SECRET":     goodSess,
			},
			want: "isolated distinct",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(mapLookup(tc.env))
			if err == nil {
				t.Fatalf("expected fail-closed error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	// Valid production config succeeds (also verify MEDIA_HMAC_SECRET & ENGINE_FAST_WORKERS aliases)
	cfg, err := Load(mapLookup(map[string]string{
		"APP_ENV":             "production",
		"MEDIA_HMAC_SECRET":   goodHMAC,
		"SESSION_SECRET":      goodSess,
		"ENGINE_FAST_WORKERS": "4",
		"OPENAI_API_KEY":      "sk-secret-value-never-log",
	}))
	if err != nil {
		t.Fatalf("expected valid production config with aliases to pass, got: %v", err)
	}
	if cfg.EngineInteractiveWorkers != 4 {
		t.Fatalf("expected ENGINE_FAST_WORKERS=4, got %d", cfg.EngineInteractiveWorkers)
	}
	if strings.Contains(cfg.String(), "sk-secret-value-never-log") {
		t.Fatalf("Config.String leaked OPENAI_API_KEY!")
	}
}
