package tsreader

import (
	"fmt"
	"strings"
)

// ModuleScan is what a hand-written TypeScript module imports and calls,
// read from its syntax alone: no type checker and no other file.
type ModuleScan struct {
	Imports []ModuleImport
	Calls   []ModuleCall
}

// ModuleImport is one module specifier: an import or export declaration's,
// or a dynamic import's or a require's literal argument.
type ModuleImport struct {
	Specifier string
	// TypeOnly is an `import type` or `export type`, which no runtime
	// resolves.
	TypeOnly bool
	Line     int
	Column   int
}

// ModuleCall is one call expression.
type ModuleCall struct {
	// Callee is the called expression's text without its whitespace, such
	// as `deps.db.query`, its type arguments left out.
	Callee string
	Args   []ModuleArgument
	Line   int
	Column int
}

// ArgumentKind is the form of a call's argument.
type ArgumentKind int

// The argument forms a scan tells apart.
const (
	ArgumentOther ArgumentKind = iota
	// ArgumentText is a string or template literal.
	ArgumentText
	// ArgumentObject is an object literal.
	ArgumentObject
)

// ModuleArgument is one argument of a call.
type ModuleArgument struct {
	Kind ArgumentKind
	// Text is a literal's text, each substitution of a template as `${}`,
	// and the source of any other argument.
	Text string
	// Keys are the names of an object literal's properties.
	Keys []string
}

// The node kinds a scan reads that the shim does not name.
var (
	kindExportDeclaration = kindNamed("KindExportDeclaration")
	kindImportKeyword     = kindNamed("KindImportKeyword")
)

// ScanModule reads the imports and calls of one module. Text with a syntax
// error is an error naming the first.
func ScanModule(fileName, text string) (*ModuleScan, error) {
	file, diags, err := parseOne(fileName, text)
	if err != nil {
		return nil, err
	}
	if len(diags) > 0 {
		line, col := lineCol(text, diags[0].Pos())
		return nil, fmt.Errorf("%s:%d:%d: %s", fileName, line, col, diags[0].String())
	}
	scan := &ModuleScan{}
	at := func(node *astNode) (int, int) { return lineCol(text, skipTrivia(text, node.Pos())) }
	importOf := func(specifier *astNode, typeOnly bool) {
		if specifier == nil || (specifier.Kind != kindStringLiteral && specifier.Kind != kindNoSubstitutionTemplate) {
			return
		}
		line, col := at(specifier)
		scan.Imports = append(scan.Imports, ModuleImport{Specifier: specifier.Text(), TypeOnly: typeOnly, Line: line, Column: col})
	}
	var visit func(*astNode) bool
	visit = func(node *astNode) bool {
		switch node.Kind {
		case kindImportDeclaration:
			clause := node.ImportClause()
			importOf(node.ModuleSpecifier(), clause != nil && clause.IsTypeOnly())
		case kindExportDeclaration:
			importOf(node.ModuleSpecifier(), node.IsTypeOnly())
		case kindCallExpression:
			callee := node.Expression()
			args := node.Arguments()
			if len(args) > 0 && (callee.Kind == kindImportKeyword || callee.Kind == kindIdentifier && callee.Text() == "require") {
				importOf(args[0], false)
				break
			}
			call := ModuleCall{Callee: compactSource(text, callee)}
			call.Line, call.Column = calleeLineCol(text, callee)
			for _, arg := range args {
				call.Args = append(call.Args, moduleArgument(text, arg))
			}
			scan.Calls = append(scan.Calls, call)
		}
		node.ForEachChild(visit)
		return false
	}
	file.ForEachChild(visit)
	return scan, nil
}

// calleeLineCol is where a call's own name is: the member of a method
// call, so a finding on a chain written over several lines points at the
// call and not at the chain's start.
func calleeLineCol(text string, callee *astNode) (int, int) {
	if callee.Kind == kindPropertyAccessExpression && callee.Name() != nil {
		return lineCol(text, skipTrivia(text, callee.Name().Pos()))
	}
	return lineCol(text, skipTrivia(text, callee.Pos()))
}

func moduleArgument(text string, node *astNode) ModuleArgument {
	switch node.Kind {
	case kindStringLiteral, kindNoSubstitutionTemplate:
		return ModuleArgument{Kind: ArgumentText, Text: node.Text()}
	case kindTemplateExpression:
		return ModuleArgument{Kind: ArgumentText, Text: templateText(text, node)}
	case kindObjectLiteralExpression:
		arg := ModuleArgument{Kind: ArgumentObject, Text: compactSource(text, node)}
		for _, property := range node.Properties() {
			if name := property.Name(); name != nil && (name.Kind == kindIdentifier || name.Kind == kindStringLiteral) {
				arg.Keys = append(arg.Keys, name.Text())
			}
		}
		return arg
	}
	return ModuleArgument{Text: compactSource(text, node)}
}

// templateText is a template's literal parts, each substitution as `${}`.
func templateText(text string, node *astNode) string {
	template := node.AsTemplateExpression()
	var b strings.Builder
	b.WriteString(template.Head.Text())
	for _, span := range template.TemplateSpans.Nodes {
		b.WriteString("${}")
		b.WriteString(span.AsTemplateSpan().Literal.Text())
	}
	return b.String()
}

// compactSource is a node's source without comments before it or any
// whitespace.
func compactSource(text string, node *astNode) string {
	return strings.Join(strings.Fields(text[skipTrivia(text, node.Pos()):node.End()]), "")
}
