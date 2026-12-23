package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	orm "example.com/schemas/orm/fixture-importer-db"
)

// openDatabase is the ORM and a handle beside it over ddl, in a schema of
// its own, which end drops.
func openDatabase(ctx context.Context, ddl string) (*orm.Database, *sql.DB, func(), error) {
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		return nil, nil, nil, err
	}
	schema := fmt.Sprintf("importer_go_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		return nil, nil, nil, err
	}
	if _, err := pool.Exec(ctx, ddl); err != nil {
		return nil, nil, nil, err
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		return nil, nil, nil, err
	}
	raw := stdlib.OpenDBFromPool(pool)
	return db, raw, func() {
		_ = raw.Close()
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		pool.Close()
	}, nil
}
