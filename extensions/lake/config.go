package lake

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

const (
	// DefaultDialect is the default SQL dialect compiled by generated lake routes.
	DefaultDialect = "sqlite"

	// DefaultManifestPath is the default well-known manifest route.
	DefaultManifestPath = "/.well-known/superschematic-lake"

	// DefaultQueryPath is the default read-only query route.
	DefaultQueryPath = "/_lake/query"

	// DefaultMaxRows is the default upper bound on rows returned per query.
	DefaultMaxRows = 10000
)

// Config is the strictly decoded [extension.lake] table from superschematic.toml.
type Config struct {
	Enabled       bool
	Dialect       string
	ManifestPath  string
	QueryPath     string
	MaxRows       int
	ExcludeTables []string
}

// DefaultConfig returns the default lake extension configuration.
func DefaultConfig() Config {
	return Config{
		Dialect:      DefaultDialect,
		ManifestPath: DefaultManifestPath,
		QueryPath:    DefaultQueryPath,
		MaxRows:      DefaultMaxRows,
	}
}

// DecodeConfig strictly decodes [extension.lake] from superschematic.toml.
func DecodeConfig(table map[string]any) (Config, error) {
	cfg := DefaultConfig()
	d := registry.ExtensionTable{Name: Name}
	d.Bool("enabled", &cfg.Enabled)
	d.TrimmedString("dialect", &cfg.Dialect, func(s string) error {
		s = strings.ToLower(s)
		if s != "sqlite" && s != "postgres" {
			return fmt.Errorf("[extension.%s] dialect must be \"sqlite\" or \"postgres\", got %q", Name, s)
		}
		return nil
	})
	path := func(key string) func(string) error {
		return func(s string) error {
			if !strings.HasPrefix(s, "/") {
				return fmt.Errorf("[extension.%s] %s must start with '/'", Name, key)
			}
			return nil
		}
	}
	d.TrimmedString("manifest_path", &cfg.ManifestPath, path("manifest_path"))
	d.TrimmedString("query_path", &cfg.QueryPath, path("query_path"))
	d.PositiveInt("max_rows", &cfg.MaxRows)
	d.Strings("exclude_tables", &cfg.ExcludeTables)
	if err := d.Decode(table); err != nil {
		return Config{}, err
	}
	cfg.Dialect = strings.ToLower(cfg.Dialect)
	return cfg, nil
}
