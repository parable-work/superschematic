package tsreader

import (
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// Moderation routes (#931), @moderationOperations(Table, { ... }) from
// @superschematic/api on a class with no members:
//
//	@moderationOperations(Post)
//	@auth
//	export abstract class PostModeration {}
//
// The walker reads such a class as an operation set with no operations,
// and the registry's Apply records the target table and options on it
// (OperationSet.ModerationOperations). The loader fills the set once its
// checks pass.
func moderationOperationsDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.is("@superschematic/api", "moderationOperations") {
			return &decorators[i]
		}
	}
	return nil
}

// checkModerationOperationsClass refuses what a @moderationOperations class
// cannot carry.
func (w *walker) checkModerationOperationsClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s", verify.ModerationOperationsMessage(set, verify.ModerationOperationsAuthenticated)))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s", verify.ModerationOperationsMessage(set, verify.ModerationOperationsEncrypted)))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s", verify.ModerationOperationsMessage(set, verify.ModerationOperationsMember)))
	}
}
