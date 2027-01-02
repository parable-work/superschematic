package tenantsql

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Options describes the dialect of the generated statements.
type Options struct {
	// Placeholder formats the one-based parameter number.
	Placeholder string
	// EndKeywords follow the predicate (e.g. " ORDER BY " or " FOR UPDATE").
	EndKeywords []string
}

// Rewrite stamps a tenant INSERT or scopes each tenant table in a read,
// write or check. It accepts the SQL forms produced by the rules adapter.
// A statement resolves its tenant at most once, only if it needs one.
func Rewrite(ctx context.Context, text string, values []any, tables map[string]bool, resolve TenantResolver, opts Options) (string, []any, error) {
	s := statement{
		text: text, upper: upperSQL(text), values: slices.Clone(values), tables: tables, opts: opts,
		resolve: func() (string, bool, bool, error) { return resolve(ctx) },
	}
	trimmed := strings.TrimLeftFunc(s.upper, unicode.IsSpace)
	start := len(text) - len(trimmed)
	var err error
	switch {
	case strings.HasPrefix(trimmed, "INSERT INTO "):
		err = s.insert(start + len("INSERT INTO "))
	case strings.HasPrefix(trimmed, "UPDATE "):
		err = s.change(start + len("UPDATE "))
	case strings.HasPrefix(trimmed, "DELETE FROM "):
		err = s.change(start + len("DELETE FROM "))
	default:
		err = s.read(0)
	}
	if err != nil {
		return "", nil, err
	}
	return s.render(), s.values, nil
}

// Fold only SQL keywords' ASCII letters. Quoted values and identifiers can
// contain Unicode whose uppercase spelling has a different byte length.
func upperSQL(text string) string {
	b := []byte(text)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

type statement struct {
	text, upper string
	values      []any
	tables      map[string]bool
	opts        Options
	resolve     func() (string, bool, bool, error)
	tenant      string
	edits       []insertion
}

type insertion struct {
	pos  int
	text string
}

// Queue edits at original byte offsets. The order of binds (write, joins,
// FROM clauses) need not match their positions in the statement.
func (s *statement) render() string {
	if len(s.edits) == 0 {
		return s.text
	}
	slices.SortStableFunc(s.edits, func(a, b insertion) int { return cmp.Compare(a.pos, b.pos) })
	var b strings.Builder
	b.Grow(len(s.text))
	prev := 0
	for _, edit := range s.edits {
		b.WriteString(s.text[prev:edit.pos])
		b.WriteString(edit.text)
		prev = edit.pos
	}
	b.WriteString(s.text[prev:])
	return b.String()
}

// A system bypass may read or change existing rows without a tenant. It
// cannot supply a missing tenant column for a new row.
func (s *statement) bind(forInsert bool) (string, error) {
	if s.resolve != nil {
		id, ok, bypass, err := s.resolve()
		s.resolve = nil
		switch {
		case ok && id != "":
			s.tenant = id
		case !forInsert && bypass:
			return "", nil
		case err != nil:
			return "", err
		default:
			return "", fmt.Errorf("rules: tenant context is required")
		}
	}
	if s.tenant == "" {
		return "", nil
	}
	s.values = append(s.values, s.tenant)
	return fmt.Sprintf(s.opts.Placeholder, len(s.values)), nil
}

func readQuotedIdent(s string, pos int) (name string, end int, ok bool) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	if pos >= len(s) || s[pos] != '"' {
		return "", pos, false
	}
	var b strings.Builder
	i := pos + 1
	for i < len(s) {
		if s[i] == '"' {
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i += 2
				continue
			}
			return b.String(), i + 1, true
		}
		b.WriteByte(s[i])
		i++
	}
	return "", pos, false
}

func readPlainIdent(s string, pos int) (name string, end int, ok bool) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	start := pos
	for pos < len(s) && ((s[pos] >= 'a' && s[pos] <= 'z') || (s[pos] >= 'A' && s[pos] <= 'Z') || (s[pos] >= '0' && s[pos] <= '9') || s[pos] == '_') {
		pos++
	}
	if pos == start {
		return "", start, false
	}
	return s[start:pos], pos, true
}

// find locates an uppercase keyword outside single- and double-quoted
// spans. Pairs of escaped quotes keep the scanner in the same span.
func (s *statement) find(keyword string, start int) int {
	for i := start; i <= len(s.upper)-len(keyword); i++ {
		switch s.upper[i] {
		case '\'', '"':
			i = s.skipQuote(i)
		default:
			if strings.HasPrefix(s.upper[i:], keyword) {
				return i
			}
		}
	}
	return -1
}

func (s *statement) skipQuote(pos int) int {
	end := strings.IndexByte(s.upper[pos+1:], s.upper[pos])
	if end < 0 {
		return len(s.upper)
	}
	return pos + 1 + end
}

func (s *statement) insert(start int) error {
	table, afterTable, ok := readQuotedIdent(s.text, start)
	if !ok || !s.tables[table] {
		return nil
	}
	open := strings.IndexByte(s.text[afterTable:], '(')
	if open < 0 {
		return nil
	}
	open += afterTable
	closeAt := strings.IndexByte(s.text[open:], ')')
	if closeAt < 0 {
		return nil
	}
	closeAt += open
	if !strings.Contains(s.text[open+1:closeAt], `"tenant_id"`) {
		p, err := s.bind(true)
		if err != nil {
			return err
		}
		val := s.find(" VALUES (", closeAt)
		if val < 0 {
			return fmt.Errorf("rules: unexpected INSERT form for tenant table %q", table)
		}
		s.edits = append(s.edits, insertion{open + 1, `"tenant_id", `}, insertion{val + len(" VALUES ("), p + ", "})
	}
	if conflict := s.find(" ON CONFLICT (", closeAt); conflict >= 0 {
		at := conflict + len(" ON CONFLICT (")
		if end := strings.IndexByte(s.text[at:], ')'); end >= 0 && !strings.Contains(s.text[at:at+end], `"tenant_id"`) {
			s.edits = append(s.edits, insertion{at, `"tenant_id", `})
		}
	}
	return nil
}

func (s *statement) change(start int) error {
	table, end, ok := readQuotedIdent(s.text, start)
	if !ok {
		return nil
	}
	if s.tables[table] {
		p, err := s.bind(false)
		if err != nil {
			return err
		}
		if p != "" {
			s.where(end, `"tenant_id" = `+p)
		}
	}
	return s.read(end)
}

// Keep JOIN predicates on ON, so a LEFT JOIN cannot exclude the base row.
func (s *statement) read(start int) error {
	for _, keyword := range []string{" JOIN ", " FROM "} {
		for pos := start; ; {
			index := s.find(keyword, pos)
			if index < 0 {
				break
			}
			pos = index + len(keyword)
			table, end, ok := readQuotedIdent(s.text, pos)
			if !ok && keyword == " FROM " {
				table, end, ok = readPlainIdent(s.text, pos)
			}
			if !ok || !s.tables[table] {
				continue
			}
			pos = end
			column := `"tenant_id"`
			if strings.HasPrefix(s.upper[pos:], " AS ") {
				if alias, end, ok := readPlainIdent(s.text, pos+len(" AS ")); ok {
					column = alias + `."tenant_id"`
					pos = end
				}
			}
			if keyword == " JOIN " {
				on := s.find(" ON ", pos)
				if on < 0 {
					continue
				}
				pos = on + len(" ON ")
			}
			p, err := s.bind(false)
			if err != nil {
				return err
			}
			if p == "" {
				continue
			}
			cond := column + " = " + p
			if keyword == " JOIN " {
				s.edits = append(s.edits, insertion{pos, cond + " AND "})
			} else {
				s.where(pos, cond)
			}
		}
	}
	return nil
}

// Add the predicate to this clause only. A nested SELECT has its own
// WHERE, ordering, limit and disjunctions, handled when read visits it.
func (s *statement) where(start int, cond string) {
	where, end, depth := -1, len(s.text), 0
	disjunction := false
scan:
	for i := start; i < len(s.upper); i++ {
		switch s.upper[i] {
		case '\'', '"':
			i = s.skipQuote(i)
		case '(':
			depth++
		case ')':
			if depth == 0 {
				end = i
				break scan
			}
			depth--
		case ' ':
			if depth != 0 {
				continue
			}
			rest := s.upper[i:]
			if where < 0 && strings.HasPrefix(rest, " WHERE ") {
				where = i + len(" WHERE ")
			} else if where >= 0 && strings.HasPrefix(rest, " OR ") {
				disjunction = true
			}
			for _, suffix := range s.opts.EndKeywords {
				if strings.HasPrefix(rest, suffix) {
					end = i
					break scan
				}
			}
		}
	}
	switch {
	case where < 0:
		s.edits = append(s.edits, insertion{end, " WHERE " + cond})
	case disjunction:
		s.edits = append(s.edits, insertion{where, cond + " AND ("}, insertion{end, ")"})
	default:
		s.edits = append(s.edits, insertion{where, cond + " AND "})
	}
}
