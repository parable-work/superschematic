package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
	"github.com/parable-work/superschematic/runtime/migrate/go/sqlite"
)

// describe runs a describe document (migrate.DescribeDocument) on the
// Postgres or SQLite --database-url names and prints what the database
// described of each statement as JSON (migrate.DescribeResult).
// `superschematic queries verify` writes the document and judges the result (D86).
func describe(ctx context.Context, args []string, o options) error {
	fs, urlFlag := flags("describe", o)
	path := fs.String("statements", "", "the describe `document` superschematic queries verify wrote")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *path == "" {
		return usageErrorf("describe needs --statements")
	}
	url, err := databaseURL(*urlFlag, o)
	if err != nil {
		return err
	}
	dialect := migrate.URLDialect(url)
	if dialect != migrate.Postgres && dialect != migrate.SQLite {
		return usageErrorf("describe prepares statements on Postgres or SQLite; %q is no postgres:// or sqlite: URL", url)
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	doc, err := migrate.ReadDescribeDocument(data)
	if err != nil {
		return fmt.Errorf("%s: %w", *path, err)
	}
	var result *migrate.DescribeResult
	switch dialect {
	case migrate.Postgres:
		result, err = postgres.Describe(ctx, url, doc)
	case migrate.SQLite:
		result, err = sqlite.Describe(ctx, doc)
	}
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(o.stdout, "%s\n", out)
	return err
}
