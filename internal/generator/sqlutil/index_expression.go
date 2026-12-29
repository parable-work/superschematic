package sqlutil

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// The expression of an index's key (ir.IndexKey.Expression) is SQL, in a
// grammar the build reads as a whole:
//
//	expression = value { ( "||" | "->" | "->>" ) value }
//	value      = column | 'text' | number | TRUE | FALSE
//	           | function "(" [ expression { "," expression } ] ")"
//	           | CAST "(" expression AS text ")"
//	           | "(" expression ")"
//
// So the build knows every column that the expression reads, and the text
// says the same on Postgres and on SQLite. A name is unquoted, in ASCII, and
// has no dot. Anything else belongs in @rawSql, which names its databases.

// IndexExpression is what the build knows of an expression.
type IndexExpression struct {
	// Columns are the columns it reads, each once, in the order they come,
	// in lower case, as Postgres reads a name with no quotes.
	Columns []string

	// Calls are the functions it calls, in the order they come.
	Calls []IndexCall

	// Alone reports that the expression is one column and nothing else but
	// parentheses.
	Alone bool
}

// IndexCall is a call of a function: its name, in lower case, and the number
// of its arguments.
type IndexCall struct {
	Name string
	Args int
}

// expressionDepth is how deep parentheses may nest.
const expressionDepth = 32

// ParseIndexExpression reads the expression of an index's key. Its error says
// what the text holds that no such expression may, in words that follow
// "expression ".
func ParseIndexExpression(text string) (*IndexExpression, error) {
	p, err := parseIndexExpression(text)
	if err != nil {
		return nil, err
	}
	return p.out, nil
}

func parseIndexExpression(text string) (*indexParser, error) {
	tokens, err := indexTokens(text)
	if err != nil {
		return nil, err
	}
	p := &indexParser{tokens: tokens, out: &IndexExpression{}}
	alone, err := p.expression(0)
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokenEnd {
		return nil, fmt.Errorf("holds %s at character %d, where it should end or go on with ||, -> or ->>", t.name(), t.at)
	}
	p.out.Alone = alone
	return p, nil
}

// RenameInIndexExpression is the expression with each column it reads renamed
// by rename, as the database renames it when the column is. An expression the
// build does not read, such as one that a model of an earlier version holds,
// stays as it is.
func RenameInIndexExpression(text string, rename func(column string) string) string {
	if text == "" {
		return ""
	}
	p, err := parseIndexExpression(text)
	if err != nil {
		return text
	}
	var out strings.Builder
	at := 0
	for _, t := range p.reads {
		column := strings.ToLower(t.text)
		if to := rename(column); to != column {
			out.WriteString(text[at:t.start] + to)
			at = t.start + len(t.text)
		}
	}
	out.WriteString(text[at:])
	return out.String()
}

// ExpressionKeyInstead says how the option expression that an index had
// (D83) is written as a key, for an index over fields: the same index. data
// writes the key as JSON does.
func ExpressionKeyInstead(fields []string, expression string, data bool) string {
	parsed, err := ParseIndexExpression(expression)
	switch {
	case err != nil:
		return fmt.Sprintf("an expression is one of the index's keys, and %q can be none: it %s; write the index with @rawSql", expression, err)
	case parsed.Alone && len(fields) == 1 && codegen.ToSnakeCase(fields[0]) == parsed.Columns[0]:
		return fmt.Sprintf("%q is only a column, which the key %q says already; leave the expression out", expression, fields[0])
	case parsed.Alone:
		return fmt.Sprintf("%q is only a column; write the field it belongs to as the index's key, and leave the expression out", expression)
	case len(parsed.Columns) == 0:
		// The option needed a field all the same, which named the index.
		fields = []string{}
	}
	key := ir.IndexKey{Fields: fields, Expression: strings.TrimSpace(expression)}
	written := key.String()
	if data {
		encoded, err := key.MarshalJSON()
		if err != nil {
			return "an expression is one of the index's keys"
		}
		written = string(encoded)
	}
	return fmt.Sprintf("an expression is one of the index's keys, so write its keys as [%s], which makes the same index", written)
}

type indexTokenKind int

const (
	tokenEnd indexTokenKind = iota
	tokenName
	tokenText
	tokenNumber
	tokenOperator
	tokenPunct
)

type indexToken struct {
	kind  indexTokenKind
	text  string
	at    int // The character it starts at, from 1.
	start int // The byte it starts at, from 0.
}

func (t indexToken) name() string {
	if t.kind == tokenEnd {
		return "its end"
	}
	return t.text
}

func (t indexToken) is(punct string) bool { return t.kind == tokenPunct && t.text == punct }

func (t indexToken) word(word string) bool {
	return t.kind == tokenName && strings.EqualFold(t.text, word)
}

// indexTokens splits an expression into its tokens, and refuses every other
// character.
func indexTokens(text string) ([]indexToken, error) {
	var tokens []indexToken
	isDigit := func(i int) bool { return i < len(text) && text[i] >= '0' && text[i] <= '9' }
	isLetter := func(i int) bool {
		return i < len(text) && (text[i] >= 'a' && text[i] <= 'z' || text[i] >= 'A' && text[i] <= 'Z' || text[i] == '_')
	}
	for i := 0; i < len(text); {
		start := i
		rest := text[i:]
		at := len([]rune(text[:i])) + 1
		add := func(kind indexTokenKind, length int) {
			i = start + length
			tokens = append(tokens, indexToken{kind: kind, text: text[start:i], at: at, start: start})
		}
		refuse := func(what, instead string) error {
			return fmt.Errorf("holds %s at character %d; %s", what, at, instead)
		}
		switch c := text[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case isLetter(i):
			for isLetter(i) || isDigit(i) {
				i++
			}
			add(tokenName, i-start)
			if i < len(text) && text[i] == '.' {
				return nil, refuse("a name with a dot", "a column stands there by its name alone, and so does a function")
			}
		case isDigit(i) || c == '-' && isDigit(i+1):
			if c == '-' {
				i++
			}
			if text[i] == '0' {
				i++
			} else {
				for isDigit(i) {
					i++
				}
			}
			if i < len(text) && text[i] == '.' && isDigit(i+1) {
				for i++; isDigit(i); i++ {
				}
			}
			if isDigit(i) || isLetter(i) || i < len(text) && text[i] == '.' {
				return nil, refuse("a number in another form", "write it as 12, -3 or 0.5")
			}
			add(tokenNumber, i-start)
		case c == '\'':
			for i++; ; i++ {
				end := strings.IndexByte(text[i:], '\'')
				if end < 0 {
					return nil, refuse("a text with no end", "a text ends with a single quote, and a quote in it is written twice")
				}
				i += end + 1
				if i >= len(text) || text[i] != '\'' {
					break
				}
			}
			if strings.IndexByte(text[start:i], 0) >= 0 {
				return nil, refuse("a text with the character 0", "no database stores it in a text")
			}
			add(tokenText, i-start)
		case strings.HasPrefix(rest, "->>"):
			add(tokenOperator, 3)
		case strings.HasPrefix(rest, "->"), strings.HasPrefix(rest, "||"):
			add(tokenOperator, 2)
		case c == '(' || c == ')' || c == ',':
			add(tokenPunct, 1)
		case strings.HasPrefix(rest, "::"):
			return nil, refuse("::", "a cast is written CAST(value AS text), and is to text alone")
		case strings.HasPrefix(rest, "--"), strings.HasPrefix(rest, "/*"):
			return nil, refuse("a comment", "write it beside the class")
		case c == '"' || c == '`' || c == '[' || c == ']':
			return nil, refuse(string(c), "a name is written with no quotes, and an array is none of an expression's values")
		case c == ';':
			return nil, refuse(";", "it is one expression")
		default:
			return nil, refuse(string([]rune(rest)[0]), "its operators are ||, -> and ->>")
		}
	}
	return append(tokens, indexToken{kind: tokenEnd, at: len([]rune(text)) + 1, start: len(text)}), nil
}

type indexParser struct {
	tokens []indexToken
	out    *IndexExpression
	reads  []indexToken // Each name that is a column's, in order.
}

func (p *indexParser) peek() indexToken { return p.tokens[0] }

func (p *indexParser) take() indexToken {
	t := p.tokens[0]
	if t.kind != tokenEnd {
		p.tokens = p.tokens[1:]
	}
	return t
}

func (p *indexParser) expect(punct, after string) error {
	if t := p.take(); !t.is(punct) {
		return fmt.Errorf("holds %s at character %d, where %s has %s", t.name(), t.at, after, punct)
	}
	return nil
}

// expression reads values joined by operators. alone reports that it is one
// column.
func (p *indexParser) expression(depth int) (alone bool, err error) {
	if depth > expressionDepth {
		return false, fmt.Errorf("nests parentheses more than %d deep", expressionDepth)
	}
	alone, err = p.value(depth)
	for err == nil && p.peek().kind == tokenOperator {
		p.take()
		alone = false
		_, err = p.value(depth)
	}
	return alone, err
}

func (p *indexParser) value(depth int) (alone bool, err error) {
	t := p.take()
	switch {
	case t.kind == tokenText, t.kind == tokenNumber:
		return false, nil
	case t.is("("):
		alone, err := p.expression(depth + 1)
		if err != nil {
			return false, err
		}
		return alone, p.expect(")", "a value in parentheses")
	case t.word("cast") && p.peek().is("("):
		p.take()
		if _, err := p.expression(depth + 1); err != nil {
			return false, err
		}
		if as := p.take(); !as.word("as") {
			return false, fmt.Errorf("holds %s at character %d, where CAST has AS text", as.name(), as.at)
		}
		if to := p.take(); !to.word("text") {
			return false, fmt.Errorf("holds a cast to %s at character %d; a cast is to text alone, since the databases differ in the other types", to.name(), to.at)
		}
		return false, p.expect(")", "CAST")
	case t.kind == tokenName && p.peek().is("("):
		return false, p.call(t, depth)
	case t.word("true"), t.word("false"):
		return false, nil
	case t.kind == tokenName:
		p.reads = append(p.reads, t)
		if column := strings.ToLower(t.text); !slices.Contains(p.out.Columns, column) {
			p.out.Columns = append(p.out.Columns, column)
		}
		return true, nil
	}
	return false, fmt.Errorf("holds %s at character %d, where a value should stand: a column, a text, a number, TRUE, FALSE, a function's call, CAST(value AS text) or a value in parentheses", t.name(), t.at)
}

// call reads the arguments of the function that name names.
func (p *indexParser) call(name indexToken, depth int) error {
	p.take()
	at := len(p.out.Calls)
	p.out.Calls = append(p.out.Calls, IndexCall{Name: strings.ToLower(name.text)})
	if p.peek().is(")") {
		p.take()
		return nil
	}
	for {
		if _, err := p.expression(depth + 1); err != nil {
			return err
		}
		p.out.Calls[at].Args++
		switch t := p.take(); {
		case t.is(")"):
			return nil
		case !t.is(","):
			return fmt.Errorf("holds %s at character %d, where %s has a comma or its end", t.name(), t.at, name.text)
		}
	}
}

// postgresExpressionWords are the words Postgres reads as something else
// where an expression names a column without quotes: its reserved words
// (pg_get_keywords, categories R and T).
var postgresExpressionWords = wordSet(`all analyse analyze and any array as asc asymmetric authorization binary both
	case cast check collate collation column concurrently constraint create cross current_catalog current_date
	current_role current_schema current_time current_timestamp current_user default deferrable desc distinct do
	else end except false fetch for foreign freeze from full grant group having ilike in initially inner intersect
	into is isnull join lateral leading left like limit localtime localtimestamp natural not notnull null offset on
	only or order outer overlaps placing primary references returning right select session_user similar some
	symmetric system_user table tablesample then to trailing true union unique user using variadic verbose when
	where window with`)

// sqliteExpressionWords are SQLite's.
var sqliteExpressionWords = wordSet(`add all alter and as autoincrement between case cast check collate commit
	constraint create current_date current_time current_timestamp default deferrable delete distinct drop else escape
	except exists false foreign from group having in index insert intersect into is isnull join limit not nothing
	notnull null on or order primary raise references returning select set table then to transaction true union unique
	update using values when where`)

func wordSet(words string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(words) {
		out[word] = true
	}
	return out
}

// PlainInExpression reports whether an expression can name column, a column's
// name in the database, on Postgres: a name in lower case that is no word
// Postgres reads as something else.
func PlainInExpression(column string) bool {
	return nameIdentifier.MatchString(column) && column == strings.ToLower(column) && !postgresExpressionWords[column]
}

// sqliteFunctions are the functions of SQLite's own that give the same answer
// for the same arguments whatever else holds, and the fewest and the most
// arguments each takes, -1 for no limit: what SQLite indexes. Left out are the
// functions of the time and of chance, those of the connection's state, like,
// which a pragma changes, those that only some builds have, such as the
// mathematical ones, and an aggregate, which min and max of one argument are.
var sqliteFunctions = map[string][2]int{
	"abs": {1, 1}, "char": {1, -1}, "coalesce": {2, -1}, "concat": {1, -1}, "concat_ws": {2, -1}, "format": {1, -1},
	"glob": {2, 2}, "hex": {1, 1}, "ifnull": {2, 2}, "iif": {3, 3}, "instr": {2, 2}, "length": {1, 1}, "lower": {1, 1},
	"ltrim": {1, 2}, "max": {2, -1}, "min": {2, -1}, "nullif": {2, 2}, "octet_length": {1, 1}, "printf": {1, -1},
	"quote": {1, 1}, "replace": {3, 3}, "round": {1, 2}, "rtrim": {1, 2}, "sign": {1, 1}, "substr": {2, 3},
	"substring": {2, 3}, "trim": {1, 2}, "typeof": {1, 1}, "unhex": {1, 2}, "unicode": {1, 1}, "upper": {1, 1}, "zeroblob": {1, 1},
	"json": {1, 1}, "json_array": {0, -1}, "json_array_length": {1, 2}, "json_extract": {2, -1}, "json_insert": {3, -1},
	"json_object": {0, -1}, "json_patch": {2, 2}, "json_quote": {1, 1}, "json_remove": {1, -1}, "json_replace": {3, -1},
	"json_set": {3, -1}, "json_type": {1, 2}, "json_valid": {1, 2},
}

// SQLiteRefusal says why SQLite takes no index over the expression, in words
// that follow "expression ", or "" when it does.
func (e *IndexExpression) SQLiteRefusal() string {
	for _, call := range e.Calls {
		args, known := sqliteFunctions[call.Name]
		switch {
		case !known:
			return fmt.Sprintf("calls %s, which is none of SQLite's own functions that always give the same answer", call.Name)
		case call.Args < args[0] || args[1] >= 0 && call.Args > args[1]:
			return fmt.Sprintf("calls %s with %d arguments, which SQLite's takes no index over", call.Name, call.Args)
		}
	}
	for _, column := range e.Columns {
		if sqliteExpressionWords[column] {
			return fmt.Sprintf("names the column %s, a word SQLite reads as something else; give the column another name with @column", column)
		}
	}
	return ""
}
