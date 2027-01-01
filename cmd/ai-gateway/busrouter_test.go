// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"testing"

	"github.com/ZephyrexDev/ai-bus-go/routerd"
)

// bus-router hands over to ai-bus-go's router: a missing setting is a usage error,
// as it is for `ai-bus router`, and no gateway config is needed to get there.
func TestBusRouterRefusesMissingSettings(t *testing.T) {
	for _, name := range []string{routerd.EnvListen, routerd.EnvState, routerd.EnvCertFile, routerd.EnvKeyFile, routerd.EnvHostsFile} {
		t.Setenv(name, "")
	}
	t.Setenv("AI_GATEWAY_CONFIG", "")
	if code := run([]string{"bus-router"}); code != routerd.ExitUsage {
		t.Fatalf("exit code %d, want %d", code, routerd.ExitUsage)
	}
}

func TestBusRouterTakesNoArguments(t *testing.T) {
	if code := run([]string{"bus-router", "--config", "x.json"}); code != routerd.ExitUsage {
		t.Fatalf("exit code %d, want %d", code, routerd.ExitUsage)
	}
}
