package gcp_test

import (
	"fmt"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestCloudRunSubscribableServerTimeoutAndConcurrency(t *testing.T) {
	reg := assemble(t)

	runCase := func(t *testing.T, maxLifetime int, explicitConcurrency *int) map[string]any {
		t.Helper()
		services := stacktest.AcmeShop()
		for i := range services {
			if services[i].Name == "shop-api" {
				services[i].Subscribable = true
				services[i].MaxSubscriptionLifetimeSeconds = maxLifetime
			}
		}
		var settings []*ir.DeployableSettings
		if explicitConcurrency != nil {
			settings = append(settings, &ir.DeployableSettings{
				Of:     stacktest.Of(stacktest.ShopAPI),
				Values: map[string]any{"concurrency": float64(*explicitConcurrency)},
			})
		}
		st := &ir.Stack{
			Name:   "Shop",
			Deploy: []ir.ServiceRef{stacktest.ShopAPI},
			Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)},
			Environments: []*ir.Environment{
				{
					Name:     "Staging",
					Target:   gcp.Target,
					Values:   map[string]any{"project": "acme-staging", "region": "us-east1"},
					Settings: settings,
				},
			},
		}
		env, err := stack.Resolve(reg, stack.Input{Stack: st, Services: services, Environment: "Staging"})
		if err != nil {
			t.Fatalf("stack.Resolve failed: %v", err)
		}
		d := env.Deployable("shop-api")
		if d == nil || !d.Subscribable {
			t.Fatalf("deployable shop-api Subscribable = %v, want true", d)
		}
		for _, res := range env.Resources.Resources {
			if res.ID == "shop-api.service" && res.Type == gcp.TypeService {
				return res.Properties["template"].(map[string]any)
			}
		}
		t.Fatal("shop-api.service Cloud Run resource not found")
		return nil
	}

	t.Run("default timeout 3600s and concurrency 250", func(t *testing.T) {
		tmpl := runCase(t, 300, nil)
		if got := tmpl["timeout"]; got != "3600s" {
			t.Errorf("template.timeout = %v, want 3600s", got)
		}
		if got := fmt.Sprint(tmpl["maxInstanceRequestConcurrency"]); got != "250" {
			t.Errorf("template.maxInstanceRequestConcurrency = %v, want 250", got)
		}
	})

	t.Run("longer lifetime extends timeout and respects explicit concurrency", func(t *testing.T) {
		c := 100
		tmpl := runCase(t, 4000, &c)
		if got := tmpl["timeout"]; got != "4060s" {
			t.Errorf("template.timeout = %v, want 4060s", got)
		}
		if got := fmt.Sprint(tmpl["maxInstanceRequestConcurrency"]); got != "100" {
			t.Errorf("template.maxInstanceRequestConcurrency = %v, want 100", got)
		}
	})
}
