package verify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// A Reactions rule's write is heard from its table's change queue like any
// other, so rules of several tables, or of the rows of one table that point
// at one another, can set one another off for ever (#1253). Nothing stops
// such a chain at run time: each command that changes a row queues another
// message. The checks of one table (reactionsCycle, reactionsCircle) see the
// rules on the row itself; this file judges the rest over the whole schema,
// and refuses a circle it cannot show to end.
//
// The rules of every table are the nodes of a graph. An edge leads from a
// rule to each rule its write can set off, through the cell it writes: a
// status, or an own field. A chain of rules with no end runs, from some
// point on, along edges of one strongly connected component, and a component
// is one of three kinds:
//
//   - Every edge stays on the row. The checks of one table judge it.
//   - Every edge stays on the row or goes one way along one relation of a
//     table to itself, which no rule sets: up to parents, as a roll-up does,
//     or down to children, as a cascade does. It ends at the tree's root or
//     its leaves, so its rules run on only if something outside keeps them
//     going. It is judged all the same (see carried), since a self
//     relation's data may go round.
//   - Any other, two-way. Only these can keep themselves going, so whatever
//     runs on for ever is reached from one of them: the rules that are, are
//     live.
//
// A cell ends when it changes finitely often under every live rule that
// writes it (endings has the ways it can), and then so do the edges
// through it. They are dropped, and so is a rule whose move goes through a
// status that ends: what it sets beside the move, it sets only with it. That
// leaves fewer live rules, and so on until nothing changes. A component left
// with a circle is refused. Judging all live rules together is what makes it
// sound: two circles that each end alone can reset one another's cells.
//
// A refused circle may end for a reason not seen here: a guard, or a {
// field } of another field that runs out. Not seen at all is a circle
// through a field another behavior works out (Formulas, Derived), a Timers
// deadline, @enqueueOnChange or hand-written code, as the checks of one
// table do not see these, and one along a self relation whose data goes
// round (A's parent is B, and B's is A).

// reactionsCell is what one rule writes and another hears: the status of a
// Workflow of a table, by the use's id, or an own field of a table, by the
// name a rule gives it.
type reactionsCell struct {
	table, name string
	status      bool
}

// compare orders cells by table and name, a status before a field.
func (c reactionsCell) compare(other reactionsCell) int {
	byKind := 0
	if c.status != other.status {
		byKind = 1
		if c.status {
			byKind = -1
		}
	}
	return cmp.Or(cmp.Compare(c.table, other.table), cmp.Compare(c.name, other.name), byKind)
}

// reactionsStep is where an edge leads from the row its first rule runs on:
// the same row (stepHere), up or down a relation of a table to itself no
// rule sets, or any other way (stepAcross).
type reactionsStep string

const (
	stepHere   reactionsStep = ""
	stepAcross reactionsStep = "*"
)

// then is the step of two one after the other.
func (s reactionsStep) then(next reactionsStep) reactionsStep {
	switch {
	case s == stepHere || s == next:
		return next
	case next == stepHere:
		return s
	}
	return stepAcross
}

// reactionsNode is a rule of a table as the circles read it.
type reactionsNode struct {
	table *ir.TypeDef
	rule  reactionsRule
	// self is the rule's number, what it hears of the row it runs on and
	// what it does.
	self reactionsSelf
	// named is the Workflow use of table whose named state (#817) the rule
	// hears, which every move of its status may set, or "".
	named string
	// target is the table the rule writes, flow the Workflow it moves there,
	// or nil, and step where the target is from the row.
	target *ir.TypeDef
	flow   *ir.BehaviorRef
	step   reactionsStep
	// up is where the row is from a linking row a terminal rule hears.
	up reactionsStep
}

// status is the cell a rule's move writes, and whether it has one.
func (n *reactionsNode) status() (reactionsCell, bool) {
	if n.self.transition == "" || n.flow == nil {
		return reactionsCell{}, false
	}
	return reactionsCell{n.target.Name, n.flow.UseID(), true}, true
}

// heard is the cell a rule on the row's own writes hears, and whether it is
// one a rule can write.
func (n *reactionsNode) heard() (reactionsCell, bool) {
	switch {
	case n.named != "":
		return reactionsCell{n.table.Name, n.named, true}, true
	case n.self.field != "":
		return reactionsCell{table: n.table.Name, name: n.self.field}, true
	}
	return reactionsCell{}, false
}

// terminal is what a terminal rule hears, and whether of all the linking
// rows; nil for a rule of another form.
func (n *reactionsNode) terminal() (terminal *reactionsTerminal, all bool) {
	if n.rule.When.AllTerminal != nil {
		return n.rule.When.AllTerminal, true
	}
	return n.rule.When.AnyTerminal, false
}

// copies is the field of the row a rule copies to field when it changes, for
// a changes rule without to and from that sets field to the { field } it
// hears; "" for any other rule, and for a named state, which a move writes.
func (n *reactionsNode) copies(field string) string {
	changes := n.rule.When.Changes
	if changes == nil || n.named != "" || len(changes.To) > 0 || len(changes.From) > 0 {
		return ""
	}
	if read := reactionsFieldRead(n.self.set[field]); read == changes.Field {
		return read
	}
	return ""
}

// sets reports whether a rule sets a relation of a table, or moves the
// Workflow whose named state it is.
func (n *reactionsNode) sets(table, relation string) bool {
	if n.target.Name != table {
		return false
	}
	if _, ok := n.self.set[relation]; ok {
		return true
	}
	cell, moves := n.status()
	return moves && reactionsNamedState(n.target, relation) == cell.name
}

// reactionsEdge is one way a rule's write can set another off: through a
// cell, and where the other's row is from the first's. An edge a named state
// makes (named) counts as no edge on the row, since the checks of one table
// do not see it.
type reactionsEdge struct {
	from, to int
	cell     reactionsCell
	step     reactionsStep
	named    bool
}

// way is an edge's step as a component's kind reads it.
func (e reactionsEdge) way() reactionsStep {
	if e.named {
		return stepAcross
	}
	return e.step
}

// reactionsGraph is every rule of a schema's tables, by table name and then
// number, and the edges from each.
type reactionsGraph struct {
	schema *ir.Schema
	nodes  []reactionsNode
	edges  [][]reactionsEdge
}

// checkReactionsCircles refuses the rules of schema's tables that can set one
// another off for ever across tables or rows, one error for each circle, on
// the first of its tables by name, with the rules outside it that keep it
// going, where its own rules alone would end. It runs once every table's own
// checks hold, which resolve the tables, relations and states the rules name.
func (checks *behaviorChecks) checkReactionsCircles(r *Result) {
	graph := checks.reactionsGraphOf()
	for _, ring := range graph.rings() {
		first := graph.nodes[ring.edges[0].from]
		across, apart := false, false
		for _, edge := range ring.edges {
			across = across || graph.nodes[edge.to].table != first.table
			apart = apart || edge.step != stepHere
		}
		name := func(rule int) string {
			node := graph.nodes[rule]
			if across || node.table != first.table {
				return fmt.Sprintf("%s rule %d", node.table.Name, node.self.n)
			}
			return fmt.Sprintf("rule %d", node.self.n)
		}
		names := make([]string, 0, len(ring.edges)+1)
		for _, at := range append(slices.Clone(ring.edges), ring.edges[0]) {
			names = append(names, name(at.from))
		}
		how := "its rules on the instance itself can set one another off for ever"
		switch {
		case across:
			how = "its rules and other tables' can set one another off for ever"
		case apart:
			how = "its rules can set one another off from row to row for ever"
		}
		kept := ""
		if len(ring.others) > 0 {
			others := make([]string, len(ring.others))
			for i, rule := range ring.others {
				others[i] = name(rule)
			}
			cells := make([]string, len(ring.cells))
			for i, cell := range ring.cells {
				cells[i] = cell.table + "." + cell.name
			}
			keep := "keeps"
			if len(others) > 1 {
				keep = "keep"
			}
			kept = fmt.Sprintf("; these alone would end, but %s %s %s changing", strings.Join(others, " and "), keep, strings.Join(cells, " and "))
		}
		r.errorf(first.table.Owner, "type %s: behavior %s config: %s: %s%s", first.table.Name, reactionsBehavior, how, strings.Join(names, ", "), kept)
	}
}

// reactionsGraphOf reads the rules of schema's tables and the edges between
// them.
func (checks *behaviorChecks) reactionsGraphOf() *reactionsGraph {
	schema := checks.schema
	g := &reactionsGraph{schema: schema}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.Role != ir.RoleDBTable {
			continue
		}
		for _, use := range td.ImplementsBehaviors() {
			if use.Name != reactionsBehavior {
				continue
			}
			config, read := behaviorconfig.Read[reactionsConfig](use)
			if !read {
				continue
			}
			for i, rule := range config.Rules {
				if node, ok := checks.reactionsNodeOf(td, config.Status, i+1, rule); ok {
					g.nodes = append(g.nodes, node)
				}
			}
		}
	}
	for i := range g.nodes {
		node := &g.nodes[i]
		switch then := node.rule.Then; {
		case then.Link != nil:
			node.step = g.along(node.table.Name, *then.Link, node.target.Name, "up")
		case then.Each != nil:
			node.step = g.along(then.Each.Schema, then.Each.Link, node.table.Name, "down")
		}
		if terminal, _ := node.terminal(); terminal != nil {
			node.up = g.along(terminal.Schema, terminal.Link, node.table.Name, "up")
		}
	}
	g.edges = make([][]reactionsEdge, len(g.nodes))
	for from := range g.nodes {
		for to := range g.nodes {
			g.edges[from] = append(g.edges[from], g.between(from, to)...)
		}
	}
	return g
}

// reactionsNodeOf reads rule n of td, and reports false for one whose
// target the schema does not hold.
func (checks *behaviorChecks) reactionsNodeOf(td *ir.TypeDef, status *string, n int, rule reactionsRule) (reactionsNode, bool) {
	schema := checks.schema
	own := reactionsStatusUse(td, status)
	onStatus := false
	named := ""
	if changes := rule.When.Changes; changes != nil {
		use := reactionsStatusField(td, changes.Field)
		onStatus = use != nil && own != nil && use.UseID() == own.UseID()
		named = reactionsNamedState(td, changes.Field)
	}
	node := reactionsNode{
		table:  td,
		rule:   rule,
		self:   reactionsSelfOf(n, rule, onStatus, checks.reactionsChangesOwn(td, rule.When.Changes)),
		named:  named,
		target: td,
		flow:   own,
	}
	switch then := rule.Then; {
	case then.Link != nil:
		node.target, _ = reactionsLinkTarget(schema, td, *then.Link)
	case then.Each != nil:
		node.target = schema.Types[then.Each.Schema]
	}
	if node.target == nil {
		return node, false
	}
	if node.target != td || rule.Then.Link != nil {
		node.flow = reactionsStatusUse(node.target, nil)
	}
	return node, true
}

// along is the step along relation of table, which points at target: up or
// down a table's relation to itself that no rule sets, or across.
func (g *reactionsGraph) along(table, relation, target, way string) reactionsStep {
	if table != target || slices.ContainsFunc(g.nodes, func(node reactionsNode) bool { return node.sets(table, relation) }) {
		return stepAcross
	}
	return reactionsStep(table + "." + relation + " " + way)
}

// between are the ways what rule from does can set rule to off. A move sets
// off the rules that hear the status, into the state they name, and those
// that hear the named state beside it (#817); a set, those that hear the
// field (reactionsSetFires). A terminal rule is set off by a move of a
// linking row to a state that counts. An anyTerminal one is, too, by the
// link set to point at a row, and an allTerminal one by any field of the
// linking row set, since each write of one runs it, and by a move that sets
// the link as its named state, which the row it pointed at hears.
func (g *reactionsGraph) between(from, to int) []reactionsEdge {
	a, b := &g.nodes[from], &g.nodes[to]
	var out []reactionsEdge
	add := func(cell reactionsCell, step reactionsStep, named bool) {
		out = append(out, reactionsEdge{from, to, cell, step, named})
	}
	status, moves := a.status()
	terminal, all := b.terminal()
	if terminal == nil {
		if a.target != b.table {
			return nil
		}
		if moves && reactionsMoveFires(a.self, b.self) {
			add(status, a.step, false)
		}
		if moves && b.named == status.name {
			add(status, a.step, true)
		}
		if b.named == "" && reactionsSetFires(a.self, b.self) {
			cell, _ := b.heard()
			add(cell, a.step, false)
		}
		return out
	}
	if a.target.Name != terminal.Schema {
		return nil
	}
	step := a.step.then(b.up)
	if moves && (reactionsCounts(*a.flow, a.self.transition, terminal.Outcomes) ||
		all && reactionsNamedState(a.target, terminal.Link) == status.name) {
		add(status, step, false)
	}
	for _, field := range slices.Sorted(maps.Keys(a.self.set)) {
		literal, known := reactionsLiteralOf(a.self.set[field])
		if all || field == terminal.Link && (!known || string(literal) != "null") {
			add(reactionsCell{table: a.target.Name, name: field}, step, false)
		}
	}
	return out
}

// reactionsCounts reports whether a state of a Workflow has an outcome
// a terminal rule counts, as superschematic_rules_behaviors::workflow's
// state_outcome gives it: a terminal state the one outcomes names, or
// success, and any other the one finished names (D113), or none.
func reactionsCounts(workflow ir.BehaviorRef, state string, counted []string) bool {
	flow := reactionsFlowOf(workflow)
	if flow == nil {
		return true
	}
	leaves := slices.ContainsFunc(flow.Transitions, func(edge behaviorconfig.WorkflowTransitionsItem) bool {
		return edge.From == state
	})
	outcome := flow.Finished[state]
	if !leaves {
		if outcome = flow.Outcomes[state]; outcome == "" {
			outcome = "success"
		}
	}
	return outcome != "" && (counted == nil || slices.Contains(counted, outcome))
}

// reactionsFieldRead is the field a set's { field } reads, or "".
func reactionsFieldRead(raw json.RawMessage) string {
	var value struct {
		Field string `json:"field"`
	}
	if _, literal := reactionsLiteralOf(raw); literal || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value.Field
}

// reactionsNextBy is the field a set's { next } orders rows by, or "".
func reactionsNextBy(raw json.RawMessage) string {
	var value struct {
		Next reactionsNext `json:"next"`
	}
	if _, literal := reactionsLiteralOf(raw); literal || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value.Next.By
}

// reactionsRing is a circle that cannot be shown to end. Where its own rules
// alone would, cells are those of it that would end, and others the live
// rules outside it that keep them changing.
type reactionsRing struct {
	edges  []reactionsEdge
	cells  []reactionsCell
	others []int
}

// rings are the circles that cannot be shown to end, one of each component
// that holds one.
func (g *reactionsGraph) rings() []reactionsRing {
	ended := map[reactionsCell]bool{}
	var out []reactionsRing
	twoWay := func(way reactionsStep) bool { return way == stepAcross }
	left := g.left(ended, twoWay, false)
	for _, rules := range left {
		out = append(out, g.ring(rules, slices.Concat(left...), ended, twoWay, false))
	}
	// Each component that goes one way is judged by itself, with the rules it
	// sets off.
	oneWay := func(way reactionsStep) bool { return way != stepHere && way != stepAcross }
	for _, rules := range g.components(ended) {
		if !oneWay(g.way(rules, ended)) {
			continue
		}
		alone := maps.Clone(ended)
		left := g.left(alone, oneWay, true, rules...)
		for _, rest := range left {
			out = append(out, g.ring(rest, slices.Concat(left...), alone, oneWay, true))
		}
	}
	slices.SortStableFunc(out, func(a, b reactionsRing) int { return a.edges[0].from - b.edges[0].from })
	return out
}

// left drops the cells that end, adding them to ended, and returns the
// components of the kind that are left with a circle, of all the rules or of
// those within.
func (g *reactionsGraph) left(ended map[reactionsCell]bool, kind func(reactionsStep) bool, carried bool, within ...int) [][]int {
	for {
		var found [][]int
		var live []int
		for _, rules := range g.components(ended) {
			if kind(g.way(rules, ended)) && (within == nil || slices.Contains(within, rules[0])) {
				found = append(found, rules)
				live = append(live, rules...)
			}
		}
		endings := g.endings(g.reached(live, ended), ended, carried)
		if len(endings) == 0 {
			return found
		}
		for _, cell := range endings {
			ended[cell] = true
		}
	}
}

// open are the edges from a rule that may be used without end: none through a
// cell that ended, and none from a rule whose move is through one.
func (g *reactionsGraph) open(from int, ended map[reactionsCell]bool) []reactionsEdge {
	if g.spent(from, ended) {
		return nil
	}
	var out []reactionsEdge
	for _, edge := range g.edges[from] {
		if !ended[edge.cell] {
			out = append(out, edge)
		}
	}
	return out
}

// spent reports whether a rule moves its target through a status that ended,
// so that it acts finitely often.
func (g *reactionsGraph) spent(rule int, ended map[reactionsCell]bool) bool {
	cell, moves := g.nodes[rule].status()
	return moves && ended[cell]
}

// endings are the cells the live rules write that change finitely often,
// whatever order the rules run in:
//
//   - a status whose Workflow's transitions, among the states they move it
//     to, lead nowhere twice: a move into the state a row is in writes
//     nothing;
//   - a field they all set to one literal: setting it again writes nothing;
//   - a relation they only ever hand on to the { next } row (handedOn);
//   - the cells of a mirror (mirrors);
//   - where carried says so, for a component that goes one way, a field they
//     only ever set to a { field } whose change they heard, when that field
//     ends or is only carried so itself: on a tree each row is passed once,
//     and where the data goes round, one value comes back as it was.
func (g *reactionsGraph) endings(live []int, ended map[reactionsCell]bool, carried bool) []reactionsCell {
	writers := map[reactionsCell][]int{}
	for _, rule := range live {
		if g.spent(rule, ended) {
			continue
		}
		node := &g.nodes[rule]
		if cell, moves := node.status(); moves && !ended[cell] {
			writers[cell] = append(writers[cell], rule)
		}
		for _, field := range slices.Sorted(maps.Keys(node.self.set)) {
			cell := reactionsCell{table: node.target.Name, name: field}
			if !ended[cell] {
				writers[cell] = append(writers[cell], rule)
			}
		}
	}
	found := map[reactionsCell]bool{}
	for cell, rules := range writers {
		if cell.status && g.statusEnds(rules) || !cell.status && (g.oneLiteral(cell, rules) || g.handedOn(cell, rules, writers)) {
			found[cell] = true
		}
	}
	for cell := range writers {
		for _, mirrored := range g.mirrors(cell, writers) {
			found[mirrored] = true
		}
	}
	if carried {
		left := map[reactionsCell]bool{}
		for cell, rules := range writers {
			left[cell] = !cell.status && !slices.ContainsFunc(rules, func(rule int) bool {
				changes := g.nodes[rule].rule.When.Changes
				return changes == nil || reactionsFieldRead(g.nodes[rule].self.set[cell.name]) != changes.Field
			})
		}
		for dropped := true; dropped; {
			dropped = false
			for cell, holds := range left {
				if holds && slices.ContainsFunc(writers[cell], func(rule int) bool {
					from, known := g.nodes[rule].heard()
					return known && writers[from] != nil && !found[from] && !left[from]
				}) {
					left[cell], dropped = false, true
				}
			}
		}
		for cell, holds := range left {
			if holds {
				found[cell] = true
			}
		}
	}
	return slices.Collect(maps.Keys(found))
}

// statusEnds reports whether the transitions of the Workflow the rules move,
// among the states they move it to, have no cycle.
func (g *reactionsGraph) statusEnds(rules []int) bool {
	flow := reactionsFlowOf(*g.nodes[rules[0]].flow)
	if flow == nil {
		return false
	}
	states := map[string]bool{}
	for _, rule := range rules {
		states[g.nodes[rule].self.transition] = true
	}
	var moves [][2]string
	for _, edge := range flow.Transitions {
		if edge.From != edge.To && states[edge.From] && states[edge.To] {
			moves = append(moves, [2]string{edge.From, edge.To})
		}
	}
	return len(reactionsCycle(moves)) == 0
}

// oneLiteral reports whether every one of the rules sets a field to one and
// the same literal, null among them.
func (g *reactionsGraph) oneLiteral(cell reactionsCell, rules []int) bool {
	first, known := reactionsLiteralOf(g.nodes[rules[0]].self.set[cell.name])
	return known && !slices.ContainsFunc(rules, func(rule int) bool {
		literal, known := reactionsLiteralOf(g.nodes[rule].self.set[cell.name])
		return !known || !reactionsJSONEqual(first, literal)
	})
}

// handedOn reports whether every one of the rules sets a relation to the
// { next } of one by, or to null, and nothing the rules do changes that by on
// the table the relation points at: no live rule writes it, and it is no field
// worked out from others (reactionsWorkedOut), which a rule may write. The
// relation then changes finitely often. next gives a row that comes after the
// one pointed at by by and then by key, which orders every row that holds a
// by, whatever its within: within only says which rows of that order to skip,
// so it may differ from rule to rule and may change. What is not live writes
// by finitely often, so from some point on the order is fixed, and no rule
// makes a row, nor any behavior in answer to a rule's write, so it has an end.
// From there each set moves the relation on in it, or to null, which next
// leaves null. With two bys, or one that changes, a row passed may come next
// again.
func (g *reactionsGraph) handedOn(cell reactionsCell, rules []int, writers map[reactionsCell][]int) bool {
	var order reactionsCell
	for _, rule := range rules {
		node := &g.nodes[rule]
		raw := node.self.set[cell.name]
		if literal, known := reactionsLiteralOf(raw); known && string(literal) == "null" {
			continue
		}
		relation := fieldNamedIn(node.target, cell.name)
		by := reactionsNextBy(raw)
		if relation == nil || by == "" || order.name != "" && by != order.name {
			return false
		}
		order = reactionsCell{table: relation.TypeRef.Name, name: by}
	}
	return order.name != "" && len(writers[order]) == 0 && !reactionsWorkedOut(g.schema.Types[order.table], order.name)
}

// reactionsWorkedOut reports whether an own field of td is one its Formulas
// or Derived works out from other fields, and so changes as they do. Whether a
// rule writes one of those is not asked: they may be other rows', through a
// path or a set.
func reactionsWorkedOut(td *ir.TypeDef, name string) bool {
	return slices.ContainsFunc(td.ImplementsBehaviors(), func(use ir.BehaviorRef) bool {
		var config struct {
			Fields map[string]json.RawMessage `json:"fields"`
		}
		return (use.Name == formulasBehavior || use.Name == derivedBehavior) && json.Unmarshal(use.Config, &config) == nil && config.Fields[name] != nil
	})
}

// mirrors are the cells of the mirror center is the middle of, or none: a
// field of a row and its copies on the rows that point at it, each kept as
// the other is. Every rule that writes the center copies a field of a linking
// row, when it changes, to the row one relation points at, which no live rule
// sets; and every rule that writes such a copy is an each over that relation,
// for every row, that copies the center when it changes. A change of the
// center leaves every copy as it is, in one command, so whichever copy is
// heard next says the same and writes nothing. (A rule with each that goes on
// over several commands, past 200 rows, is counted as one, and a field kept
// the same with itself, up and down a relation of a table to itself, is not
// counted.)
func (g *reactionsGraph) mirrors(center reactionsCell, writers map[reactionsCell][]int) []reactionsCell {
	if center.status {
		return nil
	}
	relations := map[reactionsCell]string{}
	for _, rule := range writers[center] {
		node := &g.nodes[rule]
		copied := node.copies(center.name)
		if node.rule.Then.Link == nil || copied == "" {
			return nil
		}
		from := reactionsCell{table: node.table.Name, name: copied}
		relation, known := relations[from]
		if from == center || known && relation != *node.rule.Then.Link {
			return nil
		}
		relations[from] = *node.rule.Then.Link
	}
	out := []reactionsCell{center}
	for _, from := range slices.SortedFunc(maps.Keys(relations), reactionsCell.compare) {
		relation := relations[from]
		for _, cell := range slices.SortedFunc(maps.Keys(writers), reactionsCell.compare) {
			if slices.ContainsFunc(writers[cell], func(rule int) bool { return g.nodes[rule].sets(from.table, relation) }) {
				return nil
			}
		}
		for _, rule := range writers[from] {
			node := &g.nodes[rule]
			each := node.rule.Then.Each
			if each == nil || each.Link != relation || behaviorconfig.OrZero(each.Unfinished) || node.table.Name != center.table || node.copies(from.name) != center.name {
				return nil
			}
		}
		if len(writers[from]) > 0 {
			out = append(out, from)
		}
	}
	return out
}

// components are the strongly connected components of the open edges, by
// Tarjan's algorithm, each in the rules' order, and they by their first. One
// rule alone is one.
func (g *reactionsGraph) components(ended map[reactionsCell]bool) [][]int {
	index := make([]int, len(g.nodes))
	low := make([]int, len(g.nodes))
	on := make([]bool, len(g.nodes))
	var stack []int
	var out [][]int
	next := 0
	var visit func(at int)
	visit = func(at int) {
		next++
		index[at], low[at] = next, next
		stack = append(stack, at)
		on[at] = true
		for _, edge := range g.open(at, ended) {
			if index[edge.to] == 0 {
				visit(edge.to)
				low[at] = min(low[at], low[edge.to])
			} else if on[edge.to] {
				low[at] = min(low[at], index[edge.to])
			}
		}
		if low[at] != index[at] {
			return
		}
		start := slices.Index(stack, at)
		rules := slices.Sorted(slices.Values(stack[start:]))
		for _, rule := range rules {
			on[rule] = false
		}
		stack = stack[:start]
		out = append(out, rules)
	}
	for at := range g.nodes {
		if index[at] == 0 {
			visit(at)
		}
	}
	slices.SortFunc(out, func(a, b []int) int { return a[0] - b[0] })
	return out
}

// way is the steps of the open edges between a component's rules together:
// stepHere for one whose edges stay on the row, stepAcross for a two-way one.
func (g *reactionsGraph) way(rules []int, ended map[reactionsCell]bool) reactionsStep {
	way := stepHere
	for _, from := range rules {
		for _, edge := range g.open(from, ended) {
			if slices.Contains(rules, edge.to) {
				way = way.then(edge.way())
			}
		}
	}
	return way
}

// reached are the rules the open edges lead to from some, those among them.
func (g *reactionsGraph) reached(from []int, ended map[reactionsCell]bool) []int {
	seen := make([]bool, len(g.nodes))
	queue := slices.Clone(from)
	for _, rule := range from {
		seen[rule] = true
	}
	for at := 0; at < len(queue); at++ {
		for _, edge := range g.open(queue[at], ended) {
			if !seen[edge.to] {
				seen[edge.to] = true
				queue = append(queue, edge.to)
			}
		}
	}
	return queue
}

// ring is the circle of a component's rules, whose steps together are of the
// kind, to name: the shortest that goes on by its own rules alone, or the
// shortest where each needs another to, from its first rule by table and
// number. going are the rules of every component left, which keep it going
// with those they set off.
func (g *reactionsGraph) ring(rules, going []int, ended map[reactionsCell]bool, kind func(reactionsStep) bool, carried bool) reactionsRing {
	var best reactionsRing
	var members []int
	for _, start := range rules {
		edges := g.ringFrom(start, rules, ended, kind)
		if edges == nil {
			continue
		}
		on := make([]int, len(edges))
		for i, edge := range edges {
			on[i] = edge.from
		}
		cells := g.endsAlone(edges, on, ended, carried)
		goes, alone := len(cells) == 0, len(best.cells) == 0
		if best.edges == nil || goes && !alone || goes == alone && len(edges) < len(best.edges) {
			first := slices.Index(on, slices.Min(on))
			best, members = reactionsRing{edges: slices.Concat(edges[first:], edges[:first]), cells: cells}, on
		}
	}
	if len(best.cells) == 0 {
		return best
	}
	// Every live rule outside it keeps it going together: the last are
	// dropped first, each while the rest do.
	best.others = slices.DeleteFunc(slices.Sorted(slices.Values(g.reached(going, ended))), func(rule int) bool { return slices.Contains(members, rule) })
	for at := len(best.others) - 1; at >= 0; at-- {
		without := slices.Delete(slices.Clone(best.others), at, at+1)
		if len(g.endsAlone(best.edges, slices.Concat(members, without), ended, carried)) == 0 {
			best.others = without
		}
	}
	return best
}

// endsAlone are the cells of a circle that would end if some rules were all
// there are: one an edge of it goes through, or the status a rule of it moves
// its target through.
func (g *reactionsGraph) endsAlone(ring []reactionsEdge, rules []int, ended map[reactionsCell]bool, carried bool) []reactionsCell {
	ended = maps.Clone(ended)
	for {
		endings := g.endings(rules, ended, carried)
		for _, cell := range endings {
			ended[cell] = true
		}
		var out []reactionsCell
		for _, edge := range ring {
			cell := edge.cell
			if status, moves := g.nodes[edge.from].status(); moves && ended[status] {
				cell = status
			}
			if ended[cell] && !slices.Contains(out, cell) {
				out = append(out, cell)
			}
		}
		if len(out) > 0 || len(endings) == 0 {
			return out
		}
	}
}

// ringFrom is the shortest circle through a rule of a component whose steps
// together are of the kind, or nil.
func (g *reactionsGraph) ringFrom(start int, rules []int, ended map[reactionsCell]bool, kind func(reactionsStep) bool) []reactionsEdge {
	type at struct {
		rule int
		way  reactionsStep
	}
	root := at{start, stepHere}
	before := map[at]at{root: root}
	came := map[at]reactionsEdge{}
	queue := []at{root}
	for i := 0; i < len(queue); i++ {
		for _, edge := range g.open(queue[i].rule, ended) {
			next := at{edge.to, queue[i].way.then(edge.way())}
			if _, seen := before[next]; seen || !slices.Contains(rules, edge.to) {
				continue
			}
			before[next], came[next] = queue[i], edge
			queue = append(queue, next)
			if next.rule != start || !kind(next.way) {
				continue
			}
			var ring []reactionsEdge
			for step := next; step != root; step = before[step] {
				ring = append(ring, came[step])
			}
			slices.Reverse(ring)
			return ring
		}
	}
	return nil
}
