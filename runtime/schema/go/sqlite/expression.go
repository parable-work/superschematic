package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/parable-work/superschematic/runtime/schema/go/ormutil"
)

// upsertManyExpr runs UpsertMany on SQLite for a unique key over an
// expression: it evaluates the batch's expression keys with ordinality, checks
// for duplicate colliding keys, reads existing rows before the upsert, returns
// the evaluated expression key beside each upserted row, and reads unchanged
// rows by ordinality (D105).
func (t *Table) upsertManyExpr(ctx context.Context, q Querier, records []*Row, key UniqueKey, on string, set []int, batch int, onlyIfChanged bool, stamped func(sets []string, args []any) ([]string, []any, error)) ([]*Upserted, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, true)
	if err != nil {
		return nil, err
	}
	live := ""
	if t.SoftDelete {
		live = t.Statements.LiveCondition
	}
	extractKeyValues := func(row manyRow) ([]any, bool) {
		vals := make([]any, 0, len(key.Columns))
		for _, col := range key.Columns {
			found := false
			for j, c := range row.columns {
				if strings.Trim(c, `"`) == strings.Trim(col, `"`) {
					vals, found = append(vals, row.values[j]), true
					break
				}
			}
			if !found {
				return nil, false
			}
		}
		return vals, true
	}
	exprTuples := func(cellList [][]any) (string, []any) {
		tuples := make([]string, len(cellList))
		var args []any
		for ord, cells := range cellList {
			parts := make([]string, 0, len(cells)+1)
			parts = append(parts, fmt.Sprintf("%d", ord))
			for _, cell := range cells {
				args = append(args, cell)
				parts = append(parts, fmt.Sprintf("?%d", len(args)))
			}
			tuples[ord] = "(" + strings.Join(parts, ", ") + ")"
		}
		return strings.Join(tuples, ", "), args
	}
	readExprRows := func(cellList [][]any) ([]*Row, error) {
		out := make([]*Row, len(cellList))
		if len(cellList) == 0 {
			return out, nil
		}
		tuples, args := exprTuples(cellList)
		exprQuery := fmt.Sprintf(key.RowsSQL, tuples)
		if hasTenant {
			args = append(args, tenantID)
			exprQuery += " AND " + fmt.Sprintf(t.Statements.TenantCondition, len(args))
		}
		rows, err := q.QueryContext(ctx, exprQuery, args...)
		if err != nil {
			return nil, Failure(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			cells := make([]any, len(t.Columns))
			targets := make([]any, len(cells)+1)
			for i := range cells {
				targets[i] = &cells[i]
			}
			var ord int
			targets[len(cells)] = &ord
			if err := rows.Scan(targets...); err != nil {
				return nil, Failure(err)
			}
			rec, err := t.recordOf(cells)
			if err != nil {
				return nil, err
			}
			if ord >= 0 && ord < len(out) {
				out[ord] = rec
			}
		}
		if err := rows.Err(); err != nil {
			return nil, Failure(err)
		}
		return out, nil
	}
	out := make([]*Upserted, len(records))
	for start := 0; start < len(records); start += batch {
		chunk := records[start:min(start+batch, len(records))]
		rows := make([]manyRow, len(chunk))
		var keyedIdx []int
		var keyedCells [][]any
		for i, record := range chunk {
			columns, values, err := t.CellsOf(record)
			if err != nil {
				return nil, err
			}
			if hasTenant {
				columns = append([]string{t.Statements.TenantColumn}, columns...)
				values = append([]any{tenantID}, values...)
			}
			rows[i] = manyRow{columns: columns, values: values}
			if kv, ok := extractKeyValues(rows[i]); ok {
				keyedIdx = append(keyedIdx, i)
				keyedCells = append(keyedCells, kv)
			}
		}
		evalKeys := make([]*string, len(chunk))
		if len(keyedCells) > 0 {
			tuples, args := exprTuples(keyedCells)
			evalRows, err := q.QueryContext(ctx, fmt.Sprintf(key.EvalSQL, tuples), args...)
			if err != nil {
				return nil, Failure(err)
			}
			for evalRows.Next() {
				var ord int
				var text sql.NullString
				if err := evalRows.Scan(&ord, &text); err != nil {
					_ = evalRows.Close()
					return nil, Failure(err)
				}
				if ord >= 0 && ord < len(keyedIdx) && text.Valid {
					v := text.String
					evalKeys[keyedIdx[ord]] = &v
				}
			}
			if err := evalRows.Err(); err != nil {
				_ = evalRows.Close()
				return nil, Failure(err)
			}
			_ = evalRows.Close()
		}
		seen := map[string]int{}
		var activeIdx []int
		var activeCells [][]any
		for ord, i := range keyedIdx {
			if evalKeys[i] == nil {
				continue
			}
			text := *evalKeys[i]
			if first, dup := seen[text]; dup {
				return nil, &pgconn.PgError{Severity: "ERROR", Code: "21000", Message: fmt.Sprintf("orm: UpsertMany of %s: inputs %d and %d of one statement hold one %s, and an upsert changes a row once", t.TypeName, start+first, start+i, on)}
			}
			seen[text] = i
			activeIdx = append(activeIdx, i)
			activeCells = append(activeCells, keyedCells[ord])
		}
		beforeRecs, err := readExprRows(activeCells)
		if err != nil {
			return nil, err
		}
		existed := make([]bool, len(chunk))
		for ord, i := range activeIdx {
			if beforeRecs[ord] != nil {
				existed[i] = true
			}
		}
		var order []string
		groups := map[string][]int{}
		for i, row := range rows {
			name := strings.Join(row.columns, ",")
			if _, held := groups[name]; !held {
				order = append(order, name)
			}
			groups[name] = append(groups[name], i)
		}
		for _, name := range order {
			members := groups[name]
			var args []any
			tuples := make([]string, len(members))
			for n, i := range members {
				placeholders := make([]string, len(rows[i].values))
				for j, value := range rows[i].values {
					args = append(args, value)
					placeholders[j] = fmt.Sprintf("?%d", len(args))
				}
				tuples[n] = "(" + strings.Join(placeholders, ", ") + ")"
			}
			var sets, current, next []string
			for _, column := range set {
				c := &t.Columns[column]
				sets = append(sets, fmt.Sprintf(t.Engine.SetExcluded, c.Quoted, c.Quoted))
				current = append(current, t.Quoted+"."+c.Quoted)
				next = append(next, fmt.Sprintf(t.Engine.Excluded, c.Quoted))
			}
			where := ormutil.UpsertWhere(live, nil, nil, true)
			if len(sets) == 0 {
				sets = []string{key.Keep}
			} else {
				if sets, args, err = stamped(sets, args); err != nil {
					return nil, err
				}
				where = ormutil.UpsertWhere(live, current, next, onlyIfChanged)
			}
			query := fmt.Sprintf(t.Statements.Upsert, strings.Join(rows[members[0]].columns, ", "), strings.Join(tuples, ", "), key.Conflict, strings.Join(sets, ", "), where) + ", CAST((" + key.ExprSQL + ") AS TEXT) AS _upsert_key"
			qrows, err := q.QueryContext(ctx, query, args...)
			if err != nil {
				err = Failure(err)
				for _, i := range members {
					err = t.reference(ctx, q, err, rows[i].columns, rows[i].values, nil)
				}
				return nil, err
			}
			waiting := map[string]int{}
			var unkeyed []int
			for _, i := range members {
				if evalKeys[i] == nil {
					unkeyed = append(unkeyed, i)
				} else {
					waiting[*evalKeys[i]] = i
				}
			}
			for qrows.Next() {
				cells := make([]any, len(t.Columns))
				targets := make([]any, len(cells)+1)
				for i := range cells {
					targets[i] = &cells[i]
				}
				var exprKey sql.NullString
				targets[len(cells)] = &exprKey
				if err := qrows.Scan(targets...); err != nil {
					_ = qrows.Close()
					return nil, Failure(err)
				}
				rec, err := t.recordOf(cells)
				if err != nil {
					_ = qrows.Close()
					return nil, err
				}
				i, held := -1, false
				if exprKey.Valid {
					i, held = waiting[exprKey.String]
				}
				if held {
					delete(waiting, exprKey.String)
				} else if len(unkeyed) > 0 {
					i, unkeyed = unkeyed[0], unkeyed[1:]
				} else {
					_ = qrows.Close()
					return nil, fmt.Errorf("orm: UpsertMany of %s wrote a row whose %s no input holds", t.TypeName, on)
				}
				status := ormutil.UpsertUnchanged
				switch {
				case !existed[i]:
					status = ormutil.UpsertInserted
				case len(set) > 0:
					status = ormutil.UpsertUpdated
				}
				out[start+i] = &Upserted{Record: rec, Status: status}
			}
			if err := qrows.Err(); err != nil {
				_ = qrows.Close()
				return nil, Failure(err)
			}
			_ = qrows.Close()
		}
		var left []int
		for i := range chunk {
			if out[start+i] == nil {
				left = append(left, i)
			}
		}
		if len(left) == 0 {
			continue
		}
		if !onlyIfChanged && len(set) > 0 {
			return nil, t.Engine.ErrNotFound
		}
		leftCells := make([][]any, len(left))
		for n, i := range left {
			kv, ok := extractKeyValues(rows[i])
			if !ok {
				return nil, fmt.Errorf("no %s row holds the key: %w", t.TypeName, t.Engine.ErrNotFound)
			}
			leftCells[n] = kv
		}
		afterRecs, err := readExprRows(leftCells)
		if err != nil {
			return nil, err
		}
		for n, i := range left {
			rec := afterRecs[n]
			if rec == nil || (t.SoftDelete && !IsNull(rec.Members["deletedAt"])) {
				return nil, fmt.Errorf("no %s row holds the key: %w", t.TypeName, t.Engine.ErrNotFound)
			}
			out[start+i] = &Upserted{Record: rec, Status: ormutil.UpsertUnchanged}
		}
	}
	return out, nil
}

// renumber is a clause whose parameters ?n are each numbered by
// after more.
func renumber(clause string, by int) string {
	if by == 0 {
		return clause
	}
	var out strings.Builder
	for i := 0; i < len(clause); i++ {
		if clause[i] != '?' {
			out.WriteByte(clause[i])
			continue
		}
		j := i + 1
		for j < len(clause) && clause[j] >= '0' && clause[j] <= '9' {
			j++
		}
		if j == i+1 {
			out.WriteByte('?')
			continue
		}
		n, _ := strconv.Atoi(clause[i+1 : j])
		out.WriteString("?" + strconv.Itoa(n+by))
		i = j - 1
	}
	return out.String()
}
