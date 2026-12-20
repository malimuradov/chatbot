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
	defaultAPIBaseURL = "https://vibecode.bitrix24.tech"
	defaultChatbotURL = "http://127.0.0.1:8080"
	// Локальный сервис-каталог отключён по умолчанию: подбор и наличие идут
	// через Bazon. CATALOG_URL можно явно задать, если каталог нужен снова.
	defaultCatalogURL     = "off"
	defaultLearnDir       = "learn"
	defaultBotCode        = "chatbot_bridge"
	defaultBotName        = "Chatbot"
	defaultStatePath      = "bot-state.json"
	defaultRulesPath      = "rules/rules.json"
	defaultBotRulesPath   = "rules/bot_rules.json"
	defaultStandardPath   = "rules/standard_replies.json"
	defaultPhotoMaxBytes  = 8 << 20
	minPhotoMaxBytes      = 64 << 10
	maxPhotoMaxBytes      = 28 << 20
	defaultPhotoBatch     = 9
	minPhotoBatch         = 1
	maxPhotoBatch         = 10
	defaultDialogDataDir  = "data"
	defaultReplyDelay     = 15 * time.Second
	defaultSendGap        = 2 * time.Second
	defaultChatbotTimeout = 150 * time.Second
	minChatbotTimeoutS    = 5
	maxChatbotTimeoutS    = 900
	defaultAdminAddr      = "127.0.0.1:18096"
	minAdminTokenLen      = 16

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
	StandardPath  string
	AdminDialogID string
	AdminTestMode bool
	Bazon         bazon.Config
	DB            dbapi.Config

	ReplyDelay      time.Duration
	SendGap         time.Duration
	ChatbotTimeout  time.Duration
	DialogDataDir   string
	AdminListenAddr string
	AdminToken      string
	EventDebug      bool
	DBContextPath   string

	AvitoDialogs       []string
	AvitoResolverURL   string
	AvitoResolverToken string
	PhotoMaxBytes      int64
	PhotoBatchSize     int
	// PhotoRequestWords / PhotoAllWords / PhotoMoreWords configure the
	// deterministic detection of photo requests; empty means built-in defaults.
	PhotoRequestWords []string
	PhotoAllWords     []string
	PhotoMoreWords    []string
	// PhotoAllowedHosts is the explicit photo download host allowlist. Empty
	// means no host may be downloaded (fail closed).
	PhotoAllowedHosts []string
	// PhotoAllowedPathPrefixes optionally restricts photo URL paths to the
	// supplied prefixes (for example /pub/c1884/productphoto/).
	PhotoAllowedPathPrefixes []string
}

// defaultPhotoPathPrefixes are the concrete photo URL prefixes supplied from
// the Bazon payloads. They are enforced unless overridden explicitly.
var defaultPhotoPathPrefixes = []string{
	"/pub/c1884/productphoto/",
	"/pub/c1884/referencevalueimage/",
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
		StandardPath:  strings.TrimSpace(os.Getenv("STANDARD_REPLIES_PATH")),
		AdminDialogID: strings.TrimSpace(os.Getenv("ADMIN_DIALOG_ID")),

		ReplyDelay:      defaultReplyDelay,
		SendGap:         defaultSendGap,
		ChatbotTimeout:  defaultChatbotTimeout,
		DialogDataDir:   strings.TrimSpace(os.Getenv("DIALOG_DATA_DIR")),
		AdminListenAddr: strings.TrimSpace(os.Getenv("ADMIN_LISTEN_ADDR")),
		AdminToken:      strings.TrimSpace(os.Getenv("ADMIN_TOKEN")),
		EventDebug:      true,
		DBContextPath:   strings.TrimSpace(os.Getenv("DB_CONTEXT_PATH")),

		AvitoResolverURL:         strings.TrimSpace(os.Getenv("AVITO_RESOLVER_URL")),
		AvitoResolverToken:       strings.TrimSpace(os.Getenv("AVITO_RESOLVER_TOKEN")),
		PhotoMaxBytes:            defaultPhotoMaxBytes,
		PhotoBatchSize:           defaultPhotoBatch,
		PhotoAllowedPathPrefixes: append([]string(nil), defaultPhotoPathPrefixes...),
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
	if cfg.StandardPath == "" {
		cfg.StandardPath = defaultStandardPath
	}
	if learnDisabled(cfg.StandardPath) {
		cfg.StandardPath = ""
	}
	avitoDialogs, err := parseDialogPatterns(os.Getenv("AVITO_DIALOGS"))
	if err != nil {
		return Config{}, fmt.Errorf("AVITO_DIALOGS: %w", err)
	}
	cfg.AvitoDialogs = avitoDialogs
	if raw := strings.TrimSpace(os.Getenv("PHOTO_MAX_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < minPhotoMaxBytes || n > maxPhotoMaxBytes {
			return Config{}, fmt.Errorf("PHOTO_MAX_BYTES must be an integer between %d and %d", minPhotoMaxBytes, maxPhotoMaxBytes)
		}
		cfg.PhotoMaxBytes = n
	}
	if raw := strings.TrimSpace(os.Getenv("PHOTO_BATCH_SIZE")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < minPhotoBatch || n > maxPhotoBatch {
			return Config{}, fmt.Errorf("PHOTO_BATCH_SIZE must be an integer between %d and %d", minPhotoBatch, maxPhotoBatch)
		}
		cfg.PhotoBatchSize = n
	}
	cfg.PhotoRequestWords = parseCueList(os.Getenv("PHOTO_REQUEST_WORDS"))
	cfg.PhotoAllWords = parseCueList(os.Getenv("PHOTO_ALL_WORDS"))
	cfg.PhotoMoreWords = parseCueList(os.Getenv("PHOTO_MORE_WORDS"))
	if len(cfg.PhotoRequestWords) == 0 {
		cfg.PhotoRequestWords = append([]string(nil), defaultPhotoRequestWords...)
	}
	if len(cfg.PhotoAllWords) == 0 {
		cfg.PhotoAllWords = append([]string(nil), defaultPhotoAllWords...)
	}
	if len(cfg.PhotoMoreWords) == 0 {
		cfg.PhotoMoreWords = append([]string(nil), defaultPhotoMoreWords...)
	}
	allowedHosts, err := parseAllowedPhotoHosts(os.Getenv("PHOTO_ALLOWED_HOSTS"))
	if err != nil {
		return Config{}, fmt.Errorf("PHOTO_ALLOWED_HOSTS: %w", err)
	}
	cfg.PhotoAllowedHosts = allowedHosts
	if raw := strings.TrimSpace(os.Getenv("PHOTO_ALLOWED_PATH_PREFIXES")); raw != "" {
		prefixes, err := parsePhotoPathPrefixes(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PHOTO_ALLOWED_PATH_PREFIXES: %w", err)
		}
		cfg.PhotoAllowedPathPrefixes = prefixes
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
	if cfg.AvitoResolverURL != "" {
		u, err := url.Parse(cfg.AvitoResolverURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return Config{}, fmt.Errorf("AVITO_RESOLVER_URL must be an absolute http(s) URL without credentials, query or fragment")
		}
	}
	if cfg.AdminToken == "" {
		return Config{}, fmt.Errorf("ADMIN_TOKEN is required for the admin panel")
	}
	if len(cfg.AdminToken) < minAdminTokenLen {
		return Config{}, fmt.Errorf("ADMIN_TOKEN must be at least %d characters", minAdminTokenLen)
	}
	if raw := strings.TrimSpace(os.Getenv("ADMIN_TEST_MODE")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
			cfg.AdminTestMode = true
		case "0", "false", "no", "off":
			cfg.AdminTestMode = false
		default:
			return Config{}, fmt.Errorf("ADMIN_TEST_MODE must be true/false")
		}
	}
	if cfg.AdminTestMode && cfg.AdminDialogID == "" {
		return Config{}, fmt.Errorf("ADMIN_DIALOG_ID is required when ADMIN_TEST_MODE is enabled")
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
	if raw := strings.TrimSpace(os.Getenv("CHATBOT_TIMEOUT_S")); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < minChatbotTimeoutS || secs > maxChatbotTimeoutS {
			return Config{}, fmt.Errorf("CHATBOT_TIMEOUT_S must be an integer between %d and %d", minChatbotTimeoutS, maxChatbotTimeoutS)
		}
		cfg.ChatbotTimeout = time.Duration(secs) * time.Second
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

// parseDialogPatterns parses AVITO_DIALOGS: comma/space separated exact
// dialogIds or prefix patterns ending with a single "*". Patterns are matched
// only against the dialog id, never inferred from an undocumented payload field.
func parseDialogPatterns(raw string) ([]string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		if len(p) > 100 {
			return nil, fmt.Errorf("pattern %q is too long", p)
		}
		if strings.Contains(p, "*") && (!strings.HasSuffix(p, "*") || strings.Count(p, "*") != 1) {
			return nil, fmt.Errorf("pattern %q: * is allowed only as the final character", p)
		}
		if p == "*" {
			// Explicit opt-in to treat every dialog as Avito; allowed but
			// documented as unusual.
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out, nil
}

// learnDisabled reports a setting that switches a local component off.
func learnDisabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "none", "disabled", "0", "false", "no":
		return true
	}
	return false
}

// parseCueList splits comma/newline separated photo cue phrases. Phrases may
// contain spaces ("все фото"), so whitespace alone is not a separator.
func parseCueList(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		p = strings.Join(strings.Fields(strings.ToLower(p)), " ")
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func parseAllowedPhotoHosts(raw string) ([]string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		host := strings.ToLower(strings.TrimSpace(p))
		if host == "" {
			continue
		}
		if !validPhotoHost(host) {
			return nil, fmt.Errorf("invalid host %q", p)
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		out = append(out, host)
	}
	return out, nil
}

func validPhotoHost(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "/\\:@?#*[] \t\r\n") {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func parsePhotoPathPrefixes(raw string) ([]string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "?#\\*") {
			return nil, fmt.Errorf("path prefix %q must be an absolute path without wildcard, query or fragment", p)
		}
		for _, r := range p {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("path prefix %q must not contain control characters", p)
			}
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." || seg == "." {
				return nil, fmt.Errorf("path prefix %q must not contain dot segments", p)
			}
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one path prefix is required")
	}
	return out, nil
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
