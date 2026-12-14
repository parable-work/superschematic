package lake

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// OutputConfig is the per-service `outputs.lake` section in schema.config.json.
type OutputConfig struct {
	Enabled       bool     `json:"enabled"`
	Dialect       string   `json:"dialect,omitempty"`
	ManifestPath  string   `json:"manifestPath,omitempty"`
	QueryPath     string   `json:"queryPath,omitempty"`
	MaxRows       int      `json:"maxRows,omitempty"`
	ExcludeTables []string `json:"excludeTables,omitempty"`
}

// ColumnSchema mirrors runtime/http/{typescript,rust}'s LakeColumnSchema.
type ColumnSchema struct {
	Name      string  `json:"name"`
	SQLColumn string  `json:"sqlColumn,omitempty"`
	Type      string  `json:"type"`
	ScalarRef *string `json:"scalarRef,omitempty"`
	Nullable  bool    `json:"nullable"`
}

// TableSchema mirrors runtime/http/{typescript,rust}'s LakeTableSchema.
type TableSchema struct {
	Name            string         `json:"name"`
	SQLTable        string         `json:"sqlTable"`
	PrimaryKey      []string       `json:"primaryKey"`
	UpdatedAtColumn *string        `json:"updatedAtColumn,omitempty"`
	Columns         []ColumnSchema `json:"columns"`
}

// Manifest mirrors runtime/http/{typescript,rust}'s LakeManifest.
type Manifest struct {
	ProtocolVersion string        `json:"protocolVersion"`
	Service         string        `json:"service"`
	Revision        string        `json:"revision"`
	QueryEndpoint   string        `json:"queryEndpoint"`
	Dialect         string        `json:"dialect"`
	Tables          []TableSchema `json:"tables"`
}

var outputJSONSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "enabled": { "type": "boolean" },
    "dialect": { "type": "string", "enum": ["sqlite", "postgres"] },
    "manifestPath": { "type": "string", "minLength": 1 },
    "queryPath": { "type": "string", "minLength": 1 },
    "maxRows": { "type": "integer", "minimum": 1 },
    "excludeTables": { "type": "array", "items": { "type": "string" } }
  }
}`)

func resolveRunConfig(base Config, ctx registry.GenerateContext) (Config, bool, error) {
	cfg := base
	var outCfg OutputConfig
	hasOutput := false
	if ctx.Outputs != nil {
		if raw := ctx.Outputs.Raw[Name]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &outCfg); err != nil {
				return Config{}, false, fmt.Errorf("lake: decode outputs.lake: %w", err)
			}
			hasOutput = true
		}
	}
	if hasOutput {
		if !outCfg.Enabled {
			return cfg, false, nil
		}
		cfg.Enabled = true
		if outCfg.Dialect != "" {
			cfg.Dialect = outCfg.Dialect
		}
		if outCfg.ManifestPath != "" {
			cfg.ManifestPath = outCfg.ManifestPath
		}
		if outCfg.QueryPath != "" {
			cfg.QueryPath = outCfg.QueryPath
		}
		if outCfg.MaxRows > 0 {
			cfg.MaxRows = outCfg.MaxRows
		}
		if len(outCfg.ExcludeTables) > 0 {
			cfg.ExcludeTables = append(slices.Clone(cfg.ExcludeTables), outCfg.ExcludeTables...)
		}
	}
	return cfg, cfg.Enabled, nil
}

func generatorSpec(base Config) registry.GeneratorSpec {
	return registry.GeneratorSpec{
		Name:                  Name,
		Extension:             Name,
		Kinds:                 []string{string(ir.SchemaKindDB)},
		OutputKey:             Name,
		OutputSchema:          outputJSONSchema,
		RendersFieldBehaviors: true,
		Dirs: func(ctx registry.GenerateContext) []string {
			name := ""
			if ctx.Schema != nil {
				name = ctx.Schema.Name
			} else if ctx.Config != nil {
				name = ctx.Config.Name
			}
			if name == "" {
				return nil
			}
			return []string{filepath.Join(ctx.Options.OutputRoot, "lake", name)}
		},
		Enabled: func(ctx registry.GenerateContext) (bool, string) {
			_, enabled, err := resolveRunConfig(base, ctx)
			if err != nil {
				return true, ""
			}
			if !enabled {
				return false, "outputs.lake.enabled is false"
			}
			return true, ""
		},
		Generate: func(ctx registry.GenerateContext) error {
			cfg, enabled, err := resolveRunConfig(base, ctx)
			if err != nil {
				return err
			}
			if !enabled {
				return nil
			}
			manifest := BuildManifest(ctx.Schema, cfg)
			outDir := filepath.Join(ctx.Options.OutputRoot, "lake", ctx.Schema.Name)
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				return fmt.Errorf("lake: mkdir %s: %w", outDir, err)
			}

			manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
			if err != nil {
				return fmt.Errorf("lake: marshal manifest: %w", err)
			}
			manifestJSON = append(manifestJSON, '\n')
			if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestJSON, 0o644); err != nil {
				return fmt.Errorf("lake: write manifest.json: %w", err)
			}

			runtimePkg := ctx.Options.Naming.HTTPRuntimeNpmPackage
			if runtimePkg == "" {
				runtimePkg = registry.DefaultNaming().HTTPRuntimeNpmPackage
			}
			tsContent := renderTypeScriptLakeFile(manifest, cfg, runtimePkg)
			if err := os.WriteFile(filepath.Join(outDir, "lake.ts"), tsContent, 0o644); err != nil {
				return fmt.Errorf("lake: write lake.ts: %w", err)
			}

			rsContent := renderRustLakeFile(manifest, cfg)
			if err := os.WriteFile(filepath.Join(outDir, "lake.rs"), rsContent, 0o644); err != nil {
				return fmt.Errorf("lake: write lake.rs: %w", err)
			}

			if ctx.Result != nil {
				if ctx.Result.Outputs == nil {
					ctx.Result.Outputs = map[string]string{}
				}
				ctx.Result.Outputs[Name] = outDir
			}
			return nil
		},
	}
}

// BuildManifest derives a deterministic LakeManifest from a DB Schema IR.
func BuildManifest(schema *ir.Schema, cfg Config) Manifest {
	excluded := make(map[string]bool, len(cfg.ExcludeTables))
	for _, name := range cfg.ExcludeTables {
		excluded[strings.ToLower(strings.TrimSpace(name))] = true
	}

	typeNames := make([]string, 0, len(schema.Types))
	for name, td := range schema.Types {
		if td == nil || td.Role != ir.RoleDBTable || td.JsonField {
			continue
		}
		if excluded[strings.ToLower(name)] || excluded[toSnakeCase(name)] {
			continue
		}
		typeNames = append(typeNames, name)
	}
	sort.Strings(typeNames)

	tables := make([]TableSchema, 0, len(typeNames))
	for _, typeName := range typeNames {
		td := schema.Types[typeName]
		sqlTable := toSnakeCase(td.Name)
		var primaryKey []string
		var updatedAt *string
		cols := make([]ColumnSchema, 0, len(td.Fields))
		for _, field := range td.Fields {
			if field == nil || field.Secret || field.HasMany || field.ManyToMany || field.Virtual {
				continue
			}
			colName := toSnakeCase(field.Name)
			if field.Relation != nil && !strings.HasSuffix(colName, "_id") {
				colName += "_id"
			}
			colType, scalarRef := mapIRTypeToLakeColumn(field)
			cols = append(cols, ColumnSchema{
				Name:      colName,
				Type:      colType,
				ScalarRef: scalarRef,
				Nullable:  !field.Required,
			})
			if field.Key {
				primaryKey = append(primaryKey, colName)
			}
			if colName == "updated_at" {
				v := colName
				updatedAt = &v
			}
		}
		if len(cols) == 0 {
			continue
		}
		if primaryKey == nil {
			primaryKey = []string{}
		}
		tables = append(tables, TableSchema{
			Name:            sqlTable,
			SQLTable:        sqlTable,
			PrimaryKey:      primaryKey,
			UpdatedAtColumn: updatedAt,
			Columns:         cols,
		})
	}

	revBytes, _ := json.Marshal(tables)
	sum := sha256.Sum256(revBytes)
	dialect := cfg.Dialect
	if dialect == "" {
		dialect = DefaultDialect
	}
	queryPath := cfg.QueryPath
	if queryPath == "" {
		queryPath = DefaultQueryPath
	}

	return Manifest{
		ProtocolVersion: "1",
		Service:         schema.Name,
		Revision:        hex.EncodeToString(sum[:8]),
		QueryEndpoint:   queryPath,
		Dialect:         dialect,
		Tables:          tables,
	}
}

func mapIRTypeToLakeColumn(field *ir.FieldDef) (string, *string) {
	if field.JsonField || field.TypeRef.IsArray || field.TypeRef.IsMap {
		return "json", nil
	}
	ref := strings.TrimSpace(field.TypeRef.Name)
	var scalarRef *string
	if strings.Contains(ref, ".") {
		s := ref
		scalarRef = &s
	}
	lower := strings.ToLower(ref)
	switch {
	case lower == "boolean" || lower == "bool" || strings.HasSuffix(lower, ".boolean"):
		return "boolean", scalarRef
	case lower == "int" || lower == "int32" || lower == "int64" || lower == "integer" ||
		strings.HasSuffix(lower, ".int") || strings.HasSuffix(lower, ".int64") || strings.HasSuffix(lower, ".int32"):
		return "int64", scalarRef
	case lower == "float" || lower == "float64" || lower == "number" || lower == "double" ||
		strings.HasSuffix(lower, ".float") || strings.HasSuffix(lower, ".float64"):
		return "float64", scalarRef
	case strings.HasSuffix(lower, ".datetime") || strings.HasSuffix(lower, ".timestamp") || lower == "datetime" || lower == "timestamp":
		return "timestamp", scalarRef
	case strings.HasSuffix(lower, ".date") || lower == "date":
		return "date", scalarRef
	case strings.HasSuffix(lower, ".json") || lower == "json":
		return "json", scalarRef
	default:
		return "string", scalarRef
	}
}

func toSnakeCase(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if r == '-' || r == ' ' {
			b.WriteByte('_')
			continue
		}
		if unicode.IsUpper(r) {
			if i > 0 && runes[i-1] != '_' && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func renderTypeScriptLakeFile(manifest Manifest, cfg Config, runtimePkg string) []byte {
	manifestJSON, _ := json.MarshalIndent(manifest, "", "  ")
	manifestPath := cfg.ManifestPath
	if manifestPath == "" {
		manifestPath = DefaultManifestPath
	}
	maxRows := cfg.MaxRows
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}

	var buf bytes.Buffer
	buf.WriteString("// Code generated by lake extension. DO NOT EDIT.\n\n")
	buf.WriteString("import type { Hono } from 'hono';\n")
	fmt.Fprintf(&buf, "import {\n")
	fmt.Fprintf(&buf, "  createLakeRoutes,\n")
	fmt.Fprintf(&buf, "  type LakeManifest,\n")
	fmt.Fprintf(&buf, "  type LakeQueryExecutor,\n")
	fmt.Fprintf(&buf, "  type LakeRoutesOptions,\n")
	fmt.Fprintf(&buf, "} from '%s/lake';\n\n", runtimePkg)

	fmt.Fprintf(&buf, "export const LAKE_MANIFEST_PATH = %s;\n", tsutil.QuoteDouble(manifestPath))
	fmt.Fprintf(&buf, "export const LAKE_QUERY_PATH = %s;\n", tsutil.QuoteDouble(manifest.QueryEndpoint))
	fmt.Fprintf(&buf, "export const LAKE_MAX_ROWS = %d;\n\n", maxRows)

	buf.WriteString("export const LAKE_MANIFEST: LakeManifest = ")
	buf.Write(manifestJSON)
	buf.WriteString(" as const;\n\n")

	buf.WriteString("export function createAppLakeRoutes(\n")
	buf.WriteString("  execute: LakeQueryExecutor,\n")
	buf.WriteString("  options: Omit<LakeRoutesOptions, 'manifest' | 'execute'> = {},\n")
	buf.WriteString("): Hono {\n")
	buf.WriteString("  return createLakeRoutes({\n")
	buf.WriteString("    manifest: LAKE_MANIFEST,\n")
	buf.WriteString("    execute,\n")
	buf.WriteString("    manifestPath: LAKE_MANIFEST_PATH,\n")
	buf.WriteString("    queryPath: LAKE_QUERY_PATH,\n")
	buf.WriteString("    maxRows: LAKE_MAX_ROWS,\n")
	buf.WriteString("    ...options,\n")
	buf.WriteString("  });\n")
	buf.WriteString("}\n")
	return buf.Bytes()
}

func renderRustLakeFile(manifest Manifest, cfg Config) []byte {
	manifestJSON, _ := json.Marshal(manifest)
	manifestPath := cfg.ManifestPath
	if manifestPath == "" {
		manifestPath = DefaultManifestPath
	}
	maxRows := cfg.MaxRows
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}

	var buf bytes.Buffer
	buf.WriteString("//! Code generated by lake extension. DO NOT EDIT.\n\n")
	buf.WriteString("use std::sync::Arc;\n\n")
	buf.WriteString("use superschematic_http_runtime::lake::{LakeHandler, LakeManifest, LakeQueryExecutor};\n")
	buf.WriteString("#[cfg(feature = \"server\")]\n")
	buf.WriteString("use superschematic_http_runtime::lake::lake_router;\n\n")

	fmt.Fprintf(&buf, "pub const LAKE_MANIFEST_PATH: &str = %s;\n", rustutil.Quote(manifestPath))
	fmt.Fprintf(&buf, "pub const LAKE_QUERY_PATH: &str = %s;\n", rustutil.Quote(manifest.QueryEndpoint))
	fmt.Fprintf(&buf, "pub const LAKE_MAX_ROWS: usize = %d;\n\n", maxRows)

	fmt.Fprintf(&buf, "pub const LAKE_MANIFEST_JSON: &str = %s;\n\n", rustutil.Quote(string(manifestJSON)))

	buf.WriteString("pub fn lake_manifest() -> LakeManifest {\n")
	buf.WriteString("    serde_json::from_str(LAKE_MANIFEST_JSON).expect(\"generated lake manifest is valid JSON\")\n")
	buf.WriteString("}\n\n")

	buf.WriteString("pub fn app_lake_handler(\n")
	buf.WriteString("    executor: Arc<dyn LakeQueryExecutor>,\n")
	buf.WriteString("    bearer_token: impl Into<String>,\n")
	buf.WriteString(") -> Arc<LakeHandler> {\n")
	buf.WriteString("    Arc::new(\n")
	buf.WriteString("        LakeHandler::new(lake_manifest(), executor, bearer_token)\n")
	buf.WriteString("            .with_max_rows(LAKE_MAX_ROWS)\n")
	buf.WriteString("            .with_paths(LAKE_MANIFEST_PATH, LAKE_QUERY_PATH),\n")
	buf.WriteString("    )\n")
	buf.WriteString("}\n\n")

	buf.WriteString("#[cfg(feature = \"server\")]\n")
	buf.WriteString("pub fn app_lake_router(handler: Arc<LakeHandler>) -> axum::Router {\n")
	buf.WriteString("    lake_router(handler)\n")
	buf.WriteString("}\n")
	return buf.Bytes()
}
