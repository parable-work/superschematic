package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// behaviorChecks shares table models across the config checks of one
// read-only pass. FormulaSources starts its own pass: the loader may have
// expanded the schema since the checks.
type behaviorChecks struct {
	schema *ir.Schema
	models *behaviorlayout.Models
	specs  map[*ir.TypeDef][]behaviorlayout.Column
}

func newBehaviorChecks(schema *ir.Schema) *behaviorChecks {
	return &behaviorChecks{schema: schema, models: behaviorlayout.NewModels(schema), specs: make(map[*ir.TypeDef][]behaviorlayout.Column)}
}

// specFields returns a read-only slice shared by every input of a formula
// and every use referring to the same table in this pass.
func (checks *behaviorChecks) specFields(td *ir.TypeDef) []behaviorlayout.Column {
	if fields, ok := checks.specs[td]; ok {
		return fields
	}
	fields := checks.models.SpecFields(td)
	checks.specs[td] = fields
	return fields
}

// checkBehaviors holds every type's behaviors to their declarations in the
// registry (D16): each behavior is registered, each use's id is listed
// once, its config passes its config schema, what it requires is on the
// type and what it conflicts with is not, and no two type-anchored
// behaviors add an operation of the same name. The fields a type-anchored
// behavior adds cannot collide: an instance keeps them under the
// behavior's name, apart from the type's own fields (D16, amended: a
// behavior's fields sit under its name). A table's uses, the behaviors it
// implements and those anchored on its fields (D103), are held to
// checkTableUses as well, and a behavior it implements is one the
// behaviors' core runs and that names no value field. A behavior D103
// folds into a schema feature (Links, Search, Queue, Branches) is refused
// first, in every kind, naming its replacement (checkFoldedBehaviors). A
// type of a schema whose kind keeps its structs in tables, as the DB kind
// does, composes no behavior with @behavior: refuseTypeBehaviors names the
// table form instead (D103). A declaration's own field and operation names
// are checked when it registers.
func checkBehaviors(schema *ir.Schema, reg *registry.Registry, r *Result) {
	checks := newBehaviorChecks(schema)
	bases := codegen.BaseTypeNames(schema)
	kind, ok := reg.Kind(string(schema.Kind))
	tables := ok && kind.StructRole == ir.RoleDBTable
	for _, types := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, name := range sortedTypeNames(types) {
			td := types[name]
			if td == nil || len(td.Behaviors) == 0 || checkFoldedBehaviors(td, r) {
				continue
			}
			if tables && refuseTypeBehaviors(td, reg, r) {
				continue
			}
			checks.checkTypeBehaviors(td, bases, reg, r)
		}
	}
}

// refuseTypeBehaviors refuses each @behavior use of td, a type of a DB
// schema, and reports whether it refused one. A DB type is a table, which
// composes its behaviors by implements and field types (D103), so the
// refusal names the form the behavior takes there: a field of its value
// field's name for a behavior anchored on one (status: Workflow<{ ... }>),
// and implements for the rest. @behavior stays a General schema's (D16),
// which development mode serves (D117).
func refuseTypeBehaviors(td *ir.TypeDef, reg *registry.Registry, r *Result) bool {
	uses := td.TypeBehaviors()
	for _, ref := range uses {
		form := fmt.Sprintf("implements %s<%s, { ... }>", ref.Name, td.Name)
		if behavior, ok := reg.Behavior(ref.Name); ok && behavior.Value != "" {
			form = fmt.Sprintf("%s: %s<{ ... }>", behavior.Value, ref.Name)
		}
		r.errorf(td.Owner, "type %s composes behavior %s with @behavior, which a DB type does not take: a DB type is a table, which composes it as %s (D103)", td.Name, ref.Name, form)
	}
	return len(uses) > 0
}

func (checks *behaviorChecks) checkTypeBehaviors(td *ir.TypeDef, bases map[string]bool, reg *registry.Registry, r *Result) {
	schema := checks.schema
	if onType := td.TypeBehaviors(); len(onType) > 0 {
		if implemented := td.ImplementsBehaviors(); len(implemented) > 0 {
			r.errorf(td.Owner, "type %s composes behavior %s on the type (@behavior) and behavior %s by implements: a type composes its behaviors with @behavior, a General schema's (D16), or on a table, by implements and field types (D103), never both", td.Name, onType[0].Name, implemented[0].Name)
			return
		}
		if onFields := td.FieldBehaviors(); len(onFields) > 0 {
			r.errorf(td.Owner, "type %s composes behavior %s on the type (@behavior) and behavior %s on its field %s: a type composes its behaviors on the type or on fields, never both (D103)", td.Name, onType[0].Name, onFields[0].Name, onFields[0].Field)
			return
		}
	}
	for _, ref := range td.Behaviors {
		if ref.Implements && ref.Field != "" {
			r.errorf(td.Owner, "type %s: behavior %s is anchored on field %s and implemented by the type: a use is one or the other (D103)", td.Name, ref.Name, ref.Field)
			return
		}
	}
	ids := make([]string, 0, len(td.Behaviors))
	var listed []string
	var declared []registry.Behavior
	uses := map[string]registry.Behavior{}
	for _, ref := range td.Behaviors {
		id := ref.UseID()
		if slices.Contains(ids, id) {
			if ref.FieldAnchored() {
				r.errorf(td.Owner, "type %s anchors two behaviors on its field %s", td.Name, ref.Field)
			} else {
				r.errorf(td.Owner, "type %s lists behavior %s twice", td.Name, ref.Name)
			}
			continue
		}
		ids = append(ids, id)
		behavior, ok := reg.Behavior(ref.Name)
		if !ok {
			known := "none are registered"
			if names := reg.BehaviorNames(); len(names) > 0 {
				known = "registered: " + strings.Join(names, ", ")
			}
			r.errorf(td.Owner, "type %s: behavior %q is not a registered behavior (%s)", td.Name, ref.Name, known)
			continue
		}
		if ref.Implements && !implementable(behavior, reg, td, r) {
			continue
		}
		if err := behavior.ValidateConfig(ref.Config); err != nil {
			if ref.FieldAnchored() {
				r.errorf(td.Owner, "type %s: field %s: %s", td.Name, ref.Field, err)
			} else {
				r.errorf(td.Owner, "type %s: %s", td.Name, err)
			}
		} else if ref.Name == "Derived" && !ref.FieldAnchored() && !ref.Implements {
			checkDerivedInputs(schema, td, ref.Config, r)
		}
		if ref.FieldAnchored() || ref.Implements {
			uses[id] = behavior
		}
		if !slices.Contains(listed, ref.Name) {
			listed = append(listed, ref.Name)
			declared = append(declared, behavior)
		}
	}
	if len(uses) > 0 {
		checks.checkTableUses(td, bases, uses, reg, r)
		// A table's Holds is held to the tables its holds name, whose
		// behaviors' declarations say which implements Supply (D103's
		// step 4), so it reads the registry.
		for _, ref := range td.ImplementsBehaviors() {
			if behavior, ok := uses[ref.UseID()]; ok && ref.Name == holdsBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checkHoldsConfig(schema, td, ref, reg, r)
			}
			// A refund's Payments is held to the table it refunds (D70).
			if behavior, ok := uses[ref.UseID()]; ok && ref.Name == paymentsBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checkPaymentsConfig(schema, td, ref, r)
			}
		}
	}

	opOwner := map[string]string{}
	for _, behavior := range declared {
		if behavior.Declarative() {
			checkBehaviorCalls(td, behavior, reg, r)
		}
		for _, required := range behavior.Requires {
			if !slices.Contains(listed, required) {
				r.errorf(td.Owner, "type %s: behavior %s requires behavior %s, which the type does not list", td.Name, behavior.Name, required)
			}
		}
		for _, conflict := range behavior.Conflicts {
			if slices.Contains(listed, conflict) {
				r.errorf(td.Owner, "type %s: behavior %s conflicts with behavior %s, which the type also lists", td.Name, behavior.Name, conflict)
			}
		}
		// A table's use's operations sit under its member, the field's
		// name or the behavior's (orm.order.status.transition,
		// orm.ticket.timers.fireTimer), so they share no name with another
		// use's (D103).
		if len(uses) > 0 {
			continue
		}
		for _, op := range behavior.Operations {
			// A namespace operation (D77) is called by its behavior's
			// name, not on the type, so it shares no name with the type's
			// operations, as the engine composes them.
			if op.Scope == registry.OperationScopeNamespace {
				continue
			}
			if prev, taken := opOwner[op.Name]; taken {
				r.errorf(td.Owner, "type %s: behaviors %s and %s both add operation %s", td.Name, prev, behavior.Name, op.Name)
				continue
			}
			opOwner[op.Name] = behavior.Name
		}
	}
}

// implementable reports whether a table may implement behavior (D103): one
// a core runs (registry.Behavior.RunsOnTheCore: the stock core's, one a
// class or an extension declares with the Rust crate that runs it on a
// project's core, or a declarative one whose declaration states its rules,
// which the core interprets, D103's step 5), naming no value field, which
// a field anchors instead. It reports why not on td.
func implementable(behavior registry.Behavior, reg *registry.Registry, td *ir.TypeDef, r *Result) bool {
	if !behavior.RunsOnTheCore() {
		var names []string
		for _, name := range registry.RulesBehaviors {
			if b, ok := reg.Behavior(name); ok && b.Value == "" {
				names = append(names, name)
			}
		}
		r.errorf(td.Owner, "type %s implements %s, which the behaviors' core does not run: a table implements one of %s (D103)", td.Name, behavior.Name, strings.Join(names, ", "))
		return false
	}
	if behavior.Value != "" {
		r.errorf(td.Owner, "type %s implements %s, whose declaration names its value field %s, so it is anchored on a field: write %s: %s<{ ... }> (D103)", td.Name, behavior.Name, behavior.Value, behavior.Value, behavior.Name)
		return false
	}
	return true
}

// fieldName is what a field anchor's field may be named: an identifier, as
// a field of a schema is.
var fieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkTableUses holds td's uses as a table (D103), the behaviors it
// implements and those anchored on its fields, each by its id, to what the
// loader's pass that adds their fields, sub-tables and deadline queue needs
// (internal/loader/behaviorfields): td is a DB table, so each declared
// field becomes a column of it; each field behavior names its value field
// and types each field a column holds; no two uses sit under one member;
// no field or column the pass adds, by the layout rule
// (behaviorlayout.OwnedFieldName and OwnedColumn), is one of td's own or
// another use's; a table whose uses keep sub-tables or arm deadlines has
// one key field, which their rows and messages name; and no type the pass
// adds is one the schema declares. The anchor field is the value field
// itself, so td declares no field of its name, and a table that composes
// behaviors keeps its version in _version (@optimistic), which no own
// column may take. A Timers use's config is held to the table
// (checkTimersConfig), a Reactions use's to the table and the tables of
// its database (checkReactionsConfig), a Workflow use's by to the table's
// fields and seats (checkWorkflowConfig), a Constants, StateRules or
// Approvals use's fields, states, by, gates and resetOn to the table and
// its Workflow (checkConstantsConfig, checkStateRulesConfig,
// checkApprovalsConfig, D104), a Lease, Retries, Presence or Budget use's
// fields, moves, waits and the tables it reads to the table, its Workflow
// and its database (checkLeaseConfig, checkRetriesConfig,
// checkPresenceConfig, checkBudgetConfig, D104), a Seats use's seats to
// the table's fields (checkSeatsConfig, D104), a Reconcile use's status
// and unreachable to the table's Workflow (checkReconcileConfig, D104), and
// a Schedules use's bounds, retry, status and endOn to its config and the
// table's Workflow (checkSchedulesConfig, D104), a Pool use's order to
// the table's fields (checkPoolConfig, D104), and a Rollups or
// Dependencies use's tables, relations and fields to its database
// (checkRollupsConfig, checkDependenciesConfig, D104's step 4), a
// Blueprint use's child table, relation, fields and template to its
// database (checkBlueprintConfig, D149), and a
// Comments use's members to what the behaviors' core runs
// (checkCommentsConfig, D103's step 4), and a Derived or Provenance use's
// fields, inputs, sources, states and gates to the table and its Workflow
// (checkDerivedConfig, checkProvenanceConfig, D73 on D103's step 4).
func (checks *behaviorChecks) checkTableUses(td *ir.TypeDef, bases map[string]bool, uses map[string]registry.Behavior, reg *registry.Registry, r *Result) {
	schema := checks.schema
	if schema.Kind != ir.SchemaKindDB || !hasTable(td, bases) {
		if implemented := td.ImplementsBehaviors(); len(implemented) > 0 {
			r.errorf(td.Owner, "type %s implements %s, and a type implements a behavior on a DB table, which %s is not (D103)", td.Name, implemented[0].Name, td.Name)
			return
		}
		ref := td.FieldBehaviors()[0]
		r.errorf(td.Owner, "type %s: field %s is a %s, and a behavior is anchored on a field of a DB table, which %s is not (D103)", td.Name, ref.Field, ref.Name, td.Name)
		return
	}
	ownFields := map[string]bool{}
	ownColumns := map[string]string{}
	for _, fd := range td.Fields {
		// A field the loader's pass added, as an IR read back holds it, is
		// the behavior's, not the type's own.
		if fd == nil || fd.Owned() {
			continue
		}
		ownFields[fd.Name] = true
		if sqlutil.IsTableRelation(schema, fd) && fd.TypeRef.IsArray {
			continue
		}
		ownColumns[sqlutil.ColumnNameIn(schema, fd)] = fd.Name
	}
	if !td.Versioned && !td.Optimistic {
		if field, taken := ownColumns[sqlutil.VersionColumn]; taken {
			r.errorf(td.Owner, "%s.%s: its column is %s, the column a table that composes behaviors keeps its version in (D103); give it another name with @column", td.Name, field, sqlutil.VersionColumn)
		}
	}
	// The member each use's operations sit under: an implements use's is
	// the behavior's storage key, which a field use's field may also be.
	members := map[string]ir.BehaviorRef{}
	for _, ref := range td.TableBehaviors() {
		if _, ok := uses[ref.UseID()]; !ok {
			continue
		}
		member := behaviorlayout.UseMember(ref)
		other, taken := members[member]
		members[member] = ref
		if !taken {
			continue
		}
		switch {
		case !other.FieldAnchored() && ref.FieldAnchored():
			r.errorf(td.Owner, "type %s: implements %s, whose operations sit under %s, and its field %s is a %s: rename the field (D103)", td.Name, other.Name, member, ref.Field, ref.Name)
		case !other.FieldAnchored():
			r.errorf(td.Owner, "type %s: implements %s and %s, whose operations both sit under %s (D103)", td.Name, other.Name, ref.Name, member)
		}
	}
	// added holds each field and column a use adds, by what adds it.
	addedFields := map[string]string{}
	addedColumns := map[string]string{}
	for _, ref := range td.TableBehaviors() {
		behavior, ok := uses[ref.UseID()]
		if !ok {
			continue
		}
		where := fmt.Sprintf("type %s: field %s: behavior %s", td.Name, ref.Field, ref.Name)
		member := behaviorlayout.UseMember(ref)
		adder := "field " + ref.Field + "'s " + ref.Name
		if ref.FieldAnchored() {
			if !fieldName.MatchString(ref.Field) {
				r.errorf(td.Owner, "type %s: behavior %s is anchored on field %q, which is not a field name: a letter or _ and then letters, digits and _", td.Name, ref.Name, ref.Field)
				continue
			}
			if ownFields[ref.Field] {
				r.errorf(td.Owner, "%s is anchored on %s, which the type also declares as a field of its own: the anchor field is the behavior's value field, which the behavior adds (D103)", where, ref.Field)
				continue
			}
			if behavior.Value == "" {
				r.errorf(td.Owner, "%s names no value field in its declaration, so it is not anchored on a field; compose it on the type (D103)", where)
				continue
			}
			if ref.Name == workflowBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checks.checkWorkflowConfig(td, ref, r)
			}
			if ref.Name == reconcileBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checkReconcileConfig(td, ref, r)
			}
			if ref.Name == numberingBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checkNumberingConfig(schema, td, ref, r)
			}
			if ref.Name == orderedBehavior && behavior.ValidateConfig(ref.Config) == nil {
				checks.checkOrderedConfig(td, ref, r)
			}
		} else {
			where = fmt.Sprintf("type %s: implements %s", td.Name, ref.Name)
			adder = "implements " + ref.Name + "'s"
			// What the declaration states of the config, its references
			// (D103's step 5), holds first; a behavior's own check of what
			// no declaration states runs once they do.
			name := ref.Name
			if !checks.configReferencesHold(td, ref, behavior, r) {
				name = ""
			}
			switch name {
			case aliasedBehavior:
				// A create gives a field's value, which a type anchor has
				// none of (D147).
				r.errorf(td.Owner, "type %s implements %s, which a field carries, its name the field's value a create gives: write name: %s<string> (D147)", td.Name, ref.Name, ref.Name)
				continue
			case "Waitlist":
				if behavior.ValidateConfig(ref.Config) == nil {
					if why := checks.waitlistProblem(td, ref, uses); why != "" {
						r.errorf(td.Owner, "type %s: behavior Waitlist config: %s", td.Name, why)
					}
				}
			case timersBehavior:
				checkTimersConfig(td, ref, r)
			case reactionsBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkReactionsConfig(td, ref, reg, r)
				}
			case rollupsBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkRollupsConfig(td, ref, r)
				}
			case dependenciesBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checkDependenciesConfig(schema, td, ref, r)
				}
			case blueprintBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkBlueprintConfig(td, ref, r)
				}
			case treeBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checkTreeConfig(schema, td, ref, r)
				}
			case commentsBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checkCommentsConfig(td, ref, r)
				}
			case derivedBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkDerivedConfig(td, ref, r)
				}
			case formulasBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkFormulasConfig(td, ref, r)
				}
			case collaborativeBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checkCollaborativeConfig(schema, td, ref, r)
				}
			case provenanceBehavior:
				if behavior.ValidateConfig(ref.Config) == nil {
					checks.checkProvenanceConfig(td, ref, r)
				}
			case constantsBehavior, stateRulesBehavior, approvalsBehavior, leaseBehavior, retriesBehavior, presenceBehavior, budgetBehavior, seatsBehavior, schedulesBehavior, poolBehavior, recurrenceBehavior, "Checklist", "Evidence", "ServiceClock":
				if behavior.ValidateConfig(ref.Config) != nil {
					break
				}
				switch ref.Name {
				case "Checklist":
					checks.checkChecklistConfig(td, ref, uses, r)
				case "Evidence":
					checkEvidenceConfig(schema, td, ref, r)
				case "ServiceClock":
					checkServiceClock(td, ref.Config, r)
				case seatsBehavior:
					checks.checkSeatsConfig(td, ref, uses, r)
				case schedulesBehavior:
					checkSchedulesConfig(schema, td, ref, uses, r)
				case recurrenceBehavior:
					checkRecurrenceConfig(schema, td, ref, uses, r)
				case poolBehavior:
					checks.checkPoolConfig(td, ref, uses, r)
				case constantsBehavior:
					checks.checkConstantsConfig(td, ref, uses, r)
				case stateRulesBehavior:
					checks.checkStateRulesConfig(td, ref, uses, r)
				case approvalsBehavior:
					checks.checkApprovalsConfig(td, ref, uses, r)
				case leaseBehavior:
					checks.checkLeaseConfig(td, ref, uses, r)
				case retriesBehavior:
					checks.checkRetriesConfig(td, ref, uses, r)
				case presenceBehavior:
					checks.checkPresenceConfig(td, ref, uses, r)
				default:
					checks.checkBudgetConfig(td, ref, uses, r)
				}
			}
		}
		for _, field := range behavior.Fields {
			if field.Volatile {
				continue
			}
			if field.Type == "" {
				// An implements use's untyped field is a read the
				// behavior computes (Timers' deadlines), which takes no
				// column.
				if ref.FieldAnchored() {
					r.errorf(td.Owner, "%s declares field %s with no type, so it takes no column of a table; compose it on the type (D103)", where, field.Name)
				}
				continue
			}
			value := ref.FieldAnchored() && field.Name == behavior.Value
			name := behaviorlayout.OwnedFieldName(member, field.Name, value)
			column := behaviorlayout.OwnedColumn(ref, field.Name, value)
			adds := fmt.Sprintf("%s %s", adder, field.Name)
			switch {
			case ownFields[name] && !value:
				r.errorf(td.Owner, "%s adds field %s for its %s, which the type also declares; rename one of them (D103)", where, name, field.Name)
			case ownColumns[column] != "":
				r.errorf(td.Owner, "%s adds column %s for its %s, the column of %s.%s; rename one of them (D103)", where, column, field.Name, td.Name, ownColumns[column])
			case addedFields[name] != "":
				r.errorf(td.Owner, "type %s: %s and %s both add field %s; rename one of the fields (D103)", td.Name, addedFields[name], adds, name)
			case addedColumns[column] != "":
				r.errorf(td.Owner, "type %s: %s and %s both add column %s; rename one of the fields (D103)", td.Name, addedColumns[column], adds, column)
			}
			addedFields[name] = adds
			addedColumns[column] = adds
		}
	}
	checkTableStorage(schema, td, uses, reg, r)
}

// checkTableStorage holds what td's uses keep beside the table (D103):
// the sub-tables their behaviors declare, the deadline queue of a table
// whose behaviors arm deadlines, the event queue of a table whose
// behaviors emit events (D104) and the change queue of a table whose
// writes are heard, by its own behaviors or another table's through a
// relation of it (behaviorfields.HeardBy). Their rows and messages name
// the row by its key, so td has one key field, and the types the loader
// adds for them take no name of a type or a table the schema declares. A
// type the loader added, as an IR read back holds it, is the one it adds.
func checkTableStorage(schema *ir.Schema, td *ir.TypeDef, uses map[string]registry.Behavior, reg *registry.Registry, r *Result) {
	var keeping, arming, emitting, hearing []string
	for _, ref := range td.TableBehaviors() {
		behavior, ok := uses[ref.UseID()]
		if !ok {
			continue
		}
		if len(behavior.Tables) > 0 && !slices.Contains(keeping, ref.Name) {
			keeping = append(keeping, ref.Name)
		}
		if registry.TableArmsDeadlines(ref.Name, behavior.ArmsDeadlines, ref.Config) && !slices.Contains(arming, ref.Name) {
			arming = append(arming, ref.Name)
		}
		if len(registry.UseEvents(behavior, ref.Config)) > 0 && !slices.Contains(emitting, ref.Name) {
			emitting = append(emitting, ref.Name)
		}
		if behavior.HearsChanges && !slices.Contains(hearing, ref.Name) {
			hearing = append(hearing, ref.Name)
		}
	}
	hearing = append(hearing, behaviorfields.Listeners(schema, reg, td.Name)...)
	if len(keeping) == 0 && len(arming) == 0 && len(emitting) == 0 && len(hearing) == 0 {
		return
	}
	var keys []string
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			keys = append(keys, fd.Name)
		}
	}
	if len(keys) > 1 {
		names := keeping
		if len(names) == 0 {
			names = arming
		}
		if len(names) == 0 && len(emitting) > 0 {
			r.errorf(td.Owner, "type %s: its behaviors emit events (%s), and %s's key is %d fields (%s): a table whose behaviors emit events has one @key field, which its event queue's messages name (D104)", td.Name, strings.Join(emitting, ", "), td.Name, len(keys), strings.Join(keys, ", "))
			return
		}
		if len(names) == 0 {
			r.errorf(td.Owner, "type %s: its writes are heard (%s), and %s's key is %d fields (%s): a table whose writes are heard has one @key field, which its change queue's messages name (D103)", td.Name, strings.Join(hearing, ", "), td.Name, len(keys), strings.Join(keys, ", "))
			return
		}
		r.errorf(td.Owner, "type %s: behavior %s keeps rows of its own per row, and %s's key is %d fields (%s): a table whose behaviors keep sub-tables or arm deadlines has one @key field (D103)", td.Name, names[0], td.Name, len(keys), strings.Join(keys, ", "))
		return
	}
	tables := map[string]string{}
	for _, name := range sortedTypeNames(schema.Types) {
		other := schema.Types[name]
		switch {
		case other == nil, other.BehaviorTable != nil && other.BehaviorTable.Row == td.Name, other.BehaviorQueue != nil && other.BehaviorQueue.Row == td.Name:
		case other.Queue != nil:
			tables[sqlutil.QueueTableName(other)] = other.Name
		case other.Role == ir.RoleDBTable && !other.JsonField:
			tables[sqlutil.TableName(other)] = other.Name
		}
	}
	for _, ref := range td.TableBehaviors() {
		behavior, ok := uses[ref.UseID()]
		if !ok {
			continue
		}
		for _, table := range behavior.Tables {
			name := behaviorlayout.SubTableTypeName(td.Name, ref, table.Name)
			sql := codegen.ToSnakeCase(name)
			if added := schema.Types[name]; added != nil && added.BehaviorTable != nil && added.BehaviorTable.Row == td.Name {
				continue
			}
			if schema.Types[name] != nil || schema.Inputs[name] != nil || tables[sql] != "" {
				r.errorf(td.Owner, "type %s: behavior %s adds the table %s (%s) for its %s, which the schema also declares; rename that type (D103)", td.Name, ref.Name, name, sql, table.Name)
			}
		}
	}
	// queueTaken reports whether the queue the build adds as name for td
	// takes a type's or a table's name the schema declares.
	queueTaken := func(name string) (string, bool) {
		sql := codegen.ToSnakeCase(name) + ir.QueueTableSuffix
		if added := schema.Types[name]; added != nil && added.BehaviorQueue != nil && added.BehaviorQueue.Row == td.Name {
			return sql, false
		}
		return sql, schema.Types[name] != nil || schema.Inputs[name] != nil || tables[sql] != ""
	}
	if len(arming) > 0 {
		name := behaviorlayout.DeadlineQueueTypeName(td.Name)
		if sql, taken := queueTaken(name); taken {
			r.errorf(td.Owner, "type %s: its behaviors arm deadlines (%s), whose queue the build adds as %s (%s), which the schema also declares; rename that type (D103)", td.Name, strings.Join(arming, ", "), name, sql)
		}
	}
	if len(emitting) > 0 {
		name := behaviorlayout.EventQueueTypeName(td.Name)
		if sql, taken := queueTaken(name); taken {
			r.errorf(td.Owner, "type %s: its behaviors emit events (%s), whose queue the build adds as %s (%s), which the schema also declares; rename that type (D104)", td.Name, strings.Join(emitting, ", "), name, sql)
		}
	}
	if len(hearing) > 0 {
		name := behaviorlayout.ChangeQueueTypeName(td.Name)
		if sql, taken := queueTaken(name); taken {
			r.errorf(td.Owner, "type %s: its writes are heard (%s), whose queue the build adds as %s (%s), which the schema also declares; rename that type (D103)", td.Name, strings.Join(hearing, ", "), name, sql)
		}
	}
}

// checkDerivedInputs refuses a secret field as an input of a Derived field:
// a deriver sends its inputs to a model outside the engine, and a secret
// never leaves it (D74). The engine refuses the same at define; this
// refuses it at build, before anything deploys.
func checkDerivedInputs(schema *ir.Schema, td *ir.TypeDef, config json.RawMessage, r *Result) {
	var parsed struct {
		Fields map[string]struct {
			From []string `json:"from"`
		} `json:"fields"`
	}
	if json.Unmarshal(config, &parsed) != nil {
		return
	}
	isSecretField := func(t *ir.TypeDef, name string) bool {
		for _, field := range t.Fields {
			if field != nil && field.Secret && (field.Name == name || (field.JSONTag != "" && field.JSONTag == name)) {
				return true
			}
		}
		return false
	}
	isSecretInput := func(input string) bool {
		if !strings.Contains(input, ".") {
			return isSecretField(td, input)
		}
		segments := strings.Split(input, ".")
		cur := td
		for _, seg := range segments[:len(segments)-1] {
			var next *ir.TypeDef
			for _, field := range cur.Fields {
				if field == nil || field.TypeRef.IsArray {
					continue
				}
				if field.Name == seg || (field.JSONTag != "" && field.JSONTag == seg) {
					next = schema.Types[field.TypeRef.Name]
					break
				}
			}
			if next == nil {
				return false
			}
			cur = next
		}
		return isSecretField(cur, segments[len(segments)-1])
	}
	names := slices.Sorted(maps.Keys(parsed.Fields))
	for _, name := range names {
		for _, input := range parsed.Fields[name].From {
			if isSecretInput(input) {
				r.errorf(td.Owner, "type %s: Derived field %s is derived from %s, which is secret: a secret never goes to a model", td.Name, name, input)
			}
		}
	}
}
