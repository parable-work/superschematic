package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
)

const (
	AuthModeOAuth  = "oauth"
	AuthModeGCPWIF = "gcp-wif"

	DefaultHealthAddr = "127.0.0.1:19000"
	DefaultStateDir   = "/tmp/tsnet"
	DefaultWIFAud     = "https://api.tailscale.com"
	DefaultAPIBase    = "https://api.tailscale.com"

	EnvWIFClientID = "SUPERSCHEMATIC_TS_WIF_CLIENT_ID"
)

// Config is the JSON configuration passed via SUPERSCHEMATIC_NET_CONFIG (or --config).
type Config struct {
	Hostname   string        `json:"hostname"`
	Tags       []string      `json:"tags,omitempty"`
	HealthAddr string        `json:"healthAddr,omitempty"`
	AuthMode   string        `json:"authMode,omitempty"`
	WIF        *WIFConfig    `json:"wif,omitempty"`
	StateDir   string        `json:"stateDir,omitempty"`
	Forwards   []ForwardSpec `json:"forwards,omitempty"`
	Inbound    *InboundSpec  `json:"inbound,omitempty"`
}

// ForwardSpec binds a localhost TCP listener to a remote target over tsnet.
type ForwardSpec struct {
	Listen string `json:"listen"`
	Target string `json:"target"`
}

// InboundSpec accepts connections from the tailnet and proxies them to a local backend.
type InboundSpec struct {
	Service string `json:"service,omitempty"`
	Port    int    `json:"port,omitempty"`
	TLS     bool   `json:"tls,omitempty"`
	Backend string `json:"backend"`
}

// WIFConfig configures Tailscale Workload Identity Federation using GCP's
// metadata server OIDC tokens (zero static Tailscale secrets on workloads).
type WIFConfig struct {
	ClientID         string `json:"clientId"`
	Audience         string `json:"audience,omitempty"`
	Tailnet          string `json:"tailnet,omitempty"`
	MetadataEndpoint string `json:"metadataEndpoint,omitempty"`
	APIBase          string `json:"apiBase,omitempty"`
}

// LoadConfig reads Config from configPath if non-empty, else SUPERSCHEMATIC_NET_CONFIG.
func LoadConfig(configPath string, getenv func(string) string) (Config, error) {
	var raw []byte
	if configPath != "" {
		var err error
		raw, err = os.ReadFile(configPath)
		if err != nil {
			return Config{}, fmt.Errorf("read config %s: %w", configPath, err)
		}
	} else {
		envVal := strings.TrimSpace(getenv("SUPERSCHEMATIC_NET_CONFIG"))
		if envVal == "" {
			return Config{}, fmt.Errorf("SUPERSCHEMATIC_NET_CONFIG is empty and --config was not given")
		}
		raw = []byte(envVal)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse network config JSON: %w", err)
	}
	if cfg.AuthMode == AuthModeGCPWIF {
		if cfg.WIF == nil {
			cfg.WIF = &WIFConfig{}
		}
		if strings.TrimSpace(cfg.WIF.ClientID) == "" && getenv != nil {
			cfg.WIF.ClientID = strings.TrimSpace(getenv(EnvWIFClientID))
		}
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.HealthAddr == "" {
		c.HealthAddr = DefaultHealthAddr
	}
	if c.AuthMode == "" {
		c.AuthMode = AuthModeOAuth
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
	if c.WIF != nil {
		if c.WIF.Audience == "" {
			c.WIF.Audience = DefaultWIFAud
		}
		if c.WIF.Tailnet == "" {
			c.WIF.Tailnet = "-"
		}
		if c.WIF.APIBase == "" {
			c.WIF.APIBase = DefaultAPIBase
		}
	}
	if c.Inbound != nil && c.Inbound.Port == 0 {
		if c.Inbound.TLS {
			c.Inbound.Port = 443
		} else {
			c.Inbound.Port = 80
		}
	}
}

// Validate checks every field of Config before opening tsnet.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Hostname) == "" {
		return fmt.Errorf("config.hostname is required")
	}
	switch c.AuthMode {
	case AuthModeOAuth:
	case AuthModeGCPWIF:
		if c.WIF == nil || strings.TrimSpace(c.WIF.ClientID) == "" {
			return fmt.Errorf("config.wif.clientId is required when authMode is %q", AuthModeGCPWIF)
		}
		if len(c.Tags) == 0 {
			return fmt.Errorf("config.tags must contain at least one tag when authMode is %q", AuthModeGCPWIF)
		}
	default:
		return fmt.Errorf("config.authMode %q must be %q or %q", c.AuthMode, AuthModeOAuth, AuthModeGCPWIF)
	}
	if _, _, err := net.SplitHostPort(c.HealthAddr); err != nil {
		return fmt.Errorf("config.healthAddr %q: %w", c.HealthAddr, err)
	}
	seenListen := map[string]bool{}
	for i, fwd := range c.Forwards {
		if _, _, err := net.SplitHostPort(fwd.Listen); err != nil {
			return fmt.Errorf("config.forwards[%d].listen %q: %w", i, fwd.Listen, err)
		}
		if _, _, err := net.SplitHostPort(fwd.Target); err != nil {
			return fmt.Errorf("config.forwards[%d].target %q: %w", i, fwd.Target, err)
		}
		if seenListen[fwd.Listen] {
			return fmt.Errorf("config.forwards[%d]: duplicate listen address %q", i, fwd.Listen)
		}
		seenListen[fwd.Listen] = true
	}
	if c.Inbound != nil {
		if _, _, err := net.SplitHostPort(c.Inbound.Backend); err != nil {
			return fmt.Errorf("config.inbound.backend %q: %w", c.Inbound.Backend, err)
		}
		if c.Inbound.Port < 1 || c.Inbound.Port > 65535 {
			return fmt.Errorf("config.inbound.port %d must be 1..65535", c.Inbound.Port)
		}
	}
	return nil
}
