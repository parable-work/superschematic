package gke_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// accessOf are the nodes of env that give a Google service account access,
// each with its owners.
func accessOf(env *ir.ResolvedEnvironment) map[string][]string {
	out := map[string][]string{}
	for _, res := range env.Resources.Resources {
		switch res.Type {
		case gcp.TypeProjectIAMMember, gcp.TypeBucketIAMMember, gcp.TypeServiceAccountIAMMember, gcp.TypeUser:
			// The database's own user runs its migrations.
			if res.ID != "orders-db.migrator" {
				out[res.ID] = res.Owners
			}
		}
	}
	return out
}

// expectOneNodePerGrant checks that no two nodes of env make one grant:
// Google holds equal ones as one, so the delete of either would take it
// from the other's workload.
func expectOneNodePerGrant(t *testing.T, env *ir.ResolvedEnvironment) {
	t.Helper()
	nodes := map[string]string{}
	for _, res := range env.Resources.Resources {
		switch res.Type {
		case gcp.TypeProjectIAMMember, gcp.TypeBucketIAMMember, gcp.TypeServiceAccountIAMMember:
		default:
			continue
		}
		key := res.Type + " " + mustJSON(t, res.Properties)
		if other, ok := nodes[key]; ok {
			t.Errorf("%s and %s are one grant: %s", other, res.ID, key)
		}
		nodes[key] = res.ID
	}
}

// TestWorkloadsShareTheGrantsOfAnAdoptedAccount: workloads of one
// environment that run as one account made elsewhere share a node for each
// grant to it, so the grant goes with the last workload that needs it.
// Workloads on accounts of their own, made by the stack or elsewhere, each
// have their own.
func TestWorkloadsShareTheGrantsOfAnAdoptedAccount(t *testing.T) {
	const (
		email = "orders@acme-shop.iam.gserviceaccount.com"
		other = "desk@acme-shop.iam.gserviceaccount.com"
	)
	google := map[string]any{"existingGsaEmail": email}
	runner := map[string]any{"existingGsaEmail": email, "serviceAccountName": "runner", "existingServiceAccount": true}
	edges := func(service string, workloads ...string) []string {
		kind := map[string]ir.EdgeKind{"orders-db": ir.EdgeSQL, "orders-files": ir.EdgeBucket, "orders-cache": ir.EdgeMemoryStore}[service]
		var out []string
		for _, from := range workloads {
			out = append(out, ir.EdgeID(kind, from, service))
		}
		return out
	}
	both := []string{"orders", "orders-desk"}
	for _, c := range []struct {
		name string
		holder
		want map[string][]string
	}{
		{"one account", holder{orders: google}, map[string][]string{
			email + ".cloudsql-client.orders-db":     edges("orders-db", both...),
			email + ".cloudsql-login.orders-db":      edges("orders-db", both...),
			email + ".database-user.orders-db":       edges("orders-db", both...),
			email + ".memorystore.orders-cache":      edges("orders-cache", both...),
			email + ".storage.orders-files":          edges("orders-files", both...),
			email + ".workload-identity.orders":      {"orders"},
			email + ".workload-identity.orders-desk": {"orders-desk"},
		}},
		{"one account, and one Kubernetes account", holder{orders: runner}, map[string][]string{
			email + ".cloudsql-client.orders-db": edges("orders-db", both...),
			email + ".cloudsql-login.orders-db":  edges("orders-db", both...),
			email + ".database-user.orders-db":   edges("orders-db", both...),
			email + ".memorystore.orders-cache":  edges("orders-cache", both...),
			email + ".storage.orders-files":      edges("orders-files", both...),
			email + ".workload-identity.runner":  both,
		}},
		{"one account, on an instance made elsewhere", holder{orders: google, db: map[string]any{"existingInstance": "acme-shop:us-east1:shared"}}, map[string][]string{
			email + ".cloudsql-client.shared":        edges("orders-db", both...),
			email + ".cloudsql-login.shared":         edges("orders-db", both...),
			email + ".database-user.orders-db":       edges("orders-db", both...),
			email + ".memorystore.orders-cache":      edges("orders-cache", both...),
			email + ".storage.orders-files":          edges("orders-files", both...),
			email + ".workload-identity.orders":      {"orders"},
			email + ".workload-identity.orders-desk": {"orders-desk"},
		}},
		{"an account for each", holder{orders: google, desk: map[string]any{"existingGsaEmail": other}}, map[string][]string{
			email + ".cloudsql-client.orders-db":     edges("orders-db", "orders"),
			email + ".cloudsql-login.orders-db":      edges("orders-db", "orders"),
			email + ".database-user.orders-db":       edges("orders-db", "orders"),
			email + ".memorystore.orders-cache":      edges("orders-cache", "orders"),
			email + ".storage.orders-files":          edges("orders-files", "orders"),
			email + ".workload-identity.orders":      {"orders"},
			other + ".cloudsql-client.orders-db":     edges("orders-db", "orders-desk"),
			other + ".cloudsql-login.orders-db":      edges("orders-db", "orders-desk"),
			other + ".database-user.orders-db":       edges("orders-db", "orders-desk"),
			other + ".memorystore.orders-cache":      edges("orders-cache", "orders-desk"),
			other + ".storage.orders-files":          edges("orders-files", "orders-desk"),
			other + ".workload-identity.orders-desk": {"orders-desk"},
		}},
		{"accounts the stack makes", holder{}, map[string][]string{
			"orders.cloudsql-client.orders-db":      edges("orders-db", "orders"),
			"orders.cloudsql-login.orders-db":       edges("orders-db", "orders"),
			"orders.database-user.orders-db":        edges("orders-db", "orders"),
			"orders.memorystore.orders-cache":       edges("orders-cache", "orders"),
			"orders.storage.orders-files":           edges("orders-files", "orders"),
			"orders.workload-identity":              {"orders"},
			"orders-desk.cloudsql-client.orders-db": edges("orders-db", "orders-desk"),
			"orders-desk.cloudsql-login.orders-db":  edges("orders-db", "orders-desk"),
			"orders-desk.database-user.orders-db":   edges("orders-db", "orders-desk"),
			"orders-desk.memorystore.orders-cache":  edges("orders-cache", "orders-desk"),
			"orders-desk.storage.orders-files":      edges("orders-files", "orders-desk"),
			"orders-desk.workload-identity":         {"orders-desk"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := c.holder.mustResolve(t, "Staging")
			expectOneNodePerGrant(t, env)
			got := accessOf(env)
			if !maps.EqualFunc(got, c.want, slices.Equal[[]string]) {
				t.Errorf("the nodes that give access are\n%s\nwant\n%s", mustJSON(t, got), mustJSON(t, c.want))
			}
			// The provisioner keeps what its state holds of an adopted
			// account under another ID, and of no account the stack makes.
			for id := range got {
				res := env.Resources.Resource(id)
				if adopted := strings.Contains(id, "@"); res.ByProperties != adopted {
					t.Errorf("%s is known by its properties: %v, want %v", id, res.ByProperties, adopted)
				}
			}
			expectOneNodePerGrant(t, c.holder.mustResolve(t, "Preview"))
		})
	}
}

// TestDatabasesOfOneInstanceShareItsGrants: an account reaches every
// database of an instance through one grant, so two APIs on one account,
// each with a database of its own in one instance, share its node, whether
// the stack makes the instance for the first or both adopt it.
func TestDatabasesOfOneInstanceShareItsGrants(t *testing.T) {
	const email = "orders@acme-shop.iam.gserviceaccount.com"
	orders := ir.ServiceRef{Name: "orders", Kind: ir.SchemaKindAPI}
	stock := ir.ServiceRef{Name: "stock", Kind: ir.SchemaKindAPI}
	ordersDB := ir.ServiceRef{Name: "orders-db", Kind: ir.SchemaKindDB}
	stockDB := ir.ServiceRef{Name: "stock-db", Kind: ir.SchemaKindDB}
	account := map[string]any{"existingGsaEmail": email}
	api := func(ref, db ir.ServiceRef) stack.Service {
		return stack.Service{
			Name: ref.Name, Kind: ref.Kind, Language: registry.APILanguageGo,
			Dependencies: []ir.ServiceRef{db}, Operations: []stack.Operation{{Name: "Items.get"}},
		}
	}
	for name, c := range map[string]struct {
		orders, stock map[string]any
		instance      string
	}{
		"an instance made elsewhere": {
			map[string]any{"existingInstance": "acme-shop:us-east1:shared"}, map[string]any{"existingInstance": "shared"}, "shared",
		},
		"the instance of the other": {
			nil, map[string]any{"existingInstance": "acme-shop:us-east1:orders-db"}, "orders-db",
		},
	} {
		t.Run(name, func(t *testing.T) {
			env, err := stack.Resolve(assembleGKE(t), stack.Input{
				Stack: &ir.Stack{Name: "shop-stack", Deploy: []ir.ServiceRef{orders, stock}, Environments: []*ir.Environment{{
					Name: "Staging", Target: gke.Target,
					Values: map[string]any{"project": "acme-shop", "region": "us-east1", "cluster": "acme-shop-gke", "namespace": "shop"},
					Settings: []*ir.DeployableSettings{
						{Of: ir.DeployableRef{Service: &orders}, Values: account},
						{Of: ir.DeployableRef{Service: &stock}, Values: account},
						{Of: ir.DeployableRef{Service: &ordersDB}, Values: c.orders},
						{Of: ir.DeployableRef{Service: &stockDB}, Values: c.stock},
					},
				}}},
				Services: []stack.Service{
					{Name: ordersDB.Name, Kind: ordersDB.Kind, Dialects: []string{registry.SQLDialectPostgres}},
					{Name: stockDB.Name, Kind: stockDB.Kind, Dialects: []string{registry.SQLDialectPostgres}},
					api(orders, ordersDB),
					api(stock, stockDB),
				},
				Environment: "Staging",
			})
			if err != nil {
				t.Fatal(err)
			}
			expectOneNodePerGrant(t, env)
			want := []string{ir.EdgeID(ir.EdgeSQL, orders.Name, ordersDB.Name), ir.EdgeID(ir.EdgeSQL, stock.Name, stockDB.Name)}
			for _, part := range []string{"cloudsql-client", "cloudsql-login"} {
				id := email + "." + part + "." + c.instance
				if got := accessOf(env)[id]; !slices.Equal(got, want) {
					t.Errorf("%s is %v's, want %v's", id, got, want)
				}
			}
		})
	}
}
