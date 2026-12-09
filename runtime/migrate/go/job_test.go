package migrate_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

// TestReadJobTargetSchemas: a job lists one service once per target
// schema, and once more without one. Each database carries its schema and
// its guards, and a database without the members has neither.
func TestReadJobTargetSchemas(t *testing.T) {
	job, err := migrate.ReadJob([]byte(`{"version": 1, "phase": "expand", "databases": [
  {"service": "shop", "databaseUrl": "postgres://h/db", "schema": "app_one", "plan": "p", "widenOnly": true},
  {"service": "shop", "databaseUrl": "postgres://h/db", "schema": "app_two", "plan": "p", "widenOnly": true, "allowCompensatingReverse": true},
  {"service": "shop", "databaseUrl": "postgres://h/db", "plan": "p"}
]}`))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		schema           string
		named            bool
		widen, allowBack bool
	}{{"app_one", true, true, false}, {"app_two", true, true, true}, {"", false, false, false}} {
		d := job.Databases[i]
		if d.TargetSchema() != want.schema || (d.Schema != nil) != want.named || d.WidenOnly != want.widen || d.AllowCompensatingReverse != want.allowBack {
			t.Errorf("database %d: %+v, want %+v", i, d, want)
		}
	}
}

// TestReadJobExtensionSchemas: a database with a target schema takes
// extension schemas, in order, and the job refuses them without one,
// twice, naming the target schema, or with a name the rule refuses.
func TestReadJobExtensionSchemas(t *testing.T) {
	job, err := migrate.ReadJob([]byte(`{"version": 1, "phase": "all", "databases": [
  {"service": "shop", "databaseUrl": "postgres://h/db", "schema": "app", "extensionSchemas": ["extensions", "public"], "plan": "p"},
  {"service": "shop", "databaseUrl": "postgres://h/db", "extensionSchemas": [], "plan": "p"}
]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Databases[0].ExtensionSchemas; !slices.Equal(got, []string{"extensions", "public"}) {
		t.Fatalf("extension schemas %v", got)
	}
	for members, want := range map[string]string{
		`"extensionSchemas": ["extensions"]`:                          `extension schema "extensions" needs a target schema`,
		`"schema": "app", "extensionSchemas": ["ext", "ext"]`:         `extension schema "ext" is listed twice`,
		`"schema": "app", "extensionSchemas": ["app"]`:                `extension schema "app" is the target schema`,
		`"schema": "app", "extensionSchemas": ["Extensions"]`:         `extension schema "Extensions" is not a target schema's name`,
		`"schema": "app", "extensionSchemas": ["information_schema"]`: `extension schema "information_schema" is Postgres's own`,
	} {
		_, err := migrate.ReadJob([]byte(`{"version": 1, "phase": "all", "databases": [{"service": "shop", "databaseUrl": "postgres://h/db", "plan": "p", ` + members + `}]}`))
		var schemaErr *migrate.SchemaError
		if !errors.As(err, &schemaErr) || !schemaErr.Extension || !strings.Contains(err.Error(), "job document: service shop: "+want) {
			t.Errorf("%s: %v, want %q", members, err, want)
		}
	}
}

// TestReadsTheGCPJob reads the job document the gcp target writes for a
// deploy's expand phase, checked in as its golden: the contract between
// the target, which does not import the runner, and the runner. Four
// users connect: the two servers', shop-orders' job's (D52) and its
// worker's (D53).
func TestReadsTheGCPJob(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "extensions", "gcp", "testdata", "golden", "migrations", "Staging-expand.json"))
	if err != nil {
		t.Fatal(err)
	}
	job, err := migrate.ReadJob(doc)
	if err != nil {
		t.Fatal(err)
	}
	d := job.Databases[0]
	if job.Phase != migrate.Expand || job.CloudSQL == nil || job.CloudSQL.Instance != "acme-staging:us-east1:shop-db" ||
		d.Database != "shop_db" || d.Privileges == nil {
		t.Fatalf("job %+v, database %+v", job, d)
	}
	want := []string{
		"orders@acme-staging.iam",                    // the orders server
		"shop-api@acme-staging.iam",                  // the shop-api server
		"shop-orders-fulfil-orders@acme-staging.iam", // shop-orders' worker (D53)
		"shop-orders-ship-orders@acme-staging.iam",   // shop-orders' job (D52)
	}
	if got := slices.Sorted(slices.Values(d.Privileges.ReadWrite)); !slices.Equal(got, want) {
		t.Errorf("read-write users %q, want %q", got, want)
	}
}
