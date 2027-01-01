package behaviortypes

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Each core narrowing types only fields its behavior declares, so a field a
// declaration renames fails here, whether or not a golden composes the
// behavior. Reconcile reads the Workflow its status names, so its config
// names the item's.
func TestCoreNarrowingsTypeDeclaredFields(t *testing.T) {
	reg := registry.New(naming.Default())
	document := ir.NewSchema("items", ir.SchemaKindGeneral)
	item := &ir.TypeDef{Name: "Item", Behaviors: []ir.BehaviorRef{{Name: "Workflow", Field: "status", Config: json.RawMessage(`{"states": ["open"], "transitions": []}`)}}}
	target := Target{Schema: "items", Base: "Item", Document: document, Instance: item}
	configs := map[string]json.RawMessage{"Reconcile": json.RawMessage(`{"status": "status", "observePermission": "items.observe"}`)}
	for _, name := range NarrowerNames() {
		declaration, ok := reg.Behavior(name)
		if !ok {
			t.Errorf("%s has a narrowing and no declaration", name)
			continue
		}
		if _, err := Narrow(declaration, configs[name], target); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Comments' blocks config narrows what post, finish and edit give: every
// declared kind (ref, action, code and attachment) when absent or all named
// (the block alias), the kinds it names, and when it names none, no blocks
// for post and finish and an empty array for edit, which clears the blocks
// a message was posted with before. A record's blocks keep every kind, as
// posted blocks, and so do listEdits' items.
func TestCommentsNarrowsTheBlocksPostAndEditGive(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Comments")
	target := Target{Schema: "notes", Base: "Note", Document: ir.NewSchema("notes", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Note"}}
	given := func(n Narrowing, op string) any {
		blocks, err := at(n.Params[op], "properties", "blocks")
		if err != nil {
			return nil
		}
		return blocks["items"]
	}
	for _, test := range []struct {
		config string
		want   []string
	}{
		{``, nil},
		{`{"blocks": ["ref", "action", "code", "attachment"]}`, nil},
		{`{"blocks": ["attachment", "code", "action", "ref"]}`, nil},
		{`{"blocks": ["ref", "action"]}`, []string{"ref", "action"}},
		{`{"blocks": ["attachment", "code"]}`, []string{"code", "attachment"}},
		{`{"blocks": ["action"]}`, []string{"action"}},
		{`{"blocks": []}`, []string{}},
	} {
		n, err := Narrow(declaration, json.RawMessage(test.config), target)
		if err != nil {
			t.Fatalf("%s: %v", test.config, err)
		}
		if len(n.Aliases) != 3 || n.Aliases[0].Name != "NoteCommentBlock" || n.Aliases[1].Name != "NoteCommentPostedBlock" || n.Aliases[2].Name != "NoteCommentMessage" {
			t.Fatalf("%s: aliases %v", test.config, n.Aliases)
		}
		var kinds []string
		for _, kind := range n.Aliases[0].Schema.(map[string]any)["oneOf"].([]any) {
			kinds = append(kinds, blockKind(kind))
		}
		if !slices.Equal(kinds, []string{"ref", "action", "code", "attachment"}) {
			t.Errorf("%s: NoteCommentBlock's kinds are %v", test.config, kinds)
		}
		if items, _ := at(n.Aliases[2].Schema, "properties", "blocks", "items"); items[RefKey] != "NoteCommentPostedBlock" {
			t.Errorf("%s: a record's blocks are %v", test.config, items)
		}
		if items, _ := at(n.Results["listEdits"], "properties", "items", "items", "properties", "blocks", "items"); items[RefKey] != "NoteCommentPostedBlock" {
			t.Errorf("%s: an edit's blocks are %v", test.config, items)
		}
		if items, _ := at(n.Results["listPinned"], "properties", "items", "items"); items[RefKey] != "NoteCommentMessage" {
			t.Errorf("%s: listPinned's items are %v", test.config, items)
		}
		for _, op := range commentsBlocksGiven {
			items := given(n, op)
			switch {
			case test.want == nil:
				if node, _ := items.(map[string]any); node[RefKey] != "NoteCommentBlock" {
					t.Errorf("%s: %s gives %v, want every kind", test.config, op, items)
				}
			case len(test.want) == 0 && op != "edit":
				if items != nil {
					t.Errorf("%s: %s gives %v, want no blocks", test.config, op, items)
				}
			case len(test.want) == 0:
				blocks, err := at(n.Params[op], "properties", "blocks")
				if err != nil || blocks["items"] != false || blocks["maxItems"] != json.Number("0") {
					t.Errorf("%s: %s gives blocks %v (%v), want only the empty array", test.config, op, blocks, err)
				}
				var r TSRenderer
				if got := r.Render(blocks, ""); got != "never[]" {
					t.Errorf("%s: %s's blocks render as %s, want never[]", test.config, op, got)
				}
			default:
				node, _ := items.(map[string]any)
				kinds, _ := node["oneOf"].([]any)
				var got []string
				for _, kind := range kinds {
					got = append(got, blockKind(kind))
				}
				if !slices.Equal(got, test.want) {
					t.Errorf("%s: %s gives the kinds %v, want %v", test.config, op, got, test.want)
				}
			}
		}
		for _, op := range []string{"getMessage", "begin", "finish", "interrupt", "moveAnchor"} {
			if n.Results[op].(map[string]any)[RefKey] != "NoteCommentMessage" {
				t.Errorf("%s: %s returns %v", test.config, op, n.Results[op])
			}
		}
	}
}

// Comments' composing field is always there, an array of subjects, and its
// signals' data are their declared paramsSchemas, which no config narrows.
func TestCommentsComposingAndSignals(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Comments")
	target := Target{Schema: "notes", Base: "Note", Document: ir.NewSchema("notes", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Note"}}
	n, err := Narrow(declaration, nil, target)
	if err != nil {
		t.Fatal(err)
	}
	composing := n.Fields["composing"]
	var r TSRenderer
	if got := r.Render(WithoutDescription(composing.Schema), ""); !composing.Present || got != "string[]" {
		t.Errorf("composing is %s (present %v), want string[] on every read", got, composing.Present)
	}
	if got := slices.Sorted(maps.Keys(n.Signals)); !slices.Equal(got, []string{"draft", "typing", "viewing"}) {
		t.Fatalf("signals %v", got)
	}
	if required, _ := n.Signals["draft"].(map[string]any)["required"].([]any); len(required) != 3 {
		t.Errorf("draft's data requires %v", required)
	}
}

// Comments' unread field is the reader's count, always there (D77, step 3);
// a message's stand and listMessages' readUpTo are optional, as declared.
func TestCommentsReadState(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Comments")
	target := Target{Schema: "notes", Base: "Note", Document: ir.NewSchema("notes", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Note"}}
	n, err := Narrow(declaration, nil, target)
	if err != nil {
		t.Fatal(err)
	}
	unread := n.Fields["unread"]
	var r TSRenderer
	if got := r.Render(WithoutDescription(unread.Schema), ""); !unread.Present || got != "number" {
		t.Errorf("unread is %s (present %v), want a number on every read", got, unread.Present)
	}
	var message map[string]any
	for _, alias := range n.Aliases {
		if alias.Name == "NoteCommentMessage" {
			message, _ = alias.Schema.(map[string]any)
		}
	}
	if properties, _ := message["properties"].(map[string]any); properties["stand"] == nil {
		t.Errorf("NoteCommentMessage has no stand: %v", message)
	}
	if required, _ := message["required"].([]any); slices.Contains(required, any("stand")) {
		t.Error("a message's stand is required; a composing message has none")
	}
	if _, err := at(n.Results["listMessages"], "properties", "readUpTo"); err != nil {
		t.Errorf("listMessages: %v", err)
	}
}

// A record's code block holds moveAnchor's members, each optional, which a
// code block given to post does not: <Base>CommentPostedBlock is the
// block alias's kinds, the code kind extended. A record names its for, and
// its resolve's, as declared.
func TestCommentsPostedBlocksAndFor(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Comments")
	target := Target{Schema: "notes", Base: "Note", Document: ir.NewSchema("notes", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Note"}}
	n, err := Narrow(declaration, nil, target)
	if err != nil {
		t.Fatal(err)
	}
	code := func(alias Alias) map[string]any {
		for _, kind := range alias.Schema.(map[string]any)["oneOf"].([]any) {
			if blockKind(kind) == "code" {
				properties, _ := at(kind, "properties")
				return properties
			}
		}
		t.Fatalf("%s has no code kind", alias.Name)
		return nil
	}
	given, posted := code(n.Aliases[0]), code(n.Aliases[1])
	for _, member := range []string{"original", "moves", "movedAt", "movedBy", "movedFor"} {
		if given[member] != nil {
			t.Errorf("a code block given holds %s", member)
		}
		if posted[member] == nil {
			t.Errorf("a posted code block lacks %s", member)
		}
	}
	var r TSRenderer
	if got := r.Render(WithoutDescription(posted["original"]), ""); got != "{ lines: number[]; revision: string }" {
		t.Errorf("original renders as %s", got)
	}
	message, _ := n.Aliases[2].Schema.(map[string]any)
	properties, _ := message["properties"].(map[string]any)
	if properties["for"] == nil {
		t.Error("NoteCommentMessage has no for")
	}
	if required, _ := message["required"].([]any); slices.Contains(required, any("for")) {
		t.Error("a message's for is required; one written for nobody has none")
	}
	if _, err := at(message, "properties", "resolved", "properties", "for"); err != nil {
		t.Errorf("resolved: %v", err)
	}
}

// A table's Workflow types the state its transition's caller read (from)
// as the config's states, as it types to, and keeps unchanged, the
// result's boolean, as declared (D104).
func TestNarrowWorkflowTypesFromAsAState(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Workflow")
	table := &ir.TypeDef{Name: "Question", Behaviors: []ir.BehaviorRef{{Name: "Workflow", Field: "status"}}}
	target := Target{Schema: "questions", Base: "QuestionStatus", Document: ir.NewSchema("questions", ir.SchemaKindDB), Instance: table}
	n, err := Narrow(declaration, json.RawMessage(`{"states": ["open", "answered"], "transitions": [{"from": "open", "to": "answered", "by": ["askedOf"]}], "repeat": "unchanged"}`), target)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"to", "from"} {
		property, err := at(n.Params["transition"], "properties", name)
		if err != nil || property[RefKey] != "QuestionStatusState" {
			t.Errorf("transition's %s = %v (%v), want QuestionStatusState", name, property, err)
		}
	}
	if required, _ := n.Params["transition"].(map[string]any)["required"].([]any); len(required) != 1 || required[0] != "to" {
		t.Errorf("transition's required = %v, want to alone", required)
	}
	from, _ := at(n.Params["transition"], "properties", "from")
	if description, _ := from["description"].(string); description == "" {
		t.Errorf("transition's from has lost its description: %v", from)
	}
	unchanged, err := at(n.Results["transition"], "properties", "unchanged")
	if err != nil || unchanged["type"] != "boolean" {
		t.Errorf("transition's result unchanged = %v (%v), want the declared boolean", unchanged, err)
	}
	if !slices.Contains(n.Vetoes, "not_principal") || !slices.Contains(n.Vetoes, "stale") {
		t.Errorf("a table's Workflow vetoes = %v, want not_principal and stale among them", n.Vetoes)
	}
}

// A prepared config may be reused on different targets. An edit to a
// copied use must take effect even when the byte slice has the same length.
func TestNarrowForUsesCurrentConfig(t *testing.T) {
	declaration, _ := registry.New(naming.Default()).Behavior("Workflow")
	use := ir.BehaviorRef{Name: "Workflow", Field: "status", Config: json.RawMessage(`{"states":["draft"],"transitions":[]}`)}
	if err := declaration.ValidateUse(&use); err != nil {
		t.Fatal(err)
	}
	target := Target{Base: "Order", Instance: &ir.TypeDef{Name: "Order", Behaviors: []ir.BehaviorRef{use}}}
	for _, want := range []string{"draft", "ready"} {
		n, err := NarrowFor(declaration, use, target)
		if err != nil {
			t.Fatal(err)
		}
		if len(n.Aliases) == 0 {
			t.Fatal("no state alias")
		}
		states := stringsOf(n.Aliases[0].Schema.(map[string]any)["enum"])
		if !slices.Equal(states, []string{want}) {
			t.Fatalf("states = %v, want %s", states, want)
		}
		copy(use.Config, `{"states":["ready"],"transitions":[]}`)
	}
}

// Narrow leaves the declaration as it was: a second narrowing of Workflow
// types transition's from again.
func TestNarrowWorkflowLeavesTheDeclaration(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Workflow")
	for range 2 {
		target := Target{Schema: "orders", Base: "Order", Document: ir.NewSchema("orders", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Order", Behaviors: []ir.BehaviorRef{{Name: "Workflow", Field: "status"}}}}
		n, err := Narrow(declaration, json.RawMessage(`{"states": ["draft"], "transitions": []}`), target)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := at(n.Params["transition"], "properties", "from"); err != nil {
			t.Errorf("a table's transition has no from: %v", err)
		}
	}
}

// A table's Approvals types the gated states as the alias <Base>Gate,
// which signOff's and withdrawSignOff's state and their results' refer to,
// and keeps signOff's version, optional, and the veto stale (D104).
func TestNarrowApprovalsOfATableTypesItsGatesAndVersion(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Approvals")
	table := &ir.TypeDef{Name: "Task", Behaviors: []ir.BehaviorRef{{Name: "Approvals", Implements: true}, {Name: "Workflow", Field: "status"}}}
	target := Target{Schema: "tasks", Base: "TaskApprovals", Document: ir.NewSchema("tasks", ir.SchemaKindDB), Instance: table}
	n, err := Narrow(declaration, json.RawMessage(`{"gates": {"proving": {"count": 1, "permission": "tasks.review", "resetOn": []}, "done": {"count": 1, "permission": "tasks.review", "pinned": true}}}`), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "TaskApprovalsGate" || n.Aliases[0].Doc != "A state a TaskApprovals's Approvals gates." {
		t.Fatalf("aliases = %+v, want TaskApprovalsGate", n.Aliases)
	}
	if values, _ := n.Aliases[0].Schema.(map[string]any)["enum"].([]any); len(values) != 2 || values[0] != "done" || values[1] != "proving" {
		t.Errorf("TaskApprovalsGate = %v, want done and proving", n.Aliases[0].Schema)
	}
	for _, op := range []string{"signOff", "withdrawSignOff"} {
		for kind, schema := range map[string]any{"parameters": n.Params[op], "result": n.Results[op]} {
			if state, err := at(schema, "properties", "state"); err != nil || state[RefKey] != "TaskApprovalsGate" {
				t.Errorf("%s's %s state = %v (%v), want TaskApprovalsGate", op, kind, state, err)
			}
		}
	}
	version, err := at(n.Params["signOff"], "properties", "version")
	if err != nil || version["type"] != "integer" || version["minimum"] != float64(1) {
		t.Errorf("signOff's version = %v (%v), want the declared integer", version, err)
	}
	if required, _ := n.Params["signOff"].(map[string]any)["required"].([]any); len(required) != 1 || required[0] != "state" {
		t.Errorf("signOff's required = %v, want state alone", required)
	}
	if !slices.Contains(n.Vetoes, "stale") {
		t.Errorf("a table's Approvals vetoes = %v, want stale among them", n.Vetoes)
	}
}

// A table's signOff takes read only when a gate pins fields (D200): a
// closed object of the fields every gate's pinOn names, each any JSON.
// Either way its parameters hold no object of no named members, so the
// TypeScript repositories type them rather than writing unknown.
func TestNarrowApprovalsReadNamesThePinnedFields(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Approvals")
	table := &ir.TypeDef{Name: "Change", Behaviors: []ir.BehaviorRef{{Name: "Approvals", Implements: true}, {Name: "Workflow", Field: "status"}}}
	target := Target{Schema: "changes", Base: "ChangeApprovals", Document: ir.NewSchema("changes", ir.SchemaKindDB), Instance: table}
	for _, tc := range []struct {
		config string
		want   []string
	}{
		{`{"gates": {"ready": {"count": 1, "permission": "changes.review"}}}`, nil},
		{`{"gates": {"ready": {"count": 1, "permission": "changes.review", "pinOn": ["headSha"]}, "landed": {"count": 1, "permission": "changes.land", "pinOn": ["baseSha", "headSha"]}}}`, []string{"baseSha", "headSha"}},
	} {
		n, err := Narrow(declaration, json.RawMessage(tc.config), target)
		if err != nil {
			t.Fatal(err)
		}
		renderer := TSRenderer{}
		renderer.Render(n.Params["signOff"], "")
		if renderer.UsesJSONObject {
			t.Errorf("%s: signOff's parameters use JSONObject, want every member named", tc.config)
		}
		read, err := at(n.Params["signOff"], "properties", "read")
		if tc.want == nil {
			if err == nil {
				t.Errorf("%s: signOff's read = %v, want none where no gate pins a field", tc.config, read)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: signOff has no read: %v", tc.config, err)
		}
		properties, _ := read["properties"].(map[string]any)
		if got := slices.Sorted(maps.Keys(properties)); !slices.Equal(got, tc.want) || read["additionalProperties"] != false {
			t.Errorf("%s: signOff's read = %v, want the closed object of %v", tc.config, read, tc.want)
		}
		if DescriptionOf(read) == "" {
			t.Errorf("%s: signOff's read lost its declared description", tc.config)
		}
	}
}

// Constants has no operation and no field to narrow, and keeps its
// declaration's veto one_way (D104).
func TestNarrowConstantsKeepsOneWay(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Constants")
	table := &ir.TypeDef{Name: "Task", Behaviors: []ir.BehaviorRef{{Name: "Constants", Implements: true}}}
	n, err := Narrow(declaration, json.RawMessage(`{"fields": ["owner"]}`), Target{Schema: "tasks", Base: "Task", Document: ir.NewSchema("tasks", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.Vetoes, []string{"one_way"}) {
		t.Errorf("vetoes = %v, want one_way", n.Vetoes)
	}
}

// A table's Retries types its failure classes as the alias <Base>Class,
// which recordAttempt's failure names, and keeps retryAt, failingSince and
// keyedBy, each absent until set (D104).
func TestNarrowRetriesOfATable(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Retries")
	config := json.RawMessage(`{"classes": {"timeout": {"attempts": 3}, "build": {"attempts": 1}, "rejected": "terminal"}, "totalAttempts": 4, "exhaustedState": "failed"}`)
	table := &ir.TypeDef{Name: "Job", Behaviors: []ir.BehaviorRef{{Name: "Retries", Implements: true}, {Name: "Workflow", Field: "status"}}}
	n, err := Narrow(declaration, config, Target{Schema: "jobs", Base: "JobRetries", Document: ir.NewSchema("jobs", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "JobRetriesClass" || n.Aliases[0].Doc != "A failure class of a JobRetries's Retries." {
		t.Fatalf("aliases = %+v, want JobRetriesClass", n.Aliases)
	}
	if values := stringsOf(n.Aliases[0].Schema.(map[string]any)["enum"]); !slices.Equal(values, []string{"build", "rejected", "timeout"}) {
		t.Errorf("JobRetriesClass = %v, want build, rejected and timeout", values)
	}
	if failure, err := at(n.Params["recordAttempt"], "properties", "failure"); err != nil || failure[RefKey] != "JobRetriesClass" {
		t.Errorf("recordAttempt's failure = %v (%v), want JobRetriesClass", failure, err)
	}
	for name, kind := range map[string]string{"retryAt": "integer", "failingSince": "integer", "keyedBy": "string"} {
		if field, ok := n.Fields[name]; !ok || field.Present || field.Schema.(map[string]any)["type"] != kind {
			t.Errorf("%s = %+v, want an optional %s", name, field, kind)
		}
	}
	if result, _ := at(n.Results["recordAttempt"], "properties"); result["retryAt"] == nil {
		t.Errorf("recordAttempt's result = %v, want retryAt", result)
	}
	if !slices.Contains(n.Vetoes, "backing_off") || !slices.Contains(n.Vetoes, "throttled") {
		t.Errorf("vetoes = %v, want backing_off and throttled", n.Vetoes)
	}
	// The config names no resultField, so recordAttempt takes no result,
	// which the core would refuse (#588).
	if params, _ := at(n.Params["recordAttempt"], "properties"); params["result"] != nil || params["detail"] == nil {
		t.Errorf("recordAttempt's params = %v, want no result and its detail", params)
	}
	kept := json.RawMessage(`{"classes": {"timeout": {"attempts": 3}}, "totalAttempts": 4, "exhaustedState": "failed", "resultField": "report"}`)
	n, err = Narrow(declaration, kept, Target{Schema: "jobs", Base: "JobRetries", Document: ir.NewSchema("jobs", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if params, _ := at(n.Params["recordAttempt"], "properties"); params["result"] == nil {
		t.Errorf("recordAttempt's params with a resultField = %v, want result", params)
	}
}

// TestNarrowBudgetOfATable: a table's Budget names its meters by the alias
// <Base>Meter in every operation's meter and in recordUsage's, setLimit's
// and observe's results.
func TestNarrowBudgetOfATable(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Budget")
	config := json.RawMessage(`{"meters": {"tokens": {"limit": 10}, "questions": {"limit": 5}}}`)
	table := &ir.TypeDef{Name: "Account", Behaviors: []ir.BehaviorRef{{Name: "Budget", Implements: true}}}
	n, err := Narrow(declaration, config, Target{Schema: "accounts", Base: "AccountBudget", Document: ir.NewSchema("accounts", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "AccountBudgetMeter" || n.Aliases[0].Doc != "A meter of an AccountBudget's Budget." {
		t.Fatalf("aliases = %+v, want AccountBudgetMeter", n.Aliases)
	}
	for _, op := range []string{"reserve", "checkReserve", "recordUsage", "settle", "setLimit", "observe", "reserveFor", "settleFor", "recordUsageFor"} {
		if meter, err := at(n.Params[op], "properties", "meter"); err != nil || meter[RefKey] != "AccountBudgetMeter" {
			t.Errorf("%s's meter = %v (%v), want AccountBudgetMeter", op, meter, err)
		}
	}
	for _, op := range []string{"recordUsage", "setLimit", "observe"} {
		if meter, err := at(n.Results[op], "properties", "meter"); err != nil || meter[RefKey] != "AccountBudgetMeter" {
			t.Errorf("%s's result's meter = %v (%v), want AccountBudgetMeter", op, meter, err)
		}
	}
}

// Seats (D104): its seats are the alias <Base>Seat, which every
// operation's seat names, the take and leave results' and listSeats'
// items' too; its seats' take and assign are the narrowing's Permissions,
// sorted, each once; and it types no field, keeping none.
func TestNarrowSeats(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Seats")
	config := json.RawMessage(`{"seats": {"responsible": {"fromField": "agent", "take": "problems.work", "assign": "problems.assign"}, "accountable": {"max": 1, "onFull": "displace", "take": "problems.own", "assign": "problems.assign"}, "handles": {"max": 5}}}`)
	table := &ir.TypeDef{Name: "Problem", Behaviors: []ir.BehaviorRef{{Name: "Seats", Implements: true}}}
	n, err := Narrow(declaration, config, Target{Schema: "problems", Base: "ProblemSeats", Document: ir.NewSchema("problems", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "ProblemSeatsSeat" || n.Aliases[0].Doc != "A seat of a ProblemSeats's Seats." {
		t.Fatalf("aliases = %+v, want ProblemSeatsSeat", n.Aliases)
	}
	if values := stringsOf(n.Aliases[0].Schema.(map[string]any)["enum"]); !slices.Equal(values, []string{"accountable", "handles", "responsible"}) {
		t.Errorf("ProblemSeatsSeat = %v, want accountable, handles and responsible", values)
	}
	for _, op := range []string{"takeSeat", "leaveSeat", "listSeats"} {
		if seat, err := at(n.Params[op], "properties", "seat"); err != nil || seat[RefKey] != "ProblemSeatsSeat" {
			t.Errorf("%s's seat = %v (%v), want ProblemSeatsSeat", op, seat, err)
		}
	}
	for op, path := range map[string][]string{"takeSeat": {"properties", "seat"}, "leaveSeat": {"properties", "seat"}, "listSeats": {"properties", "items", "items", "properties", "seat"}} {
		if seat, err := at(n.Results[op], path...); err != nil || seat[RefKey] != "ProblemSeatsSeat" {
			t.Errorf("%s's result's seat = %v (%v), want ProblemSeatsSeat", op, seat, err)
		}
	}
	if want := []string{"problems.assign", "problems.own", "problems.work"}; !slices.Equal(n.Permissions, want) {
		t.Errorf("permissions = %v, want %v", n.Permissions, want)
	}
	if len(n.Fields) != 0 || !slices.Equal(n.Vetoes, []string{"seat_full", "held_by_field", "seated_by_another"}) {
		t.Errorf("fields = %v, vetoes = %v, want none and seat_full, held_by_field and seated_by_another", n.Fields, n.Vetoes)
	}
}

// Reconcile (D104): the states of the Workflow its status names are the
// alias <Base>State, which the observed field names, absent before the
// first observation, and observe's state, its result's observed, each
// move's from and to and drift's status and observed; the result's status
// names it or null. A status that names no Workflow of the table is
// refused, naming the table and the field.
func TestNarrowReconcile(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Reconcile")
	config := json.RawMessage(`{"status": "status", "observePermission": "sandboxes.observe"}`)
	table := &ir.TypeDef{Name: "Sandbox", Behaviors: []ir.BehaviorRef{
		{Name: "Workflow", Field: "phase", Config: json.RawMessage(`{"states": ["new", "old"], "transitions": []}`)},
		{Name: "Workflow", Field: "status", Config: json.RawMessage(`{"states": ["pending", "running", "lost"], "transitions": []}`)},
		{Name: "Reconcile", Field: "observed", Config: config},
	}}
	target := Target{Schema: "sandboxes", Base: "SandboxObserved", Document: ir.NewSchema("sandboxes", ir.SchemaKindDB), Instance: table}
	n, err := Narrow(declaration, config, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "SandboxObservedState" || n.Aliases[0].Doc != "A state a SandboxObserved's Reconcile reports, one of the states of Sandbox.status." {
		t.Fatalf("aliases = %+v, want SandboxObservedState", n.Aliases)
	}
	if values := stringsOf(n.Aliases[0].Schema.(map[string]any)["enum"]); !slices.Equal(values, []string{"pending", "running", "lost"}) {
		t.Errorf("SandboxObservedState = %v, want the states of status", values)
	}
	if field := n.Fields["observed"]; field.Present || field.Schema.(map[string]any)[RefKey] != "SandboxObservedState" {
		t.Errorf("observed = %+v, want SandboxObservedState, absent before the first observation", field)
	}
	for name, kind := range map[string]string{"observedAt": "integer", "drift": "object", "reconciledAt": "integer"} {
		if field, ok := n.Fields[name]; !ok || field.Present || field.Schema.(map[string]any)["type"] != kind {
			t.Errorf("%s = %+v, want an optional %s", name, field, kind)
		}
	}
	if state, err := at(n.Params["observe"], "properties", "state"); err != nil || state[RefKey] != "SandboxObservedState" {
		t.Errorf("observe's state = %v (%v), want SandboxObservedState", state, err)
	}
	for _, path := range [][]string{{"properties", "observed"}, {"properties", "moves", "items", "properties", "from"}, {"properties", "moves", "items", "properties", "to"},
		{"properties", "drift", "properties", "status"}, {"properties", "drift", "properties", "observed"}} {
		if node, err := at(n.Results["observe"], path...); err != nil || node[RefKey] != "SandboxObservedState" || node["nullable"] != nil {
			t.Errorf("observe's result at %v = %v (%v), want SandboxObservedState", path, node, err)
		}
	}
	if status, err := at(n.Results["observe"], "properties", "status"); err != nil || status[RefKey] != "SandboxObservedState" || status["nullable"] != true {
		t.Errorf("observe's result's status = %v (%v), want SandboxObservedState or null", status, err)
	}
	for _, test := range []struct{ config, want string }{
		{`{"status": "phase2", "observePermission": "x"}`, `table Sandbox: status "phase2" is not a field of Sandbox that is a Workflow`},
		{`{"status": "observed", "observePermission": "x"}`, `table Sandbox: status "observed" is not a field of Sandbox that is a Workflow`},
	} {
		if _, err := Narrow(declaration, json.RawMessage(test.config), target); err == nil || err.Error() != test.want {
			t.Errorf("%s: err = %v, want %s", test.config, err, test.want)
		}
	}
}

// Schedules (D104): the config's outcomes are the alias <Base>Outcome,
// which reportRun's input names, and the kinds, a schedule's states and
// endings <Base>Kind, <Base>State and <Base>EndedBy, which every view
// result names, as the event run's kind does; setSchedule takes no member
// of a kind the config leaves out, and no timeZone when cron is not among
// its kinds. Only inputs narrow: an output keeps every kind and any
// outcome, so a schedule of a kind a new config dropped, and an outcome it
// dropped, still read. Schedules keeps no field.
func TestNarrowSchedules(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Schedules")
	table := &ir.TypeDef{Name: "Problem", Behaviors: []ir.BehaviorRef{{Name: "Schedules", Implements: true}}}
	target := Target{Schema: "problems", Base: "ProblemSchedules", Document: ir.NewSchema("problems", ir.SchemaKindDB), Instance: table}
	config := json.RawMessage(`{"max": 10, "kinds": ["after", "every", "cron"], "timeZone": "America/New_York", "outcomes": ["told", "resumed", "held", "missed"], "retry": {"outcome": "missed", "afterMs": 300000}}`)
	n, err := Narrow(declaration, config, target)
	if err != nil {
		t.Fatal(err)
	}
	aliases := map[string][]string{}
	var names []string
	for _, alias := range n.Aliases {
		names = append(names, alias.Name+": "+alias.Doc)
		aliases[alias.Name] = stringsOf(alias.Schema.(map[string]any)["enum"])
	}
	if want := []string{
		"ProblemSchedulesKind: The kind of a schedule of a ProblemSchedules's Schedules: after, every or cron, whichever its config took when the schedule was set.",
		"ProblemSchedulesOutcome: An outcome a ProblemSchedules's Schedules records of a run.",
		"ProblemSchedulesState: The state of a schedule of a ProblemSchedules's Schedules.",
		"ProblemSchedulesEndedBy: What finished a schedule of a ProblemSchedules's Schedules.",
	}; !slices.Equal(names, want) {
		t.Fatalf("aliases =\n%s\nwant\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}
	for name, want := range map[string][]string{
		"ProblemSchedulesKind":    {"after", "every", "cron"},
		"ProblemSchedulesOutcome": {"told", "resumed", "held", "missed"},
		"ProblemSchedulesState":   {"active", "paused", "finished"},
		"ProblemSchedulesEndedBy": {"run", "cancel", "endOn"},
	} {
		if !slices.Equal(aliases[name], want) {
			t.Errorf("%s = %v, want %v", name, aliases[name], want)
		}
	}
	refAt := func(schema any, path ...string) any {
		node, err := at(schema, path...)
		if err != nil {
			return err
		}
		return node[RefKey]
	}
	for _, op := range []string{"setSchedule", "pauseSchedule", "resumeSchedule", "cancelSchedule", "listSchedules"} {
		base := []string{"properties"}
		if op == "listSchedules" {
			base = []string{"properties", "items", "items", "properties"}
		}
		for member, alias := range map[string]string{"kind": "ProblemSchedulesKind", "state": "ProblemSchedulesState", "endedBy": "ProblemSchedulesEndedBy"} {
			if got := refAt(n.Results[op], append(slices.Clone(base), member)...); got != alias {
				t.Errorf("%s's result's %s = %v, want %s", op, member, got, alias)
			}
		}
		// lastOutcome is any outcome a report recorded, the declaration's
		// string.
		if node, err := at(n.Results[op], append(slices.Clone(base), "lastOutcome")...); err != nil || node[RefKey] != nil || node["type"] != "string" {
			t.Errorf("%s's result's lastOutcome = %v (%v), want the declaration's string", op, node, err)
		}
	}
	if got := refAt(n.Params["reportRun"], "properties", "outcome"); got != "ProblemSchedulesOutcome" {
		t.Errorf("reportRun's outcome = %v, want ProblemSchedulesOutcome", got)
	}
	if node, err := at(n.Results["reportRun"], "properties", "outcome"); err != nil || node[RefKey] != nil || node["type"] != "string" {
		t.Errorf("reportRun's result's outcome = %v (%v), want the declaration's string", node, err)
	}
	if got := refAt(n.Events["run"], "properties", "kind"); got != "ProblemSchedulesKind" {
		t.Errorf("run's kind = %v, want ProblemSchedulesKind", got)
	}
	if len(n.Fields) != 0 || !slices.Equal(n.Vetoes, []string{"no_schedule", "schedule_limit", "schedule_finished", "schedules_ended", "no_run"}) {
		t.Errorf("fields = %v, vetoes = %v", n.Fields, n.Vetoes)
	}
	params := func(n Narrowing) []string {
		properties, _ := at(n.Params["setSchedule"], "properties")
		return SortedKeys(properties)
	}
	if got := params(n); !slices.Equal(got, []string{"after", "cron", "every", "name", "timeZone"}) {
		t.Errorf("setSchedule's params = %v, want every one", got)
	}
	// A config of every kind alone takes neither after, cron nor a zone.
	every, err := Narrow(declaration, json.RawMessage(`{"max": 1, "kinds": ["every"], "outcomes": ["told"]}`), target)
	if err != nil {
		t.Fatal(err)
	}
	if got := params(every); !slices.Equal(got, []string{"every", "name"}) {
		t.Errorf("setSchedule's params of an every config = %v, want every and name", got)
	}
	// Its outputs still read a schedule of a kind, and an outcome, a config
	// before it took: the kind is every kind, and the outcome its input
	// alone narrows.
	if values := stringsOf(every.Aliases[0].Schema.(map[string]any)["enum"]); !slices.Equal(values, []string{"after", "every", "cron"}) {
		t.Errorf("ProblemSchedulesKind of an every config = %v, want every kind", values)
	}
	if values := stringsOf(every.Aliases[1].Schema.(map[string]any)["enum"]); !slices.Equal(values, []string{"told"}) {
		t.Errorf("ProblemSchedulesOutcome of an every config = %v, want told", values)
	}
	for _, path := range [][]string{{"properties", "kind"}, {"properties", "lastOutcome"}} {
		got := refAt(every.Results["listSchedules"], append([]string{"properties", "items", "items"}, path...)...)
		if want := map[string]any{"kind": "ProblemSchedulesKind", "lastOutcome": nil}[path[1]]; got != want {
			t.Errorf("listSchedules' item's %s of an every config = %v, want %v", path[1], got, want)
		}
	}
	if got := refAt(every.Events["run"], "properties", "kind"); got != "ProblemSchedulesKind" {
		t.Errorf("run's kind of an every config = %v, want ProblemSchedulesKind", got)
	}
	// The declaration's own shapes are left as they were.
	again, err := Narrow(declaration, config, target)
	if err != nil {
		t.Fatal(err)
	}
	if got := params(again); !slices.Equal(got, []string{"after", "cron", "every", "name", "timeZone"}) {
		t.Errorf("a second narrowing's setSchedule params = %v: the first narrowing changed the declaration", got)
	}
}

// poolAccounts is a database whose Account table implements Pool, with
// own fields of every kind pick's match compares, and of each kind it does
// not (D104).
func poolAccounts(rank string) (*ir.Schema, *ir.TypeDef) {
	document := ir.NewSchema("accounts", ir.SchemaKindDB)
	for _, name := range []string{"Identity.UUID", "Identity.UserID", "Temporal.DateTime", "Generic.Int64", "Generic.Float64", "Generic.JSON"} {
		document.Scalars[name] = &ir.ScalarDef{Name: name, LanguagePrimitive: ir.LanguageString}
	}
	document.Enums["AccountKind"] = &ir.EnumDef{Name: "AccountKind", Values: []ir.EnumValueDef{{Name: "Account", SerializedAs: "account"}, {Name: "Key", SerializedAs: "key"}}}
	account := &ir.TypeDef{Name: "Account", Role: ir.RoleDBTable, Behaviors: []ir.BehaviorRef{{Name: "Pool", Implements: true}}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		{Name: "owner", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "kind", TypeRef: ir.TypeRef{Name: "AccountKind"}, Required: true},
		{Name: "rank", TypeRef: ir.TypeRef{Name: rank}},
		{Name: "active", TypeRef: ir.TypeRef{Name: "boolean"}},
		{Name: "weight", TypeRef: ir.TypeRef{Name: "number"}},
		{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
		{Name: "openedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
		{Name: "meta", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
		{Name: "secret", TypeRef: ir.TypeRef{Name: "string"}, EncryptedAtRest: true},
	}}
	document.Types["Account"] = account
	return document, account
}

// Pool (D104): a member's availability is the alias <Base>Availability,
// which its field, markOut's and reportRoom's results and pick's member
// name; on a table, pick's match and prefer are the alias <Base>Match, an
// optional, nullable member per own field the core compares, by the JSON
// value it holds (an enum and a UUID a string), and none for the key, a
// list, a date-time, JSON or a field encrypted at rest; pick's member is
// the alias <Base>PickMember or null, its order an integer when the order
// field is a Generic.Int64 and a number otherwise.
func TestNarrowPool(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Pool")
	config := json.RawMessage(`{"order": "rank", "permission": "accounts.pool"}`)
	document, account := poolAccounts("Generic.Int64")
	n, err := Narrow(declaration, config, Target{Schema: "accounts", Base: "AccountPool", Document: document, Instance: account})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	aliases := map[string]map[string]any{}
	for _, alias := range n.Aliases {
		names = append(names, alias.Name+": "+alias.Doc)
		aliases[alias.Name] = alias.Schema.(map[string]any)
	}
	if want := []string{
		"AccountPoolAvailability: A Pool member's availability on Account.",
		"AccountPoolMatch: The members of Account's Pool a pick keeps, or tries first, by the values own fields of Account hold; every member when absent.",
		"AccountPoolPickMember: The member of Account's Pool a pick picked: its key in its wire form, its availability, its value of the order field and whether prefer keeps it.",
	}; !slices.Equal(names, want) {
		t.Fatalf("aliases =\n%s\nwant\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}
	if values := stringsOf(aliases["AccountPoolAvailability"]["enum"]); !slices.Equal(values, []string{"open", "near", "out"}) {
		t.Errorf("AccountPoolAvailability = %v", values)
	}
	match, _ := aliases["AccountPoolMatch"]["properties"].(map[string]any)
	var members []string
	for _, name := range SortedKeys(match) {
		node := match[name].(map[string]any)
		types := stringsOf(node["type"])
		members = append(members, name+":"+strings.Join(types, "|"))
	}
	// Each member accepts its JSON type or null to match absent/null values.
	if want := []string{"active:boolean|null", "kind:string|null", "name:string|null", "owner:string|null", "rank:integer|null", "weight:number|null"}; !slices.Equal(members, want) {
		t.Errorf("AccountPoolMatch = %v, want %v", members, want)
	}
	refAt := func(schema any, path ...string) any {
		node, err := at(schema, path...)
		if err != nil {
			return err
		}
		return node[RefKey]
	}
	for _, member := range []string{"match", "prefer"} {
		if got := refAt(n.Params["pick"], "properties", member); got != "AccountPoolMatch" {
			t.Errorf("pick's %s = %v, want AccountPoolMatch", member, got)
		}
	}
	for _, op := range []string{"markOut", "reportRoom"} {
		if got := refAt(n.Results[op], "properties", "availability"); got != "AccountPoolAvailability" {
			t.Errorf("%s's availability = %v, want AccountPoolAvailability", op, got)
		}
	}
	if node, err := at(n.Results["pick"], "properties", "member"); err != nil || node[RefKey] != "AccountPoolPickMember" || node["nullable"] != true {
		t.Errorf("pick's member = %v (%v), want AccountPoolPickMember or null", node, err)
	}
	picked := aliases["AccountPoolPickMember"]
	if got := refAt(picked, "properties", "availability"); got != "AccountPoolAvailability" || picked["type"] != "object" {
		t.Errorf("AccountPoolPickMember = %v", picked)
	}
	if order, _ := at(picked, "properties", "order"); !slices.Equal(stringsOf(order["type"]), []string{"integer", "null"}) {
		t.Errorf("AccountPoolPickMember's order of a Generic.Int64 = %v, want an integer or null", order["type"])
	}
	if field := n.Fields["availability"]; field.Present || field.Schema.(map[string]any)[RefKey] != "AccountPoolAvailability" {
		t.Errorf("availability = %+v", field)
	}
	for _, name := range []string{"outUntil", "checkedAt"} {
		if field := n.Fields[name]; field.Present || field.Schema.(map[string]any)["type"] != "integer" {
			t.Errorf("%s = %+v, want epoch milliseconds, absent until set", name, field)
		}
	}
	if !slices.Equal(n.Vetoes, []string{"pool_too_large"}) {
		t.Errorf("vetoes = %v", n.Vetoes)
	}
	// A number order field orders by a number.
	document, account = poolAccounts("Generic.Float64")
	float, err := Narrow(declaration, config, Target{Schema: "accounts", Base: "AccountPool", Document: document, Instance: account})
	if err != nil {
		t.Fatal(err)
	}
	if order, _ := at(float.Aliases[2].Schema, "properties", "order"); !slices.Equal(stringsOf(order["type"]), []string{"number", "null"}) {
		t.Errorf("AccountPoolPickMember's order of a Generic.Float64 = %v, want a number or null", order["type"])
	}
}

// Lease on a table (D104): expireHolder's count of each reason is the alias
// <Base>ExpireHolderReasons, which its result names, so the API and the
// repositories name the type JobLeaseExpireHolderReasons.
func TestNarrowLeaseExpireHolder(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, _ := reg.Behavior("Lease")
	table := &ir.TypeDef{Name: "Job", Role: ir.RoleDBTable, Behaviors: []ir.BehaviorRef{{Name: "Lease", Implements: true}}}
	n, err := Narrow(declaration, json.RawMessage(`{"overridePermission": "jobs.override"}`), Target{Schema: "jobs", Base: "JobLease", Document: ir.NewSchema("jobs", ir.SchemaKindDB), Instance: table})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Aliases) != 1 || n.Aliases[0].Name != "JobLeaseExpireHolderReasons" {
		t.Fatalf("aliases = %+v, want JobLeaseExpireHolderReasons", n.Aliases)
	}
	reasons := n.Aliases[0].Schema.(map[string]any)
	properties, _ := reasons["properties"].(map[string]any)
	if got := SortedKeys(properties); !slices.Equal(got, []string{"holder", "maxHold", "ttl"}) || reasons["type"] != "object" {
		t.Errorf("JobLeaseExpireHolderReasons = %v", reasons)
	}
	if node, err := at(n.Results["expireHolder"], "properties", "reasons"); err != nil || node[RefKey] != "JobLeaseExpireHolderReasons" {
		t.Errorf("expireHolder's reasons = %v (%v)", node, err)
	}
}

// Formulas' config narrows its fields and settle to the formula fields it
// names (#1312): stale and settle's lists hold those names, settled and
// errors a record by name, and settle's values each field's own type or
// null, for a function that gives none. overridden is a record by name too,
// and recompute names the formula fields (#1319).
func TestFormulasNarrowsToTheConfigsFields(t *testing.T) {
	reg := registry.New(naming.Default())
	declaration, ok := reg.Behavior("Formulas")
	if !ok {
		t.Fatal("no Formulas declaration")
	}
	target := Target{Schema: "orders", Base: "Line", Document: ir.NewSchema("orders", ir.SchemaKindGeneral), Instance: &ir.TypeDef{Name: "Line"}}
	config := json.RawMessage(`{"fields": {"total": {"from": ["subtotal"], "function": "total"}, "subtotal": {"from": ["quantity"], "function": "subtotal"}}, "permission": "orders.compute"}`)
	n, err := Narrow(declaration, config, target)
	if err != nil {
		t.Fatal(err)
	}
	text := func(value any) string {
		out, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	const names = `{"enum":["subtotal","total"],"type":"string"}`
	stale, err := at(n.Fields["stale"].Schema)
	if err != nil || text(stale["items"]) != names || stale["description"] == nil {
		t.Errorf("stale = %s (%v), want a described list of %s", text(n.Fields["stale"].Schema), err, names)
	}
	for _, field := range []string{"settled", "errors", "overridden"} {
		properties, err := at(n.Fields[field].Schema, "properties")
		if err != nil || len(properties) != 2 || properties["subtotal"] == nil || properties["total"] == nil {
			t.Errorf("%s = %s (%v), want a record by formula field", field, text(n.Fields[field].Schema), err)
		}
	}
	values, err := at(n.Params["settle"], "properties", "values", "properties")
	if err != nil {
		t.Fatal(err)
	}
	total, _ := values["total"].(map[string]any)
	if total[RefKey] != `NonNullable<LineFields["total"]>` || total["nullable"] != true {
		t.Errorf("settle's value of total = %s, want Line's own type of it, or null", text(values["total"]))
	}
	settled, err := at(n.Results["settle"], "properties", "settled")
	if err != nil {
		t.Fatal(err)
	}
	if text(settled["items"]) != names || settled["description"] == text(stale["description"]) {
		t.Errorf("settle's settled = %s, want a list of %s under its own description", text(settled), names)
	}
	override, err := at(n.Fields["overridden"].Schema, "properties", "total")
	if err != nil || text(override["required"]) != `["by","at"]` {
		t.Errorf("overridden's total = %s (%v), want who wrote it and when", text(override), err)
	}
	asked, err := at(n.Params["recompute"], "properties", "fields")
	if err != nil || text(asked["items"]) != names {
		t.Errorf("recompute's fields = %s (%v), want a list of %s", text(asked), err, names)
	}
	given, err := at(n.Results["recompute"], "properties", "recomputed")
	if err != nil || text(given["items"]) != names {
		t.Errorf("recompute's recomputed = %s (%v), want a list of %s", text(given), err, names)
	}
}
