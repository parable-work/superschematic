// Command mapwalkcheck inspects non-test Go packages for non-deterministic
// map iteration patterns (D94, #671):
//
//  1. early-exit: a `for ... := range m` over a map whose body returns,
//     breaks, or jumps early with an order-dependent outcome (such as
//     returning the first failing entry's error or selecting an entry via
//     break). Single-entry guards (len(m) == 1) and pure loop-independent
//     predicates are permitted.
//  2. unsorted-append: a `for ... := range m` over a map that appends to an
//     outer slice without sorting that slice before returning or using it.
//
// Run from the repository root:
//
//	go run ./internal/tools/mapwalkcheck
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const allowDirective = "mapwalkcheck:allow"

// Finding describes a single non-deterministic map walk violation.
type Finding struct {
	File     string
	Line     int
	Col      int
	FuncName string
	Kind     string // "early-exit" or "unsorted-append"
	Detail   string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d:%d: [%s] in %s: %s", f.File, f.Line, f.Col, f.Kind, f.FuncName, f.Detail)
}

// Config controls which checks run and how modules are resolved.
type Config struct {
	CheckEarlyExit      bool
	CheckUnsortedAppend bool
	RootDir             string
}

type listPackage struct {
	Dir             string
	ImportPath      string
	Name            string
	Export          string
	GoFiles         []string
	CompiledGoFiles []string
	Imports         []string
	ImportMap       map[string]string
	Match           []string
	Error           *struct {
		Err string
	}
}

func main() {
	var (
		modulesFlag  = flag.String("modules", ".,ir", "comma-separated Go module directories relative to repo root")
		earlyExit    = flag.Bool("early-exit", true, "flag early returns/breaks from map walks")
		unsorted     = flag.Bool("unsorted-append", true, "flag map walks that append to an outer slice without sorting")
		patternsFlag = flag.String("patterns", "./...", "comma-separated package patterns within each module")
	)
	flag.Parse()

	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mapwalkcheck: %v\n", err)
		os.Exit(1)
	}

	cfg := Config{
		CheckEarlyExit:      *earlyExit,
		CheckUnsortedAppend: *unsorted,
		RootDir:             root,
	}

	var modules []string
	for _, m := range strings.Split(*modulesFlag, ",") {
		m = strings.TrimSpace(m)
		if m != "" {
			modules = append(modules, m)
		}
	}
	var patterns []string
	for _, p := range strings.Split(*patternsFlag, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			patterns = append(patterns, p)
		}
	}

	var all []Finding
	for _, mod := range modules {
		modDir := mod
		if !filepath.IsAbs(modDir) {
			modDir = filepath.Join(root, mod)
		}
		findings, err := CheckModule(modDir, patterns, cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mapwalkcheck (%s): %v\n", mod, err)
			os.Exit(1)
		}
		all = append(all, findings...)
	}

	slices.SortFunc(all, func(a, b Finding) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if a.Col != b.Col {
			return a.Col - b.Col
		}
		return strings.Compare(a.Kind, b.Kind)
	})

	for _, f := range all {
		fmt.Fprintln(os.Stderr, f.String())
	}
	if len(all) > 0 {
		fmt.Fprintf(os.Stderr, "mapwalkcheck: %d finding(s)\n", len(all))
		os.Exit(1)
	}
}

// CheckModule loads and analyzes non-test packages matching patterns in modDir.
func CheckModule(modDir string, patterns []string, cfg Config) ([]Finding, error) {
	pkgs, err := listPackages(modDir, patterns)
	if err != nil {
		return nil, err
	}

	exportByPath := make(map[string]string, len(pkgs))
	for _, p := range pkgs {
		if p.Export != "" {
			exportByPath[p.ImportPath] = p.Export
		}
	}

	var findings []Finding
	for _, p := range pkgs {
		if len(p.Match) == 0 {
			continue
		}
		if isTestDataPath(p.Dir) || isTestDataPath(p.ImportPath) {
			continue
		}
		if len(p.GoFiles) == 0 {
			continue
		}
		pkgFindings, err := analyzePackage(p, exportByPath, cfg)
		if err != nil {
			return nil, fmt.Errorf("analyze %s: %w", p.ImportPath, err)
		}
		findings = append(findings, pkgFindings...)
	}
	return findings, nil
}

func listPackages(modDir string, patterns []string) ([]listPackage, error) {
	args := append([]string{"list", "-export", "-deps", "-json"}, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = modDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go %s in %s: %w\n%s", strings.Join(args, " "), modDir, err, stderr.String())
	}

	dec := json.NewDecoder(&stdout)
	var pkgs []listPackage
	for {
		var p listPackage
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if p.Error != nil {
			return nil, fmt.Errorf("package %s: %s", p.ImportPath, p.Error.Err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func isTestDataPath(p string) bool {
	slashed := filepath.ToSlash(p)
	return strings.Contains(slashed, "/testdata/") || strings.HasSuffix(slashed, "/testdata") || slashed == "testdata"
}

func analyzePackage(lp listPackage, exportByPath map[string]string, cfg Config) ([]Finding, error) {
	fset := token.NewFileSet()
	var files []*ast.File

	for _, name := range lp.GoFiles {
		full := filepath.Join(lp.Dir, name)
		src, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", full, err)
		}
		f, err := parser.ParseFile(fset, full, src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", full, err)
		}
		files = append(files, f)
	}

	lookup := func(path string) (io.ReadCloser, error) {
		resolved := path
		if mapped, ok := lp.ImportMap[path]; ok {
			resolved = mapped
		}
		exp := exportByPath[resolved]
		if exp == "" {
			return nil, fmt.Errorf("no export data for %s (resolved %s)", path, resolved)
		}
		return os.Open(exp)
	}

	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	tcfg := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
	}
	if _, err := tcfg.Check(lp.ImportPath, fset, files, info); err != nil {
		// Fallback for cgo packages where GoFiles includes `import "C"`.
		if len(lp.CompiledGoFiles) > 0 && !slices.Equal(lp.GoFiles, lp.CompiledGoFiles) {
			return analyzeCompiledFiles(lp, exportByPath, cfg)
		}
		return nil, fmt.Errorf("typecheck %s: %w", lp.ImportPath, err)
	}

	return analyzeFiles(fset, files, info, cfg), nil
}

func analyzeCompiledFiles(lp listPackage, exportByPath map[string]string, cfg Config) ([]Finding, error) {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, full := range lp.CompiledGoFiles {
		f, err := parser.ParseFile(fset, full, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", full, err)
		}
		files = append(files, f)
	}
	lookup := func(path string) (io.ReadCloser, error) {
		resolved := path
		if mapped, ok := lp.ImportMap[path]; ok {
			resolved = mapped
		}
		exp := exportByPath[resolved]
		if exp == "" {
			return nil, fmt.Errorf("no export data for %s (resolved %s)", path, resolved)
		}
		return os.Open(exp)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	tcfg := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
	}
	if _, err := tcfg.Check(lp.ImportPath, fset, files, info); err != nil {
		return nil, fmt.Errorf("typecheck compiled %s: %w", lp.ImportPath, err)
	}
	return analyzeFiles(fset, files, info, cfg), nil
}

func analyzeFiles(fset *token.FileSet, files []*ast.File, info *types.Info, cfg Config) []Finding {
	sortHelpers := findPkgSortHelpers(files, info)
	var findings []Finding
	for _, file := range files {
		if isGeneratedFile(file) {
			continue
		}
		a := &fileAnalyzer{
			fset:        fset,
			file:        file,
			info:        info,
			cfg:         cfg,
			sortHelpers: sortHelpers,
		}
		findings = append(findings, a.run()...)
	}
	return findings
}

// findPkgSortHelpers finds package-level functions (e.g. sortEnumUses(s))
// whose body sorts their first parameter using sort.* or slices.Sort*.
func findPkgSortHelpers(files []*ast.File, info *types.Info) map[types.Object]bool {
	helpers := make(map[types.Object]bool)
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil || fn.Type.Params == nil || len(fn.Type.Params.List) == 0 {
				continue
			}
			firstField := fn.Type.Params.List[0]
			if len(firstField.Names) == 0 {
				continue
			}
			paramObj := info.Defs[firstField.Names[0]]
			if paramObj == nil {
				continue
			}
			sortsParam := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if sortsParam {
					return false
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if isStdSortCallOn(call, info, paramObj, firstField.Names[0].Name) {
					sortsParam = true
					return false
				}
				return true
			})
			if sortsParam {
				if fnObj := info.Defs[fn.Name]; fnObj != nil {
					helpers[fnObj] = true
				}
			}
		}
	}
	return helpers
}

func isGeneratedFile(file *ast.File) bool {
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if c.Pos() > file.Package {
				return false
			}
			if strings.Contains(c.Text, "Code generated") && strings.Contains(c.Text, "DO NOT EDIT") {
				return true
			}
		}
	}
	return false
}

type fileAnalyzer struct {
	fset        *token.FileSet
	file        *ast.File
	info        *types.Info
	cfg         Config
	sortHelpers map[types.Object]bool
}

func (a *fileAnalyzer) run() []Finding {
	var findings []Finding
	for _, decl := range a.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		name := fn.Name.Name
		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			name = exprString(fn.Recv.List[0].Type) + "." + name
		}
		findings = append(findings, a.analyzeFunc(name, fn.Type, fn.Body, fn.Body)...)
	}
	return findings
}

func (a *fileAnalyzer) analyzeFunc(funcName string, funcType *ast.FuncType, body *ast.BlockStmt, outerBody *ast.BlockStmt) []Finding {
	var findings []Finding

	var walkBlock func(stmts []ast.Stmt, enclosingLabels map[string]bool, singleKeyMaps map[string]bool, lenSums map[types.Object][]string)
	walkBlock = func(stmts []ast.Stmt, enclosingLabels map[string]bool, singleKeyMaps map[string]bool, lenSums map[types.Object][]string) {
		localSingle := copyStrSet(singleKeyMaps)
		localSums := copyLenSums(lenSums)
		for _, stmt := range stmts {
			// Track `total := len(a) + len(b) + ...` so `if total != 1 { return ... }`
			// marks every constituent map as having at most 1 entry.
			if obj, keys := lenSumBinding(stmt, a.info); obj != nil && len(keys) > 0 {
				localSums[obj] = keys
			}
			for _, key := range singleKeyGuardsAfter(stmt, a.info, localSums) {
				localSingle[key] = true
			}

			a.inspectStmt(stmt, funcName, funcType, outerBody, enclosingLabels, localSingle, localSums, &findings, walkBlock)
		}
	}

	walkBlock(body.List, nil, nil, nil)
	return findings
}

func (a *fileAnalyzer) inspectStmt(
	stmt ast.Stmt,
	funcName string,
	funcType *ast.FuncType,
	outerBody *ast.BlockStmt,
	enclosingLabels map[string]bool,
	singleKeyMaps map[string]bool,
	lenSums map[types.Object][]string,
	findings *[]Finding,
	walkBlock func([]ast.Stmt, map[string]bool, map[string]bool, map[types.Object][]string),
) {
	switch s := stmt.(type) {
	case *ast.LabeledStmt:
		labels := copyStrSet(enclosingLabels)
		labels[s.Label.Name] = true
		a.inspectStmt(s.Stmt, funcName, funcType, outerBody, labels, singleKeyMaps, lenSums, findings, walkBlock)

	case *ast.RangeStmt:
		a.inspectFuncLitsInNode(s.X, funcName, outerBody, findings)
		if a.isMapExpr(s.X) {
			a.checkMapRange(s, funcName, funcType, outerBody, enclosingLabels, singleKeyMaps, findings)
		}
		if s.Body != nil {
			walkBlock(s.Body.List, enclosingLabels, singleKeyMaps, lenSums)
		}

	case *ast.BlockStmt:
		walkBlock(s.List, enclosingLabels, singleKeyMaps, lenSums)

	case *ast.IfStmt:
		a.inspectFuncLitsInNode(s.Init, funcName, outerBody, findings)
		a.inspectFuncLitsInNode(s.Cond, funcName, outerBody, findings)
		thenSingle := copyStrSet(singleKeyMaps)
		for _, key := range singleKeyConditions(s.Cond, a.info, lenSums) {
			thenSingle[key] = true
		}
		if s.Body != nil {
			walkBlock(s.Body.List, enclosingLabels, thenSingle, lenSums)
		}
		if s.Else != nil {
			a.inspectStmt(s.Else, funcName, funcType, outerBody, enclosingLabels, singleKeyMaps, lenSums, findings, walkBlock)
		}

	case *ast.ForStmt:
		a.inspectFuncLitsInNode(s.Init, funcName, outerBody, findings)
		a.inspectFuncLitsInNode(s.Cond, funcName, outerBody, findings)
		a.inspectFuncLitsInNode(s.Post, funcName, outerBody, findings)
		if s.Body != nil {
			walkBlock(s.Body.List, enclosingLabels, singleKeyMaps, lenSums)
		}

	case *ast.SwitchStmt:
		a.inspectFuncLitsInNode(s.Init, funcName, outerBody, findings)
		a.inspectFuncLitsInNode(s.Tag, funcName, outerBody, findings)
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CaseClause); ok {
					for _, expr := range clause.List {
						a.inspectFuncLitsInNode(expr, funcName, outerBody, findings)
					}
					clauseSingle := copyStrSet(singleKeyMaps)
					if isLenSwitchCaseOne(s.Tag, clause.List, a.info) {
						if key := lenTargetKey(s.Tag, a.info); key != "" {
							clauseSingle[key] = true
						}
					}
					walkBlock(clause.Body, enclosingLabels, clauseSingle, lenSums)
				}
			}
		}

	case *ast.TypeSwitchStmt:
		a.inspectFuncLitsInNode(s.Init, funcName, outerBody, findings)
		a.inspectFuncLitsInNode(s.Assign, funcName, outerBody, findings)
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CaseClause); ok {
					walkBlock(clause.Body, enclosingLabels, singleKeyMaps, lenSums)
				}
			}
		}

	case *ast.SelectStmt:
		if s.Body != nil {
			for _, cc := range s.Body.List {
				if clause, ok := cc.(*ast.CommClause); ok {
					a.inspectFuncLitsInNode(clause.Comm, funcName, outerBody, findings)
					walkBlock(clause.Body, enclosingLabels, singleKeyMaps, lenSums)
				}
			}
		}

	default:
		// Descend into function literals inside expressions so map walks inside
		// closures are checked too.
		a.inspectFuncLitsInNode(stmt, funcName, outerBody, findings)
	}
}

func (a *fileAnalyzer) inspectFuncLitsInNode(node ast.Node, funcName string, outerBody *ast.BlockStmt, findings *[]Finding) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if fl, ok := n.(*ast.FuncLit); ok && fl.Body != nil {
			*findings = append(*findings, a.analyzeFunc(funcName+"(func)", fl.Type, fl.Body, outerBody)...)
			return false
		}
		return true
	})
}

func (a *fileAnalyzer) isMapExpr(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	if tv, ok := a.info.Types[expr]; ok && tv.Type != nil {
		if _, isMap := tv.Type.Underlying().(*types.Map); isMap {
			return true
		}
	}
	// Go 1.23+ iterators maps.Keys(m), maps.Values(m), maps.All(m) walk maps
	// in randomized order unless wrapped in slices.Sorted(...).
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	pkgName, ok := a.info.Uses[pkgIdent].(*types.PkgName)
	if !ok || pkgName.Imported().Path() != "maps" {
		return false
	}
	switch sel.Sel.Name {
	case "Keys", "Values", "All":
		return true
	}
	return false
}

func (a *fileAnalyzer) checkMapRange(
	rs *ast.RangeStmt,
	funcName string,
	funcType *ast.FuncType,
	outerBody *ast.BlockStmt,
	enclosingLabels map[string]bool,
	singleKeyMaps map[string]bool,
	findings *[]Finding,
) {
	if a.hasAllowComment(rs) {
		return
	}
	if key := targetExprKey(rs.X, a.info); key != "" && singleKeyMaps[key] {
		return
	}

	pos := a.fset.Position(rs.Pos())
	relFile := a.relPath(pos.Filename)

	if a.cfg.CheckEarlyExit {
		if reason := a.findEarlyExit(rs, funcType, enclosingLabels); reason != "" {
			*findings = append(*findings, Finding{
				File:     relFile,
				Line:     pos.Line,
				Col:      pos.Column,
				FuncName: funcName,
				Kind:     "early-exit",
				Detail:   reason,
			})
		}
	}

	if a.cfg.CheckUnsortedAppend {
		if reason := a.findUnsortedAppend(rs, outerBody); reason != "" {
			*findings = append(*findings, Finding{
				File:     relFile,
				Line:     pos.Line,
				Col:      pos.Column,
				FuncName: funcName,
				Kind:     "unsorted-append",
				Detail:   reason,
			})
		}
	}
}

func (a *fileAnalyzer) relPath(filename string) string {
	if a.cfg.RootDir == "" {
		return filename
	}
	rel, err := filepath.Rel(a.cfg.RootDir, filename)
	if err != nil {
		return filename
	}
	return filepath.ToSlash(rel)
}

func (a *fileAnalyzer) hasAllowComment(rs *ast.RangeStmt) bool {
	rsLine := a.fset.Position(rs.Pos()).Line
	for _, cg := range a.file.Comments {
		for _, c := range cg.List {
			cLine := a.fset.Position(c.Pos()).Line
			if cLine == rsLine || cLine == rsLine-1 {
				if strings.Contains(c.Text, allowDirective) {
					return true
				}
			}
		}
	}
	return false
}

// findEarlyExit returns a non-empty description if the map range loop has an
// order-dependent early return, break, or goto.
func (a *fileAnalyzer) findEarlyExit(rs *ast.RangeStmt, funcType *ast.FuncType, enclosingLabels map[string]bool) string {
	var reason string

	var walk func(node ast.Node, breakDepth int)
	walk = func(node ast.Node, breakDepth int) {
		if node == nil || reason != "" {
			return
		}
		switch n := node.(type) {
		case *ast.FuncLit:
			// Returns/breaks inside a nested closure do not exit this map loop.
			return

		case *ast.ReturnStmt:
			if !a.isOrderIndependentReturn(rs, n) {
				p := a.fset.Position(n.Pos())
				reason = fmt.Sprintf("early return at line %d inside map range", p.Line)
			}
			return

		case *ast.BranchStmt:
			if n.Tok == token.BREAK {
				targetsMapLoop := false
				if n.Label == nil {
					targetsMapLoop = breakDepth == 0
				} else if enclosingLabels[n.Label.Name] {
					targetsMapLoop = true
				}
				if targetsMapLoop && !a.isPureBoolPredicateBreakLoop(rs) {
					p := a.fset.Position(n.Pos())
					reason = fmt.Sprintf("early break at line %d inside map range", p.Line)
				}
				return
			}
			if n.Tok == token.GOTO && n.Label != nil {
				if !containsLabel(rs.Body, n.Label.Name) {
					p := a.fset.Position(n.Pos())
					reason = fmt.Sprintf("early goto %s at line %d inside map range", n.Label.Name, p.Line)
				}
				return
			}

		case *ast.ForStmt:
			walk(n.Init, breakDepth)
			walk(n.Cond, breakDepth)
			walk(n.Post, breakDepth)
			walk(n.Body, breakDepth+1)
			return

		case *ast.RangeStmt:
			if n == rs {
				walk(n.Body, breakDepth)
				return
			}
			walk(n.X, breakDepth)
			walk(n.Body, breakDepth+1)
			return

		case *ast.SwitchStmt:
			walk(n.Init, breakDepth)
			walk(n.Tag, breakDepth)
			walk(n.Body, breakDepth+1)
			return

		case *ast.TypeSwitchStmt:
			walk(n.Init, breakDepth)
			walk(n.Assign, breakDepth)
			walk(n.Body, breakDepth+1)
			return

		case *ast.SelectStmt:
			walk(n.Body, breakDepth+1)
			return
		}

		ast.Inspect(node, func(child ast.Node) bool {
			if child == node || child == nil || reason != "" {
				return true
			}
			switch child.(type) {
			case *ast.FuncLit, *ast.ReturnStmt, *ast.BranchStmt,
				*ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				walk(child, breakDepth)
				return false
			}
			return true
		})
	}

	walk(rs.Body, 0)
	return reason
}

// isOrderIndependentReturn reports whether ret inside rs returns a value that
// cannot depend on which map entry triggered it:
//   - a pure boolean constant return (`true`/`false`, or `(true/false, nil)`), OR
//   - a return inside a side-effect-free loop whose expressions reference no
//     variable declared within the map range (including the range key/value).
func (a *fileAnalyzer) isOrderIndependentReturn(rs *ast.RangeStmt, ret *ast.ReturnStmt) bool {
	if len(ret.Results) == 0 {
		// Bare return with named return parameters may carry an error or picked value.
		return false
	}
	if len(ret.Results) == 1 && isBoolConstant(ret.Results[0], a.info) {
		return true
	}
	if len(ret.Results) == 2 && isBoolConstant(ret.Results[0], a.info) && isNilIdent(ret.Results[1], a.info) {
		return true
	}
	if a.loopHasOuterMutation(rs) {
		return false
	}
	loopStart := rs.Pos()
	loopEnd := rs.End()
	for _, res := range ret.Results {
		if a.exprRefsLocalIn(res, loopStart, loopEnd) {
			return false
		}
	}
	return true
}

func (a *fileAnalyzer) exprRefsLocalIn(expr ast.Expr, start, end token.Pos) bool {
	refsLocal := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if refsLocal {
			return false
		}
		if id, ok := n.(*ast.Ident); ok {
			if obj := a.info.Uses[id]; obj != nil {
				if obj.Pos() >= start && obj.Pos() <= end {
					refsLocal = true
					return false
				}
			}
		}
		return true
	})
	return refsLocal
}

func (a *fileAnalyzer) loopHasOuterMutation(rs *ast.RangeStmt) bool {
	loopStart := rs.Pos()
	loopEnd := rs.End()
	mutates := false
	ast.Inspect(rs.Body, func(n ast.Node) bool {
		if mutates {
			return false
		}
		switch s := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				return true
			}
			for _, lhs := range s.Lhs {
				obj := baseIdentObj(lhs, a.info)
				if obj == nil || obj.Pos() < loopStart || obj.Pos() > loopEnd {
					mutates = true
					return false
				}
			}
		case *ast.IncDecStmt:
			obj := baseIdentObj(s.X, a.info)
			if obj == nil || obj.Pos() < loopStart || obj.Pos() > loopEnd {
				mutates = true
				return false
			}
		case *ast.SendStmt:
			mutates = true
			return false
		}
		return true
	})
	return mutates
}

// isPureBoolPredicateBreakLoop reports whether every assignment to an outer
// variable inside rs only assigns a boolean constant (e.g. `found = true; break`).
func (a *fileAnalyzer) isPureBoolPredicateBreakLoop(rs *ast.RangeStmt) bool {
	bodyStart := rs.Body.Pos()
	bodyEnd := rs.Body.End()
	pure := true
	ast.Inspect(rs.Body, func(n ast.Node) bool {
		if !pure {
			return false
		}
		switch s := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				return true
			}
			for i, lhs := range s.Lhs {
				obj := identObj(lhs, a.info)
				if obj != nil && obj.Pos() >= bodyStart && obj.Pos() <= bodyEnd {
					continue
				}
				if i >= len(s.Rhs) || !isBoolConstant(s.Rhs[i], a.info) {
					pure = false
					return false
				}
			}
		case *ast.IncDecStmt:
			pure = false
			return false
		}
		return true
	})
	return pure
}

// findUnsortedAppend reports a description if the map range appends into a
// slice declared outside the loop that is not sorted after the append.
func (a *fileAnalyzer) findUnsortedAppend(rs *ast.RangeStmt, outerBody *ast.BlockStmt) string {
	loopStart := rs.Pos()
	loopEnd := rs.End()
	rangeKeyObj := definedIdentObj(rs.Key, a.info)

	type appendTarget struct {
		obj  types.Object // non-nil only for a plain slice variable identifier
		name string
		pos  token.Pos
		line int
	}

	var targets []appendTarget
	seen := make(map[string]bool)

	ast.Inspect(rs.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if !a.isBuiltinAppend(call) || len(call.Args) < 2 {
			return true
		}
		sliceArg := call.Args[0]
		// Cloning a fresh empty slice (`append([]T(nil), ...)` / `append([]T{}, ...)`)
		// does not accumulate across map iterations.
		if isFreshSliceExpr(sliceArg, a.info) {
			return true
		}
		// If the root variable (peeling selectors/indexes) is declared inside the
		// map loop (including the range's own value variable), appending to it does
		// not accumulate across map iterations.
		if baseObj := baseIdentObj(sliceArg, a.info); baseObj != nil {
			if baseObj.Pos() >= loopStart && baseObj.Pos() <= loopEnd {
				return true
			}
		}
		// Appending to `m[k]` where `k` is the unique range key of this map loop
		// writes a distinct bucket per map key, never interleaving entries across keys.
		if rangeKeyObj != nil && isIndexedByObj(sliceArg, rangeKeyObj, a.info) {
			return true
		}

		var obj types.Object
		if id, ok := sliceArg.(*ast.Ident); ok {
			obj = a.info.Uses[id]
		}
		name := exprString(sliceArg)
		key := name
		if obj != nil {
			key = fmt.Sprintf("obj:%p", obj)
		}
		if !seen[key] {
			seen[key] = true
			targets = append(targets, appendTarget{
				obj:  obj,
				name: name,
				pos:  call.End(),
				line: a.fset.Position(call.Pos()).Line,
			})
		}
		return true
	})

	for _, t := range targets {
		if a.isSortedAfter(t.obj, t.name, t.pos, outerBody) {
			continue
		}
		return fmt.Sprintf("appends to %s at line %d inside map range without sorting", t.name, t.line)
	}
	return ""
}

func (a *fileAnalyzer) isBuiltinAppend(call *ast.CallExpr) bool {
	id, ok := call.Fun.(*ast.Ident)
	if !ok || id.Name != "append" {
		return false
	}
	obj := a.info.Uses[id]
	_, isBuiltin := obj.(*types.Builtin)
	return isBuiltin
}

// isSortedAfter reports whether the target slice is sorted anywhere in body
// after afterPos (via slices.Sort*, sort.*, or a package-level sort helper).
func (a *fileAnalyzer) isSortedAfter(targetObj types.Object, targetName string, afterPos token.Pos, body *ast.BlockStmt) bool {
	sorted := false
	ast.Inspect(body, func(n ast.Node) bool {
		if sorted || n == nil {
			return false
		}
		if n.End() <= afterPos {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || call.Pos() < afterPos {
			return true
		}
		if a.isSortCallOn(call, targetObj, targetName) {
			sorted = true
			return false
		}
		return true
	})
	return sorted
}

func (a *fileAnalyzer) isSortCallOn(call *ast.CallExpr, targetObj types.Object, targetName string) bool {
	if isStdSortCallOn(call, a.info, targetObj, targetName) {
		return true
	}
	// Package-level helper function whose body sorts its first parameter.
	if len(call.Args) > 0 {
		if id, ok := call.Fun.(*ast.Ident); ok {
			if fnObj := a.info.Uses[id]; fnObj != nil && a.sortHelpers[fnObj] {
				return matchesSliceArg(call.Args[0], a.info, targetObj, targetName)
			}
		}
	}
	return false
}

func isStdSortCallOn(call *ast.CallExpr, info *types.Info, targetObj types.Object, targetName string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	pkgName, ok := info.Uses[pkgIdent].(*types.PkgName)
	if !ok {
		return false
	}
	pkgPath := pkgName.Imported().Path()
	fnName := sel.Sel.Name

	isSortFn := false
	switch pkgPath {
	case "slices":
		switch fnName {
		case "Sort", "SortFunc", "SortStableFunc":
			isSortFn = true
		}
	case "sort":
		switch fnName {
		case "Strings", "Ints", "Float64s", "Slice", "SliceStable", "Sort":
			isSortFn = true
		}
	}
	if !isSortFn {
		return false
	}

	arg := call.Args[0]
	// Handle sort.Sort(sort.StringSlice(x))
	if conv, ok := arg.(*ast.CallExpr); ok && len(conv.Args) == 1 {
		arg = conv.Args[0]
	}
	return matchesSliceArg(arg, info, targetObj, targetName)
}

func matchesSliceArg(arg ast.Expr, info *types.Info, targetObj types.Object, targetName string) bool {
	if targetObj != nil {
		if id, ok := arg.(*ast.Ident); ok && info.Uses[id] == targetObj {
			return true
		}
	}
	return exprString(arg) == targetName
}

func isFreshSliceExpr(expr ast.Expr, info *types.Info) bool {
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return true
	case *ast.CallExpr:
		// `[]T(nil)` conversion
		if _, ok := e.Fun.(*ast.ArrayType); ok && len(e.Args) == 1 && isNilIdent(e.Args[0], info) {
			return true
		}
		// `make([]T, ...)`
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "make" {
			if _, ok := info.Uses[id].(*types.Builtin); ok {
				return true
			}
		}
	case *ast.ParenExpr:
		return isFreshSliceExpr(e.X, info)
	}
	return false
}

func isIndexedByObj(expr ast.Expr, keyObj types.Object, info *types.Info) bool {
	idx, ok := expr.(*ast.IndexExpr)
	if !ok {
		return false
	}
	id, ok := idx.Index.(*ast.Ident)
	if !ok {
		return false
	}
	return info.Uses[id] == keyObj
}

func isBoolConstant(expr ast.Expr, info *types.Info) bool {
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil {
		return false
	}
	b, ok := tv.Type.Underlying().(*types.Basic)
	return ok && (b.Kind() == types.Bool || b.Kind() == types.UntypedBool)
}

func isNilIdent(expr ast.Expr, info *types.Info) bool {
	id, ok := expr.(*ast.Ident)
	if !ok || id.Name != "nil" {
		return false
	}
	_, isNil := info.Uses[id].(*types.Nil)
	return isNil
}

func identObj(expr ast.Expr, info *types.Info) types.Object {
	if id, ok := expr.(*ast.Ident); ok {
		return info.Uses[id]
	}
	return nil
}

func definedIdentObj(expr ast.Expr, info *types.Info) types.Object {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return nil
	}
	if obj := info.Defs[id]; obj != nil {
		return obj
	}
	return info.Uses[id]
}

// baseIdentObj returns the root variable object beneath selectors, indexes,
// dereferences, and parentheses (e.g. `a.b[i].c` -> object of `a`).
func baseIdentObj(expr ast.Expr, info *types.Info) types.Object {
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := info.Uses[e]; obj != nil {
			return obj
		}
		return info.Defs[e]
	case *ast.SelectorExpr:
		return baseIdentObj(e.X, info)
	case *ast.IndexExpr:
		return baseIdentObj(e.X, info)
	case *ast.StarExpr:
		return baseIdentObj(e.X, info)
	case *ast.ParenExpr:
		return baseIdentObj(e.X, info)
	}
	return nil
}

// targetExprKey returns a stable key for a map expression such as `m` or `doc.Types`
// so `len(doc.Types) == 1` matches `for _, td := range doc.Types`.
func targetExprKey(expr ast.Expr, info *types.Info) string {
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := info.Uses[e]; obj != nil {
			return fmt.Sprintf("obj:%p", obj)
		}
		return e.Name
	case *ast.SelectorExpr:
		base := targetExprKey(e.X, info)
		if base == "" {
			return ""
		}
		return base + "." + e.Sel.Name
	case *ast.ParenExpr:
		return targetExprKey(e.X, info)
	}
	return ""
}

func lenSumBinding(stmt ast.Stmt, info *types.Info) (types.Object, []string) {
	as, ok := stmt.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return nil, nil
	}
	lhsID, ok := as.Lhs[0].(*ast.Ident)
	if !ok {
		return nil, nil
	}
	obj := definedIdentObj(lhsID, info)
	if obj == nil {
		return nil, nil
	}
	keys := collectLenAddends(as.Rhs[0], info)
	if len(keys) == 0 {
		return nil, nil
	}
	return obj, keys
}

func collectLenAddends(expr ast.Expr, info *types.Info) []string {
	if key := lenTargetKey(expr, info); key != "" {
		return []string{key}
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.ADD {
		return nil
	}
	left := collectLenAddends(bin.X, info)
	right := collectLenAddends(bin.Y, info)
	if len(left) == 0 || len(right) == 0 {
		return nil
	}
	return append(left, right...)
}

func singleKeyConditions(cond ast.Expr, info *types.Info, lenSums map[types.Object][]string) []string {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok {
		return nil
	}
	var lhs ast.Expr
	switch {
	case (bin.Op == token.EQL || bin.Op == token.LEQ) && isIntLiteral(bin.Y, "1"):
		lhs = bin.X
	case bin.Op == token.EQL && isIntLiteral(bin.X, "1"):
		lhs = bin.Y
	case bin.Op == token.LSS && isIntLiteral(bin.Y, "2"):
		lhs = bin.X
	default:
		return nil
	}
	return resolveLenKeys(lhs, info, lenSums)
}

func singleKeyGuardsAfter(stmt ast.Stmt, info *types.Info, lenSums map[types.Object][]string) []string {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Else != nil || ifStmt.Body == nil || !endsWithTerminator(ifStmt.Body) {
		return nil
	}
	bin, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok {
		return nil
	}
	var lhs ast.Expr
	switch {
	case (bin.Op == token.NEQ || bin.Op == token.GTR) && isIntLiteral(bin.Y, "1"):
		lhs = bin.X
	case bin.Op == token.NEQ && isIntLiteral(bin.X, "1"):
		lhs = bin.Y
	default:
		return nil
	}
	return resolveLenKeys(lhs, info, lenSums)
}

func resolveLenKeys(expr ast.Expr, info *types.Info, lenSums map[types.Object][]string) []string {
	if keys := collectLenAddends(expr, info); len(keys) > 0 {
		return keys
	}
	if obj := identObj(expr, info); obj != nil {
		if keys, ok := lenSums[obj]; ok {
			return keys
		}
	}
	return nil
}

func isLenSwitchCaseOne(tag ast.Expr, list []ast.Expr, info *types.Info) bool {
	if lenTargetKey(tag, info) == "" || len(list) != 1 {
		return false
	}
	return isIntLiteral(list[0], "1")
}

func lenTargetKey(expr ast.Expr, info *types.Info) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return ""
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok || id.Name != "len" {
		return ""
	}
	if _, ok := info.Uses[id].(*types.Builtin); !ok {
		return ""
	}
	return targetExprKey(call.Args[0], info)
}

func isIntLiteral(expr ast.Expr, val string) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == val
}

func endsWithTerminator(block *ast.BlockStmt) bool {
	if len(block.List) == 0 {
		return false
	}
	switch s := block.List[len(block.List)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok == token.BREAK || s.Tok == token.CONTINUE || s.Tok == token.GOTO
	}
	return false
}

func containsLabel(node ast.Node, label string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		if ls, ok := n.(*ast.LabeledStmt); ok && ls.Label.Name == label {
			found = true
			return false
		}
		return true
	})
	return found
}

func exprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.StarExpr:
		return "*" + exprString(e.X)
	case *ast.IndexExpr:
		return exprString(e.X) + "[" + exprString(e.Index) + "]"
	case *ast.ParenExpr:
		return "(" + exprString(e.X) + ")"
	default:
		return fmt.Sprintf("%T", expr)
	}
}

func copyStrSet(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyLenSums(in map[types.Object][]string) map[types.Object][]string {
	out := make(map[types.Object][]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
