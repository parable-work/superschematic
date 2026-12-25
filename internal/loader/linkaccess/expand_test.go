package linkaccess

import (
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/registry"
)

// TestPlBuildBehaviorOperationsAreDeclared: each operation a link alone may
// run is one its behavior declares on a row, at a level a link can have, and
// makes no row, so a renamed operation leaves no entry that opens nothing.
func TestPlBuildBehaviorOperationsAreDeclared(t *testing.T) {
	reg := registry.New(naming.Default())
	for name, operations := range behaviorOperations {
		declared, ok := reg.Behavior(name)
		if !ok {
			t.Errorf("no behavior is named %s", name)
			continue
		}
		for _, operation := range operations {
			i := slices.IndexFunc(declared.Operations, func(o registry.BehaviorOperation) bool { return o.Name == operation })
			if i < 0 {
				t.Errorf("%s declares no operation %s", name, operation)
				continue
			}
			op := declared.Operations[i]
			if op.Scope != "" && op.Scope != "instance" {
				t.Errorf("%s.%s runs on the %s, not on a row", name, operation, op.Scope)
			}
			if op.Creates || op.Writes && op.Level != "comment" {
				t.Errorf("%s.%s writes at the level %q (creates: %v)", name, operation, op.Level, op.Creates)
			}
		}
	}
}
