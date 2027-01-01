package sqlgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The behavior wake table (#1095). One Postgres database may hold many
// schemas, one application each, drained by one worker. Polling every
// schema's behavior queues costs a query per queue per schema, so a DB
// service may keep a row per queue in one table of the database, in a
// coordination schema its outputs.sql.behaviorWake names:
//
//	"<schema>"."behavior_wake" (schema_name, queue_name, next_due_at, updated_at)
//
// keyed by (schema_name, queue_name). queue_name is the queue's table
// (ticket_deadline_queue) and next_due_at the earliest time a message of it
// may be due. A worker reads the rows that are due in one query, drains
// those queues, and settles each row.
//
// The writer's half is a trigger on each queue table a table's behaviors
// keep (D103, D104): its deadlines', its changes' and its events'. A
// message that is written ready, or made ready again, lowers its queue's
// row to its due_at in the writer's own transaction, so the row commits
// with the message and a rollback leaves neither. A change is due when it
// is written, which is its due_at.
//
// The trigger is a constraint trigger, deferred to the commit. A writer so
// takes no lock on the wake table while its transaction runs, however long
// that is, and holds one only while it commits. At the commit it reads the
// row FOR KEY SHARE: a row that is already as early is left as it is, and
// the lock, which writers share, keeps a settle from moving the row later
// before the message it has not seen commits. A row that is later, or
// missing, is lowered under a lock of the schema, so two writers that
// lower two queues' rows in opposite orders do not deadlock, and the later
// of two writers of one row waits for the first and then compares again,
// so the earlier time is never lost. The function runs with its caller's
// rights (it names the wake table by its schema and every built-in by
// pg_catalog, so no search_path changes what it does): the role that
// commits a behavior write needs USAGE on the coordination schema and
// SELECT, INSERT and UPDATE on the table.
//
// The worker's half is behavior_wake_settle(queue), which moves a row
// later once its queue is drained: under the row's lock it reads the
// earliest time a message is due again, a ready one's due_at or a claimed
// one's claim_expires_at, and writes it, or infinity for a queue with
// neither. It takes the row FOR UPDATE SKIP LOCKED, so it never waits for
// a writer and no writer waits long for it, and it leaves a row a writer
// holds as it was. A row is so never later than a message's due time: a
// row that is too early costs a wake that finds nothing, and no wake is
// lost. Nothing but a settle moves a row later, and no trigger recomputes
// one when a message is claimed or done, which would take the row's lock
// on every message a worker runs.
//
// The table is the database's, not the service's: the statement that
// creates the settle function creates the schema and the table when they
// are missing, under a lock, and nothing drops them. SQLite has no wake
// table, since a file holds one application.

// BehaviorWakeTable is the wake table's name in its coordination schema.
const BehaviorWakeTable = "behavior_wake"

// The wake table's columns.
const (
	BehaviorWakeSchemaColumn  = "schema_name"
	BehaviorWakeQueueColumn   = "queue_name"
	BehaviorWakeDueColumn     = "next_due_at"
	BehaviorWakeUpdatedColumn = "updated_at"
)

// The functions a schema with a wake table keeps: the trigger function of
// its queue tables and the settle a worker calls.
const (
	BehaviorWakeArmFunction    = "behavior_wake_arm"
	BehaviorWakeSettleFunction = "behavior_wake_settle"
	// BehaviorWakeSettleArguments is the settle function's argument list,
	// as DROP FUNCTION names it.
	BehaviorWakeSettleArguments = "TEXT"
)

// behaviorWakeLock names the advisory lock class a writer that lowers a
// row holds with its schema's hash, and the one that creates the table.
const behaviorWakeLock = "behavior_wake"

// BehaviorWake is a schema's half of the database's wake table (#1095).
type BehaviorWake struct {
	// Schema is the coordination schema, and QuotedTable the wake table as
	// a statement names it: "coordination"."behavior_wake".
	Schema      string
	QuotedTable string

	// Queues are the behavior queues of the schema, by queue table.
	Queues []BehaviorWakeQueue
}

// BehaviorWakeQueue is one behavior queue's table and its wake trigger.
type BehaviorWakeQueue struct {
	// Origin is the queue's type, TicketDeadline, Row the table it is a
	// queue of, Ticket, and Kind what it holds (ir.BehaviorQueueDeadlines).
	Origin string
	Row    string
	Kind   string

	Table, QuotedTable string
	TriggerName        string

	// TenantScoped is a queue whose table row-level security holds to a
	// tenant, which a settle reads past.
	TenantScoped bool
}

// buildBehaviorWake builds the wake objects of schema for the coordination
// schema name, or nil for an empty name or a schema with no behavior
// queue. The name is held to the shared schema identifier rule.
func buildBehaviorWake(name string, schema *ir.Schema, tables []Table) (*BehaviorWake, error) {
	if name == "" {
		return nil, nil
	}
	if err := sqlutil.CheckSchemaIdentifier(name); err != nil {
		return nil, fmt.Errorf("outputs.sql.behaviorWake.schema: %w", err)
	}
	byName := map[string]*Table{}
	for i := range tables {
		byName[tables[i].OriginalName+"/"+tables[i].Name] = &tables[i]
	}
	wake := &BehaviorWake{Schema: name, QuotedTable: sqlutil.QuoteIdentifierAlways(name) + "." + sqlutil.QuoteIdentifierAlways(BehaviorWakeTable)}
	for _, td := range schema.Queues() {
		if td.BehaviorQueue == nil {
			continue
		}
		table := byName[td.Name+"/"+QueueTableName(td)]
		if table == nil {
			return nil, fmt.Errorf("sqlgen: behavior queue %s has no table", td.Name)
		}
		q := BehaviorWakeQueue{
			Origin:       td.Name,
			Row:          td.BehaviorQueue.Row,
			Kind:         td.BehaviorQueue.Kind,
			Table:        table.Name,
			QuotedTable:  sqlutil.QuoteIdentifierAlways(table.Name),
			TriggerName:  "trg_" + table.Name + "_wake",
			TenantScoped: table.RLS != nil,
		}
		if len(q.TriggerName) > sqlutil.PostgresIdentifierLimit {
			return nil, fmt.Errorf("sqlgen: behavior queue %s: its wake trigger %s is %d bytes, over PostgreSQL's %d-byte limit; give the table %s a shorter name (#1095)", td.Name, q.TriggerName, len(q.TriggerName), sqlutil.PostgresIdentifierLimit, q.Row)
		}
		wake.Queues = append(wake.Queues, q)
	}
	if len(wake.Queues) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(wake.Queues, func(a, b BehaviorWakeQueue) int { return strings.Compare(a.Table, b.Table) })
	return wake, nil
}

// TableSQL are the statements that create the wake table and its index of
// the rows by when they are due, each without its semicolon. EnsureSQL
// runs them when the table is missing; a database whose roles may not
// create a schema is given them ahead.
func (w *BehaviorWake) TableSQL() []string {
	return []string{
		fmt.Sprintf("CREATE TABLE %s (\n  %s TEXT NOT NULL,\n  %s TEXT NOT NULL,\n  %s TIMESTAMPTZ NOT NULL,\n  %s TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,\n  PRIMARY KEY (%s, %s)\n)",
			w.QuotedTable, BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn, BehaviorWakeDueColumn, BehaviorWakeUpdatedColumn, BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn),
		fmt.Sprintf("CREATE INDEX %s ON %s (%s)", sqlutil.QuoteIdentifierAlways(BehaviorWakeTable+"_"+BehaviorWakeDueColumn), w.QuotedTable, BehaviorWakeDueColumn),
	}
}

// ArmFunctionSQL renders the trigger function of the schema's queue
// tables: one statement, without its semicolon.
func (w *BehaviorWake) ArmFunctionSQL() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$\nBEGIN\n", sqlutil.QuoteIdentifierAlways(BehaviorWakeArmFunction))
	fmt.Fprintf(&b, "  -- Lowers the row of the written queue in %s to the message's\n", w.QuotedTable)
	b.WriteString("  -- due time, in the writer's transaction, at its commit (#1095). The row\n")
	b.WriteString("  -- is the queue's own schema's, the table's, whatever the search_path.\n")
	b.WriteString("  -- A row that is already as early is left, locked FOR KEY SHARE, which\n")
	b.WriteString("  -- writers share and a settle does not pass.\n")
	fmt.Fprintf(&b, "  PERFORM 1 FROM %s AS w\n", w.QuotedTable)
	fmt.Fprintf(&b, "    WHERE w.%s = TG_TABLE_SCHEMA::pg_catalog.text AND w.%s = TG_TABLE_NAME::pg_catalog.text\n", BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn)
	fmt.Fprintf(&b, "      AND w.%s <= NEW.%s\n    FOR KEY SHARE;\n", BehaviorWakeDueColumn, sqlutil.QuoteIdentifierAlways(ir.QueueColumnDueAt))
	b.WriteString("  IF FOUND THEN\n    RETURN NULL;\n  END IF;\n")
	b.WriteString("  -- A row that is later, or missing, is lowered under the schema's lock,\n")
	b.WriteString("  -- so writers of two queues take their rows in one order.\n")
	fmt.Fprintf(&b, "  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext(%s), pg_catalog.hashtext(TG_TABLE_SCHEMA::pg_catalog.text));\n", sqlutil.QuoteLiteral(behaviorWakeLock))
	fmt.Fprintf(&b, "  INSERT INTO %s AS w (%s, %s, %s)\n", w.QuotedTable, BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn, BehaviorWakeDueColumn)
	fmt.Fprintf(&b, "  VALUES (TG_TABLE_SCHEMA::pg_catalog.text, TG_TABLE_NAME::pg_catalog.text, NEW.%s)\n", sqlutil.QuoteIdentifierAlways(ir.QueueColumnDueAt))
	fmt.Fprintf(&b, "  ON CONFLICT (%s, %s) DO UPDATE\n", BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn)
	fmt.Fprintf(&b, "    SET %s = EXCLUDED.%s, %s = pg_catalog.clock_timestamp()\n", BehaviorWakeDueColumn, BehaviorWakeDueColumn, BehaviorWakeUpdatedColumn)
	fmt.Fprintf(&b, "    WHERE w.%s > EXCLUDED.%s;\n", BehaviorWakeDueColumn, BehaviorWakeDueColumn)
	b.WriteString("  RETURN NULL;\nEND;\n$$ LANGUAGE plpgsql")
	return b.String()
}

// TriggerSQL renders the queue table's wake trigger: a constraint trigger,
// deferred to the commit, for each message written ready or made ready.
func (q BehaviorWakeQueue) TriggerSQL() string {
	return fmt.Sprintf("CREATE CONSTRAINT TRIGGER %s\n  AFTER INSERT OR UPDATE ON %s\n  DEFERRABLE INITIALLY DEFERRED\n  FOR EACH ROW WHEN (NEW.%s = '%s') EXECUTE FUNCTION %s()",
		sqlutil.QuoteIdentifierAlways(q.TriggerName), q.QuotedTable, sqlutil.QuoteIdentifierAlways(ir.QueueColumnState), ir.QueueStateReady, sqlutil.QuoteIdentifierAlways(BehaviorWakeArmFunction))
}

// settleFunctionSQL is the settle function's CREATE OR REPLACE FUNCTION
// statement, up to its language.
func (w *BehaviorWake) settleFunctionSQL() string {
	queues := make([]string, len(w.Queues))
	var scoped []string
	for i, q := range w.Queues {
		queues[i] = sqlutil.QuoteLiteral(q.Table)
		if q.TenantScoped {
			scoped = append(scoped, sqlutil.QuoteLiteral(q.Table))
		}
	}
	state, due, expires := sqlutil.QuoteIdentifierAlways(ir.QueueColumnState), sqlutil.QuoteIdentifierAlways(ir.QueueColumnDueAt), sqlutil.QuoteIdentifierAlways(ir.QueueColumnClaimExpiresAt)
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE OR REPLACE FUNCTION %s(queue pg_catalog.text) RETURNS pg_catalog.timestamptz AS $$\nDECLARE\n", sqlutil.QuoteIdentifierAlways(BehaviorWakeSettleFunction))
	b.WriteString("  own pg_catalog.text := pg_catalog.current_schema();\n  held pg_catalog.timestamptz;\n  pending pg_catalog.timestamptz;\nBEGIN\n")
	fmt.Fprintf(&b, "  -- Moves the row of one of this schema's behavior queues in\n  -- %s to the earliest time a message of it is due\n", w.QuotedTable)
	b.WriteString("  -- again, once a worker has drained it (#1095). It answers that time,\n")
	b.WriteString("  -- or NULL for a row a writer holds or that is not there, which it leaves.\n")
	fmt.Fprintf(&b, "  IF queue IS NULL OR NOT %s THEN\n    RAISE EXCEPTION '%% is no behavior queue of %%', queue, own USING ERRCODE = 'invalid_parameter_value';\n  END IF;\n", pgIn("queue", queues))
	b.WriteString("  -- It reads the queue after it locks the row, which only a statement of\n  -- its own snapshot sees.\n")
	fmt.Fprintf(&b, "  IF pg_catalog.current_setting('transaction_isolation') %s 'read committed' THEN\n", pgOp("<>"))
	b.WriteString("    RAISE EXCEPTION 'a settle runs in a read committed transaction' USING ERRCODE = 'feature_not_supported';\n  END IF;\n")
	if len(scoped) > 0 {
		fmt.Fprintf(&b, "  -- A tenant's rows alone would hide the others' messages.\n  IF %s AND pg_catalog.current_setting('app.tenant_bypass', true) IS DISTINCT FROM 'on' THEN\n    RAISE EXCEPTION 'a settle of %% reads every tenant''s messages: set app.tenant_bypass to on', queue USING ERRCODE = 'insufficient_privilege';\n  END IF;\n", pgIn("queue", scoped))
	}
	fmt.Fprintf(&b, "  SELECT w.%s INTO held FROM %s AS w\n    WHERE w.%s %s own AND w.%s %s queue\n    FOR UPDATE SKIP LOCKED;\n", BehaviorWakeDueColumn, w.QuotedTable, BehaviorWakeSchemaColumn, pgOp("="), BehaviorWakeQueueColumn, pgOp("="))
	b.WriteString("  IF NOT FOUND THEN\n    RETURN NULL;\n  END IF;\n")
	fmt.Fprintf(&b, "  EXECUTE pg_catalog.format('SELECT pg_catalog.min(m.at) FROM (SELECT pg_catalog.min(%s) AS at FROM %%1$I WHERE %s %s ''%s'' UNION ALL SELECT pg_catalog.min(%s) FROM %%1$I WHERE %s %s ''%s'') AS m', queue) INTO pending;\n",
		due, state, pgOp("="), ir.QueueStateReady, expires, state, pgOp("="), ir.QueueStateClaimed)
	fmt.Fprintf(&b, "  pending := COALESCE(pending, 'infinity'::pg_catalog.timestamptz);\n  UPDATE %s AS w SET %s = pending, %s = pg_catalog.clock_timestamp()\n    WHERE w.%s %s own AND w.%s %s queue;\n", w.QuotedTable, BehaviorWakeDueColumn, BehaviorWakeUpdatedColumn, BehaviorWakeSchemaColumn, pgOp("="), BehaviorWakeQueueColumn, pgOp("="))
	b.WriteString("  RETURN pending;\nEND;\n$$ LANGUAGE plpgsql")
	return b.String()
}

// EnsureSQL renders the one statement that creates the coordination
// schema and the wake table when they are missing, and the settle
// function: a DO block, without its semicolon. The table is created under
// a lock, so schemas migrated at once create it once, and only when it is
// missing, so a role that may create neither a schema nor a table applies
// the statement to a database that was given both. The settle function
// takes its search_path from the schemas the statement is applied with,
// pg_temp last, as a queue-writing function does (pgDefiner), so it reads
// its own schema's queues whoever calls it; it runs with its caller's
// rights.
func (w *BehaviorWake) EnsureSQL() string {
	create := w.settleFunctionSQL()
	block, fn := dollarTag("wake", create), dollarTag("fn", create)
	schema := sqlutil.QuoteIdentifierAlways(w.Schema)
	var b strings.Builder
	fmt.Fprintf(&b, "DO %s\nDECLARE\n  path text;\nBEGIN\n", block)
	b.WriteString("  -- The wake table is the database's: every schema whose behaviors it\n  -- wakes shares it, so it is created when it is missing and never dropped\n  -- (#1095).\n")
	fmt.Fprintf(&b, "  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext(%s), 0);\n", sqlutil.QuoteLiteral(behaviorWakeLock))
	fmt.Fprintf(&b, "  IF pg_catalog.to_regnamespace(%s) IS NULL THEN\n    CREATE SCHEMA %s;\n  END IF;\n", sqlutil.QuoteLiteral(schema), schema)
	fmt.Fprintf(&b, "  IF pg_catalog.to_regclass(%s) IS NULL THEN\n", sqlutil.QuoteLiteral(w.QuotedTable))
	for _, statement := range w.TableSQL() {
		fmt.Fprintf(&b, "    %s;\n", strings.ReplaceAll(statement, "\n", "\n    "))
	}
	b.WriteString("  END IF;\n")
	b.WriteString("  -- The settle function reads this schema's queues on the schemas this\n  -- statement is applied with and pg_temp last, never on its caller's\n  -- search_path.\n")
	b.WriteString("  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path\n")
	b.WriteString("  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)\n")
	b.WriteString("  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';\n")
	b.WriteString("  IF path IS NULL THEN\n    RAISE EXCEPTION 'the search_path names no schema to create the function in';\n  END IF;\n")
	fmt.Fprintf(&b, "  EXECUTE %s%s SET search_path = %s || path || ', pg_temp';\nEND\n%s", fn, create, fn, block)
	return b.String()
}

// DropFunctionsSQL are drop.sql's statements that drop the schema's wake
// functions, each without its semicolon.
func (w *BehaviorWake) DropFunctionsSQL() []string {
	return []string{
		fmt.Sprintf("DROP FUNCTION IF EXISTS %s()", sqlutil.QuoteIdentifierAlways(BehaviorWakeArmFunction)),
		fmt.Sprintf("DROP FUNCTION IF EXISTS %s(%s)", sqlutil.QuoteIdentifierAlways(BehaviorWakeSettleFunction), BehaviorWakeSettleArguments),
	}
}

// ForgetSQL renders drop.sql's statement that deletes the rows of the
// schema's queues from the wake table, when the database has one: a DO
// block, without its semicolon. The table is the database's and stays.
func (w *BehaviorWake) ForgetSQL() string {
	queues := make([]string, len(w.Queues))
	for i, q := range w.Queues {
		queues[i] = sqlutil.QuoteLiteral(q.Table)
	}
	return fmt.Sprintf("DO $wake$\nBEGIN\n  IF pg_catalog.to_regclass(%s) IS NOT NULL THEN\n    DELETE FROM %s\n      WHERE %s = pg_catalog.current_schema() AND %s IN (%s);\n  END IF;\nEND\n$wake$",
		sqlutil.QuoteLiteral(w.QuotedTable), w.QuotedTable, BehaviorWakeSchemaColumn, BehaviorWakeQueueColumn, strings.Join(queues, ", "))
}
