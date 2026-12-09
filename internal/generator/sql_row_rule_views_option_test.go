package generator

import (
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/registry"
)

// TestOutputsSQLRowRuleViews: outputs.sql.rowRuleViews gives a table a row
// rule in a @tableOperation's words (#1097), which SQLOptions hands
// sqlgen. An entry with no member, an unknown member or a permission with
// a space around it is refused.
func TestOutputsSQLRowRuleViews(t *testing.T) {
	reg, err := assembleCore(naming.Default())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := registry.ParseOutputs(map[string]any{"sql": map[string]any{"rowRuleViews": map[string]any{
		"Memo":     map[string]any{"by": []any{"owner", "team.handle"}, "overridePermission": "memos.admin"},
		"Incident": map[string]any{"by": []any{"seat:commander"}},
	}}}, reg)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]sqlgen.RowRule{
		"Memo":     {By: []string{"owner", "team.handle"}, OverridePermission: "memos.admin"},
		"Incident": {By: []string{"seat:commander"}},
	}
	cfg := &schemaconfig.SchemaConfig{Name: "desk-db", Kind: "DB"}
	if got := SQLOptions(cfg, parsed, nil, naming.Default()).RowRuleViews; !reflect.DeepEqual(got, want) {
		t.Errorf("RowRuleViews = %#v\nwant           %#v", got, want)
	}
	for name, outputs := range map[string]map[string]any{
		"no outputs.sql": {},
		"an empty block": {"sql": map[string]any{}},
	} {
		parsed, err := registry.ParseOutputs(outputs, reg)
		if err != nil || SQLOptions(cfg, parsed, nil, naming.Default()).RowRuleViews != nil {
			t.Errorf("%s: the options name row-rule views (%v), want none", name, err)
		}
	}
	var none *registry.Outputs
	if none.SQLRowRuleViews() != nil {
		t.Error("no outputs name a row-rule view")
	}
	for name, view := range map[string]any{
		"no by":                     map[string]any{},
		"an empty by":               map[string]any{"by": []any{}},
		"an empty member":           map[string]any{"by": []any{""}},
		"an unknown member":         map[string]any{"by": []any{"owner"}, "name": "memo_rows"},
		"an empty permission":       map[string]any{"by": []any{"owner"}, "overridePermission": ""},
		"a permission with a space": map[string]any{"by": []any{"owner"}, "overridePermission": " memos.admin"},
	} {
		if _, err := registry.ParseOutputs(map[string]any{"sql": map[string]any{"rowRuleViews": map[string]any{"Memo": view}}}, reg); err == nil {
			t.Errorf("%s: outputs.sql.rowRuleViews.Memo %#v was not refused", name, view)
		}
	}
}
