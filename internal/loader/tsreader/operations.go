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

// checkOperationClass hands the verifier the syntax an operation set loses
// and reports whether the loader supplies the set's operations.
func (w *walker) checkOperationClass(node *astNode, set *ir.OperationSet, decorators []decoratorRef, source verify.OperationClassSource) bool {
	message := opfamily.ForClass(set)
	if message == nil {
		// A class may spell one clause more than once. Keep all sites, and
		// only the decorators that resolve to the API package.
		sites := map[string][]verify.SourceLocation{}
		for _, d := range decorators {
			if d.id.pkg == "@superschematic/api" {
				key := "@" + d.id.name
				sites[key] = append(sites[key], w.sourceLocation(d.node))
			}
		}
		w.addDiagnostics(verify.CheckSetClauses(set, sites))
		if !set.IsIdentityRoutes() {
			return false
		}
		source.ServiceClause = source.Class
		for _, name := range []string{"@requireService", "@allowService"} {
			if at := sites[name]; len(at) > 0 {
				source.ServiceClause = at[0]
			}
		}
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		source.Members = append(source.Members, w.sourceLocation(m))
	}
	if message != nil {
		w.addDiagnostics(verify.CheckOperationClass(set, message, source))
	} else {
		w.addDiagnostics(verify.CheckIdentityClass(set, w.schema.OperationSets, source))
	}
	return true
}
