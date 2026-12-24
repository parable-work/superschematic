package main

import (
	"context"
	"database/sql"
	"os"

	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-importer-db"
)

// openDatabase is the ORM and a handle beside it over ddl, on the file
// SQLITE_FILE.
func openDatabase(ctx context.Context, ddl string) (*orm.SQLiteDatabase, *sql.DB, func(), error) {
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(os.Getenv("SQLITE_FILE")))
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := raw.ExecContext(ctx, ddl); err != nil {
		return nil, nil, nil, err
	}
	db, err := orm.OpenSQLite(ctx, raw)
	return db, raw, func() { _ = raw.Close() }, err
}
