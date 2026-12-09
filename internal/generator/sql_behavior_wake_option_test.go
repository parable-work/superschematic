package generator

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/registry"
)

// TestOutputsSQLBehaviorWake: outputs.sql.behaviorWake names the schema of
// the database's wake table (#1095), which SQLOptions hands sqlgen, for a
// build and a migration plan alike. A service that says nothing gets no
// wake table; a block with no schema, an unknown member, or a name that is
// no lowercase Postgres schema name is refused.
func TestOutputsSQLBehaviorWake(t *testing.T) {
	reg, err := assembleCore(naming.Default())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &schemaconfig.SchemaConfig{Name: "desk-db", Kind: "DB"}
	parsed, err := registry.ParseOutputs(map[string]any{"sql": map[string]any{"behaviorWake": map[string]any{"schema": "coordination"}}}, reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := SQLOptions(cfg, parsed, nil, naming.Default()).BehaviorWakeSchema; got != "coordination" {
		t.Errorf("BehaviorWakeSchema = %q, want coordination", got)
	}
	for name, outputs := range map[string]map[string]any{
		"no outputs.sql": {},
		"an empty block": {"sql": map[string]any{}},
	} {
		parsed, err := registry.ParseOutputs(outputs, reg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := SQLOptions(cfg, parsed, nil, naming.Default()).BehaviorWakeSchema; got != "" {
			t.Errorf("%s: the options name the wake schema %q, want none", name, got)
		}
	}
	for name, wake := range map[string]any{
		"no schema":            map[string]any{},
		"an empty schema":      map[string]any{"schema": ""},
		"a schema in capitals": map[string]any{"schema": "Coordination"},
		"a schema with a dash": map[string]any{"schema": "co-ordination"},
		"a schema too long":    map[string]any{"schema": strings.Repeat("a", 64)},
		"an unknown member":    map[string]any{"schema": "coordination", "table": "wake"},
		"a name alone":         "coordination",
	} {
		if _, err := registry.ParseOutputs(map[string]any{"sql": map[string]any{"behaviorWake": wake}}, reg); err == nil {
			t.Errorf("%s: outputs.sql.behaviorWake %#v was not refused", name, wake)
		}
	}
	var none *registry.Outputs
	if none.SQLBehaviorWakeSchema() != "" {
		t.Error("no outputs name a wake schema")
	}
}
