package main

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"chatbot/bazon"
	"chatbot/bridge/internal/dbapi"
)

const (
	defaultAPIBaseURL    = "https://vibecode.bitrix24.tech"
	defaultChatbotURL    = "http://127.0.0.1:8080"
	defaultCatalogURL    = "http://127.0.0.1:18090"
	defaultLearnDir      = "learn"
	defaultBotCode       = "chatbot_bridge"
	defaultBotName       = "Chatbot"
	defaultStatePath     = "bot-state.json"
	defaultRulesPath     = "rules/rules.json"
	defaultBotRulesPath  = "rules/bot_rules.json"
	defaultDialogDataDir = "data"
	defaultReplyDelay    = 15 * time.Second
	defaultSendGap       = 2 * time.Second
	defaultAdminAddr     = "127.0.0.1:18096"
	minAdminTokenLen     = 16

	defaultPollInterval = 3 * time.Second
	minPollInterval     = 2 * time.Second
	maxPollInterval     = 5 * time.Second
)

// Config holds every runtime setting of the bridge. All values come from the
// environment (optionally seeded from .env); nothing is hard-coded except the
// defaults above.
type Config struct {
	APIKey        string
	APIBaseURL    string
	ChatbotURL    string
	CatalogURL    string
	LearnDir      string
	BotCode       string
	BotName       string
	BotType       string
	BotID         int64
	StatePath     string
	PollInterval  time.Duration
	RulesPath     string
	BotRulesPath  string
	AdminDialogID string
	Bazon         bazon.Config
	DB            dbapi.Config

	ReplyDelay      time.Duration
	SendGap         time.Duration
	DialogDataDir   string
	AdminListenAddr string
	AdminToken      string
	EventDebug      bool
	DBContextPath   string
}

// LoadConfig reads and validates the environment.
func LoadConfig() (Config, error) {
	cfg := Config{
		APIKey:        strings.TrimSpace(os.Getenv("VIBE_API_KEY")),
		APIBaseURL:    strings.TrimSpace(os.Getenv("VIBE_API_BASE_URL")),
		ChatbotURL:    strings.TrimSpace(os.Getenv("CHATBOT_URL")),
		CatalogURL:    strings.TrimSpace(os.Getenv("CATALOG_URL")),
		LearnDir:      strings.TrimSpace(os.Getenv("LEARN_DIR")),
		BotCode:       strings.TrimSpace(os.Getenv("VIBE_BOT_CODE")),
		BotName:       strings.TrimSpace(os.Getenv("VIBE_BOT_NAME")),
		BotType:       strings.TrimSpace(os.Getenv("VIBE_BOT_TYPE")),
		StatePath:     strings.TrimSpace(os.Getenv("VIBE_STATE_PATH")),
		PollInterval:  defaultPollInterval,
		RulesPath:     strings.TrimSpace(os.Getenv("RULES_PATH")),
		BotRulesPath:  strings.TrimSpace(os.Getenv("BOT_RULES_PATH")),
		AdminDialogID: strings.TrimSpace(os.Getenv("ADMIN_DIALOG_ID")),

		ReplyDelay:      defaultReplyDelay,
		SendGap:         defaultSendGap,
		DialogDataDir:   strings.TrimSpace(os.Getenv("DIALOG_DATA_DIR")),
		AdminListenAddr: strings.TrimSpace(os.Getenv("ADMIN_LISTEN_ADDR")),
		AdminToken:      strings.TrimSpace(os.Getenv("ADMIN_TOKEN")),
		EventDebug:      true,
		DBContextPath:   strings.TrimSpace(os.Getenv("DB_CONTEXT_PATH")),
	}

	if cfg.APIKey == "" {
		return Config{}, fmt.Errorf("VIBE_API_KEY is required")
	}
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = defaultAPIBaseURL
	}
	if cfg.ChatbotURL == "" {
		cfg.ChatbotURL = defaultChatbotURL
	}
	if cfg.CatalogURL == "" {
		cfg.CatalogURL = defaultCatalogURL
	}
	if cfg.LearnDir == "" {
		cfg.LearnDir = defaultLearnDir
	}
	if cfg.BotCode == "" {
		cfg.BotCode = defaultBotCode
	}
	if cfg.BotName == "" {
		cfg.BotName = defaultBotName
	}
	if cfg.BotType == "" {
		cfg.BotType = "bot"
	}
	switch cfg.BotType {
	case "bot", "personal", "supervisor", "openline":
	default:
		return Config{}, fmt.Errorf("VIBE_BOT_TYPE must be one of bot, personal, supervisor, openline")
	}
	if cfg.StatePath == "" {
		cfg.StatePath = defaultStatePath
	}
	if cfg.RulesPath == "" {
		cfg.RulesPath = defaultRulesPath
	}
	if cfg.BotRulesPath == "" {
		cfg.BotRulesPath = defaultBotRulesPath
	}
	bazonCfg, err := bazon.LoadConfigFrom(os.Getenv)
	if err != nil {
		return Config{}, fmt.Errorf("bazon config: %w", err)
	}
	cfg.Bazon = bazonCfg
	dbCfg, err := dbapi.LoadConfigFrom(os.Getenv)
	if err != nil {
		return Config{}, fmt.Errorf("db api config: %w", err)
	}
	cfg.DB = dbCfg

	if cfg.DialogDataDir == "" {
		cfg.DialogDataDir = defaultDialogDataDir
	}
	if cfg.AdminListenAddr == "" {
		cfg.AdminListenAddr = defaultAdminAddr
	}
	if err := ValidateAdminAddr(cfg.AdminListenAddr); err != nil {
		return Config{}, err
	}
	if cfg.AdminToken == "" {
		return Config{}, fmt.Errorf("ADMIN_TOKEN is required for the admin panel")
	}
	if len(cfg.AdminToken) < minAdminTokenLen {
		return Config{}, fmt.Errorf("ADMIN_TOKEN must be at least %d characters", minAdminTokenLen)
	}
	if raw := strings.TrimSpace(os.Getenv("REPLY_DELAY_S")); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < 0 || secs > 3600 {
			return Config{}, fmt.Errorf("REPLY_DELAY_S must be an integer between 0 and 3600")
		}
		cfg.ReplyDelay = time.Duration(secs) * time.Second
	}
	if raw := strings.TrimSpace(os.Getenv("SEND_GAP_S")); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < 0 || secs > 300 {
			return Config{}, fmt.Errorf("SEND_GAP_S must be an integer between 0 and 300")
		}
		cfg.SendGap = time.Duration(secs) * time.Second
	}
	if raw := strings.TrimSpace(os.Getenv("EVENT_DEBUG")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
			cfg.EventDebug = true
		case "0", "false", "no", "off":
			cfg.EventDebug = false
		default:
			return Config{}, fmt.Errorf("EVENT_DEBUG must be true/false")
		}
	}
	if cfg.DBContextPath != "" {
		if !strings.HasPrefix(cfg.DBContextPath, "/") || strings.HasPrefix(cfg.DBContextPath, "//") || strings.ContainsAny(cfg.DBContextPath, "?#\r\n") {
			return Config{}, fmt.Errorf("DB_CONTEXT_PATH must be an absolute path starting with a single /")
		}
	}
	if utf8.RuneCountInString(cfg.BotName) > 50 {
		return Config{}, fmt.Errorf("VIBE_BOT_NAME must be at most 50 characters")
	}

	if raw := strings.TrimSpace(os.Getenv("VIBE_BOT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return Config{}, fmt.Errorf("VIBE_BOT_ID must be a positive integer")
		}
		cfg.BotID = id
	}
	if raw := strings.TrimSpace(os.Getenv("VIBE_POLL_INTERVAL_SEC")); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("VIBE_POLL_INTERVAL_SEC must be an integer")
		}
		cfg.PollInterval = time.Duration(secs) * time.Second
	}
	cfg.PollInterval = clampDuration(cfg.PollInterval, minPollInterval, maxPollInterval)

	for name, raw := range map[string]string{
		"VIBE_API_BASE_URL": cfg.APIBaseURL,
		"CHATBOT_URL":       cfg.ChatbotURL,
	} {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return Config{}, fmt.Errorf("%s must be an absolute http(s) URL", name)
		}
	}
	// CATALOG_URL may be "off" to run without the catalog service.
	if !learnDisabled(cfg.CatalogURL) {
		u, err := url.Parse(cfg.CatalogURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return Config{}, fmt.Errorf("CATALOG_URL must be an absolute http(s) URL or \"off\"")
		}
	}
	if learnDisabled(cfg.LearnDir) {
		cfg.LearnDir = ""
	}
	return cfg, nil
}

// learnDisabled reports a setting that switches a local component off.
func learnDisabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "none", "disabled", "0", "false", "no":
		return true
	}
	return false
}

func clampDuration(v, min, max time.Duration) time.Duration {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}
