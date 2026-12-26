package proxy

import (
	"encoding/json"
	"fmt"
	"os"
)

type RouteConfig struct {
	URL    string `json:"url"`
	APIKey string `json:"api_key,omitempty"`
}

func (rc *RouteConfig) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err == nil {
		rc.URL = raw
		return nil
	}
	type alias RouteConfig
	var obj alias
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	*rc = RouteConfig(obj)
	return nil
}

type AutoConfig struct {
	Alias            string `json:"alias,omitempty"`
	Small            string `json:"small"`
	Large            string `json:"large"`
	MaxSmallBytes    int    `json:"max_small_bytes,omitempty"`
	MaxSmallMessages int    `json:"max_small_messages,omitempty"`
	SessionAffinity  *bool  `json:"session_affinity,omitempty"`
}

func (ac *AutoConfig) effectiveAlias() string {
	if ac.Alias == "" {
		return "auto"
	}
	return ac.Alias
}

func (ac *AutoConfig) effectiveMaxSmallBytes() int {
	if ac.MaxSmallBytes <= 0 {
		return 16384
	}
	return ac.MaxSmallBytes
}

func (ac *AutoConfig) effectiveMaxSmallMessages() int {
	if ac.MaxSmallMessages <= 0 {
		return 4
	}
	return ac.MaxSmallMessages
}

func (ac *AutoConfig) affinityEnabled() bool {
	if ac.SessionAffinity == nil {
		return true
	}
	return *ac.SessionAffinity
}

type Config struct {
	Listen  string                 `json:"listen"`
	Default string                 `json:"default"`
	Routes  map[string]RouteConfig `json:"routes"`
	Auto    *AutoConfig            `json:"auto,omitempty"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ler config %q: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsear config %q: %w", path, err)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8000"
	}
	if cfg.Default == "" {
		return nil, fmt.Errorf("campo 'default' obrigatório em %s", path)
	}
	return &cfg, nil
}
