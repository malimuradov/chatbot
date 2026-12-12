// Package config loads the bot runtime configuration.
//
// The bundle is the product contract; this file only holds deployment knobs
// (listen address, stores, providers, limits). Secrets are never stored here:
// the configuration names environment variables, and the runtime reads their
// values from the process environment.
//
// The YAML reader is intentionally small: mappings, scalar sequences, and
// scalars are enough for deployment files. It rejects anchors, aliases, block
// scalars, and sequences of mappings so an unsupported file fails loudly
// instead of being misread.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config is the validated bot runtime configuration.
type Config struct {
	Server     ServerConfig     `json:"server"`
	Bundle     BundleConfig     `json:"bundle"`
	LLM        LLMConfig        `json:"llm"`
	Embeddings EmbeddingsConfig `json:"embeddings"`
	Sessions   SessionsConfig   `json:"sessions"`
	Cache      CacheConfig      `json:"cache"`
	RateLimit  RateLimitConfig  `json:"ratelimit"`
	Logging    LoggingConfig    `json:"logging"`
}

type ServerConfig struct {
	Addr           string `json:"addr"`
	ReadTimeoutMS  int    `json:"read_timeout_ms"`
	WriteTimeoutMS int    `json:"write_timeout_ms"`
	IdleTimeoutMS  int    `json:"idle_timeout_ms"`
	MaxBodyBytes   int    `json:"max_body_bytes"`
}

type BundleConfig struct {
	Path   string `json:"path"`
	Verify bool   `json:"verify"`
}

type LLMConfig struct {
	// Provider is "auto", "openai_compatible", or "mock". auto uses the
	// OpenAI-compatible client when the configured base URL env var is set,
	// and the deterministic mock otherwise (development only).
	Provider   string `json:"provider"`
	BaseURLEnv string `json:"base_url_env"`
	APIKeyEnv  string `json:"api_key_env"`
}

type EmbeddingsConfig struct {
	// Provider is "auto", "mock", "openai_compatible", or "exec".
	Provider   string     `json:"provider"`
	BaseURLEnv string     `json:"base_url_env"`
	APIKeyEnv  string     `json:"api_key_env"`
	TimeoutMS  int        `json:"timeout_ms"`
	MaxRetries int        `json:"max_retries"`
	Exec       ExecConfig `json:"exec"`
}

// ExecConfig describes an optional local embedding plugin. The process is
// started per query, receives one JSON object on stdin, and must write one JSON
// object with an "embedding" array on stdout.
type ExecConfig struct {
	Command   []string `json:"command"`
	TimeoutMS int      `json:"timeout_ms"`
}

type SessionsConfig struct {
	// Store is "memory" or "redis".
	Store      string      `json:"store"`
	TTLS       int         `json:"ttl_s"`
	MaxEntries int         `json:"max_entries"`
	Redis      RedisConfig `json:"redis"`
}

type RedisConfig struct {
	Addr          string `json:"addr"`
	DB            int    `json:"db"`
	PasswordEnv   string `json:"password_env"`
	Prefix        string `json:"prefix"`
	DialTimeoutMS int    `json:"dial_timeout_ms"`
	IOTimeoutMS   int    `json:"io_timeout_ms"`
}

type CacheConfig struct {
	// Enabled is the master switch; the bundle controls TTLs, thresholds, and
	// per-cache switches.
	Enabled bool `json:"enabled"`
}

type RateLimitConfig struct {
	Enabled    bool    `json:"enabled"`
	PerUserRPS float64 `json:"per_user_rps"`
	Burst      int     `json:"burst"`
	MaxUsers   int     `json:"max_users"`
}

type LoggingConfig struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Default returns the documented defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:           ":8080",
			ReadTimeoutMS:  15000,
			WriteTimeoutMS: 60000,
			IdleTimeoutMS:  60000,
			MaxBodyBytes:   1 << 20,
		},
		Bundle: BundleConfig{Path: "build/bundle.reab", Verify: true},
		LLM: LLMConfig{
			Provider:   "openai_compatible",
			BaseURLEnv: "LLM_BASE_URL",
			APIKeyEnv:  "LLM_API_KEY",
		},
		Embeddings: EmbeddingsConfig{
			Provider:   "auto",
			BaseURLEnv: "EMBEDDINGS_BASE_URL",
			APIKeyEnv:  "EMBEDDINGS_API_KEY",
			TimeoutMS:  10000,
			MaxRetries: 2,
			Exec:       ExecConfig{TimeoutMS: 10000},
		},
		Sessions: SessionsConfig{
			Store:      "memory",
			TTLS:       3600,
			MaxEntries: 50000,
			Redis: RedisConfig{
				Addr:          "127.0.0.1:6379",
				DB:            0,
				PasswordEnv:   "REDIS_PASSWORD",
				Prefix:        "chatbot:session:",
				DialTimeoutMS: 2000,
				IOTimeoutMS:   2000,
			},
		},
		Cache:     CacheConfig{Enabled: true},
		RateLimit: RateLimitConfig{Enabled: true, PerUserRPS: 2, Burst: 6, MaxUsers: 100000},
		Logging:   LoggingConfig{Level: "info", Format: "json"},
	}
}

// LoadFile reads path (when non-empty), applies environment overrides, and
// validates. env may be nil to use the process environment.
func LoadFile(path string, env map[string]string) (*Config, error) {
	cfg := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		root, err := parseYAML(data)
		if err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
		if err := apply(cfg, root); err != nil {
			return nil, fmt.Errorf("config %s: %w", path, err)
		}
	}
	if err := applyEnv(cfg, env); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Load parses YAML bytes and applies env overrides. name is used in errors.
func Load(name string, data []byte, env map[string]string) (*Config, error) {
	cfg := Default()
	root, err := parseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", name, err)
	}
	if err := apply(cfg, root); err != nil {
		return nil, fmt.Errorf("config %s: %w", name, err)
	}
	if err := applyEnv(cfg, env); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func apply(cfg *Config, root map[string]any) error {
	var err error
	if m, ok, e := section(root, "server"); e != nil {
		return e
	} else if ok {
		if cfg.Server.Addr, err = getString(m, "addr", cfg.Server.Addr, "server"); err != nil {
			return err
		}
		if cfg.Server.ReadTimeoutMS, err = getInt(m, "read_timeout_ms", cfg.Server.ReadTimeoutMS, "server"); err != nil {
			return err
		}
		if cfg.Server.WriteTimeoutMS, err = getInt(m, "write_timeout_ms", cfg.Server.WriteTimeoutMS, "server"); err != nil {
			return err
		}
		if cfg.Server.IdleTimeoutMS, err = getInt(m, "idle_timeout_ms", cfg.Server.IdleTimeoutMS, "server"); err != nil {
			return err
		}
		if cfg.Server.MaxBodyBytes, err = getInt(m, "max_body_bytes", cfg.Server.MaxBodyBytes, "server"); err != nil {
			return err
		}
	}
	if m, ok, e := section(root, "bundle"); e != nil {
		return e
	} else if ok {
		if cfg.Bundle.Path, err = getString(m, "path", cfg.Bundle.Path, "bundle"); err != nil {
			return err
		}
		if cfg.Bundle.Verify, err = getBool(m, "verify", cfg.Bundle.Verify, "bundle"); err != nil {
			return err
		}
	}
	if m, ok, e := section(root, "llm"); e != nil {
		return e
	} else if ok {
		if cfg.LLM.Provider, err = getString(m, "provider", cfg.LLM.Provider, "llm"); err != nil {
			return err
		}
		if cfg.LLM.BaseURLEnv, err = getString(m, "base_url_env", cfg.LLM.BaseURLEnv, "llm"); err != nil {
			return err
		}
		if cfg.LLM.APIKeyEnv, err = getString(m, "api_key_env", cfg.LLM.APIKeyEnv, "llm"); err != nil {
			return err
		}
	}
	if m, ok, e := section(root, "embeddings"); e != nil {
		return e
	} else if ok {
		if cfg.Embeddings.Provider, err = getString(m, "provider", cfg.Embeddings.Provider, "embeddings"); err != nil {
			return err
		}
		if cfg.Embeddings.BaseURLEnv, err = getString(m, "base_url_env", cfg.Embeddings.BaseURLEnv, "embeddings"); err != nil {
			return err
		}
		if cfg.Embeddings.APIKeyEnv, err = getString(m, "api_key_env", cfg.Embeddings.APIKeyEnv, "embeddings"); err != nil {
			return err
		}
		if cfg.Embeddings.TimeoutMS, err = getInt(m, "timeout_ms", cfg.Embeddings.TimeoutMS, "embeddings"); err != nil {
			return err
		}
		if cfg.Embeddings.MaxRetries, err = getInt(m, "max_retries", cfg.Embeddings.MaxRetries, "embeddings"); err != nil {
			return err
		}
		if em, ok, e := section(m, "exec"); e != nil {
			return e
		} else if ok {
			if cfg.Embeddings.Exec.Command, err = getStringList(em, "command", cfg.Embeddings.Exec.Command, "embeddings.exec"); err != nil {
				return err
			}
			if cfg.Embeddings.Exec.TimeoutMS, err = getInt(em, "timeout_ms", cfg.Embeddings.Exec.TimeoutMS, "embeddings.exec"); err != nil {
				return err
			}
		}
	}
	if m, ok, e := section(root, "sessions"); e != nil {
		return e
	} else if ok {
		if cfg.Sessions.Store, err = getString(m, "store", cfg.Sessions.Store, "sessions"); err != nil {
			return err
		}
		if cfg.Sessions.TTLS, err = getInt(m, "ttl_s", cfg.Sessions.TTLS, "sessions"); err != nil {
			return err
		}
		if cfg.Sessions.MaxEntries, err = getInt(m, "max_entries", cfg.Sessions.MaxEntries, "sessions"); err != nil {
			return err
		}
		if rm, ok, e := section(m, "redis"); e != nil {
			return e
		} else if ok {
			if cfg.Sessions.Redis.Addr, err = getString(rm, "addr", cfg.Sessions.Redis.Addr, "sessions.redis"); err != nil {
				return err
			}
			if cfg.Sessions.Redis.DB, err = getInt(rm, "db", cfg.Sessions.Redis.DB, "sessions.redis"); err != nil {
				return err
			}
			if cfg.Sessions.Redis.PasswordEnv, err = getString(rm, "password_env", cfg.Sessions.Redis.PasswordEnv, "sessions.redis"); err != nil {
				return err
			}
			if cfg.Sessions.Redis.Prefix, err = getString(rm, "prefix", cfg.Sessions.Redis.Prefix, "sessions.redis"); err != nil {
				return err
			}
			if cfg.Sessions.Redis.DialTimeoutMS, err = getInt(rm, "dial_timeout_ms", cfg.Sessions.Redis.DialTimeoutMS, "sessions.redis"); err != nil {
				return err
			}
			if cfg.Sessions.Redis.IOTimeoutMS, err = getInt(rm, "io_timeout_ms", cfg.Sessions.Redis.IOTimeoutMS, "sessions.redis"); err != nil {
				return err
			}
		}
	}
	if m, ok, e := section(root, "cache"); e != nil {
		return e
	} else if ok {
		if cfg.Cache.Enabled, err = getBool(m, "enabled", cfg.Cache.Enabled, "cache"); err != nil {
			return err
		}
	}
	if m, ok, e := section(root, "ratelimit"); e != nil {
		return e
	} else if ok {
		if cfg.RateLimit.Enabled, err = getBool(m, "enabled", cfg.RateLimit.Enabled, "ratelimit"); err != nil {
			return err
		}
		if cfg.RateLimit.PerUserRPS, err = getFloat(m, "per_user_rps", cfg.RateLimit.PerUserRPS, "ratelimit"); err != nil {
			return err
		}
		if cfg.RateLimit.Burst, err = getInt(m, "burst", cfg.RateLimit.Burst, "ratelimit"); err != nil {
			return err
		}
		if cfg.RateLimit.MaxUsers, err = getInt(m, "max_users", cfg.RateLimit.MaxUsers, "ratelimit"); err != nil {
			return err
		}
	}
	if m, ok, e := section(root, "logging"); e != nil {
		return e
	} else if ok {
		if cfg.Logging.Level, err = getString(m, "level", cfg.Logging.Level, "logging"); err != nil {
			return err
		}
		if cfg.Logging.Format, err = getString(m, "format", cfg.Logging.Format, "logging"); err != nil {
			return err
		}
	}
	return nil
}

func applyEnv(cfg *Config, env map[string]string) error {
	lookup := newEnvLookup(env)
	var err error
	setStr := func(dst *string, key string) {
		if err != nil {
			return
		}
		if v, ok := lookup.get(key); ok && v != "" {
			*dst = v
		}
	}
	setInt := func(dst *int, key string) {
		if err != nil {
			return
		}
		if v, ok := lookup.get(key); ok && v != "" {
			n, e := strconv.Atoi(v)
			if e != nil {
				err = fmt.Errorf("%s: expected integer, got %q", key, v)
				return
			}
			*dst = n
		}
	}
	setFloat := func(dst *float64, key string) {
		if err != nil {
			return
		}
		if v, ok := lookup.get(key); ok && v != "" {
			f, e := strconv.ParseFloat(v, 64)
			if e != nil {
				err = fmt.Errorf("%s: expected number, got %q", key, v)
				return
			}
			*dst = f
		}
	}
	setBool := func(dst *bool, key string) {
		if err != nil {
			return
		}
		if v, ok := lookup.get(key); ok && v != "" {
			b, e := parseBool(v)
			if e != nil {
				err = fmt.Errorf("%s: %v", key, e)
				return
			}
			*dst = b
		}
	}
	setStr(&cfg.Server.Addr, "BOT_HTTP_ADDR")
	setStr(&cfg.Bundle.Path, "BOT_BUNDLE_PATH")
	setBool(&cfg.Bundle.Verify, "BOT_BUNDLE_VERIFY")
	setStr(&cfg.LLM.Provider, "BOT_LLM_PROVIDER")
	setStr(&cfg.LLM.BaseURLEnv, "BOT_LLM_BASE_URL_ENV")
	setStr(&cfg.LLM.APIKeyEnv, "BOT_LLM_API_KEY_ENV")
	setStr(&cfg.Embeddings.Provider, "BOT_EMBEDDINGS_PROVIDER")
	setStr(&cfg.Embeddings.BaseURLEnv, "BOT_EMBEDDINGS_BASE_URL_ENV")
	setStr(&cfg.Embeddings.APIKeyEnv, "BOT_EMBEDDINGS_API_KEY_ENV")
	setStr(&cfg.Sessions.Store, "BOT_SESSION_STORE")
	setInt(&cfg.Sessions.TTLS, "BOT_SESSION_TTL_S")
	setStr(&cfg.Sessions.Redis.Addr, "REDIS_ADDR")
	setInt(&cfg.Sessions.Redis.DB, "REDIS_DB")
	setBool(&cfg.Cache.Enabled, "BOT_CACHE_ENABLED")
	setBool(&cfg.RateLimit.Enabled, "BOT_RATE_LIMIT_ENABLED")
	setFloat(&cfg.RateLimit.PerUserRPS, "BOT_RATE_LIMIT_RPS")
	setInt(&cfg.RateLimit.Burst, "BOT_RATE_LIMIT_BURST")
	setStr(&cfg.Logging.Level, "BOT_LOG_LEVEL")
	setStr(&cfg.Logging.Format, "BOT_LOG_FORMAT")
	return err
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.Addr) == "" {
		return fmt.Errorf("server.addr must not be empty")
	}
	if c.Server.ReadTimeoutMS <= 0 || c.Server.WriteTimeoutMS <= 0 || c.Server.IdleTimeoutMS <= 0 {
		return fmt.Errorf("server timeouts must be positive")
	}
	if c.Server.MaxBodyBytes <= 0 {
		return fmt.Errorf("server.max_body_bytes must be positive")
	}
	if strings.TrimSpace(c.Bundle.Path) == "" {
		return fmt.Errorf("bundle.path must not be empty")
	}
	switch c.LLM.Provider {
	case "auto", "openai_compatible", "mock":
	default:
		return fmt.Errorf("llm.provider must be auto, openai_compatible, or mock (got %q)", c.LLM.Provider)
	}
	if c.LLM.BaseURLEnv == "" || c.LLM.APIKeyEnv == "" {
		return fmt.Errorf("llm.base_url_env and llm.api_key_env must not be empty")
	}
	switch c.Embeddings.Provider {
	case "auto", "mock", "openai_compatible", "exec":
	default:
		return fmt.Errorf("embeddings.provider must be auto, mock, openai_compatible, or exec (got %q)", c.Embeddings.Provider)
	}
	if c.Embeddings.TimeoutMS <= 0 || c.Embeddings.MaxRetries < 0 {
		return fmt.Errorf("embeddings timeout must be positive and max_retries non-negative")
	}
	if c.Embeddings.Provider == "exec" {
		if len(c.Embeddings.Exec.Command) == 0 {
			return fmt.Errorf("embeddings.provider=exec needs embeddings.exec.command")
		}
		if c.Embeddings.Exec.TimeoutMS <= 0 {
			return fmt.Errorf("embeddings.exec.timeout_ms must be positive")
		}
	}
	switch c.Sessions.Store {
	case "memory", "redis":
	default:
		return fmt.Errorf("sessions.store must be memory or redis (got %q)", c.Sessions.Store)
	}
	if c.Sessions.TTLS <= 0 {
		return fmt.Errorf("sessions.ttl_s must be positive")
	}
	if c.Sessions.MaxEntries <= 0 {
		return fmt.Errorf("sessions.max_entries must be positive")
	}
	if c.Sessions.Store == "redis" {
		if strings.TrimSpace(c.Sessions.Redis.Addr) == "" {
			return fmt.Errorf("sessions.redis.addr must not be empty")
		}
		if c.Sessions.Redis.Prefix == "" {
			return fmt.Errorf("sessions.redis.prefix must not be empty")
		}
		if c.Sessions.Redis.DialTimeoutMS <= 0 || c.Sessions.Redis.IOTimeoutMS <= 0 {
			return fmt.Errorf("sessions.redis timeouts must be positive")
		}
	}
	if c.RateLimit.Enabled {
		if c.RateLimit.PerUserRPS <= 0 {
			return fmt.Errorf("ratelimit.per_user_rps must be positive when enabled")
		}
		if c.RateLimit.Burst <= 0 {
			return fmt.Errorf("ratelimit.burst must be positive when enabled")
		}
		if c.RateLimit.MaxUsers <= 0 {
			return fmt.Errorf("ratelimit.max_users must be positive when enabled")
		}
	}
	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("logging.level must be debug, info, warn, or error (got %q)", c.Logging.Level)
	}
	if strings.ToLower(c.Logging.Format) != "json" {
		return fmt.Errorf("logging.format must be json (got %q)", c.Logging.Format)
	}
	return nil
}

type envLookup map[string]string

func newEnvLookup(env map[string]string) envLookup {
	out := envLookup{}
	if env == nil {
		for _, pair := range os.Environ() {
			if i := strings.IndexByte(pair, '='); i > 0 {
				out[pair[:i]] = pair[i+1:]
			}
		}
		return out
	}
	for k, v := range env {
		out[k] = v
	}
	return out
}

func (e envLookup) get(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func section(m map[string]any, key string) (map[string]any, bool, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return nil, false, nil
	}
	child, ok := v.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("%s: expected a mapping", key)
	}
	return child, true, nil
}

func getString(m map[string]any, key, def, where string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s.%s: expected a string", where, key)
	}
	return s, nil
}

func getStringList(m map[string]any, key string, def []string, where string) ([]string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s.%s: expected a list of strings", where, key)
	}
	out := make([]string, 0, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s.%s[%d]: expected a string", where, key, i)
		}
		out = append(out, s)
	}
	return out, nil
}

func getInt(m map[string]any, key string, def int, where string) (int, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	switch n := v.(type) {
	case int64:
		return int(n), nil
	case float64:
		if n != float64(int64(n)) {
			return 0, fmt.Errorf("%s.%s: expected an integer", where, key)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%s.%s: expected an integer", where, key)
	}
}

func getFloat(m map[string]any, key string, def float64, where string) (float64, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	switch n := v.(type) {
	case int64:
		return float64(n), nil
	case float64:
		return n, nil
	default:
		return 0, fmt.Errorf("%s.%s: expected a number", where, key)
	}
}

func getBool(m map[string]any, key string, def bool, where string) (bool, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%s.%s: expected true or false", where, key)
	}
	return b, nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("expected a boolean, got %q", s)
}
