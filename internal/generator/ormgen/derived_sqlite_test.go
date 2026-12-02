package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestDeriverLoopOverTablesOnSQLite holds the HTTP runtime's Go deriver
// loop (runtime/http/go/deriver, D146) to the generated Go ORM of a
// database whose tables implement Derived, on SQLite (#597), mirroring
// TestDeriverLoopOverTablesOnPostgres: the loop pulls each table's stale
// fields through its repository's StaleDerivations (backed by indexed
// derived_has_stale / derived_has_failed columns), hands each to the typed
// method of its table and field, and settles the answers through
// SettleDerivations; an enum-refused value counts an attempt and writes
// nothing; and a caller without the permission ends the loop with the
// table named. The module links the core's static archive, which
// scripts/rules-archive.sh stages; the test skips without it and in -short
// mode.
func TestDeriverLoopOverTablesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go deriver's end-to-end check on SQLite in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}

	ormDir := generateBehaviorORMModule(t, paths, derivedFixture, func(o *Options) { o.SQLite = true })
	edit := exec.Command("go", "mod", "edit",
		"-require=github.com/parable-work/superschematic/runtime/http/go@v0.0.0-00010101000000-000000000000",
		"-replace=github.com/parable-work/superschematic/runtime/http/go="+paths.HTTPRuntimeGo,
		"-replace=github.com/parable-work/superschematic/runtime/schema/go="+paths.SchemaRuntimeGo,
		"-replace=github.com/parable-work/superschematic/ir="+paths.SchemaIR,
	)
	edit.Dir = ormDir
	if out, err := edit.CombinedOutput(); err != nil {
		t.Fatalf("go mod edit: %v\n%s", err, out)
	}

	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, derivedFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", derivedFixture, err)
	}
	out := runSQLiteTestIn(t, ormDir, schema, derivedFixture, derivedORMSQLiteTest, "TestDeriverLoopOverTablesOnSQLite")
	for _, name := range derivedORMCases {
		if want := "--- PASS: TestDeriverLoopOverTablesOnSQLite/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

// derivedORMSQLiteTest runs the Go deriver loop over fixture-derived-provenance-db
// on a SQLite file, checking the generated indexes on derived_has_stale and
// derived_has_failed and running all derivedORMCases end-to-end.
const derivedORMSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-derived-provenance-db"
	"github.com/parable-work/superschematic/runtime/http/go/deriver"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	_ "modernc.org/sqlite"
)

type derivedSQLiteInputs struct {
	Subject *string ` + "`json:\"subject,omitempty\"`" + `
	Body    *string ` + "`json:\"body,omitempty\"`" + `
}

type articleSQLiteInputs struct {
	Body *string ` + "`json:\"body,omitempty\"`" + `
}

func TestDeriverLoopOverTablesOnSQLite(t *testing.T) {
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatalf("read sqlite.sql: %v", err)
	}
	for _, col := range []string{"derived_has_stale", "derived_has_failed"} {
		if !strings.Contains(string(sqliteDDL), col) {
			t.Fatalf("sqlite.sql missing indexed column %s", col)
		}
	}
	ctx := context.Background()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "derived.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if _, err := raw.ExecContext(ctx, string(sqliteDDL)); err != nil {
		t.Fatalf("apply sqlite.sql: %v", err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	deriving := WithBehaviorCaller(ctx, rules.Caller{Subject: "derived-go-api-fill-all", Permissions: []string{"articles.derive", "tickets.derive"}})
	tables := []deriver.Table{
		deriver.TableOf("Ticket", db.GetTicketRepository().Derived().StaleDerivations, db.GetTicketRepository().Derived().SettleDerivations),
		deriver.TableOf("Article", db.GetArticleRepository().Derived().StaleDerivations, db.GetArticleRepository().Derived().SettleDerivations),
	}
	refusedForGood := func(err error) bool {
		refusal, ok := rules.AsRefusal(err)
		return ok && refusal.Code != rules.CodeBusy
	}
	row := func(t *testing.T, value any) map[string]any {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	run := func(t *testing.T, ctx context.Context, answer func(context.Context, string, deriver.Item) (deriver.Answer, error), done func() bool) error {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopped := make(chan error, 1)
		go func() {
			stopped <- deriver.Run(ctx, deriver.Options{
				Tables:    tables,
				Answer:    answer,
				Idle:      20 * time.Millisecond,
				RetryMin:  20 * time.Millisecond,
				RetryMax:  50 * time.Millisecond,
				Permanent: refusedForGood,
			})
		}()
		deadline := time.Now().Add(30 * time.Second)
		for !done() {
			select {
			case err := <-stopped:
				return err
			case <-time.After(20 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("the deriver did not settle in thirty seconds")
			}
		}
		cancel()
		return <-stopped
	}

	t.Run("a deriver's loop hands each stale field to its method and settles its answers as own fields", func(t *testing.T) {
		ticket, err := db.Ticket.CreateOne(ctx, &TicketCreate{Subject: "I was charged twice", Body: "Please refund the second charge."})
		if err != nil {
			t.Fatalf("create a ticket: %v", err)
		}
		article, err := db.Article.CreateOne(ctx, &ArticleCreate{Title: "Refunds", Body: "A refund reaches you in five days."})
		if err != nil {
			t.Fatalf("create an article: %v", err)
		}
		sure := 0.95
		var asked []string
		answer := deriver.Methods("FillAll", map[string]func(context.Context, deriver.Item) (deriver.Answer, error){
			"Ticket.category": deriver.Method(func(_ context.Context, item deriver.DerivedItem[derivedSQLiteInputs]) (deriver.DerivedAnswer[types.Category], error) {
				if item.Inputs.Subject == nil || !strings.Contains(*item.Inputs.Subject, "charged") {
					return deriver.Failed[types.Category]("inputs", "no subject"), nil
				}
				asked = append(asked, "category:"+item.Model)
				return deriver.DerivedAnswer[types.Category]{Value: types.Category("billing"), Confidence: &sure}, nil
			}),
			"Ticket.priority": deriver.Method(func(_ context.Context, item deriver.DerivedItem[derivedSQLiteInputs]) (deriver.DerivedAnswer[string], error) {
				return deriver.DerivedAnswer[string]{Value: "high", Confidence: &sure}, nil
			}),
			"Article.summary": deriver.Method(func(_ context.Context, item deriver.DerivedItem[articleSQLiteInputs]) (deriver.DerivedAnswer[string], error) {
				return deriver.Value("Refunds take five days."), nil
			}),
		})
		ticketRow := func() map[string]any {
			got, err := db.Ticket.GetOne(ctx, *ticket.Id, nil)
			if err != nil {
				t.Fatalf("read the ticket: %v", err)
			}
			return row(t, got)
		}
		articleRow := func() map[string]any {
			got, err := db.Article.GetOne(ctx, *article.Id, nil)
			if err != nil {
				t.Fatalf("read the article: %v", err)
			}
			return row(t, got)
		}
		done := func() bool {
			tr, ar := ticketRow(), articleRow()
			return tr["category"] == "billing" && tr["priority"] == "high" && ar["summary"] == "Refunds take five days."
		}
		if err := run(t, deriving, answer, done); err != nil {
			t.Fatalf("Run = %v", err)
		}
		if len(asked) != 1 || asked[0] != "category:standard" {
			t.Errorf("the category's method was asked %v, want once with the model standard", asked)
		}
		if tr := ticketRow(); tr["derivedHasStale"] != false || tr["derivedHasFailed"] != false {
			t.Errorf("settled ticket flags = (%v, %v), want (false, false)", tr["derivedHasStale"], tr["derivedHasFailed"])
		}
		page, err := db.GetTicketRepository().Derived().StaleDerivations(deriving, TicketDerivedStaleDerivationsParams{})
		if err != nil {
			t.Fatalf("pull: %v", err)
		}
		for _, item := range page.Items {
			if item.Id == ticket.Id.String() {
				t.Errorf("the ticket's %s is stale after it settled", item.Field)
			}
		}
	})

	t.Run("a value the field's enum refuses counts an attempt and writes no own field", func(t *testing.T) {
		ticket, err := db.Ticket.CreateOne(ctx, &TicketCreate{Subject: "The page is blank", Body: "Nothing loads."})
		if err != nil {
			t.Fatalf("create a ticket: %v", err)
		}
		answer := deriver.Methods("FillAll", map[string]func(context.Context, deriver.Item) (deriver.Answer, error){
			"Ticket.category": deriver.Method(func(context.Context, deriver.DerivedItem[derivedSQLiteInputs]) (deriver.DerivedAnswer[types.Category], error) {
				return deriver.Value(types.Category("weather")), nil
			}),
			"Ticket.priority": deriver.Method(func(context.Context, deriver.DerivedItem[derivedSQLiteInputs]) (deriver.DerivedAnswer[string], error) {
				return deriver.Failed[string]("refused", "the model refused"), nil
			}),
			"Article.summary": deriver.Method(func(context.Context, deriver.DerivedItem[articleSQLiteInputs]) (deriver.DerivedAnswer[string], error) {
				return deriver.Value("A summary."), nil
			}),
		})
		failed := func() bool {
			page, err := db.GetTicketRepository().Derived().FailedDerivations(deriving, TicketDerivedFailedDerivationsParams{})
			if err != nil {
				t.Fatalf("failed derivations: %v", err)
			}
			n := 0
			for _, item := range page.Items {
				if item.Id == ticket.Id.String() {
					n++
				}
			}
			return n == 2
		}
		if err := run(t, deriving, answer, failed); err != nil {
			t.Fatalf("Run = %v", err)
		}
		got, err := db.Ticket.GetOne(ctx, *ticket.Id, nil)
		if err != nil {
			t.Fatalf("read the ticket: %v", err)
		}
		if fields := row(t, got); fields["category"] != nil || fields["priority"] != nil {
			t.Errorf("the ticket holds %v and %v, want no own field written", fields["category"], fields["priority"])
		} else if fields["derivedHasStale"] != false || fields["derivedHasFailed"] != true {
			t.Errorf("failed ticket flags = (%v, %v), want (false, true)", fields["derivedHasStale"], fields["derivedHasFailed"])
		}
	})

	t.Run("a caller without the config's permission ends the loop with the table named", func(t *testing.T) {
		if _, err := db.Ticket.CreateOne(ctx, &TicketCreate{Subject: "Another", Body: "One more."}); err != nil {
			t.Fatalf("create a ticket: %v", err)
		}
		nobody := WithBehaviorCaller(ctx, rules.Caller{Subject: "nobody"})
		answer := func(context.Context, string, deriver.Item) (deriver.Answer, error) {
			return deriver.Answer{Value: json.RawMessage(` + "`\"x\"`" + `)}, nil
		}
		err := run(t, nobody, answer, func() bool { return false })
		refusal, ok := rules.AsRefusal(err)
		if !ok || refusal.Code != rules.CodeForbidden || !strings.Contains(err.Error(), "table Ticket") {
			t.Fatalf("Run = %v, want the core's forbidden with the table named", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want it ended by the refusal, not stopped", err)
		}
	})
}
`
