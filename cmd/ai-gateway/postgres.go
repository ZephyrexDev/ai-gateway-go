// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build postgres

package main

// The Postgres usage backend is an optional dependency: only binaries built
// with -tags postgres link pgx and register it.
import _ "github.com/ZephyrexDev/ai-gateway-go/internal/usage/pgusage"
