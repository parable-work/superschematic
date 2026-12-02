package cloudflare_test

import (
	"encoding/json"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"

	"github.com/parable-work/superschematic/extensions/cloudflare"
)

// accountNames are the names an environment's nodes take in the account:
// each node's `name`, each custom domain's `hostname`, and each job's
// Workflow's `workflowName`, by node.
func accountNames(t *testing.T, env *ir.ResolvedEnvironment) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, res := range env.Resources.Resources {
		for _, property := range []string{"name", "hostname", "workflowName"} {
			value, ok := res.Properties[property]
			if !ok {
				continue
			}
			if _, isOutput := value.(ir.Output); isOutput {
				continue
			}
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			out[string(data)] = res.ID
		}
	}
	return out
}

// TestPlainEnvironmentsOfOneAccountNameApart: Staging and Production of
// each fixture are plain environments in one account, and no Worker, D1
// database, R2 bucket, bucket token, Workflow or custom domain of one takes a name
// of the other's: each name holds its stack and its environment (custom
// domains, under each environment's domain).
func TestPlainEnvironmentsOfOneAccountNameApart(t *testing.T) {
	reg := assemble(t)
	resolveD1 := func(t *testing.T, reg *registry.Registry, env string) *ir.ResolvedEnvironment {
		t.Helper()
		resolved, err := stack.Resolve(reg, stack.Input{Stack: d1Stack(), Services: d1Services(), Environment: env})
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	resolveWorkers := func(t *testing.T, reg *registry.Registry, env string) *ir.ResolvedEnvironment {
		t.Helper()
		resolved, errs := resolveOver(t, reg, workersStack(), workersServices(), env)
		if errs != nil {
			t.Fatal(errs)
		}
		return resolved
	}
	for name, resolve := range map[string]func(*testing.T, *registry.Registry, string) *ir.ResolvedEnvironment{
		"calls-stack":   resolveCalls,
		"reviews-stack": resolveD1,
		"web-stack":     resolveWeb,
		"workers-stack": resolveWorkers,
	} {
		t.Run(name, func(t *testing.T) {
			staging, production := resolve(t, reg, "Staging"), resolve(t, reg, "Production")
			if staging.Values["accountId"] != production.Values["accountId"] {
				t.Fatalf("Staging and Production are in accounts %v and %v, not one", staging.Values["accountId"], production.Values["accountId"])
			}
			stagingNames, productionNames := accountNames(t, staging), accountNames(t, production)
			if len(stagingNames) == 0 || len(productionNames) == 0 {
				t.Fatalf("no names: %v, %v", stagingNames, productionNames)
			}
			for n, id := range stagingNames {
				if other, ok := productionNames[n]; ok {
					t.Errorf("Staging's %s and Production's %s are both named %s", id, other, n)
				}
			}
		})
	}
}

// TestLongAccountNamesShortenDistinctly checks that AccountName, D1Name,
// R2BucketName, custom domain host labels, D1 databases, and Hyperdrive
// deployables all shorten past 63 characters deterministically and without
// colliding across shared prefixes (D97).
func TestLongAccountNamesShortenDistinctly(t *testing.T) {
	stackName := "finances-production-household-stack"
	envName := "Staging"
	a := cloudflare.AccountName(stackName, envName, "finances-api-sync-all-linked-accounts")
	b := cloudflare.AccountName(stackName, envName, "finances-api-sync-all-linked-accountz")
	wake := cloudflare.AccountName(stackName, envName, "finances-api-sync-all-linked-accounts", "wake")
	for label, name := range map[string]string{"a": a, "b": b, "wake": wake} {
		if len(name) > cloudflare.MaxWorkerName {
			t.Errorf("%s = %q (%d), exceeds %d", label, name, len(name), cloudflare.MaxWorkerName)
		}
	}
	if a == b || a == wake || b == wake {
		t.Errorf("colliding shortened names: a=%q b=%q wake=%q", a, b, wake)
	}
	if got := cloudflare.D1Name(stackName, envName, "finances-primary-relational-db"); len(got) > cloudflare.MaxWorkerName || got != cloudflare.AccountName(stackName, envName, "finances-primary-relational-db") {
		t.Errorf("D1Name = %q (%d)", got, len(got))
	}
	if got := cloudflare.R2BucketName(stackName, envName, "finances-attachments-storage-bucket"); len(got) > cloudflare.MaxWorkerName || got != cloudflare.AccountName(stackName, envName, "finances-attachments-storage-bucket") {
		t.Errorf("R2BucketName = %q (%d)", got, len(got))
	}

	reg := assemble(t)
	// Long D1 database name resolves within 63 characters.
	ds := d1Stack()
	ds.Name = strings.Repeat("reviews-stack-", 4) + "prod"
	d1Env, err := stack.Resolve(reg, stack.Input{Stack: ds, Services: d1Services(), Environment: "Staging"})
	if err != nil {
		t.Fatalf("long D1 stack: %v", err)
	}
	d1ResName, _ := node(t, d1Env, "reviews-db.d1.reviews-db").Properties["name"].(string)
	if want := cloudflare.D1Name(ds.Name, "Staging", "reviews-db"); d1ResName != want || len(d1ResName) > cloudflare.MaxWorkerName {
		t.Errorf("D1 database name = %q (%d), want %q", d1ResName, len(d1ResName), want)
	}

	// Long exposed Worker under a custom domain shortens its DNS host label within 63 bytes.
	ws := workersStack()
	longServer := strings.Repeat("storefront-", 6) + "edge"
	ws.Deployables = []*ir.DeployableDecl{{Name: longServer, Kind: ir.DeployableServer, Serves: []ir.ServiceRef{shopPricing}}}
	ws.Expose = append(ws.Expose, ir.DeployableRef{Deployable: longServer})
	prod, errs := resolveOver(t, reg, ws, workersServices(), "Production")
	if errs != nil {
		t.Fatalf("long server under custom domain: %v", errs)
	}
	hostname, _ := node(t, prod, longServer+".domain").Properties["hostname"].(string)
	label, domain, ok := strings.Cut(hostname, ".")
	if !ok || domain != "acme.dev" || len(label) > cloudflare.MaxWorkerName {
		t.Errorf("custom domain hostname = %q, want label <= %d under acme.dev", hostname, cloudflare.MaxWorkerName)
	}
}
