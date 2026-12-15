package verify

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestBehaviorCalls(t *testing.T) {
	data, err := os.ReadFile("../../../examples/engine-jobs/claim.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Declarations []json.RawMessage }
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, from, to, want string }{
		{"claim", "", "", ""},
		{"wrong anchor", `"use": "status"`, `"use": "Workflow"`, "built-in row operation"},
		{"unknown operation", `"operation": "reserve"`, `"operation": "spend"`, "built-in row operation"},
		{"missing argument", `"operation": "reserve"`, `"operation": "recordUsage"`, "missing parameter"},
		{"unknown argument", `"meter":`, `"unit":`, "unknown parameter"},
		{"wrong literal", `"running"`, "5", `parameter "to"`},
		{"undeclared parameter", `"running"`, `{"param":"next"}`, "unknown command parameter"},
		{"reference type", `"running"`, `{"result":"lease","path":"/token"}`, "expects [string]"},
		{"earlier result", `"meter": "cpuSeconds"`, `"meter": "cpuSeconds", "amount": {"result":"lease","path":"/token"}`, ""},
		{"missing return label", `"result": "lease"`, `"result": "first"`, "no earlier call"},
		{"invalid return pointer", `"path": "/token"`, `"path": "token"`, "JSON pointer"},
		{"unknown label", `"leaseFrom": "lease"`, `"leaseFrom": "other"`, "earlier Lease.acquire"},
		{"duplicate label", `"operation": "reserve"`, `"operation": "reserve", "as": "lease"`, "repeated label"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := registry.New(naming.Naming{})
			decl := strings.Replace(string(fixture.Declarations[0]), tt.from, tt.to, 1)
			err := reg.RegisterBehavior(registry.BehaviorSpec{Extension: "jobs", Declaration: json.RawMessage(decl)})
			if err != nil {
				t.Fatal(err)
			}
			schema := behaviorSchema(
				ir.BehaviorRef{Name: "jobs.Claim"},
				ir.BehaviorRef{Name: "Workflow", Config: json.RawMessage(`{"states":["queued","running"],"transitions":[{"from":"queued","to":"running"}]}`)},
				ir.BehaviorRef{Name: "Lease", Config: json.RawMessage(`{"ttlMs":30000}`)},
				ir.BehaviorRef{Name: "Budget", Config: json.RawMessage(`{"meters":{"cpuSeconds":{"limit":600,"reserve":60}}}`)},
			)
			got := strings.Join(errorStrings(Run(schema, Input{Registry: reg})), "\n")
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
