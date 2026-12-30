package migrate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
)

// btTables are the tables of a vector's model: each column's SQL type by
// name, by table.
type btTables map[string]map[string]string

// btHolds is what a vector says a model holds.
type btHolds struct {
	Tables btTables `json:"tables"`
	// Indexes are the names of each table's indexes.
	Indexes map[string][]string `json:"indexes"`
	Views   []string            `json:"views"`
	// Tenants are the tables that are @tenantScoped, on Postgres.
	Tenants []string `json:"tenants"`
}

// btRecord is the published service's record in a case: of a publish that
// borrows when it is empty.
type btRecord string

const (
	// btPlain: of a publish that borrows nothing.
	btPlain btRecord = "plain"
	// btNone: there is none, and the service is a build's too.
	btNone btRecord = "none"
)

type btStep struct {
	Phase      string   `json:"phase"`
	Subject    string   `json:"subject"`
	Statements []string `json:"statements"`
}

// btVectors are testdata/beside/<dialect>.json (#1325): a compiled service's
// database with a service published beside it, plans of the compiled one,
// and what it may hold when a publish runs, each with what the runner
// refuses it for, or null. {plan} stands for the plan's hash and {compiled}
// for the hash of the compiled service's model. The Rust runner's tests
// read the SQLite ones too.
type btVectors struct {
	Dialect  migrate.Dialect `json:"dialect"`
	Compiled struct {
		Service string `json:"service"`
		btHolds
	} `json:"compiled"`
	Published struct {
		Service string `json:"service"`
		btHolds
		Layout json.RawMessage `json:"layout"`
	} `json:"published"`
	Setup []string `json:"setup"`
	Plans []struct {
		Name string `json:"name"`
		btHolds
		Record  btRecord `json:"record"`
		Steps   []btStep `json:"steps"`
		Refusal *string  `json:"refusal"`
	} `json:"plans"`
	Publishes []struct {
		Name string `json:"name"`
		btHolds
		Record  btRecord `json:"record"`
		Refusal *string  `json:"refusal"`
	} `json:"publishes"`
}

func readBtVectors(t *testing.T, dialect migrate.Dialect) *btVectors {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "testdata", "beside", string(dialect)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var v btVectors
	if err := json.Unmarshal(doc, &v); err != nil {
		t.Fatal(err)
	}
	return &v
}

// layout is the layout of the published service's record.
func (v *btVectors) layout(record btRecord) string {
	if record == btPlain {
		return `{"types":{}}`
	}
	return string(v.Published.Layout)
}

func (v *btVectors) model(t *testing.T, service string, tables btTables) *migrate.Model {
	t.Helper()
	return v.modelOf(t, service, btHolds{Tables: tables})
}

func (v *btVectors) modelOf(t *testing.T, service string, holds btHolds) *migrate.Model {
	t.Helper()
	type named struct {
		Name string `json:"name"`
	}
	type column struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	type table struct {
		Name    string   `json:"name"`
		Columns []column `json:"columns"`
		Indexes []named  `json:"indexes,omitempty"`
		RLS     bool     `json:"rls,omitempty"`
	}
	list := []table{}
	for _, name := range slices.Sorted(maps.Keys(holds.Tables)) {
		entry := table{Name: name, RLS: slices.Contains(holds.Tenants, name)}
		for _, c := range slices.Sorted(maps.Keys(holds.Tables[name])) {
			entry.Columns = append(entry.Columns, column{c, holds.Tables[name][c]})
		}
		for _, ix := range holds.Indexes[name] {
			entry.Indexes = append(entry.Indexes, named{ix})
		}
		list = append(list, entry)
	}
	views := []map[string]string{}
	for _, name := range holds.Views {
		views = append(views, map[string]string{"schema": "", "name": name})
	}
	doc, err := json.Marshal(map[string]any{"version": 1, "dialect": v.Dialect, "service": service, "tables": list, "views": views})
	if err != nil {
		t.Fatal(err)
	}
	model, err := migrate.ReadModel(doc)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// plan seals a plan between two models; between, when it is not nil, is the
// model the database holds between the plan's phases.
func (v *btVectors) plan(t *testing.T, from, to, between *migrate.Model, steps ...btStep) *migrate.Plan {
	t.Helper()
	list := []any{}
	for i, s := range steps {
		list = append(list, map[string]any{"index": i + 1, "phase": s.Phase, "op": "test", "subject": s.Subject, "statements": s.Statements, "transactional": true})
	}
	plan := map[string]any{"version": 1, "dialect": v.Dialect, "service": to.Service, "from": from.Hash, "toModel": json.RawMessage(to.Canonical), "renames": []string{}, "steps": list}
	if between != nil {
		plan["expandedModel"] = json.RawMessage(between.Canonical)
	}
	doc, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return readPlan(t, sealDoc(t, doc, func(map[string]any) {}, true))
}

// record is the published service's record of a publish that ends at model.
func (v *btVectors) record(model *migrate.Model, layout string) *migrate.Record {
	return &migrate.Record{Version: migrate.RecordVersion, Service: model.Service, ModelHash: model.Hash,
		Documents: json.RawMessage(`[]`), Layout: json.RawMessage(layout), Versions: json.RawMessage(`{}`)}
}

// btDatabase is a database that holds both services of the vectors.
type btDatabase struct {
	*btVectors
	url                 string
	runner              *migrate.Runner
	compiled, published *migrate.Model
}

// newBtDatabase builds the vectors' database, its two services adopted and,
// when recorded, the published one's record written.
func newBtDatabase(t *testing.T, db testdb.Backend, recorded bool) *btDatabase {
	t.Helper()
	v := readBtVectors(t, db.Dialect())
	d := &btDatabase{btVectors: v, url: testdb.New(t, db)}
	testdb.Exec(t, d.url, v.Setup...)
	d.runner = newRunner(t, d.url)
	d.compiled = v.modelOf(t, v.Compiled.Service, v.Compiled.btHolds)
	d.published = v.modelOf(t, v.Published.Service, v.Published.btHolds)
	for _, model := range []*migrate.Model{d.compiled, d.published} {
		if _, err := d.runner.Adopt(context.Background(), model); err != nil {
			t.Fatal(err)
		}
	}
	if recorded {
		d.writeRecord(t, string(v.Published.Layout))
	}
	return d
}

func (d *btDatabase) writeRecord(t *testing.T, layout string) {
	t.Helper()
	if err := openDriver(t, d.url, 0).Transact(context.Background(), migrate.TxOptions{}, func(ctx context.Context, conn migrate.Conn) error {
		return migrate.WriteRecord(ctx, conn, d.Dialect, d.record(d.published, layout))
	}); err != nil {
		t.Fatal(err)
	}
}

// publish is a plan of the published service that adds a column to its
// table, and the record its finish writes.
func (d *btDatabase) publish(t *testing.T) (*migrate.Plan, *migrate.Record) {
	t.Helper()
	holds := d.Published.btHolds
	holds.Tables = maps.Clone(holds.Tables)
	holds.Tables["record"] = maps.Clone(holds.Tables["record"])
	holds.Tables["record"]["note"] = "TEXT"
	to := d.modelOf(t, d.Published.Service, holds)
	plan := d.plan(t, d.published, to, nil, btStep{Phase: "expand", Subject: "table/record/column/note", Statements: []string{`ALTER TABLE "record" ADD COLUMN "note" TEXT`}})
	return plan, d.record(to, string(d.Published.Layout))
}

// holds is what the database holds: its schema, and how many rows of each
// table.
func (d *btDatabase) holds(t *testing.T) string {
	t.Helper()
	lines := testdb.Catalog(t, d.url)
	for _, table := range []string{"space", "page", "page_file", "record"} {
		lines = append(lines, table+" rows: "+count(t, d.url, table))
	}
	return strings.Join(lines, "\n")
}

// stands fails the test unless the published row and trigger are there.
func (d *btDatabase) stands(t *testing.T) {
	t.Helper()
	if rows := count(t, d.url, "record"); rows != "1" {
		t.Errorf("the published table holds %s rows, not its one", rows)
	}
	catalog := strings.Join(testdb.Catalog(t, d.url), "\n")
	for _, trigger := range []string{"trg_page_published_audience_cascade", "trg_record_audience_insert"} {
		if !strings.Contains(catalog, trigger) {
			t.Errorf("the published trigger %s is gone:\n%s", trigger, catalog)
		}
	}
}

// btRefusal fails the test unless err is a refusal that says want.
func btRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v\nwant a refusal that says %s", err, want)
	}
}

// TestBtPlansOfACompiledService: a plan of a compiled service with a
// service published beside it is refused before any step when it takes a
// column or a table that the published foreign keys and triggers need, when
// it takes a name the published service has, or when on SQLite it builds a
// table of the first kind again, whatever step's statement does; every row, table and trigger is still there and no plan is in progress.
// Any other plan runs, and leaves the published rows and triggers.
func TestBtPlansOfACompiledService(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		for _, c := range readBtVectors(t, db.Dialect()).Plans {
			t.Run(c.Name, func(t *testing.T) {
				d := newBtDatabase(t, db, false)
				if c.Record != btNone {
					d.writeRecord(t, d.layout(c.Record))
				}
				before := d.holds(t)
				plan := d.plan(t, d.compiled, d.modelOf(t, d.Compiled.Service, c.btHolds), nil, c.Steps...)
				result, err := d.runner.Apply(context.Background(), plan, migrate.All)
				if c.Refusal == nil {
					if err != nil || !result.Finished {
						t.Fatalf("apply = %+v, %v", result, err)
					}
					d.stands(t)
					return
				}
				if want := strings.ReplaceAll(*c.Refusal, "{plan}", plan.Hash); !errors.Is(err, migrate.ErrRefused) || err.Error() != want {
					t.Fatalf("got  %v\nwant %s", err, want)
				}
				if after := d.holds(t); after != before {
					t.Errorf("the refused plan changed the database from\n%s\nto\n%s", before, after)
				}
				if st := status(t, d.runner, plan.Service); st.PlanHash != "" || st.ModelHash != d.compiled.Hash {
					t.Errorf("the refused plan is in the state: %+v", st)
				}
				if logged := count(t, d.url, "superschematic_migrations"); logged != "0" {
					t.Errorf("the refused plan logged %s steps", logged)
				}
			})
		}
	})
}

// TestBtPublishAgainstTheCompiledModel: a publish's plan with its record is
// refused before any step when the compiled service's recorded model no
// longer holds what the publish was planned against, or holds a name the
// publish takes, and otherwise runs and writes its record.
func TestBtPublishAgainstTheCompiledModel(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		for _, c := range readBtVectors(t, db.Dialect()).Publishes {
			t.Run(c.Name, func(t *testing.T) {
				d := newBtDatabase(t, db, false)
				moved := ""
				if c.Tables == nil {
					testdb.Exec(t, d.url, `DELETE FROM superschematic_schema_state WHERE service = 'pages-db'`)
				} else {
					model := d.modelOf(t, d.Compiled.Service, c.btHolds)
					if _, err := d.runner.Adopt(context.Background(), model); err != nil {
						t.Fatal(err)
					}
					moved = model.Hash
				}
				before := d.holds(t)
				plan, record := d.publish(t)
				record.Layout = json.RawMessage(d.layout(c.Record))
				d.runner.Record = record
				result, err := d.runner.Apply(context.Background(), plan, migrate.All)
				if c.Refusal == nil {
					if err != nil || !result.Finished {
						t.Fatalf("apply = %+v, %v", result, err)
					}
					if got := testdb.Strings(t, d.url, "SELECT model_hash FROM "+migrate.RecordTable); len(got) != 1 || got[0] != plan.To {
						t.Fatalf("the record holds %v", got)
					}
					// Applied already, it is not held to a model that moves on.
					if _, err := d.runner.Adopt(context.Background(), d.model(t, d.Compiled.Service, btTables{})); err != nil {
						t.Fatal(err)
					}
					if again := apply(t, d.runner, plan, migrate.All); !again.AlreadyApplied {
						t.Fatalf("applied again: %+v", again)
					}
					return
				}
				want := strings.NewReplacer("{plan}", plan.Hash, "{compiled}", moved).Replace(*c.Refusal)
				if !errors.Is(err, migrate.ErrRefused) || err.Error() != want {
					t.Fatalf("got  %v\nwant %s", err, want)
				}
				if after := d.holds(t); after != before {
					t.Errorf("the refused publish changed the database from\n%s\nto\n%s", before, after)
				}
				if st := status(t, d.runner, plan.Service); st.PlanHash != "" || st.ModelHash != d.published.Hash {
					t.Errorf("the refused publish is in the state: %+v", st)
				}
			})
		}
	})
}

// dropsAPin is a plan of the compiled service that adds a column, then in
// its contract drops one the publish pins.
func (d *btDatabase) dropsAPin(t *testing.T) *migrate.Plan {
	t.Helper()
	between := btTables(maps.Clone(d.Compiled.Tables))
	between["page"] = maps.Clone(between["page"])
	between["page"]["agents"] = "TEXT"
	to := btTables(maps.Clone(between))
	to["page"] = maps.Clone(between["page"])
	delete(to["page"], "effective_agents")
	return d.plan(t, d.compiled, d.model(t, d.Compiled.Service, to), d.model(t, d.Compiled.Service, between),
		btStep{Phase: "expand", Subject: "table/page/column/agents", Statements: []string{`ALTER TABLE "page" ADD COLUMN "agents" TEXT`}},
		btStep{Phase: "contract", Subject: "table/space/column/name", Statements: []string{`ALTER TABLE "space" DROP COLUMN "name"`}},
		btStep{Phase: "contract", Subject: "table/page/column/effective_agents", Statements: []string{`ALTER TABLE "page" DROP COLUMN "effective_agents"`}},
	)
}

const btPinned = "its model has no column page.effective_agents, which Record.page and Record.references need"

// unpin publishes the types without the relations: the record borrows
// nothing, and the table and the triggers that needed the page go.
func (d *btDatabase) unpin(t *testing.T) {
	t.Helper()
	d.writeRecord(t, `{"types":{}}`)
	drops := []string{`DROP TRIGGER "trg_page_published_audience_cascade"`, `DROP TRIGGER "trg_record_audience_insert"`, `DROP TABLE "record"`}
	if d.Dialect == migrate.Postgres {
		drops = []string{`DROP TRIGGER trg_page_published_audience_cascade ON "page"`, `DROP TABLE "record"`}
	}
	testdb.Exec(t, d.url, drops...)
}

// TestBtAPublishBetweenThePhases: a plan whose contract breaks a publish is
// refused at its expand. When the publish comes between the phases, as it
// may, for the database still holds what it needs, the contract is refused,
// in this run and the next, until the types are published without the
// relation; then it resumes.
func TestBtAPublishBetweenThePhases(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		ctx := context.Background()
		first := newBtDatabase(t, db, true)
		_, err := first.runner.Apply(ctx, first.dropsAPin(t), migrate.Expand)
		btRefusal(t, err, btPinned)

		d := newBtDatabase(t, db, false)
		plan := d.dropsAPin(t)
		if result := apply(t, d.runner, plan, migrate.Expand); !result.ExpandDone || result.Finished {
			t.Fatalf("expand: %+v", result)
		}
		publish, record := d.publish(t)
		publisher := newRunner(t, d.url)
		publisher.Record = record
		apply(t, publisher, publish, migrate.All)

		before := d.holds(t)
		for _, phase := range []migrate.Phase{migrate.Contract, migrate.All} {
			_, err := d.runner.Apply(ctx, plan, phase)
			btRefusal(t, err, btPinned)
		}
		if after := d.holds(t); after != before {
			t.Fatalf("the refused contract changed the database from\n%s\nto\n%s", before, after)
		}
		if st := status(t, d.runner, plan.Service); st.PlanHash != plan.Hash || st.PlanPhase != migrate.PlanPhaseExpanded {
			t.Fatalf("status %+v", st)
		}
		d.unpin(t)
		if result := apply(t, d.runner, plan, migrate.Contract); !result.Finished {
			t.Fatalf("contract: %+v", result)
		}
	})
}

// TestBtAPublishWhileThePlanRuns: a publish is refused while the compiled
// service's plan is part way through a phase, when the database is at no
// model, and runs once the plan has finished.
func TestBtAPublishWhileThePlanRuns(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		ctx := context.Background()
		d := newBtDatabase(t, db, false)
		to := btTables(maps.Clone(d.Compiled.Tables))
		to["space"] = map[string]string{"id": to["space"]["id"]}
		between := btTables(maps.Clone(d.Compiled.Tables))
		between["page"] = maps.Clone(between["page"])
		between["page"]["one"], between["page"]["two"] = "TEXT", "TEXT"
		to["page"] = between["page"]
		plan := d.plan(t, d.compiled, d.model(t, d.Compiled.Service, to), d.model(t, d.Compiled.Service, between),
			btStep{Phase: "expand", Subject: "one", Statements: []string{`ALTER TABLE "page" ADD COLUMN "one" TEXT`}},
			btStep{Phase: "expand", Subject: "two", Statements: []string{`ALTER TABLE "page" ADD COLUMN "two" TEXT`}},
			btStep{Phase: "contract", Subject: "name", Statements: []string{`ALTER TABLE "space" DROP COLUMN "name"`}},
			btStep{Phase: "contract", Subject: "none"},
		)
		publish, record := d.publish(t)
		publisher := newRunner(t, d.url)
		publisher.Record = record
		stopped := errors.New("stopped")
		for _, at := range []struct {
			step int
			says string
		}{
			{1, "service records-db points at tables of service pages-db, which has plan " + plan.Hash + " in progress (its expand steps are not all done); publish once that plan has finished"},
			{3, "in progress (its contract has started)"},
		} {
			d.runner.AfterStep = func(_ context.Context, step *migrate.Step) error {
				if step.Index == at.step {
					return stopped
				}
				return nil
			}
			if _, err := d.runner.Apply(ctx, plan, migrate.All); !errors.Is(err, stopped) {
				t.Fatalf("the plan did not stop after step %d: %v", at.step, err)
			}
			_, err := publisher.Apply(ctx, publish, migrate.All)
			btRefusal(t, err, at.says)
		}
		d.runner.AfterStep = nil
		apply(t, d.runner, plan, migrate.All)
		apply(t, publisher, publish, migrate.All)
	})
}

// TestBtSQLiteChecksEachStep: on SQLite, where runners take turns by the
// step, each step's transaction makes the check again. A record written
// after a plan's first step stops it before the step that breaks the
// publish, and a compiled service that moves during a publish stops the
// publish before its record. A copy of a table that ran before the publish
// is not held against the plan.
func TestBtSQLiteChecksEachStep(t *testing.T) {
	ctx := context.Background()
	t.Run("a compiled service's plan", func(t *testing.T) {
		d := newBtDatabase(t, testdb.SQLite, false)
		d.runner.AfterStep = func(_ context.Context, step *migrate.Step) error {
			if step.Index == 1 {
				d.writeRecord(t, string(d.Published.Layout))
			}
			return nil
		}
		plan := d.dropsAPin(t)
		_, err := d.runner.Apply(ctx, plan, migrate.All)
		var stepErr *migrate.StepError
		if !errors.As(err, &stepErr) || stepErr.Index != 2 {
			t.Fatalf("apply = %v, want step 2 to fail", err)
		}
		btRefusal(t, err, btPinned)
		if got := testdb.Strings(t, d.url, `SELECT name FROM space`); len(got) != 1 {
			t.Fatalf("the step ran: %v", got)
		}
		d.runner.AfterStep = nil
		d.unpin(t)
		apply(t, d.runner, plan, migrate.All)
	})
	t.Run("a name published meanwhile", func(t *testing.T) {
		d := newBtDatabase(t, testdb.SQLite, false)
		d.runner.AfterStep = func(_ context.Context, step *migrate.Step) error {
			d.writeRecord(t, d.layout(btPlain))
			return nil
		}
		for _, c := range d.Plans {
			if c.Name != "a table of a published name" {
				continue
			}
			plan := d.plan(t, d.compiled, d.modelOf(t, d.Compiled.Service, c.btHolds), nil, c.Steps...)
			_, err := d.runner.Apply(ctx, plan, migrate.All)
			var stepErr *migrate.StepError
			if !errors.As(err, &stepErr) || stepErr.Index != 2 {
				t.Fatalf("apply = %v, want step 2 to fail", err)
			}
			btRefusal(t, err, "its table record has the name of records-db's table record")
		}
	})
	t.Run("a copy that has run", func(t *testing.T) {
		d := newBtDatabase(t, testdb.SQLite, false)
		var again []btStep
		var to btTables
		for _, c := range d.Plans {
			if c.Name == "the table built again" {
				again, to = c.Steps, c.Tables
			}
		}
		slices.Reverse(again)
		// The published trigger that reads page would stop its copy.
		testdb.Exec(t, d.url, `DROP TRIGGER "trg_record_audience_insert"`)
		stopped := errors.New("stopped")
		d.runner.AfterStep = func(context.Context, *migrate.Step) error { return stopped }
		plan := d.plan(t, d.compiled, d.model(t, d.Compiled.Service, to), nil, again...)
		if _, err := d.runner.Apply(ctx, plan, migrate.All); !errors.Is(err, stopped) {
			t.Fatal(err)
		}
		d.writeRecord(t, string(d.Published.Layout))
		d.runner.AfterStep = nil
		if result := apply(t, d.runner, plan, migrate.All); !result.Finished {
			t.Fatalf("resumed: %+v", result)
		}
	})
	t.Run("a publish", func(t *testing.T) {
		d := newBtDatabase(t, testdb.SQLite, false)
		plan, record := d.publish(t)
		steps := []btStep{
			{Phase: "expand", Subject: "note", Statements: plan.Steps[0].Statements},
			{Phase: "expand", Subject: "none"},
		}
		plan = d.plan(t, d.published, plan.Model(), nil, steps...)
		d.runner.Record = record
		d.runner.AfterStep = func(ctx context.Context, step *migrate.Step) error {
			if step.Index == 1 {
				if _, err := newRunner(t, d.url).Adopt(ctx, d.model(t, d.Compiled.Service, btTables{})); err != nil {
					return err
				}
			}
			return nil
		}
		_, err := d.runner.Apply(ctx, plan, migrate.All)
		btRefusal(t, err, "has no table page, which Record.page and Record.references need")
		if got := testdb.Strings(t, d.url, `SELECT count(*) FROM sqlite_master WHERE name = '`+migrate.RecordTable+`'`); got[0] != "0" {
			t.Fatal("the refused publish wrote its record")
		}
	})
}

// TestBtABuildThatTookTheDatabaseOver: a build that took over a runtime
// environment's database has that environment's record, which stays, and the
// tables it names are the build's own.
func TestBtABuildThatTookTheDatabaseOver(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		d := newBtDatabase(t, db, true)
		testdb.Exec(t, d.url, `INSERT INTO `+migrate.RecordTable+` (service, model_hash, documents, layout, versions) VALUES ('pages-db', '`+d.compiled.Hash+`', '[]', '{}', '{}')`)
		tables := maps.Clone(d.Compiled.Tables)
		tables["record"] = d.Published.Tables["record"]
		plan := d.plan(t, d.compiled, d.model(t, d.Compiled.Service, tables), nil, btStep{Phase: "expand", Subject: "none"})
		if result := apply(t, d.runner, plan, migrate.All); !result.Finished {
			t.Fatalf("apply: %+v", result)
		}
	})
}

// TestBtPostgresPublishHoldsTheCompiledService: a publish that borrows
// holds the compiled service's lock from its check to its record, so no
// plan of that service runs between them, and waits for one that holds it;
// a publish that borrows nothing, or is applied already, takes no such
// lock.
func TestBtPostgresPublishHoldsTheCompiledService(t *testing.T) {
	ctx := context.Background()
	d := newBtDatabase(t, testdb.Postgres, false)
	plan, record := d.publish(t)
	free := func() bool {
		return testdb.Strings(t, d.url, fmt.Sprintf(`SELECT pg_try_advisory_lock(%d)`, migrate.LockKey(d.Compiled.Service)))[0] == "true"
	}
	held := openDriver(t, d.url, 0)
	unlock, err := held.Lock(ctx, d.Compiled.Service)
	if err != nil {
		t.Fatal(err)
	}
	if free() {
		t.Fatal("the test holds no lock")
	}
	d.runner.Record = record
	checked := false
	d.runner.AfterStep = func(context.Context, *migrate.Step) error {
		checked = true
		if free() {
			t.Error("a plan of the compiled service may run beside the publish")
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.runner.Apply(ctx, plan, migrate.All)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the publish did not wait: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	if err := unlock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !checked {
		t.Fatalf("the publish: %v (checked: %t)", err, checked)
	}
	if !free() {
		t.Fatal("the publish kept the lock")
	}
	// Applied already, it waits for nothing.
	if unlock, err = held.Lock(ctx, d.Compiled.Service); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlock(ctx) }()
	if again := apply(t, d.runner, plan, migrate.All); !again.AlreadyApplied {
		t.Fatalf("applied again: %+v", again)
	}
}

// TestBtPostgresRoleWithoutTheRecord: a runner whose role may not read the
// record table says the check did not run, and applies the plan.
func TestBtPostgresRoleWithoutTheRecord(t *testing.T) {
	d := newBtDatabase(t, testdb.Postgres, true)
	role := fmt.Sprintf("bt_runner_%d", time.Now().UnixNano())
	testdb.Exec(t, d.url, `CREATE ROLE `+role+` LOGIN PASSWORD 'bt'`)
	t.Cleanup(func() { testdb.Exec(t, d.url, `DROP OWNED BY `+role, `DROP ROLE `+role) })
	testdb.Exec(t, d.url,
		`GRANT USAGE, CREATE ON SCHEMA public TO `+role,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON superschematic_schema_state, superschematic_migrations TO `+role)
	driver, err := postgres.Open(context.Background(), btAsRole(t, d.url, role), postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Close(context.Background()) })
	log := &testLog{t: t}
	r := &migrate.Runner{Driver: driver, Log: log}

	tables := btTables(maps.Clone(d.Compiled.Tables))
	tables["extra"] = map[string]string{"id": "UUID"}
	tables["record"] = d.Published.Tables["record"]
	delete(tables, "page")
	plan := d.plan(t, d.compiled, d.model(t, d.Compiled.Service, tables), nil,
		btStep{Phase: "expand", Subject: "table/extra", Statements: []string{`CREATE TABLE "extra" ("id" UUID)`}})
	if result := apply(t, r, plan, migrate.All); !result.Finished {
		t.Fatalf("apply: %+v", result)
	}
	if want := "the runner's role may not read superschematic_runtime, so it did not check plan " + plan.Hash + " against what is published beside service pages-db"; !log.contains(want) {
		t.Fatalf("the log does not say %q", want)
	}
}

// btAsRole is url as another role of the server.
func btAsRole(t *testing.T, dbURL, role string) string {
	t.Helper()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "bt")
	return u.String()
}

// TestBtDriftOfTwoServices: what the model of the database's other service
// holds is not a service's drift, either way round, and what neither model
// holds still is.
func TestBtDriftOfTwoServices(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		if db == testdb.D1 {
			t.Skip("the D1 fake holds no catalog to read")
		}
		ctx := context.Background()
		dialect := db.Dialect()
		dbURL := testdb.New(t, db)
		r := newRunner(t, dbURL)
		create := plan(t, dialect, "01-create")
		apply(t, r, create, migrate.All)

		// The published service: a table with a unique column, an index, and
		// on Postgres a function, a trigger on the compiled table and a view.
		model := map[string]any{"version": 1, "dialect": dialect, "service": "notes-db", "tables": []any{map[string]any{
			"name": "note", "columns": []any{map[string]any{"name": "id", "type": "INTEGER"}, map[string]any{"name": "body", "type": "TEXT", "nullable": true}},
			"primaryKey": map[string]any{"name": "note_pkey"}, "uniques": []any{map[string]any{"name": "note_body_key"}},
			"indexes": []any{map[string]any{"name": "idx_note_body"}},
		}}}
		statements := []string{
			`CREATE TABLE note (id INTEGER NOT NULL, body TEXT, CONSTRAINT note_pkey PRIMARY KEY (id))`,
			`CREATE UNIQUE INDEX note_body_key ON note (body)`,
			`CREATE INDEX idx_note_body ON note (body)`,
		}
		if dialect == migrate.Postgres {
			statements[1] = `ALTER TABLE note ADD CONSTRAINT note_body_key UNIQUE (body)`
			model["functions"] = []any{map[string]any{"name": "note_clear"}}
			model["triggers"] = []any{map[string]any{"name": "trg_customer_published_references_clear", "table": "customer"}}
			statements = append(statements,
				`CREATE FUNCTION note_clear() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
				`CREATE TRIGGER trg_customer_published_references_clear AFTER DELETE ON customer FOR EACH ROW EXECUTE FUNCTION note_clear()`)
		}
		doc, err := json.Marshal(model)
		if err != nil {
			t.Fatal(err)
		}
		notes, err := migrate.ReadModel(doc)
		if err != nil {
			t.Fatal(err)
		}
		testdb.Exec(t, dbURL, statements...)
		drift := func(model *migrate.Model) string {
			t.Helper()
			lines, err := r.Drift(ctx, model)
			if err != nil {
				t.Fatal(err)
			}
			return strings.Join(lines, "\n")
		}
		// Before its model is recorded it is drift, as any stray table is.
		if got := drift(create.Model()); !strings.Contains(got, "table note: the database holds it") {
			t.Fatalf("the drift of the compiled service:\n%s", got)
		}
		if _, err := r.Adopt(ctx, notes); err != nil {
			t.Fatal(err)
		}
		for _, model := range []*migrate.Model{create.Model(), notes} {
			if got := drift(model); got != "" {
				t.Errorf("service %s differs from a database that holds two services:\n%s", model.Service, got)
			}
		}
		testdb.Exec(t, dbURL, `CREATE TABLE stray (id INTEGER)`, `CREATE INDEX idx_note_by_hand ON note (id)`)
		if got := drift(create.Model()); !strings.Contains(got, "table stray: the database holds it") {
			t.Errorf("a stray table is not drift:\n%s", got)
		}
	})
}
