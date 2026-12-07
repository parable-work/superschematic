package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/d1"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
	"github.com/parable-work/superschematic/runtime/migrate/go/sqlite"
)

// read runs a read document (migrate.ReadDocument), which the console of a
// stack writes (#700), on the database --database-url names, and prints
// what it read as JSON (migrate.ReadResult). It cannot write: on Postgres
// its statements run in a READ ONLY transaction, and it opens a SQLite file
// to read it alone, so it creates no file and no row. A D1 database is
// refused, since it has no transaction that cannot write.
func read(ctx context.Context, args []string, o options) error {
	fs, urlFlag := flags("read", o)
	ref := fs.String("read", "", "the read `document`: a path")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *ref == "" {
		return usageErrorf("read needs --read")
	}
	url, err := databaseURL(*urlFlag, o)
	if err != nil {
		return err
	}
	if d1.IsURL(url) {
		return usageErrorf("read reads a Postgres database or a SQLite file; %q is a D1 database", url)
	}
	data, err := os.ReadFile(*ref)
	if err != nil {
		return err
	}
	doc, err := migrate.ReadReadDocument(data)
	if err != nil {
		return fmt.Errorf("%s: %w", *ref, err)
	}
	if dialect := migrate.URLDialect(url); dialect != doc.DialectOf() {
		return fmt.Errorf("read of %s: the document's statements are %s's, and the database URL selects %s", doc.Service, doc.DialectOf(), dialect)
	}
	var driver migrate.Driver
	if doc.DialectOf() == migrate.Postgres {
		d, err := postgres.Open(ctx, url, postgres.Options{})
		if err != nil {
			return err
		}
		defer func() { _ = d.Close(context.WithoutCancel(ctx)) }()
		driver = d
	} else {
		d, err := sqlite.OpenReadOnly(ctx, url, sqlite.Options{})
		if err != nil {
			return err
		}
		defer func() { _ = d.Close(context.WithoutCancel(ctx)) }()
		driver = d
	}
	result, err := migrate.RunRead(ctx, driver, doc)
	if err != nil {
		return err
	}
	out, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(o.stdout, "%s\n", out)
	return err
}
