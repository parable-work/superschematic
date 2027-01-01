package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// reactionsBehavior is the name of the core's Reactions.
const reactionsBehavior = "Reactions"

// workflowEnteredAt is the declared field of Workflow that every move of
// its status moves.
const workflowEnteredAt = "enteredAt"

// reactionsChanges is a changes rule's trigger, keeping to and from as raw
// JSON so non-string values are caught when field anchors a Workflow.
type reactionsChanges = behaviorconfig.ReactionsRulesItemWhenChanges

// reactionsConfig is a Reactions config as the build reads it.
type reactionsConfig = behaviorconfig.Reactions

// reactionsRule is one rule of a Reactions config as the build reads it. A
// then with a transition and a set does both as one step (#1253); its set
// holds each field's value raw: a string, a number, a boolean, null, { field
// }, { key }, { next } or { literal }.
type reactionsRule = behaviorconfig.ReactionsRulesItem

// reactionsEach is a then's each (#818): the table whose rows a set writes,
// its relation to the table, and whether only the rows whose status has no
// outcome.
type reactionsEach = behaviorconfig.ReactionsRulesItemThenEach

// reactionsNext is a set's { next } (#818): the fields of the relation's
// table the rows are ordered by and share.
type reactionsNext struct {
	By     string `json:"by"`
	Within string `json:"within"`
}

// reactionsTerminal is an allTerminal or anyTerminal rule's linking table,
// its relation to the table and the outcomes that count, every one when nil.
type reactionsTerminal = behaviorconfig.ReactionsRulesItemWhenAllTerminal

// checkReactionsConfig holds the config of a Reactions use a table
// implements to the table and the tables of its database (D103, D107), in
// the core's words where the core has them (superschematic_rules_behaviors::
// reactions), each problem `type <T>: behavior Reactions config: <reason>`
// and, like the core, the first reported: the status, which its
// declaration's references state and configReferencesHold holds first
// (D103's step 5), then each changes rule's field, then each holds and
// revised rule, which wait for the core (a revised rule for its read of a
// version graph), then each rule's read of the status, then each rule's
// Workflow states, cross-table facts, a then's each (reactionsEachOf), the
// fields a then sets and the values it gives them, { next } among them
// (#818, reactionsSet), transition reachability, a then whose set keeps its
// own move from being made (#1253, reactionsOneStep), and cycles
// among self-rules: the states their moves go round, and the rules whose
// sets and moves set one another off in a circle. Circles through other
// rows and tables are checkReactionsCircles's, once every table's own
// checks hold. A config the configSchema refuses is reported by
// checkTypeBehaviors and left alone here.
func (checks *behaviorChecks) checkReactionsConfig(td *ir.TypeDef, ref ir.BehaviorRef, reg *registry.Registry, r *Result) {
	schema := checks.schema
	config, read := behaviorconfig.Read[reactionsConfig](ref)
	if len(ref.Config) == 0 || !read {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	workflows := workflowUses(td)
	listed := "none"
	if len(workflows) > 0 {
		listed = strings.Join(workflows, ", ")
	}
	// Reactions' references held the status (D103's step 5): it names a
	// Workflow of the type.
	for i, rule := range config.Rules {
		if rule.When.Changes == nil {
			continue
		}
		if why := checks.reactionsChangesField(td, rule.When.Changes.Field); why != "" {
			fail("rule %d: when.changes names %s%s", i+1, rule.When.Changes.Field, why)
			return
		}
	}
	for i, rule := range config.Rules {
		switch {
		case rule.When.Holds != nil:
			fail("rule %d: when.holds names rollup %s: a rule that hears a rollup waits for Rollups on the core (D103's order of the work, step 4)", i+1, *rule.When.Holds)
			return
		case rule.When.Revised != nil:
			fail("rule %d: when.revised names link %s: a rule that hears a revision or a release waits for the core to hear one on a table: a release is a @versioned table's since Branches folded into @versioned (D103), and the core reads no version graph", i+1, rule.When.Revised.Link)
			return
		}
	}
	if config.Status == nil {
		for i, rule := range config.Rules {
			var places []string
			if rule.When.Enters != nil {
				places = append(places, "when.enters")
			}
			// A then that only sets reads no status (#818).
			if rule.Then.Link == nil && rule.Then.Transition != nil {
				places = append(places, "then")
			}
			for _, place := range places {
				switch {
				case len(workflows) == 0:
					fail("rule %d: %s reads the status of Workflow, which the type does not list", i+1, place)
					return
				case len(workflows) > 1:
					fail("rule %d: %s reads the status of Workflow, and the type has several (%s): status names the field whose Workflow it reads", i+1, place, listed)
					return
				}
			}
		}
	}
	statusUse := reactionsStatusUse(td, config.Status)
	var flow *behaviorconfig.Workflow
	if statusUse != nil {
		flow = reactionsFlowOf(*statusUse)
	}
	notState := func(f *behaviorconfig.Workflow, state string) string {
		return `"` + state + `" is not a state of the type's Workflow (` + strings.Join(f.States, ", ") + ")"
	}
	var moves [][2]string
	var selves []reactionsSelf
	for i, rule := range config.Rules {
		n := i + 1
		if rule.When.Enters != nil && flow != nil {
			if !slices.Contains(flow.States, *rule.When.Enters) {
				fail("rule %d: when.enters %s", n, notState(flow, *rule.When.Enters))
				return
			}
		}
		var onStatus *ir.BehaviorRef
		if rule.When.Changes != nil {
			onStatus = reactionsStatusField(td, rule.When.Changes.Field)
		}
		if onStatus != nil {
			if own := reactionsFlowOf(*onStatus); own != nil {
				for _, pair := range []struct {
					key string
					raw json.RawMessage
				}{{"to", rule.When.Changes.To}, {"from", rule.When.Changes.From}} {
					if len(bytes.TrimSpace(pair.raw)) == 0 {
						continue
					}
					if state, ok := jsonStringValue(pair.raw); ok {
						if !slices.Contains(own.States, state) {
							fail("rule %d: when.changes.%s %s", n, pair.key, notState(own, state))
							return
						}
					} else {
						fail("rule %d: when.changes.%s %s is not a state of the type's Workflow (%s)", n, pair.key, compactJSON(pair.raw), strings.Join(own.States, ", "))
						return
					}
				}
			}
		}
		for _, form := range []struct {
			name     string
			terminal *reactionsTerminal
		}{{"allTerminal", rule.When.AllTerminal}, {"anyTerminal", rule.When.AnyTerminal}} {
			if form.terminal == nil {
				continue
			}
			if why := reactionsLinking(schema, td, form.name, form.terminal); why != "" {
				fail("rule %d: %s", n, why)
				return
			}
		}
		if rule.Then.Each != nil {
			switch {
			case rule.Then.Transition != nil || rule.Then.Set == nil:
				fail("rule %d: then.each names the rows a set writes, and the then moves: a then with each sets their fields", n)
				return
			case rule.Then.Link != nil:
				fail("rule %d: then.each and then.link %s each name the rows a then writes: a then names one", n, *rule.Then.Link)
				return
			}
			if why := reactionsEachOf(schema, td, rule.Then.Each); why != "" {
				fail("rule %d: %s", n, why)
				return
			}
		}
		if rule.Then.Set != nil {
			// A set's target is the table, the one its link points at, or
			// the one each names, and the row it reads fields of the one
			// whose write the rule heard: the table's, or the linking
			// table's for a terminal rule (#818).
			target, heard := td, td
			if rule.Then.Each != nil {
				target = schema.Types[rule.Then.Each.Schema]
			}
			if rule.Then.Link != nil {
				linked, why := reactionsLinkTarget(schema, td, *rule.Then.Link)
				if why != "" {
					fail("rule %d: %s", n, why)
					return
				}
				target = linked
			}
			for _, terminal := range []*reactionsTerminal{rule.When.AllTerminal, rule.When.AnyTerminal} {
				if terminal != nil {
					heard = schema.Types[terminal.Schema]
				}
			}
			if why := checks.reactionsSet(reg, target, heard, rule.Then.Set); why != "" {
				fail("rule %d: %s", n, why)
				return
			}
		}
		if rule.Then.Link != nil && rule.Then.Transition != nil {
			why := reactionsThenLink(schema, td, *rule.Then.Link, *rule.Then.Transition)
			if why == "" {
				target, _ := reactionsLinkTarget(schema, td, *rule.Then.Link)
				why = checks.reactionsOneStep(target, reactionsStatusUse(target, nil), nil, *rule.Then.Transition, rule.Then.Set)
			}
			if why != "" {
				fail("rule %d: %s", n, why)
				return
			}
		}
		if rule.Then.Link != nil || rule.Then.Each != nil {
			continue
		}
		onOwnStatus := onStatus != nil && statusUse != nil && onStatus.UseID() == statusUse.UseID()
		selves = append(selves, reactionsSelfOf(n, rule, onOwnStatus, checks.reactionsChangesOwn(td, rule.When.Changes)))
		if rule.Then.Transition == nil || flow == nil {
			continue
		}
		to := *rule.Then.Transition
		if !slices.Contains(flow.States, to) {
			fail("rule %d: then.transition %s", n, notState(flow, to))
			return
		}
		var from *string
		if rule.When.Enters != nil {
			from = rule.When.Enters
		} else if onOwnStatus && rule.When.Changes != nil {
			if state, ok := jsonStringValue(rule.When.Changes.To); ok {
				from = &state
			}
		}
		leads := func(from *string, into string) bool {
			for _, edge := range flow.Transitions {
				if edge.To != into {
					continue
				}
				if from == nil || edge.From == *from {
					return true
				}
			}
			return false
		}
		if from != nil && !leads(from, to) {
			fail("rule %d: no transition of the type's Workflow leads from %s to %s, so the rule could never move the instance", n, *from, to)
			return
		} else if !leads(nil, to) {
			fail("rule %d: no transition of the type's Workflow leads to %s, so the rule could never move the instance", n, to)
			return
		}
		if why := checks.reactionsOneStep(td, statusUse, from, to, rule.Then.Set); why != "" {
			fail("rule %d: %s", n, why)
			return
		}
		if from != nil {
			moves = append(moves, [2]string{*from, to})
		} else if onOwnStatus {
			// Without to it hears every move of the status, so it moves the
			// row on from each state a transition to its state leaves.
			for _, edge := range flow.Transitions {
				if edge.To == to {
					moves = append(moves, [2]string{edge.From, to})
				}
			}
		}
	}
	if found := reactionsCycle(moves); len(found) > 0 {
		fail("its rules on the instance itself move it round the states %s for ever", strings.Join(found, ", "))
		return
	}
	if found := reactionsCircle(selves); len(found) > 0 {
		names := make([]string, len(found))
		for i, n := range found {
			names[i] = fmt.Sprintf("rule %d", n)
		}
		fail("its rules on the instance itself set one another off for ever: %s", strings.Join(names, ", "))
	}
}

// reactionsOneStep is why a then that sets fields of target and moves it
// through flow to a state, as one step, could not move it whenever its set
// changes one of them, or "" (#1253). The core sets the fields first, so a
// guard judges the change in the state the row leaves and the move after it,
// and a veto of either undoes both. The row leaves from, where the rule hears
// it enter that state itself, and else any state a transition leads to the
// state from. A field is refused when its change is vetoed in each of those,
// whoever the worker is:
//
//   - StateRules of the same Workflow freezes it in the state, with no by
//     there and no permission, either of which may let a worker change it, or
//     requires it there, and the set clears it;
//   - Approvals of the same Workflow gates the move, and the change spends
//     the sign-offs the gate counts (reactionsGate).
//
// Two rules do what this one cannot, the one that moves first: the field is
// then set in the state the row enters. They cannot do it either for a field
// the set clears and StateRules requires in the state entered, which is
// refused whatever state the row leaves: the move finds no value, and no by or
// permission lifts that.
func (checks *behaviorChecks) reactionsOneStep(target *ir.TypeDef, flow *ir.BehaviorRef, from *string, to string, set map[string]json.RawMessage) string {
	if target == nil || flow == nil || len(set) == 0 {
		return ""
	}
	id := flow.UseID()
	workflow, why := flowOf(target, &id)
	if why != "" {
		return ""
	}
	var left []string
	for _, edge := range workflow.transitions {
		if edge[1] == to && edge[0] != to && (from == nil || edge[0] == *from) && !slices.Contains(left, edge[0]) {
			left = append(left, edge[0])
		}
	}
	if len(left) == 0 {
		return ""
	}
	columns := map[string]string{}
	for _, own := range checks.reactionsOwnFields(target) {
		columns[own.name] = own.column.Field
	}
	var states reactionsStates
	if !reactionsConfigOf(target, stateRulesBehavior, id, &states) {
		states = reactionsStates{}
	}
	gate := reactionsGateOf(target, id, to)
	for _, name := range slices.Sorted(maps.Keys(set)) {
		literal, known := reactionsLiteralOf(set[name])
		clears := known && string(literal) == "null"
		if clears && slices.Contains(states.States[to].Required, columns[name]) {
			return fmt.Sprintf("then sets %s to null before it moves to %s, and StateRules requires it in %s, so the rule could never move the instance: leave it out of the set", name, to, to)
		}
		var reasons []string
		vetoed, spent := 0, false
		for _, state := range left {
			reason := ""
			if keeps := states.keeps(state, columns[name], clears); keeps != "" {
				reason = "StateRules " + keeps + " it in " + state
			} else if gate.spentBy(columns[name], state) {
				reason, spent = "it spends the sign-offs Approvals counts for "+to, true
			} else {
				break
			}
			vetoed++
			if !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
		if vetoed < len(left) {
			continue
		}
		out := "set it in a second rule, after one that moves"
		if from != nil {
			// A second rule on the state left finds the row moved on.
			out = "set it in a rule that enters " + to
		}
		if keeps := states.keeps(to, columns[name], clears); keeps != "" {
			out = "leave it out of the set, as " + to + " " + keeps + " it too"
		}
		if spent {
			out += ", or give the gate a resetOn that leaves it out"
		}
		return fmt.Sprintf("then sets %s before it moves to %s, and a change of %s undoes the move, since %s: %s", name, to, name, strings.Join(reasons, " and "), out)
	}
	return ""
}

// reactionsStates is a StateRules config as reactionsOneStep reads it. It
// names a field by its column, a relation by the one that holds its key.
type reactionsStates struct {
	Permission string `json:"permission"`
	States     map[string]struct {
		Required []string        `json:"required"`
		Frozen   json.RawMessage `json:"frozen"`
		By       []string        `json:"by"`
	} `json:"states"`
}

// keeps is how a state keeps a field as it is from every caller: freezes, or
// requires for one a set clears; "" where it does not.
func (config *reactionsStates) keeps(state, column string, clears bool) string {
	rule := config.States[state]
	var frozen []string
	all := ""
	if json.Unmarshal(rule.Frozen, &frozen) != nil {
		_ = json.Unmarshal(rule.Frozen, &all)
	}
	switch {
	case config.Permission == "" && len(rule.By) == 0 && (all == "all" || slices.Contains(frozen, column)):
		return "freezes"
	case clears && slices.Contains(rule.Required, column):
		return "requires"
	}
	return ""
}

// reactionsGate is an Approvals gate that a move needs a sign-off of however
// the row's other fields read: one with a requirement of its own and no when.
// A gate that takes its requirements from rows alone may find none that
// applies, and so may one with a when. A change of a field its resetOn names,
// or with none of any field unless resetOnChange is false, spends every
// sign-off it counts (D104). Its pinOn is for signOff to read, and holds no
// move.
type reactionsGate struct {
	from    []string
	resetOn []string
	any     bool
}

// spentBy reports whether a change of a field spends the sign-offs a move
// from a state needs.
func (gate *reactionsGate) spentBy(column, state string) bool {
	return gate != nil && (gate.from == nil || slices.Contains(gate.from, state)) && (gate.any || slices.Contains(gate.resetOn, column))
}

// reactionsGateOf is the gate td's Approvals of the Workflow use id holds
// moves to a state by, or nil.
func reactionsGateOf(td *ir.TypeDef, id, to string) *reactionsGate {
	var config struct {
		ResetOnChange *bool                                 `json:"resetOnChange"`
		Gates         map[string]map[string]json.RawMessage `json:"gates"`
	}
	if !reactionsConfigOf(td, approvalsBehavior, id, &config) {
		return nil
	}
	members := config.Gates[to]
	if !slices.ContainsFunc(approvalsRowMembers, func(member string) bool { return members[member] != nil }) {
		return nil
	}
	var when []json.RawMessage
	gate := &reactionsGate{any: members["resetOn"] == nil && (config.ResetOnChange == nil || *config.ResetOnChange)}
	for _, member := range []struct {
		raw  json.RawMessage
		into any
	}{{members["when"], &when}, {members["from"], &gate.from}, {members["resetOn"], &gate.resetOn}} {
		if member.raw != nil && json.Unmarshal(member.raw, member.into) != nil {
			return nil
		}
	}
	if len(when) > 0 {
		return nil
	}
	return gate
}

// reactionsConfigOf reads the config of td's use of a behavior into config,
// and reports whether it has one that is of the Workflow use id.
func reactionsConfigOf(td *ir.TypeDef, behavior, id string, config any) bool {
	for _, use := range td.ImplementsBehaviors() {
		var of struct {
			Status *string `json:"status"`
		}
		if use.Name != behavior || json.Unmarshal(use.Config, &of) != nil {
			continue
		}
		flow, why := flowOf(td, of.Status)
		return why == "" && flow.id == id && json.Unmarshal(use.Config, config) == nil
	}
	return false
}

// reactionsOwn is an own field of a table as a Reactions rule names it
// (#818): one of behaviorlayout.OwnFields, a to-one relation by the
// relation's name, with its IR field and, for a relation, the table it
// points at.
type reactionsOwn struct {
	name     string
	column   behaviorlayout.Column
	field    *ir.FieldDef
	relation string
}

// reactionsOwnFields are td's own fields as a rule names them, in column
// order: what a then sets and a { field } reads.
func (checks *behaviorChecks) reactionsOwnFields(td *ir.TypeDef) []reactionsOwn {
	schema := checks.schema
	relations := map[string]*ir.FieldDef{}
	for _, fd := range td.Fields {
		if fd != nil && !fd.Owned() && !fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) {
			relations[fd.Name+"Id"] = fd
		}
	}
	var out []reactionsOwn
	for _, c := range checks.models.OwnFields(td) {
		own := reactionsOwn{name: c.Field, column: c, field: sqlutil.FieldNamed(td, c.Field)}
		if fd, ok := relations[c.Field]; ok {
			own.name, own.field, own.relation = fd.Name, fd, fd.TypeRef.Name
		}
		out = append(out, own)
	}
	return out
}

// reactionsNamedState is the id of the Workflow use of td that binds its
// relation name as its named state (#817), which an update may not set, or
// "".
func reactionsNamedState(td *ir.TypeDef, name string) string {
	for _, use := range td.TableBehaviors() {
		config, read := behaviorconfig.Read[behaviorconfig.Workflow](use)
		if use.Name == workflowBehavior && read && config.Named != nil && config.Named.Field == name {
			return use.UseID()
		}
	}
	return ""
}

// reactionsNotOwn is why name is no own field of td a rule sets or reads,
// the reason after "names <name>" or "reads field <name>", with does what
// holds a rule off a behavior's field (#818): a field a behavior owns; the
// key; an audit field; or no field of the table.
func (checks *behaviorChecks) reactionsNotOwn(reg *registry.Registry, td *ir.TypeDef, own []reactionsOwn, name, does string) string {
	uses := map[string]registry.Behavior{}
	for _, use := range td.TableBehaviors() {
		if behavior, ok := reg.Behavior(use.Name); ok {
			uses[use.UseID()] = behavior
		}
	}
	if use, anchored := td.FieldBehavior(name); anchored {
		return fmt.Sprintf(", which is behavior %s's field: %s", use.Name, does)
	}
	class, owner, _, fd := checks.tableFieldsOf(td, uses).classify(name, false)
	switch {
	case class == fieldOwned:
		return fmt.Sprintf(", which is behavior %s's field: %s", owner, does)
	case fd != nil && fd == keyField(td):
		return fmt.Sprintf(", which is %s's key: a rule sets and reads the table's own fields", td.Name)
	case class == fieldAudit:
		return ", an audit field, which the repositories stamp: a rule sets and reads the table's own fields"
	}
	names := make([]string, len(own))
	for i, field := range own {
		names[i] = field.name
	}
	known := "none"
	if len(names) > 0 {
		known = strings.Join(names, ", ")
	}
	return fmt.Sprintf(", which is not a field of %s (%s)", td.Name, known)
}

// reactionsSet is why a then cannot set its fields on target, reading the
// fields of heard, the table whose write the rule heard, or "" (#818), in
// the core's words where the core has them, each field in name order: it
// names an own field of target, a to-one relation by its name, and not a
// key, an audit field, a field a behavior owns or one the core reads no
// value of; a literal fits the field (reactionsLiteral); null clears a
// field that is optional; and a { field } reads an own field of heard whose
// type is the field's, a relation to the table the field's relation points
// at, and which holds a value wherever the field is required; and a { next }
// sets an optional to-one relation, by and within fields of the table it
// points at (reactionsNextOf).
func (checks *behaviorChecks) reactionsSet(reg *registry.Registry, target, heard *ir.TypeDef, set map[string]json.RawMessage) string {
	schema := checks.schema
	own := checks.reactionsOwnFields(target)
	find := func(fields []reactionsOwn, name string) *reactionsOwn {
		for i := range fields {
			if fields[i].name == name {
				return &fields[i]
			}
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(set)) {
		field := find(own, name)
		if field == nil {
			return fmt.Sprintf("then.set names %s%s", name, checks.reactionsNotOwn(reg, target, own, name, "only its operations change it"))
		}
		// A relation a Workflow binds as its named state is the
		// Workflow's (#817), though it is an own column.
		if use := reactionsNamedState(target, name); use != "" {
			return fmt.Sprintf("then.set names %s, which is %s's named state (#817): only its transition sets it", name, use)
		}
		if why := unread(&field.column, field.field); why != "" {
			return fmt.Sprintf("then.set names %s, which is %s", name, why)
		}
		raw := bytes.TrimSpace(set[name])
		var read struct {
			Field   *string         `json:"field"`
			Next    *reactionsNext  `json:"next"`
			Literal json.RawMessage `json:"literal"`
			Key     *bool           `json:"key"`
		}
		isObject := len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &read) == nil
		explicit := false
		if isObject && read.Literal != nil {
			// { literal } is the value as it is, whatever its type (#818).
			raw, isObject, explicit = bytes.TrimSpace(read.Literal), false, true
		}
		switch {
		case string(raw) == "null":
			if field.field != nil && field.field.Required {
				return fmt.Sprintf("then.set.%s is null, and %s is required: null clears an optional field", name, name)
			}
		case isObject && read.Next != nil:
			if why := checks.reactionsNextOf(target, field, name, read.Next); why != "" {
				return why
			}
		case isObject && read.Field != nil:
			if heard == nil {
				continue
			}
			theirs := checks.reactionsOwnFields(heard)
			from := find(theirs, *read.Field)
			if from == nil {
				return fmt.Sprintf("then.set.%s reads field %s%s", name, *read.Field, checks.reactionsNotOwn(reg, heard, theirs, *read.Field, "a set reads an own field of the instance the rule heard"))
			}
			if why := unread(&from.column, from.field); why != "" {
				return fmt.Sprintf("then.set.%s reads field %s, which is %s", name, *read.Field, why)
			}
			if why := reactionsCopies(heard, from, field); why != "" {
				return fmt.Sprintf("then.set.%s reads field %s of %s, %s", name, *read.Field, heard.Name, why)
			}
		case isObject && read.Key != nil:
			if heard == nil {
				continue
			}
			if why := reactionsKeyFits(schema, heard, field); why != "" {
				return fmt.Sprintf("then.set.%s is { key }, the key of the %s the rule heard, and %s", name, heard.Name, why)
			}
		default:
			if why := reactionsLiteral(schema, field, raw, explicit); why != "" {
				return fmt.Sprintf("then.set.%s is %s, and %s", name, compactJSON(set[name]), why)
			}
		}
	}
	return ""
}

// reactionsKeyFits is why the key of a row of heard does not fit to, the
// field a then sets to { key } (#818), the reason after "the key of the
// <heard> the rule heard, and ", or "": to is a to-one relation to heard,
// or a field of one value of the key's type.
func reactionsKeyFits(schema *ir.Schema, heard *ir.TypeDef, to *reactionsOwn) string {
	if to.relation != "" {
		if to.relation == heard.Name {
			return ""
		}
		return fmt.Sprintf("%s is a relation to %s: { key } fits a relation to %s", to.name, to.relation, heard.Name)
	}
	key := keyField(heard)
	if key == nil {
		return fmt.Sprintf("%s has no key", heard.Name)
	}
	fd := to.field
	if fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField || fd.TypeRef.Name != key.TypeRef.Name {
		what := to.column.Type
		if fd != nil {
			what = typeName(fd.TypeRef)
		}
		return fmt.Sprintf("%s holds %s, where the key is %s: { key } fits a relation to %s or a %s field", to.name, what, typeName(key.TypeRef), heard.Name, typeName(key.TypeRef))
	}
	return ""
}

// reactionsNextOf is why a then cannot set field of target to { next }, the
// whole reason, or "" (#818): the field is a to-one relation, optional, as
// next gives null when none follows, and by and within name own fields of
// the table it points at that the core reads, by one it orders: a number,
// a string, a date or a date-time.
func (checks *behaviorChecks) reactionsNextOf(target *ir.TypeDef, field *reactionsOwn, name string, next *reactionsNext) string {
	schema := checks.schema
	if field.relation == "" {
		return fmt.Sprintf("then.set.%s is { next }, and %s is not a to-one relation of %s: next follows the instance a relation points to", name, name, target.Name)
	}
	if field.field != nil && field.field.Required {
		return fmt.Sprintf("then.set.%s is { next }, and %s is required: next gives null when no instance follows", name, name)
	}
	related := schema.Types[field.relation]
	if related == nil {
		return ""
	}
	theirs := checks.reactionsOwnFields(related)
	find := func(want string) *reactionsOwn {
		for i := range theirs {
			if theirs[i].name == want {
				return &theirs[i]
			}
		}
		return nil
	}
	for _, member := range []struct{ key, name string }{{"by", next.By}, {"within", next.Within}} {
		own := find(member.name)
		if own == nil {
			names := make([]string, len(theirs))
			for i, f := range theirs {
				names[i] = f.name
			}
			known := "none"
			if len(names) > 0 {
				known = strings.Join(names, ", ")
			}
			return fmt.Sprintf("then.set.%s.next.%s names %s, which is not a field of %s (%s)", name, member.key, member.name, related.Name, known)
		}
		if why := unread(&own.column, own.field); why != "" {
			return fmt.Sprintf("then.set.%s.next.%s names %s, which is %s", name, member.key, member.name, why)
		}
		if member.key == "by" && !reactionsOrders(schema, own) {
			what := own.column.Type
			switch {
			case own.relation != "":
				what = "a relation to " + own.relation
			case own.field != nil:
				what = typeName(own.field.TypeRef)
			}
			return fmt.Sprintf("then.set.%s.next.by names %s, which holds %s: next orders by a number, a string, a date or a date-time", name, member.name, what)
		}
	}
	return ""
}

// reactionsOrders reports whether next orders rows by an own field (#818):
// one value of a number, a string, a date or a date-time, which the core
// holds as a number or as text that sorts as it does.
func reactionsOrders(schema *ir.Schema, own *reactionsOwn) bool {
	fd := own.field
	if own.relation != "" || fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField || schema.Enums[fd.TypeRef.Name] != nil {
		return false
	}
	switch fd.TypeRef.Name {
	case "string", "number", "Generic.Int64", "Generic.Float64", "Temporal.DateTime", "Temporal.PlainDate":
		return true
	}
	return false
}

// reactionsEachOf is why a then's each cannot name its rows on td, or ""
// (#818): its schema is a table of the database whose link is a to-one
// relation of it that points at td, and with unfinished it composes one
// Workflow, whose outcomes the rule reads.
func reactionsEachOf(schema *ir.Schema, td *ir.TypeDef, each *reactionsEach) string {
	rows := schema.Types[each.Schema]
	if rows == nil || rows.Role != ir.RoleDBTable || rows.JsonField {
		return fmt.Sprintf("then.each names %s, which is not a table of %s", each.Schema, schema.Name)
	}
	link := fieldNamedIn(rows, each.Link)
	switch {
	case link != nil && !link.Owned() && sqlutil.IsTableRelation(schema, link) && link.TypeRef.IsArray:
		return fmt.Sprintf("then.each names link %s of %s, which holds a list of targets, and a rule reads the rows that point at the instance", each.Link, each.Schema)
	case link == nil || link.Owned() || !sqlutil.IsTableRelation(schema, link) || link.TypeRef.Name != td.Name:
		return fmt.Sprintf("then.each names link %s of %s, which has no such link to %s", each.Link, each.Schema, td.Name)
	}
	if !behaviorconfig.OrZero(each.Unfinished) {
		return ""
	}
	switch workflows := workflowUses(rows); len(workflows) {
	case 0:
		return fmt.Sprintf("then.each names %s with unfinished, and %s does not compose Workflow, so its rows have no status", each.Schema, each.Schema)
	case 1:
		return ""
	default:
		return fmt.Sprintf("then.each names %s with unfinished, and %s has several Workflows (%s): a rule reads a table's one Workflow", each.Schema, each.Schema, strings.Join(workflows, ", "))
	}
}

// reactionsCopies is why the value of from, an own field of the heard
// table, does not fit to, the field a then sets, the reason after "reads
// field <from> of <heard>, ", or "" (#818): the two hold one type, a list
// for a list, or are relations to one table; and from holds a value
// wherever to is required.
func reactionsCopies(heard *ir.TypeDef, from, to *reactionsOwn) string {
	describe := func(f *reactionsOwn) string {
		switch {
		case f.relation != "":
			return "a relation to " + f.relation
		case f.field != nil:
			return typeName(f.field.TypeRef)
		}
		return f.column.Type
	}
	same := from.relation == to.relation
	if same && from.relation == "" && from.field != nil && to.field != nil {
		a, b := from.field.TypeRef, to.field.TypeRef
		same = a.Name == b.Name && a.IsArray == b.IsArray && a.IsMap == b.IsMap && from.field.JsonField == to.field.JsonField
	}
	if !same {
		return fmt.Sprintf("which holds %s, and %s holds %s", describe(from), to.name, describe(to))
	}
	if from.field != nil && to.field != nil && !from.field.Required && to.field.Required {
		return fmt.Sprintf("which may hold no value, and %s is required", to.name)
	}
	return ""
}

// reactionsLiteral is why a literal a then sets a field to does not fit
// it, the reason after "then.set.<field> is <literal>, and ", or "" (#818):
// an enum takes one of its members, a string field a string, a boolean
// field true or false, a number field a number and a Generic.Int64 a whole
// one. A { literal } (explicit) takes those too, and also gives a
// date-time field the ISO 8601 text of an instant, with its offset, a wall
// date-time (Temporal.LocalDateTime) its text, a UUID field a UUID's
// hyphenated text and a Generic.JSON field any value: the core converts
// the first three to the values it holds them as. Any other field, a
// relation, a list, a map or a JSON field of a type among them, takes
// null, a { field } or, for a relation, a { key }.
func reactionsLiteral(schema *ir.Schema, field *reactionsOwn, raw json.RawMessage, explicit bool) string {
	var literal any
	if json.Unmarshal(raw, &literal) != nil {
		return fmt.Sprintf("%s takes a string, a number, a boolean, null, { literal } or { field }", field.name)
	}
	only := func(what string) string {
		return fmt.Sprintf("%s is %s: a set gives it null, or a { field } of the instance the rule heard", field.name, what)
	}
	fd := field.field
	switch {
	case field.relation != "":
		return fmt.Sprintf("%s is a relation to %s: a set gives it null, a { field } or the { key } of the instance the rule heard, or a { next }", field.name, field.relation)
	case fd == nil:
		return only("a " + field.column.Type + " field")
	case fd.TypeRef.IsArray || fd.TypeRef.IsMap:
		return only(typeName(fd.TypeRef))
	case fd.JsonField:
		return only("a JSON field")
	}
	name := fd.TypeRef.Name
	if enum := schema.Enums[name]; enum != nil {
		text, ok := literal.(string)
		if !ok {
			return fmt.Sprintf("%s is an enum, %s, whose members are strings", field.name, name)
		}
		for _, v := range enum.Values {
			if v.SerializedAs == text || (v.SerializedAs == "" && v.Name == text) {
				return ""
			}
		}
		return fmt.Sprintf("%s is an enum, %s, which has no such member", field.name, name)
	}
	fits := false
	var takes string
	switch name {
	case "string":
		_, fits = literal.(string)
		takes = "a string"
	case "boolean":
		_, fits = literal.(bool)
		takes = "true or false"
	case "number", "Generic.Float64":
		_, fits = literal.(float64)
		takes = "a number"
	case "Generic.Int64":
		n, ok := literal.(float64)
		fits = ok && n == float64(int64(n))
		takes = "a whole number"
	default:
		convert := behaviorlayout.ConvertOf(name)
		var form string
		switch {
		case convert == behaviorlayout.ConvertEpochMillis:
			text, ok := literal.(string)
			_, err := time.Parse(time.RFC3339Nano, text)
			fits, form = ok && err == nil, "the ISO 8601 text of an instant, with its offset (2026-01-01T09:00:00Z)"
		case convert == behaviorlayout.ConvertLocalDateTime:
			text, ok := literal.(string)
			fits, form = ok && reactionsWallText.MatchString(text), "a wall date-time's text (2026-01-01T09:00:00)"
		case reactionsUUIDTypes[name]:
			text, ok := literal.(string)
			fits, form = ok && reactionsUUIDText.MatchString(text), "a UUID's hyphenated text"
		case name == "Generic.JSON":
			fits, form = true, "any JSON value"
		default:
			return only("a " + name + " field")
		}
		if !explicit {
			return fmt.Sprintf("%s is a %s field: a set gives it { literal: ... }, %s", field.name, name, form)
		}
		takes = form
	}
	if fits {
		return ""
	}
	return fmt.Sprintf("%s is a %s field, which takes %s", field.name, name, takes)
}

// reactionsUUIDTypes are the IR types a { literal } gives a UUID's
// hyphenated text, which the core holds in base62 (D79).
var reactionsUUIDTypes = map[string]bool{"Identity.UUID": true, "Identity.UserID": true}

// reactionsUUIDText is a UUID's hyphenated text, of either case.
var reactionsUUIDText = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// reactionsWallText is a wall date-time's text as the core's
// civil::wall_text reads it: a date, T, t or a space, the hours and
// minutes, then the seconds and a fraction of up to nine digits or none,
// and no zone or offset.
var reactionsWallText = regexp.MustCompile(`^\d{4,}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}(:\d{2}(\.\d{1,9})?)?$`)

// reactionsSelf is a rule on the row itself as the circles its rules make
// read it (#818): its number; what it hears of the row, a move of the
// status the config reads (status, into a state when to is set) or a move
// of an own field (field, to a value when to is set); and what it does, a
// move to a state (transition, when not ""), a set of fields, each with its
// raw value, or both.
type reactionsSelf struct {
	n          int
	status     bool
	field      string
	to         json.RawMessage
	transition string
	set        map[string]json.RawMessage
}

// reactionsChangesOwn is the own field of td a changes rule hears, as a
// rule names it, or "" for a rule of another form and for a field a
// behavior owns.
func (checks *behaviorChecks) reactionsChangesOwn(td *ir.TypeDef, changes *reactionsChanges) string {
	if changes == nil {
		return ""
	}
	for _, own := range checks.reactionsOwnFields(td) {
		if own.name == changes.Field {
			return own.name
		}
	}
	return ""
}

// reactionsSelfOf reads a rule on the row itself for the circles: onStatus
// when it is a changes rule on the status the config reads, own the own
// field a changes rule hears.
func reactionsSelfOf(n int, rule reactionsRule, onStatus bool, own string) reactionsSelf {
	self := reactionsSelf{n: n, transition: behaviorconfig.OrZero(rule.Then.Transition), set: rule.Then.Set}
	switch {
	case rule.When.Enters != nil:
		self.status = true
		self.to, _ = json.Marshal(*rule.When.Enters)
	case rule.When.Changes != nil && onStatus:
		self.status = true
		if _, ok := jsonStringValue(rule.When.Changes.To); ok {
			self.to = rule.When.Changes.To
		}
	case rule.When.Changes != nil:
		self.field = own
		self.to = rule.When.Changes.To
	}
	return self
}

// reactionsFires reports whether what one rule on the row itself does can
// set another off, as superschematic_rules_behaviors::reactions::fires
// does: its move (reactionsMoveFires) or its set (reactionsSetFires).
func reactionsFires(from, to reactionsSelf) bool {
	return reactionsMoveFires(from, to) || reactionsSetFires(from, to)
}

// reactionsMoveFires reports whether a rule's move can set another off: one
// into the state the other hears, or any state when it names none.
func reactionsMoveFires(from, to reactionsSelf) bool {
	if from.transition == "" || !to.status {
		return false
	}
	state, _ := jsonStringValue(to.to)
	return len(bytes.TrimSpace(to.to)) == 0 || state == from.transition
}

// reactionsSetFires reports whether a rule's set can set another off: one of
// the field the other hears, to the value it names (a { literal }'s value
// among them), to any value when it names none, or to a { field }, a { next }
// or a { key }, whose value no config knows. A set of null moves a field to
// no value, which no to names.
func reactionsSetFires(from, to reactionsSelf) bool {
	if to.status || to.field == "" {
		return false
	}
	raw, sets := from.set[to.field]
	if !sets {
		return false
	}
	given := len(bytes.TrimSpace(to.to)) > 0
	literal, known := reactionsLiteralOf(raw)
	switch {
	case !known:
		return true
	case string(literal) == "null":
		return !given
	}
	return !given || reactionsJSONEqual(to.to, literal)
}

// reactionsLiteralOf is the literal a set's raw value gives, a { literal }'s
// value among them, or false for a { field }, a { next } or a { key }, whose
// value the config does not say.
func reactionsLiteralOf(raw json.RawMessage) (json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return raw, true
	}
	var value struct {
		Literal json.RawMessage `json:"literal"`
	}
	if json.Unmarshal(raw, &value) != nil || value.Literal == nil {
		return nil, false
	}
	return bytes.TrimSpace(value.Literal), true
}

// reactionsJSONEqual compares two JSON values as the core's json_equal
// does: numbers by value, arrays in order, objects by member.
func reactionsJSONEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// reactionsCircle finds rules on the row itself that set one another off
// in a circle with a set in it (#818), from the first rule whose set sets
// one off, in superschematic_rules_behaviors::reactions::circle's order:
// each rule's number, the first again at the end. A circle of moves alone is
// reactionsCycle's, which knows a move into the state a row is in changes
// nothing.
func reactionsCircle(selves []reactionsSelf) []int {
	var visit func(at, goal int, path *[]int, seen []bool) bool
	visit = func(at, goal int, path *[]int, seen []bool) bool {
		for next := range selves {
			// The circle leaves the rule it starts at by that rule's set.
			fires := reactionsFires
			if len(*path) == 1 {
				fires = reactionsSetFires
			}
			if !fires(selves[at], selves[next]) {
				continue
			}
			if next == goal {
				return true
			}
			if seen[next] {
				continue
			}
			seen[next] = true
			*path = append(*path, next)
			if visit(next, goal, path, seen) {
				return true
			}
			*path = (*path)[:len(*path)-1]
		}
		return false
	}
	for start := range selves {
		path := []int{start}
		seen := make([]bool, len(selves))
		seen[start] = true
		if visit(start, start, &path, seen) {
			found := make([]int, 0, len(path)+1)
			for _, at := range path {
				found = append(found, selves[at].n)
			}
			return append(found, selves[start].n)
		}
	}
	return nil
}

// reactionsStatusUse resolves the Workflow use the table's Reactions rules
// read: the one status names, or the type's lone Workflow use.
func reactionsStatusUse(td *ir.TypeDef, status *string) *ir.BehaviorRef {
	var uses []ir.BehaviorRef
	for _, use := range td.TableBehaviors() {
		if use.Name == workflowBehavior {
			uses = append(uses, use)
		}
	}
	if status != nil {
		for i := range uses {
			if uses[i].UseID() == *status {
				return &uses[i]
			}
		}
		return nil
	}
	if len(uses) == 1 {
		return &uses[0]
	}
	return nil
}

// reactionsStatusField returns the Workflow use whose status a changes rule's
// field is: a field-anchored Workflow of td, or nil.
func reactionsStatusField(td *ir.TypeDef, field string) *ir.BehaviorRef {
	use, ok := td.FieldBehavior(field)
	if !ok || use.Name != workflowBehavior {
		return nil
	}
	return &use
}

// reactionsFlowOf reads a Workflow config's states and transitions as
// superschematic_rules_behaviors::reactions::flow_of does, returning nil when
// the config lacks a states or transitions array (left to Workflow's check).
func reactionsFlowOf(ref ir.BehaviorRef) *behaviorconfig.Workflow {
	config, ok := behaviorconfig.Read[behaviorconfig.Workflow](ref)
	if !ok || config.States == nil || config.Transitions == nil {
		return nil
	}
	return &config
}

// jsonStringValue reports whether raw is a JSON string and returns its value.
func jsonStringValue(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return "", false
	}
	return s, true
}

// compactJSON returns raw without insignificant whitespace, matching
// serde_json::to_string on non-string values.
func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return strings.TrimSpace(string(raw))
	}
	return buf.String()
}

// reactionsCycle finds a cycle among the moves of rules on the row itself,
// matching superschematic_rules_behaviors::reactions::cycle's DFS order.
func reactionsCycle(moves [][2]string) []string {
	type adj struct {
		state   string
		targets []string
	}
	var next []adj
	for _, move := range moves {
		found := false
		for i := range next {
			if next[i].state == move[0] {
				next[i].targets = append(next[i].targets, move[1])
				found = true
				break
			}
		}
		if !found {
			next = append(next, adj{state: move[0], targets: []string{move[1]}})
		}
	}
	done := map[string]bool{}
	var visit func(state string, path *[]string) []string
	visit = func(state string, path *[]string) []string {
		if at := slices.Index(*path, state); at >= 0 {
			found := make([]string, 0, len(*path)-at+1)
			found = append(found, (*path)[at:]...)
			found = append(found, state)
			return found
		}
		if done[state] {
			return nil
		}
		var targets []string
		for _, entry := range next {
			if entry.state == state {
				targets = entry.targets
				break
			}
		}
		for _, to := range targets {
			*path = append(*path, state)
			found := visit(to, path)
			*path = (*path)[:len(*path)-1]
			if found != nil {
				return found
			}
		}
		done[state] = true
		return nil
	}
	for _, entry := range next {
		var path []string
		if found := visit(entry.state, &path); found != nil {
			return found
		}
	}
	return nil
}

// workflowUses are the ids of td's Workflow uses on the table, in list
// order: its anchor fields.
func workflowUses(td *ir.TypeDef) []string {
	var out []string
	for _, use := range td.TableBehaviors() {
		if use.Name == workflowBehavior {
			out = append(out, use.UseID())
		}
	}
	return out
}

// reactionsChangesField is why a changes rule cannot name name on td, the
// reason after "when.changes names <name>", or "" when it names a field of
// the table a write's image carries: an own field, a to-one relation by
// its name, or a field anchor, whose value field it hears.
func (checks *behaviorChecks) reactionsChangesField(td *ir.TypeDef, name string) string {
	schema := checks.schema
	if strings.Contains(name, ".") {
		return ": a table's rule names a field of the table by its name, and a member path below one, or a field a behavior computes, waits for a later step (D103)"
	}
	// The own fields as a rule names them: a relation by its name, not
	// the column's <relation>Id the core's spec holds.
	relations := map[string]string{}
	for _, fd := range td.Fields {
		if fd != nil && !fd.Owned() && !fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) {
			relations[fd.Name+"Id"] = fd.Name
		}
	}
	var names []string
	var named *behaviorlayout.Column
	own := checks.models.OwnFields(td)
	for i, c := range own {
		field := c.Field
		if relation, ok := relations[c.Field]; ok {
			field = relation
		}
		names = append(names, field)
		if field == name {
			named = &own[i]
		}
	}
	for _, use := range td.FieldBehaviors() {
		names = append(names, use.Field)
	}
	if named != nil {
		if !slices.Contains(checks.models.ImageColumns(td), named.Column) {
			return fmt.Sprintf(", a %s field, which a write's image leaves out: a rule hears the fields a write carries (D103)", named.Type)
		}
		return ""
	}
	if _, anchored := td.FieldBehavior(name); anchored {
		return ""
	}
	// A Workflow's enteredAt moves with every move of its status. The
	// field is named by the layout rule, since the loader adds it after
	// this check's first pass.
	for _, use := range td.FieldBehaviors() {
		if use.Name == workflowBehavior && name == behaviorlayout.OwnedFieldName(use.Field, workflowEnteredAt, false) {
			return fmt.Sprintf(", which every move of the status moves; a rule on %s hears those", use.Field)
		}
	}
	known := "none"
	if len(names) > 0 {
		known = strings.Join(names, ", ")
	}
	return fmt.Sprintf(", which is not a field of %s (%s)", td.Name, known)
}

// reactionsLinking is why an allTerminal or anyTerminal rule (form) cannot
// read its linking table on td, or "": the table is one of the database,
// its link is a to-one relation of it that points at td, and it composes
// one Workflow, whose terminal states the rule reads.
func reactionsLinking(schema *ir.Schema, td *ir.TypeDef, form string, terminal *reactionsTerminal) string {
	linking := schema.Types[terminal.Schema]
	if linking == nil || linking.Role != ir.RoleDBTable || linking.JsonField {
		return fmt.Sprintf("when.%s names %s, which is not a table of %s", form, terminal.Schema, schema.Name)
	}
	link := fieldNamedIn(linking, terminal.Link)
	switch {
	case link != nil && !link.Owned() && sqlutil.IsTableRelation(schema, link) && link.TypeRef.IsArray:
		return fmt.Sprintf("when.%s names link %s of %s, which holds a list of targets, and the rule reads the one instance it points at", form, terminal.Link, terminal.Schema)
	case link == nil || link.Owned() || !sqlutil.IsTableRelation(schema, link) || link.TypeRef.Name != td.Name:
		return fmt.Sprintf("when.%s names link %s of %s, which has no such link to %s", form, terminal.Link, terminal.Schema, td.Name)
	}
	switch workflows := workflowUses(linking); len(workflows) {
	case 0:
		return fmt.Sprintf("when.%s names %s, which does not compose Workflow, so its rows have no terminal state", form, terminal.Schema)
	case 1:
		return ""
	default:
		return fmt.Sprintf("when.%s names %s, which has several Workflows (%s): a rule reads a linking table's one Workflow", form, terminal.Schema, strings.Join(workflows, ", "))
	}
}

// reactionsLinkTarget is the table td's to-one relation link points at, or
// why a then's link names none.
func reactionsLinkTarget(schema *ir.Schema, td *ir.TypeDef, link string) (*ir.TypeDef, string) {
	field := fieldNamedIn(td, link)
	if field == nil || field.Owned() || field.TypeRef.IsArray || !sqlutil.IsTableRelation(schema, field) {
		var relations []string
		for _, fd := range td.Fields {
			if fd != nil && !fd.Owned() && !fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) {
				relations = append(relations, fd.Name)
			}
		}
		known := "none"
		if len(relations) > 0 {
			known = strings.Join(relations, ", ")
		}
		return nil, fmt.Sprintf("then.link %s is not a to-one relation of %s (%s)", link, td.Name, known)
	}
	return schema.Types[field.TypeRef.Name], ""
}

// reactionsThenLink is why a then that moves the row td's to-one relation
// link points at to transition cannot, or "": link is a to-one relation of
// td, whose target composes one Workflow, which has the state.
func reactionsThenLink(schema *ir.Schema, td *ir.TypeDef, link, transition string) string {
	target, why := reactionsLinkTarget(schema, td, link)
	if why != "" {
		return why
	}
	var uses []ir.BehaviorRef
	for _, use := range target.TableBehaviors() {
		if use.Name == workflowBehavior {
			uses = append(uses, use)
		}
	}
	switch len(uses) {
	case 0:
		return fmt.Sprintf("then.link %s points at %s, which does not compose Workflow", link, target.Name)
	case 1:
	default:
		return fmt.Sprintf("then.link %s points at %s, which has several Workflows (%s): a rule moves a table's one Workflow", link, target.Name, strings.Join(workflowUses(target), ", "))
	}
	flow, read := behaviorconfig.Read[behaviorconfig.Workflow](uses[0])
	if !read || len(flow.States) == 0 || slices.Contains(flow.States, transition) {
		return ""
	}
	return fmt.Sprintf("then.transition %q is not a state of %s's Workflow (%s)", transition, target.Name, strings.Join(flow.States, ", "))
}

// fieldNamedIn is td's field named name, or nil.
func fieldNamedIn(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			return fd
		}
	}
	return nil
}
