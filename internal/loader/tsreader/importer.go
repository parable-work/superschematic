package tsreader

import (
	"github.com/parable-work/superschematic/internal/loader/importops"
	ir "github.com/parable-work/superschematic/ir"
)

// A declared importer (#820), @importer<Table>({ ... }) from
// @superschematic/api on a class with no members:
//
//	@importer<Contact>({ key: "handle", fields: ["handle", "name"] })
//	@requirePermission(["contacts.write"])
//	export abstract class ContactImports {}
//
// The class is an operation set and the registry's Apply records the table
// and the options on it (OperationSet.Importer). The loader fills the set
// once its checks pass.
func importerDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.is("@superschematic/api", "importer") {
			return &decorators[i]
		}
	}
	return nil
}

// checkImporterClass refuses what an @importer class cannot carry.
func (w *walker) checkImporterClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s", importops.Message(set, importops.Authenticated)))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s", importops.Message(set, importops.Encrypted)))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s", importops.Message(set, importops.Member)))
	}
}
