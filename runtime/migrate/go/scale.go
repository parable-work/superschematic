package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The worker scaler (`superschematic-migrate scale`, runtime/migrate/
// README.md, "Scaling"; docs/stack-model.md, section 8.8; D53, amended). A
// Cloud Run worker pool runs the instance count it is given and scales
// none by itself, so a worker whose settings give it a range, maxInstances
// over instances, has a Cloud Scheduler job run the migration job every
// minute with `scale --worker-pool <pool>`. Each run:
//
//  1. reads the pool, whose annotation ScaleAnnotation is the scale
//     document the deploy wrote (ScaleConfig): the range, the worker's
//     concurrency, and the database and queue tables its depth is read
//     from;
//  2. in one transaction on that database, takes the pool's row of the
//     scaler table (ScalerTable) FOR UPDATE, so two runs that overlap
//     decide one after the other, reads the queues' depth, and decides
//     (Decide);
//  3. sets the pool's instance count when the decision changes it, and
//     records the decision in the row before it commits.
//
// The scaler table is the runner's own, beside its state tables: it is
// created when missing, no server is given privileges on it
// (StateTables), and drift ignores it, as it ignores every superschematic_
// table.

// ScaleAnnotation is the worker pool's annotation that holds its scale
// document. The gcp target writes it (extensions/gcp, lowerWorker).
const ScaleAnnotation = "superschematic.dev/scale"

// ScaleVersion is the version of the scale document.
const ScaleVersion = 1

// ScalerTable is the scaler's table: a row per scaled worker pool.
const ScalerTable = "superschematic_scaler"

// ScaleDownAfter is how long the desired count stays below the pool's
// before the scaler takes one instance away, and how long it waits again
// before the next.
const ScaleDownAfter = 5 * time.Minute

// ScaleConfig is a scale document: what the deploy decided about a scaled
// worker, which the scaler reads from its pool's annotation.
type ScaleConfig struct {
	// Version is ScaleVersion.
	Version int `json:"version"`

	// Worker names the worker, for what the scaler prints.
	Worker string `json:"worker"`

	// Instances is the fewest instances the pool runs, zero or more, and
	// MaxInstances the most, over Instances. Concurrency is how many
	// messages each instance handles at a time.
	Instances    int `json:"instances"`
	MaxInstances int `json:"maxInstances"`
	Concurrency  int `json:"concurrency"`

	// CloudSQL is the database's instance and the IAM database user the
	// scaler connects as, the migrator's, and Database the database's
	// name on the instance.
	CloudSQL CloudSQLConnection `json:"cloudSql"`
	Database string             `json:"database"`

	// Tables are the worker's queues' tables, unquoted, whose messages
	// make its depth: one, or a behavior worker's several.
	Tables []string `json:"tables"`
}

// tablePattern is a queue table's name the scaler quotes: a Postgres
// identifier of letters, digits and underscores.
var tablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// ReadScaleConfig decodes and checks a scale document.
func ReadScaleConfig(doc []byte) (*ScaleConfig, error) {
	var c ScaleConfig
	decoder := json.NewDecoder(bytes.NewReader(doc))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return nil, fmt.Errorf("scale document: %w", err)
	}
	if c.Version != ScaleVersion {
		return nil, fmt.Errorf("scale document version %d; this runner reads version %d", c.Version, ScaleVersion)
	}
	switch {
	case c.Instances < 0:
		return nil, fmt.Errorf("scale document: instances is %d; it is zero or more", c.Instances)
	case c.MaxInstances <= c.Instances:
		return nil, fmt.Errorf("scale document: maxInstances is %d; it is over instances, %d", c.MaxInstances, c.Instances)
	case c.Concurrency < 1:
		return nil, fmt.Errorf("scale document: concurrency is %d; it is one or more", c.Concurrency)
	case c.Database == "":
		return nil, fmt.Errorf("scale document: it names no database")
	case len(c.Tables) == 0:
		return nil, fmt.Errorf("scale document: it names no queue table")
	}
	if err := c.CloudSQL.Check(); err != nil {
		return nil, fmt.Errorf("scale document: %w", err)
	}
	for _, t := range c.Tables {
		if !tablePattern.MatchString(t) {
			return nil, fmt.Errorf("scale document: %q is not a queue table's name", t)
		}
	}
	return &c, nil
}

// ScaleDecision is what one run of the scaler decided.
type ScaleDecision struct {
	// Depth is the queues' ready and due messages and claimed ones;
	// Desired the count they need, ceil(Depth / concurrency), clamped to
	// the range.
	Depth   int64 `json:"depth"`
	Desired int   `json:"desired"`

	// Current is the pool's count as the run found it, and Next the count
	// it leaves: Current when it changes nothing.
	Current int `json:"current"`
	Next    int `json:"next"`

	// BelowSince is when Desired went below the pool's count and stayed
	// there, which a step down waits ScaleDownAfter from; zero when it is
	// not below.
	BelowSince time.Time `json:"belowSince,omitzero"`

	// Reason says why it changed the count, or did not.
	Reason string `json:"reason"`
}

// Decide is the scaler's rule (D53, amended). desired is ceil(depth /
// concurrency), clamped to [Instances, MaxInstances]. A count outside the
// range, as when the deploy moved the range, goes to its nearest bound at
// once. Over it, desired is taken at once: a queue that grows is served
// now. Under it, the count waits until desired has stayed below it for
// ScaleDownAfter, then drops by one, and waits ScaleDownAfter again, so a
// burst does not flap the pool and a drained queue gives its instances
// back in steps. belowSince is when desired went below, as the last run
// recorded it, zero when it was not.
func Decide(c ScaleConfig, depth int64, current int, belowSince, now time.Time) ScaleDecision {
	d := ScaleDecision{Depth: depth, Current: current, Next: current}
	need := int64(0)
	if depth > 0 {
		need = (depth + int64(c.Concurrency) - 1) / int64(c.Concurrency)
	}
	d.Desired = int(min(max(need, int64(c.Instances)), int64(c.MaxInstances)))
	switch {
	case current > c.MaxInstances:
		d.Next = c.MaxInstances
		d.Reason = fmt.Sprintf("the pool ran %d, over its most, %d", current, c.MaxInstances)
	case current < c.Instances || d.Desired > current:
		d.Next = max(d.Desired, c.Instances)
		if current < c.Instances && d.Desired == c.Instances {
			d.Reason = fmt.Sprintf("the pool ran %d, under its fewest, %d", current, c.Instances)
		} else {
			d.Reason = fmt.Sprintf("%d message(s) need %d instance(s)", depth, d.Desired)
		}
	case d.Desired == current:
		d.Reason = fmt.Sprintf("%d message(s) need the %d instance(s) it runs", depth, current)
	case belowSince.IsZero() || belowSince.After(now):
		d.BelowSince = now
		d.Reason = fmt.Sprintf("%d message(s) need %d instance(s); it waits %s before it takes one away", depth, d.Desired, ScaleDownAfter)
	case now.Sub(belowSince) < ScaleDownAfter:
		d.BelowSince = belowSince
		d.Reason = fmt.Sprintf("%d message(s) need %d instance(s), fewer since %s; it waits until %s", depth, d.Desired, belowSince.UTC().Format(time.RFC3339), belowSince.Add(ScaleDownAfter).UTC().Format(time.RFC3339))
	default:
		d.Next = current - 1
		if d.Next > d.Desired {
			// Another step may follow, after another wait.
			d.BelowSince = now
		}
		d.Reason = fmt.Sprintf("%d message(s) need %d instance(s), fewer for %s; it takes one away", depth, d.Desired, ScaleDownAfter)
	}
	return d
}

// ScalePool is the worker pool a run scales: its count, read and set.
type ScalePool interface {
	// Instances returns the pool's instance count.
	Instances(ctx context.Context) (int, error)
	// SetInstances sets it.
	SetInstances(ctx context.Context, n int) error
}

// scalerCreate creates the scaler table when it is missing. Its times are
// RFC 3339 text in UTC, empty for none, as the runner's clock writes them.
const scalerCreate = `CREATE TABLE IF NOT EXISTS ` + ScalerTable + ` (
  worker_pool TEXT PRIMARY KEY,
  instances   BIGINT NOT NULL,
  desired     BIGINT NOT NULL,
  depth       BIGINT NOT NULL,
  below_since TEXT NOT NULL DEFAULT '',
  changed_at  TEXT NOT NULL DEFAULT '',
  checked_at  TEXT NOT NULL
)`

// scaleTime is how the scaler table writes a time.
const scaleTime = "2006-01-02T15:04:05.000Z07:00"

// DepthStatement returns the statement that reads the depth of a worker's
// queues on Postgres: the messages ready and due, and the claimed ones,
// whose claim is live or expired and due to be claimed again, of each
// table, summed. It reads the columns every queue table keeps (ir.
// QueueColumns): state, due_at.
func DepthStatement(tables []string) string {
	parts := make([]string, 0, len(tables))
	for _, t := range tables {
		parts = append(parts, `SELECT count(*) AS n FROM "`+strings.ReplaceAll(t, `"`, `""`)+`" WHERE (state = 'ready' AND due_at <= now()) OR state = 'claimed'`)
	}
	return "SELECT COALESCE(sum(n), 0)::bigint FROM (\n  " + strings.Join(parts, "\n  UNION ALL\n  ") + "\n) AS depth"
}

// RunScale runs one decision for pool on driver, a Postgres database that
// holds the worker's queues, at now, and returns it. It changes the
// pool's count, and records the decision, under the pool's row lock.
func RunScale(ctx context.Context, driver Driver, name string, c *ScaleConfig, pool ScalePool, now time.Time) (ScaleDecision, error) {
	if driver.Dialect() != Postgres {
		return ScaleDecision{}, fmt.Errorf("the scaler reads a queue's depth on Postgres, not %s", driver.Dialect())
	}
	if err := driver.Session(ctx, func(ctx context.Context, conn Conn) error {
		return conn.Exec(ctx, scalerCreate)
	}); err != nil {
		return ScaleDecision{}, fmt.Errorf("the scaler table: %w", err)
	}
	var d ScaleDecision
	err := driver.Transact(ctx, TxOptions{}, func(ctx context.Context, conn Conn) error {
		if err := conn.Exec(ctx, `INSERT INTO `+ScalerTable+` (worker_pool, instances, desired, depth, checked_at) VALUES ($1, 0, 0, 0, $2) ON CONFLICT (worker_pool) DO NOTHING`,
			name, now.UTC().Format(scaleTime)); err != nil {
			return err
		}
		var below string
		if err := conn.Query(ctx, `SELECT below_since FROM `+ScalerTable+` WHERE worker_pool = $1 FOR UPDATE`, []any{name}, func(scan func(dest ...any) error) error {
			return scan(&below)
		}); err != nil {
			return err
		}
		var belowSince time.Time
		if below != "" {
			t, err := time.Parse(scaleTime, below)
			if err != nil {
				return fmt.Errorf("the scaler table's below_since of %s, %q: %w", name, below, err)
			}
			belowSince = t
		}
		var depth int64
		if err := conn.Query(ctx, DepthStatement(c.Tables), nil, func(scan func(dest ...any) error) error {
			return scan(&depth)
		}); err != nil {
			return fmt.Errorf("the depth of %s: %w", strings.Join(c.Tables, ", "), err)
		}
		current, err := pool.Instances(ctx)
		if err != nil {
			return err
		}
		d = Decide(*c, depth, current, belowSince, now)
		changed := ""
		if d.Next != d.Current {
			if err := pool.SetInstances(ctx, d.Next); err != nil {
				return err
			}
			changed = now.UTC().Format(scaleTime)
		}
		below = ""
		if !d.BelowSince.IsZero() {
			below = d.BelowSince.UTC().Format(scaleTime)
		}
		return conn.Exec(ctx, `UPDATE `+ScalerTable+` SET instances = $2, desired = $3, depth = $4, below_since = $5,
  changed_at = CASE WHEN $6 = '' THEN changed_at ELSE $6 END, checked_at = $7
WHERE worker_pool = $1`,
			name, int64(d.Next), int64(d.Desired), d.Depth, below, changed, now.UTC().Format(scaleTime))
	})
	return d, err
}
