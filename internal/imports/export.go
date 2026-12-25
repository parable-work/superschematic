package imports

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sentinel"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// ExportOptions configures exporting a Superschematic schema tree into a
// portable Bundle.
type ExportOptions struct {
	// ServicesRoot is the directory containing service subdirectories
	// (<schemas-root>/services).
	ServicesRoot string

	// NamingPath optionally overrides <schemas-root>/superschematic.toml.
	NamingPath string

	// Repo, Rev, and Tag stamp provenance into Bundle.Source.
	Repo string
	Rev  string
	Tag  string

	// Artifacts maps service name -> deployable key -> prebuilt image artifact.
	Artifacts map[string]map[string]BundleArtifact

	// Images maps auxiliary runtime image names -> digest-pinned image refs.
	Images map[string]string

	// IncludeMigrations generates per-dialect SQL files for DB services and
	// embeds them into BundleService.Migrations.
	IncludeMigrations bool

	// Registry optionally overrides the core registry used to load the tree.
	// When nil, Export assembles a fresh CoreRegistry for the tree's own naming
	// so consumer extensions never bleed into exported bundles.
	Registry *registry.Registry

	// EnsureSentinels controls whether Export writes missing sentinels in the
	// source tree before discovery. Defaults to false for read-only checkouts;
	// set true when exporting a writable repository tree.
	EnsureSentinels bool
}

// Export reads a Superschematic schemas tree using its own superschematic.toml
// and returns a deterministic, portable Bundle.
func Export(opts ExportOptions) (*Bundle, error) {
	servicesRoot, err := filepath.Abs(opts.ServicesRoot)
	if err != nil {
		return nil, fmt.Errorf("export: resolve services root: %w", err)
	}
	schemasRoot := filepath.Dir(servicesRoot)

	var names naming.Naming
	if opts.NamingPath != "" {
		names, err = naming.LoadFile(opts.NamingPath)
	} else {
		names, err = naming.Load(schemasRoot)
	}
	if err != nil {
		return nil, fmt.Errorf("export: load naming: %w", err)
	}

	reg := opts.Registry
	if reg == nil {
		reg = generator.CoreRegistry(names)
	}

	if opts.EnsureSentinels {
		if err := buildplan.EnsureSentinels(servicesRoot, reg, io.Discard); err != nil {
			return nil, fmt.Errorf("export: ensure sentinels: %w", err)
		}
	}

	tempOut, err := os.MkdirTemp("", "superschematic-export-*")
	if err != nil {
		return nil, fmt.Errorf("export: temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempOut) }()

	services, err := buildplan.DiscoverWith(servicesRoot, tempOut, reg)
	if err != nil {
		return nil, fmt.Errorf("export: discover services in %s: %w", servicesRoot, err)
	}

	catalog := make(map[string]registry.SchemaCatalogEntry, len(services))
	byName := make(map[string]buildplan.Service, len(services))
	for _, svc := range services {
		catalog[svc.Name] = registry.SchemaCatalogEntry{Kind: string(svc.Config.Kind), AuthDB: svc.Config.AuthDB}
		byName[svc.Name] = svc
	}

	loadOpts := []loader.Option{
		loader.WithSchemaCatalog(catalog),
		loader.WithNaming(names),
		loader.WithRegistry(reg),
	}

	loadedSchemas := make(map[string]*ir.Schema, len(services))
	loadDep := func(name string) (*ir.Schema, error) {
		if s, ok := loadedSchemas[name]; ok {
			return s, nil
		}
		svc, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("dependency service %q not found in %s", name, servicesRoot)
		}
		s, _, err := loader.LoadServiceWithConfig(svc.Dir, loadOpts...)
		if err != nil {
			return nil, err
		}
		loadedSchemas[name] = s
		return s, nil
	}

	b := &Bundle{
		Version: BundleVersion,
		Source: BundleSource{
			Repo:          opts.Repo,
			Rev:           opts.Rev,
			Tag:           opts.Tag,
			NpmScope:      names.NpmScope,
			DerivedFields: names.DerivedFields.FieldNames(),
		},
		Services: map[string]*BundleService{},
	}
	if len(opts.Images) > 0 {
		b.Images = make(map[string]string, len(opts.Images))
		for k, v := range opts.Images {
			b.Images[k] = v
		}
	}

	// Export task sections declared directly by this repository.
	for _, secName := range sortedKeys(names.Tasks.Sections) {
		sec := names.Tasks.Sections[secName]
		fileBytes, taskBytes, loaded := sec.Schemas()
		if !loaded {
			continue
		}
		if b.TaskSections == nil {
			b.TaskSections = map[string]BundleTaskSection{}
		}
		bts := BundleTaskSection{}
		if len(fileBytes) > 0 {
			bts.File = json.RawMessage(slices.Clone(fileBytes))
		}
		if len(taskBytes) > 0 {
			bts.Task = json.RawMessage(slices.Clone(taskBytes))
		}
		b.TaskSections[secName] = bts
	}

	for _, svc := range services {
		// Stack and Tasks are repository-local orchestration services, not
		// reusable exported service units.
		if svc.Config.Kind == ir.SchemaKindStack || svc.Config.Kind == ir.SchemaKindTasks {
			continue
		}
		schema, cfg, err := loader.LoadServiceWithConfig(svc.Dir, loadOpts...)
		if err != nil {
			return nil, fmt.Errorf("export: load %s: %w", svc.Name, err)
		}
		loadedSchemas[svc.Name] = schema

		bs := &BundleService{
			Schema: schema,
			Config: cfg,
		}
		if arts := opts.Artifacts[svc.Name]; len(arts) > 0 {
			bs.Artifacts = make(map[string]BundleArtifact, len(arts))
			for k, v := range arts {
				bs.Artifacts[k] = v
			}
		}

		if opts.IncludeMigrations && cfg.Kind == ir.SchemaKindDB {
			migrations, err := exportDBMigrations(schema, cfg, tempOut, names, reg, loadDep)
			if err != nil {
				return nil, fmt.Errorf("export: migrations for %s: %w", svc.Name, err)
			}
			if len(migrations) > 0 {
				bs.Migrations = migrations
			}
		}

		b.Services[svc.Name] = bs
	}

	// Render minimal TypeScript declaration stubs for each exported service so
	// consumers have full type checking for @envVars, enums, and shared shapes.
	tsFiles := renderBundleTypeScript(b)
	if len(tsFiles) > 0 {
		b.TypeScript = tsFiles
	}

	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("export: validate bundle: %w", err)
	}
	return b, nil
}

func exportDBMigrations(
	schema *ir.Schema,
	cfg *schemaconfig.SchemaConfig,
	outRoot string,
	names naming.Naming,
	reg *registry.Registry,
	loadDep func(string) (*ir.Schema, error),
) (map[string]map[string]string, error) {
	// Run SQL generation for this DB service into temp outRoot. DB configs
	// require outputs.types.go to satisfy the Go ORM dependency check.
	sqlCfg := *cfg
	sqlCfg.Outputs = map[string]any{
		"types": map[string]any{
			"go": map[string]any{"enabled": true},
		},
	}
	if sqlOut, ok := cfg.Outputs["sql"]; ok {
		sqlCfg.Outputs["sql"] = sqlOut
	}
	_, err := generator.Run(schema, &sqlCfg, generator.Options{
		OutputRoot:     outRoot,
		Naming:         names,
		Registry:       reg,
		LoadDependency: loadDep,
		SkipFormat:     true,
	})
	if err != nil {
		return nil, err
	}
	sqlDir := filepath.Join(outRoot, "sql", schema.Name)
	if _, err := os.Stat(sqlDir); err != nil {
		return nil, nil
	}
	out := map[string]map[string]string{}
	err = filepath.WalkDir(sqlDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".sql") {
			return walkErr
		}
		rel, err := filepath.Rel(sqlDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		dialect := "postgres"
		if strings.HasPrefix(rel, "sqlite/") || strings.Contains(rel, "sqlite") {
			dialect = "sqlite"
		}
		if out[dialect] == nil {
			out[dialect] = map[string]string{}
		}
		out[dialect][rel] = string(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// renderBundleTypeScript synthesizes lightweight TypeScript declaration files
// (enums, object/input/envVars types) for each exported service so consumers
// get tsc autocomplete on `@envVars` and shared types without needing the
// upstream repo's source files.
func renderBundleTypeScript(b *Bundle) map[string]string {
	files := map[string]string{}
	for _, svcName := range sortedKeys(b.Services) {
		svc := b.Services[svcName]
		if svc == nil || svc.Schema == nil {
			continue
		}
		schema := svc.Schema
		var buf strings.Builder
		buf.WriteString("// Code generated by superschematic export. DO NOT EDIT.\n")
		buf.WriteString("import type { Default, Nullable, Secret, Runtime } from \"@superschematic/schema\";\n\n")

		for _, enumName := range sortedKeys(schema.Enums) {
			en := schema.Enums[enumName]
			if en == nil {
				continue
			}
			fmt.Fprintf(&buf, "export enum %s {\n", en.Name)
			for _, v := range en.Values {
				wire := v.SerializedAs
				if wire == "" {
					wire = v.Name
				}
				fmt.Fprintf(&buf, "  %s = %q,\n", v.Name, wire)
			}
			buf.WriteString("}\n\n")
		}

		for _, typeName := range sortedKeys(schema.Types) {
			td := schema.Types[typeName]
			if td == nil || td.Role == ir.RoleAPIOperationSet {
				continue
			}
			extClause := ""
			if td.Extends != "" {
				if _, ok := schema.Types[td.Extends]; ok {
					extClause = " extends " + td.Extends
				}
			}
			fmt.Fprintf(&buf, "export abstract class %s%s {\n", td.Name, extClause)
			for _, field := range td.Fields {
				if field == nil || field.HTTPMethod != "" {
					continue
				}
				tsType := fieldDeclType(schema, field)
				fmt.Fprintf(&buf, "  %s: %s;\n", field.Name, tsType)
			}
			buf.WriteString("}\n\n")
		}

		for _, unionName := range sortedKeys(schema.Unions) {
			u := schema.Unions[unionName]
			if u == nil || len(u.Types) == 0 {
				continue
			}
			fmt.Fprintf(&buf, "export type %s = %s;\n", u.Name, strings.Join(u.Types, " | "))
		}

		files[svcName+"/types.d.ts"] = buf.String()
	}
	return files
}

func fieldDeclType(schema *ir.Schema, f *ir.FieldDef) string {
	base := "string"
	switch f.TypeRef.Name {
	case "string":
		base = "string"
	case "number":
		base = "number"
	case "boolean":
		base = "boolean"
	default:
		if _, ok := schema.Enums[f.TypeRef.Name]; ok {
			base = f.TypeRef.Name
		} else if _, ok := schema.Types[f.TypeRef.Name]; ok {
			base = f.TypeRef.Name
		} else if _, ok := schema.Unions[f.TypeRef.Name]; ok {
			base = f.TypeRef.Name
		} else if sc, ok := schema.Scalars[f.TypeRef.Name]; ok && sc != nil {
			switch sc.TypeMappings["json_schema"] {
			case "integer", "number":
				base = "number"
			case "boolean":
				base = "boolean"
			case "object":
				base = "Record<string, unknown>"
			case "array":
				base = "unknown[]"
			default:
				base = "string"
			}
		}
	}
	if f.TypeRef.IsArrayOfArrays {
		base += "[][]"
	} else if f.TypeRef.IsArray {
		base += "[]"
	}
	if f.Secret {
		base = fmt.Sprintf("Secret<%s>", base)
	}
	if f.Runtime {
		base = fmt.Sprintf("Runtime<%s>", base)
	}
	if !f.Required {
		base = fmt.Sprintf("Nullable<%s>", base)
	}
	if f.Default != nil {
		if base == "string" || strings.HasPrefix(base, "Nullable<string>") {
			base = fmt.Sprintf("Default<%s, %q>", base, *f.Default)
		} else {
			base = fmt.Sprintf("Default<%s, %s>", base, *f.Default)
		}
	}
	return base
}

// ConfigTypeForBundle returns a sentinel.ConfigType pointing at the
// materialized types.d.ts for an imported API service's @envVars class.
func ConfigTypeForBundle(schema *ir.Schema) *sentinel.ConfigType {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	envType, err := schema.EnvVarsType()
	if err != nil || envType == nil {
		return nil
	}
	return &sentinel.ConfigType{Name: envType.Name, Module: "./types"}
}
