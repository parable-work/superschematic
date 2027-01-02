package verify

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
)

// CheckTableCreateBehaviors runs the collision and view-reuse checks for
// create-route behavior parameters (#729) alone, which checkTableOperations
// also runs as part of Run. The loader runs it before
// behaviorops.ExpandCreateBehaviors so any collision is refused cleanly and
// reported among the verification pass's findings.
func CheckTableCreateBehaviors(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkTableCreateBehaviors(schema, in, r)
	return r
}

// checkTableCreateBehaviors validates every POST @tableOperation whose target
// table in in.Database composes behaviors declaring create parameters (#729):
//
//   - neither the database table nor the create body view declares an authored
//     "behaviors" field;
//   - a create body view receiving the expanded "behaviors" member is not
//     reused as an update body, a result view, or an argument of another
//     non-create operation;
//   - none of the expanded types (<Type>CreateBehaviors,
//     <Type><Member>CreateParams, nested types) or enums (<Type><Member>Anchor,
//     inline enums) collides with an authored, imported, or incompatible type
//     or enum. Identical narrowed enums already added by @behaviorOperations
//     (OriginBehavior) are admitted and deduplicated.
func checkTableCreateBehaviors(schema *ir.Schema, in Input, r *Result) {
	if schema == nil || schema.Kind != ir.SchemaKindAPI || in.Database == nil {
		return
	}
	reg := in.registry()
	targets := behaviorops.CreateBehaviorTargets(schema, in.Database, reg)
	if len(targets) == 0 {
		return
	}

	// 1. Refuse tables or body views that already declare a "behaviors" field.
	checkedTables := map[string]bool{}
	checkedBodies := map[string]bool{}
	targetOps := map[*ir.FieldDef]bool{}
	bodyTargets := map[string]behaviorops.CreateBehaviorTarget{}
	for _, t := range targets {
		targetOps[t.Op] = true
		if _, seen := bodyTargets[t.Body.Name]; !seen {
			bodyTargets[t.Body.Name] = t
		}
		if !checkedTables[t.Table.Name] {
			checkedTables[t.Table.Name] = true
			for _, fd := range t.Table.Fields {
				if fd != nil && fd.Name == ir.TableOperationBehaviors {
					r.errorOn(t.Operation, t.Body.Owner, "%s: %s composes behaviors that take create parameters (%s), and %s already declares a field %s, which collides with the %s member added to %s; rename %s.%s (#729)",
						t.Operation, t.Table.Name, strings.Join(t.Members, ", "), t.Table.Name, ir.TableOperationBehaviors, ir.TableOperationBehaviors, t.Body.Name, t.Table.Name, ir.TableOperationBehaviors)
					break
				}
			}
		}
		if !checkedBodies[t.Body.Name] {
			checkedBodies[t.Body.Name] = true
			wantType := behaviorops.CreateBehaviorsType(t.Table.Name)
			for _, fd := range t.Body.Fields {
				if fd != nil && fd.Name == ir.TableOperationBehaviors && !behaviorops.IsExpandedCreateBehaviorsField(fd, wantType) {
					r.errorOn(t.Operation, t.Body.Owner, "%s: its body %s already declares a field %s, which collides with the %s member added for %s's create behavior parameters (%s); rename or remove %s.%s (#729)",
						t.Operation, t.Body.Name, ir.TableOperationBehaviors, ir.TableOperationBehaviors, t.Table.Name, strings.Join(t.Members, ", "), t.Body.Name, ir.TableOperationBehaviors)
					break
				}
			}
		}
	}

	// 2. Refuse reusing a create body view as an update body, result view, or
	// argument of a non-create operation.
	reportedReuse := map[string]bool{}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.Origin == ir.OriginBehavior {
				continue
			}
			other := set.Name + "." + op.Name
			if t, used := bodyTargets[op.TypeRef.Name]; used {
				key := t.Body.Name + "|result|" + other
				if !reportedReuse[key] {
					reportedReuse[key] = true
					r.errorOn(t.Operation, t.Body.Owner, "%s: create body %s receives expanded %s for %s's create behavior parameters (%s), so it cannot also be the result view of %s; define a separate create input view (#729)",
						t.Operation, t.Body.Name, ir.TableOperationBehaviors, t.Table.Name, strings.Join(t.Members, ", "), other)
				}
			}
			if targetOps[op] {
				continue
			}
			for _, arg := range op.Arguments {
				if arg == nil {
					continue
				}
				t, used := bodyTargets[arg.TypeRef.Name]
				if !used {
					continue
				}
				role := "an argument of " + other
				if op.TableOperation != nil && strings.EqualFold(op.HTTPMethod, "PATCH") {
					role = "the update body of " + other
				}
				key := t.Body.Name + "|arg|" + other
				if !reportedReuse[key] {
					reportedReuse[key] = true
					r.errorOn(t.Operation, t.Body.Owner, "%s: create body %s receives expanded %s for %s's create behavior parameters (%s), so it cannot also be %s; define a separate create input view (#729)",
						t.Operation, t.Body.Name, ir.TableOperationBehaviors, t.Table.Name, strings.Join(t.Members, ", "), role)
				}
			}
		}
	}

	// 3. Plan each table's create behavior types and enums and refuse name
	// collisions with authored, imported, or incompatible definitions.
	imported := map[string]bool{}
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	planner := behaviorops.NewPlanner(in.Database, reg)
	plannedTables := map[string]bool{}
	plannedTypes := map[string]*ir.TypeDef{}
	plannedEnums := map[string]*ir.EnumDef{}
	for _, t := range targets {
		if plannedTables[t.Table.Name] {
			continue
		}
		plannedTables[t.Table.Name] = true
		plan, err := planner.PlanCreateBehaviors(t.Table)
		if err != nil {
			r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s: %v", t.Operation, t.Table.Name, err)
			continue
		}
		if plan == nil {
			continue
		}
		for _, td := range plan.Types {
			switch {
			case imported[td.Name] || schema.Unions[td.Name] != nil || schema.Scalars[td.Name] != nil || schema.Inputs[td.Name] != nil || schema.Enums[td.Name] != nil:
				r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add type %s, and %s already declares or imports one of that name; rename it (#729)", t.Operation, t.Table.Name, td.Name, schema.Name)
			case schema.Types[td.Name] != nil:
				held := schema.Types[td.Name]
				if held.Origin != ir.OriginBehavior || !behaviorops.SameExpandedType(held, td) {
					r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add type %s, and %s already declares a type of that name; rename it (#729)", t.Operation, t.Table.Name, td.Name, schema.Name)
				}
			case plannedTypes[td.Name] != nil && !behaviorops.SameExpandedType(plannedTypes[td.Name], td):
				r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add type %s, which collides with another table's create behavior type of that name (#729)", t.Operation, t.Table.Name, td.Name)
			}
			plannedTypes[td.Name] = td
		}
		for _, ed := range plan.Enums {
			switch {
			case imported[ed.Name] || schema.Unions[ed.Name] != nil || schema.Scalars[ed.Name] != nil || schema.Inputs[ed.Name] != nil || schema.Types[ed.Name] != nil:
				r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add enum %s, and %s already declares or imports one of that name; rename it (#729)", t.Operation, t.Table.Name, ed.Name, schema.Name)
			case schema.Enums[ed.Name] != nil:
				held := schema.Enums[ed.Name]
				if held.Origin != ir.OriginBehavior {
					r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add enum %s, and %s already declares an enum of that name; rename it (#729)", t.Operation, t.Table.Name, ed.Name, schema.Name)
				} else if !behaviorops.SameEnumValues(held, ed) {
					r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add enum %s (%s), which %s already holds with values (%s) (#729)",
						t.Operation, t.Table.Name, ed.Name, strings.Join(enumWireValues(ed), ", "), schema.Name, strings.Join(enumWireValues(held), ", "))
				}
			case plannedEnums[ed.Name] != nil && !behaviorops.SameEnumValues(plannedEnums[ed.Name], ed):
				r.errorOn(t.Operation, t.Body.Owner, "%s: create behaviors of %s add enum %s, which collides with another table's create behavior enum of that name (#729)", t.Operation, t.Table.Name, ed.Name)
			}
			plannedEnums[ed.Name] = ed
		}
	}
}

func enumWireValues(ed *ir.EnumDef) []string {
	out := make([]string, 0, len(ed.Values))
	for _, v := range ed.Values {
		if v.SerializedAs != "" {
			out = append(out, v.SerializedAs)
		} else {
			out = append(out, v.Name)
		}
	}
	return slices.Clip(out)
}
