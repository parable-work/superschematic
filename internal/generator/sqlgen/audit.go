package sqlgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

const auditImmutableSuffix = "_audit_chain_immutable"

// AuditImmutability is the BEFORE UPDATE OR DELETE trigger enforcing
// append-only immutability on @auditChain, chained @accessLog, and decision
// receipt tables (#925).
//
// Updates are unconditionally rejected with ERRCODE '55000' and message
// prefix "audit_chain_immutable:". Deletes are rejected unless the caller
// sets transaction-local GUC app.audit_prune_checkpoint (non-empty signed
// checkpoint reference) AND, when RetentionDays > 0, the row's created_at is
// older than RetentionDays.
type AuditImmutability struct {
	Origin          string
	Table           string
	QuotedTable     string
	CreatedAtColumn string
	RetentionDays   int
	FunctionName    string
	TriggerName     string
}

func buildAuditImmutabilities(tableTypes []*ir.TypeDef, tables []Table) ([]AuditImmutability, error) {
	byType := map[string]*Table{}
	for i := range tables {
		if td := typeNamed(tableTypes, tables[i].OriginalName); td != nil && tables[i].Name == sqlutil.TableName(td) {
			byType[tables[i].OriginalName] = &tables[i]
		}
	}
	var out []AuditImmutability
	for _, td := range tableTypes {
		if td == nil || !td.IsAppendOnlyAudit() {
			continue
		}
		table := byType[td.Name]
		if table == nil {
			continue
		}
		createdCol := sqlutil.QuoteIdentifier("created_at")
		for i := range table.Columns {
			if table.Columns[i].Origin == td.Name+"."+ir.AuditChainCreatedAtField {
				createdCol = table.Columns[i].QuotedName
				break
			}
		}
		retentionDays := 0
		if cfg := td.EffectiveAuditChain(); cfg != nil {
			retentionDays = cfg.RetentionDays
		}
		fnName := table.Name + auditImmutableSuffix
		trgName := "trg_" + table.Name + auditImmutableSuffix
		if len(trgName) > sqlutil.PostgresIdentifierLimit {
			// Truncate deterministically when table name is near the 63-byte limit.
			maxBase := sqlutil.PostgresIdentifierLimit - len("trg_") - len(auditImmutableSuffix)
			if maxBase < 1 {
				return nil, fmt.Errorf("sqlgen: @auditChain on %s: trigger name %s exceeds PostgreSQL's %d-byte limit", td.Name, trgName, sqlutil.PostgresIdentifierLimit)
			}
			base := table.Name
			if len(base) > maxBase {
				base = base[:maxBase]
			}
			fnName = base + auditImmutableSuffix
			trgName = "trg_" + base + auditImmutableSuffix
		}
		out = append(out, AuditImmutability{
			Origin:          td.Name,
			Table:           table.Name,
			QuotedTable:     table.QuotedName,
			CreatedAtColumn: createdCol,
			RetentionDays:   retentionDays,
			FunctionName:    fnName,
			TriggerName:     trgName,
		})
	}
	slices.SortStableFunc(out, func(a, b AuditImmutability) int { return strings.Compare(a.Table, b.Table) })
	return out, nil
}

// Trigger returns the Postgres BEFORE UPDATE OR DELETE row trigger.
func (a AuditImmutability) Trigger() Trigger {
	return Trigger{
		Name:        a.TriggerName,
		Timing:      "BEFORE UPDATE OR DELETE",
		Table:       a.Table,
		QuotedTable: a.QuotedTable,
		Function:    a.FunctionName,
		Refuses:     true,
	}
}

// FunctionSQL renders the Postgres immutability trigger function.
func (a AuditImmutability) FunctionSQL() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE OR REPLACE FUNCTION %s()\nRETURNS TRIGGER AS $$\nBEGIN\n", sqlutil.QuoteIdentifier(a.FunctionName))
	fmt.Fprintf(&b, "  -- Append-only immutability for %s (#925).\n", a.Origin)
	b.WriteString("  IF TG_OP = 'UPDATE' THEN\n")
	b.WriteString("    RAISE EXCEPTION 'audit_chain_immutable: cannot update append-only audit row in %', TG_TABLE_NAME\n")
	b.WriteString("      USING ERRCODE = '55000';\n")
	b.WriteString("  END IF;\n")
	b.WriteString("  IF TG_OP = 'DELETE' THEN\n")
	b.WriteString("    IF NULLIF(current_setting('app.audit_prune_checkpoint', true), '') IS NULL THEN\n")
	b.WriteString("      RAISE EXCEPTION 'audit_chain_immutable: cannot delete append-only audit row in % without signed retention checkpoint', TG_TABLE_NAME\n")
	b.WriteString("        USING ERRCODE = '55000';\n")
	b.WriteString("    END IF;\n")
	if a.RetentionDays > 0 {
		fmt.Fprintf(&b, "    IF OLD.%s >= statement_timestamp() - make_interval(days => %d) THEN\n", a.CreatedAtColumn, a.RetentionDays)
		fmt.Fprintf(&b, "      RAISE EXCEPTION 'audit_chain_immutable: cannot prune row in %% before retention period (%d days) expires', TG_TABLE_NAME\n", a.RetentionDays)
		b.WriteString("        USING ERRCODE = '55000';\n")
		b.WriteString("    END IF;\n")
	}
	b.WriteString("    RETURN OLD;\n")
	b.WriteString("  END IF;\n")
	b.WriteString("  RETURN NEW;\n")
	b.WriteString("END;\n$$ LANGUAGE plpgsql")
	return b.String()
}
