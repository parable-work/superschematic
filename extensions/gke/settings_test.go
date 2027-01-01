package gke_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
)

func TestGKEWorkloadSettingsSchemas(t *testing.T) {
	reg := assembleGKE(t)
	settings := func(platform string) map[string]any {
		t.Helper()
		spec, ok := reg.Platform(platform)
		if !ok {
			t.Fatalf("missing platform %s", platform)
		}
		var schema struct {
			Properties           map[string]any `json:"properties"`
			AdditionalProperties any            `json:"additionalProperties"`
		}
		if err := json.Unmarshal(spec.Settings, &schema); err != nil {
			t.Fatal(err)
		}
		if schema.AdditionalProperties != false {
			t.Errorf("%s accepts unknown settings", platform)
		}
		return schema.Properties
	}

	common := settings(gke.Worker)
	for _, key := range []string{"appName", "configMaps", "ingressRules", "egressRules", "clusterRbac"} {
		if common[key] == nil {
			t.Errorf("missing pod setting %s", key)
		}
	}
	appName, _ := common["appName"].(map[string]any)
	if doc, _ := appName["description"].(string); doc == "" {
		t.Error("missing appName documentation for stack init")
	}
	for _, name := range []string{gke.Worker, gke.Deriver, gke.CronJob, gke.Deployment, gke.App} {
		props := settings(name)
		for key, schema := range common {
			if !reflect.DeepEqual(props[key], schema) {
				t.Errorf("%s disagrees with shared pod setting %s", name, key)
			}
		}
		if (props["schedule"] != nil) != (name == gke.CronJob) {
			t.Errorf("unexpected schedule support on %s", name)
		}
		if (props["extraRoutes"] != nil) != (name == gke.Deployment || name == gke.App) {
			t.Errorf("unexpected extraRoutes support on %s", name)
		}
	}
}
