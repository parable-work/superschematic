package registry

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func runPlatform(name string) PlatformSpec {
	return PlatformSpec{
		Name:      name,
		Provider:  "fake",
		Kind:      ir.DeployableServer,
		Languages: []string{APILanguageGo},
		NameOf:    func(PlatformContext) any { return "x" },
		AddressOf: func(PlatformContext) any { return "x" },
		Lower:     func(PlatformContext) (Lowered, error) { return Lowered{}, nil },
	}
}

func sqlPlatform(name string) PlatformSpec {
	spec := runPlatform(name)
	spec.Kind = ir.DeployableDatabase
	spec.Languages = nil
	spec.Dialects = []string{SQLDialectPostgres}
	return spec
}

func connect(ConnectorContext) (Connected, error) { return Connected{Value: "x"}, nil }

type nopProvisioner struct{}

func (nopProvisioner) Render(*ir.ResolvedEnvironment, string) error { return nil }
func (nopProvisioner) Plan(context.Context, ProvisionRequest) ([]PlannedChange, error) {
	return nil, nil
}
func (nopProvisioner) Apply(context.Context, ProvisionRequest, ir.DeployStep) error { return nil }
func (nopProvisioner) Destroy(context.Context, ProvisionRequest) error              { return nil }
func (nopProvisioner) Outputs(context.Context, ProvisionRequest) (map[string]map[string]any, error) {
	return nil, nil
}

// TestRegisterPlatformRejects covers each refusal of RegisterPlatform.
func TestRegisterPlatformRejects(t *testing.T) {
	cases := []struct {
		name string
		edit func(*PlatformSpec)
		want string
	}{
		{"no name", func(s *PlatformSpec) { s.Name = "" }, "has no name"},
		{"malformed name", func(s *PlatformSpec) { s.Name = "Cloud Run" }, "must be lowercase words"},
		{"no provider", func(s *PlatformSpec) { s.Provider = "" }, `platform "fake.run" names no provider`},
		{"malformed provider", func(s *PlatformSpec) { s.Provider = "Google Cloud" }, `platform fake.run provider name "Google Cloud" must be lowercase words`},
		{"unknown kind", func(s *PlatformSpec) { s.Kind = "queue" }, `deployable kind "queue"`},
		{"server without languages", func(s *PlatformSpec) { s.Languages = nil }, "declares no languages"},
		{"server with dialects", func(s *PlatformSpec) { s.Dialects = []string{SQLDialectPostgres} }, "only a database platform does"},
		{"unknown language", func(s *PlatformSpec) { s.Languages = []string{"go"} }, `unknown language "go"`},
		{"repeated language", func(s *PlatformSpec) { s.Languages = []string{APILanguageGo, APILanguageGo} }, "twice"},
		{"no Lower", func(s *PlatformSpec) { s.Lower = nil }, "needs NameOf, AddressOf and Lower"},
		{"no NameOf", func(s *PlatformSpec) { s.NameOf = nil }, "needs NameOf, AddressOf and Lower"},
		{"bad settings schema", func(s *PlatformSpec) { s.Settings = json.RawMessage(`{"type": 7}`) }, "Settings"},
		{"identity config not an object", func(s *PlatformSpec) { s.IdentityConfig = `["cookie"]` }, "IdentityConfig is not a JSON object"},
		{"unknown artifact", func(s *PlatformSpec) { s.Artifact = "tarball" }, `declares artifact "tarball" (want image, bundle, binary or host)`},
		{"no identity beside an identity config", func(s *PlatformSpec) {
			s.NoIdentity = "its isolates hash no passwords"
			s.IdentityConfig = `{"cookie": {"secure": false}}`
		}, "declares an identity config and says it runs no identity runtime"},
		{"identity databases without no identity", func(s *PlatformSpec) {
			s.IdentityDatabases = []string{"fake.sql"}
		}, "names the databases it serves the user model over, and no NoIdentity for the rest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := runPlatform("fake.run")
			tc.edit(&spec)
			err := New(naming.Default()).RegisterPlatform(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RegisterPlatform = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	t.Run("database without dialects", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.Dialects = nil
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), "declares no SQL dialects") {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("database with an identity config", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.IdentityConfig = `{"cookie": {"secure": false}}`
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), "only a server or an app platform does") {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("database with a credential for an outside API", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.ExternalCredential = func(PlatformContext, string) *ir.ServiceCredential { return nil }
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), "only a server, job, worker, deriver or app platform calls one") {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("database that runs no identity runtime", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.NoIdentity = "it serves no API"
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), "only a server or an app platform serves an API over the user model") {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("database with an artifact", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.Artifact = ir.ArtifactBundle
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), "only a server, job, worker, deriver or app platform builds one") {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("server with a bundle", func(t *testing.T) {
		spec := runPlatform("fake.run")
		spec.Artifact = ir.ArtifactBundle
		if err := New(naming.Default()).RegisterPlatform(spec); err != nil {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("unknown dialect", func(t *testing.T) {
		spec := sqlPlatform("fake.sql")
		spec.Dialects = []string{"mysql"}
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), `unknown SQL dialect "mysql"`) {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		reg := New(naming.Default())
		if err := reg.RegisterPlatform(runPlatform("fake.run")); err != nil {
			t.Fatal(err)
		}
		if err := reg.RegisterPlatform(sqlPlatform("fake.run")); err == nil || !strings.Contains(err.Error(), "already registered") {
			t.Fatalf("second RegisterPlatform = %v", err)
		}
	})
}

// TestPlatformValidatesSettings: a platform with a settings schema checks
// settings against it, and one without accepts none.
func TestPlatformValidatesSettings(t *testing.T) {
	reg := New(naming.Default())
	spec := runPlatform("fake.run")
	spec.Settings = json.RawMessage(`{"type": "object", "properties": {"minInstances": {"type": "integer"}}, "additionalProperties": false}`)
	if err := reg.RegisterPlatform(spec); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPlatform(sqlPlatform("fake.sql")); err != nil {
		t.Fatal(err)
	}
	run, _ := reg.Platform("fake.run")
	if err := run.ValidateSettings(map[string]any{"minInstances": float64(2)}); err != nil {
		t.Errorf("valid settings: %v", err)
	}
	if err := run.ValidateSettings(nil); err != nil {
		t.Errorf("no settings: %v", err)
	}
	err := run.ValidateSettings(map[string]any{"minInstance": float64(2)})
	if err == nil || !strings.Contains(err.Error(), "minInstance") || strings.Contains(err.Error(), "\n") {
		t.Errorf("misspelt key: %v, want one line naming it", err)
	}
	sql, _ := reg.Platform("fake.sql")
	if err := sql.ValidateSettings(map[string]any{"tier": "large"}); err == nil || !strings.Contains(err.Error(), "takes no settings") {
		t.Errorf("settings on a platform without a schema: %v", err)
	}
}

// TestRegisterConnectorRejects covers each refusal of RegisterConnector,
// and Finalize's checks of the platforms it joins.
func TestRegisterConnectorRejects(t *testing.T) {
	valid := ConnectorSpec{Name: "run-sql", Edge: ir.EdgeSQL, From: "fake.run", To: "fake.sql", Connect: connect}
	cases := []struct {
		name string
		edit func(*ConnectorSpec)
		want string
	}{
		{"no name", func(s *ConnectorSpec) { s.Name = "" }, "has no name"},
		{"unknown edge", func(s *ConnectorSpec) { s.Edge = "grpc" }, `edge kind "grpc"`},
		{"no platform", func(s *ConnectorSpec) { s.To = "" }, "needs a From and a To"},
		{"no Connect", func(s *ConnectorSpec) { s.Connect = nil }, "has no Connect"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := valid
			tc.edit(&spec)
			err := New(naming.Default()).RegisterConnector(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RegisterConnector = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	t.Run("duplicate name and duplicate pair", func(t *testing.T) {
		reg := New(naming.Default())
		if err := reg.RegisterConnector(valid); err != nil {
			t.Fatal(err)
		}
		if err := reg.RegisterConnector(valid); err == nil || !strings.Contains(err.Error(), "already registered") {
			t.Errorf("same name: %v", err)
		}
		other := valid
		other.Name = "run-sql-2"
		if err := reg.RegisterConnector(other); err == nil || !strings.Contains(err.Error(), "both connect fake.run to fake.sql over sql") {
			t.Errorf("same edge and platforms: %v", err)
		}
	})
	finalize := func(t *testing.T, platforms []PlatformSpec, spec ConnectorSpec) error {
		t.Helper()
		reg := New(naming.Default())
		for _, p := range platforms {
			if err := reg.RegisterPlatform(p); err != nil {
				t.Fatal(err)
			}
		}
		if err := reg.RegisterConnector(spec); err != nil {
			t.Fatal(err)
		}
		return finalizeStack(reg)
	}
	t.Run("unregistered platform", func(t *testing.T) {
		err := finalize(t, []PlatformSpec{runPlatform("fake.run")}, valid)
		if err == nil || !strings.Contains(err.Error(), `connector "run-sql" To names platform "fake.sql", which is not registered`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("wrong kind at an end", func(t *testing.T) {
		err := finalize(t, []PlatformSpec{runPlatform("fake.run"), runPlatform("fake.sql")}, valid)
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.sql", a server platform; a sql edge's to is a database`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("sound", func(t *testing.T) {
		if err := finalize(t, []PlatformSpec{runPlatform("fake.run"), sqlPlatform("fake.sql")}, valid); err != nil {
			t.Fatal(err)
		}
	})
	// A job's edges are its API's, so a connector runs from a job platform
	// too (D52), and from nothing else but a server platform.
	jobPlatform := runPlatform("fake.job")
	jobPlatform.Kind = ir.DeployableJob
	fromJob := valid
	fromJob.Name, fromJob.From = "job-sql", "fake.job"
	t.Run("from a job platform", func(t *testing.T) {
		if err := finalize(t, []PlatformSpec{jobPlatform, sqlPlatform("fake.sql")}, fromJob); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("from a database platform", func(t *testing.T) {
		fromDB := valid
		fromDB.Name, fromDB.From = "sql-sql", "fake.other"
		err := finalize(t, []PlatformSpec{sqlPlatform("fake.other"), sqlPlatform("fake.sql")}, fromDB)
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.other", a database platform; a sql edge's from is a server or a job`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("a job platform without languages", func(t *testing.T) {
		spec := jobPlatform
		spec.Languages = nil
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), `job platform "fake.job" declares no languages`) {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	// A bucket edge runs to a bucket platform, which declares no languages
	// and no dialects (D54).
	bucketPlatform := runPlatform("fake.storage")
	bucketPlatform.Kind, bucketPlatform.Languages = ir.DeployableBucket, nil
	toBucket := ConnectorSpec{Name: "run-storage", Edge: ir.EdgeBucket, From: "fake.run", To: "fake.storage", Connect: connect}
	t.Run("a bucket edge", func(t *testing.T) {
		if err := finalize(t, []PlatformSpec{runPlatform("fake.run"), bucketPlatform}, toBucket); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a bucket edge to a database platform", func(t *testing.T) {
		spec := toBucket
		spec.To = "fake.sql"
		err := finalize(t, []PlatformSpec{runPlatform("fake.run"), sqlPlatform("fake.sql")}, spec)
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.sql", a database platform; a bucket edge's to is a bucket`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("a bucket platform with languages", func(t *testing.T) {
		spec := bucketPlatform
		spec.Languages = []string{APILanguageGo}
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), `bucket platform "fake.storage" declares server languages or SQL dialects`) {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
	// A memoryStore edge runs from a server, a job or a worker to a
	// memoryStore platform, which declares no languages and no dialects
	// (D75). This is the seam a target registers its store's platform and
	// connectors through.
	storePlatform := runPlatform("fake.memorystore")
	storePlatform.Kind, storePlatform.Languages = ir.DeployableMemoryStore, nil
	workerPlatform := runPlatform("fake.worker")
	workerPlatform.Kind = ir.DeployableWorker
	toStore := ConnectorSpec{Name: "run-memorystore", Edge: ir.EdgeMemoryStore, From: "fake.run", To: "fake.memorystore", Connect: connect}
	t.Run("a memoryStore edge", func(t *testing.T) {
		if err := finalize(t, []PlatformSpec{runPlatform("fake.run"), storePlatform}, toStore); err != nil {
			t.Fatal(err)
		}
		fromWorker := toStore
		fromWorker.Name, fromWorker.From = "worker-memorystore", "fake.worker"
		if err := finalize(t, []PlatformSpec{workerPlatform, storePlatform}, fromWorker); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a memoryStore edge to a bucket platform", func(t *testing.T) {
		spec := toStore
		spec.To = "fake.storage"
		err := finalize(t, []PlatformSpec{runPlatform("fake.run"), bucketPlatform}, spec)
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.storage", a bucket platform; a memoryStore edge's to is a memoryStore`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("a memoryStore platform with languages", func(t *testing.T) {
		spec := storePlatform
		spec.Languages = []string{APILanguageGo}
		if err := New(naming.Default()).RegisterPlatform(spec); err == nil || !strings.Contains(err.Error(), `memoryStore platform "fake.memorystore" declares server languages or SQL dialects`) {
			t.Fatalf("RegisterPlatform = %v", err)
		}
	})
}

// TestGenericConnector: a generic connector names no platform, serves an
// http or a site edge, is one per edge kind and may bring its resource
// types; Connector falls back to it between two registered platforms of
// different providers, never between two of one provider, and a connector
// that names both platforms wins (D63).
func TestGenericConnector(t *testing.T) {
	generic := ConnectorSpec{Name: "generic.http", Edge: ir.EdgeHTTP, Generic: true, Connect: connect}
	for _, tc := range []struct {
		name string
		edit func(*ConnectorSpec)
		want string
	}{
		{"a platform", func(s *ConnectorSpec) { s.From = "fake.run" }, `generic connector "generic.http" names a platform`},
		{"a sql edge", func(s *ConnectorSpec) { s.Edge = ir.EdgeSQL }, "serves a sql edge; a generic connector serves an http or a site edge"},
		{"a bucket edge", func(s *ConnectorSpec) { s.Edge = ir.EdgeBucket }, "serves a bucket edge"},
		{"a memoryStore edge", func(s *ConnectorSpec) { s.Edge = ir.EdgeMemoryStore }, "serves a memoryStore edge"},
		{"a bad resource type", func(s *ConnectorSpec) {
			s.ResourceTypes = map[string]json.RawMessage{"tls:index/privateKey:PrivateKey": json.RawMessage(`{"type": []}`)}
		}, `connector "generic.http" resource type tls:index/privateKey:PrivateKey`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := generic
			tc.edit(&spec)
			err := New(naming.Default()).RegisterConnector(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RegisterConnector = %v, want an error containing %q", err, tc.want)
			}
		})
	}

	reg := New(naming.Default())
	other := func(name string) PlatformSpec {
		spec := runPlatform(name)
		spec.Provider = "other"
		return spec
	}
	for _, p := range []PlatformSpec{runPlatform("fake.run"), runPlatform("fake.edge"), other("other.run"), sqlPlatform("fake.sql")} {
		if err := reg.RegisterPlatform(p); err != nil {
			t.Fatal(err)
		}
	}
	generic.ResourceTypes = map[string]json.RawMessage{"tls:index/privateKey:PrivateKey": json.RawMessage(`{"type": "object"}`)}
	exact := ConnectorSpec{Name: "fake.run-other", Edge: ir.EdgeHTTP, From: "fake.run", To: "other.run", Connect: connect}
	for _, spec := range []ConnectorSpec{generic, exact} {
		if err := reg.RegisterConnector(spec); err != nil {
			t.Fatal(err)
		}
	}
	second := generic
	second.Name = "generic.http-2"
	if err := reg.RegisterConnector(second); err == nil || !strings.Contains(err.Error(), `generic connectors "generic.http" and "generic.http-2" both serve http edges`) {
		t.Errorf("a second generic http connector: %v", err)
	}
	site := ConnectorSpec{Name: "generic.site", Edge: ir.EdgeSite, Generic: true, Connect: connect}
	if err := reg.RegisterConnector(site); err != nil {
		t.Errorf("a generic site connector beside the http one: %v", err)
	}
	if err := finalizeStack(reg); err != nil {
		t.Errorf("Finalize with generic connectors: %v", err)
	}
	if ok, err := reg.ValidateResource(&ir.Resource{Type: "tls:index/privateKey:PrivateKey", Properties: map[string]any{}}); !ok || err != nil {
		t.Errorf("the generic connector's resource type: %v, %v", ok, err)
	}
	for _, tc := range []struct {
		kind     ir.EdgeKind
		from, to string
		want     string
	}{
		{ir.EdgeHTTP, "fake.run", "other.run", "fake.run-other"}, // the exact connector wins
		{ir.EdgeHTTP, "other.run", "fake.run", "generic.http"},   // providers differ
		{ir.EdgeHTTP, "fake.edge", "other.run", "generic.http"},
		{ir.EdgeSite, "other.run", "fake.run", "generic.site"},
		{ir.EdgeHTTP, "fake.run", "fake.edge", ""}, // one provider
		{ir.EdgeHTTP, "fake.run", "missing", ""},   // an unregistered platform
		{ir.EdgeSQL, "other.run", "fake.sql", ""},  // no generic sql connector
	} {
		got, ok := reg.Connector(tc.kind, tc.from, tc.to)
		if got.Name != tc.want || ok != (tc.want != "") {
			t.Errorf("Connector(%s, %s, %s) = %q, %v; want %q", tc.kind, tc.from, tc.to, got.Name, ok, tc.want)
		}
	}
}

// finalizeStack runs the stack part of Finalize, which the other parts of
// Finalize would refuse first in a registry with no core generators.
func finalizeStack(reg *Registry) error {
	return reg.checkStackReferences()
}

// TestRegisterTargetRejects covers each refusal of RegisterTarget, and
// Finalize's checks of what a target names.
func TestRegisterTargetRejects(t *testing.T) {
	valid := func() TargetSpec {
		return TargetSpec{
			Name:      "fake",
			Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "fake.run", ir.DeployableDatabase: "fake.sql"},
		}
	}
	cases := []struct {
		name string
		edit func(*TargetSpec)
		want string
	}{
		{"no name", func(s *TargetSpec) { s.Name = "" }, "has no name"},
		{"unknown kind", func(s *TargetSpec) { s.Platforms["queue"] = "fake.queue" }, `deployable kind "queue"`},
		{"empty platform", func(s *TargetSpec) { s.Platforms[ir.DeployableServer] = "" }, "empty platform for server"},
		{"database platform of an unknown dialect", func(s *TargetSpec) { s.DatabasePlatforms = map[string]string{"mysql": "fake.my"} }, `database platform for dialect "mysql" (want postgres or sqlite)`},
		{"empty database platform", func(s *TargetSpec) { s.DatabasePlatforms = map[string]string{SQLDialectSQLite: ""} }, "empty database platform for sqlite"},
		{"a reason for an unknown kind", func(s *TargetSpec) { s.Unplaced = map[ir.DeployableKind]string{"lambda": "no"} }, `says why it places no deployable kind "lambda"`},
		{"a reason for a placed kind", func(s *TargetSpec) { s.Unplaced = map[ir.DeployableKind]string{ir.DeployableServer: "no"} }, "names a platform for server and says why it places none"},
		{"an empty reason", func(s *TargetSpec) { s.Unplaced = map[ir.DeployableKind]string{ir.DeployableWorker: ""} }, "places no worker with an empty reason"},
		{"bad values schema", func(s *TargetSpec) { s.Values = json.RawMessage(`{"required": 1}`) }, "Values"},
		{"bad resource type schema", func(s *TargetSpec) {
			s.ResourceTypes = map[string]json.RawMessage{"fake:x/y:Z": json.RawMessage(`{"type": 1}`)}
		}, "resource type fake:x/y:Z"},
		{"policy without Check", func(s *TargetSpec) { s.Policies = []PolicyRule{{Name: "ha"}} }, "policy rule without a name or a Check"},
		{"repeated policy", func(s *TargetSpec) {
			check := func(*ir.ResolvedEnvironment) []string { return nil }
			s.Policies = []PolicyRule{{Name: "ha", Check: check}, {Name: "ha", Check: check}}
		}, `two policy rules named "ha"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := valid()
			tc.edit(&spec)
			err := New(naming.Default()).RegisterTarget(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RegisterTarget = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		reg := New(naming.Default())
		if err := reg.RegisterTarget(valid()); err != nil {
			t.Fatal(err)
		}
		if err := reg.RegisterTarget(valid()); err == nil || !strings.Contains(err.Error(), "already registered") {
			t.Fatalf("second RegisterTarget = %v", err)
		}
	})
	t.Run("resource type with two schemas", func(t *testing.T) {
		reg := New(naming.Default())
		a := valid()
		a.ResourceTypes = map[string]json.RawMessage{"fake:x/y:Z": json.RawMessage(`{"type": "object"}`)}
		if err := reg.RegisterTarget(a); err != nil {
			t.Fatal(err)
		}
		same := valid()
		same.Name = "same"
		same.ResourceTypes = map[string]json.RawMessage{"fake:x/y:Z": json.RawMessage(`{ "type" : "object" }`)}
		if err := reg.RegisterTarget(same); err != nil {
			t.Errorf("the same schema, spelt differently: %v", err)
		}
		other := valid()
		other.Name = "other"
		other.ResourceTypes = map[string]json.RawMessage{"fake:x/y:Z": json.RawMessage(`{"type": "array"}`)}
		if err := reg.RegisterTarget(other); err == nil || !strings.Contains(err.Error(), `target "fake" and target "other" register different schemas for resource type fake:x/y:Z`) {
			t.Errorf("a different schema: %v", err)
		}
	})

	t.Run("resource type preserves number literals", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"9007199254740992", "9007199254740993"},
			{"0.123456789012345678", "0.123456789012345679"},
		} {
			reg := New(naming.Default())
			register := func(name, schema string) error {
				spec := valid()
				spec.Name = name
				spec.ResourceTypes = map[string]json.RawMessage{"fake:x/y:Z": json.RawMessage(schema)}
				return reg.RegisterTarget(spec)
			}
			if err := register("first", `{"type":"number","minimum":`+pair[0]+`}`); err != nil {
				t.Fatal(err)
			}
			if err := register("same", `{"minimum":`+pair[0]+`, "type":"number"}`); err != nil {
				t.Fatalf("same minimum with reordered keys: %v", err)
			}
			if err := register("other", `{"type":"number","minimum":`+pair[1]+`}`); err == nil || !strings.Contains(err.Error(), "different schemas") {
				t.Errorf("minimum %s after %s: got %v, want a schema conflict", pair[1], pair[0], err)
			}
		}
	})

	finalize := func(t *testing.T, edit func(*Registry, *TargetSpec)) error {
		t.Helper()
		reg := New(naming.Default())
		for _, p := range []PlatformSpec{runPlatform("fake.run"), sqlPlatform("fake.sql")} {
			if err := reg.RegisterPlatform(p); err != nil {
				t.Fatal(err)
			}
		}
		spec := valid()
		edit(reg, &spec)
		if err := reg.RegisterTarget(spec); err != nil {
			t.Fatal(err)
		}
		return finalizeStack(reg)
	}
	t.Run("unknown platform", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) { s.Platforms[ir.DeployableServer] = "fake.workers" })
		if err == nil || !strings.Contains(err.Error(), `target "fake" names platform "fake.workers" for server, which is not registered`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("platform of another kind", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) { s.Platforms[ir.DeployableDatabase] = "fake.run" })
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.run" for database, but it is a server platform`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("unknown database platform", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) {
			s.DatabasePlatforms = map[string]string{SQLDialectSQLite: "fake.lite"}
		})
		if err == nil || !strings.Contains(err.Error(), `target "fake" names database platform "fake.lite" for sqlite, which is not registered`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("database platform of another dialect", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) {
			s.DatabasePlatforms = map[string]string{SQLDialectSQLite: "fake.sql"}
		})
		if err == nil || !strings.Contains(err.Error(), `names platform "fake.sql" for sqlite databases, but it is a database platform of dialects [postgres]`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("unknown DNS platform", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) { s.DNS = "fake.dns" })
		if err == nil || !strings.Contains(err.Error(), `names DNS platform "fake.dns", which is not registered`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("unknown provisioner", func(t *testing.T) {
		err := finalize(t, func(_ *Registry, s *TargetSpec) { s.Provisioner = "pulumi" })
		if err == nil || !strings.Contains(err.Error(), `names provisioner "pulumi", which is not registered`) {
			t.Fatalf("Finalize = %v", err)
		}
	})
	t.Run("sound", func(t *testing.T) {
		err := finalize(t, func(reg *Registry, s *TargetSpec) {
			if err := reg.RegisterDNSPlatform(DNSPlatformSpec{Name: "fake.dns", Lower: func(DNSContext) ([]*ir.Resource, error) { return nil, nil }}); err != nil {
				t.Fatal(err)
			}
			if err := reg.RegisterProvisioner(ProvisionerSpec{Name: "fake", Provisioner: nopProvisioner{}}); err != nil {
				t.Fatal(err)
			}
			s.DNS, s.Provisioner = "fake.dns", "fake"
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestRegisterDNSPlatformAndProvisionerReject covers the refusals of
// RegisterDNSPlatform and RegisterProvisioner.
func TestRegisterDNSPlatformAndProvisionerReject(t *testing.T) {
	lower := func(DNSContext) ([]*ir.Resource, error) { return nil, nil }
	for _, tc := range []struct {
		name string
		spec DNSPlatformSpec
		want string
	}{
		{"no name", DNSPlatformSpec{Lower: lower}, "has no name"},
		{"reserved name", DNSPlatformSpec{Name: ir.ManualDNS, Lower: lower}, "is reserved"},
		{"no Lower", DNSPlatformSpec{Name: "fake.dns"}, "has no Lower"},
		{"bad values schema", DNSPlatformSpec{Name: "fake.dns", Lower: lower, Values: json.RawMessage(`{"type": []}`)}, "Values"},
	} {
		t.Run("dns "+tc.name, func(t *testing.T) {
			err := New(naming.Default()).RegisterDNSPlatform(tc.spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RegisterDNSPlatform = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	reg := New(naming.Default())
	if err := reg.RegisterDNSPlatform(DNSPlatformSpec{Name: "fake.dns", Lower: lower}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterDNSPlatform(DNSPlatformSpec{Name: "fake.dns", Lower: lower}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Errorf("duplicate DNS platform: %v", err)
	}
	if err := reg.RegisterProvisioner(ProvisionerSpec{Name: "fake"}); err == nil || !strings.Contains(err.Error(), "has no Provisioner") {
		t.Errorf("nil provisioner: %v", err)
	}
	if err := reg.RegisterProvisioner(ProvisionerSpec{Name: "fake", Provisioner: nopProvisioner{}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterProvisioner(ProvisionerSpec{Name: "fake", Provisioner: nopProvisioner{}}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Errorf("duplicate provisioner: %v", err)
	}
}

// TestStackSpecsFailAfterFinalize: like every Register*, the stack specs
// refuse a registration once the registry is fixed, and Finalize runs the
// stack checks.
func TestStackSpecsFailAfterFinalize(t *testing.T) {
	reg := New(naming.Default())
	if err := reg.RegisterTarget(TargetSpec{Name: "fake", Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "fake.run"}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"types", "sql", "orm", "api", "sdks", "envConfig", "stack", "site", "memorystore", "tasks"} {
		if err := reg.RegisterGenerator(GeneratorSpec{Name: name, Generate: noopGenerate}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.Finalize(); err == nil || !strings.Contains(err.Error(), `target "fake" names platform "fake.run"`) {
		t.Fatalf("Finalize = %v, want the target's unknown platform", err)
	}
	// A platform that serves the user model over database platforms names
	// registered ones (D92).
	for want, databases := range map[string][]string{
		`serves the user model over database platform "fake.pg", which is not registered`: {"fake.pg"},
		`serves the user model over platform "fake.run", a server platform`:               {"fake.run"},
	} {
		reg = New(naming.Default())
		spec := runPlatform("fake.run")
		spec.NoIdentity = "its isolates hash no passwords"
		spec.IdentityDatabases = databases
		if err := reg.RegisterPlatform(spec); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"types", "sql", "orm", "api", "sdks", "envConfig", "stack", "site", "memorystore", "tasks"} {
			if err := reg.RegisterGenerator(GeneratorSpec{Name: name, Generate: noopGenerate}); err != nil {
				t.Fatal(err)
			}
		}
		if err := reg.Finalize(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Finalize = %v, want %q", err, want)
		}
	}
	reg = New(naming.Default())
	finalizeWithCoreGenerators(t, reg)
	for what, err := range map[string]error{
		"platform":     reg.RegisterPlatform(runPlatform("fake.run")),
		"connector":    reg.RegisterConnector(ConnectorSpec{Name: "c", Edge: ir.EdgeHTTP, From: "a", To: "b", Connect: connect}),
		"target":       reg.RegisterTarget(TargetSpec{Name: "fake"}),
		"DNS platform": reg.RegisterDNSPlatform(DNSPlatformSpec{Name: "fake.dns"}),
		"provisioner":  reg.RegisterProvisioner(ProvisionerSpec{Name: "fake", Provisioner: nopProvisioner{}}),
	} {
		if err == nil || !strings.Contains(err.Error(), "after Finalize") {
			t.Errorf("%s after Finalize: %v", what, err)
		}
	}
}

// TestValidateResource checks properties against the schema a target
// registered for the type, with references read as strings.
func TestValidateResource(t *testing.T) {
	reg := New(naming.Default())
	if err := reg.RegisterTarget(TargetSpec{Name: "fake", ResourceTypes: map[string]json.RawMessage{
		"fake:iam/grant:Grant": json.RawMessage(`{"type": "object", "required": ["role", "member"],
		  "properties": {"role": {"type": "string"}, "member": {"type": "string"}}, "additionalProperties": false}`),
	}}); err != nil {
		t.Fatal(err)
	}
	ok, err := reg.ValidateResource(&ir.Resource{ID: "g", Type: "fake:iam/grant:Grant", Properties: map[string]any{
		"role":   "run.invoker",
		"member": ir.Concat{"serviceAccount:", ir.Output{Resource: "a", Name: "email"}},
	}})
	if !ok || err != nil {
		t.Errorf("valid grant: ok %v, %v", ok, err)
	}
	if _, err := reg.ValidateResource(&ir.Resource{ID: "g", Type: "fake:iam/grant:Grant", Properties: map[string]any{"role": "x"}}); err == nil || !strings.Contains(err.Error(), "member") {
		t.Errorf("missing member: %v", err)
	}
	if ok, _ := reg.ValidateResource(&ir.Resource{ID: "x", Type: "fake:other:Thing"}); ok {
		t.Error("a type no target registered reports a schema")
	}
}

// TestDNSPlatformResourceTypes: a DNS platform registers the schemas of
// the types it emits as a target does, against the same rule: one schema
// per type, whoever registers it.
func TestDNSPlatformResourceTypes(t *testing.T) {
	lower := func(DNSContext) ([]*ir.Resource, error) { return nil, nil }
	record := json.RawMessage(`{"type": "object", "required": ["zoneId"], "properties": {"zoneId": {"type": "string"}}, "additionalProperties": false}`)
	reg := New(naming.Default())
	if err := reg.RegisterDNSPlatform(DNSPlatformSpec{
		Name: "other.dns", Lower: lower, ResourceTypes: map[string]json.RawMessage{"other:dns/record:Record": record},
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := reg.ValidateResource(&ir.Resource{ID: "r", Type: "other:dns/record:Record", Properties: map[string]any{"zoneId": "z"}}); !ok || err != nil {
		t.Errorf("valid record: ok %v, %v", ok, err)
	}
	if _, err := reg.ValidateResource(&ir.Resource{ID: "r", Type: "other:dns/record:Record", Properties: map[string]any{"zone": "z"}}); err == nil {
		t.Error("a record without its zone id validates")
	}
	if spec, _ := reg.DNSPlatform("other.dns"); spec.ResourceTypes != nil {
		t.Error("the registered spec keeps its resource type schemas")
	}
	if err := reg.RegisterTarget(TargetSpec{Name: "fake", ResourceTypes: map[string]json.RawMessage{"other:dns/record:Record": record}}); err != nil {
		t.Errorf("a target with the same schema: %v", err)
	}
	err := reg.RegisterTarget(TargetSpec{Name: "fake2", ResourceTypes: map[string]json.RawMessage{"other:dns/record:Record": json.RawMessage(`{"type": "object"}`)}})
	if err == nil || !strings.Contains(err.Error(), `DNS platform "other.dns" and target "fake2" register different schemas for resource type other:dns/record:Record`) {
		t.Errorf("a target with a different schema: %v", err)
	}
	err = reg.RegisterDNSPlatform(DNSPlatformSpec{Name: "third.dns", Lower: lower, ResourceTypes: map[string]json.RawMessage{"third:x:Y": json.RawMessage(`{"type": []}`)}})
	if err == nil || !strings.Contains(err.Error(), `DNS platform "third.dns" resource type third:x:Y`) {
		t.Errorf("a schema that does not compile: %v", err)
	}
	if _, ok := reg.DNSPlatform("third.dns"); ok {
		t.Error("a refused DNS platform was registered")
	}
	if ok, _ := reg.ValidateResource(&ir.Resource{ID: "x", Type: "third:x:Y"}); ok {
		t.Error("a refused DNS platform's type was registered")
	}
}
