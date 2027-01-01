package behaviorlayout

import (
	"sync"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Models serves field lookups during one read-only pass over a schema.
// Start a new pass after any mutation, including expansion of behavior
// fields, sub-tables and queues. A lookup returns its own column slice.
type Models struct {
	schema  *ir.Schema
	once    sync.Once
	tables  tableModels
	refused map[string]error
}

// NewModels defers modelling until a lookup needs columns. In particular,
// checking a schema with no table behaviors does no SQL modelling here.
func NewModels(schema *ir.Schema) *Models {
	return &Models{schema: schema}
}

// Load even the valid siblings of a refused table. The verifier must still
// check their fields and report the refusal against the right table.
func (m *Models) load() {
	m.once.Do(func() {
		tables, refused := sqlutil.TablesModelled(m.schema, nil)
		m.tables = indexTables(tables)
		m.refused = refused
	})
}

func (m *Models) modelOf(td *ir.TypeDef) *sqlutil.TableModel {
	if m.schema == nil || td == nil {
		return nil
	}
	m.load()
	return m.tables[td.Name]
}

// Unmodelled gives the build's refusal for td, or nil if it has a model.
func (m *Models) Unmodelled(td *ir.TypeDef) error {
	if m.schema == nil || td == nil {
		return nil
	}
	m.load()
	return m.refused[td.Name]
}

// tableModels indexes the models of one pass, strict (layout generation)
// or tolerant (field lookups), by the schema's type names.
type tableModels map[string]*sqlutil.TableModel

func indexTables(tables []sqlutil.TableModel) tableModels {
	byName := make(tableModels, len(tables))
	for i := range tables {
		byName[tables[i].Type] = &tables[i]
	}
	return byName
}
