package sqlmigrate

import (
	"regexp"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// definerCreate takes the CREATE OR REPLACE FUNCTION statement out of the
// DO statement that creates a queue-writing trigger function (D103).
var definerCreate = regexp.MustCompile(`(?s)EXECUTE \$fn\$(CREATE OR REPLACE FUNCTION .*\$\$ LANGUAGE plpgsql) SECURITY DEFINER SET search_path = \$fn\$`)

// A database a build before D103's trigger rights made holds its
// queue-writing trigger functions as that build wrote them: with the
// writer's rights, or with their owner's and SET search_path FROM CURRENT,
// which searches pg_temp first. A plan from either model, to the same
// schema as this build models it, replaces each function with the
// statement that pins its search_path, and changes nothing else: the
// triggers go on executing the functions under their names.
func TestPlanRewritesQueueTriggerFunctionsOfAnOlderBuild(t *testing.T) {
	edit := func(s *ir.Schema) {
		productPhase(true)(s)
		shipQueue(s, shipKey)
		enqueueShip(s, []string{"insert", "update"}, "note")
	}
	for name, tail := range map[string]string{
		"the writer's rights":                 "",
		"SET search_path FROM CURRENT (#893)": " SECURITY DEFINER SET search_path FROM CURRENT",
	} {
		t.Run(name, func(t *testing.T) {
			from, to := planCase{before: edit, after: edit}.models(t)
			want := map[string]string{}
			for _, f := range from.Functions {
				m := definerCreate.FindStringSubmatch(f.Definition)
				if m == nil {
					continue
				}
				if !strings.HasPrefix(f.Definition, "DO $pin$\n") || !strings.HasSuffix(f.Definition, "|| path || ', pg_temp';\nEND\n$pin$") {
					t.Fatalf("%s is not created by the statement that pins its search_path:\n%s", f.Name, f.Definition)
				}
				want[f.Name] = f.Definition
				f.Definition = m[1] + tail
			}
			for _, name := range []string{"product_changes", "order_enqueue_order_shipped"} {
				if want[name] == "" {
					t.Fatalf("the model holds no queue-writing function %s: %v", name, want)
				}
			}
			plan, err := Diff(from, to, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Steps) != len(want) {
				t.Fatalf("the plan has %d steps, want one per function of %d: %+v", len(plan.Steps), len(want), plan.Steps)
			}
			for _, step := range plan.Steps {
				name := strings.TrimPrefix(step.Subject, "function/")
				if step.Op != "replaceFunction" || len(step.Statements) != 1 || step.Statements[0] != want[name] || want[name] == "" {
					t.Errorf("step %d is %s of %s with %q, want replaceFunction with the function's statement of this build", step.Index, step.Op, step.Subject, step.Statements)
				}
			}
		})
	}
}
