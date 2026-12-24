package tsreader

import (
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// A table's share links and its invitations as routes (#1360),
// @shareLinkOperations(Type, { path? }) and @invitationOperations(Type,
// { path? }) from @superschematic/api, each on a class with no members:
//
//	@shareLinkOperations(Page)
//	@auth
//	export abstract class PageLinks {}
//
// The walker reads such a class as an operation set with no operations,
// and the registry's Apply records the table and the options on it and the
// class's @auth and @requirePermission as the set's clause. The loader
// fills the set once its checks pass. The walker refuses, at their nodes,
// what the class cannot carry: a member, and an Authenticated or Encrypted
// base. The verification pass checks the same for every form, and the rest.

// shareOperationsDecorator returns the class's @shareLinkOperations or
// @invitationOperations, or nil.
func shareOperationsDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if id := decorators[i].id; id.is("@superschematic/api", "shareLinkOperations") || id.is("@superschematic/api", "invitationOperations") {
			return &decorators[i]
		}
	}
	return nil
}

// checkShareOperationsClass refuses what the class of either set cannot
// carry.
func (w *walker) checkShareOperationsClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s", verify.ShareOperationsMessage(set, verify.ShareOperationsAuthenticated)))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s", verify.ShareOperationsMessage(set, verify.ShareOperationsEncrypted)))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s", verify.ShareOperationsMessage(set, verify.ShareOperationsMember)))
	}
}
