package subscribe

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var pgChannelPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// pgNotificationConn is the minimal dedicated pgx connection surface used by
// PostgresListener (enabling deterministic unit tests without a live database).
type pgNotificationConn interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// PostgresOption configures ListenPostgres / ListenPostgresConfig.
type PostgresOption func(*postgresOptions)

type postgresOptions struct {
	channel        string
	raw            bool
	initialBackoff time.Duration
	maxBackoff     time.Duration
	onError        func(error)
	connect        func(ctx context.Context) (pgNotificationConn, error)
}

// WithChannel overrides the Postgres LISTEN channel (defaults to NotifyChannel).
func WithChannel(channel string) PostgresOption {
	return func(o *postgresOptions) {
		o.channel = channel
	}
}

// WithRawPayloads hands each notification on the channel to the hub as
// it came, Notice{Table: channel, Key: payload}, without reading it as a
// @notifyChanges notice: a channel whose payload is plain text, such as
// the MCP event log's seq (mcp.EventsNotifyChannel, #1106).
func WithRawPayloads() PostgresOption {
	return func(o *postgresOptions) {
		o.raw = true
	}
}

// WithBackoff configures the initial and maximum reconnect backoff durations.
func WithBackoff(initial, maximum time.Duration) PostgresOption {
	return func(o *postgresOptions) {
		o.initialBackoff = initial
		o.maxBackoff = maximum
	}
}

// WithErrorHandler sets a callback invoked on LISTEN connection/reconnect errors.
func WithErrorHandler(fn func(error)) PostgresOption {
	return func(o *postgresOptions) {
		o.onError = fn
	}
}

// PostgresListener owns a dedicated PostgreSQL LISTEN connection that feeds
// parsed @notifyChanges notices into a Hub, reconnecting with exponential
// backoff on connection loss and calling Hub.NotifyAll after reconnect.
type PostgresListener struct {
	hub       Hub
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

// ListenPostgres opens a dedicated Postgres connection from connString (never
// borrowed from a pgxpool.Pool) and listens for @notifyChanges notifications.
func ListenPostgres(ctx context.Context, connString string, hub Hub, opts ...PostgresOption) (*PostgresListener, error) {
	cfg, err := pgx.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("subscribe: parse postgres config: %w", err)
	}
	return ListenPostgresConfig(ctx, cfg, hub, opts...)
}

// ListenPostgresConfig opens a dedicated Postgres connection from cfg and
// listens for @notifyChanges notifications.
func ListenPostgresConfig(ctx context.Context, cfg *pgx.ConnConfig, hub Hub, opts ...PostgresOption) (*PostgresListener, error) {
	if cfg == nil {
		return nil, fmt.Errorf("subscribe: postgres conn config is nil")
	}
	return ListenPostgresDialer(ctx, func(context.Context) (*pgx.ConnConfig, error) {
		return cfg.Copy(), nil
	}, hub, opts...)
}

// ListenPostgresDialer starts a dedicated Postgres LISTEN loop that builds a
// fresh *pgx.ConnConfig (e.g., with a Cloud SQL dialer) on every connect attempt.
func ListenPostgresDialer(
	ctx context.Context,
	buildConfig func(context.Context) (*pgx.ConnConfig, error),
	hub Hub,
	opts ...PostgresOption,
) (*PostgresListener, error) {
	if hub == nil {
		return nil, fmt.Errorf("subscribe: hub is nil")
	}
	o := postgresOptions{
		channel:        NotifyChannel,
		initialBackoff: 250 * time.Millisecond,
		maxBackoff:     10 * time.Second,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !pgChannelPattern.MatchString(o.channel) {
		return nil, fmt.Errorf("subscribe: invalid postgres LISTEN channel %q", o.channel)
	}
	if o.initialBackoff < 10*time.Millisecond {
		o.initialBackoff = 10 * time.Millisecond
	}
	if o.maxBackoff < o.initialBackoff {
		o.maxBackoff = o.initialBackoff
	}
	if o.connect == nil {
		if buildConfig == nil {
			return nil, fmt.Errorf("subscribe: postgres config builder is nil")
		}
		o.connect = func(cctx context.Context) (pgNotificationConn, error) {
			cfg, err := buildConfig(cctx)
			if err != nil {
				return nil, err
			}
			return pgx.ConnectConfig(cctx, cfg)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	l := &PostgresListener{
		hub:    hub,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	go l.run(runCtx, o)
	return l, nil
}

func (l *PostgresListener) run(ctx context.Context, o postgresOptions) {
	defer close(l.done)

	backoff := o.initialBackoff
	hasConnectedOnce := false
	listenSQL := fmt.Sprintf(`LISTEN "%s"`, o.channel)

	reportErr := func(err error) {
		if err != nil && ctx.Err() == nil && o.onError != nil {
			o.onError(err)
		}
	}

	for ctx.Err() == nil {
		conn, err := o.connect(ctx)
		if err != nil {
			reportErr(err)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(o.maxBackoff, backoff*2)
			continue
		}

		if _, err := conn.Exec(ctx, listenSQL); err != nil {
			reportErr(err)
			closeConn(conn)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(o.maxBackoff, backoff*2)
			continue
		}

		backoff = o.initialBackoff
		if hasConnectedOnce {
			// Wake all open streams after a dropped LISTEN connection so no
			// changes committed during the outage are missed.
			l.hub.NotifyAll()
		}
		hasConnectedOnce = true

		for ctx.Err() == nil {
			n, err := conn.WaitForNotification(ctx)
			if err != nil {
				reportErr(err)
				break
			}
			if n == nil || n.Channel != o.channel || n.Payload == "" {
				continue
			}
			if o.raw {
				l.hub.Notify(Notice{Table: o.channel, Key: n.Payload})
				continue
			}
			if notice, ok := ParseNotice(n.Payload); ok {
				l.hub.Notify(notice)
			}
		}

		closeConn(conn)
		if ctx.Err() != nil {
			return
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = min(o.maxBackoff, backoff*2)
	}
}

// Close stops reconnecting, closes the hub (emitting `event: reconnect` to open
// SSE streams), and waits for the LISTEN goroutine to exit.
func (l *PostgresListener) Close() error {
	l.closeOnce.Do(func() {
		l.cancel()
		l.hub.Close()
		<-l.done
	})
	return nil
}

func closeConn(conn pgNotificationConn) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Close(closeCtx)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
