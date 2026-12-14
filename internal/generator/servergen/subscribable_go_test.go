package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func goSubscribableInput(repoRoot string, sqlite bool) servergen.Input {
	in := goWiringInput(repoRoot)
	o := in.APIs[0].Output
	if sqlite {
		o.Deps.SQLite = true
		o.Deps.Wiring.SQLite = true
	}
	o.Endpoints = append(o.Endpoints, apigen.EndpointInfo{
		Name:      "getTicket",
		Method:    "GET",
		Path:      "/api/tickets/{id}",
		Namespace: "ticket",
		Subscribable: &ir.SubscribableConfig{
			Watches: []string{"Ticket"},
			ResolvedWatches: []ir.SubscriptionWatch{
				{Table: "Ticket", SQLTable: "ticket", Key: "id"},
			},
		},
	})
	return in
}

func TestGoServerWiresPostgresSubscriptions(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goSubscribableInput(repoRoot, false)
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatalf("servergen.Plan: %v", err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatalf("servergen.Write: %v", err)
	}
	mainPath := filepath.Join(in.Dir, servergen.MainFile)
	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	mainSrc := string(mainBytes)
	if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
		t.Fatalf("generated main.go has syntax errors: %v\n%s", err, mainSrc)
	}
	collapsed := strings.Join(strings.Fields(mainSrc), " ")
	for _, want := range []string{
		"runtime/http/go/subscribe",
		"subscribe.NewHub()",
		"subscribe.ListenPostgresConfig(ctx,",
		"Subscriptions: fixtureWorkflowDbSubscriptions,",
		"fixtureWorkflowDbSubscriptionListener.Close()",
		"fixtureWorkflowDbSubscriptions.Close()",
	} {
		if !strings.Contains(collapsed, want) {
			t.Errorf("Postgres main.go missing %q:\n%s", want, mainSrc)
		}
	}
}

func TestGoServerWiresSQLiteSubscriptions(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goSubscribableInput(repoRoot, true)
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatalf("servergen.Plan: %v", err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatalf("servergen.Write: %v", err)
	}
	mainPath := filepath.Join(in.Dir, servergen.MainFile)
	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	mainSrc := string(mainBytes)
	if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
		t.Fatalf("generated SQLite main.go has syntax errors: %v\n%s", err, mainSrc)
	}
	collapsed := strings.Join(strings.Fields(mainSrc), " ")
	for _, want := range []string{
		"runtime/http/go/subscribe",
		"subscribe.NewHub()",
		"subscribe.OpenSQLiteDatabase(",
		"Subscriptions: fixtureWorkflowDbSubscriptions,",
		"fixtureWorkflowDbSubscriptions.Close()",
	} {
		if !strings.Contains(collapsed, want) {
			t.Errorf("SQLite main.go missing %q:\n%s", want, mainSrc)
		}
	}
	if strings.Contains(mainSrc, "ListenPostgresConfig") {
		t.Errorf("SQLite main.go should not call ListenPostgresConfig:\n%s", mainSrc)
	}
}

// An API that lists a memory store shares its database's subscription hub
// with the server's other replicas through it (#696): main.go attaches the
// hub to the store's subscription-changes channel of the database once
// both are open, and detaches it on shutdown. With two stores it takes the
// rateLimitStore, as the MCP confirmations do; with none it attaches
// nothing.
func TestGoServerSharesSubscriptionsThroughAMemoryStore(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		repoRoot := testpaths.TempDir(t)
		in := goSubscribableInput(repoRoot, sqlite)
		o := in.APIs[0].Output
		o.Deps.MemoryStores = []apigen.DepsMemoryStore{{Service: "shop-sessions", Field: "ShopSessions"}, {Service: "shop-cache", Field: "ShopCache"}}
		o.Deps.RateLimitStore = "shop-cache"
		for _, store := range []struct{ key, goName, service string }{
			{"SHOP_SESSIONS_MEMORY_STORE", "ShopSessionsMemoryStore", "shop-sessions"},
			{"SHOP_CACHE_MEMORY_STORE", "ShopCacheMemoryStore", "shop-cache"},
		} {
			o.EnvConfig.Derived = append(o.EnvConfig.Derived, envgen.DerivedField{Key: store.key, GoName: store.goName, Kind: ir.EdgeMemoryStore, Service: store.service})
		}
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("servergen.Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("servergen.Write: %v", err)
		}
		mainPath := filepath.Join(in.Dir, servergen.MainFile)
		mainBytes, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		mainSrc := string(mainBytes)
		if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
			t.Fatalf("generated main.go has syntax errors: %v\n%s", err, mainSrc)
		}
		collapsed := strings.Join(strings.Fields(mainSrc), " ")
		for _, want := range []string{
			`fixtureWorkflowDbSubscriptionsChannel, err := subscribe.MemoryStoreChannel("fixture-workflow-db")`,
			`detachFixtureWorkflowDbSubscriptions, err := subscribe.AttachMemoryStore(ctx, shopCacheStore, fixtureWorkflowDbSubscriptionsChannel, fixtureWorkflowDbSubscriptions)`,
			`defer func() { _ = detachFixtureWorkflowDbSubscriptions() }()`,
		} {
			if !strings.Contains(collapsed, want) {
				t.Errorf("main.go (sqlite %v) missing %q:\n%s", sqlite, want, mainSrc)
			}
		}
		if open, attach := strings.Index(collapsed, "shopCacheStore := openMemoryStore("), strings.Index(collapsed, "subscribe.AttachMemoryStore("); open < 0 || attach < open {
			t.Errorf("main.go attaches the hub before it opens the store:\n%s", mainSrc)
		}
	}

	repoRoot := testpaths.TempDir(t)
	in := goSubscribableInput(repoRoot, false)
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mainBytes), "AttachMemoryStore") {
		t.Errorf("a server with no memory store attaches its hub to one:\n%s", mainBytes)
	}
}

// A database whose tables send behavior signals (D77's primitive 2) and
// that has a subscription hub gives its ORM's OnBehaviorSignals the hub's
// publish (#1169), on Postgres and SQLite alike, so a committed
// transaction's signals reach the streams open on their rows; without
// signals main.go sets no hook.
func TestGoServerPublishesBehaviorSignalsToTheHub(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		for _, signals := range []bool{false, true} {
			repoRoot := testpaths.TempDir(t)
			in := goSubscribableInput(repoRoot, sqlite)
			in.APIs[0].Output.Deps.Signals = signals
			s, err := servergen.Plan(in)
			if err != nil {
				t.Fatalf("servergen.Plan: %v", err)
			}
			if err := servergen.Write(s, in.Dir); err != nil {
				t.Fatalf("servergen.Write: %v", err)
			}
			mainPath := filepath.Join(in.Dir, servergen.MainFile)
			mainBytes, err := os.ReadFile(mainPath)
			if err != nil {
				t.Fatal(err)
			}
			mainSrc := string(mainBytes)
			if _, err := parser.ParseFile(token.NewFileSet(), mainPath, mainSrc, 0); err != nil {
				t.Fatalf("generated main.go has syntax errors: %v\n%s", err, mainSrc)
			}
			collapsed := strings.Join(strings.Fields(mainSrc), " ")
			hook := "OnBehaviorSignals(func(_ context.Context, signals []"
			publish := "subscribe.PublishBehaviorSignals(fixtureWorkflowDbSubscriptions, published)"
			if !signals {
				if strings.Contains(collapsed, hook) {
					t.Errorf("main.go (sqlite %v) without signals sets the hook:\n%s", sqlite, mainSrc)
				}
				continue
			}
			for _, want := range []string{hook, publish} {
				if !strings.Contains(collapsed, want) {
					t.Errorf("main.go (sqlite %v) missing %q:\n%s", sqlite, want, mainSrc)
				}
			}
			if hub, set := strings.Index(collapsed, "fixtureWorkflowDbSubscriptions := subscribe.NewHub"), strings.Index(collapsed, hook); hub < 0 || set < hub {
				t.Errorf("main.go (sqlite %v) sets the hook before it makes the hub:\n%s", sqlite, mainSrc)
			}
		}
	}
}
