package rustgen

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// Limit constants (D160, in Rust): under rust.limit_constants = "on" each
// struct holds an associated constant for each limit a field declares with
// Validate<T, {...}>, at the field's limit merged with its scalar's
// (codegen.EffectiveLimits), and src/argument_limits.rs holds one for each
// limit an operation argument declares. A dependency's type is an alias of
// the dependency crate's struct, so its constants come with it.

// LimitConst is the constant of one declared limit, such as
// `pub const NOTES_MAX_LENGTH: usize = 2000;`.
type LimitConst struct {
	Name    string
	Type    string
	Literal string
	Doc     string
	// Field is the schema name of the field or the argument that declares
	// the limit.
	Field string
	Kind  codegen.LimitKind
}

// ArgumentLimitInfo holds the limit constants of one operation argument,
// such as CATALOG_LIST_ITEMS_IDS_LIST_MAX for the ids of the CatalogQueries
// operation listItems.
type ArgumentLimitInfo struct {
	// Operation is the operation's schema name, such as listItems.
	Operation string
	// Argument is the argument's schema name, such as ids.
	Argument string
	Consts   []LimitConst
}

// signedIntegerTypes are the Rust integer types a whole bound keeps, each
// with the power of two its range ends at. An unsigned type is left out: a
// bound of 0 on one is a comparison the compiler knows never holds.
var signedIntegerTypes = map[string]float64{
	"i8":    1 << 7,
	"i16":   1 << 15,
	"i32":   1 << 31,
	"i64":   1 << 63,
	"isize": 1 << 63,
}

// numericRustTypes are the Rust types a min or a max rule compares.
var numericRustTypes = map[string]bool{
	"i8": true, "i16": true, "i32": true, "i64": true, "i128": true, "isize": true,
	"u8": true, "u16": true, "u32": true, "u64": true, "u128": true, "usize": true,
	"f32": true, "f64": true,
}

// limitBound is the Rust type and literal of a bound of kind on a value
// whose Rust type is base. A length or a list bound is a usize. A number's
// bound has the value's signed integer type when it is a whole number in
// that type's range, and is an f64 otherwise.
func limitBound(base string, kind codegen.LimitKind, value float64) (rustType, literal string) {
	switch kind {
	case codegen.LimitMin, codegen.LimitMax:
		if end, ok := signedIntegerTypes[base]; ok && math.Trunc(value) == value && value >= -end && value < end {
			return base, strconv.FormatInt(int64(value), 10)
		}
		return "f64", rustFloatLiteral(value)
	}
	return "usize", strconv.FormatInt(int64(value), 10)
}

// rustFloatLiteral renders a bound as an f64 literal: 2 is "2.0".
func rustFloatLiteral(v float64) string {
	if math.Trunc(v) == v && math.Abs(v) < 1e15 {
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// limitConstName names a limit constant in upper snake case: the words
// before the kind, then the kind, such as NOTES_MAX_LENGTH.
func limitConstName(kind codegen.LimitKind, words ...string) string {
	return strings.ToUpper(strings.Join(append(words, kind.Words()...), "_"))
}

// limitDoc is the doc comment of the constant of a limit of kind on the
// field or the argument named name.
func limitDoc(name string, kind codegen.LimitKind) string {
	quoted := "`" + name + "`"
	switch kind {
	case codegen.LimitMinLength:
		return "The fewest code points of " + quoted + "."
	case codegen.LimitMaxLength:
		return "The most code points of " + quoted + "."
	case codegen.LimitMin:
		return "The smallest value of " + quoted + "."
	case codegen.LimitMax:
		return "The largest value of " + quoted + "."
	case codegen.LimitListMin:
		return "The fewest items of " + quoted + "."
	case codegen.LimitListMax:
		return "The most items of " + quoted + "."
	}
	return "The " + string(kind) + " of " + quoted + "."
}

// limitConsts returns the associated constants of the limits a type's
// fields declare, in field order. Two fields whose constants share a name,
// such as the listMax of `a` and the max of `aList`, fail the build.
func (ctx *validateContext) limitConsts(typ TypeInfo) ([]LimitConst, error) {
	var consts []LimitConst
	owners := map[string]string{}
	for _, field := range typ.Fields {
		base := ctx.leafBase(field.RustType)
		for _, limit := range field.Limits {
			name := limitConstName(limit.Kind, strings.TrimPrefix(field.RustName, "r#"))
			if previous, ok := owners[name]; ok {
				return nil, fmt.Errorf("rustgen: %s has two limit constants named %s, of the fields %s and %s; rename one of them", typ.Name, name, previous, field.Name)
			}
			owners[name] = field.Name
			rustType, literal := limitBound(base, limit.Kind, limit.Value)
			consts = append(consts, LimitConst{
				Name:    name,
				Type:    rustType,
				Literal: literal,
				Doc:     limitDoc(field.Name, limit.Kind),
				Field:   field.Name,
				Kind:    limit.Kind,
			})
		}
	}
	return consts, nil
}

// argumentLimitInfos names and types the constants of each argument limit.
// The name is the operation's limit stem (codegen.OperationLimitStem, the
// router's handler name without "Handler"), the argument and the kind, in
// upper snake case. The value is the argument's declared bound, the bound
// the router checks, typed as a field's limit of the same kind is. Two
// constants with one name fail the build.
func argumentLimitInfos(arguments []codegen.ArgumentLimits, scalars codegen.ScalarMap, ctx *validateContext) ([]ArgumentLimitInfo, error) {
	owners := map[string]string{}
	var infos []ArgumentLimitInfo
	for _, argument := range arguments {
		owner := argument.OperationName + "(" + argument.ArgumentName + ")"
		info := ArgumentLimitInfo{Operation: argument.OperationName, Argument: argument.ArgumentName}
		base := ctx.leafBase(fieldTypeMapperRust(argument.TypeName, 0, false, true, scalars))
		for _, limit := range argument.Limits {
			name := limitConstName(limit.Kind, codegen.ToSnakeCase(argument.Stem()), codegen.ToSnakeCase(argument.ArgumentName))
			if previous, ok := owners[name]; ok {
				return nil, fmt.Errorf("rustgen: argument limit constant %s of %s collides with %s; rename one of them", name, owner, previous)
			}
			owners[name] = owner
			rustType, literal := limitBound(base, limit.Kind, limit.Value)
			info.Consts = append(info.Consts, LimitConst{
				Name:    name,
				Type:    rustType,
				Literal: literal,
				Doc:     limitDoc(argument.ArgumentName, limit.Kind) + " An argument of `" + argument.OperationName + "`.",
				Field:   argument.ArgumentName,
				Kind:    limit.Kind,
			})
		}
		infos = append(infos, info)
	}
	return infos, nil
}
