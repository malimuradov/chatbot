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
)

func main() {
	importPath := flag.String("import-history", "", "import a JSONL chat export into the turn log and exit")
	askText := flag.String("ask", "", "answer one question locally (catalog → history → chatbot) and exit")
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

	chat, err := NewChatClient(cfg.ChatbotURL)
	if err != nil {
		return err
	}
	var catalog *CatalogClient
	if cfg.CatalogURL != "" && !learnDisabled(cfg.CatalogURL) {
		catalog, err = NewCatalogClient(cfg.CatalogURL)
		if err != nil {
			return err
		}
	}

	// -ask answers one question locally, exactly as the bridge would in
	// Bitrix24, but without polling or sending anything. Useful for checking
	// the catalog and dictionary before talking to a customer.
	if askText != "" {
		b := &Bridge{Chat: chat, Catalog: catalog, Learn: learner, Log: logger}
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

	logger.Printf("bot id %d; code %q; api %s; chatbot %s; catalog %s; poll every %s",
		botID, cfg.BotCode, cfg.APIBaseURL, cfg.ChatbotURL, catalogSource(cfg), cfg.PollInterval)

	bridge := &Bridge{
		BotID:   botID,
		API:     vibe,
		Chat:    chat,
		Catalog: catalog,
		Learn:   learner,
		Seen:    newDeduper(10*time.Minute, 10000),
		Log:     logger,
	}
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
