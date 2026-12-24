package stackdeploy

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestPinImagesSupportsPrebuiltAndMirrorOverride(t *testing.T) {
	prebuiltDigest := "sha256:" + strings.Repeat("a", 64)
	prebuiltRef := "us-east1-docker.pkg.dev/upstream/pods/pods-api@" + prebuiltDigest
	mirroredDigest := "sha256:" + strings.Repeat("b", 64)
	mirroredRef := "us-east1-docker.pkg.dev/parable-prod/mirror/pods-api@" + mirroredDigest

	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "pods-stack",
		Environment: "Production",
		Deployables: []*ir.ResolvedDeployable{
			{
				Name:     "pods-api",
				Kind:     ir.DeployableServer,
				Services: []ir.ServiceRef{{Name: "pods-api", Kind: ir.SchemaKindAPI, Import: "pods"}},
				Prebuilt: &ir.PrebuiltImage{Image: prebuiltRef},
				Address:  ir.Output{Resource: "pods-api.service", Name: "uri"},
			},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{
					ID:     "pods-api.service",
					Type:   "gcp:cloudrunv2/service:Service",
					Owners: []string{"pods-api"},
					Properties: map[string]any{
						"template": map[string]any{
							"containers": []any{
								map[string]any{"image": prebuiltRef},
							},
						},
					},
				},
			},
		},
	}

	// Keeping the exact prebuilt digest succeeds.
	pinned, err := PinImages(env, map[string]string{"pods-api": prebuiltRef})
	if err != nil {
		t.Fatalf("PinImages(prebuilt): %v", err)
	}
	gotImg := pinned.Resources.Resources[0].Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)["image"]
	if gotImg != prebuiltRef {
		t.Fatalf("image = %q, want %q", gotImg, prebuiltRef)
	}

	// Overriding with a mirrored repo digest (e.g. Binary Authorization) also succeeds.
	overridden, err := PinImages(env, map[string]string{"pods-api": mirroredRef})
	if err != nil {
		t.Fatalf("PinImages(mirror override): %v", err)
	}
	gotOverride := overridden.Resources.Resources[0].Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)["image"]
	if gotOverride != mirroredRef {
		t.Fatalf("overridden image = %q, want %q", gotOverride, mirroredRef)
	}

	// NewOutputs populates stable cross-stack Exports.Services.
	outs := NewOutputs(env, nil, map[string]map[string]any{
		"pods-api.service": {"uri": "https://pods-api.internal.example"},
	})
	if outs.Exports == nil || outs.Exports.Services["pods-api"].Address != "https://pods-api.internal.example" {
		t.Fatalf("expected stable service export in RunOutputs, got %+v", outs.Exports)
	}
}
