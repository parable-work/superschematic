package generator

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestEnvironmentFactsLocalWorkerdBundles(t *testing.T) {
	reg := CoreRegistry(naming.Default())

	services := []stack.Service{
		{
			Name:     "notes-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectSQLite},
			Queues:   []string{"NotifyQueue"},
		},
		{
			Name:         "notes-api",
			Kind:         ir.SchemaKindAPI,
			Language:     APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{{Name: "notes-db", Kind: ir.SchemaKindDB}},
			Jobs:         []ir.Job{{Name: "Prune", Schedule: "0 * * * *"}},
			Workers:      []ir.Worker{{Name: "Notify", Queue: "NotifyQueue"}},
		},
		{
			Name:     "billing-api",
			Kind:     ir.SchemaKindAPI,
			Language: APILanguageGo,
		},
	}

	makeStack := func(runtime string) *ir.Stack {
		env := &ir.Environment{Name: "Dev", Target: "local"}
		if runtime != "" {
			env.Values = map[string]any{"runtime": runtime}
		}
		return &ir.Stack{
			Name: "notes-stack",
			Deploy: []ir.ServiceRef{
				{Name: "notes-db", Kind: ir.SchemaKindDB},
				{Name: "notes-api", Kind: ir.SchemaKindAPI},
				{Name: "billing-api", Kind: ir.SchemaKindAPI},
			},
			Environments: []*ir.Environment{env},
		}
	}

	t.Run("default bun local env does not force Workers bundles", func(t *testing.T) {
		ctx := registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}
		facts, err := environmentFacts(ctx, makeStack(""), services)
		if err != nil {
			t.Fatalf("environmentFacts: %v", err)
		}
		if len(facts.bundles) != 0 {
			t.Fatalf("expected no bundles for bun local env, got %v", facts.bundles)
		}
	})

	t.Run("local runtime workerd enables Workers bundles for TS deployables only", func(t *testing.T) {
		ctx := registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}
		facts, err := environmentFacts(ctx, makeStack("workerd"), services)
		if err != nil {
			t.Fatalf("environmentFacts: %v", err)
		}
		for _, want := range []string{"notes-api", "notes-api-prune", "notes-api-notify"} {
			if !facts.bundles[want] {
				t.Errorf("expected facts.bundles[%q] == true, got %v", want, facts.bundles)
			}
		}
		if facts.bundles["billing-api"] {
			t.Errorf("expected Go server billing-api not to be marked for Workers bundle")
		}
	})
}

// hostExtension registers the target testhost, whose servers and jobs a
// managed host runs, in workerd when their settings say so.
type hostExtension struct{}

func (hostExtension) Name() string { return "testhost" }

func (hostExtension) Register(r *registry.Registry) error {
	platforms := map[ir.DeployableKind]string{ir.DeployableServer: "testhost.server", ir.DeployableJob: "testhost.job"}
	for kind, name := range platforms {
		if err := r.RegisterPlatform(registry.PlatformSpec{
			Name:      name,
			Extension: "testhost",
			Provider:  "testhost",
			Kind:      kind,
			Languages: []string{APILanguageTypeScript},
			Artifact:  ir.ArtifactHost,
			Settings:  json.RawMessage(`{"type":"object","properties":{"runtime":{"type":"string"}},"additionalProperties":false}`),
			NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf: func(registry.PlatformContext) any { return "http://box:8090" },
			Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
				host := &ir.ResolvedHost{Host: "box", Hostname: "box"}
				if ctx.Deployable.Settings["runtime"] == "workerd" {
					host.Runtime, host.Workerd = "workerd", &ir.ResolvedHostWorkerd{}
				}
				return registry.Lowered{Host: host}, nil
			},
		}); err != nil {
			return err
		}
	}
	return r.RegisterTarget(registry.TargetSpec{Name: "testhost", Extension: "testhost", Platforms: platforms})
}

// TestEnvironmentFactsHostWorkerdBundles: a TypeScript server a managed
// host runs in workerd gets its Workers entrypoint and bundle.ts, which the
// host's deployer runs, though its platform's artifact is not a bundle. A
// job on the same host does not, nor does a server the host runs on Bun.
func TestEnvironmentFactsHostWorkerdBundles(t *testing.T) {
	reg, err := Assemble(naming.Default(), hostExtension{})
	if err != nil {
		t.Fatal(err)
	}
	services := []stack.Service{{
		Name:     "door-api",
		Kind:     ir.SchemaKindAPI,
		Language: APILanguageTypeScript,
		Jobs:     []ir.Job{{Name: "Prune", Schedule: "0 * * * *"}},
	}}
	door := ir.ServiceRef{Name: "door-api", Kind: ir.SchemaKindAPI}
	for runtime, want := range map[string][]string{"bun": nil, "workerd": {"door-api"}} {
		t.Run(runtime, func(t *testing.T) {
			settings := map[string]any{"runtime": runtime}
			facts, err := environmentFacts(registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}, &ir.Stack{
				Name:   "door-stack",
				Deploy: []ir.ServiceRef{door},
				Environments: []*ir.Environment{{Name: "Production", Target: "testhost", Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &door}, Values: settings},
					{Of: ir.DeployableRef{Service: &door, Job: "Prune"}, Values: settings},
				}}},
			}, services)
			if err != nil {
				t.Fatalf("environmentFacts: %v", err)
			}
			if got := slices.Sorted(maps.Keys(facts.bundles)); !slices.Equal(got, want) {
				t.Errorf("bundles = %v, want %v", got, want)
			}
		})
	}
}

// offTargetEnvironment is an environment on the workerd target whose
// notes-api runs in the bundle and calls desk-api and door-api, which with
// every other deployable run elsewhere: on managed hosts, or on the guest
// provider testcloud. Each of those reads a variable and a secret named for
// it.
func offTargetEnvironment(isolateMode string) *ir.ResolvedEnvironment {
	reads := func(d *ir.ResolvedDeployable) *ir.ResolvedDeployable {
		field := ir.EnvName(d.Name)
		d.Language = APILanguageTypeScript
		d.Bindings = append(d.Bindings,
			&ir.Binding{Field: field + "_NAME", Source: ir.BindingLiteral, Value: "its name"},
			&ir.Binding{Field: field + "_KEY", Source: ir.BindingSecret, Secret: field + ".KEY"})
		return d
	}
	call := func(to string) (*ir.Edge, *ir.Binding) {
		e := &ir.Edge{ID: "http:notes-api->" + to, Kind: ir.EdgeHTTP, From: "notes-api", To: to, Service: ir.ServiceRef{Name: to, Kind: ir.SchemaKindAPI}}
		return e, &ir.Binding{Field: ir.EnvName(to) + "_SERVICE", Source: ir.BindingDerived, Edge: e.ID}
	}
	toDesk, desk := call("desk-api")
	toDoor, door := call("door-api")
	return &ir.ResolvedEnvironment{
		Stack: "notes-stack", Environment: "Mixed", Target: "workerd",
		Values: map[string]any{"isolateMode": isolateMode},
		Guests: []*ir.GuestProvider{{Provider: "testcloud", Deployables: []string{"desk-api", "desk-prune", "desk-web"}}},
		Edges:  []*ir.Edge{toDesk, toDoor},
		Deployables: []*ir.ResolvedDeployable{
			reads(&ir.ResolvedDeployable{Name: "desk-api", Kind: ir.DeployableServer, Artifact: ir.ArtifactImage}),
			reads(&ir.ResolvedDeployable{Name: "desk-prune", Kind: ir.DeployableJob, Artifact: ir.ArtifactImage, Job: &ir.ResolvedJob{Schedule: "0 * * * *"}}),
			{Name: "desk-web", Kind: ir.DeployableSite, Site: &ir.ResolvedSite{Dir: "desk-web"}},
			reads(&ir.ResolvedDeployable{Name: "door-api", Kind: ir.DeployableServer, Artifact: ir.ArtifactHost}),
			reads(&ir.ResolvedDeployable{Name: "door-notify", Kind: ir.DeployableWorker, Artifact: ir.ArtifactHost, Worker: &ir.ResolvedWorker{Instances: 1}}),
			reads(&ir.ResolvedDeployable{Name: "notes-api", Kind: ir.DeployableServer, Artifact: ir.ArtifactBundle, Exposed: true, Bindings: []*ir.Binding{desk, door}}),
		},
	}
}

// TestWorkerdBundleHoldsWhatRunsInIt: a workerd environment's bundle, of
// either isolateMode, imports, binds and calls nothing of what the
// environment places on a managed host or a guest provider, whose values its
// process does not have. An environment that places everything elsewhere has
// no bundle.
func TestWorkerdBundleHoldsWhatRunsInIt(t *testing.T) {
	r := run{Options: Options{Naming: naming.Default(), OutputRoot: "/dist"}}
	for isolateMode, holds := range map[string]map[string]string{
		"composed": {
			"entrypoint.ts":  "import server_0 from '../../../server/notes-stack/notes-api/fetch.ts';",
			"wrangler.jsonc": `"NOTES_API_NAME": "its name"`,
		},
		"multi-isolate": {
			"isolates/notes-api.ts": `export { default } from "../../../../server/notes-stack/notes-api/fetch.ts";`,
			"workerd.capnp":         `(name = "NOTES_API_NAME", text = "its name")`,
		},
	} {
		t.Run(isolateMode, func(t *testing.T) {
			env := offTargetEnvironment(isolateMode)
			bundles, err := r.planWorkerd("notes-stack", []*ir.ResolvedEnvironment{env}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(bundles) != 1 {
				t.Fatalf("planned %d bundles, want 1", len(bundles))
			}
			for file, want := range holds {
				if !strings.Contains(string(bundles[0].Files[file]), want) {
					t.Errorf("%s has no %s:\n%s", file, want, bundles[0].Files[file])
				}
			}
			for file, data := range bundles[0].Files {
				for _, elsewhere := range []string{"desk", "door"} {
					if strings.Contains(strings.ToLower(file+string(data)), elsewhere) {
						t.Errorf("%s holds something of %s, which runs elsewhere:\n%s", file, elsewhere, data)
					}
				}
			}

			env.Deployables = slices.DeleteFunc(env.Deployables, func(d *ir.ResolvedDeployable) bool { return d.Name == "notes-api" })
			if bundles, err = r.planWorkerd("notes-stack", []*ir.ResolvedEnvironment{env}, nil); err != nil || len(bundles) != 0 {
				t.Errorf("an environment with nothing on the target: %d bundles, %v, want none", len(bundles), err)
			}
		})
	}
}

// callsEnvironment is an environment on the workerd target whose notes-api
// and job notes-prune call tags-api, which verifies who calls it: them, a
// partner whose keys are on the internet, and door-api, which runs on a
// managed host and signs with a key a deploy creates. notes-api also calls
// itself, and plain-api, which verifies no one.
func callsEnvironment(isolateMode string) *ir.ResolvedEnvironment {
	server := func(name string, bindings ...*ir.Binding) *ir.ResolvedDeployable {
		return &ir.ResolvedDeployable{
			Name: name, Kind: ir.DeployableServer, Language: APILanguageTypeScript, Artifact: ir.ArtifactBundle,
			Services: []ir.ServiceRef{{Name: name, Kind: ir.SchemaKindAPI}}, Bindings: bindings,
		}
	}
	env := &ir.ResolvedEnvironment{
		Stack: "notes-stack", Environment: "Calls", Target: "workerd",
		Values: map[string]any{"isolateMode": isolateMode},
	}
	call := func(from, to string) *ir.Binding {
		field := ir.EnvName(to) + "_SERVICE"
		e := &ir.Edge{ID: "http:" + from + "->" + to, Kind: ir.EdgeHTTP, From: from, To: to, Service: ir.ServiceRef{Name: to, Kind: ir.SchemaKindAPI}, Field: field}
		env.Edges = append(env.Edges, e)
		value := map[string]any{"url": "http://127.0.0.1:8080"}
		if from != to {
			value["binding"] = map[string]any{"name": field, "worker": to}
		}
		return &ir.Binding{Field: field, Source: ir.BindingDerived, Edge: e.ID, Value: value}
	}
	issuer := func(caller, member string, keys any) map[string]any {
		return map[string]any{
			"issuer": caller, "audience": "tags-api", "algorithms": []any{"EdDSA"}, member: keys,
			"callers": []any{map[string]any{"subject": caller, "deployable": caller, "serves": []any{caller}}},
		}
	}
	callers := &ir.Binding{Field: "TAGS_API_CALLERS", Source: ir.BindingDerived, CallersOf: "tags-api", Value: map[string]any{"issuers": []any{
		issuer("door-api", "keys", []any{map[string]any{"pem": ir.Output{Resource: "door-api.key", Name: "publicKeyPem"}}}),
		issuer("notes-api", "jwksUrl", workerdconfig.ServiceKeysURL("notes-api")),
		issuer("notes-prune", "jwksUrl", workerdconfig.ServiceKeysURL("notes-prune")),
		issuer("partner", "jwksUrl", "https://partner.example/keys"),
	}}}
	job := server("notes-prune", call("notes-prune", "tags-api"))
	job.Kind, job.Job = ir.DeployableJob, &ir.ResolvedJob{Schedule: "0 * * * *"}
	door := server("door-api")
	door.Artifact = ir.ArtifactHost
	env.Deployables = []*ir.ResolvedDeployable{
		door,
		server("notes-api", call("notes-api", "notes-api"), call("notes-api", "plain-api"), call("notes-api", "tags-api")),
		job,
		server("plain-api"),
		server("tags-api", callers),
	}
	return env
}

// TestWorkerdBundleBindsItsCalls: a workerd environment's bundle, of either
// isolateMode, gives a caller the address and the service binding of each
// server of the bundle it calls, and a callee the issuers whose keys the
// bundle can read, so neither exits as workerd loads its config. A
// multi-isolate one lets an isolate sign as its own server alone. The build
// says which caller has no key in the bundle, and binds nothing of it.
func TestWorkerdBundleBindsItsCalls(t *testing.T) {
	type holds struct {
		files  map[string][]string
		absent map[string][]string
	}
	for isolateMode, want := range map[string]holds{
		"composed": {
			files: map[string][]string{
				"entrypoint.ts": {
					"  'PLAIN_API_SERVICE': serviceBinding('plain-api'),\n  'TAGS_API_SERVICE': serviceBinding('tags-api'),\n",
					"  'WORKERD_SERVICE_KEYS': { fetch:",
				},
				"wrangler.jsonc": {
					`"NOTES_API_SERVICE_URL": "http://127.0.0.1:8080"`,
					`"TAGS_API_SERVICE_BINDING_NAME": "TAGS_API_SERVICE"`,
					`"TAGS_API_SERVICE_BINDING_WORKER": "tags-api"`,
					`"TAGS_API_SERVICE_URL": "http://127.0.0.1:8080"`,
					`"TAGS_API_CALLERS_ISSUERS": "3"`,
					`"TAGS_API_CALLERS_ISSUERS_0_JWKS_URL": "http://service-keys.workerd.internal/keys/notes-api"`,
					`"TAGS_API_CALLERS_ISSUERS_1_JWKS_URL": "http://service-keys.workerd.internal/keys/notes-prune"`,
					`"TAGS_API_CALLERS_ISSUERS_2_JWKS_URL": "https://partner.example/keys"`,
				},
				"service-keys.js": {"export async function serviceKeys("},
			},
			// A call to itself goes to the server's own app.
			absent: map[string][]string{"entrypoint.ts": {"'NOTES_API_SERVICE'"}},
		},
		"multi-isolate": {
			files: map[string][]string{
				"workerd.capnp": {
					`(name = "NOTES_API_SERVICE_URL", text = "http://127.0.0.1:8080")`,
					`(name = "TAGS_API_SERVICE_URL", text = "http://127.0.0.1:8080")`,
					`(name = "TAGS_API_SERVICE_BINDING_NAME", text = "TAGS_API_SERVICE")`,
					`(name = "PLAIN_API_SERVICE", service = "srv-plain-api")`,
					`(name = "TAGS_API_SERVICE", service = "srv-tags-api")`,
					`(name = "service-keys", worker = (`,
					`(name = "WORKERD_SERVICE_KEYS", service = (name = "service-keys", props = (json = "{\"signs\":\"notes-api\"}")))`,
					`(name = "WORKERD_SERVICE_KEYS", service = "service-keys")`,
					`(name = "TAGS_API_CALLERS_ISSUERS", text = "3")`,
					`(name = "TAGS_API_CALLERS_ISSUERS_0_JWKS_URL", text = "http://service-keys.workerd.internal/keys/notes-api")`,
				},
				"service-keys.js": {"export default {"},
				"Dockerfile":      {"COPY service-keys.js /app/service-keys.js"},
			},
			absent: map[string][]string{"workerd.capnp": {`(name = "NOTES_API_SERVICE", service`}},
		},
	} {
		t.Run(isolateMode, func(t *testing.T) {
			var log strings.Builder
			r := run{Options: Options{Naming: naming.Default(), OutputRoot: "/dist", Log: &log}}
			env := callsEnvironment(isolateMode)
			bundles, err := r.planWorkerd("notes-stack", []*ir.ResolvedEnvironment{env}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for file, texts := range want.files {
				for _, text := range texts {
					if !strings.Contains(string(bundles[0].Files[file]), text) {
						t.Errorf("%s has no %s:\n%s", file, text, bundles[0].Files[file])
					}
				}
			}
			for file, texts := range want.absent {
				for _, text := range texts {
					if strings.Contains(string(bundles[0].Files[file]), text) {
						t.Errorf("%s has %s:\n%s", file, text, bundles[0].Files[file])
					}
				}
			}
			for file, data := range bundles[0].Files {
				if strings.Contains(string(data), "door-api") {
					t.Errorf("%s holds something of door-api, whose key the bundle does not have:\n%s", file, data)
				}
			}
			if got := log.String(); !strings.Contains(got, "environment Calls: tags-api, in the workerd bundle, refuses the service credential of door-api, which runs outside it") || strings.Count(got, "refuses") != 1 {
				t.Errorf("the build says %q of the caller it has no key of", got)
			}

			// With no caller the count alone is bound, which the config of
			// a server that verifies its callers does not load without.
			tags := env.Deployable("tags-api")
			env.Deployables = []*ir.ResolvedDeployable{tags}
			tags.Bindings[0].Value = map[string]any{"issuers": []any{}}
			if bundles, err = r.planWorkerd("notes-stack", []*ir.ResolvedEnvironment{env}, nil); err != nil {
				t.Fatal(err)
			}
			if _, made := bundles[0].Files["service-keys.js"]; made {
				t.Error("a bundle with no call in it holds service keys")
			}
			config := string(bundles[0].Files["wrangler.jsonc"]) + string(bundles[0].Files["workerd.capnp"])
			if !strings.Contains(config, `"TAGS_API_CALLERS_ISSUERS": "0"`) && !strings.Contains(config, `(name = "TAGS_API_CALLERS_ISSUERS", text = "0")`) {
				t.Errorf("the configuration binds no count of tags-api's callers:\n%s", config)
			}
		})
	}
}
