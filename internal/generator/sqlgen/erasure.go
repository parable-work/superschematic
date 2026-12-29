package sqlgen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ErasureFenceHelperFunction is the Postgres helper function that checks
// whether an erasure root is currently fenced (stage in fenced..verifying),
// honoring SET LOCAL app.erasure_bypass = 'on' for the staged executor (#926).
const ErasureFenceHelperFunction = "erasure_is_root_fenced"

// ErasureFenceHelperArguments is the argument type list of
// ErasureFenceHelperFunction, as DROP FUNCTION and sqlmigrate name it.
const ErasureFenceHelperArguments = "TEXT, UUID"

// ErasureFenceHelper describes the Postgres fenced-root check helper function.
type ErasureFenceHelper struct {
	Origin              string
	FunctionName        string
	RequestsTable       string
	QuotedRequestsTable string
}

// FunctionSQL renders the Postgres CREATE OR REPLACE FUNCTION for
// erasure_is_root_fenced(p_root_type TEXT, p_root_id UUID).
func (h ErasureFenceHelper) FunctionSQL() string {
	body := fmt.Sprintf(`BEGIN
  IF current_setting('app.erasure_bypass', true) = 'on' THEN
    RETURN FALSE;
  END IF;
  RETURN EXISTS (
    SELECT 1 FROM %s
    WHERE root_type = p_root_type
      AND root_id = p_root_id
      AND stage IN ('fenced', 'drained', 'purging', 'verifying')
  );
END;
`, h.QuotedRequestsTable)
	tag := dollarQuote(body)
	return fmt.Sprintf(
		"CREATE OR REPLACE FUNCTION %s(p_root_type TEXT, p_root_id UUID) RETURNS BOOLEAN AS %s\n%s%s LANGUAGE plpgsql STABLE",
		sqlutil.QuoteIdentifier(h.FunctionName), tag, body, tag,
	)
}

// ErasureFenceTrigger is a trigger that fails writes against a fenced erasure
// root with SQLSTATE SSE01 (root_fenced) on Postgres and RAISE(ABORT, 'root_fenced')
// on SQLite (#926).
type ErasureFenceTrigger struct {
	Origin              string
	Table               string
	QuotedTable         string
	RequestsTable       string
	QuotedRequestsTable string
	// RootType is the @erasureRoot type name, or empty when IsServingLeases is true.
	RootType string
	// RootIDColumn is the column on Table holding the root's UUID (empty when IsServingLeases).
	RootIDColumn       string
	QuotedRootIDColumn string
	// Via are the parents between Table and the root, nearest first, when
	// Table is more than one hop from it: RootIDColumn then holds the key of
	// the first, and the last one's Column the root's UUID.
	Via []ErasureFenceHop
	// IsServingLeases marks the trigger on @erasure("servingLeases"), which
	// checks NEW.root_type and NEW.root_id whenever NEW.released_at IS NULL.
	IsServingLeases bool

	FunctionName string
	TriggerName  string
}

// ErasureFenceHop is a parent an erasure fence reads to find a row's root:
// its table, its key, and the column that names its own parent. All quoted.
type ErasureFenceHop struct {
	Table  string
	Key    string
	Column string
}

// rootIDSQL is the statement that sets v_root_id to the root of record, NEW
// or OLD.
func (e ErasureFenceTrigger) rootIDSQL(record string) string {
	own := record + "." + e.QuotedRootIDColumn
	if len(e.Via) == 0 {
		return fmt.Sprintf("v_root_id := %s;", own)
	}
	var joins strings.Builder
	for i, hop := range e.Via[1:] {
		fmt.Fprintf(&joins, " JOIN %s t%d ON t%d.%s = t%d.%s", hop.Table, i+2, i+2, hop.Key, i+1, e.Via[i].Column)
	}
	return fmt.Sprintf("SELECT t%d.%s INTO v_root_id FROM %s t1%s WHERE t1.%s = %s;",
		len(e.Via), e.Via[len(e.Via)-1].Column, e.Via[0].Table, joins.String(), e.Via[0].Key, own)
}

// Trigger is the Postgres trigger executing FunctionName.
func (e ErasureFenceTrigger) Trigger() Trigger {
	timing := "BEFORE INSERT OR UPDATE OR DELETE"
	if e.IsServingLeases {
		timing = "BEFORE INSERT OR UPDATE"
	}
	return Trigger{
		Name:        e.TriggerName,
		Timing:      timing,
		Table:       e.Table,
		QuotedTable: e.QuotedTable,
		Function:    e.FunctionName,
	}
}

// FunctionSQL renders the Postgres trigger function for this erasure fence.
func (e ErasureFenceTrigger) FunctionSQL() string {
	var body string
	if e.IsServingLeases {
		body = fmt.Sprintf(`BEGIN
  IF NEW.released_at IS NULL AND %s(NEW.root_type, NEW.root_id) THEN
    RAISE EXCEPTION 'root_fenced: %% %% is fenced for erasure', NEW.root_type, NEW.root_id
      USING ERRCODE = %s;
  END IF;
  RETURN NEW;
END;
`, sqlutil.QuoteIdentifier(ErasureFenceHelperFunction), sqlutil.QuoteLiteral(ir.ErasureFencedSQLState))
	} else {
		body = fmt.Sprintf(`DECLARE
  v_root_id UUID;
BEGIN
  IF TG_OP = 'DELETE' THEN
    %s
  ELSE
    %s
  END IF;
  IF v_root_id IS NOT NULL AND %s(%s, v_root_id) THEN
    RAISE EXCEPTION 'root_fenced: %s %% is fenced for erasure', v_root_id
      USING ERRCODE = %s;
  END IF;
  IF TG_OP = 'DELETE' THEN
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
`, e.rootIDSQL("OLD"), e.rootIDSQL("NEW"),
			sqlutil.QuoteIdentifier(ErasureFenceHelperFunction),
			sqlutil.QuoteLiteral(e.RootType),
			raiseFormat(e.RootType),
			sqlutil.QuoteLiteral(ir.ErasureFencedSQLState))
	}
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql",
		sqlutil.QuoteIdentifier(e.FunctionName), tag, body, tag)
}

// SQLiteTriggers renders the SQLite BEFORE INSERT and BEFORE UPDATE triggers
// enforcing the erasure fence on SQLite. A table more than one hop from the
// root has none there: no erasure runs on SQLite.
func (e ErasureFenceTrigger) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	if len(e.Via) > 0 {
		return nil
	}
	events := []struct {
		suffix string
		timing string
	}{
		{"_ins", "BEFORE INSERT"},
		{"_upd", "BEFORE UPDATE"},
	}
	var out []SQLiteTrigger
	for _, ev := range events {
		name := boundedSQLName(e.TriggerName+ev.suffix, sqlutil.PostgresIdentifierLimit)
		var when string
		if e.IsServingLeases {
			when = fmt.Sprintf(
				"NEW.released_at IS NULL AND EXISTS (SELECT 1 FROM %s WHERE root_type = NEW.root_type AND root_id = NEW.root_id AND stage IN ('fenced', 'drained', 'purging', 'verifying'))",
				quote(e.RequestsTable),
			)
		} else {
			when = fmt.Sprintf(
				"NEW.%s IS NOT NULL AND EXISTS (SELECT 1 FROM %s WHERE root_type = %s AND root_id = NEW.%s AND stage IN ('fenced', 'drained', 'purging', 'verifying'))",
				quote(e.RootIDColumn), quote(e.RequestsTable), sqlutil.QuoteLiteral(e.RootType), quote(e.RootIDColumn),
			)
		}
		def := fmt.Sprintf("CREATE TRIGGER %s %s ON %s FOR EACH ROW\nWHEN %s\nBEGIN\n  SELECT RAISE(ABORT, 'root_fenced');\nEND",
			quote(name), ev.timing, quote(e.Table), when)
		out = append(out, SQLiteTrigger{
			Name:       name,
			Table:      e.Table,
			Definition: def,
			Refuses:    true,
		})
	}
	return out
}

func boundedSQLName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "_" + hex.EncodeToString(sum[:])[:8]
	return name[:limit-len(suffix)] + suffix
}

// buildErasureFences constructs the fenced-root helper function and per-table
// fence triggers for schemas declaring @erasure("requests") and @erasureRoot.
func buildErasureFences(schema *ir.Schema, tables []Table) (*ErasureFenceHelper, []ErasureFenceTrigger, error) {
	if schema == nil {
		return nil, nil, nil
	}
	requestsTD := schema.ErasurePart(ir.ErasurePartRequests)
	if requestsTD == nil {
		return nil, nil, nil
	}
	tableByType := make(map[string]*Table, len(tables))
	for i := range tables {
		tableByType[tables[i].OriginalName] = &tables[i]
	}
	reqTable := tableByType[requestsTD.Name]
	if reqTable == nil {
		return nil, nil, nil
	}

	helper := &ErasureFenceHelper{
		Origin:              requestsTD.Name,
		FunctionName:        ErasureFenceHelperFunction,
		RequestsTable:       reqTable.Name,
		QuotedRequestsTable: reqTable.QuotedName,
	}

	var triggers []ErasureFenceTrigger

	// 1. Fence trigger on @erasure("servingLeases") so acquireServingWrite and
	// heartbeat renewals fail closed atomically once a root is fenced.
	if leasesTD := schema.ErasurePart(ir.ErasurePartServingLeases); leasesTD != nil {
		if leasesTable := tableByType[leasesTD.Name]; leasesTable != nil {
			fnName := boundedSQLName(leasesTable.Name+"_erasure_fence", sqlutil.PostgresIdentifierLimit-4)
			triggers = append(triggers, ErasureFenceTrigger{
				Origin:              leasesTD.Name,
				Table:               leasesTable.Name,
				QuotedTable:         leasesTable.QuotedName,
				RequestsTable:       reqTable.Name,
				QuotedRequestsTable: reqTable.QuotedName,
				IsServingLeases:     true,
				FunctionName:        fnName,
				TriggerName:         boundedSQLName("trg_"+fnName, sqlutil.PostgresIdentifierLimit),
			})
		}
	}

	// 2. Fence triggers on each @erasureRoot and the tables it reaches whose
	// rows the purge deletes.
	seen := map[string]bool{}
	for _, root := range schema.ErasureRoots() {
		rootTable := tableByType[root.Name]
		if rootTable == nil {
			continue
		}
		var pkCol *Column
		for i := range rootTable.Columns {
			if rootTable.Columns[i].IsPrimaryKey {
				pkCol = &rootTable.Columns[i]
				break
			}
		}
		if pkCol != nil {
			key := rootTable.Name + "/" + root.Name + "/" + pkCol.Name
			if !seen[key] {
				seen[key] = true
				fnName := boundedSQLName(rootTable.Name+"_erasure_fence", sqlutil.PostgresIdentifierLimit-4)
				triggers = append(triggers, ErasureFenceTrigger{
					Origin:              root.Name,
					Table:               rootTable.Name,
					QuotedTable:         rootTable.QuotedName,
					RequestsTable:       reqTable.Name,
					QuotedRequestsTable: reqTable.QuotedName,
					RootType:            root.Name,
					RootIDColumn:        pkCol.Name,
					QuotedRootIDColumn:  pkCol.QuotedName,
					FunctionName:        fnName,
					TriggerName:         boundedSQLName("trg_"+fnName, sqlutil.PostgresIdentifierLimit),
				})
			}
		}
		if root.ErasureRoot == nil || root.ErasureRoot.Graph == nil {
			continue
		}
		for _, node := range root.ErasureRoot.Graph.Nodes {
			if node.Table == root.Name || node.Retain || len(node.Path) == 0 {
				continue
			}
			childTable := tableByType[node.Table]
			if childTable == nil {
				continue
			}
			if node.Reason == ir.ErasureViaMentions && node.Path[0].Field == ir.MentionPersonField {
				// Somebody else's document mentions the person (#1348): a
				// fence there would refuse their page. What a write adds
				// while the person is fenced the verification finds.
				continue
			}
			fkCol, via := erasureFencePath(tableByType, node)
			if fkCol == nil {
				continue
			}
			key := childTable.Name + "/" + root.Name + "/" + fkCol.Name
			if seen[key] {
				continue
			}
			seen[key] = true
			fnName := boundedSQLName(childTable.Name+"_"+rootTable.Name+"_erasure_fence", sqlutil.PostgresIdentifierLimit-4)
			triggers = append(triggers, ErasureFenceTrigger{
				Origin:              node.Table,
				Table:               childTable.Name,
				QuotedTable:         childTable.QuotedName,
				RequestsTable:       reqTable.Name,
				QuotedRequestsTable: reqTable.QuotedName,
				RootType:            root.Name,
				RootIDColumn:        fkCol.Name,
				QuotedRootIDColumn:  fkCol.QuotedName,
				Via:                 via,
				FunctionName:        fnName,
				TriggerName:         boundedSQLName("trg_"+fnName, sqlutil.PostgresIdentifierLimit),
			})
		}
	}

	slices.SortStableFunc(triggers, func(a, b ErasureFenceTrigger) int {
		return strings.Compare(a.Table+"/"+a.TriggerName, b.Table+"/"+b.TriggerName)
	})
	return helper, triggers, nil
}

// erasureFencePath returns the column of node's table that names its parent,
// and the parents from there to the root. Nil for a path a fence does not
// follow: an invitation, which names a user by an address and no foreign key.
func erasureFencePath(tableByType map[string]*Table, node *ir.ErasureNode) (*Column, []ErasureFenceHop) {
	var first *Column
	var via []ErasureFenceHop
	// by is the field that the hop before names a row of the table by, "" for
	// its key.
	name, by := node.Table, ""
	for i, hop := range node.Path {
		table := tableByType[name]
		if table == nil || i == 0 && hop.ParentField != "" && node.Reason == ir.ErasureViaInvitations {
			return nil, nil
		}
		at := slices.IndexFunc(table.Columns, func(c Column) bool {
			if hop.Tenant {
				return c.Name == ir.TenantIDColumn
			}
			return c.Origin == name+"."+hop.Field
		})
		if at < 0 {
			return nil, nil
		}
		if i == 0 {
			first = &table.Columns[at]
		} else {
			key := slices.IndexFunc(table.Columns, func(c Column) bool {
				if by != "" {
					return c.Origin == name+"."+by
				}
				return c.IsPrimaryKey
			})
			if key < 0 {
				return nil, nil
			}
			via = append(via, ErasureFenceHop{Table: table.QuotedName, Key: table.Columns[key].QuotedName, Column: table.Columns[at].QuotedName})
		}
		name, by = hop.Table, hop.ParentField
	}
	return first, via
}
