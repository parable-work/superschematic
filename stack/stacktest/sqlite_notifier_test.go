package stacktest_test

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// TestSQLiteNotifierStackResolution resolves a minimal SQLite stack with
// the notifications feature, a channel provider slot and the notifier's
// dispatch worker on the fake target in both Rust and Go (#620, D191).
func TestSQLiteNotifierStackResolution(t *testing.T) {
	reg, _ := assemble(t)
	for _, lang := range []string{registry.APILanguageRust, registry.APILanguageGo} {
		t.Run(lang, func(t *testing.T) {
			resolveSQLiteNotifierStack(t, reg, lang)
		})
	}
}

func resolveSQLiteNotifierStack(t *testing.T, reg *registry.Registry, lang string) {
	t.Helper()

	dbRef := ir.ServiceRef{Name: "notices-db", Kind: ir.SchemaKindDB}
	apiRef := ir.ServiceRef{Name: "notices-api", Kind: ir.SchemaKindAPI}
	const (
		workerName = "notices-api-notify"
		wantDBURL  = "sqlite:/data/notices_db.sqlite"
	)

	s := &ir.Stack{
		Name:   "notices-stack",
		Deploy: []ir.ServiceRef{apiRef},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: stacktest.Target,
			Values: map[string]any{"project": "acme-notices", "region": "us-east1"},
			Settings: []*ir.DeployableSettings{
				{Of: stacktest.Of(dbRef), Platform: stacktest.LitePlatform},
				{Of: stacktest.Of(apiRef), Env: map[string]ir.EnvValue{
					"SMS":     {Value: "relay-a"},
					"SMS_URL": {Value: "http://relay-a.test"},
				}},
			},
		}},
	}
	services := []stack.Service{
		{
			Name:     "notices-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectSQLite, registry.SQLDialectPostgres},
			Queues:   []string{"NoticeWork"},
		},
		{
			Name:         "notices-api",
			Kind:         ir.SchemaKindAPI,
			Language:     lang,
			Dependencies: []ir.ServiceRef{dbRef},
			Operations:   []stack.Operation{{Name: "Routes.listRoutes"}},
			Features:     []ir.RuntimeFeatureUse{{Feature: "notifications", Interface: ir.RuntimeChannel}},
			ProviderSlots: map[string]string{
				"SMS": ir.RuntimeChannel,
			},
			Providers: []*ir.RuntimeProvider{{
				Name:       "relay-a",
				Implements: ir.RuntimeChannel,
				Package:    "@example/relay-a",
				Operations: []string{"send", "health"},
				Config: []ir.ProviderConfigKey{
					{Key: "TOKEN", Secret: true},
					{Key: "URL"},
				},
			}},
			Config: &stack.Config{
				Type: "NoticesApiConfig",
				Fields: []stack.ConfigField{
					{Name: "SMS"},
					{Name: "SMS_URL"},
					{Name: "SMS_TOKEN", Secret: true},
				},
			},
			Workers: []ir.Worker{{Name: "Notify", Queue: "NoticeWork", Concurrency: 4}},
		},
	}

	env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	if err != nil {
		t.Fatalf("resolve %s sqlite notifier stack: %v", lang, err)
	}

	db := env.Deployable("notices-db")
	if db == nil || db.Kind != ir.DeployableDatabase || db.Platform != stacktest.LitePlatform || db.Dialect != registry.SQLDialectSQLite {
		t.Fatalf("notices-db = %+v, want database on %s in %s", db, stacktest.LitePlatform, registry.SQLDialectSQLite)
	}

	server := env.Deployable("notices-api")
	if server == nil || server.Kind != ir.DeployableServer || server.Platform != stacktest.RunPlatform || server.Language != lang {
		t.Fatalf("notices-api = %+v, want server on %s in %s", server, stacktest.RunPlatform, lang)
	}

	worker := env.Deployable(workerName)
	if worker == nil || worker.Kind != ir.DeployableWorker || worker.Platform != stacktest.WorkerPlatform || worker.Language != lang {
		t.Fatalf("%s = %+v, want worker on %s in %s", workerName, worker, stacktest.WorkerPlatform, lang)
	}
	if worker.Worker == nil || worker.Worker.API != "notices-api" || worker.Worker.Name != "Notify" || worker.Worker.Queue != "NoticeWork" || worker.Worker.Database != "notices-db" {
		t.Errorf("%s worker run = %+v, want Notify of notices-api claiming NoticeWork on notices-db", workerName, worker.Worker)
	}

	edges := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edges[e.ID] = e
	}
	wantConnectors := map[string]string{
		"notices-api": stacktest.RunLiteConnector,
		workerName:    stacktest.WorkerLiteConnector,
	}
	wantProvider := ir.ResolvedProvider{
		Slot:      "SMS",
		Interface: ir.RuntimeChannel,
		Provider:  "relay-a",
		Package:   "@example/relay-a",
		Service:   "notices-api",
	}
	for _, d := range []*ir.ResolvedDeployable{server, worker} {
		edgeID := ir.EdgeID(ir.EdgeSQL, d.Name, "notices-db")
		e := edges[edgeID]
		if e == nil {
			t.Fatalf("missing sql edge %s among %+v", edgeID, env.Edges)
		}
		if e.Connector != wantConnectors[d.Name] {
			t.Errorf("edge %s connector = %q, want %q", edgeID, e.Connector, wantConnectors[d.Name])
		}
		if e.To != "notices-db" || e.Field != "NOTICES_DB_DATABASE" {
			t.Errorf("edge %s = %+v, want to notices-db into NOTICES_DB_DATABASE", edgeID, e)
		}

		b := bindingNamed(d, e.Field)
		if b == nil || b.Source != ir.BindingDerived || b.Edge != edgeID {
			t.Fatalf("%s binding %s = %+v, want derived from %s", d.Name, e.Field, b, edgeID)
		}
		val, _ := b.Value.(map[string]any)
		url, _ := val["url"].(string)
		if !strings.HasPrefix(url, "sqlite:") || url != wantDBURL {
			t.Errorf("%s sql binding url = %q, want %q", d.Name, url, wantDBURL)
		}

		if len(d.Providers) != 1 || d.Providers[0] != wantProvider {
			t.Errorf("%s providers = %+v, want [%+v]", d.Name, d.Providers, wantProvider)
		}
	}

	if len(env.Secrets) != 1 || env.Secrets[0].Field != "SMS_TOKEN" || !slices.Equal(env.Secrets[0].Readers, []string{"notices-api", workerName}) {
		t.Errorf("secrets = %+v, want SMS_TOKEN read by notices-api and %s", env.Secrets, workerName)
	}
}

func bindingNamed(d *ir.ResolvedDeployable, field string) *ir.Binding {
	for _, b := range d.Bindings {
		if b.Field == field {
			return b
		}
	}
	return nil
}
