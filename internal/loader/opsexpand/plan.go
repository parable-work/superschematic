// Package opsexpand builds and merges the definitions an operation set
// contributes to an API. Each family plans its own routes and signatures.
package opsexpand

import ir "github.com/parable-work/superschematic/ir"

// Added names a generated type or enum and the first use of the name.
// A graph describes the definition in For. A behavior names its use and
// operation. Other families need only Kind and Name.
type Added struct {
	Kind, Name     string
	For            string
	Use, Operation string
}

// Plan lists a set's operations and the types, enums and scalars they
// name, in order of first use. Added preserves the order across kinds.
type Plan struct {
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Enums      []*ir.EnumDef
	Added      []Added
	Scalars    []string
}

// Expansion lets a family embed Plan alongside its own metadata.
func (p *Plan) Expansion() *Plan { return p }

// ImportedNames indexes the names already imported into the API.
func ImportedNames(api *ir.Schema) map[string]bool {
	names := map[string]bool{}
	for _, imp := range api.Imports {
		for _, name := range imp.Types {
			names[name] = true
		}
	}
	return names
}

// Declared reports whether the API already holds a name, ignoring types
// and enums this same expansion may have added on a previous pass.
func Declared(api *ir.Schema, origin string, imported map[string]bool, name string) bool {
	td, ed := api.Types[name], api.Enums[name]
	return imported[name] || api.Unions[name] != nil || api.Inputs[name] != nil || api.Scalars[name] != nil ||
		(td != nil && td.Origin != origin) || (ed != nil && ed.Origin != origin)
}

// RequireServiceToolReason is the hidden reason for an operation available
// only to the calling services named on its set (D37).
func RequireServiceToolReason(set string) string {
	return "Only the services that @requireService on " + set + " admits call it (D37)."
}

// HideForServiceCallers hides the operation from the tool catalog.
func HideForServiceCallers(set string) *ir.OperationMCP {
	return &ir.OperationMCP{Hidden: true, HiddenReason: RequireServiceToolReason(set)}
}
