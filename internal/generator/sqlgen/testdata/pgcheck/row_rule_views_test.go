package pgcheck

import (
	"context"
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The ids the row-rule view's rows are seeded with.
const (
	rrTenantA = "aaaaaaaa-0000-4000-8000-000000000001"
	rrTenantB = "bbbbbbbb-0000-4000-8000-000000000001"
	rrAda     = "0a5e1f00-0000-4000-8000-0000000000a1"
	rrBen     = "0b5e1f00-0000-4000-8000-0000000000b2"
	rrCyd     = "0c5e1f00-0000-4000-8000-0000000000c3"
	rrService = "svc-reports"
)

const base62Digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// base62 is a UUID's base62 form (D79), as the runtimes' base62UUID writes
// one.
func base62(uuid string) string {
	n, ok := new(big.Int).SetString(strings.ReplaceAll(uuid, "-", ""), 16)
	if !ok {
		panic("not a UUID: " + uuid)
	}
	if n.Sign() == 0 {
		return "0"
	}
	var out []byte
	radix, digit := big.NewInt(62), new(big.Int)
	for n.Sign() > 0 {
		n.DivMod(n, radix, digit)
		out = append(out, base62Digits[digit.Int64()])
	}
	slices.Reverse(out)
	return string(out)
}

// rowRuleCaller is who a query of a view says is asking: each setting it
// sets, a missing one left unset.
type rowRuleCaller map[string]string

// TestRowRuleViewsOnPostgres applies the create.sql of a tenant's documents
// with a row-rule view of Doc and of Label (sqlgen's rowRuleSchema), as a
// role that is no superuser, in a schema that is not public, alone on the
// search_path, beside tables of the same names in public, and reads the
// views as a role that may read nothing else (#1097):
//
//   - the views are security barriers over the tables of their own schema,
//     and publish no secret column;
//   - with any setting a view reads unset or empty it serves no row, the
//     caller's own among them;
//   - a caller reaches the rows one member of the rule names it in: its
//     own by a UUID, in either form of its subject, by text as the subject
//     is, in a list of ids, through a folder, through comments and through
//     tags, and no soft-deleted row nor one reached through a soft-deleted
//     folder;
//   - a held permission that covers the override reaches every row of the
//     tenant, and one that does not, or settings that are no array of
//     them, none more;
//   - a tenant's rows are never another's, with app.tenant_bypass on too;
//   - a setting that is no JSON, or no UUID, raises, which serves no row;
//   - the subject's functions read a UUID as the runtimes do.
//
// TestRowRuleViewsCreateSQLOnPostgres in the sqlgen package runs it with
// PGCHECK_DATABASE_URL and PGCHECK_SQL_DIR.
func TestRowRuleViewsOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin := scratchDatabase(t, ctx, "superschematic_row_rule")
	suffix := fmt.Sprint(time.Now().UnixNano())
	owner, reader := "row_rule_owner_"+suffix, "row_rule_reader_"+suffix
	for _, role := range []string{owner, reader} {
		mustExec(t, ctx, admin, "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" NOLOGIN")
		t.Cleanup(func() {
			if _, err := admin.Exec(context.Background(), "DROP OWNED BY "+pgx.Identifier{role}.Sanitize()+"; DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()); err != nil {
				t.Errorf("drop role %s: %v", role, err)
			}
		})
	}
	// Tables of the views' names' tables in public, each with a row any
	// caller would see: a view that read public would serve it.
	mustExec(t, ctx, admin, `CREATE EXTENSION IF NOT EXISTS pgcrypto`)
	mustExec(t, ctx, admin, `CREATE TABLE public.doc (tenant_id uuid, id uuid, title text, "owner" uuid, editor text, watchers uuid[], folder_id uuid, deleted_at timestamptz)`)
	mustExec(t, ctx, admin, `INSERT INTO public.doc (tenant_id, id, title, "owner") VALUES ($1, gen_random_uuid(), 'public decoy', $2)`, rrTenantA, rrAda)
	mustExec(t, ctx, admin, `CREATE TABLE public.label (id uuid, "owner" text)`)
	mustExec(t, ctx, admin, `INSERT INTO public.label VALUES (gen_random_uuid(), $1)`, rrService)
	mustExec(t, ctx, admin, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO PUBLIC`)

	mustExec(t, ctx, admin, "CREATE SCHEMA docs AUTHORIZATION "+pgx.Identifier{owner}.Sanitize())
	config := admin.Config().Copy()
	config.RuntimeParams["search_path"] = "docs"
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	mustExec(t, ctx, conn, "SET ROLE "+pgx.Identifier{owner}.Sanitize())
	execScript(t, ctx, conn, "create.sql", readSQL(t, "create.sql"))
	mustExec(t, ctx, conn, "RESET ROLE")
	mustExec(t, ctx, admin, fmt.Sprintf(`GRANT USAGE ON SCHEMA docs TO %s`, reader))
	mustExec(t, ctx, admin, fmt.Sprintf(`GRANT SELECT ON docs.doc_row_rule, docs.label_row_rule TO %s`, reader))

	// The rows, written by the superuser, past row-level security.
	docs := map[string]string{}
	insert := func(name, tenant string, columns string, args ...any) {
		t.Helper()
		var id string
		placeholders := []string{"$1", "$2"}
		for i := range args {
			placeholders = append(placeholders, fmt.Sprintf("$%d", i+3))
		}
		if err := conn.QueryRow(ctx, `INSERT INTO doc (tenant_id, title`+columns+`) VALUES (`+strings.Join(placeholders, ", ")+`) RETURNING id::text`,
			append([]any{tenant, name}, args...)...).Scan(&id); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
		docs[id] = name
	}
	id := func(name string) string {
		for id, n := range docs {
			if n == name {
				return id
			}
		}
		t.Fatalf("no doc %s", name)
		return ""
	}
	for _, tenant := range []string{rrTenantA, rrTenantB} {
		mustExec(t, ctx, conn, `INSERT INTO workspace (id, "domain") VALUES ($1, $2)`, tenant, tenant+".test")
	}
	var liveFolder, deletedFolder, tag string
	if err := conn.QueryRow(ctx, `INSERT INTO folder (tenant_id, "owner") VALUES ($1, $2) RETURNING id::text`, rrTenantA, rrAda).Scan(&liveFolder); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO folder (tenant_id, "owner", deleted_at) VALUES ($1, $2, now()) RETURNING id::text`, rrTenantA, rrAda).Scan(&deletedFolder); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO tag (tenant_id, curator) VALUES ($1, $2) RETURNING id::text`, rrTenantA, rrAda).Scan(&tag); err != nil {
		t.Fatal(err)
	}
	insert("owned", rrTenantA, `, "owner"`, rrAda)
	insert("edited by the service", rrTenantA, `, editor`, rrService)
	insert("edited by ada in base62", rrTenantA, `, editor`, base62(rrAda))
	insert("watched", rrTenantA, `, "owner", watchers`, rrBen, []string{rrBen, rrAda})
	insert("in ada's folder", rrTenantA, `, folder_id`, liveFolder)
	insert("in ada's deleted folder", rrTenantA, `, folder_id`, deletedFolder)
	insert("commented", rrTenantA, ``)
	insert("tagged", rrTenantA, ``)
	insert("ben's", rrTenantA, `, "owner"`, rrBen)
	insert("deleted", rrTenantA, `, "owner", deleted_at`, rrAda, time.Now())
	insert("another tenant's", rrTenantB, `, "owner"`, rrAda)
	mustExec(t, ctx, conn, `INSERT INTO "comment" (tenant_id, doc_id, author) VALUES ($1, $2, $3)`, rrTenantA, id("commented"), rrAda)
	mustExec(t, ctx, conn, `INSERT INTO doc_tag (tenant_id, doc_id, tag_id) VALUES ($1, $2, $3)`, rrTenantA, id("tagged"), tag)
	mustExec(t, ctx, conn, `INSERT INTO label ("owner") VALUES ($1), ('someone else')`, rrService)

	// read reads a view as the reader, in a transaction that sets the
	// caller's settings for itself alone, and names the rows it serves.
	read := func(view, column string, caller rowRuleCaller) ([]string, error) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{reader}.Sanitize()); err != nil {
			return nil, err
		}
		for name, value := range caller {
			if _, err := tx.Exec(ctx, `SELECT set_config($1, $2, true)`, name, value); err != nil {
				return nil, err
			}
		}
		rows, err := tx.Query(ctx, `SELECT `+column+` FROM `+view)
		if err != nil {
			return nil, err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		slices.Sort(got)
		return got, err
	}
	titles := func(caller rowRuleCaller) string {
		t.Helper()
		got, err := read("doc_row_rule", "title", caller)
		if err != nil {
			t.Fatalf("read as %v: %v", caller, err)
		}
		return strings.Join(got, " | ")
	}
	ada := func(tenant, permissions string) rowRuleCaller {
		return rowRuleCaller{"app.subject": rrAda, "app.permissions": permissions, "app.tenant_id": tenant}
	}
	const adasOwn = "commented | in ada's folder | owned | tagged | watched"
	const everyLive = "ben's | commented | edited by ada in base62 | edited by the service | in ada's deleted folder | in ada's folder | owned | tagged | watched"

	t.Run("the views are barriers over their own schema's tables", func(t *testing.T) {
		for _, view := range []string{"doc_row_rule", "label_row_rule"} {
			var barrier bool
			if err := admin.QueryRow(ctx, `SELECT 'security_barrier=true' = ANY(c.reloptions) FROM pg_class AS c JOIN pg_namespace AS n ON n.oid = c.relnamespace WHERE n.nspname = 'docs' AND c.relname = $1`, view).Scan(&barrier); err != nil || !barrier {
				t.Errorf("%s is no security barrier: %v", view, err)
			}
			rows, _ := admin.Query(ctx, `SELECT DISTINCT n.nspname::text FROM pg_rewrite AS r JOIN pg_class AS v ON v.oid = r.ev_class JOIN pg_namespace AS vn ON vn.oid = v.relnamespace
				JOIN pg_depend AS d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
				JOIN pg_class AS c ON c.oid = d.refobjid JOIN pg_namespace AS n ON n.oid = c.relnamespace
				WHERE vn.nspname = 'docs' AND v.relname = $1`, view)
			schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || strings.Join(schemas, " ") != "docs" {
				t.Errorf("%s reads tables of the schemas %v (%v), want docs alone", view, schemas, err)
			}
		}
		if _, err := read("doc", "title", ada(rrTenantA, "[]")); err == nil {
			t.Error("the reader reads the table itself")
		}
		if _, err := read("doc_row_rule", "api_key", ada(rrTenantA, "[]")); err == nil {
			t.Error("the view publishes api_key, a secret")
		}
	})

	t.Run("a setting that is unset or empty serves no row", func(t *testing.T) {
		if got := titles(ada(rrTenantA, "[]")); got != adasOwn {
			t.Fatalf("with every setting ada reads %q, want %q", got, adasOwn)
		}
		for _, setting := range []string{"app.subject", "app.permissions", "app.tenant_id"} {
			unset := ada(rrTenantA, `["docs.admin"]`)
			delete(unset, setting)
			if got := titles(unset); got != "" {
				t.Errorf("with %s unset the view serves %q", setting, got)
			}
			empty := ada(rrTenantA, `["docs.admin"]`)
			empty[setting] = ""
			if got := titles(empty); got != "" {
				t.Errorf("with %s empty the view serves %q", setting, got)
			}
		}
		if got := titles(rowRuleCaller{}); got != "" {
			t.Errorf("with no setting the view serves %q", got)
		}
	})

	t.Run("a caller reaches the rows a member names it in", func(t *testing.T) {
		for _, c := range []struct {
			name, subject, want string
		}{
			{"a subject in a UUID's hyphenated form", rrAda, adasOwn},
			{"the same in capitals", strings.ToUpper(rrAda), adasOwn},
			// Text is compared with the subject as it is, so the base62
			// form reaches the row whose text holds it too.
			{"the same in base62", base62(rrAda), "commented | edited by ada in base62 | in ada's folder | owned | tagged | watched"},
			{"another user", rrBen, "ben's | watched"},
			{"a user no row names", rrCyd, ""},
			{"a subject that is no UUID", rrService, "edited by the service"},
			{"a subject no UUID can be, of base62's letters", "zzzzzzzzzzzzzzzzzzzzzz", ""},
			{"a subject with a quote", `'; DROP TABLE doc; --`, ""},
		} {
			caller := rowRuleCaller{"app.subject": c.subject, "app.permissions": "[]", "app.tenant_id": rrTenantA}
			if got := titles(caller); got != c.want {
				t.Errorf("%s reads %q, want %q", c.name, got, c.want)
			}
		}
	})

	t.Run("a permission that covers the override reaches every row of the tenant", func(t *testing.T) {
		for _, c := range []struct {
			permissions, want string
		}{
			{`["docs.admin"]`, everyLive},
			{`["other", "docs"]`, everyLive},
			{`[]`, ""},
			{`["docs.adm"]`, ""},
			{`["docs.admin.extra"]`, ""},
			{`["doc"]`, ""},
			{`["docs.admin,other"]`, ""},
			// Anything but an array of them holds no permission.
			{`{"docs.admin": true}`, ""},
			{`"docs.admin"`, ""},
			{`null`, ""},
		} {
			caller := rowRuleCaller{"app.subject": rrCyd, "app.permissions": c.permissions, "app.tenant_id": rrTenantA}
			if got := titles(caller); got != c.want {
				t.Errorf("with the permissions %s cyd reads %q, want %q", c.permissions, got, c.want)
			}
		}
	})

	t.Run("a tenant's rows are never another's", func(t *testing.T) {
		if got := titles(ada(rrTenantB, "[]")); got != "another tenant's" {
			t.Errorf("in the other tenant ada reads %q, want its one row", got)
		}
		if got := titles(ada(rrTenantB, `["docs"]`)); got != "another tenant's" {
			t.Errorf("an admin of the other tenant reads %q, want its one row", got)
		}
		// The tables' row-level security policy reads app.tenant_bypass; the
		// view does not.
		bypass := ada(rrTenantA, `["docs"]`)
		bypass["app.tenant_bypass"] = "on"
		if got := titles(bypass); got != everyLive {
			t.Errorf("with app.tenant_bypass on an admin reads %q, want its tenant's rows alone", got)
		}
		delete(bypass, "app.tenant_id")
		if got := titles(bypass); got != "" {
			t.Errorf("with app.tenant_bypass on and no tenant the view serves %q", got)
		}
	})

	t.Run("a setting of the wrong form raises", func(t *testing.T) {
		if _, err := read("doc_row_rule", "title", ada(rrTenantA, `docs.admin`)); err == nil {
			t.Error("permissions that are no JSON did not raise")
		}
		if _, err := read("doc_row_rule", "title", ada("not-a-uuid", `[]`)); err == nil {
			t.Error("a tenant that is no UUID did not raise")
		}
	})

	t.Run("a view of a table with no tenant reads the subject alone", func(t *testing.T) {
		got, err := read("label_row_rule", `"owner"`, rowRuleCaller{"app.subject": rrService})
		if err != nil || strings.Join(got, " ") != rrService {
			t.Errorf("the service reads the labels %v (%v), want its own one", got, err)
		}
		if got, err := read("label_row_rule", `"owner"`, rowRuleCaller{}); err != nil || len(got) != 0 {
			t.Errorf("with no subject the label view serves %v (%v)", got, err)
		}
	})

	t.Run("the subject's functions read a UUID as the runtimes do", func(t *testing.T) {
		execScript(t, ctx, conn, "functions.sql", readSQL(t, "functions.sql"))
		uuids := []string{"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", "00000000-0000-0000-0000-00000000003d", rrAda}
		for range 200 {
			var raw [16]byte
			for i := range raw {
				raw[i] = byte(rand.IntN(256))
			}
			uuids = append(uuids, fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]))
		}
		for _, uuid := range uuids {
			var fromHyphenated, fromBase62, seat, seatOfBase62 string
			if err := conn.QueryRow(ctx, `SELECT row_rule_subject_uuid($1)::text, row_rule_subject_uuid($2)::text, row_rule_seat_subject($1), row_rule_seat_subject($2)`, uuid, base62(uuid)).
				Scan(&fromHyphenated, &fromBase62, &seat, &seatOfBase62); err != nil {
				t.Fatalf("%s: %v", uuid, err)
			}
			if fromHyphenated != uuid || fromBase62 != uuid || seat != base62(uuid) || seatOfBase62 != base62(uuid) {
				t.Errorf("%s (%s in base62) reads as %s and %s, and a seat holds %s and %s", uuid, base62(uuid), fromHyphenated, fromBase62, seat, seatOfBase62)
			}
		}
		// What is no UUID is null as one, and itself to a seat.
		for _, text := range []string{"", "svc-reports", strings.Repeat("z", 22), strings.Repeat("0", 23), "LygHa16AHYG", "0a5e1f00-0000-4000-8000-0000000000a", "0a5e1f00_0000_4000_8000_0000000000a1", "\u00e9"} {
			var isNull bool
			var seat string
			if err := conn.QueryRow(ctx, `SELECT row_rule_subject_uuid($1) IS NULL, row_rule_seat_subject($1)`, text).Scan(&isNull, &seat); err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			want := text == "" || text == "svc-reports" || text == strings.Repeat("z", 22) || text == strings.Repeat("0", 23) || strings.ContainsAny(text, "-_\u00e9")
			if isNull != want || seat != text {
				t.Errorf("%q: a UUID's null is %v, want %v, and a seat holds %q", text, isNull, want, seat)
			}
		}
		var isNull bool
		if err := conn.QueryRow(ctx, `SELECT row_rule_subject_uuid(NULL) IS NULL AND row_rule_seat_subject(NULL) IS NULL`).Scan(&isNull); err != nil || !isNull {
			t.Errorf("a null subject is not null: %v", err)
		}
	})

	t.Run("drop.sql drops the views and their functions", func(t *testing.T) {
		mustExec(t, ctx, conn, `DROP FUNCTION row_rule_seat_subject(text)`)
		execScript(t, ctx, conn, "drop.sql", readSQL(t, "drop.sql"))
		var left int
		if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_class AS c JOIN pg_namespace AS n ON n.oid = c.relnamespace WHERE n.nspname = 'docs') + (SELECT count(*) FROM pg_proc AS p JOIN pg_namespace AS n ON n.oid = p.pronamespace WHERE n.nspname = 'docs' AND p.proname LIKE 'row_rule%')`).Scan(&left); err != nil || left != 0 {
			t.Errorf("drop.sql left %d relations and functions in docs (%v)", left, err)
		}
	})
}
