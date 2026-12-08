package tsreader

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// subscribableSource is an API with one read under a list, summary, a GET,
// under decorator, and the two classes its watches name.
func subscribableSource(decorator string) string {
	return `import { HttpMethod, rest, subscribable } from "@superschematic/api";

export class List {
  id: string;
}

export class Task {
  id: string;
  listId: string;
}

export class Summary {
  open: number;
}

export class Lists {
  ` + decorator + `
  @rest(HttpMethod.GET, "lists/{id}/summary")
  summary(id: string): Summary {
    throw new Error("schema declaration only");
  }
}
`
}

func loadSubscribable(t *testing.T, decorator string) (*ir.SubscribableConfig, error) {
	t.Helper()
	dir := decoratorTestService(t, "API", map[string]string{"src/a.schema.ts": subscribableSource(decorator)})
	schema, _, _, err := LoadServiceWithConfig(dir)
	if err != nil {
		return nil, err
	}
	return operationNamed(t, schema, "summary").Subscribable, nil
}

// TestSubscribableWatchesLoad (#1052, #1053): a watches entry is a table
// class or { table, key?, by? }, read from the TypeScript as the registry's
// decorator takes it, and rerunIntervalSeconds is a whole number of seconds.
func TestSubscribableWatchesLoad(t *testing.T) {
	fifteen := 15
	for decorator, want := range map[string]*ir.SubscribableConfig{
		"@subscribable({ watches: [List, Task] })": {Watches: []string{"List", "Task"}},
		`@subscribable({ watches: [{ table: List, key: "id" }, { table: Task, by: { listId: "id" } }] })`: {
			Watches: []string{"List", "Task"},
			WatchKeys: []ir.SubscribableWatchKey{
				{Table: "List", Key: "id"},
				{Table: "Task", By: []ir.SubscribableWatchKeyMember{{Member: "listId", Param: "id"}}},
			},
		},
		`@subscribable({ watches: [List, { table: Task, by: { listId: "id" } }], rerunIntervalSeconds: 15 })`: {
			Watches:              []string{"List", "Task"},
			WatchKeys:            []ir.SubscribableWatchKey{{Table: "Task", By: []ir.SubscribableWatchKeyMember{{Member: "listId", Param: "id"}}}},
			RerunIntervalSeconds: &fifteen,
		},
	} {
		got, err := loadSubscribable(t, decorator)
		if err != nil {
			t.Errorf("%s: %v", decorator, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s loads as %+v, want %+v", decorator, got, want)
		}
	}
}

// TestSubscribableWatchesAreChecked: the type checker refuses an entry of
// another shape, and the decorator one that narrows nothing or an interval
// below its floor.
func TestSubscribableWatchesAreChecked(t *testing.T) {
	for decorator, want := range map[string]string{
		`@subscribable({ watches: [{ table: Task }] })`:                                    "names neither key nor by",
		`@subscribable({ watches: [{ by: { listId: "id" } }] })`:                           "is not assignable to type",
		`@subscribable({ watches: [{ table: Task, by: ["listId"] }] })`:                    "is not assignable to type",
		`@subscribable({ watches: [Task, { table: Task, key: "id" }] })`:                   "watches names Task twice",
		`@subscribable({ watches: [Task], rerunIntervalSeconds: 0 })`:                      "rerunIntervalSeconds must be a whole number of at least 1",
		`@subscribable({ watches: [Task], rerunIntervalSeconds: 300 })`:                    "must be less than maxLifetimeSeconds 300",
		`@subscribable({ watches: [Task], rerunIntervalSeconds: "30s" })`:                  "is not assignable to type 'number'",
		`@subscribable({ watches: [Task], rerunEverySeconds: 30 })`:                        "'rerunEverySeconds' does not exist in type 'SubscribableOptions'",
		`@subscribable({ watches: [Task], rerunIntervalSeconds: 1, minIntervalMs: 1500 })`: "shorter than minIntervalMs 1500",
	} {
		_, err := loadSubscribable(t, decorator)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error holding %q", decorator, err, want)
		}
	}
}
