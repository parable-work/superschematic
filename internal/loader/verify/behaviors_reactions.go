package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// reactionsBehavior is the name of the core's Reactions.
const reactionsBehavior = "Reactions"

// workflowEnteredAt is the declared field of Workflow that every move of
// its status moves.
const workflowEnteredAt = "enteredAt"

// reactionsChanges is a changes rule's trigger, keeping to and from as raw
// JSON so non-string values are caught when field anchors a Workflow.
type reactionsChanges struct {
	Field string          `json:"field"`
	To    json.RawMessage `json:"to"`
	From  json.RawMessage `json:"from"`
}

// reactionsRule is one rule of a Reactions config as the build reads it.
type reactionsRule struct {
	When struct {
		Enters      *string            `json:"enters"`
		Changes     *reactionsChanges  `json:"changes"`
		AllTerminal *reactionsTerminal `json:"allTerminal"`
		AnyTerminal *reactionsTerminal `json:"anyTerminal"`
		Holds       *string            `json:"holds"`
		Revised     *struct {
			Link string `json:"link"`
		} `json:"revised"`
	} `json:"when"`
	Then struct {
		Transition string  `json:"transition"`
		Link       *string `json:"link"`
	} `json:"then"`
}

// reactionsFlow is a Workflow config as Reactions' checks read it.
type reactionsFlow struct {
	States      []string
	Transitions []reactionsTransition
}

type reactionsTransition struct {
	From *string
	To   *string
}

// reactionsTerminal is an allTerminal or anyTerminal rule's linking table
// and its relation to the table.
type reactionsTerminal struct {
	Schema string `json:"schema"`
	Link   string `json:"link"`
}

// checkReactionsConfig holds the config of a Reactions use a table
// implements to the table and the tables of its database (D103, D107), in
// the core's words where the core has them (superschematic_rules_behaviors::
// reactions), each problem `type <T>: behavior Reactions config: <reason>`
// and, like the core, the first reported: the status, which its
// declaration's references state and configReferencesHold holds first
// (D103's step 5), then each changes rule's field, then each holds and
// revised rule, which wait for the core (a revised rule for its read of a
// version graph), then each rule's read of the status, then each rule's
// Workflow states, cross-table facts, transition reachability, and cycles
// among self-rules. A config the configSchema refuses is reported by
// checkTypeBehaviors and left alone here.
func checkReactionsConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Status *string         `json:"status"`
		Rules  []reactionsRule `json:"rules"`
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil {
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
		if why := reactionsChangesField(schema, td, rule.When.Changes.Field); why != "" {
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
			if rule.Then.Link == nil {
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
	var flow *reactionsFlow
	if statusUse != nil {
		flow = reactionsFlowOf(statusUse.Config)
	}
	notState := func(f *reactionsFlow, state string) string {
		return `"` + state + `" is not a state of the type's Workflow (` + strings.Join(f.States, ", ") + ")"
	}
	var moves [][2]string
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
			if own := reactionsFlowOf(onStatus.Config); own != nil {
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
		if rule.Then.Link != nil {
			if why := reactionsThenLink(schema, td, *rule.Then.Link, rule.Then.Transition); why != "" {
				fail("rule %d: %s", n, why)
				return
			}
			continue
		}
		if flow == nil {
			continue
		}
		to := rule.Then.Transition
		if !slices.Contains(flow.States, to) {
			fail("rule %d: then.transition %s", n, notState(flow, to))
			return
		}
		onOwnStatus := onStatus != nil && statusUse != nil && onStatus.UseID() == statusUse.UseID()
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
				if edge.To == nil || *edge.To != into {
					continue
				}
				if from == nil || (edge.From != nil && *edge.From == *from) {
					return true
				}
			}
			return false
		}
		if from != nil {
			if !leads(from, to) {
				fail("rule %d: no transition of the type's Workflow leads from %s to %s, so the rule could never move the instance", n, *from, to)
				return
			}
			moves = append(moves, [2]string{*from, to})
		} else if !leads(nil, to) {
			fail("rule %d: no transition of the type's Workflow leads to %s, so the rule could never move the instance", n, to)
			return
		} else if onOwnStatus {
			// Without to it hears every move of the status, so it moves the
			// row on from each state a transition to its state leaves.
			for _, edge := range flow.Transitions {
				if edge.To != nil && *edge.To == to {
					source := ""
					if edge.From != nil {
						source = *edge.From
					}
					moves = append(moves, [2]string{source, to})
				}
			}
		}
	}
	if found := reactionsCycle(moves); len(found) > 0 {
		fail("its rules on the instance itself move it round the states %s for ever", strings.Join(found, ", "))
	}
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
func reactionsFlowOf(raw json.RawMessage) *reactionsFlow {
	if len(raw) == 0 {
		return nil
	}
	var config struct {
		States      *[]json.RawMessage `json:"states"`
		Transitions *[]struct {
			From json.RawMessage `json:"from"`
			To   json.RawMessage `json:"to"`
		} `json:"transitions"`
	}
	if json.Unmarshal(raw, &config) != nil || config.States == nil || config.Transitions == nil {
		return nil
	}
	flow := &reactionsFlow{
		States:      make([]string, 0, len(*config.States)),
		Transitions: make([]reactionsTransition, 0, len(*config.Transitions)),
	}
	for _, item := range *config.States {
		if s, ok := jsonStringValue(item); ok {
			flow.States = append(flow.States, s)
		}
	}
	for _, edge := range *config.Transitions {
		var tr reactionsTransition
		if s, ok := jsonStringValue(edge.From); ok {
			tr.From = &s
		}
		if s, ok := jsonStringValue(edge.To); ok {
			tr.To = &s
		}
		flow.Transitions = append(flow.Transitions, tr)
	}
	return flow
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
func reactionsChangesField(schema *ir.Schema, td *ir.TypeDef, name string) string {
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
	own := behaviorlayout.OwnFields(schema, td)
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
		if !slices.Contains(behaviorlayout.ImageColumns(schema, td), named.Column) {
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

// reactionsThenLink is why a then that moves the row td's to-one relation
// link points at to transition cannot, or "": link is a to-one relation of
// td, whose target composes one Workflow, which has the state.
func reactionsThenLink(schema *ir.Schema, td *ir.TypeDef, link, transition string) string {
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
		return fmt.Sprintf("then.link %s is not a to-one relation of %s (%s)", link, td.Name, known)
	}
	target := schema.Types[field.TypeRef.Name]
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
	var flow struct {
		States []string `json:"states"`
	}
	if json.Unmarshal(uses[0].Config, &flow) != nil || len(flow.States) == 0 || slices.Contains(flow.States, transition) {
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
