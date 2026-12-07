package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rwrz/ai-control-plane/db/migrations"
	"github.com/rwrz/ai-control-plane/internal/config"
	"github.com/rwrz/ai-control-plane/internal/console"
	"github.com/rwrz/ai-control-plane/internal/infra/db"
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
	// Whichever binds first wins the port; if it were the console, the relay
	// would fail to listen and exit.
	if consoleAddrClash(cfg.ConsoleAddr, cfg.ListenAddr, cfg.HealthAddr) {
		log.Error("console disabled: CONSOLE_ADDR shares a port with LISTEN_ADDR or HEALTH_ADDR",
			"console", cfg.ConsoleAddr, "listen", cfg.ListenAddr, "health", cfg.HealthAddr)
		return nil
	}
	if pool == nil {
		log.Error("CONSOLE_ADDR is set but there is no ledger to show; the console needs DB_URL")
		return nil
	}
	loc, err := consoleZone(cfg.ConsoleTimezone)
	if err != nil {
		log.Error("CONSOLE_TIMEZONE is not a usable zone; using UTC", "zone", cfg.ConsoleTimezone, "err", err)
		loc = time.UTC
	}
	reader, err := consolePool(context.Background(), cfg.DBURL)
	if err != nil {
		log.Error("console disabled: cannot open its database pool", "err", err)
		return nil
	}
	c, err := console.New(console.Config{
		DB:       reader,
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
		reader.Close()
		log.Error("console disabled", "err", err)
		return nil
	}
	srv := &http.Server{
		Addr:              cfg.ConsoleAddr,
		Handler:           c.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		defer reader.Close()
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

// consoleMaxConns caps the console's own pool. A page runs its queries one
// after another, so three serve a few open tabs, and the ledger writer's pool
// is never shared: a slow console query cannot delay an insert.
const consoleMaxConns = 3

func consolePool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return db.NewPoolMax(ctx, dsn, consoleMaxConns)
}

// consoleAddrClash reports whether the console would bind a port the relay
// binds too. An unspecified host (":8080", "0.0.0.0") binds every interface,
// so it clashes with any host on the same port.
func consoleAddrClash(console string, others ...string) bool {
	ch, cp, err := net.SplitHostPort(console)
	if err != nil {
		return false
	}
	for _, o := range others {
		oh, op, err := net.SplitHostPort(o)
		if err != nil || op != cp {
			continue
		}
		if ch == oh || anyHost(ch) || anyHost(oh) {
			return true
		}
	}
	return false
}

func anyHost(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }

// consoleZone loads CONSOLE_TIMEZONE. "Local" is refused: Go resolves it to
// the machine's zone but names it "Local", and the console sends the name to
// the database, which knows no zone by that name.
func consoleZone(name string) (*time.Location, error) {
	if name == "Local" {
		return nil, errors.New(`"Local" is not a zone the database knows; name one, e.g. America/Sao_Paulo`)
	}
	return time.LoadLocation(name)
}
