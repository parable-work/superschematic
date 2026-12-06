package sqlutil

import (
	ir "github.com/parable-work/superschematic/ir"
)

// History is what a @versioned table's history keeps (D17, D32). The sql
// generator writes its capture trigger and prune function from it, the ORM
// generator its hard delete's actor, and graphdesc gives it to each kind of
// a version graph's descriptor, so every reader of these facts computes
// them here.
type History struct {
	// RetentionDays is how many days of history the prune function keeps:
	// @versioned's retentionDays, or 0 when it declares none, and then the
	// table has no prune function.
	RetentionDays int
	// Exclude are the columns every history image leaves out, in the order
	// @versioned({ exclude }) names their fields; nil when it names none.
	Exclude []string
	// Actor is the column a delete's image names its actor in: deletedBy's
	// when the table has one, else updatedBy's. It is "" when the table has
	// neither, or when that column is excluded, since the delete's image
	// leaves an excluded column out too.
	Actor string
}

// historyActorFields are the fields whose columns a delete's image may name
// its actor in, the first the table has winning.
var historyActorFields = []string{AuditDeletedBy, AuditUpdatedBy}

// VersionedHistory is the history of td, a @versioned table, by its
// @versioned config (nil for a bare @versioned): hasColumn reports whether
// the table has a column of that name. An excluded field, and an actor
// field, is named by its column, as @column names it (D85): verification
// refuses to exclude a relation, whose column is its foreign key.
func VersionedHistory(td *ir.TypeDef, hasColumn func(column string) bool) History {
	var history History
	excluded := map[string]bool{}
	if cfg := td.VersionedConfig; cfg != nil {
		if cfg.RetentionDays != nil {
			history.RetentionDays = *cfg.RetentionDays
		}
		for _, field := range cfg.Exclude {
			column := AuditColumnIn(td, field)
			excluded[column] = true
			history.Exclude = append(history.Exclude, column)
		}
	}
	for _, field := range historyActorFields {
		if column := AuditColumnIn(td, field); hasColumn(column) {
			if !excluded[column] {
				history.Actor = column
			}
			break
		}
	}
	return history
}

// HistoryModel is the SQL layout of a @versioned table's history table, for
// the ORM generators that read and prune history (D17, D32, D79).
type HistoryModel struct {
	// Table is the history table, quoted for SQL where it must be.
	Table string
	// OperationCol, DataCol, and RecordedAtCol are the history table's
	// operation, JSON/JSONB image, and recorded-at timestamp columns.
	OperationCol  string
	DataCol       string
	RecordedAtCol string
	// KeySQLType is the primary key's Postgres SQL type (e.g. "UUID", "TEXT",
	// "BIGINT"), used by unnest in batch history reads.
	KeySQLType string
	// DeletedAtCol is the unquoted soft-delete column name inside data when
	// the table is soft-deletable; empty otherwise.
	DeletedAtCol string
	// PruneFunction is the generated Postgres prune function name when
	// retentionDays is declared; empty otherwise.
	PruneFunction string
}

// HistoryModelOf returns the history layout of table, or nil if table is not
// @versioned.
func HistoryModelOf(table *TableModel, td *ir.TypeDef) *HistoryModel {
	if table == nil || !table.Versioned {
		return nil
	}
	h := VersionedHistory(td, func(column string) bool { return table.Column(column) != nil })
	keyCol := table.KeyColumn()
	keySQLType := "TEXT"
	if keyCol != nil {
		if t := keyCol.SQLType(); t != "" {
			keySQLType = t
		}
	}
	model := &HistoryModel{
		Table:         QuoteIdentifier(table.Name + "_history"),
		OperationCol:  "operation",
		DataCol:       "data",
		RecordedAtCol: "recorded_at",
		KeySQLType:    keySQLType,
	}
	if table.SoftDelete {
		if c := table.AuditColumn(AuditDeletedAt); c != nil {
			model.DeletedAtCol = c.Name
		} else {
			model.DeletedAtCol = ColumnNameOf(AuditDeletedAt)
		}
	}
	if h.RetentionDays > 0 {
		model.PruneFunction = table.Name + "_prune_history"
	}
	return model
}
