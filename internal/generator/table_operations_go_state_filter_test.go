package generator

import (
	"os"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
)

var goStateFilterCases = []string{
	"eq and ne compare the state",
	"in and notIn take several states",
	"contains matches part of the state",
	"a state no order holds lists none",
}

// TestTableOperationsGoStateFilter serves fixture-workflow-view-api's
// listOrders, whose FilterBy names a Workflow's state, as a Go server on
// SQLite and on Postgres, and filters orders by it over HTTP. The ORM's
// filter of the field is a StateFilter of the state's enum, in the ORM's
// own package or, under go.orm_query_package = "on", in its query package.
func TestTableOperationsGoStateFilter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's state filter in -short mode")
	}
	paths := testpaths.Local(t)
	for name, config := range map[string]naming.GoConfig{
		"":               {},
		" query package": {ORMQueryPackage: naming.GoOn},
	} {
		for _, dialect := range []string{"sqlite", "postgres"} {
			t.Run(dialect+name, func(t *testing.T) {
				if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
					t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's state filter against Postgres")
				}
				runStartStateGoServer(t, paths, dialect, nil, goStateFilterTest, goStateFilterCases, config)
			})
		}
	}
}

var goStateFilterTest = goStartStateSource(`	"slices"
`, `
func TestStartState(t *testing.T) {
	db := openDatabase(t)
	base := startServer(t, db)
	const sam = "sam"
	for title, status := range map[string]string{"One": "draft", "Two": "paid", "Three": "draft"} {
		if got := call(t, base, http.MethodPost, "/orders", map[string]any{"title": title, "status": status}, sam); got.status != http.StatusOK {
			t.Fatalf("POST /orders %s: status %d body %s", title, got.status, got.raw)
		}
	}
	list := func(t *testing.T, filter string, want ...string) {
		t.Helper()
		got := call(t, base, http.MethodGet, "/orders?"+filter, nil, sam)
		if got.status != http.StatusOK {
			t.Fatalf("GET /orders %s: status %d body %s", filter, got.status, got.raw)
		}
		titles := []string{}
		data, _ := got.body["data"].(map[string]any)
		rows, _ := data["items"].([]any)
		for _, row := range rows {
			titles = append(titles, fmt.Sprint(row.(map[string]any)["title"]))
		}
		slices.Sort(titles)
		slices.Sort(want)
		if !slices.Equal(titles, want) {
			t.Errorf("GET /orders %s lists %v, want %v: %s", filter, titles, want, got.raw)
		}
	}
	t.Run("eq and ne compare the state", func(t *testing.T) {
		list(t, "filter[status][eq]=draft", "One", "Three")
		list(t, "filter[status][ne]=draft", "Two")
		list(t, "filter[status]=draft&filter[title]=One", "One")
	})
	t.Run("in and notIn take several states", func(t *testing.T) {
		list(t, "filter[status][in]=paid,shipped", "Two")
		list(t, "filter[status][notIn]=paid,shipped", "One", "Three")
	})
	t.Run("contains matches part of the state", func(t *testing.T) {
		list(t, "filter[status][contains]=RAF", "One", "Three")
	})
	t.Run("a state no order holds lists none", func(t *testing.T) {
		list(t, "filter[status][eq]=shipped")
	})
}
`)
