// Package ormdef builds the runtime-independent parts of ORM definitions.
// The emitters choose the available repositories and embed the results in
// their own source formats.
package ormdef

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Generator identifies the destination wire format and diagnostic prefix.
type Generator string

const (
	Go         Generator = "ormgen"
	Rust       Generator = "rustgen"
	TypeScript Generator = "tsgen"
)

// Model indexes the physical tables once per schema. Names gives a stable
// order for selecting and emitting sub-tables.
type Model struct {
	Schema    *ir.Schema
	Tables    map[string]*sqlutil.TableModel
	Names     []string
	Generator Generator
}

func NewModel(schema *ir.Schema, tables []sqlutil.TableModel, generator Generator) *Model {
	m := &Model{
		Schema: schema, Generator: generator,
		Tables: make(map[string]*sqlutil.TableModel, len(tables)),
		Names:  slices.Sorted(maps.Keys(schema.Types)),
	}
	for i := range tables {
		m.Tables[tables[i].Type] = &tables[i]
	}
	return m
}

func (m *Model) Column(typeName, field string) (*sqlutil.ColumnModel, error) {
	t := m.Tables[typeName]
	if t == nil {
		return nil, fmt.Errorf("%s: %s has no table", m.Generator, typeName)
	}
	for i := range t.Columns {
		if t.Columns[i].Field == field {
			return &t.Columns[i], nil
		}
	}
	return nil, fmt.Errorf("%s: table %s has no column of field %s", m.Generator, t.Name, field)
}

func (m *Model) Quoted(typeName, field string) (string, error) {
	c, err := m.Column(typeName, field)
	if err != nil {
		return "", err
	}
	return c.Quoted, nil
}

func (m *Model) UUIDKey(typeName string) bool {
	t := m.Tables[typeName]
	return t != nil && uuidKey(t.KeyColumn())
}

func uuidKey(key *sqlutil.ColumnModel) bool {
	return key == nil || key.Def == nil || key.Class.UUIDLike
}

// Key returns the SQL identifier, SQL type and whether the key is sent as base62.
func Key(t *sqlutil.TableModel) (quoted, sqlType string, uuid bool) {
	key := t.KeyColumn()
	if key == nil {
		return "", "uuid", true
	}
	sqlType = strings.ToLower(key.Type)
	if sqlType == "" {
		sqlType = "uuid"
	}
	return key.Quoted, sqlType, uuidKey(key)
}

// JSON encodes the optional definition for emitters that embed JSON text.
// An absent definition uses an empty string in those emitters.
func JSON[T any](def *T, err error) (string, error) {
	if err != nil || def == nil {
		return "", err
	}
	data, err := json.Marshal(def)
	return string(data), err
}
