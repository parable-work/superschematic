package servergen

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apideps"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestDeployableRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   int
		job     *JobInput
		worker  *WorkerInput
		deriver *DeriverInput
		app     bool
		want    string
	}{
		{name: "empty", want: "server run serves no API"},
		{name: "job takes precedence", job: &JobInput{}, worker: &WorkerInput{}, count: 2, want: "job run runs a job of 2 APIs; a job belongs to one"},
		{name: "worker", worker: &WorkerInput{}, want: "worker run runs a worker of 0 APIs; a worker belongs to one"},
		{name: "deriver", deriver: &DeriverInput{}, count: 2, want: "deriver run runs a deriver of 2 APIs; a deriver belongs to one"},
		{name: "app", app: true, want: "app run runs an app of 0 APIs; an app belongs to one"},
		{name: "missing job", job: &JobInput{Name: "Send"}, count: 1, want: "job run runs Send of mail, which declares no such job"},
		{name: "missing worker", worker: &WorkerInput{Name: "Archive"}, count: 1, want: "worker run runs Archive of mail, which declares no such worker"},
		{name: "worker without database", worker: &WorkerInput{Name: "Send"}, count: 1, want: "worker run of mail claims queue Outbox, and mail connects to no database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := Input{Stack: "test", Server: "run", Job: tc.job, Worker: tc.worker, Deriver: tc.deriver}
			ts := TypeScriptInput{Stack: "test", Server: "run", Job: tc.job, Worker: tc.worker, Deriver: tc.deriver}
			rs := RustInput{Stack: "test", Server: "run", Job: tc.job, Worker: tc.worker, Deriver: tc.deriver}
			if tc.app {
				g.App, ts.App, rs.App = &GoAppInput{}, &TypeScriptAppInput{}, &AppInput{}
			}
			for range tc.count {
				g.APIs = append(g.APIs, APIInput{Output: &apigen.APIOutput{SchemaName: "mail", Workers: []apigen.WorkerInfo{{Name: "Send", Queue: "Outbox"}}}})
				ts.APIs = append(ts.APIs, TypeScriptAPIInput{Output: &tsrestgen.APIOutput{SchemaName: "mail", Workers: []tsrestgen.WorkerInfo{{Name: "Send", Queue: "Outbox"}}}})
				// Rust also looks through the separate runtime and behavior lists.
				rs.APIs = append(rs.APIs, RustAPIInput{Output: &rustrestgen.APIOutput{SchemaName: "mail", RuntimeWorkers: []rustrestgen.WorkerInfo{{Name: "Send", Queue: "Outbox"}}}})
			}
			_, goErr := Plan(g)
			_, tsErr := PlanTypeScript(ts)
			_, rustErr := PlanRust(rs)
			for target, err := range map[string]error{"Go": goErr, "TypeScript": tsErr, "Rust": rustErr} {
				if want := "stack test: " + tc.want; err == nil || err.Error() != want {
					t.Errorf("%s error %v, want %s", target, err, want)
				}
			}
		})
	}
}

func TestDeployableSharesFirstHandles(t *testing.T) {
	p, err := newDeployablePlan[Database, Client]("test", "serve", 2, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	config := &envgen.ConfigOutput{Derived: []envgen.DerivedField{
		{Kind: ir.EdgeSQL, Service: "db", Key: "dbURL"},
		{Kind: ir.EdgeHTTP, Service: "events", Key: "eventsURL"},
		{Kind: ir.EdgeBucket, Service: "files", Key: "filesURL"},
		{Kind: ir.EdgeMemoryStore, Service: "cache", Key: "cacheURL"},
		{Kind: ir.EdgeMemoryStore, Service: "limits", Key: "limitsURL"},
	}}
	first := p.site("one", config, "first", func(f envgen.DerivedField) string { return f.Key })
	second := p.site("two", nil, "", nil)
	var databases []*Database
	db, err := p.database(first, "db", &databases, func(f handleField) *Database { return &Database{Field: f.key, From: f.from} })
	if err != nil {
		t.Fatal(err)
	}
	reused, err := p.database(second, "db", &databases, nil)
	if err != nil || db != reused || db.From != "first.dbURL" || p.extraDatabase("db", &databases, nil) != db || len(databases) != 1 {
		t.Fatalf("database not shared: %+v, %v", databases, err)
	}

	deps := apideps.Core{
		Calls:          []apideps.Call{{Service: "events", Field: "Publish"}},
		Buckets:        []apideps.Bucket{{Service: "files", Field: "Archive", ContentAddressed: true, MaxBytes: 512}},
		MemoryStores:   []apideps.MemoryStore{{Service: "cache"}, {Service: "limits"}},
		RateLimitStore: "limits",
	}
	var order []string
	target := handleTarget[Client]{
		client: func(_ apideps.Call, f handleField) *Client {
			order = append(order, "call")
			return &Client{From: f.from}
		},
		bucket:       func(service string) string { order = append(order, service); return service },
		store:        func(service string) string { order = append(order, service); return service },
		useRateLimit: true,
	}
	taken := goNames()
	h, err := p.handles(first, deps, taken, target)
	if err != nil {
		t.Fatal(err)
	}
	deps.Buckets[0].Field = "Media"
	deps.RateLimitStore = ""
	h2, err := p.handles(second, deps, taken, target)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"call", "files", "cache", "limits"}) || h.calls[0].Client != h2.calls[0].Client || h.buckets[0].Bucket != h2.buckets[0].Bucket || h.buckets[0].Field != "Archive" || h2.buckets[0].Field != "Media" || h2.buckets[0].MaxBytes != 512 {
		t.Fatalf("first-use order %v, uses %+v / %+v", order, h, h2)
	}
	p.subscribe(db, apiHandles[Client]{})
	p.subscribe(db, h)
	p.subscribe(db, h2)
	var attached []*MemoryStore
	p.attachStores(func(_ *Database, store *MemoryStore) { attached = append(attached, store) })
	if !slices.Equal(attached, []*MemoryStore{p.MemoryStores[1]}) || h2.preferredStore() != p.MemoryStores[0] {
		t.Fatalf("subscriptions attached to %v", attached)
	}
}

func TestDeployableSearchAndDocker(t *testing.T) {
	in := &EnvironmentSearchInput{Database: "search"}
	uses := func(yes bool) bool { return yes }
	apis := []bool{false, true}
	if !slices.Equal(searchAPIs(in, "server", false, apis, uses), []int{1}) ||
		len(searchAPIs(in, "app", false, apis, uses)) != 0 ||
		len(searchAPIs(in, "worker", true, apis, uses)) != 0 ||
		len(searchAPIs(in, "worker", false, apis[1:], uses)) != 0 ||
		!slices.Equal(searchAPIs(in, "worker", true, apis[1:], uses), []int{0}) {
		t.Fatal("wrong APIs selected for environment search")
	}
	root := t.TempDir()
	ctx := dockerContext(root)
	if got, ok := ctx.rel(filepath.Join(root, "pkg", "src")); !ok || got != "pkg/src" {
		t.Fatalf("nested path = %q, %t", got, ok)
	}
	if _, ok := ctx.rel(root + "-sibling"); ok {
		t.Fatal("sibling path accepted in the build context")
	}
}
