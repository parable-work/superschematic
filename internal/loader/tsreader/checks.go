package tsreader

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// foreignChecks returns the @check declarations a class takes from the
// classes and traits of other services it extends or implements, whose
// fields it has. A class of the same service is a type of the schema, whose
// checks verify.InheritChecks hands on in every authoring form.
func (w *walker) foreignChecks(node *astNode) []*ir.CheckDef {
	var checks []*ir.CheckDef
	for _, base := range w.heritageClassesOf(node) {
		if file := getSourceFileOfNode(base); file != nil && !strings.HasPrefix(file.FileName(), w.servicePath+"/") {
			checks = append(checks, w.declaredChecks(base, map[*astNode]bool{})...)
		}
	}
	return checks
}

// declaredChecks returns every @check of a class of another service: those
// of the classes and traits it takes its fields from, then its own. It
// records nothing of the schema's, as a @source target's fields do not.
func (w *walker) declaredChecks(decl *astNode, seen map[*astNode]bool) []*ir.CheckDef {
	if seen[decl] {
		return nil
	}
	seen[decl] = true
	prevSuppress, prevForeign := w.suppressRecording, w.foreignClass
	w.suppressRecording, w.foreignClass = true, true
	defer func() { w.suppressRecording, w.foreignClass = prevSuppress, prevForeign }()

	var checks []*ir.CheckDef
	for _, base := range w.heritageClassesOf(decl) {
		checks = append(checks, w.declaredChecks(base, seen)...)
	}
	own := &ir.TypeDef{Name: className(decl)}
	for _, d := range w.decoratorsOf(decl) {
		if d.id.name != "check" {
			continue
		}
		if serr := w.applyDecorator(d, registry.TargetType, registry.Node{Type: own}); serr != nil {
			w.addErr(serr)
		}
	}
	return append(checks, own.Checks...)
}

// heritageClassesOf returns the classes a class takes its fields from, in
// the order it names them: the one it extends and the traits it implements.
// A behavior, a bundle and a core trait it implements are none.
func (w *walker) heritageClassesOf(node *astNode) []*astNode {
	var classes []*astNode
	for _, clause := range heritageClauses(node) {
		hc := clause.AsHeritageClause()
		for _, t := range hc.Types.Nodes {
			var id symbolIdentity
			var ok bool
			if hc.Token == kindExtendsKeyword {
				id, ok = w.identityOf(t.AsExpressionWithTypeArguments().Expression)
			} else {
				if _, _, carrier := w.implementsCarrier(t); carrier {
					continue
				}
				if _, bundle := w.bundleAliasOf(t); bundle {
					continue
				}
				if _, core := w.identityTraitEntry(t); core {
					continue
				}
				if w.mergeableEntry(t) {
					continue
				}
				id, _, ok = w.traitHeritageTarget(t, false)
			}
			if ok && id.decl != nil && id.decl.Kind == kindClassDeclaration {
				classes = append(classes, id.decl)
			}
		}
	}
	return classes
}
