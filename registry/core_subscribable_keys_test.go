package registry

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// A watches entry that names a key (#1052): { table, key?, by? } beside the
// class alone, which watches the whole table.
func TestSubscribableKeyedWatches(t *testing.T) {
	reg := New(naming.Naming{})
	sub, ok := reg.Decorator("subscribable", TargetOperation)
	if !ok {
		t.Fatal("subscribable decorator not registered")
	}
	op := &ir.FieldDef{Name: "listSummary"}
	err := sub.Apply(Node{Field: op}, []any{map[string]any{
		"watches": []any{
			map[string]any{"class": "List"},
			map[string]any{
				"table": map[string]any{"class": "Task"},
				"by":    map[string]any{"listId": "listId", "boardId": "board"},
			},
			map[string]any{"table": map[string]any{"class": "Board"}, "key": "board"},
		},
	}}, Site{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	cfg := op.Subscribable
	if got := cfg.Watches; len(got) != 3 || got[0] != "List" || got[1] != "Task" || got[2] != "Board" {
		t.Fatalf("Watches = %v", got)
	}
	if len(cfg.WatchKeys) != 2 {
		t.Fatalf("WatchKeys = %+v, want 2", cfg.WatchKeys)
	}
	task, board := cfg.WatchKeys[0], cfg.WatchKeys[1]
	if task.Table != "Task" || task.Key != "" || len(task.By) != 2 ||
		task.By[0] != (ir.SubscribableWatchKeyMember{Member: "boardId", Param: "board"}) ||
		task.By[1] != (ir.SubscribableWatchKeyMember{Member: "listId", Param: "listId"}) {
		t.Fatalf("Task entry = %+v", task)
	}
	if board.Table != "Board" || board.Key != "board" || len(board.By) != 0 {
		t.Fatalf("Board entry = %+v", board)
	}
	if errs := ir.ValidateSubscribableConfig("Lists.listSummary", cfg); len(errs) != 0 {
		t.Fatalf("ValidateSubscribableConfig: %v", errs)
	}

	for name, watches := range map[string][]any{
		"no table":           {map[string]any{"by": map[string]any{"listId": "listId"}}},
		"neither key nor by": {map[string]any{"table": map[string]any{"class": "Task"}}},
		"unknown option":     {map[string]any{"table": map[string]any{"class": "Task"}, "where": "x"}},
		"by not a map":       {map[string]any{"table": map[string]any{"class": "Task"}, "by": []any{"listId"}}},
		"param not a string": {map[string]any{"table": map[string]any{"class": "Task"}, "by": map[string]any{"listId": float64(1)}}},
		"empty key":          {map[string]any{"table": map[string]any{"class": "Task"}, "key": " "}},
		"table twice":        {map[string]any{"class": "Task"}, map[string]any{"table": map[string]any{"class": "Task"}, "key": "id"}},
	} {
		bad := &ir.FieldDef{Name: "bad"}
		if err := sub.Apply(Node{Field: bad}, []any{map[string]any{"watches": watches}}, Site{}); err == nil {
			t.Errorf("%s: expected @subscribable to refuse %v", name, watches)
		}
	}
}

// The data forms write the narrowing beside watches, and the IR's own check
// holds it to the tables watches names.
func TestValidateSubscribableWatchKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  ir.SubscribableConfig
		want string
	}{
		"a table watches does not name": {
			ir.SubscribableConfig{Watches: []string{"List"}, WatchKeys: []ir.SubscribableWatchKey{{Table: "Task", Key: "id"}}},
			"which its watches does not name",
		},
		"a table narrowed twice": {
			ir.SubscribableConfig{Watches: []string{"Task"}, WatchKeys: []ir.SubscribableWatchKey{{Table: "Task", Key: "id"}, {Table: "Task", Key: "id"}}},
			"narrows Task twice",
		},
		"neither key nor by": {
			ir.SubscribableConfig{Watches: []string{"Task"}, WatchKeys: []ir.SubscribableWatchKey{{Table: "Task"}}},
			"neither key nor by",
		},
		"a member twice": {
			ir.SubscribableConfig{Watches: []string{"Task"}, WatchKeys: []ir.SubscribableWatchKey{{Table: "Task", By: []ir.SubscribableWatchKeyMember{{Member: "listId", Param: "a"}, {Member: "listId", Param: "b"}}}}},
			"names listId twice",
		},
		"an empty parameter": {
			ir.SubscribableConfig{Watches: []string{"Task"}, WatchKeys: []ir.SubscribableWatchKey{{Table: "Task", By: []ir.SubscribableWatchKeyMember{{Member: "listId"}}}}},
			"neither may be empty",
		},
	} {
		errs := ir.ValidateSubscribableConfig("Lists.summary", &tc.cfg)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
			t.Errorf("%s: errs = %v, want one naming %q", name, errs, tc.want)
		}
	}
}

// A declared rerun interval (#1053): whole seconds, at least one, no shorter
// than minIntervalMs and shorter than maxLifetimeSeconds.
func TestSubscribableRerunInterval(t *testing.T) {
	reg := New(naming.Naming{})
	sub, ok := reg.Decorator("subscribable", TargetOperation)
	if !ok {
		t.Fatal("subscribable decorator not registered")
	}
	op := &ir.FieldDef{Name: "presence"}
	if err := sub.Apply(Node{Field: op}, []any{map[string]any{"rerunIntervalSeconds": float64(15)}}, Site{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := op.Subscribable.EffectiveRerunIntervalSeconds(); got != 15 {
		t.Fatalf("EffectiveRerunIntervalSeconds = %d, want 15", got)
	}
	if got := (&ir.SubscribableConfig{}).EffectiveRerunIntervalSeconds(); got != 0 {
		t.Fatalf("an operation that declares none reruns on the clock every %d seconds, want never", got)
	}
	for name, tc := range map[string]struct {
		options map[string]any
		want    string
	}{
		"zero":                     {map[string]any{"rerunIntervalSeconds": float64(0)}, "at least 1"},
		"a fraction":               {map[string]any{"rerunIntervalSeconds": 0.5}, "at least 1"},
		"shorter than minInterval": {map[string]any{"rerunIntervalSeconds": float64(1), "minIntervalMs": float64(5000)}, "minIntervalMs"},
		"the default lifetime":     {map[string]any{"rerunIntervalSeconds": float64(300)}, "maxLifetimeSeconds"},
		"a declared lifetime":      {map[string]any{"rerunIntervalSeconds": float64(30), "maxLifetimeSeconds": float64(30)}, "maxLifetimeSeconds"},
	} {
		bad := &ir.FieldDef{Name: "bad"}
		err := sub.Apply(Node{Field: bad}, []any{tc.options}, Site{})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.want)
		}
	}

	// The data forms reach the same three refusals through the IR's check.
	one, big := 0, 400
	for name, tc := range map[string]struct {
		cfg  ir.SubscribableConfig
		want string
	}{
		"below the floor":       {ir.SubscribableConfig{RerunIntervalSeconds: &one}, "at least 1"},
		"past the lifetime":     {ir.SubscribableConfig{RerunIntervalSeconds: &big}, "maxLifetimeSeconds 300"},
		"under the minInterval": {ir.SubscribableConfig{RerunIntervalSeconds: intPointer(2), MinIntervalMs: intPointer(2001)}, "minIntervalMs 2001"},
	} {
		errs := ir.ValidateSubscribableConfig("Presence.read", &tc.cfg)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
			t.Errorf("%s: errs = %v, want one naming %q", name, errs, tc.want)
		}
	}
}

func intPointer(v int) *int { return &v }
