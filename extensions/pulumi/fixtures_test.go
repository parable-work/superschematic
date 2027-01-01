package pulumi_test

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// shopEnvironment resolves an environment of the acme-shop stack over the
// stack model's acceptance extension, as its golden environment.json files
// are made.
func shopEnvironment(t *testing.T, name string) *ir.ResolvedEnvironment {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: stacktest.Shop(), Services: stacktest.AcmeShop(), Environment: name})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// gcpGoldenRoot is the output root of extensions/gcp's golden
// environment.json files. go.mod's replace directive puts that module
// beside this one, so the path is the module's own.
var gcpGoldenRoot = filepath.Join("..", "gcp", "testdata", "golden")

// gcpEnvironment reads an environment of the shop stack on the gcp target
// as extensions/gcp's TestGolden resolves and checks it: the shop's
// services on Cloud Run and Cloud SQL, every node checked against the
// pinned pulumi-gcp schemas.
func gcpEnvironment(t *testing.T, name string) *ir.ResolvedEnvironment {
	t.Helper()
	return gcpGolden(t, "Shop", name)
}

// gcpGolden reads extensions/gcp's golden environment of a stack: Shop, or
// MixedShop, whose fake servers on another provider the generic connector
// joins to its Cloud Run deployables (D63).
func gcpGolden(t *testing.T, stackName, name string) *ir.ResolvedEnvironment {
	t.Helper()
	data, err := os.ReadFile(stack.EnvironmentPath(gcpGoldenRoot, stackName, name))
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// kubernetesGolden reads extensions/kubernetes's golden environment of a
// stack, beside this module as gcpGoldenRoot is: the module's tests
// resolve and check it, every node against the pinned pulumi-kubernetes
// schemas.
func kubernetesGolden(t *testing.T, stackName, name string) *ir.ResolvedEnvironment {
	t.Helper()
	data, err := os.ReadFile(stack.EnvironmentPath(filepath.Join("..", "kubernetes", "testdata", "golden"), stackName, name))
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// cloudflareGoldenRoot is the output root of extensions/cloudflare's
// golden environment.json files, beside this module as gcpGoldenRoot is.
var cloudflareGoldenRoot = filepath.Join("..", "cloudflare", "testdata", "golden")

// storefrontEnvironment reads the cloudflare target's golden Staging of
// acme-shop's storefront-stack, shop-storefront on Workers (D64), and pins
// its bundle as a deploy does, to a bundle of fixed files.
func storefrontEnvironment(t *testing.T) *ir.ResolvedEnvironment {
	t.Helper()
	data, err := os.ReadFile(stack.EnvironmentPath(cloudflareGoldenRoot, "storefront-stack", "Staging"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for i, name := range []string{"main.js", "main.js.map", "superscalar_wasm_bg.wasm"} {
		files[name] = strings.Repeat(string(rune('a'+i)), 64)
	}
	pinned, err := stack.PinBundles(env, map[string]stack.Bundle{
		"shop-storefront": {Digest: "sha256:" + strings.Repeat("0123456789abcdef", 4), Files: files},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pinned
}

// webEnvironment reads the cloudflare target's golden Staging of its web
// fixture, shop-storefront on Workers, its job SweepCarts on Cron
// Triggers and the site storefront-web on Workers' static assets (D64),
// and pins the site's files and both bundles as a deploy does.
func webEnvironment(t *testing.T) *ir.ResolvedEnvironment {
	t.Helper()
	return pinnedWebEnvironment(t, "web-stack")
}

// originWebEnvironment reads the cloudflare target's golden Staging of its
// origin web fixture, the web fixture with storefront-web serving
// shop-storefront on its origin (D91), pinned as webEnvironment pins it.
func originWebEnvironment(t *testing.T) *ir.ResolvedEnvironment {
	t.Helper()
	return pinnedWebEnvironment(t, "origin-web-stack")
}

// pinnedWebEnvironment reads the golden Staging of a stack of the web
// fixture's deployables, and pins the site's files and both bundles as a
// deploy does.
func pinnedWebEnvironment(t *testing.T, stackName string) *ir.ResolvedEnvironment {
	t.Helper()
	data, err := os.ReadFile(stack.EnvironmentPath(cloudflareGoldenRoot, stackName, "Staging"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := stack.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := stack.PinSites(env, map[string]string{"storefront-web": "sha256:" + strings.Repeat("5e", 32)})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for i, name := range []string{"main.js", "main.js.map", "superscalar_wasm_bg.wasm"} {
		files[name] = strings.Repeat(string(rune('a'+i)), 64)
	}
	bundles := map[string]stack.Bundle{}
	for i, deployable := range []string{"shop-storefront", "shop-storefront-sweep-carts"} {
		bundles[deployable] = stack.Bundle{Digest: "sha256:" + strings.Repeat(string(rune('1'+i)), 64), Files: files}
	}
	if pinned, err = stack.PinBundles(pinned, bundles); err != nil {
		t.Fatal(err)
	}
	return pinned
}

// RandomVersion is the random provider the integration test pins.
const randomVersion = "4.21.2"

// The random provider's types, which apply with no cloud credentials.
const (
	typePet    = "random:index/randomPet:RandomPet"
	typeString = "random:index/randomString:RandomString"
	typeID     = "random:index/randomId:RandomId"

	// typeInteger takes its ID from its seed, so two stacks that make one
	// of the same properties hold one of the same ID, as two that make the
	// same IAM grant do.
	typeInteger = "random:index/randomInteger:RandomInteger"
)

// sharedEnvironment is the parent of previewEnvironment: one pet, which the
// members share.
func sharedEnvironment() *ir.ResolvedEnvironment {
	pet := &ir.Resource{
		ID:         "shared.pet",
		Type:       typePet,
		Properties: map[string]any{"length": float64(2), "prefix": "demo"},
		Phase:      ir.PhaseInfrastructure,
		Owners:     []string{"shared"},
	}
	return &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "Demo",
		Environment: "Shared",
		Target:      "random",
		Provisioner: "pulumi",
		Deployables: []*ir.ResolvedDeployable{{
			Name: "shared", Kind: ir.DeployableDatabase, Platform: "random.pet", Dialect: "postgres",
			ResourceName: "shared",
			Address:      ir.Output{Resource: "shared.pet", Name: "id"},
		}},
		Resources: &ir.ResourceGraph{Resources: []*ir.Resource{pet}},
		DeployOrder: []*ir.DeployStep{
			{Step: ir.StepInfrastructure, Resources: []string{"shared.pet"}},
		},
	}
}

// previewEnvironment is a member of a parameterized environment over the
// random provider: it inherits the shared pet, names its own nodes with
// the parameter pr, and applies them in two steps. length sets the
// suffix's length, so a test can change one property; withName adds a
// node only the last step applies.
func previewEnvironment(length int, withName bool) *ir.ResolvedEnvironment {
	resources := []*ir.Resource{
		{
			ID:   "api.id",
			Type: typeID,
			Properties: map[string]any{
				"byteLength": float64(4),
				"prefix":     ir.Concat{"api-", ir.Parameter("pr"), "-"},
				"keepers":    map[string]any{"suffix": ir.Output{Resource: "api.suffix", Name: "result"}},
			},
			DependsOn: []string{"api.suffix"},
			Phase:     ir.PhaseRollout,
			Owners:    []string{"api"},
		},
		{
			ID:   "api.suffix",
			Type: typeString,
			Properties: map[string]any{
				"length":  float64(length),
				"special": false,
				"upper":   false,
				"keepers": map[string]any{
					"pet": ir.Output{Resource: "shared.pet", Name: "id"},
					"pr":  ir.Parameter("pr"),
				},
			},
			DependsOn: []string{"shared.pet"},
			Phase:     ir.PhaseInfrastructure,
			Owners:    []string{"api"},
		},
		{
			ID:        "shared.pet",
			Type:      typePet,
			Phase:     ir.PhaseInfrastructure,
			Inherited: true,
			Owners:    []string{"shared"},
		},
	}
	exposure := &ir.DeployStep{Step: ir.StepExposure}
	if withName {
		resources = append(resources, &ir.Resource{
			ID:         "api.name",
			Type:       typePet,
			Properties: map[string]any{"prefix": ir.Output{Resource: "api.id", Name: "hex"}},
			DependsOn:  []string{"api.id"},
			Phase:      ir.PhaseExposure,
			Owners:     []string{"api"},
		})
		sort.Slice(resources, func(i, j int) bool { return resources[i].ID < resources[j].ID })
		exposure.Resources = []string{"api.name"}
	}
	return &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "Demo",
		Environment: "Preview",
		Extends:     "Shared",
		Target:      "random",
		Provisioner: "pulumi",
		Parameters:  []string{"pr"},
		Deployables: []*ir.ResolvedDeployable{
			{
				Name: "api", Kind: ir.DeployableServer, Platform: "random.id", Language: "GO",
				Services:     []ir.ServiceRef{{Name: "api", Kind: "API"}},
				ResourceName: ir.Concat{"api-", ir.Parameter("pr")},
				Address:      ir.Concat{"https://", ir.Output{Resource: "api.id", Name: "hex"}, ".example.test"},
			},
			{
				Name: "shared", Kind: ir.DeployableDatabase, Platform: "random.pet", Dialect: "postgres",
				ResourceName: "shared",
				Address:      ir.Output{Resource: "shared.pet", Name: "id"},
			},
		},
		Resources: &ir.ResourceGraph{Parameters: []string{"pr"}, Resources: resources},
		DeployOrder: []*ir.DeployStep{
			{Step: ir.StepInfrastructure, Resources: []string{"api.suffix"}},
			{Step: ir.StepRollout, Wave: 1, Deployables: []string{"api"}, Resources: []string{"api.id"}},
			exposure,
		},
	}
}

// withGrant adds the node shared.grant to sharedEnvironment or
// previewEnvironment: an integer whose ID is the same in each stack that
// makes it. In a member, the infrastructure step's api.suffix reads it, and
// inherited says whether the parent owns it or the member makes it.
func withGrant(env *ir.ResolvedEnvironment, inherited bool) *ir.ResolvedEnvironment {
	return withSharedNode(env, &ir.Resource{
		ID:         "shared.grant",
		Type:       typeInteger,
		Properties: map[string]any{"min": float64(1), "max": float64(1e9), "seed": "grant"},
	}, inherited)
}

// grant is a node for an integer of a seed, which two nodes of one seed
// both are, as two that make one IAM grant are one grant. One with an
// account in its ID is known by its properties (ir.Resource.ByProperties).
func grant(id, seed string) *ir.Resource {
	return &ir.Resource{
		ID:           id,
		Type:         typeInteger,
		Properties:   map[string]any{"min": float64(1), "max": float64(1e9), "seed": seed},
		ByProperties: strings.Contains(id, "@"),
		Phase:        ir.PhaseInfrastructure,
		Owners:       []string{"shared"},
	}
}

// withGrants adds grants to the first step of env. In a member, its
// api.suffix, which is in that step, and api.id, which is in the next,
// depend on the first of them, so the state holds references to it.
func withGrants(env *ir.ResolvedEnvironment, grants ...*ir.Resource) *ir.ResolvedEnvironment {
	graph := env.Resources
	graph.Resources = append(graph.Resources, grants...)
	sort.Slice(graph.Resources, func(i, j int) bool { return graph.Resources[i].ID < graph.Resources[j].ID })
	for _, id := range []string{"api.suffix", "api.id"} {
		if node := graph.Resource(id); node != nil {
			node.DependsOn = append(node.DependsOn, grants[0].ID)
		}
	}
	step := env.DeployOrder[0]
	for _, grant := range grants {
		if !grant.Inherited {
			step.Resources = append(step.Resources, grant.ID)
		}
	}
	sort.Strings(step.Resources)
	return env
}

// withOwnPet makes the member own shared.pet, which previewEnvironment
// inherits. A pet's ID is random, so the member's is not the parent's.
func withOwnPet(env *ir.ResolvedEnvironment) *ir.ResolvedEnvironment {
	return withSharedNode(env, &ir.Resource{
		ID:         "shared.pet",
		Type:       typePet,
		Properties: map[string]any{"length": float64(2), "prefix": "own"},
	}, false)
}

// withSharedNode puts a node in env's graph, in place of one of its ID, and
// in the first step unless env inherits it. A node api.suffix reads it.
func withSharedNode(env *ir.ResolvedEnvironment, node *ir.Resource, inherited bool) *ir.ResolvedEnvironment {
	node.Phase, node.Owners, node.Inherited = ir.PhaseInfrastructure, []string{"shared"}, inherited
	graph := env.Resources
	graph.Resources = slices.DeleteFunc(graph.Resources, func(res *ir.Resource) bool { return res.ID == node.ID })
	graph.Resources = append(graph.Resources, node)
	sort.Slice(graph.Resources, func(i, j int) bool { return graph.Resources[i].ID < graph.Resources[j].ID })
	if suffix := graph.Resource("api.suffix"); suffix != nil {
		suffix.Properties["keepers"].(map[string]any)[node.ID] = ir.Output{Resource: node.ID, Name: "id"}
		if !slices.Contains(suffix.DependsOn, node.ID) {
			suffix.DependsOn = append(suffix.DependsOn, node.ID)
		}
	}
	if !inherited {
		step := env.DeployOrder[0]
		step.Resources = append(step.Resources, node.ID)
		sort.Strings(step.Resources)
	}
	return env
}

// casesEnvironment holds the values a program must carry exactly: strings
// that look like other YAML scalars or hold `$`, numbers, nulls, nested
// values, a property path, a concat of an output and a parameter, a pinned
// provider, and outputs only a deployable, a binding or a DNS record
// references.
func casesEnvironment() *ir.ResolvedEnvironment {
	return &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "EdgeCases",
		Environment: "PreProd",
		Target:      "gcp",
		Parameters:  []string{"region"},
		Domain:      "cases.example.test",
		DNS: &ir.ResolvedDNS{Platform: "gcp.dns", Records: []*ir.DNSRecord{{
			Name:       "api.cases.example.test",
			Type:       "TXT",
			Value:      ir.Output{Resource: "api.cert", Name: "dnsResourceRecords[0].data"},
			Deployable: "api",
		}}},
		Deployables: []*ir.ResolvedDeployable{{
			Name: "api", Kind: ir.DeployableServer, Platform: "gcp.cloudrun", Language: "GO",
			ResourceName: ir.Concat{"api-", ir.Parameter("region")},
			Address:      ir.Output{Resource: "api.service", Name: "uri"},
			Bindings: []*ir.Binding{{
				Field: "ACCOUNT", Source: ir.BindingDerived,
				Value: ir.Output{Resource: "api.account", Name: "email"},
			}},
		}},
		Resources: &ir.ResourceGraph{Parameters: []string{"region"}, Resources: []*ir.Resource{
			{
				ID:         "api.account",
				Type:       "gcp:serviceaccount/account:Account",
				Properties: map[string]any{"accountId": "api", "project": "acme-cases"},
				Phase:      ir.PhaseInfrastructure,
				Owners:     []string{"api"},
			},
			{
				ID:         "api.cert",
				Type:       "gcp:certificatemanager/dnsAuthorization:DnsAuthorization",
				Properties: map[string]any{"domain": "api.cases.example.test", "name": "api"},
				Phase:      ir.PhaseExposure,
				Owners:     []string{"api"},
			},
			{
				ID:   "api.service",
				Type: "gcp:cloudrunv2/service:Service",
				Properties: map[string]any{
					"name":               ir.Concat{"api-", ir.Parameter("region")},
					"location":           ir.Parameter("region"),
					"deletionProtection": false,
					"description":        "costs $5, reads ${HOME} and $$",
					"labels": map[string]any{
						"looks-like-bool":   "true",
						"looks-like-number": "0123",
						"has-colon":         "a: b",
						"has-hash":          "# not a comment",
						"empty":             "",
					},
					"template": map[string]any{
						"maxInstanceRequestConcurrency": float64(80),
						"timeout":                       "300s",
						"scaling":                       map[string]any{"minInstanceCount": float64(0), "maxInstanceCount": float64(1e6)},
						"cpuFraction":                   0.25,
						"serviceAccount":                ir.Output{Resource: "api.account", Name: "email"},
						"containers": []any{map[string]any{
							"image": "us-east1-docker.pkg.dev/acme-cases/shop/api",
							"args":  []any{"--flag", "multi\nline"},
							"envs": []any{
								map[string]any{"name": "SELF", "value": ir.Concat{"https://api-", ir.Parameter("region"), ".", ir.Output{Resource: "api.cert", Name: "domain"}}},
								map[string]any{"name": "UNSET", "value": nil},
							},
						}},
					},
				},
				DependsOn: []string{"api.account"},
				Phase:     ir.PhaseRollout,
				Owners:    []string{"api"},
			},
		}},
	}
}
