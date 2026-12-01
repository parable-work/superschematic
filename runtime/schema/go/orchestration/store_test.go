package orchestration

import (
	"context"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

type spyStatements struct {
	dialect string
	sql     string
	args    []any
}

func (s *spyStatements) Query(_ context.Context, sql string, args ...any) ([]notifications.Row, error) {
	s.sql = sql
	s.args = args
	return nil, nil
}

func (s *spyStatements) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	s.sql = sql
	s.args = args
	return 0, nil
}

func (s *spyStatements) Dialect() string { return s.dialect }

func TestFindWithOffset(t *testing.T) {
	tbl := Table{Part: notifications.Part{
		Type:  "Message",
		Table: "messages",
		Columns: map[string]notifications.Column{
			"id":     {Name: `"id"`},
			"triage": {Name: `"triage"`},
			"at":     {Name: `"at"`},
		},
	}}
	ctx := context.Background()

	pg := &spyStatements{dialect: "postgres"}
	if _, err := FindWithOffset(ctx, pg, tbl.Where().Eq("triage", "open"), tbl.C("at")+" DESC", 20, 40); err != nil {
		t.Fatalf("postgres FindWithOffset: %v", err)
	}
	if !strings.HasSuffix(pg.sql, `ORDER BY "at" DESC LIMIT 20 OFFSET 40`) {
		t.Fatalf("unexpected postgres sql: %s", pg.sql)
	}

	pgNoLimit := &spyStatements{dialect: "postgres"}
	if _, err := FindWithOffset(ctx, pgNoLimit, tbl.Where().Eq("triage", "open"), "", 0, 10); err != nil {
		t.Fatalf("postgres FindWithOffset without limit: %v", err)
	}
	if !strings.HasSuffix(pgNoLimit.sql, `OFFSET 10`) || strings.Contains(pgNoLimit.sql, "LIMIT") {
		t.Fatalf("unexpected postgres sql without limit: %s", pgNoLimit.sql)
	}

	sq := &spyStatements{dialect: "sqlite"}
	if _, err := FindWithOffset(ctx, sq, tbl.Where().Eq("triage", "open"), "", 0, 10); err != nil {
		t.Fatalf("sqlite FindWithOffset without limit: %v", err)
	}
	if !strings.HasSuffix(sq.sql, `LIMIT -1 OFFSET 10`) {
		t.Fatalf("unexpected sqlite sql without limit: %s", sq.sql)
	}

	sqBoth := &spyStatements{dialect: "sqlite"}
	if _, err := FindWithOffset(ctx, sqBoth, tbl.Where().Eq("triage", "open"), tbl.C("at")+" DESC", 5, 15); err != nil {
		t.Fatalf("sqlite FindWithOffset with limit and offset: %v", err)
	}
	if !strings.HasSuffix(sqBoth.sql, `ORDER BY "at" DESC LIMIT 5 OFFSET 15`) {
		t.Fatalf("unexpected sqlite sql: %s", sqBoth.sql)
	}
}
