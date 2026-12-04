package typegen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// setRequiredKeys gives each of types the JSON keys of its fields that the
// schema requires and gives no @default, in field order, for the method
// go.required_keys_method names. codegenTypes are the types convertTypes
// converted, in the same order. A type with none gets an empty list, so
// the method returns an empty slice and not nil.
func setRequiredKeys(types []TypeInfo, codegenTypes []codegen.TypeInfo) {
	for i := range types {
		keys := []string{}
		for _, f := range codegenTypes[i].Fields {
			if f.Required && f.Default == nil {
				keys = append(keys, f.Name)
			}
		}
		types[i].RequiredKeys = keys
	}
}

// checkRequiredKeysMethod refuses a method name that a struct of the module
// already holds: a field's Go name, or an input type's To<Output>
// conversion. The naming file refuses the names of the methods every
// struct has (naming.RequiredKeysReserved).
func checkRequiredKeysMethod(output *ModuleOutput, name string) error {
	for _, t := range output.Types {
		for _, f := range t.Fields {
			if f.GoName == name {
				return fmt.Errorf("go.required_keys_method %q is the Go name of the field %s.%s: pick another name", name, t.Name, f.Name)
			}
		}
	}
	for _, pair := range output.TypePairs {
		if "To"+pair.OutputName == name {
			return fmt.Errorf("go.required_keys_method %q is the method that converts %s to %s: pick another name", name, pair.InputName, pair.OutputName)
		}
	}
	return nil
}
