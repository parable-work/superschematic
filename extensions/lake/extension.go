// Package lake is the official Live Data Lake generator extension for
// superschematic. It inspects a DB service's Schema IR tables (omitting
// @secret fields and configured excluded tables) and generates:
//
//   - manifest.json (the /.well-known/superschematic-lake JSON contract);
//   - lake.ts (TypeScript Hono router wired over @superschematic/http-runtime/lake);
//   - lake.rs (Rust Axum router wired over superschematic_http_runtime::lake).
package lake

import "github.com/parable-work/superschematic/registry"

// Name is the extension, config table, and output key name.
const Name = "lake"

// Extension implements registry.Extension for the live lake generator.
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
	return r.RegisterGenerator(generatorSpec(cfg))
}
