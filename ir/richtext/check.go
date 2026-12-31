package richtext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// The codes of a [Problem].
const (
	NotADocument   = "not_a_document"
	UnknownVersion = "unknown_version"
	UnknownType    = "unknown_type"
	WrongPlace     = "wrong_place"
	UnknownAttr    = "unknown_attr"
	BadAttr        = "bad_attr"
	UnknownMark    = "unknown_mark"
	DuplicateMark  = "duplicate_mark"
	DuplicateID    = "duplicate_id"
	BadURL         = "bad_url"
	BadTable       = "bad_table"
	EmptyText      = "empty_text"
	TooDeep        = "too_deep"
	TooLarge       = "too_large"
)

// The deepest a block may be, the most nodes a document may have, and the
// most columns a table.
const (
	MaxDepth   = 32
	MaxNodes   = 20000
	MaxColumns = 64
)

// maxSafeInteger bounds an integer attribute to what every language reads
// exactly.
const maxSafeInteger = 1<<53 - 1

// Problem is one thing wrong with a document.
type Problem struct {
	// Path is a JSON Pointer into the document.
	Path string `json:"path"`
	Code string `json:"code"`
}

func (p Problem) String() string {
	if p.Path == "" {
		return p.Code
	}
	return p.Path + ": " + p.Code
}

// maxMessages bounds what a refusal lists of one document.
const maxMessages = 20

// Messages are the problems as a refusal of the field lists them, each its
// path and code. Past the first twenty it says how many are left.
func Messages(problems []Problem) []string {
	out := make([]string, 0, min(len(problems), maxMessages+1))
	for i, problem := range problems {
		if i == maxMessages {
			return append(out, fmt.Sprintf("and %d more", len(problems)-maxMessages))
		}
		out = append(out, problem.String())
	}
	return out
}

// Spec is what a field's documents are checked against: its JSON Schema, as
// the build writes it. A Spec is safe for concurrent use.
type Spec struct {
	required bool
	custom   map[string]nodeRule
	refs     map[string][]blockRef
}

type blockRef struct {
	Attr  string `json:"attr"`
	Table string `json:"table"`
}

// ParseSpec reads a field's JSON Schema, with its x-rich-text keyword.
func ParseSpec(schema []byte) (*Spec, error) {
	var doc struct {
		Type     any `json:"type"`
		RichText struct {
			Blocks []struct {
				Name    string `json:"name"`
				Content string `json:"content"`
				Attrs   struct {
					Properties map[string]*attrSchema `json:"properties"`
					Required   []string               `json:"required"`
				} `json:"attrs"`
				Refs []blockRef `json:"refs"`
			} `json:"blocks"`
		} `json:"x-rich-text"`
	}
	if err := json.Unmarshal(schema, &doc); err != nil {
		return nil, fmt.Errorf("richtext: read the field's schema: %w", err)
	}
	spec := &Spec{required: doc.Type == "object", custom: map[string]nodeRule{}, refs: map[string][]blockRef{}}
	for _, block := range doc.RichText.Blocks {
		rule := nodeRule{content: holdsNone, attrs: map[string]attrRule{}}
		if block.Content == "blocks" {
			rule.content = holdsBlocks
		}
		for _, name := range slices.Sorted(maps.Keys(block.Attrs.Properties)) {
			schema := block.Attrs.Properties[name]
			if err := schema.prepare(); err != nil {
				return nil, fmt.Errorf("richtext: block %s: attribute %s: %w", block.Name, name, err)
			}
			rule.attrs[name] = attrRule{required: slices.Contains(block.Attrs.Required, name), check: schema.check}
		}
		spec.custom[block.Name] = rule
		spec.refs[block.Name] = block.Refs
	}
	return spec, nil
}

// Field is a RichText field of a generated type: its name, and what its
// documents are checked against.
type Field struct {
	Name   string
	schema string
	spec   func() *Spec
}

// NewField is the field whose JSON Schema a generator wrote, which it reads
// on first use. Spec panics on one that does not parse.
func NewField(name, schema string) *Field {
	return &Field{Name: name, schema: schema, spec: sync.OnceValue(func() *Spec {
		spec, err := ParseSpec([]byte(schema))
		if err != nil {
			panic(err)
		}
		return spec
	})}
}

// Spec is what the field's documents are checked against, for
// [Document.Refs] too.
func (f *Field) Spec() *Spec { return f.spec() }

// Schema is the field's JSON Schema as the generator wrote it, with its
// x-rich-text keyword. The rules core's converter reads it to know the
// field's own blocks (rules.DocumentFromMarkdown and DocumentToMarkdown).
func (f *Field) Schema() []byte { return []byte(f.schema) }

// Refuse is an [Error] for a document the field may not hold, else nil. No
// document is one that a required field may not.
func (f *Field) Refuse(document Document) error {
	if problems := Check(document, f.Spec()); len(problems) > 0 {
		return &Error{Field: f.Name, Problems: problems}
	}
	return nil
}

// Error refuses a document a field may not hold.
type Error struct {
	Field    string
	Problems []Problem
}

func (e *Error) Error() string {
	return e.Field + " is no document of the field: " + strings.Join(Messages(e.Problems), "; ")
}

// attrSchema is the part of JSON Schema the build writes for an attribute.
type attrSchema struct {
	Type      any         `json:"type"`
	Enum      []any       `json:"enum"`
	MinLength *int        `json:"minLength"`
	MaxLength *int        `json:"maxLength"`
	Pattern   string      `json:"pattern"`
	Minimum   *float64    `json:"minimum"`
	Maximum   *float64    `json:"maximum"`
	MinItems  *int        `json:"minItems"`
	MaxItems  *int        `json:"maxItems"`
	Items     *attrSchema `json:"items"`

	kind    string
	pattern *regexp.Regexp
}

func (s *attrSchema) prepare() error {
	if s == nil {
		return fmt.Errorf("it has no schema")
	}
	switch declared := s.Type.(type) {
	case string:
		s.kind = declared
	case []any:
		for _, name := range declared {
			if text, ok := name.(string); ok && text != "null" {
				s.kind = text
				break
			}
		}
	}
	if s.Pattern != "" {
		var err error
		if s.pattern, err = regexp.Compile(s.Pattern); err != nil {
			return err
		}
	}
	if s.Items != nil {
		return s.Items.prepare()
	}
	return nil
}

func (s *attrSchema) check(value any) string {
	if s.matches(value) {
		return ""
	}
	return BadAttr
}

func (s *attrSchema) matches(value any) bool {
	if s.Enum != nil {
		switch value.(type) {
		case string, float64, bool:
			if !slices.Contains(s.Enum, value) {
				return false
			}
		default:
			return false
		}
	}
	switch v := value.(type) {
	case string:
		length := utf8.RuneCountInString(v)
		return s.kind == "string" && storable(v) &&
			(s.MinLength == nil || length >= *s.MinLength) &&
			(s.MaxLength == nil || length <= *s.MaxLength) &&
			(s.pattern == nil || s.pattern.MatchString(v))
	case float64:
		return (s.kind == "number" || s.kind == "integer" && v == math.Trunc(v)) &&
			(s.Minimum == nil || v >= *s.Minimum) &&
			(s.Maximum == nil || v <= *s.Maximum)
	case bool:
		return s.kind == "boolean"
	case []any:
		if s.kind != "array" || s.MinItems != nil && len(v) < *s.MinItems || s.MaxItems != nil && len(v) > *s.MaxItems {
			return false
		}
		if s.Items != nil {
			for _, item := range v {
				if !s.Items.matches(item) {
					return false
				}
			}
		}
		return true
	}
	return false
}

// holds is what a node may have in its content.
type holds int

const (
	holdsNone holds = iota
	holdsInline
	// holdsCode is text whose only marks are comments.
	holdsCode
	holdsBlocks
	holdsListItem
	holdsTaskItem
	holdsColumn
	// holdsTable is a table's columns, then its rows.
	holdsTable
	holdsTableCell
)

type attrRule struct {
	required bool
	// check returns a problem's code, or "".
	check func(any) string
}

type nodeRule struct {
	content holds
	attrs   map[string]attrRule
}

func text(least, most int) func(any) string {
	return func(value any) string {
		if s, ok := value.(string); ok {
			if n := utf8.RuneCountInString(s); n >= least && n <= most && storable(s) {
				return ""
			}
		}
		return BadAttr
	}
}

func integer(least, most float64) func(any) string {
	return func(value any) string {
		if n, ok := value.(float64); ok && n == math.Trunc(n) && n >= least && n <= most {
			return ""
		}
		return BadAttr
	}
}

func oneOf(texts ...string) func(any) string {
	return func(value any) string {
		if s, ok := value.(string); ok && slices.Contains(texts, s) {
			return ""
		}
		return BadAttr
	}
}

func boolean(value any) string {
	if _, ok := value.(bool); ok {
		return ""
	}
	return BadAttr
}

func url(link bool) func(any) string {
	return func(value any) string {
		s, ok := value.(string)
		switch {
		case !ok:
			return BadAttr
		case !AllowedURL(s, link):
			return BadURL
		}
		return ""
	}
}

// AllowedURL reports whether a document may hold s as a url: http, https, a
// path from the site's root and, for a link, mailto and a place in the
// page. A browser reads a scheme with the control characters taken out, in
// any case, and reads a backslash as a slash, so this does too. None holds
// a NUL, which no text of a document may.
func AllowedURL(s string, link bool) bool {
	if !storable(s) {
		return false
	}
	plain := strings.Trim(strings.Map(func(r rune) rune {
		if r <= 0x1f || r == 0x7f {
			return -1
		}
		return r
	}, s), " ")
	if strings.HasPrefix(plain, "/") {
		return !strings.HasPrefix(plain, "//") && !strings.HasPrefix(plain, `/\`)
	}
	if strings.HasPrefix(plain, "#") {
		return link
	}
	scheme, rest, found := strings.Cut(plain, ":")
	if !found || rest == "" {
		return false
	}
	switch lowerASCII(scheme) {
	case "http", "https":
		return true
	case "mailto":
		return link
	}
	return false
}

// lowerASCII leaves every other letter alone: strings.ToLower makes a k of
// the Kelvin sign, which no browser does.
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

var (
	idRule   = attrRule{check: text(1, 64)}
	rowAttrs = map[string]attrRule{
		"table": {required: true, check: text(1, 255)},
		"key":   {required: true, check: text(1, 255)},
	}
	blockRules = map[string]nodeRule{
		"paragraph":      {content: holdsInline},
		"heading":        {content: holdsInline, attrs: map[string]attrRule{"level": {check: integer(1, 6)}}},
		"codeBlock":      {content: holdsCode, attrs: map[string]attrRule{"language": {check: text(0, 64)}}},
		"blockquote":     {content: holdsBlocks},
		"callout":        {content: holdsBlocks, attrs: map[string]attrRule{"icon": {check: text(0, 64)}}},
		"toggle":         {content: holdsBlocks, attrs: map[string]attrRule{"open": {check: boolean}}},
		"bulletList":     {content: holdsListItem},
		"orderedList":    {content: holdsListItem, attrs: map[string]attrRule{"start": {check: integer(-maxSafeInteger, maxSafeInteger)}}},
		"taskList":       {content: holdsTaskItem},
		"listItem":       {content: holdsBlocks},
		"taskItem":       {content: holdsBlocks, attrs: map[string]attrRule{"checked": {check: boolean}}},
		"horizontalRule": {},
		"image": {attrs: map[string]attrRule{
			"src":        {check: url(false)},
			"attachment": {check: text(1, 255)},
			"alt":        {check: text(0, 1000)},
			"title":      {check: text(0, 1000)},
		}},
		"file": {attrs: map[string]attrRule{
			"attachment": {required: true, check: text(1, 255)},
			"name":       {check: text(0, 255)},
		}},
		"columns":     {content: holdsColumn},
		"column":      {content: holdsBlocks, attrs: map[string]attrRule{"width": {check: integer(1, 100)}}},
		"table":       {content: holdsTable, attrs: map[string]attrRule{"headerRow": {check: boolean}, "headerColumn": {check: boolean}}},
		"tableColumn": {attrs: map[string]attrRule{"align": {check: oneOf("left", "center", "right")}, "width": {check: integer(1, 10000)}}},
		"tableRow":    {content: holdsTableCell},
		"tableCell":   {content: holdsInline},
	}
	// partOf are the blocks that stand only in a parent of their own, each
	// by the content that holds it.
	partOf = map[string]holds{
		"listItem":    holdsListItem,
		"taskItem":    holdsTaskItem,
		"column":      holdsColumn,
		"tableColumn": holdsTable,
		"tableRow":    holdsTable,
		"tableCell":   holdsTableCell,
	}
	inlineRules = map[string]nodeRule{
		"text":      {},
		"hardBreak": {},
		"mention":   {attrs: rowAttrs},
	}
	markRules = map[string]map[string]attrRule{
		"bold":      nil,
		"italic":    nil,
		"underline": nil,
		"strike":    nil,
		"code":      nil,
		"link":      {"href": {required: true, check: url(true)}, "title": {check: text(0, 1000)}},
		"rowLink":   rowAttrs,
		"comment":   {"thread": {required: true, check: text(1, 64)}},
	}
)

type checker struct {
	custom   map[string]nodeRule
	problems []Problem
	ids      map[string]bool
	nodes    int
	full     bool
}

// Check returns every problem of value, a document as JSON, against the
// field spec is of, in document order: a node's own first, then its
// attributes' by name, its marks' and its content's. No bytes, or null, are
// no document, and a problem only of a required field. A nil spec is an
// optional field's with the standard blocks alone.
func Check(value []byte, spec *Spec) []Problem {
	var decoded any
	if len(bytes.TrimSpace(value)) > 0 {
		if err := json.Unmarshal(value, &decoded); err != nil || !whole(value) {
			return []Problem{{Code: NotADocument}}
		}
	}
	return CheckValue(decoded, spec)
}

// whole reports whether value, JSON, is made of Unicode text: valid UTF-8,
// with both halves of each surrogate pair it escapes. encoding/json reads
// any other as U+FFFD, and the bytes, which are what a column is given,
// are none Postgres takes.
func whole(value []byte) bool {
	if !utf8.Valid(value) {
		return false
	}
	unit := func(at int) uint64 {
		if at+6 > len(value) || value[at] != '\\' || value[at+1] != 'u' {
			return 0
		}
		n, _ := strconv.ParseUint(string(value[at+2:at+6]), 16, 16)
		return n
	}
	for i := bytes.IndexByte(value, '\\'); i >= 0 && i < len(value); i++ {
		if value[i] != '\\' {
			continue
		}
		switch n := unit(i); {
		case n >= 0xd800 && n < 0xdc00:
			if low := unit(i + 6); low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 11
		case n >= 0xdc00 && n < 0xe000:
			return false
		default:
			i++
		}
	}
	return true
}

// storable reports whether a database can hold s: Postgres has no NUL.
func storable(s string) bool { return !strings.ContainsRune(s, 0) }

// CheckValue is [Check] of a decoded document: what encoding/json reads
// into an any.
func CheckValue(value any, spec *Spec) []Problem {
	if value == nil {
		if spec != nil && spec.required {
			return []Problem{{Code: NotADocument}}
		}
		return nil
	}
	doc, ok := value.(map[string]any)
	if !ok || doc["type"] != "doc" {
		return []Problem{{Code: NotADocument}}
	}
	c := &checker{ids: map[string]bool{}}
	if spec != nil {
		c.custom = spec.custom
	}
	c.members(doc, "", "type", "attrs", "content", "marks")
	switch attrs := doc["attrs"].(type) {
	case nil:
	case map[string]any:
		c.members(attrs, "/attrs", "version")
		if version := attrs["version"]; version != nil && version != float64(1) {
			c.report("/attrs/version", UnknownVersion)
		}
	default:
		c.report("/attrs", NotADocument)
	}
	c.marks(doc["marks"], "/marks", holdsNone)
	c.content(doc["content"], "/content", holdsBlocks, 1, nil)
	return c.problems
}

func (c *checker) report(path, code string) {
	c.problems = append(c.problems, Problem{Path: path, Code: code})
}

func (c *checker) members(node map[string]any, path string, known ...string) {
	for _, name := range sortedNames(node) {
		if node[name] != nil && !slices.Contains(known, name) {
			c.report(pointer(path, name), UnknownAttr)
		}
	}
}

func (c *checker) attrs(value any, path string, rules map[string]attrRule, block bool, kind string) {
	given, ok := value.(map[string]any)
	if !ok && value != nil {
		c.report(path, NotADocument)
		return
	}
	present := func(name string) bool { return given[name] != nil }
	names := make([]string, 0, len(given))
	for name, v := range given {
		if v != nil {
			names = append(names, name)
		}
	}
	for name, rule := range rules {
		if !present(name) && (rule.required || kind == "image" && name == "src") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		at := pointer(path, name)
		if kind == "image" && name == "src" && present("src") == present("attachment") {
			c.report(at, BadAttr)
			continue
		}
		rule, known := rules[name]
		if block && name == "id" {
			rule, known = idRule, true
		}
		if !present(name) {
			if rule.required {
				c.report(at, BadAttr)
			}
			continue
		}
		if !known {
			c.report(at, UnknownAttr)
			continue
		}
		if code := rule.check(given[name]); code != "" {
			c.report(at, code)
			continue
		}
		if block && name == "id" {
			id := given[name].(string)
			if c.ids[id] {
				c.report(at, DuplicateID)
			}
			c.ids[id] = true
		}
	}
}

func (c *checker) marks(value any, path string, place holds) {
	if value == nil {
		return
	}
	marks, ok := value.([]any)
	if !ok {
		c.report(path, NotADocument)
		return
	}
	seen := map[string]bool{}
	for i, value := range marks {
		at := fmt.Sprintf("%s/%d", path, i)
		mark, _ := value.(map[string]any)
		kind, ok := mark["type"].(string)
		if !ok {
			c.report(at, NotADocument)
			continue
		}
		rules, known := markRules[kind]
		if !known {
			c.report(at, UnknownMark)
			continue
		}
		if place == holdsNone || place == holdsCode && kind != "comment" {
			c.report(at, WrongPlace)
			continue
		}
		name := kind
		if kind == "comment" {
			attrs, _ := mark["attrs"].(map[string]any)
			thread, _ := attrs["thread"].(string)
			name = "comment:" + thread
		}
		if seen[name] {
			c.report(at, DuplicateMark)
		}
		seen[name] = true
		c.members(mark, at, "type", "attrs")
		c.attrs(mark["attrs"], at+"/attrs", rules, false, kind)
	}
}

// tableShape is a table as its children are read: what its rows are held
// to, and whether one of them has been.
type tableShape struct {
	columns int
	bad     bool
	rows    bool
}

// table is the shape of a table, and its problem: it is empty, or has
// columns, no more than it may, and rows (#1348).
func (c *checker) table(content any, path string) *tableShape {
	children, _ := content.([]any)
	shape, rows := &tableShape{}, 0
	for _, child := range children {
		child, _ := child.(map[string]any)
		switch child["type"] {
		case "tableColumn":
			shape.columns++
		case "tableRow":
			rows++
		}
	}
	if len(children) > 0 && (shape.columns == 0 || shape.columns > MaxColumns || rows == 0) {
		c.report(path, BadTable)
		shape.bad = true
	}
	return shape
}

// content checks a node's children. table is the shape of the node when it
// is a table, else nil.
func (c *checker) content(value any, path string, place holds, depth int, table *tableShape) {
	if value == nil {
		return
	}
	nodes, ok := value.([]any)
	if !ok {
		c.report(path, NotADocument)
		return
	}
	for i, node := range nodes {
		if c.full {
			return
		}
		c.node(node, fmt.Sprintf("%s/%d", path, i), place, depth, table)
	}
}

func (c *checker) node(value any, path string, place holds, depth int, table *tableShape) {
	c.nodes++
	if c.nodes > MaxNodes {
		c.report(path, TooLarge)
		c.full = true
		return
	}
	node, _ := value.(map[string]any)
	kind, ok := node["type"].(string)
	if !ok {
		c.report(path, NotADocument)
		return
	}
	rule, inline := inlineRules[kind]
	known := inline
	if !known {
		rule, known = blockRules[kind]
	}
	if !known {
		rule, known = c.custom[kind]
	}
	if !known {
		c.report(path, UnknownType)
		return
	}
	if !inline && depth > MaxDepth {
		c.report(path, TooDeep)
		return
	}
	part, isPart := partOf[kind]
	var allowed bool
	switch place {
	case holdsNone:
	case holdsBlocks:
		allowed = !inline && !isPart
	case holdsInline:
		allowed = inline
	case holdsCode:
		allowed = kind == "text"
	default:
		allowed = isPart && part == place && (kind != "tableColumn" || !table.rows)
	}
	if !allowed {
		c.report(path, WrongPlace)
	}
	// What a node that holds nothing holds is not read further, so nesting
	// that no rule about depth counts goes no deeper than one.
	if place == holdsNone {
		return
	}
	if table != nil && kind == "tableRow" {
		table.rows = true
		if cells, _ := node["content"].([]any); !table.bad && len(cells) != table.columns {
			c.report(path, BadTable)
		}
	}
	var shape *tableShape
	if kind == "table" {
		shape = c.table(node["content"], path)
	}
	if kind == "text" {
		c.members(node, path, "type", "attrs", "content", "marks", "text")
		switch text, ok := node["text"].(string); {
		case !ok, !storable(text):
			c.report(path+"/text", NotADocument)
		case text == "":
			c.report(path+"/text", EmptyText)
		}
	} else {
		c.members(node, path, "type", "attrs", "content", "marks")
	}
	c.attrs(node["attrs"], path+"/attrs", rule.attrs, !inline, kind)
	marks := holdsNone
	if inline {
		marks = holdsInline
		if place == holdsCode {
			marks = holdsCode
		}
	} else {
		depth++
	}
	c.marks(node["marks"], path+"/marks", marks)
	c.content(node["content"], path+"/content", rule.content, depth, shape)
}

func pointer(path, name string) string {
	return path + "/" + strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

func sortedNames(node map[string]any) []string {
	names := make([]string, 0, len(node))
	for name := range node {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
