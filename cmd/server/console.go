package main

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rwrz/ai-control-plane/db/migrations"
	"github.com/rwrz/ai-control-plane/internal/config"
	"github.com/rwrz/ai-control-plane/internal/console"
	"github.com/rwrz/ai-control-plane/internal/pricing"
	"github.com/rwrz/ai-control-plane/internal/relay"
)

// version is set at build time (-ldflags "-X main.version=v0.4.0").
var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return s.Value[:12]
			}
		}
	}
	return "dev"
}

// startConsole serves the operator console on its own address, or returns nil
// when it is not configured. A misconfigured console is logged and skipped,
// never fatal: it is a window onto the relay, and must not be able to stop it.
func startConsole(cfg config.Config, pool *pgxpool.Pool, prices *pricing.Config, rel *relay.Relay, log *slog.Logger) *http.Server {
	if cfg.ConsoleAddr == "" {
		return nil
	}
	if pool == nil {
		log.Error("CONSOLE_ADDR is set but there is no ledger to show; the console needs DB_URL")
		return nil
	}
	loc, err := time.LoadLocation(cfg.ConsoleTimezone)
	if err != nil {
		log.Error("CONSOLE_TIMEZONE is not a known zone; using UTC", "zone", cfg.ConsoleTimezone, "err", err)
		loc = time.UTC
	}
	c, err := console.New(console.Config{
		DB:       pool,
		Prices:   prices,
		Password: cfg.ConsolePassword,
		Location: loc,
		Log:      log,
		Status: console.Status{
			Version:       buildVersion(),
			SchemaVersion: migrations.Latest(),
			Database:      pool.Config().ConnConfig.Database,
			RetentionDays: cfg.RetentionDays,
			AuthMode:      cfg.AuthMode,
			Tenants:       rel.Keyring().Tenants(),
			Providers:     providerKeys(cfg),
			Targets:       cfg.Targets,
			PricingPath:   cfg.PricingPath,
			Started:       time.Now(),
		},
	})
	if err != nil {
		log.Error("console disabled", "err", err)
		return nil
	}
	srv := &http.Server{
		Addr:              cfg.ConsoleAddr,
		Handler:           c.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Info("console listening", "addr", cfg.ConsoleAddr, "timezone", loc.String())
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("console listener failed", "addr", cfg.ConsoleAddr, "err", err)
		}
	}()
	return srv
}

// providerKeys says which providers this relay holds a credential for.
func providerKeys(cfg config.Config) map[string]bool {
	return map[string]bool{
		"openai":     cfg.OpenAIKey != "",
		"openrouter": cfg.OpenRouterKey != "",
		"gemini":     cfg.GoogleKey != "",
		"deepgram":   cfg.DeepgramKey != "",
		"elevenlabs": cfg.ElevenLabsKey != "",
		"inworld":    cfg.InworldKey != "",
		"anthropic":  cfg.AnthropicKey != "",
	}
}
