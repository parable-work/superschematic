package ormgen

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// collaborativeSignalsCases are the cases the generated module's test runs
// over fixture-collaborative-db, by name (#1169).
var collaborativeSignalsCases = []string{
	"a command's signals are reported once its transaction commits, each naming its row as a notice does",
	"a transaction that rolls back reports none",
	"a savepoint rolled back reports none of its own, and the transaction reports the rest once it commits",
	"an update that commits the draft reports draftUpdate and draftCommitted",
}

// TestBehaviorSignalsOnPostgres holds the generated Go ORM of a database
// whose table composes a behavior that declares signals (Collaborative,
// D77's primitive 2) to report them as the TypeScript repositories'
// onBehaviorSignals does (#1169): once the transaction that sent them
// commits, in order, each naming its row by its table and its hyphenated
// key, presence ephemeral; none from a transaction that rolls back, nor
// from a savepoint rolled back. It builds, vets and tests the module of
// fixture-collaborative-db against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, linking the core's static
// archive, which scripts/rules-archive.sh stages.
func TestBehaviorSignalsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's signals check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated ORM's signals against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	ormDir := generateBehaviorORMModule(t, paths, "fixture-collaborative-db")
	if err := os.WriteFile(filepath.Join(ormDir, "signals_test.go"), []byte(collaborativeSignalsORMTest), 0o644); err != nil {
		t.Fatalf("write the signals test: %v", err)
	}
	out := runORMModule(t, ormDir)
	for _, name := range collaborativeSignalsCases {
		if want := "--- PASS: TestBehaviorSignalsOnPostgres/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

const collaborativeSignalsORMTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/fixture-collaborative-db"
)

// heard records what OnBehaviorSignals hands it, and whether a transaction
// was still open when it did.
type heard struct {
	mu      sync.Mutex
	calls   [][]BehaviorSignal
	inside  bool
	running bool
}

func (h *heard) hook(_ context.Context, signals []BehaviorSignal) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		h.inside = true
	}
	h.calls = append(h.calls, signals)
}

func (h *heard) take() [][]BehaviorSignal {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := h.calls
	h.calls, h.inside = nil, false
	return calls
}

func (h *heard) during(running bool) {
	h.mu.Lock()
	h.running = running
	h.mu.Unlock()
}

// names are the names of the signals of calls, in order, per call.
func names(calls [][]BehaviorSignal) string {
	var out []string
	for _, call := range calls {
		var each []string
		for _, s := range call {
			each = append(each, s.Name)
		}
		out = append(out, strings.Join(each, ","))
	}
	return strings.Join(out, "|")
}

// update is a Loro update, base64, that inserts "Shared " at the start of
// the title text of a document with no history: merged into a note's
// draft, its title stays a string, so it commits.
const update = "bG9ybwAAAAAAAAAAAAAAAFKCnnkABEQABwAHARABBwAAAAAAAAABAQAAAAAABQEAAAEABgEEAQIAAAYFdGl0bGUADgEEAgEAAgEAAgEFAgEHAAgHU2hhcmVkIA=="

func TestBehaviorSignalsOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the signals against Postgres")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer base.Close()
	schema := fmt.Sprintf("ormgen_signals_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect schema pool: %v", err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatalf("connect generated orm: %v", err)
	}
	defer db.Close()

	bob, err := types.ParseIdentityUUID("5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, bob)
	h := &heard{}
	OnBehaviorSignals(h.hook)
	defer OnBehaviorSignals(nil)

	note, err := db.Note.CreateOne(ctx, &NoteCreate{Title: "first"})
	if err != nil {
		t.Fatalf("create a note: %v", err)
	}
	h.take()
	id := *note.Id
	key := id.String()
	hyphenated := id.ToUUID().String()
	presence := func(client string) NoteCollaborativeSendPresenceParams {
		return NoteCollaborativeSendPresenceParams{ClientId: client, State: []byte(` + "`" + `{"cursor":9}` + "`" + `)}
	}
	errRolledBack := errors.New("rolled back")

	t.Run("a command's signals are reported once its transaction commits, each naming its row as a notice does", func(t *testing.T) {
		if _, err := db.Note.Collaborative().SendPresence(ctx, id, presence("b-1")); err != nil {
			t.Fatalf("send presence: %v", err)
		}
		calls := h.take()
		if len(calls) != 1 || len(calls[0]) != 1 {
			t.Fatalf("reported %+v, want one call of one signal", calls)
		}
		s := calls[0][0]
		if s.Table != "note" || s.Key != hyphenated || s.UseID != "Collaborative" || s.Name != "presence" || !s.Ephemeral || !strings.Contains(string(s.Data), ` + "`" + `"clientId":"b-1"` + "`" + `) {
			t.Fatalf("signal = %+v (data %s), want presence on note %s (wire %s), ephemeral", s, s.Data, hyphenated, key)
		}

		err := db.Transaction(ctx, func(tx TxInterface) error {
			// The function's end is not yet the commit.
			h.during(true)
			defer h.during(false)
			_, err := tx.(*Tx).Note.Collaborative().SendPresence(ctx, id, presence("b-2"))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if h.inside {
			t.Error("the transaction reported its signals before it committed")
		}
		if got := names(h.take()); got != "presence" {
			t.Errorf("a transaction reported %q, want presence", got)
		}
	})

	t.Run("a transaction that rolls back reports none", func(t *testing.T) {
		err := db.Transaction(ctx, func(tx TxInterface) error {
			if _, err := tx.(*Tx).Note.Collaborative().SendPresence(ctx, id, presence("b-3")); err != nil {
				return err
			}
			return errRolledBack
		})
		if !errors.Is(err, errRolledBack) {
			t.Fatalf("err = %v, want the rollback's", err)
		}
		if calls := h.take(); len(calls) != 0 {
			t.Errorf("a rolled-back transaction reported %+v", calls)
		}
	})

	t.Run("a savepoint rolled back reports none of its own, and the transaction reports the rest once it commits", func(t *testing.T) {
		err := db.Transaction(ctx, func(tx TxInterface) error {
			if err := tx.(*Tx).Transaction(ctx, func(inner TxInterface) error {
				if _, err := inner.(*Tx).Note.Collaborative().SendPresence(ctx, id, presence("dropped")); err != nil {
					return err
				}
				return errRolledBack
			}); !errors.Is(err, errRolledBack) {
				return fmt.Errorf("the savepoint: %v", err)
			}
			if err := tx.(*Tx).Transaction(ctx, func(inner TxInterface) error {
				_, err := inner.(*Tx).Note.Collaborative().SendPresence(ctx, id, presence("kept"))
				return err
			}); err != nil {
				return err
			}
			_, err := tx.(*Tx).Note.Collaborative().SendPresence(ctx, id, presence("outer"))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		calls := h.take()
		if len(calls) != 1 || len(calls[0]) != 2 {
			t.Fatalf("reported %+v, want one call of two signals", calls)
		}
		for i, client := range []string{"kept", "outer"} {
			if !strings.Contains(string(calls[0][i].Data), ` + "`" + `"clientId":"` + "`" + `+client) {
				t.Errorf("signal %d = %s, want %s's", i, calls[0][i].Data, client)
			}
		}
	})

	t.Run("an update that commits the draft reports draftUpdate and draftCommitted", func(t *testing.T) {
		applied, err := db.Note.Collaborative().ApplyUpdate(ctx, id, NoteCollaborativeApplyUpdateParams{Update: update})
		if err != nil {
			t.Fatalf("apply update: %v", err)
		}
		if !applied.Committed {
			t.Fatalf("apply update did not commit: %+v", applied)
		}
		calls := h.take()
		if got := names(calls); got != "draftUpdate,draftCommitted" {
			t.Fatalf("reported %q, want draftUpdate,draftCommitted", got)
		}
		for _, s := range calls[0] {
			if s.Ephemeral || s.Key != hyphenated {
				t.Errorf("signal %+v: want a non-ephemeral one on %s", s, hyphenated)
			}
		}
	})
}
`
