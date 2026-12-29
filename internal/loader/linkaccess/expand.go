// Package linkaccess marks the operations of an API a share link alone may
// reach (#1360): ir.FieldDef.OpenToLinks, which every server reads before it
// answers a request that carries a Share-Link header and no other
// credential. An operation it does not mark answers such a request 401, as
// one with no credential at all.
//
// It marks a hand-written operation that says @linkAccess(), and a
// generated one over a table whose @audience has links that changes no row:
//
//   - a read, a list and an export of a @tableOperation;
//   - an operation of a row's behavior that behaviorOperations lists and
//     whose level on the table is read or comment, a behavior's view of the
//     row, and a batch of one;
//   - a read of a row's references, backlinks and files, and of what the
//     caller may do with the row;
//   - the read of the row a request's link opens.
//
// It leaves out what a link can never pass, so such a request learns at the
// door that it needs a person: an operation that checks a permission, which
// a link holds none of, one only calling services reach, one a row rule
// keeps to its caller's own rows, a list of the deleted rows, whom a row
// mentions, and every write of a row. Where the rules of the marks leave a
// doubt the operation is not marked, and the row's own audience still
// decides what a marked one answers.
package linkaccess

import (
	"slices"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// behaviorOperations are the operations of the behaviors a link alone may
// run, by behavior: those that read the row, and those that add to it
// something nobody need take back. Every other one is closed, one a behavior
// gains later or a project's own behavior declares among them, until it is
// named here.
//
// Everyone who holds a link is one caller, the link. So an operation that
// asks who wrote a message, or keeps something for the caller, cannot tell
// them apart: one of them could edit or delete another's comment, resolve
// another's thread or take back another's reaction, and all would share one
// read marker and follow a thread for nobody. Those need a person, as do
// moderating and pinning for everyone, and proposing a change.
var behaviorOperations = map[string][]string{
	"Collaborative": {"draft", "listHistory", "readDocument", "readDraft"},
	"Comments":      {"getMessage", "listEdits", "listMessages", "listPinned", "listReactions", "post", "react"},
	"Revisions":     {"getRevision", "listProposals", "listRevisions"},
	"Tree":          {"ancestors", "subtree"},
}

// Expand marks api's operations. db is the API's database, nil for an API
// without one, whose tables then open nothing. It may run again on its own
// output.
func Expand(api, db *ir.Schema, reg *registry.Registry) {
	if api == nil || api.Kind != ir.SchemaKindAPI {
		return
	}
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil {
				op.OpenToLinks = open(api, set, op, db, reg)
			}
		}
	}
}

func open(api *ir.Schema, set *ir.OperationSet, op *ir.FieldDef, db *ir.Schema, reg *registry.Registry) bool {
	if len(op.Permissions) > 0 || op.Public {
		return false
	}
	if callers := ir.EffectiveServiceCallers(set, op); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		return false
	}
	if op.LinkAccess {
		return true
	}
	if db == nil {
		return false
	}
	// A batch and an export repeat an operation of the set, whose marker
	// says what they do.
	of := api.RepeatedOperation(op)
	if of == nil || len(of.Permissions) > 0 {
		return false
	}
	switch {
	case of.TableOperation != nil:
		to := of.TableOperation
		if to.Kind != ir.TableOperationRead && to.Kind != ir.TableOperationList {
			return false
		}
		return linked(db, to.Type) && !to.Deleted && len(to.By) == 0
	case of.BehaviorOperation != nil:
		bo := of.BehaviorOperation
		if !linked(db, bo.Type) || bo.Table {
			return false
		}
		if bo.View {
			return true
		}
		td := db.Types[bo.Type]
		for _, ref := range td.TableBehaviors() {
			if ref.UseID() != bo.Use || ref.Name != bo.Behavior {
				continue
			}
			declared, ok := reg.Behavior(ref.Name)
			if !ok {
				return false
			}
			i := slices.IndexFunc(declared.Operations, func(o registry.BehaviorOperation) bool { return o.Name == bo.Operation })
			if i < 0 || !slices.Contains(behaviorOperations[ref.Name], bo.Operation) {
				return false
			}
			level := behaviorlayout.OperationLevel(td, ref, declared.Operations[i])
			return level == ir.LevelRead || level == ir.LevelComment
		}
		return false
	case of.RowFeatureOperation != nil:
		if !linked(db, of.RowFeatureOperation.Type) {
			return false
		}
		switch of.RowFeatureOperation.Operation {
		case ir.RowOpReferences, ir.RowOpBacklinks, ir.RowOpAttachments, ir.RowOpDownload, ir.RowOpAccess:
			return true
		}
	case of.ShareLinkOperation != nil:
		return of.ShareLinkOperation.Operation == ir.ShareLinkOpOpened && linked(db, of.ShareLinkOperation.Type)
	}
	return false
}

// linked reports whether a row of typeName, a table or a projection of one,
// may be opened by a link.
func linked(db *ir.Schema, typeName string) bool {
	td := db.Types[typeName]
	if td != nil && td.Projection != nil {
		td = db.Types[td.Projection.Source]
	}
	return td != nil && td.Audience != nil && td.Audience.Links != ""
}
