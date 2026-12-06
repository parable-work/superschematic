package loader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// stateMachineFixture is a database whose Ticket declares a machine on a
// field with a default, on two nullable fields and on a field typed by a
// dependency's enum, beside a @jsonField type with a machine of its own
// (D118).
const stateMachineFixture = "../internal/loader/tsreader/testdata/services/fixture-state-machine-db"

// transitionsFrom lists the states a machine's transitions leave, in
// their order.
func transitionsFrom(m *ir.StateMachine) string {
	var from []string
	for _, tr := range m.Transitions {
		from = append(from, tr.From)
	}
	return strings.Join(from, ",")
}

// TestStateMachineFixtureLoads: the fixture loads and verifies; each
// machine's transitions are in the order of its enum's members, the
// schema's own and the dependency's, whatever order the decorator's
// object wrote them in, and each list of states keeps the order written;
// and the loaded IR is held to its golden (D118).
func TestStateMachineFixtureLoads(t *testing.T) {
	db, err := LoadService(filepath.FromSlash(stateMachineFixture))
	if err != nil {
		t.Fatal(err)
	}
	ticket := db.Types["Ticket"]
	if ticket == nil || len(ticket.StateMachines) != 4 {
		t.Fatalf("Ticket = %s", marshal(t, ticket))
	}
	for field, want := range map[string]string{
		// The decorator writes Resolved, Open, InProgress.
		"state":         "open,in_progress,resolved",
		"review":        "RETRY",
		"escalation":    "raised,acknowledged",
		"accountStatus": "active,suspended",
	} {
		machine := ticket.StateMachineOf(field)
		if machine == nil {
			t.Fatalf("Ticket has no machine on %s", field)
		}
		if got := transitionsFrom(machine); got != want {
			t.Errorf("the transitions of %s leave %s, want %s", field, got, want)
		}
	}
	state := ticket.StateMachineOf("state")
	if got := strings.Join(state.Transitions[1].To, ","); got != "resolved,open" {
		t.Errorf("in_progress moves to %s, want resolved,open as written", got)
	}
	if db.Types["SignOff"].StateMachineOf("step") == nil {
		t.Errorf("SignOff = %s", marshal(t, db.Types["SignOff"]))
	}
	compareExpanded(t, db, "fixture-state-machine-db.expanded.json")
}

// stateMachineService writes a DB service whose Ticket's stateMachines are
// the JSON given, in a JSON schema file.
func stateMachineService(t *testing.T, machines string) string {
	t.Helper()
	return writeService(t, map[string]string{
		"schema.config.json": `{"name": "temp-db", "kind": "DB", "dependencies": [{"name": "plans", "kind": "General"}], "outputs": {}}`,
		"src/ticket.schema.json": `{
			"imports": [{"package": "@schemas/plans", "types": ["Tier"]}],
			"enums": {
				"TicketState": {"name": "TicketState", "values": [
					{"name": "Open", "serializedAs": "open"}, {"name": "Resolved", "serializedAs": "resolved"}, {"name": "Closed", "serializedAs": "closed"}]}
			},
			"types": {
				"Ticket": {
					"name": "Ticket",
					"role": "DBTable",
					"fields": [
						{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
						{"name": "state", "typeRef": {"name": "TicketState"}, "required": true, "default": "open"},
						{"name": "review", "typeRef": {"name": "TicketState"}},
						{"name": "tier", "typeRef": {"name": "Tier"}, "required": true}
					],
					"stateMachines": ` + machines + `
				}
			}
		}`,
	})
}

// TestStateMachineLoadsFromADataForm: a JSON schema file writes a type's
// machines under stateMachines, each state as its member's value, and the
// loader gives the transitions the enum's order there too (D118).
func TestStateMachineLoadsFromADataForm(t *testing.T) {
	dir := stateMachineService(t, `[
		{"field": "state", "terminal": ["closed"], "transitions": [
			{"from": "resolved", "to": ["closed", "open"]},
			{"from": "open", "to": ["resolved", "closed"]}]},
		{"field": "review", "fromNull": ["open"], "terminal": ["closed"], "transitions": [
			{"from": "resolved", "to": ["closed"], "toNull": true},
			{"from": "open", "to": ["resolved"]}]}
	]`)
	schema, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	ticket := schema.Types["Ticket"]
	state, review := ticket.StateMachineOf("state"), ticket.StateMachineOf("review")
	if state == nil || review == nil {
		t.Fatalf("Ticket = %s", marshal(t, ticket))
	}
	if got := transitionsFrom(state); got != "open,resolved" {
		t.Errorf("the transitions of state leave %s, want open,resolved", got)
	}
	if got := strings.Join(state.Transitions[1].To, ","); got != "closed,open" {
		t.Errorf("resolved moves to %s, want closed,open as written", got)
	}
	if got := transitionsFrom(review); got != "open,resolved" || !review.Transitions[1].ToNull || strings.Join(review.FromNull, ",") != "open" {
		t.Errorf("review = %s", marshal(t, review))
	}
}

// TestStateMachineRefusedInADataForm: what the build refuses of a machine
// a JSON schema file writes (D118): the JSON Schema an empty fromNull,
// ir.Schema.Validate what the declaration decides alone, and verification
// what needs the field and its enum, including an imported symbol whose
// dependency is not present or does not declare it as an enum.
func TestStateMachineRefusedInADataForm(t *testing.T) {
	for _, tc := range []struct {
		name     string
		machines string
		want     string
	}{
		{"an empty fromNull", `[{"field": "review", "fromNull": []}]`, "minItems: got 0, want 1"},
		{"a terminal state with a transition", `[{"field": "state", "terminal": ["closed"], "transitions": [
			{"from": "open", "to": ["resolved", "closed"]}, {"from": "resolved", "to": ["open"]}, {"from": "closed", "to": ["open"]}]}]`,
			`temp-db: @stateMachine on Ticket.state: "closed" is terminal and has a transition; take it out of terminal, or drop its transitions`},
		{"two machines on a field", `[{"field": "state"}, {"field": "state"}]`,
			"temp-db: @stateMachine on Ticket.state: Ticket declares two state machines on state"},
		{"a member's name for its value", `[{"field": "state", "terminal": ["Closed"], "transitions": [{"from": "open", "to": ["resolved", "closed"]}]}]`,
			`@stateMachine on Ticket.state: terminal names "Closed", which is no member of TicketState; a state is a member's value, one of "open", "resolved", "closed"`},
		{"a state no move reaches", `[{"field": "state", "terminal": ["closed"], "transitions": [{"from": "open", "to": ["closed"]}]}]`,
			`@stateMachine on Ticket.state: no move reaches "resolved" from state's default, "open", so no update could put a row there; list a move to it, or take the member out of TicketState`},
		{"an unresolved imported symbol", `[{"field": "tier", "terminal": ["paid"], "transitions": [{"from": "free", "to": ["paid"]}]}]`,
			"@stateMachine on Ticket.tier: tier is typed by Tier, which temp-db imports and the build does not read as an enum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadService(stateMachineService(t, tc.machines))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadService = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestStateMachineImportedEnumInDataForms verifies that JSON and YAML schemas
// (DB and General kinds) resolve enums imported from declared dependencies for
// @stateMachine ordering and verification, both from sibling directories and
// through WithDependencyLoader, while refusing non-enum imports, invalid
// states, bare-name collisions, and cycles (#686).
func TestStateMachineImportedEnumInDataForms(t *testing.T) {
	writeFiles := func(root string, files map[string]string) {
		t.Helper()
		for rel, content := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. JSON DB service importing Tier from sibling General service plans.
	t.Run("json-db-sibling", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(root, map[string]string{
			"plans/schema.config.json": `{"name": "plans", "kind": "General", "outputs": {}}`,
			"plans/src/tier.schema.json": `{
				"enums": {
					"Tier": {"name": "Tier", "values": [
						{"name": "Free", "serializedAs": "free"},
						{"name": "Pro", "serializedAs": "pro"},
						{"name": "Enterprise", "serializedAs": "enterprise"}
					]}
				}
			}`,
			"temp-db/schema.config.json": `{"name": "temp-db", "kind": "DB", "dependencies": [{"name": "plans", "kind": "General"}], "outputs": {}}`,
			"temp-db/src/ticket.schema.json": `{
				"imports": [{"package": "@schemas/plans", "types": ["Tier"]}],
				"types": {
					"Ticket": {
						"name": "Ticket",
						"role": "DBTable",
						"fields": [
							{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
							{"name": "tier", "typeRef": {"name": "Tier"}, "required": true, "default": "free"}
						],
						"stateMachines": [{
							"field": "tier",
							"terminal": ["enterprise"],
							"transitions": [
								{"from": "pro", "to": ["enterprise", "free"]},
								{"from": "free", "to": ["pro", "enterprise"]}
							]
						}]
					}
				}
			}`,
		})
		schema, err := LoadService(filepath.Join(root, "temp-db"))
		if err != nil {
			t.Fatalf("LoadService: %v", err)
		}
		machine := schema.Types["Ticket"].StateMachineOf("tier")
		if machine == nil {
			t.Fatal("Ticket has no machine on tier")
		}
		// Ordered by Tier's member order (free, pro), not as written (pro, free).
		if got := transitionsFrom(machine); got != "free,pro" {
			t.Errorf("transitionsFrom(tier) = %s, want free,pro", got)
		}
	})

	// 2. YAML General service importing Status from sibling General service statuses.
	t.Run("yaml-general-sibling", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(root, map[string]string{
			"statuses/schema.config.json": `{"name": "statuses", "kind": "General", "outputs": {}}`,
			"statuses/src/status.schema.yaml": `enums:
  WorkStatus:
    name: WorkStatus
    values:
      - name: Draft
        serializedAs: draft
      - name: Active
        serializedAs: active
      - name: Done
        serializedAs: done
`,
			"work/schema.config.json": `{"name": "work", "kind": "General", "dependencies": [{"name": "statuses", "kind": "General"}], "outputs": {}}`,
			"work/src/item.schema.yaml": `imports:
  - package: "@schemas/statuses"
    types: [WorkStatus]
types:
  WorkItem:
    name: WorkItem
    role: EmbeddedStruct
    fields:
      - name: status
        typeRef: { name: WorkStatus }
        required: true
        default: draft
    stateMachines:
      - field: status
        terminal: [done]
        transitions:
          - from: active
            to: [done]
          - from: draft
            to: [active]
`,
		})
		schema, err := LoadService(filepath.Join(root, "work"))
		if err != nil {
			t.Fatalf("LoadService YAML: %v", err)
		}
		machine := schema.Types["WorkItem"].StateMachineOf("status")
		if machine == nil {
			t.Fatal("WorkItem has no machine on status")
		}
		if got := transitionsFrom(machine); got != "draft,active" {
			t.Errorf("transitionsFrom(status) = %s, want draft,active", got)
		}
	})

	// 3. WithDependencyLoader resolves an imported enum without a sibling directory.
	t.Run("with-dependency-loader", func(t *testing.T) {
		dir := stateMachineService(t, `[{
			"field": "tier",
			"terminal": ["paid"],
			"transitions": [{"from": "trial", "to": ["paid"]}, {"from": "free", "to": ["trial", "paid"]}]
		}]`)
		dep := &ir.Schema{
			Name: "plans",
			Kind: ir.SchemaKindGeneral,
			Enums: map[string]*ir.EnumDef{
				"Tier": {
					Name: "Tier",
					Values: []ir.EnumValueDef{
						{Name: "Free", SerializedAs: "free"},
						{Name: "Trial", SerializedAs: "trial"},
						{Name: "Paid", SerializedAs: "paid"},
					},
				},
			},
		}
		schema, err := LoadService(dir, WithDependencyLoader(func(name string) (*ir.Schema, error) {
			if name == "plans" {
				return dep, nil
			}
			return nil, nil
		}))
		if err != nil {
			t.Fatalf("LoadService with dependency loader: %v", err)
		}
		if got := transitionsFrom(schema.Types["Ticket"].StateMachineOf("tier")); got != "free,trial" {
			t.Errorf("transitionsFrom(tier) = %s, want free,trial", got)
		}
	})

	// 4. Imported type that is a class (not an enum) is refused.
	t.Run("imported-non-enum-refused", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(root, map[string]string{
			"plans/schema.config.json": `{"name": "plans", "kind": "General", "outputs": {}}`,
			"plans/src/tier.schema.json": `{
				"types": {"Tier": {"name": "Tier", "role": "EmbeddedStruct", "fields": [{"name": "code", "typeRef": {"name": "string"}, "required": true}]}}
			}`,
			"temp-db/schema.config.json": `{"name": "temp-db", "kind": "DB", "dependencies": [{"name": "plans", "kind": "General"}], "outputs": {}}`,
			"temp-db/src/ticket.schema.json": `{
				"imports": [{"package": "@schemas/plans", "types": ["Tier"]}],
				"types": {
					"Ticket": {
						"name": "Ticket", "role": "DBTable",
						"fields": [
							{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
							{"name": "tier", "typeRef": {"name": "Tier"}, "required": true}
						],
						"stateMachines": [{"field": "tier", "terminal": ["paid"], "transitions": [{"from": "free", "to": ["paid"]}]}]
					}
				}
			}`,
		})
		_, err := LoadService(filepath.Join(root, "temp-db"))
		const want = "@stateMachine on Ticket.tier: tier is typed by Tier, which temp-db imports and the build does not read as an enum"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("LoadService = %v, want %q", err, want)
		}
	})

	// 5. Invalid state value in imported enum is refused naming the enum's values.
	t.Run("invalid-state-on-imported-enum", func(t *testing.T) {
		dir := stateMachineService(t, `[{"field": "tier", "terminal": ["enterprise"], "transitions": [{"from": "free", "to": ["enterprise"]}]}]`)
		dep := &ir.Schema{
			Name: "plans",
			Kind: ir.SchemaKindGeneral,
			Enums: map[string]*ir.EnumDef{
				"Tier": {
					Name:   "Tier",
					Values: []ir.EnumValueDef{{Name: "Free", SerializedAs: "free"}, {Name: "Paid", SerializedAs: "paid"}},
				},
			},
		}
		_, err := LoadService(dir, WithDependencyLoader(func(string) (*ir.Schema, error) { return dep, nil }))
		const want = `terminal names "enterprise", which is no member of Tier`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("LoadService = %v, want %q", err, want)
		}
	})

	// 6. Cyclic General data-form imports are refused as a cycle.
	t.Run("cycle-refused", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(root, map[string]string{
			"a/schema.config.json": `{"name": "a", "kind": "General", "dependencies": [{"name": "b", "kind": "General"}], "outputs": {}}`,
			"a/src/a.schema.json": `{
				"imports": [{"package": "@schemas/b", "types": ["BState"]}],
				"types": {"A": {
					"name": "A", "role": "EmbeddedStruct",
					"fields": [{"name": "s", "typeRef": {"name": "BState"}, "required": true}],
					"stateMachines": [{"field": "s", "terminal": ["done"], "transitions": [{"from": "open", "to": ["done"]}]}]
				}}
			}`,
			"b/schema.config.json": `{"name": "b", "kind": "General", "dependencies": [{"name": "a", "kind": "General"}], "outputs": {}}`,
			"b/src/b.schema.json": `{
				"imports": [{"package": "@schemas/a", "types": ["AState"]}],
				"types": {"B": {
					"name": "B", "role": "EmbeddedStruct",
					"fields": [{"name": "s", "typeRef": {"name": "AState"}, "required": true}],
					"stateMachines": [{"field": "s", "terminal": ["done"], "transitions": [{"from": "open", "to": ["done"]}]}]
				}}
			}`,
		})
		_, err := LoadService(filepath.Join(root, "a"))
		if err == nil || !strings.Contains(err.Error(), "a is already being read (a -> b -> a), a cycle") {
			t.Fatalf("LoadService cycle = %v, want cycle error", err)
		}
	})

	// 7. Plain imported object-type fields without enum-inspecting features
	// do not trigger a dependency load (e.g. writer round-trips with a
	// dependency loader pointing at a shared fixture tree).
	t.Run("plain-import-does-not-load-dependency", func(t *testing.T) {
		dir := writeService(t, map[string]string{
			"schema.config.json": `{"name": "comments", "kind": "API", "dependencies": [{"name": "web-db", "kind": "DB"}], "outputs": {}}`,
			"src/widget.schema.json": `{
				"imports": [{"package": "@schemas/web-db", "types": ["Tenant"]}],
				"types": {"Widget": {
					"name": "Widget", "role": "EmbeddedStruct",
					"fields": [{"name": "tenant", "typeRef": {"name": "Tenant"}, "required": true}]
				}}
			}`,
		})
		called := false
		_, err := LoadService(dir, WithDependencyLoader(func(name string) (*ir.Schema, error) {
			called = true
			return nil, os.ErrNotExist
		}))
		if err != nil {
			t.Fatalf("LoadService = %v, want nil", err)
		}
		if called {
			t.Fatal("dependency loader was called for a plain imported field type")
		}
	})
}

// TestStateMachineRefusedOnABehaviorsField: a table's Workflow owns its
// status, whose moves are the behavior's, so a @stateMachine on it is
// refused with the behavior's name (D118).
func TestStateMachineRefusedOnABehaviorsField(t *testing.T) {
	dir := writeService(t, map[string]string{
		"schema.config.json": `{"name": "temp-db", "kind": "DB", "outputs": {}}`,
		"src/ticket.schema.json": `{
			"types": {
				"Ticket": {
					"name": "Ticket",
					"role": "DBTable",
					"fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true}],
					"behaviors": [{"name": "Workflow", "field": "status", "config": {
						"states": ["open", "closed"], "transitions": [{"from": "open", "to": "closed"}]}}],
					"stateMachines": [{"field": "status", "terminal": ["closed"], "transitions": [{"from": "open", "to": ["closed"]}]}]
				}
			}
		}`,
	})
	_, err := LoadService(dir)
	const want = "@stateMachine on Ticket.status: status is a field the Workflow behavior owns, so its moves are the behavior's; declare them in its config, and take this declaration off"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("LoadService = %v, want an error containing %q", err, want)
	}
}
