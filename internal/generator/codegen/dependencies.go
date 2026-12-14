package codegen

import (
	"fmt"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// TypeDependencies returns, sorted, the dependency services whose types
// package the schema's type libraries import: the ones a Go module
// requires, a TypeScript package depends on, a Rust crate path-depends on
// and a Python package imports from. deps holds the loaded dependency
// schemas by service name; an import of a service missing from it is left
// to the generators, which fail on it.
//
// The classification is the one the four type generators apply to
// schema.Imports: a DB dependency contributes the symbols the schema names,
// any other kind its whole catalog, and a dependency is imported when one
// of those symbols is an enum, a union or a non-trait type that no local
// definition shadows. Scalars are regenerated locally and import nothing.
// The generators also skip a symbol an earlier dependency already
// provided, so they can import fewer dependencies than this returns, never
// more.
func TypeDependencies(schema *ir.Schema, deps map[string]*ir.Schema) []string {
	var names []string
	seen := make(map[string]bool)
	for _, imp := range schema.Imports {
		name := DependencyServiceName(imp.Package)
		dep := deps[name]
		if dep == nil || seen[name] || !importsTypes(schema, imp, dep) {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// importsTypes reports whether imp brings a generated type of dep into
// schema.
func importsTypes(schema *ir.Schema, imp ir.Import, dep *ir.Schema) bool {
	for _, symbol := range ImportSymbols(imp, dep) {
		if schema.Enums[symbol] != nil || schema.Unions[symbol] != nil || schema.Types[symbol] != nil {
			continue
		}
		if dep.Scalars[symbol] != nil {
			continue
		}
		if dep.Enums[symbol] != nil || dep.Unions[symbol] != nil {
			return true
		}
		if typeDef := dep.Types[symbol]; typeDef != nil && !typeDef.IsTrait && typeDef.Role != ir.RoleTrait {
			return true
		}
	}
	return false
}

// DependencyServiceName extracts the service name from a schema import
// package (e.g. "@schemas/web-db" -> "web-db").
func DependencyServiceName(pkg string) string {
	if idx := strings.LastIndex(pkg, "/"); idx >= 0 {
		return pkg[idx+1:]
	}
	return pkg
}

// LocalSchemaSymbols returns the set of definition names owned by the schema
// itself: its enums, types and unions. A dependency symbol with the same
// name is shadowed and must not be re-exported.
func LocalSchemaSymbols(schema *ir.Schema) map[string]struct{} {
	symbols := make(map[string]struct{}, len(schema.Enums)+len(schema.Types)+len(schema.Unions))
	for name := range schema.Enums {
		symbols[name] = struct{}{}
	}
	for name := range schema.Types {
		symbols[name] = struct{}{}
	}
	for name := range schema.Unions {
		symbols[name] = struct{}{}
	}
	return symbols
}

// ImportSymbols returns the symbols a schema imports from a dependency, in
// sorted order: a DB dependency contributes the symbols the import
// names, any other kind those and its whole catalog.
func ImportSymbols(imp ir.Import, depSchema *ir.Schema) []string {
	if depSchema.Kind == ir.SchemaKindDB {
		symbols := append([]string{}, imp.Types...)
		sort.Strings(symbols)
		return symbols
	}
	symbolSet := map[string]struct{}{}
	for _, symbol := range imp.Types {
		symbolSet[symbol] = struct{}{}
	}
	for symbol := range depSchema.Enums {
		symbolSet[symbol] = struct{}{}
	}
	for symbol := range depSchema.Unions {
		symbolSet[symbol] = struct{}{}
	}
	for symbol := range depSchema.Types {
		symbolSet[symbol] = struct{}{}
	}
	symbols := make([]string, 0, len(symbolSet))
	for symbol := range symbolSet {
		symbols = append(symbols, symbol)
	}
	sort.Strings(symbols)
	return symbols
}

// ImportedSymbol is a symbol a schema imports from a dependency: exactly
// one of Enum, Union and Type is set.
type ImportedSymbol struct {
	Name  string
	Enum  *ir.EnumDef
	Union *ir.UnionDef
	Type  *ir.TypeDef
}

// Doc is the symbol's definition's comment (DocText).
func (s ImportedSymbol) Doc() string {
	switch {
	case s.Enum != nil:
		return DocText(s.Enum.Description, s.Enum.Comment)
	case s.Union != nil:
		return DocText(s.Union.Description, s.Union.Comment)
	case s.Type != nil:
		return DocText(s.Type.Description, s.Type.Comment)
	}
	return ""
}

// DependencyImport is one import of a schema and the symbols it brings in
// that a type generator aliases.
type DependencyImport struct {
	// Name is the dependency's service name, Package the import's package,
	// and Schema the dependency's loaded schema.
	Name    string
	Package string
	Schema  *ir.Schema

	// Symbols are the imported enums, unions and types, sorted by name.
	Symbols []ImportedSymbol
}

// ClassifyImports classifies every import of schema against its
// dependency's schema in deps, as the four type generators alias them
// (TypeDependencies decides the same without the dependencies loaded). It
// returns one DependencyImport per import, sorted by package, so each
// generator assigns its aliases in the same order; an import that brings
// in nothing is kept for that reason.
//
// A DB dependency contributes the symbols the import names, any other kind
// its whole catalog too (ImportSymbols). A symbol is left out when it is a
// scalar, which each generator regenerates locally; when a local
// definition of the same name shadows it; when an earlier import already
// brought it in; and when it is a trait, which is flattened into tables, or
// a type skipType reports (nil skips none). generator prefixes the errors:
// a dependency missing from deps, and a symbol its schema does not define.
func ClassifyImports(generator string, schema *ir.Schema, deps map[string]*ir.Schema, skipType func(*ir.TypeDef) bool) ([]DependencyImport, error) {
	imports := append([]ir.Import{}, schema.Imports...)
	sort.SliceStable(imports, func(i, j int) bool { return imports[i].Package < imports[j].Package })
	local := LocalSchemaSymbols(schema)
	seen := map[string]bool{}
	out := make([]DependencyImport, 0, len(imports))
	for _, imp := range imports {
		name := DependencyServiceName(imp.Package)
		dep := deps[name]
		if dep == nil {
			return nil, fmt.Errorf("%s: dependency schema %q (package %q) not loaded", generator, name, imp.Package)
		}
		di := DependencyImport{Name: name, Package: imp.Package, Schema: dep}
		for _, symbol := range ImportSymbols(imp, dep) {
			if _, scalar := dep.Scalars[symbol]; scalar {
				continue
			}
			if _, shadowed := local[symbol]; shadowed || seen[symbol] {
				continue
			}
			s := ImportedSymbol{Name: symbol}
			switch {
			case dep.Enums[symbol] != nil:
				s.Enum = dep.Enums[symbol]
			case dep.Unions[symbol] != nil:
				s.Union = dep.Unions[symbol]
			case dep.Types[symbol] != nil:
				s.Type = dep.Types[symbol]
				if s.Type.IsTrait || s.Type.Role == ir.RoleTrait || (skipType != nil && skipType(s.Type)) {
					continue
				}
			default:
				return nil, fmt.Errorf("%s: imported symbol %q not found in dependency schema %q", generator, symbol, name)
			}
			seen[symbol] = true
			di.Symbols = append(di.Symbols, s)
		}
		out = append(out, di)
	}
	return out, nil
}
