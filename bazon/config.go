package bazon

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Mode is the global write switch.
type Mode string

const (
	// ModeReadOnly forbids every write and critical call (the default).
	ModeReadOnly Mode = "readonly"
	// ModeReadWrite allows writes only for additional gates.
	ModeReadWrite Mode = "readwrite"
)

const (
	defaultTimeout    = 15 * time.Second
	defaultMaxRecords = 5
	maxContextRecords = 20
)

// Config is read from the environment. The token is only ever kept in memory
// and is never logged.
type Config struct {
	Token             string
	BaseURL           string
	Mode              Mode
	WriteChats        map[string]struct{}
	CriticalEnabled   bool
	MaxContextRecords int
	Timeout           time.Duration
}

// Enabled reports whether a token is configured. Without a token the connector
// is disabled and makes no calls.
func (c Config) Enabled() bool { return strings.TrimSpace(c.Token) != "" }

// LoadConfig reads the Bazon settings from the process environment.
func LoadConfig() (Config, error) {
	return LoadConfigFrom(os.Getenv)
}

// LoadConfigFrom reads the Bazon settings through getenv (useful in tests).
func LoadConfigFrom(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		Token:             strings.TrimSpace(getenv("BAZON_TOKEN")),
		BaseURL:           strings.TrimSpace(getenv("BAZON_BASE_URL")),
		Mode:              ModeReadOnly,
		WriteChats:        make(map[string]struct{}),
		MaxContextRecords: defaultMaxRecords,
		Timeout:           defaultTimeout,
	}

	if cfg.BaseURL != "" {
		u, err := parseConfiguredBaseURL(cfg.BaseURL)
		if err != nil {
			return Config{}, err
		}
		cfg.BaseURL = u.String()
	} else if cfg.Enabled() {
		return Config{}, fmt.Errorf("%w: укажите %s (или не задавайте BAZON_TOKEN, чтобы отключить Bazon)", ErrMissingBaseURL, DefaultBaseURL)
	}

	rawMode := strings.ToLower(strings.TrimSpace(getenv("BAZON_MODE")))
	if rawMode != "" {
		switch Mode(rawMode) {
		case ModeReadOnly, ModeReadWrite:
			cfg.Mode = Mode(rawMode)
		default:
			return Config{}, fmt.Errorf("BAZON_MODE must be readonly or readwrite, got %q", rawMode)
		}
	}

	for _, part := range strings.FieldsFunc(getenv("BAZON_WRITE_CHATS"), func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		chat := strings.TrimSpace(part)
		if chat != "" {
			cfg.WriteChats[chat] = struct{}{}
		}
	}

	if raw := strings.TrimSpace(getenv("BAZON_CRITICAL_ENABLED")); raw != "" {
		v, err := parseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("BAZON_CRITICAL_ENABLED: %w", err)
		}
		cfg.CriticalEnabled = v
	}

	if raw := strings.TrimSpace(getenv("BAZON_CONTEXT_RECORDS")); raw != "" {
		var n int
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n < 1 || n > maxContextRecords {
			return Config{}, fmt.Errorf("BAZON_CONTEXT_RECORDS must be an integer 1..%d", maxContextRecords)
		}
		cfg.MaxContextRecords = n
	}
	return cfg, nil
}

func parseBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, errors.New("expected true/false")
	}
}
