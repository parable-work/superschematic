package stackdeploy

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	dropName  = "destructive:table/product/column/name"
	dropTitle = "destructive:table/product/column/title"
	rewrite   = "blocking:table/order/column/total"
)

// gatePlans are a run's plans: shop-db moves to model v2 with two
// hazards, and orders-db, which already holds v7, has no step.
func gatePlans() []*DatabasePlan {
	return []*DatabasePlan{
		{Service: "shop-db", To: "v2", ExpandSteps: 1, ContractSteps: 2, Hazards: []Hazard{
			{ID: dropName, Class: "destructive", Reason: "drops name"},
			{ID: rewrite, Class: "blocking", Reason: "rewrites order"},
		}},
		{Service: "orders-db", To: "v7"},
	}
}

func ack(service, hazard, to string) Acknowledgment {
	return Acknowledgment{Service: service, Hazard: hazard, To: to, Reason: "reviewed"}
}

func hazardIDs(hs []Hazard) []string {
	var ids []string
	for _, h := range hs {
		ids = append(ids, h.ID)
	}
	return ids
}

// TestGateAcknowledgments: an acknowledgment of the plan's move lets its
// hazard pass, as --allow does; one of a move the plan does not make, or
// of a hazard the plan does not have, is refused, whatever --fail-on.
func TestGateAcknowledgments(t *testing.T) {
	for _, tc := range []struct {
		name      string
		gate      Gate
		unallowed []string
		problem   string
	}{
		{name: "nothing acknowledged", unallowed: []string{dropName, rewrite}},
		{name: "acknowledged", gate: Gate{Acknowledged: []Acknowledgment{ack("shop-db", dropName, "v2")}}, unallowed: []string{rewrite}},
		{name: "acknowledged and allowed", gate: Gate{Allow: []string{rewrite}, Acknowledged: []Acknowledgment{ack("shop-db", dropName, "v2")}}},
		{name: "spent: the run holds the model already", gate: Gate{Acknowledged: []Acknowledgment{ack("orders-db", dropTitle, "v7")}}, unallowed: []string{dropName, rewrite}},
		{name: "another move", gate: Gate{Acknowledged: []Acknowledgment{ack("shop-db", dropName, "v1")}},
			unallowed: []string{dropName, rewrite}, problem: "acknowledges the move to model v1, and this plan moves shop-db to v2"},
		{name: "a schema changed since a spent one", gate: Gate{Acknowledged: []Acknowledgment{ack("orders-db", dropTitle, "v6")}},
			unallowed: []string{dropName, rewrite}, problem: "the schema changed since it was acknowledged"},
		{name: "a hazard the plan does not have", gate: Gate{Acknowledged: []Acknowledgment{ack("shop-db", dropTitle, "v2")}},
			unallowed: []string{dropName, rewrite}, problem: dropTitle + " of shop-db: the plan to v2 has no such hazard"},
		{name: "a service the run does not migrate", gate: Gate{Acknowledged: []Acknowledgment{ack("billing-db", dropName, "v2")}},
			unallowed: []string{dropName, rewrite}, problem: "migrates no DB service billing-db"},
		{name: "no gate still checks", gate: Gate{FailOn: []string{}, Acknowledged: []Acknowledgment{ack("shop-db", dropName, "v1")}},
			problem: "this plan moves shop-db to v2"},
		{name: "a class not gated", gate: Gate{FailOn: []string{"destructive"}}, unallowed: []string{dropName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.gate.File = "shop-stack/acknowledgments/Staging.json"
			got, err := tc.gate.check(gatePlans())
			if ids := hazardIDs(got); !slices.Equal(ids, tc.unallowed) {
				t.Errorf("unallowed %v, want %v", ids, tc.unallowed)
			}
			for _, h := range got {
				if h.Service != "shop-db" || h.To != "v2" {
					t.Errorf("unallowed %s names service %q and model %q, want shop-db and v2", h.ID, h.Service, h.To)
				}
			}
			var acks *AcknowledgmentsError
			switch {
			case tc.problem == "" && err != nil:
				t.Errorf("check = %v", err)
			case tc.problem != "" && (!errors.As(err, &acks) || !strings.Contains(err.Error(), tc.problem)):
				t.Errorf("check = %v, want an AcknowledgmentsError containing %q", err, tc.problem)
			case tc.problem != "" && !strings.Contains(err.Error(), tc.gate.File):
				t.Errorf("the refusal does not name the file: %v", err)
			}
		})
	}
}

// TestHazardsErrorSuggestsTheAcknowledgment: a refusal with a file names
// it and prints the acknowledgments to add, which parse once a reason is
// written in.
func TestHazardsErrorSuggestsTheAcknowledgment(t *testing.T) {
	got, _ := Gate{}.check(gatePlans())
	plain := (&HazardsError{Hazards: got}).Error()
	if strings.Contains(plain, `"to"`) || !strings.Contains(plain, "--allow '<id>'") {
		t.Errorf("a refusal with no file:\n%s", plain)
	}
	msg := (&HazardsError{Hazards: got, File: "s/acknowledgments/Staging.json"}).Error()
	i := strings.Index(msg, "{")
	if i < 0 || !strings.Contains(msg, "no --allow nor s/acknowledgments/Staging.json acknowledges") {
		t.Fatalf("refusal:\n%s", msg)
	}
	acks, err := ParseAcknowledgments([]byte(msg[i:]))
	if err != nil {
		t.Fatalf("the suggested acknowledgments do not parse: %v\n%s", err, msg[i:])
	}
	if len(acks) != 2 || acks[0] != (Acknowledgment{Service: "shop-db", Hazard: dropName, To: "v2", Reason: "<why it is safe>"}) || acks[1].Hazard != rewrite {
		t.Errorf("suggested %+v", acks)
	}
}

func TestParseAcknowledgments(t *testing.T) {
	good := `{"acknowledgments": [{"service": "shop-db", "hazard": "` + dropName + `", "to": "v2", "reason": "name moved to title in #12"}]}`
	acks, err := ParseAcknowledgments([]byte(good))
	if err != nil || len(acks) != 1 || acks[0].Reason != "name moved to title in #12" {
		t.Fatalf("ParseAcknowledgments = %+v, %v", acks, err)
	}
	if acks, err := ParseAcknowledgments([]byte(`{"acknowledgments": []}`)); err != nil || len(acks) != 0 {
		t.Errorf("an empty list = %+v, %v", acks, err)
	}
	for _, tc := range []struct{ name, data, want string }{
		{"not JSON", `acknowledgments:`, "not an acknowledgments file"},
		{"an unknown member", `{"acknowledgments": [{"service": "shop-db", "hazard": "` + dropName + `", "to": "v2", "reason": "r", "environment": "Live"}]}`, `unknown field "environment"`},
		{"an unknown top-level member", `{"acks": []}`, `unknown field "acks"`},
		{"no reason", `{"acknowledgments": [{"service": "shop-db", "hazard": "` + dropName + `", "to": "v2", "reason": " "}]}`, "acknowledgment 1 has no reason"},
		{"no model", `{"acknowledgments": [{"service": "shop-db", "hazard": "` + dropName + `", "reason": "r"}]}`, "acknowledgment 1 has no to"},
		{"no class", `{"acknowledgments": [{"service": "shop-db", "hazard": "table/product/column/name", "to": "v2", "reason": "r"}]}`, "is no hazard id"},
		{"an unknown class", `{"acknowledgments": [{"service": "shop-db", "hazard": "dangerous:table/x", "to": "v2", "reason": "r"}]}`, "is no hazard id"},
		{"twice", `{"acknowledgments": [{"service": "shop-db", "hazard": "` + dropName + `", "to": "v2", "reason": "r"}, {"service": "shop-db", "hazard": "` + dropName + `", "to": "v3", "reason": "r"}]}`, "acknowledged twice"},
		{"two values", good + good, "more than one JSON value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseAcknowledgments([]byte(tc.data)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ParseAcknowledgments = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestReadAcknowledgments(t *testing.T) {
	envs := []string{"Staging", "Live"}
	root := t.TempDir()
	dir := filepath.Join(root, AcknowledgmentsDir)

	// No directory, then no file: nothing acknowledged, and the path the
	// refusal names.
	acks, file, err := ReadAcknowledgments(dir, "Live", envs)
	if err != nil || acks != nil || file != filepath.Join(dir, "Live.json") {
		t.Fatalf("no directory: %v, %q, %v", acks, file, err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Staging.json", `{"acknowledgments": [{"service": "shop-db", "hazard": "`+dropName+`", "to": "v2", "reason": "r"}]}`)
	if acks, _, err := ReadAcknowledgments(dir, "Live", envs); err != nil || acks != nil {
		t.Errorf("no file for Live: %v, %v", acks, err)
	}
	if acks, file, err := ReadAcknowledgments(dir, "Staging", envs); err != nil || len(acks) != 1 || file != filepath.Join(dir, "Staging.json") {
		t.Errorf("Staging: %v, %q, %v", acks, file, err)
	}

	write("Live.json", `{"acknowledgments": [{"service": "shop-db"}]}`)
	if _, _, err := ReadAcknowledgments(dir, "Live", envs); err == nil || !strings.Contains(err.Error(), "Live.json: acknowledgment 1 has no hazard, to, reason") {
		t.Errorf("a malformed file = %v", err)
	}

	// Any other entry, read for any environment, is refused.
	for _, name := range []string{"Production.json", "Live.yaml", "README.md"} {
		write(name, "{}")
		if _, _, err := ReadAcknowledgments(dir, "Staging", envs); err == nil || !strings.Contains(err.Error(), "holds "+name) || !strings.Contains(err.Error(), "its environments: Staging, Live") {
			t.Errorf("%s: %v", name, err)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "Live.json.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadAcknowledgments(dir, "Staging", envs); err == nil || !strings.Contains(err.Error(), "holds Live.json.d") {
		t.Errorf("a directory: %v", err)
	}
}
