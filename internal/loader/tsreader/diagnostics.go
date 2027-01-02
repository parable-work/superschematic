package tsreader

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/verify"
)

// SchemaError is the diagnostics contract for the TypeScript frontend: every
// schema mistake -- whether surfaced by the compiler (a semantic diagnostic)
// or by the walker (an illegal import, a non-literal decorator argument) --
// reads as a schema message with a source location, not a compiler dump.
type SchemaError struct {
	// File is the schema source file path.
	File string

	// Line is the 1-based line number.
	Line int

	// Col is the 1-based column number.
	Col int

	// Msg is the human-readable schema message.
	Msg string
}

// Error formats the error as file:line:col: message.
func (e *SchemaError) Error() string {
	if e.File == "" {
		return e.Msg
	}
	return fmt.Sprintf("%s:%d:%d: %s", e.File, e.Line, e.Col, e.Msg)
}

// SchemaErrorList aggregates schema errors from one service load.
type SchemaErrorList []*SchemaError

// Error joins all schema errors, one per line.
func (l SchemaErrorList) Error() string {
	msgs := make([]string, len(l))
	for i, e := range l {
		msgs[i] = e.Error()
	}
	return strings.Join(msgs, "\n")
}

// errorAtNode builds a SchemaError pointing at a node's source location.
func errorAtNode(node *astNode, format string, args ...any) *SchemaError {
	file, line, col := locationOfNode(node)
	return &SchemaError{
		File: file,
		Line: line,
		Col:  col,
		Msg:  fmt.Sprintf(format, args...),
	}
}

// locationOfNode resolves a node's file:line:col source location, skipping
// leading trivia so it points at the declaration token.
func locationOfNode(node *astNode) (string, int, int) {
	file := getSourceFileOfNode(node)
	if file == nil {
		return "", 0, 0
	}
	pos := skipTrivia(file.Text(), node.Pos())
	line, col := lineCol(file.Text(), pos)
	return file.FileName(), line, col
}

// sourceLocation uses the same 1-based byte positions as locationOfNode.
// Index newlines once per source file rather than scanning from the start
// of the file for every field and operation.
func (w *walker) sourceLocation(node *astNode) verify.SourceLocation {
	file := getSourceFileOfNode(node)
	if file == nil {
		return verify.SourceLocation{}
	}
	text := file.Text()
	starts := w.lineStarts[file]
	if starts == nil {
		starts = []int{0}
		for i := 0; i < len(text); i++ {
			if text[i] == '\n' {
				starts = append(starts, i+1)
			}
		}
		if w.lineStarts == nil {
			w.lineStarts = make(map[*astSourceFile][]int)
		}
		w.lineStarts[file] = starts
	}
	pos := skipTrivia(text, node.Pos())
	line := sort.Search(len(starts), func(i int) bool { return starts[i] > pos })
	return verify.SourceLocation{File: file.FileName(), Line: line, Col: pos - starts[line-1] + 1}
}

// addDiagnostics retains the reader's error contract for standalone loads.
func (w *walker) addDiagnostics(diagnostics []*verify.Diagnostic) {
	for _, d := range diagnostics {
		w.addErr(&SchemaError{File: d.File, Line: d.Line, Col: d.Col, Msg: d.Msg})
	}
}

// fromDiagnostics converts compiler diagnostics into schema errors.
func fromDiagnostics(diags []*astDiagnostic) SchemaErrorList {
	var errs SchemaErrorList
	for _, d := range diags {
		e := &SchemaError{Msg: d.String()}
		if f := d.File(); f != nil {
			line, col := lineCol(f.Text(), d.Pos())
			e.File = f.FileName()
			e.Line = line
			e.Col = col
		}
		errs = append(errs, e)
	}
	return errs
}

// lineCol converts a 0-based byte offset into 1-based line and column.
func lineCol(text string, pos int) (int, int) {
	if pos > len(text) {
		pos = len(text)
	}
	line := 1
	col := 1
	for _, c := range []byte(text[:pos]) {
		if c == '\n' {
			line++
			col = 1
			continue
		}
		col++
	}
	return line, col
}

// skipTrivia advances pos past whitespace and comments so locations point at
// the declaration token instead of its leading trivia.
func skipTrivia(text string, pos int) int {
	for pos < len(text) {
		switch text[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		case '/':
			if pos+1 < len(text) && text[pos+1] == '/' {
				for pos < len(text) && text[pos] != '\n' {
					pos++
				}
				continue
			}
			if pos+1 < len(text) && text[pos+1] == '*' {
				end := strings.Index(text[pos+2:], "*/")
				if end < 0 {
					return len(text)
				}
				pos += 2 + end + 2
				continue
			}
			return pos
		default:
			return pos
		}
	}
	return pos
}

// leadingComment extracts the comment block immediately preceding a node,
// with comment markers stripped: the comments no blank line parts from the
// node, without the rules and banners that mark a file's sections (D100;
// triviaComment). It returns "" when the node has no attached comment.
// Comments are IR metadata and round-trip through all formats.
func leadingComment(node *astNode) string {
	return triviaComment(leadingTrivia(node))
}

// leadingTrivia is the text between a node's start and its first token:
// the whitespace and comments that precede it.
func leadingTrivia(node *astNode) string {
	file := getSourceFileOfNode(node)
	if file == nil {
		return ""
	}
	text := file.Text()
	start := node.Pos()
	end := skipTrivia(text, start)
	if end > len(text) {
		end = len(text)
	}
	return text[start:end]
}

// commentLine strips one trimmed line of leading trivia of its comment
// markers, and reports whether the line adds a line to the comment.
func commentLine(line string) (string, bool) {
	switch {
	case strings.HasPrefix(line, "//"):
		return strings.TrimSpace(strings.TrimPrefix(line, "//")), true
	case strings.HasPrefix(line, "/**"):
		line = strings.TrimPrefix(line, "/**")
		line = strings.TrimSuffix(line, "*/")
		s := strings.TrimSpace(line)
		return s, s != ""
	case strings.HasPrefix(line, "/*"):
		line = strings.TrimPrefix(line, "/*")
		line = strings.TrimSuffix(line, "*/")
		s := strings.TrimSpace(line)
		return s, s != ""
	case strings.HasPrefix(line, "*/"):
		// closing line of a block comment
		return "", false
	case strings.HasPrefix(line, "*"):
		// The last line of a block comment may carry text before "*/".
		line = strings.TrimSuffix(strings.TrimPrefix(line, "*"), "*/")
		s := strings.TrimSpace(line)
		return s, s != ""
	}
	return "", false
}
