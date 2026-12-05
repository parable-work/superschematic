package keyauth

import (
	"fmt"
	"slices"
	"strings"
)

const (
	// AlgEd25519 is the KeySig wire name for Ed25519 signatures.
	AlgEd25519 = "ed25519"
	// AlgSchnorr is the KeySig wire name for BIP-340 secp256k1 Schnorr signatures.
	AlgSchnorr = "secp256k1-schnorr"

	// DefaultMaxClockSkewSeconds is the default allowed timestamp drift (60s).
	DefaultMaxClockSkewSeconds = 60
	// DefaultMaxVoucherTTLSeconds is the default cap on federated voucher lifetime (1h).
	DefaultMaxVoucherTTLSeconds = 3600
)

// Config is the strictly decoded [extension.keyauth] table from
// superschematic.toml (#929).
type Config struct {
	Algorithms                       []string
	MaxClockSkewSeconds              int
	NonceReplayStore                 string
	ReplayFailClosed                 bool
	RequireOwnerAttestationForAgents bool
	FederatedIssuer                  FederatedIssuerConfig
}

// FederatedIssuerConfig is the strictly decoded
// [extension.keyauth.federated_issuer] table from superschematic.toml (#929).
type FederatedIssuerConfig struct {
	Enabled              bool
	JWKSURL              string
	Issuer               string
	Audience             string
	MaxVoucherTTLSeconds int
}

// DefaultConfig returns the default keyauth configuration.
func DefaultConfig() Config {
	return Config{
		Algorithms:          []string{AlgEd25519, AlgSchnorr},
		MaxClockSkewSeconds: DefaultMaxClockSkewSeconds,
		FederatedIssuer: FederatedIssuerConfig{
			MaxVoucherTTLSeconds: DefaultMaxVoucherTTLSeconds,
		},
	}
}

// DecodeConfig strictly decodes [extension.keyauth] from superschematic.toml,
// rejecting unknown keys and invalid values so typos fail the build early.
func DecodeConfig(table map[string]any) (Config, error) {
	cfg := DefaultConfig()
	if len(table) == 0 {
		return cfg, nil
	}
	for key, val := range table {
		switch key {
		case "algorithms":
			algs, err := decodeStringSlice(val, "algorithms")
			if err != nil {
				return Config{}, err
			}
			if len(algs) == 0 {
				return Config{}, fmt.Errorf("[extension.%s] algorithms must not be empty", Name)
			}
			seen := map[string]bool{}
			for _, a := range algs {
				if a != AlgEd25519 && a != AlgSchnorr {
					return Config{}, fmt.Errorf("[extension.%s] unsupported algorithm %q (supported: %s, %s)", Name, a, AlgEd25519, AlgSchnorr)
				}
				if seen[a] {
					return Config{}, fmt.Errorf("[extension.%s] duplicate algorithm %q", Name, a)
				}
				seen[a] = true
			}
			cfg.Algorithms = algs
		case "max_clock_skew_seconds":
			n, err := decodePositiveInt(val, "max_clock_skew_seconds")
			if err != nil {
				return Config{}, err
			}
			cfg.MaxClockSkewSeconds = n
		case "nonce_replay_store":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] nonce_replay_store must be a string, got %T", Name, val)
			}
			cfg.NonceReplayStore = strings.TrimSpace(s)
		case "replay_fail_closed":
			b, ok := val.(bool)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] replay_fail_closed must be a boolean, got %T", Name, val)
			}
			cfg.ReplayFailClosed = b
		case "require_owner_attestation_for_agents":
			b, ok := val.(bool)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] require_owner_attestation_for_agents must be a boolean, got %T", Name, val)
			}
			cfg.RequireOwnerAttestationForAgents = b
		case "federated_issuer":
			sub, ok := val.(map[string]any)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] federated_issuer must be a table, got %T", Name, val)
			}
			fi, err := decodeFederatedIssuer(sub)
			if err != nil {
				return Config{}, err
			}
			cfg.FederatedIssuer = fi
		default:
			return Config{}, fmt.Errorf("[extension.%s] unknown key %q (known: algorithms, max_clock_skew_seconds, nonce_replay_store, replay_fail_closed, require_owner_attestation_for_agents, federated_issuer)", Name, key)
		}
	}
	return cfg, nil
}

func decodeFederatedIssuer(table map[string]any) (FederatedIssuerConfig, error) {
	fi := FederatedIssuerConfig{
		MaxVoucherTTLSeconds: DefaultMaxVoucherTTLSeconds,
	}
	for key, val := range table {
		switch key {
		case "enabled":
			b, ok := val.(bool)
			if !ok {
				return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] enabled must be a boolean, got %T", Name, val)
			}
			fi.Enabled = b
		case "jwks_url":
			s, ok := val.(string)
			if !ok {
				return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] jwks_url must be a string, got %T", Name, val)
			}
			fi.JWKSURL = strings.TrimSpace(s)
		case "issuer":
			s, ok := val.(string)
			if !ok {
				return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] issuer must be a string, got %T", Name, val)
			}
			fi.Issuer = strings.TrimSpace(s)
		case "audience":
			s, ok := val.(string)
			if !ok {
				return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] audience must be a string, got %T", Name, val)
			}
			fi.Audience = strings.TrimSpace(s)
		case "max_voucher_ttl_seconds":
			n, err := decodePositiveInt(val, "federated_issuer.max_voucher_ttl_seconds")
			if err != nil {
				return FederatedIssuerConfig{}, err
			}
			fi.MaxVoucherTTLSeconds = n
		default:
			return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] unknown key %q (known: enabled, jwks_url, issuer, audience, max_voucher_ttl_seconds)", Name, key)
		}
	}
	if fi.Enabled {
		if fi.JWKSURL == "" || (!strings.HasPrefix(fi.JWKSURL, "https://") && !strings.HasPrefix(fi.JWKSURL, "http://")) {
			return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] jwks_url must be an http(s) URL when enabled", Name)
		}
		if fi.Issuer == "" {
			return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] issuer is required when enabled", Name)
		}
		if fi.Audience == "" {
			return FederatedIssuerConfig{}, fmt.Errorf("[extension.%s.federated_issuer] audience is required when enabled", Name)
		}
	}
	return fi, nil
}

func decodeStringSlice(val any, key string) ([]string, error) {
	switch list := val.(type) {
	case []string:
		return slices.Clone(list), nil
	case []any:
		out := make([]string, 0, len(list))
		for i, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("[extension.%s] %s[%d] must be a string, got %T", Name, key, i, item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("[extension.%s] %s must be an array of strings, got %T", Name, key, val)
	}
}

func decodePositiveInt(val any, key string) (int, error) {
	var n int64
	switch v := val.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if float64(int64(v)) != v {
			return 0, fmt.Errorf("[extension.%s] %s must be an integer, got %v", Name, key, v)
		}
		n = int64(v)
	default:
		return 0, fmt.Errorf("[extension.%s] %s must be an integer, got %T", Name, key, val)
	}
	if n <= 0 {
		return 0, fmt.Errorf("[extension.%s] %s must be positive, got %d", Name, key, n)
	}
	return int(n), nil
}
