package config

import (
	"bufio"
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
	AdminEmail               string
	AdminPassword            string
	AdminTenantID            string
	CORSAllowedOrigin        string
	HMACSecret               string
	HMACKeyID                string
	SessionSecret            string
	DefaultMonthlyQuotaUnits int64
	MaxUploadBytes           int64
	SandboxTTL               time.Duration
	UseFakeEngine            bool
}

// sanitizeURL strips userinfo, query parameters, and fragments from a URL before logging.
func sanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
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
		"openai_base_url":            sanitizeURL(c.OpenAIBaseURL),
		"openai_api_key_set":         c.OpenAIAPIKey != "",
		"vlm_model":                  c.VLMModel,
		"fast_model":                 c.FastModel,
		"dev_auth_enabled":           c.DevAuthEnabled,
		"admin_email_set":            c.AdminEmail != "",
		"admin_password_set":         c.AdminPassword != "",
		"admin_tenant_id":            c.AdminTenantID,
		"cors_allowed_origin":        c.CORSAllowedOrigin,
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

// LoadFromEnv loads configuration from process environment variables (auto-loading a local .env
// file without overriding already-exported environment variables) and validates security guards.
func LoadFromEnv() (Config, error) {
	envDir := loadDotEnvFiles(".env", filepath.Join("..", ".env"))
	cfg, err := Load(os.LookupEnv)
	if err != nil {
		return cfg, err
	}
	cfg.WebDistDir = resolveExistingDir(cfg.WebDistDir, "index.html", envDir)
	cfg.EngineBin = resolveExistingBinary(cfg.EngineBin, envDir)
	return cfg, nil
}

// loadDotEnvFiles loads the first existing .env file from candidates into process env
// without overwriting variables that are already explicitly set. Returns the directory of
// the loaded file (or "" if none found).
func loadDotEnvFiles(candidates ...string) string {
	for _, p := range candidates {
		vals, ok := parseDotEnvFile(p)
		if !ok {
			continue
		}
		for k, v := range vals {
			if _, exists := os.LookupEnv(k); !exists {
				_ = os.Setenv(k, v)
			}
		}
		abs, err := filepath.Abs(p)
		if err == nil {
			return filepath.Dir(abs)
		}
		return filepath.Dir(p)
	}
	return ""
}

func parseDotEnvFile(path string) (map[string]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if key == "" {
			continue
		}
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	return out, true
}

func defaultWebDistDir() string {
	candidates := []string{
		filepath.Join("web", "dist"),
		filepath.Join("..", "web", "dist"),
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "..", "web", "dist"),
			filepath.Join(exeDir, "..", "web", "dist"),
		)
	}
	for _, c := range candidates {
		if st, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !st.IsDir() {
			return c
		}
	}
	return filepath.Join("web", "dist")
}

func defaultEngineBin() string {
	binName := "kroma-engine"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	candidates := []string{
		filepath.Join("engine", "target", "release", binName),
		filepath.Join("..", "engine", "target", "release", binName),
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "..", "engine", "target", "release", binName),
			filepath.Join(exeDir, binName),
		)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return filepath.Join("engine", "target", "release", binName)
}

func resolveExistingDir(raw, markerFile, envDir string) string {
	if raw == "" {
		return raw
	}
	check := func(dir string) bool {
		if markerFile == "" {
			st, err := os.Stat(dir)
			return err == nil && st.IsDir()
		}
		st, err := os.Stat(filepath.Join(dir, markerFile))
		return err == nil && !st.IsDir()
	}
	if check(raw) {
		return raw
	}
	if !filepath.IsAbs(raw) && envDir != "" {
		joined := filepath.Join(envDir, raw)
		if check(joined) {
			return joined
		}
	}
	return raw
}

func resolveExistingBinary(raw, envDir string) string {
	if raw == "" {
		return raw
	}
	tryFile := func(p string) (string, bool) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
		if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(p), ".exe") {
			if st, err := os.Stat(p + ".exe"); err == nil && !st.IsDir() {
				return p + ".exe", true
			}
		}
		return "", false
	}
	if found, ok := tryFile(raw); ok {
		return found
	}
	if !filepath.IsAbs(raw) && envDir != "" {
		if found, ok := tryFile(filepath.Join(envDir, raw)); ok {
			return found
		}
	}
	return raw
}

// Load parses configuration from an arbitrary env lookup function (deterministic for tests).
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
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
	defaultEngine := defaultEngineBin()

	devAuthDefault := appEnv == "development" || appEnv == "test"
	sandboxTTLMin := getInt("SANDBOX_TTL_MINUTES", 24*60)
	if sandboxTTLMin <= 0 {
		sandboxTTLMin = 24 * 60
	}

	// Canonical MEDIA_HMAC_SECRET vs legacy HMAC_SECRET: reject conflicting values.
	mediaHMAC := get("MEDIA_HMAC_SECRET", "")
	legacyHMAC := get("HMAC_SECRET", "")
	if mediaHMAC != "" && legacyHMAC != "" && mediaHMAC != legacyHMAC {
		return Config{}, errors.New("conflicting MEDIA_HMAC_SECRET and HMAC_SECRET: both are set with different values")
	}
	hmacSecret := mediaHMAC
	if hmacSecret == "" {
		hmacSecret = legacyHMAC
	}

	cfg := Config{
		AppEnv:                   appEnv,
		PublicListenAddr:         get("PUBLIC_LISTEN_ADDR", "127.0.0.1:8090"),
		OpsListenAddr:            get("OPS_LISTEN_ADDR", "127.0.0.1:18092"),
		DataDir:                  get("DATA_DIR", "./data"),
		WebDistDir:               get("WEB_DIST_DIR", defaultWebDistDir()),
		SamplesDir:               get("SAMPLES_DIR", ""),
		EngineBin:                get("ENGINE_BIN", defaultEngine),
		EngineInteractiveWorkers: getIntFirst(2, "ENGINE_INTERACTIVE_WORKERS", "ENGINE_FAST_WORKERS"),
		EngineHeavyWorkers:       getInt("ENGINE_HEAVY_WORKERS", 1),
		OpenAIBaseURL:            strings.TrimRight(get("OPENAI_BASE_URL", "https://api.openai.com/v1"), "/"),
		OpenAIAPIKey:             get("OPENAI_API_KEY", ""),
		VLMModel:                 get("VLM_MODEL", "gpt-5.4"),
		FastModel:                get("FAST_MODEL", "gpt-5.4-mini"),
		DevAuthEnabled:           getBool("DEV_AUTH_ENABLED", devAuthDefault),
		AdminEmail:               strings.ToLower(get("ADMIN_EMAIL", "")),
		AdminPassword:            get("ADMIN_PASSWORD", ""),
		AdminTenantID:            get("ADMIN_TENANT_ID", "ten_default"),
		CORSAllowedOrigin:        get("CORS_ALLOWED_ORIGIN", ""),
		HMACSecret:               hmacSecret,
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

	if c.AppEnv == "staging" && c.DevAuthEnabled {
		return errors.New("fail-closed: DEV_AUTH_ENABLED must be false in staging")
	}
	if c.AppEnv == "production" {
		if c.DevAuthEnabled {
			return errors.New("fail-closed: DEV_AUTH_ENABLED must be false in production")
		}
		if c.UseFakeEngine {
			return errors.New("fail-closed: USE_FAKE_ENGINE must be false in production")
		}
		if u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("fail-closed: OPENAI_BASE_URL must use https for non-loopback host %q in production", u.Hostname())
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

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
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
	weak := []string{
		"dev-only",
		"replace-in-production",
		"changeme",
		"example",
		"default",
		"secret",
		"password",
		"dev-secret",
		"12345678",
	}
	for _, w := range weak {
		if strings.Contains(lower, w) {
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
