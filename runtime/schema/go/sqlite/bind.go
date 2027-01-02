package sqlite

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"time"

	scalars "github.com/parable-work/superscalar/go"
)

func (t *Table) InputOf(value any) (*Row, error) {
	if t.Plan != nil && reflect.TypeOf(value) == reflect.PointerTo(t.Plan.typ) && !reflect.ValueOf(value).IsNil() {
		return &Row{Value: value}, nil
	}
	return MembersOf(value)
}

// scalarCells binds a generated scalar row in column order. Fall back to
// the wire form for custom encodings and uncommon values.
func (t *Table) scalarCells(value any) ([]string, []any, error) {
	v := reflect.ValueOf(value).Elem()
	columns := make([]string, 0, len(t.Columns))
	values := make([]any, 0, len(t.Columns))
	complete := true
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.Auto {
			continue
		}
		field, ok := t.Plan.fields[c.Member]
		if !ok {
			complete = false
			break
		}
		f := v.Field(field.index)
		if field.omit && f.IsZero() {
			continue
		}
		if f.Kind() == reflect.Pointer {
			if f.IsNil() {
				continue
			}
			f = f.Elem()
		}
		item := f.Interface()
		if c.Key && c.UUID {
			if id, ok := item.(scalars.IdentityUUID); ok && id.IsZero() {
				continue
			}
		}
		if c.ZeroUnset {
			if at, ok := item.(time.Time); ok && at.IsZero() {
				continue
			}
		}
		cell, ok := bindScalar(item, c)
		if !ok {
			complete = false
			break
		}
		if cell != nil {
			columns = append(columns, c.Quoted)
			values = append(values, cell)
		}
	}
	if complete {
		return columns, values, nil
	}
	record, err := MembersOf(value)
	if err != nil {
		return nil, nil, err
	}
	return t.CellsOf(record)
}

// CellsOf is what record, a row's members, writes to each column a create
// writes, and the columns: every column but those the database fills, and
// those the record leaves unset, which take their defaults.
func (t *Table) CellsOf(row *Row) ([]string, []any, error) {
	if row.Value != nil {
		return t.scalarCells(row.Value)
	}
	record := row.Members
	columns := make([]string, 0, len(t.Columns))
	values := make([]any, 0, len(t.Columns))
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.Auto {
			continue
		}
		raw, set := record[c.Member]
		if c.RelationKey != "" && set && !IsNull(raw) {
			var nested Record
			if err := json.Unmarshal(raw, &nested); err != nil {
				return nil, nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
			}
			raw, set = nested[c.RelationKey]
		}
		if c.EnumDefault != "" && (!set || IsNull(raw) || string(raw) == `""`) {
			raw, set = json.RawMessage(strconv.Quote(c.EnumDefault)), true
		}
		if !set || IsNull(raw) {
			if c.Empty == "" || !c.Required {
				continue
			}
			raw = json.RawMessage(c.Empty)
		}
		if (c.ZeroUnset && zeroTime(raw)) || ((c.Key || c.RelationKey != "") && c.UUID && zeroUUID(raw)) {
			continue
		}
		value, err := CellOf(raw, c)
		if err != nil {
			return nil, nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
		}
		columns = append(columns, c.Quoted)
		values = append(values, value)
		if c.BlindIndex != "" {
			token, ok := record[BlindIndexMember(c.Member)]
			if !ok {
				continue
			}
			value, err := CellOf(token, c)
			if err != nil {
				return nil, nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
			}
			columns = append(columns, c.BlindIndex)
			values = append(values, value)
		}
	}
	return columns, values, nil
}

// zeroTime reports whether raw is the zero time's JSON.
func zeroTime(raw json.RawMessage) bool {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	return err == nil && at.IsZero()
}

// zeroUUID reports whether raw is the zero UUID's JSON, the key of
// no row.
func zeroUUID(raw json.RawMessage) bool {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return false
	}
	id, err := scalars.ParseUUID(text)
	var zero scalars.IdentityUUID
	return err == nil && id == zero
}

// Arg is what value, a Go value of the column at index column, binds as.
func (t *Table) Arg(value any, column int) (any, error) {
	c := &t.Columns[column]
	if scalar, ok := bindScalar(value, c); ok {
		return scalar, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if c.RelationKey != "" {
		// A relation's key is bound as the key, not the target's row.
		bare := *c
		bare.RelationKey = ""
		c = &bare
	}
	if c.Empty != "" && IsNull(raw) {
		raw = json.RawMessage(c.Empty)
	}
	v, err := CellOf(raw, c)
	if err != nil {
		return nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
	}
	return v, nil
}

// CoreColumns are columns, by column, each a Go value as the Postgres
// repository binds it, as SQLite holds it: what a write through the
// behaviors' core writes beside its own fields (D103). A JSON column's
// Value is its JSON text.
func (t *Table) CoreColumns(columns map[string]any) (map[string]any, error) {
	if columns == nil {
		return nil, nil
	}
	out := make(map[string]any, len(columns))
	for name, value := range columns {
		at := -1
		for i := range t.Columns {
			if t.Columns[i].Name == name {
				at = i
				break
			}
		}
		switch v := value.(type) {
		case nil:
			out[name] = nil
			continue
		case []byte:
			if at >= 0 && (t.Columns[at].JSON || t.Columns[at].List) {
				out[name] = string(v)
				continue
			}
		case string:
			if at >= 0 && t.Columns[at].JSON {
				out[name] = v
				continue
			}
		}
		if at < 0 {
			out[name] = value
			continue
		}
		converted, err := t.Arg(value, at)
		if err != nil {
			return nil, err
		}
		out[name] = converted
	}
	return out, nil
}

// HeldValue is value, of the column name as the Postgres repository binds it,
// as SQLite holds it.
func (t *Table) HeldValue(name string, value any) (any, error) {
	columns, err := t.CoreColumns(map[string]any{name: value})
	return columns[name], err
}

// KeyArg is what a key binds as.
func (t *Table) KeyArg(key any) (any, error) {
	return t.Arg(key, t.Key)
}

// recordOf is a row's cells, in column order, as its members.
func (t *Table) recordOf(cells []any) (*Row, error) {
	record := make(Record, len(t.Columns))
	for i := range t.Columns {
		c := &t.Columns[i]
		member, err := MemberOf(cells[i], c)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
		}
		if member == nil {
			continue
		}
		if c.RelationKey != "" {
			nested, err := json.Marshal(map[string]json.RawMessage{c.RelationKey: member})
			if err != nil {
				return nil, err
			}
			member = nested
		}
		record[c.Member] = member
	}
	return &Row{Members: record}, nil
}
