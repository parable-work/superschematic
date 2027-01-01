package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// refusedByRows is 03-audit edited to start from from's model, with a step
// before its own, at index at, that the rows seed writes refuse: a required
// column with no default.
func refusedByRows(t *testing.T, db testdb.Backend, from *migrate.Plan, at int) *migrate.Plan {
	t.Helper()
	return edited(t, db.Dialect(), "03-audit", func(p map[string]any) {
		p["from"] = from.To
		refused := map[string]any{
			"phase": "expand", "op": "addColumn", "subject": "table/customer/column/weight",
			"statements": []any{"ALTER TABLE customer ADD COLUMN weight INTEGER NOT NULL"}, "transactional": true,
		}
		own := steps(p)
		all := append(append(append([]any{}, own[:at-1]...), refused), own[at-1:]...)
		for i, step := range all {
			step.(map[string]any)["index"] = i + 1
		}
		p["steps"] = all
	})
}

// failsAt applies p, which must fail at its step at.
func failsAt(t *testing.T, r *migrate.Runner, p *migrate.Plan, at int) {
	t.Helper()
	var stepErr *migrate.StepError
	if _, err := r.Apply(context.Background(), p, migrate.All); !errors.As(err, &stepErr) || stepErr.Index != at {
		t.Fatalf("apply = %v, want step %d to fail", err, at)
	}
	if st := status(t, r, "shop"); st.PlanHash != p.Hash || st.PlanPhase != "" {
		t.Fatalf("status after the failure: %+v", st)
	}
}

// TestReplaceAPlanThatNeverBegan (#1256): a plan in progress none of whose
// steps ran left the database at its from, so a plan from there takes its
// place, and so does the plan that changes nothing, which an undone edit
// plans. A concurrent index build that the rows refuse is taken back, so its
// plan never began either. Every other plan in progress is still to be
// finished first: one a step of which ran, one whose step outside a
// transaction was not taken back, and one whose phase is recorded as done.
func TestReplaceAPlanThatNeverBegan(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		dialect := db.Dialect()
		create := plan(t, dialect, "01-create")
		other := edited(t, dialect, "03-audit", func(p map[string]any) { p["from"] = create.To })
		nothing := edited(t, dialect, "01-create", func(p map[string]any) {
			p["from"] = create.To
			p["steps"] = []any{}
		})
		failing := refusedByRows(t, db, create, 1)
		start := func(t *testing.T) (*migrate.Runner, string) {
			t.Helper()
			url := testdb.New(t, db)
			r := newRunner(t, url)
			apply(t, r, create, migrate.All)
			seed(t, url)
			return r, url
		}
		stands := func(t *testing.T, r *migrate.Runner, p *migrate.Plan) {
			t.Helper()
			if st := status(t, r, "shop"); st.PlanHash != p.Hash || st.ModelHash != create.To {
				t.Fatalf("a refusal changed the state: %+v", st)
			}
		}

		t.Run("another plan from the same model", func(t *testing.T) {
			r, url := start(t)
			failsAt(t, r, failing, 1)
			// The plan has no contract to run, and a plan from another model
			// has nothing to start from.
			refused(t, r, other, migrate.Contract, "plan "+other.Hash+" is not in progress")
			stands(t, r, failing)
			refused(t, r, plan(t, dialect, "04-drop-audit"), migrate.All, "has plan "+failing.Hash+" in progress", "expand steps are not all done")
			stands(t, r, failing)

			result := apply(t, r, other, migrate.All)
			if result.Replaced != failing.Hash || result.Superseded != "" || !result.Finished || !equalInts(result.Ran, ints(1, len(other.Steps))) {
				t.Fatalf("the plan in its place: %+v", result)
			}
			if !r.Log.(*testLog).contains("plan " + other.Hash + " replaces plan " + failing.Hash) {
				t.Error("the runner did not say which plan the new one replaces")
			}
			if st := status(t, r, "shop"); st.ModelHash != other.To || st.PlanHash != "" {
				t.Fatalf("status: %+v", st)
			}
			if got := count(t, url, "customer"); got != "2" {
				t.Errorf("customers: %s", got)
			}
		})

		t.Run("the plan that changes nothing", func(t *testing.T) {
			r, _ := start(t)
			failsAt(t, r, failing, 1)
			if result := apply(t, r, nothing, migrate.All); result.Replaced != failing.Hash || !result.Finished || len(result.Ran) != 0 {
				t.Fatalf("the plan that changes nothing: %+v", result)
			}
			if st := status(t, r, "shop"); st.ModelHash != create.To || st.PlanHash != "" {
				t.Fatalf("status: %+v", st)
			}
		})

		t.Run("from an empty database", func(t *testing.T) {
			r := newRunner(t, testdb.New(t, db))
			broken := edited(t, dialect, "01-create", func(p map[string]any) {
				p["steps"].([]any)[0].(map[string]any)["statements"] = []any{"CREATE INDEX missing_idx ON missing (id)"}
			})
			failsAt(t, r, broken, 1)
			if result := apply(t, r, create, migrate.All); result.Replaced != broken.Hash || !result.Finished {
				t.Fatalf("the plan in its place: %+v", result)
			}
		})

		t.Run("a plan whose first step ran", func(t *testing.T) {
			r, _ := start(t)
			partial := refusedByRows(t, db, create, 2)
			failsAt(t, r, partial, 2)
			refused(t, r, other, migrate.All, "has plan "+partial.Hash+" in progress", "expand steps are not all done")
			refused(t, r, nothing, migrate.All, "has plan "+partial.Hash+" in progress")
			stands(t, r, partial)
		})

		// A step outside a transaction, whose statements the edit changes.
		building := func(t *testing.T, statements []any, edits ...func(step map[string]any)) *migrate.Plan {
			t.Helper()
			if db != testdb.Postgres {
				t.Skip("every step runs in a transaction")
			}
			return edited(t, dialect, "03-audit", func(p map[string]any) {
				step := map[string]any{
					"index": 1, "phase": "expand", "op": "createIndex", "subject": "table/customer/index/customer_name_key",
					"statements":    statements,
					"transactional": false, "recovery": []any{"DROP INDEX CONCURRENTLY IF EXISTS customer_name_key"},
				}
				for _, edit := range edits {
					edit(step)
				}
				p["from"] = create.To
				p["steps"] = []any{step}
			})
		}
		const build = "CREATE UNIQUE INDEX CONCURRENTLY customer_name_key ON customer (name)"
		indexes := func(t *testing.T, url string) string {
			t.Helper()
			return strings.Join(testdb.Strings(t, url, `SELECT indexrelid::regclass::text || ' ' || indisvalid FROM pg_index WHERE indexrelid = to_regclass('customer_name_key')`), ", ")
		}

		t.Run("a plan whose index build the rows refuse", func(t *testing.T) {
			refusedBuild := building(t, []any{build})
			for _, next := range []*migrate.Plan{other, nothing} {
				r, url := start(t)
				testdb.Exec(t, url, `INSERT INTO customer (id, name) VALUES (3, 'Ada')`)
				failsAt(t, r, refusedBuild, 1)
				if st := status(t, r, "shop"); len(st.Steps) != 0 || indexes(t, url) != "" {
					t.Fatalf("the build left steps %+v and the indexes %q", st.Steps, indexes(t, url))
				}
				if result := apply(t, r, next, migrate.All); result.Replaced != refusedBuild.Hash || !result.Finished {
					t.Fatalf("the plan in its place: %+v", result)
				}
				if st := status(t, r, "shop"); st.ModelHash != next.To || st.PlanHash != "" {
					t.Fatalf("status: %+v", st)
				}
			}

			// The same plan starts again once the rows let it.
			r, url := start(t)
			testdb.Exec(t, url, `INSERT INTO customer (id, name) VALUES (3, 'Ada')`)
			failsAt(t, r, refusedBuild, 1)
			testdb.Exec(t, url, `DELETE FROM customer WHERE id = 3`)
			if result := apply(t, r, refusedBuild, migrate.All); !result.Finished || indexes(t, url) != "customer_name_key true" {
				t.Fatalf("the plan again: %+v, indexes %q", result, indexes(t, url))
			}
		})

		t.Run("a plan whose step outside a transaction is not taken back", func(t *testing.T) {
			for name, c := range map[string]struct {
				before  string
				plan    *migrate.Plan
				indexes string
			}{
				"an earlier statement ran": {
					plan:    building(t, []any{"UPDATE customer SET name = 'Ada'", build}),
					indexes: "customer_name_key false",
				},
				"it has no recovery": {
					before:  `INSERT INTO customer (id, name) VALUES (3, 'Ada')`,
					plan:    building(t, []any{build}, func(step map[string]any) { delete(step, "recovery") }),
					indexes: "customer_name_key false",
				},
				"its recovery fails": {
					before:  `INSERT INTO customer (id, name) VALUES (3, 'Ada')`,
					plan:    building(t, []any{build}, func(step map[string]any) { step["recovery"] = []any{"DROP INDEX missing_idx"} }),
					indexes: "customer_name_key false",
				},
				// The index somebody built first is not the step's to drop.
				"the name is taken": {
					before:  `CREATE INDEX customer_name_key ON customer (name)`,
					plan:    building(t, []any{build}),
					indexes: "customer_name_key true",
				},
			} {
				t.Run(name, func(t *testing.T) {
					r, url := start(t)
					if c.before != "" {
						testdb.Exec(t, url, c.before)
					}
					failsAt(t, r, c.plan, 1)
					if got := indexes(t, url); got != c.indexes {
						t.Errorf("the indexes are %q, want %q", got, c.indexes)
					}
					refused(t, r, other, migrate.All, "has plan "+c.plan.Hash+" in progress", "expand steps are not all done")
					stands(t, r, c.plan)
				})
			}
		})

		t.Run("a plan whose index build an earlier run started", func(t *testing.T) {
			interrupted := building(t, []any{build})
			r, url := start(t)
			testdb.Exec(t, url, `INSERT INTO customer (id, name) VALUES (3, 'Ada')`)
			failsAt(t, r, interrupted, 1)
			testdb.Exec(t, url, `INSERT INTO superschematic_migrations (plan_hash, step, service, phase, subject, sql_hash, started_at) VALUES ('`+interrupted.Hash+`', 1, 'shop', 'expand', 'table/customer/index/customer_name_key', '', now())`)
			failsAt(t, r, interrupted, 1)
			refused(t, r, other, migrate.All, "has plan "+interrupted.Hash+" in progress")
			stands(t, r, interrupted)
		})

		t.Run("a plan whose expand is recorded as done", func(t *testing.T) {
			// Written before plans carried their expanded model, and with no
			// expand step to log.
			old := edited(t, dialect, evolveFixture(db), func(p map[string]any) {
				var kept []any
				for _, s := range steps(p) {
					if step := s.(map[string]any); step["phase"] == "contract" {
						step["index"] = len(kept) + 1
						kept = append(kept, step)
					}
				}
				p["steps"] = kept
				delete(p, "expanded")
				delete(p, "expandedModel")
			})
			r, _ := start(t)
			apply(t, r, old, migrate.Expand)
			refused(t, r, other, migrate.All, "has plan "+old.Hash+" in progress", "expand steps are done")
			stands(t, r, old)
		})
	})
}
