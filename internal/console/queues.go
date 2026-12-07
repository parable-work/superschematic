package console

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/queueops"
	ir "github.com/parable-work/superschematic/ir"
)

// A queue's pages read its table: how many messages are in each state,
// and a page of the messages of one state, with the reads a table's rows
// take. Its writes are the operator's, `superschematic stack queue retry`
// and `drop`, from the same document (internal/queueops), which the
// migration runner runs.

// QueueStates are the states of a queue's messages the console reads, in
// the order it shows them: waiting, claimed by a worker, handled, and dead.
var QueueStates = []string{ir.QueueStateReady, ir.QueueStateClaimed, ir.QueueStateDone, ir.QueueStateDead}

// QueueCounts is how many messages of a queue are in each state, as GET
// /api/queues/{service}/{queue} answers it.
type QueueCounts struct {
	Version int `json:"version"`
	Queue
	// Counts are the number of messages in each state of QueueStates.
	Counts map[string]int64 `json:"counts"`
}

// queueRead writes the read of a queue's counts: one row, a JSON array of
// the count of each state of QueueStates, in a JSON array as a table's
// row is.
func queueRead(service, dialectName, table string) (readDocument, error) {
	d, err := dialectOf(dialectName)
	if err != nil {
		return readDocument{}, err
	}
	array := "jsonb_build_array"
	if d.sqlite {
		array = "json_array"
	}
	counts := make([]string, len(QueueStates))
	for i, state := range QueueStates {
		counts[i] = fmt.Sprintf("count(CASE WHEN %s = %s THEN 1 END)", qualified(ir.QueueColumnState), sqlutil.QuoteLiteral(state))
	}
	row := array + "(" + array + "(" + strings.Join(counts, ", ") + "))"
	if !d.sqlite {
		row += "::text"
	}
	doc := readDocument{Version: ReadVersion, Service: service, Rows: "SELECT " + row + " FROM " + quote(table) + " AS " + rowAlias}
	if d.sqlite {
		doc.Dialect = "sqlite"
	}
	return doc, nil
}

// readCounts reads what the runner printed for queueRead.
func readCounts(service string, data []byte) (map[string]int64, error) {
	var result readResult
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("the migration runner's read of %s: %w", service, err)
	}
	if result.Version != ReadVersion || result.Service != service || len(result.Rows) != 1 {
		return nil, fmt.Errorf("the migration runner's read of %s is not one row of version %d", service, ReadVersion)
	}
	var chunks [][]int64
	if err := json.Unmarshal(result.Rows[0], &chunks); err != nil || len(chunks) != 1 || len(chunks[0]) != len(QueueStates) {
		return nil, fmt.Errorf("the migration runner's read of %s: the counts %s", service, result.Rows[0])
	}
	counts := map[string]int64{}
	for i, state := range QueueStates {
		counts[state] = chunks[0][i]
	}
	return counts, nil
}

// messagesRead is the read of a page of the messages of queue in state: a
// read of its table with the condition of the state, ordered by when each
// was enqueued unless the page orders it otherwise.
func messagesRead(q Queue, dialectName string, table Table, state string, page Page) (*readOf, error) {
	if !slices.Contains(QueueStates, state) {
		return nil, fmt.Errorf("state %q: want one of %s", state, strings.Join(QueueStates, ", "))
	}
	if page.Order == "" && slices.ContainsFunc(table.Columns, func(c Column) bool { return c.Name == ir.QueueColumnCreatedAt && c.Sortable }) {
		page.Order = ir.QueueColumnCreatedAt
	}
	return buildRead(q.Service, dialectName, table, page, qualified(ir.QueueColumnState)+" = "+sqlutil.QuoteLiteral(state))
}

// QueueWrite is the body of a retry or a drop: the IDs of the dead
// messages, or all of them.
type QueueWrite struct {
	IDs []string `json:"ids,omitempty"`
	All bool     `json:"all,omitempty"`
}

// queueDocument writes the queue document of a retry or a drop of the dead
// messages body names, as stack queue writes it: the statements of the
// queue's table, its key's columns for a queue that keeps one ready message
// per key (D80), in the dialect of its database.
func queueDocument(schema *ir.Schema, q Queue, dialectName string, op queueops.Operation, body QueueWrite) (queueops.Request, []byte, error) {
	td := schema.Types[q.Queue]
	if td == nil || td.Queue == nil {
		return queueops.Request{}, nil, fmt.Errorf("%s declares no queue %s", q.Service, q.Queue)
	}
	req := queueops.Request{Service: q.Service, Queue: q.Queue, Operation: op, All: body.All, Keys: sqlutil.QueueKeyColumns(td), Table: q.Table}
	switch dialectName {
	case "", "postgres":
		req.Dialect = queueops.Postgres
	case "sqlite":
		// A retry or a drop names no message column; only a listing does.
		req.Dialect = queueops.SQLite
	default:
		return queueops.Request{}, nil, fmt.Errorf("the console retries and drops a queue's messages on Postgres and SQLite, not on %s", dialectName)
	}
	for _, id := range body.IDs {
		normal, err := queueops.NormalizeID(id)
		if err != nil {
			return queueops.Request{}, nil, err
		}
		if !slices.Contains(req.IDs, normal) {
			req.IDs = append(req.IDs, normal)
		}
	}
	doc, err := queueops.Document(req)
	return req, doc, err
}
