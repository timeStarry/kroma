package config

import (
	"os"
	"path/filepath"
	"runtime"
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

func TestParseDotEnvAndResolvePaths(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env")
	webDist := filepath.Join(tmp, "web", "dist")
	if err := os.MkdirAll(webDist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDist, "index.html"), []byte("<!doctype html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	engDir := filepath.Join(tmp, "engine", "target", "release")
	if err := os.MkdirAll(engDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binName := "kroma-engine"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	if err := os.WriteFile(filepath.Join(engDir, binName), []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	rawEnv := "# comment\nWEB_DIST_DIR=\"./web/dist\"\nENGINE_BIN='./engine/target/release/kroma-engine'\nexport VLM_MODEL=gpt-5.6-sol\n"
	if err := os.WriteFile(envPath, []byte(rawEnv), 0o644); err != nil {
		t.Fatal(err)
	}

	vals, ok := parseDotEnvFile(envPath)
	if !ok {
		t.Fatalf("expected .env to parse")
	}
	if vals["WEB_DIST_DIR"] != "./web/dist" || vals["VLM_MODEL"] != "gpt-5.6-sol" {
		t.Fatalf("unexpected parsed dotenv values: %+v", vals)
	}

	// Simulate launching from a subdirectory while relative paths are anchored to envDir.
	resolvedWeb := resolveExistingDir("./web/dist", "index.html", tmp)
	if resolvedWeb != webDist {
		t.Fatalf("expected resolved web dist %s, got %s", webDist, resolvedWeb)
	}
	resolvedBin := resolveExistingBinary("./engine/target/release/kroma-engine", tmp)
	wantBin := filepath.Join(engDir, binName)
	if resolvedBin != wantBin {
		t.Fatalf("expected resolved engine bin %s, got %s", wantBin, resolvedBin)
	}
}
