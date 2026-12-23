package rules_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
	rulespostgres "github.com/parable-work/superschematic/runtime/rules/go/postgres"
	rulessqlite "github.com/parable-work/superschematic/runtime/rules/go/sqlite"
)

// Soft deletes of more than one row (#1360) over a real database of each
// dialect, as rules-soft-deletes.test.ts runs them: the walks above and
// below a row, a delete that takes the rows below along, their restore, the
// deadline that purges them, and the change a delete is heard as. The core
// is one this test writes, ptHostsNest, which asks and writes as Tree does
// and holds no rule of its own: the pages below a page go with it, marked
// with its key, and come back by the mark.

const (
	ptHostsNow = int64(1_800_000_000_000)
	ptHostsDue = ptHostsNow + 30*86_400_000
)

var (
	ptHostsWren = rules.Caller{Subject: "wren"}
)

// ptHostsLayout is Page, soft-deletable, its parent a page, and Plain, a
// table with no soft delete.
func ptHostsLayout() *rules.Layout {
	text := func(name, field, column string) rules.Column {
		return rules.Column{Field: field, Column: column, Type: "string"}
	}
	key := rules.Column{Field: "id", Column: "id", Type: "string"}
	return &rules.Layout{Types: map[string]*rules.Table{
		"Page": {
			Type: "Page", Table: "page", Key: key, Version: "_version", Live: &rules.Live{Column: "deleted_at"},
			Own:       []rules.Column{text("", "parentId", "parent_id"), text("", "title", "title")},
			UpdatedAt: "updated_at",
			Uses: []rules.Use{{
				ID: "Nest", Behavior: "Nest", Member: "nest",
				Fields:     []rules.OwnedField{{Name: "deletedWith", Column: text("", "nestDeletedWith", "nest_deleted_with")}},
				Operations: []rules.Operation{{Name: "ask"}},
				Tables: []rules.SubTable{{
					Name: "notes", Table: "page_nest_notes", Row: "page_id",
					Key:    rules.OwnedField{Name: "name", Column: text("", "name", "name")},
					Fields: []rules.OwnedField{{Name: "body", Column: text("", "body", "body")}},
				}},
			}},
			Deadlines:   &rules.Deadlines{Queue: "PageDeadline", Table: "page_deadline_queue", RowKey: "row_key", Use: "use_id", Name: "name", At: "at", Payload: "payload"},
			Changes:     &rules.Changes{Queue: "PageChange", Table: "page_change_queue", RowKey: "row_key", Write: "write", At: "at", Before: "before", After: "after"},
			SearchQueue: "PageSearch",
			Spec:        rules.TypeSpec{Name: "Page", Uses: []rules.UseSpec{{Behavior: "Nest"}}},
		},
		"Plain": {
			Type: "Plain", Table: "plain", Key: key, Version: "_version",
			Own:  []rules.Column{text("", "parentId", "parent_id")},
			Spec: rules.TypeSpec{Name: "Plain"},
		},
	}}
}

// ptHostsNest is Nest as a core: at most maxRows rows a purge takes, all
// when 0, and restoreOwn, when set, what it lands on a restored row's own
// fields beside the patch.
type ptHostsNest struct {
	maxRows    int
	restoreOwn map[string]json.RawMessage
	refuse     *rules.Refusal
}

func (ptHostsNest) Declarations() ([]rules.Declaration, error) {
	return []rules.Declaration{{Name: "Nest", Purges: []string{"purge"}}}, nil
}

func (ptHostsNest) Check(specs []rules.TypeSpec) ([]*rules.Refusal, error) {
	return make([]*rules.Refusal, len(specs)), nil
}

func (n ptHostsNest) Run(_ rules.TypeSpec, command rules.Command, answers rules.Answers) (rules.Step, error) {
	if n.refuse != nil {
		return rules.Step{Done: &rules.Outcome{Refused: n.refuse}}, nil
	}
	action := command.Action
	same := func(a, b rules.ReadRequest) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	}
	// An answer to a request, made under every lock held, as the core asks.
	answered := func(request rules.ReadRequest) *rules.Answer {
		for i := range answers.Reads {
			if answers.Reads[i].Held == len(answers.Locks) && same(answers.Reads[i].Request, request) {
				return &answers.Reads[i].Answer
			}
		}
		return nil
	}
	changed := func(set rules.ChangeSet) (rules.Step, error) {
		if set.Result == nil {
			set.Result = json.RawMessage(`null`)
		}
		return rules.Step{Done: &rules.Outcome{Changed: &set}}, nil
	}
	refused := func(code rules.Code, status int, message string) (rules.Step, error) {
		return rules.Step{Done: &rules.Outcome{Refused: &rules.Refusal{Code: code, Status: status, Class: "EngineError", Message: message}}}, nil
	}
	ref := func(key string) rules.RowRef { return rules.RowRef{Type: "Page", Key: &key} }
	switch action.Kind {
	case rules.ActionCreate:
		create := rules.ChangeSet{Rows: []rules.RowWrite{{Kind: rules.RowCreate, Type: "Page", Key: &action.ID, Own: action.Own}}}
		var parent string
		if json.Unmarshal(action.Own["parentId"], &parent) != nil {
			return changed(create)
		}
		if len(answers.Locks) == 0 {
			return rules.Step{Lock: []string{"Nest/" + parent}}, nil
		}
		asked := rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: parent}
		switch answer := answered(asked); {
		case answer == nil:
			return rules.Step{Read: []rules.ReadRequest{asked}}, nil
		case answer.Row == nil:
			return refused(rules.CodeVetoed, 422, "the parent is not live")
		}
		return changed(create)
	case rules.ActionOperation:
		var requests []rules.ReadRequest
		if err := json.Unmarshal(action.Params, &requests); err != nil {
			return rules.Step{}, err
		}
		if len(answers.Locks) == 0 {
			return rules.Step{Lock: []string{"Nest/ask"}}, nil
		}
		if len(answers.Reads) == 0 {
			return rules.Step{Read: requests}, nil
		}
		asked := "asked"
		return changed(rules.ChangeSet{Rows: []rules.RowWrite{{Kind: rules.RowCreate, Type: "Page", Key: &asked}}})
	}
	key := action.Key
	deleted := action.Kind == rules.ActionRestore || action.Kind == rules.ActionDeadline
	if (action.Kind == rules.ActionDelete || action.Kind == rules.ActionRestore) && len(answers.Locks) == 0 {
		return rules.Step{Lock: []string{"Nest/" + key}}, nil
	}
	asked := rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: key, Deleted: deleted}
	own := answered(asked)
	if own == nil {
		return rules.Step{Read: []rules.ReadRequest{asked}}, nil
	}
	if action.Kind == rules.ActionChange {
		if own.Row != nil {
			return changed(rules.ChangeSet{})
		}
		return changed(rules.ChangeSet{Rows: []rules.RowWrite{{Kind: rules.RowGone, Type: "Page", Key: &key, Keeps: []rules.DeadlineRef{{UseID: "Nest", Name: "purge"}}}}})
	}
	if own.Row == nil {
		if action.Kind == rules.ActionDeadline {
			return changed(rules.ChangeSet{})
		}
		return refused(rules.CodeNotFound, 404, "Page "+key+" does not exist")
	}
	walk := rules.ReadRequest{Kind: rules.ReadKindBelow, Type: "Page", Field: "parentId", Key: key, Depth: 256, Limit: 5001, Deleted: deleted}
	page := answered(walk)
	if page == nil {
		return rules.Step{Read: []rules.ReadRequest{walk}}, nil
	}
	below := slices.Clone(page.Linked.Rows)
	purge := func(kind rules.DeadlineChangeKind, of string, at int64) rules.DeadlineChange {
		return rules.DeadlineChange{Kind: kind, Row: ref(of), UseID: "Nest", Name: "purge", At: at, Payload: json.RawMessage(`null`)}
	}
	var out rules.ChangeSet
	mark, _ := json.Marshal(key)
	switch action.Kind {
	case rules.ActionDelete:
		// Every row below is locked, and what is below read again, until
		// none is new.
		held := map[string]bool{}
		for _, lock := range answers.Locks {
			held[lock] = true
		}
		var missing []string
		for _, each := range below {
			if lock := "Nest/" + each.Key; !held[lock] {
				missing = append(missing, lock)
			}
		}
		if len(missing) > 0 {
			return rules.Step{Lock: missing}, nil
		}
		slices.Reverse(below)
		for _, each := range below {
			out.Rows = append(out.Rows, rules.RowWrite{Kind: rules.RowDelete, Type: "Page", Key: &each.Key, ExpectedVersion: each.Row.Version, Owned: map[string]map[string]json.RawMessage{"Nest": {"deletedWith": mark}}})
		}
		out.Rows = append(out.Rows, rules.RowWrite{Kind: rules.RowDelete, Type: "Page", Key: &key, ExpectedVersion: own.Row.Version})
		out.Deadlines = []rules.DeadlineChange{purge(rules.DeadlineArm, key, command.Now+ptHostsDue-ptHostsNow)}
	case rules.ActionRestore:
		landed := maps.Clone(action.Patch)
		if landed == nil {
			landed = map[string]json.RawMessage{}
		}
		maps.Copy(landed, n.restoreOwn)
		out.Rows = []rules.RowWrite{{Kind: rules.RowRestore, Type: "Page", Key: &key, ExpectedVersion: own.Row.Version, Own: landed}}
		out.Deadlines = []rules.DeadlineChange{purge(rules.DeadlineClear, key, 0)}
		for _, each := range below {
			if string(each.Row.Owned["Nest"]["deletedWith"]) != string(mark) {
				continue
			}
			out.Rows = append(out.Rows, rules.RowWrite{Kind: rules.RowRestore, Type: "Page", Key: &each.Key, ExpectedVersion: each.Row.Version, Owned: map[string]map[string]json.RawMessage{"Nest": {"deletedWith": json.RawMessage(`null`)}}})
			out.Deadlines = append(out.Deadlines, purge(rules.DeadlineClear, each.Key, 0))
		}
	case rules.ActionDeadline:
		slices.Reverse(below)
		stays := n.maxRows > 0 && len(below) > n.maxRows
		if stays {
			below = below[:n.maxRows]
			out.Deadlines = []rules.DeadlineChange{purge(rules.DeadlineArm, key, command.Now)}
		} else {
			below = append(below, rules.KeyedRow{Key: key, Row: *own.Row})
		}
		for _, each := range below {
			out.Rows = append(out.Rows, rules.RowWrite{Kind: rules.RowPurge, Type: "Page", Key: &each.Key, ExpectedVersion: each.Row.Version})
		}
	default:
		return rules.Step{}, fmt.Errorf("nest runs no %s", action.Kind)
	}
	return changed(out)
}

// ptHostsTables creates the tables as sqlgen writes them, each with a
// tenant's column when tenant.
func ptHostsTables(t *testing.T, db *rulestest.DB, tenant bool) {
	t.Helper()
	c := db.ColumnTypes()
	of, id := "", "TEXT"
	if tenant {
		of = "tenant_id TEXT NOT NULL, "
		if db.Dialect == rules.DialectPostgres {
			of = "tenant_id UUID NOT NULL, "
		}
	}
	db.Exec(t, fmt.Sprintf(`CREATE TABLE page (%sid %s, parent_id %s REFERENCES page (id) ON DELETE CASCADE, title %s, nest_deleted_with %s, deleted_at %s, deleted_by %s, updated_at %s, _version %s)`,
		of, c.Key, id, c.Text, c.Text, c.Timestamp, c.Text, c.Timestamp, c.Version))
	db.Exec(t, `CREATE INDEX idx_page_parent ON page (parent_id)`)
	db.Exec(t, fmt.Sprintf(`CREATE TABLE plain (id %s, parent_id %s, _version %s)`, c.Key, c.Text, c.Version))
	db.Exec(t, fmt.Sprintf(`CREATE TABLE page_nest_notes (%spage_id TEXT NOT NULL REFERENCES page (id) ON DELETE CASCADE, name TEXT NOT NULL, body TEXT, UNIQUE (page_id, name))`, of))
	for _, ddl := range append(db.BumpVersion("page"), db.DeadlineQueue("page_deadline_queue", "TEXT")...) {
		db.Exec(t, ddl)
	}
	if tenant {
		// Added after the queue's own DDL, whose arms name it.
		db.Exec(t, `ALTER TABLE page_deadline_queue ADD COLUMN `+strings.Replace(strings.TrimSuffix(of, ", "), " NOT NULL", "", 1))
	}
}

// ptHostsPage inserts a page; with is nil for a live one, and else the mark
// of a deleted one, "" for none.
func ptHostsPage(t *testing.T, db *rulestest.DB, id, parent string, with *string) {
	t.Helper()
	var above, mark, at, by any
	if parent != "" {
		above = parent
	}
	if with != nil {
		at, by = db.Timestamp(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), "ada"
		if *with != "" {
			mark = *with
		}
	}
	db.Exec(t, fmt.Sprintf(`INSERT INTO page (id, parent_id, title, nest_deleted_with, deleted_at, deleted_by) VALUES (%s, %s, %s, %s, %s, %s)`, db.P(1), db.P(2), db.P(3), db.P(4), db.P(5), db.P(6)),
		id, above, "Page "+id, mark, at, by)
}

// ptHostsTree inserts a over b and c, b over d and e, d over f.
func ptHostsTree(t *testing.T, db *rulestest.DB, with *string) {
	t.Helper()
	db.Exec(t, `DELETE FROM page_deadline_queue`)
	db.Exec(t, `DELETE FROM page_nest_notes`)
	db.Exec(t, `DELETE FROM page`)
	for _, row := range [][2]string{{"a", ""}, {"b", "a"}, {"c", "a"}, {"d", "b"}, {"e", "b"}, {"f", "d"}} {
		ptHostsPage(t, db, row[0], row[1], with)
	}
}

// ptHostsColumn is the first column of a query's rows, joined by spaces, a
// NULL as -.
func ptHostsColumn(t *testing.T, db *rulestest.DB, text string) string {
	t.Helper()
	var out []string
	for _, row := range db.Rows(t, text) {
		if row[0] == nil {
			out = append(out, "-")
		} else {
			out = append(out, fmt.Sprint(row[0]))
		}
	}
	return strings.Join(out, " ")
}

const (
	ptHostsLive  = `SELECT id FROM page WHERE deleted_at IS NULL ORDER BY id`
	ptHostsAll   = `SELECT id FROM page ORDER BY id`
	ptHostsArmed = `SELECT row_key || '/' || name FROM page_deadline_queue ORDER BY row_key, name`
)

func ptHostsWant(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func ptHostsHost(core rules.Core) rules.Host {
	return rules.Host{Core: core, Layout: ptHostsLayout(), Now: func() int64 { return ptHostsNow }}
}

func ptHostsStamp(db *rulestest.DB) *rules.ExecuteOptions {
	return &rules.ExecuteOptions{SoftDelete: map[string]any{"deleted_at": db.Timestamp(time.UnixMilli(ptHostsNow)), "deleted_by": "wren"}}
}

func ptHostsDelete(t *testing.T, db *rulestest.DB, host rules.Host, key string) error {
	t.Helper()
	return inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) error {
		return rules.RunDelete(context.Background(), host, "Page", key, ptHostsWren, ptHostsStamp(db))
	})
}

func ptHostsPurge(t *testing.T, db *rulestest.DB, host rules.Host, key, name string, at int64) (*rules.DeadlineRun, error) {
	t.Helper()
	var run *rules.DeadlineRun
	err := inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) (err error) {
		run, err = rules.RunDeadline(context.Background(), host, "Page", rules.Deadline{Key: key, UseID: "Nest", Name: name, At: at, Payload: json.RawMessage(`null`)}, ptHostsWren, nil, nil)
		return err
	})
	return run, err
}

// ptHostsAsk answers reads through the adapter, as a core that asks them
// under a lock does.
func ptHostsAsk(t *testing.T, db *rulestest.DB, host rules.Host, request rules.ReadRequest) (rules.Answer, error) {
	t.Helper()
	core := &scripted{steps: []rules.Step{{Read: []rules.ReadRequest{request}}, {Done: &rules.Outcome{Changed: &rules.ChangeSet{}}}}}
	host.Core = core
	err := inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) error {
		_, err := rules.RunOperation(context.Background(), host, "Page", "a", "Nest", "ask", nil, ptHostsWren, nil)
		return err
	})
	if err != nil {
		return rules.Answer{}, err
	}
	return core.answers[1].Reads[0].Answer, nil
}

func TestPtHostsAWalkAnswersTheRowsBelowAndAboveARow(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, false)
		ptHostsTree(t, db, nil)
		ptHostsPage(t, db, "x", "", nil)
		walk := func(host rules.Host, request rules.ReadRequest) string {
			t.Helper()
			if request.Kind == "" {
				request.Kind = rules.ReadKindBelow
			}
			if request.Type == "" {
				request.Type = "Page"
			}
			request.Field = "parentId"
			if request.Depth == 0 {
				request.Depth = 64
			}
			if request.Limit == 0 && request.Kind == rules.ReadKindBelow {
				request.Limit = 100
			}
			answer, err := ptHostsAsk(t, db, host, request)
			if err != nil {
				t.Fatalf("%+v: %v", request, err)
			}
			var out []string
			for _, row := range answer.Linked.Rows {
				out = append(out, fmt.Sprintf("%s%d", row.Key, row.Depth))
			}
			if answer.Linked.More {
				out = append(out, "...")
			}
			return strings.Join(out, " ")
		}
		plain := ptHostsHost(nil)
		above := rules.ReadKindAbove
		check := func(request rules.ReadRequest, want string) {
			t.Helper()
			ptHostsWant(t, string(jsonOf(t, request)), walk(plain, request), want)
		}
		check(rules.ReadRequest{Key: "a"}, "b1 c1 d2 e2 f3")
		check(rules.ReadRequest{Key: "a", Depth: 2}, "b1 c1 d2 e2")
		check(rules.ReadRequest{Key: "a", Limit: 2}, "b1 c1 ...")
		check(rules.ReadRequest{Key: "a", Limit: 2, Cursor: &rules.Cursor{Depth: 1, Key: "c"}}, "d2 e2 ...")
		check(rules.ReadRequest{Key: "a", Limit: 2, Cursor: &rules.Cursor{Depth: 2, Key: "e"}}, "f3")
		check(rules.ReadRequest{Key: "x"}, "")
		check(rules.ReadRequest{Key: "none"}, "")
		check(rules.ReadRequest{Key: "a", Deleted: true}, "")
		check(rules.ReadRequest{Type: "Plain", Key: "a", Deleted: true}, "")
		check(rules.ReadRequest{Type: "Gone", Key: "a"}, "")
		check(rules.ReadRequest{Kind: above, Key: "f"}, "d1 b2 a3")
		check(rules.ReadRequest{Kind: above, Key: "f", Depth: 2}, "d1 b2")
		check(rules.ReadRequest{Kind: above, Key: "a"}, "")

		// The caller's filters keep the answer and never the walk.
		except := func(hidden string) func(context.Context, string, *[]any, int) ([]string, error) {
			return func(_ context.Context, _ string, args *[]any, offset int) ([]string, error) {
				*args = append(*args, hidden)
				return []string{`"page"."id" <> ` + db.P(offset+1)}, nil
			}
		}
		filtered := ptHostsHost(nil)
		filtered.ReadFilter, filtered.WriteFilter = except("b"), except("d")
		ptHostsWant(t, "what the caller reads", walk(filtered, rules.ReadRequest{Key: "a", AsCaller: true, Limit: 3, Cursor: &rules.Cursor{Depth: 1, Key: "b"}}), "c1 d2 e2 ...")
		ptHostsWant(t, "what the caller writes", walk(filtered, rules.ReadRequest{Key: "a", AsCaller: true, Write: true}), "b1 c1 e2 f3")
		ptHostsWant(t, "what the caller reads above", walk(filtered, rules.ReadRequest{Kind: above, Key: "f", AsCaller: true}), "d1 a3")
		if answer, err := ptHostsAsk(t, db, filtered, rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: "d", AsCaller: true, Write: true}); err != nil || answer.Row != nil {
			t.Errorf("a row the caller may not write = %+v, %v", answer.Row, err)
		}
		if answer, err := ptHostsAsk(t, db, filtered, rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: "b", AsCaller: true, Write: true}); err != nil || answer.Row == nil {
			t.Errorf("a row the caller may write and not read = %+v, %v", answer.Row, err)
		}
		unfit := func(host rules.Host, request rules.ReadRequest, message string) {
			t.Helper()
			_, err := ptHostsAsk(t, db, host, request)
			wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: message})
		}
		unfit(filtered, rules.ReadRequest{Kind: rules.ReadKindBelow, Type: "Page", Field: "parentId", Key: "a", Depth: 1, Limit: 1, Write: true}, "rules: a read of Page to write names no caller to write as (#1360)")
		filtered.WriteFilter = nil
		unfit(filtered, rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: "a", AsCaller: true, Write: true}, "rules: the host filters what its caller reads of Page and gives no WriteFilter for what it writes (#1360)")
		unfit(plain, rules.ReadRequest{Kind: rules.ReadKindBelow, Type: "Page", Field: "ownerId", Key: "a", Depth: 1, Limit: 1}, "rules: Page has no own field ownerId in the behaviors' layout")

		// Live rows alone, or deleted ones, whichever the walk's own row is.
		db.Exec(t, `UPDATE page SET deleted_at = '2026-01-01T00:00:00.000Z' WHERE id IN ('d', 'a')`)
		check(rules.ReadRequest{Key: "a"}, "b1 c1 e2")
		check(rules.ReadRequest{Key: "b", Deleted: true}, "d1")
		check(rules.ReadRequest{Kind: above, Key: "d"}, "b1")
		check(rules.ReadRequest{Kind: above, Key: "f"}, "")
		for key, want := range map[string]bool{"a": true, "b": false} {
			if answer, err := ptHostsAsk(t, db, plain, rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: key, Deleted: true}); err != nil || (answer.Row != nil) != want {
				t.Errorf("the deleted row %s = %+v, %v", key, answer.Row, err)
			}
		}

		// A cycle: below never answers a row twice nor its own, and above
		// runs to its depth.
		db.Exec(t, `UPDATE page SET deleted_at = NULL`)
		db.Exec(t, `UPDATE page SET parent_id = 'f' WHERE id = 'a'`)
		check(rules.ReadRequest{Key: "a", Depth: 1000}, "b1 c1 d2 e2 f3")
		check(rules.ReadRequest{Key: "d", Depth: 1000}, "f1 a2 b3 c3 e4")
		check(rules.ReadRequest{Kind: above, Key: "a", Depth: 6}, "f1 d2 b3 a4 f5 d6")
		db.Exec(t, `UPDATE page SET parent_id = 'a' WHERE id = 'a'`)
		check(rules.ReadRequest{Key: "a"}, "b1 c1 d2 e2 f3")
	})
}

func TestPtHostsADeleteStampsEveryRowItTakesAndARestoreBringsThemBack(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, false)
		ptHostsTree(t, db, nil)
		db.Exec(t, `INSERT INTO page_nest_notes (page_id, name, body) VALUES ('d', 'n', 'kept')`)
		for _, row := range []string{"a", "d"} {
			db.Exec(t, `INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('`+row+`', 'Nest', 'remind', 5)`)
		}
		host := ptHostsHost(ptHostsNest{})
		if err := ptHostsDelete(t, db, host, "d"); err != nil {
			t.Fatal(err)
		}
		if err := ptHostsDelete(t, db, host, "a"); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the live rows", ptHostsColumn(t, db, ptHostsLive), "")
		ptHostsWant(t, "the marks", ptHostsColumn(t, db, `SELECT nest_deleted_with FROM page ORDER BY id`), "- a a - a d")
		ptHostsWant(t, "who deleted", ptHostsColumn(t, db, `SELECT DISTINCT deleted_by FROM page`), "wren")
		ptHostsWant(t, "the times", ptHostsColumn(t, db, `SELECT COUNT(DISTINCT deleted_at) FROM page`), "1")
		ptHostsWant(t, "the versions", ptHostsColumn(t, db, `SELECT DISTINCT _version FROM page`), "2")
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "a/purge d/purge")
		ptHostsWant(t, "the notes", ptHostsColumn(t, db, `SELECT body FROM page_nest_notes`), "kept")

		restore := func(key string, patch map[string]any, opts *rules.ExecuteOptions) error {
			return inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) error {
				return rules.RunRestore(context.Background(), host, "Page", key, patch, ptHostsWren, opts)
			})
		}
		if err := restore("a", map[string]any{"title": "Back"}, &rules.ExecuteOptions{RestoreClears: []string{"deleted_by"}}); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the live rows", ptHostsColumn(t, db, ptHostsLive), "a b c e")
		ptHostsWant(t, "the titles", ptHostsColumn(t, db, `SELECT title FROM page WHERE deleted_at IS NULL ORDER BY id`), "Back Page b Page c Page e")
		ptHostsWant(t, "who deleted", ptHostsColumn(t, db, `SELECT deleted_by FROM page ORDER BY id`), "- - - wren - wren")
		ptHostsWant(t, "the marks", ptHostsColumn(t, db, `SELECT nest_deleted_with FROM page ORDER BY id`), "- - - - - d")
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "d/purge")
		for _, key := range []string{"a", "none"} {
			if refusal := refusalOf(t, restore(key, nil, nil)); refusal.Code != rules.CodeNotFound {
				t.Errorf("a restore of %s = %+v, want not_found", key, refusal)
			}
		}

		// Held to another version than the row has.
		wrong, right := int64(9), int64(2)
		if err := restore("d", nil, &rules.ExecuteOptions{ExpectedVersion: &wrong}); !errors.Is(err, rules.ErrVersionConflict) {
			t.Errorf("a restore at another version = %v, want a version conflict", err)
		}
		if err := restore("d", nil, &rules.ExecuteOptions{ExpectedVersion: &right, NowColumns: []string{"updated_at"}}); err != nil {
			t.Fatal(err)
		}
		// One that writes no own field leaves updated_at, and one names an
		// owned field is refused.
		ptHostsWant(t, "updated_at", ptHostsColumn(t, db, `SELECT updated_at FROM page WHERE id = 'd'`), "-")
		if refusal := refusalOf(t, restore("d", map[string]any{"nestDeletedWith": "z"}, nil)); refusal.Code != rules.CodeInvalidInstance {
			t.Errorf("a restore whose patch names an owned field = %+v", refusal)
		}

		// The caller's encoded columns are bound, but a field the core set
		// otherwise.
		none := ""
		ptHostsTree(t, db, &none)
		host.Core = ptHostsNest{restoreOwn: map[string]json.RawMessage{"parentId": json.RawMessage(`null`)}}
		if err := restore("b", map[string]any{"title": "plain", "parentId": "c"}, &rules.ExecuteOptions{OwnColumns: map[string]any{"title": "encoded", "parent_id": "c"}, NowColumns: []string{"updated_at"}}); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the restored row", ptHostsColumn(t, db, `SELECT title || '/' || COALESCE(parent_id, '-') || '/' || deleted_by || '/' || CASE WHEN updated_at IS NULL THEN 'unstamped' ELSE 'stamped' END FROM page WHERE id = 'b'`), "encoded/-/ada/stamped")
	})
}

func TestPtHostsADuePurgeDeletesTheDeletedRowsForGood(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, false)
		host := ptHostsHost(ptHostsNest{})
		ptHostsTree(t, db, nil)
		db.Exec(t, `INSERT INTO page_nest_notes (page_id, name) VALUES ('d', 'n')`)
		if err := errors.Join(ptHostsDelete(t, db, host, "d"), ptHostsDelete(t, db, host, "a")); err != nil {
			t.Fatal(err)
		}
		// By a worker's claim, whose message the unit spends.
		const token = "00000000-0000-4000-8000-000000000001"
		db.Exec(t, `UPDATE page_deadline_queue SET state = 'claimed', claim_token = '`+token+`' WHERE row_key = 'a'`)
		id := ptHostsColumn(t, db, `SELECT CAST(id AS TEXT) FROM page_deadline_queue WHERE row_key = 'a'`)
		err := inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) error {
			run, err := rules.RunDeadline(context.Background(), host, "Page", rules.Deadline{Key: "a", UseID: "Nest", Name: "purge", At: ptHostsDue}, ptHostsWren, &rules.Claim{ID: id, Token: token}, nil)
			if err == nil && !run.Ran {
				t.Errorf("the purge ran nothing: %+v", run)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows", ptHostsColumn(t, db, ptHostsAll), "")
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "")
		ptHostsWant(t, "the notes", ptHostsColumn(t, db, `SELECT name FROM page_nest_notes`), "")

		// Past its most rows it stays armed on the row, and the next one ends it.
		ptHostsTree(t, db, nil)
		if err := ptHostsDelete(t, db, host, "a"); err != nil {
			t.Fatal(err)
		}
		host.Core = ptHostsNest{maxRows: 3}
		if _, err := ptHostsPurge(t, db, host, "a", "purge", ptHostsDue); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows", ptHostsColumn(t, db, ptHostsAll), "a b c")
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "a/purge")
		if _, err := ptHostsPurge(t, db, host, "a", "purge", ptHostsDue); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows", ptHostsColumn(t, db, ptHostsAll), "")

		// Of a row that is live again, or gone, it writes nothing and
		// spends its message.
		ptHostsPage(t, db, "a", "", nil)
		for _, key := range []string{"a", "z"} {
			db.Exec(t, `INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('`+key+`', 'Nest', 'purge', 5)`)
			if run, err := ptHostsPurge(t, db, host, key, "purge", 5); err != nil || !run.Ran {
				t.Errorf("a purge of %s = %+v, %v", key, run, err)
			}
		}
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "")
		ptHostsWant(t, "the live rows", ptHostsColumn(t, db, ptHostsLive), "a")

		// The change a delete is heard as keeps the purge a deleted row
		// holds, and clears all when no row is there.
		if err := ptHostsDelete(t, db, host, "a"); err != nil {
			t.Fatal(err)
		}
		db.Exec(t, `INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('a', 'Nest', 'remind', 5), ('z', 'Nest', 'remind', 5), ('z', 'Nest', 'purge', 5)`)
		for _, key := range []string{"a", "z"} {
			err := inTx(t, db, host, nil, func(host rules.Host, _ *rulestest.Tx) error {
				_, err := rules.RunChange(context.Background(), host, "Page", rules.Change{Key: key, Write: "delete", At: ptHostsNow}, ptHostsWren, nil, nil)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "a/purge")

		// One the core refuses as not_found keeps its message while the
		// deleted row is there, and any other deadline of it is spent.
		db.Exec(t, `INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('a', 'Nest', 'remind', 5)`)
		host.Core = ptHostsNest{refuse: &rules.Refusal{Code: rules.CodeNotFound, Status: 404, Class: "EngineError", Message: "Folder f does not exist"}}
		if _, err := ptHostsPurge(t, db, host, "a", "purge", ptHostsDue); err == nil {
			t.Error("a purge refused as not_found was spent while its row is there")
		}
		if run, err := ptHostsPurge(t, db, host, "a", "remind", 5); err != nil || run.Why != rules.WhyGone {
			t.Errorf("a reminder of a deleted row = %+v, %v", run, err)
		}
		ptHostsWant(t, "the armings", ptHostsColumn(t, db, ptHostsArmed), "a/purge")
	})
}

func TestPtHostsAThousandRowsAreDeletedRestoredAndPurgedInOneCommandEach(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, false)
		ptHostsPage(t, db, "a", "", nil)
		for at := 0; at < 1000; at += 100 {
			rows := make([]string, 100)
			for i := range rows {
				parent := "a"
				if n := at + i - 100; n >= 0 {
					parent = fmt.Sprintf("r%04d", n)
				}
				rows[i] = fmt.Sprintf("('r%04d', '%s')", at+i, parent)
			}
			db.Exec(t, `INSERT INTO page (id, parent_id) VALUES `+strings.Join(rows, ", "))
		}
		var units [][]rules.Statement
		run := func(fn func(host rules.Host) error) {
			t.Helper()
			var rec *recorded
			err := inTx(t, db, ptHostsHost(ptHostsNest{}), func(_ *rulestest.Tx, store rules.Store) rules.Store {
				var wrapped *recording
				wrapped, rec = record(store)
				return wrapped
			}, func(host rules.Host, _ *rulestest.Tx) error { return fn(host) })
			if err != nil {
				t.Fatal(err)
			}
			units = append(units, rec.applied...)
		}
		ctx := context.Background()
		remove := func(host rules.Host) error {
			return rules.RunDelete(ctx, host, "Page", "a", ptHostsWren, ptHostsStamp(db))
		}
		count := func(text string) string { return ptHostsColumn(t, db, text) }
		run(remove)
		ptHostsWant(t, "the live rows", count(ptHostsLive), "")
		run(func(host rules.Host) error {
			return rules.RunRestore(ctx, host, "Page", "a", nil, ptHostsWren, &rules.ExecuteOptions{RestoreClears: []string{"deleted_by"}})
		})
		ptHostsWant(t, "the live rows", count(`SELECT COUNT(*) FROM page WHERE deleted_at IS NULL`), "1001")
		ptHostsWant(t, "the armings", count(ptHostsArmed), "")
		run(remove)
		run(func(host rules.Host) error {
			_, err := rules.RunDeadline(ctx, host, "Page", rules.Deadline{Key: "a", UseID: "Nest", Name: "purge", At: ptHostsDue}, ptHostsWren, nil, nil)
			return err
		})
		ptHostsWant(t, "the rows", count(ptHostsAll), "")
		ptHostsWant(t, "the armings", count(ptHostsArmed), "")
		if len(units) != 4 {
			t.Fatalf("%d units, want 4", len(units))
		}
		for i, unit := range units {
			if few := len(unit) < 60; few != (i < 3 || db.Dialect == rules.DialectPostgres) {
				t.Errorf("unit %d is %d statements", i, len(unit))
			}
			for _, statement := range unit {
				if len(statement.Values) > 98 {
					t.Errorf("unit %d binds %d values in %.80s", i, len(statement.Values), statement.Text)
				}
			}
		}
	})
}

func TestPtHostsAWalkUnderALockIsHeldToTheRowsItRead(t *testing.T) {
	db := rulestest.SQLite(t)
	ptHostsTables(t, db, false)
	ask := func(requests []rules.ReadRequest, write string) int {
		t.Helper()
		params, err := json.Marshal(requests)
		if err != nil {
			t.Fatal(err)
		}
		attempts := 0
		err = inTx(t, db, ptHostsHost(ptHostsNest{}), func(tx *rulestest.Tx, store rules.Store) rules.Store {
			wrapped, _ := record(store)
			wrapped.before = func(ctx context.Context, n int) error {
				if n > 0 || write == "" {
					return nil
				}
				_, err := tx.Exec(ctx, write)
				return err
			}
			return wrapped
		}, func(host rules.Host, _ *rulestest.Tx) error {
			result, err := rules.Execute(context.Background(), host, "Page", rules.Command{Caller: ptHostsWren, Now: ptHostsNow, Action: rules.Action{Kind: rules.ActionOperation, Key: "a", UseID: "Nest", Operation: "ask", Params: params}}, nil)
			if err == nil {
				attempts = result.Attempts
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return attempts
	}
	below := rules.ReadRequest{Kind: rules.ReadKindBelow, Type: "Page", Field: "parentId", Key: "a", Depth: 64, Limit: 100}
	for _, write := range []string{
		`INSERT INTO page (id, parent_id) VALUES ('g', 'f')`,
		`UPDATE page SET parent_id = NULL, _version = _version + 1 WHERE id = 'd'`,
		`UPDATE page SET title = 'New', _version = _version + 1 WHERE id = 'f'`,
		`DELETE FROM page WHERE id = 'f'`,
	} {
		ptHostsTree(t, db, nil)
		if attempts := ask([]rules.ReadRequest{below}, write); attempts != 2 {
			t.Errorf("after %s the command ran %d times, want 2", write, attempts)
		}
	}
	// Each page holds while nothing moves: one that says more follow, one
	// after another, one empty, one of deleted rows, one above, and a
	// deleted row that is absent.
	ptHostsTree(t, db, nil)
	two, after, empty, deleted := below, below, below, below
	two.Limit = 2
	after.Limit, after.Cursor = 2, &rules.Cursor{Depth: 1, Key: "c"}
	empty.Key = "f"
	deleted.Deleted = true
	above := rules.ReadRequest{Kind: rules.ReadKindAbove, Type: "Page", Field: "parentId", Key: "f", Depth: 64}
	gone := rules.ReadRequest{Kind: rules.ReadKindRow, Type: "Page", Key: "a", Deleted: true}
	if attempts := ask([]rules.ReadRequest{two, after, empty, deleted, above, gone}, ""); attempts != 1 {
		t.Errorf("reads nothing moved ran %d times", attempts)
	}

	// A neighbor read is held the same way: to the row it found at its
	// version, or to there being none.
	next := rules.ReadRequest{Kind: rules.ReadKindNeighbor, Type: "Page", UseID: "Nest", Field: "deletedWith", Value: `"c"`, Side: rules.SideAfter}
	last := next
	last.Value = `"x"`
	for _, c := range []struct {
		read  rules.ReadRequest
		write string
		want  int
	}{
		{next, "", 1},
		{last, "", 1},
		{next, `UPDATE page SET nest_deleted_with = 'd' WHERE id = 'e'`, 2},
		{next, `UPDATE page SET title = 'New', _version = _version + 1 WHERE id = 'f'`, 2},
		{next, `UPDATE page SET nest_deleted_with = NULL WHERE id = 'f'`, 2},
		{next, `UPDATE page SET nest_deleted_with = 'z' WHERE id = 'e'`, 1},
		{last, `UPDATE page SET nest_deleted_with = 'z' WHERE id = 'e'`, 2},
	} {
		ptHostsTree(t, db, nil)
		db.Exec(t, `UPDATE page SET nest_deleted_with = 'm' WHERE id = 'f'`)
		if attempts := ask([]rules.ReadRequest{c.read}, c.write); attempts != c.want {
			t.Errorf("a neighbor of %s after %q ran %d times, want %d", c.read.Value, c.write, attempts, c.want)
		}
	}
}

func TestPtHostsTheQueuesOfEveryRowWrittenAreWokenAndAPurgeWakesSearchAlone(t *testing.T) {
	db := rulestest.SQLite(t)
	ptHostsTables(t, db, false)
	ptHostsTree(t, db, nil)
	var woken []string
	host := ptHostsHost(ptHostsNest{})
	host.Wake = func(queue string) { woken = append(woken, queue) }
	if err := ptHostsDelete(t, db, host, "a"); err != nil {
		t.Fatal(err)
	}
	ptHostsWant(t, "a delete's wakes", strings.Join(woken, " "), "PageChange PageSearch")
	woken = nil
	if _, err := ptHostsPurge(t, db, host, "a", "purge", ptHostsDue); err != nil {
		t.Fatal(err)
	}
	ptHostsWant(t, "a purge's wakes", strings.Join(woken, " "), "PageSearch")
}

// Two commands over one tree on Postgres, each on a connection of its own:
// the first holds its transaction open until the second waits for a lock.
func TestPtHostsTwoCommandsOverOneTreeWaitForEachOther(t *testing.T) {
	db := rulestest.Postgres(t)
	ptHostsTables(t, db, false)
	reset := func() {
		db.Exec(t, `DELETE FROM page_deadline_queue`)
		db.Exec(t, `DELETE FROM page`)
		for _, row := range [][2]string{{"a", ""}, {"b", "a"}, {"c", "b"}} {
			ptHostsPage(t, db, row[0], row[1], nil)
		}
	}
	type command func(host rules.Host) error
	both := func(first, second command) (error, error) {
		t.Helper()
		reset()
		entered := make(chan struct{})
		var wg sync.WaitGroup
		var one, two error
		host := ptHostsHost(ptHostsNest{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			one = db.InTx(context.Background(), func(tx *rulestest.Tx) error {
				defer close(entered)
				held := host
				held.Store = tx.Store()
				if err := first(held); err != nil {
					return err
				}
				entered <- struct{}{}
				for i := 0; i < 500; i++ {
					// Of this test's database alone; another test waits for
					// no advisory lock while this package runs in sequence.
					rows, err := held.Store.Query(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`)
					if err != nil {
						return err
					}
					if fmt.Sprint(rows[0][0]) != "0" {
						return nil
					}
					time.Sleep(10 * time.Millisecond)
				}
				return errors.New("the second command never waited")
			})
		}()
		<-entered
		two = db.InTx(context.Background(), func(tx *rulestest.Tx) error {
			held := host
			held.Store = tx.Store()
			return second(held)
		})
		wg.Wait()
		return one, two
	}
	remove := func(key string) command {
		return func(host rules.Host) error {
			return rules.RunDelete(context.Background(), host, "Page", key, ptHostsWren, ptHostsStamp(db))
		}
	}
	create := func(host rules.Host) error {
		_, err := rules.RunCreate(context.Background(), host, "Page", map[string]any{"parentId": "c"}, ptHostsWren, &rules.CreateOptions{ID: "n"})
		return err
	}
	const marks = `SELECT nest_deleted_with FROM page ORDER BY id`

	one, two := both(remove("a"), remove("a"))
	if one != nil || refusalOf(t, two).Code != rules.CodeNotFound {
		t.Errorf("two deletes of one row = %v, %v", one, two)
	}
	ptHostsWant(t, "the marks", ptHostsColumn(t, db, marks), "- a a")

	one, two = both(remove("b"), remove("a"))
	if err := errors.Join(one, two); err != nil {
		t.Errorf("a delete after one of a row below it = %v", err)
	}
	ptHostsWant(t, "the marks", ptHostsColumn(t, db, marks), "- - b")
	ptHostsWant(t, "the live rows", ptHostsColumn(t, db, ptHostsLive), "")

	one, two = both(remove("a"), create)
	if one != nil || refusalOf(t, two).Code != rules.CodeVetoed {
		t.Errorf("a create under a row a delete takes = %v, %v", one, two)
	}
	ptHostsWant(t, "the rows", ptHostsColumn(t, db, ptHostsAll), "a b c")

	one, two = both(create, remove("a"))
	if err := errors.Join(one, two); err != nil {
		t.Errorf("a delete after a create below it = %v", err)
	}
	ptHostsWant(t, "the live rows", ptHostsColumn(t, db, ptHostsLive), "")
	ptHostsWant(t, "the marks", ptHostsColumn(t, db, marks), "- a a a")
}

func TestPtHostsAnotherTenantsRowsAreNeverWalkedRestoredOrPurged(t *testing.T) {
	const a, b = "00000000-0000-0000-0000-0000000000a1", "00000000-0000-0000-0000-0000000000b2"
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, true)
		as := func(tenant string, core rules.Core, fn func(host rules.Host) error) error {
			t.Helper()
			scoped := map[string]bool{"page": true, "page_nest_notes": true, "page_deadline_queue": true}
			resolve := func(context.Context) (string, bool, bool, error) { return tenant, true, false, nil }
			return db.InTx(context.Background(), func(tx *rulestest.Tx) error {
				host := ptHostsHost(core)
				if db.Dialect == rules.DialectPostgres {
					host.Store = rulespostgres.NewTenantStore(tx.Postgres(), scoped, resolve)
				} else {
					host.Store = rulessqlite.NewTenantStore(tx.SQLite(), scoped, resolve)
				}
				return fn(host)
			})
		}
		walked := func(tenant string, request rules.ReadRequest) string {
			t.Helper()
			core := &scripted{steps: []rules.Step{{Read: []rules.ReadRequest{request}}, {Done: &rules.Outcome{Changed: &rules.ChangeSet{}}}}}
			if err := as(tenant, core, func(host rules.Host) error {
				_, err := rules.RunOperation(context.Background(), host, "Page", "a", "Nest", "ask", nil, ptHostsWren, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, row := range core.answers[1].Reads[0].Answer.Linked.Rows {
				keys = append(keys, row.Key)
			}
			return strings.Join(keys, " ")
		}
		const states = `SELECT id || CASE WHEN deleted_at IS NULL THEN '' ELSE '-' END FROM page ORDER BY id`
		remove := func(host rules.Host) error {
			return rules.RunDelete(context.Background(), host, "Page", "a", ptHostsWren, ptHostsStamp(db))
		}
		restore := func(host rules.Host) error {
			return rules.RunRestore(context.Background(), host, "Page", "a", nil, ptHostsWren, nil)
		}
		purge := func(host rules.Host) error {
			_, err := rules.RunDeadline(context.Background(), host, "Page", rules.Deadline{Key: "a", UseID: "Nest", Name: "purge", At: ptHostsDue}, ptHostsWren, nil, nil)
			return err
		}
		missing := func(what string, err error) {
			t.Helper()
			if refusalOf(t, err).Code != rules.CodeNotFound {
				t.Errorf("%s of another tenant's row = %v, want not_found", what, err)
			}
		}
		db.Exec(t, fmt.Sprintf(`INSERT INTO page (tenant_id, id, parent_id) VALUES ('%s', 'a', NULL), ('%s', 'b', 'a'), ('%s', 'x', 'a'), ('%s', 'y', 'b'), ('%s', 'z', 'y')`, a, a, b, b, a))
		below := rules.ReadRequest{Kind: rules.ReadKindBelow, Type: "Page", Field: "parentId", Key: "a", Depth: 64, Limit: 100}
		above := rules.ReadRequest{Kind: rules.ReadKindAbove, Type: "Page", Field: "parentId", Key: "z", Depth: 64}
		ptHostsWant(t, "a tenant's rows below", walked(a, below), "b")
		ptHostsWant(t, "the other's rows below", walked(b, below), "x")
		ptHostsWant(t, "a tenant's rows above one under the other's", walked(a, above), "")
		above.Key = "y"
		ptHostsWant(t, "the other's rows above", walked(b, above), "")
		nest := ptHostsNest{}
		missing("a delete", as(b, nest, remove))
		if err := as(a, nest, remove); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows after a delete", ptHostsColumn(t, db, states), "a- b- x y z")
		// The other tenant's rows deleted too, with this tenant's mark.
		db.Exec(t, `UPDATE page SET deleted_at = '2026-01-01T00:00:00.000Z', nest_deleted_with = 'a' WHERE tenant_id = '`+b+`'`)
		missing("a restore", as(b, nest, restore))
		if err := as(a, nest, restore); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows after a restore", ptHostsColumn(t, db, states), "a b x- y- z")
		db.Exec(t, `UPDATE page SET parent_id = NULL WHERE id IN ('x', 'y')`)
		if err := as(a, nest, remove); err != nil {
			t.Fatal(err)
		}
		missing("a purge", as(b, nest, purge))
		if err := as(a, nest, purge); err != nil {
			t.Fatal(err)
		}
		ptHostsWant(t, "the rows after a purge", ptHostsColumn(t, db, states), "x- y- z")
	})
}

// The statements of a walk are the TypeScript adapter's, word for word
// (rules-soft-deletes.test.ts holds the same text).
func TestPtHostsAWalkIsOneRecursiveQuery(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		ptHostsTables(t, db, false)
		var rec *recorded
		core := &scripted{steps: []rules.Step{{Read: []rules.ReadRequest{
			{Kind: rules.ReadKindBelow, Type: "Page", Field: "parentId", Key: "a", Depth: 3, Limit: 10, Cursor: &rules.Cursor{Depth: 1, Key: "c"}},
			{Kind: rules.ReadKindAbove, Type: "Page", Field: "parentId", Key: "a", Depth: 3},
		}}, {Done: &rules.Outcome{Changed: &rules.ChangeSet{}}}}}
		err := inTx(t, db, ptHostsHost(core), func(_ *rulestest.Tx, store rules.Store) rules.Store {
			var wrapped *recording
			wrapped, rec = record(store)
			return wrapped
		}, func(host rules.Host, _ *rulestest.Tx) error {
			_, err := rules.RunOperation(context.Background(), host, "Page", "a", "Nest", "ask", nil, ptHostsWren, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		const list = `"parent_id" AS c0, "title" AS c1, "nest_deleted_with" AS c2, "_version" AS v`
		want := []string{
			`WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (SELECT s."id", 1 FROM "page" AS s WHERE s."parent_id" = $1 AND s."id" <> $2 AND s."deleted_at" IS NULL UNION ALL SELECT c."id", w."_walk_depth" + 1 FROM "_walk" AS w JOIN "page" AS c ON c."parent_id" = w."_walk_key" AND c."id" <> $2 AND c."deleted_at" IS NULL WHERE w."_walk_depth" < 3) SELECT "page"."id" AS k, w."_walk_depth" AS d, ` + list + ` FROM "_walk" AS w JOIN "page" ON "page"."id" = w."_walk_key" AND "page"."deleted_at" IS NULL WHERE (w."_walk_depth" > 1 OR (w."_walk_depth" = 1 AND "page"."id" > $3)) ORDER BY w."_walk_depth", "page"."id" LIMIT 11`,
			`WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (SELECT s."parent_id", 1 FROM "page" AS s WHERE s."id" = $1 AND s."parent_id" IS NOT NULL UNION ALL SELECT c."parent_id", w."_walk_depth" + 1 FROM "_walk" AS w JOIN "page" AS c ON c."id" = w."_walk_key" AND c."deleted_at" IS NULL WHERE w."_walk_depth" < 3 AND c."parent_id" IS NOT NULL) SELECT "page"."id" AS k, w."_walk_depth" AS d, ` + list + ` FROM "_walk" AS w JOIN "page" ON "page"."id" = w."_walk_key" AND "page"."deleted_at" IS NULL ORDER BY w."_walk_depth", "page"."id"`,
		}
		if len(rec.queries) != len(want) {
			t.Fatalf("%d queries, want %d", len(rec.queries), len(want))
		}
		for i, text := range want {
			if db.Dialect == rules.DialectSQLite {
				text = strings.ReplaceAll(text, "$", "?")
			}
			if rec.queries[i].Text != text {
				t.Errorf("walk %d is\n%s\nwant\n%s", i, rec.queries[i].Text, text)
			}
		}
	})
}
