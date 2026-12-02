package ormgen

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// blueprintORMCases are the cases the generated module's tests run over
// fixture-blueprint-db on SQLite and Postgres.
var blueprintORMCases = []string{
	"creating a batch without the audit flag stamps three jobs with transitive dependencies and copied fields",
	"creating a batch with the audit flag stamps all four jobs",
}

// TestBlueprintOnSQLite generates the Go ORM module of fixture-blueprint-db
// with SQLite support, applies the SQLite DDL, and runs blueprintORMCases
// end to end over a SQLite file. Skips in -short mode or without the rules
// static archive.
func TestBlueprintOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Blueprint SQLite end-to-end check in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}

	ormDir := generateBehaviorORMModule(t, paths, blueprintFixture, func(o *Options) { o.SQLite = true })
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, blueprintFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", blueprintFixture, err)
	}
	out := runSQLiteTestIn(t, ormDir, schema, blueprintFixture, blueprintORMSQLiteTest, "TestBlueprintOnSQLite")
	for _, name := range blueprintORMCases {
		if want := "--- PASS: TestBlueprintOnSQLite/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

// TestBlueprintOnPostgres generates the Go ORM module of fixture-blueprint-db
// and runs blueprintORMCases against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. Skips without the database, without
// the rules archive, or in -short mode.
func TestBlueprintOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Blueprint Postgres end-to-end check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run Blueprint against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}

	ormDir := generateBehaviorORMModule(t, paths, blueprintFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "blueprint_postgres_test.go"), []byte(blueprintORMPostgresTest), 0o644); err != nil {
		t.Fatalf("write blueprint postgres test: %v", err)
	}
	out := runORMModule(t, ormDir)
	for _, name := range blueprintORMCases {
		if want := "--- PASS: TestBlueprintOnPostgres/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

const blueprintORMSharedBody = `
	runCases := func(t *testing.T, db DatabaseInterface) {
		ctx := WithBehaviorCaller(context.Background(), rules.Caller{Subject: "alice"})

		t.Run("creating a batch without the audit flag stamps three jobs with transitive dependencies and copied fields", func(t *testing.T) {
			batch, err := db.GetBatchRepository().CreateOne(ctx, &BatchCreate{
				Title: "Nightly",
				Topic: "billing",
			})
			if err != nil {
				t.Fatalf("create batch: %v", err)
			}
			jobs, _, err := db.GetJobRepository().FindMany(ctx, &JobFilter{
				BatchID: &UUIDFilter{Eq: batch.Id},
			}, &JobFindOptions{Fields: JobFields{Id: true, Title: true, Step: true, Topic: true}})
			if err != nil {
				t.Fatalf("list jobs: %v", err)
			}
			byStep := map[string]*types.Job{}
			for _, job := range jobs {
				if job.Topic != "billing" {
					t.Errorf("job %s topic = %q, want billing", job.Step, job.Topic)
				}
				byStep[job.Step] = job
			}
			if len(byStep) != 3 {
				t.Fatalf("stamped %d jobs (%v), want 3 (fetch, index, report)", len(byStep), byStep)
			}
			if _, hasAudit := byStep["audit"]; hasAudit {
				t.Fatalf("audit step should be skipped without audit flag")
			}

			fetch := byStep["fetch"]
			index := byStep["index"]
			report := byStep["report"]

			// Constants refuses changing step or topic on a stamped job.
			other := "other"
			if _, err := db.GetJobRepository().UpdateOne(ctx, *fetch.Id, &JobUpdate{Topic: &other}); err == nil {
				t.Fatalf("updating constant topic should be refused")
			}

			// Dependencies blocks index until fetch is done.
			if _, err := db.GetJobRepository().Status().Transition(ctx, *index.Id, JobStatusTransitionParams{To: JobStatusStateRunning}); err == nil {
				t.Fatalf("transitioning blocked index to running should be refused")
			} else if refusal, ok := rules.AsRefusal(err); !ok || refusal.Code != rules.CodeVetoed {
				t.Fatalf("blocked transition err = %v, want vetoed refusal", err)
			}

			// Report's transitive blocker is index (audit was skipped).
			blockers, err := db.GetJobRepository().Dependencies().ListBlockers(ctx, *report.Id, JobDependenciesListBlockersParams{})
			if err != nil {
				t.Fatalf("list report blockers: %v", err)
			}
			if len(blockers.Items) != 1 || blockers.Items[0].Id != index.Id.String() {
				t.Fatalf("report blockers = %+v, want only index (%s)", blockers.Items, index.Id.String())
			}

			// Complete fetch -> index -> report in order.
			for _, step := range []*types.Job{fetch, index, report} {
				if _, err := db.GetJobRepository().Status().Transition(ctx, *step.Id, JobStatusTransitionParams{To: JobStatusStateRunning}); err != nil {
					t.Fatalf("%s -> running: %v", step.Step, err)
				}
				if _, err := db.GetJobRepository().Status().Transition(ctx, *step.Id, JobStatusTransitionParams{To: JobStatusStateDone}); err != nil {
					t.Fatalf("%s -> done: %v", step.Step, err)
				}
			}
			if _, err := db.GetBatchRepository().Status().Transition(ctx, *batch.Id, BatchStatusTransitionParams{To: BatchStatusStateDone}); err != nil {
				t.Fatalf("batch -> done: %v", err)
			}
		})

		t.Run("creating a batch with the audit flag stamps all four jobs", func(t *testing.T) {
			batch, err := db.GetBatchRepository().CreateOne(ctx, &BatchCreate{
				Title: "Audited",
				Topic: "security",
				Flags: []string{"audit"},
			})
			if err != nil {
				t.Fatalf("create audited batch: %v", err)
			}
			jobs, _, err := db.GetJobRepository().FindMany(ctx, &JobFilter{
				BatchID: &UUIDFilter{Eq: batch.Id},
			}, &JobFindOptions{Fields: JobFields{Id: true, Title: true, Step: true, Topic: true}})
			if err != nil {
				t.Fatalf("list audited jobs: %v", err)
			}
			byStep := map[string]*types.Job{}
			for _, job := range jobs {
				byStep[job.Step] = job
			}
			if len(byStep) != 4 {
				t.Fatalf("stamped %d jobs, want 4 (fetch, index, audit, report)", len(byStep))
			}
			blockers, err := db.GetJobRepository().Dependencies().ListBlockers(ctx, *byStep["report"].Id, JobDependenciesListBlockersParams{})
			if err != nil {
				t.Fatalf("list audited report blockers: %v", err)
			}
			if len(blockers.Items) != 1 || blockers.Items[0].Id != byStep["audit"].Id.String() {
				t.Fatalf("audited report blockers = %+v, want audit (%s)", blockers.Items, byStep["audit"].Id.String())
			}
		})
	}
`

const blueprintORMSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/fixture-blueprint-db"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	_ "modernc.org/sqlite"
)

func TestBlueprintOnSQLite(t *testing.T) {
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatalf("read sqlite.sql: %v", err)
	}
	ctx := context.Background()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "blueprint.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if _, err := raw.ExecContext(ctx, string(sqliteDDL)); err != nil {
		t.Fatalf("apply sqlite.sql: %v", err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()
` + blueprintORMSharedBody + `
	runCases(t, db)
}
`

const blueprintORMPostgresTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-blueprint-db"
	"github.com/jackc/pgx/v5/pgxpool"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

func TestBlueprintOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run Blueprint against Postgres")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer base.Close()
	schema := fmt.Sprintf("ormgen_blueprint_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect schema pool: %v", err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatalf("connect generated orm: %v", err)
	}
	defer db.Close()
` + blueprintORMSharedBody + `
	runCases(t, db)
}
`
