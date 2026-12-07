package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rwrz/ai-control-plane/internal/config"
	"github.com/rwrz/ai-control-plane/internal/infra/db"
	"github.com/rwrz/ai-control-plane/internal/pricing"
	"github.com/rwrz/ai-control-plane/internal/relay"
)

// The status page answers "which providers can this relay call"; a provider
// missing from it reads as one without a key.
func TestStatusListsEveryProviderKey(t *testing.T) {
	cfg := config.Config{OpenAIKey: "k", OpenRouterKey: "k", GoogleKey: "k", DeepgramKey: "k",
		ElevenLabsKey: "k", InworldKey: "k", AnthropicKey: "k"}
	got := providerKeys(cfg)
	for _, p := range []string{"openai", "openrouter", "gemini", "deepgram", "elevenlabs", "inworld", "anthropic"} {
		if !got[p] {
			t.Errorf("%s has a key but the status page says it has none", p)
		}
	}
	if providerKeys(config.Config{})["anthropic"] {
		t.Error("no key must read as no key")
	}
}

func TestConsoleRefusesTheRelaysAddresses(t *testing.T) {
	for _, c := range []struct {
		console, other string
		clash          bool
	}{
		{":8080", ":8080", true},
		{"0.0.0.0:8080", ":8080", true},
		{"127.0.0.1:8080", ":8080", true},
		{"[::]:8080", "127.0.0.1:8080", true},
		{"127.0.0.1:8080", "127.0.0.1:8080", true},
		{":8899", ":8080", false},
		{"127.0.0.1:8899", "127.0.0.2:8899", true},
		{"127.0.0.1:8080", "localhost:8080", true},
		{":8899", "", false},
	} {
		if got := consoleAddrClash(c.console, c.other); got != c.clash {
			t.Errorf("console %q against %q: clash %v, want %v", c.console, c.other, got, c.clash)
		}
	}
}

// The console must never take the relay's port: if it bound first, the relay
// would fail to listen and exit.
func TestStartConsoleStaysOffTheRelayPort(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	srv := startConsole(config.Config{ConsoleAddr: ":8080", ListenAddr: ":8080", ConsolePassword: "pw"}, nil, nil, nil, log)
	if srv != nil {
		t.Fatal("a console on the relay's address was started")
	}
	if !strings.Contains(logged.String(), "LISTEN_ADDR") {
		t.Errorf("the log does not say why: %s", logged.String())
	}
}

func TestConsoleZoneRefusesLocal(t *testing.T) {
	if _, err := consoleZone("Local"); err == nil {
		t.Error(`"Local" was accepted; the database would be asked for a zone named Local`)
	}
	if _, err := consoleZone("Mars/Olympus"); err == nil {
		t.Error("an unknown zone was accepted")
	}
	if loc, err := consoleZone("America/Sao_Paulo"); err != nil || loc.String() != "America/Sao_Paulo" {
		t.Errorf("a real zone: %v, %v", loc, err)
	}
}

// The console's queries run on a pool of their own, small, so a slow page or
// a tab left refreshing can never take a connection the ledger writer needs.
func TestConsoleHasItsOwnSmallPool(t *testing.T) {
	dsn := freshDatabase(t)
	pool, err := consolePool(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ledger, err := db.NewPool(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if ledger.Config().MaxConns <= consoleMaxConns {
		t.Errorf("the ledger's pool holds %d connections; the cap is for the console's alone", ledger.Config().MaxConns)
	}
	if got := pool.Config().MaxConns; got != consoleMaxConns || consoleMaxConns > 3 {
		t.Errorf("console pool holds up to %d connections, want %d (at most 3)", got, consoleMaxConns)
	}
}

func TestStartConsoleServesTheLedgerOrSaysWhyNot(t *testing.T) {
	dsn := freshDatabase(t)
	ctx := context.Background()
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	rel, err := relay.New(&pricing.Config{}, slogSink{log}, log, relay.Keys{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	cfg := config.Config{ConsoleAddr: addr, ConsolePassword: "pw", ConsoleTimezone: "Local", DBURL: dsn, ListenAddr: ":8080"}
	srv := startConsole(cfg, pool, nil, rel, log)
	if srv == nil {
		t.Fatalf("no console: %s", logged.String())
	}
	defer srv.Close()
	var body string
	for i := 0; i < 50 && !strings.Contains(body, pool.Config().ConnConfig.Database); i++ {
		time.Sleep(20 * time.Millisecond)
		req, _ := http.NewRequest("GET", "http://"+addr+"/status", nil)
		req.SetBasicAuth("admin", "pw")
		if res, err := http.DefaultClient.Do(req); err == nil {
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			body = string(b)
		}
	}
	if !strings.Contains(body, pool.Config().ConnConfig.Database) {
		t.Errorf("the status page does not name the ledger: %s", body)
	}
	if !strings.Contains(logged.String(), "CONSOLE_TIMEZONE") {
		t.Error(`CONSOLE_TIMEZONE=Local was not reported`)
	}

	for _, c := range []struct {
		change func(*config.Config)
		says   string
	}{
		{func(c *config.Config) { c.ConsolePassword = "" }, "CONSOLE_PASSWORD"},
		{func(c *config.Config) { c.DBURL = "postgres://u@127.0.0.1:1/x?connect_timeout=1" }, "its database pool"},
	} {
		logged.Reset()
		bad := cfg
		c.change(&bad)
		if srv := startConsole(bad, pool, nil, rel, log); srv != nil {
			_ = srv.Close()
			t.Errorf("a console started without %s", c.says)
		}
		if !strings.Contains(logged.String(), c.says) {
			t.Errorf("the log does not say %q: %s", c.says, logged.String())
		}
	}
}
