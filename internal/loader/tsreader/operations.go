package tsreader

import (
	"github.com/parable-work/superschematic/internal/loader/opfamily"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// Decorations from other packages with the same spelling are ordinary
// classes. When several match, preserve the original family priority.
func operationsDecorator(decorators []decoratorRef) *decoratorRef {
	var match *decoratorRef
	var best int
	for i := range decorators {
		d := &decorators[i]
		if d.id.pkg != "@superschematic/api" {
			continue
		}
		if priority, ok := opfamily.Priority(d.id.name); ok && (match == nil || priority < best) {
			match = d
			best = priority
		}
	}
	return match
}

func (w *walker) checkOperationsClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases, message opfamily.Message) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s", message(set, verify.OperationsAuthenticated)))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s", message(set, verify.OperationsEncrypted)))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s", message(set, verify.OperationsMember)))
	}
}

// Auth, permission and public route clauses on an ordinary operation
// set are refused at each decorator with the pass's diagnostic.
func (w *walker) checkSetClause(set *ir.OperationSet, decorators []decoratorRef) {
	for _, name := range []string{"auth", "requirePermission", "publicRoute"} {
		for _, d := range findDecorators(decorators, name) {
			if d.id.pkg != "@superschematic/api" {
				continue
			}
			w.addErr(errorAtNode(d.node, "%s", verify.SetClauseMessage(set, "@"+name)))
		}
	}
}
