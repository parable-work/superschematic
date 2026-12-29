package registry

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// checkDecorator returns @check, from @superschematic/schema and in a
// schema of any kind: what must be true of one whole value of the class,
// across its fields. Apply reads the declaration's shape, the same way the
// data forms' reader does (ir.CheckDefOf). ir.Schema.Validate checks what
// the declaration alone decides, and verification checks it against the
// class's fields and their types, in every authoring form.
func checkDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "check", Packages: []string{pkgSchema}, Target: TargetType,
		Apply: func(n Node, args []any, _ Site) error {
			if len(args) != 1 {
				return fmt.Errorf("@check on %s takes one object: @check<T>({ name, when?, require, message })", n.Type.Name)
			}
			check, err := ir.CheckDefOf(args[0])
			if err != nil {
				name, _ := args[0].(map[string]any)["name"].(string)
				if name != "" {
					name += " "
				}
				return ArgErrorf(0, "@check %son %s: %v", name, n.Type.Name, err)
			}
			n.Type.Checks = append(n.Type.Checks, check)
			return nil
		},
	}
}
