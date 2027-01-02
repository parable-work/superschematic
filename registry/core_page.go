package registry

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// paginatedDecorator is @paginated() or @paginated({ defaultLimit,
// maxLimit, defaultSort }) from @superschematic/api, on an operation of an
// API schema: it writes FieldDef.Page, once per operation, with both
// limits filled in.
// The generated Args also supply $defs/OperationPage for the data forms.
// The frontend checks the argument against Args and the loader holds the
// operation to the page's rules (verify.checkPages).
func paginatedDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "paginated", Packages: []string{pkgAPI}, Target: TargetOperation,
		Kinds: []string{string(ir.SchemaKindAPI)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Field.Page != nil {
				return fmt.Errorf("operation %s has more than one @paginated decorator", n.Field.Name)
			}
			var page ir.OperationPage
			if len(args) == 1 {
				if err := DecodeArgs(args, &page); err != nil {
					return ArgErrorf(0, "@paginated: %v", err)
				}
			}
			page = page.WithDefaults()
			if page.DefaultLimit > page.MaxLimit {
				return ArgErrorf(0, "@paginated defaultLimit %d is more than its maxLimit %d", page.DefaultLimit, page.MaxLimit)
			}
			n.Field.Page = &page
			return nil
		},
	}
}
