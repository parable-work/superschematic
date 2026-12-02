package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"modernc.org/sqlite"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

// columnInformer is the modernc.org/sqlite driver connection method that
// prepares a statement with sqlite3_prepare_v2 and reads its output column
// metadata without executing the query.
type columnInformer interface {
	ColumnInfo(query string) ([]sqlite.ColumnInfo, error)
}

// Describe applies doc's DDL to an in-memory SQLite database, prepares each of
// doc's statements there and returns the output columns SQLite reports, or the
// error SQLite refused the statement with. SQLite does not infer bind-parameter
// types or column NOT NULL constraints during prepare, so Params is left empty
// and NotNull stays false.
func Describe(ctx context.Context, doc *migrate.DescribeDocument) (*migrate.DescribeResult, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("sqlite: open in-memory database: %w", err)
	}
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: connect in-memory database: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return nil, fmt.Errorf("sqlite: PRAGMA foreign_keys = ON: %w", err)
	}
	if strings.TrimSpace(doc.DDL) != "" {
		if _, err := conn.ExecContext(ctx, doc.DDL); err != nil {
			return nil, fmt.Errorf("sqlite: apply create.sql: %w", err)
		}
	}

	out := &migrate.DescribeResult{Version: migrate.DescribeVersion}
	for _, st := range doc.Statements {
		desc, err := describeStatement(conn, st)
		if err != nil {
			return nil, err
		}
		out.Statements = append(out.Statements, desc)
	}
	return out, nil
}

func describeStatement(conn *sql.Conn, st migrate.DescribeStatement) (migrate.StatementDescription, error) {
	out := migrate.StatementDescription{ID: st.ID}
	var cols []sqlite.ColumnInfo
	var prepErr error
	err := conn.Raw(func(driverConn any) error {
		ci, ok := driverConn.(columnInformer)
		if !ok {
			return fmt.Errorf("sqlite: driver connection %T does not support ColumnInfo", driverConn)
		}
		cols, prepErr = ci.ColumnInfo(st.SQL)
		return nil
	})
	if err != nil {
		return out, err
	}
	if prepErr != nil {
		out.Error = prepErr.Error()
		return out, nil
	}
	for _, c := range cols {
		out.Columns = append(out.Columns, migrate.DescribedColumn{
			Name: c.Name,
			DescribedType: migrate.DescribedType{
				Type: c.DeclType,
				Name: strings.ToLower(c.DeclType),
			},
			Table:  c.TableName,
			Column: c.OriginName,
		})
	}
	return out, nil
}
