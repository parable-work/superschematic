package sqliteconverge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

// TestRichDeriveScripts runs each script under SQLITECONVERGE_RICH_DERIVE, a directory's
// script.json, in a database of its own.
func TestRichDeriveScripts(t *testing.T) {
	scripts, err := filepath.Glob(filepath.Join(os.Getenv("SQLITECONVERGE_RICH_DERIVE"), "*", "script.json"))
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SQLITECONVERGE_RICH_DERIVE") == "" {
		t.Skip("SQLITECONVERGE_RICH_DERIVE is not set; run through the sqlmigrate package's rich derive tests")
	}
	if len(scripts) == 0 {
		t.Fatal("no script to run")
	}
	ctx := context.Background()
	for _, script := range scripts {
		dir := filepath.Dir(script)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			conn := open(t, ctx, "derive.db")
			b, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			var steps []richDeriveStep
			if err := json.Unmarshal(b, &steps); err != nil {
				t.Fatal(err)
			}
			for _, step := range steps {
				switch {
				case step.File != "":
					execScript(t, ctx, conn, dir, step.File)
				case step.Plan != "":
					err := applyPlan(ctx, conn, filepath.Join(dir, step.Plan))
					if step.Fails != "" && err != nil && strings.Contains(err.Error(), step.Fails) {
						continue
					}
					if err != nil || step.Fails != "" {
						t.Fatalf("%s: %v, want the error %q", step.Name, err, step.Fails)
					}
				case step.Want == nil:
					exec(t, ctx, conn, step.SQL)
				default:
					if got := rows(t, ctx, conn, step.SQL); !slices.Equal(got, step.Want) {
						t.Errorf("%s: %q, want %q", step.Name, got, step.Want)
					}
				}
			}
		})
	}
}
