package sqlutil

import (
	"fmt"
	"strconv"
	"strings"
)

// fillQueryMarks replaces only the requested directive, preserving escaped
// percent signs and the directives a later formatting pass will fill.
func fillQueryMarks(text string, directive byte, fill func(int) string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '%' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		if text[i+1] == '%' {
			b.WriteString("%%")
			i++
			continue
		}
		if text[i+1] == directive && i+2 < len(text) && text[i+2] == '{' {
			if end := strings.IndexByte(text[i+3:], '}'); end >= 0 {
				if n, err := strconv.Atoi(text[i+3 : i+3+end]); err == nil {
					b.WriteString(strings.ReplaceAll(fill(n), "%", "%%"))
					i += 3 + end
					continue
				}
			}
		}
		b.WriteByte(text[i])
	}
	return b.String()
}

// scanQueryMark reads the parenthesized alias after :audience or :tenant.
// Without parentheses the name is an ordinary bound parameter.
func scanQueryMark(sql string, i int, mark string) (alias string, end int, ok bool, err error) {
	j := i
	for j < len(sql) && (sql[j] == ' ' || sql[j] == '\t') {
		j++
	}
	if j >= len(sql) || sql[j] != '(' {
		return "", i, false, nil
	}
	j++
	for j < len(sql) && isQuerySpace(sql[j]) {
		j++
	}
	switch {
	case j < len(sql) && sql[j] == '"':
		k := j + 1
		var name strings.Builder
		for ; k < len(sql); k++ {
			if sql[k] == '"' {
				if k+1 < len(sql) && sql[k+1] == '"' {
					name.WriteByte('"')
					k++
					continue
				}
				break
			}
			name.WriteByte(sql[k])
		}
		if k >= len(sql) {
			return "", i, true, fmt.Errorf("the :%s mark at byte %d has an unclosed quoted alias", mark, i-len(mark)-1)
		}
		alias, j = name.String(), k+1
	case j < len(sql) && isQueryIdentStart(sql[j]):
		k := j
		for k < len(sql) && isSQLIdentByte(sql[k]) {
			k++
		}
		alias, j = strings.ToLower(sql[j:k]), k
	}
	for j < len(sql) && isQuerySpace(sql[j]) {
		j++
	}
	if alias == "" || j >= len(sql) || sql[j] != ')' {
		table := "an @audience"
		if mark == "tenant" {
			table = "a @tenantScoped"
		}
		return "", i, true, fmt.Errorf("the :%s mark at byte %d names no alias; write :%s(d) for the alias d of %s table the query reads", mark, i-len(mark)-1, mark, table)
	}
	return alias, j + 1, true, nil
}
