package verify

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// approvalsBehavior is the name of the core's Approvals.
const approvalsBehavior = "Approvals"

// checkApprovalsConfig holds the config of an Approvals use a table
// implements to the table (D104, D200), in the core's words where the core
// sees the problem (superschematic_rules_behaviors::approvals): the Workflow
// its gates are of is the one its status names, or the table's one
// Workflow; each gate and each state its from names is one of that
// Workflow's states, from not naming the gate's own; each field a gate's
// resetOn, pinOn, excludeSubjectsIn and when name is an own field of the
// table; a gate that excludes the creator (excludeCreator absent or true)
// is on a table with a scalar createdBy to read the creator from
// (behaviorlayout.AuditFields), and one that excludes the creator's person
// on a table with an own createdFor. A gate that reads its requirements
// from rows names no requirement member and names its resetOn, its in is
// an own list field, and what only the IR shows is the build's
// (approvalsRowsProblem): its schema is a table of the schema that
// composes a behavior, so the core reads its rows, its link is a to-one
// relation of it, to this table when in is absent, and each requirement
// member it holds is of a type the core reads. What only the IR shows of a
// field is the build's too: a field a behavior owns, a relation named by
// its field and an audit field, none of which an update the core sees
// changes, and a field the core reads no value of (unread), whose changes
// it never sees. Each problem is `type <T>: behavior Approvals config:
// <reason>`, and like the core it reports the first: the status, then each
// gate in the canonical config's order, its state, its from, its resetOn,
// its pinOn, its requirements, then its creator. A config the configSchema
// refuses is reported by checkTypeBehaviors and left alone here.
func (checks *behaviorChecks) checkApprovalsConfig(td *ir.TypeDef, ref ir.BehaviorRef, uses map[string]registry.Behavior, r *Result) {
	schema := checks.schema
	config, read := behaviorconfig.Read[behaviorconfig.Approvals](ref)
	if len(ref.Config) == 0 || !read {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	workflow, why := flowOf(td, config.Status)
	if why != "" {
		fail("%s", why)
		return
	}
	all := strings.Join(workflow.states, ", ")
	var fields *tableFields
	ownField := func(state, member, name string) bool {
		if fields == nil {
			fields = checks.tableFieldsOf(td, uses)
		}
		class, owner, column, fd := fields.classify(name, false)
		switch class {
		case fieldOwn:
			if what := checks.unread(column, fd); what != "" {
				fail("gate %q: %s names %q, which is %s", state, member, name, what)
				return false
			}
			return true
		case fieldOwned:
			fail("gate %q: %s names %q, a field %s owns: %s names the table's own fields, whose updates the core sees", state, member, name, owner, member)
		case fieldRelation:
			fail("gate %q: %s names %q, a relation: name the field that holds its key, %sId", state, member, name, name)
		case fieldAudit:
			fail("gate %q: %s names %q, an audit field the writes stamp, which no update changes", state, member, name)
		case fieldMissing:
			fail("gate %q: %s names %q, which is not a field of %s (its fields: %s)", state, member, name, td.Name, fields.names())
		}
		return false
	}
	gates, _ := behaviorconfig.Object(ref)["gates"].(map[string]any)
	creator, creatorRead := false, false
	for _, state := range slices.Sorted(maps.Keys(config.Gates)) {
		gate := config.Gates[state]
		from, resetOn, pinOn, excluded := gate.From, gate.ResetOn, gate.PinOn, gate.ExcludeSubjectsIn
		excludeCreator, excludeCreatorPerson := gate.ExcludeCreator, gate.ExcludeCreatorPerson
		when, rows, floor, receipts := gate.When, gate.RequirementsFrom, gate.FloorFrom, gate.Receipts
		members, _ := gates[state].(map[string]any)
		if !workflow.has(state) {
			fail("gate %q is not a state of the type's Workflow (%s)", state, all)
			return
		}
		for _, source := range from {
			if source == state {
				fail("gate %q: from names %q itself, and no transition leads from a state to itself", state, state)
				return
			}
			if !workflow.has(source) {
				fail("gate %q: from state %q is not a state of the type's Workflow (%s)", state, source, all)
				return
			}
		}
		for _, name := range resetOn {
			if !ownField(state, "resetOn", name) {
				return
			}
		}
		for _, name := range pinOn {
			if !ownField(state, "pinOn", name) {
				return
			}
		}
		if receipts != nil {
			target := schema.Types[receipts.Table]
			if target == nil || target.Role != ir.RoleDBTable || target.JsonField || target.Projection != nil {
				fail("gate %q: receipts.table names %s, which is not a DB table of %s", state, receipts.Table, schema.Name)
				return
			}
			if behaviorconfig.OrZero(receipts.SigningKeyEnv) != "" {
				checkSigningKeyEnvInSchema(schema, td.Owner, td.Name+"."+state, behaviorconfig.OrZero(receipts.SigningKeyEnv), r)
			}
		}
		if floor != nil {
			if behaviorconfig.OrZero(floor.In) != "" {
				if !ownField(state, "floorFrom's in", behaviorconfig.OrZero(floor.In)) {
					return
				}
				if fd := sqlutil.FieldNamed(td, behaviorconfig.OrZero(floor.In)); fd == nil || !fd.TypeRef.IsArray {
					fail("gate %q: floorFrom's in names %q, which is no list: in names a list field of %s that holds the keys %s.%s points at", state, behaviorconfig.OrZero(floor.In), td.Name, floor.Schema, floor.Link)
					return
				}
			}
			if why := approvalsRowsProblemNamed(schema, td, "floorFrom", floor.Schema, floor.Link, behaviorconfig.OrZero(floor.In)); why != "" {
				fail("gate %q: %s", state, why)
				return
			}
		}
		if rows != nil {
			for _, member := range approvalsRowMembers {
				if _, ok := members[member]; ok {
					fail("gate %q reads its requirements from %s's rows, so it names no %s: each row holds its own", state, rows.Schema, member)
					return
				}
			}
			if resetOn == nil {
				fail("gate %q reads its requirements from %s's rows and names no resetOn, so any update would consume every sign-off, the writes of the facts its rows read among them: name the fields whose change spends every sign-off, [] for none, and give each row its own resetOn", state, rows.Schema)
				return
			}
			if behaviorconfig.OrZero(rows.In) != "" {
				if !ownField(state, "requirementsFrom's in", behaviorconfig.OrZero(rows.In)) {
					return
				}
				if fd := sqlutil.FieldNamed(td, behaviorconfig.OrZero(rows.In)); fd == nil || !fd.TypeRef.IsArray {
					fail("gate %q: requirementsFrom's in names %q, which is no list: in names a list field of %s that holds the keys %s.%s points at", state, behaviorconfig.OrZero(rows.In), td.Name, rows.Schema, rows.Link)
					return
				}
			}
			if why := approvalsRowsProblemNamed(schema, td, "requirementsFrom", rows.Schema, rows.Link, behaviorconfig.OrZero(rows.In)); why != "" {
				fail("gate %q: %s", state, why)
				return
			}
			continue
		}
		// A gate with floorFrom alone (no requirementsFrom and no static
		// requirement members) has its requirements supplied entirely by floorFrom.
		if floor != nil {
			hasStatic := false
			for _, member := range approvalsRowMembers {
				if _, ok := members[member]; ok {
					hasStatic = true
					break
				}
			}
			if !hasStatic {
				continue
			}
		}
		for _, name := range excluded {
			if !ownField(state, "excludeSubjectsIn", name) {
				return
			}
		}
		for i, condition := range when {
			if !ownField(state, fmt.Sprintf("when condition %d", i), condition.Field) {
				return
			}
		}
		if excludeCreatorPerson != nil && *excludeCreatorPerson && sqlutil.FieldNamed(td, approvalsCreatedFor) == nil {
			fail("gate %q: excludeCreatorPerson reads the person the creator acted for from createdFor, and %s has no field createdFor", state, td.Name)
			return
		}
		if excludeCreator == nil || *excludeCreator {
			if !creatorRead {
				creator, creatorRead = len(checks.models.AuditFields(td)) > 0, true
			}
			if !creator {
				fail("gate %q excludes the creator (excludeCreator is true when absent), and %s has no field createdBy to read the creator from: give %s a createdBy field, or set excludeCreator to false", state, td.Name, td.Name)
				return
			}
		}
	}
}

// The members a gate that reads its requirements from rows leaves to them
// (D200), in the order the core names them.
var approvalsRowMembers = []string{
	"agentRole", "callers", "count", "excludeCreator", "excludeCreatorPerson", "excludeSubjectsIn",
	"permission", "proof", "proofWithinMs", "recheckPermission", "when",
}

// approvalsCreatedFor is the own field excludeCreatorPerson reads (D200).
const approvalsCreatedFor = "createdFor"

// approvalsMemberTypes are the types the core reads a requirement row's
// members as (D200): an IR type a member's column may have, or "list" for
// a list of strings or of an enum's values, or "json" for any JSON a host
// hands as a value.
var approvalsMemberTypes = map[string][]string{
	"name":                 {"string"},
	"count":                {"Generic.Int64", "Generic.Int32", "integer", "number"},
	"permission":           {"string"},
	"callers":              {"list"},
	"proof":                {"string", "enum"},
	"proofWithinMs":        {"Generic.Int64", "Generic.Int32", "integer", "number"},
	"excludeCreator":       {"boolean"},
	"excludeCreatorPerson": {"boolean"},
	"excludeSubjectsIn":    {"list"},
	"resetOn":              {"list"},
	"recheckPermission":    {"boolean"},
	"agentRole":            {"boolean"},
	"when":                 {"json"},
	"archivedAt":           {"Temporal.DateTime"},
}

// approvalsRowsProblem is why a gate cannot read its requirements from
// the rows of the table named, by its to-one relation link, or "" (D200):
// the table composes a behavior, so the core reads its rows; the link is a
// to-one relation of it, to td when in is empty; it holds a permission; and
// each requirement member it holds is of a type the core reads.
func approvalsRowsProblemNamed(schema *ir.Schema, td *ir.TypeDef, sourceName, table, link, in string) string {
	rows := schema.Types[table]
	if rows == nil || rows.Role != ir.RoleDBTable || rows.JsonField {
		return fmt.Sprintf("%s names %s, which is not a table of %s", sourceName, table, schema.Name)
	}
	if len(rows.TableBehaviors()) == 0 {
		return fmt.Sprintf("%s names %s, which composes no behavior, so the behaviors' core holds none of its rows: a gate reads its requirements from a table that composes one, Revisions among them (D103)", sourceName, table)
	}
	field := fieldNamedIn(rows, link)
	if field == nil || field.Owned() || !sqlutil.IsTableRelation(schema, field) || field.TypeRef.IsArray || (in == "" && field.TypeRef.Name != td.Name) {
		target := td.Name
		if in != "" {
			target = "a table"
		}
		return fmt.Sprintf("%s's link names %q, which is not a to-one relation of %s to %s", sourceName, link, table, target)
	}
	if sqlutil.FieldNamed(rows, "permission") == nil {
		return fmt.Sprintf("%s names %s, which has no field permission: each row names the permission its signers hold", sourceName, table)
	}
	for _, member := range slices.Sorted(maps.Keys(approvalsMemberTypes)) {
		fd := sqlutil.FieldNamed(rows, member)
		if fd == nil {
			continue
		}
		if !approvalsMemberFits(schema, fd, approvalsMemberTypes[member]) {
			return fmt.Sprintf("%s names %s, whose %s holds %s, which the core does not read as a requirement's %s", sourceName, table, member, fd.TypeRef.Name, member)
		}
	}
	return ""
}

// approvalsMemberFits says whether a requirement row's field is of one of
// the kinds the core reads the member as.
func approvalsMemberFits(schema *ir.Schema, fd *ir.FieldDef, kinds []string) bool {
	name := fd.TypeRef.Name
	for _, kind := range kinds {
		switch kind {
		case "json":
			if fd.JsonField || name == "Generic.JSON" {
				return true
			}
		case "list":
			if fd.TypeRef.IsArray && (name == "string" || schema.Enums[name] != nil) {
				return true
			}
		case "enum":
			if !fd.TypeRef.IsArray && schema.Enums[name] != nil {
				return true
			}
		default:
			if !fd.TypeRef.IsArray && !fd.TypeRef.IsMap && name == kind {
				return true
			}
		}
	}
	return false
}
