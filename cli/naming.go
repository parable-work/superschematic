package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/registry"
)

// addNamingFlag registers --naming, the naming config file a command reads,
// into path. def, in parentheses, says which file it reads without one.
func addNamingFlag(cmd *cobra.Command, path *string, def string) {
	cmd.Flags().StringVar(path, "naming", "", "naming config file "+def)
}

// resolveNaming loads the naming configuration for a command. The loader and
// the generators receive the returned value as an option; the schema writer
// and schemadeps have no options path, so it is also installed as the
// process-wide active naming for them.
//
// explicitPath (the --naming flag) wins when set; otherwise the file is
// <schemasRoot>/superschematic.toml. A missing file yields the defaults.
func resolveNaming(explicitPath, schemasRoot string) (naming.Naming, error) {
	var (
		names naming.Naming
		err   error
	)
	if explicitPath != "" {
		names, err = naming.LoadFile(explicitPath)
	} else {
		names, err = naming.Load(schemasRoot)
	}
	if err != nil {
		return naming.Naming{}, err
	}
	naming.SetActive(names)
	return names, nil
}

// openNaming resolves the naming of the schemas root (resolveNaming), any
// declared [imports] (injecting import-backed [tasks.sections.*] and
// materializing TypeScript sentinels), and the registry the app assembles with
// it, the start of every command that reads a project.
func (a *app) openNaming(explicitPath, schemasRoot string) (naming.Naming, *registry.Registry, error) {
	names, reg, _, err := a.openNamingWithImports(context.Background(), explicitPath, schemasRoot)
	return names, reg, err
}

// openNamingWithImports is openNaming, also returning the resolved imports map
// for commands that consume imported services (build, build-all, stack).
func (a *app) openNamingWithImports(ctx context.Context, explicitPath, schemasRoot string) (naming.Naming, *registry.Registry, map[string]*imports.ResolvedImport, error) {
	return a.openNamingForServices(ctx, explicitPath, schemasRoot, nil)
}

// openNamingForServices resolves the naming and only the [imports.*] aliases
// actually referenced by serviceDirs (when serviceDirs is non-empty), avoiding
// unnecessary network/cache resolution when building unrelated local services
// or isolated test fixtures. Pass nil serviceDirs to resolve every declared
// import.
func (a *app) openNamingForServices(ctx context.Context, explicitPath, schemasRoot string, serviceDirs []string) (naming.Naming, *registry.Registry, map[string]*imports.ResolvedImport, error) {
	names, err := resolveNaming(explicitPath, schemasRoot)
	if err != nil {
		return naming.Naming{}, nil, nil, err
	}
	var resolved map[string]*imports.ResolvedImport
	if len(names.Imports) > 0 {
		var onlyAliases []string
		shouldResolve := true
		if len(serviceDirs) > 0 {
			onlyAliases = detectReferencedImportAliases(names, serviceDirs)
			shouldResolve = len(onlyAliases) > 0
		}
		if shouldResolve {
			root := schemasRoot
			if root == "" {
				root = names.Dir()
			}
			resolved, _, err = imports.ResolveAll(ctx, imports.ResolveOptions{
				SchemasRoot: root,
				Naming:      names,
				OnlyAliases: onlyAliases,
				Materialize: root != "",
			})
			if err != nil {
				return naming.Naming{}, nil, nil, err
			}
			if err := imports.ApplyTaskSections(&names, resolved); err != nil {
				return naming.Naming{}, nil, nil, err
			}
			naming.SetActive(names)
		}
	}
	reg, err := a.resolveRegistry(names)
	if err != nil {
		return naming.Naming{}, nil, nil, err
	}
	return names, reg, resolved, nil
}

// detectReferencedImportAliases scans serviceDirs' schema configs and sources
// with lightweight text matching to determine which [imports.<alias>] entries
// are needed for this build.
func detectReferencedImportAliases(names naming.Naming, serviceDirs []string) []string {
	if len(names.Imports) == 0 || len(serviceDirs) == 0 {
		return nil
	}
	needed := map[string]bool{}
	allAliases := func() []string {
		out := make([]string, 0, len(names.Imports))
		for k := range names.Imports {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}

	knownScopes := map[string]bool{
		"@superschematic/": true,
	}
	if names.NpmScope != "" {
		knownScopes[names.NpmScope+"/"] = true
	}
	for _, pkg := range names.AuthoringPackages {
		if strings.HasPrefix(pkg, "@") {
			if idx := strings.Index(pkg, "/"); idx > 0 {
				knownScopes[pkg[:idx+1]] = true
			}
		}
	}

	// A module of an unknown scope could belong to any declared import.
	importsUnknownScope := func(source []byte) bool {
		for _, m := range configImportPattern.FindAllStringSubmatch(string(source), -1) {
			spec := m[1]
			if idx := strings.Index(spec, "/"); strings.HasPrefix(spec, "@") && idx > 0 && !knownScopes[spec[:idx+1]] {
				return true
			}
		}
		return false
	}

	for _, dir := range serviceDirs {
		// Check schema.config.{ts,json,yaml} for Stack/Tasks kind or explicit import refs.
		for _, cfgName := range []string{"schema.config.ts", "schema.config.json", "schema.config.yaml", "schema.config.yml"} {
			data, err := os.ReadFile(filepath.Join(dir, cfgName))
			if err != nil {
				continue
			}
			if bytes.Contains(data, []byte("SchemaKind.Stack")) || bytes.Contains(data, []byte(`"Stack"`)) || bytes.Contains(data, []byte(`'Stack'`)) || bytes.Contains(data, []byte("kind: Stack")) {
				return allAliases()
			}
			if bytes.Contains(data, []byte("SchemaKind.Tasks")) || bytes.Contains(data, []byte(`"Tasks"`)) || bytes.Contains(data, []byte(`'Tasks'`)) || bytes.Contains(data, []byte("kind: Tasks")) {
				for _, sec := range names.Tasks.Sections {
					if sec.From != "" {
						needed[sec.From] = true
					}
				}
			}
			for alias := range names.Imports {
				if bytes.Contains(data, []byte(`"`+alias+`"`)) || bytes.Contains(data, []byte(`'`+alias+`'`)) || bytes.Contains(data, []byte("import: "+alias)) {
					needed[alias] = true
				}
			}
			// A TypeScript config names an import's service by its handle.
			if strings.HasSuffix(cfgName, ".ts") && importsUnknownScope(data) {
				return allAliases()
			}
		}
		// Scan src/ files for scoped imports outside local/authoring scopes.
		srcDir := filepath.Join(dir, "src")
		_ = filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".ts") {
				return nil
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil
			}
			if importsUnknownScope(data) {
				for alias := range names.Imports {
					needed[alias] = true
				}
				return filepath.SkipAll
			}
			return nil
		})
	}
	if len(needed) == 0 {
		return nil
	}
	out := make([]string, 0, len(needed))
	for k := range needed {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// flagRegistry is the registry of a command that reads no project: it
// assembles with the built-in names, or with the file --naming names
// (explicitPath) when it is set.
func (a *app) flagRegistry(explicitPath string) (*registry.Registry, error) {
	names := naming.Default()
	if explicitPath != "" {
		var err error
		if names, err = resolveNaming(explicitPath, ""); err != nil {
			return nil, err
		}
	}
	return a.resolveRegistry(names)
}

// openedService is a service directory a command opened: its absolute
// path, its schemas root (the services directory's parent), and the naming
// and registry resolved there.
type openedService struct {
	dir         string
	schemasRoot string
	names       naming.Naming
	reg         *registry.Registry
}

// openService opens the service directory servicePath, which must exist,
// with the naming of its schemas root, or of the file --naming names
// (namingPath).
func (a *app) openService(servicePath, namingPath string) (*openedService, error) {
	dir, err := filepath.Abs(servicePath)
	if err != nil {
		return nil, fmt.Errorf("resolving service path: %w", err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("service directory not found: %s", servicePath)
	}
	s := &openedService{dir: dir, schemasRoot: filepath.Dir(filepath.Dir(dir))}
	if s.names, s.reg, err = a.openNaming(namingPath, s.schemasRoot); err != nil {
		return nil, err
	}
	return s, nil
}
