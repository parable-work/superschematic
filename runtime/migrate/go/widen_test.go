package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// countingDriver counts the calls that reach a database through a driver:
// a run refused before any SQL makes none.
type countingDriver struct {
	migrate.Driver
	calls int
}

func (d *countingDriver) Lock(ctx context.Context, service string) (func(context.Context) error, error) {
	d.calls++
	return d.Driver.Lock(ctx, service)
}

func (d *countingDriver) Transact(ctx context.Context, opts migrate.TxOptions, fn func(ctx context.Context, conn migrate.Conn) error) error {
	d.calls++
	return d.Driver.Transact(ctx, opts, fn)
}

func (d *countingDriver) Session(ctx context.Context, fn func(ctx context.Context, conn migrate.Conn) error) error {
	d.calls++
	return d.Driver.Session(ctx, fn)
}

// widenOnly returns a widen-only runner over driver whose calls it counts.
func widenOnly(t testing.TB, driver migrate.Driver) (*migrate.Runner, *countingDriver) {
	t.Helper()
	counted := &countingDriver{Driver: driver}
	return &migrate.Runner{Driver: counted, Log: &testLog{t: t}, WidenOnly: true}, counted
}

// refusedAsNarrowing applies p in phase and fails the test unless the run
// is refused with a WidenOnlyError before any call reaches the database.
// It returns the error.
func refusedAsNarrowing(t *testing.T, r *migrate.Runner, counted *countingDriver, p *migrate.Plan, phase migrate.Phase) *migrate.WidenOnlyError {
	t.Helper()
	before := counted.calls
	result, err := r.Apply(context.Background(), p, phase)
	var narrowing *migrate.WidenOnlyError
	if !errors.As(err, &narrowing) || !errors.Is(err, migrate.ErrRefused) || result != nil {
		t.Fatalf("apply %s = %+v, %v; want a widen-only refusal", p.Hash, result, err)
	}
	if counted.calls != before {
		t.Fatalf("a refused plan reached the database %d times", counted.calls-before)
	}
	if narrowing.Plan != p.Hash || !strings.Contains(err.Error(), "widen-only refuses plan "+p.Hash) {
		t.Fatalf("the refusal %q does not name plan %s", err, p.Hash)
	}
	return narrowing
}

// refusedInEveryPhase applies p in each phase and fails the test unless
// every one is refused as refusedAsNarrowing checks, at the same step: the
// guard reads the whole plan, whatever phase is asked for. It returns the
// refusal.
func refusedInEveryPhase(t *testing.T, r *migrate.Runner, counted *countingDriver, p *migrate.Plan) *migrate.WidenOnlyError {
	t.Helper()
	whole := refusedAsNarrowing(t, r, counted, p, migrate.All)
	for _, phase := range []migrate.Phase{migrate.Expand, migrate.Contract} {
		if got := refusedAsNarrowing(t, r, counted, p, phase); got.Error() != whole.Error() {
			t.Fatalf("asked for %s the plan is refused with %q, and asked for whole with %q", phase, got, whole)
		}
	}
	return whole
}

// withHazard is 01-create with one hazard of class on its second step.
func withHazard(t *testing.T, dialect migrate.Dialect, class string) *migrate.Plan {
	t.Helper()
	return edited(t, dialect, "01-create", func(p map[string]any) {
		step := steps(p)[1].(map[string]any)
		step["hazards"] = []any{
			map[string]any{"id": "blocking:" + step["subject"].(string), "class": "blocking", "subject": step["subject"], "reason": "It holds a lock."},
			map[string]any{"id": class + ":" + step["subject"].(string), "class": class, "subject": step["subject"], "reason": "A test's hazard."},
		}
	})
}

// TestWidenOnlyRefusesByHazardClass: a widen-only run refuses, before any
// SQL, a plan with an expand step that carries any hazard class but
// blocking, a class the runner does not know and a hazard of no class
// included, and names the step and the class. It runs a plan whose only
// hazards are blocking.
func TestWidenOnlyRefusesByHazardClass(t *testing.T) {
	url := testdb.NewSQLite(t)
	r, counted := widenOnly(t, openDriver(t, url, 0))
	for _, class := range []string{
		migrate.HazardDestructive, migrate.HazardCompat, migrate.HazardDataDependent, migrate.HazardCopyTable,
		migrate.HazardAPIBreaking, migrate.HazardHistory, migrate.HazardRawSQL, "a-class-of-a-later-compiler", "",
	} {
		p := withHazard(t, migrate.SQLite, class)
		narrowing := refusedInEveryPhase(t, r, counted, p)
		if narrowing.Index != 2 || narrowing.Subject != p.Steps[1].Subject || narrowing.Phase != migrate.Expand ||
			narrowing.Hazard == nil || narrowing.Hazard.Class != class {
			t.Errorf("class %q: refused at %+v, want step 2 for its hazard", class, narrowing)
		}
		says := "step 2 (" + p.Steps[1].Subject + ") is an expand step that carries the hazard " + class
		if class == "" {
			says = "step 2 (" + p.Steps[1].Subject + ") is an expand step that carries a hazard of no class"
		}
		if !strings.Contains(narrowing.Error(), says) {
			t.Errorf("class %q: %q does not say %q", class, narrowing, says)
		}
	}
	if st := status(t, r, "shop"); st.Recorded {
		t.Fatalf("a refused plan left state: %+v", st)
	}
	blocking := edited(t, migrate.SQLite, "01-create", func(p map[string]any) {
		for _, s := range steps(p) {
			step := s.(map[string]any)
			step["hazards"] = []any{map[string]any{"id": "blocking:" + step["subject"].(string), "class": "blocking", "subject": step["subject"], "reason": "It holds a lock."}}
		}
	})
	if result := apply(t, r, blocking, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(blocking.Steps))) {
		t.Fatalf("a plan whose hazards are all blocking: %+v", result)
	}
}

// TestWidenOnly: a widen-only run applies an additive plan, and refuses,
// before any SQL and whatever phase is asked for, a plan with a contract
// step or a hazard other than blocking.
// 04-drop-audit is the plan back from 03-audit's model to the model before
// it: a widen-only run refuses it, and runs it as a compensating reverse
// when the caller allows one. The exception needs the policy, and lets no
// plan from an empty database through.
func TestWidenOnly(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		dialect := db.Dialect()
		create, evolve := plan(t, dialect, "01-create"), plan(t, dialect, evolveFixture(db))
		audit, dropAudit := plan(t, dialect, "03-audit"), plan(t, dialect, "04-drop-audit")
		if dropAudit.From != audit.To || dropAudit.To != audit.From {
			t.Fatal("04-drop-audit is not the plan back from 03-audit")
		}
		skipForeignKeysOff(t, db, evolve)
		url := testdb.New(t, db)
		r, counted := widenOnly(t, openDriver(t, url, 0))
		log := r.Log.(*testLog)

		if result := apply(t, r, create, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(create.Steps))) {
			t.Fatalf("an additive plan: %+v", result)
		}

		// 02 drops a column in contract: it is refused in every phase, its
		// expand phase included, and none of its steps runs.
		refusedInEveryPhase(t, r, counted, evolve)
		if st := status(t, r, "shop"); st.ModelHash != create.To || st.PlanHash != "" {
			t.Fatalf("a refused plan changed the state: %+v", st)
		}
		plain := newRunner(t, url)
		apply(t, plain, evolve, migrate.All)

		if result := apply(t, r, audit, migrate.All); !result.Finished {
			t.Fatalf("an additive plan: %+v", result)
		}
		// Its one step is a contract step, which the expand phase would not
		// run: the plan is refused there too.
		back := refusedInEveryPhase(t, r, counted, dropAudit)
		if back.Index != 1 || back.Subject != "table/audit" || back.Phase != migrate.Contract || back.Hazard != nil ||
			!strings.Contains(back.Error(), "step 1 (table/audit) is a contract step") {
			t.Fatalf("the plan back is refused at %+v, want its contract step", back)
		}
		if got := count(t, url, "audit"); got != "0" {
			t.Fatalf("audit after the refusal holds %s rows", got)
		}

		// The exception alone is refused: it excepts from no policy.
		_, err := (&migrate.Runner{Driver: counted, Log: log, AllowCompensatingReverse: true}).Apply(context.Background(), dropAudit, migrate.All)
		if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "AllowCompensatingReverse needs WidenOnly") {
			t.Fatalf("the exception without the policy = %v", err)
		}

		r.AllowCompensatingReverse = true
		result := apply(t, r, dropAudit, migrate.All)
		if !result.Finished || !equalInts(result.Ran, []int{1}) {
			t.Fatalf("the compensating reverse: %+v", result)
		}
		if !log.contains("plan " + dropAudit.Hash + " runs as a compensating reverse: step 1 (table/audit) is a contract step") {
			t.Fatal("the runner did not say it ran a compensating reverse")
		}
		if st := status(t, r, "shop"); st.ModelHash != audit.From || st.PlanHash != "" {
			t.Fatalf("status after the compensating reverse: %+v", st)
		}
		// The exception lets a plan through that widens, as the policy does.
		if result := apply(t, r, audit, migrate.All); !result.Finished {
			t.Fatalf("an additive plan under the exception: %+v", result)
		}
	})
}

// TestCompensatingReverseStartsFromAnAppliedModel: a plan from an empty
// database reverses nothing, so the exception does not let it through
// when a widen-only run refuses it.
func TestCompensatingReverseStartsFromAnAppliedModel(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db testdb.Backend) {
		url := testdb.New(t, db)
		r, counted := widenOnly(t, openDriver(t, url, 0))
		r.AllowCompensatingReverse = true
		p := withHazard(t, db.Dialect(), migrate.HazardDestructive)
		narrowing := refusedAsNarrowing(t, r, counted, p, migrate.All)
		if narrowing.Index != 2 {
			t.Fatalf("refused at %+v", narrowing)
		}
		_, err := r.Apply(context.Background(), p, migrate.All)
		if !strings.Contains(err.Error(), "starts from an empty database, so it reverses nothing") {
			t.Fatalf("%q does not say the plan reverses nothing", err)
		}
		if st := status(t, r, "shop"); st.Recorded {
			t.Fatalf("a refused plan left state: %+v", st)
		}
	})
}

// TestWidenOnlyByPhase: the guard reads the whole plan, not the phase
// asked for. 02's expand steps all widen and its contract drops a column:
// a widen-only run refuses it asked for expand, contract and all, at its
// first contract step, and runs none of its expand steps, which would
// leave a plan the run could never finish. Nor does it read what is left
// to run: once another runner has run 02's expand steps, the plan is
// refused in every phase as before, and the state stays as that runner
// left it. A plan from the expanded model back, which supersedes the
// pending contract, is a compensating reverse.
func TestWidenOnlyByPhase(t *testing.T) {
	url := testdb.NewPostgres(t)
	create, evolve, supersede := plan(t, migrate.Postgres, "01-create"), plan(t, migrate.Postgres, "02-evolve"), plan(t, migrate.Postgres, "supersede-02")
	r, counted := widenOnly(t, openDriver(t, url, 0))
	apply(t, r, create, migrate.All)

	atContract := func(when string) {
		t.Helper()
		refused := refusedInEveryPhase(t, r, counted, evolve)
		if refused.Index != 4 || refused.Subject != "table/customer/column/name" || refused.Phase != migrate.Contract || refused.Hazard != nil {
			t.Fatalf("%s 02 is refused at %+v, want its first contract step", when, refused)
		}
	}
	atContract("before any of it ran")
	if got := testdb.Strings(t, url, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'order' AND column_name = 'note'`); got[0] != "0" {
		t.Fatal("a refused plan ran its first expand step")
	}
	if st := status(t, r, "shop"); st.ModelHash != create.To || st.PlanHash != "" {
		t.Fatalf("a refused plan changed the state: %+v", st)
	}

	// A runner that is not widen-only runs 02's expand steps. What is left
	// is the contract alone, and the plan is refused as it was.
	result := apply(t, newRunner(t, url), evolve, migrate.Expand)
	if !result.ExpandDone || result.Finished || !equalInts(result.Ran, []int{1, 2, 3}) {
		t.Fatalf("the expand phase: %+v", result)
	}
	atContract("with its expand steps run")
	if st := status(t, r, "shop"); st.PlanHash != evolve.Hash || st.ModelHash != evolve.Expanded || len(st.Steps) != 3 {
		t.Fatalf("status between the phases: %+v", st)
	}

	// The plan from the expanded model has a contract step of its own.
	late := refusedInEveryPhase(t, r, counted, supersede)
	if late.Index != 2 || late.Phase != migrate.Contract {
		t.Fatalf("the superseding plan is refused at %+v", late)
	}
	r.AllowCompensatingReverse = true
	result = apply(t, r, supersede, migrate.All)
	if result.Superseded != evolve.Hash || !result.Finished {
		t.Fatalf("the superseding plan as a compensating reverse: %+v", result)
	}
	if got := testdb.Strings(t, url, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'customer' AND column_name = 'name'`); got[0] != "1" {
		t.Fatal("the superseded contract ran: customer.name is gone")
	}
}
