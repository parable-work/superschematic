package migrate_test

import (
	"strings"
	"testing"
	"time"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

// scaleConfig is a worker that runs from one to five instances, each
// handling four messages at a time.
func scaleConfig() migrate.ScaleConfig {
	return migrate.ScaleConfig{
		Version: migrate.ScaleVersion, Worker: "shop-orders-fulfil-orders",
		Instances: 1, MaxInstances: 5, Concurrency: 4,
		CloudSQL: migrate.CloudSQLConnection{Instance: "acme-staging:us-east1:shop-db", User: "shop-migrator@acme-staging.iam"},
		Database: "shop_db", Tables: []string{"order_placed_queue"},
	}
}

// TestDecide holds the scaler's rule (D53, amended): desired is
// ceil(depth / concurrency) clamped to the range; up at once; down one
// instance at a time, each after the desired count stayed below the
// pool's for five minutes; a count outside the range to its bound at once.
func TestDecide(t *testing.T) {
	c := scaleConfig()
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	minute := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	for _, tc := range []struct {
		name       string
		depth      int64
		current    int
		belowSince time.Time
		now        time.Time
		desired    int
		next       int
		below      time.Time
	}{
		{name: "an empty queue at the fewest", depth: 0, current: 1, now: t0, desired: 1, next: 1},
		{name: "one message", depth: 1, current: 1, now: t0, desired: 1, next: 1},
		{name: "five messages need two", depth: 5, current: 1, now: t0, desired: 2, next: 2},
		{name: "nine messages need three, at once", depth: 9, current: 1, now: t0, desired: 3, next: 3},
		{name: "a deep queue stops at the most", depth: 1000, current: 2, now: t0, desired: 5, next: 5},
		{name: "growing clears a wait to go down", depth: 20, current: 3, belowSince: t0, now: minute(2), desired: 5, next: 5},
		{name: "fewer needed starts the wait", depth: 0, current: 3, now: t0, desired: 1, next: 3, below: t0},
		{name: "still waiting after four minutes", depth: 0, current: 3, belowSince: t0, now: minute(4), desired: 1, next: 3, below: t0},
		{name: "after five minutes one goes, and the wait starts again", depth: 0, current: 3, belowSince: t0, now: minute(5), desired: 1, next: 2, below: minute(5)},
		{name: "the last step leaves no wait", depth: 0, current: 2, belowSince: t0, now: minute(5), desired: 1, next: 1},
		{name: "what it runs is what it needs", depth: 8, current: 2, belowSince: t0, now: minute(9), desired: 2, next: 2},
		{name: "over the most goes to it at once", depth: 0, current: 7, now: t0, desired: 1, next: 5},
		{name: "under the fewest goes to it at once", depth: 0, current: 0, now: t0, desired: 1, next: 1},
		{name: "a wait from the future starts again", depth: 0, current: 3, belowSince: minute(10), now: t0, desired: 1, next: 3, below: t0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := migrate.Decide(c, tc.depth, tc.current, tc.belowSince, tc.now)
			if d.Desired != tc.desired || d.Next != tc.next || !d.BelowSince.Equal(tc.below) || d.Current != tc.current || d.Depth != tc.depth {
				t.Errorf("Decide(depth %d, current %d, below since %v, at %v) = %+v; want desired %d, next %d, below since %v",
					tc.depth, tc.current, tc.belowSince, tc.now, d, tc.desired, tc.next, tc.below)
			}
			if d.Reason == "" {
				t.Error("no reason")
			}
		})
	}
}

// TestDecideScalesToZero: a worker whose fewest is zero runs none while
// its queue is empty, and wakes at its first message, which nothing
// inside a pool at zero could do.
func TestDecideScalesToZero(t *testing.T) {
	c := scaleConfig()
	c.Instances = 0
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if d := migrate.Decide(c, 1, 0, time.Time{}, t0); d.Next != 1 {
		t.Errorf("a message at zero instances: %+v", d)
	}
	d := migrate.Decide(c, 0, 1, time.Time{}, t0)
	if d.Next != 1 || d.Desired != 0 {
		t.Errorf("an empty queue at one instance: %+v", d)
	}
	if d = migrate.Decide(c, 0, 1, d.BelowSince, t0.Add(migrate.ScaleDownAfter)); d.Next != 0 {
		t.Errorf("an empty queue five minutes later: %+v", d)
	}
}

// TestDecideStepsDownOverTime runs the rule a minute at a time, as the
// scheduler does: a burst of 20 messages takes the pool to five at once,
// and once the queue is empty it gives one back every five minutes.
func TestDecideStepsDownOverTime(t *testing.T) {
	c := scaleConfig()
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	current, below := 1, time.Time{}
	var counts []int
	for m := 0; m <= 22; m++ {
		depth := int64(0)
		if m == 0 {
			depth = 20
		}
		d := migrate.Decide(c, depth, current, below, t0.Add(time.Duration(m)*time.Minute))
		current, below = d.Next, d.BelowSince
		counts = append(counts, current)
	}
	want := []int{5, 5, 5, 5, 5, 5, 4, 4, 4, 4, 4, 3, 3, 3, 3, 3, 2, 2, 2, 2, 2, 1, 1}
	if !equal(counts, want) {
		t.Errorf("the counts minute by minute are %v, want %v", counts, want)
	}
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReadScaleConfig reads a pool's scale document and refuses one the
// scaler cannot act on.
func TestReadScaleConfig(t *testing.T) {
	const good = `{"version":1,"worker":"w","instances":1,"maxInstances":5,"concurrency":4,` +
		`"cloudSql":{"instance":"acme-staging:us-east1:shop-db","user":"shop-migrator@acme-staging.iam"},"database":"shop_db","tables":["order_placed_queue","x_queue"]}`
	c, err := migrate.ReadScaleConfig([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxInstances != 5 || strings.Join(c.Tables, ",") != "order_placed_queue,x_queue" {
		t.Errorf("read %+v", c)
	}
	for _, tc := range []struct{ from, to, want string }{
		{`"version":1`, `"version":2`, "version 2"},
		{`"maxInstances":5`, `"maxInstances":1`, "it is over instances"},
		{`"instances":1`, `"instances":-1`, "zero or more"},
		{`"concurrency":4`, `"concurrency":0`, "one or more"},
		{`"database":"shop_db"`, `"database":""`, "no database"},
		{`["order_placed_queue","x_queue"]`, `[]`, "no queue table"},
		{`"x_queue"`, `"x\"; DROP TABLE y; --"`, "is not a queue table's name"},
		{`"shop-migrator@acme-staging.iam"`, `"shop-migrator@acme-staging.iam.gserviceaccount.com"`, "want the IAM database user"},
		{`"worker":"w",`, `"worker":"w","extra":1,`, "unknown field"},
	} {
		if _, err := migrate.ReadScaleConfig([]byte(strings.Replace(good, tc.from, tc.to, 1))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.to, err, tc.want)
		}
	}
}

// TestDepthStatement reads a behavior worker's queues as one sum.
func TestDepthStatement(t *testing.T) {
	got := migrate.DepthStatement([]string{"a_queue", "b_queue"})
	want := `SELECT COALESCE(sum(n), 0)::bigint FROM (
  SELECT count(*) AS n FROM "a_queue" WHERE (state = 'ready' AND due_at <= now()) OR state = 'claimed'
  UNION ALL
  SELECT count(*) AS n FROM "b_queue" WHERE (state = 'ready' AND due_at <= now()) OR state = 'claimed'
) AS depth`
	if got != want {
		t.Errorf("DepthStatement =\n%s\nwant\n%s", got, want)
	}
}
