package keyauth

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/registry"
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
	d := registry.ExtensionTable{Name: Name}
	d.Strings("algorithms", &cfg.Algorithms, func(algs []string) error {
		if len(algs) == 0 {
			return fmt.Errorf("[extension.%s] algorithms must not be empty", Name)
		}
		seen := map[string]bool{}
		for _, a := range algs {
			if a != AlgEd25519 && a != AlgSchnorr {
				return fmt.Errorf("[extension.%s] unsupported algorithm %q (supported: %s, %s)", Name, a, AlgEd25519, AlgSchnorr)
			}
			if seen[a] {
				return fmt.Errorf("[extension.%s] duplicate algorithm %q", Name, a)
			}
			seen[a] = true
		}
		return nil
	})
	d.PositiveInt("max_clock_skew_seconds", &cfg.MaxClockSkewSeconds)
	d.TrimmedString("nonce_replay_store", &cfg.NonceReplayStore)
	d.Bool("replay_fail_closed", &cfg.ReplayFailClosed)
	d.Bool("require_owner_attestation_for_agents", &cfg.RequireOwnerAttestationForAgents)
	d.Field("federated_issuer", func(value any) error {
		sub, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("[extension.%s] federated_issuer must be a table, got %T", Name, value)
		}
		fi, err := decodeFederatedIssuer(sub)
		cfg.FederatedIssuer = fi
		return err
	})
	if err := d.Decode(table); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeFederatedIssuer(table map[string]any) (FederatedIssuerConfig, error) {
	fi := DefaultConfig().FederatedIssuer
	d := registry.ExtensionTable{Name: Name + ".federated_issuer"}
	d.Bool("enabled", &fi.Enabled)
	d.TrimmedString("jwks_url", &fi.JWKSURL)
	d.TrimmedString("issuer", &fi.Issuer)
	d.TrimmedString("audience", &fi.Audience)
	d.PositiveInt("max_voucher_ttl_seconds", &fi.MaxVoucherTTLSeconds)
	if err := d.Decode(table); err != nil {
		return FederatedIssuerConfig{}, err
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
