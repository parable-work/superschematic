package tsreader

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Function is one function given as text, which a schema carries and a
// sandbox runs, with the types it is held to (CheckFunctions): a Formulas
// field's source (#1314).
type Function struct {
	// ID names the function among those checked together, for a
	// FunctionInput's By.
	ID string
	// Source is the function's text: one JavaScript or TypeScript
	// expression.
	Source string
	// Inputs are the members of its one argument.
	Inputs []FunctionInput
	// Answer is the TypeScript type of what it answers. It may always
	// answer null or undefined too, which are no value.
	Answer string
}

// FunctionInput is one member of the argument a Function is called with.
type FunctionInput struct {
	// Name is the member's name, which need be no identifier
	// ("customer.tier").
	Name string
	// Type is the TypeScript type of its value.
	Type string
	// Optional says the argument may lack the member.
	Optional bool
	// By is the ID of the function that gives the member's value: the
	// argument lacks it only when that function may answer no value, which
	// is read off that function. Empty for a member no function gives.
	By string
}

// FunctionError is one error of a Function: what the compiler says, and the
// 1-based line and column within Source.
type FunctionError struct {
	Line, Col int
	Msg       string
}

// functionRoot is the directory the functions' files are mounted under;
// nothing below it is on disk.
const functionRoot = "/__functions__"

// functionTypes is the file that declares each function's signature.
const functionTypes = functionRoot + "/types.d.ts"

// functionHead is the lines of a function's file before its source.
const functionHead = 1

// sandboxTypes declares what the sandbox (runtime/engine/rust/formulas) has
// that the compiler's library does not.
const sandboxTypes = `declare global {
  function atob(text: string): string;
  function btoa(text: string): string;
  interface Math { sumPrecise(numbers: Iterable<number>): number }
}
`

// absentGlobals are the values the compiler's ECMAScript library declares
// and the sandbox does not have, or has only to refuse: it reads no clock,
// draws no random number and builds no code from text
// (runtime/engine/rust/formulas/src/prelude.js).
var absentGlobals = []string{"Atomics", "Date", "FinalizationRegistry", "Function", "Intl", "Temporal", "WeakRef", "eval"}

// CheckFunctions type-checks functions, each as a function of one argument
// with its Inputs that answers its Answer, and gives each one's errors, in
// functions' order. A function that does not parse has its first syntax
// error alone.
//
// Plain JavaScript is checked too, and is not held to types it does not
// write: a value the compiler knows no type of is any, and never an error.
// The library is ECMAScript's, without what the sandbox lacks.
//
// What the compiler infers of a variable that starts empty depends on
// noImplicitAny, and each setting refuses code that is right: without it
// `let best = null` holds null alone, and with it a member added to
// `const by = {}` does not exist. So an error counts only when both
// settings report it, and the ones noImplicitAny itself is about never do.
func CheckFunctions(functions []Function) ([][]FunctionError, error) {
	out := make([][]FunctionError, len(functions))
	if len(functions) == 0 {
		return out, nil
	}
	languages := make([]string, len(functions))
	for i := range languages {
		languages[i] = ".js"
	}
	first, err := checkFunctionsAs(functions, languages, false)
	if err != nil {
		return nil, err
	}
	// One that does not parse as JavaScript is TypeScript, or does not
	// parse at all, which the wider grammar tells apart.
	again := false
	for i, found := range first {
		if len(found.syntax) > 0 {
			languages[i], again = ".ts", true
		}
	}
	if again {
		if first, err = checkFunctionsAs(functions, languages, false); err != nil {
			return nil, err
		}
	}
	if !slices.ContainsFunc(first, func(found checkedFunction) bool { return len(found.syntax)+len(found.types) > 0 }) {
		return out, nil
	}
	second, err := checkFunctionsAs(functions, languages, true)
	if err != nil {
		return nil, err
	}
	for i, found := range first {
		if len(found.syntax) > 0 {
			out[i] = []FunctionError{found.syntax[0].FunctionError}
			continue
		}
		for _, one := range found.types {
			if slices.ContainsFunc(second[i].types, func(other functionError) bool {
				return other.code == one.code && other.Line == one.Line && other.Col == one.Col
			}) {
				out[i] = append(out[i], one.FunctionError)
			}
		}
	}
	return out, nil
}

// checkedFunction is what one program reports of one function.
type checkedFunction struct {
	syntax []functionError
	types  []functionError
}

type functionError struct {
	FunctionError
	code int32
}

// checkFunctionsAs checks functions in one program, each in the language of
// its extension.
func checkFunctionsAs(functions []Function, languages []string, implicitAny bool) ([]checkedFunction, error) {
	files := map[string]string{}
	names := make([]string, len(functions))
	at := make(map[string]int, len(functions))
	for i, function := range functions {
		names[i] = "f" + strconv.Itoa(i)
		at[function.ID] = i
	}
	var types strings.Builder
	types.WriteString(sandboxTypes)
	// What a member another function gives lacks: undefined when that
	// function may answer no value, and nothing when it always answers one
	// or the compiler does not know.
	types.WriteString("type Lacks<F> = F extends (...inputs: never[]) => infer A ? (0 extends 1 & A ? never : [Extract<A, null | undefined | void>] extends [never] ? never : undefined) : never;\n")
	roots := []string{functionTypes}
	for i, function := range functions {
		inputs := make([]string, len(function.Inputs))
		for j, input := range function.Inputs {
			name, err := json.Marshal(input.Name)
			if err != nil {
				return nil, err
			}
			member := string(name)
			if input.Optional {
				member += "?"
			}
			member += ": " + input.Type
			if by, ok := at[input.By]; ok && input.By != "" && !input.Optional {
				member += ` | Lacks<typeof import("./` + names[by] + `").formula>`
			}
			inputs[j] = member
		}
		fmt.Fprintf(&types, "export type F%d = (inputs: { %s }) => %s | null | undefined;\n", i, strings.Join(inputs, "; "), function.Answer)
		// The source starts at the first column of its own line, and ends
		// before a line end, so a comment on its last line ends there: as
		// the sandbox evaluates it.
		name := functionRoot + "/" + names[i] + languages[i]
		signature := `import("./types").F` + strconv.Itoa(i)
		if languages[i] == ".js" {
			files[name] = "export const formula = /** @satisfies {" + signature + "} */ (\n" + function.Source + "\n);\n"
		} else {
			files[name] = "export const formula = (\n" + function.Source + "\n) satisfies " + signature + ";\n"
		}
		roots = append(roots, name)
	}
	files[functionTypes] = types.String()
	program, problems, err := newMemoryCorsaProgram(functionRoot, files, roots, map[string]any{
		"strict":              false,
		"strictNullChecks":    true,
		"strictFunctionTypes": true,
		"strictBindCallApply": true,
		"noImplicitAny":       implicitAny,
		"allowJs":             true,
		"checkJs":             true,
		"skipLibCheck":        true,
		"noEmit":              true,
		"target":              "ESNext",
		"module":              "ESNext",
		"moduleResolution":    "Bundler",
		"types":               []string{},
		"lib":                 []string{"ESNext"},
	})
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("the function checker's compiler options: %w", fromDiagnostics(problems))
	}
	defer program.close()
	declared := program.sourceFile(functionTypes)
	if wrong := append(fromDiagnostics(program.syntacticDiagnostics(declared)), fromDiagnostics(program.semanticDiagnostics(declared))...); len(wrong) > 0 {
		return nil, fmt.Errorf("the types of the functions: %w", wrong)
	}
	out := make([]checkedFunction, len(functions))
	for i, function := range functions {
		check := functionCheck{program: program, file: program.sourceFile(functionRoot + "/" + names[i] + languages[i]), function: function, signature: "F" + strconv.Itoa(i)}
		if check.file == nil {
			return nil, fmt.Errorf("the function checker read no file of %s", function.ID)
		}
		out[i] = check.run()
	}
	return out, nil
}

// functionCheck reads what a program reports of one function's file.
type functionCheck struct {
	program  *corsaProgram
	file     *astSourceFile
	function Function
	// signature is the name of the type the function is held to.
	signature string
}

func (c functionCheck) run() checkedFunction {
	var out checkedFunction
	for _, problem := range c.program.syntacticDiagnostics(c.file) {
		out.syntax = append(out.syntax, c.errorAt(problem.Pos(), problem.Code(), problem.String()))
	}
	if len(out.syntax) > 0 {
		return out
	}
	for _, problem := range c.program.semanticDiagnostics(c.file) {
		// 7000 to 7999 are what noImplicitAny reports: a type the source
		// does not write.
		if problem.Code() >= 7000 && problem.Code() < 8000 {
			continue
		}
		if !c.within(problem.Pos()) || strings.HasSuffix(problem.String(), " the expected type '"+c.signature+"'.") {
			out.types = append(out.types, c.mismatch(problem)...)
			continue
		}
		out.types = append(out.types, c.errorAt(problem.Pos(), problem.Code(), plainMessage(problem.String())))
	}
	out.types = append(out.types, c.absent()...)
	slices.SortStableFunc(out.types, func(a, b functionError) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Col, b.Col))
	})
	return out
}

// plainMessage is a message of the compiler without its advice on a
// project's configuration, which a source has none of: how to install the
// types of Node for process, or to add a library for console.
func plainMessage(message string) string {
	for _, advice := range []string{" Do you need to ", " Try `npm i ", " Try changing the 'lib'"} {
		if before, _, found := strings.Cut(message, advice); found {
			return before
		}
	}
	return message
}

// within says whether a place in the file is in the source.
func (c functionCheck) within(pos int) bool {
	line, _ := lineCol(c.file.Text(), pos)
	return line > functionHead && line <= functionHead+c.lines()
}

func (c functionCheck) lines() int {
	return strings.Count(c.function.Source, "\n") + 1
}

// errorAt is an error at a place in the file, as a place in the source: one
// before it is its start, and one after it its end.
func (c functionCheck) errorAt(pos int, code int32, message string) functionError {
	line, col := lineCol(c.file.Text(), pos)
	switch {
	case line <= functionHead:
		line, col = 1, 1
	case line > functionHead+c.lines():
		line, col = lineCol(c.function.Source, len(c.function.Source))
	default:
		line -= functionHead
	}
	return functionError{FunctionError{Line: line, Col: col, Msg: message}, code}
}

// mismatch reads the error that the function as a whole is not of its
// signature, which the compiler reports with both signatures written out:
// as an error at each value it returns that is not of the answer's type, or
// else as the compiler's reason, at the source's start.
func (c functionCheck) mismatch(problem *astDiagnostic) []functionError {
	checker := c.program.checker
	expression := c.expression()
	if expression == nil {
		return []functionError{c.errorAt(0, problem.Code(), problem.String())}
	}
	if source := checker.GetTypeAtLocation(expression); source != nil && len(checker.GetCallSignatures(source)) == 0 {
		return []functionError{c.errorAt(0, problem.Code(), fmt.Sprintf("Type '%s' is no function: a source is one function of its inputs.", checker.TypeToString(source)))}
	}
	reasons := chainMessages(problem.MessageChain())
	if len(reasons) == 0 {
		reasons = []string{problem.String()}
	}
	reason := strings.Join(reasons, " ")
	if written := expression.Type(); written != nil {
		// It says what it returns, so what it returns is held to that, and
		// that to the answer.
		if says := checker.GetTypeAtLocation(written); says != nil && reasons[len(reasons)-1] == fmt.Sprintf("Type '%s' is not assignable to type '%s'.", checker.TypeToString(says), c.function.Answer) {
			return []functionError{c.errorAt(skipTrivia(c.file.Text(), written.Pos()), problem.Code(), reasons[len(reasons)-1])}
		}
		return []functionError{c.errorAt(0, problem.Code(), reason)}
	}
	var out []functionError
	for _, returned := range returnedExpressions(expression) {
		wanted := checker.GetContextualType(returned, 0)
		given := checker.GetTypeAtLocation(returned)
		if wanted == nil || given == nil || checker.IsTypeAssignableTo(given, wanted) {
			continue
		}
		pos := skipTrivia(c.file.Text(), returned.Pos())
		out = append(out, c.errorAt(pos, problem.Code(), fmt.Sprintf("Type '%s' is not assignable to type '%s'.", checker.TypeToString(given), c.function.Answer)))
	}
	if len(out) > 0 {
		return out
	}
	return []functionError{c.errorAt(0, problem.Code(), reason)}
}

// chainMessages are the messages under a diagnostic's own, outermost first.
func chainMessages(chain []*astDiagnostic) []string {
	var out []string
	for _, reason := range chain {
		out = append(out, reason.String())
		out = append(out, chainMessages(reason.MessageChain())...)
	}
	return out
}

// expression is the source's own expression in the file, or nil.
func (c functionCheck) expression() *astNode {
	var found *astNode
	c.file.ForEachChild(func(node *astNode) bool {
		if node.Kind != kindVariableStatement {
			return false
		}
		declarations := node.AsVariableStatement().DeclarationList.AsVariableDeclarationList().Declarations
		if len(declarations.Nodes) == 1 {
			found = declarations.Nodes[0].Initializer()
		}
		return true
	})
	for found != nil && (found.Kind == kindParenthesizedExpression || found.Kind == kindSatisfiesExpression) {
		found = found.Expression()
	}
	return found
}

// returnedExpressions are the expressions a function returns: its body, or
// what each return statement of its own gives. None for an expression that
// is no function.
func returnedExpressions(function *astNode) []*astNode {
	if function.Kind != kindArrowFunction && function.Kind != kindFunctionExpression {
		return nil
	}
	body := function.Body()
	if body == nil {
		return nil
	}
	if body.Kind != kindBlock {
		return []*astNode{body}
	}
	var out []*astNode
	var visit func(*astNode) bool
	visit = func(node *astNode) bool {
		switch node.Kind {
		case kindArrowFunction, kindFunctionExpression, kindFunctionDeclaration, kindClassExpression, kindClassDeclaration, kindMethodDeclaration, kindGetAccessor, kindSetAccessor:
			return false
		case kindReturnStatement:
			if returned := node.Expression(); returned != nil {
				out = append(out, returned)
			}
			return false
		}
		node.ForEachChild(visit)
		return false
	}
	body.ForEachChild(visit)
	return out
}

// absent are the errors of the values the source names that the library
// declares and the sandbox lacks. A name the source declares itself is its
// own, and a type is no value.
func (c functionCheck) absent() []functionError {
	checker := c.program.checker
	var out []functionError
	var visit func(*astNode) bool
	visit = func(node *astNode) bool {
		if node.Kind == kindTypeReference || node.Kind == kindTypeQuery {
			return false
		}
		if node.Kind == kindIdentifier && c.within(node.End()) {
			name := node.Text()
			random := name == "random"
			if random || slices.Contains(absentGlobals, name) {
				if symbol := checker.GetSymbolAtLocation(node); symbol != nil && c.ofLibrary(symbol) {
					message := fmt.Sprintf("Cannot find name '%s'.", name)
					if random {
						message = "Property 'random' does not exist on type 'Math'."
					}
					out = append(out, c.errorAt(skipTrivia(c.file.Text(), node.Pos()), 0, message+" The sandbox a formula runs in does not have it."))
				}
			}
		}
		node.ForEachChild(visit)
		return false
	}
	c.file.ForEachChild(visit)
	return out
}

// ofLibrary says whether every declaration of a symbol is the compiler's
// library's.
func (c functionCheck) ofLibrary(symbol *astSymbol) bool {
	for _, declaration := range symbol.Declarations {
		file := getSourceFileOfNode(declaration)
		if file == nil || strings.HasPrefix(file.FileName(), functionRoot+"/") {
			return false
		}
	}
	return len(symbol.Declarations) > 0
}
