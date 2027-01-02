// Package cloudsql connects to Cloud SQL with IAM database authentication.
// The connector fetches a token for the workload's service account.
package cloudsql

import (
	"context"
	"fmt"
	"net"
	"sync"

	"cloud.google.com/go/cloudsqlconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// cloudSQLDialer is the process's one Cloud SQL dialer, shared by every
// database it reaches on Cloud SQL and built when the first connects. It
// lives as long as the process. It refreshes an instance's certificate
// when a dial needs it, not in the background: Cloud Run throttles an
// instance's CPU between requests, which would starve a background refresh.
var cloudSQLDialer struct {
	once   sync.Once
	dialer *cloudsqlconn.Dialer
	err    error
}

// cloudSQLDial dials a Cloud SQL instance by its connection name, as the
// dialer's Dial does.
type cloudSQLDial func(ctx context.Context, instance string, opts ...cloudsqlconn.DialOption) (net.Conn, error)

// cloudSQLDialerOf builds the dialer once, reading the process's
// application default credentials, its service account's on Cloud Run,
// for the database field named field.
func cloudSQLDialerOf(ctx context.Context, field string) (*cloudsqlconn.Dialer, error) {
	cloudSQLDialer.once.Do(func() {
		// The dialer outlives run's context, which SIGTERM cancels while
		// the requests in flight still query.
		cloudSQLDialer.dialer, cloudSQLDialer.err = cloudsqlconn.NewDialer(context.WithoutCancel(ctx),
			cloudsqlconn.WithIAMAuthN(), cloudsqlconn.WithLazyRefresh())
	})
	if cloudSQLDialer.err != nil {
		return nil, fmt.Errorf("%s: the Cloud SQL connector: %w", field, cloudSQLDialer.err)
	}
	return cloudSQLDialer.dialer, nil
}

// Connect builds the pool of the database field named field, which
// the environment sets as field_CLOUD_SQL_INSTANCE, field_CLOUD_SQL_DATABASE
// and field_CLOUD_SQL_USER. The pool connects when it is first used.
func Connect(ctx context.Context, field string, db stackconfig.CloudSQL) (*pgxpool.Pool, error) {
	dialer, err := cloudSQLDialerOf(ctx, field)
	if err != nil {
		return nil, err
	}
	config, err := cloudSQLConfig(db, dialer.Dial)
	if err != nil {
		return nil, fmt.Errorf("%s: Cloud SQL instance %s: %w", field, db.Instance, err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("%s: Cloud SQL instance %s: %w", field, db.Instance, err)
	}
	return pool, nil
}

// cloudSQLConfig is the pool configuration of the Cloud SQL database db:
// it logs in to db.Database as db.User with no password, over connections
// dial makes to db.Instance. The connector's connections are already
// encrypted, so pgx adds no TLS of its own. Its host is the instance's
// connection name, which pgx neither resolves nor dials, so errors name
// the instance.
func cloudSQLConfig(db stackconfig.CloudSQL, dial cloudSQLDial) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig("sslmode=disable")
	if err != nil {
		return nil, err
	}
	conn := config.ConnConfig
	conn.Host, conn.User, conn.Database, conn.Password = db.Instance, db.User, db.Database, ""
	conn.TLSConfig, conn.Fallbacks = nil, nil
	conn.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		return []string{host}, nil
	}
	conn.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dial(ctx, db.Instance)
	}
	return config, nil
}
