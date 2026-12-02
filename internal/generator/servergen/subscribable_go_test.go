package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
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
