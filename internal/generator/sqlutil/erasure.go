package sqlutil

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// behaviorQueueRowKey is the field a message of each of a table's behavior
// queues names its row by: behaviorlayout's ChangeRowKeyField, EventRowKeyField
// and DeadlineRowKeyField, which this package cannot import.
const behaviorQueueRowKey = "rowKey"

// Erasure is what a server's erasure service (#926) runs on: the SQL tables
// a database keeps its erasures in, and the plan of each root an API
// erases. The TypeScript, Go and Rust API packages each build their service
// of it, so the three delete the same rows.
type Erasure struct {
	Requests      string
	Manifests     string
	ServingLeases string

	// Roots are the roots of the API's @erasureOperations sets, in the
	// operations' order.
	Roots []ErasureRoot
}

// Objects reports whether a root reaches files, whose objects a bucket
// holds under names the schema does not say.
func (e *Erasure) Objects() bool {
	return slices.ContainsFunc(e.Roots, func(root ErasureRoot) bool {
		return slices.ContainsFunc(root.Tables, func(table ErasureTable) bool { return table.Objects })
	})
}

// ErasureRoot is an @erasureRoot table as its service config names it.
type ErasureRoot struct {
	// Type is the root's type name.
	Type               string
	Approval           string
	SettleDelaySeconds int
	// Tenant is true for the @tenant table.
	Tenant bool
	// Tables are the tables the root reaches, leaf to root, itself last.
	Tables []ErasureTable
	// ReferenceTables are the database's @references sub-tables.
	ReferenceTables []string
}

// ErasureTable is one table of a root's graph: how the rows that belong to
// a root row are found, and what an erasure does with them.
type ErasureTable struct {
	Type      string
	SQLTable  string
	KeyColumn string
	// Path are the hops up to the root, empty for the root.
	Path []ErasureHop
	// Retain keeps the rows, clears the first hop's column and sets
	// Anonymize's to null.
	Retain    bool
	Anonymize []string
	Detach    []string
	// History is the table of a @versioned table's history, or "".
	History    string
	Searchable bool
	Objects    bool
}

// ErasureHop is a hop from a row to its parent: the column of the row that
// holds the parent's key, and the parent's table and key column. For a hop
// whose row names its parent another way (ir.ErasureHop.ParentField),
// ParentKeyColumn is the column it names it by: each store joins the two.
type ErasureHop struct {
	Column          string
	ParentTable     string
	ParentKeyColumn string
}

// ErasureOf is the erasure of an API over db, its database, whose erasure
// operations are operations: nil for an API with none.
func ErasureOf(db *ir.Schema, operations []*ir.ErasureOperation) (*Erasure, error) {
	if db == nil || len(operations) == 0 {
		return nil, nil
	}
	out := &Erasure{}
	for _, part := range []struct {
		name  string
		table *string
	}{
		{ir.ErasurePartRequests, &out.Requests},
		{ir.ErasurePartManifests, &out.Manifests},
		{ir.ErasurePartServingLeases, &out.ServingLeases},
	} {
		td := db.ErasurePart(part.name)
		if td == nil {
			return nil, fmt.Errorf("%s has no @erasure(%q) table, which its erasure operations (#926) keep their requests in", operations[0].Database, part.name)
		}
		*part.table = TableName(td)
	}
	seen := map[string]bool{}
	for _, op := range operations {
		if seen[op.Root] {
			continue
		}
		seen[op.Root] = true
		root, err := erasureRoot(db, op.Root)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op.Database, err)
		}
		out.Roots = append(out.Roots, root)
	}
	return out, nil
}

func erasureRoot(db *ir.Schema, name string) (ErasureRoot, error) {
	td := db.Types[name]
	if td == nil || td.ErasureRoot == nil || td.ErasureRoot.Graph == nil {
		return ErasureRoot{}, fmt.Errorf("%s is no @erasureRoot table with a graph (#926); load the schema before generating", name)
	}
	graph := td.ErasureRoot.Graph
	out := ErasureRoot{
		Type:               name,
		Approval:           td.ErasureRoot.ApprovalMode(),
		SettleDelaySeconds: td.ErasureRoot.SettleDelay(),
		Tenant:             graph.Tenant,
	}
	for _, reference := range graph.References {
		out.ReferenceTables = append(out.ReferenceTables, TableNameOf(db, reference))
	}
	for _, node := range graph.Nodes {
		table, ok, err := erasureTable(db, node)
		if err != nil {
			return ErasureRoot{}, fmt.Errorf("the erasure of %s (#926): %w", name, err)
		}
		if ok {
			out.Tables = append(out.Tables, table)
		}
	}
	return out, nil
}

// erasureTable is node's plan, and false for a table a behavior keeps for
// another as a whole (Numbering's counts), whose rows name no row of it: a
// row's delete leaves them (D103), and so does its erasure.
func erasureTable(db *ir.Schema, node *ir.ErasureNode) (ErasureTable, bool, error) {
	td := db.Types[node.Table]
	if td == nil {
		return ErasureTable{}, false, fmt.Errorf("the database has no table %s", node.Table)
	}
	out := ErasureTable{
		Type:       td.Name,
		SQLTable:   erasedTableName(td),
		KeyColumn:  KeyColumnOf(td),
		Retain:     node.Retain,
		Searchable: node.Searchable,
		Objects:    node.Objects,
	}
	if node.Versioned {
		out.History = out.SQLTable + "_history"
	}
	child := td
	for i, hop := range node.Path {
		parent := db.Types[hop.Table]
		if parent == nil {
			return ErasureTable{}, false, fmt.Errorf("the database has no table %s", hop.Table)
		}
		column, named := erasureHopColumn(db, child, hop)
		if !named {
			if i == 0 && isSharedBehaviorTable(td) {
				return ErasureTable{}, false, nil
			}
			return ErasureTable{}, false, fmt.Errorf("%s has no column that names its %s", child.Name, hop.Table)
		}
		by := KeyColumnOf(parent)
		if hop.ParentField != "" {
			f := FieldNamed(parent, hop.ParentField)
			if f == nil {
				return ErasureTable{}, false, fmt.Errorf("%s has no field %s, by which %s names it", parent.Name, hop.ParentField, child.Name)
			}
			by = ColumnNameIn(db, f)
		}
		out.Path = append(out.Path, ErasureHop{
			Column:          column,
			ParentTable:     erasedTableName(parent),
			ParentKeyColumn: by,
		})
		child = parent
	}
	for _, list := range []struct {
		fields  []string
		columns *[]string
	}{{node.Anonymize, &out.Anonymize}, {node.Detach, &out.Detach}} {
		for _, name := range list.fields {
			f := FieldNamed(td, name)
			if f == nil {
				return ErasureTable{}, false, fmt.Errorf("%s has no field %s", td.Name, name)
			}
			*list.columns = append(*list.columns, ColumnNameIn(db, f))
		}
	}
	return out, true, nil
}

// erasedTableName is the table td's rows are in, a queue's named as a
// queue's.
func erasedTableName(td *ir.TypeDef) string {
	if td.Queue != nil {
		return QueueTableName(td)
	}
	return TableName(td)
}

// isSharedBehaviorTable reports whether a behavior keeps td for a table as
// a whole.
func isSharedBehaviorTable(td *ir.TypeDef) bool {
	return td.BehaviorTable != nil && td.BehaviorTable.RowField == ""
}

// erasureHopColumn is the column of td that holds the key of its parent on
// hop, and false when td has none.
func erasureHopColumn(db *ir.Schema, td *ir.TypeDef, hop ir.ErasureHop) (string, bool) {
	if hop.Tenant {
		return ir.TenantIDColumn, true
	}
	field := hop.Field
	switch {
	case td.BehaviorQueue != nil && td.BehaviorQueue.Row == hop.Table:
		field = behaviorQueueRowKey
	case isSharedBehaviorTable(td) && td.BehaviorTable.Row == hop.Table:
		// A field that holds a row's key (Aliased's holder, D147) is the
		// one the loader gives an index of its own.
		i := slices.IndexFunc(td.Indexes, func(idx ir.IndexDef) bool {
			return idx.Origin == ir.OriginBehavior && len(idx.Keys) == 1
		})
		if i < 0 {
			return "", false
		}
		field = td.Indexes[i].Keys[0].Field
	}
	f := FieldNamed(td, field)
	if f == nil {
		return "", false
	}
	return ColumnNameIn(db, f), true
}
