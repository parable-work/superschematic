package stack_test

import (
	"testing"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// usesStack returns a stack whose server web-api calls pods-api, another
// stack's API, which its one environment on target reaches through use, and
// the services it resolves over.
func usesStack(target string, use ir.StackUse) (*ir.Stack, []stack.Service) {
	web := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}
	pods := ir.ServiceRef{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}
	use.Services = []ir.ServiceRef{pods}
	env := &ir.Environment{Name: "Main", Target: target, Uses: map[string]*ir.StackUse{"pods": &use}}
	if target == stacktest.Target {
		env.Values = map[string]any{"project": "web-prod", "region": "us-east1"}
	}
	return &ir.Stack{Name: "web-stack", Deploy: []ir.ServiceRef{web}, Environments: []*ir.Environment{env}}, []stack.Service{
		{Name: "web-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Calls: []ir.ServiceRef{pods}, Operations: []stack.Operation{{Name: "Web.ping"}}},
		{Name: "pods-api", Import: "pods", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Pods.create"}}},
	}
}

// valueOf returns the value of a deployable's binding of field, as JSON.
func valueOf(t *testing.T, env *ir.ResolvedEnvironment, deployable, field string) string {
	t.Helper()
	for _, b := range env.Deployable(deployable).Bindings {
		if b.Field == field {
			return jsonOf(t, b.Value)
		}
	}
	t.Fatalf("%s has no binding %s", deployable, field)
	return ""
}

// TestUsesCredential: a `uses` entry's audience gives the calling server the
// service credential its platform makes for it, whether the address is a URL
// or the other stack's output, and an entry with none gives it no credential.
func TestUsesCredential(t *testing.T) {
	const (
		fromStack = `{"$output":{"resource":"external.pods.pods-api","name":"address"}}`
		cred      = `{"credential":{"audience":"pods-prod","source":"google-id-token"},"url":`
	)
	for _, tc := range []struct {
		name string
		use  ir.StackUse
		want string
	}{
		{"url", ir.StackUse{URL: "https://pods.example", Audience: "pods-prod"}, cred + `"https://pods.example"}`},
		{"stack", ir.StackUse{Stack: "pods-stack", Environment: "Production", Audience: "pods-prod"}, cred + fromStack + `}`},
		{"url with no audience", ir.StackUse{URL: "https://pods.example"}, `{"url":"https://pods.example"}`},
		{"stack with no audience", ir.StackUse{Stack: "pods-stack", Environment: "Production"}, `{"url":` + fromStack + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, services := usesStack(stacktest.Target, tc.use)
			env := mustResolve(t, assemble(t), s, services, "Main")
			if got := valueOf(t, env, "web-api", "PODS_API_SERVICE"); got != tc.want {
				t.Errorf("PODS_API_SERVICE =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}

// TestUsesAudienceRefusals: an audience no caller can send a credential for
// is refused: one on a platform that makes none, and one only a site's
// browser would carry.
func TestUsesAudienceRefusals(t *testing.T) {
	use := ir.StackUse{URL: "http://127.0.0.1:9100", Audience: "pods-prod"}
	s, services := usesStack("local", use)
	_, errs := resolve(t, assemble(t), s, services, "Main")
	mustFail(t, errs, stack.CodeUnrealizable, "environment Main sets audience on uses.pods for the calls server web-api makes to pods-api, but platform local.process makes no service credential for an API outside the stack; remove audience")

	s, services = usesStack(stacktest.Target, use)
	web := stack.Service{Name: "web", Kind: ir.SchemaKindSite, Calls: services[0].Calls, Site: &ir.ResolvedSite{Dir: "web", Build: "build", Output: "dist"}}
	s.Deploy = append(s.Deploy, ir.ServiceRef{Name: "web", Kind: ir.SchemaKindSite})
	services = append(services, web)
	env := mustResolve(t, assemble(t), s, services, "Main")
	if got, want := valueOf(t, env, "web", "pods-api"), `{"url":"http://127.0.0.1:9100"}`; got != want {
		t.Errorf("the site's pods-api = %s, want %s", got, want)
	}

	services[0].Calls = nil
	_, errs = resolve(t, assemble(t), s, services, "Main")
	mustFail(t, errs, stack.CodeUnrealizable, "environment Main sets audience on uses.pods, whose services only sites call, such as web, which calls pods-api; a browser sends no service credential, so remove audience")
}
