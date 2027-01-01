package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// How many random rule systems TestReactionsCirclesEnd makes, and how many
// times it runs each.
const (
	circleSystems = 1500
	circleRuns    = 200
)

// TestReactionsCirclesEnd holds checkReactionsCircles to what rules do: it
// makes small random rule systems (one to three tables, self relations,
// literals, copied fields, keys, next, moves, named states, a guard that
// freezes a field), runs each over a few rows as the change queues do, in the
// order the writes came and in others, and fails on a system the checks take
// that never comes to rest. Self relations hold trees at the start, and no
// rule hears what another behavior works out, which the check says it does
// not judge.
func TestReactionsCirclesEnd(t *testing.T) {
	reg := registry.New(naming.Default())
	var accepted, circles, handed, refused, endless int
	for seed := range uint64(circleSystems) {
		random := rand.New(rand.NewPCG(seed, 1253))
		sys := randomCircles(random, reg)
		r := &Result{}
		newBehaviorChecks(sys.schema).checkReactionsCircles(r)
		graph := newBehaviorChecks(sys.schema).reactionsGraphOf()
		circle, next := false, false
		for _, rules := range graph.components(nil) {
			if graph.way(rules, nil) == stepHere {
				continue
			}
			circle = true
			for _, rule := range rules {
				next = next || slices.ContainsFunc(graph.edges[rule], func(edge reactionsEdge) bool {
					return slices.Contains(rules, edge.to) && !edge.cell.status && reactionsNextBy(graph.nodes[rule].self.set[edge.cell.name]) != ""
				})
			}
		}
		runs := circleRuns
		if len(r.Errors) > 0 || !circle {
			runs /= 8
		}
		ends := true
		for run := 0; run < runs && ends; run++ {
			ends = sys.ends(random, run)
		}
		switch {
		case len(r.Errors) > 0:
			refused++
			if !ends {
				endless++
			}
			continue
		case !ends:
			t.Fatalf("seed %d: the checks take rules that never come to rest\n%s", seed, sys)
		case next:
			handed++
			fallthrough
		case circle:
			circles++
		}
		accepted++
	}
	t.Logf("%d taken, %d of them with a circle through other rows, %d of those with a next in it; %d refused, %d of them seen to run on", accepted, circles, handed, refused, endless)
	if accepted < circleSystems/4 || circles < circleSystems/10 || handed < circleSystems/20 || endless < circleSystems/50 {
		t.Errorf("%d systems were taken, %d of them with a circle and %d with a next in it, and %d refused ones ran on: too few to hold the check to anything", accepted, circles, handed, endless)
	}
}

// circleRare is where TestReactionsCirclesRunOn looks for a run that does not
// end, for the systems where few do not.
var circleRare = map[string]uint64{
	"a value kept the same along two relations at once": 2000,
	"a value kept the same by rows that change sides":   65000,
}

// circleTableOf is a table with two states that lead to one another, and its
// rules.
func circleTableOf(name string, relations map[string]string, rules ...string) *circleTable {
	out := &circleTable{
		name: name, relations: relations, states: []string{"p", "q"}, moves: [][2]string{{"p", "q"}, {"q", "p"}},
		outcomes: map[string]string{}, finished: map[string]string{},
	}
	for _, rule := range rules {
		out.rules = append(out.rules, json.RawMessage(rule))
	}
	return out
}

// circleFinished gives a table's state q an outcome.
func circleFinished(table *circleTable) *circleTable {
	table.finished["q"] = "success"
	return table
}

// TestReactionsCirclesRunOn: systems that run on for ever, each refused for
// the circle that keeps it going, and seen to run on by the run
// TestReactionsCirclesEnd trusts. A circle that would end by itself names the
// rules outside it that keep it going.
func TestReactionsCirclesRunOn(t *testing.T) {
	table, finished := circleTableOf, circleFinished
	named := func(table *circleTable) *circleTable {
		table.kinds = map[string]bool{"p": true, "q": true}
		return table
	}
	for _, tc := range []struct {
		name   string
		tables []*circleTable
		want   string
	}{
		{"a field each sets to another's", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"x":{"field":"x"}}}}`),
			table("B", map[string]string{"toA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"toA","set":{"x":{"field":"y"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1"},
		{"moves that follow and turn back", []*circleTable{
			table("A", map[string]string{"toB": "B"}, `{"when":{"enters":"p"},"then":{"link":"toB","transition":"p"}}`, `{"when":{"enters":"q"},"then":{"link":"toB","transition":"q"}}`),
			table("B", map[string]string{"toA": "A"}, `{"when":{"enters":"p"},"then":{"link":"toA","transition":"q"}}`, `{"when":{"enters":"q"},"then":{"link":"toA","transition":"p"}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 2, B rule 2, A rule 1"},
		// Each pair alone ends, in its one state: together they pass two
		// states round.
		{"two mirrors that reset each other", []*circleTable{
			table("A", map[string]string{"toB": "B"}, `{"when":{"enters":"p"},"then":{"link":"toB","transition":"p"}}`, `{"when":{"enters":"q"},"then":{"link":"toB","transition":"q"}}`),
			table("B", map[string]string{"toA": "A"}, `{"when":{"enters":"p"},"then":{"link":"toA","transition":"p"}}`, `{"when":{"enters":"q"},"then":{"link":"toA","transition":"q"}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1; these alone would end, but A rule 2 and B rule 2 keep B.status and A.status changing\n" +
			"type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 2, B rule 2, A rule 2; these alone would end, but A rule 1 and B rule 1 keep B.status and A.status changing"},
		{"a value carried round three fields", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"x":{"field":"x"}}}}`, `{"when":{"changes":{"field":"y"}},"then":{"set":{"x":{"field":"y"}}}}`),
			table("B", map[string]string{"toA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"toA","set":{"y":{"field":"x"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 2, A rule 1"},
		{"moves heard by the named state", []*circleTable{
			named(table("A", nil, `{"when":{"changes":{"field":"kind"}},"then":{"transition":"q"}}`, `{"when":{"enters":"q"},"then":{"transition":"p"}}`)),
		}, "type A: behavior Reactions config: its rules on the instance itself can set one another off for ever: rule 1, rule 2, rule 1"},
		{"a value kept the same through two relations", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"x":{"field":"x"}}}}`),
			table("B", map[string]string{"toA": "A", "atA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"atA","set":{"x":{"field":"x"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1"},
		{"a value kept the same along two relations at once", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"atA"},"set":{"x":{"field":"x"}}}}`),
			table("B", map[string]string{"toA": "A", "atA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"toA","set":{"x":{"field":"x"}}}}`, `{"when":{"changes":{"field":"x"}},"then":{"link":"atA","set":{"x":{"field":"x"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1"},
		{"a value kept the same by rows that change sides", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"x":{"field":"x"}}}}`),
			table("B", map[string]string{"toA": "A", "atA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"set":{"toA":{"field":"atA"},"atA":{"field":"toA"}}}}`, `{"when":{"changes":{"field":"x"}},"then":{"link":"toA","set":{"x":{"field":"x"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 2, A rule 1; these alone would end, but B rule 1 keeps B.x and A.x changing"},
		{"a value copied up one tree and down another", []*circleTable{
			table("A", map[string]string{"up": "A", "over": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"up","set":{"x":{"field":"x"}}}}`, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"A","link":"over"},"set":{"x":{"field":"x"}}}}`),
		}, "type A: behavior Reactions config: its rules can set one another off from row to row for ever: rule 1, rule 2, rule 1"},
		{"a row two others hand to each other", []*circleTable{
			table("A", nil, `{"when":{"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"field":"atA"},"atA":{"field":"toA"}}}}`),
			finished(table("B", map[string]string{"toA": "A", "atA": "A"})),
		}, "type A: behavior Reactions config: its rules can set one another off from row to row for ever: rule 1, rule 1"},
		{"a field read from whichever row changed", []*circleTable{
			table("A", nil, `{"when":{"allTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"each":{"schema":"B","link":"toA"},"set":{"y":{"field":"x"}}}}`),
			finished(table("B", map[string]string{"toA": "A"})),
		}, "type A: behavior Reactions config: its rules can set one another off from row to row for ever: rule 1, rule 1"},
		{"a finished state entered again", []*circleTable{
			table("A", map[string]string{"toB": "B"}, `{"when":{"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"link":"toB","transition":"q"}}`),
			finished(table("B", map[string]string{"toA": "A"}, `{"when":{"enters":"q"},"then":{"transition":"p"}}`)),
		}, "type A: behavior Reactions config: its rules can set one another off from row to row for ever: rule 1, rule 1; these alone would end, but B rule 1 keeps B.status changing"},
		{"a move and a set as one step", []*circleTable{
			table("A", nil, `{"when":{"changes":{"field":"x"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"x":{"field":"x"}}}}`, `{"when":{"enters":"q"},"then":{"transition":"p"}}`),
			table("B", map[string]string{"toA": "A"}, `{"when":{"changes":{"field":"x"}},"then":{"link":"toA","transition":"q","set":{"x":{"field":"y"}}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1; these alone would end, but A rule 2 keeps A.status changing"},
		// A row is put first as another comes to it, and last as it goes, so
		// one it passed follows it again.
		{"a next by a field two rules write", []*circleTable{
			table("A", nil, `{"when":{"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"set":{"x":"a"}}}`,
				`{"when":{"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"next":{"by":"x","within":"y"}}}}}`,
				`{"when":{"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}},"then":{"set":{"x":"b"}}}`),
			finished(table("B", map[string]string{"toA": "A"})),
		}, "type A: behavior Reactions config: its rules can set one another off from row to row for ever: rule 2, rule 2; these alone would end, but rule 1 and rule 3 keep B.toA changing"},
		// So is a row whose order Formulas works out from the field written,
		// though no rule writes the order.
		{"a next by a formula of a field two rules write", []*circleTable{
			func() *circleTable {
				ranked := table("A", map[string]string{"atB": "B"},
					`{"when":{"changes":{"field":"x","to":"a"}},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"next":{"by":"y","within":"atB"}}}}}`,
					`{"when":{"changes":{"field":"x","to":"a"}},"then":{"set":{"x":"b"}}}`)
				ranked.formulas = map[string]string{"y": "x"}
				return ranked
			}(),
			table("B", map[string]string{"toA": "A"}, `{"when":{"changes":{"field":"toA"}},"then":{"link":"toA","set":{"x":"a"}}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1; these alone would end, but A rule 2 keeps A.x changing"},
		// A row in p or q is followed by x, and one in r or s by y.
		{"a next by two fields in turn", []*circleTable{
			func() *circleTable {
				four := table("A", map[string]string{"atB": "B"},
					`{"when":{"enters":"q"},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"next":{"by":"x","within":"atB"}}}}}`, `{"when":{"enters":"q"},"then":{"transition":"p"}}`,
					`{"when":{"enters":"s"},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"next":{"by":"y","within":"atB"}}}}}`, `{"when":{"enters":"s"},"then":{"transition":"r"}}`)
				four.states, four.moves = []string{"p", "q", "r", "s"}, [][2]string{{"p", "q"}, {"q", "p"}, {"r", "s"}, {"s", "r"}}
				return four
			}(),
			table("B", map[string]string{"toA": "A"}, `{"when":{"changes":{"field":"toA"}},"then":{"link":"toA","transition":"q"}}`, `{"when":{"changes":{"field":"toA"}},"then":{"link":"toA","transition":"s"}}`),
		}, "type A: behavior Reactions config: its rules and other tables' can set one another off for ever: A rule 1, B rule 1, A rule 1; these alone would end, but A rule 2 and A rule 3 keep B.toA and A.status changing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := circleSystemOf(tc.tables...)
			r := &Result{}
			newBehaviorChecks(sys.schema).checkReactionsCircles(r)
			var got []string
			for _, one := range r.Errors {
				got = append(got, one.Msg)
			}
			if strings.Join(got, "\n") != tc.want {
				t.Errorf("errors = %s, want %s", strings.Join(got, "\n"), tc.want)
			}
			for seed := circleRare[tc.name]; seed < circleRare[tc.name]+2000; seed++ {
				if !sys.ends(rand.New(rand.NewPCG(seed, 1253)), int(seed)) {
					return
				}
			}
			t.Error("no run of it runs on for ever")
		})
	}
}

// TestReactionsCirclesHandOn: rules that hand rows on to the next row, and
// hear them come, load where the order next reads stays as it is, and come to
// rest in every run.
func TestReactionsCirclesHandOn(t *testing.T) {
	const came = `{"when":{"changes":{"field":"toA"}},"then":{"link":"toA","transition":"p"}}`
	next := func(when, field, within string) string {
		return `{"when":{` + when + `},"then":{"each":{"schema":"B","link":"toA"},"set":{"toA":{"next":{"by":"` + field + `","within":"` + within + `"}}}}}`
	}
	arrives := `"anyTerminal":{"schema":"B","link":"toA","outcomes":["success"]}`
	for _, tc := range []struct {
		name   string
		tables []*circleTable
	}{
		{"unfinished rows handed on, to a row that opens again", []*circleTable{
			circleTableOf("A", nil,
				`{"when":{"enters":"q"},"then":{"each":{"schema":"B","link":"toA","unfinished":true},"set":{"toA":{"next":{"by":"x","within":"y"}}}}}`,
				`{"when":{"allTerminal":{"schema":"B","link":"toA"}},"then":{"transition":"q"}}`),
			circleFinished(circleTableOf("B", map[string]string{"toA": "A"}, came)),
		}},
		{"two withins, one of them written, and null", []*circleTable{
			circleTableOf("A", map[string]string{"atB": "B"}, next(arrives, "x", "y"), next(`"enters":"p"`, "x", "atB"), `{"when":{`+arrives+`},"then":{"set":{"y":{"field":"y"}}}}`),
			circleFinished(circleTableOf("B", map[string]string{"toA": "A"}, came, `{"when":{"changes":{"field":"y"}},"then":{"set":{"toA":null}}}`)),
		}},
		{"a by every rule gives one literal", []*circleTable{
			circleTableOf("A", nil, next(arrives, "x", "y"), `{"when":{`+arrives+`},"then":{"set":{"x":"b"}}}`),
			circleFinished(circleTableOf("B", map[string]string{"toA": "A"}, came)),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := circleSystemOf(tc.tables...)
			r := &Result{}
			newBehaviorChecks(sys.schema).checkReactionsCircles(r)
			for _, one := range r.Errors {
				t.Error(one.Msg)
			}
			for seed := range uint64(5000) {
				if !sys.ends(rand.New(rand.NewPCG(seed, 1253)), int(seed)) {
					t.Fatalf("seed %d runs on for ever", seed)
				}
			}
		})
	}
}

// TestReactionsCirclesLeaveNamedState (#817): a move sets the row's named
// state, so a row that moves leaves the one it pointed at, whose allTerminal
// rule hears it whatever state it moves to.
func TestReactionsCirclesLeaveNamedState(t *testing.T) {
	sys := circleSystemOf(&circleTable{
		name: "A", states: []string{"p", "q"}, moves: [][2]string{{"p", "q"}, {"q", "p"}}, kinds: map[string]bool{},
		rules: []any{json.RawMessage(`{"when":{"changes":{"field":"x"}},"then":{"transition":"p"}}`)},
	})
	kind := sys.schema.Types["Kind"]
	kind.Behaviors = []ir.BehaviorRef{{Name: reactionsBehavior, Implements: true, Config: json.RawMessage(
		`{"rules":[{"when":{"allTerminal":{"schema":"A","link":"kind"}},"then":{"each":{"schema":"A","link":"kind"},"set":{"x":{"field":"y"}}}}]}`)}}
	graph := newBehaviorChecks(sys.schema).reactionsGraphOf()
	status := reactionsCell{table: "A", name: "status", status: true}
	if !slices.ContainsFunc(graph.edges[0], func(edge reactionsEdge) bool { return edge.to == 1 && edge.cell == status }) {
		t.Errorf("edges of A's rule = %v, want one to Kind's through A's status", graph.edges[0])
	}
}

// circleSystem is a schema of rules and the tables a run reads.
type circleSystem struct {
	schema *ir.Schema
	tables []*circleTable
}

// circleTable is a table of a circleSystem: two string fields, x and y, its
// relations, its Workflow and its rules.
type circleTable struct {
	name      string
	relations map[string]string
	states    []string
	moves     [][2]string
	outcomes  map[string]string // of a terminal state; success for the rest
	finished  map[string]string
	kinds     map[string]bool   // the states with a named state (#817), its relation kind; nil for none
	frozen    [2]string         // a state, and the field a guard freezes in it
	formulas  map[string]string // the fields Formulas works out, each as the value of another
	rules     []any

	td     *ir.TypeDef
	fields []string // status, x, y and the relations, as a circleRow holds them
	ran    []circleRule
}

// circleRow is a row: each field's value by its place in fields, 0 for null.
// A literal and a state are their letter, a named state its state's capital,
// and a relation the row it points at, rowsFrom and up.
type circleRow [10]byte

const rowsFrom = 128

// circleRule is a rule as a run reads it, a field by its place, -1 or 0 for
// what the rule does not have.
type circleRule struct {
	enters     byte
	changes    int
	to, from   byte
	all, any   bool
	table, via int // the linking table, and its relation
	counts     string
	move       byte
	sets       []circleSet
	link       int
	each, over int // the table whose rows it sets, and their relation
	unfinished string
}

// circleSet is a field a rule sets: to value, to the field read of the row
// heard, to its key, or to the row that follows the one it points at by the
// field by, among those one field within holds.
type circleSet struct {
	field, read int
	value       byte
	key, next   bool
	by, within  int
}

func (s *circleSystem) String() string {
	var out strings.Builder
	for _, table := range s.tables {
		for _, use := range table.td.Behaviors[1:] {
			fmt.Fprintf(&out, "%s: relations %v, %s, frozen %v\n", table.name, table.relations, use.Config, table.frozen)
		}
		for i, rule := range table.rules {
			data, _ := json.Marshal(rule)
			fmt.Fprintf(&out, "  rule %d: %s\n", i+1, data)
		}
	}
	return out.String()
}

// circleSystemOf builds the schema of some tables.
func circleSystemOf(tables ...*circleTable) *circleSystem {
	sys := &circleSystem{schema: ir.NewSchema("rules-db", ir.SchemaKindDB), tables: tables}
	key := &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true}
	sys.schema.Types["Kind"] = &ir.TypeDef{Name: "Kind", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{key}}
	for _, table := range tables {
		table.fields = []string{"status", "x", "y"}
		if table.relations == nil {
			table.relations = map[string]string{}
		}
		if table.kinds != nil {
			table.relations["kind"] = "Kind"
		}
		table.fields = append(table.fields, slices.Sorted(maps.Keys(table.relations))...)
		fields := []*ir.FieldDef{key}
		for _, field := range table.fields[1:] {
			def := &ir.FieldDef{Name: field, TypeRef: ir.TypeRef{Name: "string"}}
			if target := table.relations[field]; target != "" {
				def.TypeRef.Name, def.Relation = target, &ir.RelationDef{}
			}
			fields = append(fields, def)
		}
		flow := map[string]any{"states": table.states, "outcomes": table.outcomes, "finished": table.finished}
		transitions := []any{}
		for _, move := range table.moves {
			transitions = append(transitions, map[string]any{"from": move[0], "to": move[1]})
		}
		flow["transitions"] = transitions
		if table.kinds != nil {
			flow["named"] = map[string]any{"field": "kind", "category": "category"}
		}
		config, _ := json.Marshal(flow)
		table.td = &ir.TypeDef{Name: table.name, Role: ir.RoleDBTable, Fields: fields, Behaviors: []ir.BehaviorRef{
			{Name: reactionsBehavior, Implements: true},
			{Name: workflowBehavior, Field: "status", Config: config},
		}}
		if len(table.formulas) > 0 {
			worked := map[string]any{}
			for field, from := range table.formulas {
				worked[field] = map[string]any{"from": []string{from}, "function": "same"}
			}
			config, _ := json.Marshal(map[string]any{"permission": "compute", "fields": worked})
			table.td.Behaviors = append(table.td.Behaviors, ir.BehaviorRef{Name: formulasBehavior, Implements: true, Config: config})
		}
		sys.schema.Types[table.name] = table.td
	}
	for _, table := range tables {
		sys.read(table)
	}
	return sys
}

// read gives a table's Reactions its rules, and the run them.
func (s *circleSystem) read(table *circleTable) {
	raw, _ := json.Marshal(map[string]any{"rules": append([]any{}, table.rules...)})
	table.td.Behaviors[0].Config = raw
	var config reactionsConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		panic(err)
	}
	at := func(name string) int {
		return slices.IndexFunc(s.tables, func(table *circleTable) bool { return table.name == name })
	}
	letter := func(raw json.RawMessage) byte {
		if text, _ := jsonStringValue(raw); text != "" {
			return text[0]
		}
		return 0
	}
	table.ran = nil
	for _, rule := range config.Rules {
		ran := circleRule{changes: -1, link: -1, each: -1}
		heard := table
		if rule.When.Enters != nil {
			ran.enters = (*rule.When.Enters)[0]
		}
		if changes := rule.When.Changes; changes != nil {
			ran.changes, ran.to, ran.from = slices.Index(table.fields, changes.Field), letter(changes.To), letter(changes.From)
		}
		ran.all, ran.any = rule.When.AllTerminal != nil, rule.When.AnyTerminal != nil
		for _, terminal := range []*reactionsTerminal{rule.When.AllTerminal, rule.When.AnyTerminal} {
			if terminal != nil {
				ran.table = at(terminal.Schema)
				heard = s.tables[ran.table]
				ran.via, ran.counts = slices.Index(heard.fields, terminal.Link), heard.counted(terminal.Outcomes)
			}
		}
		target := table
		if rule.Then.Link != nil {
			ran.link = slices.Index(table.fields, *rule.Then.Link)
			target = s.tables[at(table.relations[*rule.Then.Link])]
		}
		if each := rule.Then.Each; each != nil {
			ran.each = at(each.Schema)
			target = s.tables[ran.each]
			ran.over = slices.Index(target.fields, each.Link)
			if behaviorconfig.OrZero(each.Unfinished) {
				ran.unfinished = target.counted(nil)
			}
		}
		if rule.Then.Transition != nil {
			ran.move = (*rule.Then.Transition)[0]
		}
		for field, raw := range rule.Then.Set {
			set := circleSet{field: slices.Index(target.fields, field), read: -1}
			var value struct {
				Field string
				Key   bool
				Next  *reactionsNext
			}
			if literal, known := reactionsLiteralOf(raw); known {
				set.value = letter(literal)
			} else if json.Unmarshal(raw, &value) == nil {
				set.key, set.next = value.Key, value.Next != nil
				if related := at(target.relations[field]); set.next && related >= 0 {
					fields := s.tables[related].fields
					set.by, set.within = slices.Index(fields, value.Next.By), slices.Index(fields, value.Next.Within)
				}
				if value.Field != "" {
					set.read = slices.Index(heard.fields, value.Field)
				}
			}
			ran.sets = append(ran.sets, set)
		}
		table.ran = append(table.ran, ran)
	}
}

// counted are the states of a table with one of some outcomes, any when nil.
func (t *circleTable) counted(outcomes []string) string {
	out := ""
	for _, state := range t.states {
		outcome := t.finished[state]
		if !slices.ContainsFunc(t.moves, func(move [2]string) bool { return move[0] == state }) {
			if outcome = t.outcomes[state]; outcome == "" {
				outcome = "success"
			}
		}
		if outcome != "" && (outcomes == nil || slices.Contains(outcomes, outcome)) {
			out += state
		}
	}
	return out
}

// randomCircles makes a system each of whose tables' own checks hold.
func randomCircles(random *rand.Rand, reg *registry.Registry) *circleSystem {
	one := func(of ...string) string { return of[random.IntN(len(of))] }
	chance := func(percent int) bool { return random.IntN(100) < percent }
	names := []string{"A", "B", "C"}[:1+(random.IntN(10)+5)/7]
	var tables []*circleTable
	for _, name := range names {
		table := &circleTable{
			name: name, relations: map[string]string{}, states: []string{"p", "q", "r"}[:2+random.IntN(2)],
			outcomes: map[string]string{}, finished: map[string]string{},
		}
		if chance(60) || len(names) == 1 {
			table.relations["up"] = name
		}
		for _, other := range names {
			if other != name && chance(60) {
				table.relations["to"+other] = other
			}
			if chance(10) {
				table.relations["at"+other] = other
			}
		}
		for _, from := range table.states {
			left := len(table.moves)
			for _, to := range table.states {
				if from != to && chance(65) {
					table.moves = append(table.moves, [2]string{from, to})
				}
			}
			switch {
			case left == len(table.moves) && chance(50):
				table.outcomes[from] = "failure"
			case left != len(table.moves) && chance(40):
				table.finished[from] = one("success", "failure")
			}
		}
		if chance(12) {
			table.kinds = map[string]bool{}
			for _, state := range table.states {
				table.kinds[state] = chance(70)
			}
		}
		if chance(15) {
			table.frozen = [2]string{one(table.states...), one("x", "y")}
		}
		tables = append(tables, table)
	}
	sys := circleSystemOf(tables...)
	of := func(name string) *circleTable { return tables[slices.Index(names, name)] }
	// down are the tables and relations that point at a table.
	down := func(target string) (out [][2]string) {
		for _, table := range tables {
			for _, relation := range table.fields[3:] {
				if table.relations[relation] == target {
					out = append(out, [2]string{table.name, relation})
				}
			}
		}
		return out
	}
	drop := func(table *circleTable) {
		table.rules = table.rules[:len(table.rules)-1]
		sys.read(table)
	}
	// add keeps a rule its table's own checks take.
	add := func(table *circleTable, when, then map[string]any) bool {
		table.rules = append(table.rules, map[string]any{"when": when, "then": then})
		sys.read(table)
		r := &Result{}
		newBehaviorChecks(sys.schema).checkReactionsConfig(table.td, table.td.Behaviors[0], reg, r)
		if len(r.Errors) > 0 {
			drop(table)
		}
		return len(r.Errors) == 0
	}
	// nextOf is the { next } of a relation to a table.
	nextOf := func(target string) map[string]any {
		by, within := "x", "y"
		if chance(25) {
			by, within = "y", "x"
		}
		if at := slices.Index(names, target); at >= 0 && chance(40) {
			within = one(tables[at].fields[1:]...)
		}
		return map[string]any{"next": map[string]any{"by": by, "within": within}}
	}
	// Pairs of rules that hand something on and back, which chance alone
	// makes seldom: the two sides of a relation, or of two, keep a field or a
	// state the same, or one hands its rows on to the next row, which hears
	// them come.
	for range random.IntN(3) {
		table := tables[random.IntN(len(tables))]
		rows := down(table.name)
		if len(rows) == 0 {
			continue
		}
		row := rows[random.IntN(len(rows))]
		other := of(row[0])
		if chance(35) {
			for range 1 + random.IntN(2) {
				each := map[string]any{"schema": row[0], "link": row[1], "unfinished": chance(30)}
				when := map[string]any{"enters": one(table.states...)}
				if chance(40) {
					when = map[string]any{"changes": map[string]any{"field": one("x", "y")}}
				}
				add(table, when, map[string]any{"each": each, "set": map[string]any{row[1]: nextOf(table.name)}})
			}
			then := map[string]any{"link": row[1], "transition": one(table.states...)}
			if chance(40) {
				then = map[string]any{"link": row[1], "set": map[string]any{one("x", "y"): map[string]any{"field": one("x", "y")}}}
			}
			add(other, map[string]any{"changes": map[string]any{"field": row[1]}}, then)
			if chance(50) {
				add(table, map[string]any{"allTerminal": map[string]any{"schema": row[0], "link": row[1]}}, map[string]any{"transition": one(table.states...)})
			}
			continue
		}
		if back := slices.Collect(maps.Keys(table.relations)); chance(40) {
			slices.Sort(back)
			back = slices.DeleteFunc(back, func(relation string) bool { return table.relations[relation] != other.name })
			for _, state := range table.states {
				if len(back) > 0 && slices.Contains(other.states, state) && chance(80) {
					add(table, map[string]any{"enters": state}, map[string]any{"link": one(back...), "transition": state})
					add(other, map[string]any{"enters": state}, map[string]any{"link": row[1], "transition": state})
				}
			}
			continue
		}
		x, y := one("x", "y"), one("x", "y")
		if chance(80) {
			each := map[string]any{"schema": row[0], "link": row[1]}
			if chance(15) {
				each["unfinished"] = true
			}
			add(table, map[string]any{"changes": map[string]any{"field": x}}, map[string]any{"each": each, "set": map[string]any{y: map[string]any{"field": x}}})
		}
		if chance(80) {
			changes := map[string]any{"field": y}
			if chance(10) {
				changes["to"] = one("a", "b")
			}
			add(other, map[string]any{"changes": changes}, map[string]any{"link": one(row[1], row[1], linkTo(other, table.name, random)), "set": map[string]any{x: map[string]any{"field": y}}})
		}
	}
	wanted := 1 + random.IntN(4)
	for tries := 0; wanted > 0 && tries < 80; tries++ {
		table := tables[random.IntN(len(tables))]
		rows := down(table.name)
		when, then := map[string]any{}, map[string]any{}
		from, changed := table, ""
		switch kind := random.IntN(10); {
		case kind < 3:
			when["enters"] = one(table.states...)
		case kind < 7 || len(rows) == 0:
			changed = one(append([]string{"x", "y"}, table.fields...)...)
			changes := map[string]any{"field": changed}
			values := map[string][]string{"x": {"a", "b"}, "y": {"a", "b"}, "status": table.states}[changed]
			if values != nil && chance(25) {
				changes["to"] = one(values...)
			}
			if values != nil && chance(10) {
				changes["from"] = one(values...)
			}
			when["changes"] = changes
		default:
			row := rows[random.IntN(len(rows))]
			from = of(row[0])
			terminal := map[string]any{"schema": row[0], "link": row[1]}
			form := one("allTerminal", "anyTerminal")
			if form == "anyTerminal" || chance(30) {
				terminal["outcomes"] = []string{one("success", "failure")}
			}
			when[form] = terminal
		}
		target := table
		switch kind := random.IntN(10); {
		case kind < 4 && len(table.fields) > 3:
			link := one(table.fields[3:]...)
			if link == "kind" {
				continue
			}
			target, then["link"] = of(table.relations[link]), link
		case kind < 7 && len(rows) > 0:
			row := rows[random.IntN(len(rows))]
			each := map[string]any{"schema": row[0], "link": row[1]}
			if chance(25) {
				each["unfinished"] = true
			}
			target, then["each"] = of(row[0]), each
		}
		if then["each"] == nil && chance(55) {
			then["transition"] = one(target.states...)
		}
		if then["transition"] == nil || chance(35) {
			set := map[string]any{}
			for range 1 + random.IntN(2) {
				field := one(append([]string{"x", "y", "x", "y"}, target.fields[1:]...)...)
				relation := target.relations[field]
				switch {
				case relation != "" && chance(40):
					set[field] = nextOf(relation)
				case relation == from.name && chance(60):
					set[field] = map[string]any{"key": true}
				case relation != "" && chance(50):
					set[field] = map[string]any{"field": one(from.fields[1:]...)}
				case relation != "" || chance(10):
					set[field] = nil
				case (changed == "x" || changed == "y") && chance(50):
					set[field] = map[string]any{"field": changed}
				case chance(50):
					set[field] = map[string]any{"field": one("x", "y")}
				default:
					set[field] = one("a", "b")
				}
			}
			then["set"] = set
		}
		if !add(table, when, then) {
			continue
		}
		// A rule no other sets off, or that sets none off, makes no circle:
		// most are dropped.
		graph := newBehaviorChecks(sys.schema).reactionsGraphOf()
		newest := slices.IndexFunc(graph.nodes, func(node reactionsNode) bool {
			return node.table == table.td && node.self.n == len(table.rules)
		})
		heard := slices.ContainsFunc(graph.edges, func(edges []reactionsEdge) bool {
			return slices.ContainsFunc(edges, func(edge reactionsEdge) bool { return edge.to == newest })
		})
		if len(graph.nodes) > 1 && !(heard && len(graph.edges[newest]) > 0) && chance(85) {
			drop(table)
			continue
		}
		wanted--
	}
	return sys
}

// linkTo is one of a table's relations to another.
func linkTo(table *circleTable, target string, random *rand.Rand) string {
	relations := slices.DeleteFunc(slices.Clone(table.fields[3:]), func(field string) bool { return table.relations[field] != target })
	return relations[random.IntN(len(relations))]
}

// circleCommand is one command a message of a change queue runs: the row's
// own rules, or the terminal rules of a row it points at, or pointed at,
// through a relation.
type circleCommand struct {
	table, via    int
	row, at       byte
	insert, moved bool // moved: a move in it, whatever state it ends in
	before, after circleRow
}

// entered is the state the write moved the row into, or 0.
func (c *circleCommand) entered() byte {
	if c.insert || c.moved || c.before[0] != c.after[0] {
		return c.after[0]
	}
	return 0
}

// circleRun is the rows of a system, each table's from rowsFrom plus eight
// times its place, and the commands that wait.
type circleRun struct {
	sys   *circleSystem
	count []int
	rows  [3 * 8]circleRow
	queue []circleCommand
	// wrote are the rows a command has written, as they were, and whether
	// each moved.
	wrote []circleWrote
}

type circleWrote struct {
	row   byte
	was   circleRow
	moved bool
}

func (r *circleRun) row(key byte) *circleRow { return &r.rows[key-rowsFrom] }

// keys are the rows of a table.
func (r *circleRun) keys(table int) []byte {
	out := make([]byte, r.count[table])
	for i := range out {
		out[i] = byte(rowsFrom + 8*table + i)
	}
	return out
}

// ends runs a system over a few random rows, from one to three writes, until
// no command waits. It is false when the rows and the queue come back to a
// state they were in, which then comes back for ever, or are at it after
// thousands of commands. A third of the runs take the commands in order, and
// the rest in another, which the state gives, so that a state that comes back
// goes on as it did.
func (s *circleSystem) ends(random *rand.Rand, run int) bool {
	r := &circleRun{sys: s}
	for range s.tables {
		count := 1 + (random.IntN(4)+2)/2
		if random.IntN(8) == 0 {
			count = 7
		}
		r.count = append(r.count, count)
	}
	image := func(table int, key byte) (out circleRow) {
		t := s.tables[table]
		out[0] = t.states[random.IntN(len(t.states))][0]
		out[1], out[2] = "\x00abc"[random.IntN(4)], "\x00abc"[random.IntN(4)]
		for i, field := range t.fields[3:] {
			if field == "kind" {
				continue
			}
			rows := r.keys(slices.IndexFunc(s.tables, func(other *circleTable) bool { return other.name == t.relations[field] }))
			if t.relations[field] == t.name {
				// A relation of a table to itself holds a tree.
				rows = rows[:key&7]
			}
			if at := random.IntN(len(rows)*4 + 1); at > 0 {
				out[3+i] = rows[(at-1)/4]
			}
		}
		t.name817(&out)
		t.settle(&out)
		return out
	}
	for table := range s.tables {
		for _, key := range r.keys(table) {
			*r.row(key) = image(table, key)
		}
	}
	for range 1 + random.IntN(3) {
		table := random.IntN(len(s.tables))
		key := r.keys(table)[random.IntN(r.count[table])]
		r.hear(circleCommand{table: table, row: key, insert: random.IntN(2) == 0, before: image(table, key), after: *r.row(key)})
	}
	seed := random.Uint64()
	seen := map[string]bool{}
	var state []byte
	for range 4000 {
		if len(r.queue) == 0 {
			return true
		}
		state = r.state(state[:0])
		if seen[string(state)] {
			return false
		}
		seen[string(state)] = true
		at := 0
		if run%3 > 0 {
			hash := seed
			for _, b := range state {
				hash = (hash ^ uint64(b)) * 1099511628211
			}
			at = int((hash >> 20) % uint64(len(r.queue)))
			if run%3 == 2 {
				at = len(r.queue) - 1 - at/2
			}
		}
		next := r.queue[at]
		r.queue = slices.Delete(r.queue, at, at+1)
		r.run(next)
	}
	return false
}

// state is the rows and the queue as bytes.
func (r *circleRun) state(out []byte) []byte {
	for _, row := range r.rows {
		out = append(out, row[:]...)
	}
	for _, c := range r.queue {
		flags := byte(0)
		if c.insert {
			flags |= 1
			c.before = circleRow{}
		}
		if c.moved {
			flags |= 2
		}
		out = append(out, c.row, c.at, byte(c.via), flags)
		out = append(append(out, c.before[:]...), c.after[:]...)
	}
	return out
}

// hear queues what a write of a row runs: its table's own rules, and, for
// each relation a terminal rule listens to, those of the rows it points at
// and pointed at.
func (r *circleRun) hear(write circleCommand) {
	r.queue = append(r.queue, write)
	for via := 3; via < len(r.sys.tables[write.table].fields); via++ {
		heard := slices.ContainsFunc(r.sys.tables, func(table *circleTable) bool {
			return slices.ContainsFunc(table.ran, func(rule circleRule) bool {
				return (rule.all || rule.any) && rule.table == write.table && rule.via == via
			})
		})
		if !heard {
			continue
		}
		linked := write
		linked.via = via
		if linked.at = write.after[via]; linked.at != 0 {
			r.queue = append(r.queue, linked)
		}
		if was := write.before[via]; !write.insert && was != 0 && was != linked.at {
			linked.at = was
			r.queue = append(r.queue, linked)
		}
	}
}

// run runs a command, and queues a message for each row it wrote.
func (r *circleRun) run(c circleCommand) {
	r.wrote = r.wrote[:0]
	if c.at == 0 {
		for _, rule := range r.sys.tables[c.table].ran {
			if from, fired := r.own(&c, &rule); fired {
				r.apply(c.row, &rule, from, c.row)
			}
		}
	} else {
		for _, rule := range r.sys.tables[(c.at-rowsFrom)/8].ran {
			if r.linked(&c, &rule) {
				r.apply(c.at, &rule, 0, c.row)
			}
		}
	}
	for _, wrote := range r.wrote {
		r.hear(circleCommand{table: int(wrote.row-rowsFrom) / 8, row: wrote.row, moved: wrote.moved, before: wrote.was, after: *r.row(wrote.row)})
	}
}

// own reports whether a write of the row sets a rule off, and the state the
// row must still be in.
func (r *circleRun) own(c *circleCommand, rule *circleRule) (byte, bool) {
	switch {
	case rule.enters != 0:
		if rule.link >= 0 {
			return 0, c.entered() == rule.enters
		}
		return rule.enters, c.entered() == rule.enters
	case rule.changes >= 0:
		was, now := c.before[rule.changes], c.after[rule.changes]
		if c.insert {
			was = 0
		}
		return 0, was != now && (rule.to == 0 || now == rule.to) && (rule.from == 0 || was == rule.from) && !(c.insert && rule.from != 0) &&
			// On the row itself, one with to acts while the field holds it.
			(rule.to == 0 || rule.link >= 0 || r.row(c.row)[rule.changes] == rule.to)
	}
	return 0, false
}

// linked reports whether a write of a row sets a terminal rule off of the
// one it points at, or pointed at.
func (r *circleRun) linked(c *circleCommand, rule *circleRule) bool {
	if rule.table != c.table || rule.via != c.via {
		return false
	}
	counts := func(state byte) bool { return strings.IndexByte(rule.counts, state) >= 0 }
	switch {
	case rule.all:
		any := false
		for _, key := range r.keys(c.table) {
			if row := r.row(key); row[c.via] == c.at {
				if !counts(row[0]) {
					return false
				}
				any = true
			}
		}
		return any
	case rule.any && c.after[c.via] == c.at:
		if state := c.entered(); state != 0 {
			return counts(state)
		}
		return c.before[c.via] != c.at && counts(c.after[0])
	}
	return false
}

// apply does what a rule does on a row, where it can.
func (r *circleRun) apply(key byte, rule *circleRule, from, heard byte) {
	if from != 0 && r.row(key)[0] != from {
		return
	}
	read := *r.row(heard)
	rows := []byte{key}
	switch {
	case rule.link >= 0:
		if rows[0] = r.row(key)[rule.link]; rows[0] == 0 {
			return
		}
	case rule.each >= 0:
		rows = slices.DeleteFunc(r.keys(rule.each), func(one byte) bool {
			return r.row(one)[rule.over] != key || strings.IndexByte(rule.unfinished, r.row(one)[0]) >= 0
		})
	}
	for _, one := range rows {
		table := r.sys.tables[(one-rowsFrom)/8]
		now := *r.row(one)
		if rule.move != 0 && !slices.ContainsFunc(table.moves, func(move [2]string) bool { return move[0][0] == now[0] && move[1][0] == rule.move }) {
			continue
		}
		next := now
		for _, set := range rule.sets {
			switch {
			case set.read >= 0:
				next[set.field] = read[set.read]
			case set.key:
				next[set.field] = heard
			case set.next:
				next[set.field] = r.next(now[set.field], &set)
			default:
				next[set.field] = set.value
			}
		}
		table.settle(&next)
		if table.frozen[0] != "" && now[0] == table.frozen[0][0] {
			if field := slices.Index(table.fields, table.frozen[1]); next[field] != now[field] {
				continue
			}
		}
		if rule.move != 0 {
			next[0] = rule.move
			table.name817(&next)
		} else if next == now {
			continue
		}
		at := slices.IndexFunc(r.wrote, func(wrote circleWrote) bool { return wrote.row == one })
		if at < 0 {
			at = len(r.wrote)
			r.wrote = append(r.wrote, circleWrote{row: one, was: now})
		}
		r.wrote[at].moved = r.wrote[at].moved || rule.move != 0
		*r.row(one) = next
	}
}

// next is the row that follows one by a set's by and then by key, among the
// rows of its table whose within holds what its own holds, or 0.
func (r *circleRun) next(at byte, set *circleSet) byte {
	if at == 0 || r.row(at)[set.by] == 0 || r.row(at)[set.within] == 0 {
		return 0
	}
	best := byte(0)
	for _, key := range r.keys(int(at-rowsFrom) / 8) {
		by := r.row(key)[set.by]
		if r.row(key)[set.within] != r.row(at)[set.within] || by < r.row(at)[set.by] || by == r.row(at)[set.by] && key <= at {
			continue
		}
		if best == 0 || by < r.row(best)[set.by] {
			best = key
		}
	}
	return best
}

// settle works out a row's formulas, as its write's transaction does.
func (t *circleTable) settle(row *circleRow) {
	for field, from := range t.formulas {
		row[slices.Index(t.fields, field)] = row[slices.Index(t.fields, from)]
	}
}

// name817 sets a row's named state to its status's, or to none.
func (t *circleTable) name817(row *circleRow) {
	if t.kinds == nil {
		return
	}
	at := slices.Index(t.fields, "kind")
	if row[at] = 0; t.kinds[string(row[0])] {
		row[at] = row[0] - 'a' + 'A'
	}
}
