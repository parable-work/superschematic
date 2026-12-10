// Package oidc is the official OpenID Connect / OAuth 2.1 AuthProvider
// extension for superschematic. It registers:
//
//   - strict decoding of [extension.oidc] in superschematic.toml;
//   - the "oidc" AuthProvider rendering TypeScript (Hono, tsrestgen) and
//     Rust (Axum, rustrestgen) server wiring over the provider-neutral
//     oidc runtime modules (ES256 local JWKS verification + PKCE S256 BFF
//     routes + AES-256-GCM encrypted HTTP-only session cookies);
//   - an OpenAPIHook adding Bearer and OpenID Connect security schemes when
//     auth_provider = "oidc" is selected.
package oidc

import "github.com/parable-work/superschematic/registry"

// Name is the extension and auth_provider registry key.
const Name = "oidc"

// Extension implements registry.Extension for oidc.
type Extension struct{}

var _ registry.Extension = Extension{}

// Name implements registry.Extension.
func (Extension) Name() string { return Name }

// Register implements registry.Extension.
func (Extension) Register(r *registry.Registry) error {
	cfg, err := DecodeConfig(r.ExtensionConfig(Name))
	if err != nil {
		return err
	}
	if err := registerOpenAPIHook(r, cfg); err != nil {
		return err
	}
	return r.RegisterAuthProvider(Provider{Config: cfg})
}
