package pygen

import (
	"maps"
	"slices"
	"sort"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// resolvedImports holds the classified import surface of a schema for
// Python. Imported object types, enums, and unions are bound by name from
// the dependency package root (its __init__ re-exports everything), with an
// Any fallback when the dependency is not installed. Imported scalars are
// skipped: scalar aliases are regenerated locally from the IR's scalar
// definitions.
type resolvedImports struct {
	types   []ImportedTypeInfo
	imports []TypeImport

	// enumNames tracks imported enum names so default-literal classification
	// and model_rebuild detection recognise enum-typed fields whose enum
	// lives in a dependency.
	enumNames map[string]bool
}

// resolveImports classifies every named import in the schema against its
// dependency schema (codegen.ClassifyImports).
func resolveImports(schema *ir.Schema, opts Options) (*resolvedImports, error) {
	result := &resolvedImports{enumNames: map[string]bool{}}
	deps, err := codegen.ClassifyImports("pygen", schema, opts.Dependencies, nil)
	if err != nil {
		return nil, err
	}
	byModule := map[string][]string{}
	for _, dep := range deps {
		moduleName := opts.Naming.PythonTypesModule(moduleStem(dep.Name))
		for _, symbol := range dep.Symbols {
			if symbol.Enum != nil {
				result.enumNames[symbol.Name] = true
			}
			result.types = append(result.types, ImportedTypeInfo{Name: symbol.Name, ModuleName: moduleName})
			byModule[moduleName] = append(byModule[moduleName], symbol.Name)
		}
	}
	sort.Slice(result.types, func(i, j int) bool { return result.types[i].Name < result.types[j].Name })
	for _, moduleName := range slices.Sorted(maps.Keys(byModule)) {
		result.imports = append(result.imports, TypeImport{
			ModuleName: moduleName,
			TypeNames:  slices.Sorted(slices.Values(byModule[moduleName])),
		})
	}
	return result, nil
}
