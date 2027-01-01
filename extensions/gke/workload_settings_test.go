package gke

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Build an example containing every field, including fields nested in arrays.
// DisallowUnknownFields catches a missing or misspelled Go field even when
// normal decoding would silently drop the corresponding setting.
func TestWorkloadSettingsCoverSchemas(t *testing.T) {
	type schema struct {
		Properties map[string]*schema
		Items      *schema
	}
	var example func(*schema) any
	example = func(node *schema) any {
		if node.Items != nil {
			return []any{example(node.Items)}
		}
		if node.Properties == nil {
			return nil
		}
		object := map[string]any{}
		for key, property := range node.Properties {
			object[key] = example(property)
		}
		return object
	}
	for kind, settings := range map[string]string{"deployment": deploymentSettings, "background": backgroundSettings, "job": cronJobSettings} {
		t.Run(kind, func(t *testing.T) {
			var root schema
			if err := json.Unmarshal([]byte(settings), &root); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(example(&root))
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&workloadSettings{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkloadSettingsPresence(t *testing.T) {
	env := registry.StackEnvironment{}
	d := ir.ResolvedDeployable{ResourceName: "api"}
	for _, tc := range []struct {
		name     string
		raw      map[string]any
		explicit bool
	}{
		{"defaults", nil, false},
		{"overrides", map[string]any{
			"args": []any{}, "ingressRules": []any{}, "egressRules": []any{},
			"workloadIdentity": false, "backoffLimit": float64(0),
			"backendLogging":  map[string]any{"enabled": false, "sampleRate": 0},
			"extraContainers": []any{map[string]any{"name": "proxy", "image": "proxy:v1", "readOnlyRootFilesystem": false}},
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := decodeWorkloadSettings(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			policy := networkPolicySpec(env, d, cfg, true)
			_, egress := policy["egress"]
			if (len(policy["ingress"].([]any)) == 0) != tc.explicit || egress != tc.explicit {
				t.Errorf("unexpected policy for exposed server: %v", policy)
			}
			if (cfg.Args != nil) != tc.explicit || (cfg.WorkloadIdentity != nil) != tc.explicit || (cfg.BackoffLimit != nil) != tc.explicit {
				t.Fatalf("wrong presence for args, workload identity or backoff limit")
			}
			if !tc.explicit {
				return
			}
			if *cfg.WorkloadIdentity || *cfg.BackoffLimit != 0 {
				t.Fatal("lost explicit false or zero")
			}
			log := lowerBackendPolicyDefault(cfg.routeSettings)["logging"].(map[string]any)
			if log["enabled"] != false || log["sampleRate"] != 0 {
				t.Errorf("backend logging: %v", log)
			}
			sc, _ := lowerSidecarContainer(cfg.ExtraContainers[0], nil)
			if sc["securityContext"].(map[string]any)["readOnlyRootFilesystem"] != false {
				t.Error("lost sidecar override")
			}
		})
	}
}

func TestMalformedWorkloadSettings(t *testing.T) {
	_, err := lowerDeployment(registry.PlatformContext{Deployable: ir.ResolvedDeployable{Settings: map[string]any{
		"extraContainers": []any{map[string]any{"runAsUser": "untyped"}},
	}}})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "runasuser") {
		t.Errorf("bad sidecar setting returned %v", err)
	}
}
