// Package behaviorops adds a table's behavior operations to an API
// (D103, #587). An API marks a class with no members
// @behaviorOperations(Type), from @superschematic/api, naming a table of its
// database that composes a behavior, by implements or on a field:
//
//	@behaviorOperations(Order)
//	@requirePermission(["orders.write"])
//	export abstract class OrderActions {}
//
// Once the set passes its checks (verify.CheckBehaviorOperations), and
// before the rest of the verification pass, the loader fills it here with
// one operation for each operation of each behavior the table composes, in
// the table's list order (the behaviors it implements, then those on its
// fields) and then declaration order, each named by the use's member
// (behaviorlayout.UseMember: the field, or the behavior's storage key in
// camel case): POST order/{id}/status/transition, named statusTransition,
// or POST ticket/{id}/timers/fire-timer, named timersFireTimer, taking the
// row's key and an input of the operation's parameters and returning its
// result, with generated @docs and an @mcp handle (order_status_transition,
// ticket_timers_fire_timer), or a hidden @mcp when the set's
// @requireService admits only calling services (D37), the set's clause as
// its own, and the marker ir.FieldDef.BehaviorOperation, whose Use is the
// use's id (status, Timers). An operation a declaration gives the scope
// schema runs on the table as a whole (D104): its route names no row,
// POST account/pool/pick (TableRestPath), it takes no key, and its marker
// says Table, which the servers run as a command without a row. One whose
// scope is namespace is left out, of which the build warns.
// The input and result types, and the enums they name, are the
// declaration's schemas as the config narrows them (behaviortypes.Narrow),
// as the repositories type them. So every check the pass makes of an
// authored operation holds for these, and the OpenAPI document, the SDKs,
// the permission catalog and the tool documents read them as any other;
// only the servers route them, to a generated handler that runs them
// through the behaviors' core.
package behaviorops

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The scalars an added type names where a schema node has no type of the
// IR's own: an integer, and any value no type describes.
const (
	int64Scalar = "Generic.Int64"
	jsonScalar  = "Generic.JSON"
)

// OperationName is the name of the operation the expansion adds for op of
// the use whose member is use (behaviorlayout.UseMember): the member and
// the operation's (statusTransition, timersFireTimer).
func OperationName(use, op string) string {
	return use + codegen.ToPascalCase(op)
}

// Base is the name the narrowing of the use whose member is use on
// typeName names its types by (OrderStatus, TicketTimers), as the
// repositories name theirs.
func Base(typeName, use string) string {
	return typeName + codegen.ToPascalCase(use)
}

// InputType is the name of the input type of the use's op
// (OrderStatusTransitionInput).
func InputType(typeName, use, op string) string {
	return Base(typeName, use) + codegen.ToPascalCase(op) + "Input"
}

// ResultType is the name of the result type of the use's op
// (OrderStatusTransitionResult).
func ResultType(typeName, use, op string) string {
	return Base(typeName, use) + codegen.ToPascalCase(op) + "Result"
}

// RestPath is the route of the use's op, below the API's prefix, which
// addresses the row by key (order/{id}/status/transition,
// shipment/{id}/payment-status/transition).
func RestPath(typeName, key, use, op string) string {
	return codegen.ToKebabCase(typeName) + "/{" + key + "}/" + codegen.ToKebabCase(use) + "/" + codegen.ToKebabCase(op)
}

// TableRestPath is the route of the use's op of the table as a whole
// (D104), below the API's prefix: the row route with its key segment gone,
// as an engine's schema route drops the instance (account/pool/pick,
// job/lease/expire-holder).
func TableRestPath(typeName, use, op string) string {
	return codegen.ToKebabCase(typeName) + "/" + codegen.ToKebabCase(use) + "/" + codegen.ToKebabCase(op)
}

// Handle is the MCP handle of the use's op (order_status_transition).
func Handle(typeName, use, op string) string {
	return codegen.ToSnakeCase(typeName) + "_" + codegen.ToSnakeCase(use) + "_" + codegen.ToSnakeCase(op)
}

// RequireServiceToolReason is the @mcp hidden reason of an operation the
// expansion adds to set, a set whose @requireService admits only calling
// services: no end user's agent can call its tool (D37).
func RequireServiceToolReason(set string) string {
	return "Only the services that @requireService on " + set + " admits call it (D37)."
}

// Capability is the @docs capability of the use's op
// (order.status.transition, shipment.payment-status.transition).
func Capability(typeName, use, op string) string {
	return codegen.ToKebabCase(typeName) + "." + codegen.ToKebabCase(use) + "." + codegen.ToKebabCase(op)
}

// Title is the @docs title of the use's op (Order status: transition,
// Shipment payment status: transition).
func Title(typeName, use, op string) string {
	return typeName + " " + words(use) + ": " + words(op)
}

// words writes a camelCase name as lowercase words.
func words(name string) string {
	return strings.ReplaceAll(codegen.ToKebabCase(name), "-", " ")
}

// ConfigPermissions are the permissions a use's config names: every string
// under a key named permission or ending in Permission, at any depth,
// sorted and each once (a Workflow transition's, and the Workflow's
// overridePermission, D104). Each operation of a use whose declaration
// does not say which operation checks which lists them all; one whose
// declaration says (registry.BehaviorDeclaration.StatesPermissions, D103's
// step 5) lists its own (registry.OperationPermissions).
func ConfigPermissions(config []byte) []string {
	if len(config) == 0 {
		return nil
	}
	decoded, err := behaviortypes.DecodeSchema(config)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			for key, value := range v {
				if text, ok := value.(string); ok && (key == "permission" || strings.HasSuffix(key, "Permission")) && text != "" {
					if !slices.Contains(out, text) {
						out = append(out, text)
					}
					continue
				}
				walk(value)
			}
		case []any:
			for _, value := range v {
				walk(value)
			}
		}
	}
	walk(decoded)
	sort.Strings(out)
	return out
}

// Added is a type or an enum the expansion adds for one set: its kind
// ("type" or "enum"), its name, and the use and operation it is added
// for, the first that names it.
type Added struct {
	Kind      string
	Name      string
	Use       string
	Operation string
}

// Plan is what the expansion adds for one @behaviorOperations set: its
// operations, and the types and enums they take and return, in the order
// they are first named.
type Plan struct {
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Enums      []*ir.EnumDef
	// Added lists every type and enum, in the order they are first named.
	Added []Added
	// Scalars are the scalar names the operations and types name.
	Scalars []string
}

// PreconditionsMember is the member of a behavior operation's input that
// presents the caller's preconditions (D16, D104), on a table one of whose
// uses' behaviors takes one (Lease's fencing token): each use's entry by its
// use id, { "Lease": { "token": 3 } }, as the core's command carries them.
// It is a body member rather than a header, beside the parameters, which
// the build keeps from taking its name (verify.CheckBehaviorOperations).
const PreconditionsMember = "preconditions"

// PreconditionsType is the name of the type of a table's preconditions
// member (JobPreconditions), and PreconditionType that of one use's entry
// of it, by the use's member (JobLeasePrecondition).
func PreconditionsType(typeName string) string {
	return typeName + "Preconditions"
}

// PreconditionType is the name of the type of the entry of the use whose
// member is use in typeName's preconditions (JobLeasePrecondition).
func PreconditionType(typeName, use string) string {
	return typeName + codegen.ToPascalCase(use) + "Precondition"
}

// TakesPreconditions reports whether a behavior takes a precondition from a
// caller: its declaration has a preconditionSchema (Lease's, D16).
func TakesPreconditions(declaration registry.Behavior) bool {
	text := strings.TrimSpace(string(declaration.PreconditionSchema))
	return text != "" && text != "null"
}

// Serves reports whether a @behaviorOperations set serves op: one that
// runs on a row (scope instance, or none) or on the table as a whole
// (scope schema, RunsOnTheTable), which the core runs as a command without
// a row (D104). One that runs on a namespace as a whole (Comments') the
// core runs no command for, so the set leaves it out, of which the build
// warns (D103, D104).
func Serves(op registry.BehaviorOperation) bool {
	return op.Scope != registry.OperationScopeNamespace
}

// ViewOperation is the operation name the expansion adds for a use whose
// behavior computes a field at a read (registry.ComputedAtRead: Comments'
// unread, each reader's own; Rollups' values; Dependencies' blocked;
// Blueprint's children), reading those fields through the core's read
// action as the caller (#713, #812, #1008).
const ViewOperation = "view"

// HasView reports whether declaration declares a field the core's read of
// a row computes (registry.ComputedAtRead), so a @behaviorOperations set
// serves a read-only view operation for the use: the uses whose
// repositories hold a view (behaviorlayout.Use.View, #713, #1008).
func HasView(declaration registry.Behavior) bool {
	for _, field := range declaration.Fields {
		if registry.ComputedAtRead(declaration.Name, field) {
			return true
		}
	}
	return false
}

// viewDescription says what the view operation of the use of declaration
// on typeName reads: the caller's own values for a use every computed
// field of which is per-reader (Comments' unread), and the values the
// behavior computes at the read otherwise (Rollups' values).
func viewDescription(declaration registry.Behavior, use, typeName string) string {
	for _, field := range declaration.Fields {
		if registry.ComputedAtRead(declaration.Name, field) && !field.PerReader {
			return fmt.Sprintf("Reads what %s computes at a read of the %s row, as the caller.", use, typeName)
		}
	}
	return fmt.Sprintf("Reads the caller's per-reader %s view on %s.", use, typeName)
}

// RunsOnTheTable reports whether op runs on the table as a whole (D104):
// its declaration gives the scope schema (Pool's pick, Lease's
// expireHolder), so its route names no row and the core runs it as a
// command without a row.
func RunsOnTheTable(op registry.BehaviorOperation) bool {
	return op.Scope == registry.OperationScopeSchema
}

// Planner shares the database models while planning a single verification
// or expansion pass. The API changes during expansion, the database does not.
type Planner struct {
	db     *ir.Schema
	reg    *registry.Registry
	models *behaviorlayout.Models
}

// NewPlanner plans operations and workers over db as it stands now.
func NewPlanner(db *ir.Schema, reg *registry.Registry) *Planner {
	return &Planner{db: db, reg: reg, models: behaviorlayout.NewModels(db)}
}

// PlanSet works out what the expansion adds for set, a @behaviorOperations
// set whose table db, the API's database, declares, reading the behaviors' declarations
// from reg. It assumes the table is one (verify.CheckBehaviorOperations):
// declared by db, keyed by one field, one of whose fields is a behavior
// registered in reg. It leaves out an operation it does not serve (Serves:
// one of a namespace), of which the build warns. It fails only when a
// declaration does not narrow.
func PlanSet(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry) (*Plan, error) {
	return NewPlanner(db, reg).PlanSet(set)
}

// PlanSet is [PlanSet] using this pass's database models.
func (planner *Planner) PlanSet(set *ir.OperationSet) (*Plan, error) {
	db, reg := planner.db, planner.reg
	td := db.Types[set.BehaviorOperations.Type]
	if td == nil {
		return nil, fmt.Errorf("behaviorops: %s: %s declares no type %s", set.Name, db.Name, set.BehaviorOperations.Type)
	}
	key := keyField(td)
	if key == nil {
		return nil, fmt.Errorf("behaviorops: %s: %s has no @key field", set.Name, td.Name)
	}
	policy := reg.ToolInvocationPolicy()
	p := &Plan{}
	b := &builder{plan: p, named: map[string]bool{}}
	b.useScalar(key.TypeRef.Name)
	if err := b.preconditions(td, reg); err != nil {
		return nil, fmt.Errorf("behaviorops: %s: %w", set.Name, err)
	}
	for _, ref := range td.TableBehaviors() {
		declaration, ok := reg.Behavior(ref.Name)
		if !ok {
			return nil, fmt.Errorf("behaviorops: %s: %s's %s is the behavior %s, which is not registered", set.Name, td.Name, ref.UseID(), ref.Name)
		}
		use := behaviorlayout.UseMember(ref)
		base := Base(td.Name, use)
		narrowed, err := behaviortypes.Narrow(declaration, ref.Config, behaviortypes.Target{
			Schema: db.Name, Base: base, Document: db, Instance: td, SpecFields: planner.models.SpecFields,
		})
		if err != nil {
			return nil, fmt.Errorf("behaviorops: %s: %s's %s, %s: %w", set.Name, td.Name, use, behaviortypes.An(ref.Name), err)
		}
		// A narrowing's doc names the type it narrows by its base, which
		// is the type's name and the use's member (an OrderStatus's, a
		// TicketTimers's): its docs name the field instead (Order's
		// status), as the repositories' do, and the table for a use it
		// implements (Ticket's).
		owner := td.Name + "'s " + use
		if !ref.FieldAnchored() {
			owner = td.Name + "'s"
		}
		b.aliases = map[string]behaviortypes.Alias{}
		for _, alias := range narrowed.Aliases {
			alias.Doc = strings.ReplaceAll(alias.Doc, behaviortypes.An(base)+"'s", owner)
			b.aliases[alias.Name] = alias
		}
		// The permissions the config names, under members that say so and
		// those its narrowing reads (Seats' take and assign, D104).
		permissions := ConfigPermissions(ref.Config)
		for _, permission := range narrowed.Permissions {
			if !slices.Contains(permissions, permission) {
				permissions = append(permissions, permission)
			}
		}
		slices.Sort(permissions)
		// A declaration that says which operation checks which permission
		// (D103's step 5) lists each operation's alone: the strings its
		// permissions' paths reach in the config.
		states := declaration.StatesPermissions()
		for _, op := range declaration.Operations {
			if !Serves(op) || registry.TableLeavesOut(ref.Name, op.Name) != "" {
				// The build warns of the first (verify.CheckBehaviorOperations).
				continue
			}
			checks := permissions
			if states {
				checks = registry.OperationPermissions(op, ref.Config)
			}
			b.use, b.operation = use, op.Name
			p.Operations = append(p.Operations, b.operationOf(set, db, td, key, ref, op, narrowed, checks, policy))
		}
		if HasView(declaration) {
			b.use, b.operation = use, ViewOperation
			p.Operations = append(p.Operations, b.viewOperationOf(set, db, td, key, ref, declaration, narrowed, policy))
		}
	}
	return p, nil
}

// operationOf is the operation the expansion adds for op of the use ref,
// named by its member and marked with its id. One of the table as a whole
// (RunsOnTheTable, D104) is routed at TableRestPath and takes no key, and
// its input presents no preconditions: a precondition is a row's, which
// the core refuses on a command without a row.
func (b *builder) operationOf(set *ir.OperationSet, db *ir.Schema, td *ir.TypeDef, key *ir.FieldDef, ref ir.BehaviorRef, op registry.BehaviorOperation, narrowed behaviortypes.Narrowing, permissions []string, policy registry.ToolInvocationPolicy) *ir.FieldDef {
	use := behaviorlayout.UseMember(ref)
	table := RunsOnTheTable(op)
	out := &ir.FieldDef{
		Name:       OperationName(use, op.Name),
		Comment:    op.Description,
		Required:   true,
		HTTPMethod: "POST",
		RestPath:   RestPath(td.Name, key.Name, use, op.Name),
		Arguments: []*ir.ArgumentDef{{
			Name:     key.Name,
			Comment:  "The key of the " + td.Name + " row the operation runs on.",
			TypeRef:  ir.TypeRef{Name: key.TypeRef.Name},
			Required: true,
		}},
		Auth:        set.Auth,
		Permissions: slices.Clone(set.Permissions),
		Public:      set.Public,
		Docs: &ir.OperationDocs{
			Title:         Title(td.Name, use, op.Name),
			Description:   op.Description,
			Capability:    Capability(td.Name, use, op.Name),
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
		},
		MCP: &ir.OperationMCP{
			Handle:     Handle(td.Name, use, op.Name),
			Invocation: ir.MCPInvocation{Key: policy.Key, Value: op.InvocationPolicy},
		},
		Origin: ir.OriginBehavior,
		BehaviorOperation: &ir.BehaviorOperation{
			Database:    db.Name,
			Type:        td.Name,
			Key:         key.Name,
			Use:         ref.UseID(),
			Behavior:    ref.Name,
			Operation:   op.Name,
			Writes:      op.Writes,
			Table:       table,
			Permissions: slices.Clone(permissions),
		},
	}
	if table {
		out.RestPath = TableRestPath(td.Name, use, op.Name)
		out.Arguments = nil
	}
	if out.MCP.Invocation.Value == "" {
		out.MCP.Invocation.Value = policy.Default
	}
	applyBehaviorOperationsMCP(set, out, use, op, policy)
	if callers := ir.EffectiveServiceCallers(set, out); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		// Only a calling service reaches the route, so no end user's agent
		// can call the tool: the tool documents leave it out, and the
		// record says why, as @mcp({ hidden: true, reason }) would (D37).
		out.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: RequireServiceToolReason(set.Name)}
	}
	if !op.Writes {
		out.Docs.ReplayMode = ir.DocsReplayModeReadOnly
	}
	if ref.Name == "Collaborative" && op.Name == "draft" {
		out.HTTPMethod = "GET"
		out.Subscribable = &ir.SubscribableConfig{
			Watches: []string{td.Name},
			WatchKeys: []ir.SubscribableWatchKey{{
				Table: td.Name,
				Key:   key.Name,
			}},
		}
	}
	params, _ := narrowed.Params[op.Name].(map[string]any)
	properties, _ := params["properties"].(map[string]any)
	out.BehaviorOperation.Nulls = nullsOf(properties)
	preconditioned := b.preconditioned != "" && !table
	if len(properties) > 0 || preconditioned {
		name := InputType(td.Name, use, op.Name)
		comment := fmt.Sprintf("The parameters of %s's %s %s.", td.Name, use, op.Name)
		if len(properties) > 0 {
			b.object(params, properties, name, comment, ir.RoleAPIInput)
		} else if b.claim("type", name) {
			b.plan.Types = append(b.plan.Types, &ir.TypeDef{Name: name, Comment: comment, Role: ir.RoleAPIInput, Origin: ir.OriginBehavior})
		}
		if preconditioned {
			b.presentPreconditions(name)
		}
		out.Arguments = append(out.Arguments, &ir.ArgumentDef{Name: ir.BehaviorInputArgument, TypeRef: ir.TypeRef{Name: name}, Required: true})
	}
	result := narrowed.Results[op.Name]
	name := ResultType(td.Name, use, op.Name)
	if s, ok := result.(map[string]any); ok && isObject(s) {
		if properties, _ := s["properties"].(map[string]any); len(properties) > 0 {
			b.object(s, properties, name, fmt.Sprintf("What %s's %s %s returns.", td.Name, use, op.Name), ir.RoleEmbeddedStruct)
			out.TypeRef = ir.TypeRef{Name: name}
			return out
		}
	}
	resultRef, nullable := b.typeOf(result, name, ir.RoleEmbeddedStruct)
	out.TypeRef, out.Required = resultRef, !nullable
	return out
}

// viewOperationOf is the read-only GET operation the expansion adds for a
// use whose behavior computes a field at a read (HasView, #713, #1008):
// routed at GET <type>/{<key>}/<use>/view, taking the row's key alone and
// returning <Table><Use>ViewResult with each such field narrowed by
// behaviortypes.Narrow, as the repository's view answers it.
func (b *builder) viewOperationOf(set *ir.OperationSet, db *ir.Schema, td *ir.TypeDef, key *ir.FieldDef, ref ir.BehaviorRef, declaration registry.Behavior, narrowed behaviortypes.Narrowing, policy registry.ToolInvocationPolicy) *ir.FieldDef {
	use := behaviorlayout.UseMember(ref)
	description := viewDescription(declaration, use, td.Name)
	out := &ir.FieldDef{
		Name:       OperationName(use, ViewOperation),
		Comment:    description,
		Required:   true,
		HTTPMethod: "GET",
		RestPath:   RestPath(td.Name, key.Name, use, ViewOperation),
		Arguments: []*ir.ArgumentDef{{
			Name:     key.Name,
			Comment:  "The key of the " + td.Name + " row to read the caller's view of.",
			TypeRef:  ir.TypeRef{Name: key.TypeRef.Name},
			Required: true,
		}},
		Auth:        set.Auth,
		Permissions: slices.Clone(set.Permissions),
		Public:      set.Public,
		Docs: &ir.OperationDocs{
			Title:         Title(td.Name, use, ViewOperation),
			Description:   description,
			Capability:    Capability(td.Name, use, ViewOperation),
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
			ReplayMode:    ir.DocsReplayModeReadOnly,
		},
		MCP: &ir.OperationMCP{
			Handle:     Handle(td.Name, use, ViewOperation),
			Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default},
		},
		Origin: ir.OriginBehavior,
		BehaviorOperation: &ir.BehaviorOperation{
			Database:  db.Name,
			Type:      td.Name,
			Key:       key.Name,
			Use:       ref.UseID(),
			Behavior:  ref.Name,
			Operation: ViewOperation,
			Writes:    false,
			View:      true,
		},
	}
	applyBehaviorOperationsMCP(set, out, use, registry.BehaviorOperation{Name: ViewOperation, Writes: false}, policy)
	if callers := ir.EffectiveServiceCallers(set, out); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		out.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: RequireServiceToolReason(set.Name)}
	}
	properties := map[string]any{}
	var required []any
	for _, field := range declaration.Fields {
		if !registry.ComputedAtRead(declaration.Name, field) {
			continue
		}
		shape, ok := narrowed.Fields[field.Name]
		if !ok {
			continue
		}
		prop := shape.Schema
		if m, ok := prop.(map[string]any); ok {
			if _, hasDesc := m["description"]; !hasDesc && field.Description != "" {
				cloned := make(map[string]any, len(m)+1)
				for k, v := range m {
					cloned[k] = v
				}
				cloned["description"] = field.Description
				prop = cloned
			}
		}
		properties[field.Name] = prop
		if shape.Present {
			required = append(required, field.Name)
		}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	name := ResultType(td.Name, use, ViewOperation)
	b.object(schema, properties, name, fmt.Sprintf("What %s's %s %s returns.", td.Name, use, ViewOperation), ir.RoleEmbeddedStruct)
	out.TypeRef = ir.TypeRef{Name: name}
	return out
}

// applyBehaviorOperationsMCP applies set.BehaviorOperations.MCP overrides to
// out: operation-level overrides beat behavior-level overrides, which beat
// set-level overrides. A visible override at a more specific level unhides
// an operation whose parent behavior or set is hidden, while inheriting any
// invocationPolicy / writeInvocationPolicy from outer rules if it sets none
// of its own.
func applyBehaviorOperationsMCP(set *ir.OperationSet, out *ir.FieldDef, use string, op registry.BehaviorOperation, policy registry.ToolInvocationPolicy) {
	if set == nil || set.BehaviorOperations == nil || set.BehaviorOperations.MCP == nil {
		return
	}
	mcp := set.BehaviorOperations.MCP
	behRule := mcp.Behaviors[use]
	opRule := mcp.Operations[use+"."+op.Name]
	if opRule == nil {
		opRule = mcp.Operations[out.Name]
	}

	hidden, reason := false, ""
	switch {
	case opRule != nil:
		hidden, reason = opRule.Hidden, opRule.Reason
	case behRule != nil:
		hidden, reason = behRule.Hidden, behRule.Reason
	case mcp.Hidden:
		hidden, reason = true, mcp.Reason
	}
	if hidden {
		out.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: reason}
		return
	}

	rulePolicy := func(rule *ir.BehaviorOperationMCP) string {
		if rule == nil || rule.Hidden {
			return ""
		}
		if op.Writes && rule.WriteInvocationPolicy != "" {
			return rule.WriteInvocationPolicy
		}
		return rule.InvocationPolicy
	}

	resolved := rulePolicy(opRule)
	if resolved == "" {
		resolved = rulePolicy(behRule)
	}
	if resolved == "" && !mcp.Hidden {
		if op.Writes && mcp.WriteInvocationPolicy != "" {
			resolved = mcp.WriteInvocationPolicy
		} else if mcp.InvocationPolicy != "" {
			resolved = mcp.InvocationPolicy
		}
	}
	if resolved != "" {
		out.MCP.Invocation = ir.MCPInvocation{Key: policy.Key, Value: resolved}
	}
}

// Expand fills each @behaviorOperations set of api with the operations of
// its table's behaviors, read from db, the API's database, and reg, which
// declares the behaviors, and adds the types and enums they take and return
// (D103). It assumes the sets passed verify.CheckBehaviorOperations, and
// does nothing for an API without such a set. It returns the scalar names
// the added types use, so the caller can hydrate any api did not hold; one
// only db declares is copied from it. It may run again on its own output.
func Expand(api, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	var sets []*ir.OperationSet
	for _, set := range api.OperationSets {
		if set.IsBehaviorOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 || db == nil {
		return nil, nil
	}
	var scalars []string
	planner := NewPlanner(db, reg)
	for _, set := range sets {
		plan, err := planner.PlanSet(set)
		if err != nil {
			return nil, err
		}
		set.Operations = plan.Operations
		if api.Types == nil {
			api.Types = map[string]*ir.TypeDef{}
		}
		if api.Enums == nil {
			api.Enums = map[string]*ir.EnumDef{}
		}
		for _, td := range plan.Types {
			td.Owner = api.Name
			api.Types[td.Name] = td
		}
		for _, ed := range plan.Enums {
			ed.Owner = api.Name
			api.Enums[ed.Name] = ed
		}
		for _, name := range plan.Scalars {
			if !slices.Contains(scalars, name) {
				scalars = append(scalars, name)
			}
		}
	}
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
	return scalars, nil
}

// builder adds the types and enums of one set's operations to its plan,
// each once.
type builder struct {
	plan  *Plan
	named map[string]bool
	// aliases are the current use's narrowing's, by name.
	aliases map[string]behaviortypes.Alias
	// use and operation are what the types being added are for.
	use, operation string
	// preconditioned is the type of the table's preconditions member
	// (PreconditionsType), which every operation's input presents; empty
	// when no use of the table takes a precondition.
	preconditioned string
}

// preconditions adds, when one of td's uses' behaviors takes a
// precondition (TakesPreconditions), the type of td's preconditions member
// (JobPreconditions): one optional member per such use, named by its use
// id, of the type its behavior's preconditionSchema is
// (JobLeasePrecondition), so every operation's input presents it (D16,
// D104). A table none of whose uses takes one gets none.
func (b *builder) preconditions(td *ir.TypeDef, reg *registry.Registry) error {
	// What a refusal of a name the types take says they are for: the
	// use's preconditions (verify.CheckBehaviorOperations).
	b.operation = PreconditionsMember
	var fields []*ir.FieldDef
	for _, ref := range td.TableBehaviors() {
		declaration, ok := reg.Behavior(ref.Name)
		if !ok || !TakesPreconditions(declaration) {
			continue
		}
		schema, err := behaviortypes.DecodeSchema(declaration.PreconditionSchema)
		if err != nil {
			return fmt.Errorf("%s's %s, %s: preconditionSchema: %w", td.Name, ref.UseID(), behaviortypes.An(ref.Name), err)
		}
		s, _ := schema.(map[string]any)
		properties, _ := s["properties"].(map[string]any)
		name := PreconditionType(td.Name, behaviorlayout.UseMember(ref))
		if len(fields) == 0 {
			b.use = behaviorlayout.UseMember(ref)
		}
		comment := fmt.Sprintf("What a caller presents %s's %s, as its precondition: its guard holds the call to it before the row is read (D16, D104).", td.Name, ref.UseID())
		if len(properties) > 0 {
			b.object(s, properties, name, comment, ir.RoleAPIInput)
		} else if b.claim("type", name) {
			b.plan.Types = append(b.plan.Types, &ir.TypeDef{Name: name, Comment: comment, Role: ir.RoleAPIInput, Origin: ir.OriginBehavior})
		}
		fields = append(fields, &ir.FieldDef{
			Name:    ref.UseID(),
			Comment: fmt.Sprintf("%s's precondition; absent, the call presents it none.", ref.UseID()),
			TypeRef: ir.TypeRef{Name: name},
			Origin:  ir.OriginBehavior,
		})
	}
	if len(fields) == 0 {
		return nil
	}
	b.preconditioned = PreconditionsType(td.Name)
	if b.claim("type", b.preconditioned) {
		b.plan.Types = append(b.plan.Types, &ir.TypeDef{
			Name:    b.preconditioned,
			Comment: fmt.Sprintf("What the caller asserts of the %s row, by use, which each use's guard holds the call to before the row is read (D16, D104); a call that presents an entry its use refuses, or one for a use that takes none, is refused.", td.Name),
			Role:    ir.RoleAPIInput,
			Origin:  ir.OriginBehavior,
			Fields:  fields,
		})
	}
	return nil
}

// presentPreconditions adds the preconditions member to the input type
// name, in its fields' key order, as object adds a parameter.
func (b *builder) presentPreconditions(name string) {
	for _, td := range b.plan.Types {
		if td.Name != name {
			continue
		}
		for _, fd := range td.Fields {
			if fd.Name == PreconditionsMember {
				return
			}
		}
		fd := &ir.FieldDef{
			Name:    PreconditionsMember,
			Comment: "What the caller asserts of the row, by use, which each use's guard holds the call to (D16, D104).",
			TypeRef: ir.TypeRef{Name: b.preconditioned},
			Origin:  ir.OriginBehavior,
		}
		at := len(td.Fields)
		for i, existing := range td.Fields {
			if existing.Name > PreconditionsMember {
				at = i
				break
			}
		}
		td.Fields = slices.Insert(td.Fields, at, fd)
		return
	}
}

// claim records name as added, and reports whether it was not before.
func (b *builder) claim(kind, name string) bool {
	if b.named[name] {
		return false
	}
	b.named[name] = true
	b.plan.Added = append(b.plan.Added, Added{Kind: kind, Name: name, Use: b.use, Operation: b.operation})
	return true
}

// useScalar records a scalar the added types name; a primitive is none.
func (b *builder) useScalar(name string) {
	switch name {
	case "string", "number", "boolean":
		return
	}
	if !slices.Contains(b.plan.Scalars, name) {
		b.plan.Scalars = append(b.plan.Scalars, name)
	}
}

// json is the type of a value no other type describes.
func (b *builder) json() ir.TypeRef {
	b.useScalar(jsonScalar)
	return ir.TypeRef{Name: jsonScalar}
}

// typeOf is the type a schema node is, and whether it admits null: an
// alias of a string enum the enum, added once; any other alias its schema
// under its name; a string, an integer, a number and a boolean the IR's; a
// string enum in place an enum named name; an object of properties a type
// named name, of role; an array its items' type as a list, two deep at
// most; an object of no properties whose additionalProperties is a schema
// that schema's type as a map; and anything else, Generic.JSON.
func (b *builder) typeOf(node any, name string, role ir.Role) (ir.TypeRef, bool) {
	s, ok := node.(map[string]any)
	if !ok {
		return b.json(), false
	}
	nullable, kinds := typesOf(s)
	if refName, ok := s[behaviortypes.RefKey].(string); ok {
		alias, ok := b.aliases[refName]
		if !ok {
			return b.json(), nullable
		}
		if values, ok := stringEnum(alias.Schema); ok {
			b.enum(refName, alias.Doc, values)
			return ir.TypeRef{Name: refName}, nullable
		}
		named, aliasNullable := b.typeOf(alias.Schema, refName, role)
		return named, nullable || aliasNullable
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf", "not", "const"} {
		if _, ok := s[key]; ok {
			return b.json(), nullable
		}
	}
	if enum, ok := s["enum"].([]any); ok {
		// An enum of strings is a string enum whether or not its schema
		// says type string (Timers' outcome does not).
		values, isStrings := stringValues(enum)
		if !isStrings || len(kinds) > 1 || (len(kinds) == 1 && kinds[0] != "string") {
			return b.json(), nullable
		}
		b.enum(name, behaviortypes.DescriptionOf(s), values)
		return ir.TypeRef{Name: name}, nullable
	}
	if len(kinds) == 0 {
		if _, ok := s["properties"]; !ok {
			return b.json(), nullable
		}
		kinds = []string{"object"}
	}
	if len(kinds) > 1 {
		return b.json(), nullable
	}
	if scalar, ok := s[behaviortypes.ScalarKey].(string); ok && scalar != "" {
		switch kinds[0] {
		case "string", "integer", "number", "boolean":
			b.useScalar(scalar)
			return ir.TypeRef{Name: scalar}, nullable
		}
	}
	switch kinds[0] {
	case "string":
		return ir.TypeRef{Name: "string"}, nullable
	case "integer":
		b.useScalar(int64Scalar)
		return ir.TypeRef{Name: int64Scalar}, nullable
	case "number":
		return ir.TypeRef{Name: "number"}, nullable
	case "boolean":
		return ir.TypeRef{Name: "boolean"}, nullable
	case "array":
		items := s["items"]
		elem, _ := b.typeOf(items, name, role)
		switch {
		case elem.IsMap || elem.IsArrayOfArrays:
			return b.json(), nullable
		case elem.IsArray:
			elem.IsArrayOfArrays = true
		}
		elem.IsArray = true
		return elem, nullable
	case "object":
		properties, _ := s["properties"].(map[string]any)
		if len(properties) > 0 {
			b.object(s, properties, name, behaviortypes.DescriptionOf(s), role)
			return ir.TypeRef{Name: name}, nullable
		}
		if additional, ok := s["additionalProperties"].(map[string]any); ok {
			value, _ := b.typeOf(additional, name, role)
			if value.IsMap || value.IsArrayOfArrays {
				return b.json(), nullable
			}
			value.IsMap = true
			return value, nullable
		}
	}
	return b.json(), nullable
}

// object adds the type name an object schema is, of role, its fields in
// the order of their keys; a nested object of properties is the type
// named for the path to it.
func (b *builder) object(s, properties map[string]any, name, comment string, role ir.Role) {
	if !b.claim("type", name) {
		return
	}
	td := &ir.TypeDef{Name: name, Comment: comment, Role: role, Origin: ir.OriginBehavior}
	b.plan.Types = append(b.plan.Types, td)
	required := map[string]bool{}
	if list, ok := s["required"].([]any); ok {
		for _, each := range list {
			if text, ok := each.(string); ok {
				required[text] = true
			}
		}
	}
	for _, property := range behaviortypes.SortedKeys(properties) {
		node := properties[property]
		ref, nullable := b.typeOf(node, name+codegen.ToPascalCase(property), role)
		fd := &ir.FieldDef{
			Name:     property,
			Comment:  behaviortypes.DescriptionOf(node),
			TypeRef:  ref,
			Required: required[property] && !nullable,
			Origin:   ir.OriginBehavior,
		}
		validations(fd, node)
		td.Fields = append(td.Fields, fd)
	}
}

// enum adds the enum name of the string values, once.
func (b *builder) enum(name, comment string, values []string) {
	if !b.claim("enum", name) {
		return
	}
	ed := &ir.EnumDef{Name: name, Comment: comment, Origin: ir.OriginBehavior}
	for _, value := range values {
		ed.Values = append(ed.Values, ir.EnumValueDef{Name: behaviortypes.MemberName(value), SerializedAs: value})
	}
	b.plan.Enums = append(b.plan.Enums, ed)
}

// validations copies a scalar property's bounds onto its field: a
// string's minLength, maxLength and pattern, a number's minimum and
// maximum.
func validations(fd *ir.FieldDef, node any) {
	s, ok := node.(map[string]any)
	if !ok || fd.TypeRef.IsArray || fd.TypeRef.IsMap {
		return
	}
	if scalar, _ := s[behaviortypes.ScalarKey].(string); scalar != "" {
		return
	}
	switch fd.TypeRef.Name {
	case "string":
		if v, ok := s["minLength"].(float64); ok {
			n := int(v)
			fd.ValidateMinLength = &n
		}
		if v, ok := s["maxLength"].(float64); ok {
			n := int(v)
			fd.ValidateMaxLength = &n
		}
		if v, ok := s["pattern"].(string); ok {
			fd.ValidatePattern = v
		}
	case int64Scalar, "number":
		if v, ok := s["minimum"].(float64); ok {
			fd.ValidateMin = &v
		}
		if v, ok := s["maximum"].(float64); ok {
			fd.ValidateMax = &v
		}
	}
}

// isObject reports whether a schema node is an object: its type says so,
// or it has properties and no type.
func isObject(s map[string]any) bool {
	if _, ok := s[behaviortypes.RefKey]; ok {
		return false
	}
	_, kinds := typesOf(s)
	if len(kinds) == 0 {
		_, ok := s["properties"]
		return ok
	}
	return len(kinds) == 1 && kinds[0] == "object"
}

// nullsOf is the properties whose schema admits null, sorted.
func nullsOf(properties map[string]any) []string {
	var out []string
	for _, property := range behaviortypes.SortedKeys(properties) {
		node, ok := properties[property].(map[string]any)
		if !ok {
			continue
		}
		nullable, _ := typesOf(node)
		if _, union := behaviortypes.UnwrapNullableUnion(node); nullable || union {
			out = append(out, property)
		}
	}
	return out
}

// typesOf reads a schema node's type, a name or a list of names, and
// whether it admits null.
func typesOf(s map[string]any) (nullable bool, kinds []string) {
	if flag, ok := s["nullable"].(bool); ok && flag {
		nullable = true
	}
	switch t := s["type"].(type) {
	case string:
		if t == "null" {
			return true, nil
		}
		kinds = append(kinds, t)
	case []any:
		for _, each := range t {
			name, _ := each.(string)
			if name == "null" {
				nullable = true
				continue
			}
			if name != "" {
				kinds = append(kinds, name)
			}
		}
	}
	return nullable, kinds
}

// stringEnum reads an alias's schema as a string enum.
func stringEnum(schema any) ([]string, bool) {
	s, ok := schema.(map[string]any)
	if !ok {
		return nil, false
	}
	enum, ok := s["enum"].([]any)
	if !ok {
		return nil, false
	}
	_, kinds := typesOf(s)
	if len(kinds) > 1 || (len(kinds) == 1 && kinds[0] != "string") {
		return nil, false
	}
	return stringValues(enum)
}

// stringValues reads a JSON array of strings.
func stringValues(values []any) ([]string, bool) {
	out := make([]string, 0, len(values))
	for _, each := range values {
		text, ok := each.(string)
		if !ok {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

// keyField returns td's one @key field, or nil when it has none or
// several.
func keyField(td *ir.TypeDef) *ir.FieldDef {
	var key *ir.FieldDef
	for _, fd := range td.Fields {
		if fd.Key {
			if key != nil {
				return nil
			}
			key = fd
		}
	}
	return key
}
