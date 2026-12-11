package models

import "testing"

// GPT-6.3 Astra's catalog lists the client-only "persistent" effort, which
// Codex sends upstream as "disabled". The proxy does not accept that effort
// yet, so the served catalog must keep hiding it while offering the others.
func TestCodexCatalogServesGPT63AstraWithoutPersistentEffort(t *testing.T) {
	resp := BuildResponseForClient([]map[string]any{{"id": "gpt-6.3-astra"}}, nil, false, "0.177.0")
	entries, _ := resp["models"].([]map[string]any)
	if len(entries) != 1 || stringModelValue(entries[0], "slug") != "gpt-6.3-astra" {
		t.Fatalf("models = %#v, want only gpt-6.3-astra", resp["models"])
	}
	levels, _ := entries[0]["supported_reasoning_levels"].([]any)
	var efforts []string
	for _, level := range levels {
		effort := stringModelValue(level.(map[string]any), "effort")
		if effort == "persistent" {
			t.Fatal("served gpt-6.3-astra advertises the persistent effort")
		}
		efforts = append(efforts, effort)
	}
	if len(efforts) == 0 {
		t.Fatal("served gpt-6.3-astra has no reasoning levels")
	}
	t.Logf("efforts=%v default=%v", efforts, entries[0]["default_reasoning_level"])
}
