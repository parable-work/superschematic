package sqlgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// SQLiteTriggers renders the BEFORE UPDATE and BEFORE DELETE immutability
// triggers for SQLite (#925). SQLite does not support session GUCs inside
// triggers, so both UPDATE and DELETE abort unconditionally with
// audit_chain_immutable.
func (a AuditImmutability) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	table := quote(a.Table)
	updateName := a.TriggerName + "_update"
	deleteName := a.TriggerName + "_delete"
	updateMsg := sqlutil.QuoteLiteral(fmt.Sprintf("audit_chain_immutable: cannot update append-only audit row in %s", a.Table))
	deleteMsg := sqlutil.QuoteLiteral(fmt.Sprintf("audit_chain_immutable: cannot delete append-only audit row in %s", a.Table))
	updateDef := fmt.Sprintf(
		"CREATE TRIGGER %s BEFORE UPDATE ON %s FOR EACH ROW\nBEGIN\n  -- Append-only immutability for %s (#925).\n  SELECT RAISE(ABORT, %s);\nEND",
		quote(updateName), table, a.Origin, updateMsg,
	)
	deleteDef := fmt.Sprintf(
		"CREATE TRIGGER %s BEFORE DELETE ON %s FOR EACH ROW\nBEGIN\n  -- Append-only immutability for %s (#925).\n  SELECT RAISE(ABORT, %s);\nEND",
		quote(deleteName), table, a.Origin, deleteMsg,
	)
	return []SQLiteTrigger{
		{Name: updateName, Table: a.Table, Definition: updateDef, Refuses: true},
		{Name: deleteName, Table: a.Table, Definition: deleteDef, Refuses: true},
	}
}
