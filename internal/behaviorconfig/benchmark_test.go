package behaviorconfig_test

import (
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Compare one verification and typed read on a new use with the same
// operation on a use copied by a later pass over the assembled IR.
func BenchmarkWorkflowConfig(b *testing.B) {
	declaration, _ := registry.New(naming.Default()).Behavior("Workflow")
	raw := ir.BehaviorRef{Name: "Workflow", Field: "status", Config: json.RawMessage(`{"states":["draft","open","done"],"transitions":[{"from":"draft","to":"open"},{"from":"open","to":"done"}]}`)}
	for _, name := range []string{"new", "prepared"} {
		b.Run(name, func(b *testing.B) {
			ref := raw
			if name == "prepared" {
				if err := declaration.ValidateUse(&ref); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				use := ref
				if err := declaration.ValidateUse(&use); err != nil {
					b.Fatal(err)
				}
				if config, ok := behaviorconfig.Read[behaviorconfig.Workflow](use); !ok || len(config.Transitions) != 2 {
					b.Fatal("wrong transitions")
				}
			}
		})
	}
}
