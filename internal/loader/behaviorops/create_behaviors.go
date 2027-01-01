package behaviorops

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// CreateBehaviorsMember is the optional body member added to a create
// @tableOperation's body view when the target table composes behaviors that
// declare create parameters (#729).
const CreateBehaviorsMember = ir.TableOperationBehaviors

// CreateBehaviorsType is the name of the API input type holding a table's
// create behavior parameters by use member (FilingCreateBehaviors).
func CreateBehaviorsType(typeName string) string {
	return typeName + "CreateBehaviors"
}

// CreateParamsType is the name of the API input type holding one use's
// create parameters (FilingRecurrenceCreateParams).
func CreateParamsType(typeName, use string) string {
	return Base(typeName, use) + "CreateParams"
}

// TakesCreateParams reports whether a behavior declares create parameters
// (Recurrence's recurrence, Dependencies' blockers, #729).
func TakesCreateParams(declaration registry.Behavior) bool {
	text := strings.TrimSpace(string(declaration.CreateParamsSchema))
	return text != "" && text != "null"
}

// CreateBehaviorMembers returns the use members of td whose registered
// behaviors declare create parameters, in td.TableBehaviors() order.
func CreateBehaviorMembers(td *ir.TypeDef, reg *registry.Registry) []string {
	if td == nil || reg == nil {
		return nil
	}
	var members []string
	for _, ref := range td.TableBehaviors() {
		declaration, ok := reg.Behavior(ref.Name)
		if !ok || !TakesCreateParams(declaration) {
			continue
		}
		members = append(members, behaviorlayout.UseMember(ref))
	}
	return members
}

// HasExpandedCreateBehaviors reports whether body holds the expanded
// OriginBehavior behaviors member of type <tableName>CreateBehaviors.
func HasExpandedCreateBehaviors(body *ir.TypeDef, tableName string) bool {
	if body == nil || tableName == "" {
		return false
	}
	want := CreateBehaviorsType(tableName)
	for _, fd := range body.Fields {
		if IsExpandedCreateBehaviorsField(fd, want) {
			return true
		}
	}
	return false
}

// IsExpandedCreateBehaviorsField reports whether fd is the expanded optional
// behaviors member referencing typeName (<Table>CreateBehaviors).
func IsExpandedCreateBehaviorsField(fd *ir.FieldDef, typeName string) bool {
	return fd != nil &&
		fd.Name == CreateBehaviorsMember &&
		fd.Origin == ir.OriginBehavior &&
		fd.TypeRef.Name == typeName &&
		!fd.TypeRef.IsArray &&
		!fd.TypeRef.IsMap &&
		!fd.Required
}

// CreateBehaviorTarget is one POST @tableOperation create route whose target
// table has at least one behavior use that takes create parameters.
type CreateBehaviorTarget struct {
	Operation string
	Set       *ir.OperationSet
	Op        *ir.FieldDef
	Body      *ir.TypeDef
	Table     *ir.TypeDef
	Members   []string
}

var routePathParam = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// CreateBehaviorTargets returns every POST @tableOperation in api whose single
// required @source body view targets a table in db with at least one behavior
// use declaring create parameters, in operation-set and operation order.
func CreateBehaviorTargets(api, db *ir.Schema, reg *registry.Registry) []CreateBehaviorTarget {
	if api == nil || db == nil || reg == nil {
		return nil
	}
	var out []CreateBehaviorTarget
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.TableOperation == nil || !strings.EqualFold(op.HTTPMethod, "POST") {
				continue
			}
			if op.TypeRef.IsArray || op.TypeRef.IsMap || op.TypeRef.IsArrayOfArrays || op.FileDownload != nil {
				continue
			}
			resultView := viewDefOf(api, op.TypeRef.Name)
			if resultView == nil || resultView.Source == nil {
				continue
			}
			inPath := map[string]bool{}
			for _, match := range routePathParam.FindAllStringSubmatch(op.RestPath, -1) {
				inPath[match[1]] = true
			}
			var bodyArgs []*ir.ArgumentDef
			for _, arg := range op.Arguments {
				switch {
				case arg == nil, arg.Sort != nil, arg.Search, arg.IsQuery, inPath[arg.Name]:
				default:
					bodyArgs = append(bodyArgs, arg)
				}
			}
			if len(bodyArgs) != 1 {
				continue
			}
			arg := bodyArgs[0]
			if arg.TypeRef.IsArray || arg.TypeRef.IsMap || !arg.Required {
				continue
			}
			bodyView := viewDefOf(api, arg.TypeRef.Name)
			if bodyView == nil || bodyView.Source == nil {
				continue
			}
			if bodyView.Source.Target != resultView.Source.Target {
				continue
			}
			service, tableName := splitSourceTarget(bodyView.Source.Target)
			if service != db.Name {
				continue
			}
			td := db.Types[tableName]
			if td == nil || td.Role != ir.RoleDBTable || td.JsonField || td.Projection != nil || td.ReleasedOf != "" {
				continue
			}
			if key := keyField(td); key != nil && inPath[key.Name] {
				// A POST carrying the table's key is a merge or an invalid
				// keyed POST, not a create.
				continue
			}
			members := CreateBehaviorMembers(td, reg)
			if len(members) == 0 {
				continue
			}
			out = append(out, CreateBehaviorTarget{
				Operation: set.Name + "." + op.Name,
				Set:       set,
				Op:        op,
				Body:      bodyView,
				Table:     td,
				Members:   members,
			})
		}
	}
	return out
}

// CreateBehaviorsPlan is what the create-behaviors expansion adds for one
// table: <Type>CreateBehaviors, each use's <Type><Member>CreateParams, any
// nested input types, narrowed enums, and referenced scalars.
type CreateBehaviorsPlan struct {
	Table   string
	Type    string
	Members []string
	*Plan
}

// PlanCreateBehaviors builds the API input types and narrowed enums for the
// create behavior parameters of td, a table of db. Returns (nil, nil) when no
// use of td has create parameters.
func (planner *Planner) PlanCreateBehaviors(td *ir.TypeDef) (*CreateBehaviorsPlan, error) {
	db, reg := planner.db, planner.reg
	if td == nil || db == nil || reg == nil {
		return nil, nil
	}
	p := &Plan{}
	b := &builder{plan: p, named: map[string]bool{}, operation: CreateBehaviorsMember}
	var members []string
	var fields []*ir.FieldDef
	for _, ref := range td.TableBehaviors() {
		declaration, ok := reg.Behavior(ref.Name)
		if !ok || !TakesCreateParams(declaration) {
			continue
		}
		use := behaviorlayout.UseMember(ref)
		base := Base(td.Name, use)
		narrowed, err := behaviortypes.Narrow(declaration, ref.Config, behaviortypes.Target{
			Schema: db.Name, Base: base, Document: db, Instance: td, SpecFields: planner.models.SpecFields,
		})
		if err != nil {
			return nil, fmt.Errorf("behaviorops: create behaviors of %s's %s, %s: %w", td.Name, use, behaviortypes.An(ref.Name), err)
		}
		if narrowed.CreateParams == nil {
			continue
		}
		owner := td.Name + "'s " + use
		if !ref.FieldAnchored() {
			owner = td.Name + "'s"
		}
		b.aliases = map[string]behaviortypes.Alias{}
		for _, alias := range narrowed.Aliases {
			alias.Doc = strings.ReplaceAll(alias.Doc, behaviortypes.An(base)+"'s", owner)
			b.aliases[alias.Name] = alias
		}
		b.use = use
		paramsName := CreateParamsType(td.Name, use)
		comment := fmt.Sprintf("The create parameters of %s's %s (%s).", td.Name, use, ref.Name)
		var fieldRef ir.TypeRef
		if s, ok := narrowed.CreateParams.(map[string]any); ok && isObject(s) {
			if properties, _ := s["properties"].(map[string]any); len(properties) > 0 {
				b.object(s, properties, paramsName, comment, ir.RoleAPIInput)
				fieldRef = ir.TypeRef{Name: paramsName}
			} else if _, hasAdditional := s["additionalProperties"].(map[string]any); hasAdditional {
				fieldRef, _ = b.typeOf(s, paramsName, ir.RoleAPIInput)
			} else {
				if b.claim("type", paramsName) {
					b.plan.Types = append(b.plan.Types, &ir.TypeDef{
						Name:    paramsName,
						Comment: comment,
						Role:    ir.RoleAPIInput,
						Origin:  ir.OriginBehavior,
					})
				}
				fieldRef = ir.TypeRef{Name: paramsName}
			}
		} else {
			fieldRef, _ = b.typeOf(narrowed.CreateParams, paramsName, ir.RoleAPIInput)
		}
		members = append(members, use)
		fields = append(fields, &ir.FieldDef{
			Name:    use,
			Comment: fmt.Sprintf("Create parameters for %s's %s; absent, it runs with none.", td.Name, use),
			TypeRef: fieldRef,
			Origin:  ir.OriginBehavior,
		})
	}
	if len(fields) == 0 {
		return nil, nil
	}
	container := CreateBehaviorsType(td.Name)
	b.use = members[0]
	if b.claim("type", container) {
		b.plan.Types = append(b.plan.Types, &ir.TypeDef{
			Name:    container,
			Comment: fmt.Sprintf("Behavior create parameters for a new %s row, by use member (#729).", td.Name),
			Role:    ir.RoleAPIInput,
			Origin:  ir.OriginBehavior,
			Fields:  fields,
		})
	}
	return &CreateBehaviorsPlan{
		Table:   td.Name,
		Type:    container,
		Members: members,
		Plan:    p,
	}, nil
}

// ExpandCreateBehaviors adds <Type>CreateBehaviors, each use's
// <Type><Member>CreateParams, and narrowed enums to api for every POST
// @tableOperation whose target table in db has behaviors declaring create
// parameters (#729), and appends an optional behaviors member to each create
// body view. Identical narrowed enums already added by @behaviorOperations
// are deduplicated. Returns the scalar names referenced by added types so the
// loader can hydrate them from the registry. It may run again on its own
// output.
func ExpandCreateBehaviors(api, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	targets := CreateBehaviorTargets(api, db, reg)
	if len(targets) == 0 {
		return nil, nil
	}
	if err := checkCreateBehaviorTargets(api, targets); err != nil {
		return nil, err
	}
	planner := NewPlanner(db, reg)
	plans := map[string]*CreateBehaviorsPlan{}
	var tableOrder []string
	for _, target := range targets {
		if _, seen := plans[target.Table.Name]; seen {
			continue
		}
		plan, err := planner.PlanCreateBehaviors(target.Table)
		if err != nil {
			return nil, err
		}
		if plan == nil {
			continue
		}
		plans[target.Table.Name] = plan
		tableOrder = append(tableOrder, target.Table.Name)
	}
	if len(tableOrder) == 0 {
		return nil, nil
	}
	if api.Types == nil {
		api.Types = map[string]*ir.TypeDef{}
	}
	if api.Enums == nil {
		api.Enums = map[string]*ir.EnumDef{}
	}
	var scalars []string
	for _, tableName := range tableOrder {
		plan := plans[tableName]
		for _, ed := range plan.Enums {
			if held := api.Enums[ed.Name]; held != nil {
				if held.Origin != ir.OriginBehavior || !SameEnumValues(held, ed) {
					return nil, fmt.Errorf("behaviorops: create behaviors of %s add enum %s (%s), which collides with %s's enum %s (%s)", tableName, ed.Name, strings.Join(enumValues(ed), ", "), api.Name, held.Name, strings.Join(enumValues(held), ", "))
				}
				continue
			}
			if api.Types[ed.Name] != nil {
				return nil, fmt.Errorf("behaviorops: create behaviors of %s add enum %s, and %s already declares a type of that name", tableName, ed.Name, api.Name)
			}
			ed.Owner = api.Name
			api.Enums[ed.Name] = ed
		}
		for _, td := range plan.Types {
			if held := api.Types[td.Name]; held != nil {
				if held.Origin != ir.OriginBehavior || !SameExpandedType(held, td) {
					return nil, fmt.Errorf("behaviorops: create behaviors of %s add type %s, and %s already declares a type of that name", tableName, td.Name, api.Name)
				}
				continue
			}
			if api.Enums[td.Name] != nil {
				return nil, fmt.Errorf("behaviorops: create behaviors of %s add type %s, and %s already declares an enum of that name", tableName, td.Name, api.Name)
			}
			td.Owner = api.Name
			api.Types[td.Name] = td
		}
		for _, name := range plan.Scalars {
			if !slices.Contains(scalars, name) {
				scalars = append(scalars, name)
			}
		}
	}
	expandedBodies := map[string]bool{}
	for _, target := range targets {
		plan := plans[target.Table.Name]
		if plan == nil || expandedBodies[target.Body.Name] {
			continue
		}
		expandedBodies[target.Body.Name] = true
		if HasExpandedCreateBehaviors(target.Body, target.Table.Name) {
			continue
		}
		target.Body.Fields = append(target.Body.Fields, &ir.FieldDef{
			Name:    CreateBehaviorsMember,
			Comment: fmt.Sprintf("Behavior create parameters for the new %s row, by use member (#729).", target.Table.Name),
			TypeRef: ir.TypeRef{Name: plan.Type},
			Origin:  ir.OriginBehavior,
		})
	}
	if len(scalars) > 0 {
		if api.Scalars == nil {
			api.Scalars = map[string]*ir.ScalarDef{}
		}
		for _, name := range scalars {
			if api.Scalars[name] != nil {
				continue
			}
			def := &ir.ScalarDef{Name: name}
			if declared := db.Scalars[name]; declared != nil {
				def = declared.Clone()
			}
			api.Scalars[name] = def
		}
	}
	return scalars, nil
}

// SameEnumValues reports whether two enums hold the exact same wire values in
// the same order.
func SameEnumValues(a, b *ir.EnumDef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(enumValues(a), enumValues(b))
}

// SameExpandedType reports whether two behavior-expanded TypeDefs have the
// same name, role, and fields (name, type ref, required, origin).
func SameExpandedType(a, b *ir.TypeDef) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Name != b.Name || a.Role != b.Role || len(a.Fields) != len(b.Fields) {
		return false
	}
	for i := range a.Fields {
		fa, fb := a.Fields[i], b.Fields[i]
		if fa == nil || fb == nil {
			if fa != fb {
				return false
			}
			continue
		}
		if fa.Name != fb.Name || fa.TypeRef != fb.TypeRef || fa.Required != fb.Required || fa.Origin != fb.Origin {
			return false
		}
	}
	return true
}

func viewDefOf(api *ir.Schema, name string) *ir.TypeDef {
	if name == "" {
		return nil
	}
	if td := api.Types[name]; td != nil {
		return td
	}
	return api.Inputs[name]
}

func splitSourceTarget(target string) (service, typeName string) {
	if i := strings.LastIndex(target, "."); i >= 0 {
		return target[:i], target[i+1:]
	}
	return "", target
}

func checkCreateBehaviorTargets(api *ir.Schema, targets []CreateBehaviorTarget) error {
	targetOps := map[*ir.FieldDef]bool{}
	bodyTargets := map[string]CreateBehaviorTarget{}
	for _, target := range targets {
		targetOps[target.Op] = true
		if _, seen := bodyTargets[target.Body.Name]; !seen {
			bodyTargets[target.Body.Name] = target
		}
		for _, fd := range target.Table.Fields {
			if fd != nil && fd.Name == CreateBehaviorsMember {
				return fmt.Errorf("behaviorops: %s: %s declares a field %s, which collides with the create behaviors member on %s (#729)", target.Operation, target.Table.Name, CreateBehaviorsMember, target.Body.Name)
			}
		}
		wantType := CreateBehaviorsType(target.Table.Name)
		for _, fd := range target.Body.Fields {
			if fd != nil && fd.Name == CreateBehaviorsMember && !IsExpandedCreateBehaviorsField(fd, wantType) {
				return fmt.Errorf("behaviorops: %s: create body %s already declares a field %s (#729)", target.Operation, target.Body.Name, CreateBehaviorsMember)
			}
		}
	}
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.Origin == ir.OriginBehavior {
				continue
			}
			other := set.Name + "." + op.Name
			if target, used := bodyTargets[op.TypeRef.Name]; used {
				return fmt.Errorf("behaviorops: %s: create body %s cannot also be the result view of %s (#729)", target.Operation, target.Body.Name, other)
			}
			if targetOps[op] {
				continue
			}
			for _, arg := range op.Arguments {
				if arg == nil {
					continue
				}
				if target, used := bodyTargets[arg.TypeRef.Name]; used {
					return fmt.Errorf("behaviorops: %s: create body %s cannot also be used by %s (#729)", target.Operation, target.Body.Name, other)
				}
			}
		}
	}
	return nil
}
