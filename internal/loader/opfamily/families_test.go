package opfamily

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

func TestOperationSetMarkers(t *testing.T) {
	seen := map[string]bool{}
	for index, step := range steps {
		if step.check == nil || (step.expand == nil) != step.imports {
			t.Errorf("incomplete verification or expansion at step %d", index)
		}
		for _, m := range step.markers {
			if m.origin == "" || seen[m.decorator] {
				t.Errorf("missing origin or duplicate decorator for %s", m.decorator)
			}
			seen[m.decorator] = true
			var set ir.OperationSet
			if err := json.Unmarshal([]byte(fmt.Sprintf(`{"name":"Example","%s":{}}`, m.decorator)), &set); err != nil {
				t.Fatal(err)
			}
			if rank, ok := Priority(m.decorator); !ok || rank != index || !m.is(&set) {
				t.Errorf("%s did not select its operation set", m.decorator)
			}
			if got := DatabaseReason([]*ir.OperationSet{&set}); got == "" || got != m.why {
				t.Errorf("%s database reason = %q", m.decorator, got)
			}
			message := ForClass(&set)
			if message == nil {
				t.Fatalf("%s missing class diagnostics", m.decorator)
			}
			for _, problem := range []verify.OperationsProblem{verify.OperationsMember, verify.OperationsAuthenticated, verify.OperationsEncrypted} {
				if got := message(&set, problem); !strings.Contains(got, "Example") || got != step.message(&set, problem) {
					t.Errorf("%s problem %d: %q", m.decorator, problem, got)
				}
			}
		}
	}
	if len(seen) != 11 {
		t.Errorf("expected all eleven decorators, got %v", seen)
	}
	if ForClass(&ir.OperationSet{}) != nil || DatabaseReason([]*ir.OperationSet{nil, {}}) != "" {
		t.Error("an ordinary operation set must not select a generated family")
	}
}

func TestDatabaseDiagnosticPrecedence(t *testing.T) {
	graph := &ir.OperationSet{GraphOperations: &ir.GraphOperationsConfig{}}
	importer := &ir.OperationSet{Importer: &ir.ImporterConfig{}}
	behavior := &ir.OperationSet{BehaviorOperations: &ir.BehaviorOperationsConfig{}}
	for _, tc := range []struct {
		sets []*ir.OperationSet
		want string
	}{
		{[]*ir.OperationSet{graph, behavior}, "whose tables its @behaviorOperations sets name"},
		{[]*ir.OperationSet{behavior, graph}, "whose version graphs its @graphOperations sets serve"},
		{[]*ir.OperationSet{importer, graph}, "whose tables its @importer classes write"},
	} {
		if got := DatabaseReason(tc.sets); got != tc.want {
			t.Errorf("database reason = %q, want %q", got, tc.want)
		}
	}
}
