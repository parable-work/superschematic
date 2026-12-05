package tsreader

import (
	ir "github.com/parable-work/superschematic/ir"
)

func erasureOperationsDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.is("@superschematic/api", "erasureOperations") {
			return &decorators[i]
		}
	}
	return nil
}

func (w *walker) checkErasureOperationsClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s: an @erasureOperations class does not extend Authenticated: its routes require authentication already", set.Name))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s: an @erasureOperations class cannot be Encrypted", set.Name))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s: an @erasureOperations class has no members: the loader adds the erasure routes; leave the class empty", set.Name))
	}
}
