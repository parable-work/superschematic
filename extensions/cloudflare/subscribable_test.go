package cloudflare_test

import (
	"errors"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestCloudflareWorkersRefusesSubscribableServer(t *testing.T) {
	reg := assemble(t)
	services := workersServices()
	for i := range services {
		if services[i].Name == "shop-storefront" {
			services[i].Subscribable = true
			services[i].MaxSubscriptionLifetimeSeconds = ir.DefaultSubscribableMaxLifetimeSeconds
		}
	}
	st := &ir.Stack{
		Name:   "workers-sub-stack",
		Deploy: []ir.ServiceRef{stacktest.ShopStorefront},
		Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopStorefront)},
		Environments: []*ir.Environment{
			{
				Name:   "Staging",
				Target: cloudflare.Target,
				Values: map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID},
			},
		},
	}

	_, err := stack.Resolve(reg, stack.Input{
		Stack:       st,
		Services:    services,
		Environment: "Staging",
	})
	var errs *stack.Errors
	if !errors.As(err, &errs) {
		t.Fatalf("expected *stack.Errors, got %T: %v", err, err)
	}
	refusedWith(t, errs, stack.CodeUnrealizable, "@subscribable")
	refusedWith(t, errs, stack.CodeUnrealizable, "#652")
}
