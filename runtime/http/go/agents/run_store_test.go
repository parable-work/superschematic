package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Run real overlapping transactions, using the small host's definitions and
// only the columns under test. On PostgreSQL each test owns a fresh schema.
type runTestHost struct {
	*sqliteAgentTestHost
	driver         string
	db             *sql.DB
	tx             *sql.Tx
	updates, reads *atomic.Int32
	reject         bool
}

func newRunTestHost(t *testing.T, driver string) *runTestHost {
	t.Helper()
	var db *sql.DB
	columnType := "TEXT"
	if driver == notifications.DialectSQLite {
		var err error
		db, err = sql.Open("sqlite", "file:"+t.TempDir()+"/runs.sqlite?_txlock=immediate&_pragma=busy_timeout(10000)")
		if err != nil {
			t.Fatal(err)
		}
	} else {
		url := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
		if url == "" {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to test PostgreSQL runs")
		}
		cfg, err := pgx.ParseConfig(url)
		if err != nil {
			t.Fatal("invalid PostgreSQL test configuration")
		}
		admin := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { _ = admin.Close() })
		name := fmt.Sprintf("agent_delta_%d", time.Now().UnixNano())
		if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+name+" CASCADE"); err != nil {
				t.Error(err)
			}
		})
		cfg = cfg.Copy()
		cfg.RuntimeParams["search_path"] = name
		db = stdlib.OpenDB(*cfg)
		columnType = "JSONB"
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(6)
	ddl := fmt.Sprintf(`CREATE TABLE agent_run (
		id TEXT PRIMARY KEY, status TEXT, reads INTEGER DEFAULT 0, created_at TEXT,
		input %[1]s, transcript %[1]s, untrusted_calls %[1]s, credential_uses %[1]s)`, columnType)
	if _, err := db.ExecContext(t.Context(), ddl); err != nil {
		t.Fatal(err)
	}
	h := &runTestHost{sqliteAgentTestHost: newSQLiteAgentTestHost(t), db: db, driver: driver, updates: new(atomic.Int32), reads: new(atomic.Int32)}
	for field := range h.odefs.Parts["runs"].Columns {
		switch field {
		case "id", "status", "reads", "createdAt", "input", "transcript", "untrustedCalls", "credentialUses":
		default:
			delete(h.odefs.Parts["runs"].Columns, field)
		}
	}
	return h
}

func (h *runTestHost) Dialect() string                       { return h.driver }
func (h *runTestHost) DirectRunUpdates(context.Context) bool { return h.tx != nil }
func (h *runTestHost) Transaction(ctx context.Context, fn func(notifications.Host) error) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	child := *h
	child.tx = tx
	if err := fn(&child); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *runTestHost) Query(ctx context.Context, query string, args ...any) ([]notifications.Row, error) {
	h.reads.Add(1)
	queryRows := h.db.QueryContext
	if h.tx != nil {
		queryRows = h.tx.QueryContext
	}
	rows, err := queryRows(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return agentRows(rows)
}

func (h *runTestHost) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := h.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

var errRunHook = errors.New("run update refused")

func (h *runTestHost) Update(ctx context.Context, typeName, key string, data json.RawMessage) error {
	h.updates.Add(1)
	if h.reject {
		return errRunHook
	}
	part := h.odefs.Parts["runs"]
	if typeName != part.Type {
		return fmt.Errorf("wrong table %s", typeName)
	}
	var patch map[string]any
	if err := json.Unmarshal(data, &patch); err != nil {
		return err
	}
	tbl := orchestration.Table{Part: part}
	_, err := orchestration.Update(ctx, h, tbl.Where().Eq("id", key), patch)
	return err
}

func TestConcurrentRunUpdates(t *testing.T) {
	for _, driver := range []string{notifications.DialectSQLite, notifications.DialectPostgres} {
		for _, guarded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/guarded=%t", driver, guarded), func(t *testing.T) {
				h := newRunTestHost(t, driver)
				ctx := t.Context()
				if guarded {
					h.odefs.Tables["AgentRun"] = orchestration.TableDef{Uses: map[string]string{"lease": "Lease"}}
				}
				a, err := New(h, Options{Endpoint: "https://example.invalid"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.db.ExecContext(ctx, `INSERT INTO agent_run (id,status,input,transcript) VALUES ('r','running','{"keep":"yes"}','[{"kind":"task","content":"start"}]')`); err != nil {
					t.Fatal(err)
				}
				const n = 12
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range n {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						id := fmt.Sprintf("call-%d", i)
						if err := a.recordCall(ctx, "r", "read", nil, "done", id, map[string]int64{"reads": 1}, true); err != nil {
							t.Error(err)
						}
					}()
				}
				close(start)
				wg.Wait()
				want := int32(0)
				if guarded {
					want = n
				}
				if h.updates.Load() != want || h.reads.Load() != want {
					t.Fatalf("got %d repository updates, %d reads, want %d each", h.updates.Load(), h.reads.Load(), want)
				}
				// A replay may add another event, but never a duplicate untrusted id.
				if err := a.recordCall(ctx, "r", "read", nil, "done", "call-0", nil, true); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := a.record(ctx, "r", "write", map[string]any{"x": 1}, "approval_required", nil); err != nil {
						t.Fatal(err)
					}
				}
				const steer = 5
				for i := range steer {
					wg.Add(1)
					go func() {
						defer wg.Done()
						if _, err := a.appendSteering(ctx, "r", SteeringMessage{Message: fmt.Sprint(i)}); err != nil {
							t.Error(err)
						}
					}()
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := a.setCheckpoint(ctx, "r", &RunCheckpoint{Version: 1, Suspended: true}); err != nil {
						t.Error(err)
					}
				}()
				wg.Wait()
				row, err := a.run(ctx, h, "r")
				if err != nil {
					t.Fatal(err)
				}
				ids := row.Strings("untrustedCalls")
				if row.Int("reads") != n || len(ids) != n {
					t.Fatalf("lost counters or ids: %d %v", row.Int("reads"), ids)
				}
				for i := range n {
					if !slices.Contains(ids, fmt.Sprintf("call-%d", i)) {
						t.Fatalf("missing call %d in %v", i, ids)
					}
				}
				entries := entriesOf(row["transcript"])
				if len(entries) != 1+n+2+steer || entries[0].Content != "start" || entries[n+2].Outcome != "approval_required" {
					t.Fatalf("transcript: %+v", entries)
				}
				for i, id := range ids {
					if entries[i+1].Ref != id {
						t.Fatalf("event and id did not commit together: %v, %+v", ids, entries)
					}
				}
				msgs := steeringOf(row)
				if cp := checkpointOf(row); cp == nil || !cp.Suspended || len(msgs) != steer || row.Object("input")["keep"] != "yes" {
					t.Fatalf("lost input: %+v", row["input"])
				}
				for i, msg := range msgs {
					if msg.Seq != int64(i)+1 {
						t.Fatalf("steering sequence: %+v", msgs)
					}
				}
				if guarded {
					h.reject = true
					if err := a.record(ctx, "r", "read", nil, "done", map[string]int64{"reads": 1}); !errors.Is(err, errRunHook) {
						t.Fatalf("repository refusal: %v", err)
					}
				}
			})
		}
	}
}

func TestActiveRunByThread(t *testing.T) {
	for _, driver := range []string{notifications.DialectSQLite, notifications.DialectPostgres} {
		t.Run(driver, func(t *testing.T) {
			h := newRunTestHost(t, driver)
			ctx := t.Context()
			a, err := New(h, Options{Endpoint: "https://example.invalid"})
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range []string{
				`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<210)
				INSERT INTO agent_run(id,status) SELECT CAST(n AS TEXT),'running' FROM seq`,
				`INSERT INTO agent_run(id,status,created_at,input) VALUES
				 ('old','queued','2026-01-01','{"threadId":"a''b"}'),
				 ('last','done','2026-01-04','{"threadId":"a''b"}'),
				 ('new','waiting','2026-01-03','{"threadId":"a''b"}'),
				 ('other','running','2026-01-05','{"threadId":"other"}')`,
			} {
				if _, err := h.db.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
			row, err := a.FindActiveRunByThread(ctx, "a'b")
			if err != nil || row.Str("id") != "new" || row.Str("status") != "waiting" {
				t.Fatalf("thread: %+v %v", row, err)
			}
			idOnly, err := a.activeRunByThread(ctx, "a'b", "id")
			if err != nil || len(idOnly) != 1 || idOnly.Str("id") != "new" {
				t.Fatalf("projected thread: %+v %v", idOnly, err)
			}
			absent, err := a.FindActiveRunByThread(ctx, "absent")
			if err != nil || absent != nil {
				t.Fatalf("absent thread: %+v %v", absent, err)
			}
		})
	}
}

func TestRunArrayPreservesCustomHostEntries(t *testing.T) {
	for _, value := range []any{
		[]TranscriptEntry{{Kind: "note", Content: "before"}},
		[]map[string]any{{"kind": "note", "content": "before"}},
		json.RawMessage(`[{"kind":"note","content":"before"}]`),
	} {
		entries, err := runArray(value)
		if err != nil {
			t.Fatal(err)
		}
		all := entriesOf(append(entries, TranscriptEntry{Kind: "note", Content: "after"}))
		if len(all) != 2 || all[0].Content != "before" || all[1].Content != "after" {
			t.Fatalf("lost old entries from %T: %+v", value, all)
		}
	}
	if _, err := runArray(map[string]any{"wrong": "shape"}); err == nil {
		t.Fatal("would silently replace invalid transcript")
	}
}

// Inject a steer and an untrusted tool result after the turn reads its
// initial snapshot but before it writes the completion and usage.
func TestTurnMergesInterveningRunUpdates(t *testing.T) {
	host := newSQLiteAgentTestHost(t)
	var a *Agents
	var id string
	model := &stubModelProvider{fn: func(ctx context.Context, _ providers.ModelTurn) (providers.ModelCompletion, error) {
		if _, err := a.appendSteering(ctx, id, SteeringMessage{Message: "continue"}); err != nil {
			return providers.ModelCompletion{}, err
		}
		if err := a.recordCall(ctx, id, "fetch", nil, "done", "mid-turn", map[string]int64{"reads": 1}, true); err != nil {
			return providers.ModelCompletion{}, err
		}
		return providers.ModelCompletion{Content: "Done.", Stop: providers.StopEnd, Usage: providers.ModelUsage{InputTokens: 10, OutputTokens: 5}}, nil
	}}
	var err error
	a, err = New(host, Options{Endpoint: "https://example.invalid", Providers: makeGoProvidersWithModel(t, model), ModelSlot: "default"})
	if err != nil {
		t.Fatal(err)
	}
	id, p := seedSQLiteRun(t, host, a, nil, "sys", []TranscriptEntry{{Kind: "task", Role: "user", Content: "Read"}}, nil)
	ctx := t.Context()
	head, err := a.runOf(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := head["transcript"]; ok {
		t.Fatal("principal metadata included the transcript")
	}
	if status, body := a.turn(ctx, p, turnBody{}); status != 200 {
		t.Fatalf("turn: %d %+v", status, body)
	}
	run, err := a.run(ctx, host, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(run.Strings("untrustedCalls"), []string{"mid-turn"}) || run.Int("reads") != 1 || run.Int("turns") != 1 || len(steeringOf(run)) != 1 {
		t.Fatalf("completion replaced a concurrent update: %+v", run)
	}
}
