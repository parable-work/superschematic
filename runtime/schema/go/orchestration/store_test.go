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

func TestScopedStoreRefusesMissingTenant(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Part: notifications.Part{Type: "Message", Table: "messages", Tenant: `"tenant_id"`}}
	h := &spyStatements{}
	values := map[string]any{"state": "new"}
	for _, resolve := range []func(context.Context) (string, bool){
		nil, func(context.Context) (string, bool) { return "", false },
	} {
		tbl.ResolveTenant = resolve
		w := tbl.Where().Eq("id", "1")
		if _, err := Find(ctx, h, w, "", 1); err == nil {
			t.Error("read without a tenant")
		}
		if _, err := Insert(ctx, h, tbl, values); err == nil {
			t.Error("insert without a tenant")
		}
		if _, err := Update(ctx, h, w, values); err == nil {
			t.Error("update without a tenant")
		}
		if _, err := UpdateReturning(ctx, h, w, values); err == nil {
			t.Error("update returning without a tenant")
		}
	}
	tbl.ResolveTenant = func(context.Context) (string, bool) { return "home", false }
	spoof := map[string]any{"tenant_id": "away"}
	if _, err := Insert(ctx, h, tbl, spoof); err == nil {
		t.Error("insert let values set a tenant")
	}
	if _, err := Update(ctx, h, tbl.Where(), map[string]any{"TENANT_ID": "away"}); err == nil {
		t.Error("update let values set a tenant")
	}
	tbl.Columns = map[string]notifications.Column{"owner": {Name: "tenant_id"}}
	if _, err := UpdateReturning(ctx, h, tbl.Where(), map[string]any{"owner": "away"}); err == nil {
		t.Error("update returning allowed an unquoted tenant alias")
	}
	if h.sql != "" {
		t.Errorf("refused statement reached the host: %s", h.sql)
	}
}

func TestScopedProjection(t *testing.T) {
	ctx := context.Background()
	tbl := Table{
		Part: notifications.Part{Type: "Message", Table: "messages", Tenant: `"tenant_id"`, Columns: map[string]notifications.Column{
			"id": {Name: `"id"`}, "unread": {Name: `"is_unread"`},
		}},
		ResolveTenant: func(context.Context) (string, bool) { return "home", false },
	}
	w := tbl.Where().Eq("unread", true)
	for _, dialect := range []string{"postgres", "sqlite"} {
		h := &spyStatements{dialect: dialect}
		if _, err := find(ctx, h, w, "", 0, 0, []string{"missing"}, false); err == nil || h.sql != "" {
			t.Fatal("unknown projected field was not rejected")
		}
		if _, err := find(ctx, h, w, "id", 1, 2, []string{"id"}, true); err != nil {
			t.Fatal(err)
		}
		want := `SELECT "id" AS "id" FROM messages WHERE "is_unread" = $1 AND "tenant_id" = $2 ORDER BY id LIMIT 1 OFFSET 2`
		if dialect == "postgres" {
			want += " FOR UPDATE"
		} else {
			want = strings.ReplaceAll(want, "$", "?")
		}
		if h.sql != want || len(h.args) != 2 || h.args[1] != "home" {
			t.Errorf("%s: %s %v, want %s scoped to home", dialect, h.sql, h.args, want)
		}
	}
}
