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
				PublicAddress: "https://pods.parable.example",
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
	if !strings.Contains(string(expYAML), "exports.service.pods-api.publicAddress: https://pods.parable.example") {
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
		!strings.Contains(string(consYAML), "name: pods-stack/production") {
		t.Fatalf("expected StackReference ext-stack-pods in Pulumi.yaml:\n%s", string(consYAML))
	}
	if !strings.Contains(string(consYAML), `${ext-stack-pods.outputs["exports.service.pods-api.address"]}`) {
		t.Fatalf("expected StackReference output interpolation in Pulumi.yaml:\n%s", string(consYAML))
	}
}
