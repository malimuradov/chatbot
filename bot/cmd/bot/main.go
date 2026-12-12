// Command bot runs the knowledge-base chat runtime.
//
// It loads one versioned bundle, builds the engine, starts enabled channel
// adapters, and serves the HTTP API. Configuration comes from a YAML file plus
// environment overrides; secrets are read from the environment only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/channel"
	"chatbot.local/bot/internal/config"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/httpapi"
	"chatbot.local/bot/internal/llm"
	"chatbot.local/bot/internal/logging"
	"chatbot.local/bot/internal/metrics"
	"chatbot.local/bot/internal/session"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "chatbot:", err)
		os.Exit(1)
	}
}

func run() error {
	defaultConfig := strings.TrimSpace(os.Getenv("BOT_CONFIG_PATH"))
	if defaultConfig == "" {
		defaultConfig = "bot.yaml"
	}
	configPath := flag.String("config", defaultConfig, "path to the YAML config (empty for defaults)")
	bundlePath := flag.String("bundle", "", "override the bundle path")
	addr := flag.String("addr", "", "override the listen address")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *bundlePath != "" {
		cfg.Bundle.Path = *bundlePath
	}
	if *addr != "" {
		cfg.Server.Addr = *addr
	}

	level, err := logging.ParseLevel(cfg.Logging.Level)
	if err != nil {
		return err
	}
	log := logging.New(os.Stderr, level, logging.String("service", "chatbot"))

	b, err := bundle.Load(cfg.Bundle.Path)
	if err != nil {
		return fmt.Errorf("load bundle: %w", err)
	}
	log.Info("bundle loaded",
		logging.String("path", cfg.Bundle.Path),
		logging.Int("documents", len(b.Manifest.Docs)),
		logging.Int("chunks", b.NumChunks()),
		logging.String("embedding_model", b.Manifest.Retrieval.Vector.Model),
	)

	opts := engine.Options{Config: cfg, Logger: log, Env: nil}
	applyModelOverrides(&opts, cfg, b)
	applySessionOverrides(&opts, cfg)
	eng, err := engine.New(b, opts)
	if err != nil {
		return fmt.Errorf("build engine: %w", err)
	}

	m := metrics.New()
	server := httpapi.New(cfg, eng, m, log)

	client := &http.Client{Timeout: 40 * time.Second}
	channels := []channel.Channel{}
	if tg := channel.TelegramFromEnv(nil, eng, client, log); tg != nil {
		channels = append(channels, tg)
		server.Mount(tg.Name(), tg.Webhook())
	}
	if wa := channel.WhatsAppFromEnv(nil, eng, client, log); wa != nil {
		channels = append(channels, wa)
		server.Mount(wa.Name(), wa.Webhook())
	}
	if mx := channel.MaxFromEnv(nil, eng, client, log); mx != nil {
		channels = append(channels, mx)
		server.Mount(mx.Name(), mx.Webhook())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, ch := range channels {
		ch := ch
		go func() {
			if err := ch.Run(ctx); err != nil && ctx.Err() == nil {
				log.Error("channel stopped", logging.String("channel", ch.Name()), logging.Err(err))
			}
		}()
		log.Info("channel enabled", logging.String("channel", ch.Name()))
	}

	httpServer := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Duration(cfg.Server.ReadTimeoutMS) * time.Millisecond,
		WriteTimeout:      time.Duration(cfg.Server.WriteTimeoutMS) * time.Millisecond,
		IdleTimeout:       time.Duration(cfg.Server.IdleTimeoutMS) * time.Millisecond,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("http listening", logging.String("addr", cfg.Server.Addr))
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		stop()
		return err
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// loadConfig treats a missing default bot.yaml as "use defaults + env", but an
// explicitly selected file must exist.
func loadConfig(path string) (*config.Config, error) {
	explicit := flagWasSet("config") || os.Getenv("BOT_CONFIG_PATH") != ""
	if path == "" {
		return config.LoadFile("", nil)
	}
	if !explicit {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return config.LoadFile("", nil)
			}
			return nil, err
		}
	}
	return config.LoadFile(path, nil)
}

func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// applyModelOverrides lets deployment environment replace the bundle's model
// identifiers while keeping endpoints and credentials in env vars. Empty
// LLM_MODEL/EMBEDDINGS_MODEL leave the bundle values untouched.
func applyModelOverrides(opts *engine.Options, cfg *config.Config, b *bundle.Bundle) {
	if model := strings.TrimSpace(os.Getenv("LLM_MODEL")); model != "" {
		mc := b.Manifest.Models.Primary
		timeout := time.Duration(mc.TimeoutMS) * time.Millisecond
		if v := strings.TrimSpace(os.Getenv("LLM_TIMEOUT_MS")); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				timeout = time.Duration(n) * time.Millisecond
			}
		}
		opts.LLM = llm.NewHTTP(os.Getenv(mc.BaseURLEnv), os.Getenv(mc.APIKeyEnv), model, timeout, mc.MaxRetries)
		if fb := strings.TrimSpace(os.Getenv("LLM_FALLBACK_MODEL")); fb != "" {
			fmc := b.Manifest.Models.Fallback
			opts.Fallback = llm.NewHTTP(os.Getenv(fmc.BaseURLEnv), os.Getenv(fmc.APIKeyEnv), fb,
				time.Duration(fmc.TimeoutMS)*time.Millisecond, fmc.MaxRetries)
		}
	}
	if model := strings.TrimSpace(os.Getenv("EMBEDDINGS_MODEL")); model != "" {
		vec := b.Manifest.Retrieval.Vector
		opts.Embedder = &embed.HTTP{
			BaseURL:    os.Getenv(cfg.Embeddings.BaseURLEnv),
			APIKey:     os.Getenv(cfg.Embeddings.APIKeyEnv),
			Model:      model,
			Dim:        vec.Dim,
			Prefix:     vec.QueryPrefix,
			Timeout:    time.Duration(cfg.Embeddings.TimeoutMS) * time.Millisecond,
			MaxRetries: cfg.Embeddings.MaxRetries,
		}
	}
}

// applySessionOverrides honors REDIS_URL in addition to the structured config.
// The password never leaves the process environment.
func applySessionOverrides(opts *engine.Options, cfg *config.Config) {
	raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if raw == "" {
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return
	}
	addr := u.Host
	db := 0
	if path := strings.TrimPrefix(u.Path, "/"); path != "" {
		if n, err := strconv.Atoi(path); err == nil {
			db = n
		}
	}
	password := ""
	if u.User != nil {
		password, _ = u.User.Password()
	}
	if password == "" {
		password = os.Getenv("REDIS_PASSWORD")
	}
	opts.Sessions = session.NewRedis(
		addr,
		password,
		cfg.Sessions.Redis.Prefix,
		db,
		time.Duration(cfg.Sessions.TTLS)*time.Second,
		time.Duration(cfg.Sessions.Redis.DialTimeoutMS)*time.Millisecond,
		time.Duration(cfg.Sessions.Redis.IOTimeoutMS)*time.Millisecond,
	)
}
