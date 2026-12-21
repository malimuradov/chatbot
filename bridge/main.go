package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"chatbot/bazon"
	"chatbot/bridge/internal/dbapi"
	"chatbot/bridge/rules"
)

func main() {
	// Admin/local subcommands do not need a running bridge or bot registration.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "rules":
			os.Exit(runRulesCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "db":
			os.Exit(runDBCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "train":
			os.Exit(runTrainCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "admin-chat":
			os.Exit(runAdminChatCommand(os.Args[2:], os.Stdout, os.Stderr))
		}
	}
	importPath := flag.String("import-history", "", "import a JSONL chat export into the turn log and exit")
	askText := flag.String("ask", "", "answer one question locally (Bazon → history → chatbot) and exit")
	flag.Parse()

	logger := log.New(os.Stdout, "bridge: ", log.LstdFlags|log.LUTC)
	if err := run(logger, *importPath, *askText); err != nil {
		logger.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run(logger *log.Logger, importPath, askText string) error {
	// The API key lives in .env (git-ignored) or in the real environment.
	// Values already set in the environment win over the file.
	if err := loadDotEnv(".env"); err != nil {
		return fmt.Errorf("read .env: %w", err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		return err
	}

	// Rules are strict and fail-fast: the bridge must not start with an invalid
	// or missing rules file.
	ruleSet, err := rules.Load(cfg.RulesPath)
	if err != nil {
		return err
	}
	logger.Printf("rules: loaded %s (%d profiles)", cfg.RulesPath, ruleSet.Len())

	// Bot rules are equally strict and fail-fast: a missing or invalid file
	// stops the bridge, and a nil set is treated as fail-closed by Handle.
	botRuleSet, err := rules.LoadBot(cfg.BotRulesPath)
	if err != nil {
		return err
	}
	logger.Printf("bot rules: loaded %s (%d rules)", cfg.BotRulesPath, botRuleSet.Len())

	// Deterministic standard replies (used-parts FAQ) are strict and optional
	// to disable via STANDARD_REPLIES_PATH=off.
	var standardReplies *StandardReplySet
	if cfg.StandardPath != "" {
		standardReplies, err = LoadStandardReplies(cfg.StandardPath)
		if err != nil {
			return err
		}
		logger.Printf("standard replies: loaded %s (%d replies)", cfg.StandardPath, standardReplies.Len())
	} else {
		logger.Printf("standard replies: disabled (STANDARD_REPLIES_PATH=off)")
	}

	// DB API: the auto-reply path receives only the read-only Reader. A Writer
	// is never constructed here; it exists only for the explicit admin CLI
	// command and only when DB_MODE=read_write.
	var dbReader dbapi.Reader
	if cfg.DB.Enabled() {
		dbReader, err = dbapi.NewReader(cfg.DB)
		if err != nil {
			return fmt.Errorf("db api: %w", err)
		}
		logger.Printf("db api: reader enabled; mode=%s", cfg.DB.Mode)
	} else {
		logger.Printf("db api: disabled (DB_API_URL is not set); mode=%s", cfg.DB.Mode)
	}

	var learner *Learner
	if cfg.LearnDir != "" {
		learner, err = NewLearner(cfg.LearnDir, logger)
		if err != nil {
			return err
		}
		turns, candidates := learner.Stats()
		logger.Printf("learning: dir %s, %d learned Q/A pairs, %d synonym candidates",
			cfg.LearnDir, turns, candidates)
	}

	if importPath != "" {
		if learner == nil {
			return errors.New("-import-history needs a learn dir; LEARN_DIR is off")
		}
		n, err := ImportHistory(learner, importPath)
		if err != nil {
			return err
		}
		logger.Printf("history import: %d question/answer pairs written to %s/turns.jsonl", n, cfg.LearnDir)
		return nil
	}

	chat, err := NewChatClientWithTimeout(cfg.ChatbotURL, cfg.ChatbotTimeout)
	if err != nil {
		return err
	}
	var catalogAPI CatalogAPI
	if cfg.CatalogURL != "" && !learnDisabled(cfg.CatalogURL) {
		catalogClient, err := NewCatalogClient(cfg.CatalogURL)
		if err != nil {
			return err
		}
		catalogAPI = catalogClient
	}

	// Bazon connector: disabled without BAZON_TOKEN. The token is never logged.
	var bazonService *bazon.Service
	if cfg.Bazon.Enabled() {
		client, err := bazon.NewClient(cfg.Bazon, logger)
		if err != nil {
			return fmt.Errorf("bazon client: %w", err)
		}
		bazonService = bazon.NewService(client, logger)
		logger.Printf("bazon: enabled; mode=%s; write_chats=%d; critical_enabled=%v; context_records=%d",
			cfg.Bazon.Mode, len(cfg.Bazon.WriteChats), cfg.Bazon.CriticalEnabled, cfg.Bazon.MaxContextRecords)
	} else {
		logger.Printf("bazon: disabled (BAZON_TOKEN is not set); only catalog/history/chatbot are used")
	}

	// Avito link resolver: isolated adapter (POST JSON -> {url}). Without it
	// approval replies honestly say the listing link could not be obtained.
	if cfg.AvitoResolverURL != "" {
		resolver, err := NewHTTPAvitoResolver(cfg.AvitoResolverURL, cfg.AvitoResolverToken, 0)
		if err != nil {
			return fmt.Errorf("avito resolver: %w", err)
		}
		if bazonService != nil {
			bazonService.SetAvitoResolver(resolver)
			logger.Printf("avito resolver: enabled (endpoint configured; results must be avito.ru links)")
		} else {
			logger.Printf("avito resolver: configured but Bazon is disabled; resolver unused")
		}
	} else {
		logger.Printf("avito resolver: disabled (AVITO_RESOLVER_URL is not set); approval links will be reported unavailable")
	}

	// -ask answers one question locally, exactly as the bridge would in
	// Bitrix24, but without polling or sending anything. Useful for checking
	// the catalog and dictionary before talking to a customer.
	if askText != "" {
		b := &Bridge{Chat: chat, Catalog: catalogAPI, Learn: learner, Rules: ruleSet, BotRules: botRuleSet, DB: dbReader, Bazon: bazonService, StandardReplies: standardReplies, Log: logger}
		out, source, _, err := b.answer(context.Background(), "cli", askText)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "" {
			out = "(пустой ответ: chatbot ничего не вернул)"
		}
		fmt.Printf("источник: %s\n%s\n", source, out)
		return nil
	}

	vibe, err := NewVibeClient(cfg.APIBaseURL, cfg.APIKey)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	botID := cfg.BotID
	source := "VIBE_BOT_ID"
	if botID == 0 {
		saved, readErr := readBotID(cfg.StatePath)
		if readErr != nil {
			logger.Printf("warning: cannot read %s: %v", cfg.StatePath, readErr)
		}
		if saved > 0 {
			botID = saved
			source = cfg.StatePath
		}
	}
	if botID == 0 {
		botID, err = registerBot(ctx, vibe, cfg, logger)
		if err != nil {
			return err
		}
		if saveErr := writeBotID(cfg.StatePath, botID); saveErr != nil {
			logger.Printf("warning: cannot save bot id to %s: %v", cfg.StatePath, saveErr)
		}
	} else {
		logger.Printf("reusing bot id %d from %s (no new registration)", botID, source)
	}

	logger.Printf("bot id %d; code %q; type %s; api %s; chatbot %s; catalog %s; poll every %s",
		botID, cfg.BotCode, cfg.BotType, cfg.APIBaseURL, cfg.ChatbotURL, catalogSource(cfg), cfg.PollInterval)

	admin := &LogAdminNotifier{Log: logger, API: vibe, BotID: botID, DialogID: cfg.AdminDialogID}
	photos := NewPhotoFetcherConfigured(cfg.PhotoMaxBytes, cfg.PhotoAllowedHosts, cfg.PhotoAllowedPathPrefixes)
	journal, err := NewPhotoJournal(cfg.DialogDataDir)
	if err != nil {
		return fmt.Errorf("photo journal: %w", err)
	}
	bridge := &Bridge{
		BotID:             botID,
		API:               vibe,
		Chat:              chat,
		Catalog:           catalogAPI,
		Learn:             learner,
		Rules:             ruleSet,
		BotRules:          botRuleSet,
		DB:                dbReader,
		Bazon:             bazonService,
		Admin:             admin,
		StandardReplies:   standardReplies,
		AvitoDialogs:      cfg.AvitoDialogs,
		Photos:            photos,
		PhotoJournal:      journal,
		PhotoRequestWords: cfg.PhotoRequestWords,
		PhotoAllWords:     cfg.PhotoAllWords,
		PhotoMoreWords:    cfg.PhotoMoreWords,
		AdminDialogID:     cfg.AdminDialogID,
		AdminTestMode:     cfg.AdminTestMode,
		Seen:              newDeduper(10*time.Minute, 10000),
		Log:               logger,
		DebugEvents:       cfg.EventDebug,
	}
	if cfg.AdminTestMode {
		logger.Printf("admin test mode: all replies and photos go to ADMIN_DIALOG_ID=%s; clients receive nothing", cfg.AdminDialogID)
	}
	logger.Printf("photos: batch_size=%d max_bytes=%d allowed_hosts=%d allowed_path_prefixes=%d journal=%s", cfg.PhotoBatchSize, cfg.PhotoMaxBytes, len(cfg.PhotoAllowedHosts), len(cfg.PhotoAllowedPathPrefixes), journal.dir)

	// Delayed replies + admin panel. Secrets are registered with the masker so
	// no log/stream line can echo them; the panel token never goes into a log.
	masker := NewMasker(cfg.APIKey, cfg.DB.APIKey, cfg.AdminToken, cfg.Bazon.Token, cfg.AvitoResolverToken)
	hub := NewHub(masker, logger, 500)
	dbCtx := newDBAPIContext(dbReader, cfg.DBContextPath, masker)
	engine, err := NewEngine(EngineConfig{
		DefaultDelay:   cfg.ReplyDelay,
		SendGap:        cfg.SendGap,
		MaxParts:       5,
		PhotoBatchSize: cfg.PhotoBatchSize,
		DataDir:        cfg.DialogDataDir,
		TickInterval:   100 * time.Millisecond,
		EventDebug:     cfg.EventDebug,
	}, EngineDeps{
		Bridge: bridge, DBContext: dbCtx, Hub: hub, Log: logger, Masker: masker,
	})
	if err != nil {
		return fmt.Errorf("delayed replies: %w", err)
	}
	bridge.Engine = engine
	defer engine.Close()

	panel, err := NewAdminPanel(engine, cfg.AdminToken, cfg.AdminListenAddr, cfg.DB)
	if err != nil {
		return fmt.Errorf("admin panel: %w", err)
	}
	ln, err := panel.Listen()
	if err != nil {
		return fmt.Errorf("admin panel listen: %w", err)
	}
	logger.Printf("admin panel: http://%s (127.0.0.1 only, ADMIN_TOKEN required); reply_delay=%s send_gap=%s data=%s db_context=%v",
		ln.Addr(), cfg.ReplyDelay, cfg.SendGap, cfg.DialogDataDir, cfg.DBContextPath != "")
	go engine.Run(ctx)
	go func() {
		if err := panel.Serve(ctx, ln); err != nil && ctx.Err() == nil {
			logger.Printf("admin panel stopped: %v", err)
		}
	}()

	err = bridge.Run(ctx, cfg.PollInterval)
	if ctx.Err() != nil {
		logger.Printf("stopped")
		return nil
	}
	return err
}

// catalogSource renders the catalog setting for the startup log without
// printing secrets.
func catalogSource(cfg Config) string {
	if cfg.CatalogURL == "" || learnDisabled(cfg.CatalogURL) {
		return "off"
	}
	return cfg.CatalogURL
}

// registerBot registers the bot once and retries only while the platform says
// the registration is still being reconciled.
func registerBot(ctx context.Context, vibe *VibeClient, cfg Config, logger *log.Logger) (int64, error) {
	const attempts = 4
	backoff := initialBackoff

	for attempt := 1; attempt <= attempts; attempt++ {
		id, reused, err := vibe.RegisterBot(ctx, BotRegistration{
			Code: cfg.BotCode,
			Name: cfg.BotName,
			Type: cfg.BotType,
		})
		if err == nil {
			if reused {
				logger.Printf("bot %q already exists; reusing bot id %d", cfg.BotCode, id)
			} else {
				logger.Printf("registered bot %q with id %d", cfg.BotCode, id)
			}
			return id, nil
		}

		var ae *APIError
		isAPI := errors.As(err, &ae)
		if isAPI && ae.Code == "BOT_ALREADY_EXISTS" {
			return 0, fmt.Errorf("bot %q already exists but the response carried no botId; "+
				"set VIBE_BOT_ID in .env explicitly", cfg.BotCode)
		}
		if !isAPI || !ae.Retryable() {
			return 0, fmt.Errorf("register bot: %w", err)
		}
		if attempt == attempts {
			break
		}
		wait := backoff
		if ae.RetryAfter > 0 {
			wait = ae.RetryAfter
		}
		logger.Printf("registration pending (%s); retrying in %s", ae.Code, wait)
		if !sleepCtx(ctx, wait) {
			return 0, ctx.Err()
		}
		backoff = nextBackoff(backoff)
	}
	return 0, fmt.Errorf("register bot: retries exhausted")
}
