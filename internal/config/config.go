package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	DefaultListen         = "0.0.0.0:9090"
	DefaultTimeoutSeconds = 60
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

type Config struct {
	Listen    string         `json:"listen"`
	AuthToken string         `json:"authToken"`
	Servers   []ServerConfig `json:"servers"`
}

type ServerConfig struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	Command        string            `json:"command"`
	Args           []string          `json:"args"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
	Env            map[string]string `json:"env,omitempty"`
}

// DefaultConfig returns the initial configuration template matching the spec.
func DefaultConfig() *Config {
	return &Config{
		Listen:    DefaultListen,
		AuthToken: "請換成你的自訂密鑰",
		Servers: []ServerConfig{
			{
				ID:             "cad",
				Name:           "AutoCAD",
				Enabled:        true,
				Command:        "uvx",
				Args:           []string{"--from", "autocad-mcp-pro[com]", "autocad-mcp"},
				TimeoutSeconds: 180,
				Env: map[string]string{
					"AUTOCAD_MCP_BACKEND": "com",
					"TOOL_PROFILE":        "lean",
					"ALLOWED_PATHS":       `D:\CAD_Projects`,
				},
			},
			{
				ID:             "jlc",
				Name:           "嘉立創 EDA",
				Enabled:        true,
				Command:        "node",
				Args:           []string{`C:\你的實際路徑\easyeda-agent\mcp\src\server.mjs`},
				TimeoutSeconds: 60,
				Env: map[string]string{
					"EASYEDA_BIN": `C:\你的實際路徑\easyeda.exe`,
				},
			},
		},
	}
}

// EnsureAndLoad loads config from path. If the file does not exist, it creates
// the default template first and returns created=true.
func EnsureAndLoad(path string) (*Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := DefaultConfig()
			if err := saveConfig(path, cfg); err != nil {
				return nil, false, fmt.Errorf("create default config: %w", err)
			}
			return cfg, true, nil
		}
		return nil, false, fmt.Errorf("read config: %w", err)
	}

	cfg, err := Parse(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, false, nil
}

// Parse decodes raw JSON bytes (stripping an optional UTF-8 BOM), applies
// defaults, and validates required fields.
func Parse(data []byte) (*Config, error) {
	data = bytes.TrimPrefix(data, utf8BOM)

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("invalid json: %w", err)
	}

	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = DefaultListen
	} else {
		cfg.Listen = strings.TrimSpace(cfg.Listen)
	}

	seenIDs := make(map[string]struct{}, len(cfg.Servers))
	for i := range cfg.Servers {
		srv := &cfg.Servers[i]
		srv.ID = strings.TrimSpace(srv.ID)
		srv.Name = strings.TrimSpace(srv.Name)
		srv.Command = strings.TrimSpace(srv.Command)

		if srv.ID == "" {
			return nil, fmt.Errorf("servers[%d]: id must not be empty", i)
		}
		if _, dup := seenIDs[srv.ID]; dup {
			return nil, fmt.Errorf("servers[%d]: duplicate id %q", i, srv.ID)
		}
		seenIDs[srv.ID] = struct{}{}

		if srv.Command == "" {
			return nil, fmt.Errorf("servers[%d] (%s): command must not be empty", i, srv.ID)
		}
		if srv.Name == "" {
			srv.Name = srv.ID
		}
		if srv.TimeoutSeconds <= 0 {
			srv.TimeoutSeconds = DefaultTimeoutSeconds
		}
	}

	return &cfg, nil
}

// Equal reports whether two ServerConfigs have identical runtime configuration
// (excluding Enabled so reload can distinguish enable/disable toggles from restarts).
func (s ServerConfig) Equal(other ServerConfig) bool {
	if s.ID != other.ID ||
		s.Name != other.Name ||
		s.Command != other.Command ||
		s.TimeoutSeconds != other.TimeoutSeconds {
		return false
	}
	if !slices.Equal(s.Args, other.Args) {
		return false
	}
	return maps.Equal(s.Env, other.Env)
}

// Clone returns a deep copy of the ServerConfig.
func (s ServerConfig) Clone() ServerConfig {
	out := s
	if s.Args != nil {
		out.Args = slices.Clone(s.Args)
	}
	if s.Env != nil {
		out.Env = maps.Clone(s.Env)
	}
	return out
}

func saveConfig(path string, cfg *Config) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}
