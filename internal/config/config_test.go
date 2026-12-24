package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureAndLoadCreatesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	cfg, created, err := EnsureAndLoad(path)
	if err != nil {
		t.Fatalf("EnsureAndLoad failed: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if cfg.Listen != "0.0.0.0:9090" {
		t.Fatalf("unexpected listen: %q", cfg.Listen)
	}
	if cfg.AuthToken != "請換成你的自訂密鑰" {
		t.Fatalf("unexpected authToken: %q", cfg.AuthToken)
	}
	if len(cfg.Servers) != 2 {
		t.Fatalf("expected 2 servers, got %d", len(cfg.Servers))
	}
	if cfg.Servers[0].ID != "cad" || cfg.Servers[0].TimeoutSeconds != 180 {
		t.Fatalf("unexpected cad server: %+v", cfg.Servers[0])
	}
	if cfg.Servers[1].ID != "jlc" || cfg.Servers[1].Name != "嘉立創 EDA" || cfg.Servers[1].TimeoutSeconds != 60 {
		t.Fatalf("unexpected jlc server: %+v", cfg.Servers[1])
	}

	// Second load must report created=false and preserve exact data.
	cfg2, created2, err := EnsureAndLoad(path)
	if err != nil {
		t.Fatalf("second EnsureAndLoad failed: %v", err)
	}
	if created2 {
		t.Fatalf("expected created=false on second load")
	}
	if len(cfg2.Servers) != 2 || !cfg.Servers[0].Equal(cfg2.Servers[0]) || !cfg.Servers[1].Equal(cfg2.Servers[1]) {
		t.Fatalf("round-trip mismatch: %+v vs %+v", cfg, cfg2)
	}
}

func TestParseWithUTF8BOMAndDefaults(t *testing.T) {
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
		"authToken": "secret",
		"servers": [
			{"id": "demo", "enabled": true, "command": "node"}
		]
	}`)...)

	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse with BOM failed: %v", err)
	}
	if cfg.Listen != DefaultListen {
		t.Fatalf("expected default listen %q, got %q", DefaultListen, cfg.Listen)
	}
	if cfg.Servers[0].TimeoutSeconds != DefaultTimeoutSeconds {
		t.Fatalf("expected default timeout %d, got %d", DefaultTimeoutSeconds, cfg.Servers[0].TimeoutSeconds)
	}
	if cfg.Servers[0].Name != "demo" {
		t.Fatalf("expected name fallback to id, got %q", cfg.Servers[0].Name)
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"missing id", `{"servers":[{"command":"node"}]}`},
		{"duplicate id", `{"servers":[{"id":"a","command":"node"},{"id":"a","command":"python"}]}`},
		{"missing command", `{"servers":[{"id":"a"}]}`},
		{"bad json", `{not json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.json)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestServerConfigEqualExcludesEnabled(t *testing.T) {
	a := ServerConfig{
		ID:             "cad",
		Name:           "AutoCAD",
		Enabled:        true,
		Command:        "uvx",
		Args:           []string{"--from", "x"},
		TimeoutSeconds: 60,
		Env:            map[string]string{"A": "1"},
	}
	b := a.Clone()
	b.Enabled = false
	if !a.Equal(b) {
		t.Fatalf("expected Equal to ignore Enabled")
	}
	b.Env["A"] = "2"
	if a.Equal(b) {
		t.Fatalf("expected Equal to detect Env change")
	}
	// Ensure Clone did not alias Env map.
	if a.Env["A"] != "1" {
		t.Fatalf("Clone aliased Env map")
	}
}

func TestEnsureAndLoadInvalidExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureAndLoad(path); err == nil {
		t.Fatalf("expected error for invalid config.json")
	}
}
