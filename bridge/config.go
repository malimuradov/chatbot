package main

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultAPIBaseURL = "https://vibecode.bitrix24.tech"
	defaultChatbotURL = "http://127.0.0.1:8080"
	defaultCatalogURL = "http://127.0.0.1:18090"
	defaultLearnDir   = "learn"
	defaultBotCode    = "chatbot_bridge"
	defaultBotName    = "Chatbot"
	defaultStatePath  = "bot-state.json"

	defaultPollInterval = 3 * time.Second
	minPollInterval     = 2 * time.Second
	maxPollInterval     = 5 * time.Second
)

// Config holds every runtime setting of the bridge. All values come from the
// environment (optionally seeded from .env); nothing is hard-coded except the
// defaults above.
type Config struct {
	APIKey       string
	APIBaseURL   string
	ChatbotURL   string
	CatalogURL   string
	LearnDir     string
	BotCode      string
	BotName      string
	BotType      string
	BotID        int64
	StatePath    string
	PollInterval time.Duration
}

// LoadConfig reads and validates the environment.
func LoadConfig() (Config, error) {
	cfg := Config{
		APIKey:       strings.TrimSpace(os.Getenv("VIBE_API_KEY")),
		APIBaseURL:   strings.TrimSpace(os.Getenv("VIBE_API_BASE_URL")),
		ChatbotURL:   strings.TrimSpace(os.Getenv("CHATBOT_URL")),
		CatalogURL:   strings.TrimSpace(os.Getenv("CATALOG_URL")),
		LearnDir:     strings.TrimSpace(os.Getenv("LEARN_DIR")),
		BotCode:      strings.TrimSpace(os.Getenv("VIBE_BOT_CODE")),
		BotName:      strings.TrimSpace(os.Getenv("VIBE_BOT_NAME")),
		BotType:      strings.TrimSpace(os.Getenv("VIBE_BOT_TYPE")),
		StatePath:    strings.TrimSpace(os.Getenv("VIBE_STATE_PATH")),
		PollInterval: defaultPollInterval,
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
	if cfg.StatePath == "" {
		cfg.StatePath = defaultStatePath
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
