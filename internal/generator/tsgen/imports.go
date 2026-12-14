package tsgen

import (
	"slices"
	"sort"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// resolvedImports holds the classified import surface of a schema for
// TypeScript: type-only aliases for dependency-owned definitions, the
// package imports they require, and the package.json dependencies needed to
// resolve them. Imported scalars need no aliases; scalar symbols resolve
// through the scalar library (superscalar) every generated module depends on.
type resolvedImports struct {
	types               []ImportedTypeInfo
	imports             []TypeImport
	packageDependencies []PackageDependency

	// enumNames tracks imported enum names so default-literal classification
	// recognises enum-typed fields whose enum lives in a dependency.
	enumNames map[string]bool

	// enumDefs are the imported enums by name, whose members a state
	// machine on a field of one names its states by (D118).
	enumDefs map[string]*ir.EnumDef
}

// resolveImports classifies every named import in the schema against its
// dependency schema. DB dependencies stay named-only so a single codegen
// import cannot publish the full secret-bearing catalog into the API barrel.
// General and other non-DB dependencies expand to the full
// catalog so consumers can keep importing enums/error codes from the API
// types package. Scalars are skipped because they resolve through
// superscalar. @source / foreign extends must not appear in schema.Imports --
// those are compile-time only in the TypeScript loader.
func resolveImports(schema *ir.Schema, opts Options) (*resolvedImports, error) {
	result := &resolvedImports{enumNames: map[string]bool{}, enumDefs: map[string]*ir.EnumDef{}}
	deps, err := codegen.ClassifyImports("tsgen", schema, opts.Dependencies, nil)
	if err != nil {
		return nil, err
	}
	usedAliases := map[string]struct{}{}
	aliasByDep := map[string]string{}
	packageByDep := map[string]string{}
	for _, dep := range deps {
		pkgName := opts.DependencyPackages[dep.Name]
		if pkgName == "" {
			pkgName = opts.Naming.NpmTypesPackage(dep.Name)
		}
		alias, assigned := aliasByDep[dep.Name]
		if !assigned {
			alias = codegen.UniqueImportAlias(codegen.SanitizeImportAlias(dep.Name, nil), usedAliases)
			aliasByDep[dep.Name] = alias
		}
		for _, symbol := range dep.Symbols {
			imported := ImportedTypeInfo{
				Name:          symbol.Name,
				Doc:           symbol.Doc(),
				ImportAlias:   alias,
				ImportPackage: pkgName,
				IsEnum:        symbol.Enum != nil,
				IsObject:      symbol.Type != nil,
				IsUnion:       symbol.Union != nil,
			}
			if symbol.Enum != nil {
				result.enumNames[symbol.Name] = true
				result.enumDefs[symbol.Name] = symbol.Enum
			}
			if typeDef := symbol.Type; typeDef != nil {
				imported.HasValidators = slices.Contains(localObjectRoles, typeDef.Role) || typeDef.Role == ir.RoleAPIInput
				imported.HasLimits = imported.HasValidators && opts.Naming.TypeScript.WritesLimitConstants() && typeDeclaresLimits(typeDef)
			}
			result.types = append(result.types, imported)
		}
		if _, ok := packageByDep[dep.Name]; ok || len(dep.Symbols) == 0 {
			continue
		}
		packageByDep[dep.Name] = pkgName
		result.imports = append(result.imports, TypeImport{
			Alias:          alias,
			Path:           pkgName + "/types",
			DependencyName: dep.Name,
		})
		// The dependency is a member of the output root's Bun workspace, so
		// it is named by workspace:* (see WorkspaceRoot).
		result.packageDependencies = append(result.packageDependencies, PackageDependency{
			Name: pkgName,
			Spec: "workspace:*",
		})
	}

	sort.Slice(result.types, func(i, j int) bool { return result.types[i].Name < result.types[j].Name })
	sort.Slice(result.imports, func(i, j int) bool { return result.imports[i].Alias < result.imports[j].Alias })
	sort.Slice(result.packageDependencies, func(i, j int) bool {
		return result.packageDependencies[i].Name < result.packageDependencies[j].Name
	})
	return result, nil
}
