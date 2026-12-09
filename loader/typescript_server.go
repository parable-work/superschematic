package loader

import (
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// typeScriptServer reads whether the build serves an API in TypeScript
// (verify.Input.TypeScriptServer): an API whose server is enabled with the
// language TYPESCRIPT. The generators own the outputs block and its checks,
// so a block they would refuse is read as far as it names these.
func typeScriptServer(cfg *schemaconfig.SchemaConfig) bool {
	if cfg == nil || cfg.Kind != ir.SchemaKindAPI {
		return false
	}
	api, _ := cfg.Outputs["api"].(map[string]any)
	enabled, _ := api["enabled"].(bool)
	language, _ := api["language"].(string)
	return enabled && strings.EqualFold(language, registry.APILanguageTypeScript)
}

// mcpServer reads whether the config's enabled API server serves MCP
// (verify.Input.MCPServer): outputs.api.mcp.
func mcpServer(cfg *schemaconfig.SchemaConfig) bool {
	if cfg == nil || cfg.Kind != ir.SchemaKindAPI {
		return false
	}
	api, _ := cfg.Outputs["api"].(map[string]any)
	enabled, _ := api["enabled"].(bool)
	mcp, _ := api["mcp"].(bool)
	return enabled && mcp
}

// mcpInstructions reads the API server's standing MCP instructions
// (verify.Input.MCPInstructions): outputs.api.mcpInstructions.
func mcpInstructions(cfg *schemaconfig.SchemaConfig) string {
	if cfg == nil || cfg.Kind != ir.SchemaKindAPI {
		return ""
	}
	api, _ := cfg.Outputs["api"].(map[string]any)
	instructions, _ := api["mcpInstructions"].(string)
	return instructions
}

// databaseDialects reads the dialects the config of a TypeScript API's
// database lists (verify.Input.DatabaseDialects), from the DB service
// beside the API's, where the build reads a database's config too (its
// LoadDependencyConfig): the first is the database the server opens (D64).
// It reads nothing for an API that is no TypeScript server or serves no
// @tableOperation, whose database the loader did not read, or whose
// database has no config beside it, which leaves the rules over the
// dialects unchecked.
func databaseDialects(servicePath string, schema, database *ir.Schema, typeScript bool, reg *registry.Registry) []string {
	if !typeScript || database == nil || !schema.HasTableOperations() {
		return nil
	}
	db, _, ok := schema.Database()
	if !ok {
		return nil
	}
	dir := filepath.Join(servicePath, "..", db)
	_, form, ok, err := schemaconfig.Locate(dir)
	if err != nil || !ok {
		return nil
	}
	var cfg *schemaconfig.SchemaConfig
	if form == schemaconfig.FormTS {
		cfg, err = tsreader.ReadServiceConfig(dir, reg)
	} else {
		cfg, err = schemaconfig.ReadFile(dir, reg)
	}
	if err != nil {
		return nil
	}
	return sqlDialects(cfg)
}
