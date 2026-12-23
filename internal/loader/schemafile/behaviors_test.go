package schemafile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/registry"
)

const ratingConfigSchema = `{"type":"object","required":["maxStars"],"additionalProperties":false,"properties":{"maxStars":{"type":"integer","minimum":3,"maximum":10}}}`

// behaviorRegistry is the core registry plus two behaviors of an "acme"
// extension: acme.Rating takes a required config, acme.Flag takes none.
func behaviorRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := registry.New(naming.Default())
	for _, decl := range []string{
		`{"name":"acme.Rating","configSchema":` + ratingConfigSchema + `}`,
		`{"name":"acme.Flag"}`,
	} {
		if err := reg.RegisterBehavior(registry.BehaviorSpec{Extension: "acme", Declaration: json.RawMessage(decl)}); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func typeWithBehaviors(behaviors string) []byte {
	return []byte(`{"name": "Product", "role": "EmbeddedStruct", "behaviors": ` + behaviors + `}`)
}

// DefinitionFor closes BehaviorRef to the registered behaviors: the name is
// one of them, and each behavior's config is held to its config schema, as
// a decorator's argument is held to its Args.
func TestDefinitionForComposesBehaviors(t *testing.T) {
	reg := behaviorRegistry(t)
	data, err := DefinitionFor(reg)
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	var def any
	if err := json.Unmarshal(root.Defs["BehaviorRef"], &def); err != nil {
		t.Fatal(err)
	}
	compact, _ := json.Marshal(def)
	for _, want := range []string{
		`"name":{"enum":["Aliased","Approvals","Assignment","Blueprint","Budget","Calendar","Checklist","Collaborative","Comments","Constants","Dependencies","Derived","EffectiveDates","Evidence","ExternalAction","Formulas","Holds","Lease","Moderation","Numbering","Ordered","Payments","Pool","Presence","Provenance","Reactions","Reconcile","Recurrence","Retries","Revisions","Rollups","Schedules","Seats","ServiceClock","StateRules","Stock","Timers","Tree","Waitlist","Workflow","acme.Flag","acme.Rating"],"type":"string"}`,
		`{"if":{"properties":{"name":{"const":"acme.Flag"}}},"then":{"properties":{"config":{"additionalProperties":false,"type":"object"}}}}`,
		`{"if":{"properties":{"name":{"const":"acme.Rating"}}},"then":{"properties":{"config":{"additionalProperties":false,"properties":{"maxStars":{"maximum":10,"minimum":3,"type":"integer"}},"required":["maxStars"],"type":"object"}},"required":["config"]}}`,
	} {
		if !strings.Contains(string(compact), want) {
			t.Errorf("BehaviorRef = %s\nwant it to contain %s", compact, want)
		}
	}

	// The composed schema itself, without the readers' named checks, is
	// what an editor validates against.
	for _, test := range []struct {
		behaviors string
		ok        bool
	}{
		{`[{"name": "acme.Rating", "config": {"maxStars": 5}}, {"name": "acme.Flag"}]`, true},
		{`[{"name": "acme.Flag", "config": {}}]`, true},
		{`[{"name": "acme.Ghost"}]`, false},
		{`[{"name": "acme.Rating", "config": {"maxStars": 2}}]`, false},
		{`[{"name": "acme.Rating"}]`, false},
		{`[{"name": "acme.Flag", "config": {"on": true}}]`, false},
		{`[{"name": "acme.Flag", "extra": 1}]`, false},
		// A field-anchored use names its anchor field (D103).
		{`[{"name": "acme.Rating", "field": "stars", "config": {"maxStars": 5}}]`, true},
		{`[{"name": "acme.Flag", "field": 1}]`, false},
	} {
		err := validateAgainstDef(reg, typeWithBehaviors(test.behaviors), "TypeDef", "product.schema.json")
		if (err == nil) != test.ok {
			t.Errorf("%s: err = %v, want ok = %v", test.behaviors, err, test.ok)
		}
	}
	// The core's own schema admits the core's behaviors, each config held
	// to its declaration, and no extension's.
	for _, test := range []struct {
		behaviors string
		ok        bool
	}{
		{`[{"name": "Workflow", "config": {"states": ["open", "done"], "transitions": [{"from": "open", "to": "done"}]}}, {"name": "Comments"}, {"name": "Revisions"}]`, true},
		{`[{"name": "Workflow", "field": "status", "config": {"states": ["open", "todo", "done"], "transitions": [{"from": ["open", "todo"], "to": ["done"]}]}}]`, true},
		{`[{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": [], "to": "done"}]}}]`, false},
		{`[{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": ["open", "open"], "to": "done"}]}}]`, false},
		{`[{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": [1], "to": "done"}]}}]`, false},
		{`[{"name": "Revisions", "config": {"review": {"permission": "documents.review"}}}]`, true},
		{`[{"name": "Workflow"}]`, false},
		{`[{"name": "Workflow", "config": {"states": [], "transitions": []}}]`, false},
		{`[{"name": "Comments", "config": {"maxLength": 10}}]`, false},
		{`[{"name": "acme.Flag"}]`, false},
	} {
		err := validateAgainstDef(core(), typeWithBehaviors(test.behaviors), "TypeDef", "product.schema.json")
		if (err == nil) != test.ok {
			t.Errorf("core %s: err = %v, want ok = %v", test.behaviors, err, test.ok)
		}
	}
}

// The readers name the type and the behavior when an entry is refused, and
// store each config canonically.
func TestDecodeBehaviors(t *testing.T) {
	reg := behaviorRegistry(t)
	doc, err := DecodeWith(typeWithBehaviors(`[{"name": "acme.Rating", "config": { "maxStars" : 5.0e0 }}, {"name": "acme.Flag", "config": {}}]`), "product.schema.json", reg)
	if err != nil {
		t.Fatal(err)
	}
	refs := doc.Types["Product"].Behaviors
	if len(refs) != 2 || string(refs[0].Config) != `{"maxStars":5.0e0}` || refs[1].Config != nil {
		t.Fatalf("behaviors = %+v", refs)
	}

	for _, test := range []struct {
		reg       *registry.Registry
		behaviors string
		want      string
	}{
		{reg, `[{"name": "acme.Ghost"}]`, `product.schema.json: behavior "acme.Ghost" on type "Product" is not a registered behavior (registered: Aliased, Approvals, Assignment, Blueprint, Budget, Calendar, Checklist, Collaborative, Comments, Constants, Dependencies, Derived, EffectiveDates, Evidence, ExternalAction, Formulas, Holds, Lease, Moderation, Numbering, Ordered, Payments, Pool, Presence, Provenance, Reactions, Reconcile, Recurrence, Retries, Revisions, Rollups, Schedules, Seats, ServiceClock, StateRules, Stock, Timers, Tree, Waitlist, Workflow, acme.Flag, acme.Rating)`},
		{core(), `[{"name": "acme.Flag"}]`, `product.schema.json: behavior "acme.Flag" on type "Product" is not a registered behavior (registered: Aliased, Approvals, Assignment, Blueprint, Budget, Calendar, Checklist, Collaborative, Comments, Constants, Dependencies, Derived, EffectiveDates, Evidence, ExternalAction, Formulas, Holds, Lease, Moderation, Numbering, Ordered, Payments, Pool, Presence, Provenance, Reactions, Reconcile, Recurrence, Retries, Revisions, Rollups, Schedules, Seats, ServiceClock, StateRules, Stock, Timers, Tree, Waitlist, Workflow)`},
		{reg, `[{"name": "acme.Rating", "config": {"maxStars": 12}}]`, `product.schema.json: type "Product": behavior acme.Rating config: `},
		{reg, `[{"name": "acme.Rating"}]`, `product.schema.json: type "Product": behavior acme.Rating config: `},
		{reg, `[{"name": "acme.Flag", "config": {"on": true}}]`, `product.schema.json: type "Product": behavior acme.Flag takes no config`},
		// A behavior D103 folds into a schema feature is no registered one
		// (D103, #587), and the refusal names what replaces it.
		{core(), `[{"name": "Links", "config": {"links": {"project": {"schema": "projects"}}}}]`, `product.schema.json: type "Product" composes Links, which is no longer a behavior (D103): a relation replaces it`},
		{core(), `[{"name": "Queue"}]`, `product.schema.json: type "Product" composes Queue, which is no longer a behavior (D103): @queue replaces it`},
	} {
		_, err := DecodeWith(typeWithBehaviors(test.behaviors), "product.schema.json", test.reg)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: err = %v, want %q", test.behaviors, err, test.want)
		}
	}

	// The document form checks each type's entries the same way.
	_, err = DecodeWith([]byte(`{"types": {"Product": {"name": "Product", "role": "EmbeddedStruct", "behaviors": [{"name": "acme.Ghost"}]}}}`), "doc.schema.json", reg)
	if err == nil || !strings.Contains(err.Error(), `behavior "acme.Ghost" on type "Product" is not a registered behavior`) {
		t.Errorf("document form: err = %v", err)
	}
}

// TestDecodeWorkflowShortTransitions verifies short-form Workflow transition
// lists (from/to as arrays) in JSON schema files (D109): field-anchored and
// table-implemented uses expand into canonical plain transitions, general
// @behavior uses without field or implements stay on the plain schema, and
// invalid short-form lists fail with clear messages.
func TestDecodeWorkflowShortTransitions(t *testing.T) {
	shortConfig := `{
		"states": ["backlog", "todo", "started", "done", "canceled"],
		"transitions": [
			{"from": ["backlog", "todo", "started"], "to": ["backlog", "todo", "started"]},
			{"from": ["backlog", "todo", "started"], "to": ["done", "canceled"], "permission": "issues.close"},
			{"from": "done", "to": "todo"}
		],
		"outcomes": {"canceled": "neutral"}
	}`
	wantConfig := `{"outcomes":{"canceled":"neutral"},"states":["backlog","todo","started","done","canceled"],"transitions":[` +
		`{"from":"backlog","to":"todo"},{"from":"backlog","to":"started"},` +
		`{"from":"todo","to":"backlog"},{"from":"todo","to":"started"},` +
		`{"from":"started","to":"backlog"},{"from":"started","to":"todo"},` +
		`{"from":"backlog","permission":"issues.close","to":"done"},{"from":"backlog","permission":"issues.close","to":"canceled"},` +
		`{"from":"todo","permission":"issues.close","to":"done"},{"from":"todo","permission":"issues.close","to":"canceled"},` +
		`{"from":"started","permission":"issues.close","to":"done"},{"from":"started","permission":"issues.close","to":"canceled"},` +
		`{"from":"done","to":"todo"}]}`

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{
			name:    "single type file field-anchored",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": ` + shortConfig + `}]}`,
		},
		{
			name:    "document form field-anchored",
			payload: `{"types": {"Issue": {"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": ` + shortConfig + `}]}}}`,
		},
		{
			name:    "implements true",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "implements": true, "config": ` + shortConfig + `}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Decode([]byte(tc.payload), "issue.schema.json")
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			got := string(doc.Types["Issue"].Behaviors[0].Config)
			if got != wantConfig {
				t.Errorf("config =\n%s\nwant\n%s", got, wantConfig)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "empty from array",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": [], "to": "done"}]}}]}`,
			want:    `issue.schema.json: type "Issue": behavior Workflow config: the transition from [] to "done" lists no state in from`,
		},
		{
			name:    "empty to array",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": "open", "to": []}]}}]}`,
			want:    `issue.schema.json: type "Issue": behavior Workflow config: the transition from "open" to [] lists no state in to`,
		},
		{
			name:    "duplicate state in from array",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": ["open", "open"], "to": "done"}]}}]}`,
			want:    `issue.schema.json: type "Issue": behavior Workflow config: the transition from ["open", "open"] to "done" lists "open" twice in from`,
		},
		{
			name:    "self-only move",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["open", "done"], "transitions": [{"from": ["open"], "to": ["open"]}]}}]}`,
			want:    `issue.schema.json: type "Issue": behavior Workflow config: the transition from ["open"] to ["open"] makes no move`,
		},
		{
			name:    "duplicate move across transitions",
			payload: `{"name": "Issue", "role": "DBTable", "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["backlog", "todo", "done"], "transitions": [{"from": "todo", "to": "done"}, {"from": ["backlog", "todo"], "to": "done"}]}}]}`,
			want:    `issue.schema.json: type "Issue": behavior Workflow config: the transition from "todo" to "done" is listed twice`,
		},
		{
			name:    "general @behavior without field or implements rejects transition lists",
			payload: `{"name": "Document", "role": "EmbeddedStruct", "behaviors": [{"name": "Workflow", "config": {"states": ["open", "todo", "done"], "transitions": [{"from": ["open", "todo"], "to": "done"}]}}]}`,
			want:    `issue.schema.json: type "Document": behavior Workflow config:`,
		},
		{
			name:    "empty field string does not enable transition lists",
			payload: `{"name": "Document", "role": "EmbeddedStruct", "behaviors": [{"name": "Workflow", "field": "", "config": {"states": ["open", "todo", "done"], "transitions": [{"from": ["open", "todo"], "to": "done"}]}}]}`,
			want:    `issue.schema.json: type "Document": behavior Workflow config:`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode([]byte(tc.payload), "issue.schema.json")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
