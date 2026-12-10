package lake

import (
	"fmt"
	"slices"
	"strings"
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
	if len(table) == 0 {
		return cfg, nil
	}
	for key, val := range table {
		switch key {
		case "enabled":
			b, ok := val.(bool)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] enabled must be a boolean, got %T", Name, val)
			}
			cfg.Enabled = b
		case "dialect":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] dialect must be a string, got %T", Name, val)
			}
			s = strings.ToLower(strings.TrimSpace(s))
			if s != "sqlite" && s != "postgres" {
				return Config{}, fmt.Errorf("[extension.%s] dialect must be \"sqlite\" or \"postgres\", got %q", Name, s)
			}
			cfg.Dialect = s
		case "manifest_path":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] manifest_path must be a string, got %T", Name, val)
			}
			s = strings.TrimSpace(s)
			if !strings.HasPrefix(s, "/") {
				return Config{}, fmt.Errorf("[extension.%s] manifest_path must start with '/'", Name)
			}
			cfg.ManifestPath = s
		case "query_path":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] query_path must be a string, got %T", Name, val)
			}
			s = strings.TrimSpace(s)
			if !strings.HasPrefix(s, "/") {
				return Config{}, fmt.Errorf("[extension.%s] query_path must start with '/'", Name)
			}
			cfg.QueryPath = s
		case "max_rows":
			n, err := decodePositiveInt(val, "max_rows")
			if err != nil {
				return Config{}, err
			}
			cfg.MaxRows = n
		case "exclude_tables":
			list, err := decodeStringSlice(val, "exclude_tables")
			if err != nil {
				return Config{}, err
			}
			cfg.ExcludeTables = list
		default:
			return Config{}, fmt.Errorf(
				"[extension.%s] unknown key %q (known: enabled, dialect, manifest_path, query_path, max_rows, exclude_tables)",
				Name,
				key,
			)
		}
	}
	return cfg, nil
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
	if n < 1 {
		return 0, fmt.Errorf("[extension.%s] %s must be positive, got %d", Name, key, n)
	}
	return int(n), nil
}
