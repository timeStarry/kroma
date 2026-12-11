package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config holds all server-side runtime configuration for kromad.
// Sensitive secrets are never serialized or printed in logs.
type Config struct {
	AppEnv                   string
	PublicListenAddr         string
	OpsListenAddr            string
	DataDir                  string
	WebDistDir               string
	SamplesDir               string
	EngineBin                string
	EngineInteractiveWorkers int
	EngineHeavyWorkers       int
	OpenAIBaseURL            string
	OpenAIAPIKey             string
	VLMModel                 string
	FastModel                string
	DevAuthEnabled           bool
	HMACSecret               string
	HMACKeyID                string
	SessionSecret            string
	DefaultMonthlyQuotaUnits int64
	MaxUploadBytes           int64
	SandboxTTL               time.Duration
	UseFakeEngine            bool
}

// RedactedSummary returns a safe diagnostic view of the config with all secrets masked.
func (c Config) RedactedSummary() map[string]any {
	return map[string]any{
		"app_env":                    c.AppEnv,
		"public_listen_addr":         c.PublicListenAddr,
		"ops_listen_addr":            c.OpsListenAddr,
		"data_dir":                   c.DataDir,
		"web_dist_dir":               c.WebDistDir,
		"engine_bin":                 c.EngineBin,
		"engine_interactive_workers": c.EngineInteractiveWorkers,
		"engine_heavy_workers":       c.EngineHeavyWorkers,
		"openai_base_url":            c.OpenAIBaseURL,
		"openai_api_key_set":         c.OpenAIAPIKey != "",
		"vlm_model":                  c.VLMModel,
		"fast_model":                 c.FastModel,
		"dev_auth_enabled":           c.DevAuthEnabled,
		"hmac_key_id":                c.HMACKeyID,
		"hmac_secret_set":            c.HMACSecret != "",
		"session_secret_set":         c.SessionSecret != "",
		"default_monthly_quota":      c.DefaultMonthlyQuotaUnits,
		"max_upload_bytes":           c.MaxUploadBytes,
		"sandbox_ttl":                c.SandboxTTL.String(),
		"use_fake_engine":            c.UseFakeEngine,
	}
}

// String prevents accidental secret leakage via fmt.Printf("%v", cfg).
func (c Config) String() string {
	return fmt.Sprintf(
		"Config{AppEnv:%s Public:%s Ops:%s DataDir:%s VLM:%s Fast:%s DevAuth:%v OpenAIKeySet:%v}",
		c.AppEnv, c.PublicListenAddr, c.OpsListenAddr, c.DataDir,
		c.VLMModel, c.FastModel, c.DevAuthEnabled, c.OpenAIAPIKey != "",
	)
}

// LoadFromEnv loads configuration from process environment variables and validates security guards.
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load parses configuration from an arbitrary env lookup function (deterministic for tests).
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	getFirst := func(def string, keys ...string) string {
		for _, k := range keys {
			if v, ok := lookup(k); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return def
	}
	getIntFirst := func(def int, keys ...string) int {
		for _, k := range keys {
			if v, ok := lookup(k); ok && strings.TrimSpace(v) != "" {
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					return n
				}
			}
		}
		return def
	}
	getInt := func(key string, def int) int {
		return getIntFirst(def, key)
	}
	getInt64 := func(key string, def int64) int64 {
		v, ok := lookup(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return def
		}
		return n
	}
	getBool := func(key string, def bool) bool {
		v, ok := lookup(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return def
		}
		return b
	}

	appEnv := strings.ToLower(get("APP_ENV", "development"))
	defaultEngine := filepath.Join("..", "engine", "target", "release", "kroma-engine")
	if runtime.GOOS == "windows" {
		defaultEngine += ".exe"
	}

	devAuthDefault := appEnv != "production"
	sandboxTTLMin := getInt("SANDBOX_TTL_MINUTES", 24*60)
	if sandboxTTLMin <= 0 {
		sandboxTTLMin = 24 * 60
	}

	cfg := Config{
		AppEnv:                   appEnv,
		PublicListenAddr:         get("PUBLIC_LISTEN_ADDR", ":8090"),
		OpsListenAddr:            get("OPS_LISTEN_ADDR", "127.0.0.1:18092"),
		DataDir:                  get("DATA_DIR", "./data"),
		WebDistDir:               get("WEB_DIST_DIR", filepath.Join("..", "web", "dist")),
		SamplesDir:               get("SAMPLES_DIR", ""),
		EngineBin:                get("ENGINE_BIN", defaultEngine),
		EngineInteractiveWorkers: getIntFirst(2, "ENGINE_INTERACTIVE_WORKERS", "ENGINE_FAST_WORKERS"),
		EngineHeavyWorkers:       getInt("ENGINE_HEAVY_WORKERS", 1),
		OpenAIBaseURL:            strings.TrimRight(get("OPENAI_BASE_URL", "https://api.openai.com/v1"), "/"),
		OpenAIAPIKey:             get("OPENAI_API_KEY", ""),
		VLMModel:                 get("VLM_MODEL", "gpt-5.4"),
		FastModel:                get("FAST_MODEL", "gpt-5.4-mini"),
		DevAuthEnabled:           getBool("DEV_AUTH_ENABLED", devAuthDefault),
		HMACSecret:               getFirst("", "HMAC_SECRET", "MEDIA_HMAC_SECRET"),
		HMACKeyID:                get("HMAC_KEY_ID", "k1"),
		SessionSecret:            get("SESSION_SECRET", ""),
		DefaultMonthlyQuotaUnits: getInt64("DEFAULT_MONTHLY_QUOTA_UNITS", 10000),
		MaxUploadBytes:           getInt64("MAX_UPLOAD_BYTES", 50<<20),
		SandboxTTL:               time.Duration(sandboxTTLMin) * time.Minute,
		UseFakeEngine:            getBool("USE_FAKE_ENGINE", false),
	}

	// Non-production convenience: synthesize ephemeral cryptographically random secrets if unset.
	if cfg.AppEnv != "production" {
		if cfg.HMACSecret == "" {
			s, err := randomHex(32)
			if err != nil {
				return cfg, fmt.Errorf("generate dev hmac secret: %w", err)
			}
			cfg.HMACSecret = s
		}
		if cfg.SessionSecret == "" {
			s, err := randomHex(32)
			if err != nil {
				return cfg, fmt.Errorf("generate dev session secret: %w", err)
			}
			cfg.SessionSecret = s
		}
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate enforces fail-closed invariants, especially for APP_ENV=production.
func (c Config) Validate() error {
	switch c.AppEnv {
	case "development", "staging", "production", "test":
	default:
		return fmt.Errorf("invalid APP_ENV %q: must be development, staging, production, or test", c.AppEnv)
	}

	if c.PublicListenAddr == "" || c.OpsListenAddr == "" {
		return errors.New("PUBLIC_LISTEN_ADDR and OPS_LISTEN_ADDR must be non-empty")
	}
	if c.PublicListenAddr == c.OpsListenAddr {
		return errors.New("PUBLIC_LISTEN_ADDR and OPS_LISTEN_ADDR must be isolated distinct addresses")
	}
	if c.EngineInteractiveWorkers < 1 {
		return errors.New("ENGINE_INTERACTIVE_WORKERS must be >= 1")
	}
	if c.EngineHeavyWorkers < 1 {
		return errors.New("ENGINE_HEAVY_WORKERS must be >= 1")
	}
	if c.MaxUploadBytes <= 0 || c.MaxUploadBytes > 200<<20 {
		return errors.New("MAX_UPLOAD_BYTES must be between 1 byte and 200MB")
	}

	u, err := url.Parse(c.OpenAIBaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("invalid OPENAI_BASE_URL %q: must be http(s) URL with host", c.OpenAIBaseURL)
	}

	if c.AppEnv == "production" {
		if c.DevAuthEnabled {
			return errors.New("fail-closed: DEV_AUTH_ENABLED must be false in production")
		}
		if c.UseFakeEngine {
			return errors.New("fail-closed: USE_FAKE_ENGINE must be false in production")
		}
		if err := validateProductionSecret("HMAC_SECRET", c.HMACSecret); err != nil {
			return err
		}
		if err := validateProductionSecret("SESSION_SECRET", c.SessionSecret); err != nil {
			return err
		}
		if c.HMACSecret == c.SessionSecret {
			return errors.New("fail-closed: HMAC_SECRET and SESSION_SECRET must be distinct in production")
		}
	}
	return nil
}

func validateProductionSecret(name, secret string) error {
	if len(secret) < 32 {
		return fmt.Errorf("fail-closed: %s must be at least 32 bytes in production", name)
	}
	if hasLowEntropy(secret) {
		return fmt.Errorf("fail-closed: %s has insufficient entropy for production", name)
	}
	return nil
}

func hasLowEntropy(s string) bool {
	lower := strings.ToLower(s)
	weak := []string{"changeme", "secret", "password", "default", "example", "dev-secret", "12345678"}
	for _, w := range weak {
		if strings.Contains(lower, w) && len(s) < 48 {
			return true
		}
	}
	distinct := make(map[byte]struct{}, 16)
	for i := 0; i < len(s); i++ {
		distinct[s[i]] = struct{}{}
	}
	return len(distinct) < 8
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
