package pgconverge

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// richDeriveStep is one step of a script the sqlmigrate package writes of
// what a database derives from a RichText column (#1348): a file or a plan
// to apply, or a statement, which must give the rows it wants, each its
// columns joined by a space, when it wants any. One with fails must fail,
// with that in its error.
type richDeriveStep struct {
	Name  string   `json:"name"`
	File  string   `json:"file"`
	Plan  string   `json:"plan"`
	SQL   string   `json:"sql"`
	Want  []string `json:"want"`
	Fails string   `json:"fails"`
}

// TestRichDeriveScripts runs each script under PGCONVERGE_RICH_DERIVE, a directory's
// script.json, in a database of its own.
func TestRichDeriveScripts(t *testing.T) {
	scripts, err := filepath.Glob(filepath.Join(os.Getenv("PGCONVERGE_RICH_DERIVE"), "*", "script.json"))
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PGCONVERGE_RICH_DERIVE") == "" {
		t.Skip("PGCONVERGE_RICH_DERIVE is not set; run through the sqlmigrate package's rich derive tests")
	}
	if len(scripts) == 0 {
		t.Fatal("no script to run")
	}
	ctx := context.Background()
	adminURL := env(t, "PGCONVERGE_DATABASE_URL")
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	for _, script := range scripts {
		dir := filepath.Dir(script)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			conn := scratchDatabase(t, ctx, admin, adminURL)
			var steps []richDeriveStep
			if !readJSON(t, script, &steps) {
				t.Fatal("the script is gone")
			}
			for _, step := range steps {
				switch {
				case step.File != "":
					execScript(t, ctx, conn, dir, step.File)
				case step.Plan != "":
					applyPlan(t, ctx, conn, filepath.Join(dir, step.Plan))
				default:
					got, err := richDeriveRows(ctx, conn, step.SQL)
					if step.Fails != "" {
						if err == nil || !strings.Contains(err.Error(), step.Fails) {
							t.Fatalf("%s: %v, want the error %q", step.Name, err, step.Fails)
						}
						continue
					}
					if err != nil {
						t.Fatalf("%s: %v\n%s", step.Name, err, step.SQL)
					}
					if step.Want != nil && !slices.Equal(got, step.Want) {
						t.Errorf("%s: %q, want %q", step.Name, got, step.Want)
					}
				}
			}
		})
	}
}

// richDeriveRows runs a statement and returns its rows, each its columns'
// text joined by a space; NULL is "NULL".
func richDeriveRows(ctx context.Context, conn *pgx.Conn, sql string) ([]string, error) {
	results, err := conn.PgConn().Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, result := range results {
		for _, row := range result.Rows {
			parts := make([]string, len(row))
			for i, value := range row {
				parts[i] = "NULL"
				if value != nil {
					parts[i] = string(value)
				}
			}
			out = append(out, strings.Join(parts, " "))
		}
	}
	return out, nil
}
