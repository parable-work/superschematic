package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// plGoErasable writes to dir the Postgres DDL of fixture-share-db with
// Person an @erasureRoot, and the plan a generated server hands Go's
// executor for it, which TestShareErasure runs (#1360).
func plGoErasable(t *testing.T, dir string) {
	t.Helper()
	const service = "fixture-share-db"
	schema, err := loader.LoadService(filepath.Join(tsFixtures, service))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Person"].ErasureRoot = &ir.ErasureRootDef{}
	for name, part := range map[string]string{"ErasureRequest": ir.ErasurePartRequests, "ErasureManifest": ir.ErasurePartManifests, "ErasureLease": ir.ErasurePartServingLeases} {
		schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
	}
	schema.Types["ErasureWork"] = &ir.TypeDef{Name: "ErasureWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Erasure: &ir.ErasureDef{Part: ir.ErasurePartWork}}
	erasure.Expand(schema)
	if err := erasure.BuildGraphs(schema); err != nil {
		t.Fatal(err)
	}
	erased, err := sqlutil.ErasureOf(schema, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: schema.Name, Root: "Person"}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := json.Marshal(erased)
	if err != nil {
		t.Fatal(err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: service}, sqlmigrate.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	batchOpSDKFile(t, filepath.Join(dir, "plan.json"), string(plan))
	batchOpSDKFile(t, filepath.Join(dir, "postgres.sql"), ddl)
}

const plGoErasureTest = `package fixtureshareapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/parable-work/superschematic/runtime/http/go/erasure"
)

// TestShareErasure erases a person through the executor (#1360, #1348): the
// invitations they accepted and those to their address, and the mentions of
// them, are gone; the ones others hold, and the ones they sent, are not.
// Go's executor runs on Postgres.
func TestShareErasure(t *testing.T) {
	if os.Getenv("PLGO_DIALECT") == "sqlite" {
		return
	}
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := sql.Open("pgx", target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("plgo_erase_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	db, err := sql.Open("pgx", target+"&search_path="+schema+",public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	run := func(sql string) {
		t.Helper()
		if _, err := db.Exec(sql); err != nil {
			t.Fatalf("%v: %.300s", err, sql)
		}
	}
	ddl, err := os.ReadFile("testdata/erasure/postgres.sql")
	if err != nil {
		t.Fatal(err)
	}
	run(string(ddl))
	run(fmt.Sprintf("INSERT INTO workspace (id, host) VALUES ('%s', 'home.test')", home))
	for i, id := range []string{owner, reader, member} {
		run(fmt.Sprintf("INSERT INTO person (id, email, name) VALUES ('%s', 'p%d@example.com', 'P')", id, i))
	}
	doc, _ := json.Marshal(mentioning(reader, member))
	page := "40000000-0000-4000-8000-000000000001"
	run(fmt.Sprintf("INSERT INTO page (tenant_id, id, title, rank, created_by, audience, body) VALUES ('%s', '%s', 'T', 'a', '%s', 'private', '%s')", home, page, owner, doc))
	for n, one := range []struct{ email, by, accepted string }{
		{"p1@example.com", owner, "NULL"},              // the person's address
		{"old@example.com", owner, "'" + reader + "'"}, // the address it was
		{"p2@example.com", owner, "'" + member + "'"},
		{"p9@example.com", reader, "NULL"}, // one they sent
	} {
		run(fmt.Sprintf("INSERT INTO invitation (tenant_id, id, email, target_type, target_id, level, invited_by, accepted_by) VALUES ('%s', '70000000-0000-4000-8000-00000000000%d', '%s', 'Page', '%s', 'read', '%s', %s)",
			home, n, one.email, page, one.by, one.accepted))
	}

	var plan struct {
		Requests, Manifests, ServingLeases string
		Roots                              []struct {
			Type            string
			Tables          []struct {
				Type, SQLTable, KeyColumn, History string
				Path                               []struct{ Column, ParentTable, ParentKeyColumn string }
				Retain, Searchable, Objects        bool
				Anonymize, Detach                  []string
			}
			ReferenceTables []string
		}
	}
	data, err := os.ReadFile("testdata/erasure/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	root := erasure.RootConfig{RootType: plan.Roots[0].Type, Approval: erasure.ApprovalRequired, ReferenceTables: plan.Roots[0].ReferenceTables}
	for _, table := range plan.Roots[0].Tables {
		to := erasure.TablePlan{TypeName: table.Type, TableName: table.SQLTable, PKColumn: table.KeyColumn, Retain: table.Retain, AnonymizeCols: table.Anonymize,
			DetachCols: table.Detach, Versioned: table.History != "", HistoryTable: table.History, Searchable: table.Searchable, Objects: table.Objects}
		for _, hop := range table.Path {
			to.Path = append(to.Path, erasure.GraphHop{Column: hop.Column, ParentTable: hop.ParentTable, ParentPKColumn: hop.ParentKeyColumn})
		}
		root.Tables = append(root.Tables, to)
	}
	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{Requests: plan.Requests, Manifests: plan.Manifests, ServingLeases: plan.ServingLeases})
	if err != nil {
		t.Fatal(err)
	}
	executor, request := erasure.NewExecutor(store, []erasure.RootConfig{root}), "80000000-0000-4000-8000-000000000001"
	if _, _, err := executor.Submit(ctx, request, erasure.RootRef{RootType: "Person", RootID: reader}, nil, nil); err != nil {
		t.Fatal(err)
	}
	step, err := executor.Step(ctx, request)
	if err != nil || step.Request.InventoryDigest == nil {
		t.Fatalf("the inventory: %+v, %v", step, err)
	}
	if _, err := executor.Approve(ctx, request, *step.Request.InventoryDigest, nil); err != nil {
		t.Fatal(err)
	}
	if done, err := executor.AdvanceAll(ctx, request); err != nil || done.Request.Stage != erasure.StageDeleted {
		t.Fatalf("the erasure: %+v, %v", done, err)
	}
	for query, want := range map[string]string{
		"SELECT string_agg(right(id::text, 1), ',' ORDER BY id) FROM invitation": "2,3",
		"SELECT string_agg(person::text, ',') FROM page_mentioned_people":       member,
		"SELECT string_agg(id::text, ',' ORDER BY id) FROM person":              owner + "," + member,
		"SELECT count(*)::text FROM page":                                       "1",
	} {
		var got sql.NullString
		if err := db.QueryRow(query).Scan(&got); err != nil || got.String != want {
			t.Errorf("%s: %q, want %q: %v", query, got.String, want, err)
		}
	}
}
`
