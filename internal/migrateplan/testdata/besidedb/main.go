// Command besidedb runs a script on a new database: `besidedb <server>
// <script.json>`, where server is a Postgres URL whose role may create a
// database, or "sqlite". The script is a list of steps, each a plan the
// migration runner applies ({"apply": ...}), statements to run in one
// transaction ({"exec": ["..."]}) or a query of one text column that is
// never null ({"query": "..."}). It prints a list of the steps' results: the
// rows a query answers, or the error a step failed with, after which the
// script goes on.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
	"github.com/parable-work/superschematic/runtime/migrate/go/sqlite"
)

type step struct {
	Apply json.RawMessage `json:"apply"`
	Exec  []string        `json:"exec"`
	Query string          `json:"query"`
}

type result struct {
	Error string   `json:"error,omitempty"`
	Rows  []string `json:"rows,omitempty"`
}

func main() {
	if err := run(context.Background(), os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, server, script string) error {
	data, err := os.ReadFile(script)
	if err != nil {
		return err
	}
	var steps []step
	if err := json.Unmarshal(data, &steps); err != nil {
		return err
	}
	driver, drop, err := open(ctx, server)
	if err != nil {
		return err
	}
	results := make([]result, len(steps))
	for i, s := range steps {
		if err := runStep(ctx, driver, s, &results[i]); err != nil {
			results[i].Error = err.Error()
		}
	}
	return errors.Join(json.NewEncoder(os.Stdout).Encode(results), drop())
}

type database interface {
	migrate.Driver
	Close(ctx context.Context) error
}

// open makes a new database and connects to it; drop removes it.
func open(ctx context.Context, server string) (database, func() error, error) {
	if server == "sqlite" {
		dir, err := os.MkdirTemp("", "besidedb")
		if err != nil {
			return nil, nil, err
		}
		driver, err := sqlite.Open(ctx, filepath.Join(dir, "test.db"), sqlite.Options{})
		if err != nil {
			return nil, nil, err
		}
		return driver, func() error { return errors.Join(driver.Close(ctx), os.RemoveAll(dir)) }, nil
	}
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	name := fmt.Sprintf("besidedb_%d", os.Getpid())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return nil, nil, err
	}
	drop := func() error {
		_, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		return errors.Join(err, admin.Close(ctx))
	}
	config, err := pgx.ParseConfig(server)
	if err != nil {
		return nil, nil, errors.Join(err, drop())
	}
	url := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", config.User, config.Password, config.Host, config.Port, name)
	driver, err := postgres.Open(ctx, url, postgres.Options{})
	if err != nil {
		return nil, nil, errors.Join(err, drop())
	}
	return driver, func() error { return errors.Join(driver.Close(ctx), drop()) }, nil
}

func runStep(ctx context.Context, driver migrate.Driver, s step, out *result) error {
	if len(s.Apply) > 0 {
		plan, err := migrate.ReadPlan(s.Apply)
		if err != nil {
			return err
		}
		_, err = (&migrate.Runner{Driver: driver, Log: os.Stderr}).Apply(ctx, plan, migrate.All)
		return err
	}
	return driver.Transact(ctx, migrate.TxOptions{}, func(ctx context.Context, conn migrate.Conn) error {
		for _, statement := range s.Exec {
			if err := conn.Exec(ctx, statement); err != nil {
				return err
			}
		}
		if s.Query == "" {
			return nil
		}
		return conn.Query(ctx, s.Query, nil, func(scan func(dest ...any) error) error {
			var value string
			if err := scan(&value); err != nil {
				return err
			}
			out.Rows = append(out.Rows, value)
			return nil
		})
	})
}
