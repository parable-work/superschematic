package sqlutil

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// Moderation is what a server's moderation service (#931) runs on: the SQL
// tables a database keeps its moderation in, and the reportable tables an
// API moderates. The TypeScript, Go and Rust API packages each build their
// service of it, so the three name the same tables and columns.
type Moderation struct {
	Reports      string
	Restrictions string
	Audit        string
	// Escalations is the escalations queue's table, or "" for a database
	// that keeps none.
	Escalations string

	// TenantTable is the first of those tables and of the targets' that is a
	// tenant's (#923), or "" when none is.
	TenantTable string

	// Targets are the tables of the API's @moderationOperations sets, in
	// the operations' order.
	Targets []ModerationTarget
}

// ModerationTarget is a reportable table as its service config names it:
// its SQL table and columns, and the settings of its Moderation behavior,
// with the owner permission its @moderationOperations set may override.
type ModerationTarget struct {
	ir.ModerationOperation
	SQLTable        string
	KeyColumn       string
	TombstoneColumn string
	AuthorColumn    string

	// Type is the table's class.
	Type *ir.TypeDef
}

// ModerationOf is the moderation of an API over db, its database, whose
// moderation operations are operations: nil for an API with none.
func ModerationOf(db *ir.Schema, operations []*ir.ModerationOperation) (*Moderation, error) {
	if db == nil || len(operations) == 0 {
		return nil, nil
	}
	out := &Moderation{}
	scoped := func(td *ir.TypeDef) {
		if td.TenantScoped && out.TenantTable == "" {
			out.TenantTable = td.Name
		}
	}
	for _, part := range []struct {
		name  string
		table *string
	}{
		{ir.ModerationReports, &out.Reports},
		{ir.ModerationRestrictions, &out.Restrictions},
		{ir.ModerationAudit, &out.Audit},
	} {
		td := db.ModerationTable(part.name)
		if td == nil {
			return nil, fmt.Errorf("%s has no @moderation(%q) table, which its moderation operations (#931) write", operations[0].Database, part.name)
		}
		*part.table = TableName(td)
		scoped(td)
	}
	if td := db.ModerationTable(ir.ModerationEscalations); td != nil {
		scoped(td)
		// A queue's table is named as a queue's.
		out.Escalations = TableName(td)
		if td.Queue != nil {
			out.Escalations = QueueTableName(td)
		}
	}
	seen := map[string]bool{}
	for _, op := range operations {
		if seen[op.Table] {
			continue
		}
		seen[op.Table] = true
		td := db.Types[op.Table]
		if td == nil {
			return nil, fmt.Errorf("%s has no table %s, which its moderation operations (#931) moderate", op.Database, op.Table)
		}
		scoped(td)
		out.Targets = append(out.Targets, ModerationTarget{
			ModerationOperation: *op,
			SQLTable:            TableName(td),
			KeyColumn:           KeyColumnIn(db, td, op.KeyField),
			TombstoneColumn:     KeyColumnIn(db, td, op.TombstoneField),
			AuthorColumn:        KeyColumnIn(db, td, op.AuthorField),
			Type:                td,
		})
	}
	return out, nil
}
