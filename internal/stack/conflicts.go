package stack

import (
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Conflicts returns what keeps environments of one stack from being
// deployed beside each other, as their target says of each pair on it
// (registry.TargetSpec.Conflicts), in the order given. Each is a warning:
// a stack may declare two environments and deploy one.
func Conflicts(reg *registry.Registry, envs []*ir.ResolvedEnvironment) []string {
	var out []string
	for i, a := range envs {
		target, ok := reg.Target(a.Target)
		if !ok || target.Conflicts == nil {
			continue
		}
		for _, b := range envs[i+1:] {
			if b.Target == a.Target {
				out = append(out, target.Conflicts(a, b)...)
			}
		}
	}
	return out
}
