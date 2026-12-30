// The test's side of TestWebhookGoServerServesTheEndpoints (#821), which
// writes it into the generated server's module as probe/main.go: it makes the
// database of fixture-webhook-endpoints-db from the build's DDL, on Postgres
// or in a SQLite file, reads rows back as JSON, and verifies a webhook as a
// receiver that uses the runtime does.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if args[0] == "verify" {
		// verify <secret> <webhook-id> <webhook-timestamp>
		// <webhook-signature> <body>
		headers := map[string]string{"webhook-id": args[2], "webhook-timestamp": args[3], "webhook-signature": args[4]}
		fmt.Println(mcp.VerifyStandardWebhook(args[1], headers, []byte(args[5]), time.Now().Unix(), 0))
		return nil
	}
	driver, source := "pgx", os.Getenv("PROBE_DATABASE_URL")
	if path, ok := strings.CutPrefix(source, "sqlite:"); ok {
		driver, source = "sqlite", path+"?_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open(driver, source)
	if err != nil {
		return err
	}
	defer db.Close()
	switch args[0] {
	case "run":
		// run <file>: the statements of file.
		text, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, string(text))
		return err
	case "query":
		return query(ctx, db, args[1])
	}
	return fmt.Errorf("no command %q", args[0])
}

// query prints the rows text selects, each a JSON object of texts.
func query(ctx context.Context, db *sql.DB, text string) error {
	rows, err := db.QueryContext(ctx, text)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	out := []map[string]string{}
	for rows.Next() {
		cells, into := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range cells {
			into[i] = &cells[i]
		}
		if err := rows.Scan(into...); err != nil {
			return err
		}
		row := map[string]string{}
		for i, column := range columns {
			row[column] = cells[i].String
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}
