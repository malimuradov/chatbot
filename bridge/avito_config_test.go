package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"chatbot/bazon"
)

func setCleanConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"VIBE_API_BASE_URL", "CHATBOT_URL", "CATALOG_URL", "LEARN_DIR",
		"VIBE_BOT_CODE", "VIBE_BOT_NAME", "VIBE_BOT_TYPE", "VIBE_BOT_ID",
		"VIBE_POLL_INTERVAL_SEC", "VIBE_STATE_PATH", "RULES_PATH", "BOT_RULES_PATH",
		"STANDARD_REPLIES_PATH", "ADMIN_DIALOG_ID", "ADMIN_TEST_MODE", "DIALOG_DATA_DIR", "ADMIN_LISTEN_ADDR",
		"DB_CONTEXT_PATH", "REPLY_DELAY_S", "SEND_GAP_S", "CHATBOT_TIMEOUT_S", "EVENT_DEBUG",
		"AVITO_DIALOGS", "AVITO_RESOLVER_URL", "AVITO_RESOLVER_TOKEN", "PHOTO_MAX_BYTES",
		"PHOTO_BATCH_SIZE", "PHOTO_REQUEST_WORDS", "PHOTO_ALL_WORDS", "PHOTO_MORE_WORDS",
		"PHOTO_ALLOWED_HOSTS", "PHOTO_ALLOWED_PATH_PREFIXES",
		"DB_MODE", "DB_API_URL", "DB_API_KEY",
		"BAZON_TOKEN", "BAZON_BASE_URL", "BAZON_MODE", "BAZON_WRITE_CHATS", "BAZON_CRITICAL_ENABLED", "BAZON_CONTEXT_RECORDS",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("VIBE_API_KEY", "k")
	t.Setenv("ADMIN_TOKEN", "test-admin-token-123456")
}

func TestLoadConfigAvitoDialogPatterns(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if len(cfg.AvitoDialogs) != 0 {
		t.Fatalf("AvitoDialogs default = %v, want empty", cfg.AvitoDialogs)
	}

	t.Setenv("AVITO_DIALOGS", "avito-1, avito-*,  avito-1 ")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with AVITO_DIALOGS: %v", err)
	}
	want := []string{"avito-1", "avito-*"}
	if !reflect.DeepEqual(cfg.AvitoDialogs, want) {
		t.Fatalf("AvitoDialogs = %v, want %v (deduplicated, trimmed)", cfg.AvitoDialogs, want)
	}

	t.Setenv("AVITO_DIALOGS", "*")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with '*' pattern: %v", err)
	}
	if !reflect.DeepEqual(cfg.AvitoDialogs, []string{"*"}) {
		t.Fatalf("AvitoDialogs = %v, want [*]", cfg.AvitoDialogs)
	}

	for _, raw := range []string{
		"avito-*x",               // star not final
		"*avito",                 // star not final
		"a*b*",                   // two stars
		"avito-**",               // two stars
		strings.Repeat("a", 101), // pattern too long
	} {
		t.Setenv("AVITO_DIALOGS", raw)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("AVITO_DIALOGS=%q accepted, want error", raw)
		}
	}
}

func TestLoadConfigAvitoResolverSettings(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.AvitoResolverURL != "" || cfg.AvitoResolverToken != "" {
		t.Fatalf("resolver defaults = %q/%q, want empty", cfg.AvitoResolverURL, cfg.AvitoResolverToken)
	}

	t.Setenv("AVITO_RESOLVER_URL", "https://resolver.example.test/api/find")
	t.Setenv("AVITO_RESOLVER_TOKEN", "resolver-secret-token")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with resolver: %v", err)
	}
	if cfg.AvitoResolverURL != "https://resolver.example.test/api/find" || cfg.AvitoResolverToken != "resolver-secret-token" {
		t.Fatalf("resolver config = %q/%q", cfg.AvitoResolverURL, cfg.AvitoResolverToken)
	}

	// The token alone is fine (used as a Bearer credential by the adapter).
	t.Setenv("AVITO_RESOLVER_URL", "")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with token only: %v", err)
	}
	if cfg.AvitoResolverURL != "" || cfg.AvitoResolverToken != "resolver-secret-token" {
		t.Fatalf("token-only config = %q/%q", cfg.AvitoResolverURL, cfg.AvitoResolverToken)
	}

	t.Setenv("AVITO_RESOLVER_TOKEN", "resolver-secret-token")
	for _, raw := range []string{
		"/relative/path",
		"ftp://resolver.example.test/api",
		"https://user:pass@resolver.example.test/api",
		"https://resolver.example.test/api?x=1",
		"https://resolver.example.test/api#frag",
		"not a url",
	} {
		t.Setenv("AVITO_RESOLVER_URL", raw)
		_, err := LoadConfig()
		if err == nil {
			t.Fatalf("AVITO_RESOLVER_URL=%q accepted, want error", raw)
		}
		if strings.Contains(err.Error(), "resolver-secret-token") {
			t.Fatalf("config error leaked resolver token: %v", err)
		}
	}
}

func TestLoadConfigPhotoMaxBytes(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.PhotoMaxBytes != defaultPhotoMaxBytes {
		t.Fatalf("PhotoMaxBytes default = %d, want %d", cfg.PhotoMaxBytes, defaultPhotoMaxBytes)
	}

	t.Setenv("PHOTO_MAX_BYTES", "65536")
	if cfg, err = LoadConfig(); err != nil || cfg.PhotoMaxBytes != minPhotoMaxBytes {
		t.Fatalf("PHOTO_MAX_BYTES min: cfg=%d err=%v", cfg.PhotoMaxBytes, err)
	}
	t.Setenv("PHOTO_MAX_BYTES", "29360128")
	if cfg, err = LoadConfig(); err != nil || cfg.PhotoMaxBytes != maxPhotoMaxBytes {
		t.Fatalf("PHOTO_MAX_BYTES max: cfg=%d err=%v", cfg.PhotoMaxBytes, err)
	}
	t.Setenv("PHOTO_MAX_BYTES", "1048576")
	if cfg, err = LoadConfig(); err != nil || cfg.PhotoMaxBytes != 1<<20 {
		t.Fatalf("PHOTO_MAX_BYTES custom: cfg=%d err=%v", cfg.PhotoMaxBytes, err)
	}

	for _, raw := range []string{"0", "-1", "65535", "29360129", "abc", "1.5"} {
		t.Setenv("PHOTO_MAX_BYTES", raw)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("PHOTO_MAX_BYTES=%q accepted, want error", raw)
		}
	}
}

func TestLoadConfigPhotoBatchSize(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.PhotoBatchSize != 9 || defaultPhotoBatch != 9 {
		t.Fatalf("PhotoBatchSize default = %d (defaultPhotoBatch=%d), want 9", cfg.PhotoBatchSize, defaultPhotoBatch)
	}

	for raw, want := range map[string]int{"1": 1, "2": 2, "9": 9, "10": 10} {
		t.Setenv("PHOTO_BATCH_SIZE", raw)
		cfg, err := LoadConfig()
		if err != nil || cfg.PhotoBatchSize != want {
			t.Fatalf("PHOTO_BATCH_SIZE=%s: cfg=%d err=%v, want %d", raw, cfg.PhotoBatchSize, err, want)
		}
	}
	for _, raw := range []string{"0", "-1", "11", "100", "abc", "1.5"} {
		t.Setenv("PHOTO_BATCH_SIZE", raw)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("PHOTO_BATCH_SIZE=%q accepted, want error", raw)
		}
	}
}

func TestLoadConfigPhotoCueLists(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if !reflect.DeepEqual(cfg.PhotoRequestWords, defaultPhotoRequestWords) ||
		!reflect.DeepEqual(cfg.PhotoAllWords, defaultPhotoAllWords) ||
		!reflect.DeepEqual(cfg.PhotoMoreWords, defaultPhotoMoreWords) {
		t.Fatalf("default photo cues = %v / %v / %v", cfg.PhotoRequestWords, cfg.PhotoAllWords, cfg.PhotoMoreWords)
	}
	if detectPhotoRequest("Покажи ВСЕ ФОТО", cfg.PhotoRequestWords, cfg.PhotoAllWords, cfg.PhotoMoreWords) != bazon.PhotoRequestAll {
		t.Fatal("default all-photo cue not detected")
	}
	if detectPhotoRequest("ещё фото, пожалуйста", cfg.PhotoRequestWords, cfg.PhotoAllWords, cfg.PhotoMoreWords) != bazon.PhotoRequestMore {
		t.Fatal("default more-photo cue not detected")
	}

	t.Setenv("PHOTO_REQUEST_WORDS", "снимок,  Фотка ; снимок\nфотография")
	t.Setenv("PHOTO_ALL_WORDS", "все снимки; ВСЕ  ФОТО,\nвсе фото")
	t.Setenv("PHOTO_MORE_WORDS", "еще снимки, ещё снимки \n следующие фото")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig custom cues: %v", err)
	}
	wantRequest := []string{"снимок", "фотка", "фотография"}
	wantAll := []string{"все снимки", "все фото"}
	wantMore := []string{"еще снимки", "ещё снимки", "следующие фото"}
	if !reflect.DeepEqual(cfg.PhotoRequestWords, wantRequest) ||
		!reflect.DeepEqual(cfg.PhotoAllWords, wantAll) ||
		!reflect.DeepEqual(cfg.PhotoMoreWords, wantMore) {
		t.Fatalf("custom photo cues = %v / %v / %v, want %v / %v / %v",
			cfg.PhotoRequestWords, cfg.PhotoAllWords, cfg.PhotoMoreWords, wantRequest, wantAll, wantMore)
	}
	// Configured lists replace the defaults: a default word is no longer a
	// photo request, while configured ones are detected; all vs more stay
	// separate modes.
	b := &Bridge{PhotoRequestWords: cfg.PhotoRequestWords, PhotoAllWords: cfg.PhotoAllWords, PhotoMoreWords: cfg.PhotoMoreWords}
	if b.photoRequestFor("покажи внешний вид") != bazon.PhotoRequestNone {
		t.Fatal("default cue still matched after custom list replaced it")
	}
	if got := b.photoRequestFor("пришли снимок"); got != bazon.PhotoRequestPreview {
		t.Fatalf("custom request cue = %q, want preview", got)
	}
	if got := b.photoRequestFor("нужны все снимки"); got != bazon.PhotoRequestAll {
		t.Fatalf("custom all cue = %q, want all", got)
	}
	if got := b.photoRequestFor("давай следующие фото"); got != bazon.PhotoRequestMore {
		t.Fatalf("custom more cue = %q, want more", got)
	}

	// Blank-only cue settings fall back to the built-in defaults.
	t.Setenv("PHOTO_REQUEST_WORDS", " , ; \n ")
	t.Setenv("PHOTO_ALL_WORDS", "")
	t.Setenv("PHOTO_MORE_WORDS", "")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig blank cues: %v", err)
	}
	if !reflect.DeepEqual(cfg.PhotoRequestWords, defaultPhotoRequestWords) ||
		!reflect.DeepEqual(cfg.PhotoAllWords, defaultPhotoAllWords) ||
		!reflect.DeepEqual(cfg.PhotoMoreWords, defaultPhotoMoreWords) {
		t.Fatal("blank cue settings did not fall back to defaults")
	}
}

func TestLoadConfigPhotoAllowedHostsAndPaths(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if len(cfg.PhotoAllowedHosts) != 0 {
		t.Fatalf("PhotoAllowedHosts default = %v, want empty (fail closed)", cfg.PhotoAllowedHosts)
	}
	wantPrefixes := []string{"/pub/c1884/productphoto/", "/pub/c1884/referencevalueimage/"}
	if !reflect.DeepEqual(cfg.PhotoAllowedPathPrefixes, wantPrefixes) {
		t.Fatalf("PhotoAllowedPathPrefixes default = %v, want %v", cfg.PhotoAllowedPathPrefixes, wantPrefixes)
	}

	t.Setenv("PHOTO_ALLOWED_HOSTS", " CDN.Baz-On.ru, cdn.baz-on.ru ; img.example.com ")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig hosts: %v", err)
	}
	if want := []string{"cdn.baz-on.ru", "img.example.com"}; !reflect.DeepEqual(cfg.PhotoAllowedHosts, want) {
		t.Fatalf("PhotoAllowedHosts = %v, want %v (lowercased, deduplicated)", cfg.PhotoAllowedHosts, want)
	}
	for _, raw := range []string{
		"*", "*.baz-on.ru", "https://cdn.baz-on.ru", "cdn.baz-on.ru/path",
		"cdn.baz-on.ru:443", "user@cdn.baz-on.ru", "-bad.example", "bad-.example",
		"bad..example", ".bad.example", "bad.example.", "bad_example.com",
		"пример.рф",
	} {
		t.Setenv("PHOTO_ALLOWED_HOSTS", raw)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("PHOTO_ALLOWED_HOSTS=%q accepted, want error", raw)
		}
	}

	t.Setenv("PHOTO_ALLOWED_HOSTS", "cdn.baz-on.ru")
	t.Setenv("PHOTO_ALLOWED_PATH_PREFIXES", "/pub/c1884/productphoto/, /custom/images/")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig path prefixes: %v", err)
	}
	if want := []string{"/pub/c1884/productphoto/", "/custom/images/"}; !reflect.DeepEqual(cfg.PhotoAllowedPathPrefixes, want) {
		t.Fatalf("PhotoAllowedPathPrefixes = %v, want %v", cfg.PhotoAllowedPathPrefixes, want)
	}
	for _, raw := range []string{
		"relative/path", "//host/path", "/path/*", "/path?x=1", "/path#frag",
		"/path\\dir", "/a/../b", "/./a", " , ; ", "https://cdn.baz-on.ru/path",
	} {
		t.Setenv("PHOTO_ALLOWED_PATH_PREFIXES", raw)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("PHOTO_ALLOWED_PATH_PREFIXES=%q accepted, want error", raw)
		}
	}
}

func TestDialogChannelRoutingUsesOnlyConfiguredPatterns(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		dialogID string
		want     string
	}{
		{"no patterns defaults to bitrix", nil, "chat-1", channelBitrix},
		{"exact match avito", []string{"avito-1"}, "avito-1", channelAvito},
		{"exact match only", []string{"avito-1"}, "avito-10", channelBitrix},
		{"exact trims dialog and pattern", []string{" avito-1 "}, " avito-1 ", channelAvito},
		{"prefix pattern matches", []string{"av-*"}, "av-123", channelAvito},
		{"prefix pattern matches bare prefix", []string{"av-*"}, "av-", channelAvito},
		{"prefix pattern is anchored at start", []string{"av-*"}, "xav-123", channelBitrix},
		{"star matches every dialog", []string{"*"}, "chat-1", channelAvito},
		{"blank patterns ignored", []string{"", "  "}, "chat-1", channelBitrix},
		{"multiple patterns", []string{"avito-1", "shop-*"}, "shop-42", channelAvito},
		{"later non-matching pattern", []string{"avito-1", "shop-*"}, "shop2-42", channelBitrix},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &Bridge{AvitoDialogs: tc.patterns}
			if got := b.dialogChannel(tc.dialogID); got != tc.want {
				t.Fatalf("dialogChannel(%q) = %q, want %q", tc.dialogID, got, tc.want)
			}
		})
	}
}

func TestEventContextMarksRoutedChannelAndMasksValues(t *testing.T) {
	masker := NewMasker("secret-token-value")
	ev := newTestEvent(7, 42, 1, 77, "avito-77", "Позвоните +7 999 123-45-67 или secret-token-value", false)
	ev.Data.Bot.Code = "bot-code"
	ev.Data.Bot.EventMode = "fetch"
	ev.Data.Chat.Name = "Avito chat"
	ev.RawData = json.RawMessage(`{
		"listing": {"ad_id": 123, "title": "PRIVATE-RAW-VALUE", "url": "https://evil.example/ad"},
		"message": {"params": {"item_id": "raw-item-1"}}
	}`)

	b := &Bridge{AvitoDialogs: []string{"avito-*"}}
	channel := b.dialogChannel(ev.Data.Chat.DialogID)
	if channel != channelAvito {
		t.Fatalf("routed channel = %q, want %q", channel, channelAvito)
	}

	ctx := extractRequestContextFor(ev, masker, channel)
	if ctx["channel"] != channelAvito {
		t.Fatalf("context channel = %v, want %q", ctx["channel"], channelAvito)
	}
	if ctx["dialog_id"] != "avito-77" || ctx["event_id"] != int64(7) || ctx["message_id"] != int64(77) {
		t.Fatalf("context identity fields = %+v", ctx)
	}
	text, _ := ctx["message_text"].(string)
	if text == "" || strings.Contains(text, "123-45-67") || strings.Contains(text, "secret-token-value") {
		t.Fatalf("message_text not masked: %q", text)
	}
	if !strings.Contains(text, "***") {
		t.Fatalf("message_text missing mask marker: %q", text)
	}
	// Only real payload fields are emitted; listing/ad/article/link fields are
	// not invented and their raw values never appear in the context.
	for _, invented := range []string{"listing_id", "ad_id", "article", "listing_url", "ad_url", "url", "link", "item_id"} {
		if _, ok := ctx[invented]; ok {
			t.Errorf("context invented field %q: %+v", invented, ctx)
		}
	}
	keys, ok := ctx["raw_data_keys"].([]string)
	if !ok {
		t.Fatalf("raw_data_keys = %T %v, want []string", ctx["raw_data_keys"], ctx["raw_data_keys"])
	}
	wantKeys := map[string]bool{"listing": false, "listing.ad_id": false, "listing.title": false, "listing.url": false, "message": false, "message.params": false, "message.params.item_id": false}
	for _, k := range keys {
		if _, want := wantKeys[k]; want {
			wantKeys[k] = true
		}
	}
	for k, seen := range wantKeys {
		if !seen {
			t.Errorf("raw_data_keys missing %q: %v", k, keys)
		}
	}
	for _, secret := range []string{"PRIVATE-RAW-VALUE", "evil.example", "raw-item-1"} {
		for _, k := range keys {
			if strings.Contains(k, secret) {
				t.Errorf("raw_data_keys leaked raw value %q: %v", secret, keys)
			}
		}
	}

	norm := normalizedEventForLogFor(ev, masker, channel)
	if norm["channel"] != channelAvito || norm["message_is_system"] != false || norm["bot_event_mode"] != "fetch" {
		t.Fatalf("normalized event fields = %+v", norm)
	}
	rawNorm, err := json.Marshal(norm)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"PRIVATE-RAW-VALUE", "evil.example", "raw-item-1", "123-45-67", "secret-token-value"} {
		if strings.Contains(string(rawNorm), secret) {
			t.Errorf("normalized event leaked %q: %s", secret, rawNorm)
		}
	}

	// A dialog outside AVITO_DIALOGS is routed to bitrix, not inferred from
	// any payload field.
	bitrixEv := newTestEvent(8, 42, 1, 78, "chat-77", "Здравствуйте", false)
	bitrixChannel := b.dialogChannel(bitrixEv.Data.Chat.DialogID)
	if bitrixChannel != channelBitrix {
		t.Fatalf("routed channel = %q, want %q", bitrixChannel, channelBitrix)
	}
	if got := extractRequestContextFor(bitrixEv, masker, bitrixChannel)["channel"]; got != channelBitrix {
		t.Fatalf("bitrix context channel = %v, want %q", got, channelBitrix)
	}
	if got := extractRequestContext(bitrixEv, masker)["channel"]; got != channelBitrix {
		t.Fatalf("default extractRequestContext channel = %v, want %q", got, channelBitrix)
	}
	if got := normalizedEventForLog(bitrixEv, masker)["channel"]; got != channelBitrix {
		t.Fatalf("default normalizedEventForLog channel = %v, want %q", got, channelBitrix)
	}
}

func TestLoadConfigDisablesLocalCatalogByDefault(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.CatalogURL != "off" {
		t.Fatalf("CatalogURL default = %q, want off", cfg.CatalogURL)
	}
	if got := catalogSource(cfg); got != "off" {
		t.Fatalf("catalogSource(default) = %q, want off", got)
	}

	t.Setenv("CATALOG_URL", "http://127.0.0.1:18090")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig explicit catalog URL: %v", err)
	}
	if got := catalogSource(cfg); got != "http://127.0.0.1:18090" {
		t.Fatalf("catalogSource(explicit) = %q", got)
	}
}
