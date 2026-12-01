package tsgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// fieldLimitsType is the interface types/types.ts declares for one field's
// entry of <Type>Limits.
const fieldLimitsType = "FieldLimits"

// limitsName is the constant that holds a type's field limits, such as
// OrderLimits (D160).
func limitsName(typeName string) string { return typeName + "Limits" }

// HasLimits reports whether any field of the type has a limit constant, so
// types/types.ts writes <Type>Limits.
func (t TypeInfo) HasLimits() bool {
	for _, field := range t.Fields {
		if len(field.Limits) > 0 {
			return true
		}
	}
	return false
}

// HasLimits reports whether types/types.ts writes a limit constant of its
// own, a type's or an operation's, and so the FieldLimits interface.
func (o *ModuleOutput) HasLimits() bool {
	if len(o.ArgumentLimits) > 0 {
		return true
	}
	for _, typeInfo := range o.Types {
		if typeInfo.HasLimits() {
			return true
		}
	}
	return false
}

// OperationArgumentLimits holds the limits of one operation's arguments,
// as types/types.ts writes them: CatalogListItemsArgumentLimits.ids.listMax
// for the ids of the CatalogQueries operation listItems.
type OperationArgumentLimits struct {
	// Name is the constant, such as CatalogListItemsArgumentLimits.
	Name string
	// Operation is the operation's schema name, such as listItems.
	Operation string
	Arguments []ArgumentLimitEntry
}

// ArgumentLimitEntry is one argument's entry of <Stem>ArgumentLimits. Each
// limit is the argument's declared bound, the bound the router checks.
type ArgumentLimitEntry struct {
	Name   string
	Limits []codegen.FieldLimit
}

// operationArgumentLimits groups the argument limits by operation, in
// declaration order. The constant is named from the operation's limit stem
// (codegen.OperationLimitStem), which names its Go constants too.
func operationArgumentLimits(arguments []codegen.ArgumentLimits) []OperationArgumentLimits {
	var out []OperationArgumentLimits
	index := map[string]int{}
	for _, argument := range arguments {
		name := argument.Stem() + "ArgumentLimits"
		i, ok := index[name]
		if !ok {
			i = len(out)
			index[name] = i
			out = append(out, OperationArgumentLimits{Name: name, Operation: argument.OperationName})
		}
		out[i].Arguments = append(out[i].Arguments, ArgumentLimitEntry{Name: argument.ArgumentName, Limits: argument.Limits})
	}
	return out
}

// setFieldLimits gives each field of types the limits it declares with
// Validate<>, at their effective values (codegen.EffectiveLimits).
// codegenTypes are the types convertTypes converted, in the same order.
func setFieldLimits(types []TypeInfo, codegenTypes []codegen.TypeInfo) {
	for i := range types {
		for j := range types[i].Fields {
			types[i].Fields[j].Limits = codegenTypes[i].Fields[j].DeclaredLimits()
		}
	}
}

// typeDeclaresLimits reports whether a field of a dependency's type
// declares a limit with Validate<>, so the package that writes the type
// writes its <Type>Limits.
func typeDeclaresLimits(typeDef *ir.TypeDef) bool {
	for _, field := range typeDef.Fields {
		if len(codegen.DeclaredLimitKinds(field)) > 0 {
			return true
		}
	}
	return false
}

// checkLimitNames refuses a module where a limit constant, a type's or an
// operation's, takes the name of a type, an enum, a union or another limit
// constant, or where a schema declares FieldLimits itself. TypeScript would
// refuse the duplicate export, or merge an interface of the schema's with
// the constant's name without a word.
func checkLimitNames(output *ModuleOutput) error {
	taken := declaredNames(output)
	claim := func(name, owner string) error {
		if previous, ok := taken[name]; ok {
			return fmt.Errorf("tsgen: %s, the limits of %s, collides with %s; rename one of them", name, owner, previous)
		}
		taken[name] = "the limits of " + owner
		return nil
	}
	if output.HasLimits() {
		if previous, ok := taken[fieldLimitsType]; ok {
			return fmt.Errorf("tsgen: %s, the type of a field's limits, collides with %s; rename it", fieldLimitsType, previous)
		}
		taken[fieldLimitsType] = "the type of a field's limits"
	}
	for _, typeInfo := range output.Types {
		if typeInfo.HasLimits() {
			if err := claim(limitsName(typeInfo.Name), "type "+typeInfo.Name); err != nil {
				return err
			}
		}
	}
	for _, imported := range output.ImportedTypes {
		if imported.HasLimits {
			if err := claim(limitsName(imported.Name), "type "+imported.Name); err != nil {
				return err
			}
		}
	}
	for _, operation := range output.ArgumentLimits {
		if err := claim(operation.Name, "operation "+operation.Operation); err != nil {
			return err
		}
	}
	return nil
}

// declaredNames maps each type, enum and union name the module's types
// entry exports, its own or an alias of a dependency's, to what declares
// it.
func declaredNames(output *ModuleOutput) map[string]string {
	taken := map[string]string{}
	for _, typeInfo := range output.Types {
		taken[typeInfo.Name] = "type " + typeInfo.Name
	}
	for _, imported := range output.ImportedTypes {
		kind := "type "
		switch {
		case imported.IsEnum:
			kind = "enum "
		case imported.IsUnion:
			kind = "union "
		}
		taken[imported.Name] = kind + imported.Name
	}
	for _, enum := range output.Enums {
		taken[enum.Name] = "enum " + enum.Name
	}
	for _, union := range output.Unions {
		taken[union.Name] = "union " + union.Name
	}
	return taken
}
