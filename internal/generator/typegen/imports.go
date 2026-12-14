package typegen

import (
	"path"
	"slices"
	"sort"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// resolvedImports holds the classified import surface of a schema: aliases
// for dependency-owned enums, types, and unions, plus the Go imports they
// require. Imported scalars need no aliases; scalar symbols resolve through
// the shared superscalar import that every generated module already carries.
type resolvedImports struct {
	enums   []ImportedEnumInfo
	types   []ImportedTypeInfo
	unions  []ImportedUnionInfo
	imports []ModuleImport

	// modulePaths maps dependency service name to its generated Go module
	// path, for go.mod require/replace emission.
	modulePaths map[string]string
}

// moduleDependencies returns the sorted Go module paths of all dependency
// modules actually used by aliases, excluding the module itself.
func (r *resolvedImports) moduleDependencies(selfModulePath string) []string {
	var deps []string
	for _, modPath := range r.modulePaths {
		if modPath == selfModulePath {
			continue
		}
		deps = append(deps, modPath)
	}
	sort.Strings(deps)
	return deps
}

// ImportedDependencies returns the sorted names of the dependency services
// whose Go types modules the types module of schema imports: the ones it
// takes an enum, a union or an object type from. Imported scalars resolve
// through superscalar and import no module. deps holds the loaded schema of
// every service schema imports from.
func ImportedDependencies(schema *ir.Schema, deps map[string]*ir.Schema) ([]string, error) {
	imported, err := resolveImports(schema, Options{Dependencies: deps})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(imported.modulePaths))
	for name := range imported.modulePaths {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// DependencyServiceName extracts the service name from a schema import
// package (e.g. "@schemas/web-db" -> "web-db"); it is
// codegen.DependencyServiceName, under the name the generators outside the
// type generators call it by.
func DependencyServiceName(pkg string) string {
	return codegen.DependencyServiceName(pkg)
}

// resolveImports classifies every named import in the schema against its
// dependency schema (codegen.ClassifyImports) and produces alias metadata
// grouped by definition kind. An imported type brings the types of its
// fields from the same dependency with it.
func resolveImports(schema *ir.Schema, opts Options) (*resolvedImports, error) {
	result := &resolvedImports{modulePaths: map[string]string{}}
	deps, err := codegen.ClassifyImports("typegen", schema, opts.Dependencies, nil)
	if err != nil {
		return nil, err
	}
	usedAliases := map[string]struct{}{}
	if opts.Naming.Go.WritesEnumsPackage() {
		// enums.go imports the module's enums package under this name.
		usedAliases[enumsPackageAlias] = struct{}{}
	}
	aliasByDep := map[string]string{}
	localSymbols := codegen.LocalSchemaSymbols(schema)
	seenTypes := map[string]struct{}{}
	for _, dep := range deps {
		modulePath := opts.DependencyModules[dep.Name]
		if modulePath == "" {
			modulePath = deriveDependencyModulePath(opts.ModulePath, dep.Name)
		}
		alias, assigned := aliasByDep[dep.Name]
		if !assigned {
			alias = codegen.UniqueImportAlias(codegen.SanitizeImportAlias(dep.Name, nil), usedAliases)
			aliasByDep[dep.Name] = alias
		}
		enumsByName := map[string]codegen.EnumInfo{}
		for _, e := range codegen.ExtractEnums(dep.Schema) {
			enumsByName[e.Name] = e
		}
		usedModule := false
		for _, symbol := range dep.Symbols {
			switch {
			case symbol.Enum != nil:
				enumInfo := enumsByName[symbol.Name]
				result.enums = append(result.enums, ImportedEnumInfo{
					Name:        symbol.Name,
					Doc:         enumInfo.Doc(),
					ImportAlias: alias,
					Values:      enumInfo.Values,
				})
				usedModule = true
			case symbol.Union != nil:
				result.unions = append(result.unions, ImportedUnionInfo{
					Name:        symbol.Name,
					Doc:         symbol.Doc(),
					ImportAlias: alias,
				})
				usedModule = true
			case symbol.Type != nil:
				if addImportedTypeAliases(&result.types, seenTypes, localSymbols, dep.Schema, symbol.Type, alias, opts.Naming.Go.WritesLimitConstants()) {
					usedModule = true
				}
			}
		}
		if !usedModule {
			continue
		}
		result.modulePaths[dep.Name] = modulePath
		if !slices.ContainsFunc(result.imports, func(mi ModuleImport) bool { return mi.Alias == alias }) {
			result.imports = append(result.imports, ModuleImport{Alias: alias, Path: modulePath})
		}
	}

	sort.Slice(result.enums, func(i, j int) bool { return result.enums[i].Name < result.enums[j].Name })
	sort.Slice(result.types, func(i, j int) bool { return result.types[i].Name < result.types[j].Name })
	sort.Slice(result.unions, func(i, j int) bool { return result.unions[i].Name < result.unions[j].Name })
	sort.Slice(result.imports, func(i, j int) bool { return result.imports[i].Alias < result.imports[j].Alias })
	return result, nil
}

// addImportedTypeAliases records a dependency type alias and walks nested
// object field types. Returns true when at least one alias was emitted.
//
// Locally defined symbols always win: @source(DBType) must not redeclare an
// API view that shares a name with a nested DB relation (e.g. shop-api.Order
// vs shop-db.Order). Traits are skipped -- they are flattened into tables and
// are not emitted as Go types in the dependency module.
func addImportedTypeAliases(result *[]ImportedTypeInfo, seen map[string]struct{}, localSymbols map[string]struct{}, depSchema *ir.Schema, typeDef *ir.TypeDef, alias string, limitConsts bool) bool {
	if typeDef == nil {
		return false
	}
	if typeDef.IsTrait || typeDef.Role == ir.RoleTrait {
		return false
	}
	if _, ok := localSymbols[typeDef.Name]; ok {
		return false
	}
	if _, ok := seen[typeDef.Name]; ok {
		return false
	}
	seen[typeDef.Name] = struct{}{}
	imported := ImportedTypeInfo{
		Name:        typeDef.Name,
		Doc:         codegen.DocText(typeDef.Description, typeDef.Comment),
		ImportAlias: alias,
		IsInput:     typeDef.Role == ir.RoleAPIInput,
	}
	if limitConsts {
		imported.LimitConsts = importedLimitConsts(typeDef)
	}
	*result = append(*result, imported)
	emitted := true
	for _, field := range typeDef.Fields {
		nested, ok := depSchema.Types[field.TypeRef.Name]
		if !ok {
			continue
		}
		if addImportedTypeAliases(result, seen, localSymbols, depSchema, nested, alias, limitConsts) {
			emitted = true
		}
	}
	return emitted
}

// deriveDependencyModulePath derives a sibling module path from the current
// module path by swapping the last path segment for the dependency name.
// Generated type modules are laid out as siblings under types/go/.
func deriveDependencyModulePath(selfModulePath, depName string) string {
	if selfModulePath == "" {
		return depName
	}
	return path.Join(path.Dir(selfModulePath), depName)
}
