package pgcheck

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestScriptOnPostgres applies create.sql, runs the numbered scripts of
// PGCHECK_SQL_DIR in order (1.sql, 2.sql, ...), and writes what each
// answers to a file beside it (1.out): the rows of its last statement, a
// line each with their values between bars, or the line ERROR and the
// error's message. The caller, which wrote the scripts, judges the answers.
func TestScriptOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn := scratchDatabase(t, ctx, "superschematic_script")
	execScript(t, ctx, conn, "create.sql", readSQL(t, "create.sql"))
	dir := env(t, "PGCHECK_SQL_DIR")
	for i := 1; ; i++ {
		name := filepath.Join(dir, fmt.Sprintf("%d.sql", i))
		script, err := os.ReadFile(name)
		if os.IsNotExist(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		results, err := conn.PgConn().Exec(ctx, string(script)).ReadAll()
		if err != nil {
			fmt.Fprintf(&out, "ERROR %s\n", err)
		} else if len(results) > 0 {
			for _, row := range results[len(results)-1].Rows {
				values := make([]string, len(row))
				for c, value := range row {
					values[c] = string(value)
				}
				out.WriteString(strings.Join(values, "|") + "\n")
			}
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.out", i)), []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
