package gke_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// pair is how TestConflicts's Production differs from its Staging, and what
// both adopt.
type pair struct {
	// values are Production's, over Staging's.
	values map[string]any

	// api and db are the settings of pods-api and pods-db in both, and
	// store whether pods-api keeps a bucket and a memory store.
	api, db map[string]any
	store   bool

	// production is pods-api's settings in Production, over api.
	production map[string]any
}

// conflictsOf are the gke target's conflicts of each pair of the
// environments of pods-stack: Staging, Production, and Preview, whose
// members are Staging's.
func conflictsOf(t *testing.T, p pair) []string {
	t.Helper()
	api := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI}
	db := ir.ServiceRef{Name: "pods-db", Kind: ir.SchemaKindDB}
	bucket := ir.ServiceRef{Name: "pods-media", Kind: ir.SchemaKindBucket}
	cache := ir.ServiceRef{Name: "pods-cache", Kind: ir.SchemaKindMemoryStore}
	over := func(base, values map[string]any) map[string]any {
		out := map[string]any{}
		maps.Copy(out, base)
		maps.Copy(out, values)
		return out
	}
	environment := func(name string, values, apiSettings map[string]any) *ir.Environment {
		return &ir.Environment{
			Name: name, Target: gke.Target,
			Values: over(map[string]any{"project": "acme-pods", "region": "us-east1", "cluster": "acme-pods-gke", "namespace": "pods"}, values),
			Settings: []*ir.DeployableSettings{
				{Of: ir.DeployableRef{Service: &api}, Values: apiSettings},
				{Of: ir.DeployableRef{Service: &db}, Values: over(p.db, nil)},
			},
		}
	}
	apiService := stack.Service{
		Name: api.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
		Dependencies: []ir.ServiceRef{db},
		Operations:   []stack.Operation{{Name: "Pods.get"}},
	}
	services := []stack.Service{{Name: db.Name, Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}}}
	if p.store {
		apiService.Buckets, apiService.MemoryStores = []ir.ServiceRef{bucket}, []ir.ServiceRef{cache}
		services = append(services, stack.Service{Name: bucket.Name, Kind: ir.SchemaKindBucket}, stack.Service{Name: cache.Name, Kind: ir.SchemaKindMemoryStore})
	}
	services = append(services, apiService)
	s := &ir.Stack{Name: "pods-stack", Deploy: []ir.ServiceRef{api}, Environments: []*ir.Environment{
		environment("Staging", nil, over(p.api, nil)),
		environment("Production", p.values, over(p.api, p.production)),
		{Name: "Preview", Extends: "Staging", Parameters: []string{"pr"}},
	}}

	reg := assembleGKE(t)
	target, ok := reg.Target(gke.Target)
	if !ok || target.Conflicts == nil {
		t.Fatal("the gke target finds no conflicts")
	}
	var envs []*ir.ResolvedEnvironment
	for _, e := range s.Environments {
		env, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: e.Name})
		if err != nil {
			t.Fatalf("Resolve(%s): %v", e.Name, err)
		}
		envs = append(envs, env)
	}
	var out []string
	for i, a := range envs {
		for _, b := range envs[i+1:] {
			out = append(out, target.Conflicts(a, b)...)
		}
	}
	return out
}

// TestConflicts: two environments that would make Google Cloud resources
// under one name in one project, or workloads under one name in one
// namespace, are reported with the way out. Ones that would not are not,
// nor is what both adopt, nor a member of a parameterized environment
// beside its parent.
func TestConflicts(t *testing.T) {
	const (
		project   = "environments Staging and Production of stack pods-stack are both in project acme-pods and name resources alike: "
		namespace = "environments Staging and Production of stack pods-stack are both in namespace pods of cluster acme-pods-gke and name resources alike: "
	)
	ownNamespace := map[string]any{"namespace": "pods-production"}
	account := map[string]any{"existingGsaEmail": "pods@acme-pods.iam.gserviceaccount.com"}
	instance := map[string]any{"existingInstance": "acme-pods:us-east1:shared-db"}
	for _, c := range []struct {
		name string
		pair pair
		want [][]string
	}{
		{"one project and one namespace", pair{}, [][]string{
			{project, "Cloud SQL instance pods-db, service account pods-stack-pods-api;", "a project of its own", "its databases empty"},
			{namespace, "workload pods-api;", "a namespace of its own"},
		}},
		{"one project", pair{values: ownNamespace}, [][]string{{project, "service account pods-stack-pods-api"}}},
		{"one project, with a bucket and a memory store", pair{values: ownNamespace, store: true}, [][]string{
			{project, "Cloud SQL instance pods-db, service account pods-stack-pods-api, bucket acme-pods-pods-stack-pods-media and ", " more;"},
		}},
		{"two projects", pair{values: map[string]any{"project": "acme-prod"}, store: true}, nil},
		{"an instance both adopt", pair{values: ownNamespace, db: instance}, [][]string{{project, "alike: service account pods-stack-pods-api;"}}},
		{"an account both adopt", pair{values: ownNamespace, api: account}, [][]string{{project, "alike: Cloud SQL instance pods-db;"}}},
		{"an account and an instance both adopt", pair{values: ownNamespace, api: account, db: instance}, nil},
		{"adopted resources and one namespace", pair{api: account, db: instance}, [][]string{{namespace, "workload pods-api;"}}},
		{"adopted resources and one namespace's name in two clusters", pair{values: map[string]any{"cluster": "acme-prod-gke"}, api: account, db: instance}, nil},
		{"adopted resources and workloads named apart", pair{api: account, db: instance, production: map[string]any{"resourceName": "pods-api-production"}}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := conflictsOf(t, c.pair)
			if len(got) != len(c.want) {
				t.Fatalf("conflicts = %q, want %d", got, len(c.want))
			}
			for i, wants := range c.want {
				if missing := slices.DeleteFunc(slices.Clone(wants), func(want string) bool { return strings.Contains(got[i], want) }); len(missing) > 0 {
					t.Errorf("the conflict %q does not say %q", got[i], missing)
				}
			}
		})
	}
}
