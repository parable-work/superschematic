package opsexpand

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// AppendScalars collects names in order of first use.
func AppendScalars(dst []string, names ...string) []string {
	for _, name := range names {
		if !slices.Contains(dst, name) {
			dst = append(dst, name)
		}
	}
	return dst
}

// MergeScalars adds the missing scalars, returning just the new names.
// A nil database requests placeholders for the loader to hydrate.
func MergeScalars(api, db *ir.Schema, names []string) []string {
	if api.Scalars == nil {
		api.Scalars = map[string]*ir.ScalarDef{}
	}
	var added []string
	for _, name := range names {
		if api.Scalars[name] != nil {
			continue
		}
		if db != nil && db.Scalars[name] != nil {
			api.Scalars[name] = db.Scalars[name].Clone()
		} else {
			api.Scalars[name] = &ir.ScalarDef{Name: name}
		}
		added = append(added, name)
	}
	return added
}

// MergeTypes assigns ownership to the API, including for families that
// add no enums.
func MergeTypes(api *ir.Schema, types []*ir.TypeDef) {
	if api.Types == nil {
		api.Types = map[string]*ir.TypeDef{}
	}
	for _, td := range types {
		td.Owner = api.Name
		api.Types[td.Name] = td
	}
}

func mergeDefinitions(api *ir.Schema, plan *Plan) {
	MergeTypes(api, plan.Types)
	if api.Enums == nil {
		api.Enums = map[string]*ir.EnumDef{}
	}
	for _, ed := range plan.Enums {
		ed.Owner = api.Name
		api.Enums[ed.Name] = ed
	}
}

// Merge installs a plan's definitions and returns the newly added scalars.
func Merge(api, db *ir.Schema, plan *Plan) []string {
	mergeDefinitions(api, plan)
	return MergeScalars(api, db, plan.Scalars)
}

// Expand plans matching sets in order and installs their operations and
// definitions. Hydrate scalars only after every set has been planned.
// The caller gets all scalar names referenced, including existing ones.
func Expand[P interface{ Expansion() *Plan }](api, db *ir.Schema, matches func(*ir.OperationSet) bool, planSet func(*ir.OperationSet) (P, error)) ([]string, error) {
	if db == nil {
		return nil, nil
	}
	var scalars []string
	found := false
	for _, set := range api.OperationSets {
		if !matches(set) {
			continue
		}
		result, err := planSet(set)
		if err != nil {
			return nil, err
		}
		plan := result.Expansion()
		set.Operations = plan.Operations
		mergeDefinitions(api, plan)
		scalars = AppendScalars(scalars, plan.Scalars...)
		found = true
	}
	if found {
		MergeScalars(api, db, scalars)
	}
	return scalars, nil
}
