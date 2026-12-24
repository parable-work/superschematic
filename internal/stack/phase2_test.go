package stack_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestDialectSettingOverridesFirstDialect(t *testing.T) {
	reg := assemble(t)
	db := ir.ServiceRef{Name: "notes-db", Kind: ir.SchemaKindDB}
	api := ir.ServiceRef{Name: "notes", Kind: ir.SchemaKindAPI}
	s := &ir.Stack{
		Name:   "notes-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Dev",
			Target: "local",
			Settings: []*ir.DeployableSettings{{
				Of:      ir.DeployableRef{Service: &db},
				Dialect: registry.SQLDialectPostgres,
			}},
		}},
	}
	services := []stack.Service{
		{Name: "notes-db", Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectSQLite, registry.SQLDialectPostgres}},
		{Name: "notes", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Dependencies: []ir.ServiceRef{db}, Operations: []stack.Operation{{Name: "Notes.getNote"}}},
	}

	env := mustResolve(t, reg, s, services, "Dev")
	gotDB := env.Deployable("notes-db")
	if gotDB == nil || gotDB.Dialect != registry.SQLDialectPostgres || gotDB.Platform != "local.postgres" {
		t.Fatalf("notes-db = %+v, want local.postgres with dialect postgres", gotDB)
	}

	// Requesting an undeclared dialect fails cleanly.
	s.Environments[0].Settings[0].Dialect = "mysql"
	if _, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Dev"}); err == nil {
		t.Fatal("expected error for unsupported dialect mysql")
	}
}

func TestPrebuiltImagePropagatesToResolvedDeployable(t *testing.T) {
	reg := assemble(t)
	api := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}
	digest := "us-east1-docker.pkg.dev/parable-work/pods/pods-api@sha256:" + strings.Repeat("a", 64)
	s := &ir.Stack{
		Name:   "pods-stack",
		Deploy: []ir.ServiceRef{api},
		Environments: []*ir.Environment{{
			Name:   "Dev",
			Target: "local",
		}},
	}
	services := []stack.Service{
		{
			Name:       "pods-api",
			Import:     "pods",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageRust,
			Operations: []stack.Operation{{Name: "Pods.list"}},
			Artifacts: map[string]ir.PrebuiltImage{
				"server": {
					Image:   digest,
					Command: []string{"/usr/local/bin/pods-api"},
					Args:    []string{"serve"},
				},
			},
		},
	}

	env := mustResolve(t, reg, s, services, "Dev")
	d := env.Deployable("pods-api")
	if d == nil || d.Prebuilt == nil {
		t.Fatalf("expected Prebuilt on pods-api deployable, got %+v", d)
	}
	if d.Prebuilt.Image != digest {
		t.Fatalf("Prebuilt.Image = %q, want %q", d.Prebuilt.Image, digest)
	}
	if len(d.Prebuilt.Command) != 1 || d.Prebuilt.Command[0] != "/usr/local/bin/pods-api" {
		t.Fatalf("Prebuilt.Command = %v, want [/usr/local/bin/pods-api]", d.Prebuilt.Command)
	}
}

func TestExternalStackUsesAvoidsLocalDeployAndBindsStackRef(t *testing.T) {
	reg := assemble(t)
	podsAPI := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}
	podsDB := ir.ServiceRef{Name: "pods-db", Kind: ir.SchemaKindDB, Import: "pods"}
	webAPI := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}

	s := &ir.Stack{
		Name:   "platform-stack",
		Deploy: []ir.ServiceRef{webAPI},
		Environments: []*ir.Environment{
			{
				Name:   "Production",
				Target: stacktest.Target,
				Values: map[string]any{"project": "test-proj", "region": "us-east1"},
				Uses: map[string]*ir.StackUse{
					"pods": {
						Stack:       "pods-stack",
						Environment: "Production",
						Services:    []ir.ServiceRef{podsAPI},
					},
				},
			},
			{
				Name:   "Dev",
				Target: "local",
				Uses: map[string]*ir.StackUse{
					"pods": {
						URL:      "http://127.0.0.1:9100",
						Services: []ir.ServiceRef{podsAPI},
					},
				},
			},
		},
	}
	services := []stack.Service{
		{
			Name:       "web-api",
			Kind:       ir.SchemaKindAPI,
			Language:   registry.APILanguageGo,
			Calls:      []ir.ServiceRef{podsAPI},
			Operations: []stack.Operation{{Name: "Web.ping"}},
		},
		{
			Name:         "pods-api",
			Import:       "pods",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageRust,
			Dependencies: []ir.ServiceRef{podsDB},
			Operations:   []stack.Operation{{Name: "Pods.create"}},
		},
		{
			Name:   "pods-db",
			Import: "pods",
			Kind:   ir.SchemaKindDB,
		},
	}

	// Production: pods-api is external via StackReference (neither pods-api nor pods-db deployed locally).
	prod := mustResolve(t, reg, s, services, "Production")
	if prod.Deployable("pods-api") != nil || prod.Deployable("pods-db") != nil {
		t.Fatalf("external stack service must not be deployed locally: deployables = %+v", prod.Deployables)
	}
	if len(prod.ExternalStacks) != 1 || prod.ExternalStacks[0].Alias != "pods" || prod.ExternalStacks[0].Stack != "pods-stack" {
		t.Fatalf("unexpected ExternalStacks: %+v", prod.ExternalStacks)
	}
	extNode := prod.Resources.Resource("external.pods.pods-api")
	if extNode == nil || extNode.ExternalStack != "pods" || extNode.ExternalOutput != "exports.service.pods-api.address" {
		t.Fatalf("expected virtual external resource node, got %+v", extNode)
	}
	web := prod.Deployable("web-api")
	foundBinding := false
	for _, b := range web.Bindings {
		if b.Field == "PODS_API_SERVICE" {
			m, ok := b.Value.(map[string]any)
			if !ok {
				t.Fatalf("PODS_API_SERVICE value = %#v, want map", b.Value)
			}
			out, ok := m["url"].(ir.Output)
			if !ok || out.Resource != "external.pods.pods-api" || out.Name != "address" {
				t.Fatalf("PODS_API_SERVICE.url = %#v, want Output{external.pods.pods-api, address}", m["url"])
			}
			foundBinding = true
		}
	}
	if !foundBinding {
		t.Fatalf("missing PODS_API_SERVICE binding on web-api: %+v", web.Bindings)
	}

	// Dev: direct URL override binds literal URL with no external resource node.
	dev := mustResolve(t, reg, s, services, "Dev")
	if dev.Deployable("pods-api") != nil {
		t.Fatal("pods-api must not be deployed locally in Dev when listed in uses")
	}
	devWeb := dev.Deployable("web-api")
	foundDevURL := false
	for _, b := range devWeb.Bindings {
		if b.Field == "PODS_API_SERVICE" {
			if m, ok := b.Value.(map[string]any); ok && m["url"] == "http://127.0.0.1:9100" {
				foundDevURL = true
			}
		}
	}
	if !foundDevURL {
		t.Fatalf("expected direct URL binding in Dev, got bindings: %+v", devWeb.Bindings)
	}
}
