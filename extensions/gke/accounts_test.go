package gke_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// resolvePods resolves an environment of the stack pods-stack, whose API
// pods-api has two apps and reads pods-db, with the parameters given.
func resolvePods(t *testing.T, parameters ...string) (*ir.ResolvedEnvironment, error) {
	t.Helper()
	api := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI}
	db := ir.ServiceRef{Name: "pods-db", Kind: ir.SchemaKindDB}
	values := map[string]any{"project": "acme-pods", "region": "us-east1", "cluster": "acme-pods-gke", "namespace": "pods"}
	environments := []*ir.Environment{{Name: "Staging", Target: gke.Target, Values: values}}
	name := "Staging"
	if len(parameters) > 0 {
		name = "Preview"
		environments = append(environments, &ir.Environment{Name: name, Extends: "Staging", Parameters: parameters})
	}
	return stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{Name: "pods-stack", Deploy: []ir.ServiceRef{api}, Environments: environments},
		Services: []stack.Service{
			{Name: db.Name, Kind: ir.SchemaKindDB, Dialects: []string{registry.SQLDialectPostgres}},
			{
				Name: api.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
				Dependencies: []ir.ServiceRef{db},
				Operations:   []stack.Operation{{Name: "Pods.get"}},
				Apps:         []ir.App{{Name: "PodsGateway"}, {Name: "PodsFleetController"}},
			},
		},
		Environment: name,
	})
}

// accountIDs are the ids of the Google service accounts resolvePods's stack
// creates, by workload, as JSON.
func accountIDs(t *testing.T, env *ir.ResolvedEnvironment) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, name := range []string{"pods-api", "pods-api-pods-gateway", "pods-api-pods-fleet-controller"} {
		res := env.Resources.Resource(name + ".gsa")
		if res == nil {
			t.Fatalf("no resource %s.gsa", name)
		}
		ids[name] = mustJSON(t, res.Properties["accountId"])
	}
	return ids
}

// TestWorkloadsHaveAccountsOfTheirOwn: two workloads whose names share more
// than the characters an id holds have two ids, each a prefix and a hash of
// the whole name, and a name that fits is the id as it is.
func TestWorkloadsHaveAccountsOfTheirOwn(t *testing.T) {
	env, err := resolvePods(t)
	if err != nil {
		t.Fatal(err)
	}
	ids := accountIDs(t, env)
	if got := ids["pods-api"]; got != `"pods-stack-pods-api"` {
		t.Errorf("the account of pods-api is %s, want its name whole", got)
	}
	gateway, controller := ids["pods-api-pods-gateway"], ids["pods-api-pods-fleet-controller"]
	if gateway == controller {
		t.Errorf("pods-api-pods-gateway and pods-api-pods-fleet-controller share the account %s", gateway)
	}
	shortened := regexp.MustCompile(`^"pods-stack-pods-[0-9a-f]{7}"$`)
	for _, id := range []string{gateway, controller} {
		if !shortened.MatchString(id) {
			t.Errorf("the account is %s, want a prefix of the workload's name and a hash", id)
		}
	}

	// The Cloud SQL edge names its IAM database user after the same id.
	for name, id := range ids {
		user := env.Resources.Resource(name + ".database-user.pods-db")
		if user == nil {
			t.Fatalf("%s has no IAM database user", name)
		}
		if want := strings.Trim(id, `"`) + "@acme-pods.iam"; user.Properties["name"] != want {
			t.Errorf("the IAM database user of %s is %v, want %s", name, user.Properties["name"], want)
		}
	}
}

// TestAccountsOfAParameterizedEnvironment: the parameter's name and value
// follow the workload's in each id. A shortened name leaves six characters
// for the value, and a name that leaves it any is whole.
func TestAccountsOfAParameterizedEnvironment(t *testing.T) {
	for _, c := range []struct{ parameter, api, app string }{
		{"pr", `pods-stack-pods-api`, `pods-stack-po-[0-9a-f]{7}`},
		// pods-stack-pods-api-revision is 28 characters, which leaves two.
		{"revision", `pods-stack-pods-api`, `pods-st-[0-9a-f]{7}`},
		// With -changeset it is 29, and with -changelist 30, which leaves none.
		{"changeset", `pods-stack-pods-api`, `pods-s-[0-9a-f]{7}`},
		{"changelist", `pods-[0-9a-f]{7}`, `pods-[0-9a-f]{7}`},
	} {
		t.Run(c.parameter, func(t *testing.T) {
			env, err := resolvePods(t, c.parameter)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]string{}
			for name, id := range accountIDs(t, env) {
				want := c.app
				if name == "pods-api" {
					want = c.api
				}
				if !regexp.MustCompile(`^\{"\$concat":\["` + want + `-` + c.parameter + `",\{"\$parameter":"` + c.parameter + `"\}\]\}$`).MatchString(id) {
					t.Errorf("the account of %s is %s, want %s and the parameter", name, id, want)
				}
				if other := seen[id]; other != "" {
					t.Errorf("%s and %s share the account %s", name, other, id)
				}
				seen[id] = name
			}
		})
	}
}

// TestParametersThatLeaveAnAccountNoRoom: parameters whose names leave no
// characters for the workload's are refused at resolution.
func TestParametersThatLeaveAnAccountNoRoom(t *testing.T) {
	_, err := resolvePods(t, "pullrequestnumber")
	if err == nil {
		t.Fatal("Resolve took parameters that leave an account id no room")
	}
	for _, want := range []string{string(stack.CodeUnrealizable), "pods-api-pods-gateway", "Google allows 30 in all", "(pullrequestnumber) shorter names"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is\n%v\nwant it to say %q", err, want)
		}
	}
}
