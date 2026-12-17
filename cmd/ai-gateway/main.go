// SPDX-License-Identifier: AGPL-3.0-or-later

// Command ai-gateway runs the unified AI & MCP gateway (or a single subsystem:
// mcp, llm, images) from one static Go binary.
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

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/gateway"
)

func main() {
	subcmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && args[0][0] != '-' {
		subcmd = args[0]
		args = args[1:]
	}

	fs := flag.NewFlagSet("ai-gateway "+subcmd, flag.ExitOnError)
	cfgPath := fs.String("config", os.Getenv("AI_GATEWAY_CONFIG"), "path to gateway JSON config (or AI_GATEWAY_CONFIG)")
	fs.StringVar(cfgPath, "c", os.Getenv("AI_GATEWAY_CONFIG"), "shorthand for --config")
	addrOverride := fs.String("addr", os.Getenv("AI_GATEWAY_ADDR"), "override listen address (host:port)")
	_ = fs.Parse(args)

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "error: --config <path> (or AI_GATEWAY_CONFIG) is required")
		os.Exit(2)
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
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
	case "validate":
		if _, err := gateway.New(cfg, gateway.AllEnabled()); err != nil {
			fmt.Fprintf(os.Stderr, "invalid config: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("ok: %d model(s), %d mcp service(s), %d mapped tool(s)\n",
			len(cfg.Models), len(cfg.MCP.Services), len(cfg.MCP.MappedTools))
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q (expected: serve, mcp, llm, images, validate)\n", subcmd)
		os.Exit(2)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	opts.Logger = logger

	srv, err := gateway.New(cfg, opts)
	if err != nil {
		logger.Error("gateway init failed", "err", err)
		os.Exit(1)
	}

	addr := cfg.Server.Addr
	if *addrOverride != "" {
		addr = *addrOverride
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Info("ai-gateway listening",
		"mode", subcmd,
		"addr", addr,
		"models", len(cfg.Models),
		"mcp_services", len(cfg.MCP.Services),
		"mapped_tools", len(cfg.MCP.MappedTools),
	)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server error", "err", err)
		os.Exit(1)
	}
}
