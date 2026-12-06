package sqlmigrate

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
)

func buildEnqueuePlan(t *testing.T, dialect Dialect, before, after func(*ir.Schema), opts Options) *Plan {
	t.Helper()
	var editBefore, editAfter func(*ir.Schema)
	if dialect == SQLite {
		editBefore = andThen(sqliteShop, before)
		editAfter = andThen(sqliteShop, after)
	} else {
		editBefore = before
		editAfter = after
	}
	pc := planCase{dialect: dialect, before: editBefore, after: editAfter}
	from, to := pc.models(t)
	plan, err := Diff(from, to, opts)
	if err != nil {
		t.Fatalf("diff (%s): %v", dialect, err)
	}
	return plan
}

func isOrderShippedBackfill(stmt string) bool {
	return strings.HasPrefix(stmt, `INSERT INTO "order_shipped_queue"`) ||
		strings.HasPrefix(stmt, `INSERT INTO order_shipped_queue`)
}

func countBackfillStatements(plan *Plan) int {
	n := 0
	for _, step := range plan.Steps {
		for _, stmt := range step.Statements {
			if isOrderShippedBackfill(stmt) {
				n++
			}
		}
	}
	return n
}

func TestEnqueueBackfillOnWhenChangeEdgeCases(t *testing.T) {
	dialects := []Dialect{Postgres, SQLite}

	t.Run("backfillOnWhenChange alone does not backfill on trigger creation", func(t *testing.T) {
		for _, d := range dialects {
			plan := buildEnqueuePlan(t, d,
				func(s *ir.Schema) { shipQueue(s, shipKey) },
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"insert", "update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				},
				Options{},
			)
			if got := countBackfillStatements(plan); got != 0 {
				t.Errorf("%s: got %d backfill statements on trigger creation without backfill: true, want 0", d, got)
			}
		}
	})

	t.Run("changing both on and when backfills once without duplicate", func(t *testing.T) {
		for _, d := range dialects {
			plan := buildEnqueuePlan(t, d,
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
				},
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"insert", "update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				},
				Options{},
			)
			if got := countBackfillStatements(plan); got != 1 {
				t.Errorf("%s: got %d backfill statements, want 1; steps: %+v", d, got, plan.Steps)
			}
			if d == Postgres {
				fnSteps := 0
				for _, step := range plan.Steps {
					if step.Op == "replaceFunction" {
						fnSteps++
						for _, stmt := range step.Statements {
							if isOrderShippedBackfill(stmt) {
								t.Errorf("postgres: backfill should attach to replaceTrigger when on also changes, not replaceFunction")
							}
						}
					}
				}
				if fnSteps != 1 {
					t.Errorf("postgres: got %d replaceFunction steps, want 1", fnSteps)
				}
			}
		}
	})

	t.Run("adding insert to existing update trigger without when change does not re-backfill", func(t *testing.T) {
		for _, d := range dialects {
			plan := buildEnqueuePlan(t, d,
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.Backfill = true
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				},
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"insert", "update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.Backfill = true
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				},
				Options{},
			)
			if got := countBackfillStatements(plan); got != 0 {
				t.Errorf("%s: got %d backfill statements when when is unchanged, want 0", d, got)
			}
		}
	})

	t.Run("column rename with unchanged semantic when does not re-backfill", func(t *testing.T) {
		for _, d := range dialects {
			plan := buildEnqueuePlan(t, d,
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"insert", "update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				},
				func(s *ir.Schema) {
					shipQueue(s, shipKey)
					enqueueShip(s, []string{"insert", "update"}, "note")
					def := typeNamed(s, "Order").EnqueueOnChange[0]
					def.BackfillOnWhenChange = true
					def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
					fieldNamed(s, "Order", "note").SQLName = "memo"
				},
				Options{},
			)
			if got := countBackfillStatements(plan); got != 0 {
				t.Errorf("%s: got %d backfill statements on renamed column with same when, want 0", d, got)
			}
		}
	})

	t.Run("removing when or adding when with backfillOnWhenChange both backfill", func(t *testing.T) {
		cases := []struct {
			name       string
			beforeWhen []*ir.EnqueueCondition
			afterWhen  []*ir.EnqueueCondition
		}{
			{
				name:       "remove when",
				beforeWhen: []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}},
				afterWhen:  nil,
			},
			{
				name:       "add when",
				beforeWhen: nil,
				afterWhen:  []*ir.EnqueueCondition{{Field: "note", NotNull: true}},
			},
		}
		for _, tc := range cases {
			for _, d := range dialects {
				plan := buildEnqueuePlan(t, d,
					func(s *ir.Schema) {
						shipQueue(s, shipKey)
						enqueueShip(s, []string{"insert", "update"}, "note")
						def := typeNamed(s, "Order").EnqueueOnChange[0]
						def.BackfillOnWhenChange = true
						def.When = tc.beforeWhen
					},
					func(s *ir.Schema) {
						shipQueue(s, shipKey)
						enqueueShip(s, []string{"insert", "update"}, "note")
						def := typeNamed(s, "Order").EnqueueOnChange[0]
						def.BackfillOnWhenChange = true
						def.When = tc.afterWhen
					},
					Options{},
				)
				if got := countBackfillStatements(plan); got != 1 {
					t.Errorf("%s (%s): got %d backfill statements, want 1", tc.name, d, got)
				}
			}
		}
	})

	t.Run("postgres atomic lock plus function replace plus backfill", func(t *testing.T) {
		plan := buildEnqueuePlan(t, Postgres,
			func(s *ir.Schema) {
				shipQueue(s, shipKey)
				enqueueShip(s, []string{"insert", "update"}, "note")
				def := typeNamed(s, "Order").EnqueueOnChange[0]
				def.BackfillOnWhenChange = true
				def.When = []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
			},
			func(s *ir.Schema) {
				shipQueue(s, shipKey)
				enqueueShip(s, []string{"insert", "update"}, "note")
				def := typeNamed(s, "Order").EnqueueOnChange[0]
				def.BackfillOnWhenChange = true
				def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
			},
			Options{},
		)
		if len(plan.Steps) != 1 {
			t.Fatalf("got %d steps, want 1 atomic step: %+v", len(plan.Steps), plan.Steps)
		}
		step := plan.Steps[0]
		if step.Op != "replaceFunction" || !step.Transactional {
			t.Fatalf("got step op=%q transactional=%v, want transactional replaceFunction", step.Op, step.Transactional)
		}
		if len(step.Statements) != 3 {
			t.Fatalf("got %d statements, want 3 (LOCK, CREATE OR REPLACE FUNCTION, INSERT): %v", len(step.Statements), step.Statements)
		}
		if step.Statements[0] != `LOCK TABLE "order" IN SHARE ROW EXCLUSIVE MODE` {
			t.Errorf("stmt[0] = %q, want LOCK TABLE", step.Statements[0])
		}
		if !strings.Contains(step.Statements[1], `EXECUTE $fn$CREATE OR REPLACE FUNCTION`) {
			t.Errorf("stmt[1] = %q, want CREATE OR REPLACE FUNCTION", step.Statements[1])
		}
		if !isOrderShippedBackfill(step.Statements[2]) {
			t.Errorf("stmt[2] = %q, want INSERT INTO backfill", step.Statements[2])
		}
	})

	t.Run("sqlite table rebuild runs when-change backfill inside copyTable", func(t *testing.T) {
		plan := buildEnqueuePlan(t, SQLite,
			func(s *ir.Schema) {
				shipQueue(s, shipKey)
				enqueueShip(s, []string{"insert", "update"}, "note")
				def := typeNamed(s, "Order").EnqueueOnChange[0]
				def.BackfillOnWhenChange = true
				def.When = []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
			},
			func(s *ir.Schema) {
				shipQueue(s, shipKey)
				enqueueShip(s, []string{"insert", "update"}, "note")
				def := typeNamed(s, "Order").EnqueueOnChange[0]
				def.BackfillOnWhenChange = true
				def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
				fieldNamed(s, "Order", "total").Required = false // forces copyTable in Expand
			},
			Options{},
		)
		if got := countBackfillStatements(plan); got != 1 {
			t.Fatalf("got %d backfill statements, want 1", got)
		}
		foundInCopy := false
		for _, step := range plan.Steps {
			if step.Op == "replaceTrigger" {
				t.Errorf("unexpected standalone replaceTrigger step during table rebuild")
			}
			if step.Op == "copyTable" {
				for _, stmt := range step.Statements {
					if strings.HasPrefix(stmt, `INSERT INTO "order_shipped_queue"`) {
						foundInCopy = true
					}
				}
			}
		}
		if !foundInCopy {
			t.Errorf("expected backfill statement inside copyTable step")
		}
	})

	t.Run("sqliteTriggerWhen parses WHEN clauses from inspected SQLite triggers", func(t *testing.T) {
		fromSchema := planCase{}.load(t, andThen(sqliteShop, func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.BackfillOnWhenChange = true
			def.When = []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
		}))
		toSchema := planCase{}.load(t, andThen(sqliteShop, func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.BackfillOnWhenChange = true
			def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		}))
		fromModel, err := BuildModel(fromSchema, sqlgen.Options{SchemaName: "shop-db"}, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		toModel, err := BuildModel(toSchema, sqlgen.Options{SchemaName: "shop-db"}, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		var fromInsert *Trigger
		for _, tr := range fromModel.Triggers {
			if strings.HasSuffix(tr.Name, "_insert") {
				fromInsert = tr
			}
		}
		if fromInsert == nil {
			t.Fatal("missing _insert trigger in fromModel")
		}
		if got := sqliteTriggerWhen(fromInsert.Definition); got != fromInsert.When {
			t.Fatalf("sqliteTriggerWhen(%q) = %q, want %q", fromInsert.Definition, got, fromInsert.When)
		}
		// Simulate reading an inspected trigger whose definition differs from toModel.
		readTrigger := &Trigger{
			Table:      fromInsert.Table,
			Name:       fromInsert.Name,
			Definition: fromInsert.Definition,
			When:       sqliteTriggerWhen(fromInsert.Definition),
		}
		inspected := *fromModel
		inspected.Triggers = make([]*Trigger, len(fromModel.Triggers))
		for i, tr := range fromModel.Triggers {
			if tr == fromInsert {
				inspected.Triggers[i] = readTrigger
			} else {
				cp := *tr
				cp.When = sqliteTriggerWhen(tr.Definition)
				inspected.Triggers[i] = &cp
			}
		}
		plan, err := Diff(&inspected, toModel, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := countBackfillStatements(plan); got != 1 {
			t.Errorf("got %d backfill statements diffing inspected SQLite model, want 1", got)
		}
	})
}
