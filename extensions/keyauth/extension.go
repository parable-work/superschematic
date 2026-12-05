// Package keyauth is the official cryptographic identity AuthProvider extension
// for superschematic (#929). It registers:
//
//   - strict decoding of [extension.keyauth] and [extension.keyauth.federated_issuer]
//     in superschematic.toml;
//   - the @publicKeyBindings() DB table decorator (from @superschematic/keyauth)
//     that auto-fills id, pubkey, algorithm, principal_id, principal_kind,
//     pinned_owner_pubkey, revoked_at, and created_at;
//   - the "keyauth" AuthProvider rendering Go (apigen), TypeScript (tsrestgen),
//     and Rust (rustrestgen) server wiring over the provider-neutral keysig
//     runtime packages;
//   - an OpenAPIHook adding the KeySig HTTP security scheme when
//     auth_provider = "keyauth" is selected.
package keyauth

import "github.com/parable-work/superschematic/registry"

// Name is the extension and auth_provider registry key.
const Name = "keyauth"

// Extension implements registry.Extension for keyauth.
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
	if err := registerDecorator(r); err != nil {
		return err
	}
	if err := registerOpenAPIHook(r, cfg); err != nil {
		return err
	}
	return r.RegisterAuthProvider(Provider{Config: cfg})
}
