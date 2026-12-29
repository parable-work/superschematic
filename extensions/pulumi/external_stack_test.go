package pulumi_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/pulumi"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRenderExternalStackReferenceAndServiceExports(t *testing.T) {
	// 1. Exporting stack emits exports.service.<api>.address and .publicAddress.
	exporter := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "pods-stack",
		Environment: "Production",
		Deployables: []*ir.ResolvedDeployable{
			{
				Name:          "pods-api",
				Kind:          ir.DeployableServer,
				Services:      []ir.ServiceRef{{Name: "pods-api", Kind: ir.SchemaKindAPI}},
				Address:       ir.Output{Resource: "pods-api.service", Name: "uri"},
				PublicAddress: "https://pods.acme.example",
			},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:    "pods-api.service",
					Type:  "gcp:cloudrunv2/service:Service",
					Phase: ir.PhaseRollout,
				},
			},
		},
	}

	expDir := t.TempDir()
	prov := &pulumi.Provisioner{}
	if err := prov.Render(exporter, expDir); err != nil {
		t.Fatalf("Render(exporter): %v", err)
	}
	expYAML, err := os.ReadFile(filepath.Join(expDir, pulumi.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(expYAML), "exports.service.pods-api.address: ${pods-api-service.uri}") {
		t.Fatalf("missing service address export in Pulumi.yaml:\n%s", string(expYAML))
	}
	if !strings.Contains(string(expYAML), "exports.service.pods-api.publicAddress: https://pods.acme.example") {
		t.Fatalf("missing service publicAddress export in Pulumi.yaml:\n%s", string(expYAML))
	}

	// 2. Consumer stack renders a pulumi:pulumi:StackReference for ExternalStack nodes.
	consumer := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "platform-stack",
		Environment: "Production",
		ExternalStacks: []*ir.ResolvedExternalStack{
			{
				Alias:       "pods",
				Stack:       "pods-stack",
				Environment: "Production",
				Services:    []ir.ServiceRef{{Name: "pods-api", Kind: ir.SchemaKindAPI}},
			},
		},
		Deployables: []*ir.ResolvedDeployable{
			{
				Name:     "web-api",
				Kind:     ir.DeployableServer,
				Services: []ir.ServiceRef{{Name: "web-api", Kind: ir.SchemaKindAPI}},
				Address:  ir.Output{Resource: "web-api.service", Name: "uri"},
			},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:             "external.pods.pods-api",
					Type:           "superschematic:stack:ExternalService",
					Phase:          ir.PhaseInfrastructure,
					ExternalStack:  "pods",
					ExternalOutput: "exports.service.pods-api.address",
				},
				{
					ID:        "web-api.service",
					Type:      "gcp:cloudrunv2/service:Service",
					Phase:     ir.PhaseRollout,
					DependsOn: []string{"external.pods.pods-api"},
					Properties: map[string]any{
						"podsUrl": ir.Output{Resource: "external.pods.pods-api", Name: "address"},
					},
				},
			},
		},
	}

	consDir := t.TempDir()
	if err := prov.Render(consumer, consDir); err != nil {
		t.Fatalf("Render(consumer): %v", err)
	}
	consYAML, err := os.ReadFile(filepath.Join(consDir, pulumi.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(consYAML), "ext-stack-pods:") ||
		!strings.Contains(string(consYAML), "type: pulumi:pulumi:StackReference") ||
		!strings.Contains(string(consYAML), "name: organization/pods-stack/production") {
		t.Fatalf("expected StackReference ext-stack-pods in Pulumi.yaml:\n%s", string(consYAML))
	}
	if !strings.Contains(string(consYAML), `${ext-stack-pods.outputs["exports.service.pods-api.address"]}`) {
		t.Fatalf("expected StackReference output interpolation in Pulumi.yaml:\n%s", string(consYAML))
	}
}

func TestRenderComponentResourceExportsURN(t *testing.T) {
	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "gateway-stack",
		Environment: "Staging",
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:    "api.httproute",
					Type:  "kubernetes:yaml/v2:ConfigGroup",
					Phase: ir.PhaseExposure,
					Properties: map[string]any{
						"objs": []any{map[string]any{
							"apiVersion": "gateway.networking.k8s.io/v1",
							"kind":       "HTTPRoute",
						}},
					},
				},
			},
		},
	}
	dir := t.TempDir()
	prov := &pulumi.Provisioner{}
	if err := prov.Render(env, dir); err != nil {
		t.Fatalf("Render: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, pulumi.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "api.httproute.urn: ${api-httproute.urn}") {
		t.Fatalf("expected ConfigGroup component resource to export .urn:\n%s", text)
	}
	if strings.Contains(text, "${api-httproute.id}") {
		t.Fatalf("ConfigGroup component resource must not export .id:\n%s", text)
	}
}

func TestRenderPrunesUnreferencedExternalStackReference(t *testing.T) {
	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "worker-stack",
		Environment: "Staging",
		ExternalStacks: []*ir.ResolvedExternalStack{
			{
				Alias:       "unusedBackend",
				Stack:       "backend-stack",
				Environment: "Staging",
				Services:    []ir.ServiceRef{{Name: "admin-api", Kind: ir.SchemaKindAPI}},
			},
			{
				Alias:       "usedBilling",
				Stack:       "billing-stack",
				Environment: "Staging",
				Services:    []ir.ServiceRef{{Name: "billing-api", Kind: ir.SchemaKindAPI}},
			},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:             "external.unusedBackend.admin-api",
					Type:           "superschematic:stack:ExternalService",
					Phase:          ir.PhaseInfrastructure,
					ExternalStack:  "unusedBackend",
					ExternalOutput: "exports.service.admin-api.address",
				},
				{
					ID:             "external.usedBilling.billing-api",
					Type:           "superschematic:stack:ExternalService",
					Phase:          ir.PhaseInfrastructure,
					ExternalStack:  "usedBilling",
					ExternalOutput: "exports.service.billing-api.address",
				},
				{
					ID:    "worker.deployment",
					Type:  "kubernetes:apps/v1:Deployment",
					Phase: ir.PhaseRollout,
					Properties: map[string]any{
						"billingUrl": ir.Output{Resource: "external.usedBilling.billing-api", Name: "address"},
					},
				},
			},
		},
	}
	dir := t.TempDir()
	prov := &pulumi.Provisioner{}
	if err := prov.Render(env, dir); err != nil {
		t.Fatalf("Render: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, pulumi.ProgramFile))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "ext-stack-unusedBackend") || strings.Contains(text, "backend-stack") {
		t.Fatalf("unreferenced external stack must be pruned from Pulumi.yaml:\n%s", text)
	}
	if !strings.Contains(text, "ext-stack-usedBilling:") || !strings.Contains(text, "organization/billing-stack/staging") {
		t.Fatalf("referenced external stack must remain in Pulumi.yaml:\n%s", text)
	}
}
