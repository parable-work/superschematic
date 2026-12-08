package uimodel

import ir "github.com/parable-work/superschematic/ir"

// Reference is where the choices of a value that names an item of another
// list come from (RefersTo, D61): the operation that lists the items, the
// item's field the value holds and the one that labels it, and the
// operation's search and lookup arguments, every member derived by the
// core's rule (ir.ResolveReference). A form offers the items as its
// control's choices, a picker when the operation searches, and a display
// labels a value by the item it names.
type Reference struct {
	ir.ResolvedReference
	// Noun names one item of the target (Noun).
	Noun string
}

// Remote reports whether the items are listed by an API dependency's
// operation (D61, amended), which only a client of that API calls.
func (r *Reference) Remote() bool { return r.OptionsService != "" }

// ReferenceError is why a reference does not resolve: the core's reason
// (ir.ResolveReference), which Error says alone, and the reference, which
// a build log may name.
type ReferenceError struct {
	Ref *ir.ReferenceDef
	Err error
}

func (e *ReferenceError) Error() string { return e.Err.Error() }

func (e *ReferenceError) Unwrap() error { return e.Err }

// FieldReference is the reference field of holder holds, in the API
// schema and its dependencies: its RefersTo, or the one a relation's key
// derives from holder's @source (ir.FieldReference). It is nil, with no
// error, when the field refers to nothing, and nil with the core's reason,
// a *ReferenceError, when the reference does not resolve.
func FieldReference(schema *ir.Schema, dependencies map[string]*ir.Schema, holder *ir.TypeDef, field *ir.FieldDef) (*Reference, error) {
	ref, _ := ir.FieldReference(schema, dependencies, holder, field)
	return resolve(schema, dependencies, ref)
}

// ArgumentReference is the reference an operation's argument holds (its
// RefersTo), as FieldReference is a field's.
func ArgumentReference(schema *ir.Schema, dependencies map[string]*ir.Schema, arg *ir.ArgumentDef) (*Reference, error) {
	if arg == nil {
		return nil, nil
	}
	return resolve(schema, dependencies, arg.References)
}

func resolve(schema *ir.Schema, dependencies map[string]*ir.Schema, ref *ir.ReferenceDef) (*Reference, error) {
	if ref == nil {
		return nil, nil
	}
	resolved, err := ir.ResolveReference(schema, dependencies, ref)
	if err != nil {
		return nil, &ReferenceError{Ref: ref, Err: err}
	}
	return &Reference{ResolvedReference: resolved, Noun: Noun(resolved.Target)}, nil
}
