package apigen_test

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestClientTimeout: a generated client waits five seconds more than an
// operation's @timeout, and says nothing where its 30 seconds cover that.
func TestClientTimeout(t *testing.T) {
	if got := (apigen.EndpointInfo{}).ClientTimeout(); got != 0 {
		t.Errorf("without a @timeout = %d, want 0", got)
	}
	for seconds, want := range map[int]int{1: 0, 25: 0, 26: 31, 28: 33, 30: 35, 120: 125, 600: 605} {
		if got := (apigen.EndpointInfo{Timeout: &seconds}).ClientTimeout(); got != want {
			t.Errorf("with a @timeout of %d = %d, want %d", seconds, got, want)
		}
	}
}

// TestClientTimeoutOfABatch: the batch of an @idempotent operation has a
// @timeout of 60 seconds (#819), which its clients wait for too. The
// operation itself and the batch of any other have none.
func TestClientTimeoutOfABatch(t *testing.T) {
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-batch-op-db"))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-batch-op-api"))
	if err != nil {
		t.Fatal(err)
	}
	table, err := sqlutil.IdempotencyTableOf(db)
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, IdempotencyTable: table, Dependencies: map[string]*ir.Schema{db.Name: db}})
	if err != nil {
		t.Fatal(err)
	}
	batches := 0
	for _, endpoint := range output.Endpoints {
		want := 0
		if endpoint.Operation != nil && endpoint.Operation.BatchOperation != nil {
			batches++
			if endpoint.Name == "batchUpdateTask" {
				want = 65
			}
		}
		if got := endpoint.ClientTimeout(); got != want {
			t.Errorf("%s = %d, want %d", endpoint.Name, got, want)
		}
	}
	if batches < 2 {
		t.Errorf("%d batches, want those of an idempotent operation and of others", batches)
	}
}
