// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

// bifrostSource says where Bifrost's database is: a DSN in an environment
// variable, or else Bifrost's own config.json, whose logs_store names it.
type bifrostSource struct {
	dsnEnv, config, table string
}

// bifrostConfigDSN builds a DSN from the logs_store of Bifrost's config.json,
// so an import on Bifrost's host needs no copy of its database password. The
// error never echoes the file's content.
func bifrostConfigDSN(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read bifrost config: %w", err)
	}
	var c struct {
		LogsStore struct {
			Type   string `json:"type"`
			Config struct {
				Host     string          `json:"host"`
				Port     json.RawMessage `json:"port"`
				User     string          `json:"user"`
				Password string          `json:"password"`
				DBName   string          `json:"db_name"`
				SSLMode  string          `json:"ssl_mode"`
			} `json:"config"`
		} `json:"logs_store"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return "", errors.New("bifrost config is not valid JSON")
	}
	lc := c.LogsStore.Config
	if c.LogsStore.Type != "postgres" || lc.Host == "" || lc.User == "" || lc.DBName == "" {
		return "", errors.New("bifrost config has no postgres logs_store with host, user and db_name")
	}
	port := strings.Trim(string(lc.Port), `" `)
	if port == "" || port == "null" {
		port = "5432"
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", errors.New("bifrost config logs_store port is not a number")
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(lc.User, lc.Password), Host: net.JoinHostPort(lc.Host, port), Path: "/" + lc.DBName}
	if lc.SSLMode != "" {
		u.RawQuery = url.Values{"sslmode": {lc.SSLMode}}.Encode()
	}
	return u.String(), nil
}

// importBifrost copies Bifrost's request log into the gateway's Postgres usage
// store, the one the config names. The DSNs come from the environment or from
// Bifrost's config file, never from flags or the gateway's config. It is safe
// to re-run: it resumes after the last row it wrote.
func importBifrost(cfgPath string, from bifrostSource, dryRun bool, getenv func(string) string) int {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if cfg.Usage.UsageBackend() != "postgres" || cfg.Usage.Postgres == nil {
		fmt.Fprintln(os.Stderr, `error: import-bifrost needs usage.backend "postgres"`)
		return 2
	}
	pc := cfg.Usage.Postgres
	dst := strings.TrimSpace(getenv(pc.DSNEnv))
	if dst == "" {
		fmt.Fprintf(os.Stderr, "error: usage.postgres.dsn_env %s is unset or empty\n", pc.DSNEnv)
		return 2
	}
	src := strings.TrimSpace(getenv(from.dsnEnv))
	if src == "" && from.config != "" {
		if src, err = bifrostConfigDSN(from.config); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 2
		}
	}
	if src == "" {
		fmt.Fprintf(os.Stderr, "error: %s (Bifrost's database DSN) is unset or empty and no --source-config was given\n", from.dsnEnv)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	rep, err := usage.ImportBifrost(ctx, usage.BifrostImportOptions{
		SourceDSN:   src,
		SourceTable: from.table,
		Dest:        usage.PostgresOptions{DSN: dst, Table: pc.Table, BatchSize: pc.BatchSize, MaxConns: pc.MaxConns},
		BatchSize:   pc.BatchSize,
		DryRun:      dryRun,
	})
	verb := "imported"
	if dryRun {
		verb = "would import"
	}
	resumed := ""
	if rep.ResumedAfter != "" {
		resumed = fmt.Sprintf(", resumed after bifrost row %s", rep.ResumedAfter)
	}
	fmt.Printf("bifrost: read %d, %s %d, skipped %d%s\n", rep.Read, verb, rep.Imported, rep.Skipped, resumed)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}
