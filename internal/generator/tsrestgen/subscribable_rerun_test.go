package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

// A hand-written read whose watches entries name a key (#1052) and that
// declares a rerun interval (#1053): the router's spec carries each watch as
// verification narrowed it, and the interval; a read that declares none
// carries no rerunIntervalSeconds.
func TestGenerateSubscribableKeyedWatchesAndRerunInterval(t *testing.T) {
	rerun := 30
	schema := ir.NewSchema("lists-api", ir.SchemaKindAPI)
	schema.Types["Summary"] = &ir.TypeDef{
		Name: "Summary",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "open", TypeRef: ir.TypeRef{Name: "int"}, Required: true},
		},
	}
	read := func(name, path string, cfg *ir.SubscribableConfig) *ir.FieldDef {
		return &ir.FieldDef{
			Name:       name,
			HTTPMethod: "GET",
			RestPath:   path,
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "Summary"},
			Arguments: []*ir.ArgumentDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
			Subscribable: cfg,
		}
	}
	schema.OperationSets = []*ir.OperationSet{{
		Name: "Lists",
		Operations: []*ir.FieldDef{
			read("summary", "lists/{id}/summary", &ir.SubscribableConfig{
				Watches: []string{"List", "Task"},
				WatchKeys: []ir.SubscribableWatchKey{
					{Table: "List", Key: "id"},
					{Table: "Task", By: []ir.SubscribableWatchKeyMember{{Member: "listId", Param: "id"}}},
				},
				RerunIntervalSeconds: &rerun,
				ResolvedWatches: []ir.SubscriptionWatch{
					{Table: "List", SQLTable: "list", Key: "id"},
					{Table: "Task", SQLTable: "task", By: []ir.SubscriptionWatchFilter{{Column: "list_id", Param: "id"}}},
				},
			}),
			read("plain", "lists/{id}/plain", &ir.SubscribableConfig{
				Watches:         []string{"List"},
				ResolvedWatches: []ir.SubscriptionWatch{{Table: "List", SQLTable: "list"}},
			}),
		},
	}}

	apiOut, err := apigen.Generate(schema, apigen.Options{SchemaName: "lists-api", Provider: sessionauth.Provider{}})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	out, err := Generate(schema, apiOut, Options{SchemaName: "lists-api"})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteAPI(out, dir); err != nil {
		t.Fatalf("tsrestgen.WriteAPI: %v", err)
	}
	routerBytes, err := os.ReadFile(filepath.Join(dir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	routerTS := string(routerBytes)
	for _, want := range []string{
		`subscribable: { watches: [{ table: 'List', sqlTable: 'list', key: 'id' }, { table: 'Task', sqlTable: 'task', by: [{ column: 'list_id', param: 'id' }] }], maxStreamsPerCaller: 8, minIntervalMs: 250, maxLifetimeSeconds: 300, rerunIntervalSeconds: 30 },`,
		`subscribable: { watches: [{ table: 'List', sqlTable: 'list' }], maxStreamsPerCaller: 8, minIntervalMs: 250, maxLifetimeSeconds: 300 },`,
	} {
		if !strings.Contains(routerTS, want) {
			t.Errorf("router.ts missing subscribable spec:\nwant:\n%s\ngot:\n%s", want, routerTS)
		}
	}
}
