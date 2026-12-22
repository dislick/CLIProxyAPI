package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// The fork-only soonest-reset strategy goes through the shared routing strategy
// normalizer, so the service and the config preflight must both accept it.
func TestCheckConfigAcceptsSoonestResetStrategy(t *testing.T) {
	for _, raw := range []string{"soonest-reset", "soonestreset", "Soonest-Reset"} {
		t.Run(raw, func(t *testing.T) {
			if got, ok := config.NormalizeRoutingStrategy(raw); !ok || got != "soonest-reset" {
				t.Fatalf("NormalizeRoutingStrategy(%q) = %q, %v, want soonest-reset, true", raw, got, ok)
			}

			cfgPath := filepath.Join(t.TempDir(), "strategy.yaml")
			content := "config-version: 8\nserver:\n  port: 8317\nrouting:\n  strategy: " + raw + "\n  session-affinity: true\n  codex-prefer-higher-priority: true\n"
			if errWrite := os.WriteFile(cfgPath, []byte(content), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}

			report := CheckConfig(cfgPath)
			if !report.Valid {
				t.Fatalf("expected routing.strategy=%q to be valid, got errors=%+v", raw, report.Errors)
			}
			if report.Summary == nil || report.Summary.Routing.Strategy != "soonest-reset" {
				t.Fatalf("strategy=%q got summary=%+v, want soonest-reset", raw, report.Summary)
			}
		})
	}
}
