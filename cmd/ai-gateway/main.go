// SPDX-License-Identifier: AGPL-3.0-or-later

// Command ai-gateway runs the unified AI & MCP gateway (or a single subsystem:
// mcp, llm, images) from one static Go binary with SIGHUP live config reload.
// `ai-gateway bus-router` runs the agent message router as its own process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ZephyrexDev/ai-bus-go/routerd"
	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/gateway"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(rawArgs []string) int {
	subcmd := "serve"
	args := rawArgs
	if len(args) > 0 && args[0][0] != '-' {
		subcmd = args[0]
		args = args[1:]
	}

	// The agent message router is its own process and unit, so a bus fault never
	// takes LLM routing down with it. It reads its settings from AI_BUS_ROUTER_*,
	// not from the gateway config (ai-bus-go routerd).
	if subcmd == "bus-router" {
		if len(args) > 0 {
			fmt.Fprintln(os.Stderr, "error: bus-router takes no arguments; it reads AI_BUS_ROUTER_* settings")
			return routerd.ExitUsage
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return routerd.Run(ctx, os.Stderr)
	}

	fs := flag.NewFlagSet("ai-gateway "+subcmd, flag.ExitOnError)
	cfgPath := fs.String("config", os.Getenv("AI_GATEWAY_CONFIG"), "path to gateway JSON config (or AI_GATEWAY_CONFIG)")
	fs.StringVar(cfgPath, "c", os.Getenv("AI_GATEWAY_CONFIG"), "shorthand for --config")
	addrOverride := fs.String("addr", os.Getenv("AI_GATEWAY_ADDR"), "override listen address (host:port)")
	bifrostDSNEnv := fs.String("source-dsn-env", "BIFROST_PG_DSN", "import-bifrost: environment variable holding Bifrost's database DSN")
	bifrostTable := fs.String("source-table", "logs", "import-bifrost: Bifrost's log table")
	bifrostConfig := fs.String("source-config", "", "import-bifrost: Bifrost's config.json; its logs_store gives the DSN when the env variable is unset")
	dryRun := fs.Bool("dry-run", false, "import-bifrost: read and map every row, write nothing")
	_ = fs.Parse(args)

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "error: --config <path> (or AI_GATEWAY_CONFIG) is required")
		return 2
	}

	if subcmd == "validate" {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		if cfg.Usage.UsageBackend() == "postgres" && !usage.PostgresAvailable() {
			fmt.Fprintf(os.Stderr, "invalid config: %v\n", usage.ErrPostgresNotBuilt)
			return 1
		}
		// validate must be read-only: never mkdir log paths or connect to Postgres.
		cfg.Usage.LogPath = ""
		cfg.Usage.Backend = ""
		srv, err := gateway.New(cfg, gateway.AllEnabled())
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid config: %v\n", err)
			return 1
		}
		_ = srv.Close()
		fmt.Printf("ok: %d model(s), %d provider(s), %d mcp service(s), %d mapped tool(s), %d virtual key(s)\n",
			len(cfg.Models), len(cfg.Providers), len(cfg.MCP.Services), len(cfg.MCP.MappedTools), len(cfg.Auth.VirtualKeys))
		return 0
	}

	if subcmd == "import-bifrost" {
		return importBifrost(*cfgPath, bifrostSource{dsnEnv: *bifrostDSNEnv, config: *bifrostConfig, table: *bifrostTable}, *dryRun, os.Getenv)
	}

	opts := gateway.AllEnabled()
	switch subcmd {
	case "serve":
	case "mcp":
		opts = gateway.Options{EnableMCP: true}
	case "llm":
		opts = gateway.Options{EnableLLM: true}
	case "images":
		opts = gateway.Options{EnableImages: true}
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q (expected: serve, mcp, llm, images, validate, import-bifrost, bus-router)\n", subcmd)
		return 2
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	opts.Logger = logger

	rel, err := gateway.NewReloadable(*cfgPath, opts)
	if err != nil {
		logger.Error("gateway init failed", "err", err)
		return 1
	}
	defer func() { _ = rel.Close() }()

	cur := rel.Current()
	addr := cur.Config.Server.Addr
	if *addrOverride != "" {
		addr = *addrOverride
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           rel,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Live hot reload on SIGHUP.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		for range sighup {
			if err := rel.Reload(); err != nil {
				logger.Error("SIGHUP config reload failed (keeping previous config)", "err", err)
			} else {
				logger.Info("SIGHUP config reloaded")
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Info("ai-gateway listening",
		"mode", subcmd,
		"addr", addr,
		"models", len(cur.Config.Models),
		"providers", len(cur.Config.Providers),
		"mcp_services", len(cur.Config.MCP.Services),
		"mapped_tools", len(cur.Config.MCP.MappedTools),
		"virtual_keys", len(cur.Config.Auth.VirtualKeys),
	)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server error", "err", err)
		return 1
	}
	return 0
}
