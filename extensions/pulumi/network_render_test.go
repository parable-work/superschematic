package pulumi_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/pulumi"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRenderExplicitProvidersAndSecretOutputs(t *testing.T) {
	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "Shop",
		Environment: "Production",
		Target:      "gcp",
		Provisioner: "pulumi",
		Networks: []*ir.ResolvedNetwork{
			{
				Name:     "AlphaMesh",
				Provider: "tailscale",
				Credentials: []*ir.PlatformCredential{
					{Secret: "shop-prod-alpha-id", Env: "SS_ALPHA_ID", Config: "net_alpha_id", Description: "id"},
					{Secret: "shop-prod-alpha-secret", Env: "SS_ALPHA_SECRET", Config: "net_alpha_secret", Description: "secret"},
				},
			},
			{
				Name:     "BetaMesh",
				Provider: "tailscale",
				Credentials: []*ir.PlatformCredential{
					{Secret: "shop-prod-beta-id", Env: "SS_BETA_ID", Config: "net_beta_id", Description: "id"},
					{Secret: "shop-prod-beta-secret", Env: "SS_BETA_SECRET", Config: "net_beta_secret", Description: "secret"},
				},
			},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:    "net.alpha.provider",
					Type:  "pulumi:providers:tailscale",
					Phase: ir.PhaseInfrastructure,
					Properties: map[string]any{
						"tailnet":           "T111",
						"oauthClientId":     ir.Config("net_alpha_id"),
						"oauthClientSecret": ir.Config("net_alpha_secret"),
					},
				},
				{
					ID:       "net.alpha.acl",
					Type:     "tailscale:index/acl:Acl",
					Phase:    ir.PhaseInfrastructure,
					Provider: "net.alpha.provider",
					Properties: map[string]any{
						"acl": `{"grants":[]}`,
					},
				},
				{
					ID:            "net.alpha.oauth",
					Type:          "tailscale:index/oauthClient:OauthClient",
					Phase:         ir.PhaseInfrastructure,
					Provider:      "net.alpha.provider",
					SecretOutputs: []string{"key"},
					Properties:    map[string]any{"scopes": []any{"devices:core"}},
				},
				{
					ID:    "net.beta.provider",
					Type:  "pulumi:providers:tailscale",
					Phase: ir.PhaseInfrastructure,
					Properties: map[string]any{
						"tailnet":           "T222",
						"oauthClientId":     ir.Config("net_beta_id"),
						"oauthClientSecret": ir.Config("net_beta_secret"),
					},
				},
				{
					ID:       "net.beta.acl",
					Type:     "tailscale:index/acl:Acl",
					Phase:    ir.PhaseInfrastructure,
					Provider: "net.beta.provider",
					Properties: map[string]any{
						"acl": `{"grants":[]}`,
					},
				},
				{
					ID:    "app.secret.version",
					Type:  "gcp:secretmanager/secretVersion:SecretVersion",
					Phase: ir.PhaseInfrastructure,
					Properties: map[string]any{
						"secretData": ir.Output{Resource: "net.alpha.oauth", Name: "key"},
					},
				},
			},
		},
	}

	p := pulumi.Extension{ProviderVersions: map[string]string{"tailscale": "0.24.0", "gcp": "9.37.1"}}.Provisioner()
	dir := t.TempDir()
	if err := p.Render(env, dir); err != nil {
		t.Fatalf("Render: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, pulumi.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"net_alpha_id:",
		"net_beta_secret:",
		"type: pulumi:providers:tailscale",
		"version: 0.24.0",
		"provider: ${net-alpha-provider}",
		"provider: ${net-beta-provider}",
		"oauthClientId: ${net_alpha_id}",
		"secretData: ${net-alpha-oauth.key}",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Pulumi.yaml missing %q:\n%s", want, text)
		}
	}
	// SecretOutputs must NOT appear in stack exports.
	exports, err := pulumi.Exports(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, exp := range exports {
		if exp.Resource == "net.alpha.oauth" && exp.Name == "key" {
			t.Fatalf("secret output net.alpha.oauth.key leaked into Exports: %+v", exports)
		}
	}
}
